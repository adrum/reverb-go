package admin

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/laravel/reverb-go/internal/apps"
)

// The JSON API lives under {prefix}/api and is the machine-facing counterpart
// to the HTML admin pages: same data, same permissions, no forms. It's
// deliberately separate from the Pusher-compatible API in internal/server,
// which authenticates per-app with the app secret and therefore can't manage
// the app list itself.
//
// Auth is APIMiddleware (session cookie or bearer token). Mutations from a
// cookie-authenticated caller additionally require an X-CSRF-Token header;
// bearer-authenticated callers don't, since a browser can't be tricked into
// attaching one cross-origin.

// mountAPI registers the JSON routes. Patterns use net/http's method +
// wildcard syntax, so each handler can assume its method and path shape.
func (s *Server) mountAPI(mux *http.ServeMux) {
	p := s.Prefix + "/api"

	mux.HandleFunc("GET "+p+"/meta", s.apiMeta)

	mux.HandleFunc("GET "+p+"/apps", s.apiAppsList)
	mux.HandleFunc("POST "+p+"/apps", s.apiAppCreate)
	mux.HandleFunc("GET "+p+"/apps/{id}", s.apiAppGet)
	mux.HandleFunc("PATCH "+p+"/apps/{id}", s.apiAppPatch)
	mux.HandleFunc("DELETE "+p+"/apps/{id}", s.apiAppDelete)
	mux.HandleFunc("POST "+p+"/apps/{id}/rotate-secret", s.apiAppRotateSecret)
	mux.HandleFunc("GET "+p+"/apps/{id}/channels", s.apiAppChannels)
	mux.HandleFunc("GET "+p+"/apps/{id}/connections", s.apiAppConnections)
	mux.HandleFunc("POST "+p+"/apps/{id}/users/{userID}/terminate", s.apiTerminateUser)

	mux.HandleFunc("GET "+p+"/channels", s.apiChannels)
	mux.HandleFunc("GET "+p+"/connections", s.apiConnections)
	mux.HandleFunc("POST "+p+"/connections/kick", s.apiKick)

	mux.HandleFunc("GET "+p+"/metrics", s.apiMetrics)
	mux.HandleFunc("GET "+p+"/audit", s.apiAudit)

	// The inspector stream is reachable at two paths on purpose. The HTML page
	// keeps using {prefix}/inspector/stream, which is cookie-gated like the rest
	// of the UI; scripts use this one, which accepts a bearer token. Serving the
	// same handler under both is what lets an API token stream events without
	// breaking the page in open-mode-plus-token setups, where the browser has no
	// token to send.
	if s.Tap != nil {
		mux.HandleFunc("GET "+p+"/events", s.handleInspectorStream)
	}

	// Anything else under /api is a 404 as JSON, not as the HTML dashboard.
	mux.HandleFunc(p+"/", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, http.StatusNotFound, "no such endpoint: "+r.Method+" "+r.URL.Path)
	})
}

// --- transport helpers ----------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ") // this API is read by humans at a terminal as often as by code
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// writeStoreErr maps store errors onto HTTP without leaking driver detail.
func writeStoreErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, apps.ErrUnknownApp):
		writeErr(w, http.StatusNotFound, "no such application")
	case errors.Is(err, apps.ErrReadOnly):
		writeErr(w, http.StatusConflict, "application is config-backed and cannot be modified; move it to the database to edit it")
	case errors.Is(err, apps.ErrDuplicate):
		writeErr(w, http.StatusConflict, "an application with this id or key already exists")
	default:
		writeErr(w, http.StatusInternalServerError, err.Error())
	}
}

// guard runs the checks every mutating endpoint needs: CSRF for cookie-based
// callers, then resolution of the target app. Returns false when it has
// already written a response.
func (s *Server) guard(w http.ResponseWriter, r *http.Request) bool {
	if TokenAuthed(r) {
		return true
	}
	if !s.Auth.ValidateCSRF(r, r.Header.Get("X-CSRF-Token")) {
		writeErr(w, http.StatusForbidden,
			"missing or invalid X-CSRF-Token (fetch one from GET ./meta, or authenticate with a bearer token)")
		return false
	}
	return true
}

// decode reads a JSON body, rejecting unknown fields so a typo'd key is a
// clear 400 rather than a silently ignored setting.
func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

// --- views ----------------------------------------------------------------

