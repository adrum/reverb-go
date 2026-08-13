package mcpsrv

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeReverb stands in for a running daemon: enough of the admin and Pusher
// APIs for the tools to exercise, with hooks to make each one fail.
type fakeReverb struct {
	mu sync.Mutex

	inspector   bool
	apps        []App
	channels    []Channel
	connections []Connection
	events      []Event // emitted live; zero timestamps are stamped at write time
	backlog     []Event // replayed with past timestamps, as the real ring does

	published []map[string]any // bodies received by the Pusher events endpoint
	created   []map[string]any
	patched   []map[string]any
	deleted   []string
}

func newFakeReverb() *fakeReverb {
	return &fakeReverb{
		inspector: true,
		apps: []App{{
			ID: "demo", Key: "demokey", Secret: "demosecret",
			PingInterval: 60, ActivityTimeout: 30, MaxMessageSize: 10000,
			AllowedOrigins: []string{"*"}, AcceptClientEventsFrom: "members",
			RateLimiting: &RateLimit{Enabled: true, MaxAttempts: 60, DecaySeconds: 60},
			Source:       "db", Connections: 1, Channels: 1,
		}},
		channels:    []Channel{{AppID: "demo", Name: "orders", Type: "public", Subscribers: 1}},
		connections: []Connection{{AppID: "demo", SocketID: "1.1", ConnectedAt: time.Now(), LastSeen: time.Now(), Channels: []string{"orders"}}},
	}
}

func (f *fakeReverb) start(t *testing.T) *Client {
	t.Helper()
	mux := http.NewServeMux()

	writeJSON := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}

	mux.HandleFunc("GET /_reverb/api/meta", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		writeJSON(w, 200, Meta{Version: "v1.2.3", AuthMode: "open", Inspector: f.inspector, Uptime: "3m0s"})
	})
	mux.HandleFunc("GET /_reverb/api/metrics", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		writeJSON(w, 200, map[string]any{
			"open_connections": len(f.connections), "channels": len(f.channels),
			"apps": len(f.apps), "uptime": "3m0s",
			"totals": map[string]any{"messages_received": 7, "messages_sent": 9, "broadcasts": 2},
		})
	})
	mux.HandleFunc("GET /_reverb/api/apps", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		writeJSON(w, 200, map[string]any{"data": f.apps})
	})
	mux.HandleFunc("GET /_reverb/api/apps/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, a := range f.apps {
			if a.ID == r.PathValue("id") {
				writeJSON(w, 200, a)
				return
			}
		}
		writeJSON(w, 404, map[string]string{"error": "no such application"})
	})
	mux.HandleFunc("POST /_reverb/api/apps", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.created = append(f.created, in)
		writeJSON(w, 201, App{
			ID: fmt.Sprint(in["app_id"]), Key: fmt.Sprint(in["key"]), Secret: fmt.Sprint(in["secret"]),
			Source: "db",
		})
	})
	mux.HandleFunc("PATCH /_reverb/api/apps/{id}", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.patched = append(f.patched, in)
		if r.PathValue("id") != "demo" {
			writeJSON(w, 409, map[string]string{"error": "application is config-backed and cannot be modified"})
			return
		}
		// Echo the stored app with the patch applied, as the real API does.
		app := f.apps[0]
		if v, ok := in["ping_interval"]; ok {
			app.PingInterval = int(v.(float64))
		}
		if v, ok := in["accept_client_events_from"]; ok {
			app.AcceptClientEventsFrom = v.(string)
		}
		writeJSON(w, 200, app)
	})
	mux.HandleFunc("DELETE /_reverb/api/apps/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.deleted = append(f.deleted, r.PathValue("id"))
		w.WriteHeader(204)
	})
	mux.HandleFunc("POST /_reverb/api/apps/{id}/rotate-secret", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.PathValue("id") != "demo" {
			writeJSON(w, 409, map[string]string{"error": "application is config-backed and cannot be modified"})
			return
		}
		writeJSON(w, 200, App{ID: "demo", Key: "demokey", Secret: "rotated-secret", Source: "db"})
	})
	mux.HandleFunc("GET /_reverb/api/channels", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		writeJSON(w, 200, map[string]any{"data": f.channels})
	})
	mux.HandleFunc("GET /_reverb/api/connections", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		writeJSON(w, 200, map[string]any{"data": f.connections})
	})
	mux.HandleFunc("GET /_reverb/api/events", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		on := f.inspector
		evs := append(append([]Event(nil), f.backlog...), f.events...)
		f.mu.Unlock()
		if !on {
			writeJSON(w, 404, map[string]string{"error": "no such endpoint"})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		flusher, _ := w.(http.Flusher)
		for _, ev := range evs {
			// The daemon stamps every event as it publishes; anything the test
			// left unstamped is "happening now".
			if ev.Timestamp.IsZero() {
				ev.Timestamp = time.Now()
			}
			b, _ := json.Marshal(ev)
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		if flusher != nil {
			flusher.Flush()
		}
		<-r.Context().Done() // hold open until the caller's window closes
	})
	mux.HandleFunc("POST /apps/{id}/events", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		q := r.URL.Query()
		if q.Get("auth_signature") == "" || q.Get("auth_key") == "" || q.Get("body_md5") == "" {
			writeJSON(w, 401, map[string]string{"error": "unsigned request"})
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.published = append(f.published, in)
		writeJSON(w, 200, map[string]any{})
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return NewClient(srv.URL, "/_reverb", "", "")
}

// session wires an MCP client to the tool server over the SDK's in-memory
// transport, so tests exercise the real protocol rather than the handlers.
func session(t *testing.T, c *Client) *mcp.ClientSession {
	t.Helper()
	serverT, clientT := mcp.NewInMemoryTransports()
	srv := New(c, "test")
	ctx := context.Background()
	go func() { _ = srv.Run(ctx, serverT) }()

	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// call invokes a tool and decodes its structured output into out.
func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, out any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("call %s: %v", name, err)
	}
	if out != nil && !res.IsError {
		b, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatalf("marshal %s output: %v", name, err)
		}
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("decode %s output (%s): %v", name, b, err)
		}
	}
	return res
}

