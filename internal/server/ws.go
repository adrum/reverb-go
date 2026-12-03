package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/laravel/reverb-go/internal/apps"
	"github.com/laravel/reverb-go/internal/pusher"
)

// WSServer accepts WebSocket connections at `/app/{key}` and dispatches Pusher
// protocol messages.
type WSServer struct {
	Apps     apps.Store
	Handler  *pusher.Handler
	Channels *pusher.ChannelManager
	Registry *pusher.Registry
	Metrics  *pusher.Metrics // optional
	Tap      *pusher.Tap     // optional; nil-safe, no-ops when disabled
	Path     string          // optional URL prefix (matches Reverb's path config)
	Log      *slog.Logger
}

// HTTPHandler returns the http.Handler that performs WebSocket upgrades on
// the `/app/{key}` route. It strips s.Path from incoming request paths.
func (s *WSServer) HTTPHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := stripPrefix(r.URL.Path, s.Path)
		if !strings.HasPrefix(path, "/app/") {
			http.NotFound(w, r)
			return
		}
		key := strings.TrimPrefix(path, "/app/")
		if i := strings.Index(key, "/"); i >= 0 {
			key = key[:i]
		}
		// Reverb refuses a handshake inside the Pusher protocol rather than
		// at the HTTP layer: it completes the upgrade, sends a pusher:error
		// carrying the reason, and closes. The code is load-bearing — a
		// pusher-js client stops retrying on 40xx — so answering an HTTP
		// status instead left a client hammering a server that was full or
		// misconfigured, with nothing in the console to say why.
		app, err := s.Apps.FindByKey(key)
		if err != nil {
			s.rejectHandshake(w, r, "", 4001, "Application does not exist",
				"rejected: unknown app key "+key)
			return
		}
		origin := r.Header.Get("Origin")
		if !originAllowed(origin, app.AllowedOrigins) {
			s.rejectHandshake(w, r, app.ID, 4009, "Origin not allowed",
				"rejected: origin not allowed: "+origin)
			return
		}
		if app.HasMaxConnectionLimit() && s.Registry.Count(app.ID) >= *app.MaxConnections {
			s.rejectHandshake(w, r, app.ID, 4004, "Application is over connection quota",
				fmt.Sprintf("rejected: connection limit of %d reached", *app.MaxConnections))
			return
		}

		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true, // origin already validated above
		})
		if err != nil {
			s.Log.Warn("ws accept failed", "err", err)
			return
		}
		s.serve(r.Context(), ws, app, origin)
	})
}

// rejectHandshake completes the upgrade only to refuse it, the way Reverb
// does: one pusher:error frame, then a close. Falls back to an HTTP status
// when the upgrade itself can't be completed — a non-WebSocket request, say —
// since there's no socket to explain anything over.
func (s *WSServer) rejectHandshake(w http.ResponseWriter, r *http.Request, appID string, code int, message, reason string) {
	s.Tap.Emit(pusher.TapEvent{Kind: pusher.TapError, AppID: appID, Detail: reason})

	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		http.Error(w, message, http.StatusBadRequest)
		return
	}
	defer ws.CloseNow() //nolint:errcheck // the client is being refused either way

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	frame := fmt.Sprintf(`{"event":"pusher:error","data":"{\"code\":%d,\"message\":\"%s\"}"}`, code, message)
	if err := ws.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
		return
	}
	_ = ws.Close(websocket.StatusNormalClosure, "")
}

