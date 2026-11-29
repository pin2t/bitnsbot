#!/usr/bin/env bash
# install.sh — build + test bitnsbot from this checkout, install it under
# /opt/bitnsbot as a systemd service (ordered after bitcoind), and schedule the
# auto-update: bitnsbot-update.timer runs update.sh as bitnsbot-update.service
# every 5 minutes, so its output is in the journal (journalctl -u bitnsbot-update).
#
#   Run from the repo:  sudo ./scripts/install.sh
#
# Layout it creates (self-contained under /opt/bitnsbot):
#   /opt/bitnsbot/bitnsbot        the binary
#   /opt/bitnsbot/bitnsbot.toml   config (TOML; created as a template if absent)
#   /opt/bitnsbot/bitnsbot.db     SQLite database (created by the service on first run)
#   /opt/bitnsbot/update.sh       copy of the auto-update script (run by the timer)
#   /opt/bitnsbot/deploy.env      records REPO_DIR and BUILD_USER for update.sh
#
# It also runs static.sh, which serves the checkout's static/ landing page with
# lighttpd as the bitnsbot-static service on 127.0.0.1:8086. STATIC=0 skips it.
set -euo pipefail

PREFIX=/opt/bitnsbot
SERVICE=bitnsbot
BINARY=$PREFIX/bitnsbot
CONFIG=$PREFIX/bitnsbot.toml
DB=$PREFIX/bitnsbot.db
ENVFILE=$PREFIX/deploy.env
UNIT=/etc/systemd/system/$SERVICE.service
UPDATE_SERVICE=$SERVICE-update
UPDATE_UNIT=/etc/systemd/system/$UPDATE_SERVICE.service
UPDATE_TIMER=/etc/systemd/system/$UPDATE_SERVICE.timer
CRON=/etc/cron.d/$SERVICE
LOG=/var/log/$SERVICE-update.log

export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

if [ "$(id -u)" -ne 0 ]; then
    echo "error: run as root, e.g. sudo $0" >&2
    exit 1
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_DIR="$(dirname "$SCRIPT_DIR")"
BUILD_USER="${BUILD_USER:-${SUDO_USER:-$(stat -c '%U' "$REPO_DIR")}}"
BUILD_HOME="$(getent passwd "$BUILD_USER" | cut -d: -f6)"

if [ ! -f "$REPO_DIR/go.mod" ]; then
    echo "error: $REPO_DIR does not look like the bitnsbot repo (no go.mod)" >&2
    exit 1
fi

echo ">> repo:       $REPO_DIR"
echo ">> build user: $BUILD_USER"
echo ">> prefix:     $PREFIX"

# Build and test as the (non-root) repo owner so Go's caches and the checkout
# stay owned by that user. setpriv, like update.sh, so no PAM session is logged. A non-login shell with an explicit HOME/PATH keeps
# output clean and finds go whether it came from apt (/usr/bin) or the official
# tarball (/usr/local/go/bin).
GOPATHS="/usr/local/go/bin:$BUILD_HOME/go/bin:/usr/local/bin:/usr/bin:/bin"
as_user() {
    setpriv --reuid="$BUILD_USER" --regid="$(id -g "$BUILD_USER")" --init-groups -- env HOME="$BUILD_HOME" \
        GOCACHE="$BUILD_HOME/.cache/go-build" PATH="$GOPATHS" \
        bash -c "cd '$REPO_DIR' && $1"
}

if ! as_user 'command -v go >/dev/null'; then
    echo "error: 'go' is not on $BUILD_USER's PATH — install Go first" >&2
    exit 1
fi

echo ">> building"
if ! as_user "go build -o '$REPO_DIR/bitnsbot' ."; then
    echo "error: build failed — nothing installed" >&2
    exit 1
fi
echo ">> testing"
if ! as_user 'go test ./...'; then
    echo "error: tests failed — nothing installed" >&2
    exit 1
fi

echo ">> installing binary to $BINARY"
install -d -o "$BUILD_USER" -m 755 "$PREFIX"
install -o "$BUILD_USER" -m 755 "$REPO_DIR/bitnsbot" "$BINARY"

NEEDS_CONFIG=0
if [ ! -f "$CONFIG" ]; then
    NEEDS_CONFIG=1
    echo ">> writing config template $CONFIG (edit it before the service can run)"
    cat > "$CONFIG" <<CFG
# bitnsbot configuration (TOML). See CLAUDE.md / config.go for every setting;
# a key left out keeps its default, and an unknown one stops the bot starting.

