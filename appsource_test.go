package main

import "errors"
import "fmt"
import "path/filepath"
import "strings"
import "testing"
import "bitnsbot/blocks"
import "bitnsbot/core"
import "bitnsbot/core/coretest"
import "bitnsbot/app"
import "bitnsbot/cursors"
import "bitnsbot/rates"
import "bitnsbot/txwatches"
import "bitnsbot/watches"

// The Mini App's Watches tab lists only the asking chat's watches.
func TestAppWatchesAreScopedToTheChat(t *testing.T) {
    if err := openTestDB(filepath.Join(t.TempDir(), "watches.db")); err != nil {
        t.Fatalf("open db: %v", err)
    }
    defer closeDB()
    txwatches.Reset()
    if err := watches.Add("tg", 42, "bc1qmine", "John", nil); err != nil { t.Fatalf("add: %v", err) }
    if err := watches.Add("tg", 99, "bc1qtheirs", "", nil); err != nil { t.Fatalf("add: %v", err) }
    txwatches.Add(strings.Repeat("a", 64), "tg", 42, "mine")
    txwatches.Add(strings.Repeat("b", 64), "tg", 99, "theirs")
    var mine = appSource{platform: "tg"}.Watches(42)
    if !mine.OK { t.Fatal("lookup failed") }
    if len(mine.Addresses) != 1 || mine.Addresses[0].Id != "bc1qmine" {
        t.Errorf("addresses = %+v; want only this chat's", mine.Addresses)
    }
    if mine.Addresses[0].Alias != "John" {
        t.Errorf("alias = %q, want John", mine.Addresses[0].Alias)
    }
    if len(mine.Txs) != 1 || mine.Txs[0].Id != strings.Repeat("a", 64) {
        t.Errorf("transactions = %+v; want only this chat's", mine.Txs)
    }
    if mine.Txs[0].Short != short(strings.Repeat("a", 64)) {
        t.Errorf("Short = %q, want the shortened id", mine.Txs[0].Short)
    }
    var theirs = appSource{platform: "tg"}.Watches(99)
    if len(theirs.Addresses) != 1 || theirs.Addresses[0].Id != "bc1qtheirs" {
        t.Errorf("the other chat got %+v", theirs.Addresses)
    }
    var none = appSource{platform: "tg"}.Watches(7)
    if len(none.Addresses) != 0 || len(none.Txs) != 0 {
        t.Errorf("an unrelated chat was served %+v / %+v", none.Addresses, none.Txs)
    }
    if !none.OK {
        t.Error("watching nothing is not a failure")
    }
}

