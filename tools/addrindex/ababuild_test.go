package main

import "database/sql"
import "encoding/hex"
import "os"
import "path/filepath"
import "strings"
import "testing"
import "bitnsbot/addrindex"

// wantLast is each fixture address's last operation: block 3's coinbase for
// otherScript, block 2 for payScript.
var wantLast = map[string]int64{
    addrindex.Address(payScript):   blockTime(2),
    addrindex.Address(otherScript): blockTime(3),
}

func abaOptions(t *testing.T, url string) *options {
    return &options{db: filepath.Join(t.TempDir(), "abandoned.db"), url: url,
        shards: 4, batch: 2, fetch: 2, sum: 3, top: 10, tmp: filepath.Join(t.TempDir(), "shards")}
}

// abandonedRows reads the abandoned table in its ranked order.
func abandonedRows(t *testing.T, path string) (addrs []string, balance, last map[string]int64) {
    t.Helper()
    var db, err = sql.Open("sqlite", "file:"+path+"?mode=ro")
    if err != nil { t.Fatalf("open %s: %v", path, err) }
    defer db.Close()
    var rows, qerr = db.Query("select addr, balance, lastTx from abandoned order by lastTx, addr")
    if qerr != nil { t.Fatalf("query abandoned: %v", qerr) }
    defer rows.Close()
    balance, last = map[string]int64{}, map[string]int64{}
    for rows.Next() {
        var addr string
        var bal, lastTx int64
        if err := rows.Scan(&addr, &bal, &lastTx); err != nil { t.Fatalf("scan: %v", err) }
        addrs = append(addrs, addr)
        balance[addr], last[addr] = bal, lastTx
    }
    return addrs, balance, last
}

// A build over the fake node ranks who holds coins by when they last moved
// any. A script with no address stays in the state only.
func TestAbaBuild(t *testing.T) {
    var srv = fakeCore(t, 3)
    var opt = abaOptions(t, srv.URL)
    var out = capture(t, func() {
        if err := ababuild(opt); err != nil { t.Fatalf("ababuild: %v", err) }
    })
    if !strings.Contains(out, "blocks 0..3") {
        t.Errorf("ababuild did not report its range: %q", out)
    }
    var addrs, balance, last = abandonedRows(t, opt.db)
    if len(addrs) != 2 {
        t.Fatalf("abandoned = %v, want exactly the two addresses that hold coins", addrs)
    }
    if addrs[0] != addrindex.Address(payScript) || addrs[1] != addrindex.Address(otherScript) {
        t.Errorf("abandoned ranks %v; the address whose coins moved least recently comes first", addrs)
    }
    for addr, want := range wantLast {
        if last[addr] != want {
            t.Errorf("%s last moved at %d, want %d — the later of its payments and its spends",
                addr, last[addr], want)
        }
    }
    if got := balance[addrindex.Address(payScript)]; got != wantPay {
        t.Errorf("%s holds %d, want %d", addrindex.Address(payScript), got, wantPay)
    }
    if got := balance[addrindex.Address(otherScript)]; got != wantOther {
        t.Errorf("%s holds %d, want %d", addrindex.Address(otherScript), got, wantOther)
    }
    if got := abaBalances(t, opt.db)[hex.EncodeToString(opReturnScript)]; got.sat != 500 {
        t.Errorf("the addressless script holds %d in the state, want 500", got.sat)
    }
    if h := storedHeight(t, opt.db, "height"); h != 3 {
        t.Errorf("stored height = %d, want the tip 3", h)
    }
    if h := storedHeight(t, opt.db, "abandoned"); h != 3 {
        t.Errorf("the list was built at %d, want 3", h)
    }
    if _, err := os.Stat(opt.tmp); !os.IsNotExist(err) {
        t.Errorf("the shard directory %s outlived the run", opt.tmp)
    }
}

// abaBalances reads the stored state, keyed by the script as hex.
func abaBalances(t *testing.T, path string) map[string]move {
    t.Helper()
    var store, err = openAba(path)
    if err != nil { t.Fatalf("open %s: %v", path, err) }
    defer store.close()
    var out = map[string]move{}
    if err := store.each(func(script []byte, balance, last int64) error {
        out[hex.EncodeToString(script)] = move{sat: balance, last: last}
        return nil
    }); err != nil {
        t.Fatalf("read the state: %v", err)
    }
    return out
}

