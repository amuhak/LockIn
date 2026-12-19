package db

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

// DB wraps the SQLite database handle with LockIn's durability and concurrency invariants.
type DB struct {
	sql *sql.DB
}

// Open opens (or creates) a SQLite database at path, enforces mandatory PRAGMAs
// (foreign_keys=ON, busy_timeout=5000, and journal_mode=WAL for file-backed DBs),
// restricts the pool to a single connection, and executes the embedded schema idempotently.
func Open(path string) (*DB, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("db.Open: path must not be empty")
	}

	isMemory := isMemoryDSN(path)
	if !isMemory && !strings.HasPrefix(path, "file:") {
		if dir := filepath.Dir(path); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("db.Open: create parent dir: %w", err)
			}
		}
	}

	dsn := buildDSN(path, isMemory)
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("db.Open: sql.Open: %w", err)
	}

	// Single-connection pool prevents SQLITE_BUSY write contention and keeps
	// connection-scoped PRAGMAs consistent for the lifetime of the DB.
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	sqlDB.SetConnMaxLifetime(0)
	sqlDB.SetConnMaxIdleTime(0)

	cleanup := func(cause error) (*DB, error) {
		_ = sqlDB.Close()
		return nil, cause
	}

	if _, err := sqlDB.Exec("PRAGMA foreign_keys = ON;"); err != nil {
		return cleanup(fmt.Errorf("db.Open: enable foreign_keys: %w", err))
	}
	if _, err := sqlDB.Exec("PRAGMA busy_timeout = 5000;"); err != nil {
		return cleanup(fmt.Errorf("db.Open: set busy_timeout: %w", err))
	}
	if !isMemory {
		if _, err := sqlDB.Exec("PRAGMA journal_mode = WAL;"); err != nil {
			return cleanup(fmt.Errorf("db.Open: enable WAL: %w", err))
		}
	}

	var fk int
	if err := sqlDB.QueryRow("PRAGMA foreign_keys;").Scan(&fk); err != nil {
		return cleanup(fmt.Errorf("db.Open: verify foreign_keys: %w", err))
	}
	if fk != 1 {
		return cleanup(fmt.Errorf("db.Open: expected foreign_keys=1, got %d", fk))
	}

	if _, err := sqlDB.Exec(schemaSQL); err != nil {
		return cleanup(fmt.Errorf("db.Open: apply schema: %w", err))
	}

	if err := migrate(sqlDB); err != nil {
		return cleanup(err)
	}

	return &DB{sql: sqlDB}, nil
}

