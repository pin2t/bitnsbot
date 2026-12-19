package main

import "bitnsbot/blocks"
import "bitnsbot/chats"
import "bitnsbot/app"
import "context"
import "html"
import "encoding/hex"
import "errors"
import "sort"
import "strconv"
import "strings"
import "sync"
import "time"
import "bitnsbot/addrindex"
import "bitnsbot/addrstat"
import "bitnsbot/core"
import "bitnsbot/logging"
import "bitnsbot/rates"

// info handles /info: it classifies arg as a transaction or block hash, a
// height or an address, and replies with its details. Without an argument it
// asks for one and leaves the chat waiting for it.
func info(platform string, chat int64, arg string) {
    if arg == "" {
        if err := chats.SetState(platform, chat, chats.Info); err != nil { logging.Err("chat %d state: %v", chat, err) }
        send(platform, chat, i18n(platform, chat).String("Please send Bitcoin address or transaction or block number or block hash"), nil)
        return
    }
    if _, err := chats.Take(platform, chat, chats.Info); err != nil { logging.Err("chat %d state: %v", chat, err) }
    if !core.Enabled() {
        send(platform, chat, i18n(platform, chat).String("Bitcoin node connection is not configured"), nil)
        return
    }
    var ctx, cancel = context.WithTimeout(context.Background(), 15*time.Second)
    defer cancel()
    if len(arg) == 64 {
        if app.IsTxID(arg) {
            transaction(ctx, platform, chat, arg)
            return
        }
        if header, err := core.GetBlockHeader(ctx, arg); err == nil {
            block(ctx, platform, chat, header.Height)
            return
        }
    }
    if height, err := strconv.ParseInt(arg, 10, 64); err == nil && height >= 0 {
        block(ctx, platform, chat, height)
        return
    }
    address(ctx, platform, chat, arg)
}

// txData describes one transaction: the lines /info prints, the ids that
// become buttons, the txid, whether it is confirmed, and the two sides of the
// app's flow.
type txData struct {
    pairs     [][2]string
    ids       []string
    canonical string
    confirmed bool
    inputs    []app.FlowPart
    outputs   []app.FlowPart
    inCount   int
    outCount  int
}

// txPairs builds the description of a transaction, shared by the bot's reply
// and the app's page. Only ids the text shows are returned for buttons.
func txPairs(ctx context.Context, lang string, txid string) (txData, bool) {
    var out txData
    var estimates = map[string]string{
        confETAFast:   i18nl(lang).String("~10-20 min"),
        confETAMedium: i18nl(lang).String("~1 hour"),
        confETASlow:   i18nl(lang).String("2+ hours"),
    }
    var tx, err = core.GetRawTransaction(ctx, txid)
    if err != nil { return out, false }
    var total int64
    for _, vout := range tx.Vout { total += toSat(vout.Value) }
    var coinbase = len(tx.Vin) > 0 && tx.Vin[0].Coinbase != ""
    var fee int64
    var inputs []string
    var inSats []int64
    var feeOK bool
    if !coinbase { fee, inputs, inSats, _, feeOK = txInputs(ctx, tx) }
    var outputs = outputAddrs(tx)
    var at = time.Time{}
    var current = true
    var blockHeight int64
    if tx.Confirmations == 0 {
        var confText = i18nl(lang).String("none (confirms in ~10-20 min)")
        if feeOK && tx.Vsize > 0 {
            confText = i18nl(lang).String("none (confirms in") + " " + estimates[confEstimate(float64(fee) / float64(tx.Vsize))] + ")"
        }
        out.pairs = append(out.pairs, [2]string{i18nl(lang).String("Confirmations"), confText})
    } else {
        at, current = time.Unix(tx.Time, 0), false
        if header, err := core.GetBlockHeader(ctx, tx.BlockHash); err == nil {
            blockHeight = header.Height
        }
        out.pairs = append(out.pairs, [2]string{i18nl(lang).String("Confirmations"), i18nl(lang).Sprintf("%d (block #%d)", tx.Confirmations, blockHeight)})
    }
    var rate, rateOK = usdRate(at, current)
    out.pairs = append(out.pairs, [2]string{i18nl(lang).String("Amount"), amountLine(total, at, current, lang)})
    if feeOK {
        var feeStr = group(fee) + " " + i18nl(lang).String("sats")
        if tx.Vsize > 0 {
            var feeRate = float64(fee) / float64(tx.Vsize)
            feeStr += " (" + trimNum(feeRate, 1) + i18nl(lang).String(" sat/vB") + ")"
        }
        out.pairs = append(out.pairs, [2]string{i18nl(lang).String("Fee"), feeStr})
    }
    var szMsg = group(int64(tx.Size)) + " " + i18nl(lang).String("B")
    if tx.Vsize > 0 { szMsg += i18nl(lang).Sprintf(" (%s vB)", group(int64(tx.Vsize))) }
    out.pairs = append(out.pairs, [2]string{i18nl(lang).String("Size"), szMsg})
    if feeOK {
        out.pairs = append(out.pairs, [2]string{i18nl(lang).String("Inputs"), compactAddrs(inputs)})
    }
    out.pairs = append(out.pairs, [2]string{i18nl(lang).String("Outputs"), compactAddrs(outputs)})
    if blockHeight > 0 {
        out.ids = append(out.ids, strconv.FormatInt(blockHeight, 10))
    }
    if tx.BlockHash != "" { out.ids = append(out.ids, tx.BlockHash) }
    out.ids = append(out.ids, firstN(inputs, shownAddrs)...)
    out.ids = append(out.ids, firstN(outputs, shownAddrs)...)
    for i, a := range inputs {
        var p = addrPart(a)
        p.Amount = flowAmount(inSats[i], rate, rateOK, lang)
        out.inputs = append(out.inputs, p)
    }
    for _, v := range tx.Vout {
        var p = addrPart(addressOf(v))
        p.Amount = flowAmount(toSat(v.Value), rate, rateOK, lang)
        out.outputs = append(out.outputs, p)
    }
    out.canonical, out.confirmed = tx.Txid, tx.Confirmations > 0
    out.inCount, out.outCount = len(tx.Vin), len(tx.Vout)
    return out, true
}

