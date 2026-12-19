package main

import "database/sql"
import "fmt"
import "os"
import "path/filepath"
import "strconv"
import "strings"
import _ "modernc.org/sqlite"

// store is what richStore and abaStore share: one connection and a meta table
// describing the rest of the database.
type store struct {
    db *sql.DB
}

// pragmas prepare the database for bulk writes that survive a crash. page_size
// must come first.
var pragmas = []string{
    "PRAGMA page_size=16384",
    "PRAGMA journal_mode=WAL",
    "PRAGMA synchronous=NORMAL",
    "PRAGMA cache_size=-262144",
}

const metaDDL = `create table meta (key text primary key, value text not null)`

// openStore opens the database on one connection and creates the given tables
// when they are missing. SQLite's scratch files go beside the database.
func openStore(path string, ddls ...string) (store, error) {
    if dir := filepath.Dir(path); dir != "" { os.Setenv("SQLITE_TMPDIR", dir) }
    var db, err = sql.Open("sqlite", "file:"+path)
    if err != nil { return store{}, err }
    db.SetMaxOpenConns(1)
    for _, p := range pragmas {
        if _, err := db.Exec(p); err != nil {
            db.Close()
            return store{}, fmt.Errorf("%s: %w", p, err)
        }
    }
    for _, ddl := range ddls {
        if err := ensure(db, ddl); err != nil {
            db.Close()
            return store{}, fmt.Errorf("%s: %w", ddl, err)
        }
    }
    return store{db: db}, nil
}

// ensure creates a table from its DDL when it is missing.
func ensure(db *sql.DB, ddl string) error {
    var _, err = db.Exec(strings.Replace(ddl, "create table ", "create table if not exists ", 1))
    return err
}

func (s *store) close() error { return s.db.Close() }

// meta reads one marker and reports whether it is there.
func (s *store) meta(key string) (string, bool, error) {
    var text string
    var err = s.db.QueryRow("select value from meta where key = ?", key).Scan(&text)
    if err == sql.ErrNoRows { return "", false, nil }
    if err != nil { return "", false, err }
    return text, true, nil
}

func (s *store) height(key string) (int, bool, error) {
    var text, ok, err = s.meta(key)
    if err != nil || !ok { return 0, ok, err }
    var h, cerr = strconv.Atoi(text)
    if cerr != nil { return 0, false, cerr }
    return h, true, nil
}

func setMeta(tx *sql.Tx, key, value string) error {
    var _, err = tx.Exec(`insert into meta(key, value) values(?, ?)
        on conflict(key) do update set value = excluded.value`, key, value)
    return err
}
