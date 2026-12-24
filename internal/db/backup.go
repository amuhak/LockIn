package db

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	kindPeriodic   = "periodic"
	kindPreMigrate = "pre-migrate"

	// DefaultBackupKeep is how many periodic backups are retained.
	DefaultBackupKeep = 7
	// preMigrateKeep is how many pre-migration backups are retained, separately from periodic ones.
	preMigrateKeep = 3

	backupStampLayout = "20060102T150405.000Z"
	backupPrefix      = "lockin-"
	backupSuffix      = ".db"
	backupTmpSuffix   = ".tmp"
)

// DefaultBackupDir is <dir of the db file>/backups ("backups" for in-memory/unknown paths).
func DefaultBackupDir(dbPath string) string {
	if fp := dbFilePath(dbPath); fp != "" {
		return filepath.Join(filepath.Dir(fp), "backups")
	}
	return "backups"
}

func backupStamp(t time.Time) string { return t.UTC().Format(backupStampLayout) }

// vacuumInto writes a consistent copy of the database to dir/name. The copy goes to a hidden
// ".tmp" file first and is renamed only after VACUUM INTO succeeds, so a partial file never
// looks like a backup. It runs on the single pooled connection and therefore blocks every
// other query until it finishes.
func vacuumInto(ctx context.Context, sqlDB *sql.DB, dir, name string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create backup dir: %w", err)
	}
	final := filepath.Join(dir, name)
	tmp := filepath.Join(dir, "."+name+backupTmpSuffix)
	_ = os.Remove(tmp)
	if _, err := sqlDB.ExecContext(ctx, "VACUUM INTO ?", tmp); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("VACUUM INTO: %w", err)
	}
	if err := os.Rename(tmp, final); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("finalize backup: %w", err)
	}
	return final, nil
}

// listBackups returns backup file names of one kind, newest first (names embed a sortable UTC stamp).
func listBackups(dir, kind string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	suffix := "-" + kind + backupSuffix
	var names []string
	for _, e := range entries {
		n := e.Name()
		if !e.IsDir() && strings.HasPrefix(n, backupPrefix) && strings.HasSuffix(n, suffix) {
			names = append(names, n)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	return names, nil
}

// rotateBackups deletes all but the newest keep backups of a kind. keep < 1 deletes nothing.
func rotateBackups(dir, kind string, keep int) error {
	if keep < 1 {
		return nil
	}
	names, err := listBackups(dir, kind)
	if err != nil {
		return err
	}
	var firstErr error
	for i := keep; i < len(names); i++ {
		if err := os.Remove(filepath.Join(dir, names[i])); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// removeStaleTmp deletes leftovers of a backup interrupted by a crash.
func removeStaleTmp(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		n := e.Name()
		if strings.HasPrefix(n, "."+backupPrefix) && strings.HasSuffix(n, backupTmpSuffix) {
			_ = os.Remove(filepath.Join(dir, n))
		}
	}
}

// newestPeriodic returns the timestamp of the newest periodic backup, if any.
func newestPeriodic(dir string) (time.Time, bool) {
	names, _ := listBackups(dir, kindPeriodic)
	for _, n := range names {
		stamp := strings.TrimPrefix(n, backupPrefix)
		if i := strings.IndexByte(stamp, '-'); i > 0 {
			if t, err := time.Parse(backupStampLayout, stamp[:i]); err == nil {
				return t, true
			}
		}
	}
	return time.Time{}, false
}

// BackupConfig configures periodic backups.
type BackupConfig struct {
	Dir      string                           // default DefaultBackupDir(db path)
	Interval time.Duration                    // <= 0 disables
	Keep     int                              // newest periodic backups retained; <= 0 means DefaultBackupKeep
	Logf     func(format string, args ...any) // optional
}

// StartPeriodicBackups runs VACUUM INTO every cfg.Interval in a goroutine and returns a stop
// function that cancels any in-flight backup and waits for the goroutine to exit. The first
// backup is due one interval after the newest existing periodic backup (so frequent restarts
// do not skip backups), or shortly after start if there is none. It is a no-op for in-memory
// databases or a non-positive interval.
func (d *DB) StartPeriodicBackups(cfg BackupConfig) (stop func()) {
	if d == nil || cfg.Interval <= 0 || dbFilePath(d.path) == "" {
		return func() {}
	}
	if cfg.Dir == "" {
		cfg.Dir = DefaultBackupDir(d.path)
	}
	if cfg.Keep <= 0 {
		cfg.Keep = DefaultBackupKeep
	}
	logf := cfg.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		removeStaleTmp(cfg.Dir)

		wait := min(cfg.Interval, 10*time.Second)
		if last, ok := newestPeriodic(cfg.Dir); ok {
			wait = max(time.Until(last.Add(cfg.Interval)), 0)
		}
		timer := time.NewTimer(wait)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			start := time.Now()
			name := fmt.Sprintf("%s%s-%s%s", backupPrefix, backupStamp(start), kindPeriodic, backupSuffix)
			path, err := vacuumInto(ctx, d.sql, cfg.Dir, name)
			switch {
			case err != nil && ctx.Err() != nil:
				return
			case err != nil:
				logf("backup failed: %v", err)
			default: // also when stopped just now: the new file still pushes out the oldest
				var size int64
				if fi, statErr := os.Stat(path); statErr == nil {
					size = fi.Size()
				}
				logf("backup written: %s (%d bytes, %s)", path, size, time.Since(start).Round(time.Millisecond))
				if err := rotateBackups(cfg.Dir, kindPeriodic, cfg.Keep); err != nil {
					logf("backup rotation: %v", err)
				}
			}
			timer.Reset(cfg.Interval)
		}
	}()

	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
}
