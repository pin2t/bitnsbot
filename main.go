package main

import "context"
import "flag"
import "fmt"
import "html"
import "os"
import "os/signal"
import "strconv"
import "strings"
import "sync"
import "syscall"
import "time"
import "runtime/debug"
import "bitnsbot/blocks"
import "bitnsbot/btcnodes"
import "bitnsbot/addrbal"
import "bitnsbot/app"
import "bitnsbot/core"
import "bitnsbot/chats"
import "bitnsbot/cursors"
import "bitnsbot/addrstat"
import "bitnsbot/addrindex"
import "bitnsbot/logging"
import "bitnsbot/max"
import "bitnsbot/miners"
import "bitnsbot/mp"
import "bitnsbot/rates"
import "bitnsbot/signals"
import "bitnsbot/telegram"
import "bitnsbot/txwatches"
import "bitnsbot/watches"
import "unicode/utf8"
import "math"
import "regexp"
import "bitnsbot/lru"
import "sort"

var configPath      = flag.String("config", "", "path to the TOML configuration file")
var verbose         = flag.Int("verbose", 0, "log verbosity: 0=ERR/WARN/status, 1=+INFO, 2=+NET/DB (raw external traffic and storage requests)")

// stopBackup ends the backup goroutine, when one was started.
var stopBackup func()

var ver = "1.4"
var commit = ""

// main reads the config, opens the database, connects to Bitcoin Core, and
// starts the messengers whose tokens are given along with the background
// updaters. It then runs until a signal and shuts down.
func main() {
    var b, _ = debug.ReadBuildInfo()
    if b != nil {
        for _, s := range b.Settings {
            if s.Key == "vcs.revision" { commit = s.Value[:6] }
        }
    }
    flag.Usage = func() {
        fmt.Fprintf(flag.CommandLine.Output(), "Usage of %s:\n", os.Args[0])
        flag.PrintDefaults()
    }
    flag.Parse()
    logging.SetVerbose(*verbose)
    var cfg, cfgErr = loadConfig(*configPath)
    if cfgErr != nil {
        logging.Fatal("config: %v", cfgErr)
    }
    if cfg.Telegram.Token == "" && cfg.Max.Token == "" {
        logging.Fatal("telegram.token or max.token is required")
    }
    if cfg.Telegram.Token != "" && cfg.Telegram.RegisterWebhook && cfg.Telegram.WebhookURL == "" {
        logging.Fatal("telegram.webhookURL is required when telegram.registerWebhook is true")
    }
    var err error
    if err = openDB(cfg.DB.Path); err != nil {
        logging.Fatal("open database: %v", err)
    }
    if err = cursors.Init(db); err != nil { logging.Fatal("open database: cursors: %v", err) }
    if err = chats.Init(db); err != nil { logging.Fatal("open database: chats: %v", err) }
    if err = blocks.Init(db); err != nil { logging.Fatal("open database: blocks: %v", err) }
    if err = rates.Init(db); err != nil { logging.Fatal("open database: rates: %v", err) }
    if err = watches.Init(db); err != nil { logging.Fatal("open database: watches: %v", err) }
    if err = miners.Init(db); err != nil { logging.Fatal("open database: miners: %v", err) }
    if err = addrstat.Init(db); err != nil { logging.Fatal("open database: addrstat: %v", err) }
    if err = addrbal.Init(db); err != nil { logging.Fatal("open database: addrbal: %v", err) }
    if err = addrindex.Init(db); err != nil { logging.Fatal("open database: addrindex: %v", err) }
    rates.Start()
    if cfg.DB.Backup.Path != "" {
        _, stopBackup = startBackup(cfg.DB.Backup.Path, cfg.DB.Backup.Interval, cfg.DB.Backup.Script)
    }
    if cfg.Core.URL != "" {
        if err := core.Init(cfg.Core.URL, cfg.Core.User, cfg.Core.Password, cfg.Core.Cookie); err != nil {
            logging.Fatal("Bitcoin Core client: %v", err)
        }
        var ctx, cancel = context.WithTimeout(context.Background(), 15*time.Second)
        var height, herr = core.GetBlockCount(ctx)
        cancel()
        if herr != nil {
            logging.Fatal("Bitcoin Core at %s: %v", cfg.Core.URL, herr)
        }
        logging.Status("connected to Bitcoin Core at %s (height %d)", cfg.Core.URL, height)
    }
    var platforms []string
    if cfg.Telegram.Token != "" {
        if err := telegram.Start(telegram.Options{
            Token:       cfg.Telegram.Token,
            APIBaseURL:  cfg.Telegram.API,
            Server:      cfg.Telegram.listen.options(""),
            WebhookURL:  cfg.Telegram.WebhookURL,
            Secret:      cfg.Telegram.Secret,
            Register:    cfg.Telegram.RegisterWebhook,
            Menus:       menus(),
            Message:     message,
            Callback:    callback,
            AppServer:   cfg.Telegram.App.options(""),
            App:         appSource{platform: telegram.Platform},
        }); err != nil {
            logging.Fatal("Telegram: %v", err)
        }
        platforms = append(platforms, telegram.Platform)
    }
    if cfg.Max.Token != "" {
        if err := max.Start(max.Options{
            Token:      cfg.Max.Token,
            Server:     cfg.Max.listen.options(""),
            WebhookURL: cfg.Max.WebhookURL,
            Secret:     cfg.Max.Secret,
            AppServer:  cfg.Max.App.options(""),
            App:        appSource{platform: max.Platform},
            Message:    message,
            Callback:   callback,
            Started:    started,
        }); err != nil {
            logging.Fatal("MAX: %v", err)
        }
        platforms = append(platforms, max.Platform)
    }
    miners.Start()
    startIndexUpdates()
    startNotify(platforms...)
    mp.Start()
    startMempoolSummary()
    startMempoolFees()
    startNetworkStats()
    startMarketUpdates()
    if core.Enabled() && len(cfg.Core.ZMQ) > 0 {
        if err := startZMQ(context.Background(), cfg.Core.ZMQ); err != nil {
            logging.Fatal("subscribe to Bitcoin Core ZMQ: %v", err)
        }
    }
    var ctx, stop = signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
    defer stop()
    <-ctx.Done()
    stop()
    shutdown()
}

