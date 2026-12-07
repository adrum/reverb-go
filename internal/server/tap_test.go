package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/adrum/reverb-go/internal/apps"
	"github.com/adrum/reverb-go/internal/pusher"
	"github.com/coder/websocket"
)

// The handler-side tap kinds are covered in internal/pusher. These cover the
// ones only the WebSocket server can emit: connection lifecycle, rate
// limiting, and the handshake rejections that happen before the Pusher
// protocol is ever reached.

type tapEnv struct {
	t        *testing.T
	app      *apps.Application
	server   *httptest.Server
	tap      *pusher.Tap
	channels *pusher.ChannelManager
	registry *pusher.Registry
}

func newTapEnv(t *testing.T, app *apps.Application) *tapEnv {
	return newTapEnvWith(t, app, nil)
}

// newTapEnvWith lets a test wrap the listener — used to shrink socket buffers
// so a peer that stops reading backs the server up predictably instead of
// depending on however much the kernel happens to buffer.
func newTapEnvWith(t *testing.T, app *apps.Application, wrap func(net.Listener) net.Listener) *tapEnv {
	t.Helper()
	am := apps.NewManager([]*apps.Application{app})
	tap := pusher.NewTap(64)
	tap.SetEnabled(true)
	channels := pusher.NewChannelManager()
	channels.Tap = tap
	registry := pusher.NewRegistry()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	ws := &WSServer{
		Apps: am, Handler: pusher.NewHandler(channels),
		Channels: channels, Registry: registry, Tap: tap, Log: log,
	}
	mux := http.NewServeMux()
	mux.Handle("/app/", ws.HTTPHandler())
	srv := httptest.NewUnstartedServer(mux)
	if wrap != nil {
		srv.Listener = wrap(srv.Listener)
	}
	srv.Start()
	t.Cleanup(srv.Close)

	return &tapEnv{t: t, app: app, server: srv, tap: tap, channels: channels, registry: registry}
}

func tapTestApp() *apps.Application {
	return &apps.Application{
		ID: "local", Key: "app-key", Secret: "app-secret",
		PingInterval: 60, ActivityTimeout: 30,
		AllowedOrigins: []string{"*"}, MaxMessageSize: 10000,
		AcceptClientEventsFrom: "members",
	}
}

func (e *tapEnv) dialTap(ctx context.Context, origin string) (*websocket.Conn, error) {
	u, _ := url.Parse(e.server.URL)
	u.Scheme = "ws"
	u.Path = "/app/" + e.app.Key
	opts := &websocket.DialOptions{}
	if origin != "" {
		opts.HTTPHeader = http.Header{"Origin": []string{origin}}
	}
	c, _, err := websocket.Dial(ctx, u.String(), opts)
	return c, err
}

