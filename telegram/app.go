package telegram

import "embed"
import "bytes"
import "crypto/hmac"
import "crypto/sha256"
import "encoding/hex"
import "encoding/json"
import "fmt"
import "html/template"
import "net/http"
import "net/url"
import "sort"
import "sync"
import "strconv"
import "strings"
import "time"
import "bitnsbot/app"
import "bitnsbot/logging"
import "bitnsbot/lru"
import "bitnsbot/servers"

//go:embed app.html app.*.html
var htmls embed.FS

//go:embed htmx.min.js
var htmxJS []byte

//go:embed htmx-ext-sse.js
var sseJS []byte

// langs are the languages the page is translated into, the default first.
var langs = []string{"en", "ru", "es"}

// templates is one parsed page per language. The page and its refresh
// endpoints render the same blocks.
var templates = parse()

func parse() map[string]*template.Template {
    var out = map[string]*template.Template{}
    for _, lang := range langs {
        var name = "app.html"
        if lang != langs[0] { name = "app." + lang + ".html" }
        var b, err = htmls.ReadFile(name)
        if err != nil { panic("mini app: " + err.Error()) }
        out[lang] = template.Must(template.New("app").Parse(string(b)))
    }
    return out
}

// language picks the page's language: the one Telegram signs into initData,
// else the best match in Accept-Language, else English.
func language(r *http.Request) string {
    if l := langOf(r.Header.Get("X-Telegram-Init-Data")); supported(l) { return l }
    for _, tag := range accepted(r.Header.Get("Accept-Language")) {
        if supported(tag) { return tag }
    }
    return langs[0]
}

func supported(lang string) bool {
    for _, l := range langs {
        if l == lang { return true }
    }
    return false
}

// langOf is the base language code in an initData payload.
func langOf(initData string) string {
    var v, err = url.ParseQuery(initData)
    if err != nil { return "" }
    var u struct {
        Lang string `json:"language_code"`
    }
    if json.Unmarshal([]byte(v.Get("user")), &u) != nil { return "" }
    return base(u.Lang)
}

// accepted reads an Accept-Language header into its languages, by quality. A
// missing or malformed quality is 1.0.
func accepted(header string) []string {
    type want struct {
        lang string
        q    float64
    }
    var list []want
    for _, part := range strings.Split(header, ",") {
        var tag, params, _ = strings.Cut(strings.TrimSpace(part), ";")
        if tag = base(tag); tag == "" { continue }
        var q = 1.0
        if _, after, ok := strings.Cut(params, "q="); ok {
            if f, err := strconv.ParseFloat(strings.TrimSpace(after), 64); err == nil { q = f }
        }
        list = append(list, want{tag, q})
    }
    sort.SliceStable(list, func(i, j int) bool { return list[i].q > list[j].q })
    var out []string
    for _, w := range list { out = append(out, w.lang) }
    return out
}

// base is the primary subtag of a language tag, lowercased.
func base(tag string) string {
    tag, _, _ = strings.Cut(strings.TrimSpace(tag), "-")
    if tag == "*" { return "" }
    return strings.ToLower(tag)
}

// page is what the whole template renders from.
type page struct {
    Fees    app.Fees
    Network app.Network
    Market  app.Market
    Blocks  app.Blocks
    Addrs   app.Addrs
}

// cacheTTL is the longest a rendered card is served from memory.
var cacheTTL = 10 * time.Minute

// blocksCached is how many block-list renders are kept.
const blocksCached = 20

// addrsCached is how many address-list renders are kept.
const addrsCached = 20

// cardsCached is how many cards and shell pages there are, in every language.
var cardsCached = 4 * len(langs)

var cacheMu sync.Mutex

// cardsCache holds the rendered cards and the shell page, by template block
// and language. One copy serves every reader, so nothing per-user may go in
// it.
var cardsCache = lru.New[string, []byte](cardsCached)

// key is what a render is filed under: its language and URL.
func key(lang, uri string) string { return lang + uri }

var blocksCache = lru.New[string, []byte](blocksCached)

// addrsCache holds the Addresses tab's renders. They expire only by cacheTTL.
var addrsCache = lru.New[string, []byte](addrsCached)

