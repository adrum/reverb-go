// Package admin serves the reverb-go operational dashboard, app CRUD, channel
// inspector, and connection-management UI at a configurable URL prefix
// (default /_reverb/).
package admin

import (
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/laravel/reverb-go/internal/apps"
	"github.com/laravel/reverb-go/internal/pusher"
)

//go:embed templates/*.html
var tmplFS embed.FS

//go:embed static/*
var staticFS embed.FS

// Server hosts every admin route under Prefix (default "/_reverb").
type Server struct {
	Prefix    string
	Apps      apps.Store
	Channels  *pusher.ChannelManager
	Registry  *pusher.Registry
	Metrics   *pusher.Metrics
	Tap       *pusher.Tap   // non-nil only when inspector is enabled
	Auth      *Auth
	OIDC      *OIDCProvider // non-nil only in OIDC mode
	Audit     *AuditLog     // nil = no audit persistence (no SQL backend)
	Log       *slog.Logger
	StartedAt time.Time
	// Version is the running binary's build version, surfaced in the UI and in
	// GET {prefix}/api/meta so clients can feature-detect. Empty renders as
	// "unknown" rather than blank.
	Version string

	loginLimit *LoginLimiter
	tmpls      *template.Template // never executed directly — see loadTemplates
	fragments  *template.Template // pre-cloned set for standalone partials
}

// Mount registers admin routes onto the given mux.
func (s *Server) Mount(mux *http.ServeMux) error {
	if s.Prefix == "" {
		s.Prefix = "/_reverb"
	}
	s.Prefix = strings.TrimRight(s.Prefix, "/")
	if s.StartedAt.IsZero() {
		s.StartedAt = time.Now()
	}
	if s.loginLimit == nil {
		s.loginLimit = NewLoginLimiter(5, time.Minute)
	}
	if err := s.loadTemplates(); err != nil {
		return err
	}

	// Static assets — served unauthenticated so the login page can style itself.
	sub, _ := fs.Sub(staticFS, "static")
	mux.Handle(s.Prefix+"/static/", http.StripPrefix(s.Prefix+"/static/", http.FileServer(http.FS(sub))))

	// Login routes — always unauthenticated.
	mux.HandleFunc(s.Prefix+"/login", s.handleLogin)
	mux.HandleFunc(s.Prefix+"/logout", s.handleLogout)
	if s.OIDC != nil {
		mux.HandleFunc(s.Prefix+"/oidc/login", s.OIDC.HandleLogin)
		mux.HandleFunc(s.Prefix+"/oidc/callback", s.OIDC.HandleCallback(s.Prefix))
	}

	// JSON API. Mounted before the HTML routes because its prefix is more
	// specific than the catch-all below, and it needs different auth failure
	// behaviour (401 JSON, not a redirect to a login page).
	apiMux := http.NewServeMux()
	s.mountAPI(apiMux)
	mux.Handle(s.Prefix+"/api/", s.Auth.APIMiddleware(apiMux))

	// Authenticated routes.
	protected := http.NewServeMux()
	protected.HandleFunc(s.Prefix+"/", s.handleDashboard)
	protected.HandleFunc(s.Prefix+"/dashboard/live", s.handleDashLive)
	protected.HandleFunc(s.Prefix+"/status", s.handleStatus)
	protected.HandleFunc(s.Prefix+"/apps", s.handleAppsList)
	protected.HandleFunc(s.Prefix+"/apps/new", s.handleAppForm)
	protected.HandleFunc(s.Prefix+"/apps/", s.handleAppRoutes) // /apps/{id} /apps/{id}/edit /apps/{id}/delete
	protected.HandleFunc(s.Prefix+"/channels", s.handleChannels)
	protected.HandleFunc(s.Prefix+"/connections", s.handleConnections)
	protected.HandleFunc(s.Prefix+"/connections/list", s.handleConnectionsList)
	protected.HandleFunc(s.Prefix+"/connections/terminate", s.handleTerminate)
	protected.HandleFunc(s.Prefix+"/connections/kick", s.handleKickSocket)
	if s.Tap != nil {
		protected.HandleFunc(s.Prefix+"/inspector", s.handleInspector)
		protected.HandleFunc(s.Prefix+"/inspector/stream", s.handleInspectorStream)
	}
	protected.HandleFunc(s.Prefix+"/audit", s.handleAudit)
	mux.Handle(s.Prefix+"/", s.Auth.Middleware(s.Prefix, protected))
	return nil
}

