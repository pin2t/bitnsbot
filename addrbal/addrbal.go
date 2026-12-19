// Package addrbal keeps what every address on the chain holds now, and so how
// many addresses hold anything. An address is an 8-byte hash of its
// addrindex.Key: the first 2 bytes are the table's row and the rest an entry
// in it beside the balance, the entries packed and sorted. An address whose
// balance reaches zero is removed.
package addrbal

import "context"
import "crypto/sha256"
import "database/sql"
import "encoding/binary"
import "errors"
import "fmt"
import "slices"
import "sync/atomic"
import "time"
import "bitnsbot/addrindex"
import "bitnsbot/core"
import "bitnsbot/cursors"
import "bitnsbot/logging"
import "bitnsbot/progress"
import "bitnsbot/signals"

var db *sql.DB

// remainderLen is the part of an address's hash stored in its entry.
const remainderLen = 6
const remainderBits = 8 * remainderLen
const remainderMask = 1<<remainderBits - 1

// entryLen is one packed entry: the remainder and the balance in satoshi.
const entryLen = remainderLen + 8

// confirmations is how far behind the tip the scan stays, since a counted
// block cannot be undone.
const confirmations = 6

// chunkSize is the most blocks one pass reads before it merges, and flushKeys
// the most addresses it gathers first.
var chunkSize = 1000
var flushKeys = 1_000_000

// fetchers is how many blocks are read from the node at once.
var fetchers = 4

// count is how many addresses hold a balance as of the cursor, and caughtUp
// whether a pass has reached the tip.
var count atomic.Int64
var loaded atomic.Bool
var caughtUp atomic.Bool

// Init stores the handle and creates the addrbal table when it is missing.
func Init(handle *sql.DB) error {
    db = handle
    if db == nil { return nil }
    var _, err = db.Exec(`create table if not exists addrbal (shard INTEGER PRIMARY KEY, data BLOB NOT NULL)`)
    return err
}

// Count is how many addresses hold a positive balance, and whether the scan
// has caught up with the chain.
func Count() (int64, bool) {
    return count.Load(), caughtUp.Load()
}

// Build brings the balances up to the current tip once.
func Build() error {
    var ctx, cancel = context.WithTimeout(context.Background(), 15*time.Second)
    defer cancel()
    var tip, err = core.GetBlockCount(ctx)
    if err != nil { return err }
    return Update(tip)
}

// Update walks the chain from the cursor to confirmations below tip. It sends
// signals.AddrBal when it merged something or caught up for the first time.
func Update(tip int64) error {
    if db == nil { return errors.New("addrbal: not initialised (Init was not called)") }
    if !loaded.Load() {
        var n int64
        if err := db.QueryRow("select coalesce(sum(length(data)), 0) from addrbal").Scan(&n); err != nil { return err }
        count.Store(n / entryLen)
        loaded.Store(true)
    }
    var ctx, cancel = context.WithTimeout(context.Background(), 6*time.Hour)
    defer cancel()
    var target = int(tip) - confirmations
    var last, ok = cursors.Get(cursors.AddrBal)
    var from int
    if ok { from = int(last) + 1 }
    var began = from
    var prog = progress.New("addrbal", int64(from), int64(target))
    for from <= target {
        var to = min(from+chunkSize-1, target)
        if err := scan(ctx, from, to, prog); err != nil { return err }
        from = to + 1
    }
    if !caughtUp.Swap(true) || from > began { signals.Send(signals.AddrBal) }
    return nil
}

// fetched is one block's balance changes, or the error that stopped it.
type fetched struct {
    moves []move
    err   error
}

// move is one change to an address's balance: its hash and the satoshi added
// or taken.
type move struct {
    hash uint64
    sat  int64
}

// scan reads blocks from..to, several at once but in height order, and merges
// them whenever flushKeys addresses are gathered and at the end.
func scan(ctx context.Context, from, to int, prog *progress.Progress) error {
    var sctx, cancel = context.WithCancel(ctx)
    defer cancel()
    var slots = make(chan chan fetched, fetchers)
    go func() {
        defer close(slots)
        var sem = make(chan struct{}, fetchers)
        for h := from; h <= to; h++ {
            var slot = make(chan fetched, 1)
            select {
            case slots <- slot:
            case <-sctx.Done():
                return
            }
            sem <- struct{}{}
            go func() {
                defer func() { <-sem }()
                var blk, err = core.BlockAt(sctx, h)
                slot <- fetched{moves: moves(blk), err: err}
            }()
        }
    }()
    var deltas = map[uint64]int64{}
    var start, height = from, from
    var began = time.Now()
    for slot := range slots {
        var f = <-slot
        if f.err != nil { return fmt.Errorf("block %d: %w", height, f.err) }
        for _, m := range f.moves { deltas[m.hash] += m.sat }
        if len(deltas) >= flushKeys || height == to {
            var merging = time.Now()
            var change, err = flush(deltas, height)
            if err != nil { return err }
            count.Add(change)
            var bm = fmt.Sprintf("blocks %d..%d", start, height)
            if start == height { bm = fmt.Sprintf("block %d", height) }
            logging.Info("addrbal: collected from %s in %s, %d addresses merged in %s, %d with a balance",
                bm, merging.Sub(began).Round(time.Millisecond), len(deltas),
                time.Since(merging).Round(time.Millisecond), count.Load())
            prog.Update(int64(start), int64(height))
            deltas = map[uint64]int64{}
            start = height + 1
            began = time.Now()
        }
        height++
    }
    return nil
}

