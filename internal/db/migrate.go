package db

import (
	"database/sql"
	"fmt"
)

// execer is the subset of *sql.DB / *sql.Tx that migrations use.
type execer interface {
	QueryRow(query string, args ...any) *sql.Row
	Exec(query string, args ...any) (sql.Result, error)
}

// migration is one forward-only schema/data step. fn runs inside a transaction that also
// bumps PRAGMA user_version to version, so a failure leaves no trace.
//
// To add one: append to migrations with version = previous+1 (never edit or reorder shipped
// entries). New tables/indexes alone need no migration: add CREATE ... IF NOT EXISTS to
// schema.sql, which runs on every Open before migrations. Use a migration for ALTER TABLE,
// data fixes, or anything schema.sql cannot express. Migrations also run (from version 0) on
// brand-new databases after schema.sql, so an ALTER ... ADD COLUMN must be guarded with a
// pragma_table_info check, or the column kept out of schema.sql's CREATE TABLE.
//
// Table rebuilds (create new, copy, drop old, rename) need PRAGMA foreign_keys=OFF, which
// SQLite ignores inside a transaction. The pool has one connection, so the pattern is: turn it
// off on that connection before BEGIN, run the rebuild in the transaction, run
// PRAGMA foreign_key_check before COMMIT, and turn it back on afterwards. runMigrations does
// not do that yet; extend it when the first rebuild migration appears.
type migration struct {
	version int
	name    string
	fn      func(*sql.Tx) error
}

var migrations = []migration{
	{1, "baseline", func(tx *sql.Tx) error { return migrateBaseline(tx) }},
	{2, "rooms.owner_only_downloads", func(tx *sql.Tx) error { return migrateOwnerOnlyDownloads(tx) }},
	{3, "rooms.interview", func(tx *sql.Tx) error { return migrateInterview(tx) }},
	{4, "room_skills.stage", func(tx *sql.Tx) error { return migrateSkillStage(tx) }},
	{5, "room_skills.on_exam", func(tx *sql.Tx) error { return migrateSkillOnExam(tx) }},
	{6, "re-read sources for topics", func(tx *sql.Tx) error { return migrateRereadTopics(tx) }},
}

func latestVersion(ms []migration) int {
	if len(ms) == 0 {
		return 0
	}
	return ms[len(ms)-1].version
}

// checkMigrations verifies versions are 1..N in order.
func checkMigrations(ms []migration) error {
	for i, m := range ms {
		if m.version != i+1 {
			return fmt.Errorf("db: migration %q has version %d, want %d", m.name, m.version, i+1)
		}
	}
	return nil
}

// runMigrations applies every migration newer than from, each in its own transaction together
// with its user_version bump.
func runMigrations(sqlDB *sql.DB, ms []migration, from int) error {
	for _, m := range ms {
		if m.version <= from {
			continue
		}
		tx, err := sqlDB.Begin()
		if err != nil {
			return fmt.Errorf("db.Open: begin migration %d (%s): %w", m.version, m.name, err)
		}
		if err := m.fn(tx); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("db.Open: migration %d (%s): %w", m.version, m.name, err)
		}
		if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", m.version)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("db.Open: stamp version %d: %w", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("db.Open: commit migration %d (%s): %w", m.version, m.name, err)
		}
	}
	return nil
}

// migrateOwnerOnlyDownloads is migration 2: rooms.owner_only_downloads (default 0 = members may
// download sources, as before). Only adds the column, guarded so it is a no-op when schema.sql's
// CREATE TABLE already has it (brand-new databases).
func migrateOwnerOnlyDownloads(x execer) error {
	var n int
	if err := x.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('rooms') WHERE name = 'owner_only_downloads'`).Scan(&n); err != nil {
		return fmt.Errorf("db.Open: inspect rooms: %w", err)
	}
	if n == 0 {
		if _, err := x.Exec(`ALTER TABLE rooms ADD COLUMN owner_only_downloads INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("db.Open: add rooms.owner_only_downloads: %w", err)
		}
	}
	return nil
}

// migrateInterview is migration 3: rooms.interview (default 0 = exam practice, as before).
func migrateInterview(x execer) error {
	var n int
	if err := x.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('rooms') WHERE name = 'interview'`).Scan(&n); err != nil {
		return fmt.Errorf("db.Open: inspect rooms: %w", err)
	}
	if n == 0 {
		if _, err := x.Exec(`ALTER TABLE rooms ADD COLUMN interview INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("db.Open: add rooms.interview: %w", err)
		}
	}
	return nil
}

