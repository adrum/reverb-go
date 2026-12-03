package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/laravel/reverb-go/internal/admin"
	"github.com/laravel/reverb-go/internal/apps"
	"github.com/laravel/reverb-go/internal/config"
	"github.com/laravel/reverb-go/internal/pubsub"
	"github.com/laravel/reverb-go/internal/pusher"
	"github.com/laravel/reverb-go/internal/server"
)

// Build metadata injected by goreleaser via -ldflags="-X main.version=... ".
// Dev builds keep the defaults.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	// Subcommands are matched before flag parsing so `reverb mcp --url ...`
	// doesn't collide with the server's own flag set.
	if len(os.Args) > 1 && os.Args[1] == "mcp" {
		build := resolveBuildInfo(version, commit, date, debug.ReadBuildInfo)
		if err := runMCP(os.Args[2:], build); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		host          string
		port          int
		path          string
		yamlPath      string
		laravelPath   string
		pubsubFormat  string
		tlsCert       string
		tlsKey        string
		socketPath    string
		socketModeStr string
		dbDSN         string
		adminPrefix   string
		adminDisabled bool
		inspectorOn   bool
		showVersion   bool
		verbose       bool
	)
	flag.StringVar(&host, "host", "", "bind host (overrides config)")
	flag.IntVar(&port, "port", 0, "bind port (overrides config)")
	flag.StringVar(&path, "path", "", "URL prefix (overrides config)")
	flag.StringVar(&yamlPath, "config", "", "path to YAML config")
	flag.StringVar(&laravelPath, "laravel-config", "", "path to Laravel project root to ingest config/reverb.php")
	flag.StringVar(&pubsubFormat, "pubsub-format", "json", "scaling pub/sub wire format: json or php")
	flag.StringVar(&tlsCert, "tls-cert", "", "TLS certificate file")
	flag.StringVar(&tlsKey, "tls-key", "", "TLS private key file")
	flag.StringVar(&socketPath, "socket", "", "listen on a unix domain socket at this path instead of host:port")
	flag.StringVar(&socketModeStr, "socket-mode", "", "octal file mode for the unix socket (default 0600)")
	flag.StringVar(&dbDSN, "db", "", `database DSN for dynamic apps. Examples:
	  sqlite:///var/lib/reverb/apps.db
	  postgres://user:pass@host:5432/reverb?sslmode=disable
	(also accepted: bare path → SQLite; file:... → SQLite)`)
	flag.StringVar(&adminPrefix, "admin-prefix", "/_reverb", "URL prefix for admin UI")
	flag.BoolVar(&adminDisabled, "admin-disabled", false, "disable admin UI completely")
	flag.BoolVar(&inspectorOn, "inspector", false, "enable the live broadcast inspector (feature flag)")
	flag.BoolVar(&showVersion, "version", false, "print version and exit")
	flag.BoolVar(&verbose, "v", false, "verbose logging")
	flag.Parse()

	build := resolveBuildInfo(version, commit, date, debug.ReadBuildInfo)
	if showVersion {
		fmt.Println(build)
		return nil
	}

	// Env fallback for flag-only options. Flag values take precedence when set.
	if dbDSN == "" {
		dbDSN = os.Getenv("REVERB_DB")
	}

	logLevel := slog.LevelInfo
	if verbose {
		logLevel = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: logLevel}))

	cfg, err := config.LoadYAML(yamlPath)
	if err != nil {
		return err
	}
	cfg.LoadAppFromEnv()
	if laravelPath != "" {
		if err := cfg.LoadFromLaravel(laravelPath); err != nil {
			return err
		}
	}
	if host != "" {
		cfg.Server.Host = host
	}
	if port != 0 {
		cfg.Server.Port = port
	}
	if path != "" {
		cfg.Server.Path = path
	}
	if tlsCert != "" {
		cfg.Server.TLSCert = tlsCert
	}
	if tlsKey != "" {
		cfg.Server.TLSKey = tlsKey
	}
	if socketPath != "" {
		cfg.Server.Socket = socketPath
	}
	if socketModeStr != "" {
		n, err := strconv.ParseInt(socketModeStr, 8, 32)
		if err != nil {
			return fmt.Errorf("--socket-mode %q: must be octal (e.g. 0660)", socketModeStr)
		}
		cfg.Server.SocketMode = int(n)
	}

	// Build the app store: config-backed static manager always loaded; an
	// optional SQL store (SQLite or Postgres, chosen by DSN) is layered on top.
	var store apps.Store = apps.NewManager(cfg.Apps)
	var sqlStore *apps.SQLStore
	if dbDSN != "" {
		sqlStore, err = apps.Open(dbDSN)
		if err != nil {
			return fmt.Errorf("open db: %w", err)
		}
		store = apps.NewMerged(apps.NewManager(cfg.Apps), sqlStore)
		log.Info("apps store", "driver", sqlStore.Dialect(), "config_apps", len(cfg.Apps), "db_apps", len(sqlStore.All()))
	}

	if len(store.All()) == 0 && dbDSN == "" {
		return fmt.Errorf("no applications configured (set REVERB_APP_* env, --config, --laravel-config, or --db)")
	}

	// Pusher runtime.
	metrics := pusher.NewMetrics(300)
	tap := pusher.NewTap(500)
	if inspectorOn {
		tap.SetEnabled(true)
	}
	channels := pusher.NewChannelManager()
	channels.Tap = tap
	registry := pusher.NewRegistry()
	registry.Metrics = metrics
	dispatcher := &pusher.Dispatcher{Channels: channels, Metrics: metrics}
	handler := pusher.NewHandler(channels)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	go metrics.Run(ctx.Done(), registry.TotalOpen)

	var publisher pusher.NodePublisher
	var scaling *pubsub.Driver
	if cfg.Scaling.Enabled {
		drv, err := pubsub.New(cfg.Scaling, pubsub.Format(pubsubFormat), store, dispatcher, channels, registry, log)
		if err != nil {
			return fmt.Errorf("scaling: %w", err)
		}
		if drv != nil {
			if err := drv.Start(ctx); err != nil {
				return fmt.Errorf("scaling start: %w", err)
			}
			scaling = drv
			publisher = drv
			log.Info("redis scaling enabled", "channel", cfg.Scaling.Channel, "format", pubsubFormat)
		}
	}

	ws := &server.WSServer{
		Apps: store, Handler: handler, Channels: channels, Registry: registry,
		Metrics: metrics, Tap: tap, Path: cfg.Server.Path, Log: log,
	}
	httpAPI := &server.HTTPServer{
		Apps: store, Channels: channels, Registry: registry,
		Dispatcher: dispatcher, Publisher: publisher,
		Path: cfg.Server.Path, MaxRequestSize: cfg.Server.MaxRequestSize,
		AuthTimestampGrace: cfg.Server.AuthTimestampGrace, Log: log,
	}

	mux := http.NewServeMux()
	for pat, h := range muxHandlers(httpAPI) {
		mux.Handle(pat, h)
	}
	wsPrefix := strings.TrimRight("/"+strings.Trim(cfg.Server.Path, "/"), "/") + "/app/"
	mux.Handle(wsPrefix, ws.HTTPHandler())

	// Admin UI.
	if !adminDisabled {
		oidcCfg, oidcOn := readOIDCConfig()
		basicUser := os.Getenv("REVERB_ADMIN_USER")
		basicPass := os.Getenv("REVERB_ADMIN_PASSWORD")
		if oidcOn && basicUser != "" {
			log.Warn("REVERB_ADMIN_USER ignored because REVERB_OIDC_ISSUER is set; OIDC mode wins by design")
		}
		auth := admin.NewAuth(basicUser, basicPass, oidcOn)
		auth.APIToken = os.Getenv("REVERB_ADMIN_API_TOKEN")

		// The admin API can read every app secret and mint new ones, so an
		// unauthenticated admin surface reachable off-box is a credential leak,
		// not just an information leak. Default config is local-only, so warn
		// rather than refuse.
		if !auth.Enabled() && auth.APIToken == "" && !isLoopbackBind(cfg.Server.Host, cfg.Server.Socket) {
			log.Warn("admin UI and API are unauthenticated and bound to a non-loopback address — anyone who can reach this port can read and rotate app secrets",
				"bind", cfg.Server.Host, "prefix", adminPrefix,
				"fix", "set REVERB_ADMIN_USER/REVERB_ADMIN_PASSWORD, REVERB_ADMIN_API_TOKEN, or --admin-disabled")
		}

		adminSrv := &admin.Server{
			Prefix: adminPrefix, Apps: store, Channels: channels, Registry: registry,
			Metrics: metrics, Auth: auth, Log: log, Version: build.Version,
		}
		if inspectorOn {
			adminSrv.Tap = tap
		}
		if oidcOn {
			provider, err := admin.NewOIDCProvider(ctx, oidcCfg, auth, log)
			if err != nil {
				return fmt.Errorf("oidc: %w", err)
			}
			adminSrv.OIDC = provider
		}
		if sqlStore != nil {
			audit, err := admin.NewAuditLog(sqlStore.DB(), sqlStore.Dialect())
			if err != nil {
				return fmt.Errorf("audit log: %w", err)
			}
			adminSrv.Audit = audit
		}
		if err := adminSrv.Mount(mux); err != nil {
			return fmt.Errorf("admin mount: %w", err)
		}
		log.Info("admin UI", "prefix", adminPrefix, "mode", auth.Mode.String(),
			"inspector", inspectorOn, "api_token", auth.APIToken != "")
		if auth.Mode == admin.ModeOpen && auth.APIToken != "" {
			log.Info("admin API requires a bearer token; the HTML UI remains open",
				"api", adminPrefix+"/api")
		}
	}

	useTLS := cfg.Server.TLSCert != "" && cfg.Server.TLSKey != ""
	useSocket := cfg.Server.Socket != ""
	if useSocket && useTLS {
		return fmt.Errorf("--socket and --tls-cert/--tls-key are mutually exclusive (terminate TLS at a reverse proxy in front of the socket)")
	}

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Build the listener based on transport. Unix sockets need explicit cleanup
	// of any stale socket file at the path before binding, then again on shutdown.
	var listener net.Listener
	var listenDesc string
	switch {
	case useSocket:
		mode := cfg.Server.SocketMode
		if mode == 0 {
			mode = 0o600
		}
		l, err := listenUnix(cfg.Server.Socket, os.FileMode(mode))
		if err != nil {
			return fmt.Errorf("listen unix %s: %w", cfg.Server.Socket, err)
		}
		listener = l
		listenDesc = "unix://" + cfg.Server.Socket
	default:
		addr := fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.Port)
		srv.Addr = addr
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return fmt.Errorf("listen tcp %s: %w", addr, err)
		}
		listener = l
		scheme := "http"
		if useTLS {
			scheme = "https"
		}
		listenDesc = scheme + "://" + addr
	}
	log.Info("reverb-go listening", "addr", listenDesc, "apps", len(store.All()), "path", cfg.Server.Path)

	errCh := make(chan error, 1)
	go func() {
		if useTLS {
			errCh <- srv.ServeTLS(listener, cfg.Server.TLSCert, cfg.Server.TLSKey)
		} else {
			errCh <- srv.Serve(listener)
		}
	}()

	select {
	case <-ctx.Done():
		log.Info("shutting down", "open_connections", registry.TotalOpen())
		// Send pusher:error 4200 to every live connection so clients reconnect
		// immediately to the next available node, then drop them. Pusher-protocol
		// clients (pusher-js, Echo) treat 4200 as "try again right now."
		registry.Drain("Server is shutting down", 500*time.Millisecond)
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutCancel()
		_ = srv.Shutdown(shutCtx)
		if scaling != nil {
			_ = scaling.Close()
		}
		if sqlStore != nil {
			_ = sqlStore.Close()
		}
		if useSocket {
			_ = os.Remove(cfg.Server.Socket)
		}
		return nil
	case err := <-errCh:
		return err
	}
}