// shutdown tears down in dependency order: the webhook servers and Mini Apps,
// then the notifiers and the backup, then the database.
func shutdown() {
    logging.Status("shutting down")
    var ctx, cancel = context.WithTimeout(context.Background(), 15*time.Second)
    defer cancel()
    if err := telegram.Shutdown(ctx); err != nil {
        logging.Err("Telegram shutdown: %v", err)
    }
    if err := max.Shutdown(ctx); err != nil {
        logging.Err("MAX shutdown: %v", err)
    }
    stopNotify()
    if stopBackup != nil { stopBackup() }
    if err := closeDB(); err != nil {
        logging.Err("close watches database: %v", err)
    }
}

// message handles a message typed in a chat on either platform: it records the
// chat, logs the message and dispatches it. body is the update as the platform
// sent it.
func message(platform string, chat int64, name, text, lang string, body []byte) {
    if err := chats.Update(platform, chat, lang, body); err != nil { logging.Err("record chat %d: %v", chat, err) }
    logMessage(platform, chat, name, text)
    var command, arg = parseCommand(text)
    switch command {
    case "/start":
        start(platform, chat)
    case "/info":
        info(platform, chat, arg)
    case "/watch":
        watchCmd(platform, chat, arg, body)
    case "/unwatch":
        unwatch(platform, chat, arg)
    case "/watches":
        watchesCmd(platform, chat)
    case "/fees":
        fees(platform, chat)
    case "/mempool":
        mempoolCmd(platform, chat)
    case "/miners":
        minersCmd(platform, chat)
    case "/market":
        marketCmd(platform, chat)
    case "":
        var pending, err = chats.Take(platform, chat, chats.Info)
        if err != nil { logging.Err("chat %d state: %v", chat, err) }
        if pending {
            info(platform, chat, text)
            return
        }
        if pending, err = chats.Take(platform, chat, chats.Watch); err != nil { logging.Err("chat %d state: %v", chat, err) }
        if pending {
            watchCmd(platform, chat, text, body)
            return
        }
        if pending, err = chats.Take(platform, chat, chats.Unwatch); err != nil { logging.Err("chat %d state: %v", chat, err) }
        if pending {
            unwatch(platform, chat, text)
        }
    }
}

// callback handles a tapped id button by running /info on the id it carries.
func callback(platform string, chat int64, name, id, lang string, body []byte) {
    if err := chats.Update(platform, chat, lang, body); err != nil { logging.Err("record chat %d: %v", chat, err) }
    logMessage(platform, chat, name, id)
    info(platform, chat, id)
}

// started answers the bot being started in a chat with the start message.
func started(platform string, chat int64, name, lang string, body []byte) {
    if err := chats.Update(platform, chat, lang, body); err != nil { logging.Err("record chat %d: %v", chat, err) }
    logMessage(platform, chat, name, "/start")
    start(platform, chat)
}

// chatNames remembers who each chat last heard from, so messages sent to it
// are logged with a name.
var chatNames = lru.New[chatKey, string](10000)

// logLimit is how many characters of a message the log keeps.
const logLimit = 100

// logMessage logs a message received in a chat and remembers the sender's
// name.
func logMessage(platform string, chat int64, name, text string) {
    chatNames.Put(chatKey{platform, chat}, name)
    logging.Info("bot (%s) <-- %s (%d): %s", platform, name, chat, logText(text))
}

// logSent logs a message sent to a chat, under the name it was last heard from
// as.
func logSent(platform string, chat int64, text string) {
    var name, ok = chatNames.Get(chatKey{platform, chat})
    if !ok { name = "unknown" }
    logging.Info("bot (%s) --> %s (%d): %s", platform, name, chat, logText(text))
}

// logText renders a message as one log line: tags dropped, entities decoded,
// line breaks made spaces, cut to logLimit characters.
func logText(text string) string {
    var plain = html.UnescapeString(htmlTag.ReplaceAllString(text, ""))
    plain = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ").Replace(plain)
    var runes = []rune(plain)
    if len(runes) > logLimit { return string(runes[:logLimit]) + "..." }
    return plain
}

