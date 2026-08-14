// Persistent app storage backed by either SQLite or Postgres. The SQL surface
// is small enough that we share most of it between dialects, swapping only
// the parameter placeholder style and the driver name.
package apps

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "github.com/jackc/pgx/v5/stdlib" // postgres driver
	_ "modernc.org/sqlite"             // sqlite driver (pure Go)
)

// dialect captures the small set of differences between SQLite and Postgres
// at the SQL-text level. Everything else is dialect-agnostic.
type dialect struct {
	name           string // "sqlite" or "postgres"
	driver         string // database/sql driver name to pass to sql.Open
	placeholder    func(i int) string
	schema         string
	uniqueErrorSig []string // substrings that indicate a unique-violation error
}

var sqliteDialect = dialect{
	name:        "sqlite",
	driver:      "sqlite",
	placeholder: func(i int) string { return "?" },
	schema: `
CREATE TABLE IF NOT EXISTS apps (
  id                         TEXT PRIMARY KEY,
  key                        TEXT NOT NULL UNIQUE,
  secret                     TEXT NOT NULL,
  ping_interval              INTEGER NOT NULL DEFAULT 60,
  activity_timeout           INTEGER NOT NULL DEFAULT 30,
  allowed_origins            TEXT NOT NULL DEFAULT '["*"]',
  max_message_size           INTEGER NOT NULL DEFAULT 10000,
  max_connections            INTEGER,
  accept_client_events_from  TEXT NOT NULL DEFAULT 'members',
  rate_limiting              TEXT,
  options                    TEXT
);`,
	uniqueErrorSig: []string{"UNIQUE constraint"},
}

var postgresDialect = dialect{
	name:        "postgres",
	driver:      "pgx",
	placeholder: func(i int) string { return fmt.Sprintf("$%d", i) },
	schema: `
CREATE TABLE IF NOT EXISTS apps (
  id                         TEXT PRIMARY KEY,
  key                        TEXT NOT NULL UNIQUE,
  secret                     TEXT NOT NULL,
  ping_interval              INTEGER NOT NULL DEFAULT 60,
  activity_timeout           INTEGER NOT NULL DEFAULT 30,
  allowed_origins            TEXT NOT NULL DEFAULT '["*"]',
  max_message_size           INTEGER NOT NULL DEFAULT 10000,
  max_connections            INTEGER,
  accept_client_events_from  TEXT NOT NULL DEFAULT 'members',
  rate_limiting              TEXT,
  options                    TEXT
);`,
	// pgx surfaces unique violations through SQLSTATE 23505.
	uniqueErrorSig: []string{"23505", "duplicate key"},
}

// SQLStore is the unified persistent store. Dispatched on DSN by Open().
type SQLStore struct {
	db *sql.DB
	d  dialect
}

// Open routes by DSN scheme:
//   - "sqlite://<path>" or "file:..." or bare path → SQLite
//   - "postgres://..." or "postgresql://..." → Postgres
//
// Empty DSN returns (nil, nil) so callers can run config-only.
func Open(dsn string) (*SQLStore, error) {
	if dsn == "" {
		return nil, nil
	}
	d, conn, err := routeDSN(dsn)
	if err != nil {
		return nil, err
	}
	// SQLite will not create a missing parent directory: it reports
	// "unable to open database file (14)" and says nothing about which path or
	// why, which is a genuinely awful thing to hand someone whose server is
	// crash-looping. Create the directory, and if that fails, name it.
	if d.name == sqliteDialect.name {
		if dir := sqliteDir(conn); dir != "" {
			if err := os.MkdirAll(dir, 0o750); err != nil {
				return nil, fmt.Errorf("create directory for sqlite database %s: %w", dir, err)
			}
		}
	}
	db, err := sql.Open(d.driver, conn)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", d.name, err)
	}
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping %s: %w", d.name, err)
	}
	if _, err := db.Exec(d.schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init %s schema: %w", d.name, err)
	}
	return &SQLStore{db: db, d: d}, nil
}

// sqliteDir is the directory holding the database file named by a SQLite DSN.
// Empty for in-memory databases and for a bare filename with no directory part,
// neither of which needs one created.
func sqliteDir(conn string) string {
	path := conn
	// "file:" DSNs may carry query parameters (file:app.db?_pragma=…).
	if rest, ok := strings.CutPrefix(path, "file:"); ok {
		path = rest
	}
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	if path == "" || path == ":memory:" || strings.Contains(path, ":memory:") {
		return ""
	}
	dir := filepath.Dir(path)
	if dir == "." || dir == string(filepath.Separator) {
		return ""
	}
	return dir
}

func routeDSN(dsn string) (dialect, string, error) {
	switch {
	case strings.HasPrefix(dsn, "postgres://"), strings.HasPrefix(dsn, "postgresql://"):
		return postgresDialect, dsn, nil
	case strings.HasPrefix(dsn, "sqlite://"):
		return sqliteDialect, strings.TrimPrefix(dsn, "sqlite://"), nil
	case strings.HasPrefix(dsn, "file:"):
		return sqliteDialect, dsn, nil
	default:
		// Bare path → SQLite. Anything else would have errored on Open anyway.
		return sqliteDialect, dsn, nil
	}
}

func (s *SQLStore) Close() error { return s.db.Close() }

// Dialect exposes the driver name (sqlite/postgres) for logging.
func (s *SQLStore) Dialect() string { return s.d.name }

