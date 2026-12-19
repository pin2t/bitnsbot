// Package app is what the Telegram and MAX Mini Apps share: the formatted
// chain data they render, supplied through the Source interface, and the
// events that tell them it changed (Notify, Listen).
package app

import "strings"
import "sync"
import "time"

// throttled are the events Notify announces at most once per interval.
var throttled = map[string]time.Duration{"mempool": 2 * time.Second}
var throttleMu sync.Mutex
var throttleLast = map[string]time.Time{}
var throttlePending = map[string]bool{}

// throttle reports whether event may go out now. When it may not, one is
// scheduled for the end of the interval.
func throttle(event string) bool {
    var every, ok = throttled[event]
    if !ok { return true }
    throttleMu.Lock()
    defer throttleMu.Unlock()
    if throttlePending[event] { return false }
    var wait = every - time.Since(throttleLast[event])
    if wait <= 0 {
        throttleLast[event] = time.Now()
        return true
    }
    throttlePending[event] = true
    time.AfterFunc(wait, func() {
        throttleMu.Lock()
        throttlePending[event], throttleLast[event] = false, time.Now()
        throttleMu.Unlock()
        announce(event)
    })
    return false
}

// Notify tells every listener that a card's data changed, holding the events
// in throttled to one per interval. It runs the listeners on the caller's
// goroutine.
func Notify(event string) {
    if throttle(event) { announce(event) }
}

func announce(event string) {
    listenMu.Lock()
    var heard = listeners
    listenMu.Unlock()
    for _, fn := range heard { fn(event) }
}

var listenMu sync.Mutex
var listeners []func(string)

// Listen registers fn to be called with every event Notify announces. fn must
// not block.
func Listen(fn func(event string)) {
    listenMu.Lock()
    defer listenMu.Unlock()
    listeners = append(listeners, fn)
}

// Tier is one fee estimate, formatted: the sat/vB rate and the USD cost of a
// typical transaction, empty when no price is known.
type Tier struct {
    Rate string
    USD  string
}

// Fees is the fee card's data. OK is false while the cache is cold.
type Fees struct {
    OK      bool
    Fast    Tier
    Hour    Tier
    Slow    Tier
    TxCount string
}

// Network is the Blockchain card's data, formatted. OK is false while the
// cache is cold.
type Network struct {
    OK        bool
    Coins     string
    Cap       string
    Blocks    string
    Size      string
    Nodes     string
    Txs       string
    Addresses string
}

// Change is one period's price move, formatted: a label, the signed percentage
// and its direction. Neutral marks a period with no baseline.
type Change struct {
    Label   string
    Pct     string
    Up      bool
    Neutral bool
}

// Market is the price card's data: the current rate and one Change per period.
type Market struct {
    OK      bool
    Price   string
    Changes []Change
}

// Block is one row of the Blocks tab, formatted. MinerKnown is false when the
// miner is unattributed and Miner is a placeholder.
type Block struct {
    // Height is the display form ("963 268") and Num the same height raw, for
    // links.
    Height     string
    Num        int64
    Size       string
    Txs        string
    Miner      string
    MinerKnown bool
}

// Field is one line of a details page. An empty Value marks a heading. Parts,
// when set, is the value cut into the ids it mentions and the text between
// them.
type Field struct {
    Label string
    Value string
    Parts []Part
}

// Part is one piece of a row's value: plain text, or a link to the id in Id or
// to the URL in Href.
type Part struct {
    Text string
    Id   string
    Href string
}

// FlowPart is one address on a side of a transaction's flow, with the amount
// shown under it.
type FlowPart struct {
    Text   string
    Id     string
    Amount string
}

// Info is a details page: a block, a transaction, an address or a miner. Slot
// and Back, the container it fills and where Back returns to, are set by the
// handler. OK is false when there is nothing to show.
type Info struct {
    OK    bool
    Title string
    Rows  []Field
    Slot  string
    Back  string
    // Kind and Id name what the watch button acts on, "address" or "tx" and
    // the full id. A Source sets Kind when the page is not what the URL asked
    // for.
    Kind string
    Id   string
    // Confirmed marks a transaction already in a block, whose page has no
    // watch button.
    Confirmed bool
    // Swap is the Back button's hx-swap, which may scroll the tapped row back
    // into view.
    Swap string
    // From is the panel the page was opened from, passed on by the links
    // inside it.
    From string
    // Chart is drawn under the rows of a miner page. The handler sets it.
    Chart *Chart
    // Inputs and Outputs are the two sides of a transaction page's flow.
    Inputs  []FlowPart
    Outputs []FlowPart
    // InCount and OutCount are how many inputs and outputs the transaction
    // has.
    InCount  int
    OutCount int
    // Txs is the first batch of transactions on an address page, newest first.
    Txs *Txs
}

