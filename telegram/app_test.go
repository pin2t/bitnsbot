package telegram

import "context"
import "html"
import "crypto/hmac"
import "crypto/sha256"
import "encoding/hex"
import "encoding/json"
import "fmt"
import "net"
import "net/http"
import "net/http/httptest"
import "net/url"
import "sort"
import "strconv"
import "strings"
import "testing"
import "time"
import "bitnsbot/app"
import "bitnsbot/servers"

// signInitData builds a payload signed as Telegram does.
func signInitData(token string, fields map[string]string) string {
    var keys = make([]string, 0, len(fields))
    for k := range fields { keys = append(keys, k) }
    sort.Strings(keys)
    var pairs = make([]string, 0, len(keys))
    for _, k := range keys { pairs = append(pairs, k+"="+fields[k]) }
    var mac = hmac.New(sha256.New, []byte("WebAppData"))
    mac.Write([]byte(token))
    var secret = mac.Sum(nil)
    mac = hmac.New(sha256.New, secret)
    mac.Write([]byte(strings.Join(pairs, "\n")))
    var v = url.Values{}
    for k, val := range fields { v.Set(k, val) }
    v.Set("hash", hex.EncodeToString(mac.Sum(nil)))
    return v.Encode()
}

func freshInitData(token string) string {
    return signInitData(token, map[string]string{
        "auth_date": strconv.FormatInt(time.Now().Unix(), 10),
        "user":      `{"id":42,"first_name":"Pin"}`,
        "query_id":  "AAF",
    })
}

// fakeSource is an app.Source with fixed data.
type fakeSource struct {
    f app.Fees
    n app.Network
    m app.Market
    b []app.Block
    d map[int64]app.Info
    t map[string]app.Info
    a map[string]app.Info
    w map[int64]app.Watches
    // al is one ranked list per kind, already in order.
    al map[string][]app.Addr
    // at is each address's transactions, newest first.
    at map[string][]app.Tx
    // mp is the mempool page by the after it answers, -1 for the whole page.
    mp map[int64]app.Mempool
}

func (s fakeSource) options() app.Source { return s }

func (s fakeSource) Mempool(lang string, after int64) app.Mempool { return s.mp[after] }

func (s fakeSource) Fees() app.Fees       { return s.f }
func (s fakeSource) Network() app.Network { return s.n }
func (s fakeSource) Market(lang string) app.Market { return s.m }
func (s fakeSource) Blocks(lang string, rng app.Range) app.Blocks { return window(s.b, rng) }
func (s fakeSource) Addresses(lang string, rng app.AddrRange) app.Addrs { return addrWindow(s.al[rng.Kind], rng) }

func (s fakeSource) BlockInfo(lang string, height int64) app.Info {
    if d, ok := s.d[height]; ok { return d }
    return app.Info{Title: "Block " + strconv.FormatInt(height, 10)}
}

func (s fakeSource) TxInfo(lang, txid string) app.Info {
    if d, ok := s.t[txid]; ok { return d }
    return app.Info{Title: txid[:6] + "..." + txid[58:]}
}

func (s fakeSource) MinerInfo(lang, name string) app.Info {
    if name != "AntPool" { return app.Info{Title: name} }
    return app.Info{OK: true, Title: name, Rows: []app.Field{
        {Label: "Blocks mined", Value: "22 blocks"},
        {Label: "Reward", Value: "69.14 BTC"},
        {Label: "Fees", Value: "0.39 BTC"},
        {Label: "Consumption", Value: "2 GW"},
    }}
}

// MinerChart has a chart for AntPool alone.
func (s fakeSource) MinerChart(lang, name, data, period string) app.Chart {
    if name != "AntPool" { return app.Chart{Name: name, Data: data, Period: period} }
    return liveChart(name, data, period)
}

// watched is the fake's watches per chat.
var watched = map[int64]map[string]bool{}

func (s fakeSource) Watching(chat int64, kind, id string) bool { return watched[chat][id] }

func (s fakeSource) SetWatch(chat int64, kind, id string, on bool) (bool, error) {
    if watched[chat] == nil { watched[chat] = map[string]bool{} }
    if on {
        watched[chat][id] = true
    } else {
        delete(watched[chat], id)
    }
    return on, nil
}

// aliases is what SetAlias recorded.
var aliases = map[int64]map[string]string{}

func (s fakeSource) SetAlias(chat int64, kind, id, alias string) (bool, error) {
    if aliases[chat] == nil { aliases[chat] = map[string]string{} }
    aliases[chat][id] = alias
    return true, nil
}

func (s fakeSource) Watches(chat int64) app.Watches {
    if w, ok := s.w[chat]; ok { return w }
    return app.Watches{OK: true}
}

// liveWatches is two users with different watch lists.
func liveWatches() map[int64]app.Watches {
    return map[int64]app.Watches{
        42: {OK: true,
            Addresses: []app.Watch{{Short: "bc1qxy...hx0wlh", Id: liveAddress, Alias: "John"}},
            Txs:       []app.Watch{{Short: "32e43e...870b16", Id: liveTxid}}},
        99: {OK: true,
            Addresses: []app.Watch{{Short: "1A1zP1...DivfNa", Id: "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa"}}},
    }
}

func (s fakeSource) AddrInfo(lang, addr string) app.Info {
    var info app.Info
    if d, ok := s.a[addr]; ok { info = d } else { info = app.Info{Title: addr} }
    var txs = s.AddrTxs(lang, addr, 0)
    if txs.OK { info.Txs = &txs }
    return info
}

func (s fakeSource) AddrTxs(lang, addr string, from int) app.Txs {
    var all = s.at[addr]
    var out = app.Txs{Addr: addr, Next: from}
    if from >= len(all) { return out }
    var end = from + 5
    if end > len(all) { end = len(all) }
    out.Rows = append(out.Rows, all[from:end]...)
    out.Next, out.More = end, end < len(all)
    out.OK = len(out.Rows) > 0
    return out
}

// liveTx and liveAddr are the transaction and address pages. liveTxid is
// confirmed and livePendingTxid is not.
func liveTx() map[string]app.Info {
    return map[string]app.Info{
        liveTxid: {OK: true, Confirmed: true, Title: "32e43e...870b16", InCount: 1, OutCount: 2,
            Inputs:  []app.FlowPart{{Text: "bc1qxy...dayd2g", Id: liveAddress, Amount: "0.1 BTC (≈ $6,614)"}},
            Outputs: []app.FlowPart{{Text: "1A1zP1...DivfNa", Id: "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa",
                Amount: "0.0999 BTC (≈ $6,608)"},
                {Text: "bc1qxy...dayd2g", Id: liveAddress}},
            Rows: []app.Field{
                {Label: "Confirmations", Value: "412 (block #963268)", Parts: []app.Part{
                    {Text: "412 (block "}, {Text: "#963268", Id: "963268"}, {Text: ")"}}},
                {Label: "Amount", Value: "9 990 000 sats (≈ $6,614)"},
                {Label: "Fee", Value: "1 410 sats (10.0 sat/vB)"},
                {Label: "Size", Value: "223 B (141 vB)"},
            }},
        livePendingTxid: {OK: true, Title: "cafeba...febabe", Rows: []app.Field{
            {Label: "Confirmations", Value: "none (confirms in ~10-20 min)"},
        }},
    }
}

func liveAddr() map[string]app.Info {
    return map[string]app.Info{liveAddress: {OK: true, Title: "bc1qxy...dayd2g", Rows: []app.Field{
        {Label: "Type", Value: "segwit (bech32)"},
        {Label: "Balance", Value: "0.09990000 BTC"},
        {Label: "Total received", Value: "1.20000000 BTC"},
        {Label: "Total sent", Value: "1.10010000 BTC"},
        {Label: "Total flow", Value: "2.30010000 BTC"},
        {Label: "Total fees", Value: "0.00014100 BTC"},
        {Label: "Transactions", Value: "42"},
        {Label: "First tx", Value: "14 november 2023 22:13"},
        {Label: "Last tx", Value: "2 days ago"},
        {Label: "Activity period", Value: "1 year 8 months"},
    }}}
}

const liveTxid = "32e43e6f2b1c4d5a8f9e0b1c2d3e4f5a6b7c8d9e0f1a2b3c4d5e6f7a8b870b16"
const livePendingTxid = "cafebabecafebabecafebabecafebabecafebabecafebabecafebabecafebabe"
const liveAddress = "bc1qxy2kgdygjrsqtzq2n0yrf2493p83kkfjhx0wlh"

// liveAddrTxs is one address's seven transactions, newest first.
func liveAddrTxs() map[string][]app.Tx {
    var out []app.Tx
    for i := 0; i < 7; i++ {
        var tx = app.Tx{
            Time:   "2 days ago",
            Amount: "+9 990 000 sats",
            USD:    "≈ $6,614",
            Id:     liveTxid,
            Short:  "32e43e...870b16",
            InCount:  2,
            OutCount: 3,
            Inputs: []app.FlowPart{
                {Text: "1A1zP1...DivfNa", Id: "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa"},
                {Text: "bc1qxy...dayd2g", Id: liveAddress},
            },
            Outputs: []app.FlowPart{
                {Text: "bc1qxy...dayd2g", Id: liveAddress},
                {Text: "(non-standard)"},
            },
        }
        if i == 6 { tx.Amount, tx.USD = "+1.5 BTC", "≈ $99,300" }
        out = append(out, tx)
    }
    return map[string][]app.Tx{liveAddress: out}
}


// liveBlockInfo is the block page, with "Fees" and "Tx sizes" as headings.
func liveBlockInfo() map[int64]app.Info {
    return map[int64]app.Info{963268: {OK: true, Title: "Block 963 268", Rows: []app.Field{
        {Label: "Hash", Value: "0000ab...9f21cd"},
        {Label: "Time", Value: "2 hours ago"},
        {Label: "Size", Value: "1.56 MB"},
        {Label: "Transactions", Value: "4000"},
        {Label: "Miner", Value: "AntPool", Parts: []app.Part{{Text: "AntPool", Href: "miner?name=AntPool&down=963268"}}},
        {Label: "Difficulty", Value: "142.34 T"},
        {Label: "Fees"},
        {Label: "lowest", Value: "141 sats (1.0 sat/vB)"},
        {Label: "average", Value: "3 208 sats (12.4 sat/vB)"},
        {Label: "highest", Value: "91 004 sats (204.1 sat/vB)"},
        {Label: "Tx sizes"},
        {Label: "minimum", Value: "141 B"},
        {Label: "average", Value: "258 B"},
        {Label: "maximum", Value: "84 122 B"},
        {Label: "Reward", Value: "312 500 000 sats (≈ $206,881)"},
        {Label: "Reward + fees", Value: "325 118 004 sats (≈ $215,235)"},
    }}}
}

// fakeBatch and fakeMaxRows are the size of a batch and of the deepest
// restored list.
const fakeBatch = 12
const fakeMaxRows = 24

// liveBlocks is two batches of blocks, newest first, each ending with an
// unattributed one.
func liveBlocks() []app.Block {
    var all []app.Block
    for i := 0; i < 24; i++ {
        var h = int64(963268 - i)
        var row = app.Block{Height: strconv.FormatInt(h, 10), Num: h,
            Size: "1.56 MB", Txs: "4 000 txs", Miner: "AntPool", MinerKnown: true}
        if i%fakeBatch == 11 { row.Miner, row.MinerKnown = "Unknown", false }
        if i%fakeBatch == 5 { row.Miner = "SBI Crypto" }
        all = append(all, row)
    }
    return all
}

// window answers a Range out of the blocks as main does.
func window(all []app.Block, rng app.Range) app.Blocks {
    var out = app.Blocks{Top: rng.After}
    var limit = fakeBatch
    if rng.Down > 0 { limit = fakeMaxRows }
    var i = 0
    if rng.Before > 0 {
        for i < len(all) && all[i].Num >= rng.Before { i++ }
    }
    for ; i < len(all); i++ {
        if rng.After > 0 && all[i].Num <= rng.After { break }
        if len(out.Rows) == limit {
            out.More = true
            break
        }
        out.Rows = append(out.Rows, all[i])
        if rng.Down > 0 && all[i].Num <= rng.Down {
            out.More = i + 1 < len(all)
            break
        }
    }
    if len(out.Rows) > 0 { out.Top, out.Next = out.Rows[0].Num, out.Rows[len(out.Rows)-1].Num }
    out.OK = len(out.Rows) > 0
    return out
}