func (s *Server) loadTemplates() error {
	t := template.New("").Funcs(template.FuncMap{
		"or": func(a, b any) any {
			if a == nil || a == "" || a == 0 {
				return b
			}
			return a
		},
		"since": func(t time.Time) string {
			d := time.Since(t).Truncate(time.Second)
			return d.String() + " ago"
		},
	})
	entries, err := fs.ReadDir(tmplFS, "templates")
	if err != nil {
		return err
	}
	for _, e := range entries {
		b, err := tmplFS.ReadFile("templates/" + e.Name())
		if err != nil {
			return err
		}
		if _, err := t.Parse(string(b)); err != nil {
			return fmt.Errorf("parse %s: %w", e.Name(), err)
		}
	}
	s.tmpls = t

	// s.tmpls must never be executed directly. html/template escapes and locks
	// a whole template set the first time any member runs, and a locked set
	// can't be cloned — so one execution would break every subsequent
	// renderPage with `cannot Clone "" after it has executed`. Fragment
	// handlers get their own clone, taken here while the root is still
	// pristine; re-executing that clone is fine, it's only cloning-after-exec
	// that's forbidden.
	frag, err := t.Clone()
	if err != nil {
		return fmt.Errorf("clone fragment templates: %w", err)
	}
	s.fragments = frag
	return nil
}

// baseData fills the layout's required fields.
type baseData struct {
	Title       string
	Prefix      string
	Version     string
	Active      string     // nav tab to mark current; "" matches nothing
	Status      statusData // live connection count in the top bar
	Bare        bool       // render without nav chrome (login)
	AuthOn      bool
	AuthMode    string
	InspectorOn bool
	AuditOn     bool
	CSRF        string // empty in open mode — templates render `<input type=hidden value="">`, which is fine
}

// statusData drives the top bar's connection indicator. It renders on every
// page and refreshes itself on a timer.
type statusData struct {
	Prefix    string
	OpenConns int
	Live      bool
}

func (s *Server) statusData() statusData {
	open := s.Registry.TotalOpen()
	return statusData{Prefix: s.Prefix, OpenConns: open, Live: open > 0}
}

func (s *Server) base(title, active string, r *http.Request) baseData {
	return baseData{
		Title: title, Prefix: s.Prefix, Version: s.version(), Active: active,
		Status:      s.statusData(),
		AuthOn:      s.Auth.Enabled(),
		AuthMode:    s.Auth.Mode.String(),
		InspectorOn: s.Tap != nil,
		AuditOn:     s.Audit != nil && s.Audit.db != nil,
		CSRF:        s.Auth.CSRFToken(r),
	}
}

// baseBare is the layout without nav chrome — used by the login page, which
// has nothing to navigate to yet.
func (s *Server) baseBare(title string, r *http.Request) baseData {
	b := s.base(title, "", r)
	b.Bare = true
	return b
}

// Each page handler reparses its own content template into a clone so that
// the layout's `{{template "content" .}}` resolves to *this* page's content.
func (s *Server) renderPage(w http.ResponseWriter, pageName string, data any) {
	t, err := s.tmpls.Clone()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	// Re-parse just the page we want so its `content` block wins.
	pageBytes, err := tmplFS.ReadFile("templates/" + pageName + ".html")
	if err != nil {
		http.Error(w, "template not found: "+pageName, 500)
		return
	}
	if _, err := t.Parse(string(pageBytes)); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := t.ExecuteTemplate(w, "layout", data); err != nil {
		s.Log.Warn("render", "err", err)
	}
}

