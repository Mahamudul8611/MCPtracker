package main

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite: no CGO, cross-compiles to every Pi
)

// Store wraps the SQLite database. The schema is backward compatible with the
// MUSETRACK / MCPTRACKER v3 (Bun) database, so an existing mcptracker.sqlite
// can be reused as-is.
type Store struct {
	db *sql.DB
}

var ErrNotFound = errors.New("not found")

const schema = `
CREATE TABLE IF NOT EXISTS tasks (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  title TEXT NOT NULL,
  description TEXT,
  result TEXT,
  status TEXT CHECK(status IN ('pending','progress','complete')) DEFAULT 'pending',
  priority TEXT CHECK(priority IN ('low','medium','high','critical')) DEFAULT 'medium',
  project_id INTEGER,
  target_device TEXT DEFAULT 'localhost',
  created_at TEXT,
  updated_at TEXT
);
CREATE TABLE IF NOT EXISTS projects (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL UNIQUE,
  description TEXT,
  created_at TEXT
);
CREATE TABLE IF NOT EXISTS reminders (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  title TEXT NOT NULL,
  due_at TEXT NOT NULL,
  is_done INTEGER DEFAULT 0
);
CREATE TABLE IF NOT EXISTS schedules (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL,
  cron_pattern TEXT NOT NULL,
  command TEXT NOT NULL,
  is_active INTEGER DEFAULT 1,
  last_run_at TEXT,
  last_result TEXT
);
CREATE TABLE IF NOT EXISTS devices (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  hostname TEXT NOT NULL UNIQUE,
  ip_address TEXT NOT NULL,
  device_type TEXT DEFAULT 'node',
  status TEXT DEFAULT 'offline',
  last_ping TEXT
);
CREATE TABLE IF NOT EXISTS system_logs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  level TEXT DEFAULT 'INFO',
  message TEXT NOT NULL,
  timestamp TEXT
);
CREATE TABLE IF NOT EXISTS mcp_events (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  session_id TEXT DEFAULT 'default',
  model TEXT NOT NULL DEFAULT 'Unknown LLM',
  tool_name TEXT DEFAULT 'activity',
  action_message TEXT NOT NULL,
  progress INTEGER DEFAULT 0,
  status TEXT CHECK(status IN ('running','complete','error','idle')) DEFAULT 'running',
  target_device TEXT DEFAULT 'localhost',
  task_id INTEGER,
  metadata TEXT DEFAULT '{}',
  created_at TEXT
);
CREATE TABLE IF NOT EXISTS agent_tokens (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL UNIQUE,
  token_hash TEXT NOT NULL UNIQUE,
  token_prefix TEXT,
  scopes TEXT DEFAULT 'nlip',
  policy TEXT DEFAULT '{}',
  public_key TEXT DEFAULT '',
  created_at TEXT,
  last_used_at TEXT,
  revoked_at TEXT
);
CREATE TABLE IF NOT EXISTS nlip_audit (
  idx INTEGER PRIMARY KEY,
  timestamp TEXT NOT NULL,
  binding TEXT,
  caller TEXT,
  correlation_token TEXT,
  format TEXT,
  signature_status TEXT,
  decision TEXT,
  payload_sha256 TEXT,
  prev_hash TEXT NOT NULL,
  entry_hash TEXT NOT NULL,
  server_signature TEXT
);
CREATE TABLE IF NOT EXISTS server_settings (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS nlip_peers (
  id TEXT PRIMARY KEY,
  data TEXT NOT NULL,
  token TEXT DEFAULT ''
);
CREATE TABLE IF NOT EXISTS nlip_sessions (
  id TEXT PRIMARY KEY,
  data TEXT NOT NULL,
  updated_at TEXT
);
CREATE TABLE IF NOT EXISTS nlip_session_turns (
  session_id TEXT NOT NULL REFERENCES nlip_sessions(id) ON DELETE CASCADE,
  turn_number INTEGER NOT NULL,
  data TEXT NOT NULL,
  PRIMARY KEY (session_id, turn_number)
);
CREATE INDEX IF NOT EXISTS idx_mcp_events_id ON mcp_events(id DESC);
CREATE INDEX IF NOT EXISTS idx_tasks_status ON tasks(status);
CREATE INDEX IF NOT EXISTS idx_reminders_due ON reminders(is_done, due_at);
`

