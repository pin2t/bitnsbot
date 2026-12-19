package main

import "context"
import "fmt"
import "strconv"
import "time"
import "bitnsbot/addrindex"
import "bitnsbot/core"
import "bitnsbot/logging"

// richbuild adds up what every address on the chain holds and writes it to the
// rich table. Each block's outputs and spent prevouts go as movements to
// sharded files, each shard is summed on its own, and the balances left are
// stored. A later run carries on from the stored height.
func richbuild(opt *options) error {
    if opt.db == "" {
        return fmt.Errorf("richbuild writes SQLite: name the database with -db")
    }
    var store, err = openRich(opt.db)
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
        return atTip(store, opt, at, tip)
    }
    var dir = opt.tmp
    if dir == "" { dir = opt.db + ".shards" }
    var sh, serr = newShards(dir, opt.shards, shardBufferKB)
    if serr != nil { return serr }
    defer sh.remove()
    fmt.Printf("Summing balances over blocks %d..%d of %s into %s (%d shards under %s)\n",
        from, tip, chain, opt.db, opt.shards, dir)
    var started = time.Now()
    if built {
        var seeded int
        if err := store.each(func(script []byte, balance int64) error {
            seeded++
            return sh.put(string(script), balance)
        }); err != nil {
            return fmt.Errorf("read stored balances: %w", err)
        }
        fmt.Printf("Carried %s balances forward from block %d\n", group(int64(seeded)), at)
    }
    var last, scanErr = scan(ctx, sh, opt, chain, from, tip, total, started)
    if scanErr != nil { return scanErr }
    if err := sh.flush(); err != nil { return err }
    fmt.Printf("Read blocks %d..%d in %s: %s movements, %.1f GB of shards\n",
        from, tip, took(time.Since(started)), group(sh.records), float64(sh.bytes)/1e9)
    if err := aggregate(store, sh, opt, tip, last); err != nil { return err }
    return report(store, opt, tip, started)
}

// shardBufferKB is the write buffer of each shard file.
const shardBufferKB = 512

// scan walks the blocks, buffering their balance movements and writing them to
// the shards when the buffer is full.
func scan(ctx context.Context, sh *shards, opt *options,
    chain string, from, tip int, total int64, started time.Time) (string, error) {
    var buf = make(map[string]int64, opt.batch)
    var reported = time.Now()
    var read int64
    var last string
    for f := range stream(ctx, from, tip, opt.fetch) {
        if f.err != nil { return "", fmt.Errorf("block %d: %w", f.height, f.err) }
        last = f.blk.Hash
        for _, m := range addrindex.Balances(f.blk) { buf[string(m.Script)] += m.Sat }
        for _, o := range voided(chain, f.height, f.blk) { buf[string(o.Script)] -= o.Sat }
        read += int64(len(f.blk.Txs))
        if len(buf) >= opt.batch {
            if err := flush(sh, buf); err != nil { return "", err }
        }
        if time.Since(reported) >= time.Minute {
            reported = time.Now()
            logging.Info("richbuild: block %d of %d, %s movements written, %.1f GB of shards, %s",
                f.height, tip, group(sh.records), float64(sh.bytes)/1e9, reading(started, read, total))
        }
    }
    return last, flush(sh, buf)
}

// reading renders the progress line. Progress is counted in transactions,
// against the node's total for the chain.
func reading(started time.Time, read, total int64) string {
    var elapsed = time.Since(started)
    if elapsed <= 0 || read <= 0 { return "" }
    var out = fmt.Sprintf("%.0f tx/sec", float64(read)/elapsed.Seconds())
    if total > read {
        out += fmt.Sprintf(", %.1f%% of %s transactions, ETA %s", 100*float64(read)/float64(total),
            group(total), took(time.Duration(float64(elapsed)*float64(total-read)/float64(read))))
    }
    return out
}

// flush writes the buffered movements to their shards and empties the buffer.
// A movement that nets to zero is dropped.
func flush(sh *shards, buf map[string]int64) error {
    for script, sat := range buf {
        if sat == 0 { continue }
        if err := sh.put(script, sat); err != nil { return err }
    }
    clear(buf)
    return nil
}

// voided takes back the three mainnet outputs that are not in Core's UTXO set:
// the genesis coinbase, and the coinbases of blocks 91722 and 91812, which
// were overwritten by duplicates (BIP-30).
func voided(chain string, height int, blk core.Block) []core.Payment {
    if chain != "main" { return nil }
    if height != 0 && height != 91722 && height != 91812 { return nil }
    if len(blk.Txs) == 0 { return nil }
    return blk.Txs[0].Outputs
}

// fetched is one block, or the error that stopped it.
type fetched struct {
    height int
    blk    core.Block
    err    error
}

// stream fetches several blocks at once and hands them over in height order.
func stream(ctx context.Context, from, to, workers int) <-chan fetched {
    if workers < 1 { workers = 1 }
    var queue = make(chan chan fetched, workers)
    go func() {
        defer close(queue)
        for h := from; h <= to; h++ {
            var height = h
            var c = make(chan fetched, 1)
            go func() {
                var blk, err = fetchBlock(ctx, height)
                c <- fetched{height: height, blk: blk, err: err}
            }()
            select {
            case queue <- c:
            case <-ctx.Done():
                return
            }
        }
    }()
    var out = make(chan fetched)
    go func() {
        defer close(out)
        for c := range queue {
            select {
            case out <- <-c:
            case <-ctx.Done():
                return
            }
        }
    }()
    return out
}