// The Mini App's sections come back in the reader's language: labels, values,
// units and market periods.
func TestAppSectionsAreTranslated(t *testing.T) {
    if err := openTestDB(filepath.Join(t.TempDir(), "watches.db")); err != nil {
        t.Fatalf("open db: %v", err)
    }
    defer closeDB()
    if err := blocks.Flush([]*blocks.Info{{Height: 700001, Hash: "0000000000000000000abc", Time: 1700000000,
        Size: 1500000, NumTx: 4000, Miner: "AntPool", Difficulty: 9e13,
        Reward: 312500000, Total: 320000000}}); err != nil {
        t.Fatalf("store block: %v", err)
    }
    if err := blocks.Flush([]*blocks.Info{{Height: 700002, Hash: "0000000000000000000abd", NumTx: 2100}}); err != nil {
        t.Fatalf("store block: %v", err)
    }
    var labels = func(i app.Info) string {
        var out []string
        for _, r := range i.Rows { out = append(out, r.Label+"="+r.Value) }
        return strings.Join(out, "\n")
    }
    var en = appSource{}.BlockInfo("", 700001)
    if en.Title != "Block 700 001" || !strings.Contains(labels(en), "Hash=") {
        t.Errorf("English block page:\n%s\n%s", en.Title, labels(en))
    }
    var ru = appSource{}.BlockInfo("ru", 700001)
    if ru.Title != "Блок 700 001" {
        t.Errorf("block title = %q, want it translated", ru.Title)
    }
    for _, want := range []string{"Хеш=", "Награда=", "Майнер=AntPool"} {
        if !strings.Contains(labels(ru), want) {
            t.Errorf("block page is missing %q:\n%s", want, labels(ru))
        }
    }
    for _, want := range []string{"1.5 МБ", "недоступно"} {
        if !strings.Contains(labels(ru), want) {
            t.Errorf("block page value %q is still English:\n%s", want, labels(ru))
        }
    }
    if strings.Contains(labels(ru), "Hash=") {
        t.Errorf("an English label survived translation:\n%s", labels(ru))
    }
    var list = appSource{}.Blocks("ru", app.Range{})
    if len(list.Rows) != 2 { t.Fatalf("block list has %d rows, want 2", len(list.Rows)) }
    if list.Rows[0].Miner != "неизвестен" || list.Rows[0].MinerKnown {
        t.Errorf("unattributed miner = %q, want it translated", list.Rows[0].Miner)
    }
    if list.Rows[0].Txs != "2 100 тр." {
        t.Errorf("transaction count = %q, want it translated", list.Rows[0].Txs)
    }
    if got := (appSource{}).Blocks("", app.Range{}).Rows[0].Txs; got != "2 100 txs" {
        t.Errorf("English transaction count = %q", got)
    }
    if _, err := db.Exec(`insert into miners (name, blocks, reward, fees, totalWork, lastWork)
        values ('AntPool', 6, 1950000000, 40000000, 3.6e24, 6.0e23)`); err != nil {
        t.Fatalf("seed miner stats: %v", err)
    }
    var mtx, merr = db.Begin()
    if merr != nil { t.Fatal(merr) }
    if err := cursors.Set(mtx, cursors.Miners, 9); err != nil { t.Fatal(err) }
    if err := mtx.Commit(); err != nil { t.Fatal(err) }
    var miner = appSource{}.MinerInfo("ru", "AntPool")
    if !miner.OK || !strings.Contains(labels(miner), "Блоков добыто=6 блоков") {
        t.Errorf("miner page:\n%s", labels(miner))
    }
    rates.Add(65000)
    var market = appSource{}.Market("ru")
    if len(market.Changes) == 0 || market.Changes[0].Label != "1 д" {
        t.Errorf("market periods = %+v, want them translated", market.Changes)
    }
    if got := (appSource{}).Market("").Changes[0].Label; got != "1 d" {
        t.Errorf("English market period = %q", got)
    }
}

// The block page's hash is one link.
func TestBlockHashIsLinked(t *testing.T) {
    if err := openTestDB(filepath.Join(t.TempDir(), "watches.db")); err != nil {
        t.Fatalf("open db: %v", err)
    }
    defer closeDB()
    var hash = "0000000000000000000209d0dbbd5a37b0e0e0a2f8a1ba36d6f4f0e9c0b1a2f3"
    if err := blocks.Flush([]*blocks.Info{{Height: 700001, Hash: hash, Time: 1700000000,
        Size: 1500000, NumTx: 4000, Miner: "AntPool", Difficulty: 9e13,
        Reward: 312500000, Total: 320000000}}); err != nil {
        t.Fatalf("store block: %v", err)
    }
    var info = appSource{}.BlockInfo("", 700001)
    if !info.OK || len(info.Rows) == 0 { t.Fatal("no block page") }
    var row = info.Rows[0]
    if row.Value != short(hash) {
        t.Fatalf("row 0 = %q, want the hash — the rest of this test reads it", row.Value)
    }
    if len(row.Parts) != 1 || row.Parts[0].Id != hash || row.Parts[0].Text != short(hash) {
        t.Errorf("hash row parts = %#v, want the whole value linked to %s", row.Parts, hash)
    }
    for _, r := range info.Rows[1:] {
        if r.Label == "Time" && r.Parts != nil {
            t.Errorf("the time row was cut up: %#v", r.Parts)
        }
    }
}

