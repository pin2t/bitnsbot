package main

import "context"
import "crypto/sha256"
import "encoding/binary"
import "encoding/hex"
import "fmt"
import "strings"
import "sync"
import "time"
import "github.com/go-zeromq/zmq4"
import "bitnsbot/blocks"
import "bitnsbot/addrindex"
import "bitnsbot/addrstat"
import "bitnsbot/core"
import "bitnsbot/logging"
import "bitnsbot/mp"
import "bitnsbot/signals"

// The ZMQ subscriber. Core publishes every mempool transaction, so each is
// parsed here and matched against the watched scripts and outpoints.

// outpoint identifies one spendable output.
type outpoint struct {
    txid string
    vout uint32
}

var watchedMu sync.Mutex
var watchedScripts = make(map[string]string)   // scriptPubKey hex → address
var watchedOutpoints = make(map[outpoint]string) // outpoint → the address that owns it

func watchScript(script, address string) {
    if script == "" { return }
    watchedMu.Lock()
    watchedScripts[script] = address
    watchedMu.Unlock()
}

func watchOutpoint(op outpoint, address string) {
    watchedMu.Lock()
    watchedOutpoints[op] = address
    watchedMu.Unlock()
}

func unwatchScripts(address string) {
    watchedMu.Lock()
    for script, addr := range watchedScripts {
        if addr == address { delete(watchedScripts, script) }
    }
    for op, addr := range watchedOutpoints {
        if addr == address { delete(watchedOutpoints, op) }
    }
    watchedMu.Unlock()
}

func resetWatched() {
    watchedMu.Lock()
    watchedScripts = make(map[string]string)
    watchedOutpoints = make(map[outpoint]string)
    watchedMu.Unlock()
}

func anyWatched() bool {
    watchedMu.Lock()
    defer watchedMu.Unlock()
    return len(watchedScripts) > 0 || len(watchedOutpoints) > 0
}

// matches reports whether a transaction pays to or spends from any watched
// address.
func matches(tx *parsedTx) bool {
    watchedMu.Lock()
    defer watchedMu.Unlock()
    for _, in := range tx.inputs {
        if _, ok := watchedOutpoints[in]; ok { return true }
    }
    for _, script := range tx.outputScripts {
        if _, ok := watchedScripts[script]; ok { return true }
    }
    return false
}

// recordOutpoints remembers the outputs of a transaction that pay a watched
// address, so spending them is recognised later.
func recordOutpoints(txid string, vouts []core.Vout) {
    watchedMu.Lock()
    defer watchedMu.Unlock()
    for _, v := range vouts {
        if addr, ok := watchedScripts[v.ScriptPubKey.Hex]; ok {
            watchedOutpoints[outpoint{txid, v.N}] = addr
        }
    }
}

// parsedTx is what is read of a serialized transaction: the outpoints it
// spends, the scripts it pays, its total output, whether it is a coinbase, and
// where its outputs end.
type parsedTx struct {
    inputs        []outpoint
    outputScripts []string
    amount        int64
    coinbase      bool
    segwit        bool
    outputsEnd    int
}

// parseTx reads a serialized transaction's inputs and outputs, skipping the
// witness and locktime. ok is false when it is malformed.
func parseTx(raw []byte) (*parsedTx, bool) {
    var r = &reader{buf: raw}
    r.skip(4)
    var count, ok = r.varInt()
    if !ok { return nil, false }
    var segwit = count == 0
    if segwit {
        r.skip(1)
        count, ok = r.varInt()
        if !ok { return nil, false }
    }
    var tx = &parsedTx{segwit: segwit}
    for i := uint64(0); i < count; i++ {
        var hash, hashOK = r.bytes(32)
        var index, indexOK = r.uint32()
        if !hashOK || !indexOK { return nil, false }
        var scriptLen, lenOK = r.varInt()
        if !lenOK { return nil, false }
        r.skip(int(scriptLen))
        r.skip(4)
        tx.inputs = append(tx.inputs, outpoint{reverseHex(hash), index})
    }
    tx.coinbase = len(tx.inputs) == 1 && tx.inputs[0].vout == 0xffffffff && strings.Trim(tx.inputs[0].txid, "0") == ""
    var outCount, outOK = r.varInt()
    if !outOK { return nil, false }
    for i := uint64(0); i < outCount; i++ {
        var value, valueOK = r.bytes(8)
        if !valueOK { return nil, false }
        tx.amount += int64(binary.LittleEndian.Uint64(value))
        var scriptLen, lenOK = r.varInt()
        if !lenOK { return nil, false }
        var script, scriptOK = r.bytes(int(scriptLen))
        if !scriptOK { return nil, false }
        tx.outputScripts = append(tx.outputScripts, hex.EncodeToString(script))
    }
    if r.bad { return nil, false }
    tx.outputsEnd = r.pos
    return tx, true
}

// vsize is a transaction's virtual size: its weight over four, rounded up.
func vsize(raw []byte, tx *parsedTx) int64 {
    var base = len(raw)
    if tx.segwit { base = tx.outputsEnd + 2 }
    return int64((base*3 + len(raw) + 3) / 4)
}

