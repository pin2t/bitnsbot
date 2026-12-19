// Package btcnodes counts the reachable Bitcoin nodes, from btcnodes.io's
// crawl. The count is cached: the API is asked at most once every ttl, and a
// count is served for up to maxAge when a fetch fails.
package btcnodes

import "context"
import "encoding/json"
import "fmt"
import "net/http"
import "time"
import "bitnsbot/logging"

// URL is the btcnodes.io endpoint whose response carries the total count.
var URL = "https://btcnodes.io/api/v1/nodes/?limit=1"

// client fetches the count with its own timeout.
var client = &http.Client{Timeout: 10 * time.Second}

// ttl is the least time between two requests to the API.
var ttl = 6 * time.Hour

// maxAge is how old the cached count may get before Count stops trusting it.
var maxAge = 48 * time.Hour

// The cached crawl: the last count (0 for none), when it was fetched, and when
// the API may be asked again. Only the network-stats goroutine touches them.
var count int64
var seen time.Time
var next time.Time

// Reset forgets the cached count, for tests.
func Reset() {
    count = 0
    seen = time.Time{}
    next = time.Time{}
}

// Count returns the number of reachable nodes, from the API or the cache, and
// whether there is one to trust.
func Count(ctx context.Context) (int64, bool) {
    if !time.Now().Before(next) {
        next = time.Now().Add(ttl)
        var n, err = active(ctx)
        if err == nil {
            count, seen = n, time.Now()
            return n, true
        }
        logging.Warn("network stats: btcnodes.io: %v", err)
    }
    if count > 0 && time.Since(seen) <= maxAge { return count, true }
    return 0, false
}

// active fetches the count from btcnodes.io.
func active(ctx context.Context) (int64, error) {
    logging.Net("network: GET %s", URL)
    var req, err = http.NewRequestWithContext(ctx, http.MethodGet, URL, nil)
    if err != nil { return 0, err }
    var resp, derr = client.Do(req)
    if derr != nil { return 0, derr }
    defer resp.Body.Close()
    if resp.StatusCode != http.StatusOK {
        return 0, fmt.Errorf("status %d", resp.StatusCode)
    }
    var v struct {
        Count int64 `json:"count"`
    }
    if err := json.NewDecoder(resp.Body).Decode(&v); err != nil { return 0, err }
    if v.Count <= 0 { return 0, fmt.Errorf("non-positive count %d", v.Count) }
    return v.Count, nil
}
