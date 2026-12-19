// Package mp keeps the mempool in memory: the newest arrivals, the transaction
// count and virtual size, the flow rate, and the total output amount and fees.
package mp

import "context"
import "sync"
import "time"
import "bitnsbot/app"
import "bitnsbot/core"
import "bitnsbot/logging"
import "bitnsbot/signals"

// Kept is how many of the newest arrivals the list holds.
const Kept = 100

// goneKept bounds the log of listed transactions a block has mined.
const goneKept = 500

// minedWindow is how long after a coinbase the rawtx frames are taken to be
// the block's own transactions rather than arrivals.
var minedWindow = 3 * time.Second

// Tx is one listed arrival. Seq orders the list, and the mined log shares its
// counter.
type Tx struct {
    Seq    int64
    Txid   string
    Amount int64
    At     time.Time
}

var mu sync.Mutex
var list []Tx
var gone []Tx
var seq int64
var minedUntil time.Time

// flowWindow is the time the flow rate is averaged over.
var flowWindow = time.Minute

// The mempool's transaction count and virtual size, and the arrival times the
// flow rate is counted from, guarded by mu. statsOK says the node has been
// asked at least once; flowSince is the first arrival seen.
var count int64
var bytes int64
var statsOK bool
var arrivals []time.Time
var flowSince time.Time

// The mempool's total output amount and fees, guarded by mu.
var summaryAmount int64
var summaryFee int64
var summaryOK bool

// Record files one rawtx frame: an arrival goes on top of the list and a
// transaction just mined comes off it, and the counts and total amount move
// with it. Open pages are told.
func Record(id string, amount, vsize int64, coinbase bool) {
    if id == "" { return }
    var now = time.Now()
    var sign = int64(1)
    mu.Lock()
    if coinbase { minedUntil = now.Add(minedWindow) }
    if now.Before(minedUntil) {
        removeMined(id)
        sign = -1
        if coinbase { sign = 0 }
    } else {
        seq++
        list = append([]Tx{{Seq: seq, Txid: id, Amount: amount, At: now}}, list...)
        if len(list) > Kept { list = list[:Kept] }
        if flowSince.IsZero() { flowSince = now }
        var old = 0
        for old < len(arrivals) && now.Sub(arrivals[old]) > 2*flowWindow { old++ }
        arrivals = append(arrivals[old:], now)
    }
    count = max(0, count+sign)
    bytes = max(0, bytes+sign*vsize)
    summaryAmount = max(0, summaryAmount+sign*amount)
    mu.Unlock()
    app.Notify("mempool")
}

// removeMined takes a mined transaction off the list and logs it as gone. The
// caller holds mu.
func removeMined(id string) {
    for i, e := range list {
        if e.Txid != id { continue }
        list = append(list[:i:i], list[i+1:]...)
        seq++
        gone = append(gone, Tx{Seq: seq, Txid: id})
        if len(gone) > goneKept { gone = gone[len(gone)-goneKept:] }
        return
    }
}

// List returns the arrivals newer than after, newest first, the listed ones
// mined since, and the current counter. A negative after gives the whole list.
// more says some changes were already forgotten, so the whole list is needed.
func List(after int64) (top int64, txs []Tx, mined []string, more bool) {
    mu.Lock()
    defer mu.Unlock()
    for _, e := range list {
        if e.Seq <= after { break }
        txs = append(txs, e)
    }
    if after >= 0 {
        for _, g := range gone {
            if g.Seq > after { mined = append(mined, g.Txid) }
        }
        var full = len(list) == Kept && list[len(list)-1].Seq > after+1
        var lost = len(gone) == goneKept && gone[0].Seq > after+1
        more = full || lost
    }
    return seq, txs, mined, more
}

// Flow is the arrivals per second over the last flowWindow and the change
// against the window before, each with whether it has been watched long
// enough.
func Flow(now time.Time) (rate float64, rateOK bool, change float64, changeOK bool) {
    mu.Lock()
    defer mu.Unlock()
    var recent, before int
    for _, at := range arrivals {
        var age = now.Sub(at)
        if age <= flowWindow {
            recent++
        } else if age <= 2*flowWindow {
            before++
        }
    }
    var watched = now.Sub(flowSince)
    rate = float64(recent) / flowWindow.Seconds()
    change = rate - float64(before)/flowWindow.Seconds()
    return rate, !flowSince.IsZero() && watched >= flowWindow, change, !flowSince.IsZero() && watched >= 2*flowWindow
}

// Stats is the transaction count and virtual size, and whether they are known
// yet.
func Stats() (txs, size int64, ok bool) {
    mu.Lock()
    defer mu.Unlock()
    return count, bytes, statsOK
}

// Summary is the total output amount and fees, and whether they are known yet.
func Summary() (amount, fee int64, ok bool) {
    mu.Lock()
    defer mu.Unlock()
    return summaryAmount, summaryFee, summaryOK
}

// SetSummary replaces the totals.
func SetSummary(amount, fee int64, ok bool) {
    mu.Lock()
    summaryAmount, summaryFee, summaryOK = amount, fee, ok
    mu.Unlock()
}

// Start refreshes the counts from the node at once, every ten minutes, and
// after every block once its own transactions have gone by.
func Start() {
    if !core.Enabled() { return }
    go func() {
        var wake = signals.Subscribe(signals.Block)
        Refresh()
        var t = time.NewTicker(10 * time.Minute)
        defer t.Stop()
        for {
            select {
            case <-t.C:
            case <-wake:
                mu.Lock()
                var wait = time.Until(minedUntil)
                mu.Unlock()
                time.Sleep(wait)
            }
            Refresh()
        }
    }()
}

// Refresh replaces the counts with the node's and tells open pages.
func Refresh() {
    var ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
    var info, err = core.GetMempoolInfo(ctx)
    cancel()
    if err != nil {
        logging.Warn("mempool stats: %v", err)
        return
    }
    mu.Lock()
    count, bytes, statsOK = info.Size, info.Bytes, true
    mu.Unlock()
    app.Notify("mempool")
}

// SeedFlow sets the arrivals the flow rate is counted from, for tests.
func SeedFlow(since time.Time, at []time.Time) {
    mu.Lock()
    flowSince, arrivals = since, at
    mu.Unlock()
}

// Reset forgets everything, for tests.
func Reset() {
    mu.Lock()
    list, gone, seq, minedUntil = nil, nil, 0, time.Time{}
    count, bytes, statsOK = 0, 0, false
    arrivals, flowSince = nil, time.Time{}
    summaryAmount, summaryFee, summaryOK = 0, 0, false
    mu.Unlock()
}
