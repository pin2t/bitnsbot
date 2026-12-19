// Package servers runs every HTTP server the bot listens with. Several can
// share one address, told apart by the host a request names, and an https://
// address is served over TLS with the certificate the client's SNI asks for.
// The first server on an address binds it and the last one shut down closes
// it.
package servers

import "context"
import "crypto/tls"
import "errors"
import "fmt"
import "net"
import "net/http"
import "os"
import "strings"
import "sync"
import "time"
import "bitnsbot/logging"

// Options is where one server listens and which host it answers.
type Options struct {
    // Name is what the log and the errors call it.
    Name string
    // Listen is host:port, or http://host:port, for plain HTTP, and
    // https://host:port for HTTPS served here.
    Listen string
    // Host is the host name the server answers. Empty answers every host,
    // which only a server alone on its address may.
    Host string
    // Cert and Key are the PEM files an https:// address needs. They are read
    // again when they change.
    Cert string
    Key  string
    // OnShutdown runs as Shutdown begins, before it waits for the requests in
    // flight.
    OnShutdown func()
}

// Server is one server Serve started: a handler on an address, for a host.
// Servers on one address share its socket, http.Server and key.
type Server struct {
    opt     Options
    host    string
    handler http.Handler
    cert    *cert
    key     string
    secure  bool
    ln      net.Listener
    srv     *http.Server
    mu      sync.Mutex
    closed  bool
    active  sync.WaitGroup
}

// cert is a certificate and key pair read from files, and when each last
// changed.
type cert struct {
    certFile string
    keyFile  string
    mu       sync.Mutex
    certMod  time.Time
    keyMod   time.Time
    loaded   *tls.Certificate
}

// mu guards servers.
var mu sync.RWMutex

// servers is every running server, by the address it shares. One on port 0 is
// under the address it was bound to.
var servers = map[string][]*Server{}

// parse splits a listen address into whether it is HTTPS and the address to
// bind. Other schemes and paths are refused.
func parse(listen string) (bool, string, error) {
    var secure = false
    var addr = listen
    switch {
    case strings.HasPrefix(listen, "https://"):
        secure, addr = true, strings.TrimPrefix(listen, "https://")
    case strings.HasPrefix(listen, "http://"):
        addr = strings.TrimPrefix(listen, "http://")
    case strings.Contains(listen, "://"):
        return false, "", fmt.Errorf("listen %q: only http:// and https:// can be served", listen)
    }
    if strings.ContainsAny(addr, "/?#") { return false, "", fmt.Errorf("listen %q: an address has no path", listen) }
    if _, _, err := net.SplitHostPort(addr); err != nil { return false, "", fmt.Errorf("listen %q: %w", listen, err) }
    return secure, addr, nil
}

// valid checks one server's options: an address that parses, with a
// certificate and key for HTTPS and none for plain HTTP.
func valid(opt Options) error {
    var secure, _, err = parse(opt.Listen)
    if err != nil { return fmt.Errorf("%s: %w", opt.Name, err) }
    if secure && (opt.Cert == "" || opt.Key == "") { return fmt.Errorf("%s: %s needs cert and key", opt.Name, opt.Listen) }
    if !secure && (opt.Cert != "" || opt.Key != "") { return fmt.Errorf("%s: cert and key need an https:// listen address", opt.Name) }
    return nil
}

// conflict checks two servers on one address against each other: the same
// scheme, and a different host each. Port 0 is never shared.
func conflict(addr string, a, b Options) error {
    if _, port, _ := net.SplitHostPort(addr); port == "0" { return nil }
    var aSecure, _, _ = parse(a.Listen)
    var bSecure, _, _ = parse(b.Listen)
    if aSecure != bSecure { return fmt.Errorf("%s and %s share %s, but only one is https://", a.Name, b.Name, addr) }
    if a.Host == "" || b.Host == "" { return fmt.Errorf("%s and %s share %s, so each needs a host", a.Name, b.Name, addr) }
    if strings.EqualFold(a.Host, b.Host) { return fmt.Errorf("%s and %s both answer %s on %s", a.Name, b.Name, a.Host, addr) }
    return nil
}