// txid is a transaction's id, or "" when raw stops before the locktime.
func txid(raw []byte, tx *parsedTx) string {
    if len(raw) < tx.outputsEnd+4 { return "" }
    var h = sha256.New()
    if tx.segwit {
        h.Write(raw[:4])
        h.Write(raw[6:tx.outputsEnd])
        h.Write(raw[len(raw)-4:])
    } else {
        h.Write(raw[:tx.outputsEnd+4])
    }
    var second = sha256.Sum256(h.Sum(nil))
    return reverseHex(second[:])
}

// reverseHex renders a hash in display order, the reverse of its wire order.
func reverseHex(b []byte) string {
    var flipped = make([]byte, len(b))
    for i := range b { flipped[i] = b[len(b)-1-i] }
    return hex.EncodeToString(flipped)
}

type reader struct {
    buf []byte
    pos int
    bad bool
}

func (r *reader) skip(n int) {
    if r.pos+n > len(r.buf) { r.bad = true; return }
    r.pos += n
}

func (r *reader) bytes(n int) ([]byte, bool) {
    if n < 0 || r.pos+n > len(r.buf) { r.bad = true; return nil, false }
    var out = r.buf[r.pos : r.pos+n]
    r.pos += n
    return out, true
}

func (r *reader) uint32() (uint32, bool) {
    var b, ok = r.bytes(4)
    if !ok { return 0, false }
    return binary.LittleEndian.Uint32(b), true
}

// varInt reads Bitcoin's variable-length integer.
func (r *reader) varInt() (uint64, bool) {
    var first, ok = r.bytes(1)
    if !ok { return 0, false }
    switch first[0] {
    case 0xfd:
        var b, ok = r.bytes(2)
        if !ok { return 0, false }
        return uint64(binary.LittleEndian.Uint16(b)), true
    case 0xfe:
        var b, ok = r.bytes(4)
        if !ok { return 0, false }
        return uint64(binary.LittleEndian.Uint32(b)), true
    case 0xff:
        var b, ok = r.bytes(8)
        if !ok { return 0, false }
        return binary.LittleEndian.Uint64(b), true
    default:
        return uint64(first[0]), true
    }
}

// startZMQ subscribes to Core's hashblock, rawtx and sequence topics on every
// endpoint and handles them in the background. A block signals the scans and
// sends confirmations, a transaction is recorded and matched, and a
// disconnected block is rolled back. After a failed read it reconnects every
// zmqRetry until ctx is cancelled.
func startZMQ(ctx context.Context, endpoints []string) error {
    if len(endpoints) == 0 { return fmt.Errorf("no ZMQ endpoints configured") }
    var subscribe = func() (zmq4.Socket, error) {
        var sub = zmq4.NewSub(ctx)
        for _, endpoint := range endpoints {
            if err := sub.Dial(endpoint); err != nil {
                sub.Close()
                return nil, fmt.Errorf("dial %s: %w", endpoint, err)
            }
        }
        for _, topic := range []string{"hashblock", "rawtx", "sequence"} {
            if err := sub.SetOption(zmq4.OptionSubscribe, topic); err != nil {
                sub.Close()
                return nil, err
            }
        }
        return sub, nil
    }
    var sub, err = subscribe()
    if err != nil { return err }
    var retry = zmqRetry
    go func() {
        for {
            for {
                var msg, recvErr = sub.Recv()
                if recvErr != nil {
                    err = recvErr
                    break
                }
                if len(msg.Frames) < 2 { continue }
                switch string(msg.Frames[0]) {
                case "hashblock":
                    var hash = hex.EncodeToString(msg.Frames[1])
                    logging.Info("zmq: new block hash %s", hash)
                    go processConfirms(hash)
                    signals.Send(signals.Block)
                case "sequence":
                    if len(msg.Frames[1]) < 33 || msg.Frames[1][32] != 'D' { continue }
                    var hash = hex.EncodeToString(msg.Frames[1][:32])
                    logging.Info("zmq: block %s disconnected", hash)
                    go func() {
						blocks.Rollback(hash)
						addrstat.Rollback(hash)
						addrindex.Rollback(hash)
					}()
                case "rawtx":
                    var tx, ok = parseTx(msg.Frames[1])
                    if !ok {
                        logging.Warn("zmq: could not parse a %d-byte transaction", len(msg.Frames[1]))
                        continue
                    }
                    mp.Record(txid(msg.Frames[1], tx), tx.amount, vsize(msg.Frames[1], tx), tx.coinbase)
                    if !anyWatched() || !matches(tx) { continue }
                    go broadcast(hex.EncodeToString(msg.Frames[1]))
                }
            }
            sub.Close()
            if ctx.Err() != nil { return }
            logging.Warn("zmq: %v; reconnecting", err)
            for {
                select {
                case <-ctx.Done():
                    return
                case <-time.After(retry):
                }
                sub, err = subscribe()
                if err == nil { break }
                logging.Warn("zmq: reconnect: %v", err)
            }
            logging.Status("zmq: reconnected to Bitcoin Core notifications at %s", strings.Join(endpoints, ", "))
        }
    }()
    logging.Status("zmq: subscribed to Bitcoin Core notifications at %s", strings.Join(endpoints, ", "))
    return nil
}

// zmqRetry is how long the read loop waits before reconnecting.
var zmqRetry = 5 * time.Second
