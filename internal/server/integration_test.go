package server

import (
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/laravel/reverb-go/internal/apps"
	"github.com/laravel/reverb-go/internal/pusher"
)

// testEnv wires a real WSServer + HTTPServer behind an httptest.Server so we
// can exercise the full Pusher protocol with a real WebSocket client. Bypasses
// the cmd/reverb glue but uses the same internal types end-to-end.
type testEnv struct {
	t        *testing.T
	app      *apps.Application
	server   *httptest.Server
	channels *pusher.ChannelManager
	registry *pusher.Registry
	disp     *pusher.Dispatcher
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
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

	ws := &WSServer{
		Apps: am, Handler: pusher.NewHandler(channels),
		Channels: channels, Registry: registry, Log: log,
	}
	httpAPI := &HTTPServer{
		Apps: am, Channels: channels, Registry: registry,
		Dispatcher: disp, Log: log,
	}

	mux := http.NewServeMux()
	mux.Handle("/app/", ws.HTTPHandler())
	mux.Handle("/apps/", httpAPI.Mux())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return &testEnv{t: t, app: app, server: srv, channels: channels, registry: registry, disp: disp}
}

func (e *testEnv) wsURL() string {
	u, _ := url.Parse(e.server.URL)
	u.Scheme = "ws"
	u.Path = "/app/" + e.app.Key
	return u.String()
}

func (e *testEnv) dial(ctx context.Context) *wsClient {
	c, _, err := websocket.Dial(ctx, e.wsURL(), nil)
	if err != nil {
		e.t.Fatalf("dial: %v", err)
	}
	return &wsClient{t: e.t, c: c, ctx: ctx}
}

// wsClient is a thin convenience wrapper over coder/websocket for tests.
type wsClient struct {
	t   *testing.T
	c   *websocket.Conn
	ctx context.Context
}

func (w *wsClient) send(payload string) {
	w.t.Helper()
	if err := w.c.Write(w.ctx, websocket.MessageText, []byte(payload)); err != nil {
		w.t.Fatalf("write: %v", err)
	}
}

// recvUntil reads frames until a message with the given event name arrives, or
// the deadline trips. Returns the matched frame as a decoded map. Pusher's
// `data` is double-encoded — we decode it transparently when string-valued.
func (w *wsClient) recvUntil(event string, timeout time.Duration) map[string]any {
	w.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithDeadline(w.ctx, deadline)
		_, raw, err := w.c.Read(ctx)
		cancel()
		if err != nil {
			w.t.Fatalf("read: %v", err)
		}
		var msg map[string]any
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		if msg["event"] == event {
			if s, ok := msg["data"].(string); ok && s != "" {
				var inner any
				if json.Unmarshal([]byte(s), &inner) == nil {
					msg["data"] = inner
				}
			}
			return msg
		}
	}
	w.t.Fatalf("did not receive event %q within %s", event, timeout)
	return nil
}

func (w *wsClient) close() {
	_ = w.c.Close(websocket.StatusNormalClosure, "")
}

// --- tests ---------------------------------------------------------------

func TestIntegration_ConnectionEstablished(t *testing.T) {
	env := newTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := env.dial(ctx)
	defer c.close()

	hello := c.recvUntil("pusher:connection_established", 2*time.Second)
	data := hello["data"].(map[string]any)
	if data["socket_id"] == nil {
		t.Fatalf("connection_established missing socket_id: %v", hello)
	}
	if at, _ := data["activity_timeout"].(float64); int(at) != env.app.ActivityTimeout {
		t.Fatalf("activity_timeout = %v, want %d", data["activity_timeout"], env.app.ActivityTimeout)
	}
}

func TestIntegration_PublicSubscribeAndBroadcast(t *testing.T) {
	env := newTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c := env.dial(ctx)
	defer c.close()
	c.recvUntil("pusher:connection_established", 2*time.Second)

	c.send(`{"event":"pusher:subscribe","data":{"channel":"public-room"}}`)
	c.recvUntil("pusher_internal:subscription_succeeded", 2*time.Second)

	// Publish an event via the HTTP API (signed exactly as pusher-php-server would).
	publishEvent(t, env, "public-room", "new-message", `{"text":"hello"}`)

	frame := c.recvUntil("new-message", 2*time.Second)
	if frame["channel"] != "public-room" {
		t.Fatalf("wrong channel in frame: %v", frame)
	}
	data := frame["data"].(map[string]any)
	if data["text"] != "hello" {
		t.Fatalf("payload mismatch: %v", data)
	}
}

