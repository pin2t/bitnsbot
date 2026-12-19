// Command addrstat builds and queries the bot's per-address statistics from
// the command line. It shares the bot's table and cursor, so -db can be the
// bot's own database.
//
// Usage:
//
//	addrstat build -db bitnsbot.sqlite -coreURL http://127.0.0.1:8332 -coreCookie ./cookie
//	addrstat query -db bitnsbot.sqlite -coreURL http://127.0.0.1:8332 -coreCookie ./cookie <address>
//
// build reads blocks in parallel from the cursor to five below the tip, sums
// them in memory into range files of -rows addresses, merges the files and
// adds the result to the addrstat table. query prints what the table holds for
// one address.
package main

import "cmp"
import "context"
import "database/sql"
import "errors"
import "flag"
import "fmt"
import "io"
import "os"
import "os/signal"
import "path/filepath"
import "regexp"
import "runtime"
import "slices"
import "strconv"
import "strings"
import "sync"
import "syscall"
import "time"
import _ "modernc.org/sqlite"
import "bitnsbot/addrstat"
import "bitnsbot/core"
import "bitnsbot/cursors"
import "bitnsbot/logging"
import "bitnsbot/progress"

// options are the flags both commands share.
type options struct {
    db      string
    dir     string
    rows    int64
    url     string
    user    string
    pass    string
    cookie  string
    verbose int
}

func flags(fs *flag.FlagSet) *options {
    var o = &options{}
    fs.StringVar(&o.db, "db", "", "the SQLite database holding the addrstat table")
    fs.StringVar(&o.dir, "dir", "", "build: the directory range files are written to and merged in (default: the database's)")
    fs.Int64Var(&o.rows, "rows", 100_000_000, "build: how many addresses a range is summed in memory before it is written to disk")
    fs.StringVar(&o.url, "coreURL", "http://127.0.0.1:8332", "Bitcoin Core JSON-RPC URL")
    fs.StringVar(&o.user, "coreUser", "", "Bitcoin Core RPC username (or use -coreCookie)")
    fs.StringVar(&o.pass, "corePass", "", "Bitcoin Core RPC password (or use -coreCookie)")
    fs.StringVar(&o.cookie, "coreCookie", "", "path to Bitcoin Core's .cookie file")
    fs.IntVar(&o.verbose, "verbose", 1, "log level: 0 quiet, 1 progress, 2 every request")
    return o
}

func usage() {
    fmt.Fprintln(os.Stderr, "usage: addrstat <command> -db <database> [flags] [address]")
    fmt.Fprintln(os.Stderr, "")
    fmt.Fprintln(os.Stderr, "commands:")
    fmt.Fprintln(os.Stderr, "  build  catch the statistics up from their cursor to the chain tip")
    fmt.Fprintln(os.Stderr, "  query  print the statistics held for an address")
}

func main() {
    if len(os.Args) < 2 {
        usage()
        os.Exit(2)
    }
    var cmd = os.Args[1]
    if cmd != "build" && cmd != "query" {
        fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
        usage()
        os.Exit(2)
    }
    var fs = flag.NewFlagSet(cmd, flag.ExitOnError)
    var opt = flags(fs)
    fs.Parse(os.Args[2:])
    logging.SetVerbose(opt.verbose)
    if opt.db == "" { logging.Fatal("%s needs -db naming the SQLite database", cmd) }
    if cmd == "query" && fs.NArg() != 1 {
        fmt.Fprintln(os.Stderr, "query needs exactly one address")
        os.Exit(2)
    }
    var handle, err = openDB(opt.db, cmd == "query")
    if err != nil { logging.Fatal("open %s: %v", opt.db, err) }
    defer handle.Close()
    switch cmd {
    case "build":
        if berr := build(opt, handle, os.Stdout); berr != nil { logging.Fatal("build: %v", berr) }
    case "query":
        var found, qerr = query(opt, fs.Arg(0), os.Stdout)
        if qerr != nil { logging.Fatal("query: %v", qerr) }
        if !found {
            handle.Close()
            os.Exit(1)
        }
    }
}

