package config

import (
	"testing"
)

// Reverb publishes these in config/reverb.php and reads them from the
// environment. The fields existed here and worked through YAML and the admin
// UI, but a single-app .env setting them was silently dropped — someone who
// set a connection limit got none at all.

func loadApp(t *testing.T, envs map[string]string) *Config {
	t.Helper()
	t.Setenv("REVERB_APP_ID", "local")
	t.Setenv("REVERB_APP_KEY", "key")
	t.Setenv("REVERB_APP_SECRET", "secret")
	for k, v := range envs {
		t.Setenv(k, v)
	}
	c := &Config{}
	c.LoadAppFromEnv()
	if len(c.Apps) != 1 {
		t.Fatalf("want one app, got %d", len(c.Apps))
	}
	return c
}

func TestMaxConnectionsFromEnv(t *testing.T) {
	c := loadApp(t, map[string]string{"REVERB_APP_MAX_CONNECTIONS": "100"})

	app := c.Apps[0]
	if app.MaxConnections == nil {
		t.Fatal("REVERB_APP_MAX_CONNECTIONS was ignored — the app has no limit")
	}
	if *app.MaxConnections != 100 {
		t.Fatalf("max connections = %d, want 100", *app.MaxConnections)
	}
}

// Unset means unlimited, which is why the field is a pointer.
func TestMaxConnectionsUnsetMeansUnlimited(t *testing.T) {
	c := loadApp(t, nil)

	if c.Apps[0].MaxConnections != nil {
		t.Fatalf("want no limit, got %d", *c.Apps[0].MaxConnections)
	}
}

func TestRateLimitFromEnv(t *testing.T) {
	c := loadApp(t, map[string]string{
		"REVERB_APP_RATE_LIMITING_ENABLED":    "true",
		"REVERB_APP_RATE_LIMIT_MAX_ATTEMPTS":  "10",
		"REVERB_APP_RATE_LIMIT_DECAY_SECONDS": "30",
		"REVERB_APP_RATE_LIMIT_TERMINATE":     "true",
	})

	rl := c.Apps[0].RateLimiting
	if rl == nil {
		t.Fatal("rate limiting env was ignored — connections are unlimited")
	}
	if !rl.Enabled || rl.MaxAttempts != 10 || rl.DecaySeconds != 30 || !rl.TerminateOnLimit {
		t.Fatalf("rate limiting = %+v", *rl)
	}
}

// Reverb's defaults when the flag is on but the numbers are left alone.
func TestRateLimitDefaults(t *testing.T) {
	c := loadApp(t, map[string]string{"REVERB_APP_RATE_LIMITING_ENABLED": "true"})

	rl := c.Apps[0].RateLimiting
	if rl == nil || rl.MaxAttempts != 60 || rl.DecaySeconds != 60 {
		t.Fatalf("want Reverb's 60/60 defaults, got %+v", rl)
	}
	if rl.TerminateOnLimit {
		t.Error("terminate_on_limit defaults to false in Reverb")
	}
}

// Limits configured while the flag is off are kept, so turning it on later
// uses them rather than silently reverting to the defaults.
func TestRateLimitValuesKeptWhileDisabled(t *testing.T) {
	c := loadApp(t, map[string]string{"REVERB_APP_RATE_LIMIT_MAX_ATTEMPTS": "5"})

	rl := c.Apps[0].RateLimiting
	if rl == nil {
		t.Fatal("configured limits were dropped")
	}
	if rl.Enabled {
		t.Error("rate limiting should stay off until it is enabled")
	}
	if rl.MaxAttempts != 5 {
		t.Fatalf("max attempts = %d, want the configured 5", rl.MaxAttempts)
	}
}

func TestNoRateLimitBlockWhenNothingIsSet(t *testing.T) {
	c := loadApp(t, nil)

	if c.Apps[0].RateLimiting != nil {
		t.Fatalf("want no rate limiting block, got %+v", c.Apps[0].RateLimiting)
	}
}

func TestAllowedOriginsFromEnv(t *testing.T) {
	c := loadApp(t, map[string]string{
		"REVERB_APP_ALLOWED_ORIGINS": "*.test, app.example.com ,",
	})

	got := c.Apps[0].AllowedOrigins
	if len(got) != 2 || got[0] != "*.test" || got[1] != "app.example.com" {
		t.Fatalf("allowed origins = %v, want the two trimmed entries", got)
	}
}

func TestAllowedOriginsDefaultsToAny(t *testing.T) {
	c := loadApp(t, nil)

	if got := c.Apps[0].AllowedOrigins; len(got) != 1 || got[0] != "*" {
		t.Fatalf("allowed origins = %v, want [*]", got)
	}
}

// Laravel for Go names the TLS pair REVERB_SERVER_TLS_*; accept both
// spellings rather than ignoring whichever the operator picked.
func TestTLSEnvAliases(t *testing.T) {
	t.Run("our spelling", func(t *testing.T) {
		t.Setenv("REVERB_TLS_CERT", "/certs/a.pem")
		t.Setenv("REVERB_TLS_KEY", "/certs/a-key.pem")
		c, err := LoadYAML("")
		if err != nil {
			t.Fatal(err)
		}
		if c.Server.TLSCert != "/certs/a.pem" || c.Server.TLSKey != "/certs/a-key.pem" {
			t.Fatalf("cert=%q key=%q", c.Server.TLSCert, c.Server.TLSKey)
		}
	})

	t.Run("Laravel for Go spelling", func(t *testing.T) {
		t.Setenv("REVERB_SERVER_TLS_CERT", "/certs/b.pem")
		t.Setenv("REVERB_SERVER_TLS_KEY", "/certs/b-key.pem")
		c, err := LoadYAML("")
		if err != nil {
			t.Fatal(err)
		}
		if c.Server.TLSCert != "/certs/b.pem" || c.Server.TLSKey != "/certs/b-key.pem" {
			t.Fatalf("cert=%q key=%q", c.Server.TLSCert, c.Server.TLSKey)
		}
	})

	t.Run("ours wins when both are set", func(t *testing.T) {
		t.Setenv("REVERB_TLS_CERT", "/certs/a.pem")
		t.Setenv("REVERB_SERVER_TLS_CERT", "/certs/b.pem")
		c, err := LoadYAML("")
		if err != nil {
			t.Fatal(err)
		}
		if c.Server.TLSCert != "/certs/a.pem" {
			t.Fatalf("cert = %q, want the first spelling to win", c.Server.TLSCert)
		}
	})
}
