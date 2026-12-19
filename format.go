package main

import "fmt"
import "math"
import "strconv"
import "strings"
import "time"
import "bitnsbot/rates"
import "unicode/utf8"

func when(unix int64, lang string) string {
    if s := relative(unix, lang); s != "" { return s }
    return strings.ToLower(i18nl(lang).DateTime(time.Unix(unix, 0).UTC()))
}

// day is when without the clock time.
func day(unix int64, lang string) string {
    if s := relative(unix, lang); s != "" { return s }
    return strings.ToLower(i18nl(lang).Date(time.Unix(unix, 0).UTC()))
}

// relative renders a time within the last three months as "2 days ago", and ""
// for anything older.
func relative(unix int64, lang string) string {
    var t = time.Unix(unix, 0)
    if !t.After(time.Now().AddDate(0, -3, 0)) { return "" }
    var since = time.Since(t)
    switch {
    case since < time.Minute:     return i18nl(lang).String("just now")
    case since < time.Hour:       return i18np(lang).Plural(int64(since.Minutes()), "minute-ago")
    case since < 24*time.Hour:    return i18np(lang).Plural(int64(since.Hours()), "hour-ago")
    case since < 31*24*time.Hour: return i18np(lang).Plural(int64(since.Hours()/24), "day-ago")
    default:                      return i18np(lang).Plural(int64(since.Hours()/24/30), "month-ago")
    }
}

func short(s string) string {
    if len(s) <= 15 { return s }
    return s[:6] + "..." + s[len(s)-6:]
}

// group renders an integer with space-separated thousands.
func group(n int64) string {
    var sign = ""
    if n < 0 {
        sign, n = "-", -n
    }
    var s = strconv.FormatInt(n, 10)
    for i := len(s) - 3; i > 0; i -= 3 {
        s = s[:i] + " " + s[i:]
    }
    return sign + s
}

// toSat converts a BTC amount, as Bitcoin Core and the price APIs report it,
// into whole satoshi.
func toSat(btc float64) int64 { return int64(math.Round(btc * 1e8)) }

// toBTC converts satoshi to BTC, for display only.
func toBTC(sat int64) float64 { return float64(sat) / 1e8 }

// metric renders a large number with an SI suffix: 3299245 as "3.3 M".
func metric(f float64, decimals int) string {
    var unit = ""
    for _, u := range []string{" K", " M", " G", " T", " P", " E"} {
        if f < 1000 { break }
        f /= 1000
        unit = u
    }
    return trimZeros(strconv.FormatFloat(f, 'f', decimals, 64)) + unit
}

// trimZeros drops the trailing zeros of a decimal fraction and leaves an
// integer alone.
func trimZeros(s string) string {
    if !strings.Contains(s, ".") { return s }
    return strings.TrimRight(strings.TrimRight(s, "0"), ".")
}

// bigCount renders a large count as "1.4 B" or "12.5 M".
func bigCount(n int64) string {
    var f = float64(n)
    var units = []struct {
        scale  float64
        suffix string
    }{{1e12, " T"}, {1e9, " B"}, {1e6, " M"}}
    for _, u := range units {
        if f >= u.scale { return trimNum(f/u.scale, 1) + u.suffix }
    }
    return group(n)
}

// humSize renders a byte count with a unit, scaled by 1000.
func humSize(s int64, decimals int, lang string) string {
    var f = float64(s)
    var unit = i18nl(lang).String(" B")
    for _, u := range []string{i18nl(lang).String(" KB"), i18nl(lang).String(" MB"), i18nl(lang).String(" GB"), i18nl(lang).String(" TB"), i18nl(lang).String(" PB"), i18nl(lang).String(" EB")} {
        if f < 1000 { break }
        f /= 1000
        unit = u
    }
    return trimZeros(strconv.FormatFloat(f, 'f', decimals, 64)) + unit
}

// compactBTC renders an amount with its USD value at the latest rate, in BTC
// from 0.05 BTC up and in sats below.
func compactBTC(sat int64, lang string) string {
    if sat >= BTCThreshold { return btcAmount(sat) }
    return amountLine(sat, time.Time{}, true, lang)
}

// periodText renders a duration as its two largest non-zero units among years,
// months, days, hours and minutes: "3 years 2 days".
func periodText(d time.Duration, lang string) string {
    var total = int64(d.Minutes())
    var years = total / (365 * 24 * 60)
    total -= years * 365 * 24 * 60
    var months = total / (30 * 24 * 60)
    total -= months * 30 * 24 * 60
    var days = total / (24 * 60)
    total -= days * 24 * 60
    var hours = total / 60
    var mins = total - hours*60
    var units = []struct {
        n    int64
        text string
    }{
        {years, i18np(lang).Plural(years, "year")},
        {months, i18np(lang).Plural(months, "month")},
        {days, i18np(lang).Plural(days, "day")},
        {hours, i18np(lang).Plural(hours, "hour")},
        {mins, i18np(lang).Plural(mins, "minute")},
    }
    var parts []string
    for _, u := range units {
        if u.n > 0 {
            parts = append(parts, u.text)
        }
    }
    if len(parts) == 0 {
        return i18nl(lang).String("just now")
    }
    if len(parts) > 2 {
        parts = parts[:2]
    }
    return strings.Join(parts, " ")
}

