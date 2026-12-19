package max

import "crypto/hmac"
import "crypto/sha256"
import "encoding/hex"
import "encoding/json"
import "fmt"
import "net/http"
import "net/url"
import "sort"
import "strconv"
import "strings"
import "sync"
import "time"
import _ "embed"
import "bitnsbot/app"
import "bitnsbot/logging"
import "bitnsbot/servers"
import "bitnsbot/lru"

// page is the whole MAX Mini App: one HTML file that renders in the browser
// with React and MAX UI and fetches its data from the JSON endpoints. It
// carries no data, so it needs no signature.
//
//go:embed app.html
var page []byte

// lang is the one language the MAX Mini App speaks.
const lang = "ru"

// initHeader carries the launch data MAX signs, on every request the page
// makes.
const initHeader = "X-Max-Init-Data"

// initDataTTL bounds how old the signed launch data may be.
var initDataTTL = 24 * time.Hour

// keepAlive is how often the event stream emits a comment line.
var keepAlive = 30 * time.Second

// cacheTTL is the longest an answer is served from memory.
var cacheTTL = 10 * time.Minute

// cached bounds how many answers are kept.
const cached = 64

var cacheMu sync.Mutex

// cache holds marshalled answers by request URI. Only answers that are the
// same for every reader go in it.
var cache = lru.New[string, []byte](cached)

var subsMu sync.Mutex
var subs = map[chan string]struct{}{}

// notify drops the cached answers an event makes stale and then tells every
// open page. It never blocks.
func notify(event string) {
    cacheMu.Lock()
    switch event {
    case "fees", "network", "market":
        cache.Delete("/api/" + event)
    case "blocks":
        cache.Clear()
    }
    cacheMu.Unlock()
    subsMu.Lock()
    defer subsMu.Unlock()
    for ch := range subs {
        select {
        case ch <- event:
        default:
        }
    }
}

// events is the event stream. It carries event names only, so it needs no
// signature. closing ends it when the server shuts down.
func events(w http.ResponseWriter, r *http.Request, closing <-chan struct{}) {
    var rc = http.NewResponseController(w)
    w.Header().Set("Content-Type", "text/event-stream")
    w.Header().Set("Cache-Control", "no-cache")
    w.Header().Set("X-Accel-Buffering", "no")
    w.WriteHeader(http.StatusOK)
    if err := rc.Flush(); err != nil {
        logging.Err("max app: event stream needs a flushable writer: %v", err)
        return
    }
    var ch = make(chan string, 4)
    subsMu.Lock()
    subs[ch] = struct{}{}
    subsMu.Unlock()
    defer func() {
        subsMu.Lock()
        delete(subs, ch)
        subsMu.Unlock()
    }()
    var t = time.NewTicker(keepAlive)
    defer t.Stop()
    for {
        select {
        case <-r.Context().Done(): return
        case <-closing:            return
        case name := <-ch:
            fmt.Fprintf(w, "event: %s\ndata: 1\n\n", name)
            if rc.Flush() != nil { return }
        case <-t.C:
            fmt.Fprint(w, ": keepalive\n\n")
            if rc.Flush() != nil { return }
        }
    }
}

// serve answers with load's result as JSON, from the cache when it holds a
// fresh copy.
func serve(w http.ResponseWriter, r *http.Request, load func() any) {
    var key = r.URL.RequestURI()
    cacheMu.Lock()
    var b, hit = cache.Get(key)
    cacheMu.Unlock()
    if !hit {
        var err error
        b, err = json.Marshal(load())
        if err != nil {
            logging.Err("max app: encode %s: %v", key, err)
            http.Error(w, "internal server error", http.StatusInternalServerError)
            return
        }
        cacheMu.Lock()
        cache.PutTTL(key, b, cacheTTL)
        cacheMu.Unlock()
    }
    if hit { app.Hit(w) }
    write(w, b)
}

// fresh answers with v as JSON, bypassing the cache.
func fresh(w http.ResponseWriter, r *http.Request, v any) {
    var b, err = json.Marshal(v)
    if err != nil {
        logging.Err("max app: encode %s: %v", r.URL.RequestURI(), err)
        http.Error(w, "internal server error", http.StatusInternalServerError)
        return
    }
    write(w, b)
}

func write(w http.ResponseWriter, b []byte) {
    w.Header().Set("Content-Type", "application/json; charset=utf-8")
    w.Header().Set("Cache-Control", "no-store")
    w.Write(b)
}

// requireInitData rejects requests without validly signed launch data.
func requireInitData(token string, h http.HandlerFunc) http.HandlerFunc {
    var mac = hmac.New(sha256.New, []byte("WebAppData"))
    mac.Write([]byte(token))
    var secret = mac.Sum(nil)
    return func(w http.ResponseWriter, r *http.Request) {
        if !valid(secret, r.Header.Get(initHeader), time.Now()) {
            logging.Info("max app: rejected %s without valid initData", r.URL.Path)
            http.Error(w, "open this from MAX", http.StatusUnauthorized)
            return
        }
        h(w, r)
    }
}

