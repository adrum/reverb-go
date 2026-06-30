package admin

import (
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// TestCSRF_BlocksMissingTokenInAuthMode confirms that when basic auth is active,
// every mutating POST requires a per-session csrf_token form field. A request
// that omits or forges the token is rejected with 403.
func TestCSRF_BlocksMissingTokenInAuthMode(t *testing.T) {
	_, srv, _ := newTestServer(t, "admin", "secret", false)
	defer srv.Close()

	// Sign in to get an authenticated session cookie.
	jar, _ := cookieJar()
	client := &http.Client{Jar: jar, CheckRedirect: noRedirect}
	resp, err := client.PostForm(srv.URL+"/_reverb/login", url.Values{
		"user": {"admin"}, "password": {"secret"},
	})
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	resp.Body.Close()

	// Attempt to delete a non-existent app WITHOUT csrf_token.
	resp, err = client.Post(srv.URL+"/_reverb/apps/some-id/delete",
		"application/x-www-form-urlencoded", strings.NewReader(""))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 (CSRF), got %d", resp.StatusCode)
	}

	// With a forged value: still 403.
	resp, _ = client.PostForm(srv.URL+"/_reverb/apps/some-id/delete", url.Values{
		"csrf_token": {"not-the-real-token"},
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for forged token, got %d", resp.StatusCode)
	}
}

// TestCSRF_AllowsCorrectToken confirms the happy path: the token embedded in
// rendered forms validates successfully on submission.
func TestCSRF_AllowsCorrectToken(t *testing.T) {
	_, srv, _ := newTestServer(t, "admin", "secret", false)
	defer srv.Close()

	jar, _ := cookieJar()
	client := &http.Client{Jar: jar, CheckRedirect: noRedirect}
	resp, _ := client.PostForm(srv.URL+"/_reverb/login", url.Values{
		"user": {"admin"}, "password": {"secret"},
	})
	resp.Body.Close()

	// Fetch the apps page and scrape the CSRF token out of the embedded form.
	client.CheckRedirect = nil
	resp, _ = client.Get(srv.URL + "/_reverb/apps/new")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	token := extractCSRF(string(body))
	if token == "" {
		t.Fatalf("no csrf_token in rendered form: %s", body[:min(400, len(body))])
	}

	// Submit the create form with the real token — should succeed.
	client.CheckRedirect = noRedirect
	resp, _ = client.PostForm(srv.URL+"/_reverb/apps/new", url.Values{
		"csrf_token": {token},
		"app_id":     {"new-app"}, "key": {"new-key"}, "secret": {"shhh"},
		"ping_interval": {"60"}, "activity_timeout": {"30"}, "max_message_size": {"10000"},
		"accept_client_events_from": {"members"}, "allowed_origins": {"*"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 303 redirect on success, got %d: %s", resp.StatusCode, body)
	}
}

func TestCSRF_OpenModeNoOps(t *testing.T) {
	// In open mode (no auth configured) CSRF tokens are not enforced — there's
	// no session to protect. Mutations work without a token.
	_, srv, _ := newTestServer(t, "", "", false)
	defer srv.Close()

	client := &http.Client{CheckRedirect: noRedirect}
	resp, err := client.PostForm(srv.URL+"/_reverb/apps/new", url.Values{
		"app_id": {"open-mode-app"}, "key": {"k"}, "secret": {"s"},
		"ping_interval": {"60"}, "activity_timeout": {"30"}, "max_message_size": {"10000"},
		"accept_client_events_from": {"members"}, "allowed_origins": {"*"},
	})
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("open mode should not require csrf; got %d", resp.StatusCode)
	}
}

var csrfRe = regexp.MustCompile(`name="csrf_token"\s+value="([0-9a-f]+)"`)

func extractCSRF(html string) string {
	m := csrfRe.FindStringSubmatch(html)
	if len(m) < 2 {
		return ""
	}
	return m[1]
}
