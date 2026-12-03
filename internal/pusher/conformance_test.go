package pusher

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/laravel/reverb-go/internal/apps"
)

// These pin behaviors against Laravel Reverb (PHP) itself, so that "drop-in
// replacement" stays true for things a client can observe. Where PHP Reverb
// and Laravel's own Go port disagree, PHP wins — it is what we replace.

// recConn records what the server sent it.
type recConn struct {
	id   string
	app  *apps.Application
	sent []string
}

func (c *recConn) ID() string             { return c.id }
func (c *recConn) App() *apps.Application { return c.app }
func (c *recConn) Send(payload string)    { c.sent = append(c.sent, payload) }
func (c *recConn) Disconnect()            {}
func (c *recConn) Touch()                 {}
func (c *recConn) LastSeen() time.Time    { return time.Now() }
func (c *recConn) ConnectedAt() time.Time { return time.Now() }
func (c *recConn) Origin() string         { return "" }

// last returns the most recent frame decoded, or fails.
func (c *recConn) last(t *testing.T) map[string]any {
	t.Helper()
	if len(c.sent) == 0 {
		t.Fatal("connection received nothing")
	}
	return decodeFrame(t, c.sent[len(c.sent)-1])
}

func decodeFrame(t *testing.T, raw string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("frame is not JSON (%s): %v", raw, err)
	}
	// Pusher double-encodes the inner data as a string.
	if s, ok := out["data"].(string); ok && s != "" {
		var inner any
		if json.Unmarshal([]byte(s), &inner) == nil {
			out["data"] = inner
		}
	}
	return out
}

func conformanceEnv(t *testing.T) (*Handler, *recConn) {
	t.Helper()
	channels := NewChannelManager()
	app := &apps.Application{
		ID: "app-1", Key: "key-1", Secret: "secret-1",
		AcceptClientEventsFrom: "members",
	}
	return NewHandler(channels), &recConn{id: "sock-1", app: app}
}

func send(t *testing.T, h *Handler, c Connection, msg any) {
	t.Helper()
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	h.Handle(c, raw)
}

func errorFrame(t *testing.T, frame map[string]any) (float64, string) {
	t.Helper()
	if frame["event"] != "pusher:error" {
		t.Fatalf("frame is not an error: %v", frame)
	}
	data, ok := frame["data"].(map[string]any)
	if !ok {
		t.Fatalf("error frame has no data object: %v", frame)
	}
	code, _ := data["code"].(float64)
	message, _ := data["message"].(string)
	return code, message
}

// Reverb answers anything it can't act on with 4200 "Invalid message format".
// The code matters: Pusher clients treat 40xx as "don't reconnect", so the
// 4001 we used to send turned one bad frame into a permanent disconnect,
// while 42xx tells the client to reconnect immediately.
func TestUnhandleableMessagesAnswer4200(t *testing.T) {
	cases := []struct {
		name string
		send func(h *Handler, c Connection)
	}{
		{"malformed JSON", func(h *Handler, c Connection) { h.Handle(c, []byte("{not json")) }},
		{"unparsable subscribe payload", func(h *Handler, c Connection) {
			h.Handle(c, []byte(`{"event":"pusher:subscribe","data":"not-json"}`))
		}},
		{"unknown pusher event", func(h *Handler, c Connection) {
			h.Handle(c, []byte(`{"event":"pusher:nonsense"}`))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, conn := conformanceEnv(t)
			tc.send(h, conn)

			code, message := errorFrame(t, conn.last(t))
			if code != 4200 {
				t.Errorf("code = %v, want 4200", code)
			}
			if message != "Invalid message format" {
				t.Errorf("message = %q, want Reverb's wording", message)
			}
		})
	}
}

// The specific reason still reaches the inspector, which is where it helps
// without changing what the client sees.
func TestUnhandleableMessagesStillTapTheReason(t *testing.T) {
	h, _, conn := newTappedHandler(t)

	handle(h, conn, map[string]any{"event": "pusher:nonsense"})

	ev, ok := findKind(tap(h), TapError)
	if !ok {
		t.Fatal("no error event tapped")
	}
	if !strings.Contains(ev.Detail, "nonsense") {
		t.Fatalf("detail = %q, want the specific event named", ev.Detail)
	}
}

// tap reaches the handler's observer for assertions.
func tap(h *Handler) *Tap { return h.Channels.Tap }

