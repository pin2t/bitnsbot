package main

import "os"
import "path/filepath"
import "strings"
import "testing"
import "time"

// writeConfig puts text in a file of its own and returns its path.
func writeConfig(t *testing.T, text string) string {
    var path = filepath.Join(t.TempDir(), "bitnsbot.toml")
    if err := os.WriteFile(path, []byte(text), 0o600); err != nil { t.Fatal(err) }
    return path
}

// TestConfigSections reads every section, and checks that a key the file
// leaves out keeps its default.
func TestConfigSections(t *testing.T) {
    var path = writeConfig(t, `
[core]
url = "http://127.0.0.1:8332"
user = "user"
password = "pass"
cookie = "/home/pi/.bitcoin/.cookie"
zmq = ["tcp://127.0.0.1:28332", "tcp://127.0.0.1:28333"]

[telegram]
token = "tg-token"
webhookURL = "http://localhost:8082/bot"
secret = "s"
registerWebhook = false

[telegram.app]
listen = "127.0.0.1:9080"

[max]
token = "max-token"
webhookURL = "https://example.org/max"

[max.app]
listen = ""

[db]
path = "/opt/bitnsbot/bitnsbot.db"

[db.backup]
path = "/opt/bitnsbot/bitnsbot.db.bak"
interval = "12h"
script = "rclone copy \"$1\" remote:"
`)
    var c, err = loadConfig(path)
    if err != nil { t.Fatal(err) }
    if c.Core.URL != "http://127.0.0.1:8332" || c.Core.User != "user" || c.Core.Password != "pass" || c.Core.Cookie != "/home/pi/.bitcoin/.cookie" {
        t.Errorf("core = %+v", c.Core)
    }
    if len(c.Core.ZMQ) != 2 || c.Core.ZMQ[1] != "tcp://127.0.0.1:28333" { t.Errorf("zmq = %v", c.Core.ZMQ) }
    if c.Telegram.Token != "tg-token" || c.Telegram.WebhookURL != "http://localhost:8082/bot" || c.Telegram.Secret != "s" || c.Telegram.RegisterWebhook {
        t.Errorf("telegram = %+v", c.Telegram)
    }
    if c.Telegram.Listen != ":8082" || c.Telegram.API != "http://localhost:8081" {
        t.Errorf("telegram defaults lost: %+v", c.Telegram)
    }
    if c.Telegram.App.Listen != "127.0.0.1:9080" { t.Errorf("telegram.app.listen = %q", c.Telegram.App.Listen) }
    if c.Max.Token != "max-token" || c.Max.WebhookURL != "https://example.org/max" || c.Max.Listen != ":8084" {
        t.Errorf("max = %+v", c.Max)
    }
    if c.Max.App.Listen != "" { t.Errorf("max.app.listen = %q, want it disabled", c.Max.App.Listen) }
    if c.DB.Path != "/opt/bitnsbot/bitnsbot.db" { t.Errorf("db.path = %q", c.DB.Path) }
    if c.DB.Backup.Path != "/opt/bitnsbot/bitnsbot.db.bak" || c.DB.Backup.Interval != 12*time.Hour || c.DB.Backup.Script != `rclone copy "$1" remote:` {
        t.Errorf("db.backup = %+v", c.DB.Backup)
    }
}

// TestConfigDefaults checks that no file at all is the defaults.
func TestConfigDefaults(t *testing.T) {
    var c, err = loadConfig("")
    if err != nil { t.Fatal(err) }
    if c.DB.Path != "bitnsbot.db" || c.DB.Backup.Interval != 24*time.Hour || !c.Telegram.RegisterWebhook || c.Telegram.App.Listen != "127.0.0.1:8080" || c.Max.App.Listen != "127.0.0.1:8085" {
        t.Errorf("defaults = %+v", c)
    }
}

// TestConfigRejectsUnknownKeys checks that a misspelled key, and one from a
// section that does not exist, fail rather than being skipped.
func TestConfigRejectsUnknownKeys(t *testing.T) {
    var path = writeConfig(t, "[core]\nurll = \"x\"\n\n[apps]\nlisten = \"y\"\n")
    var _, err = loadConfig(path)
    if err == nil { t.Fatal("no error for unknown keys") }
    if !strings.Contains(err.Error(), "core.urll") || !strings.Contains(err.Error(), "apps.listen") {
        t.Errorf("error = %v, want both keys named", err)
    }
}

// TestConfigRejectsOldFormat checks that a name=value file from before TOML
// fails to load instead of starting with nothing set.
func TestConfigRejectsOldFormat(t *testing.T) {
    var path = writeConfig(t, "botToken=abc\ncoreURL=http://127.0.0.1:8332\n")
    if _, err := loadConfig(path); err == nil { t.Fatal("old format accepted") }
}

// TestConfigRejectsBadDuration checks that an interval that is not a
// duration is an error.
func TestConfigRejectsBadDuration(t *testing.T) {
    var path = writeConfig(t, "[db.backup]\ninterval = \"daily\"\n")
    if _, err := loadConfig(path); err == nil { t.Fatal("bad interval accepted") }
}