func transaction(ctx context.Context, platform string, chat int64, txid string) {
    var d, ok = txPairs(ctx, chatLang(platform, chat), txid)
    if !ok {
        send(platform, chat, i18n(platform, chat).Sprintf("Couldn't find transaction %s", short(txid)), nil)
        return
    }
    send(platform, chat, i18n(platform, chat).Sprintf("Transaction <code>%s</code>\n\n<pre>%s</pre>", d.canonical, joinAlign(d.pairs)), d.ids)
}

// txInputs returns a transaction's fee, its input addresses and amounts in
// input order, and the amounts summed per address. Confirmed transactions
// carry their prevouts; for mempool ones they are fetched. ok is false when a
// fetch failed.
func txInputs(ctx context.Context, tx *core.Transaction) (fee int64, addrs []string, sats []int64, spent map[string]int64, ok bool) {
    spent = make(map[string]int64)
    var inSum int64
    var complete = true
    for _, vin := range tx.Vin {
        if vin.PrevOut == nil { complete = false; break }
        var v = toSat(vin.PrevOut.Value)
        inSum += v
        var a = addressOfScript(vin.PrevOut.ScriptPubKey)
        addrs = append(addrs, a)
        sats = append(sats, v)
        spent[a] += v
    }
    if complete {
        if tx.Fee > 0 { return toSat(tx.Fee), addrs, sats, spent, true }
        return inputsMinusOutputs(inSum, tx), addrs, sats, spent, true
    }
    return fetchInputs(ctx, tx)
}

