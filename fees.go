package main

import "math"
import "sort"
import "bitnsbot/core"

// Fee estimation follows mempool.space's algorithm: the current mempool is
// packed into projected blocks, and the first blocks' median fees are turned
// into recommendations.

// blockWeightUnits is a block's weight limit.
const blockWeightUnits = 4_000_000

// projectedBlocksAmount is how many blocks ahead the mempool is projected
// into.
const projectedBlocksAmount = 8

// minIncrement is the rounding granularity of a recommendation, in sat/vB.
const minIncrement = 1.0

// mempoolTx is what block packing needs of a mempool entry.
type mempoolTx struct {
    weight int64
    rate   float64 // effective fee rate, sat/vB
}

// projectedBlock is one block a miner could build from the current mempool.
type projectedBlock struct {
    vsize     float64 // fractional (weight/4), to avoid rounding drift
    medianFee float64 // sat/vB, see medianFeeOf
}

// recommendedFees is the set of recommended fee tiers, in sat/vB.
type recommendedFees struct {
    fastest  float64
    halfHour float64
    hour     float64
    economy  float64
    minimum  float64
}

// effectiveRate is the fee rate in sat/vB a miner earns for including a
// transaction, counted over its whole unconfirmed ancestor package.
func effectiveRate(e core.MempoolEntry) float64 {
    if e.AncestorSize > 0 && e.Fees.Ancestor > 0 {
        return float64(toSat(e.Fees.Ancestor)) / float64(e.AncestorSize)
    }
    if e.Vsize > 0 {
        return float64(toSat(e.Fees.Base)) / float64(e.Vsize)
    }
    return 0
}

// buildProjectedBlocks packs the mempool into the blocks a miner would build,
// highest effective rate first. Everything left over goes into the last block.
func buildProjectedBlocks(entries map[string]core.MempoolEntry) []projectedBlock {
    var txs = make([]mempoolTx, 0, len(entries))
    for _, e := range entries {
        var weight = e.Weight
        if weight <= 0 { weight = int64(e.Vsize) * 4 }
        if weight <= 0 { continue }
        txs = append(txs, mempoolTx{weight: weight, rate: effectiveRate(e)})
    }
    if len(txs) == 0 { return nil }
    sort.Slice(txs, func(i, j int) bool {
        if txs[i].rate != txs[j].rate { return txs[i].rate > txs[j].rate }
        return txs[i].weight < txs[j].weight
    })
    var blocks []projectedBlock
    var current []mempoolTx
    var currentWeight int64
    for _, t := range txs {
        var last = len(blocks) == projectedBlocksAmount-1
        if !last && currentWeight+t.weight > blockWeightUnits && len(current) > 0 {
            blocks = append(blocks, finishBlock(current, currentWeight))
            current, currentWeight = nil, 0
        }
        current = append(current, t)
        currentWeight += t.weight
    }
    if len(current) > 0 {
        blocks = append(blocks, finishBlock(current, currentWeight))
    }
    return blocks
}

func finishBlock(txs []mempoolTx, weight int64) projectedBlock {
    return projectedBlock{vsize: float64(weight) / 4, medianFee: medianFeeOf(txs)}
}

// medianFeeOf is a projected block's median fee: the weighted average rate of
// the middle 0.25% of its weight. Unused space counts as the cheapest part of
// the block.
func medianFeeOf(txs []mempoolTx) float64 {
    if len(txs) <= 1 { return 0 }
    var sorted = make([]mempoolTx, len(txs))
    copy(sorted, txs)
    sort.Slice(sorted, func(i, j int) bool { return sorted[i].rate < sorted[j].rate })
    var totalWeight int64
    for _, t := range sorted {
        totalWeight += t.weight
    }
    var weightCount = float64(blockWeightUnits - totalWeight)
    var halfWidth = float64(blockWeightUnits) / 800
    var leftBound = math.Floor(float64(blockWeightUnits)/2 - halfWidth)
    var rightBound = math.Ceil(float64(blockWeightUnits)/2 + halfWidth)
    var weightedFee, sampledWeight float64
    for i := 0; i < len(sorted) && weightCount < rightBound; i++ {
        var left = weightCount
        var right = weightCount + float64(sorted[i].weight)
        if right > leftBound {
            var w = math.Min(right, rightBound) - math.Max(left, leftBound)
            weightedFee += sorted[i].rate * (w / 4)
            sampledWeight += w
        }
        weightCount = right
    }
    if sampledWeight == 0 { return 0 }
    return weightedFee / (sampledWeight / 4)
}

// calculateRecommendedFee turns projected blocks into fee tiers, each blended
// with the faster one and never above it. mempoolMinFee, in BTC/kvB, is the
// floor.
func calculateRecommendedFee(blocks []projectedBlock, mempoolMinFee float64) recommendedFees {
    var purgeRate = roundUpTo(mempoolMinFee*1e5, minIncrement)
    var minimum = math.Max(purgeRate, minIncrement)
    if len(blocks) == 0 {
        return recommendedFees{minimum, minimum, minimum, minimum, minimum}
    }
    var at = func(i int) *projectedBlock {
        if i < len(blocks) { return &blocks[i] }
        return nil
    }
    var first = optimizeMedianFee(at(0), at(1), 0, minimum)
    var second = minimum
    if at(1) != nil { second = optimizeMedianFee(at(1), at(2), first, minimum) }
    var third = minimum
    if at(2) != nil { third = optimizeMedianFee(at(2), at(3), second, minimum) }
    var fastest = math.Max(minimum, first)
    var halfHour = math.Max(minimum, second)
    var hour = math.Max(minimum, third)
    var economy = math.Max(minimum, math.Min(2*minimum, third))
    fastest = math.Max(fastest, math.Max(halfHour, math.Max(hour, economy)))
    halfHour = math.Max(halfHour, math.Max(hour, economy))
    hour = math.Max(hour, economy)
    return recommendedFees{
        fastest:  roundTo(fastest, minIncrement),
        halfHour: roundTo(halfHour, minIncrement),
        hour:     roundTo(hour, minIncrement),
        economy:  roundTo(economy, minIncrement),
        minimum:  roundTo(minimum, minIncrement),
    }
}

// optimizeMedianFee derives one tier from a projected block, averaged with
// previousFee, the faster tier (0 for the first). A block under half full
// gives the minimum; one up to 95% full is scaled down.
func optimizeMedianFee(block, next *projectedBlock, previousFee, minFee float64) float64 {
    var useFee = block.medianFee
    if previousFee > 0 { useFee = (block.medianFee + previousFee) / 2 }
    if block.vsize <= 500_000 || block.medianFee < minFee {
        return minFee
    }
    if block.vsize <= 950_000 && next == nil {
        var multiplier = (block.vsize - 500_000) / 500_000
        return math.Max(roundTo(useFee*multiplier, minIncrement), minFee)
    }
    return math.Max(roundUpTo(useFee, minIncrement), minFee)
}

func roundUpTo(value, nearest float64) float64 {
    if nearest == 0 { return value }
    return math.Ceil(value/nearest) * nearest
}

func roundTo(value, nearest float64) float64 {
    if nearest == 0 { return value }
    return math.Round(value/nearest) * nearest
}
