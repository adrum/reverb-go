package mcpsrv

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The tool set is deliberately not a mirror of the REST API. An agent can
// already curl that. What it can't easily do is hold an event stream open
// across a turn, or know which four checks to run when a broadcast doesn't
// arrive — so the tools here are shaped around those jobs, plus the
// provisioning an agent needs to wire up a Laravel project.

// New builds the MCP server with every tool registered against c.
func New(c *Client, version string) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{
		Name:    "reverb-go",
		Title:   "reverb-go",
		Version: version,
	}, nil)

	registerStatusTools(s, c)
	registerAppTools(s, c)
	registerDebugTools(s, c)
	return s
}

// ok is the common shape for a tool that mostly needs to say what it did.
func ok[T any](out T) (*mcp.CallToolResult, T, error) { return nil, out, nil }

func fail[T any](format string, args ...any) (*mcp.CallToolResult, T, error) {
	var zero T
	return nil, zero, fmt.Errorf(format, args...)
}

// --- status ---------------------------------------------------------------

type emptyInput struct{}

type statusOutput struct {
	Version         string `json:"version" jsonschema:"reverb-go build version"`
	Uptime          string `json:"uptime"`
	AuthMode        string `json:"auth_mode" jsonschema:"open, basic or oidc"`
	InspectorOn     bool   `json:"inspector_enabled" jsonschema:"whether event capture is available"`
	Apps            int    `json:"apps"`
	OpenConnections int    `json:"open_connections"`
	Channels        int    `json:"channels"`
	MessagesIn      uint64 `json:"messages_in_total"`
	MessagesOut     uint64 `json:"messages_out_total"`
	Broadcasts      uint64 `json:"broadcasts_total"`
	Note            string `json:"note,omitempty"`
}

func registerStatusTools(s *mcp.Server, c *Client) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "server_status",
		Description: "Check that reverb-go is running and get its version, uptime, and live counts. Start here when something isn't working.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ emptyInput) (*mcp.CallToolResult, statusOutput, error) {
		meta, err := c.Meta(ctx)
		if err != nil {
			return fail[statusOutput]("%v", err)
		}
		m, err := c.Metrics(ctx)
		if err != nil {
			return fail[statusOutput]("%v", err)
		}
		out := statusOutput{
			Version: meta.Version, Uptime: m.Uptime, AuthMode: meta.AuthMode,
			InspectorOn: meta.Inspector, Apps: m.Apps,
			OpenConnections: m.OpenConnections, Channels: m.Channels,
			MessagesIn: m.Totals.MessagesReceived, MessagesOut: m.Totals.MessagesSent,
			Broadcasts: m.Totals.BroadcastsFanOut,
		}
		if !meta.Inspector {
			out.Note = "Event capture is off. Restart reverb with --inspector to use watch_events and diagnose."
		}
		return ok(out)
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_channels",
		Description: "List every channel that currently has at least one subscriber, across all apps.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ emptyInput) (*mcp.CallToolResult, []Channel, error) {
		ch, err := c.ListChannels(ctx)
		if err != nil {
			return fail[[]Channel]("%v", err)
		}
		if ch == nil {
			ch = []Channel{}
		}
		return ok(ch)
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_connections",
		Description: "List every open WebSocket connection with the channels it has joined.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ emptyInput) (*mcp.CallToolResult, []Connection, error) {
		conns, err := c.ListConnections(ctx)
		if err != nil {
			return fail[[]Connection]("%v", err)
		}
		if conns == nil {
			conns = []Connection{}
		}
		return ok(conns)
	})
}

// --- apps -----------------------------------------------------------------