// fetchInputs is txInputs for a mempool transaction: it fetches the previous
// transactions concurrently and derives the fee from inputs less outputs.
func fetchInputs(ctx context.Context, tx *core.Transaction) (fee int64, addrs []string, sats []int64, spent map[string]int64, ok bool) {
    var ids = map[string]bool{}
    for _, in := range tx.Vin {
        ids[in.Txid] = true
    }
    var prevouts = map[string]*core.Transaction{}
    var mu sync.Mutex
    var wg sync.WaitGroup
    var sem = make(chan struct{}, 16)
    var fetchErr error
    for id := range ids {
        wg.Add(1)
        sem <- struct{}{}
        go func(id string) {
            defer wg.Done()
            defer func() { <-sem }()
            var p, e = core.GetRawTransaction(ctx, id)
            mu.Lock()
            if e != nil {
                if fetchErr == nil { fetchErr = e }
            } else {
                prevouts[id] = p
            }
            mu.Unlock()
        }(id)
    }
    wg.Wait()
    if fetchErr != nil {
        return 0, nil, nil, nil, false
    }
    var inSum int64
    spent = make(map[string]int64)
    for _, vin := range tx.Vin {
        var p = prevouts[vin.Txid]
        if p == nil || int(vin.Vout) >= len(p.Vout) {
            return 0, nil, nil, nil, false
        }
        var v = toSat(p.Vout[vin.Vout].Value)
        inSum += v
        var a = addressOf(p.Vout[vin.Vout])
        addrs = append(addrs, a)
        sats = append(sats, v)
        spent[a] += v
    }
    return inputsMinusOutputs(inSum, tx), addrs, sats, spent, true
}

func inputsMinusOutputs(inSum int64, tx *core.Transaction) int64 {
    var outSum int64
    for _, v := range tx.Vout {
        outSum += toSat(v.Value)
    }
    if fee := inSum - outSum; fee > 0 { return fee }
    return 0
}

func firstN(s []string, n int) []string {
    if len(s) > n { return s[:n] }
    return s
}

func outputAddrs(tx *core.Transaction) []string {
    var addrs []string
    for _, v := range tx.Vout {
        addrs = append(addrs, addressOf(v))
    }
    return addrs
}

func addressOf(v core.Vout) string { return addressOfScript(v.ScriptPubKey) }

// addressOfScript names the address an output pays, or a placeholder when it
// has none.
func addressOfScript(s core.ScriptPubKey) string {
    if s.Address != "" { return s.Address }
    return "(non-standard)"
}

// shownAddrs is how many of a transaction's input or output addresses a reply
// lists.
const shownAddrs = 3

func compactAddrs(addrs []string) string {
    if len(addrs) == 0 { return "none" }
    var show, more = addrs, false
    if len(addrs) > shownAddrs {
        show, more = addrs[:shownAddrs], true
    }
    var parts []string
    for _, a := range show {
        parts = append(parts, short(a))
    }
    var s = strings.Join(parts, ", ")
    if more { s += ", ..." }
    return s
}

func block(ctx context.Context, platform string, chat int64, height int64) {
    if bi, ok := blocks.Load(height); ok {
        send(platform, chat, formatBlock(bi, chatLang(platform, chat)), nil)
        return
    }
    var hash, err = core.GetBlockHash(ctx, height)
    if err != nil {
        send(platform, chat, i18n(platform, chat).Sprintf("Couldn't find block %d", height), nil)
        return
    }
    var bi, ciErr = blocks.Compute(ctx, hash)
    if ciErr != nil {
        logging.Err("compute block %d: %v", height, ciErr)
        send(platform, chat, i18n(platform, chat).String("Sorry, something went wrong fetching that block"), nil)
        return
    }
    send(platform, chat, formatBlock(bi, chatLang(platform, chat)), nil)
}

// addrTxLimit bounds how many of an address's transactions are resolved for
// its statistics.
var addrTxLimit = 10000

// addressHistory resolves an address's index touches into transactions,
// concurrently. complete is false when the cap or the deadline cut it short.
func addressHistory(ctx context.Context, script []byte) (txs []*core.Transaction, complete bool) {
    var touches, capped = addrindex.Lookup(script, 10000)
    if len(touches) == 0 { return nil, !capped }
    if len(touches) > addrTxLimit {
        touches, capped = touches[:addrTxLimit], true
    }
    var byHeight = map[uint32][]uint16{}
    var heights []uint32
    for _, t := range touches {
        if _, seen := byHeight[t.Height]; !seen { heights = append(heights, t.Height) }
        byHeight[t.Height] = append(byHeight[t.Height], t.TxIndex)
    }
    var mu sync.Mutex
    var ids []string
    var wg sync.WaitGroup
    var sem = make(chan struct{}, 16)
    var failed bool
    for _, h := range heights {
        wg.Add(1)
        sem <- struct{}{}
        go func(h uint32) {
            defer wg.Done()
            defer func() { <-sem }()
            var hash, err = core.GetBlockHash(ctx, int64(h))
            if err != nil { mu.Lock(); failed = true; mu.Unlock(); return }
            var blk, berr = core.GetBlockTxids(ctx, hash)
            if berr != nil { mu.Lock(); failed = true; mu.Unlock(); return }
            mu.Lock()
            for _, idx := range byHeight[h] {
                if int(idx) < len(blk.Tx) { ids = append(ids, blk.Tx[idx]) }
            }
            mu.Unlock()
        }(h)
    }
    wg.Wait()
    for _, id := range ids {
        wg.Add(1)
        sem <- struct{}{}
        go func(id string) {
            defer wg.Done()
            defer func() { <-sem }()
            var tx, err = core.GetRawTransaction(ctx, id)
            if err != nil { mu.Lock(); failed = true; mu.Unlock(); return }
            mu.Lock()
            txs = append(txs, tx)
            mu.Unlock()
        }(id)
    }
    wg.Wait()
    sort.Slice(txs, func(i, j int) bool { return txs[i].Time < txs[j].Time })
    return txs, !capped && !failed && ctx.Err() == nil
}