// fakeAddrFirst and fakeAddrPage are the address lists' batch sizes.
const fakeAddrFirst = 15
const fakeAddrPage = 10

// addrWindow answers an AddrRange out of a ranked list as main does.
func addrWindow(all []app.Addr, rng app.AddrRange) app.Addrs {
    var out = app.Addrs{Kind: rng.Kind}
    var want = fakeAddrPage
    if rng.From == 0 { want = fakeAddrFirst }
    if rng.Restore && rng.Down + 1 > want { want = rng.Down + 1 }
    if rng.From >= len(all) { return out }
    var end = rng.From + want
    if end > len(all) { end = len(all) }
    out.Rows = append(out.Rows, all[rng.From:end]...)
    out.Next, out.More = end, end < len(all)
    out.OK = len(out.Rows) > 0
    return out
}

// liveAddrs is the three ranked address lists.
func liveAddrs() map[string][]app.Addr {
    var out = map[string][]app.Addr{}
    for _, kind := range []string{"active", "rich", "abandoned"} {
        for i := 0; i < 40; i++ {
            var id = fmt.Sprintf("bc1q%s%036d", kind[:1], i)
            var value = fmt.Sprintf("%d txs", 4000 - i)
            switch kind {
            case "rich":      value = fmt.Sprintf("%d.50 BTC", 900 - i)
            case "abandoned": value = fmt.Sprintf("%d december 2013", 1 + i)
            }
            out[kind] = append(out[kind], app.Addr{Short: id[:6] + "..." + id[len(id)-6:], Id: id, Value: value, Idx: i})
        }
    }
    return out
}

func liveMarket() app.Market {
    return app.Market{OK: true, Price: "$66,202.00", Changes: []app.Change{
        {Label: "1 d", Pct: "+2.5%", Up: true},
        {Label: "1 w", Pct: "-3.1%"},
        {Label: "1 mo", Pct: "+12.4%", Up: true},
        {Label: "3 mo", Pct: "-8.7%"},
        {Label: "1 y", Pct: "+64.2%", Up: true},
        {Label: "5 y", Pct: "+512.9%", Up: true},
    }}
}

func liveNetwork() app.Network {
    return app.Network{OK: true, Coins: "20.1 M", Cap: "21 M",
        Blocks: "963 166", Size: "869 GB", Nodes: "31 751", Txs: "1.4 B", Addresses: "1.5 B"}
}

// handler returns the app's routes with empty caches. Its event streams end
// with the test.
func handler(t *testing.T, token string, src app.Source) http.Handler {
    invalidateAll()
    watched = map[int64]map[string]bool{}
    aliases = map[int64]map[string]string{}
    var closing = make(chan struct{})
    t.Cleanup(func() { close(closing) })
    return appRoutes(token, src, closing)
}

// failingSource is a source that cannot save a watch.
type failingSource struct{ fakeSource }

func (failingSource) SetWatch(chat int64, kind, id string, on bool) (bool, error) {
    return false, errFailed
}

func (s failingSource) options() app.Source { return s }

var errFailed = fmt.Errorf("store unavailable")

func post(h http.Handler, path, initData string) *httptest.ResponseRecorder {
    var r = httptest.NewRequest("POST", path, nil)
    if initData != "" { r.Header.Set("X-Telegram-Init-Data", initData) }
    var w = httptest.NewRecorder()
    h.ServeHTTP(w, r)
    return w
}

func get(h http.Handler, path, initData string) *httptest.ResponseRecorder {
    var r = httptest.NewRequest("GET", path, nil)
    if initData != "" { r.Header.Set("X-Telegram-Init-Data", initData) }
    var w = httptest.NewRecorder()
    h.ServeHTTP(w, r)
    return w
}

func liveFees() app.Fees {
    return app.Fees{OK: true, TxCount: "36 552",
        Fast: app.Tier{Rate: "12", USD: "$0.45"},
        Hour: app.Tier{Rate: "4", USD: "$0.15"},
        Slow: app.Tier{Rate: "1", USD: "$0.04"}}
}

func TestServesPage(t *testing.T) {
    var w = get(handler(t, "TESTTOKEN", fakeSource{f: liveFees()}.options()), "/", "")
    if w.Code != 200 {
        t.Fatalf("GET / = %d, want 200", w.Code)
    }
    var body = w.Body.String()
    for _, want := range []string{"telegram-web-app.js", "htmx.min.js", `hx-get="fees"`,
        "X-Telegram-Init-Data", `data-panel="home"`, `data-panel="watches"`, `id="q"`} {
        if !strings.Contains(body, want) {
            t.Errorf("page is missing %q", want)
        }
    }
}

// The page carries the rendered fees card.
func TestPageRendersFeesInline(t *testing.T) {
    var body = get(handler(t, "TESTTOKEN", fakeSource{f: liveFees()}.options()), "/", "").Body.String()
    for _, want := range []string{"<h2>Network fees</h2>", ">Fastest<", ">~ 1 hour<", ">2+ hours<",
        ">12 <", ">4 <", ">1 <", "36 552"} {
        if !strings.Contains(body, want) {
            t.Errorf("page did not render %q inline", want)
        }
    }
    var card = body[strings.Index(body, `id="fees"`):strings.Index(body, `id="network"`)]
    if strings.Contains(card, "loading…") {
        t.Error(`the fees card still ships a "loading…" placeholder; it should be rendered server-side`)
    }
}

// With no fees yet the page says so.
func TestPageRendersColdCacheInline(t *testing.T) {
    var body = get(handler(t, "TESTTOKEN", fakeSource{f: app.Fees{OK: false}}.options()), "/", "").Body.String()
    if !strings.Contains(body, "fees unavailable") {
        t.Error("cold cache should render \"fees unavailable\" into the page")
    }
    if strings.Contains(body, `class="tier"`) {
        t.Error("cold cache rendered fee tiers; there are no numbers to show")
    }
}

// The page carries the rendered Blockchain card, between the fees card and the
// search field.
func TestPageRendersNetworkInline(t *testing.T) {
    var body = get(handler(t, "TESTTOKEN", fakeSource{f: liveFees(), n: liveNetwork()}.options()), "/", "").Body.String()
    for _, want := range []string{"<h2>Blockchain</h2>", ">Coins<", ">Blocks<", ">Size<",
        ">Active nodes<", ">Transactions<", ">Active addresses<",
        "20.1 M", "/ 21 M", "963 166", "869 GB", "31 751", "1.4 B", "1.5 B"} {
        if !strings.Contains(body, want) {
            t.Errorf("page did not render %q inline", want)
        }
    }
    var fees = strings.Index(body, `id="fees"`)
    var net = strings.Index(body, `id="network"`)
    var search = strings.Index(body, `id="q"`)
    if !(fees < net && net < search) {
        t.Errorf("wrong order: fees at %d, network at %d, search at %d — network belongs between them",
            fees, net, search)
    }
}

// The page is rendered to its end.
func TestPageRendersToCompletion(t *testing.T) {
    var body = get(handler(t, "TESTTOKEN", fakeSource{f: liveFees(), n: liveNetwork()}.options()), "/", "").Body.String()
    if !strings.HasSuffix(strings.TrimSpace(body), "</html>") {
        t.Fatalf("page is truncated — a template action probably failed mid-render; tail: %q",
            body[max(0, len(body)-120):])
    }
    for _, want := range []string{"</style>", `id="q"`, `data-panel="watches"`, "</nav>", "</body>"} {
        if !strings.Contains(body, want) {
            t.Errorf("page is missing %q, so it did not render to the end", want)
        }
    }
}

// With no chain figures yet the card says so.
func TestNetworkColdCache(t *testing.T) {
    var body = get(handler(t, "TESTTOKEN", fakeSource{f: liveFees()}.options()), "/", "").Body.String()
    if !strings.Contains(body, "network stats unavailable") {
        t.Error("a cold network cache should say so in the page")
    }
    if strings.Contains(body, `class="stat"`) {
        t.Error("cold cache rendered stat cells; there are no numbers to show")
    }
}

// /network needs a signature.
func TestNetworkNeedsInitData(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{n: liveNetwork()}.options())
    if w := get(h, "/network", ""); w.Code != 401 {
        t.Errorf("unauthenticated /network = %d, want 401", w.Code)
    }
    var w = get(h, "/network", freshInitData("TESTTOKEN"))
    if w.Code != 200 || !strings.Contains(w.Body.String(), "31 751") {
        t.Errorf("signed /network = %d: %s", w.Code, w.Body.String())
    }
}

// The page carries the rendered Market card, between the Blockchain card and
// the search field.
func TestPageRendersMarketInline(t *testing.T) {
    var src = fakeSource{f: liveFees(), n: liveNetwork(), m: liveMarket()}
    var body = html.UnescapeString(get(handler(t, "TESTTOKEN", src.options()), "/", "").Body.String())
    for _, want := range []string{"<h2>Market</h2>", "$66,202.00",
        ">1 d<", ">1 w<", ">1 mo<", ">3 mo<", ">1 y<", ">5 y<",
        "+2.5%", "-3.1%", "+512.9%"} {
        if !strings.Contains(body, want) {
            t.Errorf("page did not render %q inline", want)
        }
    }
    if n := strings.Count(body, `class="chg"`); n != 6 {
        t.Errorf("rendered %d change columns, want 6", n)
    }
    var net = strings.Index(body, `id="network"`)
    var mkt = strings.Index(body, `id="market"`)
    var search = strings.Index(body, `id="q"`)
    if !(net < mkt && mkt < search) {
        t.Errorf("wrong order: network at %d, market at %d, search at %d — market belongs between them",
            net, mkt, search)
    }
}

// A rise is green, a fall is red, and a missing figure is neither.
func TestMarketColoursDirection(t *testing.T) {
    var src = fakeSource{m: app.Market{OK: true, Price: "$1.00", Changes: []app.Change{
        {Label: "1 d", Pct: "+2.5%", Up: true},
        {Label: "1 w", Pct: "-3.1%"},
        {Label: "5 y", Pct: "—", Neutral: true},
    }}}
    var body = html.UnescapeString(get(handler(t, "TESTTOKEN", src.options()), "/", "").Body.String())
    for _, want := range []string{`class="pct up">+2.5%`, `class="pct down">-3.1%`, `class="pct flat">—`} {
        if !strings.Contains(body, want) {
            t.Errorf("missing %q — direction must drive the colour", want)
        }
    }
}

// The Market card refreshes on its event and on a timer.
func TestMarketRefreshesOnSSE(t *testing.T) {
    var body = get(handler(t, "TESTTOKEN", fakeSource{m: liveMarket()}.options()), "/", "").Body.String()
    if !strings.Contains(body, `hx-trigger="sse:market, every 10m"`) {
        t.Error(`the market card must refresh on sse:market with a 10m fallback`)
    }
    var h = handler(t, "TESTTOKEN", fakeSource{m: liveMarket()}.options())
    if w := get(h, "/market", ""); w.Code != 401 {
        t.Errorf("unauthenticated /market = %d, want 401", w.Code)
    }
    var w = get(h, "/market", freshInitData("TESTTOKEN"))
    if w.Code != 200 || !strings.Contains(w.Body.String(), "$66,202.00") {
        t.Errorf("signed /market = %d: %s", w.Code, w.Body.String())
    }
}

// With no rates yet the card says so.
func TestMarketColdCache(t *testing.T) {
    var body = get(handler(t, "TESTTOKEN", fakeSource{f: liveFees()}.options()), "/", "").Body.String()
    if !strings.Contains(body, "market data unavailable") {
        t.Error("with no rates the card should say so")
    }
}

// The Blocks tab lists blocks newest first, with the sentinel below them.
func TestBlocksListRenders(t *testing.T) {
    var src = fakeSource{f: liveFees(), b: liveBlocks()}
    var body = get(handler(t, "TESTTOKEN", src.options()), "/", "").Body.String()
    if n := strings.Count(body, `class="blk"`); n != 12 {
        t.Errorf("rendered %d block rows, want 12", n)
    }
    for _, want := range []string{"963268", "1.56 MB", "4 000 txs", "AntPool"} {
        if !strings.Contains(body, want) {
            t.Errorf("block list is missing %q", want)
        }
    }
    for _, gone := range []string{"Prev &lt;", "&gt; Next", `class="pager"`} {
        if strings.Contains(body, gone) {
            t.Errorf("the pager is gone; %q should not be rendered", gone)
        }
    }
    if strings.Index(body, "963268") > strings.Index(body, "963267") {
        t.Error("blocks are not in descending order")
    }
    if strings.Contains(body, `class="go"`) {
        t.Error("the row chevron should be gone; the two link fields replace it")
    }
}