[core]
# Bitcoin Core JSON-RPC (leave url empty to run without a node).
url = "http://127.0.0.1:8332"
# Authenticate with either the cookie file Core writes into its data directory
# (simplest — it needs no configuration on Core's side and is rotated on every
# restart), or an explicit rpcuser/rpcpassword pair. Set one, not both.
cookie = "/home/pi/.bitcoin/.cookie"
#user = ""
#password = ""
# ZeroMQ endpoints for block and mempool notifications. Core publishes each
# topic on whatever address its own -zmqpub* option names; the bot needs
# hashblock and rawtx, and sequence to drop blocks a reorg disconnected from
# its cache. The matching bitcoin.conf side is:
#     zmqpubhashblock=tcp://127.0.0.1:28332
#     zmqpubsequence=tcp://127.0.0.1:28332
#     zmqpubrawtx=tcp://127.0.0.1:28333
# Without this the bot still answers commands but never sends notifications.
zmq = ["tcp://127.0.0.1:28332", "tcp://127.0.0.1:28333"]

[telegram]
# Telegram bot token (keep this file private, it is chmod 600). telegram.token
# or max.token is required.
token = "PUT-YOUR-TELEGRAM-BOT-TOKEN-HERE"
# Webhook the local telegram-bot-api proxy POSTs updates to; its path is the
# one the webhook server on listen accepts them on.
webhookURL = "http://localhost:8082/bot"
#listen = ":8082"
# An https:// listen address serves TLS from the bot itself, with these PEM
# files; servers sharing one address each need their own host.
#host = ""
#cert = ""
#key = ""
#api = "http://localhost:8081"
#secret = ""
#registerWebhook = true

[telegram.app]
#listen = "127.0.0.1:8080"
#host = ""
#cert = ""
#key = ""

[max]
#token = ""
#listen = ":8084"
#host = ""
#cert = ""
#key = ""
#webhookURL = ""
#secret = ""

[max.app]
#listen = "127.0.0.1:8085"
#host = ""
#cert = ""
#key = ""

[db]
path = "$DB"

[db.backup]
#path = "$DB.bak"
#interval = "24h"
#script = ""
CFG
    chown "$BUILD_USER" "$CONFIG"
    chmod 600 "$CONFIG"
fi

echo ">> writing $ENVFILE"
cat > "$ENVFILE" <<ENV
REPO_DIR=$REPO_DIR
BUILD_USER=$BUILD_USER
ENV
chmod 644 "$ENVFILE"

echo ">> installing update script to $PREFIX/update.sh"
install -m 755 "$SCRIPT_DIR/update.sh" "$PREFIX/update.sh"

echo ">> writing systemd unit $UNIT"
cat > "$UNIT" <<UNITEOF
[Unit]
Description=bitnsbot — Bitcoin network events Telegram bot
After=network-online.target bitcoind.service
Wants=network-online.target

[Service]
Type=simple
User=$BUILD_USER
WorkingDirectory=$PREFIX
ExecStart=$BINARY -config $CONFIG
Restart=on-failure
RestartSec=5
NoNewPrivileges=true

[Install]
WantedBy=multi-user.target
UNITEOF

echo ">> writing $UPDATE_UNIT and $UPDATE_TIMER (auto-update every 5 minutes)"
cat > "$UPDATE_UNIT" <<UPDATEEOF
[Unit]
Description=bitnsbot auto-update from origin/master
After=network-online.target
Wants=network-online.target

[Service]
Type=oneshot
ExecStart=$PREFIX/update.sh
UPDATEEOF
cat > "$UPDATE_TIMER" <<TIMEREOF
[Unit]
Description=Run bitnsbot-update every 5 minutes

[Timer]
OnCalendar=*:0/5

[Install]
WantedBy=timers.target
TIMEREOF

# The cron job earlier versions installed would run update.sh a second time.
# Its log stays where it was, for its history; the journal has the rest.
if [ -f "$CRON" ]; then
    echo ">> removing the old cron job $CRON (kept $LOG)"
    rm -f "$CRON"
fi

systemctl daemon-reload
systemctl enable "$SERVICE" >/dev/null
systemctl enable --now "$UPDATE_SERVICE.timer" >/dev/null

if [ "$NEEDS_CONFIG" -eq 1 ]; then
    echo
    echo "!! Service enabled but NOT started — edit $CONFIG (telegram.token, core.url, ...), then:"
    echo "!!     sudo systemctl start $SERVICE"
else
    echo ">> starting $SERVICE"
    systemctl restart "$SERVICE"
    sleep 1
    systemctl --no-pager --lines=0 status "$SERVICE" || true
fi

if [ "${STATIC:-1}" != "0" ]; then
    if ! BUILD_USER="$BUILD_USER" "$SCRIPT_DIR/static.sh"; then
        echo "!! the landing page service failed to install — the bot is installed regardless;"
        echo "!! fix it and re-run: sudo ./scripts/static.sh"
    fi
fi

echo
echo ">> done. Follow logs with:"
echo "     journalctl -u $SERVICE -f     # the service"
echo "     journalctl -u $UPDATE_SERVICE -f   # auto-updates"
if [ "${STATIC:-1}" != "0" ]; then
    echo "     journalctl -u bitnsbot-static -f   # the landing page"
fi