// htmlTag matches one HTML tag, for logText to drop.
var htmlTag = regexp.MustCompile(`<[^>]*>`)

func parseCommand(text string) (command, arg string) {
    var fields = strings.SplitN(strings.TrimSpace(text), " ", 2)
    if !strings.HasPrefix(fields[0], "/") { return "", "" }
    command = strings.SplitN(fields[0], "@", 2)[0]
    if len(fields) > 1 { arg = strings.TrimSpace(fields[1]) }
    return command, arg
}

// commands lists the bot's commands, for both the /start reply and the command
// menu. The menu description is the part of the line after the dash.
var commands = []struct{ name, line string }{
    {"info", "• <b>/info</b> — look up a transaction, block, or address\n"},
    {"watch", "• <b>/watch</b> — get notified when an address receives a payment, or when a transaction confirms\n"},
    {"unwatch", "• <b>/unwatch</b> — stop watching an address or transaction\n"},
    {"watches", "• <b>/watches</b> — list what you're currently watching\n"},
    {"fees", "• <b>/fees</b> — show current network fee estimates\n"},
    {"mempool", "• <b>/mempool</b> — show current mempool size and totals\n"},
    {"miners", "• <b>/miners</b> — top mining pools by blocks mined\n"},
    {"market", "• <b>/market</b> — price, market cap, volume and recent changes\n"},
    {"start", "• <b>/start</b> — show this message\n"},
}

func start(platform string, chat int64) {
    send(platform, chat, startText(chatLang(platform, chat)), nil)
}

// startText is the /start reply in a language.
func startText(lang string) string {
    var text = i18nl(lang).String("<a href=\"https://bitnsbot.com\">Bitnsbot</a>. I keep an eye on the Bitcoin network for you.") + "\n\n"
    for _, c := range commands { text += i18nl(lang).String(c.line) }
    return text + "\n" +
        i18nl(lang).Sprintf("Version %s. Build %s. Source code <a href=\"https://github.com/pin2t/bitnsbot\">bitnsbot</a>. Don't forget to give me a ⭐",
            ver, commit)
}

// menuDescription is the text Telegram shows beside a command in the menu: the
// /start line without its bullet and command prefix.
func menuDescription(line string) string {
    var _, desc, _ = strings.Cut(line, " — ")
    return strings.TrimSuffix(desc, "\n")
}

// menus is the command menu in every language, keyed by language code. English
// is under an empty code.
func menus() map[string][]telegram.Command {
    var langs = []string{""}
    for lang := range langTrans { langs = append(langs, lang) }
    var out = map[string][]telegram.Command{}
    for _, lang := range langs {
        for _, c := range commands {
            out[lang] = append(out[lang], telegram.Command{Command: c.name,
                Description: menuDescription(langTrans[lang].String(c.line))})
        }
    }
    return out
}

// chatKey names a chat on a platform.
type chatKey struct {
    platform string
    chat     int64
}

// maxSubscriptionsPerChat bounds how many address and transaction watches one
// chat may hold.
const maxSubscriptionsPerChat = 500

// atWatchLimit reports whether a chat already holds as many watches, of both
// kinds together, as it may.
func atWatchLimit(platform string, chat int64) (bool, error) {
    var count, err = watches.Count(platform, chat)
    if err != nil { return false, err }
    return count+len(txwatches.For(platform, chat)) >= maxSubscriptionsPerChat, nil
}

// addWatch records a watch and starts what makes it fire: the notifier
// goroutine and the local matcher for an address, the in-memory list for a
// transaction. msg is the update the watch is made by, nil from the Mini App.
func addWatch(platform string, chat int64, target, alias string, msg []byte) error {
    if app.IsTxID(target) {
        txwatches.Add(target, platform, chat, alias)
    } else {
        if err := watches.Add(platform, chat, target, alias, msg); err != nil { return err }
        startNotifyChat(platform, chat, target, alias)
        if core.Enabled() { seedOutpoints([]string{target}) }
    }
    logging.Info("added subscription %s for %s chat %d (alias %q)", target, platform, chat, alias)
    return nil
}

// removeWatch reverses addWatch and reports whether anything was being
// watched.
func removeWatch(platform string, chat int64, target string) (bool, error) {
    if app.IsTxID(target) {
        if txwatches.Remove(target, platform, chat) == 0 { return false, nil }
        logging.Info("removed transaction watch %s for %s chat %d", target, platform, chat)
        return true, nil
    }
    var removed, err = watches.Remove(platform, chat, target)
    if err != nil { return false, err }
    if removed == 0 { return false, nil }
    stopNotifyChat(platform, chat, target)
    txwatches.RemoveAddrConfirms(target, platform, chat)
    unwatchScripts(target)
    logging.Info("removed subscription %s for %s chat %d", target, platform, chat)
    return true, nil
}

