package admin

import (
	"database/sql"
	"fmt"
	"net/http"
	"time"
)

// AuditEvent is one row in the audit log.
type AuditEvent struct {
	ID      int64     `json:"id"`
	Time    time.Time `json:"time"`
	Subject string    `json:"subject"` // who: session subject ("admin", "alice@example.com", "api-token", "anonymous")
	Action  string    `json:"action"`  // what: app.create, app.update, app.delete, app.secret.rotate, conn.kick, conn.terminate, login.ok, login.fail
	Target  string    `json:"target"`  // on what: app ID, socket ID, user ID, ""
	IP      string    `json:"ip"`
	Note    string    `json:"note"`
}

// AuditLog persists admin actions when a SQL backend is available. When the
// SQL store is nil the log degrades to a no-op so admin-without-DB still
// works — the operator just doesn't get an audit trail.
type AuditLog struct {
	db        *sql.DB
	dialect   string // "sqlite" or "postgres" — chooses placeholder style
}

const auditSchemaSQLite = `
CREATE TABLE IF NOT EXISTS audit_log (
  id      INTEGER PRIMARY KEY AUTOINCREMENT,
  ts      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
  subject TEXT,
  action  TEXT NOT NULL,
  target  TEXT,
  ip      TEXT,
  note    TEXT
);
CREATE INDEX IF NOT EXISTS audit_log_ts ON audit_log(ts);
`

const auditSchemaPostgres = `
CREATE TABLE IF NOT EXISTS audit_log (
  id      BIGSERIAL PRIMARY KEY,
  ts      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  subject TEXT,
  action  TEXT NOT NULL,
  target  TEXT,
  ip      TEXT,
  note    TEXT
);
CREATE INDEX IF NOT EXISTS audit_log_ts ON audit_log(ts);
`

// NewAuditLog opens (or initializes) the audit_log table on the given DB.
// Pass nil to get a no-op log.
func NewAuditLog(db *sql.DB, dialect string) (*AuditLog, error) {
	if db == nil {
		return &AuditLog{}, nil
	}
	schema := auditSchemaSQLite
	if dialect == "postgres" {
		schema = auditSchemaPostgres
	}
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("init audit schema: %w", err)
	}
	return &AuditLog{db: db, dialect: dialect}, nil
}

// Record persists a single audit event. Failures are swallowed (audit
// shouldn't break the action it's logging); they only show up in server logs.
func (a *AuditLog) Record(subject, action, target, ip, note string) {
	if a == nil || a.db == nil {
		return
	}
	q := "INSERT INTO audit_log (subject, action, target, ip, note) VALUES (?, ?, ?, ?, ?)"
	if a.dialect == "postgres" {
		q = "INSERT INTO audit_log (subject, action, target, ip, note) VALUES ($1, $2, $3, $4, $5)"
	}
	_, _ = a.db.Exec(q, nullIfEmpty(subject), action, nullIfEmpty(target), nullIfEmpty(ip), nullIfEmpty(note))
}

// Recent returns the last `limit` events, newest first.
func (a *AuditLog) Recent(limit int) []AuditEvent {
	if a == nil || a.db == nil {
		return nil
	}
	if limit <= 0 {
		limit = 200
	}
	q := "SELECT id, ts, COALESCE(subject,''), action, COALESCE(target,''), COALESCE(ip,''), COALESCE(note,'') FROM audit_log ORDER BY id DESC LIMIT ?"
	if a.dialect == "postgres" {
		q = "SELECT id, ts, COALESCE(subject,''), action, COALESCE(target,''), COALESCE(ip,''), COALESCE(note,'') FROM audit_log ORDER BY id DESC LIMIT $1"
	}
	rows, err := a.db.Query(q, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []AuditEvent
	for rows.Next() {
		var e AuditEvent
		if err := rows.Scan(&e.ID, &e.Time, &e.Subject, &e.Action, &e.Target, &e.IP, &e.Note); err == nil {
			out = append(out, e)
		}
	}
	return out
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// recordFor is a Server helper that fills subject + IP from the request.
func (s *Server) recordAudit(r *http.Request, action, target, note string) {
	if s.Audit == nil {
		return
	}
	subject := s.Auth.Subject(r)
	if subject == "" && TokenAuthed(r) {
		// Bearer callers have no session; distinguishing them from an
		// unauthenticated open-mode action is the point of the audit trail.
		subject = "api-token"
	}
	if subject == "" {
		subject = "anonymous"
	}
	s.Audit.Record(subject, action, target, clientIP(r), note)
}
