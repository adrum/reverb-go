package pusher

import (
	"sync"
	"sync/atomic"
	"time"
)

// Tap is an optional message bus that mirrors every broadcast to in-process
// subscribers (the admin UI's inspector page). It's behind a feature flag
// because the cost is one extra channel send per broadcast plus the memory
// footprint of the recent-events ring.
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

// TapEvent is one observed broadcast. AppID is included so the inspector can
// filter multi-tenant deployments.
type TapEvent struct {
	Timestamp time.Time `json:"t"`
	AppID     string    `json:"app_id"`
	Channel   string    `json:"channel"`
	Message   string    `json:"message"` // raw JSON frame sent to subscribers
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

// Publish is called from Channel.Broadcast. No-op when disabled.
func (t *Tap) Publish(appID, channel, message string) {
	if t == nil || !t.enabled.Load() {
		return
	}
	ev := TapEvent{Timestamp: time.Now(), AppID: appID, Channel: channel, Message: message}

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
