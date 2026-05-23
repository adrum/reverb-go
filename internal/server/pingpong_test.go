package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/laravel/reverb-go/internal/apps"
	"github.com/laravel/reverb-go/internal/pusher"
)

// newShortPingEnv builds an environment with ping/activity timeouts in
// seconds — the minimum the wire format allows — so the test runs in ~5s.
func newShortPingEnv(t *testing.T) (*testEnv, *apps.Application) {
	t.Helper()
	app := &apps.Application{
		ID: "local", Key: "app-key", Secret: "app-secret",
		PingInterval: 1, ActivityTimeout: 1,
		AllowedOrigins: []string{"*"}, MaxMessageSize: 10000,
		AcceptClientEventsFrom: "members",
	}
	am := apps.NewManager([]*apps.Application{app})
	channels := pusher.NewChannelManager()
	registry := pusher.NewRegistry()
	disp := &pusher.Dispatcher{Channels: channels}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	ws := &WSServer{Apps: am, Handler: pusher.NewHandler(channels), Channels: channels, Registry: registry, Log: log}
	httpAPI := &HTTPServer{Apps: am, Channels: channels, Registry: registry, Dispatcher: disp, Log: log}

	mux := http.NewServeMux()
	mux.Handle("/app/", ws.HTTPHandler())
	mux.Handle("/apps/", httpAPI.Mux())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &testEnv{t: t, app: app, server: srv, channels: channels, registry: registry, disp: disp}, app
}

// TestPingPong_ServerSendsPing verifies that with PingInterval=1s, a client
// that stays connected receives `pusher:ping` from the server within the
// expected window.
func TestPingPong_ServerSendsPing(t *testing.T) {
	env, _ := newShortPingEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	c := env.dial(ctx)
	defer c.close()
	c.recvUntil("pusher:connection_established", 2*time.Second)
	c.recvUntil("pusher:ping", 2500*time.Millisecond)
}

// TestPingPong_ClientKeepsAlive: client responds to pings with `pusher:pong`
// and stays connected across multiple ping cycles. The connection must remain
// open for at least 3 ping intervals (3s).
func TestPingPong_ClientKeepsAlive(t *testing.T) {
	env, _ := newShortPingEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	c := env.dial(ctx)
	defer c.close()
	c.recvUntil("pusher:connection_established", 2*time.Second)

	pingsSeen := 0
	deadline := time.Now().Add(3500 * time.Millisecond)
	for time.Now().Before(deadline) && pingsSeen < 3 {
		c.recvUntil("pusher:ping", 2*time.Second)
		c.send(`{"event":"pusher:pong","data":"{}"}`)
		pingsSeen++
	}
	if pingsSeen < 3 {
		t.Fatalf("only saw %d pings in 3.5s; expected >=3", pingsSeen)
	}

	// Connection must still be usable — subscribe and verify success.
	c.send(`{"event":"pusher:subscribe","data":{"channel":"public-room"}}`)
	c.recvUntil("pusher_internal:subscription_succeeded", 2*time.Second)
}

// TestPingPong_IdleConnectionPruned: a connection that goes silent past
// pingInterval+ActivityTimeout is closed by the server. We detect this by
// the next Read returning a close/EOF error.
func TestPingPong_IdleConnectionPruned(t *testing.T) {
	env, _ := newShortPingEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	wsURL, _ := url.Parse(env.server.URL)
	wsURL.Scheme = "ws"
	wsURL.Path = "/app/" + env.app.Key
	conn, _, err := websocket.Dial(ctx, wsURL.String(), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	// Read until the server gives up. With ping=1s + timeout=1s, plus the
	// 1-second polling tick, total worst case ≈ 3-4s before close.
	closed := false
	deadline := time.Now().Add(5500 * time.Millisecond)
	for time.Now().Before(deadline) {
		readCtx, readCancel := context.WithDeadline(ctx, deadline)
		_, _, err := conn.Read(readCtx)
		readCancel()
		if err != nil {
			// websocket.CloseError or io.EOF or context — any non-nil after
			// the timeout window means the server closed us.
			var ce websocket.CloseError
			if errors.As(err, &ce) || errors.Is(err, io.EOF) {
				closed = true
				break
			}
			// context deadline (we didn't reach the close window) → keep going
			if errors.Is(err, context.DeadlineExceeded) {
				break
			}
			closed = true
			break
		}
	}
	if !closed {
		t.Fatalf("server did not prune idle connection within 5.5s")
	}
}