// The block page's miner links to the miner page.
func TestBlockMinerIsLinked(t *testing.T) {
    if err := openTestDB(filepath.Join(t.TempDir(), "watches.db")); err != nil {
        t.Fatalf("open db: %v", err)
    }
    defer closeDB()
    var hash = "0000000000000000000209d0dbbd5a37b0e0e0a2f8a1ba36d6f4f0e9c0b1a2f3"
    if err := blocks.Flush([]*blocks.Info{{Height: 700001, Hash: hash, Time: 1700000000,
        Size: 1500000, NumTx: 4000, Miner: "Foundry USA", Difficulty: 9e13,
        Reward: 312500000, Total: 320000000}}); err != nil {
        t.Fatalf("store block: %v", err)
    }
    var info = appSource{}.BlockInfo("", 700001)
    if !info.OK { t.Fatal("no block page") }
    var miner app.Field
    for _, r := range info.Rows {
        if r.Label == "Miner" { miner = r; break }
    }
    if len(miner.Parts) != 1 {
        t.Fatalf("miner row parts = %#v, want one link", miner.Parts)
    }
    if miner.Parts[0].Text != "Foundry USA" || miner.Parts[0].Id != "" {
        t.Errorf("miner part = %#v, want the name as one linked piece", miner.Parts[0])
    }
    if miner.Parts[0].Href != "miner?name=Foundry+USA&down=700001" {
        t.Errorf("miner href = %q, want miner?name=Foundry+USA&down=700001", miner.Parts[0].Href)
    }
}

// An unattributed block's miner is not a link.
func TestBlockMinerUnknownNotLinked(t *testing.T) {
    if err := openTestDB(filepath.Join(t.TempDir(), "watches.db")); err != nil {
        t.Fatalf("open db: %v", err)
    }
    defer closeDB()
    if err := blocks.Flush([]*blocks.Info{{Height: 700001, Hash: "0000000000000000000209d0dbbd5a37b0e0e0a2f8a1ba36d6f4f0e9c0b1a2f3",
        Time: 1700000000, Size: 1500000, NumTx: 4000, Difficulty: 9e13,
        Reward: 312500000, Total: 320000000}}); err != nil {
        t.Fatalf("store block: %v", err)
    }
    var info = appSource{}.BlockInfo("", 700001)
    if !info.OK { t.Fatal("no block page") }
    for _, r := range info.Rows {
        if r.Label == "Miner" && r.Parts != nil {
            t.Errorf("unattributed miner was linked: %#v", r.Parts)
        }
    }
}

// splitLinks cuts a line into its ids and the text between them, in order.
func TestSplitLinks(t *testing.T) {
    var links = []linked{{"#963268", "963268"}, {"1A1zP1...DivfNa", "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa"}}
    var got = splitLinks("412 (block #963268)", links)
    var want = []app.Part{{Text: "412 (block "}, {Text: "#963268", Id: "963268"}, {Text: ")"}}
    if len(got) != len(want) {
        t.Fatalf("parts = %#v, want %#v", got, want)
    }
    for i := range want {
        if got[i] != want[i] { t.Errorf("part %d = %#v, want %#v", i, got[i], want[i]) }
    }
    var two = splitLinks("1A1zP1...DivfNa, 1A1zP1...DivfNa", links)
    if len(two) != 3 || two[1].Text != ", " || two[0].Id != two[2].Id {
        t.Errorf("parts = %#v, want both mentions linked with the comma between", two)
    }
    if splitLinks("9 990 000 sats (≈ $6,614)", links) != nil {
        t.Error("a line mentioning no id should be left whole")
    }
    if splitLinks("anything", nil) != nil {
        t.Error("no ids means nothing to cut")
    }
}

