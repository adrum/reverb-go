package apps

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSQLiteStore_CRUD(t *testing.T) {
	dir := t.TempDir()
	s, err := Open("sqlite://" + filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	mc := 1000
	in := &Application{
		ID: "demo", Key: "demo-key", Secret: "demo-secret",
		PingInterval: 30, ActivityTimeout: 15,
		AllowedOrigins: []string{"https://example.com"},
		MaxMessageSize: 5000, MaxConnections: &mc,
		AcceptClientEventsFrom: "members",
		RateLimiting:           &RateLimiting{Enabled: true, MaxAttempts: 30, DecaySeconds: 60},
		Options:                map[string]any{"host": "demo.test"},
	}
	if err := s.Create(in); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := s.Create(in); err != ErrDuplicate {
		t.Fatalf("duplicate insert should fail with ErrDuplicate, got %v", err)
	}

	got, err := s.FindByID("demo")
	if err != nil {
		t.Fatalf("find: %v", err)
	}
	if got.Source != "db" {
		t.Errorf("Source = %q, want db", got.Source)
	}
	if got.AllowedOrigins[0] != "https://example.com" {
		t.Errorf("allowedOrigins not preserved: %v", got.AllowedOrigins)
	}
	if got.RateLimiting == nil || got.RateLimiting.MaxAttempts != 30 {
		t.Errorf("rateLimiting not preserved: %+v", got.RateLimiting)
	}

	// Update.
	got.Secret = "new-secret"
	if err := s.Update(got); err != nil {
		t.Fatalf("update: %v", err)
	}
	again, _ := s.FindByID("demo")
	if again.Secret != "new-secret" {
		t.Errorf("secret not updated")
	}

	// Delete.
	if err := s.Delete("demo"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := s.FindByID("demo"); err != ErrUnknownApp {
		t.Errorf("expected ErrUnknownApp after delete, got %v", err)
	}
}

// TestPostgresStore_CRUD runs the same CRUD coverage against Postgres when a
// DSN is provided via TEST_POSTGRES_DSN. Skipped otherwise so plain `go test`
// works without a database.
//
// Example:
//
//	TEST_POSTGRES_DSN='postgres://postgres:postgres@localhost:5432/reverb_test?sslmode=disable' \
//	  go test ./internal/apps/ -run TestPostgresStore -v
func TestPostgresStore_CRUD(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set TEST_POSTGRES_DSN to run postgres tests")
	}
	s, err := Open(dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	if s.Dialect() != "postgres" {
		t.Fatalf("expected postgres dialect, got %q", s.Dialect())
	}
	// Clean slate.
	_, _ = s.db.Exec("DROP TABLE IF EXISTS apps")
	_, _ = s.db.Exec(s.d.schema)

	runStoreContract(t, s)
}

// runStoreContract is the dialect-agnostic CRUD contract every SQLStore must
// satisfy. Called by both the sqlite and postgres tests.
func runStoreContract(t *testing.T, s Store) {
	t.Helper()
	mc := 1000
	in := &Application{
		ID: "demo", Key: "demo-key", Secret: "demo-secret",
		PingInterval: 30, ActivityTimeout: 15,
		AllowedOrigins: []string{"https://example.com"},
		MaxMessageSize: 5000, MaxConnections: &mc,
		AcceptClientEventsFrom: "members",
		RateLimiting:           &RateLimiting{Enabled: true, MaxAttempts: 30, DecaySeconds: 60},
		Options:                map[string]any{"host": "demo.test"},
	}
	if err := s.Create(in); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := s.Create(in); err != ErrDuplicate {
		t.Fatalf("duplicate insert should fail with ErrDuplicate, got %v", err)
	}
	got, err := s.FindByID("demo")
	if err != nil {
		t.Fatalf("find: %v", err)
	}
	if got.Source != "db" || got.AllowedOrigins[0] != "https://example.com" {
		t.Errorf("read back wrong: %+v", got)
	}
	got.Secret = "new-secret"
	if err := s.Update(got); err != nil {
		t.Fatalf("update: %v", err)
	}
	if err := s.Delete("demo"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := s.FindByID("demo"); err != ErrUnknownApp {
		t.Errorf("expected ErrUnknownApp after delete, got %v", err)
	}
}

func TestRouteDSN(t *testing.T) {
	cases := map[string]string{
		"sqlite:///tmp/x.db":                   "sqlite",
		"file:/tmp/x.db?cache=shared":          "sqlite",
		"/tmp/x.db":                            "sqlite",
		"postgres://u:p@h/d":                   "postgres",
		"postgresql://u:p@h/d?sslmode=disable": "postgres",
	}
	for dsn, want := range cases {
		d, _, err := routeDSN(dsn)
		if err != nil {
			t.Errorf("%s: err %v", dsn, err)
			continue
		}
		if d.name != want {
			t.Errorf("%s: got dialect %q want %q", dsn, d.name, want)
		}
	}
}

func TestMerged_ReadOnlyStaticEntries(t *testing.T) {
	static := NewManager([]*Application{{ID: "config-app", Key: "k1", Secret: "s1"}})
	dir := t.TempDir()
	mut, _ := Open("sqlite://" + filepath.Join(dir, "test.db"))
	defer mut.Close()

	m := NewMerged(static, mut)

	if _, err := m.FindByID("config-app"); err != nil {
		t.Fatalf("static FindByID failed: %v", err)
	}
	if err := m.Delete("config-app"); err != ErrReadOnly {
		t.Errorf("delete on static entry: got %v want ErrReadOnly", err)
	}
	if err := m.Update(&Application{ID: "config-app", Key: "k1", Secret: "x"}); err != ErrReadOnly {
		t.Errorf("update on static entry: got %v want ErrReadOnly", err)
	}

	// DB-side creates work.
	if err := m.Create(&Application{ID: "db-app", Key: "k2", Secret: "s2"}); err != nil {
		t.Fatalf("db create: %v", err)
	}
	all := m.All()
	if len(all) != 2 {
		t.Errorf("All() = %d, want 2", len(all))
	}
}
