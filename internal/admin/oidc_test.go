package admin

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/laravel/reverb-go/internal/apps"
	"github.com/laravel/reverb-go/internal/pusher"
)

// fakeIdP is a tiny OIDC provider that supports just enough of the spec to
// drive the code flow in tests:
//   - /.well-known/openid-configuration
//   - /jwks
//   - /authorize  (returns a code; doesn't render a login UI)
//   - /token      (exchanges code for an ID token signed by `key`)
type fakeIdP struct {
	key      *rsa.PrivateKey
	signer   jose.Signer
	keyID    string
	issuer   string
	srv      *httptest.Server
	clientID string

	// Per-test claims to embed in the issued ID token.
	emailToIssue  string
	groupsToIssue []string
}

func newFakeIdP(t *testing.T, clientID string) *fakeIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa: %v", err)
	}
	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.RS256, Key: key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "test-key"),
	)
	if err != nil {
		t.Fatalf("signer: %v", err)
	}
	idp := &fakeIdP{key: key, signer: signer, keyID: "test-key", clientID: clientID}

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                idp.issuer,
			"authorization_endpoint":                idp.issuer + "/authorize",
			"token_endpoint":                        idp.issuer + "/token",
			"jwks_uri":                              idp.issuer + "/jwks",
			"response_types_supported":              []string{"code"},
			"subject_types_supported":               []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{{
				"kty": "RSA", "alg": "RS256", "use": "sig", "kid": idp.keyID,
				"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
				"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
			}},
		})
	})
	mux.HandleFunc("/authorize", func(w http.ResponseWriter, r *http.Request) {
		// Skip user interaction; immediately redirect back with a deterministic code.
		redirect := r.URL.Query().Get("redirect_uri")
		state := r.URL.Query().Get("state")
		u, _ := url.Parse(redirect)
		q := u.Query()
		q.Set("code", "test-code")
		q.Set("state", state)
		u.RawQuery = q.Encode()
		http.Redirect(w, r, u.String(), http.StatusFound)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		idToken := idp.signIDToken(t)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "test-access",
			"token_type":   "Bearer",
			"expires_in":   3600,
			"id_token":     idToken,
		})
	})
	idp.srv = httptest.NewServer(mux)
	idp.issuer = idp.srv.URL
	t.Cleanup(idp.srv.Close)
	return idp
}

func (i *fakeIdP) signIDToken(t *testing.T) string {
	t.Helper()
	claims := map[string]any{
		"iss":   i.issuer,
		"aud":   i.clientID,
		"sub":   "test-subject",
		"exp":   time.Now().Add(5 * time.Minute).Unix(),
		"iat":   time.Now().Unix(),
		"email": i.emailToIssue,
	}
	if len(i.groupsToIssue) > 0 {
		claims["groups"] = i.groupsToIssue
	}
	tok, err := jwt.Signed(i.signer).Claims(claims).Serialize()
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return tok
}

// mountWithOIDC stands up a full admin server hooked to a fakeIdP and returns
// (admin URL, the IdP so tests can tweak claims).
func mountWithOIDC(t *testing.T, cfgMutator func(*OIDCConfig)) (*httptest.Server, *fakeIdP, *Auth) {
	t.Helper()
	idp := newFakeIdP(t, "test-client")
	store := apps.NewManager([]*apps.Application{{ID: "a", Key: "k", Secret: "s"}})
	channels := pusher.NewChannelManager()
	registry := pusher.NewRegistry()
	metrics := pusher.NewMetrics(10)
	auth := NewAuth("", "", true /* oidcConfigured */)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	cfg := OIDCConfig{
		IssuerURL:     idp.issuer,
		ClientID:      idp.clientID,
		ClientSecret:  "test-secret",
		AllowedEmails: []string{"alice@example.com"},
	}
	if cfgMutator != nil {
		cfgMutator(&cfg)
	}

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cfg.RedirectURL = srv.URL + "/_reverb/oidc/callback"

	provider, err := NewOIDCProvider(context.Background(), cfg, auth, logger)
	if err != nil {
		t.Fatalf("NewOIDCProvider: %v", err)
	}

	s := &Server{
		Prefix: "/_reverb", Apps: store, Channels: channels, Registry: registry,
		Metrics: metrics, Auth: auth, OIDC: provider, Log: logger,
		StartedAt: time.Now(),
	}
	if err := s.Mount(mux); err != nil {
		t.Fatalf("mount: %v", err)
	}
	return srv, idp, auth
}

