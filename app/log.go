package app

import "net"
import "net/http"
import "strings"
import "time"
import "bitnsbot/logging"

// logWriter is the ResponseWriter Log hands a handler, which Hit marks. Unwrap
// lets http.NewResponseController reach the server's own writer.
type logWriter struct {
    http.ResponseWriter
    hit bool
}

func (l *logWriter) Unwrap() http.ResponseWriter { return l.ResponseWriter }

// Log wraps a Mini App's handler so every request is logged at INFO when it
// returns, with its address, language and duration. name is the app and lang
// the request's language.
func Log(name string, h http.Handler, lang func(*http.Request) string) http.Handler {
    return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        var started = time.Now()
        var lw = &logWriter{ResponseWriter: w}
        h.ServeHTTP(lw, r)
        var mark = ""
        if lw.hit { mark = " [cached]" }
        logging.Info("%s: %s %s [%s] [%s] [%.2f ms]%s", name, r.Method, r.RequestURI, ClientIP(r), lang(r), float64(time.Since(started).Microseconds())/1000, mark)
    })
}

// Hit marks the answer to a request Log wrapped as served from a cache.
func Hit(w http.ResponseWriter) {
    if lw, ok := w.(*logWriter); ok { lw.hit = true }
}

// ClientIP is the address a request came from: CF-Connecting-IP, else
// True-Client-IP, else the connection's own.
func ClientIP(r *http.Request) string {
    if ip := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); ip != "" { return ip }
    if ip := strings.TrimSpace(r.Header.Get("True-Client-IP")); ip != "" { return ip }
    var host, _, err = net.SplitHostPort(r.RemoteAddr)
    if err != nil { return r.RemoteAddr }
    return host
}