// A row's height and miner are links, except for an unattributed miner.
func TestBlockRowLinks(t *testing.T) {
    var src = fakeSource{f: liveFees(), b: liveBlocks()}
    var body = get(handler(t, "TESTTOKEN", src.options()), "/", "").Body.String()
    if n := strings.Count(body, `class="h lnk"`); n != 12 {
        t.Errorf("%d heights are links, want all 12", n)
    }
    if n := strings.Count(body, `class="mn lnk"`); n != 11 {
        t.Errorf("%d miners are links, want the 11 attributed ones", n)
    }
    if !strings.Contains(body, `<span class="mn">Unknown</span>`) {
        t.Error(`an unattributed miner must render as plain text, not a link`)
    }
    if !strings.Contains(body, "--tg-theme-link-color") {
        t.Error("links should take Telegram's link colour, not the button colour")
    }
}

// The sentinel below the rows appends the next batch, until there is none.
func TestBlocksInfiniteScroll(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{b: liveBlocks()}.options())
    var data = freshInitData("TESTTOKEN")
    var first = get(h, "/blocks", data).Body.String()
    if !strings.Contains(first, "963268") || strings.Contains(first, "963256") {
        t.Error("the list should open on the newest twelve")
    }
    if !strings.Contains(first, `hx-get="moreblocks?before=963257"`) {
        t.Errorf("no sentinel continuing below the last row: %s", first)
    }
    if !strings.Contains(first, `hx-trigger="intersect once"`) {
        t.Error(`the sentinel must load when scrolled into view ("intersect once", not "revealed" — the rows are their own scroller)`)
    }
    var next = get(h, "/moreblocks?before=963257", data).Body.String()
    if !strings.Contains(next, "963256") || strings.Contains(next, "963268") {
        t.Errorf("the next batch should hold the twelve below 963257: %s", next)
    }
    if strings.Contains(next, `id="blocklist"`) {
        t.Error("an appended batch must not carry the list container")
    }
    if strings.Contains(next, "moreblocks?before=") {
        t.Error("the sentinel should be gone once the list is exhausted")
    }
}

// An invalid height gives the newest blocks or is refused.
func TestBlocksBadHeightsAreSafe(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{b: liveBlocks()}.options())
    var data = freshInitData("TESTTOKEN")
    for _, q := range []string{"", "?down=", "?down=abc", "?down=-3", "?down=0"} {
        var w = get(h, "/blocks"+q, data)
        if w.Code != 200 || !strings.Contains(w.Body.String(), "963268") {
            t.Errorf("/blocks%s gave %d; want the newest blocks", q, w.Code)
        }
    }
    for _, p := range []string{"/moreblocks", "/moreblocks?before=abc", "/moreblocks?before=-1",
        "/newblocks", "/newblocks?after=abc", "/newblocks?after=0"} {
        if w := get(h, p, data); w.Code != 400 {
            t.Errorf("%s gave %d, want 400", p, w.Code)
        }
    }
}

// New blocks are prepended under a sentinel with the new height.
func TestNewBlocksPrepend(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{b: liveBlocks()}.options())
    var data = freshInitData("TESTTOKEN")
    var list = get(h, "/blocks", data).Body.String()
    if !strings.Contains(list, `hx-get="newblocks?after=963268"`) {
        t.Errorf("no sentinel watching for blocks above the newest: %s", list)
    }
    if !strings.Contains(list, `hx-trigger="sse:blocks, every 10m"`) {
        t.Error("the sentinel must refresh on the event, with the slow poll as a fallback")
    }
    var w = get(h, "/newblocks?after=963266", data)
    var got = w.Body.String()
    if n := strings.Count(got, `class="blk"`); n != 2 {
        t.Errorf("prepended %d rows, want the 2 new ones: %s", n, got)
    }
    if !strings.Contains(got, `hx-get="newblocks?after=963268"`) {
        t.Error("the replacement sentinel must ask about the new newest height")
    }
    if strings.Index(got, "newblocks?after=") > strings.Index(got, `class="blk"`) {
        t.Errorf("the sentinel must stay above the rows it prepends: %s", got)
    }
    if strings.Contains(got, "moreblocks?before=") {
        t.Error("a prepend must not carry a second bottom sentinel")
    }
    if rt := w.Header().Get("HX-Retarget"); rt != "" {
        t.Errorf("a prepend retargeted to %q; it replaces the sentinel in place", rt)
    }
}

// With no new blocks the sentinel keeps its height.
func TestNewBlocksWithNothingNew(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{b: liveBlocks()}.options())
    var got = get(h, "/newblocks?after=963268", freshInitData("TESTTOKEN")).Body.String()
    if strings.Contains(got, `class="blk"`) {
        t.Errorf("nothing was mined, so nothing should be prepended: %s", got)
    }
    if !strings.Contains(got, `hx-get="newblocks?after=963268"`) {
        t.Error("the sentinel must come back watching the same height")
    }
}

// More new blocks than a batch replace the whole list.
func TestNewBlocksOverflowReplacesTheList(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{b: liveBlocks()}.options())
    var w = get(h, "/newblocks?after=963250", freshInitData("TESTTOKEN"))
    if rt := w.Header().Get("HX-Retarget"); rt != "#blocklist" {
        t.Errorf("HX-Retarget = %q, want #blocklist — a partial prepend would leave a hole", rt)
    }
    var got = w.Body.String()
    if !strings.Contains(got, `id="blocklist"`) {
        t.Errorf("the whole list should come back, not a fragment: %s", got)
    }
    if !strings.Contains(got, "963268") {
        t.Error("the replacement list should start at the newest block")
    }
}

// /blocks needs a signature.
func TestBlocksNeedsInitData(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{b: liveBlocks()}.options())
    for _, p := range []string{"/blocks", "/moreblocks?before=963257", "/newblocks?after=963268"} {
        if w := get(h, p, ""); w.Code != 401 {
            t.Errorf("unauthenticated %s = %d, want 401", p, w.Code)
        }
    }
}

// An empty list says so and keeps refreshing.
func TestBlocksEmptyCache(t *testing.T) {
    var body = get(handler(t, "TESTTOKEN", fakeSource{f: liveFees()}.options()), "/", "").Body.String()
    if !strings.Contains(body, "no blocks cached yet") {
        t.Error("with no cached blocks the tab should say so")
    }
    var empty = body[strings.Index(body, "no blocks cached yet")-260:]
    if !strings.Contains(empty[:strings.Index(empty, "no blocks cached yet")], `hx-trigger="sse:blocks, every 10m"`) {
        t.Errorf("an empty list must still reload when a block arrives: %s", empty[:260])
    }
}

// The page and the refresh endpoint render the same card.
func TestInlineAndRefreshMatch(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{f: liveFees(), n: liveNetwork(), m: liveMarket()}.options())
    var page = get(h, "/", "").Body.String()
    for _, path := range []string{"/fees", "/network", "/market"} {
        var fragment = strings.TrimSpace(get(h, path, freshInitData("TESTTOKEN")).Body.String())
        if !strings.Contains(page, fragment) {
            t.Errorf("the page does not embed the exact %s fragment:\n--- fragment ---\n%s", path, fragment)
        }
    }
}

// The fees card loads through HTMX's own triggers, with a timer as a fallback
// and failures shown.
func TestFeesTriggerIsNotRacy(t *testing.T) {
    var body = get(handler(t, "TESTTOKEN", fakeSource{}.options()), "/", "").Body.String()
    if !strings.Contains(body, `hx-trigger="sse:fees, every 10m"`) {
        t.Error(`the fees card must refresh on sse:fees, with a slow poll as a fallback`)
    }
    if strings.Contains(body, `hx-trigger="every 60s"`) {
        t.Error("the 60s poll should be gone: the server pushes now")
    }
    if !strings.Contains(body, "every 10m") {
        t.Error("no polling fallback: a silently broken SSE stream would freeze the cards")
    }
    if !strings.Contains(body, `sse-connect="events"`) {
        t.Error("nothing opens the event stream")
    }
    if strings.Contains(body, "htmx.trigger(") {
        t.Error("an inline htmx.trigger() races HTMX's DOM processing and is lost")
    }
    for _, want := range []string{"htmx:responseError", "htmx:sendError"} {
        if !strings.Contains(body, want) {
            t.Errorf("missing %s handler: a failed request would leave \"loading…\" on screen", want)
        }
    }
}

// HTMX is served from the binary.
func TestServesHtmx(t *testing.T) {
    var w = get(handler(t, "TESTTOKEN", fakeSource{}.options()), "/htmx.min.js", "")
    if w.Code != 200 {
        t.Fatalf("GET /htmx.min.js = %d, want 200", w.Code)
    }
}

func TestRejectsOtherPaths(t *testing.T) {
    var w = get(handler(t, "TESTTOKEN", fakeSource{}.options()), "/nope", "")
    if w.Code != 404 {
        t.Fatalf("GET /nope = %d, want 404", w.Code)
    }
}

// /fees needs a valid signature.
func TestFeesNeedsInitData(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{f: liveFees()}.options())
    var cases = []struct {
        name string
        data string
    }{
        {"absent", ""},
        {"garbage", "hash=deadbeef&auth_date=1"},
        {"signed with another token", freshInitData("SOMEONE-ELSES-TOKEN")},
    }
    for _, c := range cases {
        if w := get(h, "/fees", c.data); w.Code != 401 {
            t.Errorf("%s: got %d, want 401", c.name, w.Code)
        }
    }
}

// A tampered field fails the signature.
func TestFeesRejectsTamperedField(t *testing.T) {
    var v, _ = url.ParseQuery(freshInitData("TESTTOKEN"))
    v.Set("user", `{"id":999,"first_name":"Mallory"}`)
    var w = get(handler(t, "TESTTOKEN", fakeSource{f: liveFees()}.options()), "/fees", v.Encode())
    if w.Code != 401 {
        t.Fatalf("tampered user field accepted with %d, want 401", w.Code)
    }
}

// An old signature is refused.
func TestFeesRejectsStaleInitData(t *testing.T) {
    var old = signInitData("TESTTOKEN", map[string]string{
        "auth_date": strconv.FormatInt(time.Now().Add(-48*time.Hour).Unix(), 10),
        "user":      `{"id":42}`,
    })
    var h = handler(t, "TESTTOKEN", fakeSource{f: liveFees()}.options())
    if w := get(h, "/fees", old); w.Code != 401 {
        t.Fatalf("a 48h-old payload was accepted with %d; auth_date is not being checked", w.Code)
    }
    if w := get(h, "/fees", freshInitData("TESTTOKEN")); w.Code != 200 {
        t.Fatalf("a fresh payload was rejected with %d", w.Code)
    }
}

// /fees answers the three tiers as HTML.
func TestFeesRendersHTML(t *testing.T) {
    var w = get(handler(t, "TESTTOKEN", fakeSource{f: liveFees()}.options()), "/fees", freshInitData("TESTTOKEN"))
    if w.Code != 200 {
        t.Fatalf("GET /fees = %d, want 200", w.Code)
    }
    if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
        t.Errorf("Content-Type = %q, want text/html", ct)
    }
    var body = w.Body.String()
    for _, want := range []string{"<h2>Network fees</h2>", ">Fastest<", ">~ 1 hour<", ">2+ hours<",
        ">12 <", ">4 <", ">1 <", "36 552"} {
        if !strings.Contains(body, want) {
            t.Errorf("fragment is missing %q in: %s", want, body)
        }
    }
}

// With no fees yet /fees says so.
func TestFeesColdCache(t *testing.T) {
    var w = get(handler(t, "TESTTOKEN", fakeSource{f: app.Fees{OK: false}}.options()), "/fees", freshInitData("TESTTOKEN"))
    if !strings.Contains(w.Body.String(), "fees unavailable") {
        t.Fatalf("cold cache rendered %q", w.Body.String())
    }
}

