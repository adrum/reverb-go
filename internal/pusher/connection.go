package pusher

import (
	"sync"
	"time"

	"github.com/laravel/reverb-go/internal/apps"
)

// Connection is the interface the protocol needs from any underlying transport
// (WebSocket today; mock in tests). Mirrors Laravel\Reverb\Contracts\Connection.
type Connection interface {
	ID() string
	App() *apps.Application
	Send(payload string)
	Disconnect()
	Touch()
	LastSeen() time.Time
	ConnectedAt() time.Time
	Origin() string
}

// Registry tracks active connections per application. Used by the HTTP API
// (`/users/{id}/terminate_connections`, `socket_id` exclusion on events) and
// by pub/sub message handling.
type Registry struct {
	mu      sync.RWMutex
	conns   map[string]map[string]Connection // appID -> socketID -> conn
	Metrics *Metrics                         // optional
}

func NewRegistry() *Registry {
	return &Registry{conns: make(map[string]map[string]Connection)}
}

func (r *Registry) Add(c Connection) {
	r.mu.Lock()
	app := r.conns[c.App().ID]
	if app == nil {
		app = make(map[string]Connection)
		r.conns[c.App().ID] = app
	}
	app[c.ID()] = c
	r.mu.Unlock()
	if r.Metrics != nil {
		r.Metrics.ConnectionOpened()
	}
}

func (r *Registry) Remove(c Connection) {
	r.mu.Lock()
	if app := r.conns[c.App().ID]; app != nil {
		delete(app, c.ID())
	}
	r.mu.Unlock()
	if r.Metrics != nil {
		r.Metrics.ConnectionClosed()
	}
}

// TotalOpen returns the count of currently-open connections across all apps.
func (r *Registry) TotalOpen() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	n := 0
	for _, app := range r.conns {
		n += len(app)
	}
	return n
}

// AllConnections snapshots every live connection across every app. Caller
// gets a stable list; subsequent additions/removals don't show up.
func (r *Registry) AllConnections() []Connection {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Connection, 0)
	for _, app := range r.conns {
		for _, c := range app {
			out = append(out, c)
		}
	}
	return out
}

// Drain sends every connection the Pusher 4200 "reconnect immediately" error
// frame, then closes them. Pusher-protocol clients (pusher-js, Laravel Echo)
// auto-reconnect on 4200 codes, so a rolling restart of a multi-node cluster
// behind a load balancer is invisible to end users.
//
// `wait` is how long we give clients to read the goodbye frame before we
// force-close their sockets.
func (r *Registry) Drain(reason string, wait time.Duration) {
	if reason == "" {
		reason = "Server is shutting down"
	}
	frame := `{"event":"pusher:error","data":"{\"code\":4200,\"message\":\"` + reason + `\"}"}`
	conns := r.AllConnections()
	for _, c := range conns {
		c.Send(frame)
	}
	if wait > 0 {
		time.Sleep(wait)
	}
	for _, c := range conns {
		c.Disconnect()
	}
}

func (r *Registry) Find(appID, socketID string) Connection {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if app := r.conns[appID]; app != nil {
		return app[socketID]
	}
	return nil
}

func (r *Registry) ForApp(appID string) []Connection {
	r.mu.RLock()
	defer r.mu.RUnlock()
	app := r.conns[appID]
	out := make([]Connection, 0, len(app))
	for _, c := range app {
		out = append(out, c)
	}
	return out
}

func (r *Registry) Count(appID string) int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.conns[appID])
}
