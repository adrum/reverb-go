package admin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// OIDCConfig is everything the admin UI needs to mount an OIDC login flow.
// Most fields come from the IdP's docs; allowlists are reverb-go-specific.
type OIDCConfig struct {
	IssuerURL    string   // e.g. https://accounts.google.com
	ClientID     string
	ClientSecret string
	RedirectURL  string   // full URL: https://reverb.example.com/_reverb/oidc/callback
	Scopes       []string // optional extras; "openid email profile" is always added

	// Allowlist — a user is admitted if ANY of these match. At least one must
	// be configured, otherwise every IdP user could log in.
	AllowedEmails  []string // exact match against the email claim
	AllowedDomains []string // domain match (e.g. "example.com" admits bob@example.com)
	AllowedGroups  []string // exact match against any entry in the "groups" claim
}

// HasAllowlist reports whether at least one allowlist is non-empty.
func (c OIDCConfig) HasAllowlist() bool {
	return len(c.AllowedEmails) > 0 || len(c.AllowedDomains) > 0 || len(c.AllowedGroups) > 0
}

// OIDCProvider drives the code flow + ID token verification. Cleanly
// separated from the Auth struct so the basic-auth path stays simple.
type OIDCProvider struct {
	cfg      OIDCConfig
	verifier *oidc.IDTokenVerifier
	oauth    *oauth2.Config
	auth     *Auth
	log      *slog.Logger

	// In-flight code-flow state keyed by the random `state` value we send to
	// the IdP. Used to validate the callback and to carry the PKCE verifier.
	stateMu sync.Mutex
	states  map[string]flowState
}

type flowState struct {
	pkceVerifier string
	next         string // post-login redirect target
	expires      time.Time
}

// NewOIDCProvider performs IdP discovery and returns a ready provider.
func NewOIDCProvider(ctx context.Context, cfg OIDCConfig, auth *Auth, log *slog.Logger) (*OIDCProvider, error) {
	if cfg.IssuerURL == "" || cfg.ClientID == "" || cfg.RedirectURL == "" {
		return nil, errors.New("oidc: issuer, client_id, and redirect_url are required")
	}
	if !cfg.HasAllowlist() {
		return nil, errors.New("oidc: at least one allowlist (REVERB_OIDC_ALLOWED_EMAILS/DOMAINS/GROUPS) must be set, otherwise any IdP user can sign in")
	}
	provider, err := oidc.NewProvider(ctx, cfg.IssuerURL)
	if err != nil {
		return nil, fmt.Errorf("oidc discovery: %w", err)
	}
	scopes := append([]string{oidc.ScopeOpenID, "email", "profile"}, cfg.Scopes...)
	if len(cfg.AllowedGroups) > 0 && !contains(scopes, "groups") {
		scopes = append(scopes, "groups")
	}
	return &OIDCProvider{
		cfg:      cfg,
		verifier: provider.Verifier(&oidc.Config{ClientID: cfg.ClientID}),
		oauth: &oauth2.Config{
			ClientID:     cfg.ClientID,
			ClientSecret: cfg.ClientSecret,
			RedirectURL:  cfg.RedirectURL,
			Endpoint:     provider.Endpoint(),
			Scopes:       scopes,
		},
		auth:   auth,
		log:    log,
		states: make(map[string]flowState),
	}, nil
}

// HandleLogin starts the code flow: generates state + PKCE, stores them, and
// redirects to the IdP's authorization endpoint.
func (p *OIDCProvider) HandleLogin(w http.ResponseWriter, r *http.Request) {
	state := randomURLSafe(16)
	verifier := randomURLSafe(32)
	challenge := pkceChallenge(verifier)

	next := r.URL.Query().Get("next")
	p.recordState(state, flowState{
		pkceVerifier: verifier,
		next:         next,
		expires:      time.Now().Add(10 * time.Minute),
	})

	url := p.oauth.AuthCodeURL(state,
		oauth2.SetAuthURLParam("code_challenge", challenge),
		oauth2.SetAuthURLParam("code_challenge_method", "S256"),
	)
	http.Redirect(w, r, url, http.StatusSeeOther)
}