// DB returns the underlying *sql.DB so adjacent packages (e.g. admin audit
// log) can persist their own tables in the same database.
func (s *SQLStore) DB() *sql.DB { return s.db }

func (s *SQLStore) FindByID(id string) (*Application, error) {
	return s.queryOne("SELECT id, key, secret, ping_interval, activity_timeout, "+
		"allowed_origins, max_message_size, max_connections, accept_client_events_from, "+
		"rate_limiting, options FROM apps WHERE id = "+s.d.placeholder(1), id)
}

func (s *SQLStore) FindByKey(key string) (*Application, error) {
	return s.queryOne("SELECT id, key, secret, ping_interval, activity_timeout, "+
		"allowed_origins, max_message_size, max_connections, accept_client_events_from, "+
		"rate_limiting, options FROM apps WHERE key = "+s.d.placeholder(1), key)
}

func (s *SQLStore) All() []*Application {
	rows, err := s.db.Query(`SELECT id, key, secret, ping_interval, activity_timeout,
		allowed_origins, max_message_size, max_connections, accept_client_events_from,
		rate_limiting, options FROM apps ORDER BY id`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []*Application
	for rows.Next() {
		a, err := scanApp(rows)
		if err == nil {
			out = append(out, a)
		}
	}
	return out
}

func (s *SQLStore) Create(a *Application) error {
	if a.Source == "" {
		a.Source = "db"
	}
	origins, _ := json.Marshal(orDefault(a.AllowedOrigins, []string{"*"}))
	rl, _ := json.Marshal(a.RateLimiting)
	opts, _ := json.Marshal(a.Options)
	var maxConn any
	if a.MaxConnections != nil {
		maxConn = *a.MaxConnections
	}
	p := s.d.placeholder
	q := fmt.Sprintf(`INSERT INTO apps (id, key, secret, ping_interval, activity_timeout,
		  allowed_origins, max_message_size, max_connections,
		  accept_client_events_from, rate_limiting, options)
		VALUES (%s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s)`,
		p(1), p(2), p(3), p(4), p(5), p(6), p(7), p(8), p(9), p(10), p(11))
	_, err := s.db.Exec(q,
		a.ID, a.Key, a.Secret, a.PingInterval, a.ActivityTimeout,
		string(origins), a.MaxMessageSize, maxConn,
		a.AcceptClientEventsFrom, string(rl), string(opts))
	if err != nil {
		if s.isUniqueViolation(err) {
			return ErrDuplicate
		}
		return err
	}
	return nil
}

func (s *SQLStore) Update(a *Application) error {
	origins, _ := json.Marshal(orDefault(a.AllowedOrigins, []string{"*"}))
	rl, _ := json.Marshal(a.RateLimiting)
	opts, _ := json.Marshal(a.Options)
	var maxConn any
	if a.MaxConnections != nil {
		maxConn = *a.MaxConnections
	}
	p := s.d.placeholder
	q := fmt.Sprintf(`UPDATE apps SET key=%s, secret=%s, ping_interval=%s, activity_timeout=%s,
		  allowed_origins=%s, max_message_size=%s, max_connections=%s,
		  accept_client_events_from=%s, rate_limiting=%s, options=%s
		WHERE id=%s`,
		p(1), p(2), p(3), p(4), p(5), p(6), p(7), p(8), p(9), p(10), p(11))
	res, err := s.db.Exec(q,
		a.Key, a.Secret, a.PingInterval, a.ActivityTimeout,
		string(origins), a.MaxMessageSize, maxConn,
		a.AcceptClientEventsFrom, string(rl), string(opts), a.ID)
	if err != nil {
		if s.isUniqueViolation(err) {
			return ErrDuplicate
		}
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrUnknownApp
	}
	return nil
}

func (s *SQLStore) Delete(id string) error {
	res, err := s.db.Exec("DELETE FROM apps WHERE id = "+s.d.placeholder(1), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrUnknownApp
	}
	return nil
}

func (s *SQLStore) queryOne(query string, args ...any) (*Application, error) {
	row := s.db.QueryRow(query, args...)
	a, err := scanApp(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUnknownApp
	}
	return a, err
}

func (s *SQLStore) isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, sig := range s.d.uniqueErrorSig {
		if strings.Contains(msg, sig) {
			return true
		}
	}
	return false
}

// scannable is satisfied by both *sql.Row and *sql.Rows so scanApp can serve
// both single-row and multi-row callers.
type scannable interface {
	Scan(dest ...any) error
}

func scanApp(r scannable) (*Application, error) {
	var (
		a        Application
		origins  string
		maxConn  sql.NullInt64
		rl, opts sql.NullString
	)
	err := r.Scan(
		&a.ID, &a.Key, &a.Secret, &a.PingInterval, &a.ActivityTimeout,
		&origins, &a.MaxMessageSize, &maxConn,
		&a.AcceptClientEventsFrom, &rl, &opts,
	)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(origins), &a.AllowedOrigins)
	if maxConn.Valid {
		v := int(maxConn.Int64)
		a.MaxConnections = &v
	}
	if rl.Valid && rl.String != "" && rl.String != "null" {
		_ = json.Unmarshal([]byte(rl.String), &a.RateLimiting)
	}
	if opts.Valid && opts.String != "" && opts.String != "null" {
		_ = json.Unmarshal([]byte(opts.String), &a.Options)
	}
	a.Source = "db"
	return &a, nil
}

func orDefault[T any](v []T, def []T) []T {
	if len(v) == 0 {
		return def
	}
	return v
}