// setAlias renames an existing watch and reports whether there was one. It
// restarts the address's notifier and renames its pending confirmations, so
// later messages carry the new name.
func setAlias(platform string, chat int64, target, alias string) (bool, error) {
    if app.IsTxID(target) { return txwatches.SetAlias(target, platform, chat, alias) > 0, nil }
    var renamed, err = watches.SetAlias(platform, chat, target, alias)
    if err != nil { return false, err }
    if renamed == 0 { return false, nil }
    stopNotifyChat(platform, chat, target)
    startNotifyChat(platform, chat, target, alias)
    txwatches.SetAddrAlias(target, platform, chat, alias)
    logging.Info("renamed subscription %s for chat %d (alias %q)", target, chat, alias)
    return true, nil
}

// watching reports whether a chat watches target.
func watching(platform string, chat int64, target string) bool {
    if app.IsTxID(target) {
        for _, e := range txwatches.For(platform, chat) {
            if e.Txid == target { return true }
        }
        return false
    }
    var records, err = watches.List()
    if err != nil {
        logging.Err("list watches: %v", err)
        return false
    }
    for _, r := range records {
        if r.Platform == platform && r.Chat == chat && r.Address == target { return true }
    }
    return false
}

// watchCmd handles /watch. Without an argument it asks for one and leaves the
// chat waiting for it. body is the update carrying the argument.
func watchCmd(platform string, chat int64, arg string, body []byte) {
    if arg == "" {
        if err := chats.SetState(platform, chat, chats.Watch); err != nil { logging.Err("chat %d state: %v", chat, err) }
        send(platform, chat, i18n(platform, chat).String("Send an address or transaction to watch, optionally followed by an alias — all in one message, e.g. bc1q… John"), nil)
        return
    }
    if _, err := chats.Take(platform, chat, chats.Watch); err != nil { logging.Err("chat %d state: %v", chat, err) }
    var fields = strings.SplitN(arg, " ", 2)
    var watch = fields[0]
    var alias string
    if len(fields) > 1 { alias = strings.TrimSpace(fields[1]) }
    var full, err = atWatchLimit(platform, chat)
    if err != nil {
        logging.Err("count watches: %v", err)
        send(platform, chat, i18n(platform, chat).String("Sorry, something went wrong saving that watch"), nil)
        return
    }
    if full {
        logging.Info("rejected subscription for chat %d: at the limit of %d", chat, maxSubscriptionsPerChat)
        send(platform, chat, i18n(platform, chat).Sprintf("Sorry, this chat has reached the limit of %d subscriptions. Unwatch something first to add a new one.", maxSubscriptionsPerChat), nil)
        return
    }
    if err := addWatch(platform, chat, watch, alias, body); err != nil {
        logging.Err("add watch: %v", err)
        send(platform, chat, i18n(platform, chat).String("Sorry, something went wrong saving that watch"), nil)
        return
    }
    var msg string
    if alias != "" {
        msg = i18n(platform, chat).Sprintf("Watching %s (%s)", html.EscapeString(watch), html.EscapeString(alias))
    } else {
        msg = i18n(platform, chat).Sprintf("Watching %s", html.EscapeString(watch))
    }
    send(platform, chat, msg, nil)
}

// unwatch handles /unwatch. Without an argument it asks for one and leaves the
// chat waiting for it.
func unwatch(platform string, chat int64, arg string) {
    if arg == "" {
        if err := chats.SetState(platform, chat, chats.Unwatch); err != nil { logging.Err("chat %d state: %v", chat, err) }
        send(platform, chat, i18n(platform, chat).String("Send the watch you'd like to stop in a separate message"), nil)
        return
    }
    if _, err := chats.Take(platform, chat, chats.Unwatch); err != nil { logging.Err("chat %d state: %v", chat, err) }
    var removed, err = removeWatch(platform, chat, arg)
    if err != nil {
        logging.Err("remove watch: %v", err)
        send(platform, chat, i18n(platform, chat).String("Sorry, something went wrong removing that watch"), nil)
        return
    }
    if !removed {
        send(platform, chat, i18n(platform, chat).Sprintf("You're not watching %s", html.EscapeString(arg)), nil)
        return
    }
    send(platform, chat, i18n(platform, chat).Sprintf("Stopped watching %s", html.EscapeString(arg)), nil)
}

func watchesCmd(platform string, chat int64) {
    var records, err = watches.List()
    if err != nil {
        logging.Err("list watches: %v", err)
        send(platform, chat, i18n(platform, chat).String("Sorry, something went wrong listing your watches"), nil)
        return
    }
    var addresses, transactions, ids []string
    for _, r := range records {
        if r.Platform != platform || r.Chat != chat { continue }
        ids = append(ids, r.Address)
        var line = "<code>" + html.EscapeString(r.Address) + "</code>"
        if r.Alias != "" { line += " (" + html.EscapeString(r.Alias) + ")" }
        addresses = append(addresses, line)
    }
    for _, e := range txwatches.For(platform, chat) {
        ids = append(ids, e.Txid)
        var line = "<code>" + html.EscapeString(e.Txid) + "</code>"
        if e.Alias != "" { line += " (" + html.EscapeString(e.Alias) + ")" }
        transactions = append(transactions, line)
    }
    if len(addresses) == 0 && len(transactions) == 0 {
        send(platform, chat, i18n(platform, chat).String("You're not watching anything yet"), nil)
        return
    }
    var lines = []string{i18n(platform, chat).String("Your watches:")}
    if len(addresses) > 0 {
        lines = append(lines, "", i18n(platform, chat).String("Addresses:"))
        lines = append(lines, addresses...)
    }
    if len(transactions) > 0 {
        lines = append(lines, "", i18n(platform, chat).String("Transactions:"))
        lines = append(lines, transactions...)
    }
    send(platform, chat, strings.Join(lines, "\n"), ids)
}

