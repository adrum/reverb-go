package admin

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
	"time"
)

// AuthMode describes which authentication strategy is active. Exactly one mode
// can be enabled at a time; OIDC takes precedence over basic when both sets of
// credentials are configured (with a startup warning).
type AuthMode int

const (
	ModeOpen  AuthMode = iota // no auth — admin UI is exposed to anyone who can reach it
	ModeBasic                 // single-user form login with credentials from env
	ModeOIDC                  // OAuth2/OIDC code flow against an external IdP
)

func (m AuthMode) String() string {
	switch m {
	case ModeBasic:
		return "basic"
	case ModeOIDC:
		return "oidc"
	default:
		return "open"
	}
}

// Auth owns admin-UI sessions. The actual credential verification lives in
// different places per mode:
//   - basic: Check() compares against User/Password
//   - oidc:  the OIDCProvider in oidc.go issues sessions after a successful
//     code-flow callback
//
// Either way, Issue/Revoke/Authenticated/Middleware are the same — once a
// principal is established, sessions are uniform.
type Auth struct {
	Mode     AuthMode
	User     string // basic mode only
	Password string // basic mode only

	// APIToken, when set, authenticates JSON API requests via
	// `Authorization: Bearer <token>`. It is orthogonal to Mode: the UI can be
	// OIDC-gated while scripts use a token. Empty means no token auth.
	APIToken string

	mu       sync.RWMutex
	sessions map[string]session
	ttl      time.Duration
}

type session struct {
	subject string
	csrf    string
	expires time.Time
}

// NewAuth picks a mode by precedence: OIDC (if oidcConfigured) > Basic (if
// user/password set) > Open. The oidcConfigured flag is supplied by the caller
// so this package doesn't need to know about OIDC env vars.
func NewAuth(user, password string, oidcConfigured bool) *Auth {
	a := &Auth{
		sessions: make(map[string]session),
		ttl:      24 * time.Hour,
	}
	switch {
	case oidcConfigured:
		a.Mode = ModeOIDC
	case user != "" && password != "":
		a.Mode = ModeBasic
		a.User = user
		a.Password = password
	default:
		a.Mode = ModeOpen
	}
	return a
}

// Enabled reports whether any auth gate is active (basic or oidc).
func (a *Auth) Enabled() bool { return a.Mode != ModeOpen }

// Check verifies basic credentials in constant time. Only meaningful in
// ModeBasic; returns false in other modes.
func (a *Auth) Check(user, password string) bool {
	if a.Mode != ModeBasic {
		return false
	}
	userMatch := subtle.ConstantTimeCompare([]byte(user), []byte(a.User)) == 1
	passMatch := subtle.ConstantTimeCompare([]byte(password), []byte(a.Password)) == 1
	return userMatch && passMatch
}

// Issue creates a session for the given subject and returns the cookie value.
// In basic mode the subject is just the username; in OIDC mode it's typically
// the user's email or `sub` claim. A fresh CSRF token is generated for the
// session.
func (a *Auth) Issue(subject string) string {
	id := newToken(32)
	a.mu.Lock()
	a.sessions[id] = session{
		subject: subject,
		csrf:    newToken(32),
		expires: time.Now().Add(a.ttl),
	}
	a.mu.Unlock()
	return id
}

// CSRFToken returns the per-session CSRF token. Empty string means no session
// or the cookie is invalid; templates can still render an empty hidden field
// (open-mode pages don't need CSRF since there's no auth to subvert).
func (a *Auth) CSRFToken(r *http.Request) string {
	c, err := r.Cookie("reverb_admin")
	if err != nil {
		return ""
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if s, ok := a.sessions[c.Value]; ok {
		return s.csrf
	}
	return ""
}

// ValidateCSRF checks the supplied token against the session's CSRF token in
// constant time. Returns true when the modes that need protection (basic, oidc)
// have a matching token. Always true in open mode — without auth there's no
// session-to-protect, and admins running open-access are by definition behind
// trusted networks.
func (a *Auth) ValidateCSRF(r *http.Request, supplied string) bool {
	if a.Mode == ModeOpen {
		return true
	}
	want := a.CSRFToken(r)
	if want == "" || supplied == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(want), []byte(supplied)) == 1
}

func newToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (a *Auth) Revoke(id string) {
	a.mu.Lock()
	delete(a.sessions, id)
	a.mu.Unlock()
}

// Subject returns the authenticated subject for a request, or "" if the
// session is missing/expired.
func (a *Auth) Subject(r *http.Request) string {
	c, err := r.Cookie("reverb_admin")
	if err != nil {
		return ""
	}
	a.mu.RLock()
	s, ok := a.sessions[c.Value]
	a.mu.RUnlock()
	if !ok || time.Now().After(s.expires) {
		if ok {
			a.Revoke(c.Value)
		}
		return ""
	}
	return s.subject
}

// Authenticated tells whether the request carries a valid session cookie OR
// the auth layer is disabled (open mode).
func (a *Auth) Authenticated(r *http.Request) bool {
	if a.Mode == ModeOpen {
		return true
	}
	return a.Subject(r) != ""
}

// CheckAPIToken verifies an `Authorization: Bearer <token>` header against
// APIToken in constant time. Always false when no token is configured — an
// unset token must never authenticate anything.
func (a *Auth) CheckAPIToken(r *http.Request) bool {
	if a.APIToken == "" {
		return false
	}
	const prefix = "Bearer "
	h := r.Header.Get("Authorization")
	if len(h) <= len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(h[len(prefix):]), []byte(a.APIToken)) == 1
}

type ctxKey int

// ctxTokenAuthed marks a request as bearer-authenticated. Mutating API
// handlers use it to decide whether CSRF applies: a cross-origin page can make
// the browser send cookies, but it can't make it send an Authorization header.
const ctxTokenAuthed ctxKey = iota

// TokenAuthed reports whether APIMiddleware authenticated this request with a
// bearer token rather than a session cookie.
func TokenAuthed(r *http.Request) bool {
	v, _ := r.Context().Value(ctxTokenAuthed).(bool)
	return v
}

// APIMiddleware gates the JSON API. Unlike Middleware it never redirects —
// a 303 to an HTML login page is useless to a script — and it additionally
// accepts a bearer token.
//
// Configuring a token gates the API even in open mode, where the HTML UI stays
// unauthenticated. Anything else would make setting REVERB_ADMIN_API_TOKEN on
// an otherwise-open server a silent no-op, which is the opposite of what an
// operator typing the word "token" expects.
func (a *Auth) APIMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.CheckAPIToken(r) {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxTokenAuthed, true)))
			return
		}
		if a.Authenticated(r) && !(a.Mode == ModeOpen && a.APIToken != "") {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("WWW-Authenticate", `Bearer realm="reverb admin api"`)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized: send a session cookie or Authorization: Bearer <token>"}` + "\n"))
	})
}

// Middleware redirects unauthenticated requests to the prefix's /login route.
func (a *Auth) Middleware(prefix string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.Authenticated(r) {
			next.ServeHTTP(w, r)
			return
		}
		http.Redirect(w, r, prefix+"/login?next="+r.URL.Path, http.StatusSeeOther)
	})
}

// SetSessionCookie writes the standard admin session cookie.
func SetSessionCookie(w http.ResponseWriter, value string, maxAge time.Duration) {
	c := &http.Cookie{
		Name: "reverb_admin", Value: value, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
	}
	if maxAge > 0 {
		c.MaxAge = int(maxAge / time.Second)
	} else if value == "" {
		c.MaxAge = -1
	}
	http.SetCookie(w, c)
}
