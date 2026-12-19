package telegram

import "net/http"
import "net/http/httptest"
import "strconv"
import "strings"
import "testing"
import "time"
import "bitnsbot/app"

// getLang is get with an Accept-Language header.
func getLang(h http.Handler, path, initData, accept string) *httptest.ResponseRecorder {
    var r = httptest.NewRequest("GET", path, nil)
    if initData != "" { r.Header.Set("X-Telegram-Init-Data", initData) }
    if accept != "" { r.Header.Set("Accept-Language", accept) }
    var w = httptest.NewRecorder()
    h.ServeHTTP(w, r)
    return w
}

// initDataLang is a signed payload for a user whose client is set to lang.
func initDataLang(token, lang string) string {
    return signInitData(token, map[string]string{
        "auth_date": strconv.FormatInt(time.Now().Unix(), 10),
        "user":      `{"id":42,"first_name":"Pin","language_code":"` + lang + `"}`,
        "query_id":  "AAF",
    })
}

// Every language has a page that parses.
func TestEveryLanguageHasAPage(t *testing.T) {
    for _, lang := range langs {
        if templates[lang] == nil {
            t.Errorf("no page parsed for %q", lang)
        }
    }
    if langs[0] != "en" {
        t.Errorf("English must come first: it is the reference and the fallback, got %q", langs[0])
    }
}

// Accept-Language picks the page, and an unknown language gives English.
func TestAcceptLanguagePicksThePage(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{f: liveFees()}.options())
    for _, c := range []struct{ accept, want, marker string }{
        {"ru-RU,ru;q=0.9,en;q=0.8", "ru", "Комиссии сети"},
        {"es-ES,es;q=0.9", "es", "Comisiones de red"},
        {"en-GB,en;q=0.9", "en", "Network fees"},
        {"", "en", "Network fees"},
        {"ja,ko;q=0.8", "en", "Network fees"},
        {"ja,ru;q=0.8", "ru", "Комиссии сети"},
    } {
        var w = getLang(h, "/", "", c.accept)
        if got := w.Header().Get("Content-Language"); got != c.want {
            t.Errorf("Accept-Language %q gave Content-Language %q, want %q", c.accept, got, c.want)
        }
        if !strings.Contains(w.Body.String(), c.marker) {
            t.Errorf("Accept-Language %q did not render %q", c.accept, c.marker)
        }
    }
}

// The languages are tried by quality, a malformed one counting as 1.0.
func TestAcceptLanguageHonoursQuality(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{f: liveFees()}.options())
    if got := getLang(h, "/", "", "en;q=0.1,ru;q=0.9").Header().Get("Content-Language"); got != "ru" {
        t.Errorf("q-values ignored: got %q, want ru", got)
    }
    if got := getLang(h, "/", "", "ru;q=oops,en;q=0.5").Header().Get("Content-Language"); got != "ru" {
        t.Errorf("a broken q demoted its language: got %q, want ru", got)
    }
}

// The language in initData comes before Accept-Language.
func TestInitDataLanguageWins(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{f: liveFees()}.options())
    var w = getLang(h, "/fees", initDataLang("TESTTOKEN", "ru"), "en-US,en;q=0.9")
    if got := w.Header().Get("Content-Language"); got != "ru" {
        t.Errorf("Content-Language = %q, want ru — the signed user setting wins", got)
    }
    if !strings.Contains(w.Body.String(), "Комиссии сети") {
        t.Errorf("fees card is not in Russian: %s", w.Body.String())
    }
    if got := getLang(h, "/fees", initDataLang("TESTTOKEN", "es-419"), "").Header().Get("Content-Language"); got != "es" {
        t.Errorf("es-419 gave %q, want es", got)
    }
    var jp = getLang(h, "/fees", initDataLang("TESTTOKEN", "ja"), "ru")
    if got := jp.Header().Get("Content-Language"); got != "ru" {
        t.Errorf("an untranslated user language gave %q, want the header's ru", got)
    }
    if got := getLang(h, "/fees", initDataLang("TESTTOKEN", "ja"), "ko").Header().Get("Content-Language"); got != "en" {
        t.Errorf("nothing translated on either side gave %q, want en", got)
    }
}

// Each language has its own cached page.
func TestCacheIsPerLanguage(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{f: liveFees(), n: liveNetwork(), m: liveMarket(), b: liveBlocks()}.options())
    for _, path := range []string{"/", "/fees", "/network", "/market", "/blocks"} {
        var data = ""
        if path != "/" { data = freshInitData("TESTTOKEN") }
        getLang(h, path, data, "en")
        var ru = getLang(h, path, data, "ru").Body.String()
        if strings.Contains(ru, "Network fees") || strings.Contains(ru, "Blockchain</h2>") {
            t.Errorf("%s served the cached English page to a Russian reader", path)
        }
        var en = getLang(h, path, data, "en").Body.String()
        if strings.Contains(en, "Комиссии сети") || strings.Contains(en, "Блокчейн") {
            t.Errorf("%s served the cached Russian page to an English reader", path)
        }
    }
}