// The event stream carries event names and no data.
func TestEventStreamCarriesNoData(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{f: liveFees(), n: liveNetwork()}.options())
    var r = httptest.NewRequest("GET", "/events", nil)
    var ctx, cancel = context.WithCancel(r.Context())
    r = r.WithContext(ctx)
    var w = httptest.NewRecorder()
    var done = make(chan struct{})
    go func() { h.ServeHTTP(w, r); close(done) }()
    var deadline = time.Now().Add(2 * time.Second)
    for subscribes() == 0 && time.Now().Before(deadline) {
        time.Sleep(5 * time.Millisecond)
    }
    notify("fees")
    notify("network")
    time.Sleep(150 * time.Millisecond)
    cancel()
    <-done
    var body = w.Body.String()
    if !strings.Contains(body, "event: fees\ndata: 1\n\n") {
        t.Errorf("fees event not framed correctly; got %q", body)
    }
    if !strings.Contains(body, "event: network\ndata: 1\n\n") {
        t.Errorf("network event not framed correctly; got %q", body)
    }
    for _, leak := range []string{"31 751", "1.4 B", "869 GB", "sat/vB", "<div"} {
        if strings.Contains(body, leak) {
            t.Errorf("the stream leaked %q — it must carry names only", leak)
        }
    }
    if ct := w.Header().Get("Content-Type"); ct != "text/event-stream" {
        t.Errorf("Content-Type = %q, want text/event-stream", ct)
    }
}

// A disconnected client is unsubscribed.
func TestEventStreamUnsubscribesOnDisconnect(t *testing.T) {
    var before = subscribes()
    var h = handler(t, "TESTTOKEN", fakeSource{}.options())
    var r = httptest.NewRequest("GET", "/events", nil)
    var ctx, cancel = context.WithCancel(r.Context())
    r = r.WithContext(ctx)
    var done = make(chan struct{})
    go func() { h.ServeHTTP(httptest.NewRecorder(), r); close(done) }()
    var deadline = time.Now().Add(2 * time.Second)
    for subscribes() == before && time.Now().Before(deadline) {
        time.Sleep(5 * time.Millisecond)
    }
    if subscribes() != before+1 {
        t.Fatalf("subscriber not registered: %d, want %d", subscribes(), before+1)
    }
    cancel()
    <-done
    if subscribes() != before {
        t.Fatalf("subscriber left behind after disconnect: %d, want %d", subscribes(), before)
    }
}

// notify does not block on a client that is not reading.
func TestNotifyDoesNotBlockOnSlowClient(t *testing.T) {
    var ch = subscribe()
    defer unsubscribe(ch)
    var done = make(chan struct{})
    go func() {
        for i := 0; i < 100; i++ { notify("fees") }
        close(done)
    }()
    select {
    case <-done:
    case <-time.After(2 * time.Second):
        t.Fatal("notify blocked on a client that is not reading")
    }
}

// A block height links to the details page, carrying itself for Back.
func TestBlockHeightLinksToDetails(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{b: liveBlocks(), d: liveBlockInfo()}.options())
    var list = get(h, "/blocks", freshInitData("TESTTOKEN")).Body.String()
    if !strings.Contains(list, `hx-get="block?height=963268&down=963268"`) {
        t.Error("the height does not link to its details page, carrying where the reader was")
    }
    if !strings.Contains(list, `hx-target="#blocklist" hx-swap="outerHTML"`) {
        t.Error("the link must replace the list container, not swap into it")
    }
}

// The block page has a centred title, a Back button and the block's fields.
func TestBlockDetailsRender(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{b: liveBlocks(), d: liveBlockInfo()}.options())
    var body = html.UnescapeString(get(h, "/block?height=963268&down=963257", freshInitData("TESTTOKEN")).Body.String())
    if !strings.Contains(body, "<h1>Block 963 268</h1>") {
        t.Errorf("missing the title: %s", body)
    }
    if !strings.Contains(body, `<div id="blocklist" class="blocklist det">`) {
        t.Error("the block page must replace the list container, so the Blocks tab stays selected")
    }
    for _, want := range []string{">Hash<", ">Miner<", ">Difficulty<", ">Reward + fees<",
        "0000ab...9f21cd", "AntPool", "142.34 T", "325 118 004 sats"} {
        if !strings.Contains(body, want) {
            t.Errorf("details page is missing %q", want)
        }
    }
    var head = body[strings.Index(body, `class="head"`):strings.Index(body, `class="fields"`)]
    if !strings.Contains(head, "< Back") {
        t.Errorf("no Back button on the title row: %s", head)
    }
    if !strings.Contains(head, `hx-get="blocks?down=963257&to=blocks"`) {
        t.Errorf("Back returns to the wrong place: %s", head)
    }
    if !strings.Contains(head, `hx-swap="outerHTML show:#blk963257:top"`) {
        t.Errorf("Back does not restore the reader's position: %s", head)
    }
    if strings.Index(head, "< Back") > strings.Index(head, "<h1>") {
        t.Errorf("Back should come before the title: %s", head)
    }
    if !strings.Contains(head, `class="ghost"`) {
        t.Errorf("the title needs a hidden button opposite Back to stay centred: %s", head)
    }
}

// The block page links its miner to the miner page.
func TestBlockDetailsLinkMiner(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{d: liveBlockInfo()}.options())
    var body = html.UnescapeString(get(h, "/block?height=963268", freshInitData("TESTTOKEN")).Body.String())
    if !strings.Contains(body, `hx-get="miner?name=AntPool&down=963268"`) {
        t.Errorf("the block page's miner does not link to its page:\n%s", body)
    }
}

// A field with no value is rendered as a heading.
func TestBlockDetailsMarksHeadings(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{d: liveBlockInfo()}.options())
    var body = get(h, "/block?height=963268", freshInitData("TESTTOKEN")).Body.String()
    if n := strings.Count(body, `class="f hd"`); n != 2 {
        t.Errorf("%d headings, want 2 (Fees and Tx sizes)", n)
    }
    if !strings.Contains(body, `class="f hd"><span class="lbl">Fees</span>`) {
        t.Error("Fees should be a heading")
    }
    if !strings.Contains(body, `class="f"><span class="lbl">lowest</span>`) {
        t.Error("lowest should be an ordinary field")
    }
}

// An unknown height says nothing was found.
func TestBlockDetailsNotFound(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{d: liveBlockInfo()}.options())
    var body = get(h, "/block?height=99999999", freshInitData("TESTTOKEN")).Body.String()
    if !strings.Contains(body, "nothing found") {
        t.Errorf("an unknown height should say so: %s", body)
    }
    if !strings.Contains(body, "<h1>Block 99999999</h1>") {
        t.Error("the title should still name the height that was asked for")
    }
    if strings.Contains(body, `class="fields"`) {
        t.Error("nothing to show, so there should be no field list")
    }
}

// An invalid height is refused.
func TestBlockDetailsRejectsBadHeight(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{d: liveBlockInfo()}.options())
    for _, q := range []string{"", "?height=", "?height=abc", "?height=-4"} {
        if w := get(h, "/block"+q, freshInitData("TESTTOKEN")); w.Code != 400 {
            t.Errorf("/block%s = %d, want 400", q, w.Code)
        }
    }
}

// Searching for a height opens the block on the Blocks tab.
func TestSearchOpensBlock(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{b: liveBlocks(), d: liveBlockInfo()}.options())
    var w = get(h, "/search?q=963268", freshInitData("TESTTOKEN"))
    if w.Code != http.StatusSeeOther {
        t.Fatalf("/search = %d, want a redirect to the block page", w.Code)
    }
    if loc := w.Header().Get("Location"); loc != "/block?height=963268&from=home" {
        t.Errorf("Location = %q, want /block?height=963268&from=home", loc)
    }
    if trig := get(h, "/block?height=963268", freshInitData("TESTTOKEN")).Header().Get("HX-Trigger"); trig != `{"showtab":"blocks"}` {
        t.Errorf("HX-Trigger = %q; without it a search from Home leaves the Home tab showing", trig)
    }
}

// Spaces around a query are ignored.
func TestSearchTrimsQuery(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{d: liveBlockInfo()}.options())
    var w = get(h, "/search?q=%20963268%20", freshInitData("TESTTOKEN"))
    if w.Header().Get("Location") != "/block?height=963268&from=home" {
        t.Errorf("a padded height did not resolve: %d %q", w.Code, w.Header().Get("Location"))
    }
}

// An empty query answers 204.
func TestSearchIgnoresEmptyQuery(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{d: liveBlockInfo()}.options())
    var w = get(h, "/search?q=", freshInitData("TESTTOKEN"))
    if w.Code != http.StatusNoContent {
        t.Errorf("an empty search = %d, want 204 so HTMX leaves the page alone", w.Code)
    }
    if w.Body.Len() != 0 {
        t.Error("an empty search returned a body; HTMX would swap it in")
    }
}

// A query is a 64-hex id, else a height, else an address.
func TestSearchClassifiesQuery(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{}.options())
    var cases = []struct{ q, want string }{
        {liveTxid, "tx?id=" + liveTxid + "&from=home"},
        {strings.Repeat("0", 64), "block?height=0&from=home"},
        {"963268", "block?height=963268&from=home"},
        {liveAddress, "address?a=" + liveAddress + "&from=home"},
        {"not a block", "address?a=not+a+block&from=home"},
    }
    for _, c := range cases {
        var w = get(h, "/search?q="+url.QueryEscape(c.q), freshInitData("TESTTOKEN"))
        if w.Code != http.StatusSeeOther {
            t.Errorf("/search?q=%q = %d, want a redirect", c.q, w.Code)
        }
        if loc := w.Header().Get("Location"); loc != "/"+c.want {
            t.Errorf("/search?q=%q went to %q, want /%s", c.q, loc, c.want)
        }
    }
}

// The transaction page opens on the Blocks tab, with its fields and its inputs
// and outputs side by side.
func TestTxDetailsRender(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{b: liveBlocks(), t: liveTx()}.options())
    var body = get(h, "/tx?id="+liveTxid, freshInitData("TESTTOKEN")).Body.String()
    if !strings.Contains(body, `<h1>32e43e...870b16<button class="copybtn"`) {
        t.Errorf("missing the short-txid title with its copy icon: %s", body)
    }
    if !strings.Contains(body, `data-copy="`+liveTxid+`"`) {
        t.Errorf("the copy icon must carry the full txid: %s", body)
    }
    if strings.Contains(body, "watch?kind=") {
        t.Errorf("a confirmed transaction has nothing left to watch: %s", body)
    }
    if !strings.Contains(body, `<div id="blocklist" class="blocklist det">`) {
        t.Error("a transaction belongs in the Blocks tab's container")
    }
    if rt := get(h, "/tx?id="+liveTxid, freshInitData("TESTTOKEN")).Header().Get("HX-Retarget"); rt != "#blocklist" {
        t.Errorf("HX-Retarget = %q, want #blocklist", rt)
    }
    for _, want := range []string{">Confirmations<", ">Amount<", ">Fee<", ">Size<",
        "412 (block ", ">#963268<", "9 990 000 sats"} {
        if !strings.Contains(body, want) {
            t.Errorf("transaction page is missing %q", want)
        }
    }
    if strings.Contains(body, ">Inputs<") || strings.Contains(body, ">Outputs<") {
        t.Error("inputs and outputs should be a flow under the fields, not two more rows")
    }
    for _, want := range []string{
        `<div class="flow">`, `<div class="tcflow">`,
        `<div class="tcside tcins">`, `<div class="tcside tcout">`,
        `<span class="tcarrow">→</span>`,
        `<span class="tchd tcins">1 in</span><span></span><span class="tchd tcout">2 out</span>`,
        `hx-get="search?q=bc1qxy2kgdygjrsqtzq2n0yrf2493p83kkfjhx0wlh&from=blocks"`,
        `hx-get="search?q=1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa&from=blocks"`,
        `<span class="lnk" hx-get="search?q=bc1qxy2kgdygjrsqtzq2n0yrf2493p83kkfjhx0wlh&from=blocks" hx-target="#blocklist" hx-swap="outerHTML">bc1qxy...dayd2g</span>`,
        `<span class="lnk" hx-get="search?q=1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa&from=blocks" hx-target="#blocklist" hx-swap="outerHTML">1A1zP1...DivfNa</span>`,
        `<span class="tcentry">`,
        `<span class="tcamt">0.1 BTC (≈ $6,614)</span>`,
        `<span class="tcamt">0.0999 BTC (≈ $6,608)</span>`} {
        if !strings.Contains(body, want) {
            t.Errorf("transaction page's flow is missing %q", want)
        }
    }
    var head = body[strings.Index(body, `class="head"`):strings.Index(body, `class="fields"`)]
    if !strings.Contains(head, `hx-get="blocks?to=blocks"`) {
        t.Errorf("Back should return to the block list: %s", head)
    }
    if strings.Index(head, "&lt; Back") > strings.Index(head, "<h1>") {
        t.Errorf("Back should come before the title: %s", head)
    }
}