func TestOIDC_HappyPath_AllowedEmail(t *testing.T) {
	srv, idp, auth := mountWithOIDC(t, nil)
	idp.emailToIssue = "alice@example.com"

	jar, _ := cookieJar()
	client := &http.Client{Jar: jar}

	// Hit / → redirected to /login → click "Sign in" → bounced through IdP
	// → callback → session cookie set → / loads.
	resp, err := client.Get(srv.URL + "/_reverb/oidc/login")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	// Final landing page should be the dashboard.
	if !strings.Contains(string(body), "Dashboard") {
		t.Fatalf("did not land on dashboard, got: %s", body[:min(300, len(body))])
	}
	// Auth state confirms session.
	if !auth.Enabled() {
		t.Fatalf("auth disabled after login")
	}
}

func TestOIDC_DeniedByAllowlist(t *testing.T) {
	srv, idp, _ := mountWithOIDC(t, nil)
	idp.emailToIssue = "mallory@evil.example.com"

	jar, _ := cookieJar()
	client := &http.Client{Jar: jar}
	resp, err := client.Get(srv.URL + "/_reverb/oidc/login")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", resp.StatusCode)
	}
}

func TestOIDC_AllowsByDomain(t *testing.T) {
	srv, idp, _ := mountWithOIDC(t, func(c *OIDCConfig) {
		c.AllowedEmails = nil
		c.AllowedDomains = []string{"example.com"}
	})
	idp.emailToIssue = "bob@example.com"

	jar, _ := cookieJar()
	client := &http.Client{Jar: jar}
	resp, err := client.Get(srv.URL + "/_reverb/oidc/login")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "Dashboard") {
		t.Fatalf("expected dashboard, got status=%d body=%s", resp.StatusCode, body[:min(300, len(body))])
	}
}

func TestOIDC_AllowsByGroup(t *testing.T) {
	srv, idp, _ := mountWithOIDC(t, func(c *OIDCConfig) {
		c.AllowedEmails = nil
		c.AllowedGroups = []string{"reverb-admins"}
	})
	idp.emailToIssue = "anyone@anywhere.com"
	idp.groupsToIssue = []string{"reverb-admins", "other-group"}

	jar, _ := cookieJar()
	client := &http.Client{Jar: jar}
	resp, err := client.Get(srv.URL + "/_reverb/oidc/login")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "Dashboard") {
		t.Fatalf("expected dashboard, got status=%d", resp.StatusCode)
	}
}

func TestOIDC_RejectsTamperedIDToken(t *testing.T) {
	// Drive the flow against an IdP whose /token endpoint signs with a
	// SECOND key that JWKS doesn't advertise. The verifier will fetch the
	// real public key, find no kid match, and reject. This is exactly the
	// forgery scenario we care about.
	srv, idp, _ := mountWithOIDC(t, nil)
	idp.emailToIssue = "alice@example.com"

	// Swap the signer to a fresh key not present in /jwks.
	otherKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	idp.signer, _ = jose.NewSigner(
		jose.SigningKey{Algorithm: jose.RS256, Key: otherKey},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "other-key"),
	)

	jar, _ := cookieJar()
	resp, err := (&http.Client{Jar: jar}).Get(srv.URL + "/_reverb/oidc/login")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("forged id_token should yield 401, got %d", resp.StatusCode)
	}
}

func TestOIDC_RejectsInvalidState(t *testing.T) {
	srv, _, _ := mountWithOIDC(t, nil)
	resp, err := http.Get(srv.URL + "/_reverb/oidc/callback?code=x&state=does-not-exist")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad state should 400, got %d", resp.StatusCode)
	}
}

func TestOIDC_RequiresAllowlist(t *testing.T) {
	idp := newFakeIdP(t, "test-client")
	auth := NewAuth("", "", true)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	_, err := NewOIDCProvider(context.Background(), OIDCConfig{
		IssuerURL:    idp.issuer,
		ClientID:     idp.clientID,
		ClientSecret: "s",
		RedirectURL:  "http://localhost/_reverb/oidc/callback",
	}, auth, logger)
	if err == nil || !strings.Contains(err.Error(), "allowlist") {
		t.Fatalf("expected allowlist requirement error, got %v", err)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
