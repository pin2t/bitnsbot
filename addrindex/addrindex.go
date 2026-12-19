// Package addrindex is a compact address→transactions index over the chain,
// which Bitcoin Core does not have. It records a touch, a block height and
// transaction index, for every output paying a script and every input spending
// from it.
//
// Touches are sharded: a row's key is the first two bytes of the script's hash
// and a block range, and its value the packed run of every touch there. Only
// an 8-byte hash prefix is kept, so a reader must confirm that a resolved
// transaction involves the address.
package addrindex

import "bytes"
import "context"
import "crypto/sha256"
import "database/sql"
import "encoding/binary"
import "errors"
import "fmt"
import "sync"
import "time"
import "bitnsbot/core"
import "bitnsbot/cursors"
import "bitnsbot/logging"
import "bitnsbot/progress"

// db is the database holding the index and the cursors table.
var db *sql.DB

// prefixLen is how many bytes of the script hash are kept. The first shardLen
// select the shard; the rest are stored with each touch.
const prefixLen = 8
const shardLen = 2
const remainderLen = prefixLen - shardLen

// rangeBlocks is how many blocks share one key.
const rangeBlocks = 1000

// entryLen is one packed touch: the script hash's remaining bytes, the block's
// offset within the range, and the transaction's index in that block.
const entryLen = remainderLen + 2 + 2

// Touch is one appearance of an address in the chain: a block height and the
// transaction's index in that block.
type Touch struct {
    Height  uint32
    TxIndex uint16
}

// Init stores the handle and creates the tables when they are missing:
// addrindex, the index up to the cursor, and recaddrindex, the newest blocks
// above it, one row per shard and block. Every staged block also has a marker
// row under shard -1. cursors.Init must be called first.
func Init(handle *sql.DB) error {
    db = handle
    if db == nil { return nil }
    for _, s := range []string{
        `create table if not exists addrindex (shard INTEGER PRIMARY KEY, data BLOB NOT NULL)`,
        `create table if not exists recaddrindex (shard INTEGER NOT NULL, block INTEGER NOT NULL, data BLOB NOT NULL,
            PRIMARY KEY (shard, block)) without rowid`,
        `create index if not exists recaddrindex_block on recaddrindex (block)`,
    } {
        if _, err := db.Exec(s); err != nil { return err }
    }
    return nil
}

// Prefix is the index prefix of a scriptPubKey: the first prefixLen bytes of
// its SHA-256.
func Prefix(script []byte) []byte {
    var sum = sha256.Sum256(script)
    return sum[:prefixLen]
}

// key is the storage key for a shard and block range: the 2-byte shard above
// the 4-byte range index.
func key(prefix []byte, rangeIndex uint32) int64 {
    return int64(binary.BigEndian.Uint16(prefix[:shardLen]))<<32 | int64(rangeIndex)
}

func rangeOf(height uint32) uint32 { return height / rangeBlocks }

func encodeEntry(prefix []byte, t Touch) []byte {
    var e = make([]byte, entryLen)
    copy(e, prefix[shardLen:prefixLen])
    binary.BigEndian.PutUint16(e[remainderLen:], uint16(t.Height%rangeBlocks))
    binary.BigEndian.PutUint16(e[remainderLen+2:], t.TxIndex)
    return e
}

// errNoInit is what a write to an index nobody opened returns.
var errNoInit = errors.New("addrindex: not initialised (Init was not called)")

// merge appends a chunk of touches to the index and moves the cursor to
// height, in one transaction.
func merge(touches map[string][]Touch, height int) error {
    if db == nil { return errNoInit }
    var grouped = make(map[int64][]byte)
    for prefix, list := range touches {
        for _, t := range list {
            var k = key([]byte(prefix), rangeOf(t.Height))
            grouped[k] = append(grouped[k], encodeEntry([]byte(prefix), t)...)
        }
    }
    mu.Lock()
    defer mu.Unlock()
    return write(grouped, height)
}

