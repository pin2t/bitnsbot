// Package blocks is the block info cache: one record per height in the blocks
// table, filled from Core in the background by Update. Load and Scan read
// records back, and Compute builds one for a block not cached yet.
package blocks

import "context"
import "fmt"
import "math"
import "time"
import "database/sql"
import "bitnsbot/app"
import "bitnsbot/core"
import "bitnsbot/logging"
import "bitnsbot/progress"
import "bitnsbot/miners"

var db *sql.DB

// chunkSize is how many blocks are collected in memory before a single
// database flush.
var chunkSize int64 = 1000

// chunkPause is how long the collector waits between chunks of a long
// catch-up.
var chunkPause = 1 * time.Minute

// Info is one cached block. Total is the whole coinbase output, reward plus
// fees.
type Info struct {
    Height     int64    `json:"height"`
    Hash       string   `json:"hash"`
    Time       int64    `json:"timestamp"`
    Size       int32    `json:"size"`
    NumTx      int      `json:"txCount"`
    Miner      string   `json:"miner"`
    FeesOK     bool     `json:"feesOk"`
    FeeMin     int64    `json:"minFee"`
    FeeAvg     int64    `json:"avgFee"`
    FeeMax     int64    `json:"maxFee"`
    TxSizeMin  int32    `json:"txSizeMin"`
    TxSizeAvg  int32    `json:"txSizeAvg"`
    TxSizeMax  int32    `json:"txSizeMax"`
    Reward     int64    `json:"reward"`
    Total      int64    `json:"total"`
    Difficulty float64  `json:"difficulty"`
}

// Init stores the handle and creates the blocks table and its indexes when
// they are missing. It also empties miners stored as "Unknown".
func Init(handle *sql.DB) error {
    db = handle
    if db == nil { return nil }
    for _, s := range []string{
        `create table if not exists blocks (height INTEGER PRIMARY KEY, hash TEXT NOT NULL, ts INTEGER NOT NULL,
            size INTEGER NOT NULL, txs INTEGER NOT NULL, miner TEXT NOT NULL, feesOK INTEGER NOT NULL,
            minFee INTEGER NOT NULL, avgFee INTEGER NOT NULL, maxFee INTEGER NOT NULL,
            txSizeMin INTEGER NOT NULL, txSizeAvg INTEGER NOT NULL, txSizeMax INTEGER NOT NULL,
            reward INTEGER NOT NULL, fees INTEGER NOT NULL, difficulty REAL NOT NULL)`,
        `create index if not exists blocks_ts on blocks (ts)`,
        `create index if not exists blocks_hash on blocks (hash)`,
    } {
        if _, err := db.Exec(s); err != nil { return err }
    }
    db.Exec("update blocks set miner = '' where miner = 'Unknown'")
    return nil
}

// insert writes one record. The fees column is the block's total less its
// reward.
const insert = `insert into blocks (height, hash, ts, size, txs, miner, feesOK, minFee, avgFee,
    maxFee, txSizeMin, txSizeAvg, txSizeMax, reward, fees, difficulty)
    values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
    on conflict(height) do update set hash = excluded.hash, ts = excluded.ts, size = excluded.size,
    txs = excluded.txs, miner = excluded.miner, feesOK = excluded.feesOK, minFee = excluded.minFee,
    avgFee = excluded.avgFee, maxFee = excluded.maxFee, txSizeMin = excluded.txSizeMin,
    txSizeAvg = excluded.txSizeAvg, txSizeMax = excluded.txSizeMax, reward = excluded.reward,
    fees = excluded.fees, difficulty = excluded.difficulty`

func args(bi *Info) []any {
    return []any{bi.Height, bi.Hash, bi.Time, bi.Size, bi.NumTx, bi.Miner, bi.FeesOK, bi.FeeMin,
        bi.FeeAvg, bi.FeeMax, bi.TxSizeMin, bi.TxSizeAvg, bi.TxSizeMax, bi.Reward, bi.Total - bi.Reward,
        bi.Difficulty}
}

// Columns is the columns Scan reads, in order.
const Columns = `height, hash, ts, size, txs, miner, feesOK, minFee, avgFee, maxFee,
    txSizeMin, txSizeAvg, txSizeMax, reward, fees, difficulty`

// Scan reads one row selected by Columns into a record.
func Scan(row interface{ Scan(...any) error }) (*Info, bool) {
    var bi Info
    var fees int64
    if row.Scan(&bi.Height, &bi.Hash, &bi.Time, &bi.Size, &bi.NumTx, &bi.Miner, &bi.FeesOK,
        &bi.FeeMin, &bi.FeeAvg, &bi.FeeMax, &bi.TxSizeMin, &bi.TxSizeAvg, &bi.TxSizeMax,
        &bi.Reward, &fees, &bi.Difficulty) != nil {
        return nil, false
    }
    bi.Total = bi.Reward + fees
    return &bi, true
}

// Load reads the cached record at a height.
func Load(height int64) (*Info, bool) {
    if db == nil { return nil, false }
    logging.Db("blocks: load %d", height)
    return Scan(db.QueryRow("select "+Columns+" from blocks where height = ?", height))
}

// ByTime is the highest block whose timestamp is at or before t.
func ByTime(t int64) (int64, bool) {
    if db == nil { return 0, false }
    var h int64
    var err = db.QueryRow("select height from blocks where ts <= ? order by height desc limit 1", t).Scan(&h)
    if err != nil { return 0, false }
    return h, true
}

// CirculatingSupply is the total mined up to a height, in satoshi, by the
// issuance schedule. Burned and lost coins are counted.
func CirculatingSupply(height int64) int64 {
    var total int64
    for epoch := int64(0); epoch < 64; epoch++ {
        var start = epoch * 210000
        if start > height { break }
        var end = start + 210000 - 1
        if end > height { end = height }
        total += (end - start + 1) * Subsidy(start)
    }
    return total
}

