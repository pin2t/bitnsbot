// Package txwatches holds the in-memory list of one-shot
// transaction-confirmation watches. A watch is either direct, from /watch
// <txid>, or derived from a watched address's transaction. Nothing is
// persisted.
package txwatches

import "sync"
import "time"

type watch struct {
    platform  string // "tg" or "max": a chat number means nothing without it
    chatID    int64
    alias     string
    watchedAt time.Time
    addr      string // "" for a direct txid watch; the watched address otherwise
    summary   Summary
}

// Summary is what the mempool notification reported about a transaction, for
// the confirmation to restate.
type Summary struct {
    Amount     int64    // satoshi — received, or for a spend what left for other addresses
    Recipients []string // where a spend went; empty for an incoming payment
    Outgoing   bool
}

var mu sync.Mutex
var pending = map[string][]watch{}

// Add registers a direct transaction watch.
func Add(txid, platform string, chatID int64, alias string) {
    addEntry(txid, watch{platform: platform, chatID: chatID, alias: alias, watchedAt: time.Now()})
}

// AddAddrConfirm registers a confirmation watch for a transaction just seen on
// a watched address.
func AddAddrConfirm(txid, platform string, chatID int64, addr, alias string, summary Summary) {
    addEntry(txid, watch{platform: platform, chatID: chatID, alias: alias, watchedAt: time.Now(), addr: addr, summary: summary})
}

// addEntry appends a watch, skipping a duplicate.
func addEntry(txid string, w watch) {
    mu.Lock()
    defer mu.Unlock()
    for _, e := range pending[txid] {
        if e.platform == w.platform && e.chatID == w.chatID && e.addr == w.addr { return }
    }
    pending[txid] = append(pending[txid], w)
}

// Remove drops this chat's direct watches of txid and returns the count.
func Remove(txid, platform string, chatID int64) int {
    mu.Lock()
    defer mu.Unlock()
    var kept []watch
    var removed int
    for _, w := range pending[txid] {
        if w.platform == platform && w.chatID == chatID && w.addr == "" { removed++ } else { kept = append(kept, w) }
    }
    if len(kept) == 0 { delete(pending, txid) } else { pending[txid] = kept }
    return removed
}

// RemoveAddrConfirms drops the pending confirmations this chat holds for addr.
func RemoveAddrConfirms(addr, platform string, chatID int64) {
    mu.Lock()
    defer mu.Unlock()
    for txid, ws := range pending {
        var kept []watch
        for _, w := range ws {
            if w.platform == platform && w.chatID == chatID && w.addr == addr { continue }
            kept = append(kept, w)
        }
        if len(kept) == len(ws) { continue }
        if len(kept) == 0 { delete(pending, txid) } else { pending[txid] = kept }
    }
}

// SetAlias renames this chat's direct watches of txid and returns the count.
func SetAlias(txid, platform string, chatID int64, alias string) int {
    mu.Lock()
    defer mu.Unlock()
    var renamed int
    for i, w := range pending[txid] {
        if w.platform == platform && w.chatID == chatID && w.addr == "" {
            pending[txid][i].alias = alias
            renamed++
        }
    }
    return renamed
}

// SetAddrAlias renames the pending confirmations this chat holds for addr.
func SetAddrAlias(addr, platform string, chatID int64, alias string) {
    mu.Lock()
    defer mu.Unlock()
    for txid, ws := range pending {
        for i, w := range ws {
            if w.platform == platform && w.chatID == chatID && w.addr == addr { pending[txid][i].alias = alias }
        }
    }
}

// Entry is a direct transaction watch.
type Entry struct {
    Txid  string
    Alias string
}

// For returns the direct transaction watches a chat holds.
func For(platform string, chatID int64) (res []Entry) {
    mu.Lock()
    defer mu.Unlock()
    for txid, ws := range pending {
        for _, w := range ws {
            if w.platform == platform && w.chatID == chatID && w.addr == "" { res = append(res, Entry{Txid: txid, Alias: w.alias}) }
        }
    }
    return res
}

// Confirmed is a watch whose transaction appeared in a block.
type Confirmed struct {
    Txid      string
    Platform  string
    ChatID    int64
    Alias     string
    Addr      string // "" for a direct watch; the watched address otherwise
    WatchedAt time.Time
    Summary   Summary // what the mempool notification reported; zero for a direct watch
}

// Any reports whether anything is being watched.
func Any() bool {
    mu.Lock()
    defer mu.Unlock()
    return len(pending) > 0
}

// Confirms removes and returns every watch whose txid is in txids.
func Confirms(txids []string) (res []Confirmed) {
    mu.Lock()
    defer mu.Unlock()
    for _, txid := range txids {
        var ws, ok = pending[txid]
        if !ok { continue }
        for _, w := range ws {
            res = append(res, Confirmed{Txid: txid, Platform: w.platform, ChatID: w.chatID, Alias: w.alias, Addr: w.addr, WatchedAt: w.watchedAt, Summary: w.summary})
        }
        delete(pending, txid)
    }
    return res
}

// Reset clears all watches.
func Reset() {
    mu.Lock()
    defer mu.Unlock()
    pending = map[string][]watch{}
}
