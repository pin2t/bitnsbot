package main

import "database/sql"
import "encoding/hex"
import "os"
import "path/filepath"
import "strings"
import "testing"
import "time"
import "bitnsbot/addrindex"

// What the fixture's addresses hold at the tip: payScript its 10000 of change,
// and otherScript its coinbases less the one it spent plus 10000.
const wantPay = 10000
const wantOther = 4*coinbaseSat - coinbaseSat + 10000

func richOptions(t *testing.T, url string) *options {
    return &options{db: filepath.Join(t.TempDir(), "rich.db"), url: url,
        shards: 4, batch: 2, fetch: 2, tmp: filepath.Join(t.TempDir(), "shards")}
}

// richRows reads the rich table.
func richRows(t *testing.T, path string) map[string]int64 {
    t.Helper()
    return query(t, path, "select addr, balance from rich")
}

// balanceRows reads the stored balances, keyed by the script as hex.
func balanceRows(t *testing.T, path string) map[string]int64 {
    t.Helper()
    var db, err = sql.Open("sqlite", "file:"+path+"?mode=ro")
    if err != nil { t.Fatalf("open %s: %v", path, err) }
    defer db.Close()
    var rows, qerr = db.Query("select script, balance from balances")
    if qerr != nil { t.Fatalf("query balances: %v", qerr) }
    defer rows.Close()
    var out = map[string]int64{}
    for rows.Next() {
        var script []byte
        var balance int64
        if err := rows.Scan(&script, &balance); err != nil { t.Fatalf("scan: %v", err) }
        out[hex.EncodeToString(script)] = balance
    }
    return out
}

func query(t *testing.T, path, sqlText string) map[string]int64 {
    t.Helper()
    var db, err = sql.Open("sqlite", "file:"+path+"?mode=ro")
    if err != nil { t.Fatalf("open %s: %v", path, err) }
    defer db.Close()
    var rows, qerr = db.Query(sqlText)
    if qerr != nil { t.Fatalf("%s: %v", sqlText, qerr) }
    defer rows.Close()
    var out = map[string]int64{}
    for rows.Next() {
        var key string
        var value int64
        if err := rows.Scan(&key, &value); err != nil { t.Fatalf("scan: %v", err) }
        out[key] = value
    }
    return out
}

func storedHeight(t *testing.T, path, key string) int {
    t.Helper()
    var store, err = openRich(path)
    if err != nil { t.Fatalf("open: %v", err) }
    defer store.close()
    var h, ok, herr = store.height(key)
    if herr != nil { t.Fatalf("height %s: %v", key, herr) }
    if !ok { return -1 }
    return h
}

// A build over the fake node writes what each address holds. A script with no
// address stays in the state only, and the working directory is removed.
func TestRichBuild(t *testing.T) {
    var srv = fakeCore(t, 3)
    var opt = richOptions(t, srv.URL)
    var out = capture(t, func() {
        if err := richbuild(opt); err != nil { t.Fatalf("richbuild: %v", err) }
    })
    if !strings.Contains(out, "blocks 0..3") {
        t.Errorf("richbuild did not report its range: %q", out)
    }
    var rich = richRows(t, opt.db)
    if len(rich) != 2 {
        t.Fatalf("rich = %v, want exactly the two addresses that hold coins", rich)
    }
    if got := rich[addrindex.Address(payScript)]; got != wantPay {
        t.Errorf("%s holds %d, want %d", addrindex.Address(payScript), got, wantPay)
    }
    if got := rich[addrindex.Address(otherScript)]; got != wantOther {
        t.Errorf("%s holds %d, want %d", addrindex.Address(otherScript), got, wantOther)
    }
    var balances = balanceRows(t, opt.db)
    if got := balances[hex.EncodeToString(opReturnScript)]; got != 500 {
        t.Errorf("the addressless script holds %d in balances, want 500", got)
    }
    if len(balances) != 3 {
        t.Errorf("balances = %v, want the three funded scripts", balances)
    }
    if h := storedHeight(t, opt.db, "height"); h != 3 {
        t.Errorf("stored height = %d, want the tip 3", h)
    }
    if h := storedHeight(t, opt.db, "rich"); h != 3 {
        t.Errorf("rich was built at %d, want 3", h)
    }
    if _, err := os.Stat(opt.tmp); !os.IsNotExist(err) {
        t.Errorf("the shard directory %s outlived the run", opt.tmp)
    }
}

// A second run at the tip scans nothing.
func TestRichBuildAtTip(t *testing.T) {
    var srv = fakeCore(t, 3)
    var opt = richOptions(t, srv.URL)
    capture(t, func() {
        if err := richbuild(opt); err != nil { t.Fatalf("first run: %v", err) }
    })
    var out = capture(t, func() {
        if err := richbuild(opt); err != nil { t.Fatalf("second run: %v", err) }
    })
    if !strings.Contains(out, "already at block 3") {
        t.Errorf("a second run should be a no-op, got %q", out)
    }
}