func errText(res *mcp.CallToolResult) string {
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return sb.String()
}

func TestToolsAreAdvertised(t *testing.T) {
	cs := session(t, newFakeReverb().start(t))

	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, tool := range res.Tools {
		got[tool.Name] = true
		if tool.Description == "" {
			t.Errorf("tool %q has no description; the model relies on it to choose", tool.Name)
		}
	}
	for _, want := range []string{
		"server_status", "list_apps", "create_app", "rotate_app_secret", "delete_app",
		"list_channels", "list_connections", "watch_events", "diagnose", "publish_test_event",
	} {
		if !got[want] {
			t.Errorf("tool %q not advertised", want)
		}
	}
}

func TestServerStatus(t *testing.T) {
	cs := session(t, newFakeReverb().start(t))

	var out statusOutput
	call(t, cs, "server_status", nil, &out)
	if out.Version != "v1.2.3" || out.Apps != 1 || out.OpenConnections != 1 {
		t.Fatalf("unexpected status: %+v", out)
	}
	if out.Note != "" {
		t.Fatalf("no note expected when the inspector is on: %q", out.Note)
	}
}

// With the inspector off, status should say so — it's the reason watch_events
// and diagnose will come back empty.
func TestServerStatusFlagsDisabledInspector(t *testing.T) {
	f := newFakeReverb()
	f.inspector = false
	cs := session(t, f.start(t))

	var out statusOutput
	call(t, cs, "server_status", nil, &out)
	if !strings.Contains(out.Note, "--inspector") {
		t.Fatalf("note should point at --inspector, got %q", out.Note)
	}
}

