package rates

import "fmt"
import "net/http"
import "net/http/httptest"
import "path/filepath"
import "testing"
import "time"
import "database/sql"
import _ "modernc.org/sqlite"

func openTestDB(t *testing.T) *sql.DB {
    t.Helper()
    var handle, err = sql.Open("sqlite", filepath.Join(t.TempDir(), "rates.db"))
    if err != nil { t.Fatalf("open: %v", err) }
    if err := Init(handle); err != nil { t.Fatalf("init: %v", err) }
    t.Cleanup(func() { handle.Close(); db = nil })
    return handle
}

func TestRateParsers(t *testing.T) {
    if r, err := parseCoinGecko([]byte(`{"bitcoin":{"usd":58234.5}}`)); err != nil || r != 58234.5 {
        t.Fatalf("coingecko: %v %v", r, err)
    }
    if r, err := parseCoinbase([]byte(`{"data":{"amount":"58234.12","currency":"USD"}}`)); err != nil || r != 58234.12 {
        t.Fatalf("coinbase: %v %v", r, err)
    }
    if r, err := parseBlockchainInfo([]byte(`{"USD":{"last":58234.1,"symbol":"$"}}`)); err != nil || r != 58234.1 {
        t.Fatalf("blockchain.info: %v %v", r, err)
    }
}

// The history is parsed and its zero-price days skipped.
func TestParseRateHistory(t *testing.T) {
    var body = []byte(`{"status":"ok","values":[{"x":1230940800,"y":0.0},{"x":1420070400,"y":320.19},{"x":1783987200,"y":62242.32}]}`)
    var records, err = parseHistory(body)
    if err != nil {
        t.Fatalf("parse: %v", err)
    }
    if len(records) != 2 {
        t.Fatalf("expected 2 non-zero records, got %d", len(records))
    }
    if records[0].Time.Unix() != 1420070400 || records[0].Cents != 32019 {
        t.Fatalf("first record = %+v", records[0])
    }
}

// The history is backfilled once, and a second call fetches nothing.
func TestBackfillRates(t *testing.T) {
    openTestDB(t)
    var old = time.Now().Add(-5 * 365 * 24 * time.Hour).Unix()
    var hits int
    var srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        hits++
        fmt.Fprintf(w, `{"values":[{"x":%d,"y":250.5},{"x":0,"y":0}]}`, old)
    }))
    defer srv.Close()
    var saved = historyURL
    defer func() { historyURL = saved }()
    historyURL = srv.URL
    backfill()
    if r, ok := At(time.Unix(old, 0)); !ok || r != 250.5 {
        t.Fatalf("expected backfilled rate, got %v %v", r, ok)
    }
    backfill()
    if hits != 1 {
        t.Fatalf("expected exactly 1 history fetch, got %d", hits)
    }
}

// Last returns the newest sample and At the nearest one within tolerance.
func TestRateStorage(t *testing.T) {
    openTestDB(t)
    var base = time.Now().Truncate(time.Second)
    store(rate{Time: base.Add(-10 * time.Minute), Cents: 10000})
    store(rate{Time: base.Add(-5 * time.Minute), Cents: 20000})
    store(rate{Time: base, Cents: 30000})
    if r, ok := Last(); !ok || r != 300 {
        t.Fatalf("Last = %v %v", r, ok)
    }
    if r, ok := At(base.Add(-5 * time.Minute)); !ok || r != 200 {
        t.Fatalf("At(-5m) = %v %v", r, ok)
    }
    if r, ok := At(base.Add(-6 * time.Minute)); !ok || r != 200 {
        t.Fatalf("At(-6m) = %v %v", r, ok)
    }
    if r, ok := At(base.Add(30 * time.Minute)); !ok || r != 300 {
        t.Fatalf("At(+30m) = %v %v", r, ok)
    }
    if _, ok := At(base.Add(-72 * time.Hour)); ok {
        t.Fatalf("expected no rate days before earliest sample")
    }
}

