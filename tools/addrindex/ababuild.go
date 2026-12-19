package main

import "context"
import "fmt"
import "sync"
import "time"
import "bitnsbot/addrindex"
import "bitnsbot/core"
import "bitnsbot/logging"

// ababuild ranks the addresses that hold a balance by how long ago they last
// received or spent coins, and writes the longest silent ones to the abandoned
// table. It reads the chain as richbuild does: movements go to sharded files,
// the shards are summed, every funded script is stored, and the ranking is
// selected from that. A later run carries on from the stored height.
func ababuild(opt *options) error {
    if opt.db == "" {
        return fmt.Errorf("ababuild writes SQLite: name the database with -db")
    }
    if opt.top < 1 {
        return fmt.Errorf("-top is how many addresses to keep, so it cannot be %d", opt.top)
    }
    var store, err = openAba(opt.db)
    if err != nil { return fmt.Errorf("open %s: %w", opt.db, err) }
    defer store.close()
    var ctx, cancel = context.WithCancel(context.Background())
    defer cancel()
    if err := core.Init(opt.url, opt.user, opt.pass, opt.cookie); err != nil { return fmt.Errorf("RPC client: %w", err) }
    var tipCtx, tipCancel = context.WithTimeout(ctx, 30*time.Second)
    var count, terr = core.GetBlockCount(tipCtx)
    tipCancel()
    if terr != nil {
        return fmt.Errorf("Core RPC is unreachable at %s (%v)", opt.url, terr)
    }
    var tip = int(count)
    if opt.to > 0 && opt.to < tip { tip = opt.to }
    var chain, total = chainFacts(ctx)
    var at, built, herr = store.height("height")
    if herr != nil { return herr }
    var from = 0
    if built {
        from = at + 1
        var stored, _, merr = store.meta("hash")
        if merr != nil { return merr }
        if err := sameChain(ctx, stored, at); err != nil { return err }
    }
    if from > tip {
        return alreadyBuilt(store, opt, at, tip)
    }
    var dir = opt.tmp
    if dir == "" { dir = opt.db + ".shards" }
    var sh, serr = newTimedShards(dir, opt.shards, shardBufferKB)
    if serr != nil { return serr }
    defer sh.remove()
    fmt.Printf("Tracking balances and last movements over blocks %d..%d of %s into %s (%d shards under %s)\n",
        from, tip, chain, opt.db, opt.shards, dir)
    var started = time.Now()
    if built {
        var seeded int
        if err := store.each(func(script []byte, balance, last int64) error {
            seeded++
            return sh.putAt(string(script), balance, last)
        }); err != nil {
            return fmt.Errorf("read stored balances: %w", err)
        }
        fmt.Printf("Carried %s balances forward from block %d\n", group(int64(seeded)), at)
    }
    var last, scanErr = track(ctx, sh, opt, chain, from, tip, total, started)
    if scanErr != nil { return scanErr }
    if err := sh.flush(); err != nil { return err }
    fmt.Printf("Read blocks %d..%d in %s: %s movements, %.1f GB of shards\n",
        from, tip, took(time.Since(started)), group(sh.records), float64(sh.bytes)/1e9)
    if err := combine(store, sh, opt, tip, last); err != nil { return err }
    return rank(store, opt, tip, started)
}

// move is what one script did over a stretch of chain: how much its balance
// changed, and when it last changed.
type move struct {
    sat  int64
    last int64
}

// at folds one movement in, keeping the latest date.
func (m *move) at(sat, when int64) {
    m.sat += sat
    if when > m.last { m.last = when }
}

// track walks the blocks, buffering each one's movements and their dates and
// writing them to the shards when the buffer is full.
func track(ctx context.Context, sh *shards, opt *options,
    chain string, from, tip int, total int64, started time.Time) (string, error) {
    var buf = make(map[string]move, opt.batch)
    var reported = time.Now()
    var read int64
    var last string
    for f := range stream(ctx, from, tip, opt.fetch) {
        if f.err != nil { return "", fmt.Errorf("block %d: %w", f.height, f.err) }
        last = f.blk.Hash
        for _, m := range addrindex.Balances(f.blk) {
            var e = buf[string(m.Script)]
            e.at(m.Sat, f.blk.Time)
            buf[string(m.Script)] = e
        }
        for _, o := range voided(chain, f.height, f.blk) {
            var e = buf[string(o.Script)]
            e.sat -= o.Sat
            buf[string(o.Script)] = e
        }
        read += int64(len(f.blk.Txs))
        if len(buf) >= opt.batch {
            if err := spill(sh, buf); err != nil { return "", err }
        }
        if time.Since(reported) >= time.Minute {
            reported = time.Now()
            logging.Info("ababuild: block %d of %d, %s movements written, %.1f GB of shards, %s",
                f.height, tip, group(sh.records), float64(sh.bytes)/1e9, reading(started, read, total))
        }
    }
    return last, spill(sh, buf)
}

