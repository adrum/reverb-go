package pusher

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/laravel/reverb-go/internal/apps"
)

// channelSignature builds the HMAC half of a pusher channel auth string.
func channelSignature(secret, socketID, channel, channelData string) string {
	signed := socketID + ":" + channel
	if channelData != "" {
		signed += ":" + channelData
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(signed))
	return hex.EncodeToString(mac.Sum(nil))
}

// tapConn is a throwaway Connection that records nothing — the tests here
// assert on tap output, not on what the client received.
type tapConn struct {
	id  string
	app *apps.Application
}

func (c *tapConn) ID() string             { return c.id }
func (c *tapConn) App() *apps.Application { return c.app }
func (c *tapConn) Send(string)            {}
func (c *tapConn) Disconnect()            {}
func (c *tapConn) Touch()                 {}
func (c *tapConn) LastSeen() time.Time    { return time.Now() }
func (c *tapConn) ConnectedAt() time.Time { return time.Now() }
func (c *tapConn) Origin() string         { return "" }

// newTappedHandler wires a handler whose channel manager feeds an enabled tap.
func newTappedHandler(t *testing.T) (*Handler, *Tap, *tapConn) {
	t.Helper()
	tap := NewTap(64)
	tap.SetEnabled(true)
	channels := NewChannelManager()
	channels.Tap = tap
	app := &apps.Application{
		ID: "app-1", Key: "key-1", Secret: "secret-1",
		AcceptClientEventsFrom: "members",
	}
	return NewHandler(channels), tap, &tapConn{id: "sock-1", app: app}
}

// kinds flattens the tap ring into the sequence of kinds observed.
func kinds(tap *Tap) []TapKind {
	events := tap.Recent()
	out := make([]TapKind, 0, len(events))
	for _, ev := range events {
		out = append(out, ev.Kind)
	}
	return out
}

func findKind(tap *Tap, k TapKind) (TapEvent, bool) {
	for _, ev := range tap.Recent() {
		if ev.Kind == k {
			return ev, true
		}
	}
	return TapEvent{}, false
}

func handle(h *Handler, c Connection, msg map[string]any) {
	raw, _ := json.Marshal(msg)
	h.Handle(c, raw)
}

func TestTapDisabledEmitsNothing(t *testing.T) {
	h, tap, conn := newTappedHandler(t)
	tap.SetEnabled(false)

	handle(h, conn, map[string]any{
		"event": "pusher:subscribe",
		"data":  map[string]any{"channel": "public-chan"},
	})

	if got := tap.Recent(); len(got) != 0 {
		t.Fatalf("disabled tap recorded %d events, want 0", len(got))
	}
}

func TestTapNilIsSafe(t *testing.T) {
	channels := NewChannelManager() // Tap left nil
	h := NewHandler(channels)
	conn := &tapConn{id: "sock-1", app: &apps.Application{ID: "app-1", Secret: "s"}}

	// Would panic if any call site dereferenced a nil *Tap.
	handle(h, conn, map[string]any{
		"event": "pusher:subscribe",
		"data":  map[string]any{"channel": "public-chan"},
	})
	handle(h, conn, map[string]any{"event": "pusher:bogus"})
}

func TestTapRecordsSuccessfulSubscribe(t *testing.T) {
	h, tap, conn := newTappedHandler(t)

	handle(h, conn, map[string]any{
		"event": "pusher:subscribe",
		"data":  map[string]any{"channel": "public-chan"},
	})

	ev, ok := findKind(tap, TapSubscribe)
	if !ok {
		t.Fatalf("no subscribe event; got kinds %v", kinds(tap))
	}
	if ev.Channel != "public-chan" || ev.SocketID != "sock-1" || ev.AppID != "app-1" {
		t.Fatalf("unexpected subscribe event: %+v", ev)
	}
}

// The headline case: a private channel with a bad signature is silent to
// everyone except the client, which just never receives events.
func TestTapRecordsFailedPrivateSubscribe(t *testing.T) {
	h, tap, conn := newTappedHandler(t)

	handle(h, conn, map[string]any{
		"event": "pusher:subscribe",
		"data": map[string]any{
			"channel": "private-chan",
			"auth":    "key-1:not-a-valid-signature",
		},
	})

	ev, ok := findKind(tap, TapSubscribeFailed)
	if !ok {
		t.Fatalf("no subscribe-failed event; got kinds %v", kinds(tap))
	}
	if ev.Channel != "private-chan" {
		t.Fatalf("channel = %q, want private-chan", ev.Channel)
	}
	if ev.Detail == "" {
		t.Fatal("subscribe-failed carried no detail")
	}
	if _, ok := findKind(tap, TapSubscribe); ok {
		t.Fatal("failed subscribe also recorded a success event")
	}
}

// A rejected subscribe must not leave the channel it tried to join sitting in
// the channel list. Otherwise any unauthenticated client can populate the
// admin UI with empty channels just by guessing names.
func TestFailedSubscribeLeavesNoEmptyChannel(t *testing.T) {
	h, _, conn := newTappedHandler(t)

	handle(h, conn, map[string]any{
		"event": "pusher:subscribe",
		"data": map[string]any{
			"channel": "private-chan",
			"auth":    "key-1:not-a-valid-signature",
		},
	})

	if ch := h.Channels.Find("app-1", "private-chan"); ch != nil {
		t.Fatalf("channel still present after a rejected subscribe (%d subscribers)", ch.Count())
	}
}