// usd renders an amount in dollars at the given rate, with cents only below
// $100.
func usd(sat int64, rate float64) string {
    var value = toBTC(sat) * rate
    var sign = ""
    if value < 0 {
        sign, value = "-", -value
    }
    if value < 100 {
        return fmt.Sprintf("%s$%.2f", sign, value)
    }
    var s = strconv.FormatInt(int64(math.Round(value)), 10)
    for i := len(s) - 3; i > 0; i -= 3 {
        s = s[:i] + "," + s[i:]
    }
    return sign + "$" + s
}

// amountLine formats an amount as "<sat> sats (≈ $usd)", the USD part only
// when a rate is known. current uses the latest rate; otherwise it is the one
// nearest at, or the latest when there is none.
func amountLine(sat int64, at time.Time, current bool, lang string) string {
    var s = amountText(sat, lang)
    var rate float64
    var ok bool
    if current {
        rate, ok = rates.Last()
    } else {
        rate, ok = rates.At(at)
        if !ok { rate, ok = rates.Last() }
    }
    if ok { s += " (≈ " + usd(sat, rate) + ")" }
    return s
}

// btcAmount renders an amount as "<btc> BTC (≈ $usd)" at the latest rate, with
// two decimals from 1 BTC up and full precision below.
func btcAmount(sat int64) string {
    var num string
    if sat >= 1e8 || sat <= -1e8 {
        num = strconv.FormatFloat(toBTC(sat), 'f', 2, 64)
    } else {
        num = strings.TrimRight(strings.TrimRight(strconv.FormatFloat(toBTC(sat), 'f', 8, 64), "0"), ".")
    }
    var s = num + " BTC"
    if rate, ok := rates.Last(); ok {
        s += " (≈ " + usd(sat, rate) + ")"
    }
    return s
}

// durationText renders elapsed time as it reads after "after": "45 seconds",
// "2 hours 5 minutes".
func durationText(d time.Duration, lang string) string {
    switch {
    case d < time.Minute: return i18np(lang).Plural(int64(d.Seconds()), "second-after")
    case d < time.Hour:   return i18np(lang).Plural(int64(d.Minutes()), "minute-after")
    default:
        var h = i18np(lang).Plural(int64(d/time.Hour), "hour")
        var m = int64(d/time.Minute) % 60
        if m == 0 { return h }
        return h + " " + i18np(lang).Plural(m, "minute-after")
    }
}

// trimNum formats a float with at most decimals places, trailing zeros
// trimmed.
func trimNum(v float64, decimals int) string {
    return trimZeros(strconv.FormatFloat(v, 'f', decimals, 64))
}

// money renders a large dollar figure the way markets quote it: "$1.33 T",
// "$31.9 B".
func money(usd float64, lang string) string {
    var sign = ""
    if usd < 0 { sign, usd = "-", -usd }
    var units = []struct {
        scale  float64
        suffix string
    }{{1e12, i18nl(lang).String(" T")}, {1e9, i18nl(lang).String(" B")}, {1e6, i18nl(lang).String(" M")}}
    for _, u := range units {
        if usd >= u.scale {
            return sign + "$" + trimNum(usd/u.scale, 2) + u.suffix
        }
    }
    return sign + "$" + trimNum(usd, 2)
}

// BTCThreshold is the amount, in satoshi, from which a headline shows BTC
// instead of sats.
const BTCThreshold = 5_000_000

// amountText renders an amount in sats below BTCThreshold and in BTC from it
// up.
func amountText(sat int64, lang string) string {
    if sat >= BTCThreshold || sat <= -BTCThreshold {
        return trimNum(toBTC(sat), 8) + " BTC"
    }
    return group(sat) + " " + i18nl(lang).String("sats")
}

// signedAmountText is amountText with an explicit sign, none for zero.
func signedAmountText(sat int64, lang string) string {
    if sat > 0 {
        return "+" + amountText(sat, lang)
    }
    return amountText(sat, lang)
}

func joinAlign(pairs [][2]string) string {
    var pad int
    for _, p := range pairs { pad = max(pad, utf8.RuneCountInString(p[0]) + 1) }
    var lines []string
    for _, p := range pairs {
        lines = append(lines, fmt.Sprintf("%-*s %s", pad, p[0]+":", p[1]))
    }
    return strings.Join(lines, "\n")
}