// write appends each key's entries to its packed run, deletes the staged
// blocks up to height and moves the cursor there, in one transaction. The cast
// keeps the column a blob, since || yields text. The caller holds mu.
func write(grouped map[int64][]byte, height int) error {
    var tx, err = db.Begin()
    if err != nil { return err }
    defer tx.Rollback()
    var stmt, perr = tx.Prepare(`insert into addrindex (shard, data) values (?, ?)
        on conflict(shard) do update set data = cast(addrindex.data || excluded.data as blob)`)
    if perr != nil { return perr }
    for k, entries := range grouped {
        if _, err := stmt.Exec(k, entries); err != nil {
            stmt.Close()
            return err
        }
    }
    if err := stmt.Close(); err != nil { return err }
    if _, derr := tx.Exec("delete from recaddrindex where block <= ?", height); derr != nil { return derr }
    if err := cursors.Set(tx, cursors.AddrIndex, int64(height)); err != nil { return err }
    return tx.Commit()
}

// shardRows hands each packed run of one shard to each, with the height its
// offsets count from, until each returns false. It walks the ranges up to top
// and then the staged blocks up to topBlock, or the reverse when desc, in one
// read transaction.
func shardRows(prefix []byte, desc bool, top, topBlock int64, each func(base uint32, v []byte) bool) error {
    var tx, err = db.Begin()
    if err != nil { return err }
    defer tx.Rollback()
    var order = ""
    if desc { order = " desc" }
    var queries = []struct {
        sql   string
        args  []any
        base  func(k int64) uint32
    }{
        {"select shard, data from addrindex where shard >= ? and shard <= ? order by shard" + order,
            []any{key(prefix, 0), top}, func(k int64) uint32 { return uint32(k) * rangeBlocks }},
        {"select block, data from recaddrindex where shard = ? and block <= ? order by block" + order,
            []any{key(prefix, 0) >> 32, topBlock}, func(k int64) uint32 { return uint32(k) / rangeBlocks * rangeBlocks }},
    }
    if desc { queries[0], queries[1] = queries[1], queries[0] }
    for _, q := range queries {
        var rows, qerr = tx.Query(q.sql, q.args...)
        if qerr != nil { return qerr }
        for rows.Next() {
            var k int64
            var v []byte
            if serr := rows.Scan(&k, &v); serr != nil {
                rows.Close()
                return serr
            }
            if !each(q.base(k), v) {
                rows.Close()
                return nil
            }
        }
        rows.Close()
        if rerr := rows.Err(); rerr != nil { return rerr }
    }
    return nil
}

// Lookup returns an address's touches, oldest first, and whether the result
// hit limit.
func Lookup(script []byte, limit int) (touches []Touch, capped bool) {
    if db == nil { return nil, false }
    var prefix = Prefix(script)
    var remainder = prefix[shardLen:prefixLen]
    var err = shardRows(prefix, false, key(prefix, 0)+1<<32-1, int64(1)<<62, func(b uint32, v []byte) bool {
        for i := 0; i+entryLen <= len(v); i += entryLen {
            if !bytes.Equal(v[i:i+remainderLen], remainder) { continue }
            if len(touches) >= limit {
                capped = true
                return false
            }
            touches = append(touches, Touch{
                Height:  b + uint32(binary.BigEndian.Uint16(v[i+remainderLen:])),
                TxIndex: binary.BigEndian.Uint16(v[i+remainderLen+2:]),
            })
        }
        return true
    })
    if err != nil { logging.Warn("addrindex: lookup: %v", err) }
    return touches, capped
}

// LookupFrom returns up to n of an address's touches at or below height,
// newest first; height 0 means no bound. capped is true when older ones
// remain.
func LookupFrom(script []byte, height uint32, n int) (touches []Touch, capped bool) {
    if db == nil { return nil, false }
    var prefix = Prefix(script)
    var remainder = prefix[shardLen:prefixLen]
    var top = key(prefix, 0) + 1<<32 - 1
    var topBlock = int64(1) << 62
    if height > 0 {
        top = key(prefix, rangeOf(height))
        topBlock = int64(height)
    }
    var err = shardRows(prefix, true, top, topBlock, func(b uint32, v []byte) bool {
        for i := len(v) - entryLen; i >= 0; i -= entryLen {
            if !bytes.Equal(v[i:i+remainderLen], remainder) { continue }
            var h = b + uint32(binary.BigEndian.Uint16(v[i+remainderLen:]))
            if height > 0 && h > height { continue }
            touches = append(touches, Touch{
                Height:  h,
                TxIndex: binary.BigEndian.Uint16(v[i+remainderLen+2:]),
            })
            if len(touches) > n {
                touches = touches[:n]
                capped = true
                return false
            }
        }
        return true
    })
    if err != nil { logging.Warn("addrindex: lookup from: %v", err) }
    return touches, capped
}