// openDB opens the database and creates the tables when they are missing, with
// SQLite's scratch files beside it. With existing set, a file that is not
// there is an error.
func openDB(path string, existing bool) (*sql.DB, error) {
    if existing {
        if _, err := os.Stat(path); err != nil { return nil, err }
    }
    os.Setenv("SQLITE_TMPDIR", filepath.Dir(path))
    var handle, err = sql.Open("sqlite", "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(10000)")
    if err != nil { return nil, err }
    if cerr := cursors.Init(handle); cerr != nil {
        handle.Close()
        return nil, cerr
    }
    if aerr := addrstat.Init(handle); aerr != nil {
        handle.Close()
        return nil, aerr
    }
    return handle, nil
}

// behind is how far below the tip a build stops.
const behind = 5

// attempts is how many times a block is asked for before it is skipped.
const attempts = 5

// retryDelay is the first wait between two tries at a block. It doubles after
// each.
var retryDelay = time.Second

// workers is how many goroutines read blocks at once.
var workers = max(1, runtime.GOMAXPROCS(0)-2)

// progressEvery is how many applied blocks a progress line covers.
const progressEvery = 1000

// onConflict adds an insert's movements to the row an address already has, as
// addrstat's own clause does.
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

// rangeSchema is the table of an in-memory stage and of a range file:
// addrstat's columns, without its indexes.
const rangeSchema = `create table addrstat (addr TEXT PRIMARY KEY, type TEXT NOT NULL, balance INTEGER NOT NULL,
    recv INTEGER NOT NULL, sent INTEGER NOT NULL, flow INTEGER NOT NULL, fees INTEGER NOT NULL,
    txs INTEGER NOT NULL, first INTEGER NOT NULL, last INTEGER NOT NULL) without rowid`

// upsert applies one address's movements in one block to a stage.
const upsert = `insert into addrstat (addr, type, balance, recv, sent, flow, fees, txs, first, last)
    values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)` + onConflict

// mergeRows sums two attached range files, a and b, into an empty table in
// address order.
const mergeRows = `insert into addrstat (addr, type, balance, recv, sent, flow, fees, txs, first, last)
    select addr, max(type), sum(recv) - sum(sent), sum(recv), sum(sent), sum(recv) + sum(sent), sum(fees), sum(txs),
        coalesce(min(nullif(first, 0)), 0), max(last)
    from (select addr, type, recv, sent, fees, txs, first, last from a.addrstat
        union all select addr, type, recv, sent, fees, txs, first, last from b.addrstat order by addr)
    group by addr`

// installRows adds an attached range file, r, to the database's addrstat
// table.
const installRows = `insert into addrstat (addr, type, balance, recv, sent, flow, fees, txs, first, last)
    select addr, type, balance, recv, sent, flow, fees, txs, first, last from r.addrstat where true` + onConflict

// rangeFile matches a range file's name, and its temporary one.
var rangeFile = regexp.MustCompile(`^range(\d+)\.\.(\d+)\.db(\.tmp)?$`)

// fetched is one block's movements per address, or why it could not be read.
type fetched struct {
    deltas map[string]*addrstat.Stat
    err    error
}

// job is a height for a worker to read and the slot its result goes in.
type job struct {
    height int64
    slot   chan fetched
}

// span is a range file: its path and the blocks from..to whose movements it
// holds, summed per address.
type span struct {
    from int64
    to   int64
    path string
}

