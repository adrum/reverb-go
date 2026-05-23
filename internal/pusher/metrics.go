package pusher

import (
	"sync"
	"sync/atomic"
	"time"
)

// Metrics collects live runtime counters. It's safe for concurrent use and
// designed for a low-overhead hot path — counter bumps are atomic adds, no
// locks. The sampler goroutine periodically copies the deltas into a ring
// buffer for time-series queries.
type Metrics struct {
	// Cumulative counters bumped on the hot path.
	connectionsOpened atomic.Uint64
	connectionsClosed atomic.Uint64
	messagesReceived  atomic.Uint64 // from clients
	messagesSent      atomic.Uint64 // to clients
	broadcastsFanOut  atomic.Uint64 // events dispatched through HTTP API

	// Per-second deltas. ring[i] is one Sample at second timestamps[i].
	mu         sync.RWMutex
	ring       []Sample
	timestamps []time.Time
	idx        int
	size       int
	cap        int

	// last cumulative values used to compute the next delta.
	last      Sample
	startedAt time.Time
}

// Sample is a single second of activity.
type Sample struct {
	Timestamp         time.Time `json:"t"`
	ConnectionsOpen   int       `json:"open"`  // live connections at sample time
	MessagesReceived  uint64    `json:"in"`    // delta over the second
	MessagesSent      uint64    `json:"out"`
	BroadcastsFanOut  uint64    `json:"fanout"`
}

// NewMetrics builds a Metrics with a ring buffer of `seconds` samples.
func NewMetrics(seconds int) *Metrics {
	if seconds <= 0 {
		seconds = 300 // 5 minutes
	}
	return &Metrics{
		ring:       make([]Sample, seconds),
		timestamps: make([]time.Time, seconds),
		cap:        seconds,
		startedAt:  time.Now(),
	}
}

// Hot-path mutators.
func (m *Metrics) ConnectionOpened()       { m.connectionsOpened.Add(1) }
func (m *Metrics) ConnectionClosed()       { m.connectionsClosed.Add(1) }
func (m *Metrics) MessageReceived()        { m.messagesReceived.Add(1) }
func (m *Metrics) MessageSent()            { m.messagesSent.Add(1) }
func (m *Metrics) BroadcastDispatched(n int) {
	m.broadcastsFanOut.Add(uint64(n))
}

// Run drives the per-second sampler. Returns when the context is cancelled.
// The caller passes a function that returns the current open-connection count
// (the metrics package doesn't own that state).
func (m *Metrics) Run(stop <-chan struct{}, openConns func() int) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case t := <-tick.C:
			m.sample(t, openConns())
		}
	}
}

func (m *Metrics) sample(t time.Time, open int) {
	curRecv := m.messagesReceived.Load()
	curSent := m.messagesSent.Load()
	curFan := m.broadcastsFanOut.Load()

	s := Sample{
		Timestamp:        t,
		ConnectionsOpen:  open,
		MessagesReceived: curRecv - m.last.MessagesReceived,
		MessagesSent:     curSent - m.last.MessagesSent,
		BroadcastsFanOut: curFan - m.last.BroadcastsFanOut,
	}
	m.last.MessagesReceived = curRecv
	m.last.MessagesSent = curSent
	m.last.BroadcastsFanOut = curFan

	m.mu.Lock()
	m.ring[m.idx] = s
	m.timestamps[m.idx] = t
	m.idx = (m.idx + 1) % m.cap
	if m.size < m.cap {
		m.size++
	}
	m.mu.Unlock()
}

// Snapshot returns cumulative counters plus the recent samples (oldest first).
func (m *Metrics) Snapshot() SnapshotResult {
	m.mu.RLock()
	defer m.mu.RUnlock()

	out := SnapshotResult{
		StartedAt:         m.startedAt,
		ConnectionsOpened: m.connectionsOpened.Load(),
		ConnectionsClosed: m.connectionsClosed.Load(),
		MessagesReceived:  m.messagesReceived.Load(),
		MessagesSent:      m.messagesSent.Load(),
		BroadcastsFanOut:  m.broadcastsFanOut.Load(),
		Samples:           make([]Sample, 0, m.size),
	}
	if m.size < m.cap {
		out.Samples = append(out.Samples, m.ring[:m.size]...)
	} else {
		out.Samples = append(out.Samples, m.ring[m.idx:]...)
		out.Samples = append(out.Samples, m.ring[:m.idx]...)
	}
	return out
}

type SnapshotResult struct {
	StartedAt         time.Time `json:"started_at"`
	ConnectionsOpened uint64    `json:"connections_opened"`
	ConnectionsClosed uint64    `json:"connections_closed"`
	MessagesReceived  uint64    `json:"messages_received"`
	MessagesSent      uint64    `json:"messages_sent"`
	BroadcastsFanOut  uint64    `json:"broadcasts"`
	Samples           []Sample  `json:"samples"`
}
