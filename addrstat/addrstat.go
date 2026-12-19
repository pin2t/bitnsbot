// Package addrstat keeps on-chain statistics per address: balance, totals,
// fees, transaction count and activity dates. The addrstat table holds them as
// of the scan's cursor, and recaddrstat what each newer block moved; every
// read combines the two.
//
// Update keeps the statistics current for the addresses the table already
// holds and adds none. tools/addrstat builds the table in the first place.
package addrstat

import "context"
import "errors"
import "fmt"
import "sync"
import "time"
import "database/sql"
import "bitnsbot/addrindex"
import "bitnsbot/core"
import "bitnsbot/cursors"
import "bitnsbot/logging"
import "bitnsbot/progress"
import "bitnsbot/signals"

var db *sql.DB

// recent is how many of the newest blocks stay staged in recaddrstat, and so
// how deep a reorg Rollback can undo.
var recent = 10

// roundBlocks is how many heights one round of Update reads before it folds.
var roundBlocks int64 = 1000

// mergeBlocks is how many staged blocks one fold moves into addrstat.
var mergeBlocks int64 = 100

// onConflict adds an insert's movements to the row an address already has.
// Balance and flow are derived from the new sums, first takes the earlier
// date, and type is left alone.
const onConflict = ` on conflict(addr) do update set
    recv = addrstat.recv + excluded.recv,
    sent = addrstat.sent + excluded.sent,
    fees = addrstat.fees + excluded.fees,
    txs = addrstat.txs + excluded.txs,
    first = case when excluded.first > 0 and (addrstat.first = 0 or excluded.first < addrstat.first)
        then excluded.first else addrstat.first end,
    last = max(addrstat.last, excluded.last),
    balance = addrstat.recv + excluded.recv - (addrstat.sent + excluded.sent),
    flow = addrstat.recv + excluded.recv + addrstat.sent + excluded.sent`

// mu serialises the writes that move the cursor or stage a block with
// Rollback.
var mu sync.Mutex

// Stat is one address's statistics. Balance and Flow are derived from Recv and
// Sent.
type Stat struct {
    Type    string
    Balance int64
    Recv    int64
    Sent    int64
    Flow    int64
    Fees    int64
    Txs     int64
    First   int64
    Last    int64
}

// Init stores the handle and creates the two tables and their indexes when
// they are missing. recaddrstat also has a row under the empty address for
// every block read, which marks it read.
func Init(handle *sql.DB) error {
    db = handle
    if db == nil { return nil }
    for _, s := range []string{
        `create table if not exists addrstat (addr TEXT PRIMARY KEY, type TEXT NOT NULL, balance INTEGER NOT NULL,
            recv INTEGER NOT NULL, sent INTEGER NOT NULL, flow INTEGER NOT NULL, fees INTEGER NOT NULL,
            txs INTEGER NOT NULL, first INTEGER NOT NULL, last INTEGER NOT NULL)`,
        `create index if not exists addrstat_balance on addrstat (balance)`,
        `create index if not exists addrstat_txs on addrstat (txs)`,
        `create index if not exists addrstat_last on addrstat (last)`,
        `create table if not exists recaddrstat (addr TEXT NOT NULL, type TEXT NOT NULL, balance INTEGER NOT NULL,
            recv INTEGER NOT NULL, sent INTEGER NOT NULL, flow INTEGER NOT NULL, fees INTEGER NOT NULL,
            txs INTEGER NOT NULL, first INTEGER NOT NULL, last INTEGER NOT NULL, block INTEGER NOT NULL,
            PRIMARY KEY (addr, block)) without rowid`,
        `create index if not exists recaddrstat_block on recaddrstat (block)`,
    } {
        if _, err := db.Exec(s); err != nil { return err }
    }
    return nil
}

