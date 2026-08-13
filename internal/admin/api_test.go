package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// apiCall issues a request against the JSON API. token != "" sends a bearer
// header; otherwise the request is unauthenticated apart from cookies.
func apiCall(t *testing.T, baseURL, method, path, token string, body any) (*http.Response, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, baseURL+"/_reverb/api"+path, rdr)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })

	raw, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("%s %s: response is not a JSON object (%s): %s", method, path, err, raw)
		}
	}
	return resp, out
}

// newAPITestServer builds a token-protected admin server. Basic auth is on so
// the open-mode CSRF bypass doesn't mask token behaviour.
func newAPITestServer(t *testing.T, token string) (*Server, string) {
	t.Helper()
	s, srv, _ := newTestServer(t, "admin", "hunter2", true)
	s.Auth.APIToken = token
	t.Cleanup(srv.Close)
	return s, srv.URL
}

func TestAPI_RequiresAuth(t *testing.T) {
	_, url := newAPITestServer(t, "tok-abc")

	resp, body := apiCall(t, url, "GET", "/apps", "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	// A script must get JSON, never a redirect to the HTML login page.
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("content-type = %q, want JSON", ct)
	}
	if body["error"] == nil {
		t.Fatalf("no error field in body: %v", body)
	}
}

func TestAPI_RejectsWrongToken(t *testing.T) {
	_, url := newAPITestServer(t, "tok-abc")

	resp, _ := apiCall(t, url, "GET", "/apps", "tok-wrong", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
}

// An unset token must not turn every request into an authenticated one.
func TestAPI_EmptyTokenNeverAuthenticates(t *testing.T) {
	_, url := newAPITestServer(t, "")

	for _, header := range []string{"", "Bearer ", "Bearer x"} {
		req, _ := http.NewRequest("GET", url+"/_reverb/api/apps", nil)
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("Authorization=%q gave %d, want 401", header, resp.StatusCode)
		}
	}
}

func TestAPI_MetaReportsVersion(t *testing.T) {
	s, url := newAPITestServer(t, "tok")
	s.Version = "v1.2.3"

	_, body := apiCall(t, url, "GET", "/meta", "tok", nil)
	if body["version"] != "v1.2.3" {
		t.Fatalf("version = %v, want v1.2.3", body["version"])
	}
}

// A blank version must not render as an empty field — clients and the UI both
// read that as a bug rather than as missing build metadata.
func TestAPI_MetaVersionFallsBackToUnknown(t *testing.T) {
	_, url := newAPITestServer(t, "tok") // Version left unset

	_, body := apiCall(t, url, "GET", "/meta", "tok", nil)
	if body["version"] != "unknown" {
		t.Fatalf("version = %v, want unknown", body["version"])
	}
}

// Open mode leaves the HTML UI unauthenticated, but a configured token must
// still gate the API — otherwise setting one is a silent no-op.
func TestAPI_TokenGatesAPIEvenInOpenMode(t *testing.T) {
	s, srv, _ := newTestServer(t, "", "", false)
	defer srv.Close()
	s.Auth.APIToken = "tok"

	resp, _ := apiCall(t, srv.URL, "GET", "/apps", "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 for a tokenless call in open mode", resp.StatusCode)
	}
	resp, _ = apiCall(t, srv.URL, "GET", "/apps", "tok", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 with the token", resp.StatusCode)
	}

	// The HTML dashboard stays open — the token gates the API only.
	pageResp, err := http.Get(srv.URL + "/_reverb/")
	if err != nil {
		t.Fatal(err)
	}
	defer pageResp.Body.Close()
	if pageResp.StatusCode != http.StatusOK {
		t.Fatalf("dashboard status = %d, want 200 in open mode", pageResp.StatusCode)
	}
}