// appView is an Application plus the live numbers and the mutability flag the
// UI needs. Secrets are included: callers with API access already have full
// control, and the whole point of the endpoint is wiring up a client.
type appView struct {
	*apps.Application
	ReadOnly    bool `json:"read_only"`
	Connections int  `json:"connections"`
	Channels    int  `json:"channels"`
}

func (s *Server) view(a *apps.Application) appView {
	return appView{
		Application: a,
		ReadOnly:    a.IsConfigBacked(),
		Connections: s.Registry.Count(a.ID),
		Channels:    len(s.Channels.All(a.ID)),
	}
}

type channelView struct {
	AppID       string `json:"app_id"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Subscribers int    `json:"subscribers"`
}

type connectionView struct {
	AppID       string    `json:"app_id"`
	SocketID    string    `json:"socket_id"`
	Origin      string    `json:"origin,omitempty"`
	ConnectedAt time.Time `json:"connected_at"`
	LastSeen    time.Time `json:"last_seen"`
	Channels    []string  `json:"channels"`
}

func channelType(ch interface {
	IsPresence() bool
	IsCache() bool
	Name() string
}) string {
	switch {
	case ch.IsPresence():
		return "presence"
	case strings.HasPrefix(ch.Name(), "private-"):
		return "private"
	case ch.IsCache():
		return "cache"
	default:
		return "public"
	}
}

// --- meta -----------------------------------------------------------------

// version never returns an empty string: a blank field in the UI reads as a
// rendering bug, whereas "unknown" reads as what it is.
func (s *Server) version() string {
	if s.Version == "" {
		return "unknown"
	}
	return s.Version
}

func (s *Server) apiMeta(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"version":    s.version(),
		"prefix":     s.Prefix,
		"auth_mode":  s.Auth.Mode.String(),
		"inspector":  s.Tap != nil,
		"audit":      s.Audit != nil && s.Audit.db != nil,
		"started_at": s.StartedAt,
		"uptime":     time.Since(s.StartedAt).Truncate(time.Second).String(),
		// Cookie-authenticated clients need this for mutating calls. Empty for
		// bearer callers and in open mode, neither of which requires it.
		"csrf_token": s.Auth.CSRFToken(r),
	})
}

// --- apps -----------------------------------------------------------------

func (s *Server) apiAppsList(w http.ResponseWriter, r *http.Request) {
	all := s.Apps.All()
	out := make([]appView, 0, len(all))
	for _, a := range all {
		out = append(out, s.view(a))
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

func (s *Server) apiAppGet(w http.ResponseWriter, r *http.Request) {
	a, err := s.Apps.FindByID(r.PathValue("id"))
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.view(a))
}

// appInput is the create payload. Everything but id/key/secret is optional and
// falls back to the same defaults the HTML form uses.
type appInput struct {
	ID                     string             `json:"app_id"`
	Key                    string             `json:"key"`
	Secret                 string             `json:"secret"`
	PingInterval           int                `json:"ping_interval"`
	ActivityTimeout        int                `json:"activity_timeout"`
	MaxMessageSize         int                `json:"max_message_size"`
	MaxConnections         *int               `json:"max_connections"`
	AllowedOrigins         []string           `json:"allowed_origins"`
	AcceptClientEventsFrom string             `json:"accept_client_events_from"`
	RateLimiting           *apps.RateLimiting `json:"rate_limiting"`
}

func (s *Server) apiAppCreate(w http.ResponseWriter, r *http.Request) {
	if !s.guard(w, r) {
		return
	}
	var in appInput
	if !decode(w, r, &in) {
		return
	}
	a := &apps.Application{
		ID: strings.TrimSpace(in.ID), Key: strings.TrimSpace(in.Key), Secret: strings.TrimSpace(in.Secret),
		PingInterval: in.PingInterval, ActivityTimeout: in.ActivityTimeout,
		MaxMessageSize: in.MaxMessageSize, MaxConnections: in.MaxConnections,
		AllowedOrigins: in.AllowedOrigins, AcceptClientEventsFrom: in.AcceptClientEventsFrom,
		RateLimiting: in.RateLimiting,
		Source:       "db",
	}
	applyAppDefaults(a)
	if err := validateApp(a); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if err := s.Apps.Create(a); err != nil {
		writeStoreErr(w, err)
		return
	}
	s.recordAudit(r, "app.create", a.ID, "via api")
	writeJSON(w, http.StatusCreated, s.view(a))
}

// appPatch uses pointers throughout so "field absent" and "field set to the
// zero value" stay distinguishable — the difference between leaving
// max_connections alone and clearing it to unlimited.
type appPatch struct {
	Key                    *string            `json:"key"`
	Secret                 *string            `json:"secret"`
	PingInterval           *int               `json:"ping_interval"`
	ActivityTimeout        *int               `json:"activity_timeout"`
	MaxMessageSize         *int               `json:"max_message_size"`
	MaxConnections         *int               `json:"max_connections"`
	AllowedOrigins         *[]string          `json:"allowed_origins"`
	AcceptClientEventsFrom *string            `json:"accept_client_events_from"`
	RateLimiting           *apps.RateLimiting `json:"rate_limiting"`
}

func (s *Server) apiAppPatch(w http.ResponseWriter, r *http.Request) {
	if !s.guard(w, r) {
		return
	}
	existing, err := s.Apps.FindByID(r.PathValue("id"))
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	var p appPatch
	if !decode(w, r, &p) {
		return
	}

	// Copy before mutating: the in-memory config store hands back pointers to
	// its own entries, and a rejected Update must not leave them altered.
	updated := *existing
	if p.Key != nil {
		updated.Key = strings.TrimSpace(*p.Key)
	}
	if p.Secret != nil {
		updated.Secret = strings.TrimSpace(*p.Secret)
	}
	if p.PingInterval != nil {
		updated.PingInterval = *p.PingInterval
	}
	if p.ActivityTimeout != nil {
		updated.ActivityTimeout = *p.ActivityTimeout
	}
	if p.MaxMessageSize != nil {
		updated.MaxMessageSize = *p.MaxMessageSize
	}
	if p.MaxConnections != nil {
		if *p.MaxConnections <= 0 {
			updated.MaxConnections = nil // 0 or negative means "unlimited"
		} else {
			n := *p.MaxConnections
			updated.MaxConnections = &n
		}
	}
	if p.AllowedOrigins != nil {
		updated.AllowedOrigins = *p.AllowedOrigins
	}
	if p.AcceptClientEventsFrom != nil {
		updated.AcceptClientEventsFrom = *p.AcceptClientEventsFrom
	}
	if p.RateLimiting != nil {
		updated.RateLimiting = p.RateLimiting
	}
	updated.Source = "db"

	applyAppDefaults(&updated)
	if err := validateApp(&updated); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if err := s.Apps.Update(&updated); err != nil {
		writeStoreErr(w, err)
		return
	}
	s.recordAudit(r, "app.update", updated.ID, "via api")
	writeJSON(w, http.StatusOK, s.view(&updated))
}

func (s *Server) apiAppDelete(w http.ResponseWriter, r *http.Request) {
	if !s.guard(w, r) {
		return
	}
	id := r.PathValue("id")
	if err := s.Apps.Delete(id); err != nil {
		writeStoreErr(w, err)
		return
	}
	s.recordAudit(r, "app.delete", id, "via api")
	w.WriteHeader(http.StatusNoContent)
}

// apiAppRotateSecret issues a fresh secret.
//
// Live WebSocket connections are deliberately left alone: clients authenticate
// the socket with the app *key*, so they keep working. What breaks immediately
// is anything that signs with the secret — server-side event publishing and
// private/presence channel auth — until the Laravel side is updated. There is
// no grace window; the old secret stops being valid the moment this returns.
func (s *Server) apiAppRotateSecret(w http.ResponseWriter, r *http.Request) {
	if !s.guard(w, r) {
		return
	}
	existing, err := s.Apps.FindByID(r.PathValue("id"))
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	updated := *existing
	updated.Secret = newToken(20)
	updated.Source = "db"
	if err := s.Apps.Update(&updated); err != nil {
		writeStoreErr(w, err)
		return
	}
	s.recordAudit(r, "app.secret.rotate", updated.ID, "via api")
	writeJSON(w, http.StatusOK, s.view(&updated))
}

func applyAppDefaults(a *apps.Application) {
	if a.PingInterval == 0 {
		a.PingInterval = 60
	}
	if a.ActivityTimeout == 0 {
		a.ActivityTimeout = 30
	}
	if a.MaxMessageSize == 0 {
		a.MaxMessageSize = 10000
	}
	if a.AcceptClientEventsFrom == "" {
		a.AcceptClientEventsFrom = "members"
	}
	if len(a.AllowedOrigins) == 0 {
		a.AllowedOrigins = []string{"*"}
	}
}

func validateApp(a *apps.Application) error {
	var missing []string
	if a.ID == "" {
		missing = append(missing, "app_id")
	}
	if a.Key == "" {
		missing = append(missing, "key")
	}
	if a.Secret == "" {
		missing = append(missing, "secret")
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required field(s): %s", strings.Join(missing, ", "))
	}
	switch a.AcceptClientEventsFrom {
	case "all", "members", "none":
	default:
		return fmt.Errorf("accept_client_events_from must be one of all, members, none (got %q)", a.AcceptClientEventsFrom)
	}
	return nil
}

// --- channels / connections -----------------------------------------------

func (s *Server) channelViews(appIDs []string) []channelView {
	out := make([]channelView, 0)
	for _, id := range appIDs {
		for _, ch := range s.Channels.All(id) {
			out = append(out, channelView{
				AppID: id, Name: ch.Name(), Type: channelType(ch), Subscribers: ch.Count(),
			})
		}
	}
	return out
}

func (s *Server) connectionViews(appIDs []string) []connectionView {
	out := make([]connectionView, 0)
	for _, id := range appIDs {
		for _, c := range s.Registry.ForApp(id) {
			channels := s.Channels.ChannelsForConnection(id, c.ID())
			if channels == nil {
				channels = []string{}
			}
			out = append(out, connectionView{
				AppID: id, SocketID: c.ID(), Origin: c.Origin(),
				ConnectedAt: c.ConnectedAt(), LastSeen: c.LastSeen(), Channels: channels,
			})
		}
	}
	return out
}

func (s *Server) allAppIDs() []string {
	all := s.Apps.All()
	ids := make([]string, 0, len(all))
	for _, a := range all {
		ids = append(ids, a.ID)
	}
	return ids
}

func (s *Server) apiChannels(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"data": s.channelViews(s.allAppIDs())})
}

func (s *Server) apiConnections(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"data": s.connectionViews(s.allAppIDs())})
}

func (s *Server) apiAppChannels(w http.ResponseWriter, r *http.Request) {
	a, err := s.Apps.FindByID(r.PathValue("id"))
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": s.channelViews([]string{a.ID})})
}

func (s *Server) apiAppConnections(w http.ResponseWriter, r *http.Request) {
	a, err := s.Apps.FindByID(r.PathValue("id"))
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": s.connectionViews([]string{a.ID})})
}

func (s *Server) apiKick(w http.ResponseWriter, r *http.Request) {
	if !s.guard(w, r) {
		return
	}
	var in struct {
		AppID    string `json:"app_id"`
		SocketID string `json:"socket_id"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.AppID == "" || in.SocketID == "" {
		writeErr(w, http.StatusUnprocessableEntity, "app_id and socket_id are required")
		return
	}
	c := s.Registry.Find(in.AppID, in.SocketID)
	if c == nil {
		writeErr(w, http.StatusNotFound, "no such open connection")
		return
	}
	c.Disconnect()
	s.recordAudit(r, "conn.kick", in.SocketID, "app="+in.AppID+" via api")
	writeJSON(w, http.StatusOK, map[string]any{"disconnected": 1})
}