// Height is the newest block the index includes, staged ones counted. ok is
// false when nothing has been indexed.
func Height() (h int, ok bool) {
    if db != nil {
        var staged sql.NullInt64
        if err := db.QueryRow("select max(block) from recaddrindex").Scan(&staged); err == nil && staged.Valid {
            return int(staged.Int64), true
        }
    }
    var v, found = cursors.Get(cursors.AddrIndex)
    return int(v), found
}

// chunkSize bounds how many blocks are merged into the index per transaction.
var chunkSize int = 1000

// Build catches the index up to the current tip and returns.
func Build() error {
    var ctx, cancel = context.WithTimeout(context.Background(), 15*time.Second)
    defer cancel()
    var count, err = core.GetBlockCount(ctx)
    if err != nil { return err }
    return Update(int64(count))
}

// Update advances the index from its cursor to tip. It folds the staged blocks
// that are deep enough, merges the missing ones in chunks, and stages the
// newest recent blocks one by one.
func Update(tip int64) error {
    if db == nil { return errNoInit }
    var ctx, cancel = context.WithTimeout(context.Background(), 6*time.Hour)
    defer cancel()
    var start = next()
    if start > tip { return nil }
    var prog = progress.New("addrindex", start, tip)
    for {
        var moved, ferr = fold(tip)
        if ferr != nil { return ferr }
        if !moved { break }
    }
    var from = next()
    var limit = tip - int64(recent)
    for from <= limit {
        var to = min(from+int64(chunkSize)-1, limit)
        var touches = map[string][]Touch{}
        for h := from; h <= to; h++ {
            var blk, berr = core.BlockAt(ctx, int(h))
            if berr != nil { return berr }
            indexBlock(touches, uint32(h), blk)
        }
        if err := merge(touches, int(to)); err != nil { return err }
        logging.Info("addrindex: built from " + blocksMsg(from, to))
        prog.Update(from, to)
        from = to + 1
    }
    var staged int64
    for h := from; h <= tip; h++ {
        var have, herr = holds(h)
        if herr != nil { return herr }
        if have { continue }
        if err := record(ctx, h); err != nil { return err }
        staged++
    }
    if staged > 0 { logging.Info("addrindex: staged %d recent blocks up to %d", staged, tip) }
    return nil
}

// next is the first height the cursor has not passed: 0 on a fresh index.
func next() int64 {
    if last, ok := cursors.Get(cursors.AddrIndex); ok { return last + 1 }
    return 0
}

// blocksMsg names a range of heights, in the singular when it is one block.
func blocksMsg(from, to int64) string {
    if from == to { return fmt.Sprintf("block %d", from) }
    return fmt.Sprintf("blocks %d..%d", from, to)
}

// indexBlock adds every touch in one block to touches, one per transaction and
// script.
func indexBlock(touches map[string][]Touch, height uint32, blk core.Block) {
    for txIndex, tx := range blk.Txs {
        var seen = map[string]bool{}
        for _, side := range [][]core.Payment{tx.Outputs, tx.Spent} {
            for _, o := range side {
                if p := string(Prefix(o.Script)); len(o.Script) > 0 && !seen[p] {
                    seen[p] = true
                    touches[p] = append(touches[p], Touch{Height: height, TxIndex: uint16(txIndex)})
                }
            }
        }
    }
}

// Balances returns every change one block makes to a script's balance, in
// block order: outputs add to their scripts and spent prevouts take away.
// Changes to the same script are not combined.
func Balances(blk core.Block) []core.Payment {
    var n int
    for _, tx := range blk.Txs { n += len(tx.Outputs) + len(tx.Spent) }
    var out = make([]core.Payment, 0, n)
    for _, tx := range blk.Txs { out = append(out, tx.Outputs...) }
    for _, tx := range blk.Txs {
        for _, o := range tx.Spent {
            out = append(out, core.Payment{Script: o.Script, Sat: -o.Sat})
        }
    }
    return out
}

// recent is how many of the newest blocks stay staged, and so how deep a reorg
// Rollback can undo.
var recent = 10