type createAppInput struct {
	AppID          string   `json:"app_id" jsonschema:"identifier for the app, e.g. the project name"`
	Key            string   `json:"key,omitempty" jsonschema:"public key clients connect with; generated when omitted"`
	Secret         string   `json:"secret,omitempty" jsonschema:"signing secret; generated when omitted"`
	AllowedOrigins []string `json:"allowed_origins,omitempty" jsonschema:"origin patterns such as *.test; defaults to * (any origin)"`

	// Tunables. Omitted fields take the server's defaults (ping 60s, activity
	// timeout 30s, max message 10000 bytes, client events from members).
	PingInterval           int        `json:"ping_interval,omitempty" jsonschema:"seconds between server pings"`
	ActivityTimeout        int        `json:"activity_timeout,omitempty" jsonschema:"seconds of silence before a socket is dropped"`
	MaxMessageSize         int        `json:"max_message_size,omitempty" jsonschema:"bytes per client message"`
	MaxConnections         *int       `json:"max_connections,omitempty" jsonschema:"cap on concurrent connections; omit for unlimited"`
	AcceptClientEventsFrom string     `json:"accept_client_events_from,omitempty" jsonschema:"all, members or none"`
	RateLimiting           *RateLimit `json:"rate_limiting,omitempty" jsonschema:"per-connection message rate limit"`
}

// updateAppInput uses pointers so an omitted field is left alone rather than
// reset to zero — the difference between "don't touch max_connections" and
// "make it unlimited".
type updateAppInput struct {
	AppID string `json:"app_id"`

	Key                    *string    `json:"key,omitempty"`
	Secret                 *string    `json:"secret,omitempty" jsonschema:"set a specific secret; use rotate_app_secret to generate one"`
	AllowedOrigins         *[]string  `json:"allowed_origins,omitempty" jsonschema:"replaces the whole list"`
	PingInterval           *int       `json:"ping_interval,omitempty"`
	ActivityTimeout        *int       `json:"activity_timeout,omitempty"`
	MaxMessageSize         *int       `json:"max_message_size,omitempty"`
	MaxConnections         *int       `json:"max_connections,omitempty" jsonschema:"0 or less means unlimited"`
	AcceptClientEventsFrom *string    `json:"accept_client_events_from,omitempty" jsonschema:"all, members or none"`
	RateLimiting           *RateLimit `json:"rate_limiting,omitempty" jsonschema:"replaces the whole block"`
}

type appWithEnv struct {
	App App    `json:"app"`
	Env string `json:"env" jsonschema:"ready-to-paste Laravel .env block for this app"`
}

type idInput struct {
	AppID string `json:"app_id"`
}

