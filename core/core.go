// Package core talks to Bitcoin Core over HTTP JSON-RPC. It holds the
// process's one connection: Init points it at the node and every function
// calls through it. A watchdog pings the node and reconnects when it stops
// answering.
package core

import "bytes"
import "context"
import "errors"
import "encoding/json"
import "fmt"
import "net/http"
import "os"
import "strings"
import "sync"
import "sync/atomic"
import "time"
import "bitnsbot/logging"
import "bitnsbot/lru"

// conn is the node the package talks to. It is replaced as a whole on a
// reconnect.
type conn struct {
    url, user, pass, cookie string
    client *http.Client
    mu     sync.Mutex
    auth   string

    blockTxidsCache   *lru.Cache[string, *BlockTxids]
    blockVerboseCache *lru.Cache[string, *VerboseBlock]
}

var current atomic.Pointer[conn]

// pingInterval is how often the watchdog pings the node, and failedPings how
// many failures in a row make it reconnect.
var pingInterval = 5 * time.Second

var failedPings = 2

// stopWatchdog stops the running watchdog.
var stopWatchdog chan struct{}

var watchdogMu sync.Mutex

var errUnconfigured = errors.New("bitcoin core is not configured")

// Init points the package at a node, reading the cookie file if one is given,
// and starts the watchdog.
func Init(url, user, pass, cookie string) error {
    var c = dial(url, user, pass, cookie, lru.New[string, *BlockTxids](100), lru.New[string, *VerboseBlock](20))
    if err := c.refreshAuth(); err != nil { return err }
    current.Store(c)
    watchdogMu.Lock()
    if stopWatchdog != nil { close(stopWatchdog) }
    stopWatchdog = make(chan struct{})
    go watchdog(c, stopWatchdog, pingInterval)
    watchdogMu.Unlock()
    return nil
}

// dial builds a connection with a transport of its own over the given block
// caches.
func dial(url, user, pass, cookie string, txids *lru.Cache[string, *BlockTxids], verbose *lru.Cache[string, *VerboseBlock]) *conn {
    return &conn{
        url: url, user: user, pass: pass, cookie: cookie,
        client: &http.Client{
            Transport: &http.Transport{
                MaxIdleConns:        20,
                MaxIdleConnsPerHost: 10,
                MaxConnsPerHost:     10,
                IdleConnTimeout:     60 * time.Second,
                DisableKeepAlives:   false,
            },
        },
        blockTxidsCache:   txids,
        blockVerboseCache: verbose,
    }
}

// watchdog pings the node every interval. After failedPings failures in a row
// it dials the node again and swaps the new connection in once it answers a
// ping.
func watchdog(c *conn, stop chan struct{}, interval time.Duration) {
    var ticker = time.NewTicker(interval)
    defer ticker.Stop()
    var failures int
    for {
        select {
        case <-stop:
            return
        case <-ticker.C:
        }
        var err = c.ping(interval)
        if err == nil {
            failures = 0
            continue
        }
        failures++
        logging.Warn("bitcoin core ping failed (%d in a row): %v", failures, err)
        if failures < failedPings { continue }
        var fresh = dial(c.url, c.user, c.pass, c.cookie, c.blockTxidsCache, c.blockVerboseCache)
        if authErr := fresh.refreshAuth(); authErr != nil {
            logging.Warn("bitcoin core reconnect: %v", authErr)
            continue
        }
        if pingErr := fresh.ping(interval); pingErr != nil {
            logging.Warn("bitcoin core reconnect: %v", pingErr)
            continue
        }
        if !current.CompareAndSwap(c, fresh) { return }
        c.client.CloseIdleConnections()
        logging.Status("reconnected to bitcoin core at %s", c.url)
        c, failures = fresh, 0
    }
}

// ping checks that the node answers within timeout.
func (c *conn) ping(timeout time.Duration) error {
    var ctx, cancel = context.WithTimeout(context.Background(), timeout)
    defer cancel()
    return c.call(ctx, "ping", nil, nil)
}

// Enabled reports whether a node is configured.
func Enabled() bool { return current.Load() != nil }

