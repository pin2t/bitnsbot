// Package servers is every HTTP server the bot listens with — the two webhooks
// and the two Mini Apps — kept by address, so several can listen on one IP and
// port and be told apart by the host a request names. A listen address written
// https:// is served over TLS here, with the certificate the client's SNI asks
// for, which is what lets the bot face the network itself with only DNS in
// front of it; one written plain or http:// is plain HTTP, for a proxy or a
// tunnel that holds the TLS.
//
// The first server on an address binds it, a later one joins it, and the last
// one shut down closes it. Two on one address must each name a host, and the
// same one at most once, since the host is all a request can be routed by.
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
    // Host is the host name the server answers: its requests are routed by
    // the Host header, and over TLS its certificate is chosen by SNI. Empty
    // answers every host, which only a server alone on its address may.
    Host string
    // Cert and Key are the PEM files of the certificate an https:// address
    // serves, and are needed by one. A file rewritten in place — a renewal —
    // is read again at the next handshake.
    Cert string
    Key  string
    // OnShutdown runs as Shutdown begins, before it waits for the requests in
    // flight: what ends a stream that would otherwise hold it open.
    OnShutdown func()
}

// Server is one server Serve started: a handler on an address, for a host.
type Server struct {
    opt     Options
    host    string
    handler http.Handler
    cert    *cert
    l       *listener
    mu      sync.Mutex
    closed  bool
    active  sync.WaitGroup
}

// listener is one bound address and the servers sharing it.
type listener struct {
    addr    string
    secure  bool
    ln      net.Listener
    srv     *http.Server
    servers []*Server
}

// cert is a certificate and key pair read from files, and when each was last
// changed, so a renewal is noticed.
type cert struct {
    certFile string
    keyFile  string
    mu       sync.Mutex
    certMod  time.Time
    keyMod   time.Time
    loaded   *tls.Certificate
}

// mu guards listeners and every listener's servers.
var mu sync.RWMutex

// listeners is every address bound, by the address as Listen wrote it. One
// asking for port 0 is never here: each such Serve binds a port of its own.
var listeners = map[string]*listener{}

// parse splits a listen address into whether it is HTTPS and the address to
// bind. Anything but http:// and https:// is refused rather than read as a
// host, and so is a path after the port.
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

// valid checks one server's options on their own: an address that parses,
// a certificate and key for HTTPS, and none for plain HTTP, where they would
// be silently unused.
func valid(opt Options) error {
    var secure, _, err = parse(opt.Listen)
    if err != nil { return fmt.Errorf("%s: %w", opt.Name, err) }
    if secure && (opt.Cert == "" || opt.Key == "") { return fmt.Errorf("%s: %s needs cert and key", opt.Name, opt.Listen) }
    if !secure && (opt.Cert != "" || opt.Key != "") { return fmt.Errorf("%s: cert and key need an https:// listen address", opt.Name) }
    return nil
}

// conflict checks two servers on one address against each other. Port 0
// shares nothing, each bind picking a port of its own.
func conflict(addr string, a, b Options) error {
    if _, port, _ := net.SplitHostPort(addr); port == "0" { return nil }
    var aSecure, _, _ = parse(a.Listen)
    var bSecure, _, _ = parse(b.Listen)
    if aSecure != bSecure { return fmt.Errorf("%s and %s share %s, but only one is https://", a.Name, b.Name, addr) }
    if a.Host == "" || b.Host == "" { return fmt.Errorf("%s and %s share %s, so each needs a host", a.Name, b.Name, addr) }
    if strings.EqualFold(a.Host, b.Host) { return fmt.Errorf("%s and %s both answer %s on %s", a.Name, b.Name, a.Host, addr) }
    return nil
}

// Check validates servers before any is started, the way Serve would one at a
// time: each on its own, and each against every one before it on the same
// address. An empty Listen is a server that will not start, and is skipped.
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
// has yet, so an address in use is an error here rather than later. An HTTPS
// certificate is read now, so a bad one is too.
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
    if l := listeners[addr]; l != nil {
        for _, other := range l.servers {
            if err := conflict(addr, other.opt, opt); err != nil { return nil, err }
        }
        s.l = l
        l.servers = append(l.servers, s)
        s.logListening()
        return s, nil
    }
    var ln, err = net.Listen("tcp", addr)
    if err != nil { return nil, fmt.Errorf("%s: %w", opt.Name, err) }
    var l = &listener{addr: addr, secure: secure, ln: ln, servers: []*Server{s}}
    l.srv = &http.Server{Handler: l}
    if secure { l.srv.TLSConfig = &tls.Config{GetCertificate: l.certificate, MinVersion: tls.VersionTLS12} }
    s.l = l
    if _, port, _ := net.SplitHostPort(addr); port != "0" { listeners[addr] = l }
    go l.serve()
    s.logListening()
    return s, nil
}