// Check validates the options of servers that will run together. One with an
// empty Listen is skipped.
func Check(opts ...Options) error {
    var seen = map[string][]Options{}
    for _, opt := range opts {
        if opt.Listen == "" { continue }
        if err := valid(opt); err != nil { return err }
        var _, addr, _ = parse(opt.Listen)
        for _, other := range seen[addr] {
            if err := conflict(addr, other, opt); err != nil { return err }
        }
        seen[addr] = append(seen[addr], opt)
    }
    return nil
}

// Serve starts h on opt.Listen for opt.Host, binding the address if no server
// has yet. It fails when the address or the certificate cannot be used.
func Serve(opt Options, h http.Handler) (*Server, error) {
    if err := valid(opt); err != nil { return nil, err }
    var secure, addr, _ = parse(opt.Listen)
    var s = &Server{opt: opt, host: strings.ToLower(opt.Host), handler: h}
    if secure {
        var c, err = loadCert(opt.Cert, opt.Key)
        if err != nil { return nil, fmt.Errorf("%s: %w", opt.Name, err) }
        s.cert = c
    }
    mu.Lock()
    defer mu.Unlock()
    if _, port, _ := net.SplitHostPort(addr); port != "0" && len(servers[addr]) > 0 {
        var first = servers[addr][0]
        for _, other := range servers[addr] {
            if err := conflict(addr, other.opt, opt); err != nil { return nil, err }
        }
        s.key, s.secure, s.ln, s.srv = addr, first.secure, first.ln, first.srv
        servers[addr] = append(servers[addr], s)
        s.logListening()
        return s, nil
    }
    var ln, err = net.Listen("tcp", addr)
    if err != nil { return nil, fmt.Errorf("%s: %w", opt.Name, err) }
    s.key, s.secure, s.ln = addr, secure, ln
    if _, port, _ := net.SplitHostPort(addr); port == "0" { s.key = ln.Addr().String() }
    s.srv = &http.Server{Handler: http.HandlerFunc(s.dispatch)}
    if secure { s.srv.TLSConfig = &tls.Config{GetCertificate: s.certificate, MinVersion: tls.VersionTLS12} }
    servers[s.key] = []*Server{s}
    go s.listen()
    s.logListening()
    return s, nil
}

// logListening logs where s now answers.
func (s *Server) logListening() {
    var where = s.opt.Listen
    if s.host != "" { where += " for " + s.host }
    logging.Status("%s listening on %s", s.opt.Name, where)
}

// Addr is the address s is bound to.
func (s *Server) Addr() string { return s.ln.Addr().String() }

// serve hands a request to s's handler, unless s is shutting down.
func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
    s.mu.Lock()
    if s.closed {
        s.mu.Unlock()
        http.Error(w, "shutting down", http.StatusServiceUnavailable)
        return
    }
    s.active.Add(1)
    s.mu.Unlock()
    defer s.active.Done()
    s.handler.ServeHTTP(w, r)
}

// Shutdown stops s taking requests, runs OnShutdown, and waits for the
// requests in flight or for ctx. The last server on an address closes it. A
// second call does nothing.
func (s *Server) Shutdown(ctx context.Context) error {
    s.mu.Lock()
    if s.closed {
        s.mu.Unlock()
        return nil
    }
    s.closed = true
    s.mu.Unlock()
    if s.opt.OnShutdown != nil { s.opt.OnShutdown() }
    var errs []error
    if s.remove() { errs = append(errs, s.srv.Shutdown(ctx)) }
    var done = make(chan struct{})
    go func() {
        s.active.Wait()
        close(done)
    }()
    select {
    case <-done:
    case <-ctx.Done():
        errs = append(errs, ctx.Err())
    }
    return errors.Join(errs...)
}

