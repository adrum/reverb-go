#!/usr/bin/env bash
# Full round-trip smoke test:
#   PHP (pusher-php-server) ->  HTTP API  -> reverb-go  ->  WebSocket  -> pusher-js
#
# Proves the Go server is wire-compatible with both ends of the real Laravel
# broadcasting stack.

set -euo pipefail
cd "$(dirname "$0")"

BIN="${REVERB_BIN:-/tmp/reverb}"
PORT="${REVERB_PORT:-8080}"

export REVERB_APP_ID=local
export REVERB_APP_KEY=app-key
export REVERB_APP_SECRET=app-secret
export REVERB_HOST=127.0.0.1
export REVERB_PORT="$PORT"

cleanup() {
  [[ -n "${SERVER_PID:-}" ]] && kill "$SERVER_PID" 2>/dev/null || true
  [[ -n "${SUB_PID:-}" ]] && kill "$SUB_PID" 2>/dev/null || true
}
trap cleanup EXIT

# 1. Start reverb-go
"$BIN" --host 127.0.0.1 --port "$PORT" >/tmp/reverb.log 2>&1 &
SERVER_PID=$!

# Wait for /up to respond
for _ in $(seq 1 20); do
  if curl -s -o /dev/null "http://127.0.0.1:$PORT/up"; then break; fi
  sleep 0.1
done

# 2. Start pusher-js subscriber that exits 0 on receiving the expected event
node - <<'JS' >/tmp/sub.log 2>&1 &
const Pusher = require("./pusher-js-smoke/node_modules/pusher-js").Pusher;
const p = new Pusher(process.env.REVERB_APP_KEY, {
  wsHost: "127.0.0.1", wsPort: +process.env.REVERB_PORT,
  forceTLS: false, enabledTransports: ["ws"], disableStats: true, cluster: "mt1",
});
const ch = p.subscribe("public-room");
ch.bind("pusher:subscription_succeeded", () => console.log("READY"));
ch.bind("from-php", (data) => {
  if (data.text === "hello from php") { console.log("OK"); process.exit(0); }
  console.error("unexpected payload", data); process.exit(2);
});
setTimeout(() => { console.error("timeout waiting for event"); process.exit(3); }, 5000);
JS
SUB_PID=$!

# Wait for subscription_succeeded
for _ in $(seq 1 50); do
  grep -q READY /tmp/sub.log 2>/dev/null && break
  sleep 0.1
done

# 3. Publish via real pusher-php-server (same library Laravel uses)
php pusher-php-publish/publish.php public-room from-php '{"text":"hello from php"}'

# 4. Wait for subscriber
if wait "$SUB_PID"; then
  echo
  echo "=== END-TO-END OK: PHP publish -> reverb-go -> pusher-js receive ==="
  exit 0
else
  echo
  echo "=== FAIL ==="
  echo "--- reverb log ---"; cat /tmp/reverb.log
  echo "--- sub log ---"; cat /tmp/sub.log
  exit 1
fi
