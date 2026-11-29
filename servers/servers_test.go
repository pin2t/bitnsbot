package servers

import "context"
import "crypto/ecdsa"
import "crypto/elliptic"
import "crypto/rand"
import "crypto/tls"
import "crypto/x509"
import "crypto/x509/pkix"
import "encoding/pem"
import "io"
import "math/big"
import "net"
import "net/http"
import "os"
import "path/filepath"
import "strings"
import "testing"
import "time"

// freeAddr is a loopback address with a port nothing is bound to, so two
// servers can be asked to share it — port 0 shares nothing.
func freeAddr(t *testing.T) string {
    t.Helper()
    var ln, err = net.Listen("tcp", "127.0.0.1:0")
    if err != nil { t.Fatal(err) }
    var addr = ln.Addr().String()
    ln.Close()
    return addr
}

// says is a handler answering with its own text, so a response tells which
// server it came from.
func says(text string) http.Handler {
    return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, text) })
}

// serve starts a server the test shuts down again.
func serve(t *testing.T, opt Options, h http.Handler) *Server {
    t.Helper()
    var s, err = Serve(opt, h)
    if err != nil { t.Fatal(err) }
    t.Cleanup(func() { s.Shutdown(context.Background()) })
    return s
}

// get asks addr for / with the Host header host, over client, and returns the
// status and the body.
func get(t *testing.T, client *http.Client, scheme, addr, host string) (int, string) {
    t.Helper()
    var req, err = http.NewRequest(http.MethodGet, scheme+"://"+addr+"/", nil)
    if err != nil { t.Fatal(err) }
    req.Host = host
    var resp, rerr = client.Do(req)
    if rerr != nil { t.Fatalf("GET %s for %s: %v", addr, host, rerr) }
    defer resp.Body.Close()
    var body, _ = io.ReadAll(resp.Body)
    return resp.StatusCode, string(body)
}

// writeCert writes a self-signed certificate for name, and its key, into dir,
// returning their paths and the certificate for a client to trust.
func writeCert(t *testing.T, dir, name string) (string, string, *x509.Certificate) {
    t.Helper()
    var key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
    if err != nil { t.Fatal(err) }
    var serial, _ = rand.Int(rand.Reader, big.NewInt(1<<62))
    var tmpl = &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
        NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
        KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
    var der, derr = x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
    if derr != nil { t.Fatal(derr) }
    var keyDER, kerr = x509.MarshalECPrivateKey(key)
    if kerr != nil { t.Fatal(kerr) }
    var certPath = filepath.Join(dir, name+".pem")
    var keyPath = filepath.Join(dir, name+".key")
    if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil { t.Fatal(err) }
    if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil { t.Fatal(err) }
    var parsed, perr = x509.ParseCertificate(der)
    if perr != nil { t.Fatal(perr) }
    return certPath, keyPath, parsed
}

// tlsClient trusts certs and dials addr whatever the URL names, so a URL's
// host is both the SNI and the Host header, the way a real client's is.
func tlsClient(addr string, certs ...*x509.Certificate) *http.Client {
    var pool = x509.NewCertPool()
    for _, c := range certs {
        pool.AddCert(c)
    }
    var dialer net.Dialer
    return &http.Client{Transport: &http.Transport{
        TLSClientConfig: &tls.Config{RootCAs: pool},
        DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) { return dialer.DialContext(ctx, network, addr) },
    }}
}

// A server alone on its address with no host answers every host — the
// existing plain-HTTP setup, a tunnel or proxy in front.
func TestServeAloneAnswersEveryHost(t *testing.T) {
    var s = serve(t, Options{Name: "app", Listen: "127.0.0.1:0"}, says("app"))
    for _, host := range []string{"localhost", "example.org", s.Addr()} {
        if code, body := get(t, http.DefaultClient, "http", s.Addr(), host); code != 200 || body != "app" { t.Errorf("host %s: %d %q", host, code, body) }
    }
}

