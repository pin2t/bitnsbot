package addrbal

import "bytes"
import "crypto/sha256"
import "encoding/binary"
import "encoding/hex"
import "errors"
import "fmt"
import "path/filepath"
import "slices"
import "strconv"
import "sync"
import "testing"
import "database/sql"
import _ "modernc.org/sqlite"
import "bitnsbot/addrindex"
import "bitnsbot/core"
import "bitnsbot/core/coretest"
import "bitnsbot/cursors"
import "bitnsbot/signals"

// Scripts of each address form, and one with no address. The bare public key
// pays its P2PKH address.
var scriptA = append([]byte{0x00, 20}, bytes.Repeat([]byte{0xa1}, 20)...)
var scriptB = append([]byte{0x76, 0xa9, 20}, append(bytes.Repeat([]byte{0xb2}, 20), 0x88, 0xac)...)
var scriptC = append([]byte{0x51, 32}, bytes.Repeat([]byte{0xc3}, 32)...)
var pubkey = append([]byte{0x02}, bytes.Repeat([]byte{0xd4}, 32)...)
var scriptPK = append(append([]byte{33}, pubkey...), 0xac)
var scriptPKH = append([]byte{0x76, 0xa9, 20}, append(addrindex.Hash160(pubkey), 0x88, 0xac)...)
var opReturn = []byte{0x6a, 0x04, 0xde, 0xad, 0xbe, 0xef}

func pay(script []byte, sat int64) core.Payment { return core.Payment{Script: script, Sat: sat} }

// chain is a node holding blocks, a missing height being an empty one. It
// records every getblock in fetched and refuses the one for fail.
type chain struct {
    mu      sync.Mutex
    tip     int
    blocks  map[int][]core.Tx
    fetched []int
    fail    int
}

func (c *chain) respond(method string, params []any) (any, error) {
    switch method {
    case "getblockcount":
        return c.tip, nil
    case "getblockhash":
        return fmt.Sprint(params[0]), nil
    case "getblock":
        var height, _ = strconv.Atoi(params[0].(string))
        c.mu.Lock()
        c.fetched = append(c.fetched, height)
        c.mu.Unlock()
        if height == c.fail { return nil, errors.New("node is busy") }
        var amount = func(p core.Payment) map[string]any {
            return map[string]any{"value": float64(p.Sat) / 1e8, "scriptPubKey": map[string]string{"hex": hex.EncodeToString(p.Script)}}
        }
        var txs = []any{}
        for _, tx := range c.blocks[height] {
            var vin = []any{}
            var vout = []any{}
            for _, p := range tx.Spent { vin = append(vin, map[string]any{"prevout": amount(p)}) }
            for _, p := range tx.Outputs { vout = append(vout, amount(p)) }
            txs = append(txs, map[string]any{"vin": vin, "vout": vout})
        }
        return map[string]any{"time": 1231006505 + height, "tx": txs}, nil
    }
    return nil, fmt.Errorf("unexpected method %s", method)
}

// open gives the package a fresh database and forgets the count, with no pause
// between chunks.
func open(t *testing.T, c *chain) {
    var handle, err = sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "addrbal.db"))
    if err != nil { t.Fatal(err) }
    cursors.Init(handle)
    Init(handle)
    count.Store(0)
    loaded.Store(false)
    caughtUp.Store(false)
    var chunk, keys = chunkSize, flushKeys
    t.Cleanup(func() {
        chunkSize, flushKeys = chunk, keys
        handle.Close()
    })
    coretest.Start(t, c.respond)
}