// A presence-cache channel's stored payload must survive member churn. Reverb
// broadcasts member_added/member_removed through a path that doesn't touch
// the cache, so a late subscriber replays the last real event rather than
// somebody's arrival.
func TestPresenceCacheChannelKeepsTheLastRealEvent(t *testing.T) {
	h, first := conformanceEnv(t)
	app := first.app

	join := func(c *recConn, userID string) {
		t.Helper()
		data := `{"user_id":"` + userID + `"}`
		auth := "key-1:" + channelSignature(app.Secret, c.ID(), "presence-cache-room", data)
		send(t, h, c, map[string]any{"event": "pusher:subscribe", "data": map[string]any{
			"channel": "presence-cache-room", "auth": auth, "channel_data": data,
		}})
	}

	join(first, "1")
	// A real event becomes the cached payload.
	ch := h.Channels.Find(app.ID, "presence-cache-room")
	if ch == nil {
		t.Fatal("channel was not created")
	}
	ch.Broadcast(`{"event":"PriceChanged","channel":"presence-cache-room","data":"{\"price\":10}"}`, "")

	// A second member joining broadcasts member_added to the first.
	second := &recConn{id: "sock-2", app: app}
	join(second, "2")

	// A third subscriber must be replayed PriceChanged, not member_added.
	third := &recConn{id: "sock-3", app: app}
	join(third, "3")

	var replayed map[string]any
	for _, raw := range third.sent {
		frame := decodeFrame(t, raw)
		if frame["event"] == "PriceChanged" || frame["event"] == "pusher_internal:member_added" {
			replayed = frame
		}
	}
	if replayed == nil {
		t.Fatalf("the late subscriber was replayed nothing: %v", third.sent)
	}
	if replayed["event"] != "PriceChanged" {
		t.Fatalf("replayed %v, want the last real event; member churn clobbered the cache", replayed["event"])
	}
}

// A bare cache- channel is public in Reverb (ChannelBroker maps it to
// CacheChannel, which extends the plain Channel). Only the private- and
// presence- cache variants need a signature. We used to classify every cache
// channel as private, so an unauthenticated subscribe to cache-prices — which
// works against Reverb — was refused with 4009.
func TestPublicCacheChannelNeedsNoAuth(t *testing.T) {
	for _, name := range []string{"cache-prices", "public-room"} {
		t.Run(name, func(t *testing.T) {
			h, conn := conformanceEnv(t)
			send(t, h, conn, map[string]any{"event": "pusher:subscribe", "data": map[string]any{"channel": name}})

			frame := conn.last(t)
			if frame["event"] == "pusher:error" {
				code, message := errorFrame(t, frame)
				t.Fatalf("subscribing to %s without auth failed: %v %s", name, code, message)
			}
		})
	}

	// The private and presence cache variants still require one.
	for _, name := range []string{"private-cache-prices", "presence-cache-room"} {
		t.Run(name, func(t *testing.T) {
			h, conn := conformanceEnv(t)
			send(t, h, conn, map[string]any{"event": "pusher:subscribe", "data": map[string]any{"channel": name}})

			code, _ := errorFrame(t, conn.last(t))
			if code != 4009 {
				t.Fatalf("%s accepted an unsigned subscribe (code %v)", name, code)
			}
		})
	}
}

// A plain cache channel still caches whatever the API publishes, including an
// event that happens to be named like an internal one — Reverb draws the line
// by call path, not by event name.
func TestCacheChannelCachesApiPublishedEvents(t *testing.T) {
	h, early := conformanceEnv(t)

	send(t, h, early, map[string]any{"event": "pusher:subscribe", "data": map[string]any{"channel": "cache-prices"}})
	if got := early.last(t)["event"]; got != "pusher:cache_miss" {
		t.Fatalf("first subscriber got %v, want a cache miss", got)
	}

	ch := h.Channels.Find(early.app.ID, "cache-prices")
	ch.Broadcast(`{"event":"PriceChanged","channel":"cache-prices","data":"{\"price\":10}"}`, "")

	late := &recConn{id: "sock-late", app: early.app}
	send(t, h, late, map[string]any{"event": "pusher:subscribe", "data": map[string]any{"channel": "cache-prices"}})
	if got := late.last(t)["event"]; got != "PriceChanged" {
		t.Fatalf("late subscriber got %v, want the cached event", got)
	}
}
