package server

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/laravel/reverb-go/internal/apps"
	"github.com/laravel/reverb-go/internal/pusher"
)

// defaultMaxRequestSize matches Reverb's own default, and applies when the
// caller leaves MaxRequestSize unset.
const defaultMaxRequestSize = 10_000

// HTTPServer exposes the Pusher HTTP API plus a health check.
type HTTPServer struct {
	Apps       apps.Store
	Channels   *pusher.ChannelManager
	Registry   *pusher.Registry
	Dispatcher *pusher.Dispatcher
	Publisher  pusher.NodePublisher // optional pub/sub fan-out; nil if disabled
	Path       string
	// AuthTimestampGrace, when positive, rejects a signed request whose
	// auth_timestamp is older than that many seconds. Off by default: Reverb
	// never checks the timestamp, so enabling it is a deliberate divergence
	// that trades drop-in fidelity for closing a replay window.
	AuthTimestampGrace int
	// MaxRequestSize caps an API request body in bytes. Zero means the
	// default. The body has to be read before the signature can be checked —
	// the signature covers its MD5 — so without a cap anyone who can reach
	// the port can make the server buffer an unbounded request.
	MaxRequestSize int
	Log            *slog.Logger
}

func (s *HTTPServer) maxRequestSize() int64 {
	if s.MaxRequestSize > 0 {
		return int64(s.MaxRequestSize)
	}
	return defaultMaxRequestSize
}

// Mux returns an http.ServeMux wired to every Pusher API route.
func (s *HTTPServer) Mux() *http.ServeMux {
	mux := http.NewServeMux()
	prefix := strings.TrimRight("/"+strings.Trim(s.Path, "/"), "/")
	if prefix == "" {
		mux.HandleFunc("/up", s.health)
		mux.HandleFunc("/apps/", s.dispatchAPI)
		return mux
	}
	mux.HandleFunc(prefix+"/up", s.health)
	mux.HandleFunc(prefix+"/apps/", s.dispatchAPI)
	return mux
}