// csrfOK validates the form's csrf_token field against the session. The login
// page is skipped (no session yet); everything else gates on a match. Renders
// a 403 directly when the check fails so callers can just `if !s.csrfOK(...) { return }`.
func (s *Server) csrfOK(w http.ResponseWriter, r *http.Request) bool {
	_ = r.ParseForm()
	supplied := r.PostFormValue("csrf_token")
	if !s.Auth.ValidateCSRF(r, supplied) {
		http.Error(w, "CSRF token invalid or missing", http.StatusForbidden)
		return false
	}
	return true
}

// --- Auth handlers --------------------------------------------------------

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !s.Auth.Enabled() {
		http.Redirect(w, r, s.Prefix+"/", http.StatusSeeOther)
		return
	}
	if s.Auth.Mode == ModeBasic && r.Method == http.MethodPost {
		if !s.loginLimit.Allow(clientIP(r)) {
			w.Header().Set("Retry-After", "60")
			http.Error(w, "Too many login attempts; try again in a minute.", http.StatusTooManyRequests)
			return
		}
		_ = r.ParseForm()
		user := r.PostFormValue("user")
		pass := r.PostFormValue("password")
		if s.Auth.Check(user, pass) {
			id := s.Auth.Issue(user)
			SetSessionCookie(w, id, 24*time.Hour)
			s.recordAudit(r, "login.ok", user, "")
			next := r.PostFormValue("next")
			if next == "" || !strings.HasPrefix(next, s.Prefix) {
				next = s.Prefix + "/"
			}
			http.Redirect(w, r, next, http.StatusSeeOther)
			return
		}
		s.recordAudit(r, "login.fail", user, "")
		s.renderLogin(w, r, "Invalid credentials")
		return
	}
	s.renderLogin(w, r, "")
}

func (s *Server) renderLogin(w http.ResponseWriter, r *http.Request, errMsg string) {
	s.renderPage(w, "login", struct {
		baseData
		Error string
		Next  string
	}{s.baseBare("Sign in", r), errMsg, r.URL.Query().Get("next")})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie("reverb_admin"); err == nil {
		s.Auth.Revoke(c.Value)
	}
	SetSessionCookie(w, "", 0)
	http.Redirect(w, r, s.Prefix+"/login", http.StatusSeeOther)
}

// --- Dashboard ------------------------------------------------------------

// dashData is every number on the dashboard, taken from one moment. The full
// page and the polled fragment both render from this, so the counters can't
// drift apart the way they do when only part of the page refreshes.
type dashData struct {
	OpenConns    int
	ChannelCount int
	AppCount     int
	Snapshot     pusher.SnapshotResult
	Spark        sparkData
	Uptime       string
}

func (s *Server) dashData() dashData {
	channelCount := 0
	appList := s.Apps.All()
	for _, a := range appList {
		channelCount += len(s.Channels.All(a.ID))
	}
	return dashData{
		OpenConns:    s.Registry.TotalOpen(),
		ChannelCount: channelCount,
		AppCount:     len(appList),
		Snapshot:     s.Metrics.Snapshot(),
		Spark:        s.sparkData(),
		Uptime:       time.Since(s.StartedAt).Truncate(time.Second).String(),
	}
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != s.Prefix+"/" && r.URL.Path != s.Prefix {
		http.NotFound(w, r)
		return
	}
	s.renderPage(w, "dashboard", struct {
		baseData
		Dash dashData
	}{s.base("Dashboard", "dashboard", r), s.dashData()})
}

// handleStatus serves the top bar's connection indicator, polled from every
// page so the count doesn't go stale between navigations.
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.fragments.ExecuteTemplate(w, "status", s.statusData()); err != nil {
		s.Log.Warn("status", "err", err)
	}
}

// handleDashLive serves the dashboard's polled region.
// Executes the pre-cloned fragment set, never s.tmpls — see loadTemplates.
func (s *Server) handleDashLive(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.fragments.ExecuteTemplate(w, "dashlive", s.dashData()); err != nil {
		s.Log.Warn("dashboard fragment", "err", err)
	}
}

