// Package cursors is the table every scan over the chain keeps its place in: a
// block height, keyed by the scan's name.
package cursors

import "database/sql"

// The names of the scans that keep a place here. Miners is the per-pool
// statistics collector.
const Miners = "miners"
const AddrStat = "addrstat"

// AddrIndex is the address index's build, the bot's and tools/addrindex's
// alike.
const AddrIndex = "addrindex"

// AddrBal is the address balances' scan.
const AddrBal = "addrbal"

var db *sql.DB

// Init stores the handle and creates the table when it is missing. It must be
// called before the packages that keep a place here. A nil handle forgets the
// database.
func Init(handle *sql.DB) error {
    db = handle
    if db == nil { return nil }
    var _, err = db.Exec(`create table if not exists cursors (name TEXT PRIMARY KEY, place INTEGER NOT NULL)`)
    return err
}

// Get reads a scan's place. It is false for a scan that has never run.
func Get(name string) (int64, bool) {
    if db == nil { return 0, false }
    var v int64
    var err = db.QueryRow("select place from cursors where name = ?", name).Scan(&v)
    if err != nil { return 0, false }
    return v, true
}

// Set writes a scan's place inside the caller's transaction, so it commits
// with the batch that reached it.
func Set(tx *sql.Tx, name string, v int64) error {
    var _, err = tx.Exec("insert into cursors (name, place) values (?, ?) "+
        "on conflict(name) do update set place = excluded.place", name, v)
    return err
}