const typicalTxVsize = 140

func fees(platform string, chat int64) {
    if !core.Enabled() {
        send(platform, chat, i18n(platform, chat).String("Bitcoin node connection is not configured"), nil)
        return
    }
    feesMu.Lock()
    var rec, ok, count = cachedFees, cachedFeesOK, cachedFeesCount
    feesMu.Unlock()
    if !ok {
        send(platform, chat, i18n(platform, chat).String("Fee estimates aren't available right now — couldn't read the mempool"), nil)
        return
    }
    var tiers = []struct {
        label string
        rate  float64
    }{
        {i18n(platform, chat).String("Fastest (10-20 min):"), rec.fastest},
        {i18n(platform, chat).String("Medium (~1 h):"),       rec.hour},
        {i18n(platform, chat).String("Minimum (2+ h):"),      rec.minimum},
    }
    var pad int
    for _, t := range tiers {
        if n := utf8.RuneCountInString(t.label) + 1; n > pad { pad = n }
    }
    var price, havePrice = rates.Last()
    var lines []string
    for _, t := range tiers {
        var cell = trimNum(t.rate, 2) + i18n(platform, chat).String(" sat/vB")
        if havePrice {
            cell += "  (≈ " + usd(int64(math.Round(t.rate*typicalTxVsize)), price) + ")"
        }
        lines = append(lines, fmt.Sprintf("%-*s %s", pad, t.label, cell))
    }
    var msg = i18n(platform, chat).Sprintf("Network fees projected from %s mempool transactions", group(int64(count)))
    if havePrice {
        msg += ". " + i18n(platform, chat).Sprintf("USD for a typical %d vB transaction", typicalTxVsize)
    }
    send(platform, chat, msg + "\n\n<pre>" + strings.Join(lines, "\n") + "</pre>", nil)
}

// feesMu guards the cached fee recommendation.
var feesMu sync.Mutex
var cachedFees recommendedFees
var cachedFeesOK bool
var cachedFeesCount int // number of mempool entries the fees were projected from

// startMempoolSummary recomputes the mempool totals every 10 minutes in the
// background, so /mempool can answer from memory.
func startMempoolSummary() {
    if !core.Enabled() { return }
    go func() {
        var calc = func() {
            var ctx, cancel = context.WithTimeout(context.Background(), 60*time.Second)
            defer cancel()
            mp.SetSummary(mempoolTotals(ctx))
            app.Notify("mempool")
        }
        calc()
        var t = time.NewTicker(10 * time.Minute)
        defer t.Stop()
        for range t.C {
            calc()
        }
    }()
}

// activeNodeWindow is how recently the node must have seen a peer for it to
// count as active.
var activeNodeWindow = 48 * time.Hour

var networkMu sync.Mutex
var cachedNetwork app.Network

// startMarketUpdates periodically tells open pages to fetch the Market card
// again.
func startMarketUpdates() {
    go func() {
        var t = time.NewTicker(10 * time.Minute)
        defer t.Stop()
        for range t.C {
            app.Notify("market")
        }
    }()
}

// startNetworkStats keeps the Blockchain card fresh, on a ticker and on every
// block. Only the ticker refreshes the node count.
func startNetworkStats() {
    if !core.Enabled() { return }
    go func() {
        var wake = signals.Subscribe(signals.Block)
        var funded = signals.Subscribe(signals.AddrBal)
        refreshNetwork(true)
        var t = time.NewTicker(10 * time.Minute)
        defer t.Stop()
        for {
            select {
            case <-t.C:
                refreshNetwork(true)
            case <-wake:
                refreshNetwork(false)
            case <-funded:
                refreshNetwork(false)
            }
        }
    }()
}

// resolveActiveNodes returns the "Active nodes" figure: the btcnodes.io count,
// else the node's own address scan, else prev.
func resolveActiveNodes(ctx context.Context, prev string) string {
    if n, ok := btcnodes.Count(ctx); ok { return group(n) }
    var addrs, aerr = core.GetNodeAddresses(ctx)
    if aerr == nil {
        var cutoff = time.Now().Add(-activeNodeWindow).Unix()
        var active int64
        for _, a := range addrs {
            if a.Time >= cutoff { active++ }
        }
        return group(active)
    }
    logging.Warn("network stats: node addresses: %v", aerr)
    return prev
}