func TestCreateAppGeneratesCredentialsAndEnv(t *testing.T) {
	f := newFakeReverb()
	cs := session(t, f.start(t))

	var out appWithEnv
	call(t, cs, "create_app", map[string]any{"app_id": "shop"}, &out)

	if out.App.Key == "" || out.App.Secret == "" {
		t.Fatalf("credentials not generated: %+v", out.App)
	}
	if out.App.Key == out.App.Secret {
		t.Fatal("key and secret must not be the same value")
	}
	for _, want := range []string{"REVERB_APP_ID=shop", "REVERB_APP_KEY=", "VITE_REVERB_APP_KEY"} {
		if !strings.Contains(out.Env, want) {
			t.Errorf(".env block missing %q:\n%s", want, out.Env)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.created) != 1 || f.created[0]["app_id"] != "shop" {
		t.Fatalf("server did not receive the create: %v", f.created)
	}
}

func TestCreateAppRespectsSuppliedCredentials(t *testing.T) {
	cs := session(t, newFakeReverb().start(t))

	var out appWithEnv
	call(t, cs, "create_app", map[string]any{
		"app_id": "shop", "key": "mykey", "secret": "mysecret",
	}, &out)

	if out.App.Key != "mykey" || out.App.Secret != "mysecret" {
		t.Fatalf("supplied credentials were overwritten: %+v", out.App)
	}
}

// An agent asked to change a timeout has to be able to read the current one,
// so the full configuration must come back — including rate limiting.
func TestListAppsExposesFullConfiguration(t *testing.T) {
	cs := session(t, newFakeReverb().start(t))

	var apps []App
	call(t, cs, "list_apps", nil, &apps)
	if len(apps) != 1 {
		t.Fatalf("want 1 app, got %d", len(apps))
	}
	a := apps[0]
	if a.PingInterval != 60 || a.ActivityTimeout != 30 || a.MaxMessageSize != 10000 {
		t.Fatalf("tunables missing from the view: %+v", a)
	}
	if a.AcceptClientEventsFrom != "members" {
		t.Fatalf("accept_client_events_from = %q", a.AcceptClientEventsFrom)
	}
	if a.RateLimiting == nil || !a.RateLimiting.Enabled || a.RateLimiting.MaxAttempts != 60 {
		t.Fatalf("rate limiting not surfaced: %+v", a.RateLimiting)
	}
}

func TestCreateAppAcceptsFullConfiguration(t *testing.T) {
	f := newFakeReverb()
	cs := session(t, f.start(t))

	call(t, cs, "create_app", map[string]any{
		"app_id": "shop", "ping_interval": 30, "activity_timeout": 15,
		"max_message_size": 2048, "max_connections": 100,
		"accept_client_events_from": "none",
		"allowed_origins":           []string{"*.test"},
		"rate_limiting": map[string]any{
			"enabled": true, "max_attempts": 10, "decay_seconds": 30, "terminate_on_limit": true,
		},
	}, nil)

	f.mu.Lock()
	defer f.mu.Unlock()
	got := f.created[0]
	for key, want := range map[string]any{
		"ping_interval": 30.0, "activity_timeout": 15.0,
		"max_message_size": 2048.0, "max_connections": 100.0,
		"accept_client_events_from": "none",
	} {
		if got[key] != want {
			t.Errorf("%s = %v, want %v", key, got[key], want)
		}
	}
	rl, ok := got["rate_limiting"].(map[string]any)
	if !ok || rl["max_attempts"] != 10.0 || rl["terminate_on_limit"] != true {
		t.Fatalf("rate_limiting not forwarded: %v", got["rate_limiting"])
	}
}

// Omitted fields must not be sent at all — the admin API applies its own
// defaults for absent keys, and a zero would override them.
func TestCreateAppOmitsUnsetTunables(t *testing.T) {
	f := newFakeReverb()
	cs := session(t, f.start(t))

	call(t, cs, "create_app", map[string]any{"app_id": "shop"}, nil)

	f.mu.Lock()
	defer f.mu.Unlock()
	for _, key := range []string{"ping_interval", "activity_timeout", "max_message_size", "max_connections", "rate_limiting"} {
		if _, present := f.created[0][key]; present {
			t.Errorf("%q was sent despite not being supplied; the server's default would be overridden", key)
		}
	}
}

func TestUpdateAppSendsOnlySuppliedFields(t *testing.T) {
	f := newFakeReverb()
	cs := session(t, f.start(t))

	var out appWithEnv
	call(t, cs, "update_app", map[string]any{"app_id": "demo", "ping_interval": 15}, &out)

	f.mu.Lock()
	defer f.mu.Unlock()
	patch := f.patched[0]
	if patch["ping_interval"] != 15.0 {
		t.Fatalf("ping_interval = %v", patch["ping_interval"])
	}
	if len(patch) != 1 {
		t.Fatalf("patch should carry only the supplied field, got %v", patch)
	}
	if out.App.PingInterval != 15 {
		t.Fatalf("updated app not returned: %+v", out.App)
	}
	if out.App.AcceptClientEventsFrom != "members" {
		t.Fatalf("unsupplied field was clobbered: %+v", out.App)
	}
}

func TestUpdateAppRejectsEmptyPatch(t *testing.T) {
	cs := session(t, newFakeReverb().start(t))

	res := call(t, cs, "update_app", map[string]any{"app_id": "demo"}, nil)
	if !res.IsError {
		t.Fatal("expected an error when no fields were supplied")
	}
}

func TestUpdateAppSurfacesReadOnlyConflict(t *testing.T) {
	cs := session(t, newFakeReverb().start(t))

	res := call(t, cs, "update_app", map[string]any{"app_id": "config-app", "ping_interval": 15}, nil)
	if !res.IsError {
		t.Fatal("expected a conflict for a config-backed app")
	}
	if !strings.Contains(errText(res), "config-backed") {
		t.Fatalf("error should explain why: %q", errText(res))
	}
}

func TestCreateAppRequiresID(t *testing.T) {
	cs := session(t, newFakeReverb().start(t))

	res := call(t, cs, "create_app", map[string]any{}, nil)
	if !res.IsError {
		t.Fatal("expected an error when app_id is missing")
	}
}

// Store errors must reach the agent with the server's own wording — that text
// is what tells it the app is config-backed.
func TestRotateSecretSurfacesServerError(t *testing.T) {
	cs := session(t, newFakeReverb().start(t))

	res := call(t, cs, "rotate_app_secret", map[string]any{"app_id": "config-app"}, nil)
	if !res.IsError {
		t.Fatal("expected an error for a config-backed app")
	}
	if !strings.Contains(errText(res), "config-backed") {
		t.Fatalf("error should explain why: %q", errText(res))
	}
}

func TestRotateSecretReturnsNewEnv(t *testing.T) {
	cs := session(t, newFakeReverb().start(t))

	var out appWithEnv
	call(t, cs, "rotate_app_secret", map[string]any{"app_id": "demo"}, &out)
	if out.App.Secret != "rotated-secret" {
		t.Fatalf("secret = %q", out.App.Secret)
	}
	if !strings.Contains(out.Env, "REVERB_APP_SECRET=rotated-secret") {
		t.Fatalf("env block should carry the new secret:\n%s", out.Env)
	}
}

func TestDeleteApp(t *testing.T) {
	f := newFakeReverb()
	cs := session(t, f.start(t))

	call(t, cs, "delete_app", map[string]any{"app_id": "demo"}, nil)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.deleted) != 1 || f.deleted[0] != "demo" {
		t.Fatalf("delete not forwarded: %v", f.deleted)
	}
}