// Reset forgets the node and stops its watchdog, for tests.
func Reset() {
    watchdogMu.Lock()
    if stopWatchdog != nil { close(stopWatchdog) }
    stopWatchdog = nil
    current.Store(nil)
    watchdogMu.Unlock()
}

// refreshAuth rebuilds the basic-auth credentials, reading the cookie file
// again.
func (c *conn) refreshAuth() error {
    var user, pass = c.user, c.pass
    if c.cookie != "" {
        var data, err = os.ReadFile(c.cookie)
        if err != nil { return fmt.Errorf("read cookie %s: %w", c.cookie, err) }
        var parts = strings.SplitN(strings.TrimSpace(string(data)), ":", 2)
        if len(parts) != 2 { return fmt.Errorf("malformed cookie file %s", c.cookie) }
        user, pass = parts[0], parts[1]
    }
    c.mu.Lock()
    c.auth = basicAuth(user, pass)
    c.mu.Unlock()
    return nil
}

func basicAuth(user, pass string) string {
    var req = &http.Request{Header: http.Header{}}
    req.SetBasicAuth(user, pass)
    return req.Header.Get("Authorization")
}

type Error struct {
    Code    int    `json:"code"`
    Message string `json:"message"`
}

func (e *Error) Error() string { return fmt.Sprintf("%s (code %d)", e.Message, e.Code) }

// Call performs one JSON-RPC request against the node and decodes its result.
// Core reports method errors in the body with HTTP 500, so the body is decoded
// whatever the status.
func Call(ctx context.Context, method string, params []any, result any) error {
    var c = current.Load()
    if c == nil { return errUnconfigured }
    return c.call(ctx, method, params, result)
}

// call is Call against one connection. A 401 makes it read the cookie again
// for the next call.
func (c *conn) call(ctx context.Context, method string, params []any, result any) error {
    if params == nil { params = []any{} }
    var body, err = json.Marshal(map[string]any{
        "jsonrpc": "1.0", "id": "bitnsbot", "method": method, "params": params,
    })
    if err != nil { return err }
    logging.Net("core → %s", body)
    var req, reqErr = http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
    if reqErr != nil { return reqErr }
    req.Header.Set("Content-Type", "application/json")
    c.mu.Lock()
    req.Header.Set("Authorization", c.auth)
    c.mu.Unlock()
    var resp, doErr = c.client.Do(req)
    if doErr != nil { return doErr }
    defer resp.Body.Close()
    if resp.StatusCode == http.StatusUnauthorized {
        if err := c.refreshAuth(); err != nil { return err }
        return fmt.Errorf("unauthorized (credentials reloaded, retry)")
    }
    var decoded struct {
        Result json.RawMessage `json:"result"`
        Error  *Error          `json:"error"`
    }
    if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
        return fmt.Errorf("%s: %s: %w", method, resp.Status, err)
    }
    logging.Net("core ← %s %s", method, decoded.Result)
    if decoded.Error != nil { return decoded.Error }
    if result == nil { return nil }
    return json.Unmarshal(decoded.Result, result)
}

func GetBlockCount(ctx context.Context) (int64, error) {
    var count int64
    var err = Call(ctx, "getblockcount", nil, &count)
    return count, err
}

func GetBlockHash(ctx context.Context, height int64) (string, error) {
    var hash string
    var err = Call(ctx, "getblockhash", []any{height}, &hash)
    return hash, err
}

type BlockHeader struct {
    Hash   string `json:"hash"`
    Height int64  `json:"height"`
}

// GetBlockHeader returns the header of the block with a hash, or an error when
// the node has no such block.
func GetBlockHeader(ctx context.Context, hash string) (*BlockHeader, error) {
    var header BlockHeader
    var err = Call(ctx, "getblockheader", []any{hash, true}, &header)
    if err != nil { return nil, err }
    return &header, nil
}

type ScriptPubKey struct {
    Address string `json:"address"`
    Hex     string `json:"hex"`
    Type    string `json:"type"`
}

type Vout struct {
    Value        float64          `json:"value"`
    N            uint32           `json:"n"`
    ScriptPubKey ScriptPubKey `json:"scriptPubKey"`
}