// build builds the statistics from the cursor to behind blocks below the tip:
// collect writes range files, mergeAll merges them into one, and install adds
// it to addrstat. A stopped build carries on from its range files. The blocks
// that could not be read are skipped and listed at the end.
func build(opt *options, handle *sql.DB, out io.Writer) error {
    if opt.rows < 1 { return errors.New("-rows must be at least 1") }
    if err := core.Init(opt.url, opt.user, opt.pass, opt.cookie); err != nil { return err }
    var tctx, tcancel = context.WithTimeout(context.Background(), 30*time.Second)
    var tip, err = core.GetBlockCount(tctx)
    tcancel()
    if err != nil { return fmt.Errorf("Core RPC is unreachable at %s: %w", opt.url, err) }
    var from int64
    if h, ok := cursors.Get(cursors.AddrStat); ok { from = h + 1 }
    var dir = opt.dir
    if dir == "" { dir = filepath.Dir(opt.db) }
    var done, rerr = ranges(dir)
    if rerr != nil { return rerr }
    var next = from
    for _, s := range done {
        if s.from != next { return fmt.Errorf("%s does not start at block %d, the next one the statistics need", s.path, next) }
        next = s.to + 1
    }
    var to = tip - behind
    if next > to && len(done) == 0 {
        fmt.Fprintf(out, "Statistics are already within %d blocks of the tip (block %d), %d addresses\n", behind, tip, addrstat.Count())
        return nil
    }
    var ctx, stop = signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
    defer stop()
    context.AfterFunc(ctx, stop)
    var started = time.Now()
    if next <= to {
        fmt.Fprintf(out, "Collecting blocks %d..%d on %d workers into range files of %d addresses in %s\n", next, to, workers, opt.rows, dir)
        var skipped, cerr = collect(ctx, next, to, dir, opt.rows, out)
        if len(skipped) > 0 { fmt.Fprintf(out, "Skipped %d blocks: %v\n", len(skipped), skipped) }
        if cerr != nil { return cerr }
    }
    var last, merr = mergeAll(ctx, dir, out)
    if merr != nil { return merr }
    if ierr := install(ctx, handle, last, out); ierr != nil { return ierr }
    fmt.Fprintf(out, "Collected %d blocks up to %d in %s, %d addresses\n",
        last.to-from+1, last.to, took(time.Since(started)), addrstat.Count())
    return nil
}

// collect reads blocks from..to on the workers and applies them in height
// order to an in-memory stage, writing it to a range file each time it holds
// rows addresses and at the end. It returns the heights it skipped. A
// cancelled context stops the reading, and what was read is still written.
func collect(parent context.Context, from, to int64, dir string, rows int64, out io.Writer) ([]int64, error) {
    var st, err = newStage(from)
    if err != nil { return nil, err }
    defer func() { st.close() }()
    var ctx, cancel = context.WithCancel(parent)
    defer cancel()
    var jobs = make(chan job)
    var order = make(chan chan fetched, workers*4)
    var wg sync.WaitGroup
    for range workers {
        wg.Go(func() {
            for j := range jobs { j.slot <- read(ctx, j.height) }
        })
    }
    go func() {
        defer close(order)
        defer close(jobs)
        for h := from; h <= to && ctx.Err() == nil; h++ {
            var slot = make(chan fetched, 1)
            order <- slot
            jobs <- job{height: h, slot: slot}
        }
    }()
    var prog = progress.New("addrstat", from, to)
    var skipped []int64
    var failure error
    var chunk = from
    var h = from
    for slot := range order {
        if failure != nil { continue }
        var f = <-slot
        if f.err != nil && ctx.Err() != nil {
            failure = fmt.Errorf("stopped at block %d: %w", h, ctx.Err())
            cancel()
            continue
        }
        if f.err != nil {
            fmt.Fprintf(out, "Skipping block %d: %v\n", h, f.err)
            skipped = append(skipped, h)
        }
        var full, aerr = st.add(f.deltas, rows)
        if aerr != nil {
            failure = fmt.Errorf("apply block %d: %w", h, aerr)
            st.close()
            cancel()
            continue
        }
        if full && h < to {
            if derr := st.dump(dir, h, out); derr != nil {
                failure = derr
                cancel()
                continue
            }
            var fresh, nerr = newStage(h + 1)
            if nerr != nil {
                failure = nerr
                cancel()
                continue
            }
            st = fresh
        }
        if h-chunk+1 >= progressEvery || h == to {
            prog.Update(chunk, h)
            chunk = h + 1
        }
        h++
    }
    if failure == nil && h <= to { failure = fmt.Errorf("stopped at block %d: %w", h, context.Cause(ctx)) }
    wg.Wait()
    if st.handle != nil && h > st.from { failure = errors.Join(failure, st.dump(dir, h-1, out)) }
    return skipped, failure
}

// stage is the in-memory database one range of blocks is summed in. from is
// its first block, and bound an upper bound on how many addresses it holds.
type stage struct {
    handle *sql.DB
    conn   *sql.Conn
    tx     *sql.Tx
    stmt   *sql.Stmt
    from   int64
    bound  int64
}