func TestWatchEventsSummarisesAndFlagsProblems(t *testing.T) {
	f := newFakeReverb()
	f.events = []Event{
		{Kind: "connect", AppID: "demo", SocketID: "1.1"},
		{Kind: "subscribe", AppID: "demo", SocketID: "1.1", Channel: "orders"},
		{Kind: "subscribe-failed", AppID: "demo", SocketID: "1.1", Channel: "private-billing", Detail: "Connection is unauthorized"},
		{Kind: "broadcast", AppID: "demo", Channel: "orders"},
	}
	cs := session(t, f.start(t))

	var out watchOutput
	call(t, cs, "watch_events", map[string]any{"seconds": 1}, &out)

	if out.Count != 4 {
		t.Fatalf("count = %d, want 4: %+v", out.Count, out)
	}
	if out.Problems != 1 {
		t.Fatalf("problems = %d, want 1", out.Problems)
	}
	if out.ByKind["subscribe"] != 1 || out.ByKind["broadcast"] != 1 {
		t.Fatalf("by_kind = %v", out.ByKind)
	}
}

func TestWatchEventsFilters(t *testing.T) {
	f := newFakeReverb()
	f.events = []Event{
		{Kind: "subscribe", AppID: "demo", Channel: "orders"},
		{Kind: "subscribe-failed", AppID: "demo", Channel: "private-billing", Detail: "unauthorized"},
		{Kind: "broadcast", AppID: "other", Channel: "private-x"},
	}
	cs := session(t, f.start(t))

	var problems watchOutput
	call(t, cs, "watch_events", map[string]any{"seconds": 1, "kind": "problems"}, &problems)
	if problems.Count != 1 || problems.Events[0].Kind != "subscribe-failed" {
		t.Fatalf("problems filter returned %+v", problems.Events)
	}

	var byChannel watchOutput
	call(t, cs, "watch_events", map[string]any{"seconds": 1, "channel": "private-"}, &byChannel)
	if byChannel.Count != 2 {
		t.Fatalf("channel prefix filter returned %d events", byChannel.Count)
	}

	var byApp watchOutput
	call(t, cs, "watch_events", map[string]any{"seconds": 1, "app_id": "other"}, &byApp)
	if byApp.Count != 1 {
		t.Fatalf("app filter returned %d events", byApp.Count)
	}
}