// refreshNetwork rebuilds the Blockchain card and tells open pages. withNodes
// also refreshes the active node count; otherwise the last known one is kept.
func refreshNetwork(withNodes bool) {
    if !core.Enabled() { return }
    var ctx, cancel = context.WithTimeout(context.Background(), 60*time.Second)
    defer cancel()
    var info, err = core.GetBlockchainInfo(ctx)
    if err != nil {
        logging.Warn("network stats: %v", err)
        return
    }
    networkMu.Lock()
    var nodes, txs = cachedNetwork.Nodes, cachedNetwork.Txs
    networkMu.Unlock()
    if stats, serr := core.GetChainTxStats(ctx); serr == nil {
        txs = bigCount(stats.TxCount)
    } else {
        logging.Warn("network stats: chain tx stats: %v", serr)
        if txs == "" { txs = "—" }
    }
    if withNodes {
        nodes = resolveActiveNodes(ctx, nodes)
    }
    if nodes == "" { nodes = "—" }
    var funded = "—"
    if n, ok := addrbal.Count(); ok { funded = bigCount(n) }
    networkMu.Lock()
    cachedNetwork = app.Network{OK: true,
        Coins:  metric(toBTC(blocks.CirculatingSupply(info.Blocks)), 1),
        Cap:    "21 M",
        Blocks: group(info.Blocks),
        Size:   humSize(info.SizeOnDisk, 0, ""),
        Nodes:  nodes,
        Txs:    txs,
        Addresses: funded,
    }
    networkMu.Unlock()
    app.Notify("network")
}

func startMempoolFees() {
    if !core.Enabled() { return }
    go func() {
        var wake = signals.Subscribe(signals.Block)
        refreshFees()
        var t = time.NewTicker(10 * time.Minute)
        defer t.Stop()
        for {
            select {
            case <-t.C:
            case <-wake:
            }
            refreshFees()
        }
    }()
}

// refreshFees recomputes the fee recommendations and tells open pages.
func refreshFees() {
    if !core.Enabled() { return }
    var ctx, cancel = context.WithTimeout(context.Background(), 60*time.Second)
    defer cancel()
    var entries, err = core.RawMempoolVerbose(ctx)
    if err != nil {
        logging.Warn("fees: %v", err)
        return
    }
    var minFee float64
    if info, ierr := core.GetMempoolInfo(ctx); ierr == nil {
        minFee = info.MempoolMinFee
    }
    var rec = calculateRecommendedFee(buildProjectedBlocks(entries), minFee)
    feesMu.Lock()
    cachedFees, cachedFeesOK, cachedFeesCount = rec, true, len(entries)
    feesMu.Unlock()
    app.Notify("fees")
}

// mempoolSummaryLimit caps how many transactions the mempool totals are
// computed for.
var mempoolSummaryLimit int64 = 20000

// mempoolCmd handles /mempool: size, transaction count, flow rate and the
// cached totals.
func mempoolCmd(platform string, chat int64) {
    if !core.Enabled() {
        send(platform, chat, i18n(platform, chat).String("Bitcoin node connection is not configured"), nil)
        return
    }
    var ctx, cancel = context.WithTimeout(context.Background(), 30*time.Second)
    defer cancel()
    var info, err = core.GetMempoolInfo(ctx)
    if err != nil {
        logging.Err("get mempool info: %v", err)
        send(platform, chat, i18n(platform, chat).String("Sorry, something went wrong reading the mempool"), nil)
        return
    }
    var pairs = [][2]string{
        {i18n(platform, chat).String("Size"),         humSize(info.Bytes, 2, chatLang(platform, chat))},
        {i18n(platform, chat).String("Transactions"), group(int64(info.Size))},
    }
    var rate, rateOK, change, changeOK = mp.Flow(time.Now())
    if rateOK {
        var fr = i18n(platform, chat).Sprintf("%.1f tx/sec", rate)
        if changeOK {
            fr += fmt.Sprintf(" (%+.1f)", change)
        }
        pairs = append(pairs, [2]string{i18n(platform, chat).String("Flow rate"), fr})
    }
    if info.Size > 0 {
        var amount, fee, ok = mp.Summary()
        if ok {
            pairs = append(pairs,
                [2]string{i18n(platform, chat).String("Total flow"), "~" + btcAmount(amount)},
                [2]string{i18n(platform, chat).String("Total fees"), "~" + btcAmount(fee)},
            )
        }
    }
    send(platform, chat, i18n(platform, chat).Sprintf("Mempool\n\n<pre>%s</pre>", joinAlign(pairs)), nil)
}

// mempoolTotals sums the fees and output amounts of every mempool transaction.
// Transactions that leave meanwhile are skipped; ok is false when it ran out
// of time.
func mempoolTotals(ctx context.Context) (amount, fee int64, ok bool) {
    var pool, err = core.RawMempoolVerbose(ctx)
    if err != nil { return 0, 0, false }
    var txids = make([]string, 0, len(pool))
    for id, e := range pool {
        fee += toSat(e.Fees.Base)
        txids = append(txids, id)
    }
    var mu sync.Mutex
    var wg sync.WaitGroup
    var sem = make(chan struct{}, 16)
    for _, id := range txids {
        wg.Add(1)
        sem <- struct{}{}
        go func(id string) {
            defer wg.Done()
            defer func() { <-sem }()
            var tx, e = core.GetRawTransaction(ctx, id)
            if e != nil { return }
            var out int64
            for _, v := range tx.Vout { out += toSat(v.Value) }
            mu.Lock()
            amount += out
            mu.Unlock()
        }(id)
    }
    wg.Wait()
    if ctx.Err() != nil { return 0, 0, false }
    return amount, fee, true
}

