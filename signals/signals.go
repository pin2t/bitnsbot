// Package signals lets one part of the bot wake another. A subscriber's
// channel holds one pending signal, and sending never blocks.
package signals

import "sync"

// Block is sent when Core announces a block.
const Block = "block"

// AddrStat is sent when the per-address statistics have moved.
const AddrStat = "addrstat"

// AddrBal is sent when the address balances have moved or caught up.
const AddrBal = "addrbal"

var mu sync.Mutex
var subs = map[string][]chan struct{}{}

// Subscribe returns a channel that receives the named signal.
func Subscribe(name string) <-chan struct{} {
    var ch = make(chan struct{}, 1)
    mu.Lock()
    subs[name] = append(subs[name], ch)
    mu.Unlock()
    return ch
}

// Send wakes everyone waiting on name. It never blocks.
func Send(name string) {
    mu.Lock()
    var chans = subs[name]
    mu.Unlock()
    for _, ch := range chans {
        select {
        case ch <- struct{}{}:
        default:
        }
    }
}

// Reset drops every subscription, for tests.
func Reset() {
    mu.Lock()
    subs = map[string][]chan struct{}{}
    mu.Unlock()
}
