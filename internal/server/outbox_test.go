package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// Fanning out used to write synchronously to each subscriber in turn, so one
// client that had stopped reading held up everybody behind it. These pin the
// two halves of the behaviour Reverb guarantees: a connection that falls far
// enough behind is dropped rather than allowed to stall the channel, and one
// that is merely slow still receives everything, in order.

// smallSendBuffers accepts connections whose send buffers hold only a few
// kilobytes, so a write to a peer that has stopped reading stops short
// quickly instead of disappearing into however much the kernel decides to
// buffer. Without this the drop test passes or fails depending on the
// machine's socket tuning, which is how it passed locally and failed on CI.
type smallSendBuffers struct{ net.Listener }

func (l smallSendBuffers) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetWriteBuffer(4096)
	}
	return conn, err
}

// dialSmallRead dials with a receive buffer small enough that the server
// fills it long before it has queued outboxSize frames.
func dialSmallRead(t *testing.T, env *tapEnv, ctx context.Context) *websocket.Conn {
	t.Helper()
	u, _ := url.Parse(env.server.URL)
	u.Scheme = "ws"
	u.Path = "/app/" + env.app.Key

	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if tcp, ok := conn.(*net.TCPConn); ok {
				_ = tcp.SetReadBuffer(4096)
			}
			return conn, err
		},
	}
	c, _, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: transport},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	return c
}

// subscribeWS opens a connection, subscribes it to a channel and returns it.
func subscribeWS(t *testing.T, env *tapEnv, ctx context.Context, channel string) *websocket.Conn {
	t.Helper()
	c, err := env.dialTap(ctx, "")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if _, _, err := c.Read(ctx); err != nil { // connection_established
		t.Fatalf("handshake: %v", err)
	}
	sub := fmt.Sprintf(`{"event":"pusher:subscribe","data":{"channel":%q}}`, channel)
	if err := c.Write(ctx, websocket.MessageText, []byte(sub)); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if _, _, err := c.Read(ctx); err != nil { // subscription_succeeded
		t.Fatalf("subscription: %v", err)
	}
	return c
}

// A reader that keeps up must not be held hostage by one that doesn't.
func TestSlowConnectionDoesNotStallTheChannel(t *testing.T) {
	env := newTapEnv(t, tapTestApp())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	slow := subscribeWS(t, env, ctx, "orders")
	defer slow.CloseNow()
	fast := subscribeWS(t, env, ctx, "orders")
	defer fast.CloseNow()

	ch := env.channels.Find("local", "orders")
	if ch == nil {
		t.Fatal("channel missing")
	}

	// Enough frames to overrun the outbox several times over while `slow`
	// reads nothing at all.
	payload := strings.Repeat("x", 2000)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range outboxSize * 4 {
			ch.Broadcast(fmt.Sprintf(`{"event":"Tick","channel":"orders","data":%q}`, strconv.Itoa(i)+payload), "")
		}
	}()

	// The fan-out must finish promptly rather than blocking on the slow
	// reader's write timeout.
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("broadcasting stalled on the connection that stopped reading")
	}

	// And the fast reader still gets traffic.
	readCtx, readCancel := context.WithTimeout(ctx, 5*time.Second)
	defer readCancel()
	if _, _, err := fast.Read(readCtx); err != nil {
		t.Fatalf("the keeping-up reader got nothing: %v", err)
	}
}

// Past the cap the connection is dropped, not left silently missing events.
func TestConnectionThatStopsReadingIsDropped(t *testing.T) {
	env := newTapEnvWith(t, tapTestApp(), func(l net.Listener) net.Listener {
		return smallSendBuffers{l}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	stuck := dialSmallRead(t, env, ctx)
	defer stuck.CloseNow()
	if _, _, err := stuck.Read(ctx); err != nil { // connection_established
		t.Fatalf("handshake: %v", err)
	}
	sub := `{"event":"pusher:subscribe","data":{"channel":"orders"}}`
	if err := stuck.Write(ctx, websocket.MessageText, []byte(sub)); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if _, _, err := stuck.Read(ctx); err != nil { // subscription_succeeded
		t.Fatalf("subscription: %v", err)
	}
	// From here it reads nothing at all.

	ch := env.channels.Find("local", "orders")
	payload := strings.Repeat("x", 2000)
	for i := range outboxSize * 4 {
		ch.Broadcast(fmt.Sprintf(`{"event":"Tick","channel":"orders","data":%q}`, strconv.Itoa(i)+payload), "")
	}

	// Its subscription goes away as the connection is torn down.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if env.registry.TotalOpen() == 0 && ch.Count() == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the connection was never dropped: %d open, %d subscribed",
		env.registry.TotalOpen(), ch.Count())
}

// A reader that is slow but still reading receives every message, in order —
// the queue must not reorder or silently discard.
func TestLaggingConnectionReceivesEveryMessageInOrder(t *testing.T) {
	env := newTapEnv(t, tapTestApp())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	lagging := subscribeWS(t, env, ctx, "orders")
	defer lagging.CloseNow()

	ch := env.channels.Find("local", "orders")
	const events = 200
	for i := range events {
		ch.Broadcast(fmt.Sprintf(`{"event":"Tick","channel":"orders","data":%q}`, strconv.Itoa(i)), "")
	}

	for want := range events {
		readCtx, readCancel := context.WithTimeout(ctx, 5*time.Second)
		_, raw, err := lagging.Read(readCtx)
		readCancel()
		if err != nil {
			t.Fatalf("message %d: %v", want, err)
		}
		var frame struct {
			Data string `json:"data"`
		}
		if err := json.Unmarshal(raw, &frame); err != nil {
			t.Fatalf("message %d is not JSON (%s)", want, raw)
		}
		if frame.Data != strconv.Itoa(want) {
			t.Fatalf("received %q, want %d — order was not preserved", frame.Data, want)
		}
	}
}