// The stream replays a backlog to late subscribers. That's right for the HTML
// inspector, but an agent asking what happened in the last five seconds must
// not be handed failures from ten minutes ago and conclude they're live.
func TestWatchEventsIgnoresReplayedBacklog(t *testing.T) {
	f := newFakeReverb()
	f.backlog = []Event{
		{Kind: "subscribe-failed", AppID: "demo", Channel: "private-old", Detail: "unauthorized", Timestamp: time.Now().Add(-10 * time.Minute)},
		{Kind: "error", AppID: "demo", Detail: "malformed message", Timestamp: time.Now().Add(-9 * time.Minute)},
	}
	f.events = []Event{{Kind: "connect", AppID: "demo", SocketID: "1.1"}}
	cs := session(t, f.start(t))

	var out watchOutput
	call(t, cs, "watch_events", map[string]any{"seconds": 1}, &out)

	if out.Count != 1 || out.Events[0].Kind != "connect" {
		t.Fatalf("stale events leaked into the window: %+v", out.Events)
	}
	if out.Problems != 0 {
		t.Fatalf("problems = %d; historical failures must not count as live", out.Problems)
	}
	if !strings.Contains(out.Note, "2 earlier event(s)") {
		t.Fatalf("the skipped backlog should be disclosed, got note %q", out.Note)
	}
}

// Same hazard through diagnose: a stale rejection must not make a healthy
// server look broken.
func TestDiagnoseIgnoresReplayedBacklog(t *testing.T) {
	f := newFakeReverb()
	f.backlog = []Event{
		{Kind: "subscribe-failed", AppID: "demo", Channel: "private-old", Detail: "unauthorized", Timestamp: time.Now().Add(-10 * time.Minute)},
	}
	cs := session(t, f.start(t))

	var out diagnoseOutput
	call(t, cs, "diagnose", map[string]any{"seconds": 1}, &out)
	if !out.Healthy {
		t.Fatalf("stale rejection made the verdict unhealthy: %+v", out.Findings)
	}
}

func TestWatchEventsExplainsDisabledInspector(t *testing.T) {
	f := newFakeReverb()
	f.inspector = false
	cs := session(t, f.start(t))

	res := call(t, cs, "watch_events", map[string]any{"seconds": 1}, nil)
	if !res.IsError {
		t.Fatal("expected an error when the inspector is off")
	}
	if !strings.Contains(errText(res), "--inspector") {
		t.Fatalf("error should name the flag that fixes it: %q", errText(res))
	}
}

func TestDiagnoseHealthy(t *testing.T) {
	cs := session(t, newFakeReverb().start(t))

	var out diagnoseOutput
	call(t, cs, "diagnose", map[string]any{"seconds": 1}, &out)
	if !out.Healthy {
		t.Fatalf("expected healthy, got %+v", out.Findings)
	}
}

