package admin

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestLoginLimiter_AllowsUntilCap(t *testing.T) {
	l := NewLoginLimiter(3, time.Minute)
	for i := 0; i < 3; i++ {
		if !l.Allow("1.2.3.4") {
			t.Fatalf("attempt %d should be allowed", i+1)
		}
	}
	if l.Allow("1.2.3.4") {
		t.Fatalf("4th attempt should be denied")
	}
}

func TestLoginLimiter_PerIPIsolation(t *testing.T) {
	l := NewLoginLimiter(2, time.Minute)
	for i := 0; i < 2; i++ {
		_ = l.Allow("1.1.1.1")
	}
	if l.Allow("1.1.1.1") {
		t.Fatalf("attacker IP should be locked out")
	}
	if !l.Allow("2.2.2.2") {
		t.Fatalf("different IP should not share the bucket")
	}
}

func TestLoginLimiter_WindowResets(t *testing.T) {
	l := NewLoginLimiter(2, 30*time.Millisecond)
	for i := 0; i < 2; i++ {
		_ = l.Allow("3.3.3.3")
	}
	if l.Allow("3.3.3.3") {
		t.Fatalf("should be at cap")
	}
	time.Sleep(40 * time.Millisecond)
	if !l.Allow("3.3.3.3") {
		t.Fatalf("should allow after window")
	}
}

// TestLogin_RateLimitedEndToEnd runs the actual /login POST and checks the
// 429 response after the cap, with the Retry-After header.
func TestLogin_RateLimitedEndToEnd(t *testing.T) {
	s, srv, _ := newTestServer(t, "admin", "secret", false)
	defer srv.Close()
	s.loginLimit = NewLoginLimiter(2, time.Minute)

	client := &http.Client{CheckRedirect: noRedirect}
	bad := url.Values{"user": {"admin"}, "password": {"wrong"}}
	for i := 0; i < 2; i++ {
		resp, _ := client.PostForm(srv.URL+"/_reverb/login", bad)
		resp.Body.Close()
	}
	resp, err := client.PostForm(srv.URL+"/_reverb/login", bad)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", resp.StatusCode)
	}
	if ra := resp.Header.Get("Retry-After"); !strings.Contains(ra, "60") {
		t.Errorf("Retry-After header missing or wrong: %q", ra)
	}
}