// The transaction page links its block and the addresses on both sides, and
// its rows still read as the bot's lines.
func TestTxInfoLinksBlockAndAddresses(t *testing.T) {
    var txid = "f21b47a9143a23e80cc59e81588d21558b394005580b285961957cb3bed5b3e0"
    var blockHash = "0000000000000000000209d0dbbd5a37b0e0e0a2f8a1ba36d6f4f0e9c0b1a2f3"
    var from = "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa"
    var to = "bc1qxy2kgdygjrsqtzq2n0yrf2493p83kkfjhx0wlh"
    var srv = coretest.Server(t, func(method string, params []any) (any, error) {
        switch method {
        case "getblockheader":
            if id, _ := params[0].(string); id == blockHash {
                return map[string]any{"height": 700001}, nil
            }
            return nil, errors.New("Block not found")
        case "getrawtransaction":
            return map[string]any{
                "txid": txid, "confirmations": 412, "time": 1700000000, "blockhash": blockHash,
                "size": 223, "vsize": 141, "fee": 0.0000141,
                "vin": []map[string]any{{"txid": "prev", "vout": 0,
                    "prevout": map[string]any{"value": 0.1, "scriptPubKey": map[string]any{"address": from}}}},
                "vout": []map[string]any{{"value": 0.0999, "n": 0,
                    "scriptPubKey": map[string]any{"address": to}}},
            }, nil
        }
        return nil, nil
    })
    defer srv.Close()
    coretest.Use(t, srv)
    var info = appSource{}.TxInfo("", txid)
    if !info.OK { t.Fatal("no transaction page") }
    if !info.Confirmed {
        t.Error("a transaction with confirmations should report Confirmed")
    }
    var linked = map[string]string{}
    for _, r := range info.Rows {
        for _, part := range r.Parts {
            if part.Id != "" { linked[part.Id] = part.Text }
        }
    }
    for id, text := range map[string]string{"700001": "#700001"} {
        if linked[id] != text {
            t.Errorf("%s is linked as %q, want %q — all links: %v", id, linked[id], text, linked)
        }
    }
    if _, ok := linked[blockHash]; ok {
        t.Errorf("the block hash was linked though the page never shows it: %v", linked)
    }
    if len(info.Inputs) != 1 || info.Inputs[0].Id != from || info.Inputs[0].Text != short(from) {
        t.Errorf("inputs = %#v, want the one spending address %s", info.Inputs, short(from))
    }
    if len(info.Outputs) != 1 || info.Outputs[0].Id != to || info.Outputs[0].Text != short(to) {
        t.Errorf("outputs = %#v, want the one receiving address %s", info.Outputs, short(to))
    }
    if info.InCount != 1 || info.OutCount != 1 {
        t.Errorf("counts = %d in, %d out; want 1 and 1", info.InCount, info.OutCount)
    }
    if info.Inputs[0].Amount != "0.1 BTC" {
        t.Errorf("input flow amount = %q, want 0.1 BTC without a stored rate", info.Inputs[0].Amount)
    }
    if info.Outputs[0].Amount != "0.0999 BTC" {
        t.Errorf("output flow amount = %q, want 0.0999 BTC without a stored rate", info.Outputs[0].Amount)
    }
    for _, r := range info.Rows {
        if r.Label == i18nl("").String("Inputs") || r.Label == i18nl("").String("Outputs") {
            t.Errorf("inputs and outputs should be a flow under the rows, not rows themselves: %#v", r)
        }
        if r.Parts == nil { continue }
        var joined string
        for _, part := range r.Parts { joined += part.Text }
        if joined != r.Value {
            t.Errorf("row %q reassembles to %q, want %q", r.Label, joined, r.Value)
        }
    }
}

// A block hash asked for as a transaction comes back as a block page.
func TestTxInfoOnABlockHashIsABlockPage(t *testing.T) {
    if err := openTestDB(filepath.Join(t.TempDir(), "watches.db")); err != nil { t.Fatal(err) }
    defer closeDB()
    var hash = "0000000000000000000209d0dbbd5a37b0e0e0a2f8a1ba36d6f4f0e9c0b1a2f3"
    if err := blocks.Flush([]*blocks.Info{{Height: 700001, Hash: hash, Time: 1700000000,
        Size: 1500000, NumTx: 4000, Miner: "AntPool", Reward: 312500000, Total: 320000000}}); err != nil {
        t.Fatal(err)
    }
    var srv = coretest.Server(t, func(method string, params []any) (any, error) {
        if method == "getblockheader" {
            if id, _ := params[0].(string); id == hash { return map[string]any{"height": 700001}, nil }
        }
        return nil, errors.New("Block not found")
    })
    defer srv.Close()
    coretest.Use(t, srv)
    var info = appSource{}.TxInfo("", hash)
    if !info.OK || info.Title != "Block 700 001" {
        t.Fatalf("a block hash should open the block page, got %#v", info.Title)
    }
    if info.Kind != "block" {
        t.Errorf("Kind = %q, want block — this is what keeps the watch button off it", info.Kind)
    }
    if got := (appSource{}).BlockInfo("", 700001); got.Kind != "block" {
        t.Errorf("BlockInfo Kind = %q, want block", got.Kind)
    }
}

