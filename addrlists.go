package main

import "strconv"
import "bitnsbot/app"
import "bitnsbot/logging"

// addrList describes one ranked list of the Addresses tab: active, rich or
// abandoned. Each is an order by over the addrstat table, combined with the
// staged blocks in recaddrstat.
type addrList struct {
    kind string
    // column is what the list ranks by, and order the end it starts from.
    column string
    order  string
    // keep is the condition a row must meet to be in the list.
    keep string
}

// addrLists are the ranked lists, the default first.
var addrLists = []addrList{
    {"active", "txs", "desc", "txs > 0"},
    {"rich", "balance", "desc", "balance > 0"},
    {"abandoned", "last", "asc", "balance > 0 and last > 0"},
}

// addrsFirstPage is the batch the tab opens with, addrsPage what each scroll
// adds.
const addrsFirstPage = 15
const addrsPage = 10

// addrsMaxRows is how deep the lists go.
const addrsMaxRows = 10000

// addrsRestoreRows bounds how many rows a list restored by Back holds.
const addrsRestoreRows = addrsFirstPage + 20 * addrsPage

// Addresses reads one window of one ranked list through the index on its
// column. Equal values come in the index's own order, which is stable between
// batches.
func (s appSource) Addresses(lang string, rng app.AddrRange) app.Addrs {
    var out = app.Addrs{Kind: rng.Kind}
    var list addrList
    for _, l := range addrLists {
        if l.kind == rng.Kind { list = l }
    }
    if db == nil || list.kind == "" || rng.From >= addrsMaxRows { return out }
    var want = addrsPage
    if rng.From == 0 { want = addrsFirstPage }
    if rng.Restore && rng.Down + 1 > want {
        want = rng.Down + 1
        if want > addrsRestoreRows { want = addrsRestoreRows }
    }
    if rng.From + want > addrsMaxRows { want = addrsMaxRows - rng.From }
    var rows, err = db.Query(`with r as (select addr, sum(recv) - sum(sent) as balance, sum(txs) as txs,
            max(last) as last from recaddrstat where addr != '' group by addr),
        m as (select r.addr, s.balance + r.balance as balance, s.txs + r.txs as txs,
            max(s.last, r.last) as last from r join addrstat s on s.addr = r.addr)
        select addr, `+list.column+` from addrstat where `+list.keep+` and addr not in (select addr from r)
        union all select addr, `+list.column+` from m where `+list.keep+`
        order by 2 `+list.order+` limit ? offset ?`, want+1, rng.From)
    if err != nil {
        logging.Warn("mini app: %s addresses: %v", rng.Kind, err)
        return out
    }
    defer rows.Close()
    for rows.Next() {
        if len(out.Rows) == want {
            out.More = true
            break
        }
        var addr string
        var n int64
        if err := rows.Scan(&addr, &n); err != nil { continue }
        var value string
        switch list.kind {
        case "active":
            value = i18nl(lang).Sprintf("%s txs", group(n))
        case "rich":
            if n >= 1e8 {
                var cents = (n + 500000) / 1000000
                value = group(cents/100) + "." + strconv.FormatInt(100+cents%100, 10)[1:] + " BTC"
            } else {
                value = trimZeros(strconv.FormatFloat(toBTC(n), 'f', 8, 64)) + " BTC"
            }
        case "abandoned":
            value = day(n, lang)
        }
        out.Rows = append(out.Rows, app.Addr{Short: short(addr), Id: addr,
            Value: value, Idx: rng.From + len(out.Rows)})
    }
    out.Next = rng.From + len(out.Rows)
    if out.Next >= addrsMaxRows { out.More = false }
    out.OK = len(out.Rows) > 0
    return out
}