// http:// is the plain address, written out.
func TestServeHTTPScheme(t *testing.T) {
    var addr = freeAddr(t)
    serve(t, Options{Name: "app", Listen: "http://" + addr}, says("app"))
    if code, body := get(t, http.DefaultClient, "http", addr, "x"); code != 200 || body != "app" { t.Errorf("%d %q", code, body) }
}

// Two servers on one address are told apart by host, the Host header's port
// and case aside, and a host neither answers is misdirected.
func TestServeRoutesByHost(t *testing.T) {
    var addr = freeAddr(t)
    serve(t, Options{Name: "webhook", Listen: addr, Host: "hook.example.org"}, says("webhook"))
    serve(t, Options{Name: "app", Listen: addr, Host: "App.Example.org"}, says("app"))
    var cases = map[string]string{"hook.example.org": "webhook", "app.example.org": "app", "APP.example.org:443": "app", "app.example.org.": "app"}
    for host, want := range cases {
        if code, body := get(t, http.DefaultClient, "http", addr, host); code != 200 || body != want { t.Errorf("host %s: %d %q, want %q", host, code, body, want) }
    }
    if code, _ := get(t, http.DefaultClient, "http", addr, "other.example.org"); code != http.StatusMisdirectedRequest { t.Errorf("unknown host: %d", code) }
}

// Sharing an address needs a host on every server, a different one each, and
// the same scheme; each refusal leaves the first server serving.
func TestServeRefusesAmbiguousSharing(t *testing.T) {
    var addr = freeAddr(t)
    serve(t, Options{Name: "webhook", Listen: addr, Host: "hook.example.org"}, says("webhook"))
    var refused = []Options{
        {Name: "app", Listen: addr},
        {Name: "app", Listen: "http://" + addr, Host: "HOOK.example.org"},
    }
    for _, opt := range refused {
        if _, err := Serve(opt, says("app")); err == nil { t.Errorf("%+v was let share", opt) }
    }
    var dir = t.TempDir()
    var certPath, keyPath, _ = writeCert(t, dir, "app.example.org")
    if _, err := Serve(Options{Name: "app", Listen: "https://" + addr, Host: "app.example.org", Cert: certPath, Key: keyPath}, says("app")); err == nil || !strings.Contains(err.Error(), "https") {
        t.Errorf("an https server joined a plain one: %v", err)
    }
    var lone = freeAddr(t)
    serve(t, Options{Name: "webhook", Listen: lone}, says("webhook"))
    if _, err := Serve(Options{Name: "app", Listen: lone, Host: "app.example.org"}, says("app")); err == nil { t.Error("joined a server that names no host") }
    if code, body := get(t, http.DefaultClient, "http", addr, "hook.example.org"); code != 200 || body != "webhook" { t.Errorf("first server: %d %q", code, body) }
}

// The options are checked on their own: https:// needs a certificate and
// key, plain HTTP takes none, and only http:// and https:// are addresses.
func TestCheck(t *testing.T) {
    var bad = []Options{
        {Name: "a", Listen: "https://127.0.0.1:443"},
        {Name: "a", Listen: "https://127.0.0.1:443", Cert: "c"},
        {Name: "a", Listen: "127.0.0.1:80", Cert: "c", Key: "k"},
        {Name: "a", Listen: "htts://127.0.0.1:443", Cert: "c", Key: "k"},
        {Name: "a", Listen: "https://127.0.0.1:443/bot", Cert: "c", Key: "k"},
        {Name: "a", Listen: "127.0.0.1"},
    }
    for _, opt := range bad {
        if err := Check(opt); err == nil { t.Errorf("%+v passed", opt) }
        if _, err := Serve(opt, says("a")); err == nil { t.Errorf("%+v served", opt) }
    }
    var good = []Options{
        {Name: "a", Listen: ":8082"},
        {Name: "b", Listen: "127.0.0.1:8080"},
        {Name: "c", Listen: "https://[2a03:b0c0:2:f0:0:2:4ee5:c002]:443", Host: "hook.example.org", Cert: "c", Key: "k"},
        {Name: "d", Listen: "https://[2a03:b0c0:2:f0:0:2:4ee5:c002]:443", Host: "app.example.org", Cert: "c2", Key: "k2"},
        {Name: "e", Listen: ""},
    }
    if err := Check(good...); err != nil { t.Errorf("good options: %v", err) }
    if err := Check(good[2], Options{Name: "f", Listen: good[2].Listen, Cert: "c", Key: "k"}); err == nil { t.Error("a hostless server shared an address") }
    if err := Check(good[2], good[2]); err == nil { t.Error("two servers answered one host") }
}

