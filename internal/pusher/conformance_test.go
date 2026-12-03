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
