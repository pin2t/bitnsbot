package main

import "context"
import "time"
import "bitnsbot/blocks"
import "bitnsbot/addrbal"
import "bitnsbot/addrindex"
import "bitnsbot/addrstat"
import "bitnsbot/core"
import "bitnsbot/logging"
import "bitnsbot/miners"
import "bitnsbot/signals"

// indexUpdateInterval is the longest the indexes wait between catch-ups; a
// block notification cuts it short.
var indexUpdateInterval = 10 * time.Minute

// startIndexUpdates runs the one goroutine that keeps every chain-derived
// index current, on each block notification and every indexUpdateInterval.
func startIndexUpdates() {
    if !core.Enabled() { return }
    go func() {
        var wake = signals.Subscribe(signals.Block)
        updateIndexes()
        var t = time.NewTicker(indexUpdateInterval)
        defer t.Stop()
        for {
            select {
            case <-t.C:
            case <-wake:
            }
            updateIndexes()
        }
    }()
}

// updateIndexes fetches the tip once and brings each index up to it in order:
// blocks, miner statistics, addrindex, addrstat, addrbal. A failure stops only
// the index it happened in.
func updateIndexes() {
    var ctx, cancel = context.WithTimeout(context.Background(), 15*time.Second)
    var tip, err = core.GetBlockCount(ctx)
    cancel()
    if err != nil {
        logging.Warn("indexes: tip: %v", err)
        return
    }
    blocks.Update(tip)
    miners.Update(tip)
    if err := addrindex.Update(tip); err != nil {
        logging.Warn("addrindex: %v", err)
    }
    if err := addrstat.Update(tip); err != nil {
        logging.Warn("addrstat: %v", err)
    }
    if err := addrbal.Update(tip); err != nil {
        logging.Warn("addrbal: %v", err)
    }
}