// moves is every balance change a block makes, for the scripts that have an
// address.
func moves(blk core.Block) []move {
    var out []move
    for _, p := range addrindex.Balances(blk) {
        var key, ok = addrindex.Key(p.Script)
        if !ok || p.Sat == 0 { continue }
        var sum = sha256.Sum256([]byte(key))
        out = append(out, move{hash: binary.BigEndian.Uint64(sum[:8]), sat: p.Sat})
    }
    return out
}

// flush merges balance changes into the table and moves the cursor to last, in
// one transaction. It returns how the number of funded addresses changed.
func flush(deltas map[uint64]int64, last int) (int64, error) {
    var keys = make([]uint64, 0, len(deltas))
    for k, d := range deltas {
        if d != 0 { keys = append(keys, k) }
    }
    slices.Sort(keys)
    var tx, err = db.Begin()
    if err != nil { return 0, err }
    defer tx.Rollback()
    var read, rerr = tx.Prepare("select data from addrbal where shard = ?")
    if rerr != nil { return 0, rerr }
    var write, werr = tx.Prepare("insert into addrbal (shard, data) values (?, ?) on conflict(shard) do update set data = excluded.data")
    if werr != nil { return 0, werr }
    var drop, derr = tx.Prepare("delete from addrbal where shard = ?")
    if derr != nil { return 0, derr }
    var change int64
    for i := 0; i < len(keys); {
        var shard = int64(keys[i] >> remainderBits)
        var j = i
        for j < len(keys) && int64(keys[j]>>remainderBits) == shard { j++ }
        var data []byte
        if err := read.QueryRow(shard).Scan(&data); err != nil && !errors.Is(err, sql.ErrNoRows) { return 0, err }
        if len(data)%entryLen != 0 { return 0, fmt.Errorf("addrbal: shard %06x holds %d bytes, not whole entries", shard, len(data)) }
        var merged, diff = merge(data, keys[i:j], deltas)
        change += diff
        switch {
        case len(merged) > 0:
            if _, err := write.Exec(shard, merged); err != nil { return 0, err }
        case len(data) > 0:
            if _, err := drop.Exec(shard); err != nil { return 0, err }
        }
        i = j
    }
    if err := cursors.Set(tx, cursors.AddrBal, int64(last)); err != nil { return 0, err }
    return change, tx.Commit()
}

// merge applies the changes for keys, sorted and all in one shard, to its
// packed entries. It returns the new entries and how many more addresses they
// hold.
func merge(data []byte, keys []uint64, deltas map[uint64]int64) ([]byte, int64) {
    var out = make([]byte, 0, len(data)+entryLen*len(keys))
    var change int64
    var i, k = 0, 0
    for i < len(data) || k < len(keys) {
        var rem uint64
        var bal int64
        switch {
        case k == len(keys) || i < len(data) && remainder(data[i:]) < keys[k]&remainderMask:
            out = append(out, data[i:i+entryLen]...)
            i += entryLen
            continue
        case i < len(data) && remainder(data[i:]) == keys[k]&remainderMask:
            rem = keys[k] & remainderMask
            bal = int64(binary.BigEndian.Uint64(data[i+remainderLen:])) + deltas[keys[k]]
            i += entryLen
            if bal == 0 { change-- }
        default:
            rem = keys[k] & remainderMask
            bal = deltas[keys[k]]
            change++
        }
        k++
        if bal == 0 { continue }
        out = binary.BigEndian.AppendUint16(out, uint16(rem>>32))
        out = binary.BigEndian.AppendUint32(out, uint32(rem))
        out = binary.BigEndian.AppendUint64(out, uint64(bal))
    }
    return out, change
}

// remainder reads the 6 bytes an entry starts with.
func remainder(entry []byte) uint64 {
    return uint64(binary.BigEndian.Uint16(entry))<<32 | uint64(binary.BigEndian.Uint32(entry[2:remainderLen]))
}