// The input and output layout is not limited to transaction cards.
func TestTxFlowSharesCardLayout(t *testing.T) {
    var body = get(handler(t, "TESTTOKEN", fakeSource{f: liveFees()}.options()), "/", "").Body.String()
    for _, want := range []string{
        `.tcflow { display: grid`,
        `.tcside { display: flex`,
        `.tcins { text-align: left; }`,
        `.tcout { text-align: right; }`,
        `.tcarrow { align-self: center;`,
        `.tcentry { display: flex; flex-direction: column; gap: 1px; }`,
        `.tcamt { font-size: 0.75rem; }`,
        `.det .flow .lnk { color: var(--link); cursor: pointer; }`,
    } {
        if !strings.Contains(body, want) {
            t.Errorf("the shell page is missing the shared flow rule %q", want)
        }
    }
}

// The address page opens on the Addresses tab.
func TestAddressDetailsRender(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{a: liveAddr()}.options())
    var w = get(h, "/address?a="+liveAddress, freshInitData("TESTTOKEN"))
    var body = w.Body.String()
    if !strings.Contains(body, `<h1>bc1qxy...dayd2g<button class="copybtn"`) {
        t.Errorf("missing the short-address title with its copy icon: %s", body)
    }
    if !strings.Contains(body, `data-copy="`+liveAddress+`"`) {
        t.Errorf("the copy icon must carry the full address: %s", body)
    }
    if !strings.Contains(body, `<div id="addrpanel" class="blocklist det">`) {
        t.Error("an address belongs in the Addresses tab's container, not the block list")
    }
    if trig := w.Header().Get("HX-Trigger"); trig != `{"showtab":"addresses"}` {
        t.Errorf("HX-Trigger = %q; a searched address must move the reader to Addresses", trig)
    }
    if rt := w.Header().Get("HX-Retarget"); rt != "#addrpanel" {
        t.Errorf("HX-Retarget = %q; without it the address page lands in the Blocks tab", rt)
    }
    for _, want := range []string{">Type<", ">Balance<", ">Total received<", ">Total fees<",
        ">Activity period<", "segwit (bech32)", "0.09990000 BTC"} {
        if !strings.Contains(body, want) {
            t.Errorf("address page is missing %q", want)
        }
    }
    var head = body[strings.Index(body, `class="head"`):strings.Index(body, `class="fields"`)]
    if !strings.Contains(head, `hx-get="addresses?kind=rich&amp;to=addresses"`) {
        t.Errorf("Back should return to the Addresses tab: %s", head)
    }
}

// The address page lists its transactions with their dates, amounts and both
// sides linked.
func TestAddressDetailsShowsTxViews(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{a: liveAddr(), at: liveAddrTxs()}.options())
    var body = get(h, "/address?a="+liveAddress, freshInitData("TESTTOKEN")).Body.String()
    if !strings.Contains(body, `<div class="scroll">`) {
        t.Error("an address page should scroll as one, not per section")
    }
    if !strings.Contains(body, `<div class="txlist">`) {
        t.Error("an address page should carry its transaction list")
    }
    for _, want := range []string{`<span class="tctime">2 days ago</span>`,
        `<span class="tcid lnk" hx-get="tx?id=` + liveTxid + `&from=addresses" hx-target="#addrpanel" hx-swap="outerHTML">32e43e...870b16</span>`,
        `<span class="tamt">&#43;9 990 000 sats</span>`, `<span class="tusd">≈ $6,614</span>`,
        `<span class="tccount"><span>2</span><span class="tcarrow">→</span><span>3</span><span class="tcnl">in</span><span></span><span class="tcnl">out</span></span>`,
        `hx-get="search?q=1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa&from=addresses"`,
        `hx-get="search?q=bc1qxy2kgdygjrsqtzq2n0yrf2493p83kkfjhx0wlh&from=addresses"`,
        `<span>(non-standard)</span>`,
        `hx-get="moreaddrtxs?a=bc1qxy2kgdygjrsqtzq2n0yrf2493p83kkfjhx0wlh&from=5&origin=addresses"`} {
        if !strings.Contains(body, want) {
            t.Errorf("transaction views are missing %q", want)
        }
    }
    if strings.Contains(body, "tcentry") || strings.Contains(body, "tcamt") || strings.Contains(body, "tcusd") {
        t.Error("a transaction card shows only addresses in its flow; the per-address amount lines belong to the transaction details page")
    }
    if n := strings.Count(body, `class="txcard"`); n != 5 {
        t.Errorf("first batch = %d cards, want 5", n)
    }
    if !strings.Contains(body, `<h1>bc1qxy...dayd2g<button class="copybtn"`) {
        t.Error("the address title must still be there")
    }
}

// The fields and the transactions share one scroller.
func TestAddressPageScrollerHoldsFieldsAndTxs(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{a: liveAddr(), at: liveAddrTxs()}.options())
    var body = get(h, "/address?a="+liveAddress, freshInitData("TESTTOKEN")).Body.String()
    var scroll = strings.Index(body, `<div class="scroll">`)
    var fields = strings.Index(body, `class="fields"`)
    var txs = strings.Index(body, `class="txlist"`)
    if scroll < 0 || fields < 0 || txs < 0 {
        t.Fatal("the page is missing its scroller, fields or transaction list")
    }
    if !(scroll < fields && fields < txs) {
        t.Errorf("fields and transactions should sit inside the page's one scroller: %d, %d, %d", scroll, fields, txs)
    }
}

// The sentinel below the transactions appends the next batch, and an offset of
// zero is refused.
func TestAddressTxViewsInfiniteScroll(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{a: liveAddr(), at: liveAddrTxs()}.options())
    var data = freshInitData("TESTTOKEN")
    for _, p := range []string{"/moreaddrtxs?a=" + liveAddress + "&from=0",
        "/moreaddrtxs?a=" + liveAddress, "/moreaddrtxs?from=5", "/moreaddrtxs?a=&from=5"} {
        if w := get(h, p, data); w.Code != 400 {
            t.Errorf("%s = %d, want 400", p, w.Code)
        }
    }
    var body = get(h, "/moreaddrtxs?a="+liveAddress+"&from=5", data).Body.String()
    if n := strings.Count(body, `class="txcard"`); n != 2 {
        t.Errorf("second batch = %d cards, want 2", n)
    }
    if !strings.Contains(body, `&#43;1.5 BTC`) {
        t.Error("the last of seven views should be in the second batch")
    }
    if strings.Contains(body, "moreaddrtxs") {
        t.Error("nothing after the seventh view, so there should be no sentinel")
    }
}

// Transaction batches need a signature.
func TestAddressTxViewsNeedInitData(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{at: liveAddrTxs()}.options())
    if w := get(h, "/moreaddrtxs?a="+liveAddress+"&from=5", ""); w.Code != 401 {
        t.Errorf("unauthenticated transaction batch = %d, want 401", w.Code)
    }
}

// Back from an address restores the Addresses tab.
func TestAddressesBackTarget(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{al: liveAddrs()}.options())
    var w = get(h, "/addresses", freshInitData("TESTTOKEN"))
    if w.Code != 200 {
        t.Fatalf("GET /addresses = %d, want 200", w.Code)
    }
    if !strings.Contains(w.Body.String(), `id="addrpanel"`) {
        t.Errorf("the fragment must carry the slot it replaces: %s", w.Body.String())
    }
    if !strings.Contains(w.Body.String(), `id="adr0"`) {
        t.Errorf("Back should restore the list itself: %s", w.Body.String())
    }
}

// Something that is not an address says so.
func TestAddressDetailsRejectsNonAddress(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{a: map[string]app.Info{
        "nonsense": {Title: "nonsense", Rows: []app.Field{{Label: "this does not look like a Bitcoin address"}}}}}.options())
    var body = get(h, "/address?a=nonsense", freshInitData("TESTTOKEN")).Body.String()
    if !strings.Contains(body, "this does not look like a Bitcoin address") {
        t.Errorf("a non-address should say so: %s", body)
    }
    if strings.Contains(body, `class="fields"`) {
        t.Error("nothing to show, so there should be no field list")
    }
}

// Invalid ids are refused.
func TestDetailsRejectBadIds(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{}.options())
    for _, p := range []string{"/tx", "/tx?id=", "/tx?id=abc", "/tx?id=" + strings.Repeat("z", 64), "/address", "/address?a="} {
        if w := get(h, p, freshInitData("TESTTOKEN")); w.Code != 400 {
            t.Errorf("%s = %d, want 400", p, w.Code)
        }
    }
}

// The block page and the search need a signature.
func TestBlockAndSearchNeedInitData(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{b: liveBlocks(), d: liveBlockInfo()}.options())
    for _, p := range []string{"/block?height=963268", "/search?q=963268"} {
        if w := get(h, p, ""); w.Code != 401 {
            t.Errorf("unauthenticated %s = %d, want 401", p, w.Code)
        }
    }
}

// The search field sends its value to /search.
func TestSearchFieldIsWired(t *testing.T) {
    var body = get(handler(t, "TESTTOKEN", fakeSource{}.options()), "/", "").Body.String()
    for _, want := range []string{`name="q"`, `hx-get="search"`,
        `hx-trigger="keyup[key=='Enter']"`, `hx-target="#blocklist"`} {
        if !strings.Contains(body, want) {
            t.Errorf("the search field is missing %q", want)
        }
    }
    if !strings.Contains(body, `document.body.addEventListener("showtab"`) {
        t.Error("nothing listens for showtab, so a search would not switch tabs")
    }
}

// The Watches tab lists the reader's addresses and transactions, linked to
// their pages.
func TestWatchesListsBoth(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{w: liveWatches()}.options())
    var body = get(h, "/watches", freshInitData("TESTTOKEN")).Body.String()
    for _, want := range []string{">Addresses<", ">Transactions<",
        ">bc1qxy...hx0wlh<", ">32e43e...870b16<", ">John<"} {
        if !strings.Contains(body, want) {
            t.Errorf("the watch list is missing %q: %s", want, body)
        }
    }
    if !strings.Contains(body, `hx-get="address?a=`+liveAddress+`&from=watches"`) {
        t.Error("a watched address must open the address page, with the full id and its origin")
    }
    if !strings.Contains(body, `hx-get="tx?id=`+liveTxid+`&from=watches"`) {
        t.Error("a watched transaction must open the transaction page, with the full id and its origin")
    }
}

// Two users get their own watch lists from the same URL.
func TestWatchesAreNotSharedBetweenUsers(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{w: liveWatches()}.options())
    var mine = signInitData("TESTTOKEN", map[string]string{
        "auth_date": strconv.FormatInt(time.Now().Unix(), 10),
        "user":      `{"id":42,"first_name":"Pin"}`})
    var theirs = signInitData("TESTTOKEN", map[string]string{
        "auth_date": strconv.FormatInt(time.Now().Unix(), 10),
        "user":      `{"id":99,"first_name":"Mallory"}`})
    var a = get(h, "/watches", mine).Body.String()
    var b = get(h, "/watches", theirs).Body.String()
    if !strings.Contains(a, "bc1qxy...hx0wlh") || strings.Contains(a, "1A1zP1...DivfNa") {
        t.Errorf("user 42 got the wrong list: %s", a)
    }
    if !strings.Contains(b, "1A1zP1...DivfNa") || strings.Contains(b, "bc1qxy...hx0wlh") {
        t.Errorf("user 99 was served user 42's watches — the list must never be cached: %s", b)
    }
    if again := get(h, "/watches", mine).Body.String(); again != a {
        t.Error("user 42's second request differed; something is caching per-URL")
    }
}

// chatOf reads the signed user id.
func TestChatOfReadsSignedUser(t *testing.T) {
    if got := chatOf(freshInitData("TESTTOKEN")); got != 42 {
        t.Errorf("chatOf = %d, want 42", got)
    }
    for _, bad := range []string{"", "user=notjson", "auth_date=1"} {
        if got := chatOf(bad); got != 0 {
            t.Errorf("chatOf(%q) = %d, want 0", bad, got)
        }
    }
}