// An address's date is the latest movement of its coins, received or spent.
func TestAbaLastMovedRule(t *testing.T) {
    var dir = filepath.Join(t.TempDir(), "shards")
    var sh, err = newTimedShards(dir, 4, 4)
    if err != nil { t.Fatalf("newTimedShards: %v", err) }
    defer sh.remove()
    if err := sh.putAt(string(payScript), 400, 700); err != nil { t.Fatalf("put: %v", err) }
    if err := sh.putAt(string(payScript), 100, 100); err != nil { t.Fatalf("put: %v", err) }
    if err := sh.putAt(string(otherScript), -100, 300); err != nil { t.Fatalf("put: %v", err) }
    if err := sh.putAt(string(otherScript), 1000, 800); err != nil { t.Fatalf("put: %v", err) }
    if err := sh.flush(); err != nil { t.Fatalf("flush: %v", err) }
    var opt = &options{db: filepath.Join(t.TempDir(), "abandoned.db"), shards: 4, sum: 2, top: 10}
    var store, oerr = openAba(opt.db)
    if oerr != nil { t.Fatalf("open: %v", oerr) }
    defer store.close()
    capture(t, func() {
        if err := combine(store, sh, opt, 9, "hash"); err != nil { t.Fatalf("combine: %v", err) }
        if _, err := store.shortlist(0, opt.top, 9); err != nil { t.Fatalf("shortlist: %v", err) }
    })
    var addrs, balance, last = abandonedRows(t, opt.db)
    if len(addrs) != 2 { t.Fatalf("abandoned = %v, want both scripts", addrs) }
    if got := last[addrindex.Address(otherScript)]; got != 800 {
        t.Errorf("the script that spent at 300 and was paid at 800 reports %d, want 800 — "+
            "the payment is the later operation", got)
    }
    if got := last[addrindex.Address(payScript)]; got != 700 {
        t.Errorf("the script paid at 700 and 100 reports %d, want 700 — the later of its dates", got)
    }
    if addrs[0] != addrindex.Address(payScript) {
        t.Errorf("abandoned ranks %v, want the older date first", addrs)
    }
    if got := balance[addrindex.Address(payScript)]; got != 500 {
        t.Errorf("the twice-paid script holds %d, want its two payments summed", got)
    }
    if got := balance[addrindex.Address(otherScript)]; got != 900 {
        t.Errorf("the script that spent 100 of 1000 holds %d, want 900", got)
    }
}

// The scripts of one address become one row, with their coins added and the
// later date kept.
func TestAbaCombinesScriptsOfOneAddress(t *testing.T) {
    var pubkey = make([]byte, 33)
    pubkey[0] = 2
    for i := 1; i < 33; i++ { pubkey[i] = byte(i) }
    var p2pk = append(append([]byte{33}, pubkey...), 0xac)
    var p2pkh = append(append([]byte{0x76, 0xa9, 20}, addrindex.Hash160(pubkey)...), 0x88, 0xac)
    if addrindex.Address(p2pk) != addrindex.Address(p2pkh) {
        t.Fatalf("the fixture scripts pay %s and %s, want one address",
            addrindex.Address(p2pk), addrindex.Address(p2pkh))
    }
    var dir = filepath.Join(t.TempDir(), "shards")
    var sh, err = newTimedShards(dir, 4, 4)
    if err != nil { t.Fatalf("newTimedShards: %v", err) }
    defer sh.remove()
    if err := sh.putAt(string(p2pk), 5000, 200); err != nil { t.Fatalf("put: %v", err) }
    if err := sh.putAt(string(p2pkh), 3000, 600); err != nil { t.Fatalf("put: %v", err) }
    if err := sh.flush(); err != nil { t.Fatalf("flush: %v", err) }
    var opt = &options{db: filepath.Join(t.TempDir(), "abandoned.db"), shards: 4, sum: 2, top: 10}
    var store, oerr = openAba(opt.db)
    if oerr != nil { t.Fatalf("open: %v", oerr) }
    defer store.close()
    capture(t, func() {
        if err := combine(store, sh, opt, 9, "hash"); err != nil { t.Fatalf("combine: %v", err) }
        if _, err := store.shortlist(0, opt.top, 9); err != nil { t.Fatalf("shortlist: %v", err) }
    })
    var addrs, balance, last = abandonedRows(t, opt.db)
    if len(addrs) != 1 {
        t.Fatalf("abandoned = %v, want the one address both scripts pay", addrs)
    }
    if balance[addrs[0]] != 8000 {
        t.Errorf("%s holds %d, want both scripts' coins", addrs[0], balance[addrs[0]])
    }
    if last[addrs[0]] != 600 {
        t.Errorf("%s last moved at %d, want 600 — the later of its two scripts", addrs[0], last[addrs[0]])
    }
}