// newStage opens an empty in-memory database for the blocks from `from` on, on
// one pinned connection. Its 64 KB pages keep its memory use down.
func newStage(from int64) (*stage, error) {
    var handle, err = sql.Open("sqlite", "file::memory:?_pragma=page_size(65536)")
    if err != nil { return nil, err }
    handle.SetMaxOpenConns(1)
    var s = &stage{handle: handle, from: from}
    s.conn, err = handle.Conn(context.Background())
    if err == nil { s.tx, err = s.conn.BeginTx(context.Background(), nil) }
    if err == nil { _, err = s.tx.Exec(rangeSchema) }
    if err == nil { s.stmt, err = s.tx.Prepare(upsert) }
    if err != nil {
        s.close()
        return nil, err
    }
    return s, nil
}

// add applies one block's movements and reports whether the stage holds limit
// addresses.
func (s *stage) add(deltas map[string]*addrstat.Stat, limit int64) (bool, error) {
    for addr, d := range deltas {
        if _, err := s.stmt.Exec(addr, d.Type, d.Recv-d.Sent, d.Recv, d.Sent, d.Recv+d.Sent, d.Fees, d.Txs,
            d.First, d.Last); err != nil {
            return false, err
        }
    }
    s.bound += int64(len(deltas))
    if s.bound < limit { return false, nil }
    if err := s.tx.QueryRow("select count(*) from addrstat").Scan(&s.bound); err != nil { return false, err }
    return s.bound >= limit, nil
}

// dump writes the stage, blocks s.from..to, to its range file in dir and
// closes it.
func (s *stage) dump(dir string, to int64, out io.Writer) error {
    defer s.close()
    var started = time.Now()
    var n int64
    if cerr := s.tx.QueryRow("select count(*) from addrstat").Scan(&n); cerr != nil { return cerr }
    if terr := s.tx.Commit(); terr != nil { return terr }
    var path = rangeName(dir, s.from, to)
    if _, verr := s.conn.ExecContext(context.Background(), "vacuum into ?", path+".tmp"); verr != nil {
        return fmt.Errorf("write %s: %w", path, verr)
    }
    if perr := place(path); perr != nil { return perr }
    fmt.Fprintf(out, "Wrote blocks %d..%d to %s, %d addresses in %s\n", s.from, to, filepath.Base(path), n, took(time.Since(started)))
    return nil
}

// close frees the stage's memory. A second call does nothing.
func (s *stage) close() {
    if s.handle == nil { return }
    if s.tx != nil { s.tx.Rollback() }
    if s.conn != nil { s.conn.Close() }
    s.handle.Close()
    s.handle = nil
}

// mergeAll merges the range files in dir two at a time, in rounds, until one
// is left, and returns it.
func mergeAll(ctx context.Context, dir string, out io.Writer) (span, error) {
    for {
        var all, err = ranges(dir)
        if err != nil { return span{}, err }
        if len(all) == 0 { return span{}, fmt.Errorf("no range files in %s", dir) }
        if len(all) == 1 { return all[0], nil }
        for i := 0; i+1 < len(all); i += 2 {
            if merr := merge(ctx, all[i], all[i+1], out); merr != nil { return span{}, merr }
        }
    }
}

// merge sums two adjacent range files into one covering both and deletes them.
func merge(ctx context.Context, a, b span, out io.Writer) error {
    var started = time.Now()
    var path = rangeName(filepath.Dir(a.path), a.from, b.to)
    var handle, err = sql.Open("sqlite", "file:"+path+".tmp?_pragma=journal_mode(OFF)&_pragma=synchronous(OFF)")
    if err != nil { return err }
    defer handle.Close()
    handle.SetMaxOpenConns(1)
    var conn, cerr = handle.Conn(ctx)
    if cerr != nil { return cerr }
    defer conn.Close()
    if _, serr := conn.ExecContext(ctx, rangeSchema); serr != nil { return serr }
    if _, aerr := conn.ExecContext(ctx, "attach ? as a", a.path); aerr != nil { return aerr }
    if _, berr := conn.ExecContext(ctx, "attach ? as b", b.path); berr != nil { return berr }
    var res, merr = conn.ExecContext(ctx, mergeRows)
    if merr != nil { return fmt.Errorf("merge %s and %s: %w", filepath.Base(a.path), filepath.Base(b.path), merr) }
    var n, _ = res.RowsAffected()
    conn.Close()
    handle.Close()
    if perr := place(path); perr != nil { return perr }
    if rerr := os.Remove(a.path); rerr != nil { return rerr }
    if rerr := os.Remove(b.path); rerr != nil { return rerr }
    fmt.Fprintf(out, "Merged %s and %s into %s, %d addresses in %s\n",
        filepath.Base(a.path), filepath.Base(b.path), filepath.Base(path), n, took(time.Since(started)))
    return nil
}