// addrTxBatch is how many transactions one batch of the address page holds.
const addrTxBatch = 5

// addressTxViews resolves one batch of an address's transactions, newest
// first, skipping the from already shown. ok is false when the address is
// invalid or the lookup failed.
func addressTxViews(ctx context.Context, lang, addr string, from int) (views []app.Tx, more, ok bool) {
    var ai, err = core.ValidateAddress(ctx, addr)
    if err != nil || !ai.IsValid { return nil, false, false }
    var script, derr = hex.DecodeString(ai.ScriptPubKey)
    if derr != nil { return nil, false, false }
    var touches, _ = addrindex.LookupFrom(script, txStartHeight(addr), from+addrTxBatch+1)
    if len(touches) == 0 { return nil, false, true }
    var window []addrindex.Touch
    if len(touches) > from+addrTxBatch {
        more = true
        window = touches[from : from+addrTxBatch]
    } else {
        if from >= len(touches) { return nil, false, true }
        window = touches[from:]
    }
    for _, tx := range resolveTouches(ctx, window) {
        views = append(views, txView(tx, addr, lang))
    }
    return views, more, true
}

// txStartHeight is the block an address's index scan starts from: the one of
// its last activity when its statistics are current, otherwise the tip.
func txStartHeight(addr string) uint32 {
    var s, ok = addrstat.Get(addr)
    if !ok || s.Last <= 0 { return 0 }
    var statCursor, statOK = addrstat.Height()
    var indexCursor, indexOK = addrindex.Height()
    if !statOK || !indexOK || statCursor < int64(indexCursor) { return 0 }
    if h, ok := blocks.ByTime(s.Last); ok && h > 0 { return uint32(h) }
    return 0
}

// resolveTouches turns index touches into their transactions, newest first.
func resolveTouches(ctx context.Context, touches []addrindex.Touch) []*core.Transaction {
    if len(touches) == 0 { return nil }
    var byHeight = map[uint32][]uint16{}
    var heights []uint32
    for _, t := range touches {
        if _, seen := byHeight[t.Height]; !seen { heights = append(heights, t.Height) }
        byHeight[t.Height] = append(byHeight[t.Height], t.TxIndex)
    }
    var mu sync.Mutex
    var ids = map[uint32]map[uint16]string{}
    var order []addrindex.Touch
    var wg sync.WaitGroup
    var sem = make(chan struct{}, 16)
    for _, h := range heights {
        wg.Add(1)
        sem <- struct{}{}
        go func(h uint32) {
            defer wg.Done()
            defer func() { <-sem }()
            var hash, err = core.GetBlockHash(ctx, int64(h))
            if err != nil { return }
            var blk, berr = core.GetBlockTxids(ctx, hash)
            if berr != nil { return }
            mu.Lock()
            for _, idx := range byHeight[h] {
                if int(idx) < len(blk.Tx) {
                    if ids[h] == nil { ids[h] = map[uint16]string{} }
                    ids[h][idx] = blk.Tx[idx]
                }
            }
            mu.Unlock()
        }(h)
    }
    wg.Wait()
    for _, t := range touches {
        if ids[t.Height][t.TxIndex] != "" { order = append(order, t) }
    }
    if len(order) == 0 { return nil }
    var found = map[string]*core.Transaction{}
    for _, t := range order {
        var id = ids[t.Height][t.TxIndex]
        wg.Add(1)
        sem <- struct{}{}
        go func(id string) {
            defer wg.Done()
            defer func() { <-sem }()
            var tx, err = core.GetRawTransaction(ctx, id)
            if err != nil { return }
            mu.Lock()
            found[id] = tx
            mu.Unlock()
        }(id)
    }
    wg.Wait()
    var out []*core.Transaction
    for _, t := range order {
        if tx := found[ids[t.Height][t.TxIndex]]; tx != nil { out = append(out, tx) }
    }
    return out
}