// TestConfigServerKeys reads listen, host, cert and key in all four server
// sections — the bot serving TLS itself, the webhook and the Mini App of each
// messenger sharing one address under hosts of their own.
func TestConfigServerKeys(t *testing.T) {
    var path = writeConfig(t, `
[telegram]
token = "tg"
listen = "https://[2a03:b0c0:2:f0:0:2:4ee5:c002]:443"
host = "testtgwh.bitnsbot.com"
cert = "/etc/tls/tgwh.pem"
key = "/etc/tls/tgwh.key"

[telegram.app]
listen = "https://[2a03:b0c0:2:f0:0:2:4ee5:c002]:443"
host = "testapp.bitnsbot.com"
cert = "/etc/tls/app.pem"
key = "/etc/tls/app.key"

[max]
token = "max"
listen = "https://[2a03:b0c0:2:f0:0:2:4ee5:c002]:443"
host = "testmaxwh.bitnsbot.com"
cert = "/etc/tls/maxwh.pem"
key = "/etc/tls/maxwh.key"

[max.app]
listen = "https://[2a03:b0c0:2:f0:0:2:4ee5:c002]:443"
host = "testmaxapp.bitnsbot.com"
cert = "/etc/tls/maxapp.pem"
key = "/etc/tls/maxapp.key"
`)
    var c, err = loadConfig(path)
    if err != nil { t.Fatal(err) }
    var want = listen{Listen: "https://[2a03:b0c0:2:f0:0:2:4ee5:c002]:443", Host: "testtgwh.bitnsbot.com", Cert: "/etc/tls/tgwh.pem", Key: "/etc/tls/tgwh.key"}
    if c.Telegram.listen != want { t.Errorf("telegram = %+v", c.Telegram.listen) }
    if c.Telegram.App.Host != "testapp.bitnsbot.com" || c.Telegram.App.Cert != "/etc/tls/app.pem" || c.Telegram.App.Key != "/etc/tls/app.key" { t.Errorf("telegram.app = %+v", c.Telegram.App) }
    if c.Max.Host != "testmaxwh.bitnsbot.com" || c.Max.Cert != "/etc/tls/maxwh.pem" { t.Errorf("max = %+v", c.Max.listen) }
    if c.Max.App.Host != "testmaxapp.bitnsbot.com" || c.Max.App.Key != "/etc/tls/maxapp.key" { t.Errorf("max.app = %+v", c.Max.App) }
    var opt = c.Telegram.App.options("telegram.app")
    if opt.Name != "telegram.app" || opt.Listen != want.Listen || opt.Host != "testapp.bitnsbot.com" || opt.Cert != "/etc/tls/app.pem" || opt.Key != "/etc/tls/app.key" { t.Errorf("options = %+v", opt) }
}

// TestConfigRefusesBadServers checks that the servers are checked as the file
// is read: https:// without a certificate, a certificate on a plain address,
// two servers sharing an address without a host each, and two answering one
// host, each fail naming the section.
func TestConfigRefusesBadServers(t *testing.T) {
    var cases = map[string]string{
        "telegram.app": "[telegram]\ntoken = \"t\"\n[telegram.app]\nlisten = \"https://127.0.0.1:443\"\ncert = \"/c\"\n",
        "max": "[max]\ntoken = \"m\"\nlisten = \"127.0.0.1:80\"\ncert = \"/c\"\nkey = \"/k\"\n",
        "each needs a host": "[telegram]\ntoken = \"t\"\nlisten = \"127.0.0.1:8443\"\nhost = \"a.example.org\"\n[telegram.app]\nlisten = \"127.0.0.1:8443\"\n",
        "both answer": "[telegram]\ntoken = \"t\"\nlisten = \"127.0.0.1:8443\"\nhost = \"a.example.org\"\n[max]\ntoken = \"m\"\nlisten = \"127.0.0.1:8443\"\nhost = \"a.example.org\"\n",
    }
    for want, text := range cases {
        var _, err = loadConfig(writeConfig(t, text))
        if err == nil || !strings.Contains(err.Error(), want) { t.Errorf("%q: error = %v, want it to mention %q", text, err, want) }
    }
}

// TestConfigSharesAddressByHost checks that servers on one address with a host
// each load, and that a messenger with no token is not checked, since neither
// of its servers starts.
func TestConfigSharesAddressByHost(t *testing.T) {
    var shared = "[telegram]\ntoken = \"t\"\nlisten = \"127.0.0.1:8443\"\nhost = \"hook.example.org\"\n[telegram.app]\nlisten = \"127.0.0.1:8443\"\nhost = \"app.example.org\"\n"
    if _, err := loadConfig(writeConfig(t, shared)); err != nil { t.Errorf("shared by host: %v", err) }
    var idle = "[max]\nlisten = \"127.0.0.1:8443\"\n[max.app]\nlisten = \"127.0.0.1:8443\"\n"
    if _, err := loadConfig(writeConfig(t, idle)); err != nil { t.Errorf("a messenger with no token was checked: %v", err) }
}
