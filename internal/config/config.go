package config

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/adrum/reverb-go/internal/apps"
	"gopkg.in/yaml.v3"
)

type Config struct {
	Server  Server              `yaml:"server"`
	Scaling Scaling             `yaml:"scaling"`
	Apps    []*apps.Application `yaml:"apps"`
}

type Server struct {
	Host           string `yaml:"host"`
	Port           int    `yaml:"port"`
	Path           string `yaml:"path"`
	Hostname       string `yaml:"hostname"`
	MaxRequestSize int    `yaml:"max_request_size"`
	// AuthTimestampGrace rejects a signed API request whose auth_timestamp is
	// older than this many seconds. Reverb does not check the timestamp at
	// all, so this defaults to 0 (off) to stay drop-in; Pusher's own
	// convention is 600. Setting it closes a replay window at the cost of
	// refusing clients whose clocks have drifted.
	AuthTimestampGrace int    `yaml:"auth_timestamp_grace"`
	TLSCert            string `yaml:"tls_cert"`
	TLSKey             string `yaml:"tls_key"`

	// Socket, when set, switches the listener from TCP host:port to a unix
	// domain socket at this filesystem path. Mutually exclusive with TLS —
	// terminate TLS at a reverse proxy in front of the socket instead.
	Socket     string `yaml:"socket"`
	SocketMode int    `yaml:"socket_mode"` // octal file mode; 0 → 0600
}

type Scaling struct {
	Enabled  bool   `yaml:"enabled"`
	Channel  string `yaml:"channel"`
	RedisURL string `yaml:"redis_url"`
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	Database int    `yaml:"database"`
	Timeout  int    `yaml:"timeout"`
}

func Default() *Config {
	return &Config{
		Server: Server{
			Host:               env("REVERB_SERVER_HOST", "0.0.0.0"),
			Port:               envInt("REVERB_SERVER_PORT", 8080),
			Path:               env("REVERB_SERVER_PATH", ""),
			Hostname:           env("REVERB_HOST", ""),
			MaxRequestSize:     envInt("REVERB_MAX_REQUEST_SIZE", 10000),
			AuthTimestampGrace: envInt("REVERB_AUTH_TIMESTAMP_GRACE", 0),
			TLSCert:            envAny("", "REVERB_TLS_CERT", "REVERB_SERVER_TLS_CERT"),
			TLSKey:             envAny("", "REVERB_TLS_KEY", "REVERB_SERVER_TLS_KEY"),
			Socket:             env("REVERB_SOCKET", ""),
			SocketMode:         envOctal("REVERB_SOCKET_MODE", 0),
		},
		Scaling: Scaling{
			Enabled:  envBool("REVERB_SCALING_ENABLED", false),
			Channel:  env("REVERB_SCALING_CHANNEL", "reverb"),
			RedisURL: env("REDIS_URL", ""),
			Host:     env("REDIS_HOST", "127.0.0.1"),
			Port:     envInt("REDIS_PORT", 6379),
			Username: env("REDIS_USERNAME", ""),
			Password: env("REDIS_PASSWORD", ""),
			Database: envInt("REDIS_DB", 0),
			Timeout:  envInt("REDIS_TIMEOUT", 60),
		},
	}
}