// Columns added after v1. ALTER fails harmlessly when the column already exists.
var migrations = []string{
	"ALTER TABLE tasks ADD COLUMN result TEXT",
	"ALTER TABLE schedules ADD COLUMN last_run_at TEXT",
	"ALTER TABLE schedules ADD COLUMN last_result TEXT",
	"ALTER TABLE devices ADD COLUMN latency_ms INTEGER",
	// v4.7: how an AI task ended (see taskRun.outcome), and what is needed to
	// run it again. Both stay empty for tasks nobody dispatched.
	"ALTER TABLE tasks ADD COLUMN outcome TEXT DEFAULT ''",
	"ALTER TABLE tasks ADD COLUMN prompt TEXT DEFAULT ''",
	"ALTER TABLE tasks ADD COLUMN provider TEXT DEFAULT ''",
	"ALTER TABLE tasks ADD COLUMN model TEXT DEFAULT ''",
}

func OpenStore(path string) (*Store, error) {
	if err := ownerOnlyFiles(path); err != nil {
		return nil, err
	}
	dsn := path + "?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// SQLite allows one writer at a time; a single pooled connection removes
	// SQLITE_BUSY races entirely and is plenty fast for this workload.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	if _, err := db.Exec(chatSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("chat schema: %w", err)
	}
	for _, m := range migrations {
		_, _ = db.Exec(m)
	}
	return &Store{db: db}, nil
}

// ownerOnlyFiles makes the database readable by its owner only: it holds the
// server's signing key and the tokens of saved agents. SQLite gives its -wal
// and -shm files the same mode. Windows ignores the mode; there those secrets
// are encrypted instead (see secrets.go).
func ownerOnlyFiles(path string) error {
	if path == "" || strings.HasPrefix(path, ":") || strings.HasPrefix(path, "file:") {
		return nil // in memory, or a SQLite URI
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	f.Close()
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Chmod(p, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("[mcptracker] WARNING: could not make %s readable by its owner only: %v", p, err)
		}
	}
	return nil
}

func (s *Store) Close() error { return s.db.Close() }

// nowISO returns a UTC timestamp the browser parses correctly (with the Z).
func nowISO() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000Z") }

func (s *Store) Exec(query string, args ...any) (sql.Result, error) {
	return s.db.Exec(query, args...)
}

// Insert runs an INSERT and returns the new row id.
func (s *Store) Insert(query string, args ...any) (int64, error) {
	res, err := s.db.Exec(query, args...)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// Query returns rows as JSON-ready maps (column name -> value), which keeps the
// HTTP API identical to the previous "SELECT *" responses.
func (s *Store) Query(query string, args ...any) ([]map[string]any, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0)
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		m := make(map[string]any, len(cols))
		for i, c := range cols {
			m[c] = normalize(c, vals[i])
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) QueryOne(query string, args ...any) (map[string]any, error) {
	rows, err := s.Query(query, args...)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, ErrNotFound
	}
	return rows[0], nil
}

// Setting reads one value from server_settings ("" when it isn't there).
func (s *Store) Setting(key string) (string, error) {
	row, err := s.QueryOne("SELECT value FROM server_settings WHERE key = ?", key)
	if errors.Is(err, ErrNotFound) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	return toString(row["value"]), nil
}

func (s *Store) SetSetting(key, value string) error {
	_, err := s.Exec("INSERT INTO server_settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value", key, value)
	return err
}

func isTimeColumn(c string) bool {
	return strings.HasSuffix(c, "_at") || c == "timestamp" || c == "last_ping"
}

// normalize converts driver values to JSON-friendly ones and fixes legacy
// "YYYY-MM-DD HH:MM:SS" timestamps (UTC without zone) to ISO-8601 with Z.
func normalize(col string, v any) any {
	switch x := v.(type) {
	case []byte:
		v = string(x)
	case time.Time:
		return x.UTC().Format("2006-01-02T15:04:05.000Z")
	}
	if s, ok := v.(string); ok && isTimeColumn(col) {
		if len(s) == 19 && s[10] == ' ' {
			return s[:10] + "T" + s[11:] + "Z"
		}
	}
	return v
}

// Log writes to system_logs. It never fails the caller.
func (s *Store) Log(level, message string) {
	if len(message) > 2000 {
		message = message[:2000]
	}
	_, _ = s.db.Exec("INSERT INTO system_logs (level, message, timestamp) VALUES (?, ?, ?)",
		strings.ToUpper(level), message, nowISO())
}

// Prune keeps the event and log tables bounded so a Pi's SD card never fills up.
func (s *Store) Prune(keep int) {
	if keep <= 0 {
		return
	}
	_, _ = s.db.Exec("DELETE FROM mcp_events WHERE id <= (SELECT id FROM mcp_events ORDER BY id DESC LIMIT 1 OFFSET ?)", keep)
	_, _ = s.db.Exec("DELETE FROM system_logs WHERE id <= (SELECT id FROM system_logs ORDER BY id DESC LIMIT 1 OFFSET ?)", keep)
}

func isUniqueErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}