// minersCmd handles /miners: the top 10 mining pools with their blocks,
// rewards, fees and estimated power draw.
func minersCmd(platform string, chat int64) {
    var top = miners.Top(10)
    if len(top) == 0 {
        send(platform, chat, i18n(platform, chat).String("No miner statistics yet — still collecting"), nil)
        return
    }
    var lines []string
    for i, m := range top {
        var blocks = i18np(chatLang(platform, chat)).Plural(int64(m.Blocks), "block")
        lines = append(lines, i18n(platform, chat).Sprintf("%d. %s. %s mined, reward %s BTC, fees %s BTC, consumption %s GW",
            i+1, m.Name, blocks, trimNum(toBTC(m.Reward), 2), trimNum(toBTC(m.Fees), 2), trimNum(m.ConsumptionGW, 1)))
    }
    send(platform, chat, i18n(platform, chat).String("Top miners by blocks mined:") + "\n\n" + strings.Join(lines, "\n"), nil)
}

// marketCmd handles /market: the price, market capitalisation, 24h volume and
// the price changes over several periods, all read from the database.
func marketCmd(platform string, chat int64) {
    var now, haveNow = rates.Last()
    var snapshot, haveSnapshot = rates.LastMarket()
    if haveSnapshot && snapshot.Price > 0 {
        now, haveNow = snapshot.Price, true
    }
    if !haveNow {
        send(platform, chat, i18n(platform, chat).String("No price data yet — still fetching"), nil)
        return
    }
    var pairs = [][2]string{{i18n(platform, chat).String("Price"), rates.Price(now)}}
    if haveSnapshot && snapshot.MarketCap > 0 {
        pairs = append(pairs, [2]string{i18n(platform, chat).String("Market cap"), money(snapshot.MarketCap, chatLang(platform, chat))})
    } else {
        pairs = append(pairs, [2]string{i18n(platform, chat).String("Market cap"), i18n(platform, chat).String("unavailable")})
    }
    if haveSnapshot && snapshot.Volume24h > 0 {
        pairs = append(pairs, [2]string{i18n(platform, chat).String("Volume 24h"), money(snapshot.Volume24h, chatLang(platform, chat))})
    } else {
        pairs = append(pairs, [2]string{i18n(platform, chat).String("Volume 24h"), i18n(platform, chat).String("unavailable")})
    }
    var periods = []struct {
        label string
        back  time.Duration
    }{
        {i18n(platform, chat).String("1 day"),    24 * time.Hour},
        {i18n(platform, chat).String("1 week"),   7 * 24 * time.Hour},
        {i18n(platform, chat).String("1 month"),  30 * 24 * time.Hour},
        {i18n(platform, chat).String("3 months"), 90 * 24 * time.Hour},
        {i18n(platform, chat).String("1 year"),   365 * 24 * time.Hour},
        {i18n(platform, chat).String("5 years"),  5 * 365 * 24 * time.Hour},
    }
    var changes [][2]string
    for _, p := range periods {
        if then, ok := rates.At(time.Now().Add(-p.back)); ok && then > 0 {
            changes = append(changes, [2]string{p.label, rates.Change(now, then)})
        }
    }
    if len(changes) > 0 {
        pairs = append(pairs, [2]string{i18n(platform, chat).String("Changes"), ""})
        for _, c := range changes { pairs = append(pairs, c) }
    }
    send(platform, chat, i18n(platform, chat).Sprintf("Bitcoin market\n\n<pre>%s</pre>", joinAlign(pairs)), nil)
}

// send replies in a chat on its platform, with a button for each id the text
// shows, and logs it.
func send(platform string, chat int64, text string, ids []string) {
    var ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
    defer cancel()
    var buttons = buttonIDs(ids)
    var err error
    switch platform {
    case telegram.Platform:
        err = telegram.Send(ctx, chat, text, buttons)
    case max.Platform:
        err = max.Send(ctx, chat, text, buttons)
    default:
        err = fmt.Errorf("unknown platform %q", platform)
    }
    if err != nil {
        logging.Err("send message: %v", err)
        return
    }
    logSent(platform, chat, text)
}

// maxButtons bounds how many buttons one message carries.
const maxButtons = 8

// buttonIDs picks the ids that get a button: in order, without duplicates,
// empties, placeholders or ids over 64 bytes, and at most maxButtons.
func buttonIDs(ids []string) []string {
    var seen = map[string]bool{}
    var out []string
    for _, id := range ids {
        if id == "" || id == "(non-standard)" || seen[id] || len(id) > 64 { continue }
        seen[id] = true
        out = append(out, id)
        if len(out) == maxButtons { break }
    }
    return out
}