func registerAppTools(s *mcp.Server, c *Client) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_apps",
		Description: "List configured apps with their credentials and live connection counts. Apps with read_only=true come from config files and cannot be changed here.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ emptyInput) (*mcp.CallToolResult, []App, error) {
		apps, err := c.ListApps(ctx)
		if err != nil {
			return fail[[]App]("%v", err)
		}
		if apps == nil {
			apps = []App{}
		}
		return ok(apps)
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "create_app",
		Description: "Create an app and return its credentials plus a ready-to-paste .env block. " +
			"Key and secret are generated unless supplied. Requires reverb to be running with a database (--db); " +
			"without one the app is only held in memory and is lost on restart.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in createAppInput) (*mcp.CallToolResult, appWithEnv, error) {
		if strings.TrimSpace(in.AppID) == "" {
			return fail[appWithEnv]("app_id is required")
		}
		payload := map[string]any{
			"app_id": in.AppID,
			"key":    orGenerated(in.Key, 10),
			"secret": orGenerated(in.Secret, 20),
		}
		// Only send what was asked for; the server fills the rest with its
		// documented defaults, and sending zeroes would override them.
		putIf(payload, "allowed_origins", in.AllowedOrigins, len(in.AllowedOrigins) > 0)
		putIf(payload, "ping_interval", in.PingInterval, in.PingInterval != 0)
		putIf(payload, "activity_timeout", in.ActivityTimeout, in.ActivityTimeout != 0)
		putIf(payload, "max_message_size", in.MaxMessageSize, in.MaxMessageSize != 0)
		putIf(payload, "max_connections", in.MaxConnections, in.MaxConnections != nil)
		putIf(payload, "accept_client_events_from", in.AcceptClientEventsFrom, in.AcceptClientEventsFrom != "")
		putIf(payload, "rate_limiting", in.RateLimiting, in.RateLimiting != nil)

		app, err := c.CreateApp(ctx, payload)
		if err != nil {
			return fail[appWithEnv]("%v", err)
		}
		return ok(appWithEnv{App: app, Env: envBlock(app, c.BaseURL)})
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "update_app",
		Description: "Change settings on an existing app — origins, timeouts, connection cap, client-event policy, " +
			"rate limiting. Only the fields you supply are changed. Apps with read_only=true come from config files " +
			"and will be refused; move them to the database to edit them.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in updateAppInput) (*mcp.CallToolResult, appWithEnv, error) {
		if strings.TrimSpace(in.AppID) == "" {
			return fail[appWithEnv]("app_id is required")
		}
		patch := map[string]any{}
		putIf(patch, "key", in.Key, in.Key != nil)
		putIf(patch, "secret", in.Secret, in.Secret != nil)
		putIf(patch, "allowed_origins", in.AllowedOrigins, in.AllowedOrigins != nil)
		putIf(patch, "ping_interval", in.PingInterval, in.PingInterval != nil)
		putIf(patch, "activity_timeout", in.ActivityTimeout, in.ActivityTimeout != nil)
		putIf(patch, "max_message_size", in.MaxMessageSize, in.MaxMessageSize != nil)
		putIf(patch, "max_connections", in.MaxConnections, in.MaxConnections != nil)
		putIf(patch, "accept_client_events_from", in.AcceptClientEventsFrom, in.AcceptClientEventsFrom != nil)
		putIf(patch, "rate_limiting", in.RateLimiting, in.RateLimiting != nil)
		if len(patch) == 0 {
			return fail[appWithEnv]("nothing to change; supply at least one field besides app_id")
		}

		app, err := c.UpdateApp(ctx, in.AppID, patch)
		if err != nil {
			return fail[appWithEnv]("%v", err)
		}
		return ok(appWithEnv{App: app, Env: envBlock(app, c.BaseURL)})
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "rotate_app_secret",
		Description: "Issue a new secret for an app. Open connections survive — clients authenticate with the key — " +
			"but server-side publishing and private/presence channel auth break immediately, with no grace period. " +
			"Update REVERB_APP_SECRET in the Laravel project as part of the same change.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in idInput) (*mcp.CallToolResult, appWithEnv, error) {
		app, err := c.RotateSecret(ctx, in.AppID)
		if err != nil {
			return fail[appWithEnv]("%v", err)
		}
		return ok(appWithEnv{App: app, Env: envBlock(app, c.BaseURL)})
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "delete_app",
		Description: "Delete an app. Clients using its credentials will stop being able to connect.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(true)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in idInput) (*mcp.CallToolResult, map[string]string, error) {
		if err := c.DeleteApp(ctx, in.AppID); err != nil {
			return fail[map[string]string]("%v", err)
		}
		return ok(map[string]string{"deleted": in.AppID})
	})
}

func boolPtr(b bool) *bool { return &b }

// putIf adds a key only when the caller actually supplied it. The admin API
// rejects unknown fields and applies defaults for absent ones, so sending a
// zero value is meaningfully different from sending nothing.
func putIf(m map[string]any, key string, val any, present bool) {
	if present {
		m[key] = val
	}
}

func orGenerated(v string, n int) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// envBlock renders the Laravel-side configuration for an app. Producing this
// is most of why an agent creates an app in the first place.
func envBlock(a App, baseURL string) string {
	host, port, scheme := "127.0.0.1", "8080", "http"
	if u := strings.TrimPrefix(strings.TrimPrefix(baseURL, "http://"), "https://"); u != "" {
		if strings.HasPrefix(baseURL, "https://") {
			scheme, port = "https", "443"
		}
		if h, p, found := strings.Cut(u, ":"); found {
			host, port = h, p
		} else {
			host = u
		}
	}
	return strings.Join([]string{
		"BROADCAST_CONNECTION=reverb",
		"REVERB_APP_ID=" + a.ID,
		"REVERB_APP_KEY=" + a.Key,
		"REVERB_APP_SECRET=" + a.Secret,
		`REVERB_HOST="` + host + `"`,
		`REVERB_PORT=` + port,
		`REVERB_SCHEME=` + scheme,
		"",
		`VITE_REVERB_APP_KEY="${REVERB_APP_KEY}"`,
		`VITE_REVERB_HOST="${REVERB_HOST}"`,
		`VITE_REVERB_PORT="${REVERB_PORT}"`,
		`VITE_REVERB_SCHEME="${REVERB_SCHEME}"`,
	}, "\n")
}