// txView builds one transaction for an address page: its time, the address's
// net gain or loss with a USD estimate, and the addresses on both sides.
func txView(tx *core.Transaction, addr, lang string) app.Tx {
    var delta int64
    for _, v := range tx.Vout {
        if v.ScriptPubKey.Address == addr { delta += toSat(v.Value) }
    }
    for _, in := range tx.Vin {
        if in.PrevOut != nil && in.PrevOut.ScriptPubKey.Address == addr {
            delta -= toSat(in.PrevOut.Value)
        }
    }
    var v = app.Tx{Id: tx.Txid, Short: short(tx.Txid), Time: day(tx.Time, lang), Amount: signedAmountText(delta, lang),
        InCount: len(tx.Vin), OutCount: len(tx.Vout)}
    var rate float64
    var rateOK bool
    if tx.Time > 0 { rate, rateOK = rates.At(time.Unix(tx.Time, 0)) }
    if !rateOK { rate, rateOK = rates.Last() }
    if rateOK { v.USD = "≈ " + usd(delta, rate) }
    if len(tx.Vin) == 0 || tx.Vin[0].Coinbase == "" {
        for i, in := range tx.Vin {
            if i == cardAddrs {
                v.Inputs = append(v.Inputs, app.FlowPart{Text: "..."})
                break
            }
            v.Inputs = append(v.Inputs, inputPart(in))
        }
    }
    for i, out := range tx.Vout {
        if i == cardAddrs {
            v.Outputs = append(v.Outputs, app.FlowPart{Text: "..."})
            break
        }
        v.Outputs = append(v.Outputs, addrPart(out.ScriptPubKey.Address))
    }
    return v
}

// cardAddrs caps how many addresses each side of a transaction card shows.
const cardAddrs = 20

// inputPart is one input's address; a coinbase or a missing prevout gets a
// placeholder.
func inputPart(in core.Vin) app.FlowPart {
    if in.PrevOut == nil { return app.FlowPart{Text: "(non-standard)"} }
    return addrPart(in.PrevOut.ScriptPubKey.Address)
}

// addrPart is one address of a transaction flow, a link only when it is an
// address.
func addrPart(a string) app.FlowPart {
    if a == "" || a == "(non-standard)" { return app.FlowPart{Text: "(non-standard)"} }
    return app.FlowPart{Text: short(a), Id: a}
}

// usdRate is the rate a transaction's USD estimates use: the one nearest its
// time, or the latest for a mempool transaction.
func usdRate(at time.Time, current bool) (float64, bool) {
    if current { return rates.Last() }
    var rate, ok = rates.At(at)
    if !ok { return rates.Last() }
    return rate, true
}

// flowAmount formats one amount of a transaction flow, with its USD value when
// a rate is known.
func flowAmount(sat int64, rate float64, rateOK bool, lang string) string {
    if !rateOK { return amountText(sat, lang) }
    return amountText(sat, lang) + " (≈ " + usd(sat, rate) + ")"
}

// addressStats sums an address's transactions: total received, total sent,
// fees of its outgoing transactions, and the first and last transaction times.
func addressStats(txs []*core.Transaction, addr string) (received, sent, fees int64, firstT, lastT int64) {
    for _, tx := range txs {
        for _, v := range tx.Vout {
            if v.ScriptPubKey.Address == addr { received += toSat(v.Value) }
        }
        var fromAddr bool
        for _, in := range tx.Vin {
            if in.PrevOut != nil && in.PrevOut.ScriptPubKey.Address == addr {
                sent += toSat(in.PrevOut.Value)
                fromAddr = true
            }
        }
        if fromAddr { fees += toSat(tx.Fee) }
        if tx.Time > 0 {
            if firstT == 0 || tx.Time < firstT { firstT = tx.Time }
            if tx.Time > lastT { lastT = tx.Time }
        }
    }
    return
}

