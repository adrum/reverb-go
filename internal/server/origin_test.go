package server

import "testing"

func TestOriginAllowed(t *testing.T) {
	cases := []struct {
		name    string
		allowed []string
		origin  string
		want    bool
	}{
		// Empty origin (non-browser client) always passes.
		{"empty origin", []string{"example.com"}, "", true},

		// Default (empty allowlist) → local-dev defaults.
		{"default allows .test", nil, "https://my-app.test", true},
		{"default allows .test deep subdomain", nil, "https://api.my-app.test", true},
		{"default allows localhost", nil, "http://localhost", true},
		{"default allows localhost:port", nil, "http://localhost:3000", true},
		{"default allows 127.0.0.1", nil, "http://127.0.0.1:8080", true},
		{"default allows ipv6 loopback", nil, "http://[::1]:8080", true},
		{"default allows *.localhost", nil, "http://app.localhost:3000", true},
		{"default rejects random domain", nil, "https://evil.com", false},

		// Exact host matching — no substring, no prefix tricks.
		{"exact match passes", []string{"example.com"}, "https://example.com", true},
		{"exact match with port", []string{"example.com"}, "https://example.com:8443", true},
		{"substring NOT matched (the bug)", []string{"example.com"}, "https://evil-example.com", false},
		{"prefix NOT matched", []string{"example.com"}, "https://example.com.evil.com", false},

		// Wildcard subdomain.
		{"wildcard matches subdomain", []string{"*.example.com"}, "https://app.example.com", true},
		{"wildcard matches deep subdomain", []string{"*.example.com"}, "https://a.b.example.com", true},
		{"wildcard does NOT match bare apex", []string{"*.example.com"}, "https://example.com", false},
		{"wildcard does NOT match sibling", []string{"*.example.com"}, "https://example.com.evil.com", false},

		// Full-origin (scheme-qualified) pattern.
		{"scheme-qualified exact", []string{"https://example.com"}, "https://example.com", true},
		{"scheme-qualified rejects different scheme", []string{"https://example.com"}, "http://example.com", false},

		// Catch-all.
		{"star matches anything", []string{"*"}, "https://anywhere.example", true},

		// Mixed: explicit list still applies (no default merge once user supplies one).
		{"explicit list overrides defaults", []string{"foo.com"}, "https://my-app.test", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := originAllowed(c.origin, c.allowed); got != c.want {
				t.Errorf("origin=%q allowed=%v: got %v, want %v", c.origin, c.allowed, got, c.want)
			}
		})
	}
}