// Over https:// each server on an address serves its own certificate, chosen
// by the name the client asks for, and its own handler; a name no server
// answers gets no handshake.
func TestServeTLSPicksCertificateByName(t *testing.T) {
    var addr = freeAddr(t)
    var dir = t.TempDir()
    var hookCert, hookKey, hookX509 = writeCert(t, dir, "hook.example.org")
    var appCert, appKey, appX509 = writeCert(t, dir, "app.example.org")
    serve(t, Options{Name: "webhook", Listen: "https://" + addr, Host: "hook.example.org", Cert: hookCert, Key: hookKey}, says("webhook"))
    serve(t, Options{Name: "app", Listen: "https://" + addr, Host: "app.example.org", Cert: appCert, Key: appKey}, says("app"))
    var client = tlsClient(addr, hookX509, appX509)
    if code, body := get(t, client, "https", "hook.example.org", "hook.example.org"); code != 200 || body != "webhook" { t.Errorf("webhook: %d %q", code, body) }
    if code, body := get(t, client, "https", "app.example.org", "app.example.org"); code != 200 || body != "app" { t.Errorf("app: %d %q", code, body) }
    var conn, err = tls.Dial("tcp", addr, &tls.Config{ServerName: "app.example.org", InsecureSkipVerify: true})
    if err != nil { t.Fatal(err) }
    var served = conn.ConnectionState().PeerCertificates[0]
    conn.Close()
    if served.Subject.CommonName != "app.example.org" { t.Errorf("served %s for app.example.org", served.Subject.CommonName) }
    if conn, err := tls.Dial("tcp", addr, &tls.Config{ServerName: "other.example.org", InsecureSkipVerify: true}); err == nil {
        conn.Close()
        t.Error("a name no server answers got a handshake")
    }
}

// A lone https:// server with no host serves its certificate whatever name
// is asked, or none.
func TestServeTLSAlone(t *testing.T) {
    var dir = t.TempDir()
    var certPath, keyPath, parsed = writeCert(t, dir, "bot.example.org")
    var s = serve(t, Options{Name: "app", Listen: "https://127.0.0.1:0", Cert: certPath, Key: keyPath}, says("app"))
    if code, body := get(t, tlsClient(s.Addr(), parsed), "https", "bot.example.org", "bot.example.org"); code != 200 || body != "app" { t.Errorf("%d %q", code, body) }
    var conn, err = tls.Dial("tcp", s.Addr(), &tls.Config{InsecureSkipVerify: true})
    if err != nil { t.Fatalf("no SNI: %v", err) }
    conn.Close()
}

// A certificate that will not read fails Serve, before anything is bound.
func TestServeTLSBadCertificate(t *testing.T) {
    var dir = t.TempDir()
    var bad = filepath.Join(dir, "bad.pem")
    if err := os.WriteFile(bad, []byte("not a certificate"), 0o600); err != nil { t.Fatal(err) }
    var addr = freeAddr(t)
    if _, err := Serve(Options{Name: "app", Listen: "https://" + addr, Cert: bad, Key: bad}, says("app")); err == nil { t.Fatal("served a bad certificate") }
    if _, err := Serve(Options{Name: "app", Listen: "https://" + addr, Cert: filepath.Join(dir, "missing"), Key: bad}, says("app")); err == nil { t.Fatal("served a missing certificate") }
    serve(t, Options{Name: "app", Listen: addr}, says("app"))
}