// --- debugging ------------------------------------------------------------

type watchInput struct {
	Seconds int    `json:"seconds,omitempty" jsonschema:"how long to listen, 1-60, default 5"`
	Kind    string `json:"kind,omitempty" jsonschema:"only this event kind, or 'problems' for failures only"`
	Channel string `json:"channel,omitempty" jsonschema:"only events whose channel starts with this prefix"`
	AppID   string `json:"app_id,omitempty" jsonschema:"only events for this app"`
}

type watchOutput struct {
	Window   string         `json:"window"`
	Count    int            `json:"count"`
	ByKind   map[string]int `json:"by_kind"`
	Problems int            `json:"problems" jsonschema:"how many captured events were failures"`
	Events   []Event        `json:"events"`
	Note     string         `json:"note,omitempty"`
}

// problemKinds are the failures that are silent on the wire — the client sees
// nothing at all, so the tap is the only place they surface.
var problemKinds = map[string]bool{
	"subscribe-failed":     true,
	"client-event-blocked": true,
	"rate-limited":         true,
	"error":                true,
}

func registerDebugTools(s *mcp.Server, c *Client) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "watch_events",
		Description: "Listen to the live event stream for a few seconds and return what happened: connections, " +
			"subscribe attempts, client events, broadcasts, and — most usefully — the rejections that are invisible " +
			"to the client, such as a private channel refusing a bad auth signature. Trigger the behaviour you're " +
			"debugging while this is running. Requires --inspector.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in watchInput) (*mcp.CallToolResult, watchOutput, error) {
		secs := in.Seconds
		if secs <= 0 {
			secs = 5
		}
		if secs > 60 {
			secs = 60
		}
		events, skipped, err := c.WatchEvents(ctx, time.Duration(secs)*time.Second, 500)
		if err != nil {
			return fail[watchOutput]("%v", err)
		}
		events = filterEvents(events, in)

		out := watchOutput{
			Window: fmt.Sprintf("%ds", secs),
			ByKind: map[string]int{},
			Events: events,
			Count:  len(events),
		}
		for _, e := range events {
			out.ByKind[e.Kind]++
			if problemKinds[e.Kind] {
				out.Problems++
			}
		}
		if len(events) == 0 {
			out.Events = []Event{}
			out.Note = "Nothing was captured. Either no traffic happened during the window, or the filters excluded it. " +
				"Trigger the behaviour while this tool is running."
		}
		if skipped > 0 {
			out.Note = strings.TrimSpace(out.Note + fmt.Sprintf(
				" %d earlier event(s) from the server's replay buffer were ignored; only what happened during the window is reported.",
				skipped))
		}
		return ok(out)
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "diagnose",
		Description: "Run the checks a human would when events aren't arriving: is the server up, are there apps, " +
			"is anything connected, is anything subscribed, and are any subscribe or client-event rejections " +
			"happening right now. Returns findings ordered by severity.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in diagnoseInput) (*mcp.CallToolResult, diagnoseOutput, error) {
		return runDiagnose(ctx, c, in)
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "publish_test_event",
		Description: "Publish an event through the Pusher API, signed with the app's secret, to prove the " +
			"server-to-client path works. Subscribe a client first, then check it arrived.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in publishInput) (*mcp.CallToolResult, map[string]string, error) {
		if in.AppID == "" || in.Channel == "" || in.Event == "" {
			return fail[map[string]string]("app_id, channel and event are all required")
		}
		if err := c.PublishEvent(ctx, in.AppID, in.Channel, in.Event, in.Data); err != nil {
			return fail[map[string]string]("%v", err)
		}
		return ok(map[string]string{
			"published": in.Event,
			"channel":   in.Channel,
			"note":      "Delivered to the server. Use watch_events or check the client to confirm it reached subscribers.",
		})
	})
}