func TestIntegration_PrivateChannel_AuthAndBroadcast(t *testing.T) {
	env := newTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c := env.dial(ctx)
	defer c.close()
	hello := c.recvUntil("pusher:connection_established", 2*time.Second)
	socketID := hello["data"].(map[string]any)["socket_id"].(string)

	// Compute the channel auth the same way Laravel's BroadcastController does.
	authSig := channelHMAC(env.app.Secret, socketID+":private-room", "")
	auth := env.app.Key + ":" + authSig

	subMsg, _ := json.Marshal(map[string]any{
		"event": "pusher:subscribe",
		"data":  map[string]any{"channel": "private-room", "auth": auth},
	})
	c.send(string(subMsg))
	c.recvUntil("pusher_internal:subscription_succeeded", 2*time.Second)

	publishEvent(t, env, "private-room", "ping", `{"n":1}`)
	frame := c.recvUntil("ping", 2*time.Second)
	if frame["channel"] != "private-room" {
		t.Fatalf("frame on wrong channel: %v", frame)
	}

	// Now verify wrong auth is rejected.
	c2 := env.dial(ctx)
	defer c2.close()
	c2.recvUntil("pusher:connection_established", 2*time.Second)
	c2.send(`{"event":"pusher:subscribe","data":{"channel":"private-room","auth":"app-key:deadbeef"}}`)
	errFrame := c2.recvUntil("pusher:error", 2*time.Second)
	data := errFrame["data"].(map[string]any)
	if int(data["code"].(float64)) != 4009 {
		t.Fatalf("expected 4009 unauthorized, got %v", data)
	}
}

func TestIntegration_PresenceChannel_MemberAddedRemoved(t *testing.T) {
	env := newTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Alice joins first.
	alice := env.dial(ctx)
	defer alice.close()
	aliceHello := alice.recvUntil("pusher:connection_established", 2*time.Second)
	aliceSocket := aliceHello["data"].(map[string]any)["socket_id"].(string)

	aliceData := `{"user_id":"alice","user_info":{"name":"Alice"}}`
	aliceAuth := env.app.Key + ":" + channelHMAC(env.app.Secret, aliceSocket+":presence-room", aliceData)
	subscribePresence(alice, aliceAuth, aliceData)
	alice.recvUntil("pusher_internal:subscription_succeeded", 2*time.Second)

	// Bob joins; Alice should see member_added for Bob.
	bob := env.dial(ctx)
	defer bob.close()
	bobHello := bob.recvUntil("pusher:connection_established", 2*time.Second)
	bobSocket := bobHello["data"].(map[string]any)["socket_id"].(string)
	bobData := `{"user_id":"bob","user_info":{"name":"Bob"}}`
	bobAuth := env.app.Key + ":" + channelHMAC(env.app.Secret, bobSocket+":presence-room", bobData)
	subscribePresence(bob, bobAuth, bobData)
	bob.recvUntil("pusher_internal:subscription_succeeded", 2*time.Second)

	added := alice.recvUntil("pusher_internal:member_added", 2*time.Second)
	if data := added["data"].(map[string]any); data["user_id"] != "bob" {
		t.Fatalf("member_added wrong user: %v", data)
	}

	// Bob drops — alice should see member_removed.
	bob.close()
	removed := alice.recvUntil("pusher_internal:member_removed", 2*time.Second)
	if data := removed["data"].(map[string]any); data["user_id"] != "bob" {
		t.Fatalf("member_removed wrong user: %v", data)
	}
}

// --- helpers --------------------------------------------------------------

func subscribePresence(c *wsClient, auth, channelData string) {
	msg, _ := json.Marshal(map[string]any{
		"event": "pusher:subscribe",
		"data": map[string]any{
			"channel":      "presence-room",
			"auth":         auth,
			"channel_data": channelData,
		},
	})
	c.send(string(msg))
}

func channelHMAC(secret, signed, channelData string) string {
	if channelData != "" {
		signed += ":" + channelData
	}
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(signed))
	return hex.EncodeToString(m.Sum(nil))
}

// publishEvent posts to /apps/{id}/events with a pusher-php-server-style signature.
func publishEvent(t *testing.T, env *testEnv, channel, event, data string) {
	t.Helper()
	body := fmt.Sprintf(`{"name":%q,"channels":[%q],"data":%q}`, event, channel, data)
	bodyMD5 := md5sum(body)
	qs := fmt.Sprintf("auth_key=%s&auth_timestamp=%d&auth_version=1.0&body_md5=%s",
		env.app.Key, time.Now().Unix(), bodyMD5)
	signed := strings.Join([]string{"POST", "/apps/" + env.app.ID + "/events", qs}, "\n")
	mac := hmac.New(sha256.New, []byte(env.app.Secret))
	mac.Write([]byte(signed))
	sig := hex.EncodeToString(mac.Sum(nil))

	url := fmt.Sprintf("%s/apps/%s/events?%s&auth_signature=%s",
		env.server.URL, env.app.ID, qs, sig)
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("publish status=%d body=%s", resp.StatusCode, b)
	}
}

func md5sum(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}
