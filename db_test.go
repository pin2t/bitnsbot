package main

import "bytes"
import "log"
import "os"
import "path/filepath"
import "strings"
import "testing"
import "bitnsbot/addrbal"
import "bitnsbot/addrindex"
import "bitnsbot/addrstat"
import "bitnsbot/blocks"
import "bitnsbot/chats"
import "bitnsbot/cursors"
import "bitnsbot/logging"
import "bitnsbot/miners"
import "bitnsbot/rates"
import "bitnsbot/watches"

// openTestDB opens the database and runs every package's Init, as main does.
func openTestDB(path string) error {
    if err := openDB(path); err != nil { return err }
    if err := cursors.Init(db); err != nil { return err }
    if err := chats.Init(db); err != nil { return err }
    if err := blocks.Init(db); err != nil { return err }
    if err := rates.Init(db); err != nil { return err }
    if err := watches.Init(db); err != nil { return err }
    if err := miners.Init(db); err != nil { return err }
    if err := addrstat.Init(db); err != nil { return err }
    if err := addrbal.Init(db); err != nil { return err }
    return addrindex.Init(db)
}

// openTestDB creates every table and index, and the miner chart's query uses
// its index.
func TestOpenDBTables(t *testing.T) {
    var path = filepath.Join(t.TempDir(), "bitnsbot.sqlite")
    if err := openTestDB(path); err != nil {
        t.Fatalf("openTestDB: %v", err)
    }
    defer closeDB()
    var want = []string{
        "blocks",
        "rates", "market",
        "watches",
        "miners", "mineraddr", "minertag",
        "addrstat", "recaddrstat",
        "recaddrindex",
        "cursors",
        "chats",
        "addrindex",
        "addrbal",
    }
    var got = map[string]bool{}
    var rows, err = db.Query("select name from sqlite_master where type = 'table'")
    if err != nil { t.Fatal(err) }
    defer rows.Close()
    for rows.Next() {
        var name string
        if err := rows.Scan(&name); err != nil { t.Fatal(err) }
        got[name] = true
    }
    for _, name := range want {
        if !got[name] {
            t.Errorf("table %q was never created — is its package missing an Init in main and openTestDB?", name)
        }
    }
    if len(got) != len(want) {
        t.Errorf("table count = %d, want %d: %v", len(got), len(want), got)
    }
    for _, col := range []string{"balance", "txs", "last"} {
        var n int
        if err := db.QueryRow(`select count(*) from sqlite_master where type = 'index'
            and tbl_name = 'addrstat' and sql like ?`, "%("+col+")%").Scan(&n); err != nil {
            t.Fatal(err)
        }
        if n != 1 { t.Errorf("addrstat has %d indexes on %s, want 1", n, col) }
    }
    var plan string
    if err := db.QueryRow("explain query plan select ts, miner, difficulty from blocks where ts >= ?", 0).Scan(
        new(int), new(int), new(int), &plan); err != nil {
        t.Fatal(err)
    }
    if !strings.Contains(plan, "blocks_ts") {
        t.Errorf("the miner chart's query does not use blocks_ts: %s", plan)
    }
    if err := db.QueryRow("explain query plan select height from blocks where hash = ?", "").Scan(
        new(int), new(int), new(int), &plan); err != nil {
        t.Fatal(err)
    }
    if !strings.Contains(plan, "blocks_hash") {
        t.Errorf("a block lookup by hash does not use blocks_hash: %s", plan)
    }
}

// Opening an existing database again works.
func TestOpenDBIsRepeatable(t *testing.T) {
    var path = filepath.Join(t.TempDir(), "bitnsbot.sqlite")
    for i := 0; i < 3; i++ {
        if err := openTestDB(path); err != nil { t.Fatalf("openTestDB %d: %v", i, err) }
        if err := closeDB(); err != nil { t.Fatalf("closeDB %d: %v", i, err) }
    }
}

// Every SQL statement is logged at DB level, and not below it.
func TestOpenDBLogsQueries(t *testing.T) {
    var buf bytes.Buffer
    log.SetOutput(&buf)
    defer log.SetOutput(os.Stderr)
    log.SetFlags(0)
    defer log.SetFlags(log.LstdFlags)
    logging.SetVerbose(2)
    defer logging.SetVerbose(0)
    if err := openTestDB(filepath.Join(t.TempDir(), "bitnsbot.sqlite")); err != nil { t.Fatal(err) }
    defer closeDB()
    if !strings.Contains(buf.String(), "[DB] create table if not exists blocks (height INTEGER PRIMARY KEY, hash TEXT NOT NULL, ts INTEGER NOT NULL, size INTEGER NOT NULL, txs INTEGER NOT NULL, m...\n") {
        t.Errorf("schema not logged on one line, cut at 150:\n%s", buf.String())
    }
    buf.Reset()
    if _, err := db.Exec("insert into cursors (name, place) values (?, ?)", "exec", 1); err != nil { t.Fatal(err) }
    var place int
    if err := db.QueryRow("select place from cursors where name = ?", "exec").Scan(&place); err != nil { t.Fatal(err) }
    var tx, err = db.Begin()
    if err != nil { t.Fatal(err) }
    if _, err := tx.Exec("update cursors set place = 2 where name = 'exec'"); err != nil { t.Fatal(err) }
    var stmt, perr = tx.Prepare("insert into cursors (name, place) values (?, 3)")
    if perr != nil { t.Fatal(perr) }
    for _, name := range []string{"one", "two"} {
        if _, err := stmt.Exec(name); err != nil { t.Fatal(err) }
    }
    stmt.Close()
    if err := tx.Commit(); err != nil { t.Fatal(err) }
    var want = "[DB] insert into cursors (name, place) values (?, ?)\n" +
        "[DB] select place from cursors where name = ?\n" +
        "[DB] update cursors set place = 2 where name = 'exec'\n" +
        "[DB] insert into cursors (name, place) values (?, 3)\n" +
        "[DB] insert into cursors (name, place) values (?, 3)\n"
    if got := buf.String(); got != want {
        t.Errorf("logged:\n%s\nwant:\n%s", got, want)
    }
    logging.SetVerbose(1)
    buf.Reset()
    if _, err := db.Exec("delete from cursors"); err != nil { t.Fatal(err) }
    if buf.Len() != 0 { t.Errorf("logged below DB level: %q", buf.String()) }
}