// --- Apps -----------------------------------------------------------------

type appRow struct {
	App         *apps.Application
	Connections int
	Channels    int
}

func (s *Server) handleAppsList(w http.ResponseWriter, r *http.Request) {
	rows := make([]appRow, 0)
	for _, a := range s.Apps.All() {
		rows = append(rows, appRow{App: a, Connections: s.Registry.Count(a.ID), Channels: len(s.Channels.All(a.ID))})
	}
	s.renderPage(w, "apps", struct {
		baseData
		Apps []appRow
	}{s.base("Apps", "apps", r), rows})
}

func (s *Server) handleAppForm(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		s.handleAppCreate(w, r)
		return
	}
	// Pre-generate the key and secret. They're random strings either way, and
	// asking someone to invent one invites "test"/"secret" on a server that may
	// not stay on localhost. The app ID is left blank because it's the one
	// field a human should choose — it's how they'll recognise the app.
	// Reloading the page mints a fresh pair.
	draft := &apps.Application{
		Key:                    newToken(10),
		Secret:                 newToken(20),
		PingInterval:           60,
		ActivityTimeout:        30,
		MaxMessageSize:         10000,
		AcceptClientEventsFrom: "members",
	}
	s.renderPage(w, "app_form", struct {
		baseData
		App    *apps.Application
		Action string
		IsNew  bool
		Error  string
	}{s.base("New app", "apps", r), draft, s.Prefix + "/apps/new", true, ""})
}

func (s *Server) handleAppCreate(w http.ResponseWriter, r *http.Request) {
	if !s.csrfOK(w, r) {
		return
	}
	a, err := parseAppForm(r)
	if err != nil {
		s.renderPage(w, "app_form", struct {
			baseData
			App    *apps.Application
			Action string
			IsNew  bool
			Error  string
		}{s.base("New app", "apps", r), a, s.Prefix + "/apps/new", true, err.Error()})
		return
	}
	a.Source = "db"
	if err := s.Apps.Create(a); err != nil {
		s.renderPage(w, "app_form", struct {
			baseData
			App    *apps.Application
			Action string
			IsNew  bool
			Error  string
		}{s.base("New app", "apps", r), a, s.Prefix + "/apps/new", true, err.Error()})
		return
	}
	s.recordAudit(r, "app.create", a.ID, "")
	http.Redirect(w, r, s.Prefix+"/apps", http.StatusSeeOther)
}

