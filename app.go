package main

import "context"
import "fmt"
import "math"
import "net/url"
import "strconv"
import "strings"
import "time"
import "bitnsbot/app"
import "bitnsbot/blocks"
import "bitnsbot/core"
import "bitnsbot/logging"
import "bitnsbot/miners"
import "bitnsbot/mp"
import "bitnsbot/rates"
import "bitnsbot/txwatches"
import "bitnsbot/watches"

// appSource implements app.Source over the bot's caches, database and
// formatters. platform is the messenger its watches belong to.
type appSource struct {
    platform string
}

// Network is the Blockchain card, as last cached.
func (s appSource) Network() app.Network {
    networkMu.Lock()
    defer networkMu.Unlock()
    return cachedNetwork
}

// blocksPerPage is how many rows one batch of the Blocks tab carries.
const blocksPerPage = 12

// blocksMaxRows bounds how many rows a list restored by Back holds.
const blocksMaxRows = blocksPerPage * 20

// Blocks reads one window of the recent-block list from the blocks table,
// newest first.
func (s appSource) Blocks(lang string, rng app.Range) app.Blocks {
    var out = app.Blocks{Top: rng.After}
    if db == nil { return out }
    var limit = blocksPerPage
    if rng.Down > 0 { limit = blocksMaxRows }
    var where, args = "", []any{}
    if rng.Before > 0 {
        where, args = " where height < ?", []any{rng.Before}
    }
    if rng.After > 0 {
        where, args = " where height > ?", []any{rng.After}
    }
    if rng.Down > 0 {
        where, args = " where height >= ?", []any{rng.Down}
    }
    var rows, err = db.Query("select "+blocks.Columns+" from blocks"+where+
        " order by height desc limit ?", append(args, limit+1)...)
    if err != nil {
        logging.Warn("mini app: blocks: %v", err)
        return out
    }
    defer rows.Close()
    for rows.Next() {
        if len(out.Rows) == limit {
            out.More = true
            break
        }
        var bi, ok = blocks.Scan(rows)
        if !ok { continue }
        out.Rows = append(out.Rows, app.Block{
            Height:     group(bi.Height),
            Num:        bi.Height,
            Size:       humSize(int64(bi.Size), 2, lang),
            Txs:        i18nl(lang).Sprintf("%s txs", group(int64(bi.NumTx))),
            Miner:      minerName(bi.Miner, lang),
            MinerKnown: bi.Miner != "",
        })
    }
    if rng.Down > 0 && !out.More {
        var below int64
        out.More = db.QueryRow("select height from blocks where height < ? limit 1", rng.Down).Scan(&below) == nil
    }
    if len(out.Rows) > 0 {
        out.Top, out.Next = out.Rows[0].Num, out.Rows[len(out.Rows)-1].Num
    }
    out.OK = len(out.Rows) > 0
    return out
}

// BlockInfo is the block details page, with the lines /info prints. A block
// not in the cache is computed but not stored.
func (s appSource) BlockInfo(lang string, height int64) app.Info {
    var out = app.Info{Title: i18nl(lang).String("Block") + " " + group(height), Kind: "block"}
    var bi, ok = blocks.Load(height)
    if !ok {
        if !core.Enabled() { return out }
        var ctx, cancel = context.WithTimeout(context.Background(), 60*time.Second)
        defer cancel()
        var hash, err = core.GetBlockHash(ctx, height)
        if err != nil { return out }
        bi, err = blocks.Compute(ctx, hash)
        if err != nil {
            logging.Warn("mini app: compute block %d: %v", height, err)
            return out
        }
    }
    out.OK = true
    out.Rows = linkFields(blockPairs(bi, lang), []linked{{short(bi.Hash), bi.Hash}})
    if bi.Miner != "" {
        for i := range out.Rows {
            if out.Rows[i].Label != i18nl(lang).String("Miner") { continue }
            out.Rows[i].Parts = []app.Part{{Text: bi.Miner,
                Href: "miner?name=" + url.QueryEscape(bi.Miner) + "&down=" + strconv.FormatInt(bi.Height, 10)}}
        }
    }
    return out
}

// TxInfo is the transaction details page, its inputs and outputs given as a
// two-sided flow. An id that turns out to be a block hash is shown as that
// block.
func (s appSource) TxInfo(lang, txid string) app.Info {
    var out = app.Info{Title: short(txid)}
    if !core.Enabled() { return out }
    var ctx, cancel = context.WithTimeout(context.Background(), 60*time.Second)
    defer cancel()
    if header, err := core.GetBlockHeader(ctx, txid); err == nil {
        return s.BlockInfo(lang, header.Height)
    }
    var d, ok = txPairs(ctx, lang, txid)
    if !ok { return out }
    var links []linked
    for _, id := range d.ids {
        if _, err := strconv.ParseInt(id, 10, 64); err == nil {
            links = append(links, linked{"#" + id, id})
            continue
        }
        links = append(links, linked{short(id), id})
    }
    var rows [][2]string
    for _, p := range d.pairs {
        if p[0] == i18nl(lang).String("Inputs") || p[0] == i18nl(lang).String("Outputs") { continue }
        rows = append(rows, p)
    }
    return app.Info{OK: true, Title: short(d.canonical), Confirmed: d.confirmed,
        Rows: linkFields(rows, links), Inputs: d.inputs, Outputs: d.outputs,
        InCount: d.inCount, OutCount: d.outCount}
}