// An empty watch list and a failed one read differently.
func TestWatchesEmptyAndFailed(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{w: map[int64]app.Watches{42: {OK: true}}}.options())
    if body := get(h, "/watches", freshInitData("TESTTOKEN")).Body.String(); !strings.Contains(body, "not watching anything yet") {
        t.Errorf("an empty list should say so: %s", body)
    }
    var broken = handler(t, "TESTTOKEN", fakeSource{w: map[int64]app.Watches{42: {OK: false}}}.options())
    if body := get(broken, "/watches", freshInitData("TESTTOKEN")).Body.String(); !strings.Contains(body, "watches unavailable") {
        t.Errorf("a failed lookup should say so, not claim an empty list: %s", body)
    }
}

// The watch list needs a signature and is not in the shell page.
func TestWatchesNeverInThePage(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{f: liveFees(), w: liveWatches()}.options())
    if w := get(h, "/watches", ""); w.Code != 401 {
        t.Errorf("unauthenticated /watches = %d, want 401", w.Code)
    }
    var body = get(h, "/", "").Body.String()
    for _, leak := range []string{"bc1qxy...hx0wlh", "32e43e...870b16", "John", liveAddress} {
        if strings.Contains(body, leak) {
            t.Errorf("the shell page carries %q — it is cached and shared by every visitor", leak)
        }
    }
    if !strings.Contains(body, `id="watchpanel"`) {
        t.Error("the page needs the empty container for the fragment to replace")
    }
}

// The page's watch panel and the returned one have the same attributes.
func TestWatchPanelWiringMatches(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{w: liveWatches()}.options())
    var page = get(h, "/", "").Body.String()
    var frag = get(h, "/watches", freshInitData("TESTTOKEN")).Body.String()
    for _, want := range []string{`hx-get="watches"`, `hx-trigger="watchtab from:body"`, `hx-swap="outerHTML"`} {
        if !strings.Contains(page, want) {
            t.Errorf("the page's container is missing %q", want)
        }
        if !strings.Contains(frag, want) {
            t.Errorf("the fragment is missing %q, so the tab would stop refreshing", want)
        }
    }
    if !strings.Contains(page, `dispatchEvent(new Event("watchtab"))`) {
        t.Error("nothing fires watchtab, so opening the tab would never fetch")
    }
    if !strings.Contains(page, "Watches are only available inside Telegram") {
        t.Error("outside Telegram the tab must say so rather than failing silently")
    }
}

// Back returns to the tab the page was opened from.
func TestBackReturnsToOrigin(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{b: liveBlocks(), d: liveBlockInfo(),
        t: liveTx(), a: liveAddr()}.options())
    var data = freshInitData("TESTTOKEN")
    var cases = []struct{ name, path, wantBack, wantTo string }{
        {"block from search", "/block?height=963268&from=home", "blocks?to=home", "home"},
        {"block from list", "/block?height=963268&down=963257", "blocks?down=963257&amp;to=blocks", "blocks"},
        {"tx from search", "/tx?id=" + liveTxid + "&from=home", "blocks?to=home", "home"},
        {"tx from watches", "/tx?id=" + liveTxid + "&from=watches", "blocks?to=watches", "watches"},
        {"address from search", "/address?a=" + liveAddress + "&from=home", "addresses?kind=rich&amp;to=home", "home"},
        {"address from watches", "/address?a=" + liveAddress + "&from=watches", "addresses?kind=rich&amp;to=watches", "watches"},
        {"miner from list", "/miner?name=AntPool&down=963260", "blocks?down=963260&amp;to=blocks", "blocks"},
    }
    for _, c := range cases {
        var body = get(h, c.path, data).Body.String()
        if !strings.Contains(body, `hx-get="`+c.wantBack+`"`) {
            var head = body[strings.Index(body, `class="head"`):]
            t.Errorf("%s: Back is not %q: %s", c.name, c.wantBack, head[:min(200, len(head))])
        }
    }
}

// The Back endpoints switch to the tab they are asked for.
func TestBackEndpointsSwitchTab(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{b: liveBlocks()}.options())
    var data = freshInitData("TESTTOKEN")
    for _, c := range []struct{ path, want string }{
        {"/blocks?to=home", `{"showtab":"home"}`},
        {"/blocks?down=963257&to=watches", `{"showtab":"watches"}`},
        {"/addresses?to=watches", `{"showtab":"watches"}`},
        {"/addresses?to=home", `{"showtab":"home"}`},
        {"/addresses", `{"showtab":"addresses"}`},
    } {
        if got := get(h, c.path, data).Header().Get("HX-Trigger"); got != c.want {
            t.Errorf("%s: HX-Trigger = %q, want %q", c.path, got, c.want)
        }
    }
}

// The block list does not switch tabs unless asked to.
func TestBlockListDoesNotHijackTheTab(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{b: liveBlocks()}.options())
    var data = freshInitData("TESTTOKEN")
    for _, p := range []string{"/blocks", "/blocks?down=963257",
        "/moreblocks?before=963257", "/newblocks?after=963266"} {
        if got := get(h, p, data).Header().Get("HX-Trigger"); got != "" {
            t.Errorf("%s set HX-Trigger %q; a refresh must not switch tabs", p, got)
        }
    }
}

// An unknown origin is ignored.
func TestOriginIsValidated(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{b: liveBlocks(), d: liveBlockInfo()}.options())
    var data = freshInitData("TESTTOKEN")
    var body = get(h, `/block?height=963268&from="},"x":{"`, data).Body.String()
    if !strings.Contains(body, `hx-get="blocks?to=blocks"`) {
        t.Error("an unknown origin should fall back to the page's own tab")
    }
    var trig = get(h, `/blocks?to="},"evil":{"`, data).Header().Get("HX-Trigger")
    if trig != "" {
        t.Errorf("an unknown tab reached the header: %q", trig)
    }
}

// A miner's name opens its page, spaces included, and an unattributed one is
// plain text.
func TestMinerLinkAndPage(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{b: liveBlocks()}.options())
    var data = freshInitData("TESTTOKEN")
    var list = get(h, "/blocks", data).Body.String()
    if !strings.Contains(list, `hx-get="miner?name=AntPool&down=963268"`) {
        t.Error("the miner name does not link to its page")
    }
    if !strings.Contains(list, `hx-get="miner?name=SBI&#43;Crypto&down=963263"`) {
        t.Errorf("a pool name with a space is not url-escaped in its link")
    }
    if !strings.Contains(list, `<span class="mn">Unknown</span>`) {
        t.Error("Unknown must not become a link")
    }
    if strings.Contains(list, `miner?name=Unknown`) {
        t.Error("Unknown was linked")
    }
}

// The miner page has the pool's name, figures and a Back button.
func TestMinerDetailsRender(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{b: liveBlocks()}.options())
    var body = get(h, "/miner?name=AntPool", freshInitData("TESTTOKEN")).Body.String()
    if !strings.Contains(body, "<h1>AntPool</h1>") {
        t.Errorf("missing the miner name as the title: %s", body)
    }
    for _, want := range []string{">Blocks mined<", ">Reward<", ">Fees<", ">Consumption<",
        "22 blocks", "69.14 BTC", "0.39 BTC", "2 GW"} {
        if !strings.Contains(body, want) {
            t.Errorf("miner page is missing %q", want)
        }
    }
    if !strings.Contains(body, `<div id="blocklist" class="blocklist det">`) {
        t.Error("the miner page belongs in the Blocks tab's container")
    }
    var head = body[strings.Index(body, `class="head"`):strings.Index(body, `class="fields"`)]
    if strings.Index(head, "&lt; Back") > strings.Index(head, "<h1>") {
        t.Errorf("Back should come before the title: %s", head)
    }
}

// An unknown pool says nothing was found.
func TestMinerDetailsUnknown(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{}.options())
    var body = get(h, "/miner?name=NoSuchPool", freshInitData("TESTTOKEN")).Body.String()
    if !strings.Contains(body, "nothing found") {
        t.Errorf("an untracked pool should say so: %s", body)
    }
    if !strings.Contains(body, "<h1>NoSuchPool</h1>") {
        t.Error("the title should still name the pool that was asked for")
    }
}

// A miner's name is read from the URL, and an empty one refused.
func TestMinerNameHandling(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{}.options())
    var data = freshInitData("TESTTOKEN")
    for _, p := range []string{"/miner", "/miner?name="} {
        if w := get(h, p, data); w.Code != 400 {
            t.Errorf("%s = %d, want 400", p, w.Code)
        }
    }
    var body = get(h, "/miner?name=SBI+Crypto", data).Body.String()
    if !strings.Contains(body, "<h1>SBI Crypto</h1>") {
        t.Errorf("a pool name with a space did not survive the URL: %s", body)
    }
}

// The address and unconfirmed transaction pages have a bell that loads its own
// state. Other pages have none.
func TestWatchButtonOnDetailsPages(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{t: liveTx(), a: liveAddr(), b: liveBlocks(), d: liveBlockInfo()}.options())
    var data = freshInitData("TESTTOKEN")
    for _, c := range []struct{ path, want string }{
        {"/address?a=" + liveAddress, `hx-get="watch?kind=address&id=` + liveAddress + `"`},
        {"/tx?id=" + livePendingTxid, `hx-get="watch?kind=tx&id=` + livePendingTxid + `"`},
    } {
        var body = get(h, c.path, data).Body.String()
        if !strings.Contains(body, c.want) {
            t.Errorf("%s does not load a watch button: %s", c.path, body[:min(400, len(body))])
        }
        if !strings.Contains(body, `hx-trigger="load"`) {
            t.Errorf("%s: the button must fetch its own state", c.path)
        }
        if strings.Contains(body, `class="bell`) {
            t.Errorf("%s rendered the button's state into the cached page", c.path)
        }
    }
    if body := get(h, "/tx?id="+liveTxid, data).Body.String(); strings.Contains(body, "watch?kind=") {
        t.Errorf("a confirmed transaction should have no watch button: %s", body[:min(400, len(body))])
    }
    for _, p := range []string{"/block?height=963268", "/miner?name=AntPool"} {
        if body := get(h, p, data).Body.String(); strings.Contains(body, "watch?kind=") {
            t.Errorf("%s should have no watch button", p)
        }
    }
}

// The bell shows whether the reader watches the page, and tapping it sets the
// state it names.
func TestWatchButtonTogglesAndReflectsState(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{a: liveAddr()}.options())
    var data = freshInitData("TESTTOKEN")
    var url = "/watch?kind=address&id=" + liveAddress
    var off = get(h, url, data).Body.String()
    if strings.Contains(off, "bell on") {
        t.Errorf("an unwatched address should render unpushed: %s", off)
    }
    if !strings.Contains(off, "&on=1") {
        t.Errorf("the unpushed button should offer to start watching: %s", off)
    }
    var on = post(h, url+"&on=1", data).Body.String()
    if !strings.Contains(on, "bell on") {
        t.Errorf("after watching, the button should be pushed: %s", on)
    }
    if !strings.Contains(on, "&on=0") {
        t.Errorf("the pushed button should offer to stop watching: %s", on)
    }
    if again := get(h, url, data).Body.String(); !strings.Contains(again, "bell on") {
        t.Errorf("the watch did not stick: %s", again)
    }
    var back = post(h, url+"&on=0", data).Body.String()
    if strings.Contains(back, "bell on") {
        t.Errorf("after unwatching, the button should be unpushed: %s", back)
    }
    if w, ok := watched[42][liveAddress]; ok && w {
        t.Error("the watch was not removed from the source")
    }
}

// The bell's state is per user and never cached.
func TestWatchButtonIsPerUser(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{a: liveAddr()}.options())
    var mine = freshInitData("TESTTOKEN")
    var theirs = signInitData("TESTTOKEN", map[string]string{
        "auth_date": strconv.FormatInt(time.Now().Unix(), 10),
        "user":      `{"id":99,"first_name":"Mallory"}`})
    var url = "/watch?kind=address&id=" + liveAddress
    post(h, url+"&on=1", mine)
    if body := get(h, url, mine).Body.String(); !strings.Contains(body, "bell on") {
        t.Errorf("user 42 should see their own watch: %s", body)
    }
    if body := get(h, url, theirs).Body.String(); strings.Contains(body, "bell on") {
        t.Errorf("user 99 was served user 42's watch state: %s", body)
    }
}

// The bell needs a signature and valid parameters.
func TestWatchButtonGuards(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{a: liveAddr()}.options())
    var data = freshInitData("TESTTOKEN")
    if w := get(h, "/watch?kind=address&id="+liveAddress, ""); w.Code != 401 {
        t.Errorf("unauthenticated /watch = %d, want 401", w.Code)
    }
    for _, p := range []string{"/watch", "/watch?kind=address", "/watch?kind=block&id=1",
        "/watch?kind=&id=x", "/watch?id=" + liveAddress} {
        if w := get(h, p, data); w.Code != 400 {
            t.Errorf("%s = %d, want 400", p, w.Code)
        }
    }
}

