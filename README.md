# reverb-go

A Go reimplementation of [Laravel Reverb](https://reverb.laravel.com), built
to be a drop-in replacement at both wire boundaries:

- **Pusher HTTP API** for publishers — Laravel's `BroadcastManager`,
  `pusher-php-server`, or any Pusher-compatible client publishes events the
  same way it would to the official Reverb server.
- **Pusher WebSocket protocol** for clients — Laravel Echo, `pusher-js`, and
  any other Pusher-protocol client connects to `/app/{key}` and behaves
  exactly as it would against PHP Reverb.

On top of that it adds an operational layer PHP Reverb has no equivalent of:
a built-in admin UI, a [JSON API](#admin-json-api) for managing apps and
rotating secrets from scripts, and a live event inspector that surfaces the
failures — rejected subscribes, dropped client events — that are otherwise
silent on the wire.

HMAC signing, channel auth, presence semantics, cache channels, client
events, and Redis pub/sub fan-out are all wire-compatible with the upstream
PHP implementation. No Laravel-side changes required.

> **Unofficial.** This is an independent project, not affiliated with or
> endorsed by Laravel. Laravel also ships its own Go Reverb inside
> [`laravel/go-framework`](https://github.com/laravel/go-framework/tree/0.x/internal/reverb);
> that one is part of the Laravel-for-Go framework and runs as a subcommand
> of a Go application. This one is a standalone binary for Laravel apps that
> stay in PHP — you keep the app and swap the server.

The defaults are tuned for local development (Valet/Herd-style `*.test`
domains, no auth, admin UI open). Going to production is a checklist of
specific knobs to flip — see [Going to production](#going-to-production).

## Local development

The 30-second path. Local-dev defaults assume you're working on `*.test`,
`localhost`, or `127.0.0.1` and trust everyone who can reach the port.

### With a release binary

Grab a `tar.gz` for your platform from
[Releases](https://github.com/adrum/reverb-go/releases) — linux and darwin,
amd64 and arm64 — then `tar xzf` it and put `reverb` on your `PATH`.

### With Docker

```bash
docker run --rm \
  -e REVERB_APP_ID=local \
  -e REVERB_APP_KEY=local-key \
  -e REVERB_APP_SECRET=local-secret \
  -p 8080:8080 \
  ghcr.io/adrum/reverb-go:latest
```

Images are published to GHCR on every push to `main` and every `v*` tag:
`:latest`, `:1.7`, `:1.7.0` and `:sha-…`.

### From source

Requires Go 1.25+.

```bash
git clone <this repo>
cd reverb-go/golang
go build -o reverb ./cmd/reverb

REVERB_APP_ID=local \
REVERB_APP_KEY=local-key \
REVERB_APP_SECRET=local-secret \
./reverb
```

### Point Laravel at it

```ini
# .env in your Laravel app
BROADCAST_CONNECTION=reverb
REVERB_APP_ID=local
REVERB_APP_KEY=local-key
REVERB_APP_SECRET=local-secret
REVERB_HOST=127.0.0.1
REVERB_PORT=8080
REVERB_SCHEME=http
```

Now `broadcast(new MyEvent)` from Laravel routes through reverb-go to your
subscribed Echo / pusher-js clients.

### Point Laravel for Go at it

[Laravel for Go](https://github.com/laravel/go-framework) bundles its own
Reverb, run as a `reverb:start` subcommand of your application. You can run
this server instead — both speak the Pusher protocol, so nothing on the
application side changes.

Don't start the bundled one. Run this binary, and point the app at it:

```bash
# The server, wherever you run it
REVERB_APP_ID=local REVERB_APP_KEY=local-key REVERB_APP_SECRET=local-secret \
REVERB_SERVER_HOST=127.0.0.1 REVERB_SERVER_PORT=8080 \
  reverb --db sqlite:///var/lib/reverb/apps.db --inspector

# The application: same credentials, pointed at that address
REVERB_APP_ID=local
REVERB_APP_KEY=local-key
REVERB_APP_SECRET=local-secret
REVERB_HOST=127.0.0.1
REVERB_PORT=8080
```

The split is already in the framework's own configuration:
`REVERB_SERVER_HOST` and `REVERB_SERVER_PORT` are what the server binds,
while `REVERB_HOST` and `REVERB_PORT` are the address the application and
browsers connect to. Leaving the first pair off your application and the
second pair pointed here is the whole change.

Worth doing when you want something the bundled server doesn't have: Redis
pub/sub fan-out across multiple nodes, the admin UI, the JSON API, the MCP
server, or the event inspector. If you need none of those, the bundled one
is one less process to run.

This is a process-level swap, not a library one. The framework's Reverb
lives in `go.laravel.com/internal/reverb`, and Go's `internal` rule means no
other module can import it — so there is no import to replace, in either
direction. Both servers are reached over the wire.

### What "just works" out of the box

- **Origin allowlist** — `*.test`, `*.localhost`, `localhost`, `127.0.0.1`,
  and `[::1]` are admitted automatically. Your `my-app.test` Valet/Herd site
  connects without any config.
- **Admin UI** at <http://127.0.0.1:8080/_reverb/> — open, no login required.
  A banner on every page reminds you it's running unauthenticated.
- **Connection lifecycle** — `pusher:ping`/`pong`, idle pruning, presence
  member_added/removed all enabled by default.
- **Single-process SQLite** — when you pass `--db sqlite://reverb.db` (or
  any DSN), apps you create via the admin UI persist across restarts.

That's enough for daily Laravel + Echo development. The rest of this README
covers what to change when you put it on the public internet.

## Going to production

A checklist. Each step is independent — flip only the ones that apply to
your deployment.

### 1. Persist apps in a database

Without `--db`, apps come only from env / YAML / Laravel config (read-only
in the admin UI). Add `--db` for mutable admin-managed apps:

```bash
# SQLite — single-node, zero-config, pure Go.
./reverb --db sqlite:///var/lib/reverb/apps.db

# Postgres — uses pgx under the hood. Required for multi-node admin shared
# state; recommended whenever you already have Postgres in your stack.
./reverb --db 'postgres://user:pass@db.internal:5432/reverb?sslmode=require'
```

Schema migrations run on startup and are idempotent. The same DB also stores
the audit log (see step 6).

### 2. Lock down the admin UI

The admin UI is unauthenticated by default. Pick one of two modes; **OIDC
wins** if both are configured, and a warning is logged.

**Basic auth** (single shared user, simplest):

```bash
export REVERB_ADMIN_USER=admin
export REVERB_ADMIN_PASSWORD='a-strong-random-string'
```

Login attempts are rate-limited to 5 per IP per minute and return `429
Too Many Requests` with `Retry-After: 60` beyond that.

**OIDC** (works against any spec-compliant provider — Google, Auth0, Okta,
Keycloak, Dex, Azure AD, GitHub via OIDC, etc.):

```bash
export REVERB_OIDC_ISSUER='https://accounts.google.com'
export REVERB_OIDC_CLIENT_ID='123-abc.apps.googleusercontent.com'
export REVERB_OIDC_CLIENT_SECRET='GOCSPX-xxxxxxx'
export REVERB_OIDC_REDIRECT_URL='https://reverb.example.com/_reverb/oidc/callback'

# Pick at least one allowlist — startup fails if all three are empty.
export REVERB_OIDC_ALLOWED_EMAILS='alice@example.com,bob@example.com'
export REVERB_OIDC_ALLOWED_DOMAINS='example.com,other.co'
export REVERB_OIDC_ALLOWED_GROUPS='reverb-admins'  # matched against the `groups` claim
```

The redirect URL must match exactly what's registered on the IdP side
(including the path; `/_reverb/oidc/callback` by default). Behind a proxy,
use the **external** URL the user's browser sees.

When auth is enabled the admin UI also enforces per-session CSRF tokens on
every POST.

### 3. Tighten the origin allowlist

The dev defaults (`*.test`, `localhost`, etc.) only apply when an app has
no explicit `allowed_origins`. Set them on each app to lock things down:

```yaml
apps:
  - app_id: prod
    key: ...
    secret: ...
    allowed_origins:
      - "https://app.example.com"
      - "*.example.com"          # wildcard subdomain — does NOT match apex
```

Supported pattern syntax:

| Pattern                | Matches                                  |
| ---------------------- | ---------------------------------------- |
| `*`                    | Anything (use sparingly)                 |
| `example.com`          | Exact host only — no substring matching  |
| `*.example.com`        | Any non-empty subdomain                  |
| `https://example.com`  | Scheme-qualified exact match             |

Non-browser clients (server libraries, CLI publishers) omit `Origin` and
are always admitted.

### 4. Run behind a reverse proxy with TLS at the edge

This is the recommended deployment shape. The Pusher protocol doesn't
depend on knowing the client used TLS, and HMAC signatures don't include
host or scheme, so TLS termination is invisible to everything.

You can serve over TCP (`--host` / `--port`) or over a unix domain socket
(`--socket`). Unix sockets are a cleaner pairing with a local reverse
proxy: no port to collide on, filesystem permissions instead of network
ACLs, and you can scope access by user/group via `--socket-mode`.

```bash
# TCP — the default; works with any proxy on any host
./reverb --host 127.0.0.1 --port 8080

# Unix domain socket — proxy on the same host, file-permission-scoped
./reverb --socket /run/reverb/reverb.sock --socket-mode 0660
```

`--socket` and `--tls-cert`/`--tls-key` are mutually exclusive — terminate
TLS at the proxy when fronting a socket.

```nginx
# TCP upstream:
upstream reverb { server 127.0.0.1:8080; }

# Unix-socket upstream (pair with --socket on reverb-go):
# upstream reverb { server unix:/run/reverb/reverb.sock; }

server {
  listen 443 ssl http2;
  server_name reverb.example.com;
  ssl_certificate     /etc/letsencrypt/live/reverb.example.com/fullchain.pem;
  ssl_certificate_key /etc/letsencrypt/live/reverb.example.com/privkey.pem;

  location / {
    proxy_pass http://reverb;
    proxy_http_version 1.1;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection "upgrade";
    proxy_set_header Host   $host;
    proxy_set_header Origin $http_origin;
    proxy_buffering off;
    proxy_read_timeout 3600s;
    proxy_send_timeout 3600s;
  }
}
```

Caddy is even shorter — `reverse_proxy unix//run/reverb/reverb.sock` does
all the WebSocket-aware framing for you.

**Path-rewriting gotcha:** if the proxy strips a prefix before forwarding
(e.g. `/reverb/...` → `/...`), Laravel's `REVERB_PATH` must match what the
proxy *forwards*, not what the client *sends* — otherwise HMAC verification
will fail because the signed path won't match.

If you'd rather skip the proxy, reverb-go can terminate TLS itself:

```bash
./reverb --tls-cert ./fullchain.pem --tls-key ./privkey.pem --host 0.0.0.0 --port 8443
```

### 5. Scale horizontally with Redis

Multiple reverb-go nodes behind a load balancer need pub/sub fan-out so an
event published to one node reaches subscribers on every other:

```bash
REVERB_SCALING_ENABLED=true \
REDIS_HOST=redis.internal REDIS_PORT=6379 \
./reverb
```

Wire format (`--pubsub-format`):

- `json` (default) — Go-native envelope. All nodes must be reverb-go.
- `php` — matches Reverb's native PHP-serialize format exactly. Use this
  for mixed clusters during a Laravel-Reverb-to-Go migration.

Both formats are round-trip-tested against `php -r 'unserialize(...)'`.

SIGTERM triggers a graceful drain: every live socket receives `pusher:error`
code 4200 ("reconnect immediately"), waits 500ms for clients to read it,
then disconnects. pusher-js / Echo treat 4200 as auto-reconnect-now, so
rolling restarts are invisible.

### 6. Turn on the audit log

When `--db` is set, every admin mutation (`app.create`, `app.update`,
`app.delete`, `conn.kick`, `conn.terminate`, `login.ok`, `login.fail`) is
persisted to an `audit_log` table with subject, IP, target, and timestamp.
Visible at `/_reverb/audit`. No flag — it auto-enables whenever a DB is
present.

### 7. Container deploy

The repo ships a multi-stage Dockerfile (`golang:1.25-alpine` →
`gcr.io/distroless/static:nonroot`). Final image is **~35MB**, runs as
uid 65532, no shell, no package manager.

```bash
docker build -t reverb-go .
docker run --rm \
  -e REVERB_APP_ID=prod \
  -e REVERB_APP_KEY=$KEY \
  -e REVERB_APP_SECRET=$SECRET \
  -e REVERB_ADMIN_USER=admin \
  -e REVERB_ADMIN_PASSWORD=$ADMIN_PW \
  -e REVERB_SCALING_ENABLED=true \
  -e REDIS_HOST=redis \
  -p 8080:8080 \
  reverb-go
```

CI in `.github/workflows/ci.yml` runs the full test suite against a real
Postgres service container and builds binaries for linux/amd64, linux/arm64,
and darwin/arm64 on every push.

## Admin UI tour

`/_reverb/` (configurable via `--admin-prefix`).

- **Dashboard** — open connections, channels, message rates, uptime;
  auto-refreshes via HTMX every 2s.
- **Apps** — list / create / edit / delete. Config-backed entries (env /
  YAML / Laravel) render read-only; DB-backed entries are mutable.
- **Channels** — every active channel across every app, with subscriber
  counts and type (public / private / presence / cache).
- **Connections** — per-app counts plus a "terminate all of user X's
  sessions" form. Drill into <kbd>View individual sessions</kbd> for a
  per-socket table with origin, idle time, subscribed channels, and a kick
  button per row.
- **Inspector** *(feature flag: `--inspector`)* — live event tap rendered as
  an SSE-streamed table, filterable by channel prefix and event kind. Off by
  default because it adds one channel send per observed event. Kinds:

  | Kind | Meaning |
  | --- | --- |
  | `connect` / `disconnect` | socket lifecycle; `detail` carries the origin / close reason |
  | `subscribe` / `unsubscribe` | successful subscription changes |
  | `subscribe-failed` | rejected subscribe — bad HMAC, bad `channel_data`; reason in `detail` |
  | `client-event` | an accepted inbound `client-*` event |
  | `client-event-blocked` | a client event dropped silently, with the reason why |
  | `broadcast` | an outbound frame delivered to a channel |
  | `rate-limited` | a message dropped (or the socket closed) by the rate limiter |
  | `error` | malformed frame, unknown app key, disallowed origin, connection limit |

  The failure kinds are the point: all of them are silent on the wire, so
  without the tap a client that never receives events looks identical to one
  that was never sent any.

- **Audit** *(automatic when `--db` is set)* — last 200 admin actions with
  subject, action, target, IP, and note.

## Admin JSON API

Everything the UI can do, without forms — at `{admin-prefix}/api`, default
`/_reverb/api`. This is separate from the Pusher-compatible API, which
authenticates per-app with the app's own secret and therefore cannot manage
the app list itself.

```bash
export REVERB_ADMIN_API_TOKEN='a-long-random-string'
B=http://127.0.0.1:8080/_reverb/api
H="Authorization: Bearer $REVERB_ADMIN_API_TOKEN"

curl -s $B/apps -H "$H"
curl -s -X POST $B/apps -H "$H" -d '{"app_id":"shop","key":"sk","secret":"ss"}'
curl -s -X POST $B/apps/shop/rotate-secret -H "$H"
curl -sN $B/events -H "$H"          # live event stream (needs --inspector)
```

| Method | Path | Notes |
| --- | --- | --- |
| GET | `/meta` | auth mode, uptime, feature flags, CSRF token |
| GET / POST | `/apps` | list · create (201) |
| GET / PATCH / DELETE | `/apps/{id}` | fetch · partial update · delete (204) |
| POST | `/apps/{id}/rotate-secret` | issues a new secret |
| GET | `/apps/{id}/channels`, `/apps/{id}/connections` | per-app live state |
| POST | `/apps/{id}/users/{userID}/terminate` | drop a presence user's sockets |
| GET | `/channels`, `/connections` | across all apps |
| POST | `/connections/kick` | body `{"app_id","socket_id"}` |
| GET | `/metrics` | counters plus the per-second ring buffer |
| GET | `/audit` | `?limit=` (default 200, max 1000); 404 without `--db` |
| GET | `/events` | SSE tap stream; only when `--inspector` is set |

Collections come back as `{"data": [...]}`, errors as `{"error": "..."}`, and
empty collections as `[]` rather than `null`. Status codes: 400 malformed JSON
or unknown field · 401 bad auth · 403 missing CSRF · 404 unknown app or
endpoint · 409 read-only or duplicate · 422 validation.

**Authentication.** Either a `Authorization: Bearer $REVERB_ADMIN_API_TOKEN`
header or the admin session cookie. The API answers 401 with JSON rather than
redirecting to the HTML login page. Cookie-authenticated *mutations* also need
an `X-CSRF-Token` header, whose value comes from `GET /meta`; bearer requests
skip CSRF, since a browser will not attach an `Authorization` header
cross-origin. Setting a token gates the API even in open-access mode, where the
HTML UI stays unauthenticated — configuring a token is never a no-op.

**Config-backed apps are read-only.** Apps from `REVERB_APP_*`, YAML, or
`--laravel-config` report `"read_only": true` and reject writes with 409. Only
`"source": "db"` apps are mutable, which means **`--db` is required for the
create/update/delete endpoints to persist** — without it writes land in an
in-memory store and are lost on restart.

**Rotating a secret does not disconnect anyone.** Clients authenticate the
socket with the app *key*, so live connections survive. What breaks at once is
anything that signs with the secret — server-side publishing and
private/presence channel auth — and there is no grace window. Update the
Laravel side's `REVERB_APP_SECRET` as part of the same operation.

The API returns app secrets in plaintext, because wiring up a client is the
whole point. Treat the token as equivalent to full credential access; the
server logs a warning at startup if the admin surface is unauthenticated on a
non-loopback bind.

## MCP server for AI agents

`reverb mcp` speaks the Model Context Protocol over stdio, so an agent can
provision apps and debug a running server directly.

```bash
claude mcp add reverb -- reverb mcp
```

Or by hand, in `.mcp.json` / `claude_desktop_config.json`:

```json
{"mcpServers": {"reverb": {"command": "reverb", "args": ["mcp"],
  "env": {"REVERB_URL": "http://127.0.0.1:8080"}}}}
```

It's a client of the daemon, not the daemon itself — an stdio MCP server is
spawned by the agent while reverb runs separately — so point it at the server
with `REVERB_URL` (default `http://127.0.0.1:8080`), plus
`REVERB_ADMIN_PREFIX`, `REVERB_SERVER_PATH` and `REVERB_ADMIN_API_TOKEN` if
you've changed those. Each has a matching flag.

| Tool | What it's for |
| --- | --- |
| `server_status` | Is reverb up, what version, how many connections |
| `diagnose` | Runs the checks a human would when events aren't arriving, and returns findings worst-first |
| `watch_events` | Listens for a few seconds and returns what happened — including the rejections that are silent on the wire |
| `publish_test_event` | Sends a signed event to prove the server-to-client path |
| `list_apps` / `create_app` / `update_app` / `rotate_app_secret` / `delete_app` | Provisioning and configuration; create, update and rotate return a ready-to-paste `.env` block |
| `list_channels` / `list_connections` | Live state |

`create_app` and `update_app` cover the full app configuration — origins,
ping interval, activity timeout, max message size, connection cap, client-event
policy and rate limiting — and `update_app` changes only the fields you pass.
Apps from env / YAML / `--laravel-config` are visible with `read_only: true`
and refuse writes with a 409; the MCP server never edits config files, so
changing those still means editing the file and restarting.

The tools are deliberately not a 1:1 mirror of the JSON API — an agent can
already curl that. `watch_events` exists because an agent can't usefully hold
an SSE stream open across a turn, and `diagnose` exists because knowing *which*
four checks to run is most of the skill. Both need `--inspector`; without it
they say so rather than returning nothing.

A typical exchange: *"my OrderShipped event isn't reaching the browser"* →
`diagnose` → `1 subscribe-failed event(s) — Connection is unauthorized
(channel private-billing)`, with the fix pointing at the broadcasting auth
route and `REVERB_APP_SECRET`.

## Configuration reference

Three sources, applied in order; later overrides earlier:

1. Defaults
2. YAML (`--config /path/to/config.yaml`)
3. Environment variables
4. CLI flags

### Environment variables

Variable names match Reverb's default `config/reverb.php` where they overlap,
so existing Reverb deployments can drop these straight in.

| Variable | Default | Purpose |
| --- | --- | --- |
| `REVERB_SERVER_HOST` | `0.0.0.0` | Bind host |
| `REVERB_SERVER_PORT` | `8080` | Bind port |
| `REVERB_SERVER_PATH` | (empty) | URL prefix for all routes |
| `REVERB_MAX_REQUEST_SIZE` | `10000` | Max API request body in bytes; over it answers 413 |
| `REVERB_AUTH_TIMESTAMP_GRACE` | `0` (off) | Reject a signed API request older than N seconds. Reverb doesn't check the timestamp, so this is off by default; Pusher's convention is `600` |
| `REVERB_TLS_CERT` / `REVERB_TLS_KEY` | — | Standalone TLS cert + key. `REVERB_SERVER_TLS_CERT` / `_KEY`, the names Laravel for Go uses, are accepted too |
| `REVERB_SOCKET` | — | Unix socket path; mutually exclusive with TLS |
| `REVERB_SOCKET_MODE` | `0600` | Octal file mode for the unix socket |
| `REVERB_APP_ID` / `_KEY` / `_SECRET` | — | Single-app credentials |
| `REVERB_APP_PING_INTERVAL` | `60` | Seconds between server pings |
| `REVERB_APP_ACTIVITY_TIMEOUT` | `30` | Seconds before idle pruning |
| `REVERB_APP_MAX_MESSAGE_SIZE` | `10000` | Per-connection message cap |
| `REVERB_APP_ACCEPT_CLIENT_EVENTS_FROM` | `members` | `all` / `members` / `none` |
| `REVERB_APP_MAX_CONNECTIONS` | unlimited | Cap on concurrent connections for the app |
| `REVERB_APP_ALLOWED_ORIGINS` | `*` | Comma-separated origin patterns |
| `REVERB_APP_RATE_LIMITING_ENABLED` | `false` | Per-connection message rate limit |
| `REVERB_APP_RATE_LIMIT_MAX_ATTEMPTS` | `60` | Messages allowed per window |
| `REVERB_APP_RATE_LIMIT_DECAY_SECONDS` | `60` | Window length in seconds |
| `REVERB_APP_RATE_LIMIT_TERMINATE` | `false` | Close the socket instead of dropping the message |
| `REVERB_DB` | — | DSN for SQLite (`sqlite://...`) or Postgres (`postgres://...`) |
| `REVERB_SCALING_ENABLED` | `false` | Turn on Redis pub/sub fan-out |
| `REVERB_SCALING_CHANNEL` | `reverb` | Redis pub/sub channel name |
| `REDIS_URL` / `REDIS_HOST` / `REDIS_PORT` / `REDIS_USERNAME` / `REDIS_PASSWORD` / `REDIS_DB` | — | Redis connection |
| `REVERB_ADMIN_USER` / `REVERB_ADMIN_PASSWORD` | — | Basic auth for admin UI |
| `REVERB_ADMIN_API_TOKEN` | — | Bearer token for the admin JSON API; gates it even in open mode |
| `REVERB_OIDC_ISSUER` | — | OIDC IdP issuer URL (presence enables OIDC mode) |
| `REVERB_OIDC_CLIENT_ID` / `_CLIENT_SECRET` / `_REDIRECT_URL` | — | OAuth2 client config |
| `REVERB_OIDC_SCOPES` | `openid email profile` | Extra space- or comma-separated scopes |
| `REVERB_OIDC_ALLOWED_EMAILS` | — | Comma-separated exact email allowlist |
| `REVERB_OIDC_ALLOWED_DOMAINS` | — | Comma-separated email-domain allowlist |
| `REVERB_OIDC_ALLOWED_GROUPS` | — | Comma-separated `groups` claim allowlist |

### CLI flags

```
--host <addr>             Bind host (overrides config)
--port <n>                Bind port (overrides config)
--path <prefix>           URL prefix, e.g. /reverb (overrides config)
--config <file>           Path to YAML config
--laravel-config <dir>    Path to Laravel project root; ingests config/reverb.php
--tls-cert <file>         Enable HTTPS/WSS when paired with --tls-key
--tls-key <file>          TLS private key
--socket <path>           Listen on a unix domain socket instead of host:port
--socket-mode <octal>     File mode for the unix socket (default 0600)
--pubsub-format json|php  Redis envelope format (default json)
--db <dsn>                Database DSN for dynamic apps (SQLite or Postgres)
--admin-prefix <prefix>   Admin UI + JSON API URL prefix (default /_reverb)
--admin-disabled          Disable admin UI and JSON API completely
--inspector               Enable the live event inspector (feature flag)
--version                 Print version and exit

Subcommands:
  reverb mcp                Serve MCP over stdio for AI agents (see above)
-v                        Verbose logging
```

### YAML

```bash
./reverb --config /etc/reverb/config.yaml
```

```yaml
server:
  host: 0.0.0.0
  port: 8080
  path: ""
  tls_cert: /etc/letsencrypt/live/reverb.example.com/fullchain.pem
  tls_key:  /etc/letsencrypt/live/reverb.example.com/privkey.pem

scaling:
  enabled: true
  channel: reverb
  host: 127.0.0.1
  port: 6379

apps:
  - app_id: prod
    key:    prod-key
    secret: prod-secret
    ping_interval: 60
    activity_timeout: 30
    allowed_origins:
      - "https://app.example.com"
      - "*.example.com"
    max_message_size: 10000
    accept_client_events_from: members
    rate_limiting:
      enabled: true
      max_attempts: 60
      decay_seconds: 60
      terminate_on_limit: false
```

### Laravel config ingest

If you already have a fully-configured `config/reverb.php` and don't want to
duplicate it, point reverb-go at the project root:

```bash
./reverb --laravel-config /var/www/my-laravel-app
```

It shells out to `php` to read the resolved config. `php` must be on `PATH`.

## Architecture

```
cmd/reverb/                Entry point + CLI flag parsing + lifecycle
internal/apps/             Application + Store interface
    app.go                   Application struct, Manager (static), Merged wrapper
    sqlstore.go              SQLite + Postgres CRUD via DSN dispatch
internal/config/           YAML + env + Laravel `config:show` ingest
internal/pusher/           Pusher wire protocol:
    protocol.go              outbound message formatting
    connection.go            Connection interface + per-app Registry + Drain
    auth.go                  channel HMAC + HTTP signature primitives
    channel.go               public/private/presence/cache subtypes
    channel_manager.go       per-app channel set, channels-for-connection lookup
    handler.go               pusher: + client-* event dispatch
    dispatcher.go            local broadcast fan-out
    ratelimit.go             per-connection token bucket
    metrics.go               in-memory counters + rolling samples
    tap.go                   broadcast observer for the inspector
    pubsub.go                NodePublisher interface (impl in pubsub pkg)
internal/server/           Transport:
    ws.go / wsconn.go        WebSocket upgrade + connection lifecycle
    http.go                  Pusher HTTP API + signature verification
internal/pubsub/           Redis driver:
    redis.go                 subscribe + publish to scaling channel
    codec.go                 json / php codec selection
    phpserialize.go          PHP serialize()/unserialize() for Application
internal/admin/            Built-in operational UI:
    server.go                HTTP handlers (dashboard, apps CRUD, channels, etc.)
    auth.go                  session manager (basic / oidc / open mode) + CSRF
    oidc.go                  OIDC code flow + PKCE + allowlist enforcement
    loginlimit.go            per-IP login rate limiter
    audit.go                 audit_log persistence + retrieval
    templates/               HTML templates (Pico CSS + HTMX)
    static/                  Embedded JS/CSS assets
examples/                  Smoke scripts (see below)
```

## Testing

```bash
go test ./...
```

The suite runs in ~12s with no external dependencies (Redis via `miniredis`,
OIDC tests stand up a fake IdP in-process). Coverage:

- **HMAC parity** with `pusher-php-server` — channel auth, presence channel
  auth (with `channel_data`), and the canonical Pusher HTTP API signature
  example from the docs.
- **PHP `unserialize()` parity** — pipes our serializer output through real
  `php -r 'unserialize(...)'` and asserts every Application property is
  byte-exact. Skipped when `php` isn't on `PATH`.
- **WebSocket end-to-end** — public broadcast, private channel auth
  (good + bad path), presence `member_added` / `member_removed` across two
  clients.
- **TLS** — full subscribe + publish + receive roundtrip over wss/https
  with a self-signed cert.
- **Ping/pong stability** — server emits pings on schedule, keeps responsive
  connections alive, prunes idle ones.
- **Graceful drain** — SIGTERM sends `pusher:error` 4200 before closing.
- **Origin allowlist** — 21 cases covering wildcard subdomains, exact host
  match, scheme-qualified patterns, dev defaults, and the old substring bug.
- **Redis cross-node fan-out** — two reverb-go nodes sharing miniredis;
  events published to one node reach subscribers on the other. Both `json`
  and `php` codecs; covers cross-node terminate.
- **App storage** — SQLite CRUD round-trip + DSN dispatch. Postgres CRUD
  with the same contract when `TEST_POSTGRES_DSN` is set (CI runs this
  against a real Postgres service container).
- **Admin UI** — open-access dashboard, auth-required redirect, basic login
  flow with rate limiting, CSRF enforcement on every POST, app CRUD with
  read-only enforcement on config-backed entries, inspector SSE delivery,
  audit log persistence.
- **Admin JSON API** — bearer and cookie auth (including the rule that an
  empty token never authenticates and a configured one gates open mode),
  CSRF on cookie mutations, app CRUD and secret rotation, PATCH leaving
  unsupplied fields untouched, 409 on config-backed writes with no mutation
  of the underlying entry, JSON 404s, and bearer access to the event stream.
- **Reverb conformance** — behaviours checked against Laravel Reverb itself:
  the 4200/4009/4301/4001/4004 error codes and when each is sent, cache
  channels being public and surviving presence churn, whispers carrying the
  sender's user_id and ignoring a forged one, presence ids keeping their JSON
  type (including one past 2^53), the request-size limit, and that a slow
  connection is dropped rather than stalling a channel.
- **Event tap** — every emitted kind, the reason attached to each silently
  blocked client event, ordering of an inbound client event against the
  broadcast it causes, connection lifecycle and handshake rejections from the
  WebSocket layer, and that a disabled tap records nothing at all.
- **OIDC** — full code flow against an in-process fake IdP: happy path,
  email/domain/group allowlist enforcement, forged ID token rejection,
  invalid-state rejection, missing-allowlist refusal at construction.

```bash
# Optional: run Postgres CRUD against a real DB
TEST_POSTGRES_DSN='postgres://localhost/reverb_test?sslmode=disable' \
  go test ./internal/apps/ -run Postgres -v
```

### Manual smoke scripts

`examples/` exercises the server with the real libraries Laravel uses:

- `examples/pusher-js-smoke/` — Node + `pusher-js@8` connects, subscribes
  to public/private/presence channels, receives broadcasts.
- `examples/pusher-php-publish/` — PHP + `pusher-php-server@7` publishes to
  the running server. This is the literal library Laravel's broadcaster
  uses underneath.
- `examples/end-to-end-test.sh` — composes both: PHP publishes, JS receives.

```bash
go build -o /tmp/reverb ./cmd/reverb
cd examples/pusher-js-smoke && npm install && cd ..
cd pusher-php-publish && composer install && cd ..
./end-to-end-test.sh
# => === END-TO-END OK: PHP publish -> reverb-go -> pusher-js receive ===
```

## License

MIT — see [LICENSE](LICENSE).

## Acknowledgements

Built by reading [laravel/reverb](https://github.com/laravel/reverb), which
is MIT licensed, and deliberately matching its behaviour down to the error
codes and wire strings. Where this server and PHP Reverb disagreed, Reverb
was treated as correct and this one was changed; the handful of remaining
differences are deliberate and explained in the commit that introduced each.

The Pusher protocol it speaks is Pusher's. "Laravel" and "Reverb" are
trademarks of their respective owners and are used here only to describe
what this software is compatible with.