// valid checks launch data: every parameter present once, and the rest, sorted
// and joined, signed with HMAC-SHA256 under secret. auth_date must be within
// initDataTTL of now.
func valid(secret []byte, initData string, now time.Time) bool {
    var v, err = url.ParseQuery(initData)
    if err != nil || len(v["hash"]) != 1 { return false }
    var want = strings.ToLower(v.Get("hash"))
    v.Del("hash")
    var keys = make([]string, 0, len(v))
    for k, values := range v {
        if len(values) != 1 { return false }
        keys = append(keys, k)
    }
    sort.Strings(keys)
    var pairs = make([]string, 0, len(keys))
    for _, k := range keys { pairs = append(pairs, k+"="+v.Get(k)) }
    var sig = hmac.New(sha256.New, secret)
    sig.Write([]byte(strings.Join(pairs, "\n")))
    if !hmac.Equal([]byte(hex.EncodeToString(sig.Sum(nil))), []byte(want)) { return false }
    var ts, terr = strconv.ParseInt(v.Get("auth_date"), 10, 64)
    return terr == nil && now.Sub(time.Unix(ts, 0)) <= initDataTTL
}

// chatOf is the dialog with the bot the Mini App was opened from, or 0 when it
// was opened anywhere else. Call it only on data requireInitData accepted.
func chatOf(initData string) int64 {
    var v, err = url.ParseQuery(initData)
    if err != nil { return 0 }
    var c struct {
        ID   int64  `json:"id"`
        Type string `json:"type"`
    }
    if json.Unmarshal([]byte(v.Get("chat")), &c) != nil || !strings.EqualFold(c.Type, "dialog") { return 0 }
    return c.ID
}

// watchable reports whether a page can be watched: an address or a transaction.
func watchable(kind string) bool { return kind == "address" || kind == "tx" }

// details finishes a details page, giving it a watch button when what came
// back can be watched.
func details(info app.Info, kind, id string) app.Info {
    if info.Kind == "" { info.Kind, info.Id = kind, id }
    if !info.OK || !watchable(info.Kind) { info.Kind, info.Id = "", "" }
    return info
}

// isHex64 reports whether s has the shape of a txid or a block hash.
func isHex64(s string) bool {
    if len(s) != 64 { return false }
    for _, c := range s {
        if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') { return false }
    }
    return true
}

// number reads a non-negative integer out of the query, or def when it is
// absent or anything else.
func number(r *http.Request, name string, def int64) int64 {
    var n, err = strconv.ParseInt(r.URL.Query().Get(name), 10, 64)
    if err != nil || n < 0 { return def }
    return n
}

// addrKind, chartData and chartPeriod are the selections a request names, the
// default for anything unrecognised.
func addrKind(r *http.Request) string {
    switch k := r.URL.Query().Get("kind"); k {
    case "active", "abandoned":
        return k
    }
    return "rich"
}

func chartData(r *http.Request) string {
    if r.URL.Query().Get("data") == "consumption" { return "consumption" }
    return "blocks"
}

func chartPeriod(r *http.Request) string {
    switch p := r.URL.Query().Get("period"); p {
    case "quarter", "year":
        return p
    }
    return "month"
}

// aliasMax bounds a watch's alias, in runes.
const aliasMax = 64

// watchState is what the watch button shows: whether the reader watches the
// page, and whether setting it failed.
type watchState struct {
    On    bool
    Error bool
}

// startApp serves the MAX Mini App where opt says and returns the server.
// token verifies the launch data.
func startApp(opt servers.Options, token string, src app.Source) (*servers.Server, error) {
    var closing = make(chan struct{})
    opt.Name = "MAX mini app"
    opt.OnShutdown = func() { close(closing) }
    return servers.Serve(opt, routes(token, src, closing))
}