// Subsidy is the block reward at a height, in satoshi.
func Subsidy(height int64) int64 {
    var halvings = height / 210000
    if halvings >= 64 { return 0 }
    return int64(5000000000) >> uint(halvings)
}

// toSat converts Core's BTC to whole satoshi.
func toSat(btc float64) int64 { return int64(math.Round(btc * 1e8)) }

// feeStats summarises the fees of a block's transactions, the coinbase left
// out.
func feeStats(txs []core.Transaction) (low, avg, high int64, count int) {
    var total int64
    for i, t := range txs {
        if i == 0 { continue }
        var fee = toSat(t.Fee)
        if count == 0 || fee < low { low = fee }
        if fee > high { high = fee }
        total += fee
        count++
    }
    if count == 0 { return 0, 0, 0, 0 }
    return low, (total + int64(count)/2) / int64(count), high, count
}

// Compute builds the record of the block with a hash from Core: its fees,
// transaction sizes, reward and miner.
func Compute(ctx context.Context, hash string) (*Info, error) {
    var blk, err = core.GetBlockVerbose(ctx, hash)
    if err != nil { return nil, err }
    if len(blk.Tx) == 0 { return nil, fmt.Errorf("block %s has no transactions", hash) }
    var szMin, szMax = blk.Tx[0].Size, blk.Tx[0].Size
    var szSum int64
    for _, t := range blk.Tx {
        if t.Size < szMin { szMin = t.Size }
        if t.Size > szMax { szMax = t.Size }
        szSum += int64(t.Size)
    }
    var low, avg, high, _ = feeStats(blk.Tx)
    var coinbase = blk.Tx[0]
    var coinbaseOut int64
    var addrs []string
    for _, v := range coinbase.Vout {
        coinbaseOut += toSat(v.Value)
        if v.ScriptPubKey.Address != "" { addrs = append(addrs, v.ScriptPubKey.Address) }
    }
    var script string
    if len(coinbase.Vin) > 0 { script = coinbase.Vin[0].Coinbase }
    var miner = miners.Attribute(addrs, script)
    return &Info{
        Height: blk.Height, Hash: blk.Hash, Time: blk.Time, Size: blk.Size,
        NumTx: len(blk.Tx), Miner: miner,
        FeesOK: true, FeeMin: low, FeeAvg: avg, FeeMax: high,
        TxSizeMin: szMin, TxSizeAvg: int32(szSum / int64(len(blk.Tx))), TxSizeMax: szMax,
        Reward: Subsidy(blk.Height), Total: coinbaseOut, Difficulty: blk.Difficulty,
    }, nil
}

// Rollback removes the block with a hash and every block above it, after a
// reorg. Update then caches the replacement chain.
func Rollback(hash string) {
    if db == nil { return }
    var res, err = db.Exec("delete from blocks where height >= (select height from blocks where hash = ?)", hash)
    if err != nil {
        logging.Err("blocks: roll back block %s: %v", hash, err)
        return
    }
    if n, _ := res.RowsAffected(); n > 0 {
        logging.Status("blocks: block %s disconnected, %d cached blocks removed", hash, n)
        app.Notify("blocks")
    }
}

// Update caches every block from the one after the highest stored up to tip,
// in chunks, and announces them to the Mini Apps.
func Update(tip int64) {
    if db == nil { return }
    var last sql.NullInt64
    if err := db.QueryRow("select max(height) from blocks").Scan(&last); err != nil {
        logging.Err("blocks: last height: %v", err)
        return
    }
    var from int64
    if last.Valid { from = last.Int64 + 1 }
    var first = from
    var prog = progress.New("blocks", from, tip)
    for from <= tip {
        var to = from + chunkSize - 1
        if to > tip { to = tip }
        var infos []*Info
        for h := from; h <= to; h++ {
            var bctx, bcancel = context.WithTimeout(context.Background(), 60*time.Second)
            var hash, herr = core.GetBlockHash(bctx, h)
            bcancel()
            if herr != nil {
                logging.Warn("blocks: block %d hash: %v — retrying next run", h, herr)
                return
            }
            bctx, bcancel = context.WithTimeout(context.Background(), 60*time.Second)
            var bi, cerr = Compute(bctx, hash)
            bcancel()
            if cerr != nil {
                logging.Warn("blocks: block %d: %v — retrying next run", h, cerr)
                return
            }
            infos = append(infos, bi)
        }
        if err := Flush(infos); err != nil {
            logging.Err("blocks: flush %v", err)
            return
        }
        if len(infos) > 0 { app.Notify("blocks") }
        prog.Update(from, to)
        if to < tip { time.Sleep(chunkPause) }
        from = to + 1
    }
    if first <= tip {
        var bm = fmt.Sprintf("blocks %d..%d", first, from - 1)
        if first == from - 1 { bm = fmt.Sprintf("block %d", first) }
        logging.Info("blocks: collected from " + bm)
    }
}

// Flush stores a chunk of records in one transaction. Only Update should call
// it, since the highest height stored is where Update resumes.
func Flush(bis []*Info) error {
    if db == nil { return nil }
    var tx, err = db.Begin()
    if err != nil { return err }
    defer tx.Rollback()
    var stmt, perr = tx.Prepare(insert)
    if perr != nil { return perr }
    for _, bi := range bis {
        if _, err := stmt.Exec(args(bi)...); err != nil {
            stmt.Close()
            return err
        }
    }
    if err := stmt.Close(); err != nil { return err }
    return tx.Commit()
}