// seedAddrList gives each address the figure the named list ranks it by.
func seedAddrList(t *testing.T, kind string, rows map[string]int64) {
    t.Helper()
    for addr, n := range rows {
        var _, err = db.Exec(`insert into addrstat (addr, type, balance, recv, sent, flow, fees, txs,
            first, last) values (?, '', 0, 0, 0, 0, 0, 0, 0, 0) on conflict(addr) do nothing`, addr)
        if err != nil { t.Fatalf("seed %s: %v", kind, err) }
        var col = map[string]string{"active": "txs", "rich": "balance", "abandoned": "last"}[kind]
        if _, err := db.Exec("update addrstat set "+col+" = ? where addr = ?", n, addr); err != nil {
            t.Fatalf("seed %s: %v", kind, err)
        }
        if kind == "abandoned" {
            if _, err := db.Exec("update addrstat set balance = max(balance, 1) where addr = ?", addr); err != nil {
                t.Fatalf("seed %s: %v", kind, err)
            }
        }
    }
}

// Each list is ranked by its own value.
func TestAppAddressListsAreRanked(t *testing.T) {
    if err := openTestDB(filepath.Join(t.TempDir(), "watches.db")); err != nil {
        t.Fatalf("open db: %v", err)
    }
    defer closeDB()
    seedAddrList(t, "active", map[string]int64{"aaa": 10, "bbb": 9000, "ccc": 300})
    seedAddrList(t, "rich", map[string]int64{"aaa": 100000000, "bbb": 2500000000000, "ccc": 9990000})
    seedAddrList(t, "abandoned", map[string]int64{"aaa": 1500000000, "bbb": 1233636834, "ccc": 1400000000})
    var cases = []struct {
        kind  string
        order []string
        first string
    }{
        {"active", []string{"bbb", "ccc", "aaa"}, "9 000 txs"},
        {"rich", []string{"bbb", "aaa", "ccc"}, "25 000.00 BTC"},
        {"abandoned", []string{"bbb", "ccc", "aaa"}, "3 february 2009"},
    }
    for _, c := range cases {
        var got = appSource{}.Addresses("", app.AddrRange{Kind: c.kind})
        if !got.OK || len(got.Rows) != len(c.order) {
            t.Fatalf("%s: got %d rows, want %d (%+v)", c.kind, len(got.Rows), len(c.order), got)
        }
        for i, want := range c.order {
            if got.Rows[i].Id != want {
                t.Errorf("%s: row %d is %q, want %q", c.kind, i, got.Rows[i].Id, want)
            }
            if got.Rows[i].Idx != i {
                t.Errorf("%s: row %d carries offset %d", c.kind, i, got.Rows[i].Idx)
            }
        }
        if got.Rows[0].Value != c.first {
            t.Errorf("%s: top row reads %q, want %q", c.kind, got.Rows[0].Value, c.first)
        }
        if got.More {
            t.Errorf("%s: a list shorter than a batch has nothing more to fetch", c.kind)
        }
    }
    var rich = appSource{}.Addresses("", app.AddrRange{Kind: "rich"})
    if rich.Rows[2].Value != "0.0999 BTC" {
        t.Errorf("small balance reads %q, want 0.0999 BTC", rich.Rows[2].Value)
    }
}

