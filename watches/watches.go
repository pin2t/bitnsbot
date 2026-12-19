package watches

import "database/sql"
import "time"
import "bitnsbot/logging"

var db *sql.DB

// Watch is a stored address watch.
type Watch struct {
    Platform string
    Chat    int64
    Address string
    Alias   string
}

// Init stores the handle and creates the watches table, keyed by platform,
// chat and address, when it is missing. A table without the createMsg column
// gains it.
func Init(handle *sql.DB) error {
    db = handle
    if db == nil { return nil }
    var _, err = db.Exec(`create table if not exists watches (platform TEXT NOT NULL, chat INTEGER NOT NULL,
        addr TEXT NOT NULL, alias TEXT NOT NULL, created INTEGER NOT NULL, createMsg TEXT NOT NULL DEFAULT '',
        PRIMARY KEY (platform, chat, addr))`)
    if err != nil { return err }
    var has int
    if err := db.QueryRow("select count(*) from pragma_table_info('watches') where name = 'createMsg'").Scan(&has); err != nil { return err }
    if has == 1 { return nil }
    var _, alterErr = db.Exec("alter table watches add column createMsg TEXT NOT NULL DEFAULT ''")
    return alterErr
}

// Add stores an address watch. If the chat already watches the address only
// the alias changes. msg is the update the watch is made by.
func Add(platform string, chatID int64, address, alias string, msg []byte) error {
    logging.Db("add platform=%s chat=%d address=%s alias=%s", platform, chatID, address, alias)
    if db == nil { return nil }
    var _, err = db.Exec(`insert into watches (platform, chat, addr, alias, created, createMsg) values (?, ?, ?, ?, ?, ?)
        on conflict(platform, chat, addr) do update set alias = excluded.alias`,
        platform, chatID, address, alias, time.Now().Unix(), string(msg))
    return err
}

// CreateMsg is the update a watch was made by, and whether there is such a
// watch.
func CreateMsg(platform string, chatID int64, address string) (string, bool, error) {
    if db == nil { return "", false, nil }
    var msg string
    var err = db.QueryRow("select createMsg from watches where platform = ? and chat = ? and addr = ?", platform, chatID, address).Scan(&msg)
    if err == sql.ErrNoRows { return "", false, nil }
    if err != nil { return "", false, err }
    return msg, true, nil
}

// Count returns how many address watches a chat has.
func Count(platform string, chatID int64) (int, error) {
    logging.Db("count platform=%s chat=%d", platform, chatID)
    if db == nil { return 0, nil }
    var n int
    var err = db.QueryRow("select count(*) from watches where platform = ? and chat = ?", platform, chatID).Scan(&n)
    if err != nil { return 0, err }
    return n, nil
}

// List returns every stored watch, oldest first.
func List() ([]Watch, error) {
    logging.Db("list")
    if db == nil { return nil, nil }
    var rows, err = db.Query("select platform, chat, addr, alias from watches order by created, platform, chat, addr")
    if err != nil { return nil, err }
    defer rows.Close()
    var watches []Watch
    for rows.Next() {
        var w Watch
        if err := rows.Scan(&w.Platform, &w.Chat, &w.Address, &w.Alias); err != nil { return nil, err }
        watches = append(watches, w)
    }
    return watches, rows.Err()
}

// SetAlias renames a chat's watch on an address and returns how many there
// were.
func SetAlias(platform string, chatID int64, address, alias string) (int, error) {
    logging.Db("set alias platform=%s chat=%d address=%s alias=%s", platform, chatID, address, alias)
    if db == nil { return 0, nil }
    var res, err = db.Exec("update watches set alias = ? where platform = ? and chat = ? and addr = ?", alias, platform, chatID, address)
    if err != nil { return 0, err }
    var n, aerr = res.RowsAffected()
    return int(n), aerr
}

// Remove deletes a chat's watch on an address and returns how many there were.
func Remove(platform string, chatID int64, address string) (int, error) {
    logging.Db("remove platform=%s chat=%d address=%s", platform, chatID, address)
    if db == nil { return 0, nil }
    var res, err = db.Exec("delete from watches where platform = ? and chat = ? and addr = ?", platform, chatID, address)
    if err != nil { return 0, err }
    var n, aerr = res.RowsAffected()
    return int(n), aerr
}