// txsCache holds an address page's transaction batches.
var txsCache = lru.New[string, []byte](addrsCached)

// invalidate drops the renders an event makes stale, the shell page among
// them.
func invalidate(event string) {
    cacheMu.Lock()
    defer cacheMu.Unlock()
    switch event {
    case "fees", "network", "market":
        for _, lang := range langs { cardsCache.Delete(key(lang, "/"+event)) }
    case "blocks":
        blocksCache.Clear()
        txsCache.Clear()
        cardsCache.Clear()
    default: return
    }
    for _, lang := range langs { cardsCache.Delete(key(lang, "/")) }
}

// invalidateAll empties every cache, for tests.
func invalidateAll() {
    cacheMu.Lock()
    cardsCache.Clear()
    blocksCache.Clear()
    addrsCache.Clear()
    txsCache.Clear()
    cacheMu.Unlock()
}

// cached writes a render from c, producing it on a miss. data is called
// without cacheMu held.
func cached(c *lru.Cache[string, []byte], w http.ResponseWriter, r *http.Request, render func(string) []byte) {
    var lang = language(r)
    cacheMu.Lock()
    var b, hit = c.Get(key(lang, r.RequestURI))
    cacheMu.Unlock()
    if !hit {
        b = render(lang)
        if b == nil {
            http.Error(w, "internal server error", http.StatusInternalServerError)
            return
        }
        cacheMu.Lock()
        c.PutTTL(key(lang, r.RequestURI), b, cacheTTL)
        cacheMu.Unlock()
    }
    w.Header().Set("Content-Type", "text/html; charset=utf-8")
    w.Header().Set("Content-Language", lang)
    if hit { app.Hit(w) }
    w.Write(b)
}

func render(lang, name string, data any) []byte {
    var t, ok = templates[lang]
    if !ok { t = templates[langs[0]] }
    var buf bytes.Buffer
    var err = t.ExecuteTemplate(&buf, name, data)
    if err != nil {
        logging.Err("mini app: render error %s [%s]: %v", name, lang, err)
        return nil
    }
    return buf.Bytes()
}

// keepAlive is how often the event stream emits a comment line.
var keepAlive = 30 * time.Second

var subsMu sync.Mutex

var subs = map[chan string]struct{}{}

// notify drops the renders an event makes stale and then tells every open
// page. It never blocks.
func notify(event string) {
    invalidate(event)
    subsMu.Lock()
    defer subsMu.Unlock()
    for ch := range subs {
        select {
        case ch <- event:
        default:
        }
    }
}

// subscribes reports how many event streams are connected, for tests.
func subscribes() int {
    subsMu.Lock()
    defer subsMu.Unlock()
    return len(subs)
}

func subscribe() chan string {
    var ch = make(chan string, 4)
    subsMu.Lock()
    subs[ch] = struct{}{}
    subsMu.Unlock()
    return ch
}

func unsubscribe(ch chan string) {
    subsMu.Lock()
    delete(subs, ch)
    subsMu.Unlock()
}

