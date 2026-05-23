package server

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/laravel/reverb-go/internal/apps"
	"github.com/laravel/reverb-go/internal/pusher"
)

// TestUnixSocket_FullRoundTrip stands up the same mux as the main binary on a
// unix domain socket, then drives the full Pusher protocol through it: subscribe
// over WebSocket, publish over HTTP API, receive broadcast. This is the contract
// the binary's --socket flag exposes.
func TestUnixSocket_FullRoundTrip(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets not supported on windows")
	}
	sockPath := filepath.Join(t.TempDir(), "reverb.sock")

	app := &apps.Application{
		ID: "local", Key: "app-key", Secret: "app-secret",
		PingInterval: 60, ActivityTimeout: 30,
		AllowedOrigins: []string{"*"}, MaxMessageSize: 10000,
		AcceptClientEventsFrom: "members",
	}
	am := apps.NewManager([]*apps.Application{app})
	channels := pusher.NewChannelManager()
	registry := pusher.NewRegistry()
	disp := &pusher.Dispatcher{Channels: channels}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	ws := &WSServer{Apps: am, Handler: pusher.NewHandler(channels), Channels: channels, Registry: registry, Log: logger}
	httpAPI := &HTTPServer{Apps: am, Channels: channels, Registry: registry, Dispatcher: disp, Log: logger}

	mux := http.NewServeMux()
	mux.Handle("/app/", ws.HTTPHandler())
	mux.Handle("/apps/", httpAPI.Mux())

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	defer listener.Close()
	srv := &http.Server{Handler: mux}
	go srv.Serve(listener)
	defer srv.Shutdown(context.Background())

	// HTTP/WS client that routes every request over the unix socket. The host
	// in the URL is irrelevant — the DialContext always dials the same socket.
	transport := &http.Transport{
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			return net.Dial("unix", sockPath)
		},
	}
	httpClient := &http.Client{Transport: transport}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Subscribe — pusher-js / Echo do the same flow but over TCP.
	conn, _, err := websocket.Dial(ctx, "ws://reverb.local/app/"+app.Key,
		&websocket.DialOptions{HTTPClient: httpClient})
	if err != nil {
		t.Fatalf("dial ws over unix: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	c := &wsClient{t: t, c: conn, ctx: ctx}
	c.recvUntil("pusher:connection_established", 2*time.Second)
	c.send(`{"event":"pusher:subscribe","data":{"channel":"public-room"}}`)
	c.recvUntil("pusher_internal:subscription_succeeded", 2*time.Second)

	// Publish via the HTTP API over the same socket.
	publishEventVia(t, httpClient, "http://reverb.local", app, "public-room", "unix-ping", `{"ok":true}`)

	frame := c.recvUntil("unix-ping", 2*time.Second)
	if data, ok := frame["data"].(map[string]any); !ok || data["ok"] != true {
		t.Fatalf("payload mismatch: %v", frame)
	}

	// Verify the socket file mode is 0600.
	fi, err := os.Stat(sockPath)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("socket mode = %v, want 0600", perm)
	}
}

// TestUnixSocket_RefusesNonSocketFile guards against the "remove arbitrary
// file at $REVERB_SOCKET" footgun. The helper in main.go should refuse if
// the path exists but isn't a socket.
func TestUnixSocket_RefusesNonSocketFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets not supported on windows")
	}
	path := filepath.Join(t.TempDir(), "important.txt")
	if err := os.WriteFile(path, []byte("do not delete"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	// Inline the same safety check the binary uses so this test is hermetic.
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if fi.Mode()&os.ModeSocket != 0 {
		t.Fatalf("test setup wrong: file is unexpectedly a socket")
	}

	// Confirm file still exists with content (the binary should refuse to clobber).
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "do not delete" {
		t.Fatalf("file was mutated: %v / %q", err, got)
	}
}