// migrateSkillStage is migration 4: room_skills.stage (0 = not rated yet).
func migrateSkillStage(x execer) error {
	var n int
	if err := x.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('room_skills') WHERE name = 'stage'`).Scan(&n); err != nil {
		return fmt.Errorf("db.Open: inspect room_skills: %w", err)
	}
	if n == 0 {
		if _, err := x.Exec(`ALTER TABLE room_skills ADD COLUMN stage INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("db.Open: add room_skills.stage: %w", err)
		}
	}
	return nil
}

// migrateRereadTopics is migration 6: topics used to come from the first 600 characters of each
// chunk, one per chunk. Marking the sources unfinished makes the next start read them again, which
// only ever adds topics.
func migrateRereadTopics(x execer) error {
	if _, err := x.Exec(`UPDATE sources SET index_status = ? WHERE index_status = ?`, SourceIndexProcessing, SourceIndexReady); err != nil {
		return fmt.Errorf("db.Open: queue sources for topics: %w", err)
	}
	return nil
}

// migrateSkillOnExam is migration 5: room_skills.on_exam (NULL = not compared with an exam yet).
func migrateSkillOnExam(x execer) error {
	var n int
	if err := x.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('room_skills') WHERE name = 'on_exam'`).Scan(&n); err != nil {
		return fmt.Errorf("db.Open: inspect room_skills: %w", err)
	}
	if n == 0 {
		if _, err := x.Exec(`ALTER TABLE room_skills ADD COLUMN on_exam INTEGER`); err != nil {
			return fmt.Errorf("db.Open: add room_skills.on_exam: %w", err)
		}
	}
	return nil
}

// migrateBaseline is migration 1: everything the pre-versioning migrate() did. The schema is
// CREATE IF NOT EXISTS only, so columns added after a table first shipped are added here, each
// guarded by a pragma_table_info check so it is a no-op on databases that already have them.
// Databases that predate user_version all sit at version 0 in an unknown mix of these states.
func migrateBaseline(x execer) error {
	var n int
	if err := x.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('sessions') WHERE name = 'room_scope'`).Scan(&n); err != nil {
		return fmt.Errorf("db.Open: inspect sessions: %w", err)
	}
	if n == 0 {
		if _, err := x.Exec(`ALTER TABLE sessions ADD COLUMN room_scope TEXT NOT NULL DEFAULT ''`); err != nil {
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
		if err := x.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('rooms') WHERE name = ?`, c.name).Scan(&n); err != nil {
			return fmt.Errorf("db.Open: inspect rooms: %w", err)
		}
		if n == 0 {
			if _, err := x.Exec(`ALTER TABLE rooms ADD COLUMN ` + c.name + ` ` + c.ddl); err != nil {
				return fmt.Errorf("db.Open: add rooms.%s: %w", c.name, err)
			}
		}
	}
	for _, col := range []string{"index_status", "index_error"} {
		if err := x.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('sources') WHERE name = ?`, col).Scan(&n); err != nil {
			return fmt.Errorf("db.Open: inspect sources: %w", err)
		}
		if n == 0 {
			if _, err := x.Exec(`ALTER TABLE sources ADD COLUMN ` + col + ` TEXT NOT NULL DEFAULT ''`); err != nil {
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
		if err := x.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('sources') WHERE name = ?`, c.name).Scan(&n); err != nil {
			return fmt.Errorf("db.Open: inspect sources: %w", err)
		}
		if n == 0 {
			if _, err := x.Exec(`ALTER TABLE sources ADD COLUMN ` + c.name + ` ` + c.ddl); err != nil {
				return fmt.Errorf("db.Open: add sources.%s: %w", c.name, err)
			}
		}
	}
	if err := x.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('vision_cache') WHERE name = 'source_id'`).Scan(&n); err != nil {
		return fmt.Errorf("db.Open: inspect vision_cache: %w", err)
	}
	if n == 0 {
		if _, err := x.Exec(`ALTER TABLE vision_cache ADD COLUMN source_id TEXT NOT NULL DEFAULT ''`); err != nil {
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
		if _, err := x.Exec(q); err != nil {
			return fmt.Errorf("db.Open: drop placeholder skill: %w", err)
		}
	}
	return nil
}
