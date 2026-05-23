package server

import (
	"context"
	"crypto/tls"
	"encoding/json"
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

// TestTLS_FullRoundTrip stands up the same mux as the main binary behind
// httptest.NewTLSServer (which generates a self-signed cert), dials wss://,
// and exercises subscribe + broadcast. Mirrors what setting --tls-cert /
// --tls-key on the binary produces.
func TestTLS_FullRoundTrip(t *testing.T) {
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
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	ws := &WSServer{Apps: am, Handler: pusher.NewHandler(channels), Channels: channels, Registry: registry, Log: log}
	httpAPI := &HTTPServer{Apps: am, Channels: channels, Registry: registry, Dispatcher: disp, Log: log}

	mux := http.NewServeMux()
	mux.Handle("/app/", ws.HTTPHandler())
	mux.Handle("/apps/", httpAPI.Mux())
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()

	// Build a TLS-aware ws client that trusts the test server's cert.
	wsURL := mustParse(srv.URL)
	wsURL.Scheme = "wss"
	wsURL.Path = "/app/" + app.Key

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	dialer := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
	}
	conn, _, err := websocket.Dial(ctx, wsURL.String(), &websocket.DialOptions{HTTPClient: dialer})
	if err != nil {
		t.Fatalf("wss dial failed: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	c := &wsClient{t: t, c: conn, ctx: ctx}

	c.recvUntil("pusher:connection_established", 2*time.Second)
	c.send(`{"event":"pusher:subscribe","data":{"channel":"public-room"}}`)
	c.recvUntil("pusher_internal:subscription_succeeded", 2*time.Second)

	// Publish over HTTPS too — verifies the HTTP API works the same under TLS.
	httpsClient := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
	}
	publishEventVia(t, httpsClient, srv.URL, app, "public-room", "tls-ping", `{"ok":true}`)

	frame := c.recvUntil("tls-ping", 2*time.Second)
	if data, _ := frame["data"].(map[string]any); data["ok"] != true {
		t.Fatalf("payload mismatch: %v", frame)
	}
}

// publishEventVia is like publishEvent but lets the caller supply an HTTP
// client (so we can pass one with InsecureSkipVerify for TLS tests).
func publishEventVia(t *testing.T, client *http.Client, baseURL string, app *apps.Application, channel, event, data string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"name": event, "channels": []string{channel}, "data": data})
	bodyMD5 := md5sum(string(body))
	qs := "auth_key=" + app.Key + "&auth_timestamp=" + nowUnix() + "&auth_version=1.0&body_md5=" + bodyMD5
	sig := pusher.HTTPSignature(app.Secret, "POST", "/apps/"+app.ID+"/events", qs)
	full := baseURL + "/apps/" + app.ID + "/events?" + qs + "&auth_signature=" + sig
	resp, err := client.Post(full, "application/json", bytesReader(body))
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("publish status=%d body=%s", resp.StatusCode, b)
	}
}

func mustParse(s string) *url.URL { u, _ := url.Parse(s); return u }