// health answers the same body Reverb does, so a probe that matches on
// content rather than status behaves identically against either server.
func (s *HTTPServer) health(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"health":"OK"}`))
}

// dispatchAPI routes /apps/{id}/... requests to the right handler. We don't
// use a router library — the surface is small and fixed.
func (s *HTTPServer) dispatchAPI(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if s.Path != "" {
		path = stripPrefix(path, s.Path)
	}
	// Expected forms:
	//   POST /apps/{id}/events
	//   POST /apps/{id}/batch_events
	//   GET  /apps/{id}/connections
	//   GET  /apps/{id}/channels
	//   GET  /apps/{id}/channels/{channel}
	//   GET  /apps/{id}/channels/{channel}/users
	//   POST /apps/{id}/users/{userId}/terminate_connections
	parts := strings.Split(strings.TrimPrefix(path, "/apps/"), "/")
	if len(parts) < 2 {
		http.NotFound(w, r)
		return
	}
	appID := parts[0]
	app, err := s.Apps.FindByID(appID)
	if err != nil {
		http.Error(w, "no matching application", http.StatusNotFound)
		return
	}

	// Bounded before the signature check, which is the only order that helps:
	// verifying the signature requires the body's MD5, so an unauthenticated
	// caller gets to hand us a body either way. MaxBytesReader caps what that
	// costs and reports the overrun distinctly from a broken connection.
	limit := s.maxRequestSize()
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "Payload too large.", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	_ = r.Body.Close()

	if !verifyPusherSignature(r, body, app.Secret, path) {
		http.Error(w, "Authentication signature invalid.", http.StatusUnauthorized)
		return
	}
	if !s.timestampFresh(r) {
		http.Error(w, "Authentication signature invalid.", http.StatusUnauthorized)
		return
	}

	switch {
	case r.Method == http.MethodPost && len(parts) == 2 && parts[1] == "events":
		s.handleEvents(w, app, body)
	case r.Method == http.MethodPost && len(parts) == 2 && parts[1] == "batch_events":
		s.handleBatchEvents(w, app, body)
	case r.Method == http.MethodGet && len(parts) == 2 && parts[1] == "channels":
		s.handleListChannels(w, r, app)
	case r.Method == http.MethodGet && len(parts) == 3 && parts[1] == "channels":
		s.handleChannel(w, r, app, parts[2])
	case r.Method == http.MethodGet && len(parts) == 4 && parts[1] == "channels" && parts[3] == "users":
		s.handleChannelUsers(w, app, parts[2])
	case r.Method == http.MethodGet && len(parts) == 2 && parts[1] == "connections":
		s.handleConnections(w, app)
	case r.Method == http.MethodPost && len(parts) == 4 && parts[1] == "users" && parts[3] == "terminate_connections":
		s.handleTerminate(w, app, parts[2])
	default:
		http.NotFound(w, r)
	}
}

// --- handlers -------------------------------------------------------------

type eventsRequest struct {
	Name     string   `json:"name"`
	Data     string   `json:"data"`
	Channels []string `json:"channels"`
	Channel  string   `json:"channel"`
	SocketID string   `json:"socket_id"`
	Info     string   `json:"info"`
}

func (s *HTTPServer) handleEvents(w http.ResponseWriter, app *apps.Application, body []byte) {
	var req eventsRequest
	if err := json.Unmarshal(body, &req); err != nil || req.Name == "" || req.Data == "" {
		http.Error(w, "invalid payload", http.StatusUnprocessableEntity)
		return
	}
	channels := req.Channels
	if len(channels) == 0 && req.Channel != "" {
		channels = []string{req.Channel}
	}
	if len(channels) == 0 {
		http.Error(w, "channels required", http.StatusUnprocessableEntity)
		return
	}
	ev := pusher.EventPayload{
		Event:    req.Name,
		Channels: channels,
		Data:     req.Data,
		Except:   req.SocketID,
	}
	s.Dispatcher.DispatchLocal(app, ev)
	if s.Publisher != nil {
		_ = s.Publisher.Publish(app, ev)
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *HTTPServer) handleBatchEvents(w http.ResponseWriter, app *apps.Application, body []byte) {
	var req struct {
		Batch []eventsRequest `json:"batch"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid payload", http.StatusUnprocessableEntity)
		return
	}
	for _, e := range req.Batch {
		channels := e.Channels
		if len(channels) == 0 && e.Channel != "" {
			channels = []string{e.Channel}
		}
		if e.Name == "" || len(channels) == 0 || e.Data == "" {
			continue
		}
		ev := pusher.EventPayload{Event: e.Name, Channels: channels, Data: e.Data, Except: e.SocketID}
		s.Dispatcher.DispatchLocal(app, ev)
		if s.Publisher != nil {
			_ = s.Publisher.Publish(app, ev)
		}
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *HTTPServer) handleListChannels(w http.ResponseWriter, r *http.Request, app *apps.Application) {
	prefix := r.URL.Query().Get("filter_by_prefix")
	infoFields := splitInfo(r.URL.Query().Get("info"))

	channels := map[string]map[string]any{}
	for _, ch := range s.Channels.All(app.ID) {
		if prefix != "" && !strings.HasPrefix(ch.Name(), prefix) {
			continue
		}
		entry := map[string]any{}
		for _, f := range infoFields {
			switch f {
			case "user_count":
				if ch.IsPresence() {
					entry["user_count"] = len(ch.UserIDs())
				}
			case "subscription_count":
				entry["subscription_count"] = ch.Count()
			}
		}
		channels[ch.Name()] = entry
	}
	writeJSON(w, http.StatusOK, map[string]any{"channels": channels})
}