// Stopping short of the tip and running again gives the same list as one run.
func TestAbaBuildCarriesStateForward(t *testing.T) {
    var srv = fakeCore(t, 3)
    var whole = abaOptions(t, srv.URL)
    capture(t, func() {
        if err := ababuild(whole); err != nil { t.Fatalf("whole: %v", err) }
    })
    var parts = abaOptions(t, srv.URL)
    parts.to = 2
    capture(t, func() {
        if err := ababuild(parts); err != nil { t.Fatalf("to block 2: %v", err) }
    })
    if h := storedHeight(t, parts.db, "height"); h != 2 {
        t.Fatalf("stopped at %d, want block 2", h)
    }
    parts.to = 0
    var out = capture(t, func() {
        if err := ababuild(parts); err != nil { t.Fatalf("rest of the chain: %v", err) }
    })
    if !strings.Contains(out, "Carried") {
        t.Errorf("the second run should carry the stored state forward: %q", out)
    }
    if !strings.Contains(out, "blocks 3..3") {
        t.Errorf("the second run should only read what is new: %q", out)
    }
    var gotAddrs, gotBalance, gotMoved = abandonedRows(t, parts.db)
    var wantAddrs, wantBalance, wantMoved = abandonedRows(t, whole.db)
    if len(gotAddrs) != len(wantAddrs) {
        t.Fatalf("two runs = %v, one run = %v", gotAddrs, wantAddrs)
    }
    for i, addr := range wantAddrs {
        if gotAddrs[i] != addr {
            t.Fatalf("two runs ranked %v, one run %v", gotAddrs, wantAddrs)
        }
        if gotBalance[addr] != wantBalance[addr] || gotMoved[addr] != wantMoved[addr] {
            t.Errorf("%s = %d sat last moved %d after two runs, %d/%d after one",
                addr, gotBalance[addr], gotMoved[addr], wantBalance[addr], wantMoved[addr])
        }
    }
}

// -top limits the ranking and not the stored state.
func TestAbaBuildTop(t *testing.T) {
    var srv = fakeCore(t, 3)
    var opt = abaOptions(t, srv.URL)
    opt.top = 1
    capture(t, func() {
        if err := ababuild(opt); err != nil { t.Fatalf("ababuild: %v", err) }
    })
    var addrs, _, _ = abandonedRows(t, opt.db)
    if len(addrs) != 1 || addrs[0] != addrindex.Address(payScript) {
        t.Errorf("abandoned = %v, want only the most abandoned address", addrs)
    }
    if len(abaBalances(t, opt.db)) != 3 {
        t.Errorf("the state = %v, want all three funded scripts", abaBalances(t, opt.db))
    }
}

// A different -top rebuilds the ranking.
func TestAbaBuildRebuildsWhenTopChanges(t *testing.T) {
    var srv = fakeCore(t, 3)
    var opt = abaOptions(t, srv.URL)
    capture(t, func() {
        if err := ababuild(opt); err != nil { t.Fatalf("first run: %v", err) }
    })
    var again = capture(t, func() {
        if err := ababuild(opt); err != nil { t.Fatalf("second run: %v", err) }
    })
    if !strings.Contains(again, "already at block 3") {
        t.Errorf("a second run with the same flags should be a no-op, got %q", again)
    }
    opt.top = 1
    var out = capture(t, func() {
        if err := ababuild(opt); err != nil { t.Fatalf("third run: %v", err) }
    })
    if strings.Contains(out, "already at block") {
        t.Errorf("a new -top should rebuild the list, got %q", out)
    }
    if addrs, _, _ := abandonedRows(t, opt.db); len(addrs) != 1 {
        t.Errorf("abandoned = %v, want the one address the new -top allows", addrs)
    }
}

// A missing -db is an error.
func TestAbaBuildNeedsADatabase(t *testing.T) {
    var srv = fakeCore(t, 3)
    var opt = abaOptions(t, srv.URL)
    opt.db = ""
    if err := ababuild(opt); err == nil {
        t.Error("ababuild without -db should say so, not write somewhere of its own choosing")
    }
}

// A timed shard returns each record's date as well as its amount.
func TestTimedShardsRoundTrip(t *testing.T) {
    var dir = filepath.Join(t.TempDir(), "shards")
    var sh, err = newTimedShards(dir, 8, 4)
    if err != nil { t.Fatalf("newTimedShards: %v", err) }
    defer sh.remove()
    var want = map[string]move{}
    var scripts = []string{string(payScript), string(otherScript), strings.Repeat("x", 300)}
    for i, script := range scripts {
        for n := 0; n < 10; n++ {
            var sat = int64((i+1)*1000 - n*7)
            if n%3 == 0 { sat = -sat }
            var when = int64(1231006505 + (7-n%5)*600)
            var e = want[script]
            e.at(sat, when)
            want[script] = e
            if err := sh.putAt(script, sat, when); err != nil { t.Fatalf("put: %v", err) }
        }
    }
    if err := sh.flush(); err != nil { t.Fatalf("flush: %v", err) }
    var got = map[string]move{}
    for i := 0; i < 8; i++ {
        if err := sh.eachAt(i, func(script []byte, sat, when int64) error {
            var e = got[string(script)]
            e.at(sat, when)
            got[string(script)] = e
            return nil
        }); err != nil {
            t.Fatalf("eachAt %d: %v", i, err)
        }
    }
    if len(got) != len(want) { t.Fatalf("read back %d scripts, want %d", len(got), len(want)) }
    for script, m := range want {
        if got[script] != m {
            t.Errorf("script %.10q read back as %+v, want %+v", script, got[script], m)
        }
    }
}