// install adds the last range file to the addrstat table, clears recaddrstat
// and moves the cursor to the file's last block, in one transaction, and then
// deletes the file. Into an empty table the ranking indexes are dropped first
// and rebuilt after.
func install(ctx context.Context, handle *sql.DB, r span, out io.Writer) error {
    var started = time.Now()
    var conn, err = handle.Conn(ctx)
    if err != nil { return err }
    defer conn.Close()
    if _, aerr := conn.ExecContext(ctx, "attach ? as r", r.path); aerr != nil { return aerr }
    defer conn.ExecContext(context.Background(), "detach r")
    var empty bool
    if qerr := conn.QueryRowContext(ctx, "select not exists (select 1 from addrstat)").Scan(&empty); qerr != nil { return qerr }
    var tx, terr = conn.BeginTx(ctx, nil)
    if terr != nil { return terr }
    defer tx.Rollback()
    if empty {
        for _, index := range []string{"addrstat_balance", "addrstat_txs", "addrstat_last"} {
            if _, derr := tx.ExecContext(ctx, "drop index if exists "+index); derr != nil { return derr }
        }
    }
    var res, ierr = tx.ExecContext(ctx, installRows)
    if ierr != nil { return fmt.Errorf("install %s: %w", filepath.Base(r.path), ierr) }
    var n, _ = res.RowsAffected()
    if _, derr := tx.ExecContext(ctx, "delete from recaddrstat"); derr != nil { return derr }
    if serr := cursors.Set(tx, cursors.AddrStat, r.to); serr != nil { return serr }
    if cerr := tx.Commit(); cerr != nil { return cerr }
    fmt.Fprintf(out, "Installed %s, %d addresses, in %s\n", filepath.Base(r.path), n, took(time.Since(started)))
    if empty {
        var indexed = time.Now()
        if nerr := addrstat.Init(handle); nerr != nil { return fmt.Errorf("index addrstat: %w", nerr) }
        fmt.Fprintf(out, "Indexed the addresses in %s\n", took(time.Since(indexed)))
    }
    return os.Remove(r.path)
}

// ranges lists the range files in dir in height order, deleting temporary
// files and files another one covers. Files that overlap otherwise are an
// error.
func ranges(dir string) ([]span, error) {
    var entries, err = os.ReadDir(dir)
    if err != nil { return nil, err }
    var all []span
    for _, e := range entries {
        var m = rangeFile.FindStringSubmatch(e.Name())
        if m == nil || !e.Type().IsRegular() { continue }
        var path = filepath.Join(dir, e.Name())
        if m[3] != "" {
            if rerr := os.Remove(path); rerr != nil { return nil, rerr }
            continue
        }
        var from, _ = strconv.ParseInt(m[1], 10, 64)
        var to, _ = strconv.ParseInt(m[2], 10, 64)
        if to < from { return nil, fmt.Errorf("range file %s ends before it starts", path) }
        all = append(all, span{from: from, to: to, path: path})
    }
    slices.SortFunc(all, func(a, b span) int { return cmp.Or(cmp.Compare(a.from, b.from), cmp.Compare(b.to, a.to)) })
    var kept []span
    for _, s := range all {
        var n = len(kept)
        if n == 0 || s.from > kept[n-1].to {
            kept = append(kept, s)
            continue
        }
        if s.to > kept[n-1].to { return nil, fmt.Errorf("range files %s and %s overlap", kept[n-1].path, s.path) }
        if rerr := os.Remove(s.path); rerr != nil { return nil, rerr }
    }
    return kept, nil
}

