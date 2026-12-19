// Package telegram is the bot on Telegram: the Bot API client, the webhook,
// the command menu and the Mini App. Start sets it up with the handlers
// updates are passed to, Send posts a message, and Shutdown stops its servers.
package telegram

import "bytes"
import "context"
import "crypto/subtle"
import "encoding/json"
import "errors"
import "fmt"
import "io"
import "net/http"
import "net/url"
import "sort"
import "strings"
import "sync"
import "time"
import "bitnsbot/app"
import "bitnsbot/logging"
import "bitnsbot/servers"

// Platform is the name Telegram chats and watches are filed under.
const Platform = "tg"

// Command is one entry of the menu Telegram shows beside the input field.
type Command struct {
    Command     string `json:"command"`
    Description string `json:"description"`
}

// Options is what Start needs. Each handler gets the platform, the chat, the
// sender's name and language, and the update's body.
type Options struct {
    // Token authenticates every Bot API call. It is part of the request URL,
    // so URLs are never logged.
    Token string
    // APIBaseURL is the Bot API server called.
    APIBaseURL string
    // Server is where the webhook listens. An empty Listen starts none.
    Server servers.Options
    // WebhookURL is registered with Telegram. Its path is the one updates are
    // accepted on.
    WebhookURL string
    // Secret, when set, is registered with the webhook and checked on every
    // update.
    Secret string
    // Register registers the webhook and publishes Menus. Both are global to
    // the bot token.
    Register bool
    // Menus is the command menu per language code, "" being the default.
    Menus map[string][]Command
    // Message handles a message somebody typed.
    Message func(platform string, chat int64, name, text, lang string, body []byte)
    // Callback handles a tapped button. data is the id it carried.
    Callback func(platform string, chat int64, name, data, lang string, body []byte)
    // AppServer is where the Mini App listens. An empty Listen starts none.
    AppServer servers.Options
    // App is the chain data the Mini App renders.
    App app.Source
}

// mu guards token, baseURL, server and appSrv.
var mu sync.Mutex

// token authenticates every Bot API call; empty until Start.
var token string

// baseURL is the Bot API server called.
var baseURL string

// server and appSrv are the webhook and Mini App servers, nil when not
// started.
var server *servers.Server
var appSrv *servers.Server

var httpClient = &http.Client{Timeout: 15 * time.Second}