func (s *WSServer) serve(ctx context.Context, ws *websocket.Conn, app *apps.Application, origin string) {
	conn := newWSConnection(ctx, ws, app, origin, s.Metrics, s.Log)
	s.Registry.Add(conn)
	s.Tap.Emit(pusher.TapEvent{
		Kind: pusher.TapConnect, AppID: app.ID, SocketID: conn.ID(), Detail: origin,
	})

	// Written only by this goroutine (the read loop reports its own reasons via
	// the tap), so the deferred read below needs no synchronisation.
	closeReason := "client closed connection"
	defer func() {
		// Emitted first, before the teardown it describes. conn.Disconnect()
		// blocks on the close handshake — up to five seconds when the peer has
		// stopped reading — and Emit stamps its own timestamp, so tapping after
		// the close would report the disconnect both late and at the wrong time.
		// It also puts the cause ahead of its effects: the presence
		// member_removed frames below are a consequence of this disconnect.
		s.Tap.Emit(pusher.TapEvent{
			Kind: pusher.TapDisconnect, AppID: app.ID, SocketID: conn.ID(), Detail: closeReason,
		})
		broadcasts := s.Channels.UnsubscribeAll(app.ID, conn)
		for _, b := range broadcasts {
			b.Channel.BroadcastInternal(b.Message, b.Except)
		}
		s.Registry.Remove(conn)
		conn.Disconnect()
	}()

	s.Handler.Acknowledge(conn)

	// Per-app limits.
	if app.MaxMessageSize > 0 {
		ws.SetReadLimit(int64(app.MaxMessageSize))
	}

	// Activity timeout / ping loop. Reverb sends a `pusher:ping` and expects
	// a `pusher:pong` (or any message) within `activity_timeout` seconds.
	pingInterval := time.Duration(app.PingInterval) * time.Second
	if pingInterval <= 0 {
		pingInterval = 60 * time.Second
	}
	timeout := time.Duration(app.ActivityTimeout) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	pingTicker := time.NewTicker(pingInterval)
	defer pingTicker.Stop()

	// Poll for idle connections on a dedicated ticker rather than a time.After
	// recreated inside the select. When the poll period equals pingInterval the
	// two timers fire together and select picks between them 50/50, starving the
	// idle check and delaying pruning unpredictably. Polling at a fraction of
	// pingInterval (capped at 1s) keeps detection prompt and deterministic.
	idlePoll := pingInterval / 4
	if idlePoll > time.Second {
		idlePoll = time.Second
	}
	if idlePoll < 50*time.Millisecond {
		idlePoll = 50 * time.Millisecond
	}
	idleTicker := time.NewTicker(idlePoll)
	defer idleTicker.Stop()

	rl := pusher.NewRateLimitedConnection(conn)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			_, data, err := ws.Read(conn.ctx)
			if err != nil {
				return
			}
			conn.Touch()
			if s.Metrics != nil {
				s.Metrics.MessageReceived()
			}
			if allowed, terminate := rl.Check(); !allowed {
				detail := "message dropped"
				if terminate {
					detail = "connection terminated"
				}
				s.Tap.Emit(pusher.TapEvent{
					Kind: pusher.TapRateLimited, AppID: app.ID, SocketID: conn.ID(),
					Message: string(data), Detail: detail,
				})
				conn.Send(`{"event":"pusher:error","data":"{\"code\":4301,\"message\":\"Rate limit exceeded\"}"}`)
				if terminate {
					return
				}
				continue
			}
			s.Handler.Handle(conn, data)
		}
	}()

	for {
		select {
		case <-done:
			return
		case <-pingTicker.C:
			conn.Send(`{"event":"pusher:ping","data":"{}"}`)
		case <-idleTicker.C:
			if time.Since(conn.LastSeen()) > pingInterval+timeout {
				s.Log.Debug("connection idle, closing", "socket", conn.ID())
				closeReason = fmt.Sprintf("idle: no activity for %s", (pingInterval + timeout).String())
				return
			}
		}
	}
}

func stripPrefix(path, prefix string) string {
	if prefix == "" {
		return path
	}
	prefix = "/" + strings.Trim(prefix, "/")
	if strings.HasPrefix(path, prefix) {
		return path[len(prefix):]
	}
	return path
}

// localDevOrigins are the hostnames a Valet/Herd-style local-dev tool should
// trust by default: any *.test, *.localhost, and the loopback addresses.
// Applied only when an app has no explicit AllowedOrigins set.
var localDevOrigins = []string{
	"*.test", "*.localhost",
	"localhost", "127.0.0.1", "[::1]",
}

// originAllowed enforces the per-app origin allowlist with proper wildcard
// semantics. Patterns:
//
//	"*"                  — match anything (use sparingly in production)
//	"example.com"        — exact host match (no substring matching)
//	"*.example.com"      — match foo.example.com and any deeper subdomain
//	"https://example.com" — full-origin match (scheme + host)
//
// When `allowed` is empty, the local-dev defaults apply. Non-browser clients
// that omit Origin entirely are always allowed (Pusher CLI clients, server
// libraries, curl).
func originAllowed(origin string, allowed []string) bool {
	if origin == "" {
		return true
	}
	if len(allowed) == 0 {
		allowed = localDevOrigins
	}
	host := hostFromOrigin(origin)
	for _, a := range allowed {
		if matchOrigin(a, origin, host) {
			return true
		}
	}
	return false
}

func matchOrigin(pattern, origin, host string) bool {
	if pattern == "*" {
		return true
	}
	// Full-origin pattern with scheme.
	if strings.Contains(pattern, "://") {
		return strings.EqualFold(pattern, origin)
	}
	// Wildcard subdomain pattern.
	if strings.HasPrefix(pattern, "*.") {
		suffix := pattern[1:] // ".example.com"
		// foo.example.com matches; "example.com" alone does NOT (per CORS norms,
		// *.example.com means a non-empty subdomain).
		return len(host) > len(suffix) && strings.HasSuffix(strings.ToLower(host), strings.ToLower(suffix))
	}
	// Bare host pattern — exact match only (no substring).
	return strings.EqualFold(pattern, host)
}

// hostFromOrigin strips scheme + port from an Origin header value, returning
// just the hostname (lowercased). "https://Foo.Test:8443" → "foo.test".
func hostFromOrigin(origin string) string {
	s := origin
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	// Strip path if any (Origin shouldn't have one, but be defensive).
	if i := strings.IndexByte(s, '/'); i >= 0 {
		s = s[:i]
	}
	// Handle bracketed IPv6: [::1]:8080
	if strings.HasPrefix(s, "[") {
		if end := strings.IndexByte(s, ']'); end >= 0 {
			return strings.ToLower(s[:end+1])
		}
	}
	if i := strings.LastIndexByte(s, ':'); i >= 0 {
		s = s[:i]
	}
	return strings.ToLower(s)
}
