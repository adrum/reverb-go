package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/laravel/reverb-go/internal/apps"
	"github.com/laravel/reverb-go/internal/pusher"
)

func limitServer(t *testing.T, max int) *httptest.Server {
	t.Helper()
	app := &apps.Application{ID: "local", Key: "app-key", Secret: "app-secret"}
	channels := pusher.NewChannelManager()
	api := &HTTPServer{
		Apps:       apps.NewManager([]*apps.Application{app}),
		Channels:   channels,
		Registry:   pusher.NewRegistry(),
		Dispatcher: &pusher.Dispatcher{Channels: channels},
		// Deliberately left unsigned in these tests: the limit has to bite
		// before the signature is checked, so an unsigned request is exactly
		// the case that matters.
		MaxRequestSize: max,
		Log:            slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	srv := httptest.NewServer(api.Mux())
	t.Cleanup(srv.Close)
	return srv
}

func post(t *testing.T, srv *httptest.Server, path, body string) (int, string) {
	t.Helper()
	resp, err := http.Post(srv.URL+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post %s: %v", path, err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(out))
}

// The body must be read before the signature can be verified — the signature
// covers its MD5 — so without a cap an unauthenticated caller can make the
// server buffer an arbitrarily large request.
func TestAPIRejectsBodiesOverTheLimit(t *testing.T) {
	srv := limitServer(t, 1000)

	status, body := post(t, srv, "/apps/local/events", strings.Repeat("x", 1001))
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413 (body %q)", status, body)
	}
	if body != "Payload too large." {
		t.Errorf("body = %q, want Reverb's wording", body)
	}
}

// An oversized body must not reach signature verification, let alone a handler.
func TestOversizedBodyIsRejectedBeforeAuth(t *testing.T) {
	srv := limitServer(t, 1000)

	// Unsigned and oversized: the size check wins, so the caller learns the
	// request was too big rather than being told the signature was wrong.
	status, _ := post(t, srv, "/apps/local/events", strings.Repeat("x", 5000))
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", status)
	}

	// Unsigned and within the limit still fails on the signature.
	status, _ = post(t, srv, "/apps/local/events", `{"name":"a","channel":"b","data":"{}"}`)
	if status != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 for an unsigned request", status)
	}
}

func TestAPILimitDefaultsWhenUnset(t *testing.T) {
	srv := limitServer(t, 0) // unset

	if status, _ := post(t, srv, "/apps/local/events", strings.Repeat("x", defaultMaxRequestSize+1)); status != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413 at the default limit", status)
	}
	if status, _ := post(t, srv, "/apps/local/events", strings.Repeat("x", 100)); status == http.StatusRequestEntityTooLarge {
		t.Fatal("a small body was rejected as too large")
	}
}

// Reverb answers the health check with a body, not just a status, so probes
// that match on content work the same against either server.
func TestHealthCheckBody(t *testing.T) {
	srv := limitServer(t, 0)

	resp, err := http.Get(srv.URL + "/up")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if strings.TrimSpace(string(body)) != `{"health":"OK"}` {
		t.Fatalf("body = %q, want {\"health\":\"OK\"}", body)
	}
}

// newTestHTTP starts an API-only server and returns its base URL.
func newTestHTTP(t *testing.T, api *HTTPServer) string {
	t.Helper()
	srv := httptest.NewServer(api.Mux())
	t.Cleanup(srv.Close)
	return srv.URL
}
