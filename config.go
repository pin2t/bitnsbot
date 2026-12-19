package main

import "fmt"
import "strings"
import "time"
import "github.com/BurntSushi/toml"
import "bitnsbot/servers"

// config is every setting the bot takes apart from -config and -verbose, read
// from the TOML file -config names, one nested struct per section. A key the
// struct does not name is an error.
type config struct {
    Core struct {
        URL      string   `toml:"url"`
        User     string   `toml:"user"`
        Password string   `toml:"password"`
        Cookie   string   `toml:"cookie"`
        ZMQ      []string `toml:"zmq"`
    } `toml:"core"`
    Telegram struct {
        listen
        Token           string `toml:"token"`
        WebhookURL      string `toml:"webhookURL"`
        API             string `toml:"api"`
        Secret          string `toml:"secret"`
        RegisterWebhook bool   `toml:"registerWebhook"`
        App             listen `toml:"app"`
    } `toml:"telegram"`
    Max struct {
        listen
        Token      string `toml:"token"`
        WebhookURL string `toml:"webhookURL"`
        Secret     string `toml:"secret"`
        App        listen `toml:"app"`
    } `toml:"max"`
    DB struct {
        Path   string `toml:"path"`
        Backup struct {
            Path     string        `toml:"path"`
            Interval time.Duration `toml:"interval"`
            Script   string        `toml:"script"`
        } `toml:"backup"`
    } `toml:"db"`
}

// listen is where one server listens, the keys every server section shares. An
// https:// address is served over TLS from the PEM files cert and key. host is
// the name the server answers, needed when servers share an address.
type listen struct {
    Listen string `toml:"listen"`
    Host   string `toml:"host"`
    Cert   string `toml:"cert"`
    Key    string `toml:"key"`
}

// options is l as the servers package takes it, called name.
func (l listen) options(name string) servers.Options {
    return servers.Options{Name: name, Listen: l.Listen, Host: l.Host, Cert: l.Cert, Key: l.Key}
}

// defaults is the configuration a file that sets nothing gives.
func defaults() config {
    var c config
    c.Telegram.Listen = ":8082"
    c.Telegram.API = "http://localhost:8081"
    c.Telegram.RegisterWebhook = true
    c.Telegram.App.Listen = "127.0.0.1:8080"
    c.Max.Listen = ":8084"
    c.Max.App.Listen = "127.0.0.1:8085"
    c.DB.Path = "bitnsbot.db"
    c.DB.Backup.Interval = 24 * time.Hour
    return c
}

// loadConfig reads the TOML file at path over the defaults and checks the
// servers it describes. An empty path is the defaults alone.
func loadConfig(path string) (config, error) {
    var c = defaults()
    if path == "" { return c, nil }
    var md, err = toml.DecodeFile(path, &c)
    if err != nil { return c, fmt.Errorf("%s: %w", path, err) }
    var unknown = md.Undecoded()
    if len(unknown) > 0 {
        var names []string
        for _, k := range unknown {
            names = append(names, k.String())
        }
        return c, fmt.Errorf("%s: unknown settings: %s", path, strings.Join(names, ", "))
    }
    if err := servers.Check(c.listens()...); err != nil { return c, fmt.Errorf("%s: %w", path, err) }
    return c, nil
}

// listens is the servers the bot will start: a messenger's two only when it
// has a token.
func (c config) listens() []servers.Options {
    var opts []servers.Options
    if c.Telegram.Token != "" { opts = append(opts, c.Telegram.listen.options("telegram"), c.Telegram.App.options("telegram.app")) }
    if c.Max.Token != "" { opts = append(opts, c.Max.listen.options("max"), c.Max.App.options("max.app")) }
    return opts
}