// Stopping short of the tip and running again gives the same balances as one
// run.
func TestRichBuildCarriesBalancesForward(t *testing.T) {
    var srv = fakeCore(t, 3)
    var whole = richOptions(t, srv.URL)
    capture(t, func() {
        if err := richbuild(whole); err != nil { t.Fatalf("whole: %v", err) }
    })
    var parts = richOptions(t, srv.URL)
    parts.to = 1
    capture(t, func() {
        if err := richbuild(parts); err != nil { t.Fatalf("to block 1: %v", err) }
    })
    if h := storedHeight(t, parts.db, "height"); h != 1 {
        t.Fatalf("stopped at %d, want block 1", h)
    }
    if got := richRows(t, parts.db)[addrindex.Address(payScript)]; got != 20000 {
        t.Errorf("after block 1 the address holds %d, want the 20000 it was paid", got)
    }
    parts.to = 0
    var out = capture(t, func() {
        if err := richbuild(parts); err != nil { t.Fatalf("rest of the chain: %v", err) }
    })
    if !strings.Contains(out, "Carried") {
        t.Errorf("the second run should carry the stored balances forward: %q", out)
    }
    if !strings.Contains(out, "blocks 2..3") {
        t.Errorf("the second run should only read what is new: %q", out)
    }
    var got, want = richRows(t, parts.db), richRows(t, whole.db)
    if len(got) != len(want) {
        t.Fatalf("two runs = %v, one run = %v", got, want)
    }
    for addr, balance := range want {
        if got[addr] != balance {
            t.Errorf("%s holds %d after two runs, %d after one", addr, got[addr], balance)
        }
    }
}

// -min limits rich and not the stored balances.
func TestRichBuildMinimum(t *testing.T) {
    var srv = fakeCore(t, 3)
    var opt = richOptions(t, srv.URL)
    opt.min = wantPay + 1
    capture(t, func() {
        if err := richbuild(opt); err != nil { t.Fatalf("richbuild: %v", err) }
    })
    var rich = richRows(t, opt.db)
    if _, ok := rich[addrindex.Address(payScript)]; ok {
        t.Errorf("rich = %v; the address below -min should not be in it", rich)
    }
    if got := rich[addrindex.Address(otherScript)]; got != wantOther {
        t.Errorf("rich = %v; the address above -min should be", rich)
    }
    if len(balanceRows(t, opt.db)) != 3 {
        t.Errorf("balances = %v, want all three funded scripts", balanceRows(t, opt.db))
    }
}

// A missing -db is an error.
func TestRichBuildNeedsADatabase(t *testing.T) {
    var srv = fakeCore(t, 3)
    var opt = richOptions(t, srv.URL)
    opt.db = ""
    if err := richbuild(opt); err == nil {
        t.Error("richbuild without -db should say so, not write somewhere of its own choosing")
    }
}

// voided does nothing on other chains.
func TestVoidedIsMainnetOnly(t *testing.T) {
    var blocks = chainBlocks()
    for _, height := range []int{0, 91722, 91812} {
        if got := voided("main", height, blocks[0]); len(got) != 1 {
            t.Errorf("mainnet block %d: voided %d outputs, want the coinbase's one", height, len(got))
        }
        if got := voided("regtest", height, blocks[0]); got != nil {
            t.Errorf("regtest block %d: voided %v, want nothing", height, got)
        }
    }
    if got := voided("main", 91721, blocks[0]); got != nil {
        t.Errorf("an ordinary block voided %v, want nothing", got)
    }
}

// A shard returns exactly the records put in it, and one script's records are
// all in one shard.
func TestShardsRoundTrip(t *testing.T) {
    var dir = filepath.Join(t.TempDir(), "shards")
    var sh, err = newShards(dir, 8, 4)
    if err != nil { t.Fatalf("newShards: %v", err) }
    defer sh.remove()
    var want = map[string]int64{}
    var scripts = []string{string(payScript), string(otherScript), strings.Repeat("x", 300)}
    for i, script := range scripts {
        for n := 0; n < 10; n++ {
            var sat = int64((i+1)*1000 - n*7)
            if n%3 == 0 { sat = -sat }
            want[script] += sat
            if err := sh.put(script, sat); err != nil { t.Fatalf("put: %v", err) }
        }
    }
    if err := sh.flush(); err != nil { t.Fatalf("flush: %v", err) }
    var got = map[string]int64{}
    for i := 0; i < 8; i++ {
        if err := sh.each(i, func(script []byte, sat int64) error {
            got[string(script)] += sat
            return nil
        }); err != nil {
            t.Fatalf("each %d: %v", i, err)
        }
    }
    if len(got) != len(want) { t.Fatalf("read back %d scripts, want %d", len(got), len(want)) }
    for script, sat := range want {
        if got[script] != sat {
            t.Errorf("script %.10q summed to %d, want %d", script, got[script], sat)
        }
    }
    for i := 0; i < 8; i++ {
        var seen = map[string]bool{}
        sh.each(i, func(script []byte, sat int64) error {
            seen[string(script)] = true
            return nil
        })
        for script := range seen {
            if int(fnvHash(script)%8) != i {
                t.Errorf("script %.10q was written to shard %d", script, i)
            }
        }
    }
}