// minerChart builds the chart under the miner page: one pool's blocks or
// consumption per day, week or month, in UTC calendar buckets read from the
// blocks table. Consumption is the pool's share of all the bucket's blocks at
// their difficulty. OK is false when the table holds no block in the period.
func minerChart(lang, name, data, period string, now time.Time) app.Chart {
    var out = app.Chart{Name: name, Data: data, Period: period}
    if db == nil { return out }
    var t = i18nl(lang)
    var short = []string{t.String("jan"), t.String("feb"), t.String("mar"), t.String("apr"), t.String("may"),
        t.String("jun"), t.String("jul"), t.String("aug"), t.String("sep"), t.String("oct"), t.String("nov"), t.String("dec")}
    var alone = []string{t.String("jan-alone"), t.String("feb-alone"), t.String("mar-alone"), t.String("apr-alone"),
        t.String("may-alone"), t.String("jun-alone"), t.String("jul-alone"), t.String("aug-alone"), t.String("sep-alone"),
        t.String("oct-alone"), t.String("nov-alone"), t.String("dec-alone")}
    now = now.UTC()
    var today = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
    var starts []time.Time
    switch period {
    case "quarter":
        var monday = today.AddDate(0, 0, -((int(today.Weekday()) + 6) % 7))
        for i := 12; i >= 0; i-- { starts = append(starts, monday.AddDate(0, 0, -7*i)) }
        out.Label = t.String("last 13 weeks")
    case "year":
        var first = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
        for i := 11; i >= 0; i-- { starts = append(starts, first.AddDate(0, -i, 0)) }
        out.Label = t.String("last 12 months")
    default:
        for i := 29; i >= 0; i-- { starts = append(starts, today.AddDate(0, 0, -i)) }
        out.Label = t.String("last 30 days")
    }
    var mined, all = make([]int64, len(starts)), make([]int64, len(starts))
    var difficulty = make([]float64, len(starts))
    var rows, err = db.Query("select ts, miner, difficulty from blocks where ts >= ?", starts[0].Unix())
    if err != nil {
        logging.Warn("mini app: miner chart: %v", err)
        return out
    }
    defer rows.Close()
    for rows.Next() {
        var ts int64
        var miner string
        var d float64
        if rows.Scan(&ts, &miner, &d) != nil { continue }
        var i = sort.Search(len(starts), func(i int) bool { return starts[i].Unix() > ts }) - 1
        all[i]++
        if miner == name {
            mined[i]++
            difficulty[i] += d
        }
    }
    if err := rows.Err(); err != nil {
        logging.Warn("mini app: miner chart: %v", err)
        return out
    }
    var consumption = func(m, n int64, d float64) float64 {
        if m == 0 { return 0 }
        return miners.Consumption(float64(m)/float64(n), d/float64(m))
    }
    var format = func(v float64) string {
        if data == "consumption" { return trimNum(v, 2) + " GW" }
        return i18np(lang).Plural(int64(v), "block")
    }
    var values = make([]float64, len(starts))
    var total, blocks, peak = int64(0), int64(0), 0.0
    var totalDifficulty float64
    for i := range starts {
        values[i] = float64(mined[i])
        if data == "consumption" { values[i] = consumption(mined[i], all[i], difficulty[i]) }
        if values[i] > peak { peak = values[i] }
        total += mined[i]
        blocks += all[i]
        totalDifficulty += difficulty[i]
    }
    if blocks == 0 { return out }
    out.OK = true
    out.Value = format(float64(total))
    if data == "consumption" { out.Value = format(consumption(total, blocks, totalDifficulty)) }
    var top = niceTop(peak, data != "consumption")
    out.Top, out.Mid = strconv.FormatFloat(top, 'f', -1, 64), strconv.FormatFloat(top/2, 'f', -1, 64)
    for i, s := range starts {
        var day = strconv.Itoa(s.Day()) + " " + short[s.Month()-1]
        var bar = app.Bar{Height: math.Round(values[i]/top*1000) / 10, Value: format(values[i]),
            Label: day + " " + strconv.Itoa(s.Year())}
        var tick = day
        switch period {
        case "quarter":
            var end = s.AddDate(0, 0, 6)
            var from = day
            if s.Year() != end.Year() { from += " " + strconv.Itoa(s.Year()) }
            bar.Label = from + " – " + strconv.Itoa(end.Day()) + " " + short[end.Month()-1] + " " + strconv.Itoa(end.Year())
        case "year":
            bar.Label = alone[s.Month()-1] + " " + strconv.Itoa(s.Year())
            tick = bar.Label
        }
        if i == 0 || i == len(starts)/2 || i == len(starts)-1 { bar.Tick = tick }
        out.Bars = append(out.Bars, bar)
    }
    return out
}

// niceTop is the top of a chart's scale: the smallest of 1, 2, 4, 6 or 8 times
// a power of ten that holds v, and at least 2 for whole counts.
func niceTop(v float64, whole bool) float64 {
    if whole && v < 2 { return 2 }
    if v <= 0 { return 1 }
    for k := int(math.Floor(math.Log10(v))); ; k++ {
        for _, m := range []float64{1, 2, 4, 6, 8} {
            var top = m * math.Pow10(k)
            if k < 0 { top = m / math.Pow10(-k) }
            if top >= v { return top }
        }
    }
}