// The bell is hidden outside Telegram.
func TestWatchButtonHiddenOutsideTelegram(t *testing.T) {
    var body = get(handler(t, "TESTTOKEN", fakeSource{f: liveFees()}.options()), "/", "").Body.String()
    if !strings.Contains(body, `classList.add("tg")`) {
        t.Error("nothing marks the page as running inside Telegram")
    }
    if !strings.Contains(body, ".det .head .bell { display: none;") {
        t.Error("the bell must be hidden by default")
    }
    if !strings.Contains(body, "body.tg .det .head .bell { display: flex; }") {
        t.Error("the bell must only appear once initData is present")
    }
}

// A failed set shows an error on the bell.
func TestWatchButtonReportsFailure(t *testing.T) {
    var h = handler(t, "TESTTOKEN", failingSource{}.options())
    var body = post(h, "/watch?kind=address&id="+liveAddress+"&on=1", freshInitData("TESTTOKEN")).Body.String()
    if !strings.Contains(body, "bell err") {
        t.Errorf("a failed watch should show as failed: %s", body)
    }
    if strings.Contains(body, "bell on") {
        t.Errorf("a failed watch must not render as watching: %s", body)
    }
}

// Every font size but the root's is relative.
func TestFontSizesAreRelative(t *testing.T) {
    var body = get(handler(t, "TESTTOKEN", fakeSource{f: liveFees()}.options()), "/", "").Body.String()
    if n := strings.Count(body, "font-size: "); n == 0 {
        t.Fatal("no font sizes in the page at all")
    }
    for _, i := range indexesOf(body, "font-size: ") {
        var decl = body[i : i+min(60, len(body)-i)]
        var end = strings.Index(decl, ";")
        if end > 0 { decl = decl[:end] }
        if isRootRule(body[:i]) { continue }
        if !strings.Contains(decl, "rem") {
            t.Errorf("font size is not relative: %q", decl)
        }
    }
    if strings.Contains(body, "font: 17px") {
        t.Error("the body shorthand still carries a px size")
    }
}

// The root font size is larger on phones, set before the body renders.
func TestPhoneBaseFontSize(t *testing.T) {
    var body = get(handler(t, "TESTTOKEN", fakeSource{f: liveFees()}.options()), "/", "").Body.String()
    if !strings.Contains(body, "@media (max-width: 480px)") {
        t.Error("no phone-sized breakpoint, so the base size never changes")
    }
    var i = strings.Index(body, "@media (max-width: 480px)")
    var block = body[i : i+min(160, len(body)-i)]
    if !strings.Contains(block, "html.phone { font-size: 19px; }") {
        t.Errorf("the breakpoint does not raise the root: %q", block)
    }
    if !strings.Contains(body, `/^(android|android_x|ios)$/.test(tg.platform)`) {
        t.Error("nothing asks Telegram what platform it is, so a desktop gets the phone size")
    }
    if !strings.Contains(body, `classList.add("phone")`) {
        t.Error("the phone class is never set, so the breakpoint can never apply")
    }
    var script = strings.Index(body, `classList.add("phone")`)
    if script > strings.Index(body, "<body") {
        t.Error("the phone class is set after the body, which would show a visible jump")
    }
}

// The root font size is smaller on Windows, set before the body renders.
func TestWindowsBaseFontSize(t *testing.T) {
    var body = get(handler(t, "TESTTOKEN", fakeSource{f: liveFees()}.options()), "/", "").Body.String()
    var i = strings.Index(body, "@media (max-width: 480px)")
    if i < 0 { t.Fatal("no phone-sized breakpoint") }
    var block = body[i : i+min(500, len(body)-i)]
    if !strings.Contains(block, "html.windows { font-size: 15px; }") {
        t.Errorf("the breakpoint does not shrink the root on Windows: %q", block)
    }
    if !strings.Contains(body, `ua.platform === "Windows"`) {
        t.Error("nothing reads the OS from userAgentData")
    }
    if !strings.Contains(body, `/^Win/i.test(navigator.platform`) {
        t.Error("no fallback for a browser without userAgentData")
    }
    if !strings.Contains(body, `classList.add("windows")`) {
        t.Error("the windows class is never set, so the rule can never apply")
    }
    if !strings.Contains(body, `else if (windows)`) {
        t.Error("phone and windows are not exclusive; a device could take both")
    }
    if strings.Index(body, `classList.add("windows")`) > strings.Index(body, "<body") {
        t.Error("the windows class is set after the body, which would show a visible jump")
    }
}

// The search field's font is at least 16px, and the market percentages shrink
// with the width.
func TestFontSizeGuards(t *testing.T) {
    var body = get(handler(t, "TESTTOKEN", fakeSource{f: liveFees()}.options()), "/", "").Body.String()
    if !strings.Contains(body, "font-size: max(1.0625rem, 16px)") {
        t.Error("the search field has no 16px floor; a small font setting would make iOS zoom")
    }
    if !strings.Contains(body, "font-size: min(0.75rem, 3.34vw)") {
        t.Error("the market percentages are not width-capped; a large font setting overflows the row")
    }
}

// isRootRule reports whether a declaration is in a rule for the root element.
func isRootRule(before string) bool {
    var open = strings.LastIndex(before, "{")
    if open < 0 { return false }
    var selector = strings.TrimSpace(before[:open])
    if i := strings.LastIndexAny(selector, " \n"); i >= 0 { selector = selector[i+1:] }
    return selector == "html" || strings.HasPrefix(selector, "html.")
}

func indexesOf(s, sub string) []int {
    var out []int
    for i := 0; ; {
        var j = strings.Index(s[i:], sub)
        if j < 0 { return out }
        out = append(out, i+j)
        i += j + len(sub)
    }
}

// Shutdown ends open event streams instead of waiting for them.
func TestShutdownDoesNotWaitForEventStreams(t *testing.T) {
    var probe, err = net.Listen("tcp", "127.0.0.1:0")
    if err != nil { t.Fatalf("pick a port: %v", err) }
    var addr = probe.Addr().String()
    probe.Close()
    invalidateAll()
    var srv, serr = startApp(servers.Options{Listen: addr}, "TESTTOKEN", fakeSource{f: liveFees()}.options())
    if serr != nil { t.Fatalf("start: %v", serr) }
    t.Cleanup(func() { srv.Shutdown(context.Background()) })
    var before = subscribes()
    var resp *http.Response
    var deadline = time.Now().Add(5 * time.Second)
    for time.Now().Before(deadline) {
        resp, err = http.Get("http://" + addr + "/events")
        if err == nil { break }
        time.Sleep(20 * time.Millisecond)
    }
    if err != nil { t.Fatalf("open the stream: %v", err) }
    defer resp.Body.Close()
    for subscribes() == before && time.Now().Before(deadline) {
        time.Sleep(10 * time.Millisecond)
    }
    if subscribes() != before+1 {
        t.Fatal("the stream never registered, so this would not prove anything")
    }
    var ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
    defer cancel()
    var start = time.Now()
    if err := srv.Shutdown(ctx); err != nil {
        t.Fatalf("shutdown after %s: %v", time.Since(start), err)
    }
    if took := time.Since(start); took > 2*time.Second {
        t.Errorf("shutdown took %s; the stream did not let go", took)
    }
    if n := subscribes(); n != before {
        t.Errorf("%d subscribers left after shutdown, want %d", n, before)
    }
}


// postForm posts form values with the given initData.
func postForm(h http.Handler, path, initData string, form url.Values) *httptest.ResponseRecorder {
    var r = httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
    r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
    if initData != "" { r.Header.Set("X-Telegram-Init-Data", initData) }
    var w = httptest.NewRecorder()
    h.ServeHTTP(w, r)
    return w
}

// Filing a watch asks the page to open the alias dialog, and removing one does
// not.
func TestWatchAsksForAnAlias(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{a: liveAddr()}.options())
    var data = freshInitData("TESTTOKEN")
    var link = "/watch?kind=address&id=" + liveAddress
    var on = post(h, link+"&on=1", data).Header().Get("HX-Trigger")
    var events map[string]any
    if err := json.Unmarshal([]byte(on), &events); err != nil {
        t.Fatalf("HX-Trigger %q is not the JSON form: %v", on, err)
    }
    var ask, ok = events["askalias"].(map[string]any)
    if !ok {
        t.Fatalf("watching did not ask for an alias: %s", on)
    }
    if ask["kind"] != "address" || ask["id"] != liveAddress {
        t.Errorf("the dialog was asked about %v, want the address just watched", ask)
    }
    if _, ok := events["watchtab"]; !ok {
        t.Errorf("the watch list was not told to refresh: %s", on)
    }
    var off = post(h, link+"&on=0", data).Header().Get("HX-Trigger")
    if strings.Contains(off, "askalias") {
        t.Errorf("unwatching asked for an alias: %s", off)
    }
    if !strings.Contains(off, "watchtab") {
        t.Errorf("unwatching did not refresh the list: %s", off)
    }
}

// The alias dialog names a watch.
func TestSetAlias(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{a: liveAddr()}.options())
    var data = freshInitData("TESTTOKEN")
    var res = postForm(h, "/alias", data, url.Values{
        "kind": {"address"}, "id": {liveAddress}, "alias": {"John"}})
    if res.Code != http.StatusNoContent {
        t.Fatalf("status %d, want 204 — the dialog swaps nothing", res.Code)
    }
    if got := aliases[42][liveAddress]; got != "John" {
        t.Errorf("the alias reached the source as %q, want John", got)
    }
    if !strings.Contains(res.Header().Get("HX-Trigger"), "watchtab") {
        t.Errorf("the watch list was not told to refresh: %s", res.Header().Get("HX-Trigger"))
    }
}

// An empty alias leaves the watch's name alone.
func TestEmptyAliasChangesNothing(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{a: liveAddr()}.options())
    var data = freshInitData("TESTTOKEN")
    var res = postForm(h, "/alias", data, url.Values{
        "kind": {"address"}, "id": {liveAddress}, "alias": {"   "}})
    if res.Code != http.StatusNoContent {
        t.Fatalf("status %d, want 204", res.Code)
    }
    if _, set := aliases[42][liveAddress]; set {
        t.Errorf("an empty alias was written: %q", aliases[42][liveAddress])
    }
    if res.Header().Get("HX-Trigger") != "" {
        t.Errorf("nothing changed, so nothing should be refreshed: %s", res.Header().Get("HX-Trigger"))
    }
}

// A long alias is cut.
func TestLongAliasIsCut(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{a: liveAddr()}.options())
    postForm(h, "/alias", freshInitData("TESTTOKEN"), url.Values{
        "kind": {"address"}, "id": {liveAddress}, "alias": {strings.Repeat("é", 500)}})
    if got := len([]rune(aliases[42][liveAddress])); got != aliasMax {
        t.Errorf("stored %d runes, want it cut to %d", got, aliasMax)
    }
}

// /alias needs a signature.
func TestAliasNeedsInitData(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{a: liveAddr()}.options())
    var res = postForm(h, "/alias", "", url.Values{
        "kind": {"address"}, "id": {liveAddress}, "alias": {"John"}})
    if res.Code != http.StatusUnauthorized {
        t.Errorf("status %d, want 401 — an unsigned request must not rename anything", res.Code)
    }
    if len(aliases) != 0 {
        t.Errorf("an unsigned request renamed %v", aliases)
    }
}

// The dialog's Delete button removes the watch named by its form.
func TestDeleteFromTheAliasDialog(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{a: liveAddr()}.options())
    var data = freshInitData("TESTTOKEN")
    post(h, "/watch?kind=address&id="+liveAddress+"&on=1", data)
    if !watched[42][liveAddress] {
        t.Fatal("the fixture was not watching anything to delete")
    }
    var res = postForm(h, "/watch?on=0", data, url.Values{"kind": {"address"}, "id": {liveAddress}})
    if res.Code != http.StatusOK {
        t.Fatalf("status %d, want 200", res.Code)
    }
    if watched[42][liveAddress] {
        t.Error("the watch survived a delete from the dialog")
    }
    if !strings.Contains(res.Header().Get("HX-Trigger"), "watchtab") {
        t.Errorf("the list was not told to refresh: %s", res.Header().Get("HX-Trigger"))
    }
}