// statPairs renders a stored statistics record into the lines an address is
// described by.
func statPairs(addr string, s addrstat.Stat, lang string) [][2]string {
    var pairs = [][2]string{
        {i18nl(lang).String("Type"), addrTypeText(s.Type, addr)},
        {i18nl(lang).String("Balance"), compactBTC(s.Balance, lang)},
        {i18nl(lang).String("Total received"), compactBTC(s.Recv, lang)},
        {i18nl(lang).String("Total sent"), compactBTC(s.Sent, lang)},
        {i18nl(lang).String("Total flow"), compactBTC(s.Flow, lang)},
        {i18nl(lang).String("Total fees"), compactBTC(s.Fees, lang)},
        {i18nl(lang).String("Transactions"), group(s.Txs)},
    }
    if s.First > 0 { pairs = append(pairs, [2]string{i18nl(lang).String("First tx"), day(s.First, lang)}) }
    if s.Last > 0 { pairs = append(pairs, [2]string{i18nl(lang).String("Last tx"), day(s.Last, lang)}) }
    if s.First > 0 && s.Last > s.First {
        pairs = append(pairs, [2]string{i18nl(lang).String("Activity period"), periodText(time.Duration(s.Last-s.First) * time.Second, lang)})
    }
    return pairs
}

// addrTypeText names an address form for the Type line. An empty kind is
// worked out from the address.
func addrTypeText(kind, addr string) string {
    if kind == "" { _, kind, _ = addrindex.Decode(addr) }
    switch kind {
    case "p2sh":    return "script hash (P2SH)"
    case "segwit":  return "segwit (bech32)"
    case "taproot": return "taproot (P2TR)"
    }
    return "standard (P2PKH)"
}

// addrPairs builds the lines an address is described by, from its stored
// statistics when there are any and otherwise from the index and the node.
// valid is false when it is not an address.
func addrPairs(ctx context.Context, lang string, addr string) ([][2]string, bool, error) {
    if s, ok := addrstat.Get(addr); ok { return statPairs(addr, s, lang), true, nil }
    if !core.Enabled() { return nil, false, errors.New("no node configured") }
    var addrInfo, err = core.ValidateAddress(ctx, addr)
    if err != nil { return nil, false, err }
    if !addrInfo.IsValid { return nil, false, nil }
    var _, kind, known = addrindex.Decode(addr)
    var addrType = addrTypeText(kind, addr)
    if !known {
        if addrInfo.IsWitness {
            addrType = "segwit (bech32)"
        } else if addrInfo.IsScript {
            addrType = "script hash (P2SH)"
        }
    }
    var pairs = [][2]string{{i18nl(lang).String("Type"), addrType}}
    var script, decodeErr = hex.DecodeString(addrInfo.ScriptPubKey)
    var txs, complete = []*core.Transaction(nil), false
    if decodeErr == nil {
        txs, complete = addressHistory(ctx, script)
    }
    if _, ok := addrindex.Height(); !ok {
        pairs = append(pairs, [2]string{i18nl(lang).String("Activity"), i18nl(lang).String("unavailable (address index is still building)")})
    } else if len(txs) == 0 && !complete {
        pairs = append(pairs, [2]string{i18nl(lang).String("Activity"), i18nl(lang).String("unavailable")})
    } else {
        var received, sent, fees, firstT, lastT = addressStats(txs, addr)
        var count = group(int64(len(txs)))
        if !complete { count += "+" }
        pairs = append(pairs,
            [2]string{i18nl(lang).String("Balance"), compactBTC(received - sent, lang)},
            [2]string{i18nl(lang).String("Total received"), compactBTC(received, lang)},
            [2]string{i18nl(lang).String("Total sent"), compactBTC(sent, lang)},
            [2]string{i18nl(lang).String("Total flow"), compactBTC(received + sent, lang)},
            [2]string{i18nl(lang).String("Total fees"), compactBTC(fees, lang)},
            [2]string{i18nl(lang).String("Transactions"), count},
        )
        if firstT > 0 { pairs = append(pairs, [2]string{i18nl(lang).String("First tx"), day(firstT, lang)}) }
        if lastT > 0 { pairs = append(pairs, [2]string{i18nl(lang).String("Last tx"), day(lastT, lang)}) }
        if firstT > 0 && lastT > firstT {
            pairs = append(pairs, [2]string{i18nl(lang).String("Activity period"), periodText(time.Duration(lastT-firstT) * time.Second, lang)})
        }
    }
    return pairs, true, nil
}