// listenUnix binds a unix domain socket at path, removing any stale socket
// file from a previous crash. Refuses to remove non-socket files so we don't
// clobber data by accident.
func listenUnix(path string, mode os.FileMode) (net.Listener, error) {
	if fi, err := os.Stat(path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%s exists and is not a socket — refusing to remove", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("remove stale socket: %w", err)
		}
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, mode); err != nil {
		_ = l.Close()
		_ = os.Remove(path)
		return nil, fmt.Errorf("chmod socket: %w", err)
	}
	return l, nil
}

// isLoopbackBind reports whether the server is reachable only from this
// machine. A unix socket qualifies; so does an explicit loopback host. An empty
// host means "all interfaces", which does not.
func isLoopbackBind(host, socket string) bool {
	if socket != "" {
		return true
	}
	if host == "" {
		return false
	}
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
		return ip.IsLoopback()
	}
	return strings.EqualFold(host, "localhost")
}

// readOIDCConfig reads REVERB_OIDC_* env vars. Returns (cfg, false) when the
// issuer is unset (= OIDC not configured); otherwise returns the parsed
// config and true.
func readOIDCConfig() (admin.OIDCConfig, bool) {
	issuer := os.Getenv("REVERB_OIDC_ISSUER")
	if issuer == "" {
		return admin.OIDCConfig{}, false
	}
	splitList := func(v string) []string {
		if v == "" {
			return nil
		}
		parts := strings.Split(v, ",")
		out := parts[:0]
		for _, p := range parts {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		return out
	}
	return admin.OIDCConfig{
		IssuerURL:      issuer,
		ClientID:       os.Getenv("REVERB_OIDC_CLIENT_ID"),
		ClientSecret:   os.Getenv("REVERB_OIDC_CLIENT_SECRET"),
		RedirectURL:    os.Getenv("REVERB_OIDC_REDIRECT_URL"),
		Scopes:         splitList(os.Getenv("REVERB_OIDC_SCOPES")),
		AllowedEmails:  splitList(os.Getenv("REVERB_OIDC_ALLOWED_EMAILS")),
		AllowedDomains: splitList(os.Getenv("REVERB_OIDC_ALLOWED_DOMAINS")),
		AllowedGroups:  splitList(os.Getenv("REVERB_OIDC_ALLOWED_GROUPS")),
	}, true
}

func muxHandlers(s *server.HTTPServer) map[string]http.Handler {
	out := map[string]http.Handler{}
	prefix := strings.TrimRight("/"+strings.Trim(s.Path, "/"), "/")
	out[prefix+"/up"] = s.Mux()
	out[prefix+"/apps/"] = s.Mux()
	if prefix == "" {
		out["/up"] = s.Mux()
		out["/apps/"] = s.Mux()
	}
	return out
}