// LoadYAML loads configuration from a YAML file path. The file may also
// supply apps; if absent, env-based apps still apply.
func LoadYAML(path string) (*Config, error) {
	cfg := Default()
	if path == "" {
		return cfg, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	return cfg, nil
}

// LoadFromEnv constructs a single app from REVERB_APP_* env vars (the same
// shape Reverb's default config/reverb.php produces).
func (c *Config) LoadAppFromEnv() {
	id := env("REVERB_APP_ID", "")
	key := env("REVERB_APP_KEY", "")
	secret := env("REVERB_APP_SECRET", "")
	if id == "" || key == "" || secret == "" {
		return
	}
	app := &apps.Application{
		ID:                     id,
		Key:                    key,
		Secret:                 secret,
		PingInterval:           envInt("REVERB_APP_PING_INTERVAL", 60),
		ActivityTimeout:        envInt("REVERB_APP_ACTIVITY_TIMEOUT", 30),
		AllowedOrigins:         envList("REVERB_APP_ALLOWED_ORIGINS", []string{"*"}),
		MaxMessageSize:         envInt("REVERB_APP_MAX_MESSAGE_SIZE", 10000),
		AcceptClientEventsFrom: env("REVERB_APP_ACCEPT_CLIENT_EVENTS_FROM", "members"),
	}

	// Unset means unlimited, which is why this is a pointer and not a zero.
	if n := envInt("REVERB_APP_MAX_CONNECTIONS", 0); n > 0 {
		app.MaxConnections = &n
	}

	// Reverb publishes the whole rate_limiting block whether or not it is
	// enabled, so the limits are read even when the flag is off — turning it
	// on later then uses the values already configured.
	if envBool("REVERB_APP_RATE_LIMITING_ENABLED", false) ||
		os.Getenv("REVERB_APP_RATE_LIMIT_MAX_ATTEMPTS") != "" ||
		os.Getenv("REVERB_APP_RATE_LIMIT_DECAY_SECONDS") != "" {
		app.RateLimiting = &apps.RateLimiting{
			Enabled:          envBool("REVERB_APP_RATE_LIMITING_ENABLED", false),
			MaxAttempts:      envInt("REVERB_APP_RATE_LIMIT_MAX_ATTEMPTS", 60),
			DecaySeconds:     envInt("REVERB_APP_RATE_LIMIT_DECAY_SECONDS", 60),
			TerminateOnLimit: envBool("REVERB_APP_RATE_LIMIT_TERMINATE", false),
		}
	}

	c.Apps = append(c.Apps, app)
}

// envAny returns the first of the named variables that is set. Laravel for
// Go names the TLS pair REVERB_SERVER_TLS_CERT/_KEY, so both spellings are
// accepted rather than silently ignoring whichever the operator picked.
func envAny(d string, keys ...string) string {
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return d
}

// envList reads a comma-separated variable, trimming blanks. Laravel for Go
// reads allowed origins this way; PHP Reverb only takes them from its config
// array, so a single-app env setup had no way to set them here at all.
func envList(k string, d []string) []string {
	raw := os.Getenv(k)
	if strings.TrimSpace(raw) == "" {
		return d
	}
	out := make([]string, 0, strings.Count(raw, ",")+1)
	for _, part := range strings.Split(raw, ",") {
		if v := strings.TrimSpace(part); v != "" {
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return d
	}
	return out
}

// LoadFromLaravel shells out to `php artisan config:show reverb --json` (or
// equivalent) in the given Laravel project directory and merges the result.
// This is the "Butler-style" path — we rely on the local php binary rather
// than parsing PHP source ourselves.
func (c *Config) LoadFromLaravel(laravelPath string) error {
	if laravelPath == "" {
		return nil
	}
	abs, err := filepath.Abs(laravelPath)
	if err != nil {
		return err
	}
	cmd := exec.Command("php", "-r",
		`require __DIR__."/vendor/autoload.php"; $app = require __DIR__."/bootstrap/app.php"; $app->make(Illuminate\Contracts\Console\Kernel::class)->bootstrap(); echo json_encode(config("reverb"));`)
	cmd.Dir = abs
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("read laravel config: %w", err)
	}
	return c.mergeLaravelJSON(out)
}

func (c *Config) mergeLaravelJSON(raw []byte) error {
	var doc struct {
		Default string `json:"default"`
		Servers map[string]struct {
			Host           string `json:"host"`
			Port           any    `json:"port"`
			Path           string `json:"path"`
			Hostname       string `json:"hostname"`
			MaxRequestSize any    `json:"max_request_size"`
			Scaling        struct {
				Enabled bool   `json:"enabled"`
				Channel string `json:"channel"`
				Server  struct {
					URL      string `json:"url"`
					Host     string `json:"host"`
					Port     any    `json:"port"`
					Username string `json:"username"`
					Password string `json:"password"`
					Database any    `json:"database"`
					Timeout  any    `json:"timeout"`
				} `json:"server"`
			} `json:"scaling"`
		} `json:"servers"`
		Apps struct {
			Apps []struct {
				AppID                  string         `json:"app_id"`
				Key                    string         `json:"key"`
				Secret                 string         `json:"secret"`
				PingInterval           any            `json:"ping_interval"`
				ActivityTimeout        any            `json:"activity_timeout"`
				AllowedOrigins         []string       `json:"allowed_origins"`
				MaxMessageSize         any            `json:"max_message_size"`
				MaxConnections         any            `json:"max_connections"`
				AcceptClientEventsFrom string         `json:"accept_client_events_from"`
				Options                map[string]any `json:"options"`
			} `json:"apps"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("decode laravel config json: %w", err)
	}
	if srv, ok := doc.Servers[doc.Default]; ok {
		if srv.Host != "" {
			c.Server.Host = srv.Host
		}
		if p := toInt(srv.Port); p > 0 {
			c.Server.Port = p
		}
		c.Server.Path = srv.Path
		c.Server.Hostname = srv.Hostname
		if mrs := toInt(srv.MaxRequestSize); mrs > 0 {
			c.Server.MaxRequestSize = mrs
		}
		c.Scaling.Enabled = srv.Scaling.Enabled
		if srv.Scaling.Channel != "" {
			c.Scaling.Channel = srv.Scaling.Channel
		}
		c.Scaling.RedisURL = srv.Scaling.Server.URL
		if srv.Scaling.Server.Host != "" {
			c.Scaling.Host = srv.Scaling.Server.Host
		}
		if p := toInt(srv.Scaling.Server.Port); p > 0 {
			c.Scaling.Port = p
		}
		c.Scaling.Username = srv.Scaling.Server.Username
		c.Scaling.Password = srv.Scaling.Server.Password
		c.Scaling.Database = toInt(srv.Scaling.Server.Database)
		if t := toInt(srv.Scaling.Server.Timeout); t > 0 {
			c.Scaling.Timeout = t
		}
	}
	for _, a := range doc.Apps.Apps {
		if a.AppID == "" {
			continue
		}
		app := &apps.Application{
			ID:                     a.AppID,
			Key:                    a.Key,
			Secret:                 a.Secret,
			PingInterval:           orDefault(toInt(a.PingInterval), 60),
			ActivityTimeout:        orDefault(toInt(a.ActivityTimeout), 30),
			AllowedOrigins:         a.AllowedOrigins,
			MaxMessageSize:         orDefault(toInt(a.MaxMessageSize), 10000),
			AcceptClientEventsFrom: orDefault(a.AcceptClientEventsFrom, "members"),
			Options:                a.Options,
		}
		if mc := toInt(a.MaxConnections); mc > 0 {
			app.MaxConnections = &mc
		}
		if len(app.AllowedOrigins) == 0 {
			app.AllowedOrigins = []string{"*"}
		}
		c.Apps = append(c.Apps, app)
	}
	return nil
}

func toInt(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	case string:
		if n, err := strconv.Atoi(x); err == nil {
			return n
		}
	}
	return 0
}

func orDefault[T comparable](v, d T) T {
	var zero T
	if v == zero {
		return d
	}
	return v
}

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func envInt(k string, d int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return d
}

// envOctal parses an env var as a file mode (e.g. "0660" or "660"). Returns
// d when unset or unparseable.
func envOctal(k string, d int) int {
	v := os.Getenv(k)
	if v == "" {
		return d
	}
	n, err := strconv.ParseInt(v, 8, 32)
	if err != nil {
		return d
	}
	return int(n)
}

func envBool(k string, d bool) bool {
	if v := os.Getenv(k); v != "" {
		switch v {
		case "1", "true", "TRUE", "True", "yes":
			return true
		case "0", "false", "FALSE", "False", "no":
			return false
		}
	}
	return d
}
