// Package progress logs the one line a chain scan prints while it is behind
// the tip: the blocks built, the share left, the rate and the ETA.
package progress

import "fmt"
import "time"
import "bitnsbot/logging"

// Progress is one catch-up: where it resumed, the tip it heads for, and when
// its last chunk ended.
type Progress struct {
    name  string
    first int64
    tip   int64
    last  time.Time
}

// New starts measuring a scan of blocks from..tip under the name it logs by.
func New(name string, from, tip int64) *Progress {
    return &Progress{name: name, first: from, tip: tip, last: time.Now()}
}

// Update reports that the scan has built blocks from..to, with the rate
// measured over that chunk. It logs nothing once to reaches the tip.
func (p *Progress) Update(from, to int64) {
    if p == nil || to >= p.tip || to < p.first { return }
    var done = to - p.first + 1
    var left = p.tip - to
    var pct = float64(done) / float64(done+left) * 100
    if pct > 99.9 { pct = 99.9 }
    var now = time.Now()
    var rate = float64(to-from+1) / now.Sub(p.last).Seconds()
    p.last = now
    var eta = time.Duration(0)
    if rate > 0 { eta = time.Duration(float64(left) / rate * float64(time.Second)) }
    logging.Status("%s: built blocks %d..%d of %d (%.1f%% done), %d to go, %s blocks/sec, ETA %s",
        p.name, from, to, p.tip, pct, left, trim(rate), wait(eta))
}

// trim renders a rate, with a decimal only below ten.
func trim(rate float64) string {
    if rate < 10 { return fmt.Sprintf("%.1f", rate) }
    return fmt.Sprintf("%.0f", rate)
}

// wait renders a duration in its two largest units.
func wait(d time.Duration) string {
    if d >= time.Hour { return fmt.Sprintf("%d h %02d m", int(d/time.Hour), int(d/time.Minute)%60) }
    if d >= time.Minute { return fmt.Sprintf("%d m %02d s", int(d/time.Minute), int(d/time.Second)%60) }
    return fmt.Sprintf("%d s", int(d/time.Second))
}
