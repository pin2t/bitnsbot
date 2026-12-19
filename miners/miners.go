// Package miners attributes blocks to mining pools and keeps statistics per
// pool. The miners table has a row per pool, and mineraddr and minertag the
// coinbase addresses and tags it is recognised by. Attribution is answered
// from memory, and a background goroutine refreshes the definitions.
package miners

import "bytes"
import "encoding/hex"
import "encoding/json"
import "io"
import "net/http"
import "sort"
import "sync"
import "time"
import "database/sql"
import "bitnsbot/logging"

var db *sql.DB

// sourceURL is mempool's mining-pool definitions.
var sourceURL = "https://raw.githubusercontent.com/mempool/mining-pools/master/pools-v2.json"
var httpClient = &http.Client{Timeout: 15 * time.Second}

// updateInterval is how often the definitions are refreshed.
var updateInterval = 24 * time.Hour

// poolDef is a pool as mempool's definitions file describes it.
type poolDef struct {
    Name      string   `json:"name"`
    Addresses []string `json:"addresses"`
    Tags      []string `json:"tags"`
}

// tagged is one coinbase tag and the pool that writes it.
type tagged struct {
    tag  []byte
    name string
}

// The in-memory address→pool and tag→pool mappings, the tags sorted. indexMu
// guards them.
var indexMu sync.RWMutex
var addrIndex = map[string]string{}
var tagIndex []tagged

// Init stores the handle, creates the tables when they are missing and loads
// the in-memory mappings.
func Init(handle *sql.DB) error {
    db = handle
    if db == nil { return nil }
    for _, s := range []string{
        `create table if not exists miners (name TEXT PRIMARY KEY, blocks INTEGER NOT NULL,
            reward INTEGER NOT NULL, fees INTEGER NOT NULL, totalWork REAL NOT NULL, lastWork REAL NOT NULL)`,
        `create table if not exists mineraddr (address TEXT PRIMARY KEY, name TEXT NOT NULL references miners(name))`,
        `create table if not exists minertag (tag TEXT PRIMARY KEY, name TEXT NOT NULL references miners(name))`,
    } {
        if _, err := db.Exec(s); err != nil { return err }
    }
    return loadIndex()
}

// loadIndex rebuilds the in-memory mappings from the tables.
func loadIndex() error {
    if db == nil { return nil }
    var addrs = map[string]string{}
    var tags []tagged
    var rows, err = db.Query("select address, name from mineraddr")
    if err != nil { return err }
    for rows.Next() {
        var address, name string
        if err := rows.Scan(&address, &name); err != nil {
            rows.Close()
            return err
        }
        addrs[address] = name
    }
    rows.Close()
    if err := rows.Err(); err != nil { return err }
    rows, err = db.Query("select tag, name from minertag")
    if err != nil { return err }
    for rows.Next() {
        var tag, name string
        if err := rows.Scan(&tag, &name); err != nil {
            rows.Close()
            return err
        }
        tags = append(tags, tagged{[]byte(tag), name})
    }
    rows.Close()
    if err := rows.Err(); err != nil { return err }
    sort.Slice(tags, func(i, j int) bool { return bytes.Compare(tags[i].tag, tags[j].tag) < 0 })
    indexMu.Lock()
    addrIndex, tagIndex = addrs, tags
    indexMu.Unlock()
    return nil
}

// Name returns the pool a coinbase output address belongs to, or "".
func Name(address string) string {
    indexMu.RLock()
    defer indexMu.RUnlock()
    return addrIndex[address]
}

// Attribute returns the pool that mined a block: by any of its coinbase output
// addresses, else by a tag in the coinbase script, else "".
func Attribute(addresses []string, coinbaseHex string) string {
    indexMu.RLock()
    defer indexMu.RUnlock()
    for _, a := range addresses {
        if n := addrIndex[a]; n != "" { return n }
    }
    var script, err = hex.DecodeString(coinbaseHex)
    if err != nil || len(script) == 0 { return "" }
    for _, t := range tagIndex {
        if bytes.Contains(script, t.tag) { return t.name }
    }
    return ""
}

// empty reports whether no pool definitions are loaded yet.
func empty() bool {
    indexMu.RLock()
    defer indexMu.RUnlock()
    return len(addrIndex) == 0
}

// store adds the fetched definitions to the tables and reports how many
// addresses and tags were new. Nothing is ever removed.
func store(pools []poolDef) (added, tags int, err error) {
    if db == nil { return 0, 0, nil }
    var tx, terr = db.Begin()
    if terr != nil { return 0, 0, terr }
    defer tx.Rollback()
    for _, d := range pools {
        if d.Name == "" { continue }
        var _, perr = tx.Exec(`insert into miners (name, blocks, reward, fees, totalWork, lastWork)
            values (?, 0, 0, 0, 0, 0) on conflict(name) do nothing`, d.Name)
        if perr != nil { return 0, 0, perr }
        var n int
        if n, err = insertAll(tx, "insert into mineraddr (address, name) values (?, ?) on conflict(address) do nothing", d.Name, d.Addresses); err != nil {
            return 0, 0, err
        }
        added += n
        if n, err = insertAll(tx, "insert into minertag (tag, name) values (?, ?) on conflict(tag) do nothing", d.Name, d.Tags); err != nil {
            return 0, 0, err
        }
        tags += n
    }
    if err := tx.Commit(); err != nil { return 0, 0, err }
    return added, tags, loadIndex()
}

// insertAll runs one insert over a pool's addresses or tags and reports how
// many were new.
func insertAll(tx *sql.Tx, query, name string, values []string) (int, error) {
    var added int
    for _, v := range values {
        if v == "" { continue }
        var res, err = tx.Exec(query, v, name)
        if err != nil { return added, err }
        var n, aerr = res.RowsAffected()
        if aerr != nil { return added, aerr }
        added += int(n)
    }
    return added, nil
}

// update fetches the pool definitions and stores them.
func update() {
    logging.Net("miners → GET %s", sourceURL)
    var resp, err = httpClient.Get(sourceURL)
    if err != nil {
        logging.Warn("update miners: %v", err)
        return
    }
    defer resp.Body.Close()
    var body, readErr = io.ReadAll(resp.Body)
    if readErr != nil {
        logging.Warn("update miners: %v", readErr)
        return
    }
    if resp.StatusCode != http.StatusOK {
        logging.Warn("update miners: status %d", resp.StatusCode)
        return
    }
    var pools []poolDef
    if err := json.Unmarshal(body, &pools); err != nil {
        logging.Warn("update miners: %v", err)
        return
    }
    var added, tags int
    if added, tags, err = store(pools); err != nil {
        logging.Err("store miners: %v", err)
        return
    }
    if err := loadIndex(); err != nil {
        logging.Err("index miners: %v", err)
        return
    }
    logging.Info("miners updated: %d pools, %d new addresses, %d new tags", len(pools), added, tags)
}

// Start keeps the definitions fresh in the background, fetching at once only
// when none are loaded.
func Start() {
    go func() {
        if empty() { update() }
        var t = time.NewTicker(updateInterval)
        defer t.Stop()
        for range t.C {
            update()
        }
    }()
}