func address(ctx context.Context, platform string, chat int64, addr string) {
    var pairs, valid, err = addrPairs(ctx, chatLang(platform, chat), addr)
    if err != nil {
        logging.Err("validate address: %v", err)
        send(platform, chat, i18n(platform, chat).String("Sorry, something went wrong looking up that address"), nil)
        return
    }
    if !valid {
        send(platform, chat, i18n(platform, chat).Sprintf("%s doesn't look like a valid Bitcoin address", html.EscapeString(addr)), nil)
        return
    }
    send(platform, chat, i18n(platform, chat).Sprintf("Address %s\n\n<pre>%s</pre>", short(addr), joinAlign(pairs)), nil)
}

func minerName(name, lang string) string {
    if name == "" { return i18nl(lang).String("Unknown") }
    return name
}

// blockPairs builds the label/value lines a block is described by. A pair with
// an empty value is a heading.
func blockPairs(bi *blocks.Info, lang string) [][2]string {
    var difficulty = metric(bi.Difficulty, 2)
    var pairs = [][2]string{
        {i18nl(lang).String("Hash"), short(bi.Hash)},
        {i18nl(lang).String("Time"), when(bi.Time, lang)},
        {i18nl(lang).String("Size"), humSize(int64(bi.Size), 2, lang)},
        {i18nl(lang).String("Transactions"), strconv.Itoa(bi.NumTx)},
        {i18nl(lang).String("Miner"), minerName(bi.Miner, lang)},
        {i18nl(lang).String("Difficulty"), difficulty},
    }
    switch {
    case !bi.FeesOK:     pairs = append(pairs, [2]string{i18nl(lang).String("Fees"), i18nl(lang).String("unavailable")})
    case bi.NumTx <= 1:  pairs = append(pairs, [2]string{i18nl(lang).String("Fees"), i18nl(lang).String("none (coinbase only)")})
    default:
        var feeLine = func (fee int64, sz int32) string {
            return group(fee) + " " + i18nl(lang).String("sats") +
                " (" + strings.TrimSuffix(strconv.FormatFloat(float64(fee) / float64(sz), 'f', 1, 64), ".0") + " " + i18nl(lang).String("sat/vB") + ")"
        }
        pairs = append(pairs,
            [2]string{i18nl(lang).String("Fees"), ""},
            [2]string{i18nl(lang).String("lowest"), feeLine(bi.FeeMin, bi.TxSizeMin)},
            [2]string{i18nl(lang).String("average"), feeLine(bi.FeeAvg, bi.TxSizeAvg)},
            [2]string{i18nl(lang).String("highest"), feeLine(bi.FeeMax, bi.TxSizeMax)},
        )
    }
    pairs = append(pairs,
        [2]string{i18nl(lang).String("Tx sizes"), ""},
        [2]string{i18nl(lang).String("minimum"), group(int64(bi.TxSizeMin)) + " " + i18nl(lang).String("B")},
        [2]string{i18nl(lang).String("average-tx"), group(int64(bi.TxSizeAvg)) + " " + i18nl(lang).String("B")},
        [2]string{i18nl(lang).String("maximum"), group(int64(bi.TxSizeMax)) + " " + i18nl(lang).String("B")},
        [2]string{i18nl(lang).String("Reward"), amountLine(bi.Reward, time.Unix(bi.Time, 0), false, lang)},
        [2]string{i18nl(lang).String("Reward + fees"), amountLine(bi.Total, time.Unix(bi.Time, 0), false, lang)},
    )
    return pairs
}

func formatBlock(bi *blocks.Info, lang string) string {
    return i18nl(lang).Sprintf("Block #%d\n\n<pre>%s</pre>", bi.Height, joinAlign(blockPairs(bi, lang)))
}
