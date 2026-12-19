package rates

import "encoding/json"
import "fmt"
import "io"
import "math"
import "net/http"
import "strconv"
import "strings"
import "time"
import "database/sql"
import "bitnsbot/logging"

var db *sql.DB

// tolerance is how far from the wanted time the nearest sample may be.
const tolerance = 36 * time.Hour

// historyHorizon is how old the oldest sample must be for the history to count
// as backfilled.
const historyHorizon = 3 * 365 * 24 * time.Hour

// rate is one stored sample: a USD/BTC price in cents at a time.
type rate struct {
    Time  time.Time
    Cents int64
}

// Init stores the handle and creates the tables when they are missing.
func Init(handle *sql.DB) error {
    db = handle
    if db == nil { return nil }
    for _, s := range []string{
        `create table if not exists rates (ts INTEGER PRIMARY KEY, cents INTEGER NOT NULL)`,
        `create table if not exists market (ts INTEGER PRIMARY KEY, price INTEGER NOT NULL, cap INTEGER NOT NULL,
            volume24h INTEGER NOT NULL)`,
    } {
        if _, err := db.Exec(s); err != nil { return err }
    }
    return nil
}

func store(r rate) error {
    logging.Db("store rate $%.2f", float64(r.Cents)/100)
    if db == nil { return nil }
    var _, err = db.Exec("insert into rates (ts, cents) values (?, ?) "+
        "on conflict(ts) do update set cents = excluded.cents", r.Time.Unix(), r.Cents)
    return err
}

// storeRates writes many samples in one transaction.
func storeRates(rates []rate) error {
    logging.Db("store %d rates", len(rates))
    if db == nil { return nil }
    var tx, err = db.Begin()
    if err != nil { return err }
    var stmt, perr = tx.Prepare("insert into rates (ts, cents) values (?, ?) " +
        "on conflict(ts) do update set cents = excluded.cents")
    if perr != nil {
        tx.Rollback()
        return perr
    }
    for _, r := range rates {
        if _, err := stmt.Exec(r.Time.Unix(), r.Cents); err != nil {
            stmt.Close()
            tx.Rollback()
            return err
        }
    }
    if err := stmt.Close(); err != nil {
        tx.Rollback()
        return err
    }
    return tx.Commit()
}

// Add stores a current USD/BTC rate.
func Add(usd float64) error {
    return store(rate{Time: time.Now(), Cents: int64(math.Round(usd * 100))})
}

// Last returns the newest stored rate, false when there is none.
func Last() (float64, bool) {
    if db == nil { return 0, false }
    logging.Db("last rate")
    var cents int64
    if db.QueryRow("select cents from rates order by ts desc limit 1").Scan(&cents) != nil {
        return 0, false
    }
    return float64(cents) / 100, true
}

// At returns the stored rate closest in time to t, false when none is within
// tolerance.
func At(t time.Time) (float64, bool) {
    if db == nil { return 0, false }
    logging.Db("rate at %d", t.Unix())
    var target = t.Unix()
    var best int64
    var bestDiff int64 = 1 << 62
    var found bool
    for _, q := range []string{
        "select ts, cents from rates where ts <= ? order by ts desc limit 1",
        "select ts, cents from rates where ts > ? order by ts limit 1",
    } {
        var ts, cents int64
        if db.QueryRow(q, target).Scan(&ts, &cents) != nil { continue }
        var diff = ts - target
        if diff < 0 { diff = -diff }
        if diff < bestDiff { bestDiff, best, found = diff, cents, true }
    }
    if !found || bestDiff > int64(tolerance.Seconds()) { return 0, false }
    return float64(best) / 100, true
}

// hasHistory reports whether the daily history has been backfilled.
func hasHistory() bool {
    if db == nil { return false }
    logging.Db("has history")
    var oldest int64
    if db.QueryRow("select ts from rates order by ts limit 1").Scan(&oldest) != nil { return false }
    var deep = time.Since(time.Unix(oldest, 0)) > historyHorizon
    logging.Db("has history %v", deep)
    return deep
}

var httpClient = &http.Client{Timeout: 10 * time.Second}

type source struct {
    name  string
    url   string
    parse func([]byte) (float64, error)
}

// sources are the price endpoints averaged on each update.
var sources = []source{
    {"coingecko", "https://api.coingecko.com/api/v3/simple/price?ids=bitcoin&vs_currencies=usd", parseCoinGecko},
    {"coinbase", "https://api.coinbase.com/v2/prices/BTC-USD/spot", parseCoinbase},
    {"blockchain.info", "https://blockchain.info/ticker", parseBlockchainInfo},
}

// historyURL is blockchain.info's daily BTC/USD price chart since 2009.
var historyURL = "https://api.blockchain.info/charts/market-price?timespan=all&format=json&sampled=false"

