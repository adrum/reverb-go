package admin

import (
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/laravel/reverb-go/internal/apps"
)

// TestAudit_RecordsAppCreate exercises the full path: real SQLite store +
// admin server with audit attached, perform an admin action, see the row
// land on the /audit page.
func TestAudit_RecordsAppCreate(t *testing.T) {
	dir := t.TempDir()
	db, err := apps.Open("sqlite://" + filepath.Join(dir, "audit.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	audit, err := NewAuditLog(db.DB(), db.Dialect())
	if err != nil {
		t.Fatalf("audit: %v", err)
	}

	s, srv, _ := newTestServer(t, "", "", false)
	defer srv.Close()
	s.Audit = audit
	// Replace the existing store with the SQL-backed one so /apps/new persists.
	s.Apps = apps.NewMerged(apps.NewManager(nil), db)

	client := &http.Client{CheckRedirect: noRedirect}
	resp, _ := client.PostForm(srv.URL+"/_reverb/apps/new", url.Values{
		"app_id": {"audited"}, "key": {"k"}, "secret": {"s"},
		"ping_interval": {"60"}, "activity_timeout": {"30"}, "max_message_size": {"10000"},
		"accept_client_events_from": {"members"}, "allowed_origins": {"*"},
	})
	resp.Body.Close()

	events := audit.Recent(10)
	if len(events) == 0 {
		t.Fatalf("no audit events recorded")
	}
	if events[0].Action != "app.create" || events[0].Target != "audited" {
		t.Errorf("unexpected event: %+v", events[0])
	}

	// /audit page renders the row.
	resp, _ = http.Get(srv.URL + "/_reverb/audit")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "app.create") || !strings.Contains(string(body), "audited") {
		t.Fatalf("audit page missing event row: %s", body[:min(400, len(body))])
	}
}