// remove takes s off its address and reports whether it was the last there.
func (s *Server) remove() bool {
    mu.Lock()
    defer mu.Unlock()
    var rest = servers[s.key]
    for i, other := range rest {
        if other == s {
            rest = append(rest[:i:i], rest[i+1:]...)
            break
        }
    }
    if len(rest) > 0 {
        servers[s.key] = rest
        return false
    }
    delete(servers, s.key)
    return true
}

// listen accepts connections until the socket is shut down. Any other failure
// is fatal.
func (s *Server) listen() {
    var err error
    if s.secure {
        err = s.srv.ServeTLS(s.ln, "", "")
    } else {
        err = s.srv.Serve(s.ln)
    }
    if err != nil && !errors.Is(err, http.ErrServerClosed) { logging.Fatal("listening on %s: %v", s.key, err) }
}

// dispatch routes a request to the server for the host it names, or answers
// 421 when there is none.
func (s *Server) dispatch(w http.ResponseWriter, r *http.Request) {
    var to = s.route(hostname(r.Host))
    if to == nil {
        http.Error(w, "no server for this host", http.StatusMisdirectedRequest)
        return
    }
    to.serve(w, r)
}

// route is the server on s's address answering host, or nil.
func (s *Server) route(host string) *Server {
    mu.RLock()
    defer mu.RUnlock()
    for _, other := range servers[s.key] {
        if other.host == "" || other.host == host { return other }
    }
    return nil
}

// hostname is a Host header without its port or a trailing dot, lowercased.
func hostname(host string) string {
    if name, _, err := net.SplitHostPort(host); err == nil { host = name }
    return strings.ToLower(strings.TrimSuffix(host, "."))
}

// certificate is the certificate for the name a client's SNI asks for. A
// server alone on its address serves its own whatever the name.
func (s *Server) certificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
    var c = s.certFor(hostname(hello.ServerName))
    if c == nil { return nil, fmt.Errorf("no certificate for %q on %s", hello.ServerName, s.key) }
    return c.get()
}

// certFor is the certificate of the server on s's address answering name.
func (s *Server) certFor(name string) *cert {
    mu.RLock()
    defer mu.RUnlock()
    var all = servers[s.key]
    if len(all) == 1 { return all[0].cert }
    for _, other := range all {
        if other.host == name { return other.cert }
    }
    return nil
}

// loadCert reads a certificate and key pair.
func loadCert(certFile, keyFile string) (*cert, error) {
    var c = &cert{certFile: certFile, keyFile: keyFile}
    if _, err := c.get(); err != nil { return nil, err }
    return c, nil
}

// get is the certificate, read again when either file has changed. A changed
// pair that will not read keeps the one already loaded.
func (c *cert) get() (*tls.Certificate, error) {
    c.mu.Lock()
    defer c.mu.Unlock()
    var certInfo, certErr = os.Stat(c.certFile)
    var keyInfo, keyErr = os.Stat(c.keyFile)
    if err := errors.Join(certErr, keyErr); err != nil {
        if c.loaded != nil { return c.loaded, nil }
        return nil, err
    }
    if c.loaded != nil && certInfo.ModTime().Equal(c.certMod) && keyInfo.ModTime().Equal(c.keyMod) { return c.loaded, nil }
    var reload = c.loaded != nil
    c.certMod, c.keyMod = certInfo.ModTime(), keyInfo.ModTime()
    var pair, err = tls.LoadX509KeyPair(c.certFile, c.keyFile)
    if err != nil && reload {
        logging.Err("reload certificate %s: %v (still serving the previous one)", c.certFile, err)
        return c.loaded, nil
    }
    if err != nil { return nil, fmt.Errorf("certificate %s: %w", c.certFile, err) }
    c.loaded = &pair
    if reload { logging.Status("certificate %s reloaded", c.certFile) }
    return c.loaded, nil
}