// handleAppRoutes dispatches /apps/{id}, /apps/{id}/edit, /apps/{id}/delete.
func (s *Server) handleAppRoutes(w http.ResponseWriter, r *http.Request) {
	// CSRF runs before app lookup: an attacker shouldn't need a valid app ID
	// to be told "no" — and 404-before-CSRF would leak app-existence.
	if r.Method == http.MethodPost && !s.csrfOK(w, r) {
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, s.Prefix+"/apps/")
	parts := strings.Split(rest, "/")
	id := parts[0]
	if id == "" {
		http.Redirect(w, r, s.Prefix+"/apps", http.StatusSeeOther)
		return
	}
	app, err := s.Apps.FindByID(id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if len(parts) == 1 {
		// Detail page → just edit form prefilled.
		s.renderAppEdit(w, r, app, "")
		return
	}
	switch parts[1] {
	case "edit":
		if r.Method == http.MethodPost {
			updated, err := parseAppForm(r)
			if err != nil {
				s.renderAppEdit(w, r, updated, err.Error())
				return
			}
			updated.ID = app.ID
			updated.Source = "db"
			if err := s.Apps.Update(updated); err != nil {
				s.renderAppEdit(w, r, updated, err.Error())
				return
			}
			s.recordAudit(r, "app.update", updated.ID, "")
			http.Redirect(w, r, s.Prefix+"/apps", http.StatusSeeOther)
			return
		}
		s.renderAppEdit(w, r, app, "")
	case "delete":
		if r.Method != http.MethodPost {
			http.Error(w, "POST required", http.StatusMethodNotAllowed)
			return
		}
		if err := s.Apps.Delete(app.ID); err == nil {
			s.recordAudit(r, "app.delete", app.ID, "")
		}
		http.Redirect(w, r, s.Prefix+"/apps", http.StatusSeeOther)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) renderAppEdit(w http.ResponseWriter, r *http.Request, app *apps.Application, errMsg string) {
	s.renderPage(w, "app_form", struct {
		baseData
		App    *apps.Application
		Action string
		IsNew  bool
		Error  string
	}{s.base("Edit "+app.ID, "apps", r), app, s.Prefix + "/apps/" + app.ID + "/edit", false, errMsg})
}

func parseAppForm(r *http.Request) (*apps.Application, error) {
	if err := r.ParseForm(); err != nil {
		return nil, err
	}
	a := &apps.Application{
		ID:                     strings.TrimSpace(r.PostFormValue("app_id")),
		Key:                    strings.TrimSpace(r.PostFormValue("key")),
		Secret:                 strings.TrimSpace(r.PostFormValue("secret")),
		AcceptClientEventsFrom: r.PostFormValue("accept_client_events_from"),
	}
	if a.ID == "" || a.Key == "" || a.Secret == "" {
		return a, fmt.Errorf("id, key, and secret are required")
	}
	a.PingInterval = atoiOr(r.PostFormValue("ping_interval"), 60)
	a.ActivityTimeout = atoiOr(r.PostFormValue("activity_timeout"), 30)
	a.MaxMessageSize = atoiOr(r.PostFormValue("max_message_size"), 10000)
	if mc := strings.TrimSpace(r.PostFormValue("max_connections")); mc != "" {
		n, _ := strconv.Atoi(mc)
		if n > 0 {
			a.MaxConnections = &n
		}
	}
	for _, line := range strings.Split(r.PostFormValue("allowed_origins"), "\n") {
		if v := strings.TrimSpace(line); v != "" {
			a.AllowedOrigins = append(a.AllowedOrigins, v)
		}
	}
	if len(a.AllowedOrigins) == 0 {
		a.AllowedOrigins = []string{"*"}
	}
	if r.PostFormValue("rl_enabled") != "" {
		a.RateLimiting = &apps.RateLimiting{
			Enabled:          true,
			MaxAttempts:      atoiOr(r.PostFormValue("rl_max_attempts"), 60),
			DecaySeconds:     atoiOr(r.PostFormValue("rl_decay_seconds"), 60),
			TerminateOnLimit: r.PostFormValue("rl_terminate") != "",
		}
	}
	return a, nil
}

func atoiOr(s string, def int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
		return v
	}
	return def
}

// --- Channels / Connections ----------------------------------------------

type channelRow struct {
	AppID           string
	Name            string
	SubscriberCount int
	Type            string
}

func (s *Server) handleChannels(w http.ResponseWriter, r *http.Request) {
	rows := []channelRow{}
	for _, a := range s.Apps.All() {
		for _, ch := range s.Channels.All(a.ID) {
			kind := "public"
			switch {
			case ch.IsPresence():
				kind = "presence"
			case strings.HasPrefix(ch.Name(), "private-"):
				kind = "private"
			case ch.IsCache():
				kind = "cache"
			}
			rows = append(rows, channelRow{
				AppID: a.ID, Name: ch.Name(), SubscriberCount: ch.Count(), Type: kind,
			})
		}
	}
	s.renderPage(w, "channels", struct {
		baseData
		Channels []channelRow
	}{s.base("Channels", "channels", r), rows})
}

func (s *Server) handleConnections(w http.ResponseWriter, r *http.Request) {
	rows := []appRow{}
	for _, a := range s.Apps.All() {
		rows = append(rows, appRow{App: a, Connections: s.Registry.Count(a.ID)})
	}
	s.renderPage(w, "connections", struct {
		baseData
		Apps []appRow
	}{s.base("Connections", "connections", r), rows})
}

// connectionRow is what the list page renders.
type connectionRow struct {
	SocketID    string
	AppID       string
	Origin      string
	ConnectedAt time.Time
	LastSeen    time.Time
	Channels    []string
}

func (s *Server) handleConnectionsList(w http.ResponseWriter, r *http.Request) {
	var rows []connectionRow
	for _, a := range s.Apps.All() {
		for _, c := range s.Registry.ForApp(a.ID) {
			rows = append(rows, connectionRow{
				SocketID:    c.ID(),
				AppID:       a.ID,
				Origin:      c.Origin(),
				ConnectedAt: c.ConnectedAt(),
				LastSeen:    c.LastSeen(),
				Channels:    s.Channels.ChannelsForConnection(a.ID, c.ID()),
			})
		}
	}
	s.renderPage(w, "connection_list", struct {
		baseData
		Rows []connectionRow
		Now  time.Time
	}{s.base("Sessions", "connections", r), rows, time.Now()})
}

// handleKickSocket disconnects a single socket by ID.
func (s *Server) handleKickSocket(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	if !s.csrfOK(w, r) {
		return
	}
	appID := r.PostFormValue("app_id")
	socketID := r.PostFormValue("socket_id")
	if c := s.Registry.Find(appID, socketID); c != nil {
		c.Disconnect()
		s.recordAudit(r, "conn.kick", socketID, "app="+appID)
	}
	http.Redirect(w, r, s.Prefix+"/connections/list", http.StatusSeeOther)
}

func (s *Server) handleTerminate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	if !s.csrfOK(w, r) {
		return
	}
	appID := r.PostFormValue("app_id")
	userID := r.PostFormValue("user_id")
	if appID == "" || userID == "" {
		http.Error(w, "app_id + user_id required", http.StatusBadRequest)
		return
	}
	app, err := s.Apps.FindByID(appID)
	if err != nil {
		http.Error(w, "unknown app", http.StatusNotFound)
		return
	}
	count := 0
	for _, ch := range s.Channels.All(app.ID) {
		if !ch.IsPresence() {
			continue
		}
		for _, conn := range ch.ConnectionsForUser(userID) {
			conn.Disconnect()
			count++
		}
	}
	s.recordAudit(r, "conn.terminate", userID, fmt.Sprintf("app=%s sockets=%d", app.ID, count))
	http.Redirect(w, r, s.Prefix+"/connections", http.StatusSeeOther)
}

