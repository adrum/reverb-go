package pusher

import (
	"sync"
	"sync/atomic"
	"time"
)

// Tap is an optional message bus that mirrors connection lifecycle, subscribe
// attempts, inbound client events, and outbound broadcasts to in-process
// subscribers (the admin UI's inspector page). It's behind a feature flag
// because the cost is one extra channel send per observed event plus the
// memory footprint of the recent-events ring.
//
// Tap.Enabled is atomic so the hot path can no-op without taking a lock.
type Tap struct {
	enabled atomic.Bool

	mu          sync.RWMutex
	subscribers map[int]chan TapEvent
	nextID      int

	// Recent events for late-joining subscribers and the "load history" UX.
	ringMu sync.Mutex
	ring   []TapEvent
	idx    int
	cap    int
}

// TapKind labels what an observed event actually was. The inspector filters on
// it, so the set is a stable part of the SSE/API contract.
type TapKind string

const (
	// TapConnect / TapDisconnect bracket a socket's lifetime.
	TapConnect    TapKind = "connect"
	TapDisconnect TapKind = "disconnect"

	// Subscription attempts. TapSubscribeFailed carries the pusher:error
	// message in Detail — the single most useful thing to see when a client
	// silently never receives events.
	TapSubscribe       TapKind = "subscribe"
	TapSubscribeFailed TapKind = "subscribe-failed"
	TapUnsubscribe     TapKind = "unsubscribe"

	// Inbound client-* events. TapClientEventBlocked covers the cases the
	// protocol drops on the floor without telling the client anything.
	TapClientEvent        TapKind = "client-event"
	TapClientEventBlocked TapKind = "client-event-blocked"

	// TapBroadcast is an outbound frame actually delivered to a channel.
	TapBroadcast TapKind = "broadcast"

	// Failures worth surfacing even though the client only sees a 4xxx frame.
	TapRateLimited TapKind = "rate-limited"
	TapError       TapKind = "error"
)

// TapEvent is one observed event. AppID is included so the inspector can
// filter multi-tenant deployments; SocketID identifies the client for every
// kind except TapBroadcast, which is channel-wide fan-out.
type TapEvent struct {
	Timestamp time.Time `json:"t"`
	Kind      TapKind   `json:"kind"`
	AppID     string    `json:"app_id"`
	SocketID  string    `json:"socket_id,omitempty"`
	Channel   string    `json:"channel,omitempty"`
	Message   string    `json:"message,omitempty"` // raw JSON frame, where one exists
	Detail    string    `json:"detail,omitempty"`  // error text or reason, kind-dependent
}

// NewTap allocates a tap with a recent-events ring of `bufferSize` slots.
// The tap is created disabled; call SetEnabled(true) to start capturing.
func NewTap(bufferSize int) *Tap {
	if bufferSize <= 0 {
		bufferSize = 500
	}
	return &Tap{
		subscribers: make(map[int]chan TapEvent),
		ring:        make([]TapEvent, bufferSize),
		cap:         bufferSize,
	}
}

func (t *Tap) SetEnabled(on bool) { t.enabled.Store(on) }
func (t *Tap) Enabled() bool      { return t.enabled.Load() }

// Publish records an outbound broadcast. Called from Channel.Broadcast — the
// hottest tap call site, hence the dedicated shim over Emit. No-op when disabled.
func (t *Tap) Publish(appID, channel, message string) {
	t.Emit(TapEvent{Kind: TapBroadcast, AppID: appID, Channel: channel, Message: message})
}

// Emit records any observed event. Timestamp is stamped here so call sites
// don't have to. No-op when the tap is nil or disabled, so callers can fire
// unconditionally without a feature-flag check.
func (t *Tap) Emit(ev TapEvent) {
	if t == nil || !t.enabled.Load() {
		return
	}
	ev.Timestamp = time.Now()

	t.ringMu.Lock()
	t.ring[t.idx] = ev
	t.idx = (t.idx + 1) % t.cap
	t.ringMu.Unlock()

	t.mu.RLock()
	for _, ch := range t.subscribers {
		select {
		case ch <- ev:
		default:
			// Slow consumer; drop rather than block the broadcast path.
		}
	}
	t.mu.RUnlock()
}

// Subscribe returns a channel of future events plus a cleanup function. The
// channel is buffered; slow consumers see drops, not backpressure.
func (t *Tap) Subscribe(buffer int) (<-chan TapEvent, func()) {
	if buffer <= 0 {
		buffer = 64
	}
	ch := make(chan TapEvent, buffer)
	t.mu.Lock()
	id := t.nextID
	t.nextID++
	t.subscribers[id] = ch
	t.mu.Unlock()
	return ch, func() {
		t.mu.Lock()
		delete(t.subscribers, id)
		t.mu.Unlock()
		close(ch)
	}
}

// Recent returns the most recent events, newest last.
func (t *Tap) Recent() []TapEvent {
	t.ringMu.Lock()
	defer t.ringMu.Unlock()
	out := make([]TapEvent, 0, t.cap)
	// The ring may be partially full. Detect by zero timestamp.
	// Walk from idx (oldest position) around.
	for i := 0; i < t.cap; i++ {
		ev := t.ring[(t.idx+i)%t.cap]
		if ev.Timestamp.IsZero() {
			continue
		}
		out = append(out, ev)
	}
	return out
}