// PrevOut is the output an input spends, present only for confirmed
// transactions.
type PrevOut struct {
    Generated    bool             `json:"generated"`
    Height       int64            `json:"height"`
    Value        float64          `json:"value"`
    ScriptPubKey ScriptPubKey `json:"scriptPubKey"`
}

type Vin struct {
    Txid     string       `json:"txid"`
    Vout     uint32       `json:"vout"`
    Coinbase string       `json:"coinbase"`
    PrevOut  *PrevOut `json:"prevout"`
}

type Transaction struct {
    Txid          string     `json:"txid"`
    Hash          string     `json:"hash"`
    Size          int32      `json:"size"`
    Vsize         int32      `json:"vsize"`
    Confirmations uint64     `json:"confirmations"`
    BlockHash     string     `json:"blockhash"`
    Time          int64      `json:"time"`
    Fee           float64    `json:"fee"`
    Vin           []Vin  `json:"vin"`
    Vout          []Vout `json:"vout"`
}

// GetRawTransaction fetches a transaction at verbosity 2. The fee and prevouts
// are present only for confirmed ones, and those need -txindex.
func GetRawTransaction(ctx context.Context, txid string) (*Transaction, error) {
    var tx Transaction
    var err = Call(ctx, "getrawtransaction", []any{txid, 2}, &tx)
    if err != nil { return nil, err }
    return &tx, nil
}

func DecodeRawTransaction(ctx context.Context, txHex string) (*Transaction, error) {
    var tx Transaction
    var err = Call(ctx, "decoderawtransaction", []any{txHex}, &tx)
    if err != nil { return nil, err }
    return &tx, nil
}

type BlockTxids struct {
    Height     int64    `json:"height"`
    Difficulty float64  `json:"difficulty"`
    Tx         []string `json:"tx"`
}

// GetBlockTxids is getblock at verbosity 1: the header fields and the txids.
func GetBlockTxids(ctx context.Context, hash string) (*BlockTxids, error) {
    var c = current.Load()
    if c == nil { return nil, errUnconfigured }
    c.mu.Lock()
    if cached, ok := c.blockTxidsCache.Get(hash); ok {
        c.mu.Unlock()
        return cached, nil
    }
    c.mu.Unlock()
    var blk BlockTxids
    var err = c.call(ctx, "getblock", []any{hash, 1}, &blk)
    if err != nil { return nil, err }
    c.mu.Lock()
    c.blockTxidsCache.Put(hash, &blk)
    c.mu.Unlock()
    return &blk, nil
}

type VerboseBlock struct {
    Hash       string            `json:"hash"`
    Height     int64             `json:"height"`
    Time       int64             `json:"time"`
    Size       int32             `json:"size"`
    Difficulty float64           `json:"difficulty"`
    Tx         []Transaction     `json:"tx"`
}

// GetBlockVerbose is getblock at verbosity 2: the full transactions with their
// fees.
func GetBlockVerbose(ctx context.Context, hash string) (*VerboseBlock, error) {
    var c = current.Load()
    if c == nil { return nil, errUnconfigured }
    c.mu.Lock()
    if cached, ok := c.blockVerboseCache.Get(hash); ok {
        c.mu.Unlock()
        return cached, nil
    }
    c.mu.Unlock()
    var blk VerboseBlock
    var err = c.call(ctx, "getblock", []any{hash, 2}, &blk)
    if err != nil { return nil, err }
    c.mu.Lock()
    c.blockVerboseCache.Put(hash, &blk)
    c.mu.Unlock()
    return &blk, nil
}

type AddressInfo struct {
    IsValid      bool   `json:"isvalid"`
    Address      string `json:"address"`
    ScriptPubKey string `json:"scriptPubKey"`
    IsScript     bool   `json:"isscript"`
    IsWitness    bool   `json:"iswitness"`
}

// ValidateAddress checks an address and returns its scriptPubKey.
func ValidateAddress(ctx context.Context, address string) (*AddressInfo, error) {
    var info AddressInfo
    var err = Call(ctx, "validateaddress", []any{address}, &info)
    if err != nil { return nil, err }
    return &info, nil
}