// With no token configured, open mode leaves the API open too.
func TestAPI_OpenModeWithoutTokenAllowsAccess(t *testing.T) {
	_, srv, _ := newTestServer(t, "", "", false)
	defer srv.Close()

	resp, _ := apiCall(t, srv.URL, "GET", "/apps", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}

func TestAPI_ListAppsIncludesLiveCountsAndReadOnly(t *testing.T) {
	_, url := newAPITestServer(t, "tok")

	resp, body := apiCall(t, url, "GET", "/apps", "tok", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %v", resp.StatusCode, body)
	}
	data, _ := body["data"].([]any)
	if len(data) != 1 {
		t.Fatalf("want 1 app, got %d: %v", len(data), body)
	}
	app := data[0].(map[string]any)
	if app["app_id"] != "config-app" {
		t.Fatalf("app_id = %v", app["app_id"])
	}
	if app["read_only"] != true {
		t.Fatalf("config-backed app should be read_only, got %v", app["read_only"])
	}
	for _, key := range []string{"connections", "channels", "secret"} {
		if _, ok := app[key]; !ok {
			t.Fatalf("missing %q in app view: %v", key, app)
		}
	}
}

func TestAPI_CreateThenGetApp(t *testing.T) {
	_, url := newAPITestServer(t, "tok")

	resp, body := apiCall(t, url, "POST", "/apps", "tok", map[string]any{
		"app_id": "new-app", "key": "nk", "secret": "ns",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, want 201: %v", resp.StatusCode, body)
	}
	// Unspecified fields should come back filled with the documented defaults.
	if body["ping_interval"].(float64) != 60 || body["activity_timeout"].(float64) != 30 {
		t.Fatalf("defaults not applied: %v", body)
	}
	if body["accept_client_events_from"] != "members" {
		t.Fatalf("accept_client_events_from = %v, want members", body["accept_client_events_from"])
	}
	if body["read_only"] != false {
		t.Fatalf("db-backed app should be writable: %v", body)
	}

	resp, body = apiCall(t, url, "GET", "/apps/new-app", "tok", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get status = %d: %v", resp.StatusCode, body)
	}
	if body["key"] != "nk" {
		t.Fatalf("key = %v", body["key"])
	}
}

func TestAPI_CreateValidation(t *testing.T) {
	_, url := newAPITestServer(t, "tok")

	cases := []struct {
		name    string
		payload map[string]any
		status  int
		wantSub string
	}{
		{
			name:    "missing required fields",
			payload: map[string]any{"app_id": "x"},
			status:  http.StatusUnprocessableEntity,
			wantSub: "key, secret",
		},
		{
			name:    "bad accept_client_events_from",
			payload: map[string]any{"app_id": "x", "key": "k", "secret": "s", "accept_client_events_from": "nobody"},
			status:  http.StatusUnprocessableEntity,
			wantSub: "accept_client_events_from",
		},
		{
			name:    "unknown field is a typo, not a silent no-op",
			payload: map[string]any{"app_id": "x", "key": "k", "secret": "s", "ping_intervall": 5},
			status:  http.StatusBadRequest,
			wantSub: "ping_intervall",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := apiCall(t, url, "POST", "/apps", "tok", tc.payload)
			if resp.StatusCode != tc.status {
				t.Fatalf("status = %d, want %d: %v", resp.StatusCode, tc.status, body)
			}
			msg, _ := body["error"].(string)
			if !strings.Contains(msg, tc.wantSub) {
				t.Fatalf("error = %q, want it to mention %q", msg, tc.wantSub)
			}
		})
	}
}

func TestAPI_CreateDuplicateConflicts(t *testing.T) {
	_, url := newAPITestServer(t, "tok")

	// config-app already exists in the static store.
	resp, body := apiCall(t, url, "POST", "/apps", "tok", map[string]any{
		"app_id": "config-app", "key": "other", "secret": "s",
	})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %v", resp.StatusCode, body)
	}
}

