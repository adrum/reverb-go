// Package mcpsrv exposes a running reverb-go server to AI agents over MCP.
//
// The MCP server is a separate process from the reverb daemon — an stdio
// server is spawned by the agent, while reverb runs in the background — so
// everything here talks to the daemon over its admin JSON API rather than
// touching server state directly.
package mcpsrv

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/laravel/reverb-go/internal/pusher"
)

// Client speaks to a running reverb-go server: the admin API for management
// and inspection, and the Pusher-compatible API for publishing test events.
type Client struct {
	BaseURL string // server root, e.g. http://127.0.0.1:8080
	Prefix  string // admin prefix, e.g. /_reverb
	Path    string // server URL prefix, if the daemon was started with --path
	Token   string // REVERB_ADMIN_API_TOKEN, if the admin API is gated
	HTTP    *http.Client
}

func NewClient(baseURL, prefix, path, token string) *Client {
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Prefix:  "/" + strings.Trim(prefix, "/"),
		Path:    strings.TrimRight(path, "/"),
		Token:   token,
		HTTP:    &http.Client{Timeout: 30 * time.Second},
	}
}

func (c *Client) apiURL(p string) string { return c.BaseURL + c.Prefix + "/api" + p }

// App mirrors the admin API's app view. Every configurable field is included:
// an agent asked to change a timeout has to be able to see the current one.
type App struct {
	ID                     string     `json:"app_id"`
	Key                    string     `json:"key"`
	Secret                 string     `json:"secret"`
	PingInterval           int        `json:"ping_interval"`
	ActivityTimeout        int        `json:"activity_timeout"`
	MaxMessageSize         int        `json:"max_message_size"`
	MaxConnections         *int       `json:"max_connections,omitempty"`
	AllowedOrigins         []string   `json:"allowed_origins"`
	AcceptClientEventsFrom string     `json:"accept_client_events_from"`
	RateLimiting           *RateLimit `json:"rate_limiting,omitempty"`
	Source                 string     `json:"source"`
	ReadOnly               bool       `json:"read_only"`
	Connections            int        `json:"connections"`
	Channels               int        `json:"channels"`
}

// RateLimit mirrors the app's rate_limiting block.
type RateLimit struct {
	Enabled          bool `json:"enabled"`
	MaxAttempts      int  `json:"max_attempts,omitempty" jsonschema:"messages allowed per window, per connection"`
	DecaySeconds     int  `json:"decay_seconds,omitempty" jsonschema:"length of the window in seconds"`
	TerminateOnLimit bool `json:"terminate_on_limit,omitempty" jsonschema:"close the socket instead of dropping the message"`
}