func (s *HTTPServer) handleChannel(w http.ResponseWriter, r *http.Request, app *apps.Application, name string) {
	ch := s.Channels.Find(app.ID, name)
	infoFields := splitInfo(r.URL.Query().Get("info"))

	out := map[string]any{
		"occupied": ch != nil && ch.Count() > 0,
	}
	if ch == nil {
		out["subscription_count"] = 0
		writeJSON(w, http.StatusOK, out)
		return
	}
	for _, f := range infoFields {
		switch f {
		case "user_count":
			if ch.IsPresence() {
				out["user_count"] = len(ch.UserIDs())
			}
		case "subscription_count":
			out["subscription_count"] = ch.Count()
		}
	}
	if _, ok := out["subscription_count"]; !ok {
		out["subscription_count"] = ch.Count()
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *HTTPServer) handleChannelUsers(w http.ResponseWriter, app *apps.Application, name string) {
	ch := s.Channels.Find(app.ID, name)
	if ch == nil || !ch.IsPresence() {
		http.Error(w, "channel not found", http.StatusNotFound)
		return
	}
	// Each id is echoed in the type the member joined with, so a numeric
	// user_id comes back as a number rather than a quoted string.
	ids := ch.UserIDs()
	users := make([]map[string]json.RawMessage, 0, len(ids))
	for _, id := range ids {
		users = append(users, map[string]json.RawMessage{"id": id})
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": users})
}

func (s *HTTPServer) handleConnections(w http.ResponseWriter, app *apps.Application) {
	writeJSON(w, http.StatusOK, map[string]any{
		"connections": s.Registry.Count(app.ID),
	})
}

func (s *HTTPServer) handleTerminate(w http.ResponseWriter, app *apps.Application, userID string) {
	seen := make(map[string]struct{})
	for _, ch := range s.Channels.All(app.ID) {
		if !ch.IsPresence() {
			continue
		}
		for _, conn := range ch.ConnectionsForUser(userID) {
			if _, dup := seen[conn.ID()]; dup {
				continue
			}
			seen[conn.ID()] = struct{}{}
			conn.Disconnect()
		}
	}
	if s.Publisher != nil {
		_ = s.Publisher.PublishTerminate(app, userID)
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

// --- helpers --------------------------------------------------------------

func splitInfo(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// timestampFresh enforces AuthTimestampGrace when it is configured. A valid
// signature is replayable forever without it, since the signature covers the
// timestamp but nothing compares it to the clock. Always true when the grace
// is unset, which is Reverb's own behaviour.
func (s *HTTPServer) timestampFresh(r *http.Request) bool {
	if s.AuthTimestampGrace <= 0 {
		return true
	}
	raw := r.URL.Query().Get("auth_timestamp")
	if raw == "" {
		return false
	}
	ts, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return false
	}
	// Absolute difference, so a clock running ahead is refused too.
	drift := time.Now().Unix() - ts
	if drift < 0 {
		drift = -drift
	}
	return drift <= int64(s.AuthTimestampGrace)
}

// verifyPusherSignature mirrors Controller::verifySignature: signs
// METHOD\nPATH\nsorted-querystring-with-body_md5 with the app secret.
func verifyPusherSignature(r *http.Request, body []byte, secret, path string) bool {
	q := r.URL.Query()
	provided := q.Get("auth_signature")
	if provided == "" {
		return false
	}
	q.Del("auth_signature")
	q.Del("body_md5")
	q.Del("appId")
	q.Del("appKey")
	q.Del("channelName")
	if len(body) > 0 {
		sum := md5.Sum(body)
		q.Set("body_md5", hex.EncodeToString(sum[:]))
	}

	// Sort keys, build "k=v&k=v" (values are NOT url-encoded — matches PHP).
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := q[k]
		v := strings.Join(vs, ",")
		// PHP joins arrays with "," but most pusher signers pass a single value.
		parts = append(parts, fmt.Sprintf("%s=%s", k, v))
	}
	qs := strings.Join(parts, "&")

	want := pusher.HTTPSignature(secret, r.Method, path, qs)
	return constantTimeEqual(want, provided)
}

func constantTimeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var diff byte
	for i := range a {
		diff |= a[i] ^ b[i]
	}
	return diff == 0
}