func (s *Server) apiTerminateUser(w http.ResponseWriter, r *http.Request) {
	if !s.guard(w, r) {
		return
	}
	a, err := s.Apps.FindByID(r.PathValue("id"))
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	userID := r.PathValue("userID")
	count := 0
	for _, ch := range s.Channels.All(a.ID) {
		if !ch.IsPresence() {
			continue
		}
		for _, conn := range ch.ConnectionsForUser(userID) {
			conn.Disconnect()
			count++
		}
	}
	s.recordAudit(r, "conn.terminate", userID, fmt.Sprintf("app=%s sockets=%d via api", a.ID, count))
	writeJSON(w, http.StatusOK, map[string]any{"disconnected": count})
}

// --- metrics / audit ------------------------------------------------------

func (s *Server) apiMetrics(w http.ResponseWriter, r *http.Request) {
	snap := s.Metrics.Snapshot()
	channels := 0
	for _, id := range s.allAppIDs() {
		channels += len(s.Channels.All(id))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"open_connections": s.Registry.TotalOpen(),
		"channels":         channels,
		"apps":             len(s.Apps.All()),
		"uptime":           time.Since(s.StartedAt).Truncate(time.Second).String(),
		"totals":           snap,
	})
}

func (s *Server) apiAudit(w http.ResponseWriter, r *http.Request) {
	if s.Audit == nil || s.Audit.db == nil {
		writeErr(w, http.StatusNotFound, "audit log requires a database (--db)")
		return
	}
	limit := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			writeErr(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		limit = min(n, 1000)
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": s.Audit.Recent(limit)})
}