// migrate upgrades databases created before a column existed. The schema is
// CREATE IF NOT EXISTS only, so new columns on old tables are added here.
func migrate(sqlDB *sql.DB) error {
	var n int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('sessions') WHERE name = 'room_scope'`).Scan(&n); err != nil {
		return fmt.Errorf("db.Open: inspect sessions: %w", err)
	}
	if n == 0 {
		if _, err := sqlDB.Exec(`ALTER TABLE sessions ADD COLUMN room_scope TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("db.Open: add sessions.room_scope: %w", err)
		}
	}

	// Room setup + question settings. Existing rooms get the defaults: already started
	// (setup_pending=0), every question type, adaptive difficulty, AI-decided timer.
	roomCols := []struct{ name, ddl string }{
		{"setup_pending", "INTEGER NOT NULL DEFAULT 0"},
		{"question_types", "TEXT NOT NULL DEFAULT ''"},
		{"difficulty", "TEXT NOT NULL DEFAULT 'adaptive'"},
		{"timer_sec", "INTEGER NOT NULL DEFAULT 0"},
	}
	for _, c := range roomCols {
		if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('rooms') WHERE name = ?`, c.name).Scan(&n); err != nil {
			return fmt.Errorf("db.Open: inspect rooms: %w", err)
		}
		if n == 0 {
			if _, err := sqlDB.Exec(`ALTER TABLE rooms ADD COLUMN ` + c.name + ` ` + c.ddl); err != nil {
				return fmt.Errorf("db.Open: add rooms.%s: %w", c.name, err)
			}
		}
	}
	for _, col := range []string{"index_status", "index_error"} {
		if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('sources') WHERE name = ?`, col).Scan(&n); err != nil {
			return fmt.Errorf("db.Open: inspect sources: %w", err)
		}
		if n == 0 {
			if _, err := sqlDB.Exec(`ALTER TABLE sources ADD COLUMN ` + col + ` TEXT NOT NULL DEFAULT ''`); err != nil {
				return fmt.Errorf("db.Open: add sources.%s: %w", col, err)
			}
		}
	}
	// Canonical Markdown per source plus page-conversion progress. Empty markdown marks a
	// source from before the Markdown pipeline (or an image no vision model has read yet).
	for _, c := range []struct{ name, ddl string }{
		{"markdown", "TEXT NOT NULL DEFAULT ''"},
		{"progress_done", "INTEGER NOT NULL DEFAULT 0"},
		{"progress_total", "INTEGER NOT NULL DEFAULT 0"},
		{"convert_attempts", "INTEGER NOT NULL DEFAULT 0"}, // vision conversion tries (caps restart retries)
		{"pages_bytes", "INTEGER NOT NULL DEFAULT 0"},      // rasterized page images on disk, counted in the quota
		{"convert_flag", "TEXT NOT NULL DEFAULT ''"},       // non-empty: vision output still looked like a placeholder after a retry
	} {
		if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('sources') WHERE name = ?`, c.name).Scan(&n); err != nil {
			return fmt.Errorf("db.Open: inspect sources: %w", err)
		}
		if n == 0 {
			if _, err := sqlDB.Exec(`ALTER TABLE sources ADD COLUMN ` + c.name + ` ` + c.ddl); err != nil {
				return fmt.Errorf("db.Open: add sources.%s: %w", c.name, err)
			}
		}
	}
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('vision_cache') WHERE name = 'source_id'`).Scan(&n); err != nil {
		return fmt.Errorf("db.Open: inspect vision_cache: %w", err)
	}
	if n == 0 {
		if _, err := sqlDB.Exec(`ALTER TABLE vision_cache ADD COLUMN source_id TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("db.Open: add vision_cache.source_id: %w", err)
		}
	}
	// Image uploads stored only as a placeholder were once skill-indexed into a junk
	// "image_pending_ocr" skill; drop it so question targeting ignores it.
	for _, q := range []string{
		`UPDATE source_chunks SET skill_key = NULL WHERE skill_key = 'image_pending_ocr'`,
		`DELETE FROM room_skills WHERE skill_key = 'image_pending_ocr'`,
		`DELETE FROM user_skill_mastery WHERE skill_key = 'image_pending_ocr'`,
	} {
		if _, err := sqlDB.Exec(q); err != nil {
			return fmt.Errorf("db.Open: drop placeholder skill: %w", err)
		}
	}
	return nil
}

// Close closes the underlying SQLite connection.
func (d *DB) Close() error {
	if d == nil || d.sql == nil {
		return nil
	}
	return d.sql.Close()
}

// SQL returns the underlying *sql.DB handle for read-only diagnostics or extensions.
func (d *DB) SQL() *sql.DB {
	return d.sql
}

func isMemoryDSN(path string) bool {
	return path == ":memory:" ||
		strings.HasPrefix(path, "file::memory:") ||
		strings.Contains(path, "mode=memory")
}

func buildDSN(path string, isMemory bool) string {
	params := url.Values{}
	params.Add("_pragma", "foreign_keys(1)")
	params.Add("_pragma", "busy_timeout(5000)")
	if !isMemory {
		params.Add("_pragma", "journal_mode(WAL)")
	}

	if path == ":memory:" {
		return "file::memory:?" + params.Encode()
	}
	if strings.HasPrefix(path, "file:") {
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		return path + sep + params.Encode()
	}

	// Build a file URI with forward slashes so both absolute (including Windows
	// drive paths) and relative paths combine cleanly with query pragmas.
	slashed := filepath.ToSlash(path)
	if !filepath.IsAbs(path) {
		return "file:" + slashed + "?" + params.Encode()
	}
	if strings.HasPrefix(slashed, "/") {
		return "file://" + slashed + "?" + params.Encode()
	}
	return "file:///" + slashed + "?" + params.Encode()
}