// A renewal written over the files is served from the next handshake, with
// no restart; one that will not read keeps the certificate already served.
func TestServeTLSReloadsRenewedCertificate(t *testing.T) {
    var dir = t.TempDir()
    var certPath, keyPath, first = writeCert(t, dir, "bot.example.org")
    var s = serve(t, Options{Name: "app", Listen: "https://127.0.0.1:0", Cert: certPath, Key: keyPath}, says("app"))
    var served = func() *x509.Certificate {
        t.Helper()
        var conn, err = tls.Dial("tcp", s.Addr(), &tls.Config{ServerName: "bot.example.org", InsecureSkipVerify: true})
        if err != nil { t.Fatal(err) }
        defer conn.Close()
        return conn.ConnectionState().PeerCertificates[0]
    }
    if !served().Equal(first) { t.Fatal("not serving the first certificate") }
    var renewDir = t.TempDir()
    var newCert, newKey, second = writeCert(t, renewDir, "bot.example.org")
    var later = time.Now().Add(time.Minute)
    for _, pair := range [][2]string{{newCert, certPath}, {newKey, keyPath}} {
        var data, err = os.ReadFile(pair[0])
        if err != nil { t.Fatal(err) }
        if err := os.WriteFile(pair[1], data, 0o600); err != nil { t.Fatal(err) }
        if err := os.Chtimes(pair[1], later, later); err != nil { t.Fatal(err) }
    }
    if !served().Equal(second) { t.Fatal("the renewal was not served") }
    if err := os.WriteFile(certPath, []byte("half written"), 0o600); err != nil { t.Fatal(err) }
    var latest = later.Add(time.Minute)
    if err := os.Chtimes(certPath, latest, latest); err != nil { t.Fatal(err) }
    if !served().Equal(second) { t.Fatal("a broken renewal replaced the certificate") }
}

// Shutting one server down leaves the others on its address serving; the last
// closes the address, which can then be bound again.
func TestShutdownSharedAddress(t *testing.T) {
    var addr = freeAddr(t)
    var hook, err = Serve(Options{Name: "webhook", Listen: addr, Host: "hook.example.org"}, says("webhook"))
    if err != nil { t.Fatal(err) }
    var app, aerr = Serve(Options{Name: "app", Listen: addr, Host: "app.example.org"}, says("app"))
    if aerr != nil { t.Fatal(aerr) }
    if err := hook.Shutdown(context.Background()); err != nil { t.Fatal(err) }
    if code, _ := get(t, http.DefaultClient, "http", addr, "hook.example.org"); code != http.StatusMisdirectedRequest { t.Errorf("shut down webhook: %d", code) }
    if code, body := get(t, http.DefaultClient, "http", addr, "app.example.org"); code != 200 || body != "app" { t.Errorf("app after the webhook shut down: %d %q", code, body) }
    if err := app.Shutdown(context.Background()); err != nil { t.Fatal(err) }
    if err := app.Shutdown(context.Background()); err != nil { t.Fatalf("second shutdown: %v", err) }
    if _, err := http.Get("http://" + addr + "/"); err == nil { t.Error("the address still answers after its last server shut down") }
    serve(t, Options{Name: "again", Listen: addr}, says("again"))
}

// Shutdown runs OnShutdown before it waits, then waits for the request in
// flight — which here only ends once OnShutdown has run, the way an event
// stream does.
func TestShutdownRunsHookThenDrains(t *testing.T) {
    var closing = make(chan struct{})
    var started = make(chan struct{})
    var stream = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        close(started)
        <-closing
        time.Sleep(50 * time.Millisecond)
        io.WriteString(w, "done")
    })
    var s, err = Serve(Options{Name: "app", Listen: "127.0.0.1:0", OnShutdown: func() { close(closing) }}, stream)
    if err != nil { t.Fatal(err) }
    var got = make(chan string, 1)
    go func() {
        var resp, gerr = http.Get("http://" + s.Addr() + "/")
        if gerr != nil {
            got <- gerr.Error()
            return
        }
        defer resp.Body.Close()
        var body, _ = io.ReadAll(resp.Body)
        got <- string(body)
    }()
    <-started
    var ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
    defer cancel()
    if err := s.Shutdown(ctx); err != nil { t.Fatal(err) }
    if body := <-got; body != "done" { t.Errorf("in-flight request got %q", body) }
}