// HandleCallback completes the code flow. The IdP returns ?code=...&state=...
// We exchange the code for tokens, verify the ID token, enforce the allowlist,
// and issue an admin session.
func (p *OIDCProvider) HandleCallback(prefix string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		state := r.URL.Query().Get("state")
		fs, ok := p.consumeState(state)
		if !ok {
			http.Error(w, "invalid or expired OIDC state", http.StatusBadRequest)
			return
		}

		if e := r.URL.Query().Get("error"); e != "" {
			p.log.Warn("oidc callback error", "error", e, "desc", r.URL.Query().Get("error_description"))
			http.Error(w, "IdP returned error: "+e, http.StatusBadRequest)
			return
		}
		code := r.URL.Query().Get("code")
		if code == "" {
			http.Error(w, "missing code", http.StatusBadRequest)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		tok, err := p.oauth.Exchange(ctx, code,
			oauth2.SetAuthURLParam("code_verifier", fs.pkceVerifier))
		if err != nil {
			http.Error(w, "token exchange failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		rawID, ok := tok.Extra("id_token").(string)
		if !ok {
			http.Error(w, "id_token missing from token response", http.StatusBadGateway)
			return
		}
		idToken, err := p.verifier.Verify(ctx, rawID)
		if err != nil {
			http.Error(w, "id_token verification failed: "+err.Error(), http.StatusUnauthorized)
			return
		}
		var claims struct {
			Email         string   `json:"email"`
			EmailVerified bool     `json:"email_verified"`
			Sub           string   `json:"sub"`
			Groups        []string `json:"groups"`
		}
		if err := idToken.Claims(&claims); err != nil {
			http.Error(w, "could not parse claims", http.StatusInternalServerError)
			return
		}

		if reason, ok := p.allowed(claims.Email, claims.Groups); !ok {
			p.log.Warn("oidc denied", "email", claims.Email, "groups", claims.Groups, "reason", reason)
			http.Error(w, "Access denied: "+reason, http.StatusForbidden)
			return
		}

		subject := claims.Email
		if subject == "" {
			subject = claims.Sub
		}
		id := p.auth.Issue(subject)
		SetSessionCookie(w, id, 24*time.Hour)

		next := fs.next
		if next == "" || !strings.HasPrefix(next, prefix) {
			next = prefix + "/"
		}
		http.Redirect(w, r, next, http.StatusSeeOther)
	}
}

// allowed checks the configured allowlists. Returns (denyReason, false) when
// rejected; (_, true) when admitted.
func (p *OIDCProvider) allowed(email string, groups []string) (string, bool) {
	if len(p.cfg.AllowedEmails) > 0 {
		for _, e := range p.cfg.AllowedEmails {
			if strings.EqualFold(e, email) {
				return "", true
			}
		}
	}
	if len(p.cfg.AllowedDomains) > 0 && email != "" {
		at := strings.LastIndexByte(email, '@')
		if at >= 0 {
			d := strings.ToLower(email[at+1:])
			for _, allowed := range p.cfg.AllowedDomains {
				if strings.EqualFold(d, strings.TrimPrefix(allowed, "@")) {
					return "", true
				}
			}
		}
	}
	if len(p.cfg.AllowedGroups) > 0 {
		for _, want := range p.cfg.AllowedGroups {
			for _, have := range groups {
				if have == want {
					return "", true
				}
			}
		}
	}
	return "email/domain/group not on allowlist", false
}

func (p *OIDCProvider) recordState(state string, s flowState) {
	p.stateMu.Lock()
	// Garbage-collect expired entries opportunistically.
	now := time.Now()
	for k, v := range p.states {
		if now.After(v.expires) {
			delete(p.states, k)
		}
	}
	p.states[state] = s
	p.stateMu.Unlock()
}

func (p *OIDCProvider) consumeState(state string) (flowState, bool) {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	s, ok := p.states[state]
	if !ok {
		return flowState{}, false
	}
	delete(p.states, state)
	if time.Now().After(s.expires) {
		return flowState{}, false
	}
	return s, true
}

// --- helpers --------------------------------------------------------------

func randomURLSafe(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}