// balance reads what the table holds for a script's address.
func balance(t *testing.T, script []byte) (int64, bool) {
    var key, ok = addrindex.Key(script)
    if !ok { t.Fatalf("%x is no address", script) }
    var sum = sha256.Sum256([]byte(key))
    var hash = binary.BigEndian.Uint64(sum[:8])
    var data []byte
    if err := db.QueryRow("select data from addrbal where shard = ?", int64(hash>>remainderBits)).Scan(&data); err != nil { return 0, false }
    for i := 0; i+entryLen <= len(data); i += entryLen {
        if remainder(data[i:]) == hash&remainderMask { return int64(binary.BigEndian.Uint64(data[i+remainderLen:])), true }
    }
    return 0, false
}

func place(t *testing.T) int64 {
    var h, ok = cursors.Get(cursors.AddrBal)
    if !ok { t.Fatal("no cursor") }
    return h
}

// firstChain pays A and B, has A pay C and burn some, then empties B into the
// P2PKH address of a key paid directly before. The last blocks are inside the
// confirmations.
func firstChain() *chain {
    return &chain{tip: 3 + confirmations, fail: -1, blocks: map[int][]core.Tx{
        0: {{Outputs: []core.Payment{pay(scriptA, 50_0000_0000)}}},
        1: {{Outputs: []core.Payment{pay(scriptB, 50_0000_0000)}},
            {Spent: []core.Payment{pay(scriptA, 50_0000_0000)},
                Outputs: []core.Payment{pay(scriptC, 30_0000_0000), pay(scriptA, 19_9999_0000), pay(opReturn, 1000)}}},
        2: {{Outputs: []core.Payment{pay(scriptPK, 50_0000_0000)}}},
        3: {{Spent: []core.Payment{pay(scriptB, 50_0000_0000)}, Outputs: []core.Payment{pay(scriptPKH, 49_9999_0000)}}},
        4: {{Outputs: []core.Payment{pay(scriptB, 1)}}},
    }}
}

// Only addresses holding something are counted, and blocks inside the
// confirmations are not read.
func TestBuildCountsFundedAddresses(t *testing.T) {
    var c = firstChain()
    open(t, c)
    if err := Build(); err != nil { t.Fatal(err) }
    for _, want := range []struct {
        script []byte
        sat    int64
    }{{scriptA, 19_9999_0000}, {scriptC, 30_0000_0000}, {scriptPK, 99_9999_0000}, {scriptPKH, 99_9999_0000}} {
        if got, ok := balance(t, want.script); !ok || got != want.sat {
            t.Errorf("balance of %x = %d, %v; want %d", want.script, got, ok, want.sat)
        }
    }
    if got, ok := balance(t, scriptB); ok {
        t.Errorf("B holds %d after being emptied, want it removed", got)
    }
    if n, ok := Count(); n != 3 || !ok {
        t.Errorf("Count() = %d, %v; want 3, true", n, ok)
    }
    if got := place(t); got != 3 {
        t.Errorf("cursor = %d, want 3", got)
    }
    if slices.Sort(c.fetched); !slices.Equal(c.fetched, []int{0, 1, 2, 3}) {
        t.Errorf("fetched %v, want [0 1 2 3]", c.fetched)
    }
}

// Merging a block at a time gives the same balances as merging all at once,
// and a second pass reads only the new blocks.
func TestBuildFlushesAndResumes(t *testing.T) {
    var c = firstChain()
    open(t, c)
    chunkSize, flushKeys = 2, 1
    if err := Build(); err != nil { t.Fatal(err) }
    if n, _ := Count(); n != 3 {
        t.Errorf("Count() = %d after flushing block by block, want 3", n)
    }
    c.tip += 2
    c.fetched = nil
    c.blocks[5] = []core.Tx{{Spent: []core.Payment{pay(scriptC, 30_0000_0000), pay(scriptA, 19_9999_0000), pay(scriptB, 1)},
        Outputs: []core.Payment{pay(scriptPKH, 49_9998_0000)}}}
    if err := Build(); err != nil { t.Fatal(err) }
    if slices.Sort(c.fetched); !slices.Equal(c.fetched, []int{4, 5}) {
        t.Errorf("second pass fetched %v, want [4 5]", c.fetched)
    }
    if n, _ := Count(); n != 1 {
        t.Errorf("Count() = %d, want 1", n)
    }
    var rows int
    if err := db.QueryRow("select count(*) from addrbal").Scan(&rows); err != nil { t.Fatal(err) }
    if rows != 1 {
        t.Errorf("table holds %d rows for one funded address, want 1", rows)
    }
}

