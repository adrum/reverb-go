package server

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/laravel/reverb-go/internal/apps"
	"github.com/laravel/reverb-go/internal/pusher"
)

// signedPublish builds a correctly signed events request whose auth_timestamp
// is `age` in the past.
func signedPublish(t *testing.T, base, body string, age time.Duration) string {
	t.Helper()
	const path = "/apps/local/events"
	sum := md5.Sum([]byte(body))
	params := url.Values{
		"auth_key":       {"app-key"},
		"auth_timestamp": {strconv.FormatInt(time.Now().Add(-age).Unix(), 10)},
		"auth_version":   {"1.0"},
		"body_md5":       {hex.EncodeToString(sum[:])},
	}
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+params.Get(k))
	}
	query := strings.Join(parts, "&")
	sig := pusher.HTTPSignature("app-secret", http.MethodPost, path, query)
	return fmt.Sprintf("%s%s?%s&auth_signature=%s", base, path, query, sig)
}

func graceServer(t *testing.T, grace int) string {
	t.Helper()
	app := &apps.Application{ID: "local", Key: "app-key", Secret: "app-secret"}
	channels := pusher.NewChannelManager()
	api := &HTTPServer{
		Apps:               apps.NewManager([]*apps.Application{app}),
		Channels:           channels,
		Registry:           pusher.NewRegistry(),
		Dispatcher:         &pusher.Dispatcher{Channels: channels},
		AuthTimestampGrace: grace,
		Log:                slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	srv := newTestHTTP(t, api)
	return srv
}

func publish(t *testing.T, rawURL, body string) int {
	t.Helper()
	resp, err := http.Post(rawURL, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// Reverb never compares auth_timestamp to the clock, so a captured signed
// request replays forever. Off by default to stay drop-in.
func TestStaleSignatureAcceptedWhenGraceIsUnset(t *testing.T) {
	base := graceServer(t, 0)
	body := `{"name":"A","channel":"c","data":"{}"}`

	if got := publish(t, signedPublish(t, base, body, 2*time.Hour), body); got != http.StatusOK {
		t.Fatalf("status = %d, want 200 — the default must match Reverb", got)
	}
}

func TestStaleSignatureRejectedWhenGraceIsSet(t *testing.T) {
	base := graceServer(t, 600)
	body := `{"name":"A","channel":"c","data":"{}"}`

	if got := publish(t, signedPublish(t, base, body, 601*time.Second), body); got != http.StatusUnauthorized {
		t.Fatalf("stale request answered %d, want 401", got)
	}
	if got := publish(t, signedPublish(t, base, body, 10*time.Second), body); got != http.StatusOK {
		t.Fatalf("fresh request answered %d, want 200", got)
	}
}

// A clock running ahead is refused the same way, so the window can't be
// sidestepped with a future timestamp.
func TestFutureTimestampRejected(t *testing.T) {
	base := graceServer(t, 600)
	body := `{"name":"A","channel":"c","data":"{}"}`

	if got := publish(t, signedPublish(t, base, body, -601*time.Second), body); got != http.StatusUnauthorized {
		t.Fatalf("future-dated request answered %d, want 401", got)
	}
}

func TestMissingTimestampRejectedWhenGraceIsSet(t *testing.T) {
	base := graceServer(t, 600)
	// Signed without auth_timestamp at all.
	const path = "/apps/local/events"
	query := "auth_key=app-key&auth_version=1.0"
	sig := pusher.HTTPSignature("app-secret", http.MethodGet, path, query)

	resp, err := http.Get(base + path + "?" + query + "&auth_signature=" + sig)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Fatal("a request with no timestamp was accepted while a grace was configured")
	}
}