// The progress line has a rate, and an ETA when the node's transaction count
// is known.
func TestReadingReportsRateAndETA(t *testing.T) {
    var started = time.Now().Add(-10 * time.Second)
    var got = reading(started, 1000, 4000)
    for _, want := range []string{"100 tx/sec", "25.0% of 4 000 transactions", "ETA 30 sec"} {
        if !strings.Contains(got, want) {
            t.Errorf("reading = %q, want %q in it", got, want)
        }
    }
    if got := reading(started, 1000, 0); strings.Contains(got, "ETA") {
        t.Errorf("reading = %q; there is no estimate without a total", got)
    }
}

// Balances reports both what a block pays and what it spends.
func TestBalancesReportsBothSides(t *testing.T) {
    var moves = addrindex.Balances(chainBlocks()[1])
    var sums = map[string]int64{}
    for _, m := range moves { sums[string(m.Script)] += m.Sat }
    if len(moves) != 3 {
        t.Fatalf("block 1 moved %d amounts, want the two outputs and the one spend", len(moves))
    }
    if got := sums[string(otherScript)]; got != 0 {
        t.Errorf("the miner's script moved %d, want 0 — it was paid and spent the same", got)
    }
    if got := sums[string(payScript)]; got != 20000 {
        t.Errorf("the address moved %d, want the 20000 it was paid", got)
    }
}

// A mainnet run leaves the genesis coinbase out.
func TestRichBuildVoidsTheGenesisCoinbase(t *testing.T) {
    var srv = fakeCore(t, 3)
    var old = fakeChain
    fakeChain = "main"
    defer func() { fakeChain = old }()
    var opt = richOptions(t, srv.URL)
    capture(t, func() {
        if err := richbuild(opt); err != nil { t.Fatalf("richbuild: %v", err) }
    })
    if got := richRows(t, opt.db)[addrindex.Address(otherScript)]; got != wantOther-coinbaseSat {
        t.Errorf("the miner holds %d, want %d — genesis pays nobody", got, wantOther-coinbaseSat)
    }
}

// A run refuses to carry on when the stored block is no longer on the chain.
func TestRichBuildRefusesAfterAReorg(t *testing.T) {
    var srv = fakeCore(t, 3)
    var opt = richOptions(t, srv.URL)
    capture(t, func() {
        if err := richbuild(opt); err != nil { t.Fatalf("first run: %v", err) }
    })
    var db, err = sql.Open("sqlite", "file:"+opt.db)
    if err != nil { t.Fatalf("open: %v", err) }
    if _, err := db.Exec("update meta set value = ? where key = 'hash'", strings.Repeat("f", 64)); err != nil {
        t.Fatalf("rewrite the stored hash: %v", err)
    }
    db.Close()
    opt.to = 4
    var rerr = richbuild(opt)
    if rerr == nil {
        t.Fatal("a run whose stored block is not the node's should refuse, not carry the balances forward")
    }
    if !strings.Contains(rerr.Error(), "reorged") {
        t.Errorf("error = %v, want one that says what happened", rerr)
    }
}

// A different -min rebuilds rich.
func TestRichBuildRebuildsWhenMinChanges(t *testing.T) {
    var srv = fakeCore(t, 3)
    var opt = richOptions(t, srv.URL)
    capture(t, func() {
        if err := richbuild(opt); err != nil { t.Fatalf("first run: %v", err) }
    })
    if len(richRows(t, opt.db)) != 2 {
        t.Fatalf("first run wrote %v", richRows(t, opt.db))
    }
    opt.min = wantPay + 1
    var out = capture(t, func() {
        if err := richbuild(opt); err != nil { t.Fatalf("second run: %v", err) }
    })
    if strings.Contains(out, "already at block") {
        t.Errorf("a new -min should rebuild rich, got %q", out)
    }
    if got := richRows(t, opt.db); len(got) != 1 {
        t.Errorf("rich = %v, want only the address above the new -min", got)
    }
}
