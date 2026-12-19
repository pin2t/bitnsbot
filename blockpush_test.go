package main

import "net/http"
import "net/http/httptest"
import "sync"
import "testing"
import "bitnsbot/app"
import "bitnsbot/btcnodes"
import "bitnsbot/core/coretest"

// fakeChain points core at a node answering the Blockchain card's calls, and
// counts each.
func fakeChain(t *testing.T, height int64) func(string) int {
    var mu sync.Mutex
    var calls = map[string]int{}
    coretest.Start(t, func(method string, params []any) (any, error) {
        mu.Lock()
        calls[method]++
        mu.Unlock()
        switch method {
        case "getblockchaininfo":
            return map[string]any{"blocks": height, "size_on_disk": 869000000000}, nil
        case "getchaintxstats":
            return map[string]any{"txcount": 1421109968}, nil
        case "getnodeaddresses":
            return []any{
                map[string]any{"time": 1e12, "network": "ipv4"},
                map[string]any{"time": 1e12, "network": "ipv4"},
            }, nil
        }
        return nil, nil
    })
    return func(m string) int { mu.Lock(); defer mu.Unlock(); return calls[m] }
}

// fakeBtcnodes points the refresh at a local server giving one answer, and
// returns a hit counter.
func fakeBtcnodes(t *testing.T, status int, body string) func() int {
    var mu sync.Mutex
    var hits int
    var srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        mu.Lock()
        hits++
        mu.Unlock()
        w.WriteHeader(status)
        w.Write([]byte(body))
    }))
    t.Cleanup(srv.Close)
    var saved = btcnodes.URL
    t.Cleanup(func() { btcnodes.URL = saved })
    btcnodes.URL = srv.URL
    return func() int { mu.Lock(); defer mu.Unlock(); return hits }
}

// A refresh for a new block does not call getnodeaddresses.
func TestBlockRefreshSkipsNodeScan(t *testing.T) {
    var count = fakeChain(t, 963400)
    networkMu.Lock()
    cachedNetwork = app.Network{OK: true, Nodes: "31 751"}
    networkMu.Unlock()
    refreshNetwork(false)
    if n := count("getnodeaddresses"); n != 0 {
        t.Errorf("a block refresh called getnodeaddresses %d times; it is the expensive one", n)
    }
    for _, m := range []string{"getblockchaininfo", "getchaintxstats"} {
        if count(m) != 1 {
            t.Errorf("%s called %d times, want 1", m, count(m))
        }
    }
    networkMu.Lock()
    var got = cachedNetwork
    networkMu.Unlock()
    if got.Nodes != "31 751" {
        t.Errorf("peer count = %q, want the previous 31 751 carried forward", got.Nodes)
    }
    if got.Blocks != "963 400" {
        t.Errorf("height = %q, want 963 400 — the block should have moved it", got.Blocks)
    }
}

// The ticker's refresh takes the node count from btcnodes.io and skips
// getnodeaddresses.
func TestTickerRefreshUsesBtcnodes(t *testing.T) {
    btcnodes.Reset()
    var count = fakeChain(t, 963400)
    fakeBtcnodes(t, http.StatusOK, `{"count":26105,"results":[]}`)
    networkMu.Lock()
    cachedNetwork = app.Network{OK: true, Nodes: ""}
    networkMu.Unlock()
    refreshNetwork(true)
    if n := count("getnodeaddresses"); n != 0 {
        t.Fatalf("btcnodes answered, yet getnodeaddresses was still called %d times", n)
    }
    networkMu.Lock()
    var got = cachedNetwork
    networkMu.Unlock()
    if got.Nodes != "26 105" {
        t.Errorf("peer count = %q, want 26 105 from btcnodes.io", got.Nodes)
    }
}

// Without a count from btcnodes.io the ticker's refresh falls back to
// getnodeaddresses.
func TestTickerRefreshFallsBackToNodeScan(t *testing.T) {
    btcnodes.Reset()
    var count = fakeChain(t, 963400)
    fakeBtcnodes(t, http.StatusTooManyRequests, `rate limited`)
    networkMu.Lock()
    cachedNetwork = app.Network{OK: true, Nodes: ""}
    networkMu.Unlock()
    refreshNetwork(true)
    if count("getnodeaddresses") != 1 {
        t.Fatalf("the ticker refresh must scan peers after btcnodes failed; called %d times", count("getnodeaddresses"))
    }
    networkMu.Lock()
    var got = cachedNetwork
    networkMu.Unlock()
    if got.Nodes != "2" {
        t.Errorf("peer count = %q, want 2 from the scan", got.Nodes)
    }
}

// With no node count known the field does not read "0".
func TestBlockRefreshNeverReportsZeroNodes(t *testing.T) {
    fakeChain(t, 963400)
    networkMu.Lock()
    cachedNetwork = app.Network{OK: true, Nodes: ""}
    networkMu.Unlock()
    refreshNetwork(false)
    networkMu.Lock()
    var got = cachedNetwork
    networkMu.Unlock()
    if got.Nodes == "0" {
        t.Fatal(`peer count rendered "0", which claims the network has no peers`)
    }
    if got.Nodes != "—" {
        t.Errorf("peer count = %q, want the em dash placeholder", got.Nodes)
    }
}
