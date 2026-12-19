package main

import "fmt"
import "strconv"
import "time"
import "bitnsbot/addrindex"
import "bitnsbot/logging"

// activeDDL creates the table of busy addresses: the address and its
// transaction count.
const activeDDL = `create table if not exists active (addr TEXT PRIMARY KEY, txs INTEGER NOT NULL)`

// activeMin is how many transactions an address needs before it counts as
// active.
var activeMin = 1000

// actbuild reads Core's raw block files, counts for every address the
// transactions that paid to it, and writes the ones past activeMin to the
// active table. Every run reads every file, since the counts are kept only in
// memory.
func actbuild(opt *options) {
    if opt.blocks == "" {
        logging.Fatal("actbuild needs -blocks pointing at Core's blocks directory")
    }
    var files, err = blockFiles(opt.blocks)
    if err != nil { logging.Fatal("%v", err) }
    var key, kerr = xorKey(opt.blocks)
    if kerr != nil { logging.Fatal("read xor.dat: %v", kerr) }
    if _, err := db.Exec(activeDDL); err != nil { logging.Fatal("create the active table: %v", err) }
    fmt.Printf("Scanning %d files in %s for addresses in more than %d transactions\n",
        len(files), opt.blocks, activeMin)
    var started = time.Now()
    var counts = newCounter(opt.addrs, uint32(activeMin))
    var blocks, scripts int
    for i, name := range files {
        var b, s, serr = countFile(name, key, counts)
        if serr != nil {
            logging.Fatal("actbuild: %v", serr)
        }
        blocks += b
        scripts += s
        logging.Info("actbuild: file %d of %d: %d blocks, %s addresses known, %d past %d, %s",
            i, len(files)-1, b, group(int64(counts.entries())), len(counts.qualified), activeMin,
            progress(started, 0, i, len(files)-1, counts.entries()))
    }
    var active = counts.active()
    if err := storeActive(active); err != nil {
        logging.Fatal("actbuild: write results: %v", err)
    }
    var elapsed = time.Since(started)
    fmt.Printf("Read %d blocks and %s outputs in %s: %s addresses, %d in more than %d transactions\n",
        blocks, group(int64(scripts)), took(elapsed), group(int64(counts.entries())), len(active), activeMin)
}

// countFile reads one blk file, counting each address once per transaction
// that pays it.
func countFile(name string, key []byte, counts *counter) (blocks, scripts int, err error) {
    var r, oerr = openBlockFile(name, key)
    if oerr != nil { return 0, 0, oerr }
    defer r.Close()
    var seen = map[string]bool{}
    for {
        var raw, rerr = r.next()
        if rerr != nil { return blocks, scripts, fmt.Errorf("%s: %w", name, rerr) }
        if raw == nil { break }
        blocks++
        var txs, ok = parseBlockOutputs(raw)
        if !ok {
            logging.Warn("actbuild: could not parse a block in %s", name)
            continue
        }
        for _, outputs := range txs {
            clear(seen)
            for _, o := range outputs {
                if len(o.Script) == 0 || seen[string(o.Script)] { continue }
                seen[string(o.Script)] = true
                scripts++
                counts.add(o.Script)
            }
        }
    }
    return blocks, scripts, nil
}

// storeActive writes the qualifying addresses in one transaction, replacing
// the count of one already there. A script with no address is skipped.
func storeActive(active map[string]uint32) error {
    var tx, err = db.Begin()
    if err != nil { return err }
    defer tx.Rollback()
    var stmt, perr = tx.Prepare(`insert into active (addr, txs) values (?, ?)
        on conflict(addr) do update set txs = excluded.txs`)
    if perr != nil { return perr }
    defer stmt.Close()
    for script, n := range active {
        var addr = addrindex.Address([]byte(script))
        if addr == "" { continue }
        if _, err := stmt.Exec(addr, int64(n)); err != nil { return err }
    }
    return tx.Commit()
}

// progress renders the scan's progress line, with its rate over the whole run
// and an ETA.
func progress(started time.Time, first, done, tip, addrs int) string {
    var elapsed = time.Since(started)
    if elapsed <= 0 { return "" }
    var out = fmt.Sprintf("%s addr/sec", group(rate(addrs, elapsed)))
    var blocks = done - first + 1
    if blocks > 0 && done < tip {
        var perBlock = elapsed / time.Duration(blocks)
        out += ", ETA " + took(time.Duration(tip-done)*perBlock)
    }
    return out
}

// rate is a per-second figure, rounded, for a count over an elapsed time.
func rate(n int, elapsed time.Duration) int64 {
    if elapsed <= 0 { return 0 }
    return int64(float64(n)/elapsed.Seconds() + 0.5)
}

// group renders a count with spaces between thousands.
func group(n int64) string {
    var digits = strconv.FormatInt(n, 10)
    var out []byte
    for i := range digits {
        if i > 0 && (len(digits)-i)%3 == 0 { out = append(out, ' ') }
        out = append(out, digits[i])
    }
    return string(out)
}