// routes is the Mini App's handler: the page and the event stream, which need
// no signature, and the JSON endpoints under /api/, which need signed launch
// data. Per-user answers, the mempool and new blocks are never cached. closing
// ends the event streams.
func routes(token string, src app.Source, closing <-chan struct{}) http.Handler {
    var mux = http.NewServeMux()
    mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
        if r.URL.Path != "/" {
            http.NotFound(w, r)
            return
        }
        w.Header().Set("Content-Type", "text/html; charset=utf-8")
        w.Header().Set("Content-Language", lang)
        w.Header().Set("Cache-Control", "no-cache")
        w.Write(page)
    })
    mux.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) { events(w, r, closing) })
    var api = func(name string, h http.HandlerFunc) { mux.HandleFunc("/api/"+name, requireInitData(token, h)) }
    api("fees", func(w http.ResponseWriter, r *http.Request) { serve(w, r, func() any { return src.Fees() }) })
    api("network", func(w http.ResponseWriter, r *http.Request) { serve(w, r, func() any { return src.Network() }) })
    api("market", func(w http.ResponseWriter, r *http.Request) { serve(w, r, func() any { return src.Market(lang) }) })
    api("blocks", func(w http.ResponseWriter, r *http.Request) {
        if after := number(r, "after", 0); after > 0 {
            fresh(w, r, src.Blocks(lang, app.Range{After: after}))
            return
        }
        var before = number(r, "before", 0)
        serve(w, r, func() any { return src.Blocks(lang, app.Range{Before: before}) })
    })
    api("addresses", func(w http.ResponseWriter, r *http.Request) {
        var rng = app.AddrRange{Kind: addrKind(r), From: int(number(r, "from", 0))}
        serve(w, r, func() any { return src.Addresses(lang, rng) })
    })
    api("block", func(w http.ResponseWriter, r *http.Request) {
        var height = number(r, "height", -1)
        if height < 0 {
            http.Error(w, "no such block", http.StatusBadRequest)
            return
        }
        serve(w, r, func() any { return details(src.BlockInfo(lang, height), "", "") })
    })
    api("tx", func(w http.ResponseWriter, r *http.Request) {
        var id = strings.TrimSpace(r.URL.Query().Get("id"))
        if !isHex64(id) {
            http.Error(w, "no such transaction", http.StatusBadRequest)
            return
        }
        serve(w, r, func() any { return details(src.TxInfo(lang, id), "tx", id) })
    })
    api("address", func(w http.ResponseWriter, r *http.Request) {
        var a = strings.TrimSpace(r.URL.Query().Get("a"))
        if a == "" {
            http.Error(w, "no address", http.StatusBadRequest)
            return
        }
        serve(w, r, func() any { return details(src.AddrInfo(lang, a), "address", a) })
    })
    api("addrtxs", func(w http.ResponseWriter, r *http.Request) {
        var a = strings.TrimSpace(r.URL.Query().Get("a"))
        var from = int(number(r, "from", 0))
        if a == "" || from <= 0 {
            http.Error(w, "no such transactions", http.StatusBadRequest)
            return
        }
        serve(w, r, func() any { return src.AddrTxs(lang, a, from) })
    })
    api("miner", func(w http.ResponseWriter, r *http.Request) {
        var name = strings.TrimSpace(r.URL.Query().Get("name"))
        if name == "" {
            http.Error(w, "no miner", http.StatusBadRequest)
            return
        }
        serve(w, r, func() any {
            var info = details(src.MinerInfo(lang, name), "", "")
            if info.OK {
                var chart = src.MinerChart(lang, name, "blocks", "month")
                info.Chart = &chart
            }
            return info
        })
    })
    api("minerchart", func(w http.ResponseWriter, r *http.Request) {
        var name = strings.TrimSpace(r.URL.Query().Get("name"))
        if name == "" {
            http.Error(w, "no miner", http.StatusBadRequest)
            return
        }
        var data, period = chartData(r), chartPeriod(r)
        serve(w, r, func() any { return src.MinerChart(lang, name, data, period) })
    })
    api("mempool", func(w http.ResponseWriter, r *http.Request) {
        fresh(w, r, src.Mempool(lang, number(r, "after", -1)))
    })
    api("watches", func(w http.ResponseWriter, r *http.Request) {
        var chat = chatOf(r.Header.Get(initHeader))
        if chat == 0 {
            http.Error(w, "open this from the chat with the bot", http.StatusForbidden)
            return
        }
        fresh(w, r, src.Watches(chat))
    })
    api("watch", func(w http.ResponseWriter, r *http.Request) {
        var kind, id = r.FormValue("kind"), strings.TrimSpace(r.FormValue("id"))
        if !watchable(kind) || id == "" {
            http.Error(w, "nothing to watch", http.StatusBadRequest)
            return
        }
        var chat = chatOf(r.Header.Get(initHeader))
        if chat == 0 {
            http.Error(w, "open this from the chat with the bot", http.StatusForbidden)
            return
        }
        if r.Method != http.MethodPost {
            fresh(w, r, watchState{On: src.Watching(chat, kind, id)})
            return
        }
        var on, err = src.SetWatch(chat, kind, id, r.FormValue("on") == "1")
        if err != nil { logging.Err("max app: set watch %s: %v", id, err) }
        fresh(w, r, watchState{On: on, Error: err != nil})
    })
    api("alias", func(w http.ResponseWriter, r *http.Request) {
        if r.Method != http.MethodPost {
            http.Error(w, "post an alias", http.StatusMethodNotAllowed)
            return
        }
        var kind, id = r.FormValue("kind"), strings.TrimSpace(r.FormValue("id"))
        if !watchable(kind) || id == "" {
            http.Error(w, "nothing to name", http.StatusBadRequest)
            return
        }
        var chat = chatOf(r.Header.Get(initHeader))
        if chat == 0 {
            http.Error(w, "open this from the chat with the bot", http.StatusForbidden)
            return
        }
        var alias = strings.TrimSpace(r.FormValue("alias"))
        if len([]rune(alias)) > aliasMax { alias = string([]rune(alias)[:aliasMax]) }
        if alias == "" {
            w.WriteHeader(http.StatusNoContent)
            return
        }
        if _, err := src.SetAlias(chat, kind, id, alias); err != nil {
            logging.Err("max app: set alias %s: %v", id, err)
            http.Error(w, "internal server error", http.StatusInternalServerError)
            return
        }
        w.WriteHeader(http.StatusNoContent)
    })
    return app.Log("max app", mux, func(*http.Request) string { return lang })
}
