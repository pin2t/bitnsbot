package main

import "database/sql"
import "strconv"
import "strings"

// abaStore is the SQLite database ababuild writes. balances is the state:
// every funded script, what it holds and when it last moved coins. abandoned
// is the ranking selected from it. meta holds the heights both stand at and
// the thresholds abandoned was selected with.
type abaStore struct {
    store
}

// abandonedDDL creates the abandoned table, on a first run and on every
// rebuild.
const abandonedDDL = `create table abandoned (addr text primary key, balance integer not null, lastTx integer not null)`

// abaBalancesDDL creates a balances table under the given name. last is the
// block time the script last received or spent coins at.
func abaBalancesDDL(name string) string {
    return `create table ` + name + ` (script blob not null, addr text not null,
        balance integer not null, last integer not null)`
}

func openAba(path string) (*abaStore, error) {
    var s, err = openStore(path, abandonedDDL, abaBalancesDDL("balances"), metaDDL)
    if err != nil { return nil, err }
    return &abaStore{store: s}, nil
}

// each hands over every stored balance with its date.
func (s *abaStore) each(f func(script []byte, balance, last int64) error) error {
    var rows, err = s.db.Query("select script, balance, last from balances")
    if err != nil { return err }
    defer rows.Close()
    for rows.Next() {
        var script []byte
        var balance, last int64
        if err := rows.Scan(&script, &balance, &last); err != nil { return err }
        if err := f(script, balance, last); err != nil { return err }
    }
    return rows.Err()
}

// abaRow is one funded script on its way into the state.
type abaRow struct {
    script []byte
    addr   string
    m      move
}

// abaState accumulates the new balances table under another name, to be
// swapped in at the end. Its methods are called under the caller's lock.
type abaState struct {
    store   *abaStore
    tx      *sql.Tx
    pending []any
    rows    int
    since   int
}

func (s *abaStore) newState() (*abaState, error) {
    if _, err := s.db.Exec(`drop table if exists balances_new`); err != nil { return nil, err }
    if _, err := s.db.Exec(abaBalancesDDL("balances_new")); err != nil { return nil, err }
    var st = &abaState{store: s}
    var err = st.begin()
    return st, err
}

func (s *abaState) begin() error {
    var tx, err = s.store.db.Begin()
    s.tx = tx
    return err
}

// add records one script. addr is "" for a script that has no address.
func (s *abaState) add(r abaRow) error {
    s.pending = append(s.pending, r.script, r.addr, r.m.sat, r.m.last)
    s.rows++
    if s.rows%rowsPerStatement != 0 { return nil }
    return s.write()
}

func (s *abaState) write() error {
    if len(s.pending) == 0 { return nil }
    var n = len(s.pending) / 4
    var values = strings.TrimSuffix(strings.Repeat("(?,?,?,?),", n), ",")
    var _, err = s.tx.Exec(
        "insert into balances_new(script, addr, balance, last) values "+values, s.pending...)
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
func (s *abaState) commit(height int, hash string) error {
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

func (s *abaState) rollback() {
    if s.tx != nil { s.tx.Rollback() }
    s.store.db.Exec(`drop table if exists balances_new`)
}

// shortlist rebuilds abandoned from the stored state: the top addresses
// holding at least min satoshi, ranked by how long ago they last moved coins.
// The scripts of one address are summed.
func (s *abaStore) shortlist(min int64, top, height int) (int, error) {
    if _, err := s.db.Exec(`drop table if exists abandoned`); err != nil { return 0, err }
    if _, err := s.db.Exec(abandonedDDL); err != nil { return 0, err }
    var res, err = s.db.Exec(`insert into abandoned(addr, balance, lastTx)
        select addr, sum(balance) as bal, max(last) as lastTx
        from balances where addr <> ''
        group by addr having bal >= ?
        order by lastTx, addr limit ?`, min, top)
    if err != nil { return 0, err }
    var rows, rerr = res.RowsAffected()
    if rerr != nil { return 0, rerr }
    var tx, terr = s.db.Begin()
    if terr != nil { return int(rows), terr }
    defer tx.Rollback()
    if err := setMeta(tx, "abandoned", strconv.Itoa(height)); err != nil { return int(rows), err }
    if err := setMeta(tx, "min", strconv.FormatInt(min, 10)); err != nil { return int(rows), err }
    if err := setMeta(tx, "top", strconv.Itoa(top)); err != nil { return int(rows), err }
    return int(rows), tx.Commit()
}

// totals reads back the number of rows, their balance, and the oldest and
// newest dates.
func (s *abaStore) totals() (rows, sat, oldest, newest int64, err error) {
    err = s.db.QueryRow(`select count(*), coalesce(sum(balance), 0),
        coalesce(min(lastTx), 0), coalesce(max(lastTx), 0) from abandoned`).Scan(&rows, &sat, &oldest, &newest)
    return rows, sat, oldest, newest, err
}