// The rankings include the blocks still staged in recaddrstat.
func TestAppAddressListsCountStagedBlocks(t *testing.T) {
    if err := openTestDB(filepath.Join(t.TempDir(), "watches.db")); err != nil {
        t.Fatalf("open db: %v", err)
    }
    defer closeDB()
    seedAddrList(t, "rich", map[string]int64{"aaa": 500, "bbb": 300, "ccc": 200, "ddd": 100})
    for _, r := range []struct {
        addr        string
        recv, sent  int64
        block       int64
    }{{"bbb", 400, 0, 5}, {"ddd", 250, 0, 6}, {"ccc", 0, 200, 6}, {"", 0, 0, 7}} {
        var _, err = db.Exec(`insert into recaddrstat (addr, type, balance, recv, sent, flow, fees, txs, first, last, block)
            values (?, '', ?, ?, ?, ?, 0, 1, 0, 0, ?)`, r.addr, r.recv-r.sent, r.recv, r.sent, r.recv+r.sent, r.block)
        if err != nil { t.Fatal(err) }
    }
    var got = appSource{}.Addresses("", app.AddrRange{Kind: "rich"})
    var ids []string
    for _, r := range got.Rows { ids = append(ids, r.Id) }
    if strings.Join(ids, ",") != "bbb,aaa,ddd" { t.Errorf("rich ranks %v, want bbb (700), aaa (500), ddd (350)", ids) }
}
// Paging by offset repeats and skips no row, and a restored list reaches the
// row Back returns to.
func TestAppAddressListPages(t *testing.T) {
    if err := openTestDB(filepath.Join(t.TempDir(), "watches.db")); err != nil {
        t.Fatalf("open db: %v", err)
    }
    defer closeDB()
    var vals = map[string]int{}
    var rows = map[string]int64{}
    for i := 0; i < 40; i++ {
        var addr = string(rune('a'+i/26)) + string(rune('a'+i%26))
        vals[addr] = 1000 - i
        rows[addr] = int64(vals[addr])
    }
    seedAddrList(t, "active", rows)
    var seen []string
    var from, batches int
    for {
        var got = appSource{}.Addresses("", app.AddrRange{Kind: "active", From: from})
        if batches == 0 && len(got.Rows) != addrsFirstPage {
            t.Fatalf("first batch has %d rows, want %d", len(got.Rows), addrsFirstPage)
        }
        if batches > 0 && got.More && len(got.Rows) != addrsPage {
            t.Fatalf("batch %d has %d rows, want %d", batches, len(got.Rows), addrsPage)
        }
        for _, r := range got.Rows { seen = append(seen, r.Id) }
        batches++
        if !got.More { break }
        if got.Next <= from { t.Fatalf("batch %d did not advance past %d", batches, from) }
        from = got.Next
    }
    if len(seen) != 40 {
        t.Fatalf("paged %d rows over %d batches, want 40", len(seen), batches)
    }
    for i := 1; i < len(seen); i++ {
        if vals[seen[i-1]] <= vals[seen[i]] {
            t.Fatalf("rows %d and %d are out of order: %s (%d) then %s (%d)",
                i-1, i, seen[i-1], vals[seen[i-1]], seen[i], vals[seen[i]])
        }
    }
    var back = appSource{}.Addresses("", app.AddrRange{Kind: "active", Down: 22, Restore: true})
    if len(back.Rows) != 23 || back.Rows[22].Idx != 22 {
        t.Errorf("restored list has %d rows, want 23 reaching offset 22", len(back.Rows))
    }
    if back.Rows[22].Id != seen[22] {
        t.Errorf("restored row 22 is %q, want %q — the same row the scroll reached", back.Rows[22].Id, seen[22])
    }
}

// Every address that shares a value is listed exactly once.
func TestAppAddressListRanksCollidingValues(t *testing.T) {
    if err := openTestDB(filepath.Join(t.TempDir(), "watches.db")); err != nil {
        t.Fatalf("open db: %v", err)
    }
    defer closeDB()
    var rows = map[string]int64{}
    for i := 0; i < 8; i++ {
        rows[fmt.Sprintf("addr%02d", i)] = int64(500 + i%2)
    }
    seedAddrList(t, "active", rows)
    var got = appSource{}.Addresses("", app.AddrRange{Kind: "active"})
    if len(got.Rows) != 8 {
        t.Fatalf("the list shows %d of 8 addresses: %+v", len(got.Rows), got.Rows)
    }
    var seen = map[string]int{}
    for i, r := range got.Rows {
        seen[r.Id]++
        if i < 4 && r.Value != "501 txs" { t.Errorf("row %d is %q, want the higher value first", i, r.Value) }
        if i >= 4 && r.Value != "500 txs" { t.Errorf("row %d is %q, want the lower value last", i, r.Value) }
    }
    for addr, c := range seen {
        if c != 1 { t.Errorf("%s appears %d times", addr, c) }
    }
    var page []string
    for from := 0; from < 8; from++ {
        var batch = appSource{}.Addresses("", app.AddrRange{Kind: "active", From: from})
        if len(batch.Rows) == 0 { break }
        page = append(page, batch.Rows[0].Id)
    }
    for i, id := range page {
        if id != got.Rows[i].Id {
            t.Errorf("row %d is %s paged and %s in one batch — the tie-break is not stable", i, id, got.Rows[i].Id)
        }
    }
}