func TestAPI_PatchOnlyTouchesSuppliedFields(t *testing.T) {
	_, url := newAPITestServer(t, "tok")
	apiCall(t, url, "POST", "/apps", "tok", map[string]any{
		"app_id": "p", "key": "pk", "secret": "ps", "ping_interval": 15,
	})

	resp, body := apiCall(t, url, "PATCH", "/apps/p", "tok", map[string]any{
		"activity_timeout": 99,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %v", resp.StatusCode, body)
	}
	if body["activity_timeout"].(float64) != 99 {
		t.Fatalf("activity_timeout not applied: %v", body)
	}
	if body["ping_interval"].(float64) != 15 {
		t.Fatalf("ping_interval should have been left alone, got %v", body["ping_interval"])
	}
	if body["secret"] != "ps" {
		t.Fatalf("secret should have been left alone, got %v", body["secret"])
	}
}

func TestAPI_PatchConfigBackedAppIsReadOnly(t *testing.T) {
	s, url := newAPITestServer(t, "tok")

	resp, body := apiCall(t, url, "PATCH", "/apps/config-app", "tok", map[string]any{"secret": "hijacked"})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %v", resp.StatusCode, body)
	}
	// The rejected write must not have mutated the in-memory config entry.
	app, err := s.Apps.FindByID("config-app")
	if err != nil {
		t.Fatal(err)
	}
	if app.Secret != "s1" {
		t.Fatalf("config app secret was mutated to %q despite the 409", app.Secret)
	}
}

func TestAPI_RotateSecretChangesOnlyTheSecret(t *testing.T) {
	_, url := newAPITestServer(t, "tok")
	apiCall(t, url, "POST", "/apps", "tok", map[string]any{
		"app_id": "r", "key": "rk", "secret": "old-secret",
	})

	resp, body := apiCall(t, url, "POST", "/apps/r/rotate-secret", "tok", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %v", resp.StatusCode, body)
	}
	newSecret, _ := body["secret"].(string)
	if newSecret == "" || newSecret == "old-secret" {
		t.Fatalf("secret not rotated: %v", body)
	}
	if body["key"] != "rk" {
		t.Fatalf("rotation changed the app key: %v", body["key"])
	}

	// And it must be the value the store now serves.
	_, after := apiCall(t, url, "GET", "/apps/r", "tok", nil)
	if after["secret"] != newSecret {
		t.Fatalf("stored secret %v != returned %v", after["secret"], newSecret)
	}
}

func TestAPI_RotateSecretOnConfigAppConflicts(t *testing.T) {
	_, url := newAPITestServer(t, "tok")

	resp, _ := apiCall(t, url, "POST", "/apps/config-app/rotate-secret", "tok", nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("status = %d, want 409", resp.StatusCode)
	}
}

func TestAPI_DeleteApp(t *testing.T) {
	_, url := newAPITestServer(t, "tok")
	apiCall(t, url, "POST", "/apps", "tok", map[string]any{
		"app_id": "d", "key": "dk", "secret": "ds",
	})

	resp, _ := apiCall(t, url, "DELETE", "/apps/d", "tok", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", resp.StatusCode)
	}
	resp, _ = apiCall(t, url, "GET", "/apps/d", "tok", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("deleted app still readable: %d", resp.StatusCode)
	}
}

func TestAPI_UnknownAppIs404(t *testing.T) {
	_, url := newAPITestServer(t, "tok")

	for _, path := range []string{"/apps/nope", "/apps/nope/channels", "/apps/nope/connections"} {
		resp, _ := apiCall(t, url, "GET", path, "tok", nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404", path, resp.StatusCode)
		}
	}
}

