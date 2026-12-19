package db

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

// DB wraps the SQLite database handle with LockIn's durability and concurrency invariants.
type DB struct {
	sql  *sql.DB
	path string // DSN/path as given to Open
}

// Options tunes Open.
type Options struct {
	// BackupDir receives the pre-migration backup. Default: DefaultBackupDir(path).
	BackupDir string
}

// Open opens (or creates) a SQLite database at path with default options. See OpenWithOptions.
func Open(path string) (*DB, error) {
	return OpenWithOptions(path, Options{})
}

// OpenWithOptions opens (or creates) a SQLite database at path, enforces mandatory PRAGMAs
// (foreign_keys=ON, busy_timeout=5000, and journal_mode=WAL for file-backed DBs),
// restricts the pool to a single connection, applies the embedded schema idempotently and
// then runs pending versioned migrations (PRAGMA user_version).
//
// A database newer than this binary is refused untouched. An existing on-disk database with
// pending migrations is first copied with VACUUM INTO; if that fails Open fails unmigrated.
func OpenWithOptions(path string, opts Options) (*DB, error) {
	return openWith(path, opts, migrations)
}

func openWith(path string, opts Options, ms []migration) (*DB, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("db.Open: path must not be empty")
	}
	if err := checkMigrations(ms); err != nil {
		return nil, err
	}
	latest := latestVersion(ms)

	isMemory := isMemoryDSN(path)
	var state dbState
	if !isMemory {
		if !strings.HasPrefix(path, "file:") {
			if dir := filepath.Dir(path); dir != "" && dir != "." {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					return nil, fmt.Errorf("db.Open: create parent dir: %w", err)
				}
			}
		}
		// Inspect through a separate read-only connection before the real one is opened, so
		// refusing a too-new database leaves the file exactly as it was.
		var err error
		if state, err = probeFile(path); err != nil {
			return nil, err
		}
		if err := checkNotNewer(state.version, latest); err != nil {
			return nil, err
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

	if isMemory {
		// Nothing to probe beforehand; a shared in-memory DB may still carry a version.
		if state, err = inspectState(sqlDB); err != nil {
			return cleanup(err)
		}
		if err := checkNotNewer(state.version, latest); err != nil {
			return cleanup(err)
		}
	}

	if !isMemory && state.hasTables && state.version < latest {
		dir := opts.BackupDir
		if dir == "" {
			dir = DefaultBackupDir(path)
		}
		name := fmt.Sprintf("lockin-%s-v%d-%s.db", backupStamp(time.Now()), state.version, kindPreMigrate)
		if _, err := vacuumInto(context.Background(), sqlDB, dir, name); err != nil {
			return cleanup(fmt.Errorf("db.Open: pre-migration backup failed, database left unmigrated: %w", err))
		}
		_ = rotateBackups(dir, kindPreMigrate, preMigrateKeep)
	}

	if _, err := sqlDB.Exec(schemaSQL); err != nil {
		return cleanup(fmt.Errorf("db.Open: apply schema: %w", err))
	}

	// A brand-new database is version 0 here too: schema.sql only creates tables, while columns
	// added to existing tables live in migrations (see migrate.go), so they run on fresh files
	// as well and end with the database stamped at latest.
	if err := runMigrations(sqlDB, ms, state.version); err != nil {
		return cleanup(err)
	}

	return &DB{sql: sqlDB, path: path}, nil
}

// dbState is what Open needs to know about an existing database before touching it.
type dbState struct {
	version   int  // PRAGMA user_version
	hasTables bool // false: empty/new database
}

func inspectState(q interface {
	QueryRow(query string, args ...any) *sql.Row
}) (dbState, error) {
	var st dbState
	if err := q.QueryRow("PRAGMA user_version").Scan(&st.version); err != nil {
		return st, fmt.Errorf("db.Open: read user_version: %w", err)
	}
	var n int
	if err := q.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`).Scan(&n); err != nil {
		return st, fmt.Errorf("db.Open: inspect schema: %w", err)
	}
	st.hasTables = n > 0
	return st, nil
}

// probeFile reads the state of an on-disk database through a read-only connection.
func probeFile(path string) (dbState, error) {
	if fp := dbFilePath(path); fp != "" {
		if fi, err := os.Stat(fp); errors.Is(err, os.ErrNotExist) || (err == nil && fi.Size() == 0) {
			return dbState{}, nil
		}
	}
	params := url.Values{}
	params.Add("mode", "ro")
	params.Add("_pragma", "busy_timeout(5000)")
	// With no WAL content to replay, immutable=1 reads the main file without creating
	// -wal/-shm next to it; with one present, a plain read-only connection must see it.
	if fp := dbFilePath(path); fp != "" {
		if fi, err := os.Stat(fp + "-wal"); err != nil || fi.Size() == 0 {
			params.Add("immutable", "1")
		}
	}
	ro, err := sql.Open("sqlite", buildDSNParams(path, params))
	if err != nil {
		return dbState{}, fmt.Errorf("db.Open: probe: %w", err)
	}
	defer ro.Close()
	ro.SetMaxOpenConns(1)
	return inspectState(ro)
}

func checkNotNewer(have, latest int) error {
	if have > latest {
		return fmt.Errorf("database is at schema version %d but this binary only knows up to %d; restore a backup or upgrade", have, latest)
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

// dbFilePath returns the on-disk file behind path/DSN, or "" for in-memory databases.
func dbFilePath(path string) string {
	if isMemoryDSN(path) {
		return ""
	}
	if rest, ok := strings.CutPrefix(path, "file:"); ok {
		if q := strings.IndexByte(rest, '?'); q >= 0 {
			rest = rest[:q]
		}
		rest = strings.TrimPrefix(rest, "//")
		if u, err := url.PathUnescape(rest); err == nil {
			rest = u
		}
		if len(rest) > 2 && rest[0] == '/' && rest[2] == ':' { // /C:/dir/x.db
			rest = rest[1:]
		}
		return filepath.FromSlash(rest)
	}
	return path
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
	return buildDSNParams(path, params)
}

func buildDSNParams(path string, params url.Values) string {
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