type publishInput struct {
	AppID   string `json:"app_id"`
	Channel string `json:"channel" jsonschema:"channel name, e.g. orders or private-user.1"`
	Event   string `json:"event" jsonschema:"event name, e.g. OrderShipped"`
	Data    string `json:"data,omitempty" jsonschema:"JSON string payload; defaults to {}"`
}

func filterEvents(events []Event, in watchInput) []Event {
	out := make([]Event, 0, len(events))
	for _, e := range events {
		if in.AppID != "" && e.AppID != in.AppID {
			continue
		}
		if in.Channel != "" && !strings.HasPrefix(e.Channel, in.Channel) {
			continue
		}
		switch {
		case in.Kind == "problems":
			if !problemKinds[e.Kind] {
				continue
			}
		case in.Kind != "" && e.Kind != in.Kind:
			continue
		}
		out = append(out, e)
	}
	return out
}

// --- diagnose -------------------------------------------------------------

type diagnoseInput struct {
	AppID   string `json:"app_id,omitempty" jsonschema:"restrict the checks to one app"`
	Seconds int    `json:"seconds,omitempty" jsonschema:"how long to sample the event stream, 0-30, default 5"`
}

type finding struct {
	Severity string `json:"severity" jsonschema:"problem, warning or ok"`
	Summary  string `json:"summary"`
	Detail   string `json:"detail,omitempty"`
	Fix      string `json:"fix,omitempty"`
}

type diagnoseOutput struct {
	Healthy  bool      `json:"healthy" jsonschema:"true when no problems were found"`
	Findings []finding `json:"findings" jsonschema:"ordered most severe first"`
}

func runDiagnose(ctx context.Context, c *Client, in diagnoseInput) (*mcp.CallToolResult, diagnoseOutput, error) {
	var findings []finding
	add := func(sev, summary, detail, fix string) {
		findings = append(findings, finding{Severity: sev, Summary: summary, Detail: detail, Fix: fix})
	}

	meta, err := c.Meta(ctx)
	if err != nil {
		return fail[diagnoseOutput]("%v", err)
	}
	add("ok", "Server is reachable", "reverb-go "+meta.Version+", up "+meta.Uptime, "")

	apps, err := c.ListApps(ctx)
	if err != nil {
		return fail[diagnoseOutput]("%v", err)
	}
	if in.AppID != "" {
		apps = filterApps(apps, in.AppID)
		if len(apps) == 0 {
			add("problem", "No app with that id", "app_id="+in.AppID, "Check list_apps for the configured app ids.")
		}
	}
	if len(apps) == 0 && in.AppID == "" {
		add("problem", "No apps are configured", "",
			"Create one with create_app, or start reverb with REVERB_APP_ID/KEY/SECRET.")
	}

	// Sample the event stream before judging connectivity: a client that joins
	// during the window would otherwise be reported as "nothing is connected"
	// purely because the snapshot was taken first.
	sampled, sampleSecs, sampleErr := sampleEvents(ctx, c, meta, in)

	conns, err := c.ListConnections(ctx)
	if err != nil {
		return fail[diagnoseOutput]("%v", err)
	}
	conns = filterConns(conns, in.AppID)
	switch {
	case len(conns) == 0:
		add("problem", "Nothing is connected", "No open WebSocket connections"+forApp(in.AppID)+".",
			"Check the client's REVERB_APP_KEY, host and port, and that the app's allowed_origins covers the site.")
	default:
		add("ok", fmt.Sprintf("%d connection(s) open", len(conns)), "", "")
	}

	channels, err := c.ListChannels(ctx)
	if err != nil {
		return fail[diagnoseOutput]("%v", err)
	}
	channels = filterChannels(channels, in.AppID)
	if len(conns) > 0 && len(channels) == 0 {
		add("problem", "Connected, but nothing is subscribed",
			"Clients are connected yet no channel has subscribers, so a broadcast has nowhere to go.",
			"Check the client subscribed to the channel you're publishing to, and watch_events for subscribe-failed.")
	} else if len(channels) > 0 {
		add("ok", fmt.Sprintf("%d channel(s) subscribed", len(channels)), summariseChannels(channels), "")
	}

	switch {
	case !meta.Inspector:
		add("warning", "Event capture is off",
			"Rejections such as a failed private-channel auth are silent on the wire, so without the inspector there's no way to see them.",
			"Restart reverb with --inspector.")
	case sampleErr != nil:
		add("warning", "Could not sample the event stream", sampleErr.Error(), "")
	default:
		problems := map[string][]Event{}
		for _, e := range sampled {
			if problemKinds[e.Kind] {
				problems[e.Kind] = append(problems[e.Kind], e)
			}
		}
		if len(problems) == 0 {
			add("ok", fmt.Sprintf("No rejections in %ds of traffic", sampleSecs),
				fmt.Sprintf("%d event(s) observed", len(sampled)), "")
		}
		for _, kind := range sortedKeys(problems) {
			group := problems[kind]
			add("problem", fmt.Sprintf("%d %s event(s)", len(group), kind),
				group[0].Detail+detailChannel(group[0]), fixFor(kind))
		}
	}

	sort.SliceStable(findings, func(i, j int) bool {
		return severityRank(findings[i].Severity) < severityRank(findings[j].Severity)
	})
	healthy := true
	for _, f := range findings {
		if f.Severity == "problem" {
			healthy = false
		}
	}
	return ok(diagnoseOutput{Healthy: healthy, Findings: findings})
}

