package cursors

import "database/sql"
import "path/filepath"
import "testing"
import _ "modernc.org/sqlite"

func open(t *testing.T) *sql.DB {
    t.Helper()
    var handle, err = sql.Open("sqlite", filepath.Join(t.TempDir(), "test.db"))
    if err != nil { t.Fatal(err) }
    t.Cleanup(func() { handle.Close(); db = nil })
    if err := Init(handle); err != nil { t.Fatalf("init: %v", err) }
    return handle
}

func get(t *testing.T, name string, want int64) {
    t.Helper()
    var v, ok = Get(name)
    if !ok || v != want {
        t.Errorf("%s = %d (found %v), want %d", name, v, ok, want)
    }
}

func set(t *testing.T, handle *sql.DB, name string, v int64) {
    t.Helper()
    var tx, err = handle.Begin()
    if err != nil { t.Fatal(err) }
    if err := Set(tx, name, v); err != nil { t.Fatal(err) }
    if err := tx.Commit(); err != nil { t.Fatal(err) }
}

// A repeated Init leaves the stored places alone, and a scan has one row.
func TestInitLeavesStoredCursorsAlone(t *testing.T) {
    var handle = open(t)
    set(t, handle, AddrStat, 900)
    for i := 0; i < 3; i++ {
        if err := Init(handle); err != nil { t.Fatalf("init %d: %v", i, err) }
    }
    get(t, AddrStat, 900)
    set(t, handle, AddrStat, 901)
    get(t, AddrStat, 901)
    var n int
    if err := handle.QueryRow("select count(*) from cursors").Scan(&n); err != nil { t.Fatal(err) }
    if n != 1 { t.Errorf("%d rows for one scan, want 1 — a place is updated, not appended", n) }
}

// A fresh database has no places.
func TestFreshDatabaseHasNoCursors(t *testing.T) {
    open(t)
    for _, name := range []string{Miners, AddrStat} {
        if v, ok := Get(name); ok {
            t.Errorf("%s came back as %d on a fresh database", name, v)
        }
    }
}

// A rolled-back transaction leaves the place where it was.
func TestSetIsPartOfTheCallersTransaction(t *testing.T) {
    var handle = open(t)
    var tx, err = handle.Begin()
    if err != nil { t.Fatal(err) }
    if err := Set(tx, Miners, 500); err != nil { t.Fatal(err) }
    if err := tx.Rollback(); err != nil { t.Fatal(err) }
    if v, ok := Get(Miners); ok {
        t.Errorf("a rolled-back transaction still advanced the cursor to %d", v)
    }
    set(t, handle, Miners, 500)
    get(t, Miners, 500)
}

// A deleted row forgets the place.
func TestDeleteForgetsAPlace(t *testing.T) {
    var handle = open(t)
    set(t, handle, AddrStat, 700)
    if _, err := handle.Exec("delete from cursors where name = ?", AddrStat); err != nil { t.Fatal(err) }
    if v, ok := Get(AddrStat); ok { t.Errorf("the place survived as %d", v) }
}
