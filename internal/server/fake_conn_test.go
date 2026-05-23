package server

import (
	"time"

	"github.com/laravel/reverb-go/internal/apps"
)

// fakeConn implements pusher.Connection for tests.
type fakeConn struct {
	id          string
	app         *apps.Application
	sent        chan string
	now         time.Time
	connectedAt time.Time
}

func (c *fakeConn) ID() string                { return c.id }
func (c *fakeConn) App() *apps.Application    { return c.app }
func (c *fakeConn) Origin() string            { return "" }
func (c *fakeConn) Touch()                    { c.now = time.Now() }
func (c *fakeConn) LastSeen() time.Time       { return c.now }
func (c *fakeConn) ConnectedAt() time.Time {
	if c.connectedAt.IsZero() {
		c.connectedAt = time.Now()
	}
	return c.connectedAt
}
func (c *fakeConn) Send(payload string)       { c.sent <- payload }
func (c *fakeConn) Disconnect()               { close(c.sent) }