// sampleEvents listens for the diagnose window, returning what it saw, any
// error, and the window length actually used. A disabled inspector is not an
// error here — the caller reports it as its own finding.
func sampleEvents(ctx context.Context, c *Client, meta Meta, in diagnoseInput) ([]Event, int, error) {
	secs := in.Seconds
	if secs <= 0 {
		secs = 5
	}
	if secs > 30 {
		secs = 30
	}
	if !meta.Inspector {
		return nil, secs, nil
	}
	events, _, err := c.WatchEvents(ctx, time.Duration(secs)*time.Second, 500)
	if err != nil {
		return nil, secs, err
	}
	return filterEvents(events, watchInput{AppID: in.AppID}), secs, nil
}

func severityRank(s string) int {
	switch s {
	case "problem":
		return 0
	case "warning":
		return 1
	default:
		return 2
	}
}

func fixFor(kind string) string {
	switch kind {
	case "subscribe-failed":
		return "The client's channel auth signature was rejected. Check the Laravel broadcasting auth route " +
			"and that REVERB_APP_SECRET matches this app's secret."
	case "client-event-blocked":
		return "Client events need a private or presence channel the sender has already joined, and the app's " +
			"accept_client_events_from must not be 'none'."
	case "rate-limited":
		return "The client exceeded the app's rate limit. Raise max_attempts or slow the client down."
	default:
		return "See the event detail for the specific failure."
	}
}

func detailChannel(e Event) string {
	if e.Channel == "" {
		return ""
	}
	return " (channel " + e.Channel + ")"
}

func forApp(appID string) string {
	if appID == "" {
		return ""
	}
	return " for app " + appID
}

func summariseChannels(chs []Channel) string {
	parts := make([]string, 0, len(chs))
	for i, ch := range chs {
		if i == 5 {
			parts = append(parts, fmt.Sprintf("and %d more", len(chs)-5))
			break
		}
		parts = append(parts, fmt.Sprintf("%s (%d)", ch.Name, ch.Subscribers))
	}
	return strings.Join(parts, ", ")
}

func filterApps(apps []App, id string) []App {
	out := apps[:0:0]
	for _, a := range apps {
		if a.ID == id {
			out = append(out, a)
		}
	}
	return out
}

func filterConns(conns []Connection, appID string) []Connection {
	if appID == "" {
		return conns
	}
	out := conns[:0:0]
	for _, c := range conns {
		if c.AppID == appID {
			out = append(out, c)
		}
	}
	return out
}

func filterChannels(chs []Channel, appID string) []Channel {
	if appID == "" {
		return chs
	}
	out := chs[:0:0]
	for _, c := range chs {
		if c.AppID == appID {
			out = append(out, c)
		}
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