// Every watch row carries an edit icon with what the dialog needs.
func TestWatchRowsCarryAnEditIcon(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{w: liveWatches()}.options())
    var body = get(h, "/watches", freshInitData("TESTTOKEN")).Body.String()
    for _, want := range []string{
        `class="edit" data-kind="address" data-id="` + liveAddress + `" data-alias="John"`,
        `class="edit" data-kind="tx" data-id="` + liveTxid + `"`,
    } {
        if !strings.Contains(body, want) {
            t.Errorf("no edit icon for %s in:\n%s", want, body)
        }
    }
}


// The ids in a details row are links, and the text around them is unchanged.
func TestDetailsRowsLinkTheirIds(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{t: liveTx(), a: liveAddr(), d: liveBlockInfo()}.options())
    var data = freshInitData("TESTTOKEN")
    var body = get(h, "/tx?id="+liveTxid, data).Body.String()
    for _, want := range []string{
        `<span class="lnk" hx-get="search?q=` + liveAddress + `&from=blocks"`,
        `<span class="lnk" hx-get="search?q=1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa&from=blocks"`,
        `<span class="lnk" hx-get="search?q=963268&from=blocks"`,
    } {
        if !strings.Contains(body, want) {
            t.Errorf("no link for %s in:\n%s", want, body)
        }
    }
    for _, want := range []string{">412 (block ", ">#963268<"} {
        if !strings.Contains(body, want) {
            t.Errorf("the line was not kept intact around its ids (%s):\n%s", want, body)
        }
    }
    if !strings.Contains(body, `<span class="lnk" hx-get="search?q=1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa&from=blocks" hx-target="#blocklist" hx-swap="outerHTML">1A1zP1...DivfNa</span>`) {
        t.Errorf("the output address should be its own tappable span in the flow:\n%s", body)
    }
    if !strings.Contains(body, `<span class="val">9 990 000 sats (≈ $6,614)</span>`) {
        t.Errorf("a row with no ids should render plainly:\n%s", body)
    }
}

// A linked id carries the page's origin through /search.
func TestLinkedIdsKeepTheOrigin(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{t: liveTx(), a: liveAddr()}.options())
    var data = freshInitData("TESTTOKEN")
    var body = get(h, "/tx?id="+liveTxid+"&from=home", data).Body.String()
    if !strings.Contains(body, "&from=home") {
        t.Errorf("a page opened from Home should hand that on to its links:\n%s", body)
    }
    var res = get(h, "/search?q="+liveAddress+"&from=watches", data)
    if got := res.Header().Get("Location"); !strings.Contains(got, "from=watches") {
        t.Errorf("search redirected to %q, dropping the origin", got)
    }
    if res := get(h, "/search?q="+liveAddress+"&from=nonsense", data); !strings.Contains(res.Header().Get("Location"), "from=home") {
        t.Errorf("an unknown origin should fall back to Home: %q", res.Header().Get("Location"))
    }
}


// A block hash opened as a transaction has no bell, and an unconfirmed
// transaction has one.
func TestBlockByHashHasNoWatchButton(t *testing.T) {
    var hash = "0000000000000000000209d0dbbd5a37b0e0e0a2f8a1ba36d6f4f0e9c0b1a2f3"
    var txs = liveTx()
    txs[hash] = app.Info{OK: true, Kind: "block", Title: "Block 963 268",
        Rows: []app.Field{{Label: "Hash", Value: "000000...b1a2f3"}}}
    var src = fakeSource{t: txs, a: liveAddr()}
    var h = handler(t, "TESTTOKEN", src.options())
    var data = freshInitData("TESTTOKEN")
    var body = get(h, "/tx?id="+hash, data).Body.String()
    if !strings.Contains(body, "<h1>Block 963 268</h1>") {
        t.Fatalf("the hash should have resolved to a block page:\n%s", body)
    }
    if strings.Contains(body, `id="watchbtn"`) {
        t.Errorf("a block page carries a watch button:\n%s", body)
    }
    if strings.Contains(body, "watch?kind=") {
        t.Errorf("a block page offers to watch something:\n%s", body)
    }
    if body := get(h, "/tx?id="+livePendingTxid, data).Body.String(); !strings.Contains(body, `hx-get="watch?kind=tx&id=`+livePendingTxid+`"`) {
        t.Errorf("a transaction page lost its watch button:\n%s", body)
    }
}

// The Addresses tab opens on Rich, with the other lists offered.
func TestAddressListOpensOnRich(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{al: liveAddrs()}.options())
    var body = get(h, "/addresses", freshInitData("TESTTOKEN")).Body.String()
    if n := strings.Count(body, `class="blk" id="adr`); n != fakeAddrFirst {
        t.Errorf("first batch has %d rows, want %d", n, fakeAddrFirst)
    }
    if !strings.Contains(body, `hx-get="moreaddrs?kind=rich&from=15"`) {
        t.Errorf("the sentinel should continue at row 15: %s", body)
    }
    if !strings.Contains(body, `class="on" hx-get="addresses?kind=rich"`) {
        t.Errorf("Rich should be the lit button: %s", body)
    }
    for _, kind := range []string{"active", "abandoned"} {
        if !strings.Contains(body, `class="" hx-get="addresses?kind=`+kind+`"`) {
            t.Errorf("%s should be offered and unlit: %s", kind, body)
        }
    }
}

// Switching lists renders the whole panel again.
func TestAddressListSwitchesKind(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{al: liveAddrs()}.options())
    var data = freshInitData("TESTTOKEN")
    for _, kind := range []string{"rich", "abandoned"} {
        var w = get(h, "/addresses?kind="+kind, data)
        var body = w.Body.String()
        if !strings.Contains(body, `id="addrpanel"`) {
            t.Errorf("%s: a switch must re-render the whole panel: %s", kind, body)
        }
        if !strings.Contains(body, `class="on" hx-get="addresses?kind=`+kind+`"`) {
            t.Errorf("%s: its own button should be lit: %s", kind, body)
        }
        if !strings.Contains(body, `hx-get="moreaddrs?kind=`+kind+`&from=15"`) {
            t.Errorf("%s: the sentinel should carry the kind on: %s", kind, body)
        }
        if rt := w.Header().Get("HX-Retarget"); rt != "#addrpanel" {
            t.Errorf("%s: HX-Retarget = %q, want #addrpanel", kind, rt)
        }
    }
}

// An unknown kind gives the default list.
func TestAddressListKindIsValidated(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{al: liveAddrs()}.options())
    var body = get(h, `/addresses?kind="},"evil":{"`, freshInitData("TESTTOKEN")).Body.String()
    if !strings.Contains(body, `class="on" hx-get="addresses?kind=rich"`) {
        t.Errorf("an unknown kind should fall back to Rich: %s", body)
    }
    if strings.Contains(body, "evil") {
        t.Errorf("the raw kind reached the page: %s", body)
    }
}

// The sentinel appends rows with the next offset.
func TestAddressListAppends(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{al: liveAddrs()}.options())
    var body = get(h, "/moreaddrs?kind=rich&from=15", freshInitData("TESTTOKEN")).Body.String()
    if n := strings.Count(body, `class="blk" id="adr`); n != fakeAddrPage {
        t.Errorf("a scroll batch has %d rows, want %d", n, fakeAddrPage)
    }
    if strings.Contains(body, `id="addrpanel"`) || strings.Contains(body, `class="seg"`) {
        t.Errorf("an append must carry rows only: %s", body)
    }
    if !strings.Contains(body, `id="adr15"`) || !strings.Contains(body, `id="adr24"`) {
        t.Errorf("rows 15..24 should be the batch: %s", body)
    }
    if !strings.Contains(body, `hx-get="moreaddrs?kind=rich&from=25"`) {
        t.Errorf("the next sentinel should continue at row 25: %s", body)
    }
}

// The last batch has no sentinel.
func TestAddressListEnds(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{al: liveAddrs()}.options())
    var body = get(h, "/moreaddrs?kind=active&from=35", freshInitData("TESTTOKEN")).Body.String()
    if strings.Contains(body, "moreaddrs") {
        t.Errorf("the last batch should carry no sentinel: %s", body)
    }
    if n := strings.Count(body, `class="blk" id="adr`); n != 5 {
        t.Errorf("the last batch has %d rows, want the 5 that are left", n)
    }
}

// An offset of zero is refused.
func TestAddressListRejectsBadOffset(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{al: liveAddrs()}.options())
    for _, p := range []string{"/moreaddrs?kind=active&from=0", "/moreaddrs?kind=active",
        "/moreaddrs?kind=active&from=-3", "/moreaddrs?kind=active&from=x"} {
        if code := get(h, p, freshInitData("TESTTOKEN")).Code; code != 400 {
            t.Errorf("GET %s = %d, want 400", p, code)
        }
    }
}

// The address lists wait for no events.
func TestAddressListDoesNotWaitForEvents(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{al: liveAddrs()}.options())
    var data = freshInitData("TESTTOKEN")
    for _, p := range []string{"/addresses", "/addresses?kind=rich", "/moreaddrs?kind=active&from=15"} {
        var body = get(h, p, data).Body.String()
        if strings.Contains(body, "sse:") || strings.Contains(body, "every 10m") {
            t.Errorf("%s: the address lists must not refresh on an event: %s", p, body)
        }
    }
}

// Back from an address returns to its list, at its row.
func TestAddressRowLinksBackToItsList(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{al: liveAddrs(), a: liveAddr()}.options())
    var data = freshInitData("TESTTOKEN")
    var list = get(h, "/addresses?kind=abandoned", data).Body.String()
    if !strings.Contains(list, `hx-get="address?a=bc1qa`) {
        t.Errorf("a row should open its address: %s", list)
    }
    if !strings.Contains(list, `&kind=abandoned&down=3"`) {
        t.Errorf("a row should name its list and its own offset: %s", list)
    }
    var page = get(h, "/address?a="+liveAddress+"&kind=abandoned&down=7", data).Body.String()
    var head = page[strings.Index(page, `class="head"`):strings.Index(page, `class="fields"`)]
    if !strings.Contains(head, `hx-get="addresses?kind=abandoned&amp;down=7&amp;to=addresses"`) {
        t.Errorf("Back should restore the abandoned list down to row 7: %s", head)
    }
    if !strings.Contains(head, `hx-swap="outerHTML show:#adr7:top"`) {
        t.Errorf("Back should scroll the tapped row back into view: %s", head)
    }
}

// Row 0 is a valid row to return to.
func TestAddressListRestoresRowZero(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{al: liveAddrs(), a: liveAddr()}.options())
    var page = get(h, "/address?a="+liveAddress+"&kind=rich&down=0", freshInitData("TESTTOKEN")).Body.String()
    var head = page[strings.Index(page, `class="head"`):strings.Index(page, `class="fields"`)]
    if !strings.Contains(head, `hx-swap="outerHTML show:#adr0:top"`) {
        t.Errorf("row 0 should still be restored and scrolled to: %s", head)
    }
}

// A restored list reaches the row Back returns to.
func TestAddressListRestoresDepth(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{al: liveAddrs()}.options())
    var body = get(h, "/addresses?kind=rich&down=22", freshInitData("TESTTOKEN")).Body.String()
    if !strings.Contains(body, `id="adr22"`) {
        t.Errorf("the restored list should reach row 22: %s", body)
    }
    if n := strings.Count(body, `class="blk" id="adr`); n != 23 {
        t.Errorf("the restored list has %d rows, want 23", n)
    }
}

// The page carries the same address list the endpoint serves.
func TestAddressListIsInThePage(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{al: liveAddrs()}.options())
    var page = get(h, "/", "").Body.String()
    var fragment = strings.TrimSpace(get(h, "/addresses", freshInitData("TESTTOKEN")).Body.String())
    if !strings.Contains(page, fragment) {
        t.Errorf("the page does not embed the exact /addresses fragment:\n--- fragment ---\n%s", fragment)
    }
}

// An empty list says so and still offers the others.
func TestAddressListEmpty(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{}.options())
    var body = get(h, "/addresses?kind=rich", freshInitData("TESTTOKEN")).Body.String()
    if strings.Contains(body, `class="blk"`) {
        t.Errorf("an empty list should have no rows: %s", body)
    }
    if !strings.Contains(body, `class="on" hx-get="addresses?kind=rich"`) {
        t.Errorf("the empty list should still be the lit one: %s", body)
    }
    if !strings.Contains(body, `hx-get="addresses?kind=active"`) {
        t.Errorf("the other lists must stay reachable: %s", body)
    }
}