// But a rejection must not evict a channel other connections are using.
func TestFailedSubscribeKeepsChannelWithOtherSubscribers(t *testing.T) {
	h, _, conn := newTappedHandler(t)
	ch := h.Channels.FindOrCreate("app-1", "private-chan")
	incumbent := &tapConn{id: "sock-2", app: conn.app}
	auth := "key-1:" + channelSignature(conn.app.Secret, incumbent.ID(), "private-chan", "")
	if _, _, _, err := ch.Subscribe(incumbent, auth, ""); err != nil {
		t.Fatalf("setup subscribe failed: %v", err)
	}

	handle(h, conn, map[string]any{
		"event": "pusher:subscribe",
		"data":  map[string]any{"channel": "private-chan", "auth": "key-1:bad"},
	})

	if h.Channels.Find("app-1", "private-chan") == nil {
		t.Fatal("a rejected subscribe removed a channel that still had a subscriber")
	}
}

func TestTapRecordsBlockedClientEventReason(t *testing.T) {
	cases := []struct {
		name    string
		prepare func(h *Handler, c Connection)
		channel string
		accept  string
		wantSub string // substring expected in Detail
	}{
		{
			name:    "app disables client events",
			channel: "private-chan",
			accept:  "none",
			wantSub: "disabled",
		},
		{
			// Reverb's only check is membership, so an absent channel and an
			// unsubscribed sender are the same refusal.
			name:    "channel does not exist",
			channel: "private-chan",
			accept:  "members",
			wantSub: "not subscribed",
		},
		{
			name: "not subscribed to channel",
			prepare: func(h *Handler, c Connection) {
				h.Channels.FindOrCreate("app-1", "private-chan")
			},
			channel: "private-chan",
			accept:  "members",
			wantSub: "not subscribed",
		},
		{
			// "all" skips the membership check, but an empty channel still has
			// nobody to deliver to.
			name:    "nobody subscribed under all",
			channel: "private-chan",
			accept:  "all",
			wantSub: "no subscribers",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, tap, conn := newTappedHandler(t)
			conn.app.AcceptClientEventsFrom = tc.accept
			if tc.prepare != nil {
				tc.prepare(h, conn)
			}

			handle(h, conn, map[string]any{
				"event":   "client-typing",
				"channel": tc.channel,
				"data":    map[string]any{},
			})

			ev, ok := findKind(tap, TapClientEventBlocked)
			if !ok {
				t.Fatalf("no client-event-blocked event; got kinds %v", kinds(tap))
			}
			if !strings.Contains(ev.Detail, tc.wantSub) {
				t.Fatalf("detail = %q, want it to mention %q", ev.Detail, tc.wantSub)
			}
		})
	}
}

// An accepted client event should show both the inbound frame and the
// resulting fan-out, in that order.
func TestTapRecordsClientEventThenBroadcast(t *testing.T) {
	h, tap, conn := newTappedHandler(t)
	ch := h.Channels.FindOrCreate("app-1", "private-chan")
	auth := "key-1:" + channelSignature(conn.app.Secret, conn.ID(), "private-chan", "")
	if _, _, _, err := ch.Subscribe(conn, auth, ""); err != nil {
		t.Fatalf("subscribe setup failed: %v", err)
	}

	handle(h, conn, map[string]any{
		"event":   "client-typing",
		"channel": "private-chan",
		"data":    map[string]any{"user": "austin"},
	})

	got := kinds(tap)
	clientIdx, broadcastIdx := -1, -1
	for i, k := range got {
		if k == TapClientEvent && clientIdx < 0 {
			clientIdx = i
		}
		if k == TapBroadcast && broadcastIdx < 0 {
			broadcastIdx = i
		}
	}
	if clientIdx < 0 || broadcastIdx < 0 {
		t.Fatalf("want both client-event and broadcast, got %v", got)
	}
	if clientIdx > broadcastIdx {
		t.Fatalf("client-event recorded after broadcast: %v", got)
	}
}

func TestTapRecordsUnsubscribe(t *testing.T) {
	h, tap, conn := newTappedHandler(t)
	handle(h, conn, map[string]any{
		"event": "pusher:subscribe",
		"data":  map[string]any{"channel": "public-chan"},
	})
	handle(h, conn, map[string]any{
		"event": "pusher:unsubscribe",
		"data":  map[string]any{"channel": "public-chan"},
	})

	if _, ok := findKind(tap, TapUnsubscribe); !ok {
		t.Fatalf("no unsubscribe event; got kinds %v", kinds(tap))
	}
}

func TestTapRecordsMalformedFrame(t *testing.T) {
	h, tap, conn := newTappedHandler(t)
	h.Handle(conn, []byte("{not json"))

	ev, ok := findKind(tap, TapError)
	if !ok {
		t.Fatalf("no error event; got kinds %v", kinds(tap))
	}
	if !strings.Contains(ev.Detail, "malformed") {
		t.Fatalf("detail = %q, want it to mention malformed", ev.Detail)
	}
}

func TestTapEventJSONShape(t *testing.T) {
	tap := NewTap(4)
	tap.SetEnabled(true)
	tap.Emit(TapEvent{Kind: TapConnect, AppID: "app-1", SocketID: "sock-1"})

	b, err := json.Marshal(tap.Recent()[0])
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if out["kind"] != "connect" {
		t.Fatalf("kind = %v, want connect", out["kind"])
	}
	// Empty optional fields must stay off the wire — the inspector treats a
	// missing channel as "lifecycle event, don't apply the channel filter".
	for _, key := range []string{"channel", "message", "detail"} {
		if _, present := out[key]; present {
			t.Fatalf("empty %q should be omitted from the JSON payload", key)
		}
	}
}
