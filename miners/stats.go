package miners

import "context"
import "fmt"
import "math"
import "sort"
import "time"
import "bitnsbot/core"
import "bitnsbot/logging"
import "bitnsbot/progress"
import "bitnsbot/cursors"

// cooldownPeriod is how long a catch-up rests after each chunk.
var cooldownPeriod = 1 * time.Minute

// chunkSize bounds how many blocks are aggregated in memory before a flush.
var chunkSize int64 = 1000

// workPerDifficulty is the expected number of hashes per block at difficulty
// 1.
const workPerDifficulty = 4294967296.0
const secondsPerBlock = 600.0

// joulesPerHash is the efficiency of the most modern mining hardware, about 10
// J/TH.
const joulesPerHash = 1.0e-11

// Update adds every block from the cursor to tip to the per-pool statistics,
// in chunks.
func Update(tip int64) {
    if empty() { return }
    var ctx, cancel = context.WithTimeout(context.Background(), 10*time.Minute)
    defer cancel()
    var last, ok = cursor()
    var from int64
    if !ok {
        from = 1
        last = 0
    } else {
        from = last + 1
    }
    var first = from
    var prog = progress.New("miners stats", from, tip)
    for from <= tip {
        var to = from + chunkSize - 1
        if to > tip { to = tip }
        var deltas = map[string]struct{ blocks, reward, fees int64; work, lastWork float64 }{}
        for h := from; h <= to; h++ {
            var hash, err = core.GetBlockHash(ctx, h)
            var header *core.BlockTxids
            if err == nil { header, err = core.GetBlockTxids(ctx, hash) }
            if err == nil && len(header.Tx) == 0 { err = fmt.Errorf("block %d has no transactions", h) }
            var cb *core.Transaction
            if err == nil { cb, err = core.GetRawTransaction(ctx, header.Tx[0]) }
            if err != nil {
                logging.Warn("miners stats: error on block %d: %v — retry on next run", h, err)
                return
            }
            var reward int64
            var addresses []string
            for _, v := range cb.Vout {
                reward += int64(math.Round(v.Value * 1e8))
                if v.ScriptPubKey.Address != "" { addresses = append(addresses, v.ScriptPubKey.Address) }
            }
            var script string
            if len(cb.Vin) > 0 { script = cb.Vin[0].Coinbase }
            var name = Attribute(addresses, script)
            if name == "" { continue }
            var w = header.Difficulty * workPerDifficulty
            var d = deltas[name]
            d.blocks++
            d.reward += reward
            d.fees += reward - int64(5000000000)>>uint(h/210000)
            d.work += w
            d.lastWork = w
            deltas[name] = d
        }
        if db == nil { return }
        var tx, err = db.Begin()
        if err != nil {
            logging.Err("miners stats: flush: %v", err)
            return
        }
        var stmt, prepErr = tx.Prepare(`insert into miners (name, blocks, reward, fees, totalWork, lastWork)
            values (?, ?, ?, ?, ?, ?)
            on conflict(name) do update set blocks = miners.blocks + excluded.blocks,
            reward = miners.reward + excluded.reward, fees = miners.fees + excluded.fees,
            totalWork = miners.totalWork + excluded.totalWork, lastWork = excluded.lastWork`)
        if prepErr != nil {
            tx.Rollback()
            logging.Err("miners stats: flush: %v", prepErr)
            return
        }
        for name, d := range deltas {
            if _, err := stmt.Exec(name, d.blocks, d.reward, d.fees, d.work, d.lastWork); err != nil {
                stmt.Close()
                tx.Rollback()
                logging.Err("miners stats: flush: %v", err)
                return
            }
        }
        stmt.Close()
        if err := cursors.Set(tx, cursors.Miners, to); err != nil {
            tx.Rollback()
            logging.Err("miners stats: flush: %v", err)
            return
        }
        if err := tx.Commit(); err != nil {
            logging.Err("miners stats: flush: %v", err)
            return
        }
        last = to
        prog.Update(from, to)
        from = to + 1
        if from < tip { time.Sleep(cooldownPeriod) }
    }
    if last >= first {
        var bm = fmt.Sprintf("blocks %d..%d", first, last)
        if last == first { bm = fmt.Sprintf("block %d", first) }
        logging.Info("miners stats: collected from " + bm)
    }
}

func cursor() (last int64, ok bool) { return cursors.Get(cursors.Miners) }

// Stat is one pool's statistics.
type Stat struct {
    Name          string
    Blocks        int64
    Reward        int64   // satoshi (subsidy + fees)
    Fees          int64   // satoshi
    ConsumptionGW float64 // estimated power draw, gigawatts
    lastWork      float64 // work of this miner's most recent block
}

// Top returns the n pools with the most blocks, ties broken by name.
// Consumption is estimated from the pool's share of all blocks at the current
// difficulty.
func Top(n int) []Stat {
    var out = all()
    if len(out) > n { out = out[:n] }
    return out
}

// Get returns one pool's statistics by name.
func Get(name string) (Stat, bool) {
    for _, s := range all() {
        if s.Name == name { return s, true }
    }
    return Stat{}, false
}

// Consumption is the power, in gigawatts, drawn by a pool that finds share of
// the blocks at difficulty, at joulesPerHash.
func Consumption(share, difficulty float64) float64 {
    return share * difficulty * workPerDifficulty / secondsPerBlock * joulesPerHash / 1e9
}

// all is every pool's statistics, the pools with no blocks left out.
func all() []Stat {
    if db == nil { return nil }
    var out []Stat
    var totalBlocks int64
    var rows, err = db.Query("select name, blocks, reward, fees, lastWork from miners where blocks > 0")
    if err != nil {
        logging.Err("miners: %v", err)
        return nil
    }
    defer rows.Close()
    for rows.Next() {
        var s Stat
        if err := rows.Scan(&s.Name, &s.Blocks, &s.Reward, &s.Fees, &s.lastWork); err != nil {
            logging.Err("miners: %v", err)
            return nil
        }
        totalBlocks += s.Blocks
        out = append(out, s)
    }
    var windowBlocks = float64(totalBlocks)
    for i := range out {
        if windowBlocks > 0 {
            out[i].ConsumptionGW = Consumption(float64(out[i].Blocks)/windowBlocks, out[i].lastWork/workPerDifficulty)
        }
    }
    sort.Slice(out, func(i, j int) bool {
        if out[i].Blocks != out[j].Blocks { return out[i].Blocks > out[j].Blocks }
        return out[i].Name < out[j].Name
    })
    return out
}
