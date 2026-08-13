package admin

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/laravel/reverb-go/internal/apps"
	"github.com/laravel/reverb-go/internal/pusher"
)

func newTestServer(t *testing.T, user, pass string, withInspector bool) (*Server, *httptest.Server, *apps.SQLStore) {
	t.Helper()
	dir := t.TempDir()
	db, err := apps.Open("sqlite://" + filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	static := apps.NewManager([]*apps.Application{{
		ID: "config-app", Key: "k1", Secret: "s1",
		PingInterval: 60, ActivityTimeout: 30,
		AllowedOrigins: []string{"*"}, MaxMessageSize: 10000,
	}})
	store := apps.NewMerged(static, db)

	metrics := pusher.NewMetrics(60)
	tap := pusher.NewTap(50)
	if withInspector {
		tap.SetEnabled(true)
	}
	channels := pusher.NewChannelManager()
	channels.Tap = tap
	registry := pusher.NewRegistry()

	s := &Server{
		Prefix: "/_reverb", Apps: store, Channels: channels, Registry: registry,
		Metrics:   metrics,
		Auth:      NewAuth(user, pass, false),
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		StartedAt: time.Now(),
	}
	if withInspector {
		s.Tap = tap
	}
	mux := http.NewServeMux()
	if err := s.Mount(mux); err != nil {
		t.Fatalf("mount: %v", err)
	}
	return s, httptest.NewServer(mux), db
}

func TestAdmin_OpenAccess_Dashboard(t *testing.T) {
	_, srv, _ := newTestServer(t, "", "", false)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/_reverb/")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	for _, want := range []string{"Dashboard", "Open connections"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("body missing %q", want)
		}
	}
	// Running without credentials must be called out on the page itself, not
	// just in the startup log. Asserted on the class rather than the wording so
	// the copy can be edited without breaking the test.
	if !strings.Contains(string(body), `class="banner"`) {
		t.Error("no open-access warning banner rendered")
	}
}

func TestAdmin_AuthRequired_RedirectsToLogin(t *testing.T) {
	_, srv, _ := newTestServer(t, "admin", "secret", false)
	defer srv.Close()

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Get(srv.URL + "/_reverb/")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("expected 303 redirect, got %d", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); !strings.HasPrefix(loc, "/_reverb/login") {
		t.Fatalf("redirected to %q", loc)
	}
}

func TestAdmin_LoginFlow(t *testing.T) {
	_, srv, _ := newTestServer(t, "admin", "secret", false)
	defer srv.Close()

	jar, _ := newCookieJar()
	client := &http.Client{Jar: jar, CheckRedirect: noRedirect}

	// Wrong password rejected.
	resp, _ := client.PostForm(srv.URL+"/_reverb/login", url.Values{"user": {"admin"}, "password": {"nope"}})
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200 with error, got %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "Invalid credentials") {
		t.Errorf("expected error message, got: %s", body)
	}

	// Correct credentials succeed.
	resp, _ = client.PostForm(srv.URL+"/_reverb/login", url.Values{"user": {"admin"}, "password": {"secret"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("expected redirect, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Cookie now grants access.
	client.CheckRedirect = nil
	resp, err := client.Get(srv.URL + "/_reverb/")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d after login", resp.StatusCode)
	}
}

func TestAdmin_AppCRUD(t *testing.T) {
	_, srv, _ := newTestServer(t, "", "", false)
	defer srv.Close()

	// Create.
	form := url.Values{
		"app_id": {"new-app"}, "key": {"new-key"}, "secret": {"new-secret"},
		"ping_interval": {"60"}, "activity_timeout": {"30"}, "max_message_size": {"10000"},
		"accept_client_events_from": {"members"},
		"allowed_origins":           {"*"},
	}
	resp, _ := (&http.Client{CheckRedirect: noRedirect}).PostForm(srv.URL+"/_reverb/apps/new", form)
	if resp.StatusCode != http.StatusSeeOther {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("create status=%d body=%s", resp.StatusCode, body)
	}
	resp.Body.Close()

	// List shows it.
	resp, _ = http.Get(srv.URL + "/_reverb/apps")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "new-app") {
		t.Fatalf("app list missing new-app: %s", body)
	}
	if !strings.Contains(string(body), "config-app") {
		t.Fatalf("app list missing config-app: %s", body)
	}
	// Config-backed apps must be visibly distinguished from editable ones, and
	// must not offer an edit affordance.
	if !strings.Contains(string(body), ">config<") {
		t.Fatalf("static app not marked as config-backed: %s", body)
	}
	if strings.Contains(string(body), "/apps/config-app/edit") {
		t.Fatalf("config-backed app should not offer an edit link: %s", body)
	}

	// Delete on a config-backed app must fail.
	resp, _ = (&http.Client{CheckRedirect: noRedirect}).Post(srv.URL+"/_reverb/apps/config-app/delete", "application/x-www-form-urlencoded", nil)
	// We render whatever the redirect target returned — but the underlying
	// Delete call should have returned ErrReadOnly; UI redirects regardless.
	// Confirm config-app still exists:
	resp.Body.Close()
	resp, _ = http.Get(srv.URL + "/_reverb/apps")
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "config-app") {
		t.Fatalf("config-app should not have been deleted")
	}

	// Delete the db-backed app.
	resp, _ = (&http.Client{CheckRedirect: noRedirect}).Post(srv.URL+"/_reverb/apps/new-app/delete", "application/x-www-form-urlencoded", nil)
	resp.Body.Close()
	resp, _ = http.Get(srv.URL + "/_reverb/apps")
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(body), "new-app") {
		t.Fatalf("db app should have been deleted: %s", body)
	}
}

func TestAdmin_InspectorStream(t *testing.T) {
	s, srv, _ := newTestServer(t, "", "", true)
	defer srv.Close()

	// Subscribe to SSE.
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/_reverb/inspector/stream", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}

	// Publish to a channel — the tap should mirror it onto our stream.
	go func() {
		time.Sleep(50 * time.Millisecond)
		s.Tap.Publish("config-app", "public-room", `{"event":"hi","data":"world"}`)
	}()

	buf := make([]byte, 4096)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if d, ok := resp.Body.(interface{ SetReadDeadline(time.Time) error }); ok {
			_ = d.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		}
		n, err := resp.Body.Read(buf)
		if n > 0 && strings.Contains(string(buf[:n]), `public-room`) {
			return
		}
		if err != nil {
			break
		}
	}
	t.Fatalf("did not see inspector event within 2s")
}

func TestAdmin_InspectorDisabledByDefault(t *testing.T) {
	_, srv, _ := newTestServer(t, "", "", false)
	defer srv.Close()
	resp, _ := http.Get(srv.URL + "/_reverb/inspector")
	if resp.StatusCode == 200 {
		t.Fatalf("inspector should not be mounted when flag is off")
	}
	resp.Body.Close()
}

// --- helpers --------------------------------------------------------------

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func newCookieJar() (http.CookieJar, error) {
	jar, err := cookieJar()
	return jar, err
}
