package server

import (
	"context"
	"crypto/rand"
	"fmt"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/laravel/reverb-go/internal/apps"
	"github.com/laravel/reverb-go/internal/pusher"
)

// wsConnection implements pusher.Connection over a coder/websocket conn.
type wsConnection struct {
	id          string
	app         *apps.Application
	origin      string
	ws          *websocket.Conn
	ctx         context.Context
	cancel      context.CancelFunc
	metrics     *pusher.Metrics
	connectedAt time.Time

	writeMu sync.Mutex

	lastMu   sync.RWMutex
	lastSeen time.Time
}

func newWSConnection(ctx context.Context, ws *websocket.Conn, app *apps.Application, origin string, metrics *pusher.Metrics) *wsConnection {
	cctx, cancel := context.WithCancel(ctx)
	now := time.Now()
	return &wsConnection{
		id:          newSocketID(),
		app:         app,
		origin:      origin,
		ws:          ws,
		ctx:         cctx,
		cancel:      cancel,
		metrics:     metrics,
		connectedAt: now,
		lastSeen:    now,
	}
}

func (c *wsConnection) ID() string               { return c.id }
func (c *wsConnection) App() *apps.Application   { return c.app }
func (c *wsConnection) Origin() string           { return c.origin }
func (c *wsConnection) Touch()                   { c.lastMu.Lock(); c.lastSeen = time.Now(); c.lastMu.Unlock() }
func (c *wsConnection) LastSeen() time.Time      { c.lastMu.RLock(); defer c.lastMu.RUnlock(); return c.lastSeen }
func (c *wsConnection) ConnectedAt() time.Time   { return c.connectedAt }

func (c *wsConnection) Send(payload string) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	if err := c.ws.Write(ctx, websocket.MessageText, []byte(payload)); err == nil && c.metrics != nil {
		c.metrics.MessageSent()
	}
}

func (c *wsConnection) Disconnect() {
	c.cancel()
	_ = c.ws.Close(websocket.StatusNormalClosure, "")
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