// events is the event stream. It carries event names only, so it needs no
// signature. closing ends it when the server shuts down.
func events(w http.ResponseWriter, r *http.Request, closing <-chan struct{}) {
    var rc = http.NewResponseController(w)
    w.Header().Set("Content-Type", "text/event-stream")
    w.Header().Set("Cache-Control", "no-cache")
    w.Header().Set("Connection", "keep-alive")
    w.Header().Set("X-Accel-Buffering", "no")
    w.WriteHeader(http.StatusOK)
    if err := rc.Flush(); err != nil {
        logging.Err("mini app: event stream needs a flushable writer: %v", err)
        return
    }
    var ch = subscribe()
    defer unsubscribe(ch)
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

// initDataTTL bounds how old Telegram's signed payload may be.
var initDataTTL = 24 * time.Hour

// watchButton is the bell on a details page: what it acts on, whether the
// reader watches it, and whether setting it failed.
type watchButton struct {
    Kind  string
    Id    string
    On    bool
    Error bool
}

// aliasMax bounds a watch's alias, in runes.
const aliasMax = 64

// The two containers a details page can replace, each the content of one tab.
const blocksSlot = "blocklist"

const addressSlot = "addrpanel"

// tabOf is the panel a slot's content lives in.
func tabOf(slot string) string {
    if slot == addressSlot { return "addresses" }
    return "blocks"
}

// showtab is the HX-Trigger that switches to a panel.
func showtab(panel string) string { return `{"showtab":"` + panel + `"}` }

// trigger builds an HX-Trigger header from a set of events.
func trigger(events map[string]any) string {
    var b, err = json.Marshal(events)
    if err != nil { return "" }
    return string(b)
}

// isPanel reports whether name is a panel of the page.
func isPanel(name string) bool {
    switch name {
    case "home", "blocks", "addresses", "watches":
        return true
    }
    return false
}

// origin is the tab Back returns to, named by the URL, or the one slot lives
// in.
func origin(r *http.Request, slot string) string {
    var from = r.URL.Query().Get("from")
    if isPanel(from) { return from }
    return tabOf(slot)
}

// backToList is where Back goes from a page in the Blocks tab, and its swap:
// the list down to the block that was opened, scrolled into view.
func backToList(r *http.Request) (string, string) {
    var to = origin(r, blocksSlot)
    var down = downOf(r)
    if down == "" { return "blocks?to=" + to, "outerHTML" }
    return "blocks?down=" + down + "&to=" + to, "outerHTML show:#blk" + down + ":top"
}

// addrKindOf is which ranked list a request wants, the default for anything
// unrecognised.
func addrKindOf(r *http.Request) string {
    switch k := r.URL.Query().Get("kind"); k {
    case "active", "rich", "abandoned":
        return k
    }
    return "rich"
}

// chartDataOf and chartPeriodOf are a miner chart's selections, the default
// for anything unrecognised.
func chartDataOf(r *http.Request) string {
    if r.URL.Query().Get("data") == "consumption" { return "consumption" }
    return "blocks"
}

func chartPeriodOf(r *http.Request) string {
    switch p := r.URL.Query().Get("period"); p {
    case "quarter", "year":
        return p
    }
    return "month"
}

// addrDownOf is the row a details page was opened from, and whether the URL
// named one.
func addrDownOf(r *http.Request) (int, bool) {
    var n, err = strconv.Atoi(r.URL.Query().Get("down"))
    if err != nil || n < 0 { return 0, false }
    return n, true
}

// backToAddrList is where Back goes from a page in the Addresses tab, and its
// swap: the list down to the row that was opened, scrolled into view.
func backToAddrList(r *http.Request) (string, string) {
    var kind, to = addrKindOf(r), origin(r, addressSlot)
    var down, ok = addrDownOf(r)
    if !ok { return "addresses?kind=" + kind + "&to=" + to, "outerHTML" }
    var n = strconv.Itoa(down)
    return "addresses?kind=" + kind + "&down=" + n + "&to=" + to, "outerHTML show:#adr" + n + ":top"
}

// downOf is the block height a details page was opened from, or "".
func downOf(r *http.Request) string {
    var h, err = strconv.ParseInt(r.URL.Query().Get("down"), 10, 64)
    if err != nil || h <= 0 { return "" }
    return strconv.FormatInt(h, 10)
}

// heightOf reads a block height out of the query, 0 when it is absent or
// invalid.
func heightOf(r *http.Request, name string) int64 {
    var h, err = strconv.ParseInt(r.URL.Query().Get(name), 10, 64)
    if err != nil || h < 0 { return 0 }
    return h
}

// watchable reports whether a details page can be watched.
func watchable(kind string) bool { return kind == "address" || kind == "tx" }

// details renders a details page into slot, setting HX-Retarget to it and
// giving the page a watch button when it can be watched.
func details(w http.ResponseWriter, r *http.Request, slot, back, swap, kind, id string, load func(lang string) app.Info) {
    w.Header().Set("HX-Retarget", "#"+slot)
    w.Header().Set("HX-Trigger", showtab(tabOf(slot)))
    var from = origin(r, slot)
    cached(blocksCache, w, r, func(lang string) []byte {
        var info = load(lang)
        info.Slot, info.Back, info.Swap, info.From = slot, back, swap, from
        if info.Txs != nil { info.Txs.Slot, info.Txs.From = slot, from }
        if info.Kind == "" { info.Kind, info.Id = kind, id }
        if !info.OK || !watchable(info.Kind) { info.Kind, info.Id = "", "" }
        return render(lang, "details", info)
    })
}

// chatOf is the user id in an initData payload, which is also the private
// chat's id. Call it only on a payload requireInitData accepted.
func chatOf(initData string) int64 {
    var v, err = url.ParseQuery(initData)
    if err != nil { return 0 }
    var u struct {
        ID int64 `json:"id"`
    }
    if json.Unmarshal([]byte(v.Get("user")), &u) != nil { return 0 }
    return u.ID
}

// startApp serves the Mini App where opt says and returns the server. token
// verifies initData.
func startApp(opt servers.Options, token string, src app.Source) (*servers.Server, error) {
    var closing = make(chan struct{})
    opt.Name = "mini app"
    opt.OnShutdown = func() { close(closing) }
    return servers.Serve(opt, appRoutes(token, src, closing))
}

// appRoutes is the Mini App's handler. The shell page and the event stream
// need no signature; every data endpoint does. The per-user ones, the mempool
// and new blocks are never cached. closing ends the event streams.
func appRoutes(token string, src app.Source, closing <-chan struct{}) http.Handler {
    var mux = http.NewServeMux()
    mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
        if r.URL.Path != "/" {
            http.NotFound(w, r)
            return
        }
        cached(cardsCache, w, r, func(lang string) []byte {
            return render(lang, "app", page{Fees: src.Fees(), Network: src.Network(), Market: src.Market(lang), Blocks: src.Blocks(lang, app.Range{}), Addrs: src.Addresses(lang, app.AddrRange{Kind: "rich"})})
        })
    })
    mux.HandleFunc("/htmx.min.js", func(w http.ResponseWriter, r *http.Request) {
        w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
        w.Header().Set("Cache-Control", "public, max-age=86400")
        w.Write(htmxJS)
    })
    mux.HandleFunc("/htmx-ext-sse.js", func(w http.ResponseWriter, r *http.Request) {
        w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
        w.Header().Set("Cache-Control", "public, max-age=86400")
        w.Write(sseJS)
    })
    mux.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
        events(w, r, closing)
    })
    mux.HandleFunc("/fees", requireInitData(token, func(w http.ResponseWriter, r *http.Request) {
        cached(cardsCache, w, r, func(lang string) []byte { return render(lang, "fees", src.Fees()) })
    }))
    mux.HandleFunc("/network", requireInitData(token, func(w http.ResponseWriter, r *http.Request) {
        cached(cardsCache, w, r, func(lang string) []byte { return render(lang, "network", src.Network()) })
    }))
    mux.HandleFunc("/market", requireInitData(token, func(w http.ResponseWriter, r *http.Request) {
        cached(cardsCache, w, r, func(lang string) []byte { return render(lang, "market", src.Market(lang)) })
    }))
    mux.HandleFunc("/blocks", requireInitData(token, func(w http.ResponseWriter, r *http.Request) {
        if to := r.URL.Query().Get("to"); isPanel(to) { w.Header().Set("HX-Trigger", showtab(to)) }
        cached(blocksCache, w, r, func(lang string) []byte { return render(lang, "blocks", src.Blocks(lang, app.Range{Down: heightOf(r, "down")})) })
    }))
    mux.HandleFunc("/moreblocks", requireInitData(token, func(w http.ResponseWriter, r *http.Request) {
        var before = heightOf(r, "before")
        if before <= 0 {
            http.Error(w, "no such block", http.StatusBadRequest)
            return
        }
        cached(blocksCache, w, r, func(lang string) []byte { return render(lang, "blockrows", src.Blocks(lang, app.Range{Before: before})) })
    }))
    mux.HandleFunc("/newblocks", requireInitData(token, func(w http.ResponseWriter, r *http.Request) {
        var after = heightOf(r, "after")
        if after <= 0 {
            http.Error(w, "no such block", http.StatusBadRequest)
            return
        }
        var lang = language(r)
        var blocks, name = src.Blocks(lang, app.Range{After: after}), "newblocks"
        if blocks.More {
            blocks, name = src.Blocks(lang, app.Range{}), "blocks"
            w.Header().Set("HX-Retarget", "#"+blocksSlot)
        }
        var b = render(lang, name, blocks)
        if b == nil {
            http.Error(w, "internal server error", http.StatusInternalServerError)
            return
        }
        w.Header().Set("Content-Type", "text/html; charset=utf-8")
        w.Write(b)
    }))
    mux.HandleFunc("/block", requireInitData(token, func(w http.ResponseWriter, r *http.Request) {
        var height, err = strconv.ParseInt(r.URL.Query().Get("height"), 10, 64)
        if err != nil || height < 0 {
            http.Error(w, "no such block", http.StatusBadRequest)
            return
        }
        var back, swap = backToList(r)
        details(w, r, blocksSlot, back, swap, "", "", func(lang string) app.Info { return src.BlockInfo(lang, height) })
    }))
    mux.HandleFunc("/tx", requireInitData(token, func(w http.ResponseWriter, r *http.Request) {
        var id = strings.TrimSpace(r.URL.Query().Get("id"))
        if len(id) != 64 {
            http.Error(w, "no such transaction", http.StatusBadRequest)
            return
        }
        for _, c := range id {
            if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
                http.Error(w, "no such transaction", http.StatusBadRequest)
                return
            }
        }
        var back, swap = backToList(r)
        if r.URL.Query().Get("from") == "mempool" { back, swap = "mempool", "outerHTML" }
        details(w, r, blocksSlot, back, swap, "tx", id, func(lang string) app.Info { return src.TxInfo(lang, id) })
    }))
    mux.HandleFunc("/mempool", requireInitData(token, func(w http.ResponseWriter, r *http.Request) {
        var lang = language(r)
        var to = r.URL.Query().Get("from")
        if !isPanel(to) { to = "home" }
        var mp = src.Mempool(lang, -1)
        mp.Lang, mp.Back = lang, "blocks?to="+to
        w.Header().Set("HX-Retarget", "#"+blocksSlot)
        w.Header().Set("HX-Trigger", showtab(tabOf(blocksSlot)))
        uncached(w, lang, "mempool", mp)
    }))
    mux.HandleFunc("/newmempool", requireInitData(token, func(w http.ResponseWriter, r *http.Request) {
        var after, err = strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
        if err != nil || after < 0 {
            http.Error(w, "no such transaction", http.StatusBadRequest)
            return
        }
        var lang = language(r)
        var mp = src.Mempool(lang, after)
        mp.Lang = lang
        if mp.More {
            w.Header().Set("HX-Retarget", "#mplist")
            w.Header().Set("HX-Reswap", "innerHTML")
        }
        uncached(w, lang, "newmempool", mp)
    }))
    mux.HandleFunc("/miner", requireInitData(token, func(w http.ResponseWriter, r *http.Request) {
        var name = strings.TrimSpace(r.URL.Query().Get("name"))
        if name == "" {
            http.Error(w, "no miner", http.StatusBadRequest)
            return
        }
        var back, swap = backToList(r)
        details(w, r, blocksSlot, back, swap, "", "", func(lang string) app.Info {
            var info = src.MinerInfo(lang, name)
            if info.OK {
                var chart = src.MinerChart(lang, name, "blocks", "month")
                info.Chart = &chart
            }
            return info
        })
    }))
    mux.HandleFunc("/minerchart", requireInitData(token, func(w http.ResponseWriter, r *http.Request) {
        var name = strings.TrimSpace(r.URL.Query().Get("name"))
        if name == "" {
            http.Error(w, "no miner", http.StatusBadRequest)
            return
        }
        var data, period = chartDataOf(r), chartPeriodOf(r)
        cached(blocksCache, w, r, func(lang string) []byte { return render(lang, "chart", src.MinerChart(lang, name, data, period)) })
    }))
    mux.HandleFunc("/address", requireInitData(token, func(w http.ResponseWriter, r *http.Request) {
        var a = strings.TrimSpace(r.URL.Query().Get("a"))
        if a == "" {
            http.Error(w, "no address", http.StatusBadRequest)
            return
        }
        var back, swap = backToAddrList(r)
        details(w, r, addressSlot, back, swap, "address", a, func(lang string) app.Info { return src.AddrInfo(lang, a) })
    }))
    mux.HandleFunc("/addresses", requireInitData(token, func(w http.ResponseWriter, r *http.Request) {
        var to = r.URL.Query().Get("to")
        if !isPanel(to) { to = "addresses" }
        var rng = app.AddrRange{Kind: addrKindOf(r)}
        rng.Down, rng.Restore = addrDownOf(r)
        w.Header().Set("HX-Retarget", "#"+addressSlot)
        w.Header().Set("HX-Trigger", showtab(to))
        cached(addrsCache, w, r, func(lang string) []byte { return render(lang, "addresses", src.Addresses(lang, rng)) })
    }))
    mux.HandleFunc("/moreaddrs", requireInitData(token, func(w http.ResponseWriter, r *http.Request) {
        var from, err = strconv.Atoi(r.URL.Query().Get("from"))
        if err != nil || from <= 0 {
            http.Error(w, "no such row", http.StatusBadRequest)
            return
        }
        cached(addrsCache, w, r, func(lang string) []byte {
            return render(lang, "addrrows", src.Addresses(lang, app.AddrRange{Kind: addrKindOf(r), From: from}))
        })
    }))
    mux.HandleFunc("/moreaddrtxs", requireInitData(token, func(w http.ResponseWriter, r *http.Request) {
        var a = strings.TrimSpace(r.URL.Query().Get("a"))
        var from, err = strconv.Atoi(r.URL.Query().Get("from"))
        if a == "" || err != nil || from <= 0 {
            http.Error(w, "no such transactions", http.StatusBadRequest)
            return
        }
        var to = r.URL.Query().Get("origin")
        if !isPanel(to) { to = "addresses" }
        cached(txsCache, w, r, func(lang string) []byte {
            var txs = src.AddrTxs(lang, a, from)
            txs.Slot, txs.From = addressSlot, to
            return render(lang, "txrows", txs)
        })
    }))
    mux.HandleFunc("/watches", requireInitData(token, func(w http.ResponseWriter, r *http.Request) {
        var b = render(language(r), "watches", src.Watches(chatOf(r.Header.Get("X-Telegram-Init-Data"))))
        if b == nil {
            http.Error(w, "internal server error", http.StatusInternalServerError)
            return
        }
        w.Header().Set("Content-Type", "text/html; charset=utf-8")
        w.Write(b)
    }))
    mux.HandleFunc("/watch", requireInitData(token, func(w http.ResponseWriter, r *http.Request) {
        var kind = r.URL.Query().Get("kind")
        var id = strings.TrimSpace(r.URL.Query().Get("id"))
        if kind == "" { kind = r.PostFormValue("kind") }
        if id == "" { id = strings.TrimSpace(r.PostFormValue("id")) }
        if !watchable(kind) || id == "" {
            http.Error(w, "nothing to watch", http.StatusBadRequest)
            return
        }
        var chat = chatOf(r.Header.Get("X-Telegram-Init-Data"))
        var btn = watchButton{Kind: kind, Id: id}
        if r.Method == http.MethodPost {
            var on, serr = src.SetWatch(chat, kind, id, r.URL.Query().Get("on") == "1")
            if serr != nil {
                logging.Err("mini app: set watch %s: %v", id, serr)
                btn.Error = true
            }
            btn.On = on
            var events = map[string]any{"watchtab": ""}
            if on && !btn.Error { events["askalias"] = map[string]string{"kind": kind, "id": id} }
            w.Header().Set("HX-Trigger", trigger(events))
        } else {
            btn.On = src.Watching(chat, kind, id)
        }
        var b = render(language(r), "watchbtn", btn)
        if b == nil {
            http.Error(w, "internal server error", http.StatusInternalServerError)
            return
        }
        w.Header().Set("Content-Type", "text/html; charset=utf-8")
        w.Write(b)
    }))
    mux.HandleFunc("/alias", requireInitData(token, func(w http.ResponseWriter, r *http.Request) {
        if r.Method != http.MethodPost {
            http.Error(w, "post an alias", http.StatusMethodNotAllowed)
            return
        }
        var kind = r.PostFormValue("kind")
        var id = strings.TrimSpace(r.PostFormValue("id"))
        if !watchable(kind) || id == "" {
            http.Error(w, "nothing to name", http.StatusBadRequest)
            return
        }
        var alias = strings.TrimSpace(r.PostFormValue("alias"))
        if len([]rune(alias)) > aliasMax { alias = string([]rune(alias)[:aliasMax]) }
        if alias == "" {
            w.WriteHeader(http.StatusNoContent)
            return
        }
        if _, err := src.SetAlias(chatOf(r.Header.Get("X-Telegram-Init-Data")), kind, id, alias); err != nil {
            logging.Err("mini app: set alias %s: %v", id, err)
            http.Error(w, "internal server error", http.StatusInternalServerError)
            return
        }
        w.Header().Set("HX-Trigger", trigger(map[string]any{"watchtab": ""}))
        w.WriteHeader(http.StatusNoContent)
    }))
    mux.HandleFunc("/search", requireInitData(token, func(w http.ResponseWriter, r *http.Request) {
        var q = strings.TrimSpace(r.URL.Query().Get("q"))
        var from = r.URL.Query().Get("from")
        if !isPanel(from) { from = "home" }
        switch {
        case q == "":
            w.WriteHeader(http.StatusNoContent)
        case app.IsTxID(q):
            http.Redirect(w, r, "tx?id="+url.QueryEscape(q)+"&from="+from, http.StatusSeeOther)
        default:
            if height, err := strconv.ParseInt(q, 10, 64); err == nil && height >= 0 {
                http.Redirect(w, r, "block?height="+strconv.FormatInt(height, 10)+"&from="+from, http.StatusSeeOther)
                return
            }
            http.Redirect(w, r, "address?a="+url.QueryEscape(q)+"&from="+from, http.StatusSeeOther)
        }
    }))
    return app.Log("mini app", mux, language)
}

