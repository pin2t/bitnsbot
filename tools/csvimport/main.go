// Command csvimport loads CSV files into a SQLite database, one table per
// file.
//
// Usage:
//
//	csvimport -db bitnsbot.sqlite active.csv abandoned.csv rich.csv
//
// The file's name gives the table and its header row the columns. A missing
// table is created, the first column its primary key. An existing one is
// merged into: a row whose key the file names is overwritten.
package main

import "database/sql"
import "encoding/csv"
import "flag"
import "fmt"
import "io"
import "os"
import "path/filepath"
import "strings"
import _ "modernc.org/sqlite"
import "bitnsbot/logging"

var dbPath = flag.String("db", "", "path to the SQLite database (required; created when missing)")
var batch = flag.Int("batch", 100000, "rows per write transaction")

// main checks that every file exists and then imports them in turn.
func main() {
    flag.Usage = func() {
        fmt.Fprintf(flag.CommandLine.Output(), "Usage: %s -db <database> <file.csv> [file.csv ...]\n", os.Args[0])
        flag.PrintDefaults()
    }
    flag.Parse()
    if *dbPath == "" { logging.Fatal("-db is required") }
    if flag.NArg() == 0 { logging.Fatal("at least one CSV file is required") }
    if *batch < 1 { logging.Fatal("-batch must be at least 1") }
    for _, path := range flag.Args() {
        if _, err := os.Stat(path); err != nil { logging.Fatal("%v", err) }
    }
    var db, err = sql.Open("sqlite", "file:"+*dbPath+"?_pragma=busy_timeout(10000)")
    if err != nil { logging.Fatal("open %s: %v", *dbPath, err) }
    defer db.Close()
    for _, path := range flag.Args() {
        var name = tableName(path)
        var put, over, ierr = importFile(db, path, name)
        if ierr != nil { logging.Fatal("%s: %v", path, ierr) }
        logging.Status("%s: %d rows into %s (%d overwritten)", path, put, name, over)
    }
}

// tableName is the file's name without its directory and extension.
func tableName(path string) string {
    var base = filepath.Base(path)
    return strings.TrimSuffix(base, filepath.Ext(base))
}

// quote makes a name safe to put in a statement as an identifier.
func quote(name string) string {
    return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// importFile reads one file into one table, creating it when missing and
// committing every -batch rows. A header with an empty or repeated column is
// an error. It returns how many rows were written and how many of them
// overwrote one.
func importFile(db *sql.DB, path, name string) (int, int, error) {
    var f, err = os.Open(path)
    if err != nil { return 0, 0, err }
    defer f.Close()
    var r = csv.NewReader(f)
    var head, herr = r.Read()
    if herr == io.EOF { return 0, 0, fmt.Errorf("empty file, expected a header naming the columns") }
    if herr != nil { return 0, 0, herr }
    var cols = make([]string, len(head))
    var seen = map[string]bool{}
    for i, h := range head {
        if h == "" { return 0, 0, fmt.Errorf("column %d of the header has no name", i+1) }
        if seen[strings.ToLower(h)] { return 0, 0, fmt.Errorf("the header names %q twice", h) }
        seen[strings.ToLower(h)] = true
        cols[i] = quote(h)
    }
    var create = "create table if not exists " + quote(name) + " (" + cols[0] + " PRIMARY KEY"
    if len(cols) > 1 { create += ", " + strings.Join(cols[1:], ", ") }
    if _, err := db.Exec(create + ")"); err != nil { return 0, 0, err }
    var insert = "insert into " + quote(name) + " (" + strings.Join(cols, ", ") + ") values (?" +
        strings.Repeat(", ?", len(cols)-1) + ")"
    var sets []string
    for _, c := range cols[1:] { sets = append(sets, c+" = excluded."+c) }
    if len(sets) == 0 {
        insert += " on conflict do nothing"
    } else {
        insert += " on conflict do update set " + strings.Join(sets, ", ")
    }
    var rows [][]string
    var put, over int
    for {
        var rec, rerr = r.Read()
        if rerr != nil && rerr != io.EOF { return put, over, rerr }
        if rerr == nil {
            if rec[0] == "" {
                var line, _ = r.FieldPos(0)
                return put, over, fmt.Errorf("line %d: empty key", line)
            }
            rows = append(rows, rec)
        }
        if len(rows) == *batch || (rerr == io.EOF && len(rows) > 0) {
            var n, werr = write(db, name, insert, rows)
            if werr != nil { return put, over, werr }
            put += len(rows)
            over += n
            rows = rows[:0]
        }
        if rerr == io.EOF { return put, over, nil }
    }
}

// write commits one batch and reports how many of its rows were already in the
// table.
func write(db *sql.DB, name, insert string, rows [][]string) (int, error) {
    var tx, err = db.Begin()
    if err != nil { return 0, err }
    defer tx.Rollback()
    var before, after int
    var count = "select count(*) from " + quote(name)
    if err := tx.QueryRow(count).Scan(&before); err != nil { return 0, err }
    var stmt, perr = tx.Prepare(insert)
    if perr != nil { return 0, perr }
    defer stmt.Close()
    var args = make([]any, len(rows[0]))
    for _, row := range rows {
        for i, v := range row { args[i] = v }
        if _, err := stmt.Exec(args...); err != nil { return 0, err }
    }
    if err := tx.QueryRow(count).Scan(&after); err != nil { return 0, err }
    return len(rows) - (after - before), tx.Commit()
}