// AddrInfo is the address details page. An input that is not an address says
// so.
func (s appSource) AddrInfo(lang, addr string) app.Info {
    var out = app.Info{Title: short(addr)}
    var ctx, cancel = context.WithTimeout(context.Background(), 60*time.Second)
    defer cancel()
    var pairs, valid, err = addrPairs(ctx, lang, addr)
    if err != nil {
        logging.Warn("mini app: address %s: %v", short(addr), err)
        return out
    }
    if !valid {
        out.Rows = []app.Field{{Label: i18nl(lang).String("this does not look like a Bitcoin address")}}
        return out
    }
    out.OK, out.Rows = true, appFields(pairs)
    var txs = s.AddrTxs(lang, addr, 0)
    if txs.OK { out.Txs = &txs }
    return out
}

// AddrTxs is one batch of an address's transactions, newest first. from is how
// many the reader has already been shown.
func (s appSource) AddrTxs(lang, addr string, from int) app.Txs {
    var out = app.Txs{Addr: addr, Next: from}
    if !core.Enabled() { return out }
    var ctx, cancel = context.WithTimeout(context.Background(), 60*time.Second)
    defer cancel()
    var views, more, ok = addressTxViews(ctx, lang, addr, from)
    if !ok { return out }
    out.OK, out.Rows, out.More = true, views, more
    out.Next = from + len(views)
    return out
}

// SetWatch adds or removes a watch the way /watch and /unwatch do, and reports
// the state it ended in.
func (s appSource) SetWatch(chat int64, kind, id string, on bool) (bool, error) {
    var platform = s.platform
    if !on {
        var _, err = removeWatch(platform, chat, id)
        return false, err
    }
    if watching(platform, chat, id) { return true, nil }
    var full, err = atWatchLimit(platform, chat)
    if err != nil { return false, err }
    if full {
        logging.Info("mini app: rejected watch for %s chat %d: at the limit of %d", platform, chat, maxSubscriptionsPerChat)
        return false, nil
    }
    if err := addWatch(platform, chat, id, "", nil); err != nil { return false, err }
    return true, nil
}

// MinerInfo is the miner details page, with /miners' figures.
func (appSource) MinerInfo(lang, name string) app.Info {
    var out = app.Info{Title: name}
    var s, ok = miners.Get(name)
    if !ok { return out }
    var blocks = i18np(lang).Plural(int64(s.Blocks), "block")
    out.OK = true
    out.Rows = []app.Field{
        {Label: i18nl(lang).String("Blocks mined"), Value: blocks},
        {Label: i18nl(lang).String("Reward"), Value: trimNum(toBTC(s.Reward), 2) + " BTC"},
        {Label: i18nl(lang).String("Fees"), Value: trimNum(toBTC(s.Fees), 2) + " BTC"},
        {Label: i18nl(lang).String("Consumption"), Value: trimNum(s.ConsumptionGW, 1) + " GW"},
    }
    return out
}

// Watches lists the watches of one chat on this platform.
func (s appSource) Watches(chat int64) app.Watches {
    var platform = s.platform
    var records, err = watches.List()
    if err != nil {
        logging.Err("mini app: list watches: %v", err)
        return app.Watches{}
    }
    var out = app.Watches{OK: true}
    for _, r := range records {
        if r.Platform != platform || r.Chat != chat { continue }
        out.Addresses = append(out.Addresses, app.Watch{Short: short(r.Address), Id: r.Address, Alias: r.Alias})
    }
    for _, e := range txwatches.For(platform, chat) {
        out.Txs = append(out.Txs, app.Watch{Short: short(e.Txid), Id: e.Txid, Alias: e.Alias})
    }
    return out
}

// appFields turns label/value pairs into the app's rows.
func appFields(pairs [][2]string) []app.Field { return linkFields(pairs, nil) }

// linked is an id a row mentions: the text it appears as and the id a tap on
// it opens.
type linked struct {
    text string
    id   string
}

// linkFields is appFields with the ids each value mentions made tappable.
func linkFields(pairs [][2]string, links []linked) []app.Field {
    var out = make([]app.Field, 0, len(pairs))
    for _, p := range pairs {
        out = append(out, app.Field{Label: p[0], Value: p[1], Parts: splitLinks(p[1], links)})
    }
    return out
}

// splitLinks cuts a value at the ids it mentions, in reading order, or returns
// nil when it mentions none.
func splitLinks(value string, links []linked) []app.Part {
    var parts []app.Part
    for {
        var at, hit = -1, linked{}
        for _, l := range links {
            if l.text == "" { continue }
            var i = strings.Index(value, l.text)
            if i >= 0 && (at < 0 || i < at) { at, hit = i, l }
        }
        if at < 0 { break }
        if at > 0 { parts = append(parts, app.Part{Text: value[:at]}) }
        parts = append(parts, app.Part{Text: hit.text, Id: hit.id})
        value = value[at+len(hit.text):]
    }
    if parts == nil { return nil }
    if value != "" { parts = append(parts, app.Part{Text: value}) }
    return parts
}