// Chart is the bar chart under a miner's details, formatted and scaled. Name,
// Data and Period are the selection it shows.
type Chart struct {
    OK     bool
    Name   string
    // Data is "blocks" or "consumption", Period "month", "quarter" or "year".
    Data   string
    Period string
    // Value and Label are the headline above the bars: the period's figure and
    // what it covers.
    Value string
    Label string
    // Top and Mid label the two gridlines, the scale's top and its half.
    Top string
    Mid string
    Bars []Bar
}

// Bar is one bucket of a Chart. Height is a percentage of the scale's top;
// Value and Label are shown when the bar is tapped; Tick is the axis label,
// often empty.
type Bar struct {
    Height float64
    Value  string
    Label  string
    Tick   string
}

// MempoolTx is one row of the live mempool list: the transaction, its total
// output amount and when it arrived, as a unix time and as text.
type MempoolTx struct {
    Id     string
    Short  string
    Amount string
    At     int64
    Ago    string
}

// Mempool is the mempool page, or the update an open one prepends. Txs are
// arrivals newest first and Gone the listed ones mined since. Top is the last
// sequence number seen, and More says the page must replace its list. Lang and
// Back are set by the handler.
type Mempool struct {
    OK   bool
    Rows []Field
    Txs  []MempoolTx
    Gone []string
    Top  int64
    More bool
    Lang string
    Back string
}

// Blocks is one batch of the recent-block list, newest first.
type Blocks struct {
    OK   bool
    Rows []Block
    // Top is the highest height the list holds, or the height asked about when
    // the batch is empty.
    Top int64
    // Next is the lowest height in the batch, and More whether there are
    // blocks beyond it.
    Next int64
    More bool
}

// Range is the window of the block list a request wants. At most one field is
// set; all zero is the newest batch.
type Range struct {
    // Before asks for the blocks below this height.
    Before int64
    // After asks for the blocks above this height.
    After int64
    // Down asks for every block from the tip down to this height.
    Down int64
}

// Addr is one row of an address list: the shortened and full address, the
// figure the list ranks by, and the row's offset.
type Addr struct {
    Short string
    Id    string
    Value string
    Idx   int
}

// Addrs is one batch of an address list. Kind is the list it belongs to.
type Addrs struct {
    OK   bool
    Kind string
    Rows []Addr
    // Next is the offset the next batch starts at, and More whether there is
    // one.
    Next int
    More bool
}

// Tx is one transaction on an address page: when it happened, how much it
// moved, and the addresses on both sides.
type Tx struct {
    Time    string
    Amount  string
    USD     string
    Id      string
    Short   string
    Inputs  []FlowPart
    Outputs []FlowPart
    // InCount and OutCount are the transaction's whole input and output
    // counts.
    InCount  int
    OutCount int
}

// Txs is one batch of an address's transactions, newest first. Next is the
// offset of the next batch and More whether there is one. Slot and From are
// set by the handler.
type Txs struct {
    OK   bool
    Addr string
    Rows []Tx
    Next int
    More bool
    Slot string
    From string
}

// AddrRange is the window of an address list a request wants.
type AddrRange struct {
    // Kind is which list: "active", "rich" or "abandoned".
    Kind string
    // From is the offset the batch starts at.
    From int
    // Down asks for everything from the top down to this row, when Restore is
    // set.
    Down    int
    Restore bool
}

// Watch is one row of the Watches tab: the shortened and full id, and the
// alias, if any.
type Watch struct {
    Short string
    Id    string
    Alias string
}

// Watches is one user's watch list. It is per-user, so it must never be
// cached. OK is false when the lookup failed.
type Watches struct {
    OK        bool
    Addresses []Watch
    Txs       []Watch
}

// Source supplies the chain data a Mini App renders, one method per kind of
// data. Methods that render text take the reader's language.
type Source interface {
    Fees() Fees
    Network() Network
    Market(lang string) Market
    Blocks(lang string, rng Range) Blocks
    Addresses(lang string, rng AddrRange) Addrs
    BlockInfo(lang string, height int64) Info
    TxInfo(lang, txid string) Info
    AddrInfo(lang, address string) Info
    AddrTxs(lang, address string, from int) Txs
    MinerInfo(lang, name string) Info
    MinerChart(lang, name, data, period string) Chart
    Mempool(lang string, after int64) Mempool
    Watches(chat int64) Watches
    Watching(chat int64, kind, id string) bool
    SetWatch(chat int64, kind, id string, on bool) (bool, error)
    SetAlias(chat int64, kind, id, alias string) (bool, error)
}

// IsTxID reports whether hash has a txid's shape. One starting with 000000 is
// taken for a block hash.
func IsTxID(hash string) bool {
    if len(hash) != 64 { return false }
    for _, c := range hash {
        if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') { return false }
    }
    return !strings.HasPrefix(hash, "000000")
}