// Start sets the token and the API, registers the webhook and the menus when
// asked to, serves the webhook, and starts the Mini App. A menu that fails to
// register is only logged.
func Start(opt Options) error {
    mu.Lock()
    token, baseURL = opt.Token, strings.TrimRight(opt.APIBaseURL, "/")
    mu.Unlock()
    if opt.Register {
        if opt.WebhookURL == "" { return errors.New("registering the webhook needs its URL") }
        var payload = map[string]any{"url": opt.WebhookURL}
        if opt.Secret != "" { payload["secret_token"] = opt.Secret }
        var ctx, cancel = context.WithTimeout(context.Background(), 15*time.Second)
        var _, err = call(ctx, "setWebhook", payload)
        cancel()
        if err != nil { return fmt.Errorf("set webhook: %w", err) }
        logging.Status("webhook registered at %s", opt.WebhookURL)
        var codes []string
        for lang := range opt.Menus { codes = append(codes, lang) }
        sort.Strings(codes)
        for _, lang := range codes {
            var menu = map[string]any{"commands": opt.Menus[lang]}
            if lang != "" { menu["language_code"] = lang }
            var mctx, mcancel = context.WithTimeout(context.Background(), 15*time.Second)
            var _, merr = call(mctx, "setMyCommands", menu)
            mcancel()
            if merr != nil {
                logging.Err("register command menu (language %q): %v", lang, merr)
                continue
            }
            logging.Status("command menu registered: %d commands, language %q", len(opt.Menus[lang]), lang)
        }
    }
    if opt.Server.Listen != "" {
        var hookURL, err = url.Parse(opt.WebhookURL)
        if err != nil { return fmt.Errorf("webhook URL: %w", err) }
        var path = hookURL.Path
        if path == "" { path = "/" }
        var mux = http.NewServeMux()
        mux.HandleFunc(path, webhook(opt))
        var hookOpt = opt.Server
        hookOpt.Name = "Telegram webhook " + path
        var srv, serr = servers.Serve(hookOpt, mux)
        if serr != nil { return serr }
        mu.Lock()
        server = srv
        mu.Unlock()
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
    var hook, mini = server, appSrv
    server, appSrv = nil, nil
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

// Send posts an HTML message to a chat, with a button per id, two to a row,
// labelled with the shortened id and carrying the full one.
func Send(ctx context.Context, chat int64, text string, ids []string) error {
    var payload = map[string]any{"chat_id": chat, "text": text, "parse_mode": "HTML",
        "link_preview_options": map[string]any{"is_disabled": true}}
    var rows [][]map[string]string
    for i, id := range ids {
        var btn = map[string]string{"text": short(id), "callback_data": id}
        if i%2 == 0 {
            rows = append(rows, []map[string]string{btn})
        } else {
            rows[len(rows)-1] = append(rows[len(rows)-1], btn)
        }
    }
    if len(rows) > 0 { payload["reply_markup"] = map[string]any{"inline_keyboard": rows} }
    var _, err = call(ctx, "sendMessage", payload)
    return err
}

// short is an id as messages print it: the first and last six characters when
// it is longer than fifteen.
func short(s string) string {
    if len(s) <= 15 { return s }
    return s[:6] + "..." + s[len(s)-6:]
}

// call sends one Bot API request. The URL carries the token and the setWebhook
// body the secret, so neither is logged.
func call(ctx context.Context, method string, payload any) (json.RawMessage, error) {
    mu.Lock()
    var url = fmt.Sprintf("%s/bot%s/%s", baseURL, token, method)
    var started = token != ""
    mu.Unlock()
    if !started { return nil, errors.New("telegram is not started") }
    var buf, err = json.Marshal(payload)
    if err != nil { return nil, err }
    if method == "setWebhook" {
        logging.Net("telegram → %s (body omitted: contains secret_token)", method)
    } else {
        logging.Net("telegram → %s %s", method, buf)
    }
    var req, reqErr = http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(buf))
    if reqErr != nil { return nil, reqErr }
    req.Header.Set("Content-Type", "application/json")
    var resp, doErr = httpClient.Do(req)
    if doErr != nil { return nil, doErr }
    defer resp.Body.Close()
    var body, readErr = io.ReadAll(resp.Body)
    if readErr != nil { return nil, readErr }
    logging.Net("telegram ← %s %s", method, body)
    var apiResp struct {
        OK          bool            `json:"ok"`
        Description string          `json:"description"`
        ErrorCode   int             `json:"error_code"`
        Result      json.RawMessage `json:"result"`
    }
    if err := json.Unmarshal(body, &apiResp); err != nil {
        return nil, fmt.Errorf("decode response: %w", err)
    }
    if !apiResp.OK {
        return nil, fmt.Errorf("telegram api error %d: %s", apiResp.ErrorCode, apiResp.Description)
    }
    return apiResp.Result, nil
}

type update struct {
    UpdateID      int64          `json:"update_id"`
    Message       *message       `json:"message"`
    CallbackQuery *callbackQuery `json:"callback_query"`
}

// callbackQuery is a tapped inline-keyboard button. Data is the full id to
// look up.
type callbackQuery struct {
    ID      string   `json:"id"`
    From    *user    `json:"from"`
    Message *message `json:"message"`
    Data    string   `json:"data"`
}

type message struct {
    MessageID int64  `json:"message_id"`
    From      *user  `json:"from"`
    Chat      chat   `json:"chat"`
    Date      int64  `json:"date"`
    Text      string `json:"text"`
}

type user struct {
    ID           int64  `json:"id"`
    IsBot        bool   `json:"is_bot"`
    FirstName    string `json:"first_name"`
    Username     string `json:"username"`
    LanguageCode string `json:"language_code"`
}

// name is the user's username or first name, or "unknown".
func (u *user) name() string {
    if u == nil { return "unknown" }
    if u.Username != "" { return u.Username }
    if u.FirstName != "" { return u.FirstName }
    return "unknown"
}

// lang is the user's client language, or "".
func (u *user) lang() string {
    if u == nil { return "" }
    return u.LanguageCode
}

type chat struct {
    ID   int64  `json:"id"`
    Type string `json:"type"`
}

// webhook receives Telegram updates, checks the secret when one is set, and
// hands each to its handler in opt. A tapped button is acknowledged first.
func webhook(opt Options) http.HandlerFunc {
    return func(w http.ResponseWriter, r *http.Request) {
        if r.Method != http.MethodPost {
            http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
            return
        }
        if opt.Secret != "" {
            var got = r.Header.Get("X-Telegram-Bot-Api-Secret-Token")
            if subtle.ConstantTimeCompare([]byte(got), []byte(opt.Secret)) != 1 {
                http.Error(w, "unauthorized", http.StatusUnauthorized)
                return
            }
        }
        defer r.Body.Close()
        var raw, readErr = io.ReadAll(r.Body)
        if readErr != nil {
            http.Error(w, "bad request", http.StatusBadRequest)
            return
        }
        var u update
        if err := json.Unmarshal(raw, &u); err != nil {
            logging.Err("decode update: %v", err)
            http.Error(w, "bad request", http.StatusBadRequest)
            return
        }
        if q := u.CallbackQuery; q != nil {
            var ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
            if _, err := call(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": q.ID}); err != nil {
                logging.Warn("answer callback: %v", err)
            }
            cancel()
            if q.Message != nil && q.Data != "" && opt.Callback != nil {
                opt.Callback(Platform, q.Message.Chat.ID, q.From.name(), q.Data, q.From.lang(), raw)
            }
        } else if m := u.Message; m != nil && opt.Message != nil {
            opt.Message(Platform, m.Chat.ID, m.From.name(), m.Text, m.From.lang(), raw)
        }
        w.WriteHeader(http.StatusOK)
    }
}
