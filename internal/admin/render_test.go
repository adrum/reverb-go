package admin

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// The dashboard polls its sparkline fragment every two seconds via htmx. That
// fragment used to be rendered straight off the root template set, and
// html/template escapes and locks a set the first time any member of it runs —
// after which Clone fails and every page render 500s with
// `cannot Clone "" after it has executed`. One poll bricked the whole UI.
func TestAdmin_SparklinePollDoesNotBreakPageRendering(t *testing.T) {
	_, srv, _ := newTestServer(t, "", "", false)
	defer srv.Close()

	get := func(path string) (int, string) {
		t.Helper()
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatalf("get %s: %v", path, err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}

	// Poll the fragment the way the dashboard does, repeatedly — re-executing
	// an already-executed set is legal, so this must stay healthy too.
	for i := range 3 {
		status, body := get("/_reverb/dashboard/sparkline")
		if status != http.StatusOK {
			t.Fatalf("sparkline poll %d: status %d, body %q", i+1, status, body)
		}
	}

	// Every page must still render afterwards.
	for _, path := range []string{
		"/_reverb/",
		"/_reverb/apps",
		"/_reverb/apps/new",
		"/_reverb/channels",
		"/_reverb/connections",
		"/_reverb/connections/list",
	} {
		status, body := get(path)
		if status != http.StatusOK {
			t.Errorf("GET %s after sparkline poll: status %d, body %q", path, status, truncate(body))
		}
		if strings.Contains(body, "cannot Clone") {
			t.Errorf("GET %s leaked a template error: %q", path, truncate(body))
		}
	}
}

// Same hazard, reversed: rendering a full page first must not poison the
// fragment path either.
func TestAdmin_PageRenderDoesNotBreakSparkline(t *testing.T) {
	_, srv, _ := newTestServer(t, "", "", false)
	defer srv.Close()

	for _, path := range []string{"/_reverb/", "/_reverb/apps", "/_reverb/dashboard/sparkline", "/_reverb/"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatalf("get %s: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: status %d, body %q", path, resp.StatusCode, truncate(string(body)))
		}
	}
}

func truncate(s string) string {
	if len(s) > 200 {
		return s[:200] + "…"
	}
	return s
}
