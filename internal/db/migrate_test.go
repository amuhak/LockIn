package db

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func userVersion(t *testing.T, q interface {
	QueryRow(string, ...any) *sql.Row
}) int {
	t.Helper()
	var v int
	if err := q.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		t.Fatalf("user_version: %v", err)
	}
	return v
}

func hasColumn(t *testing.T, sqlDB *sql.DB, table, col string) bool {
	t.Helper()
	var n int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, col).Scan(&n); err != nil {
		t.Fatalf("table_info %s: %v", table, err)
	}
	return n > 0
}

// legacyColumns are the columns migration 1 adds to old tables.
var legacyColumns = map[string][]string{
	"sessions":     {"room_scope"},
	"rooms":        {"setup_pending", "question_types", "difficulty", "timer_sec"},
	"sources":      {"index_status", "index_error", "markdown", "progress_done", "progress_total", "convert_attempts", "pages_bytes", "convert_flag"},
	"vision_cache": {"source_id"},
}

// buildLegacyDB creates a user_version-0 database whose tables predate the columns in
// legacyColumns, plus a row in each of the interesting tables.
func buildLegacyDB(t *testing.T, path string) {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	stmts := []string{
		`CREATE TABLE users (id TEXT PRIMARY KEY, username TEXT UNIQUE, display_name TEXT NOT NULL, password_hash TEXT, is_guest INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL)`,
		`CREATE TABLE sessions (token_hash TEXT PRIMARY KEY, user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE, expires_at INTEGER NOT NULL, created_at INTEGER NOT NULL)`,
		`CREATE TABLE rooms (id TEXT PRIMARY KEY, owner_id TEXT REFERENCES users(id) ON DELETE SET NULL, title TEXT NOT NULL, brain_mode TEXT NOT NULL, target_policy TEXT NOT NULL DEFAULT 'shared_then_rotate', allow_guests INTEGER NOT NULL DEFAULT 1, allow_guest_uploads INTEGER NOT NULL DEFAULT 0, agent_token_hash TEXT, llm_config_json TEXT, state TEXT NOT NULL, current_q_id INTEGER, timer_remaining INTEGER, created_at INTEGER NOT NULL)`,
		`CREATE TABLE sources (id TEXT PRIMARY KEY, room_id TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE, filename TEXT NOT NULL, tag TEXT NOT NULL DEFAULT 'notes', sha256 TEXT NOT NULL, byte_size INTEGER NOT NULL, storage_path TEXT NOT NULL, enabled INTEGER NOT NULL DEFAULT 1, approved INTEGER NOT NULL DEFAULT 1, uploaded_by TEXT REFERENCES users(id) ON DELETE SET NULL, created_at INTEGER NOT NULL)`,
		`CREATE TABLE vision_cache (sha256 TEXT NOT NULL, scope TEXT NOT NULL DEFAULT '', page INTEGER NOT NULL, markdown TEXT NOT NULL, created_at INTEGER NOT NULL, PRIMARY KEY (sha256, scope, page))`,
		`INSERT INTO users (id, username, display_name, created_at) VALUES ('u1', 'alice', 'Alice', 1)`,
		`INSERT INTO rooms (id, owner_id, title, brain_mode, state, created_at) VALUES ('r1', 'u1', 'Legacy room', 'agent', 'WAITING_FOR_Q', 1)`,
		`INSERT INTO sources (id, room_id, filename, sha256, byte_size, storage_path, created_at) VALUES ('s1', 'r1', 'notes.pdf', 'abc', 10, 'x', 1)`,
	}
	for _, s := range stmts {
		if _, err := raw.Exec(s); err != nil {
			t.Fatalf("legacy setup %q: %v", s, err)
		}
	}
	if v := userVersion(t, raw); v != 0 {
		t.Fatalf("legacy db user_version = %d, want 0", v)
	}
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func noTmpFiles(t *testing.T, dir string) {
	t.Helper()
	for _, n := range dirNames(t, dir) {
		if strings.HasSuffix(n, backupTmpSuffix) {
			t.Errorf("leftover temp file %s in %s", n, dir)
		}
	}
}

func TestMigrationListIsValid(t *testing.T) {
	if err := checkMigrations(migrations); err != nil {
		t.Fatal(err)
	}
	if latestVersion(migrations) < 1 {
		t.Fatal("no baseline migration")
	}
}

func TestFreshDBStampedLatest(t *testing.T) {
	dir := t.TempDir()
	d, err := Open(filepath.Join(dir, "lockin.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if got, want := userVersion(t, d.SQL()), latestVersion(migrations); got != want {
		t.Fatalf("fresh user_version = %d, want %d", got, want)
	}
	for table, cols := range legacyColumns {
		for _, c := range cols {
			if !hasColumn(t, d.SQL(), table, c) {
				t.Errorf("fresh schema lacks %s.%s", table, c)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "backups")); !os.IsNotExist(err) {
		t.Fatalf("fresh DB must not create backups (stat err = %v)", err)
	}
	// Re-open is a no-op: still latest, still no backup.
	d.Close()
	d2, err := Open(filepath.Join(dir, "lockin.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	if _, err := os.Stat(filepath.Join(dir, "backups")); !os.IsNotExist(err) {
		t.Fatalf("up-to-date reopen must not back up (stat err = %v)", err)
	}
}

func TestMemoryDBStampedLatest(t *testing.T) {
	d := openTestDB(t)
	if got, want := userVersion(t, d.SQL()), latestVersion(migrations); got != want {
		t.Fatalf("memory user_version = %d, want %d", got, want)
	}
}

// Sources tagged by the old topic finder are queued to be read again; others keep their status.
func TestTopicRereadQueuesReadySources(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.EnsureDefaultRoom("default", "R", "api", "h"); err != nil {
		t.Fatal(err)
	}
	for id, status := range map[string]string{"a": SourceIndexReady, "b": SourceIndexFailed} {
		seedSourceWithChunks(t, d, id, id+".md", nil)
		if err := d.SetSourceIndexStatus(id, status, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := migrateRereadTopics(d.SQL()); err != nil {
		t.Fatal(err)
	}
	st, err := d.SourceIndexStates("default")
	if err != nil || st["a"].Status != SourceIndexProcessing || st["b"].Status != SourceIndexFailed {
		t.Fatalf("states = %+v, %v", st, err)
	}
}

func TestLegacyDBMigratedWithBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lockin.db")
	buildLegacyDB(t, path)

	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open legacy: %v", err)
	}
	defer d.Close()

	if got, want := userVersion(t, d.SQL()), latestVersion(migrations); got != want {
		t.Fatalf("user_version = %d, want %d", got, want)
	}
	for table, cols := range legacyColumns {
		for _, c := range cols {
			if !hasColumn(t, d.SQL(), table, c) {
				t.Errorf("legacy db still lacks %s.%s", table, c)
			}
		}
	}
	var title string
	if err := d.SQL().QueryRow(`SELECT title FROM rooms WHERE id = 'r1'`).Scan(&title); err != nil || title != "Legacy room" {
		t.Fatalf("legacy row lost: %q %v", title, err)
	}

	bdir := filepath.Join(dir, "backups")
	names, err := listBackups(bdir, kindPreMigrate)
	if err != nil || len(names) != 1 || !strings.Contains(names[0], "-v0-pre-migrate.db") {
		t.Fatalf("pre-migrate backups = %v (%v)", names, err)
	}
	noTmpFiles(t, bdir)

	// The backup is the pre-migration state: opens as plain SQLite, version 0, old columns only.
	bk, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(bdir, names[0]))+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer bk.Close()
	if v := userVersion(t, bk); v != 0 {
		t.Errorf("backup user_version = %d, want 0", v)
	}
	if hasColumn(t, bk, "rooms", "setup_pending") {
		t.Error("backup already contains migrated columns")
	}
	if err := bk.QueryRow(`SELECT title FROM rooms WHERE id = 'r1'`).Scan(&title); err != nil || title != "Legacy room" {
		t.Errorf("backup lost data: %q %v", title, err)
	}

	// Second open: nothing pending, no further backup.
	d.Close()
	d2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	if names, _ := listBackups(bdir, kindPreMigrate); len(names) != 1 {
		t.Fatalf("reopen created another backup: %v", names)
	}
}

// Migration 3 adds rooms.interview to a v2 database; existing rooms stay on exam practice.
func TestMigration3AddsInterview(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lockin.db")
	buildLegacyDB(t, path)
	d, err := openWith(path, Options{}, migrations[:2])
	if err != nil {
		t.Fatal(err)
	}
	if hasColumn(t, d.SQL(), "rooms", "interview") {
		t.Fatal("v2 database unexpectedly has rooms.interview")
	}
	d.Close()
	if d, err = Open(path); err != nil {
		t.Fatalf("Open v2 -> latest: %v", err)
	}
	defer d.Close()
	if r, err := d.GetRoom("r1"); err != nil || r.Interview || r.Title != "Legacy room" {
		t.Fatalf("existing room = %+v, %v", r, err)
	}
}

func TestMigration4AddsSkillStage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lockin.db")
	buildLegacyDB(t, path)
	d, err := openWith(path, Options{}, migrations[:3])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.SQL().Exec(`INSERT INTO room_skills (room_id, skill_key, display_name, created_at) VALUES ('r1', 'old_topic', 'Old topic', 1)`); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if d, err = Open(path); err != nil {
		t.Fatalf("Open v3 -> latest: %v", err)
	}
	defer d.Close()
	if err := d.SetSkillStages("r1", map[string]int{"old_topic": 3}); err != nil {
		t.Fatal(err)
	}
	rows, err := d.ListRoomSkills("r1")
	found := false
	for _, r := range rows {
		found = found || r.SkillKey == "old_topic" && r.DisplayName == "Old topic" && r.Stage == 3
	}
	if err != nil || !found {
		t.Fatalf("topics after the migration: %+v, %v", rows, err)
	}
}

func TestMigration5AddsExamTopics(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lockin.db")
	buildLegacyDB(t, path)
	d, err := openWith(path, Options{}, migrations[:4])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.SQL().Exec(`INSERT INTO room_skills (room_id, skill_key, display_name, created_at, stage) VALUES ('r1', 'old_topic', 'Old topic', 1, 3)`); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if d, err = Open(path); err != nil {
		t.Fatalf("Open v4 -> latest: %v", err)
	}
	defer d.Close()
	if pending, err := d.ExamTopicsPending("r1", ""); err != nil || !pending {
		t.Fatalf("an old topic has not been compared with an exam yet: %v, %v", pending, err)
	}
	rows, err := d.ListRoomSkills("r1")
	found := false
	for _, r := range rows {
		found = found || r.SkillKey == "old_topic" && r.Stage == 3 && !r.OnExam
	}
	if err != nil || !found {
		t.Fatalf("topics after the migration: %+v, %v", rows, err)
	}
}

// Migration 2 adds rooms.owner_only_downloads to a v1 database without touching existing rows.
func TestMigration2AddsOwnerOnlyDownloads(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lockin.db")
	buildLegacyDB(t, path)

	// Bring the legacy database to exactly version 1 (the shipped baseline), as production is.
	d, err := openWith(path, Options{}, migrations[:1])
	if err != nil {
		t.Fatal(err)
	}
	if got := userVersion(t, d.SQL()); got != 1 {
		t.Fatalf("user_version = %d, want 1", got)
	}
	if hasColumn(t, d.SQL(), "rooms", "owner_only_downloads") {
		t.Fatal("v1 database unexpectedly has owner_only_downloads")
	}
	d.Close()

	d, err = Open(path)
	if err != nil {
		t.Fatalf("Open v1 -> latest: %v", err)
	}
	defer d.Close()
	if got, want := userVersion(t, d.SQL()), latestVersion(migrations); got != want || want < 2 {
		t.Fatalf("user_version = %d, want %d (>= 2)", got, want)
	}
	if !hasColumn(t, d.SQL(), "rooms", "owner_only_downloads") {
		t.Fatal("migration 2 did not add rooms.owner_only_downloads")
	}
	var title string
	var flag int
	if err := d.SQL().QueryRow(`SELECT title, owner_only_downloads FROM rooms WHERE id = 'r1'`).Scan(&title, &flag); err != nil {
		t.Fatal(err)
	}
	if title != "Legacy room" || flag != 0 {
		t.Fatalf("existing room = (%q, %d), want (\"Legacy room\", 0)", title, flag)
	}
	var srcs int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM sources WHERE id = 's1'`).Scan(&srcs); err != nil || srcs != 1 {
		t.Fatalf("existing source lost (n=%d, err=%v)", srcs, err)
	}
	room, err := d.GetRoom("r1")
	if err != nil || room.OwnerOnlyDownloads {
		t.Fatalf("GetRoom r1: %+v %v", room, err)
	}

	// Re-running the migration on a database that already has the column is a no-op.
	if err := migrateOwnerOnlyDownloads(d.SQL()); err != nil {
		t.Fatalf("migration 2 not idempotent: %v", err)
	}
}

func TestCustomBackupDir(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lockin.db")
	buildLegacyDB(t, path)
	custom := filepath.Join(t.TempDir(), "elsewhere")
	d, err := OpenWithOptions(path, Options{BackupDir: custom})
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
	if names, _ := listBackups(custom, kindPreMigrate); len(names) != 1 {
		t.Fatalf("backups in custom dir = %v", names)
	}
	if _, err := os.Stat(filepath.Join(dir, "backups")); !os.IsNotExist(err) {
		t.Fatal("default backup dir used despite BackupDir")
	}
}

func TestBackupFailureAbortsMigration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lockin.db")
	buildLegacyDB(t, path)
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A backup dir nested under a regular file cannot be created.
	if _, err := OpenWithOptions(path, Options{BackupDir: filepath.Join(blocker, "sub")}); err == nil || !strings.Contains(err.Error(), "pre-migration backup failed") {
		t.Fatalf("want backup failure, got %v", err)
	}
	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if v := userVersion(t, raw); v != 0 {
		t.Fatalf("user_version = %d after aborted Open, want 0", v)
	}
	if hasColumn(t, raw, "rooms", "setup_pending") {
		t.Fatal("migration ran despite failed backup")
	}
}

func TestFailingMigrationRollsBack(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lockin.db")
	d, err := Open(path) // fresh: at latest (1)
	if err != nil {
		t.Fatal(err)
	}
	d.Close()

	boom := errors.New("boom")
	bad := append(append([]migration{}, migrations...), migration{
		version: latestVersion(migrations) + 1,
		name:    "bad",
		fn: func(tx *sql.Tx) error {
			if _, err := tx.Exec(`ALTER TABLE users ADD COLUMN partial_col TEXT`); err != nil {
				return err
			}
			if _, err := tx.Exec(`CREATE TABLE partial_tbl (x INTEGER)`); err != nil {
				return err
			}
			return boom
		},
	})
	if _, err := openWith(path, Options{}, bad); !errors.Is(err, boom) {
		t.Fatalf("want boom, got %v", err)
	}

	d, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if got, want := userVersion(t, d.SQL()), latestVersion(migrations); got != want {
		t.Fatalf("user_version after failed migration = %d, want %d", got, want)
	}
	if hasColumn(t, d.SQL(), "users", "partial_col") {
		t.Error("ALTER from failed migration survived")
	}
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'partial_tbl'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("CREATE from failed migration survived (n=%d, err=%v)", n, err)
	}
	// The backup taken before the failed attempt exists and is at the old version.
	if names, _ := listBackups(filepath.Join(dir, "backups"), kindPreMigrate); len(names) != 1 || !strings.Contains(names[0], fmt.Sprintf("-v%d-", latestVersion(migrations))) {
		t.Errorf("pre-migrate backups = %v", names)
	}
}

func TestNewMigrationAppliesInOrderAndStamps(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lockin.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	d.Close()

	v := latestVersion(migrations)
	var order []int
	ms := append(append([]migration{}, migrations...),
		migration{v + 1, "a", func(tx *sql.Tx) error {
			order = append(order, v+1)
			_, err := tx.Exec(`ALTER TABLE users ADD COLUMN extra_a TEXT`)
			return err
		}},
		migration{v + 2, "b", func(tx *sql.Tx) error {
			order = append(order, v+2)
			_, err := tx.Exec(`ALTER TABLE users ADD COLUMN extra_b TEXT`)
			return err
		}},
	)
	d, err = openWith(path, Options{}, ms)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if got := userVersion(t, d.SQL()); got != v+2 {
		t.Fatalf("user_version = %d, want %d", got, v+2)
	}
	if len(order) != 2 || order[0] != v+1 || order[1] != v+2 {
		t.Fatalf("order = %v", order)
	}
	if !hasColumn(t, d.SQL(), "users", "extra_a") || !hasColumn(t, d.SQL(), "users", "extra_b") {
		t.Fatal("columns missing")
	}
}

func fileHash(t *testing.T, p string) [32]byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}

func TestFutureVersionRefusedUntouched(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lockin.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	future := latestVersion(migrations) + 5
	if _, err := d.SQL().Exec(fmt.Sprintf("PRAGMA user_version = %d", future)); err != nil {
		t.Fatal(err)
	}
	d.Close() // last connection: checkpoints and removes -wal/-shm

	beforeHash := fileHash(t, path)
	beforeInfo, _ := os.Stat(path)
	beforeNames := dirNames(t, dir)

	_, err = Open(path)
	if err == nil {
		t.Fatal("Open succeeded on a newer database")
	}
	want := fmt.Sprintf("database is at schema version %d but this binary only knows up to %d; restore a backup or upgrade", future, latestVersion(migrations))
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %q, want it to contain %q", err, want)
	}

	if fileHash(t, path) != beforeHash {
		t.Error("database bytes changed")
	}
	if afterInfo, _ := os.Stat(path); !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
		t.Error("database mtime changed")
	}
	if after := dirNames(t, dir); strings.Join(after, ",") != strings.Join(beforeNames, ",") {
		t.Errorf("directory changed: before %v after %v", beforeNames, after)
	}
}

func writeBackupFiles(t *testing.T, dir, kind string, n int) []string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var names []string
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("lockin-%s-%s.db", backupStamp(base.Add(time.Duration(i)*time.Hour)), kind)
		if kind == kindPreMigrate {
			name = fmt.Sprintf("lockin-%s-v0-%s.db", backupStamp(base.Add(time.Duration(i)*time.Hour)), kind)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	return names
}

func TestRotationKeepsNewestPerKind(t *testing.T) {
	dir := t.TempDir()
	periodic := writeBackupFiles(t, dir, kindPeriodic, 10)
	pre := writeBackupFiles(t, dir, kindPreMigrate, 5)
	other := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(other, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := rotateBackups(dir, kindPeriodic, 7); err != nil {
		t.Fatal(err)
	}
	if err := rotateBackups(dir, kindPreMigrate, preMigrateKeep); err != nil {
		t.Fatal(err)
	}
	got, _ := listBackups(dir, kindPeriodic)
	if len(got) != 7 || got[0] != periodic[9] || got[6] != periodic[3] {
		t.Errorf("periodic after rotate = %v", got)
	}
	got, _ = listBackups(dir, kindPreMigrate)
	if len(got) != 3 || got[0] != pre[4] || got[2] != pre[2] {
		t.Errorf("pre-migrate after rotate = %v", got)
	}
	if _, err := os.Stat(other); err != nil {
		t.Error("rotation removed an unrelated file")
	}
	// keep < 1 never deletes.
	if err := rotateBackups(dir, kindPeriodic, 0); err != nil {
		t.Fatal(err)
	}
	if got, _ := listBackups(dir, kindPeriodic); len(got) != 7 {
		t.Errorf("keep=0 deleted backups: %v", got)
	}
}

func openBackupTestDB(t *testing.T) (*DB, string) {
	t.Helper()
	dir := t.TempDir()
	d, err := Open(filepath.Join(dir, "lockin.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if _, err := d.SQL().Exec(`INSERT INTO users (id, username, display_name, created_at) VALUES ('u1', 'bob', 'Bob', 1)`); err != nil {
		t.Fatal(err)
	}
	return d, dir
}

func TestPeriodicBackupsDisabledAtZero(t *testing.T) {
	d, dir := openBackupTestDB(t)
	stop := d.StartPeriodicBackups(BackupConfig{Interval: 0})
	time.Sleep(100 * time.Millisecond)
	stop()
	if _, err := os.Stat(filepath.Join(dir, "backups")); !os.IsNotExist(err) {
		t.Fatalf("backups dir exists with interval 0 (err=%v)", err)
	}
}

func TestPeriodicBackupsRunRotateAndLeaveNoTemp(t *testing.T) {
	d, dir := openBackupTestDB(t)
	bdir := filepath.Join(dir, "backups")
	// A stale temp file from a crashed run is cleaned up.
	if err := os.MkdirAll(bdir, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(bdir, ".lockin-20200101T000000.000Z-periodic.db.tmp")
	if err := os.WriteFile(stale, []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}

	stop := d.StartPeriodicBackups(BackupConfig{Interval: 25 * time.Millisecond, Keep: 2})
	deadline := time.Now().Add(5 * time.Second)
	for {
		// Rotation caps the count at Keep, so wait until the newest name has advanced past
		// the first few backups instead of counting files.
		names, _ := listBackups(bdir, kindPeriodic)
		if len(names) == 2 && time.Since(startOf(names[0])) < time.Minute && names[0] != names[1] {
			time.Sleep(100 * time.Millisecond) // let a rotation actually delete something
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no periodic backups appeared: %v", dirNames(t, bdir))
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	stop() // idempotent

	names, _ := listBackups(bdir, kindPeriodic)
	if len(names) != 2 {
		t.Fatalf("kept %d periodic backups, want 2: %v", len(names), names)
	}
	noTmpFiles(t, bdir)
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("stale temp file not removed")
	}
	for _, n := range names {
		bk, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(bdir, n))+"?mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		var name string
		if err := bk.QueryRow(`SELECT display_name FROM users WHERE id = 'u1'`).Scan(&name); err != nil || name != "Bob" {
			t.Errorf("backup %s: %q %v", n, name, err)
		}
		if v := userVersion(t, bk); v != latestVersion(migrations) {
			t.Errorf("backup %s user_version = %d", n, v)
		}
		bk.Close()
	}

	// No new backups after stop.
	time.Sleep(100 * time.Millisecond)
	after, _ := listBackups(bdir, kindPeriodic)
	if strings.Join(after, ",") != strings.Join(names, ",") {
		t.Errorf("backups changed after stop: %v -> %v", names, after)
	}
}

func startOf(name string) time.Time {
	stamp := strings.TrimPrefix(name, backupPrefix)
	t, _ := time.Parse(backupStampLayout, stamp[:strings.IndexByte(stamp, '-')])
	return t
}

func TestPeriodicBackupWaitsOutRecentBackup(t *testing.T) {
	d, dir := openBackupTestDB(t)
	bdir := filepath.Join(dir, "backups")
	if err := os.MkdirAll(bdir, 0o755); err != nil {
		t.Fatal(err)
	}
	recent := filepath.Join(bdir, fmt.Sprintf("lockin-%s-periodic.db", backupStamp(time.Now())))
	if err := os.WriteFile(recent, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	stop := d.StartPeriodicBackups(BackupConfig{Interval: time.Hour})
	time.Sleep(200 * time.Millisecond)
	stop()
	if names, _ := listBackups(bdir, kindPeriodic); len(names) != 1 {
		t.Fatalf("backup taken despite a fresh one existing: %v", names)
	}
}

func TestStopCancelsPendingBackup(t *testing.T) {
	d, _ := openBackupTestDB(t)
	stop := d.StartPeriodicBackups(BackupConfig{Interval: time.Hour})
	done := make(chan struct{})
	go func() { stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stop did not return")
	}
}

func TestDefaultBackupDir(t *testing.T) {
	if got, want := DefaultBackupDir(filepath.Join("data", "lockin.db")), filepath.Join("data", "backups"); got != want {
		t.Errorf("got %q want %q", got, want)
	}
	if got := DefaultBackupDir(":memory:"); got != "backups" {
		t.Errorf("memory: %q", got)
	}
	if got, want := DefaultBackupDir("file:data/x.db?cache=shared"), filepath.Join("data", "backups"); got != want {
		t.Errorf("file URI: got %q want %q", got, want)
	}
}