// The rate stored is the average of the sources that succeeded.
func TestUpdateRatesAverages(t *testing.T) {
    openTestDB(t)
    var body = func(s string) *httptest.Server {
        return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
            w.Write([]byte(s))
        }))
    }
    var s1 = body(`{"bitcoin":{"usd":60000}}`)
    var s2 = body(`{"data":{"amount":"62000.00"}}`)
    var s3 = body(`{"USD":{"last":58000}}`)
    var bad = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusInternalServerError)
    }))
    defer s1.Close()
    defer s2.Close()
    defer s3.Close()
    defer bad.Close()
    var saved = sources
    defer func() { sources = saved }()
    sources = []source{
        {"coingecko", s1.URL, parseCoinGecko},
        {"coinbase", s2.URL, parseCoinbase},
        {"blockchain.info", s3.URL, parseBlockchainInfo},
    }
    update()
    if r, ok := Last(); !ok || r != (60000.0+62000.0+58000.0)/3 {
        t.Fatalf("expected averaged rate, got %v %v", r, ok)
    }
    sources = []source{
        {"coingecko", s1.URL, parseCoinGecko},
        {"blockchain.info", bad.URL, parseBlockchainInfo},
    }
    update()
    if r, _ := Last(); r != 60000 {
        t.Fatalf("expected only coingecko averaged, got %v", r)
    }
}

// A CoinGecko response is parsed, and one without a price is refused.
func TestParseMarket(t *testing.T) {
    var body = []byte(`{"bitcoin":{"usd":66202,"usd_market_cap":1327983664334.4749,"usd_24h_vol":31914279096.507484}}`)
    var m, err = parseMarket(body)
    if err != nil {
        t.Fatalf("parseMarket: %v", err)
    }
    if m.Price != 66202 {
        t.Errorf("price = %v", m.Price)
    }
    if m.MarketCap != 1327983664334.4749 {
        t.Errorf("market cap = %v", m.MarketCap)
    }
    if m.Volume24h != 31914279096.507484 {
        t.Errorf("volume = %v", m.Volume24h)
    }
    if _, err := parseMarket([]byte(`{"bitcoin":{}}`)); err == nil {
        t.Error("expected an error for a response carrying no price")
    }
}

// A failed fetch reports no snapshot.
func TestSnapshotDegrades(t *testing.T) {
    var saved = marketURL
    t.Cleanup(func() { marketURL = saved })
    var srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        http.Error(w, "rate limited", http.StatusTooManyRequests)
    }))
    defer srv.Close()
    marketURL = srv.URL
    if _, ok := Snapshot(); ok {
        t.Fatal("expected not-ok when the market API refuses")
    }
    var good = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.Write([]byte(`{"bitcoin":{"usd":66202,"usd_market_cap":1.3e12,"usd_24h_vol":3.1e10}}`))
    }))
    defer good.Close()
    marketURL = good.URL
    var m, ok = Snapshot()
    if !ok || m.Price != 66202 {
        t.Fatalf("snapshot = %+v ok=%v", m, ok)
    }
}

// A stored snapshot is read back, and a later one supersedes it.
func TestMarketStorage(t *testing.T) {
    openTestDB(t)
    if _, ok := LastMarket(); ok {
        t.Fatal("expected no snapshot before one is stored")
    }
    if err := storeMarket(Market{Price: 66202, MarketCap: 1.3e12, Volume24h: 3.1e10}); err != nil {
        t.Fatalf("storeMarket: %v", err)
    }
    var m, ok = LastMarket()
    if !ok {
        t.Fatal("stored snapshot did not come back")
    }
    if m.Price != 66202 || m.MarketCap != 1.3e12 || m.Volume24h != 3.1e10 {
        t.Fatalf("round trip = %+v", m)
    }
    time.Sleep(1100 * time.Millisecond)
    if err := storeMarket(Market{Price: 70000, MarketCap: 1.4e12, Volume24h: 4e10}); err != nil {
        t.Fatalf("storeMarket: %v", err)
    }
    m, _ = LastMarket()
    if m.Price != 70000 {
        t.Fatalf("LastMarket returned %v, want the newest snapshot", m.Price)
    }
}
