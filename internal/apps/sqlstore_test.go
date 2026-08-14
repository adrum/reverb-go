package apps

import (
	"os"
	"path/filepath"
	"testing"
)

// SQLite will not create a missing parent directory — it fails with
// "unable to open database file (14)", which names neither the path nor the
// reason. Handed to someone whose server is crash-looping, that is close to
// useless, so create the directory instead of reporting it.
func TestOpenCreatesMissingSQLiteDirectory(t *testing.T) {
	base := t.TempDir()
	nested := filepath.Join(base, "does", "not", "exist", "apps.db")

	store, err := Open("sqlite://" + nested)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	if _, err := os.Stat(nested); err != nil {
		t.Errorf("database file was not created at %s: %v", nested, err)
	}
}

// In-memory and bare-filename DSNs have no directory to create; treating them
// as paths would try to mkdir "." or ":memory:".
func TestSQLiteDirIgnoresNonPaths(t *testing.T) {
	cases := map[string]string{
		":memory:":                   "",
		"file::memory:?cache=shared": "",
		"apps.db":                    "",
		"/var/lib/reverb/apps.db":    "/var/lib/reverb",
		"file:/tmp/x/apps.db?_pragma=busy_timeout(5000)": "/tmp/x",
	}
	for conn, want := range cases {
		if got := sqliteDir(conn); got != want {
			t.Errorf("sqliteDir(%q) = %q, want %q", conn, got, want)
		}
	}
}