// Get returns an address's statistics, the staged blocks included. It is false
// when there are none or they hold no transactions.
func Get(addr string) (Stat, bool) {
    if db == nil || addr == "" { return Stat{}, false }
    var rows, err = db.Query(`select type, recv, sent, fees, txs, first, last from addrstat where addr = ?
        union all select type, recv, sent, fees, txs, first, last from recaddrstat where addr = ?`, addr, addr)
    if err != nil { return Stat{}, false }
    defer rows.Close()
    var s Stat
    for rows.Next() {
        var d Stat
        if rows.Scan(&d.Type, &d.Recv, &d.Sent, &d.Fees, &d.Txs, &d.First, &d.Last) != nil { return Stat{}, false }
        if s.Type == "" { s.Type = d.Type }
        s.Recv += d.Recv
        s.Sent += d.Sent
        s.Fees += d.Fees
        s.Txs += d.Txs
        if d.First > 0 && (s.First == 0 || d.First < s.First) { s.First = d.First }
        s.Last = max(s.Last, d.Last)
    }
    if rows.Err() != nil { return Stat{}, false }
    s.Balance = s.Recv - s.Sent
    s.Flow = s.Recv + s.Sent
    return s, s.Txs > 0
}

// Count is how many addresses have statistics.
func Count() int {
    if db == nil { return 0 }
    var n int
    var err = db.QueryRow(`select count(*) from addrstat`).Scan(&n)
    if err != nil { return 0 }
    return n
}

// Height is the newest block the statistics include, staged ones counted. It
// is false when nothing has been scanned.
func Height() (int64, bool) {
    if db == nil { return 0, false }
    var h sql.NullInt64
    if err := db.QueryRow("select max(block) from recaddrstat").Scan(&h); err == nil && h.Valid { return h.Int64, true }
    return cursors.Get(cursors.AddrStat)
}

// Rollback removes what a disconnected block and those above it moved, so
// Update reads those heights again. A block already folded cannot be removed
// and is logged as an error.
func Rollback(hash string) {
    if db == nil || !core.Enabled() { return }
    var ctx, cancel = context.WithTimeout(context.Background(), 15*time.Second)
    defer cancel()
    var header, err = core.GetBlockHeader(ctx, hash)
    if err != nil {
        logging.Err("addrstat: roll back block %s: %v", hash, err)
        return
    }
    mu.Lock()
    defer mu.Unlock()
    if at, ok := cursors.Get(cursors.AddrStat); ok && header.Height <= at {
        logging.Err("addrstat: roll back block %s: block %d is already folded into the statistics (cursor %d)", hash, header.Height, at)
        return
    }
    var res, derr = db.Exec("delete from recaddrstat where block >= ?", header.Height)
    if derr != nil {
        logging.Err("addrstat: roll back block %s: %v", hash, derr)
        return
    }
    if n, _ := res.RowsAffected(); n > 0 {
        logging.Status("addrstat: block %s disconnected, %d recent address statistics removed", hash, n)
    }
}

// Collect brings the statistics up to the current tip once.
func Collect() error {
    var ctx, cancel = context.WithTimeout(context.Background(), 15*time.Second)
    defer cancel()
    var tip, err = core.GetBlockCount(ctx)
    if err != nil { return err }
    return Update(tip)
}

// Update advances the statistics to tip in rounds: each stages the next
// roundBlocks blocks and then folds the staged ones into addrstat, leaving the
// newest recent staged. A block that cannot be read ends the pass, and the
// next one reads only what is missing.
func Update(tip int64) error {
    if db == nil { return nil }
    var ctx, cancel = context.WithTimeout(context.Background(), 6*time.Hour)
    defer cancel()
    var start int64
    if last, ok := cursors.Get(cursors.AddrStat); ok { start = last + 1 }
    if start > tip { return nil }
    var prog = progress.New("addrstat", start, tip)
    var read int64
    for {
        var from int64
        if last, ok := cursors.Get(cursors.AddrStat); ok { from = last + 1 }
        var to = min(from+roundBlocks-1, tip)
        var n, rerr = readBlocks(ctx, from, to)
        read += n
        if rerr == nil { rerr = ctx.Err() }
        var f = folded{from: -1}
        for {
            var moved, ferr = fold(tip, &f)
            if ferr != nil { return ferr }
            if !moved { break }
        }
        if f.from >= 0 {
            logging.Info("addrstat: folded %s, %d addresses merged", blocksMsg(f.from, f.to), f.merged)
        }
        if rerr != nil { return rerr }
        if from <= to { prog.Update(from, to) }
        if to >= tip { break }
    }
    if read > 0 {
        var h, _ = Height()
        logging.Info("addrstat: caught up with %s, %d addresses", blocksMsg(start, h), Count())
        signals.Send(signals.AddrStat)
    }
    return nil
}