// mergeBlocks is how many staged blocks one fold moves into addrindex.
var mergeBlocks int64 = 100

// mu serialises the writes that move the cursor or stage a block with
// Rollback.
var mu sync.Mutex

// holds reports whether block h is staged.
func holds(h int64) (bool, error) {
    var have bool
    var err = db.QueryRow("select exists (select 1 from recaddrindex where block = ?)", h).Scan(&have)
    return have, err
}

// record reads block h and stages its touches in one transaction, replacing
// any staged before. A block the cursor has passed is skipped.
func record(ctx context.Context, h int64) error {
    var blk, err = core.BlockAt(ctx, int(h))
    if err != nil { return fmt.Errorf("block %d: %w", h, err) }
    var touches = map[string][]Touch{}
    indexBlock(touches, uint32(h), blk)
    var shards = map[int64][]byte{}
    for prefix, list := range touches {
        var p = []byte(prefix)
        var s = key(p, 0) >> 32
        for _, t := range list { shards[s] = append(shards[s], encodeEntry(p, t)...) }
    }
    mu.Lock()
    defer mu.Unlock()
    if at, ok := cursors.Get(cursors.AddrIndex); ok && h <= at { return nil }
    var tx, terr = db.Begin()
    if terr != nil { return terr }
    defer tx.Rollback()
    if _, derr := tx.Exec("delete from recaddrindex where block = ?", h); derr != nil { return derr }
    var stmt, perr = tx.Prepare("insert into recaddrindex (shard, block, data) values (?, ?, ?)")
    if perr != nil { return perr }
    defer stmt.Close()
    if _, ierr := stmt.Exec(-1, h, []byte{}); ierr != nil { return ierr }
    for s, data := range shards {
        if _, ierr := stmt.Exec(s, h, data); ierr != nil { return ierr }
    }
    return tx.Commit()
}

// fold moves the next unbroken run of staged blocks, at most mergeBlocks and
// none in the newest recent, into addrindex, and reports whether it moved the
// cursor.
func fold(tip int64) (bool, error) {
    mu.Lock()
    defer mu.Unlock()
    var cursor = next() - 1
    var limit = min(cursor+mergeBlocks, tip-int64(recent))
    if limit <= cursor { return false, nil }
    var rows, err = db.Query("select shard, block, data from recaddrindex where block > ? and block <= ? order by block",
        cursor, limit)
    if err != nil { return false, err }
    var to = cursor
    var grouped = map[int64][]byte{}
    for rows.Next() {
        var s, h int64
        var data []byte
        if serr := rows.Scan(&s, &h, &data); serr != nil {
            rows.Close()
            return false, serr
        }
        if h > to+1 { break }
        to = h
        if s < 0 { continue }
        var k = s<<32 | int64(rangeOf(uint32(h)))
        grouped[k] = append(grouped[k], data...)
    }
    rows.Close()
    if rerr := rows.Err(); rerr != nil { return false, rerr }
    if to == cursor { return false, nil }
    if werr := write(grouped, int(to)); werr != nil { return false, werr }
    logging.Info("addrindex: folded %s", blocksMsg(cursor+1, to))
    return true, nil
}

// Rollback removes the staged touches of a block a reorg disconnected and of
// every block above it, so Update reads those heights again. A block already
// merged cannot be removed and is logged as an error.
func Rollback(hash string) {
    if db == nil || !core.Enabled() { return }
    var ctx, cancel = context.WithTimeout(context.Background(), 15*time.Second)
    defer cancel()
    var header, err = core.GetBlockHeader(ctx, hash)
    if err != nil {
        logging.Err("addrindex: roll back block %s: %v", hash, err)
        return
    }
    mu.Lock()
    defer mu.Unlock()
    if at, ok := cursors.Get(cursors.AddrIndex); ok && header.Height <= at {
        logging.Err("addrindex: roll back block %s: block %d is already merged into the index (cursor %d)", hash, header.Height, at)
        return
    }
    var res, derr = db.Exec("delete from recaddrindex where block >= ?", header.Height)
    if derr != nil {
        logging.Err("addrindex: roll back block %s: %v", hash, derr)
        return
    }
    if n, _ := res.RowsAffected(); n > 0 {
        logging.Status("addrindex: block %s disconnected, %d recent index rows removed", hash, n)
    }
}
