// Package max is the bot on the MAX messenger: the Bot API client, the webhook
// and the MAX Mini App. Start sets it up with the handlers updates are passed
// to, Send posts a message, and Shutdown stops its servers.
package max

import "context"
import "errors"
import "fmt"
import "net/http"
import "net/url"
import "regexp"
import "strings"
import "sync"
import "time"
import "bitnsbot/app"
import "bitnsbot/logging"
import "bitnsbot/servers"

// Platform is the name MAX chats and watches are filed under.
const Platform = "max"

// apiURL is the MAX Bot API.
const apiURL = "https://platform-api2.max.ru"

// Options is what Start needs. Each handler gets the platform, the chat, the
// sender's name and language, and the update's body.
type Options struct {
    // Token is the bot token. It also verifies the Mini App's launch data.
    Token string
    // APIBaseURL is the Bot API called, the real one when empty.
    APIBaseURL string
    // Server is where the webhook listens. An empty Listen starts none.
    Server servers.Options
    // WebhookURL is subscribed with MAX when set. Its path is the one updates
    // are accepted on.
    WebhookURL string
    // Secret, when set, is passed to MAX and checked on every update.
    Secret string
    // AppServer is where the Mini App listens. An empty Listen starts none.
    AppServer servers.Options
    // App is the chain data the Mini App renders.
    App app.Source
    // Message handles a message somebody typed.
    Message func(platform string, chat int64, name, text, lang string, body []byte)
    // Callback handles a tapped id button. payload is the id it carried.
    Callback func(platform string, chat int64, name, payload, lang string, body []byte)
    // Started handles the bot being started or added to a chat.
    Started func(platform string, chat int64, name, lang string, body []byte)
}

// mu guards token, baseURL, hookSrv and appSrv.
var mu sync.Mutex

// token authenticates every Bot API call, empty until Start.
var token string

// baseURL is the Bot API called.
var baseURL string

// hookSrv and appSrv are the webhook and Mini App servers, nil when not
// started.
var hookSrv *servers.Server
var appSrv *servers.Server

var httpClient = &http.Client{Timeout: 15 * time.Second}

// preBlock matches a <pre> block of a message, and padding the runs of spaces
// in it.
var preBlock = regexp.MustCompile(`(?s)<pre>(.*?)</pre>`)

var padding = regexp.MustCompile(` {2,}`)

// Start sets the token and the API, serves the webhook, subscribes it, and
// starts the Mini App. A failed subscription is only logged.
func Start(opt Options) error {
    var base = strings.TrimRight(opt.APIBaseURL, "/")
    if base == "" { base = apiURL }
    mu.Lock()
    token, baseURL = opt.Token, base
    mu.Unlock()
    if opt.Server.Listen != "" {
        var hookURL, err = url.Parse(opt.WebhookURL)
        if err != nil { return fmt.Errorf("webhook URL: %w", err) }
        var path = hookURL.Path
        if path == "" { path = "/" }
        var mux = http.NewServeMux()
        mux.HandleFunc(path, webhook(opt))
        var hookOpt = opt.Server
        hookOpt.Name = "MAX webhook " + path
        var srv, serr = servers.Serve(hookOpt, mux)
        if serr != nil { return serr }
        mu.Lock()
        hookSrv = srv
        mu.Unlock()
    }
    if opt.WebhookURL != "" {
        var ctx, cancel = context.WithTimeout(context.Background(), 15*time.Second)
        var err = subscribe(ctx, opt.WebhookURL, opt.Secret)
        cancel()
        if err != nil {
            logging.Err("MAX subscribe: %v", err)
        } else {
            logging.Status("MAX webhook subscribed at %s", opt.WebhookURL)
        }
    }
    if opt.AppServer.Listen != "" {
        var srv, err = startApp(opt.AppServer, opt.Token, opt.App)
        if err != nil { return err }
        app.Listen(notify)
        mu.Lock()
        appSrv = srv
        mu.Unlock()
    }
    return nil
}

// Shutdown stops the webhook server and then the Mini App, waiting for
// requests in flight.
func Shutdown(ctx context.Context) error {
    mu.Lock()
    var hook, mini = hookSrv, appSrv
    hookSrv, appSrv = nil, nil
    mu.Unlock()
    var errs []error
    if hook != nil {
        if err := hook.Shutdown(ctx); err != nil { errs = append(errs, fmt.Errorf("webhook: %w", err)) }
    }
    if mini != nil {
        if err := mini.Shutdown(ctx); err != nil { errs = append(errs, fmt.Errorf("mini app: %w", err)) }
    }
    return errors.Join(errs...)
}

// Send posts an HTML message to a chat, with a callback button per id, two to
// a row. <pre> blocks are sent as plain lines, without their padding.
func Send(ctx context.Context, chat int64, text string, ids []string) error {
    text = preBlock.ReplaceAllStringFunc(text, func(block string) string {
        var lines = strings.Split(preBlock.FindStringSubmatch(block)[1], "\n")
        for i, line := range lines { lines[i] = strings.TrimRight(padding.ReplaceAllString(line, " "), " ") }
        return strings.Join(lines, "\n")
    })
    var path = "/messages?" + url.Values{"chat_id": {fmt.Sprint(chat)}}.Encode()
    var payload = map[string]any{"text": text, "format": "html", "disable_link_preview": true}
    var keyboard [][]map[string]string
    for i, id := range ids {
        var btn = map[string]string{"type": "callback", "text": short(id), "payload": id}
        if i%2 == 0 {
            keyboard = append(keyboard, []map[string]string{btn})
        } else {
            keyboard[len(keyboard)-1] = append(keyboard[len(keyboard)-1], btn)
        }
    }
    if len(keyboard) > 0 {
        payload["attachments"] = []any{map[string]any{"type": "inline_keyboard", "payload": map[string]any{"buttons": keyboard}}}
    }
    return call(ctx, http.MethodPost, path, payload, nil)
}