// After a restart the count is loaded from the table.
func TestBuildLoadsTheCount(t *testing.T) {
    open(t, firstChain())
    if err := Build(); err != nil { t.Fatal(err) }
    count.Store(0)
    loaded.Store(false)
    caughtUp.Store(false)
    if n, ok := Count(); n != 0 || ok {
        t.Fatalf("Count() = %d, %v before a pass, want 0, false", n, ok)
    }
    if err := Build(); err != nil { t.Fatal(err) }
    if n, ok := Count(); n != 3 || !ok {
        t.Errorf("Count() = %d, %v after a restart, want 3, true", n, ok)
    }
}

// A block that cannot be read stops the pass at the last merge, not caught up.
func TestBuildStopsAtAFailedBlock(t *testing.T) {
    var c = firstChain()
    c.fail = 3
    open(t, c)
    chunkSize, flushKeys = 2, 1_000_000
    if err := Build(); err == nil { t.Fatal("Build succeeded past a block the node refused") }
    if got := place(t); got != 1 {
        t.Errorf("cursor = %d, want 1, the last chunk merged", got)
    }
    if n, ok := Count(); n != 3 || ok {
        t.Errorf("Count() = %d, %v; want 3 as of block 1, and not caught up", n, ok)
    }
}

// merge keeps entries sorted while adding, changing and dropping them.
func TestMergeKeepsEntriesSorted(t *testing.T) {
    var entry = func(rem uint64, sat int64) []byte {
        var e = binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint16(nil, uint16(rem>>32)), uint32(rem))
        return binary.BigEndian.AppendUint64(e, uint64(sat))
    }
    var shard = uint64(0xabcd) << remainderBits
    var data = slices.Concat(entry(0x20, 500), entry(0x40, 700), entry(0x010000000000, 900))
    var deltas = map[uint64]int64{shard | 0x10: 100, shard | 0x20: -500, shard | 0x30: 300, shard | 0x40: 5, shard | 0xff0000000001: 1}
    var keys = []uint64{shard | 0x10, shard | 0x20, shard | 0x30, shard | 0x40, shard | 0xff0000000001}
    var got, change = merge(data, keys, deltas)
    var want = slices.Concat(entry(0x10, 100), entry(0x30, 300), entry(0x40, 705), entry(0x010000000000, 900), entry(0xff0000000001, 1))
    if !bytes.Equal(got, want) {
        t.Errorf("merged\n%x\nwant\n%x", got, want)
    }
    if change != 2 {
        t.Errorf("change = %d, want 2: three added, one removed", change)
    }
}

// A pass signals when it first catches up and when it merges a block, and not
// when idle.
func TestBuildSignalsTheCount(t *testing.T) {
    var c = firstChain()
    open(t, c)
    signals.Reset()
    var funded = signals.Subscribe(signals.AddrBal)
    var sent = func() bool {
        select {
        case <-funded:
            return true
        default:
            return false
        }
    }
    if err := Build(); err != nil { t.Fatal(err) }
    if !sent() { t.Error("no signal when the first pass caught up") }
    if err := Build(); err != nil { t.Fatal(err) }
    if sent() { t.Error("an idle pass sent a signal") }
    c.tip++
    if err := Build(); err != nil { t.Fatal(err) }
    if !sent() { t.Error("no signal after merging a block") }
    caughtUp.Store(false)
    if err := Build(); err != nil { t.Fatal(err) }
    if !sent() { t.Error("no signal when a restarted scan caught up with nothing to read") }
}