// An empty table or an unknown kind gives an empty list.
func TestAppAddressListMissing(t *testing.T) {
    if err := openTestDB(filepath.Join(t.TempDir(), "watches.db")); err != nil {
        t.Fatalf("open db: %v", err)
    }
    defer closeDB()
    seedAddrList(t, "active", map[string]int64{"aaa": 10})
    for _, kind := range []string{"rich", "abandoned", "nonesuch", ""} {
        var got = appSource{}.Addresses("", app.AddrRange{Kind: kind})
        if got.OK || len(got.Rows) != 0 {
            t.Errorf("kind %q served %+v", kind, got.Rows)
        }
        if got.Kind != kind {
            t.Errorf("kind %q came back as %q", kind, got.Kind)
        }
    }
}

// A restored list is bounded, and says there is more below it.
func TestAppAddressListBoundsARestore(t *testing.T) {
    if err := openTestDB(filepath.Join(t.TempDir(), "watches.db")); err != nil {
        t.Fatalf("open db: %v", err)
    }
    defer closeDB()
    var rows = map[string]int64{}
    for i := 0; i < addrsRestoreRows + 50; i++ {
        rows[fmt.Sprintf("a%05d", i)] = int64(100000 - i)
    }
    seedAddrList(t, "rich", rows)
    var got = appSource{}.Addresses("", app.AddrRange{Kind: "rich", Down: addrsRestoreRows + 40, Restore: true})
    if len(got.Rows) != addrsRestoreRows {
        t.Errorf("a restore returned %d rows, want it capped at %d", len(got.Rows), addrsRestoreRows)
    }
    if !got.More || got.Next != addrsRestoreRows {
        t.Errorf("capped restore says Next=%d More=%v; the scroll must carry on", got.Next, got.More)
    }
}

// A transaction card lists at most cardAddrs addresses a side, followed by
// "..." when there are more.
func TestTxViewCutsLongSides(t *testing.T) {
    var tx = &core.Transaction{Txid: strings.Repeat("ab", 32)}
    for i := 0; i < cardAddrs+5; i++ {
        var a = fmt.Sprintf("bc1qinput%02dxxxxxxxxxxxxxxxx", i)
        tx.Vin = append(tx.Vin, core.Vin{PrevOut: &core.PrevOut{Value: 0.001, ScriptPubKey: core.ScriptPubKey{Address: a}}})
    }
    for i := 0; i < cardAddrs; i++ {
        var a = fmt.Sprintf("bc1qoutput%02dxxxxxxxxxxxxxxx", i)
        tx.Vout = append(tx.Vout, core.Vout{Value: 0.001, ScriptPubKey: core.ScriptPubKey{Address: a}})
    }
    var v = txView(tx, "bc1qinput00xxxxxxxxxxxxxxxx", "")
    if len(v.Inputs) != cardAddrs+1 {
        t.Fatalf("inputs = %d parts, want %d and a trailing ...", len(v.Inputs), cardAddrs)
    }
    if last := v.Inputs[cardAddrs]; last.Text != "..." || last.Id != "" {
        t.Errorf("last input part = %#v, want a plain ...", last)
    }
    if v.Inputs[cardAddrs-1].Id != "bc1qinput19xxxxxxxxxxxxxxxx" {
        t.Errorf("input %d = %#v, want the twentieth address", cardAddrs-1, v.Inputs[cardAddrs-1])
    }
    if len(v.Outputs) != cardAddrs || v.Outputs[cardAddrs-1].Text == "..." {
        t.Errorf("outputs = %d parts ending %#v, want all %d with no ...", len(v.Outputs), v.Outputs[len(v.Outputs)-1], cardAddrs)
    }
    if v.InCount != cardAddrs+5 || v.OutCount != cardAddrs {
        t.Errorf("counts = %d in, %d out; want the whole %d and %d, not what the sides show", v.InCount, v.OutCount, cardAddrs+5, cardAddrs)
    }
}