func parseCoinGecko(body []byte) (float64, error) {
    var v struct {
        Bitcoin struct {
            USD float64 `json:"usd"`
        } `json:"bitcoin"`
    }
    if err := json.Unmarshal(body, &v); err != nil { return 0, err }
    return v.Bitcoin.USD, nil
}

func parseCoinbase(body []byte) (float64, error) {
    var v struct {
        Data struct {
            Amount string `json:"amount"`
        } `json:"data"`
    }
    if err := json.Unmarshal(body, &v); err != nil { return 0, err }
    return strconv.ParseFloat(v.Data.Amount, 64)
}

func parseBlockchainInfo(body []byte) (float64, error) {
    var v struct {
        USD struct {
            Last float64 `json:"last"`
        } `json:"USD"`
    }
    if err := json.Unmarshal(body, &v); err != nil { return 0, err }
    return v.USD.Last, nil
}

func fetch(s source) (float64, error) {
    logging.Net("rates → GET %s", s.url)
    var resp, err = httpClient.Get(s.url)
    if err != nil { return 0, err }
    defer resp.Body.Close()
    var body, readErr = io.ReadAll(resp.Body)
    if readErr != nil { return 0, readErr }
    logging.Net("rates ← %s %s", s.name, body)
    if resp.StatusCode != http.StatusOK {
        return 0, fmt.Errorf("status %d", resp.StatusCode)
    }
    var rate, parseErr = s.parse(body)
    if parseErr != nil { return 0, parseErr }
    if rate <= 0 { return 0, fmt.Errorf("non-positive rate %v", rate) }
    return rate, nil
}

func parseHistory(body []byte) ([]rate, error) {
    var v struct {
        Values []struct {
            X int64   `json:"x"`
            Y float64 `json:"y"`
        } `json:"values"`
    }
    if err := json.Unmarshal(body, &v); err != nil { return nil, err }
    var records []rate
    for _, p := range v.Values {
        if p.Y <= 0 { continue }
        records = append(records, rate{Time: time.Unix(p.X, 0), Cents: int64(math.Round(p.Y * 100))})
    }
    return records, nil
}

func fetchHistory() ([]rate, error) {
    for attempt := 1; ; attempt++ {
        logging.Net("rates → GET %s (attempt %d/3)", historyURL, attempt)
        var resp, err = httpClient.Get(historyURL)
        if err == nil {
            var body, readErr = io.ReadAll(resp.Body)
            resp.Body.Close()
            if readErr == nil && resp.StatusCode == http.StatusOK {
                var records, parseErr = parseHistory(body)
                if parseErr == nil {
                    logging.Net("rates ← history %d daily samples", len(records))
                    return records, nil
                }
                logging.Warn("rate history: parse (attempt %d/3): %v", attempt, parseErr)
            } else if readErr != nil {
                logging.Warn("rate history: read (attempt %d/3): %v", attempt, readErr)
            } else {
                logging.Warn("rate history: status %d (attempt %d/3)", resp.StatusCode, attempt)
            }
        } else {
            logging.Warn("rate history: fetch (attempt %d/3): %v", attempt, err)
        }
        if attempt >= 3 {
            return nil, fmt.Errorf("rate history: all 3 attempts failed")
        }
        time.Sleep(10 * time.Second)
    }
}

// backfill loads the full daily history, unless it is stored already.
func backfill() {
    if hasHistory() { return }
    var records, err = fetchHistory()
    if err != nil {
        logging.Warn("rate history: %v", err)
        return
    }
    if len(records) == 0 { return }
    if err := storeRates(records); err != nil {
        logging.Err("rates history: %v", err)
        return
    }
    logging.Info("rates: stored %d historical BTC rates", len(records))
}

// update fetches every source and stores the average of those that succeeded.
func update() {
    var sum float64
    var names []string
    for _, s := range sources {
        var rate, err = fetch(s)
        if err != nil {
            logging.Warn("rate source %s: %v", s.name, err)
            continue
        }
        sum += rate
        names = append(names, s.name)
    }
    if len(names) == 0 {
        logging.Warn("no BTC rate sources available")
        return
    }
    var avg = sum / float64(len(names))
    if err := Add(avg); err != nil {
        logging.Err("store rate: %v", err)
        return
    }
    logging.Info("rates: $%.2f (avg of %s)", avg, strings.Join(names, ", "))
    updateMarket()
}

// updateMarket fetches and stores the market capitalisation and volume.
func updateMarket() {
    var m, ok = Snapshot()
    if !ok { return }
    if err := storeMarket(m); err != nil {
        logging.Err("rates: market: %v", err)
        return
    }
    logging.Info("rates: market cap $%.0f, 24h volume $%.0f", m.MarketCap, m.Volume24h)
}

