package main

import "database/sql"
import "strconv"
import "strings"

// richStore is the SQLite database richbuild writes. balances is the state:
// what every script holds. rich is the balance of every address, built from
// it. meta holds the heights both stand at.
type richStore struct {
    store
}

// richDDL creates the rich table, on a first run and on every rebuild.
const richDDL = `create table rich (addr text primary key, balance integer not null)`

// balancesDDL creates a balances table under the given name.
func balancesDDL(name string) string {
    return `create table ` + name + ` (script blob not null, addr text not null, balance integer not null)`
}

func openRich(path string) (*richStore, error) {
    var s, err = openStore(path, richDDL, balancesDDL("balances"), metaDDL)
    if err != nil { return nil, err }
    return &richStore{store: s}, nil
}

// each hands over every stored balance.
func (s *richStore) each(f func(script []byte, balance int64) error) error {
    var rows, err = s.db.Query("select script, balance from balances")
    if err != nil { return err }
    defer rows.Close()
    for rows.Next() {
        var script []byte
        var balance int64
        if err := rows.Scan(&script, &balance); err != nil { return err }
        if err := f(script, balance); err != nil { return err }
    }
    return rows.Err()
}

// rowsPerStatement is how many rows one insert carries.
const rowsPerStatement = 500

// rowsPerTransaction bounds how many rows one commit writes.
const rowsPerTransaction = 500000

// state accumulates the new balances table under another name, to be swapped
// in at the end.
type state struct {
    store   *richStore
    tx      *sql.Tx
    pending []any
    rows    int
    since   int
}

func (s *richStore) newState() (*state, error) {
    if _, err := s.db.Exec(`drop table if exists balances_new`); err != nil { return nil, err }
    if _, err := s.db.Exec(balancesDDL("balances_new")); err != nil { return nil, err }
    var st = &state{store: s}
    var err = st.begin()
    return st, err
}

func (s *state) begin() error {
    var tx, err = s.store.db.Begin()
    s.tx = tx
    return err
}

// add records one script's balance. addr is "" for a script that has no
// address.
func (s *state) add(script []byte, addr string, balance int64) error {
    s.pending = append(s.pending, append([]byte(nil), script...), addr, balance)
    s.rows++
    if s.rows%rowsPerStatement != 0 { return nil }
    return s.write()
}

func (s *state) write() error {
    if len(s.pending) == 0 { return nil }
    var n = len(s.pending) / 3
    var values = strings.TrimSuffix(strings.Repeat("(?,?,?),", n), ",")
    var _, err = s.tx.Exec("insert into balances_new(script, addr, balance) values "+values, s.pending...)
    s.pending = s.pending[:0]
    s.since += n
    if err != nil { return err }
    if s.since < rowsPerTransaction { return nil }
    s.since = 0
    if err := s.tx.Commit(); err != nil { return err }
    return s.begin()
}

// commit swaps the new state in, with the height and block hash it was built
// to, in one transaction.
func (s *state) commit(height int, hash string) error {
    if err := s.write(); err != nil { return err }
    if err := s.tx.Commit(); err != nil { return err }
    var tx, err = s.store.db.Begin()
    if err != nil { return err }
    defer tx.Rollback()
    if _, err := tx.Exec(`drop table balances`); err != nil { return err }
    if _, err := tx.Exec(`alter table balances_new rename to balances`); err != nil { return err }
    if err := setMeta(tx, "height", strconv.Itoa(height)); err != nil { return err }
    if err := setMeta(tx, "hash", hash); err != nil { return err }
    return tx.Commit()
}

func (s *state) rollback() {
    if s.tx != nil { s.tx.Rollback() }
    s.store.db.Exec(`drop table if exists balances_new`)
}

// materialize rebuilds rich from the stored balances: every address holding at
// least min satoshi, the scripts of one address summed.
func (s *richStore) materialize(min int64, height int) (int, error) {
    if _, err := s.db.Exec(`drop table if exists rich`); err != nil { return 0, err }
    if _, err := s.db.Exec(richDDL); err != nil { return 0, err }
    var res, err = s.db.Exec(`insert into rich(addr, balance)
        select addr, sum(balance) from balances where addr <> ''
        group by addr having sum(balance) >= ? order by addr`, min)
    if err != nil { return 0, err }
    var rows, rerr = res.RowsAffected()
    if rerr != nil { return 0, rerr }
    var tx, terr = s.db.Begin()
    if terr != nil { return int(rows), terr }
    defer tx.Rollback()
    if err := setMeta(tx, "rich", strconv.Itoa(height)); err != nil { return int(rows), err }
    if err := setMeta(tx, "min", strconv.FormatInt(min, 10)); err != nil { return int(rows), err }
    return int(rows), tx.Commit()
}

// totals reads back the number of rows and their balance.
func (s *richStore) totals() (rows int64, sat int64, err error) {
    err = s.db.QueryRow("select count(*), coalesce(sum(balance), 0) from rich").Scan(&rows, &sat)
    return rows, sat, err
}