// logListening says where s now answers, which an operator reads to confirm
// the address, the scheme and the host all came out as meant.
func (s *Server) logListening() {
    var where = s.opt.Listen
    if s.host != "" { where += " for " + s.host }
    logging.Status("%s listening on %s", s.opt.Name, where)
}

// Addr is the address s is bound to: the port picked, when Listen asked for 0.
func (s *Server) Addr() string { return s.l.ln.Addr().String() }

// serve hands a request to s's handler, counting it in flight, unless s has
// begun shutting down.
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
// requests in flight, or for ctx. The last server on an address closes the
// listener with it, and waits for its connections as http.Server.Shutdown
// does; the others leave it serving the rest. A second call does nothing.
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
    if s.l.remove(s) { errs = append(errs, s.l.srv.Shutdown(ctx)) }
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

// remove takes s off its listener and reports whether it was the last there,
// in which case the address is forgotten too, so a later Serve binds it anew.
func (l *listener) remove(s *Server) bool {
    mu.Lock()
    defer mu.Unlock()
    for i, other := range l.servers {
        if other == s {
            l.servers = append(l.servers[:i], l.servers[i+1:]...)
            break
        }
    }
    if len(l.servers) > 0 { return false }
    if listeners[l.addr] == l { delete(listeners, l.addr) }
    return true
}

// serve accepts connections until the listener is shut down. Failing any
// other way leaves every server on the address deaf, so it is fatal — under
// systemd, a restart.
func (l *listener) serve() {
    var err error
    if l.secure {
        err = l.srv.ServeTLS(l.ln, "", "")
    } else {
        err = l.srv.Serve(l.ln)
    }
    if err != nil && !errors.Is(err, http.ErrServerClosed) { logging.Fatal("listening on %s: %v", l.addr, err) }
}

// ServeHTTP routes a request to the server for the host it names. A host no
// server here answers is 421 Misdirected Request: the connection reached the
// right address for some other name.
func (l *listener) ServeHTTP(w http.ResponseWriter, r *http.Request) {
    var s = l.route(hostname(r.Host))
    if s == nil {
        http.Error(w, "no server for this host", http.StatusMisdirectedRequest)
        return
    }
    s.serve(w, r)
}

// route is the server answering host: the one naming it, or one naming none.
func (l *listener) route(host string) *Server {
    mu.RLock()
    defer mu.RUnlock()
    for _, s := range l.servers {
        if s.host == "" || s.host == host { return s }
    }
    return nil
}

// hostname is a Host header without its port or a trailing dot, lowercased.
func hostname(host string) string {
    if name, _, err := net.SplitHostPort(host); err == nil { host = name }
    return strings.ToLower(strings.TrimSuffix(host, "."))
}

// certificate is the certificate for the name a client's SNI asks for. A
// server alone on its address serves its own whatever the name, so a client
// that sends none still gets a handshake; with several, only a name one of
// them answers does.
func (l *listener) certificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
    var c = l.certFor(hostname(hello.ServerName))
    if c == nil { return nil, fmt.Errorf("no certificate for %q on %s", hello.ServerName, l.addr) }
    return c.get()
}

// certFor is the certificate of the server answering name.
func (l *listener) certFor(name string) *cert {
    mu.RLock()
    defer mu.RUnlock()
    if len(l.servers) == 1 { return l.servers[0].cert }
    for _, s := range l.servers {
        if s.host == name { return s.cert }
    }
    return nil
}

// loadCert reads a certificate and key pair, failing now on one that will not.
func loadCert(certFile, keyFile string) (*cert, error) {
    var c = &cert{certFile: certFile, keyFile: keyFile}
    if _, err := c.get(); err != nil { return nil, err }
    return c, nil
}

// get is the certificate, read again when either file has changed since it
// last was — a renewal written over them is served from the next handshake on,
// with no restart. A pair that will not read keeps the one already loaded, so
// a renewal caught half-written serves the old certificate rather than failing
// handshakes, and its changed times are kept so it is not read again until a
// file changes once more.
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