type MempoolInfo struct {
    Size  int64 `json:"size"`
    Bytes int64 `json:"bytes"`
    // MempoolMinFee is the node's purge threshold in BTC/kvB.
    MempoolMinFee float64 `json:"mempoolminfee"`
}

type ChainInfo struct {
    Blocks     int64 `json:"blocks"`
    SizeOnDisk int64 `json:"size_on_disk"`
}

type ChainTxStats struct {
    TxCount int64 `json:"txcount"`
}

func GetChainTxStats(ctx context.Context) (*ChainTxStats, error) {
    var stats ChainTxStats
    var err = Call(ctx, "getchaintxstats", nil, &stats)
    if err != nil { return nil, err }
    return &stats, nil
}

func GetBlockchainInfo(ctx context.Context) (*ChainInfo, error) {
    var info ChainInfo
    var err = Call(ctx, "getblockchaininfo", nil, &info)
    if err != nil { return nil, err }
    return &info, nil
}

// NodeAddress is one entry of the node's address manager. Time is when the
// node was last seen.
type NodeAddress struct {
    Time    int64  `json:"time"`
    Network string `json:"network"`
}

// GetNodeAddresses returns every address the node knows. The reply is
// megabytes, so it belongs in the background.
func GetNodeAddresses(ctx context.Context) ([]NodeAddress, error) {
    var addrs []NodeAddress
    var err = Call(ctx, "getnodeaddresses", []any{0}, &addrs)
    if err != nil { return nil, err }
    return addrs, nil
}

func GetMempoolInfo(ctx context.Context) (*MempoolInfo, error) {
    var info MempoolInfo
    var err = Call(ctx, "getmempoolinfo", nil, &info)
    if err != nil { return nil, err }
    return &info, nil
}

type MempoolEntry struct {
    Vsize int32 `json:"vsize"`
    // Weight is the transaction's weight, what projected blocks are packed by.
    Weight int64 `json:"weight"`
    // AncestorSize and Fees.Ancestor cover the transaction with all its
    // unconfirmed ancestors.
    AncestorSize int64 `json:"ancestorsize"`
    Fees         struct {
        Base     float64 `json:"base"`
        Ancestor float64 `json:"ancestor"`
    } `json:"fees"`
}

// GetMempoolEntry returns an unconfirmed transaction's mempool entry, its fee
// included.
func GetMempoolEntry(ctx context.Context, txid string) (*MempoolEntry, error) {
    var entry MempoolEntry
    var err = Call(ctx, "getmempoolentry", []any{txid}, &entry)
    if err != nil { return nil, err }
    return &entry, nil
}

func RawMempoolVerbose(ctx context.Context) (map[string]MempoolEntry, error) {
    var mp map[string]MempoolEntry
    var err = Call(ctx, "getrawmempool", []any{true}, &mp)
    if err != nil { return nil, err }
    return mp, nil
}

type ScanResult struct {
    Success  bool `json:"success"`
    Unspents []struct {
        Txid         string  `json:"txid"`
        Vout         uint32  `json:"vout"`
        ScriptPubKey string  `json:"scriptPubKey"`
        Amount       float64 `json:"amount"`
        Height       int64   `json:"height"`
    } `json:"unspents"`
}

// ScanTxOutSet finds the current unspent outputs of the given addresses in one
// scan of the UTXO set, which takes minutes on mainnet.
func ScanTxOutSet(ctx context.Context, addresses []string) (*ScanResult, error) {
    var descriptors = make([]string, 0, len(addresses))
    for _, a := range addresses {
        descriptors = append(descriptors, "addr("+a+")")
    }
    var result ScanResult
    var err = Call(ctx, "scantxoutset", []any{"start", descriptors}, &result)
    if err != nil { return nil, err }
    return &result, nil
}

// WaitForBlock waits until the node has a new tip or timeout passes.
func WaitForBlock(ctx context.Context, timeout time.Duration) (*BlockHeader, error) {
    var header BlockHeader
    var err = Call(ctx, "waitfornewblock", []any{timeout.Milliseconds()}, &header)
    if err != nil { return nil, err }
    return &header, nil
}