// Market is the price card, read from the stored rate history.
func (s appSource) Market(lang string) app.Market {
    var now, ok = rates.Last()
    if !ok { return app.Market{} }
    var m = app.Market{OK: true, Price: rates.Price(now)}
    var periods = []struct {
        label string
        back  time.Duration
    }{
        {i18nl(lang).String("1 d"), 24 * time.Hour},
        {i18nl(lang).String("1 w"), 7 * 24 * time.Hour},
        {i18nl(lang).String("1 mo"), 30 * 24 * time.Hour},
        {i18nl(lang).String("3 mo"), 90 * 24 * time.Hour},
        {i18nl(lang).String("1 y"), 365 * 24 * time.Hour},
        {i18nl(lang).String("5 y"), 5 * 365 * 24 * time.Hour},
    }
    for _, p := range periods {
        var then, have = rates.At(time.Now().Add(-p.back))
        if !have || then <= 0 {
            m.Changes = append(m.Changes, app.Change{Label: p.label, Pct: "—", Neutral: true})
            continue
        }
        var pct = (now - then) / then * 100
        m.Changes = append(m.Changes, app.Change{Label: p.label,
            Pct: fmt.Sprintf("%+.1f%%", pct), Up: pct >= 0})
    }
    return m
}

func (s appSource) Fees() app.Fees {
    feesMu.Lock()
    var rec, ok, count = cachedFees, cachedFeesOK, cachedFeesCount
    feesMu.Unlock()
    if !ok { return app.Fees{OK: false} }
    var price, havePrice = rates.Last()
    var tier = func(rate float64) app.Tier {
        var t = app.Tier{Rate: trimNum(rate, 2)}
        if havePrice { t.USD = usd(int64(math.Round(rate*typicalTxVsize)), price) }
        return t
    }
    return app.Fees{OK: true, Fast: tier(rec.fastest), Hour: tier(rec.hour),
        Slow: tier(rec.minimum), TxCount: group(int64(count))}
}

// Mempool is the mempool page. A negative after asks for the whole page;
// otherwise it returns what an open page needs: the arrivals newer than after,
// those mined since, and the current fields.
func (s appSource) Mempool(lang string, after int64) app.Mempool {
    var out = app.Mempool{OK: true}
    var rows, ok = mempoolFields(lang)
    if after < 0 {
        out.Rows, out.OK = rows, ok
    } else if ok {
        out.Rows = rows
    }
    var top, txs, mined, more = mp.List(after)
    out.Top, out.Gone, out.More = top, mined, more
    for _, e := range txs {
        out.Txs = append(out.Txs, app.MempoolTx{Id: e.Txid, Short: short(e.Txid),
            Amount: amountText(e.Amount, lang), At: e.At.Unix(), Ago: relative(e.At.Unix(), lang)})
    }
    if !out.More { return out }
    var whole = s.Mempool(lang, -1)
    whole.More = true
    return whole
}

// mempoolFields are the mempool page's figures: size, transaction count, flow
// rate and total amount, read from memory.
func mempoolFields(lang string) ([]app.Field, bool) {
    if !core.Enabled() {
        return []app.Field{{Label: i18nl(lang).String("Bitcoin node connection is not configured")}}, false
    }
    var count, size, statsOK = mp.Stats()
    if !statsOK {
        return []app.Field{{Label: i18nl(lang).String("Sorry, something went wrong reading the mempool")}}, false
    }
    var pairs = [][2]string{
        {i18nl(lang).String("Size"),         humSize(size, 2, lang)},
        {i18nl(lang).String("Transactions"), group(count)},
    }
    var rate, rateOK, change, changeOK = mp.Flow(time.Now())
    if rateOK {
        var fr = i18nl(lang).Sprintf("%.1f tx/sec", rate)
        if changeOK { fr += fmt.Sprintf(" (%+.1f)", change) }
        pairs = append(pairs, [2]string{i18nl(lang).String("Flow rate"), fr})
    }
    var amount, _, ok = mp.Summary()
    if ok && count > 0 {
        pairs = append(pairs, [2]string{i18nl(lang).String("Total flow"), "~" + btcAmount(amount)})
    }
    return appFields(pairs), true
}

// Watching reports whether a chat on this platform watches id.
func (s appSource) Watching(chat int64, kind, id string) bool { return watching(s.platform, chat, id) }

// SetAlias names a watch the chat already has.
func (s appSource) SetAlias(chat int64, kind, id, alias string) (bool, error) {
    return setAlias(s.platform, chat, id, alias)
}

// MinerChart is the bar chart under a miner's details, as of now.
func (s appSource) MinerChart(lang, name, data, period string) app.Chart {
    return minerChart(lang, name, data, period, time.Now())
}