// spill writes the buffered movements to their shards and empties the buffer.
// A movement that nets to zero is kept for its date.
func spill(sh *shards, buf map[string]move) error {
    for script, m := range buf {
        if err := sh.putAt(script, m.sat, m.last); err != nil { return err }
    }
    clear(buf)
    return nil
}

// combine sums the shards, -sum of them at once, and writes every funded
// script to the state. A negative balance is an error.
func combine(store *abaStore, sh *shards, opt *options, tip int, hash string) error {
    var st, err = store.newState()
    if err != nil { return err }
    var started = time.Now()
    var workers = opt.sum
    if workers < 1 { workers = 1 }
    if workers > opt.shards { workers = opt.shards }
    var mu sync.Mutex
    var next, rows, negative, largest int
    var failed error
    var wg sync.WaitGroup
    for w := 0; w < workers; w++ {
        wg.Add(1)
        go func() {
            defer wg.Done()
            for {
                mu.Lock()
                if failed != nil || next >= opt.shards {
                    mu.Unlock()
                    return
                }
                var i = next
                next++
                mu.Unlock()
                var sums = map[string]move{}
                if err := sh.eachAt(i, func(script []byte, sat, when int64) error {
                    var e = sums[string(script)]
                    e.at(sat, when)
                    sums[string(script)] = e
                    return nil
                }); err != nil {
                    mu.Lock()
                    if failed == nil { failed = err }
                    mu.Unlock()
                    return
                }
                var out = make([]abaRow, 0, len(sums))
                var neg int
                for script, m := range sums {
                    if m.sat == 0 { continue }
                    if m.sat < 0 {
                        neg++
                        logging.Warn("ababuild: %s holds %d sat, which cannot happen",
                            addrindex.Address([]byte(script)), m.sat)
                        continue
                    }
                    out = append(out, abaRow{script: []byte(script), addr: addrindex.Address([]byte(script)), m: m})
                }
                var scripts = len(sums)
                sums = nil
                mu.Lock()
                negative += neg
                if scripts > largest { largest = scripts }
                for _, r := range out {
                    if err := st.add(r); err != nil {
                        if failed == nil { failed = err }
                        mu.Unlock()
                        return
                    }
                    rows++
                }
                logging.Info("ababuild: shard %d of %d summed: %s scripts, %s with a balance, %s",
                    i, opt.shards-1, group(int64(scripts)), group(int64(rows)), took(time.Since(started)))
                mu.Unlock()
                if err := sh.done(i); err != nil {
                    mu.Lock()
                    if failed == nil { failed = err }
                    mu.Unlock()
                    return
                }
            }
        }()
    }
    wg.Wait()
    if failed != nil {
        st.rollback()
        return failed
    }
    if negative > 0 {
        st.rollback()
        return fmt.Errorf("%d scripts ended below zero — the scan is wrong, refusing to store it", negative)
    }
    fmt.Printf("Summed %d shards %d at a time in %s: %s funded scripts, %s in the largest shard\n",
        opt.shards, workers, took(time.Since(started)), group(int64(rows)), group(int64(largest)))
    return st.commit(tip, hash)
}

// alreadyBuilt is the run that has nothing to scan. It rebuilds the answer
// table when it is behind the state or was built with a different -min or
// -top.
func alreadyBuilt(store *abaStore, opt *options, at, tip int) error {
    var builtAt, ok, err = store.height("abandoned")
    if err != nil { return err }
    var same, serr = sameFlags(store, opt)
    if serr != nil { return serr }
    if ok && builtAt == at && same {
        fmt.Printf("The list is already at block %d (tip %d)\n", at, tip)
        return nil
    }
    fmt.Printf("Balances stand at block %d; ranking them again\n", at)
    return rank(store, opt, at, time.Now())
}

// sameFlags reports whether the stored answer table was selected with this
// run's -min and -top.
func sameFlags(store *abaStore, opt *options) (bool, error) {
    for key, want := range map[string]string{
        "min": fmt.Sprint(opt.min),
        "top": fmt.Sprint(opt.top),
    } {
        var have, ok, err = store.meta(key)
        if err != nil { return false, err }
        if !ok || have != want { return false, nil }
    }
    return true, nil
}

// rank rebuilds the answer table from the stored state and prints a summary.
func rank(store *abaStore, opt *options, height int, started time.Time) error {
    var built = time.Now()
    var rows, err = store.shortlist(opt.min, opt.top, height)
    if err != nil { return err }
    var _, sat, oldest, newest, terr = store.totals()
    if terr != nil { return terr }
    fmt.Printf("Wrote %s addresses to abandoned in %s, holding %s sat (%.2f BTC), at block %d\n",
        group(int64(rows)), took(time.Since(built)), group(sat), float64(sat)/1e8, height)
    if rows > 0 {
        fmt.Printf("Last moved between %s and %s\n", date(oldest), date(newest))
    }
    fmt.Printf("Done in %s\n", took(time.Since(started)))
    return nil
}

// date renders a block's timestamp.
func date(unix int64) string { return time.Unix(unix, 0).UTC().Format("2 January 2006") }