// Start backfills the daily history and then refreshes the rate and market
// figures every 5 minutes.
func Start() {
    go func() {
        backfill()
        update()
        var t = time.NewTicker(5 * time.Minute)
        defer t.Stop()
        for range t.C {
            update()
        }
    }()
}

// marketURL is CoinGecko's snapshot of price, market capitalisation and 24h
// volume.
var marketURL = "https://api.coingecko.com/api/v3/simple/price?ids=bitcoin&vs_currencies=usd&include_market_cap=true&include_24hr_vol=true"

// Market is a snapshot of the price, market capitalisation and 24h volume, in
// USD.
type Market struct {
    Price     float64
    MarketCap float64
    Volume24h float64
}

func parseMarket(body []byte) (Market, error) {
    var v struct {
        Bitcoin struct {
            USD       float64 `json:"usd"`
            MarketCap float64 `json:"usd_market_cap"`
            Volume    float64 `json:"usd_24h_vol"`
        } `json:"bitcoin"`
    }
    if err := json.Unmarshal(body, &v); err != nil { return Market{}, err }
    if v.Bitcoin.USD <= 0 { return Market{}, fmt.Errorf("no price in response") }
    return Market{Price: v.Bitcoin.USD, MarketCap: v.Bitcoin.MarketCap, Volume24h: v.Bitcoin.Volume}, nil
}

// Snapshot fetches the current market figures, false when the fetch failed.
func Snapshot() (Market, bool) {
    logging.Net("rates: GET %s", marketURL)
    var resp, err = httpClient.Get(marketURL)
    if err != nil {
        logging.Warn("rates: market: %v", err)
        return Market{}, false
    }
    defer resp.Body.Close()
    var body, readErr = io.ReadAll(resp.Body)
    if readErr != nil {
        logging.Warn("rates: market: %v", readErr)
        return Market{}, false
    }
    logging.Net("rates: market %s", body)
    if resp.StatusCode != http.StatusOK {
        logging.Warn("rates: market: status %d", resp.StatusCode)
        return Market{}, false
    }
    var m, parseErr = parseMarket(body)
    if parseErr != nil {
        logging.Warn("rates: market: %v", parseErr)
        return Market{}, false
    }
    return m, true
}

// cents converts dollars to whole cents, the unit money is stored in.
func cents(usd float64) int64 { return int64(math.Round(usd * 100)) }

func storeMarket(m Market) error {
    if db == nil { return nil }
    logging.Db("store market cap %.0f volume %.0f", m.MarketCap, m.Volume24h)
    var _, err = db.Exec(`insert into market (ts, price, cap, volume24h) values (?, ?, ?, ?)
        on conflict(ts) do update set price = excluded.price, cap = excluded.cap, volume24h = excluded.volume24h`,
        time.Now().Unix(), cents(m.Price), cents(m.MarketCap), cents(m.Volume24h))
    if err != nil { logging.Err("store market: %v", err) }
    return err
}

// LastMarket returns the newest stored snapshot.
func LastMarket() (Market, bool) {
    if db == nil { return Market{}, false }
    logging.Db("rates: market")
    var price, cap_, volume int64
    if db.QueryRow("select price, cap, volume24h from market order by ts desc limit 1").Scan(
        &price, &cap_, &volume) != nil {
        return Market{}, false
    }
    return Market{Price: float64(price) / 100, MarketCap: float64(cap_) / 100, Volume24h: float64(volume) / 100}, true
}

// Price renders a dollar amount with cents and comma-grouped thousands:
// "$66,202.00".
func Price(usd float64) string {
    var sign = ""
    if usd < 0 { sign, usd = "-", -usd }
    var whole = int64(usd)
    var frac = int64(math.Round((usd - float64(whole)) * 100))
    if frac == 100 { whole, frac = whole+1, 0 }
    return fmt.Sprintf("%s$%s.%02d", sign, comma(whole), frac)
}

func comma(n int64) string {
    var s = strconv.FormatInt(n, 10)
    for i := len(s) - 3; i > 0; i -= 3 {
        s = s[:i] + "," + s[i:]
    }
    return s
}

// Change renders a price move as a signed amount and percentage: "+$1,608.42
// (+2.49%)".
func Change(now, then float64) string {
    var delta = now - then
    var sign = "+"
    if delta < 0 { sign = "" }
    var pct = ""
    if then > 0 {
        var p = strconv.FormatFloat(delta/then*100, 'f', 2, 64)
        p = strings.TrimRight(strings.TrimRight(p, "0"), ".")
        pct = fmt.Sprintf(" (%s%s%%)", sign, p)
    }
    return sign + Price(delta) + pct
}