// fetchBlock reads one block, trying three times.
func fetchBlock(ctx context.Context, height int) (core.Block, error) {
    var blk core.Block
    var err error
    for attempt := 0; attempt < fetchAttempts; attempt++ {
        if attempt > 0 {
            logging.Warn("block %d: %v — trying again", height, err)
            select {
            case <-time.After(time.Duration(attempt) * fetchBackoff):
            case <-ctx.Done():
                return blk, ctx.Err()
            }
        }
        blk, err = core.BlockAt(ctx, height)
        if err == nil || ctx.Err() != nil { return blk, err }
    }
    return blk, err
}

const fetchAttempts = 3
const fetchBackoff = 2 * time.Second

// aggregate sums each shard on its own and stores the balances left. A
// negative balance is an error.
func aggregate(store *richStore, sh *shards, opt *options, tip int, hash string) error {
    var st, err = store.newState()
    if err != nil { return err }
    var started = time.Now()
    var rows, negative int
    var largest int
    for i := 0; i < opt.shards; i++ {
        var sums = map[string]int64{}
        if err := sh.each(i, func(script []byte, sat int64) error {
            sums[string(script)] += sat
            return nil
        }); err != nil {
            st.rollback()
            return err
        }
        if len(sums) > largest { largest = len(sums) }
        for script, balance := range sums {
            if balance == 0 { continue }
            if balance < 0 {
                negative++
                logging.Warn("richbuild: %s holds %d sat, which cannot happen", addrindex.Address([]byte(script)), balance)
                continue
            }
            if err := st.add([]byte(script), addrindex.Address([]byte(script)), balance); err != nil {
                st.rollback()
                return err
            }
            rows++
        }
        if err := sh.done(i); err != nil { return err }
        logging.Info("richbuild: shard %d of %d summed: %s scripts, %s with a balance, %s",
            i, opt.shards-1, group(int64(len(sums))), group(int64(rows)), took(time.Since(started)))
    }
    if negative > 0 {
        st.rollback()
        return fmt.Errorf("%d scripts ended below zero — the scan is wrong, refusing to store it", negative)
    }
    fmt.Printf("Summed %d shards in %s: %s funded scripts, %s in the largest shard\n",
        opt.shards, took(time.Since(started)), group(int64(rows)), group(int64(largest)))
    return st.commit(tip, hash)
}

// sameChain checks that the block the stored balances end at is still on the
// node's chain. State without a stored hash is not checked.
func sameChain(ctx context.Context, stored string, at int) error {
    if stored == "" { return nil }
    var now, err = core.GetBlockHash(ctx, int64(at))
    if err != nil {
        return fmt.Errorf("read block %d: %w", at, err)
    }
    if now == stored { return nil }
    return fmt.Errorf("block %d is %s on the node but the stored balances were summed to %s — "+
        "that block was reorged away, so delete %s and build it again", at, now, stored, "the database")
}

// atTip is the run that has nothing to scan. It rebuilds rich when it is
// behind the balances or was built with a different -min.
func atTip(store *richStore, opt *options, at, tip int) error {
    var richAt, ok, err = store.height("rich")
    if err != nil { return err }
    var min, hadMin, merr = store.meta("min")
    if merr != nil { return merr }
    if ok && richAt == at && hadMin && min == strconv.FormatInt(opt.min, 10) {
        fmt.Printf("Balances are already at block %d (tip %d)\n", at, tip)
        return nil
    }
    fmt.Printf("Balances stand at block %d; rebuilding rich from them\n", at)
    return report(store, opt, at, time.Now())
}

// report rebuilds rich from the stored balances and prints a summary.
func report(store *richStore, opt *options, height int, started time.Time) error {
    var built = time.Now()
    var rows, err = store.materialize(int64(opt.min), height)
    if err != nil { return err }
    var _, sat, terr = store.totals()
    if terr != nil { return terr }
    fmt.Printf("Wrote %s addresses to rich in %s, holding %s sat (%.2f BTC), at block %d\n",
        group(int64(rows)), took(time.Since(built)), group(sat), float64(sat)/1e8, height)
    fmt.Printf("Done in %s\n", took(time.Since(started)))
    return nil
}

// chainFacts asks the node which chain it is on and how many transactions it
// holds. No answer reads as mainnet, and as an unknown count.
func chainFacts(ctx context.Context) (string, int64) {
    var info struct {
        Chain string `json:"chain"`
    }
    var stats struct {
        Txs int64 `json:"txcount"`
    }
    core.Call(ctx, "getchaintxstats", nil, &stats)
    if err := core.Call(ctx, "getblockchaininfo", nil, &info); err != nil || info.Chain == "" {
        return "main", stats.Txs
    }
    return info.Chain, stats.Txs
}