type Channel struct {
	AppID       string `json:"app_id"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Subscribers int    `json:"subscribers"`
}

type Connection struct {
	AppID       string    `json:"app_id"`
	SocketID    string    `json:"socket_id"`
	Origin      string    `json:"origin,omitempty"`
	ConnectedAt time.Time `json:"connected_at"`
	LastSeen    time.Time `json:"last_seen"`
	Channels    []string  `json:"channels"`
}

type Meta struct {
	Version   string `json:"version"`
	Prefix    string `json:"prefix"`
	AuthMode  string `json:"auth_mode"`
	Inspector bool   `json:"inspector"`
	Audit     bool   `json:"audit"`
	Uptime    string `json:"uptime"`
}

type Metrics struct {
	OpenConnections int    `json:"open_connections"`
	Channels        int    `json:"channels"`
	Apps            int    `json:"apps"`
	Uptime          string `json:"uptime"`
	Totals          struct {
		MessagesReceived  uint64 `json:"messages_received"`
		MessagesSent      uint64 `json:"messages_sent"`
		BroadcastsFanOut  uint64 `json:"broadcasts"`
		ConnectionsOpened uint64 `json:"connections_opened"`
	} `json:"totals"`
}

// Event is one tap event from the inspector stream.
type Event struct {
	Timestamp time.Time `json:"t"`
	Kind      string    `json:"kind"`
	AppID     string    `json:"app_id,omitempty"`
	SocketID  string    `json:"socket_id,omitempty"`
	Channel   string    `json:"channel,omitempty"`
	Message   string    `json:"message,omitempty"`
	Detail    string    `json:"detail,omitempty"`
}

// --- transport ------------------------------------------------------------

func (c *Client) newRequest(ctx context.Context, method, rawURL string, body any) (*http.Request, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, rdr)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	return req, nil
}

// do performs a request and decodes into out (which may be nil). API errors are
// surfaced with their message, since those messages are written for humans and
// are exactly what an agent should relay.
func (c *Client) do(ctx context.Context, method, rawURL string, body, out any) error {
	req, err := c.newRequest(ctx, method, rawURL, body)
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach reverb at %s: %w (is the server running?)", c.BaseURL, err)
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &e) == nil && e.Error != "" {
			return fmt.Errorf("reverb returned %d: %s", resp.StatusCode, e.Error)
		}
		return fmt.Errorf("reverb returned %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// --- admin API ------------------------------------------------------------

func (c *Client) Meta(ctx context.Context) (Meta, error) {
	var m Meta
	err := c.do(ctx, http.MethodGet, c.apiURL("/meta"), nil, &m)
	return m, err
}

func (c *Client) Metrics(ctx context.Context) (Metrics, error) {
	var m Metrics
	err := c.do(ctx, http.MethodGet, c.apiURL("/metrics"), nil, &m)
	return m, err
}

func (c *Client) ListApps(ctx context.Context) ([]App, error) {
	var out struct {
		Data []App `json:"data"`
	}
	err := c.do(ctx, http.MethodGet, c.apiURL("/apps"), nil, &out)
	return out.Data, err
}

func (c *Client) GetApp(ctx context.Context, id string) (App, error) {
	var a App
	err := c.do(ctx, http.MethodGet, c.apiURL("/apps/"+url.PathEscape(id)), nil, &a)
	return a, err
}

func (c *Client) CreateApp(ctx context.Context, in map[string]any) (App, error) {
	var a App
	err := c.do(ctx, http.MethodPost, c.apiURL("/apps"), in, &a)
	return a, err
}

func (c *Client) UpdateApp(ctx context.Context, id string, patch map[string]any) (App, error) {
	var a App
	err := c.do(ctx, http.MethodPatch, c.apiURL("/apps/"+url.PathEscape(id)), patch, &a)
	return a, err
}

func (c *Client) DeleteApp(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, c.apiURL("/apps/"+url.PathEscape(id)), nil, nil)
}

func (c *Client) RotateSecret(ctx context.Context, id string) (App, error) {
	var a App
	err := c.do(ctx, http.MethodPost, c.apiURL("/apps/"+url.PathEscape(id)+"/rotate-secret"), nil, &a)
	return a, err
}

func (c *Client) ListChannels(ctx context.Context) ([]Channel, error) {
	var out struct {
		Data []Channel `json:"data"`
	}
	err := c.do(ctx, http.MethodGet, c.apiURL("/channels"), nil, &out)
	return out.Data, err
}

func (c *Client) ListConnections(ctx context.Context) ([]Connection, error) {
	var out struct {
		Data []Connection `json:"data"`
	}
	err := c.do(ctx, http.MethodGet, c.apiURL("/connections"), nil, &out)
	return out.Data, err
}

// --- event stream ---------------------------------------------------------

// WatchEvents consumes the inspector SSE stream for the given duration and
// returns what it saw. Agents can't usefully hold a stream open across a tool
// call, so the windowed capture is the shape that fits: ask for five seconds
// of events, get a list back.
//
// Returns an actionable error when the inspector is disabled, since that's the
// most likely reason an agent sees nothing.
// Returns the events seen plus how many older ones were skipped: the stream
// replays a backlog to late subscribers, which is right for the HTML inspector
// but wrong here — an agent asking "what happened in the last five seconds"
// must not be handed failures from ten minutes ago as if they were live.
func (c *Client) WatchEvents(ctx context.Context, window time.Duration, max int) ([]Event, int, error) {
	if max <= 0 {
		max = 200
	}
	since := time.Now()
	skipped := 0
	ctx, cancel := context.WithTimeout(ctx, window)
	defer cancel()

	req, err := c.newRequest(ctx, http.MethodGet, c.apiURL("/events"), nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "text/event-stream")

	// The stream is long-lived; the client's own timeout must not cut it short.
	streamHTTP := &http.Client{Transport: c.HTTP.Transport}
	resp, err := streamHTTP.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, 0, nil // window elapsed before anything arrived
		}
		return nil, 0, fmt.Errorf("cannot reach reverb at %s: %w (is the server running?)", c.BaseURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, 0, fmt.Errorf("the event inspector is disabled; restart reverb with --inspector to capture events")
	}
	if resp.StatusCode >= 400 {
		return nil, 0, fmt.Errorf("reverb returned %d for the event stream", resp.StatusCode)
	}

	var events []Event
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		payload, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var ev Event
		if json.Unmarshal([]byte(payload), &ev) != nil {
			continue
		}
		if ev.Timestamp.Before(since) {
			skipped++
			continue
		}
		events = append(events, ev)
		if len(events) >= max {
			break
		}
	}
	// A cancelled context here means the window closed normally, not a failure.
	if err := scanner.Err(); err != nil && ctx.Err() == nil {
		return events, skipped, fmt.Errorf("reading event stream: %w", err)
	}
	return events, skipped, nil
}

// --- pusher API -----------------------------------------------------------

// PublishEvent sends an event through the Pusher-compatible API, signing the
// request with the app's secret so the agent never has to compute an HMAC.
func (c *Client) PublishEvent(ctx context.Context, appID, channel, event, data string) error {
	app, err := c.GetApp(ctx, appID)
	if err != nil {
		return err
	}
	if data == "" {
		data = "{}"
	}
	body, err := json.Marshal(map[string]any{
		"name":    event,
		"channel": channel,
		"data":    data,
	})
	if err != nil {
		return err
	}

	path := c.Path + "/apps/" + appID + "/events"
	sum := md5.Sum(body) //nolint:gosec // body_md5 is Pusher's wire format, not a security control
	params := url.Values{
		"auth_key":       {app.Key},
		"auth_timestamp": {strconv.FormatInt(time.Now().Unix(), 10)},
		"auth_version":   {"1.0"},
		"body_md5":       {hex.EncodeToString(sum[:])},
	}
	// Pusher signs the query string sorted by key, with the signature excluded.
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
	sig := pusher.HTTPSignature(app.Secret, http.MethodPost, path, query)

	rawURL := c.BaseURL + path + "?" + query + "&auth_signature=" + sig
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach reverb at %s: %w", c.BaseURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("publish returned %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}