// rangeName is the range file in dir holding blocks from..to.
func rangeName(dir string, from, to int64) string {
    return filepath.Join(dir, fmt.Sprintf("range%06d..%06d.db", from, to))
}

// place syncs a finished range file and moves it from its temporary name to
// path.
func place(path string) error {
    var f, err = os.Open(path + ".tmp")
    if err != nil { return err }
    var serr = f.Sync()
    f.Close()
    if serr != nil { return serr }
    return os.Rename(path+".tmp", path)
}

// read asks the node for block h up to `attempts` times and works out what it
// moved.
func read(ctx context.Context, h int64) fetched {
    var delay = retryDelay
    var last error
    for try := 1; try <= attempts; try++ {
        var blk, err = core.BlockAt(ctx, int(h))
        if err == nil { return fetched{deltas: addrstat.Deltas(blk)} }
        last = err
        if try == attempts { break }
        select {
        case <-time.After(delay):
        case <-ctx.Done():
            return fetched{err: ctx.Err()}
        }
        delay *= 2
    }
    return fetched{err: fmt.Errorf("%d attempts: %w", attempts, last)}
}

// query prints the statistics held for an address, false when there are none.
func query(opt *options, address string, out io.Writer) (bool, error) {
    var at, built = addrstat.Height()
    if !built { return false, errors.New("the statistics have never been built — run addrstat build first") }
    var stat, ok = addrstat.Get(address)
    if !ok {
        fmt.Fprintf(out, "No statistics for %s as of block %d\n", address, at)
        fmt.Fprint(out, current(opt, at))
        return false, nil
    }
    var rows = [][2]string{
        {"Address:", address},
        {"Type:", stat.Type},
        {"Balance:", sats(stat.Balance)},
        {"Received:", sats(stat.Recv)},
        {"Sent:", sats(stat.Sent)},
        {"Flow:", sats(stat.Flow)},
        {"Fees:", sats(stat.Fees)},
        {"Transactions:", group(stat.Txs)},
        {"First tx:", stamp(stat.First)},
        {"Last tx:", stamp(stat.Last)},
        {"As of block:", group(at)},
    }
    for _, r := range rows { fmt.Fprintf(out, "%-14s %s\n", r[0], r[1]) }
    fmt.Fprint(out, current(opt, at))
    return true, nil
}

// current is the line saying how far the statistics are behind the node's tip,
// "" when they are not or the node did not answer.
func current(opt *options, at int64) string {
    if opt.url == "" { return "" }
    if err := core.Init(opt.url, opt.user, opt.pass, opt.cookie); err != nil { return "" }
    var ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
    defer cancel()
    var tip, err = core.GetBlockCount(ctx)
    if err != nil || tip <= at { return "" }
    return fmt.Sprintf("The node's tip is block %s, %s blocks ahead — run addrstat build to catch up\n", group(tip), group(tip-at))
}

func sats(n int64) string { return group(n) + " sat" }

// group renders a number with spaces between thousands.
func group(n int64) string {
    var sign = ""
    if n < 0 {
        sign = "-"
        n = -n
    }
    var digits = strconv.FormatInt(n, 10)
    var b strings.Builder
    for i, c := range digits {
        if i > 0 && (len(digits)-i)%3 == 0 { b.WriteByte(' ') }
        b.WriteRune(c)
    }
    return sign + b.String()
}

func stamp(unix int64) string {
    if unix <= 0 { return "unknown" }
    return strings.ToLower(time.Unix(unix, 0).UTC().Format("2 Jan 2006 15:04"))
}

// took renders a duration for a person to read.
func took(d time.Duration) string {
    switch {
    case d < time.Minute:
        return fmt.Sprintf("%.0f sec", d.Seconds())
    case d < time.Hour:
        return fmt.Sprintf("%d min %d sec", int(d.Minutes()), int(d.Seconds())%60)
    default:
        return fmt.Sprintf("%d h %d min", int(d.Hours()), int(d.Minutes())%60)
    }
}