// notify drops a card in every language.
func TestNotifyClearsEveryLanguage(t *testing.T) {
    var src = newCounting()
    var h = handler(t, "TESTTOKEN", src.options())
    var data = freshInitData("TESTTOKEN")
    for _, lang := range langs { getLang(h, "/fees", data, lang) }
    notify("fees")
    for _, lang := range langs { getLang(h, "/fees", data, lang) }
    if n := src.count("fees"); n != 2*len(langs) {
        t.Errorf("fees rendered %d times across %d languages, want %d — notify missed some",
            n, len(langs), 2*len(langs))
    }
}

// Every translated page renders completely.
func TestTranslatedPagesRenderCompletely(t *testing.T) {
    var h = handler(t, "TESTTOKEN", fakeSource{f: liveFees(), n: liveNetwork(), m: liveMarket(), b: liveBlocks()}.options())
    for _, lang := range langs {
        var body = getLang(h, "/", "", lang).Body.String()
        if !strings.HasSuffix(strings.TrimSpace(body), "</html>") {
            t.Errorf("[%s] page does not end in </html> — a render that fails midway is silently truncated", lang)
        }
        for _, want := range []string{`id="fees"`, `id="network"`, `id="market"`, `id="blocklist"`,
            `id="watchpanel"`, `data-panel="home"`, `data-panel="watches"`, "963268"} {
            if !strings.Contains(body, want) {
                t.Errorf("[%s] page is missing %s", lang, want)
            }
        }
    }
}

// langSpy records the language each Source method was called in.
type langSpy struct {
    fakeSource
    seen *[]string
}

func (s langSpy) Market(lang string) app.Market {
    *s.seen = append(*s.seen, "market:"+lang)
    return s.fakeSource.Market(lang)
}

func (s langSpy) Blocks(lang string, rng app.Range) app.Blocks {
    *s.seen = append(*s.seen, "blocks:"+lang)
    return s.fakeSource.Blocks(lang, rng)
}

func (s langSpy) Addresses(lang string, rng app.AddrRange) app.Addrs {
    *s.seen = append(*s.seen, "addresses:"+lang)
    return s.fakeSource.Addresses(lang, rng)
}

func (s langSpy) BlockInfo(lang string, height int64) app.Info {
    *s.seen = append(*s.seen, "block:"+lang)
    return s.fakeSource.BlockInfo(lang, height)
}

func (s langSpy) TxInfo(lang, txid string) app.Info {
    *s.seen = append(*s.seen, "tx:"+lang)
    return s.fakeSource.TxInfo(lang, txid)
}

func (s langSpy) AddrInfo(lang, addr string) app.Info {
    *s.seen = append(*s.seen, "address:"+lang)
    return s.fakeSource.AddrInfo(lang, addr)
}

func (s langSpy) MinerInfo(lang, name string) app.Info {
    *s.seen = append(*s.seen, "miner:"+lang)
    return s.fakeSource.MinerInfo(lang, name)
}

func (s langSpy) MinerChart(lang, name, data, period string) app.Chart {
    *s.seen = append(*s.seen, "minerchart:"+lang)
    return s.fakeSource.MinerChart(lang, name, data, period)
}

func (s langSpy) options() app.Source { return s }

// Every Source method is asked in the reader's language.
func TestSourceIsAskedInTheReadersLanguage(t *testing.T) {
    var seen []string
    var h = handler(t, "TESTTOKEN", langSpy{fakeSource{f: liveFees(), n: liveNetwork(),
        m: liveMarket(), b: liveBlocks(), d: liveBlockInfo(), t: liveTx(), a: liveAddr(),
        al: liveAddrs()}, &seen}.options())
    var ru = initDataLang("TESTTOKEN", "ru")
    for _, path := range []string{"/", "/market", "/blocks", "/addresses", "/block?height=963268",
        "/tx?id=" + liveTxid, "/address?a=" + liveAddress, "/miner?name=AntPool", "/minerchart?name=AntPool"} {
        var data = ru
        if path == "/" { data = "" }
        getLang(h, path, data, "ru")
    }
    for _, want := range []string{"market:ru", "blocks:ru", "addresses:ru", "block:ru", "tx:ru", "address:ru", "miner:ru", "minerchart:ru"} {
        var found = false
        for _, got := range seen {
            if got == want { found = true }
        }
        if !found {
            t.Errorf("Options were never asked %q; it saw %v", want, seen)
        }
    }
    seen = nil
    getLang(h, "/market", freshInitData("TESTTOKEN"), "en")
    if len(seen) != 1 || seen[0] != "market:en" {
        t.Errorf("English reader asked Options %v, want [market:en]", seen)
    }
}
