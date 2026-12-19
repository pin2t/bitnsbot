package core

import "context"
import "encoding/hex"
import "fmt"
import "math"
import "time"

// Block is one block as a chain scan needs it: its height's time and its
// transactions in block order.
type Block struct {
    Hash string
    Time int64
    Txs  []Tx
}

// Tx is one transaction's outputs and the prevouts its inputs spend. A
// coinbase spends nothing.
type Tx struct {
    Outputs []Payment
    Spent   []Payment
}

// Payment is a scriptPubKey and the satoshi paid to it: an output, or a
// prevout an input spends.
type Payment struct {
    Script []byte
    Sat    int64
}

// blockTimeout bounds the calls that read one block.
var blockTimeout = time.Minute

// output is an amount and a script the way getblock reports them.
type output struct {
    Value        float64 `json:"value"`
    ScriptPubKey struct {
        Hex string `json:"hex"`
    } `json:"scriptPubKey"`
}

// BlockAt reads the block at a height with one getblock at verbosity 3, which
// carries every output and every input's prevout. Amounts are rounded to whole
// satoshi.
func BlockAt(ctx context.Context, height int) (Block, error) {
    var bctx, cancel = context.WithTimeout(ctx, blockTimeout)
    defer cancel()
    var hash, err = GetBlockHash(bctx, int64(height))
    if err != nil { return Block{}, err }
    var reply struct {
        Time int64 `json:"time"`
        Tx   []struct {
            Vin []struct {
                PrevOut *output `json:"prevout"`
            } `json:"vin"`
            Vout []output `json:"vout"`
        } `json:"tx"`
    }
    if err := Call(bctx, "getblock", []any{hash, 3}, &reply); err != nil { return Block{}, err }
    var payment = func(o output) (Payment, error) {
        var script, err = hex.DecodeString(o.ScriptPubKey.Hex)
        if err != nil { return Payment{}, fmt.Errorf("block %s: malformed script %q", hash, o.ScriptPubKey.Hex) }
        return Payment{Script: script, Sat: int64(math.Round(o.Value * 1e8))}, nil
    }
    var blk = Block{Hash: hash, Time: reply.Time, Txs: make([]Tx, len(reply.Tx))}
    for i, t := range reply.Tx {
        var tx = &blk.Txs[i]
        tx.Outputs = make([]Payment, 0, len(t.Vout))
        for _, o := range t.Vout {
            var p, err = payment(o)
            if err != nil { return Block{}, err }
            tx.Outputs = append(tx.Outputs, p)
        }
        for _, in := range t.Vin {
            if in.PrevOut == nil { continue }
            var p, err = payment(*in.PrevOut)
            if err != nil { return Block{}, err }
            tx.Spent = append(tx.Spent, p)
        }
    }
    return blk, nil
}