// uncached renders a template without the cache.
func uncached(w http.ResponseWriter, lang, name string, data any) {
    var b = render(lang, name, data)
    if b == nil {
        http.Error(w, "internal server error", http.StatusInternalServerError)
        return
    }
    w.Header().Set("Content-Type", "text/html; charset=utf-8")
    w.Header().Set("Content-Language", lang)
    w.Write(b)
}

// requireInitData rejects requests without a currently valid signature on
// Telegram's initData: HMAC-SHA256 over its sorted fields, under a secret
// derived from the bot token. auth_date must be within initDataTTL.
func requireInitData(token string, h http.HandlerFunc) http.HandlerFunc {
    var mac = hmac.New(sha256.New, []byte("WebAppData"))
    mac.Write([]byte(token))
    var secret = mac.Sum(nil)
    return func(w http.ResponseWriter, r *http.Request) {
        var v, err = url.ParseQuery(r.Header.Get("X-Telegram-Init-Data"))
        var want = v.Get("hash")
        v.Del("hash")
        var keys = make([]string, 0, len(v))
        for k := range v { keys = append(keys, k) }
        sort.Strings(keys)
        var pairs = make([]string, 0, len(keys))
        for _, k := range keys { pairs = append(pairs, k+"="+v.Get(k)) }
        var sig = hmac.New(sha256.New, secret)
        sig.Write([]byte(strings.Join(pairs, "\n")))
        var signed = err == nil && want != "" && hmac.Equal([]byte(hex.EncodeToString(sig.Sum(nil))), []byte(want))
        var ts, terr = strconv.ParseInt(v.Get("auth_date"), 10, 64)
        if !signed || terr != nil || time.Since(time.Unix(ts, 0)) > initDataTTL {
            logging.Info("mini app: rejected %s without valid initData", r.URL.Path)
            http.Error(w, "open this from Telegram", http.StatusUnauthorized)
            return
        }
        h(w, r)
    }
}