// --- Audit ----------------------------------------------------------------

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	if s.Audit == nil {
		http.Error(w, "audit log requires --db", http.StatusNotFound)
		return
	}
	events := s.Audit.Recent(200)
	s.renderPage(w, "audit", struct {
		baseData
		Events []AuditEvent
	}{s.base("Audit log", "audit", r), events})
}

// --- Inspector ------------------------------------------------------------

func (s *Server) handleInspector(w http.ResponseWriter, r *http.Request) {
	s.renderPage(w, "inspector", s.base("Inspector", "inspector", r))
}

func (s *Server) handleInspectorStream(w http.ResponseWriter, r *http.Request) {
	if s.Tap == nil {
		http.NotFound(w, r)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ch, cancel := s.Tap.Subscribe(64)
	defer cancel()

	// Backfill last few seconds for context.
	for _, ev := range s.Tap.Recent() {
		writeSSE(w, ev)
	}
	flusher.Flush()

	keepalive := time.NewTicker(20 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			writeSSE(w, ev)
			flusher.Flush()
		case <-keepalive.C:
			_, _ = w.Write([]byte(": keepalive\n\n"))
			flusher.Flush()
		}
	}
}

func writeSSE(w http.ResponseWriter, ev pusher.TapEvent) {
	b, _ := json.Marshal(ev)
	_, _ = w.Write([]byte("data: "))
	_, _ = w.Write(b)
	_, _ = w.Write([]byte("\n\n"))
}
