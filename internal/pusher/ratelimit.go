package pusher

import (
	"sync"
	"time"
)

// rateLimiter implements Reverb's fixed-window counter: at most maxAttempts
// hits per decay-seconds window. Matches Laravel's RateLimiter semantics —
// the window resets when the first hit's TTL expires.
type rateLimiter struct {
	mu       sync.Mutex
	count    int
	resetAt  time.Time
}

// Allow increments the counter; returns false if the current window is over
// the cap. Caller supplies max+decay each call so per-app config changes are
// picked up immediately.
func (r *rateLimiter) Allow(max int, decay time.Duration) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if now.After(r.resetAt) {
		r.count = 0
		r.resetAt = now.Add(decay)
	}
	if r.count >= max {
		return false
	}
	r.count++
	return true
}

// RateLimitedConnection wraps the per-connection counter used by the WS server.
type RateLimitedConnection struct {
	conn    Connection
	limiter rateLimiter
}

func NewRateLimitedConnection(c Connection) *RateLimitedConnection {
	return &RateLimitedConnection{conn: c}
}

// Check returns (allowed, terminate). If allowed is false and terminate is true,
// the caller should close the underlying connection. When the app has no rate
// limit, always returns (true, false).
func (r *RateLimitedConnection) Check() (allowed, terminate bool) {
	rl := r.conn.App().RateLimiting
	if rl == nil || !rl.Enabled {
		return true, false
	}
	max := rl.MaxAttempts
	if max <= 0 {
		max = 60
	}
	decay := time.Duration(rl.DecaySeconds) * time.Second
	if decay <= 0 {
		decay = time.Minute
	}
	if r.limiter.Allow(max, decay) {
		return true, false
	}
	return false, rl.TerminateOnLimit
}