func TestDiagnoseReportsNothingConnected(t *testing.T) {
	f := newFakeReverb()
	f.connections = nil
	f.channels = nil
	cs := session(t, f.start(t))

	var out diagnoseOutput
	call(t, cs, "diagnose", map[string]any{"seconds": 1}, &out)
	if out.Healthy {
		t.Fatal("expected unhealthy when nothing is connected")
	}
	if out.Findings[0].Severity != "problem" {
		t.Fatalf("problems must sort first, got %+v", out.Findings)
	}
	var found bool
	for _, f := range out.Findings {
		if strings.Contains(f.Summary, "Nothing is connected") {
			found = true
			if f.Fix == "" {
				t.Error("finding has no suggested fix")
			}
		}
	}
	if !found {
		t.Fatalf("missing the disconnected finding: %+v", out.Findings)
	}
}

// Connected but nothing subscribed is the case people misread as "broadcasts
// are broken" — it should be called out explicitly.
func TestDiagnoseReportsConnectedButUnsubscribed(t *testing.T) {
	f := newFakeReverb()
	f.channels = nil
	cs := session(t, f.start(t))

	var out diagnoseOutput
	call(t, cs, "diagnose", map[string]any{"seconds": 1}, &out)
	var found bool
	for _, finding := range out.Findings {
		if strings.Contains(finding.Summary, "nothing is subscribed") {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing the unsubscribed finding: %+v", out.Findings)
	}
}

func TestDiagnoseSurfacesLiveRejections(t *testing.T) {
	f := newFakeReverb()
	f.events = []Event{
		{Kind: "subscribe-failed", AppID: "demo", Channel: "private-billing", Detail: "Connection is unauthorized"},
	}
	cs := session(t, f.start(t))

	var out diagnoseOutput
	call(t, cs, "diagnose", map[string]any{"seconds": 1}, &out)
	if out.Healthy {
		t.Fatal("a live subscribe-failed should make the verdict unhealthy")
	}
	var found bool
	for _, finding := range out.Findings {
		if strings.Contains(finding.Summary, "subscribe-failed") {
			found = true
			if !strings.Contains(finding.Fix, "REVERB_APP_SECRET") {
				t.Errorf("fix should point at the auth config, got %q", finding.Fix)
			}
		}
	}
	if !found {
		t.Fatalf("rejection not reported: %+v", out.Findings)
	}
}

func TestDiagnoseWarnsWhenInspectorOff(t *testing.T) {
	f := newFakeReverb()
	f.inspector = false
	cs := session(t, f.start(t))

	var out diagnoseOutput
	call(t, cs, "diagnose", nil, &out)
	var found bool
	for _, finding := range out.Findings {
		if finding.Severity == "warning" && strings.Contains(finding.Fix, "--inspector") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a warning about the disabled inspector: %+v", out.Findings)
	}
}

// The agent must never have to compute a Pusher HMAC itself.
func TestPublishTestEventIsSigned(t *testing.T) {
	f := newFakeReverb()
	cs := session(t, f.start(t))

	call(t, cs, "publish_test_event", map[string]any{
		"app_id": "demo", "channel": "orders", "event": "OrderShipped",
		"data": `{"id":1}`,
	}, nil)

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.published) != 1 {
		t.Fatalf("nothing published: %v", f.published)
	}
	got := f.published[0]
	if got["name"] != "OrderShipped" || got["channel"] != "orders" {
		t.Fatalf("wrong payload: %v", got)
	}
}

func TestPublishTestEventRequiresFields(t *testing.T) {
	cs := session(t, newFakeReverb().start(t))

	res := call(t, cs, "publish_test_event", map[string]any{"app_id": "demo"}, nil)
	if !res.IsError {
		t.Fatal("expected an error when channel and event are missing")
	}
}

// A stopped daemon is the most likely failure; the message should say so
// rather than leaking a bare dial error.
func TestUnreachableServerExplainsItself(t *testing.T) {
	c := NewClient("http://127.0.0.1:1", "/_reverb", "", "")
	cs := session(t, c)

	res := call(t, cs, "server_status", nil, nil)
	if !res.IsError {
		t.Fatal("expected an error against a dead server")
	}
	if !strings.Contains(errText(res), "is the server running?") {
		t.Fatalf("unhelpful error: %q", errText(res))
	}
}