func TestAPI_UnknownEndpointIsJSON404(t *testing.T) {
	_, url := newAPITestServer(t, "tok")

	resp, body := apiCall(t, url, "GET", "/does-not-exist", "tok", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
	if body["error"] == nil {
		t.Fatalf("want a JSON error body, got %v", body)
	}
}

// Cookie-authenticated mutations are CSRF-able; bearer ones are not. A caller
// with neither a token nor a CSRF header must be refused.
func TestAPI_CookieMutationRequiresCSRF(t *testing.T) {
	_, srv, _ := newTestServer(t, "admin", "hunter2", false)
	defer srv.Close()

	jar, err := cookieJar()
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar}
	form := strings.NewReader("user=admin&password=hunter2")
	loginResp, err := client.Post(srv.URL+"/_reverb/login", "application/x-www-form-urlencoded", form)
	if err != nil {
		t.Fatal(err)
	}
	_ = loginResp.Body.Close()

	payload := strings.NewReader(`{"app_id":"c","key":"ck","secret":"cs"}`)
	req, _ := http.NewRequest("POST", srv.URL+"/_reverb/api/apps", payload)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 for a cookie mutation with no CSRF token", resp.StatusCode)
	}

	// With the token from /meta it should go through.
	metaResp, err := client.Get(srv.URL + "/_reverb/api/meta")
	if err != nil {
		t.Fatal(err)
	}
	var meta map[string]any
	if err := json.NewDecoder(metaResp.Body).Decode(&meta); err != nil {
		t.Fatal(err)
	}
	_ = metaResp.Body.Close()
	csrf, _ := meta["csrf_token"].(string)
	if csrf == "" {
		t.Fatal("no csrf_token in /meta for a session-authenticated caller")
	}

	req, _ = http.NewRequest("POST", srv.URL+"/_reverb/api/apps", strings.NewReader(`{"app_id":"c","key":"ck","secret":"cs"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", csrf)
	resp2, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, want 201 with a valid CSRF token", resp2.StatusCode)
	}
}

// The HTML page's stream is cookie-gated and redirects; the API alias must
// work with a bearer token so scripts can tail events.
func TestAPI_EventsStreamAcceptsBearerToken(t *testing.T) {
	s, srv, _ := newTestServer(t, "admin", "hunter2", true)
	defer srv.Close()
	s.Auth.APIToken = "tok"

	// Baseline: the HTML route bounces a bearer-only caller to the login page.
	htmlReq, _ := http.NewRequest("GET", srv.URL+"/_reverb/inspector/stream", nil)
	htmlReq.Header.Set("Authorization", "Bearer tok")
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	htmlResp, err := noRedirect.Do(htmlReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = htmlResp.Body.Close()
	if htmlResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("HTML stream status = %d, want 303 for a bearer-only caller", htmlResp.StatusCode)
	}

	// The API alias streams instead of redirecting.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/_reverb/api/events", nil)
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("stream request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type = %q, want text/event-stream", ct)
	}
}

// Without --inspector there is no tap, so the alias must not exist.
func TestAPI_EventsStreamAbsentWithoutInspector(t *testing.T) {
	s, srv, _ := newTestServer(t, "", "", false) // withInspector = false
	defer srv.Close()
	s.Auth.APIToken = "tok"

	resp, body := apiCall(t, srv.URL, "GET", "/events", "tok", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 when the inspector is off", resp.StatusCode)
	}
	if body["error"] == nil {
		t.Fatalf("want a JSON error body, got %v", body)
	}
}

func TestAPI_MetricsAndChannels(t *testing.T) {
	_, url := newAPITestServer(t, "tok")

	resp, body := apiCall(t, url, "GET", "/metrics", "tok", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("metrics status = %d", resp.StatusCode)
	}
	for _, key := range []string{"open_connections", "channels", "apps", "uptime", "totals"} {
		if _, ok := body[key]; !ok {
			t.Fatalf("metrics missing %q: %v", key, body)
		}
	}

	// Empty collections must serialise as [] so clients can map over them.
	resp, body = apiCall(t, url, "GET", "/channels", "tok", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("channels status = %d", resp.StatusCode)
	}
	if data, ok := body["data"].([]any); !ok || data == nil {
		t.Fatalf("channels data should be an array, got %#v", body["data"])
	}
}