// readBlocks stages the blocks from..to that are not staged yet and returns
// how many it wrote. It stops at the first failure.
func readBlocks(ctx context.Context, from, to int64) (int64, error) {
    var written int64
    for h := from; h <= to; h++ {
        if err := ctx.Err(); err != nil { return written, err }
        var have, err = holds(h)
        if err != nil { return written, err }
        if have { continue }
        if rerr := record(ctx, h); rerr != nil { return written, rerr }
        written++
    }
    return written, nil
}

// holds reports whether block h is staged.
func holds(h int64) (bool, error) {
    var have bool
    var err = db.QueryRow("select exists (select 1 from recaddrstat where block = ?)", h).Scan(&have)
    return have, err
}

// record reads block h and stages its movements, for the addresses addrstat
// holds, in one transaction that replaces any staged before. A block already
// folded is skipped.
func record(ctx context.Context, h int64) error {
    var blk, err = core.BlockAt(ctx, int(h))
    if err != nil { return fmt.Errorf("block %d: %w", h, err) }
    var deltas = Deltas(blk)
    mu.Lock()
    defer mu.Unlock()
    if at, ok := cursors.Get(cursors.AddrStat); ok && h <= at { return nil }
    var tx, terr = db.Begin()
    if terr != nil { return terr }
    defer tx.Rollback()
    if _, derr := tx.Exec("delete from recaddrstat where block = ?", h); derr != nil { return derr }
    if _, merr := tx.Exec(`insert into recaddrstat (addr, type, balance, recv, sent, flow, fees, txs, first, last, block)
        values ('', '', 0, 0, 0, 0, 0, 0, 0, 0, ?)`, h); merr != nil {
        return merr
    }
    var stmt, perr = tx.Prepare(`insert into recaddrstat (addr, type, balance, recv, sent, flow, fees, txs, first, last, block)
        select ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ? where exists (select 1 from addrstat where addr = ?)`)
    if perr != nil { return perr }
    defer stmt.Close()
    for addr, d := range deltas {
        if _, ierr := stmt.Exec(addr, d.Type, d.Recv-d.Sent, d.Recv, d.Sent, d.Recv+d.Sent, d.Fees, d.Txs,
            d.First, d.Last, h, addr); ierr != nil {
            return ierr
        }
    }
    return tx.Commit()
}

// folded is what one round moved into addrstat, for its log line. from is -1
// until something was moved.
type folded struct {
    from    int64
    to      int64
    merged  int64
}

// fold moves the next unbroken run of staged blocks, at most mergeBlocks and
// none in the newest recent, into addrstat, and reports whether it moved the
// cursor. It only updates rows, never inserting or deleting one.
func fold(tip int64, f *folded) (bool, error) {
    mu.Lock()
    defer mu.Unlock()
    var cursor = int64(-1)
    if last, ok := cursors.Get(cursors.AddrStat); ok { cursor = last }
    var limit = min(cursor+mergeBlocks, tip-int64(recent))
    if limit <= cursor { return false, nil }
    var rows, err = db.Query("select distinct block from recaddrstat where block > ? and block <= ? order by block", cursor, limit)
    if err != nil { return false, err }
    var to = cursor
    for rows.Next() {
        var h int64
        if serr := rows.Scan(&h); serr != nil {
            rows.Close()
            return false, serr
        }
        if h != to+1 { break }
        to = h
    }
    rows.Close()
    if rerr := rows.Err(); rerr != nil { return false, rerr }
    if to == cursor { return false, nil }
    var tx, terr = db.Begin()
    if terr != nil { return false, terr }
    defer tx.Rollback()
    var res, uerr = tx.Exec(`update addrstat set
            recv = addrstat.recv + d.recv,
            sent = addrstat.sent + d.sent,
            fees = addrstat.fees + d.fees,
            txs = addrstat.txs + d.txs,
            first = case when d.first > 0 and (addrstat.first = 0 or d.first < addrstat.first)
                then d.first else addrstat.first end,
            last = max(addrstat.last, d.last),
            balance = addrstat.recv + d.recv - (addrstat.sent + d.sent),
            flow = addrstat.recv + d.recv + addrstat.sent + d.sent
        from (select addr, sum(recv) as recv, sum(sent) as sent, sum(fees) as fees, sum(txs) as txs,
            coalesce(min(nullif(first, 0)), 0) as first, max(last) as last
            from recaddrstat where block > ? and block <= ? and addr != '' group by addr) as d
        where addrstat.addr = d.addr`, cursor, to)
    if uerr != nil { return false, uerr }
    var merged, _ = res.RowsAffected()
    if _, rerr := tx.Exec("delete from recaddrstat where block <= ?", to); rerr != nil { return false, rerr }
    if serr := cursors.Set(tx, cursors.AddrStat, to); serr != nil { return false, serr }
    if cerr := tx.Commit(); cerr != nil { return false, cerr }
    if f.from < 0 { f.from = cursor + 1 }
    f.to = to
    f.merged += merged
    return true, nil
}

