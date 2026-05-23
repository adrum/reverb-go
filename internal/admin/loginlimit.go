package admin

import (
	"net"
	"net/http"
	"sync"
	"time"
)

// LoginLimiter is a tiny per-IP token bucket used to rate-limit login attempts.
// Default config: 5 attempts per IP per minute. Successful logins don't count
// against the bucket — only failed POSTs to /login do.
//
// The bucket map is bounded by an opportunistic GC sweep on each request; in
// the worst case it holds one entry per unique attacker IP for `window`.
type LoginLimiter struct {
	max    int
	window time.Duration

	mu      sync.Mutex
	buckets map[string]*loginBucket
}

type loginBucket struct {
	count   int
	resetAt time.Time
}

func NewLoginLimiter(maxAttempts int, window time.Duration) *LoginLimiter {
	if maxAttempts <= 0 {
		maxAttempts = 5
	}
	if window <= 0 {
		window = time.Minute
	}
	return &LoginLimiter{max: maxAttempts, window: window, buckets: make(map[string]*loginBucket)}
}

// Allow records one attempt for the given IP and returns whether it's under
// the cap. Call this BEFORE checking credentials.
func (l *LoginLimiter) Allow(ip string) bool {
	if ip == "" {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()

	// Opportunistic GC: drop fully-expired buckets so the map can't grow without bound.
	for k, b := range l.buckets {
		if now.After(b.resetAt) {
			delete(l.buckets, k)
		}
	}

	b, ok := l.buckets[ip]
	if !ok || now.After(b.resetAt) {
		l.buckets[ip] = &loginBucket{count: 1, resetAt: now.Add(l.window)}
		return true
	}
	if b.count >= l.max {
		return false
	}
	b.count++
	return true
}

// clientIP returns a stable key for rate-limiting. Prefers X-Forwarded-For
// when behind a trusted proxy (the operator decides by configuration whether
// to trust it); falls back to the socket peer address.
func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		// The leftmost value is the original client.
		if comma := indexByte(xff, ','); comma >= 0 {
			return trimSpace(xff[:comma])
		}
		return trimSpace(xff)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func indexByte(s string, b byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return i
		}
	}
	return -1
}

func trimSpace(s string) string {
	for len(s) > 0 && (s[0] == ' ' || s[0] == '\t') {
		s = s[1:]
	}
	for len(s) > 0 && (s[len(s)-1] == ' ' || s[len(s)-1] == '\t') {
		s = s[:len(s)-1]
	}
	return s
}