// waitForKind polls the tap ring until an event of the given kind shows up.
// Emission happens on the server's goroutine, so it can lag the client call
// that triggered it.
func (e *tapEnv) waitForKind(kind pusher.TapKind, timeout time.Duration) (pusher.TapEvent, bool) {
	e.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		for _, ev := range e.tap.Recent() {
			if ev.Kind == kind {
				return ev, true
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	return pusher.TapEvent{}, false
}

func (e *tapEnv) kindsSeen() []pusher.TapKind {
	out := []pusher.TapKind{}
	for _, ev := range e.tap.Recent() {
		out = append(out, ev.Kind)
	}
	return out
}

func TestTap_ConnectAndDisconnect(t *testing.T) {
	env := newTapEnv(t, tapTestApp())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c, err := env.dialTap(ctx, "https://app.test")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	connect, ok := env.waitForKind(pusher.TapConnect, 2*time.Second)
	if !ok {
		t.Fatalf("no connect event; saw %v", env.kindsSeen())
	}
	if connect.AppID != "local" || connect.SocketID == "" {
		t.Fatalf("connect event missing identity: %+v", connect)
	}
	if connect.Detail != "https://app.test" {
		t.Fatalf("connect detail = %q, want the origin", connect.Detail)
	}

	_ = c.Close(websocket.StatusNormalClosure, "")

	disconnect, ok := env.waitForKind(pusher.TapDisconnect, 2*time.Second)
	if !ok {
		t.Fatalf("no disconnect event; saw %v", env.kindsSeen())
	}
	if disconnect.SocketID != connect.SocketID {
		t.Fatalf("disconnect socket %q != connect socket %q", disconnect.SocketID, connect.SocketID)
	}
	if disconnect.Detail == "" {
		t.Fatal("disconnect carried no close reason")
	}
}

func TestTap_HandshakeRejections(t *testing.T) {
	t.Run("unknown app key", func(t *testing.T) {
		env := newTapEnv(t, tapTestApp())
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		u, _ := url.Parse(env.server.URL)
		u.Scheme = "ws"
		u.Path = "/app/not-a-real-key"
		c, _, err := websocket.Dial(ctx, u.String(), nil)
		if err != nil {
			t.Fatalf("the upgrade must complete so the refusal can be explained: %v", err)
		}
		defer c.CloseNow()
		assertPusherError(t, ctx, c, 4001, "Application does not exist")

		ev, ok := env.waitForKind(pusher.TapError, 2*time.Second)
		if !ok {
			t.Fatalf("no error event; saw %v", env.kindsSeen())
		}
		if !strings.Contains(ev.Detail, "unknown app key") {
			t.Fatalf("detail = %q", ev.Detail)
		}
	})

	t.Run("disallowed origin", func(t *testing.T) {
		app := tapTestApp()
		app.AllowedOrigins = []string{"https://allowed.test"}
		env := newTapEnv(t, app)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		c, err := env.dialTap(ctx, "https://evil.test")
		if err != nil {
			t.Fatalf("the upgrade must complete so the refusal can be explained: %v", err)
		}
		defer c.CloseNow()
		assertPusherError(t, ctx, c, 4009, "Origin not allowed")

		ev, ok := env.waitForKind(pusher.TapError, 2*time.Second)
		if !ok {
			t.Fatalf("no error event; saw %v", env.kindsSeen())
		}
		if !strings.Contains(ev.Detail, "origin not allowed") || !strings.Contains(ev.Detail, "evil.test") {
			t.Fatalf("detail = %q, want it to name the rejected origin", ev.Detail)
		}
		if ev.AppID != "local" {
			t.Fatalf("app_id = %q, want the app whose policy rejected the origin", ev.AppID)
		}
	})

	t.Run("connection limit", func(t *testing.T) {
		app := tapTestApp()
		limit := 1
		app.MaxConnections = &limit
		env := newTapEnv(t, app)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		first, err := env.dialTap(ctx, "")
		if err != nil {
			t.Fatalf("first dial: %v", err)
		}
		defer first.Close(websocket.StatusNormalClosure, "")
		if _, ok := env.waitForKind(pusher.TapConnect, 2*time.Second); !ok {
			t.Fatal("first connection never registered")
		}

		over, err := env.dialTap(ctx, "")
		if err != nil {
			t.Fatalf("the upgrade must complete so the refusal can be explained: %v", err)
		}
		defer over.CloseNow()
		assertPusherError(t, ctx, over, 4004, "Application is over connection quota")

		ev, ok := env.waitForKind(pusher.TapError, 2*time.Second)
		if !ok {
			t.Fatalf("no error event; saw %v", env.kindsSeen())
		}
		if !strings.Contains(ev.Detail, "connection limit") {
			t.Fatalf("detail = %q", ev.Detail)
		}
	})
}

func TestTap_RateLimited(t *testing.T) {
	app := tapTestApp()
	app.RateLimiting = &apps.RateLimiting{
		Enabled: true, MaxAttempts: 1, DecaySeconds: 60, TerminateOnLimit: false,
	}
	env := newTapEnv(t, app)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c, err := env.dialTap(ctx, "")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close(websocket.StatusNormalClosure, "")

	// First message consumes the single allowed attempt; the second trips it.
	for range 2 {
		if err := c.Write(ctx, websocket.MessageText, []byte(`{"event":"pusher:ping"}`)); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	ev, ok := env.waitForKind(pusher.TapRateLimited, 2*time.Second)
	if !ok {
		t.Fatalf("no rate-limited event; saw %v", env.kindsSeen())
	}
	if ev.SocketID == "" {
		t.Fatalf("rate-limited event has no socket id: %+v", ev)
	}
	if ev.Detail != "message dropped" {
		t.Fatalf("detail = %q, want %q (TerminateOnLimit is false)", ev.Detail, "message dropped")
	}
}

func TestTap_TerminateOnLimitReportsTermination(t *testing.T) {
	app := tapTestApp()
	app.RateLimiting = &apps.RateLimiting{
		Enabled: true, MaxAttempts: 1, DecaySeconds: 60, TerminateOnLimit: true,
	}
	env := newTapEnv(t, app)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c, err := env.dialTap(ctx, "")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close(websocket.StatusNormalClosure, "")

	for range 2 {
		if err := c.Write(ctx, websocket.MessageText, []byte(`{"event":"pusher:ping"}`)); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	ev, ok := env.waitForKind(pusher.TapRateLimited, 2*time.Second)
	if !ok {
		t.Fatalf("no rate-limited event; saw %v", env.kindsSeen())
	}
	if ev.Detail != "connection terminated" {
		t.Fatalf("detail = %q, want %q", ev.Detail, "connection terminated")
	}
	// Tripping the limit with terminate on should also close the socket.
	if _, ok := env.waitForKind(pusher.TapDisconnect, 2*time.Second); !ok {
		t.Fatalf("terminated connection never emitted disconnect; saw %v", env.kindsSeen())
	}
}

// The tap must stay silent when the feature flag is off — it sits on the
// broadcast hot path.
func TestTap_DisabledEmitsNothingFromWS(t *testing.T) {
	env := newTapEnv(t, tapTestApp())
	env.tap.SetEnabled(false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c, err := env.dialTap(ctx, "")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	_ = c.Close(websocket.StatusNormalClosure, "")
	time.Sleep(200 * time.Millisecond)

	if got := env.tap.Recent(); len(got) != 0 {
		t.Fatalf("disabled tap recorded %d events: %v", len(got), env.kindsSeen())
	}
}

// assertPusherError reads one frame and checks it is the expected refusal.
// Reverb refuses a handshake inside the protocol rather than with an HTTP
// status, because the code tells a pusher-js client whether to retry.
func assertPusherError(t *testing.T, ctx context.Context, c *websocket.Conn, wantCode int, wantMessage string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	_, raw, err := c.Read(ctx)
	if err != nil {
		t.Fatalf("reading the refusal: %v", err)
	}
	var frame struct {
		Event string `json:"event"`
		Data  string `json:"data"`
	}
	if err := json.Unmarshal(raw, &frame); err != nil {
		t.Fatalf("refusal is not JSON (%s): %v", raw, err)
	}
	if frame.Event != "pusher:error" {
		t.Fatalf("event = %q, want pusher:error", frame.Event)
	}
	var data struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(frame.Data), &data); err != nil {
		t.Fatalf("refusal data is not JSON (%s): %v", frame.Data, err)
	}
	if data.Code != wantCode || data.Message != wantMessage {
		t.Fatalf("got %d %q, want %d %q", data.Code, data.Message, wantCode, wantMessage)
	}
}