// Merge adds the movements of every block up to h straight to addrstat, moves
// the cursor there and deletes the blocks staged at or below it, in one
// transaction. A nil deltas only moves the cursor.
func Merge(h int64, deltas map[string]*Stat) error {
    if db == nil { return errors.New("addrstat: no database") }
    mu.Lock()
    defer mu.Unlock()
    var tx, err = db.Begin()
    if err != nil { return err }
    defer tx.Rollback()
    var stmt, perr = tx.Prepare(`insert into addrstat (addr, type, balance, recv, sent, flow, fees, txs, first, last)
        values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`+onConflict)
    if perr != nil { return perr }
    defer stmt.Close()
    for addr, d := range deltas {
        if _, ierr := stmt.Exec(addr, d.Type, d.Recv-d.Sent, d.Recv, d.Sent, d.Recv+d.Sent, d.Fees, d.Txs,
            d.First, d.Last); ierr != nil {
            return ierr
        }
    }
    if _, derr := tx.Exec("delete from recaddrstat where block <= ?", h); derr != nil { return derr }
    if serr := cursors.Set(tx, cursors.AddrStat, h); serr != nil { return serr }
    return tx.Commit()
}

// blocksMsg names a range of heights for the log.
func blocksMsg(from, to int64) string {
    if from == to { return fmt.Sprintf("block %d", from) }
    return fmt.Sprintf("blocks %d..%d", from, to)
}

// Deltas is what one block moved, per address. A transaction counts once per
// address, and its whole fee is charged to every address that spends in it.
func Deltas(blk core.Block) map[string]*Stat {
    var deltas = map[string]*Stat{}
    for _, tx := range blk.Txs {
        var fee int64
        if len(tx.Spent) > 0 {
            for _, p := range tx.Spent { fee += p.Sat }
            for _, p := range tx.Outputs { fee -= p.Sat }
        }
        var seen = map[string]bool{}
        var paid = map[string]bool{}
        for _, p := range tx.Outputs {
            var s, addr = at(deltas, p.Script)
            if s == nil { continue }
            s.Recv += p.Sat
            touch(s, seen, addr, blk.Time)
        }
        for _, p := range tx.Spent {
            var s, addr = at(deltas, p.Script)
            if s == nil { continue }
            s.Sent += p.Sat
            if fee > 0 && !paid[addr] {
                paid[addr] = true
                s.Fees += fee
            }
            touch(s, seen, addr, blk.Time)
        }
    }
    return deltas
}

// at is the running record for the address a script pays, or nil when it pays
// none.
func at(deltas map[string]*Stat, script []byte) (*Stat, string) {
    var addr = addrindex.Address(script)
    if addr == "" { return nil, "" }
    var s = deltas[addr]
    if s == nil {
        var _, kind, _ = addrindex.Decode(addr)
        s = &Stat{Type: kind}
        deltas[addr] = s
    }
    return s, addr
}

// touch counts a transaction once for an address and widens its first and last
// dates.
func touch(s *Stat, seen map[string]bool, addr string, when int64) {
    if !seen[addr] {
        seen[addr] = true
        s.Txs++
    }
    if when <= 0 { return }
    if s.First == 0 || when < s.First { s.First = when }
    if when > s.Last { s.Last = when }
}
