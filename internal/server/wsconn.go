package server

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/laravel/reverb-go/internal/apps"
	"github.com/laravel/reverb-go/internal/pusher"
)

// outboxSize is how many frames may be queued for one connection before it
// is considered unable to keep up. Reverb drops such a connection rather
// than letting it hold up the channel; the cap bounds the memory one slow
// reader can pin.
const outboxSize = 256

// wsConnection implements pusher.Connection over a coder/websocket conn.
//
// Writes go through a per-connection outbox drained by a single goroutine.
// Fanning out used to write synchronously inside Channel.Broadcast, so one
// client that had stopped reading blocked delivery to every subscriber after
// it in the loop — for up to the write timeout. Queueing keeps the broadcast
// path non-blocking while preserving per-connection order.
type wsConnection struct {
	id          string
	app         *apps.Application
	origin      string
	ws          *websocket.Conn
	ctx         context.Context
	cancel      context.CancelFunc
	metrics     *pusher.Metrics
	connectedAt time.Time
	log         *slog.Logger

	out       chan string
	closeOnce sync.Once
	// overflowed records that the connection was dropped for falling behind,
	// so the caller can say why.
	overflowed atomic.Bool

	lastMu   sync.RWMutex
	lastSeen time.Time
}

func newWSConnection(ctx context.Context, ws *websocket.Conn, app *apps.Application, origin string, metrics *pusher.Metrics, log *slog.Logger) *wsConnection {
	cctx, cancel := context.WithCancel(ctx)
	now := time.Now()
	c := &wsConnection{
		id:          newSocketID(),
		app:         app,
		origin:      origin,
		ws:          ws,
		ctx:         cctx,
		cancel:      cancel,
		metrics:     metrics,
		log:         log,
		connectedAt: now,
		lastSeen:    now,
		out:         make(chan string, outboxSize),
	}
	go c.writeLoop()
	return c
}

// writeLoop owns the socket's write side. Nothing else writes, so frames
// leave in the order they were queued and no write mutex is needed.
func (c *wsConnection) writeLoop() {
	for {
		select {
		case <-c.ctx.Done():
			c.flush()
			return
		case payload := <-c.out:
			if !c.write(payload) {
				c.cancel()
				return
			}
		}
	}
}

// flush makes a brief attempt to deliver whatever is still queued, so a
// goodbye frame written immediately before a disconnect still goes out.
func (c *wsConnection) flush() {
	for {
		select {
		case payload := <-c.out:
			ctx, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), time.Second)
			err := c.ws.Write(ctx, websocket.MessageText, []byte(payload))
			cancel()
			if err != nil {
				return
			}
		default:
			return
		}
	}
}

func (c *wsConnection) write(payload string) bool {
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	if err := c.ws.Write(ctx, websocket.MessageText, []byte(payload)); err != nil {
		return false
	}
	if c.metrics != nil {
		c.metrics.MessageSent()
	}
	return true
}

// Overflowed reports whether this connection was dropped for not keeping up.
func (c *wsConnection) Overflowed() bool { return c.overflowed.Load() }

func (c *wsConnection) ID() string             { return c.id }
func (c *wsConnection) App() *apps.Application { return c.app }
func (c *wsConnection) Origin() string         { return c.origin }
func (c *wsConnection) Touch()                 { c.lastMu.Lock(); c.lastSeen = time.Now(); c.lastMu.Unlock() }
func (c *wsConnection) LastSeen() time.Time {
	c.lastMu.RLock()
	defer c.lastMu.RUnlock()
	return c.lastSeen
}
func (c *wsConnection) ConnectedAt() time.Time { return c.connectedAt }

// Send queues a frame. It never blocks: a connection whose outbox is full
// has stopped reading, and waiting on it would stall the broadcast to
// everyone else. Reverb drops such a connection, and so do we — the
// alternative, discarding individual frames, leaves a client silently
// missing events with no way to know it.
func (c *wsConnection) Send(payload string) {
	select {
	case c.out <- payload:
	case <-c.ctx.Done():
	default:
		if c.overflowed.CompareAndSwap(false, true) && c.log != nil {
			c.log.Warn("dropping connection that stopped reading",
				"socket", c.id, "app", c.app.ID, "queued", outboxSize)
		}
		c.Disconnect()
	}
}

func (c *wsConnection) Disconnect() {
	c.closeOnce.Do(func() {
		c.cancel() // writeLoop flushes what it can, then stops
		go func() {
			// Give the flush a moment before tearing the socket down.
			time.Sleep(50 * time.Millisecond)
			_ = c.ws.Close(websocket.StatusNormalClosure, "")
		}()
	})
}

// newSocketID produces an ID in the Pusher format: "<digits>.<digits>".
// pusher-js parses the leading number for routing in some contexts so we
// keep the shape (numeric segments).
func newSocketID() string {
	var b1, b2 [8]byte
	_, _ = rand.Read(b1[:])
	_, _ = rand.Read(b2[:])
	// Use first 8 hex chars of each as numeric-looking groups, but Pusher uses
	// big random numbers — keep it simple and use uint64-style decimal.
	n1 := bytesToDecimal(b1[:4])
	n2 := bytesToDecimal(b2[:4])
	return fmt.Sprintf("%s.%s", n1, n2)
}

func bytesToDecimal(b []byte) string {
	// Convert 4 bytes to a base-10 string (~10 digits max).
	var n uint64
	for _, x := range b {
		n = (n << 8) | uint64(x)
	}
	return fmt.Sprintf("%d", n)
}
