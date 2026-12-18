package main

import (
	"path/filepath"
	"testing"

	"github.com/amuhak/lockin/internal/auth"
	"github.com/amuhak/lockin/internal/db"
)

func openTokenTestDB(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "tok.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func settingsCount(t *testing.T, d *db.DB) int {
	t.Helper()
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM settings WHERE key LIKE 'room\_token\_%' ESCAPE '\'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A fresh token is shown once, never persisted raw; a restart reuses the stored hash.
func TestResolveRoomTokenStoresOnlyHash(t *testing.T) {
	d := openTokenTestDB(t)
	raw, hash, err := resolveRoomToken(d, "default", "")
	if err != nil || raw == "" || hash != auth.HashToken(raw) {
		t.Fatalf("first run: raw=%q hash=%q err=%v", raw, hash, err)
	}
	if _, err := d.EnsureDefaultRoom("default", "T", "agent", hash); err != nil {
		t.Fatal(err)
	}
	if n := settingsCount(t, d); n != 0 {
		t.Fatalf("raw token persisted in settings (%d rows)", n)
	}
	raw2, hash2, err := resolveRoomToken(d, "default", "")
	if err != nil || raw2 != "" || hash2 != hash {
		t.Fatalf("restart: want hidden token and same hash, got raw=%q hash=%q err=%v", raw2, hash2, err)
	}
}

// An existing plaintext row keeps working (same hash), is shown one last time, then scrubbed.
func TestLegacyPlaintextRoomTokenMigrated(t *testing.T) {
	d := openTokenTestDB(t)
	legacy, legacyHash, _ := auth.GenerateRoomToken()
	if _, err := d.SQL().Exec(`INSERT INTO settings (key, value) VALUES ('room_token_default', ?), ('room_token_other-room', 'gr_live_x')`, legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := d.EnsureDefaultRoom("default", "T", "agent", legacyHash); err != nil {
		t.Fatal(err)
	}
	raw, hash, err := resolveRoomToken(d, "default", "")
	if err != nil || raw != legacy || hash != legacyHash {
		t.Fatalf("legacy token must keep working: raw=%q hash=%q err=%v", raw, hash, err)
	}
	if err := scrubLegacyRoomTokens(d); err != nil {
		t.Fatal(err)
	}
	if n := settingsCount(t, d); n != 0 {
		t.Fatalf("plaintext rows left after scrub: %d", n)
	}
	raw, hash, err = resolveRoomToken(d, "default", "")
	if err != nil || raw != "" || hash != legacyHash {
		t.Fatalf("after scrub the stored hash must still authenticate: raw=%q hash=%q err=%v", raw, hash, err)
	}
}

func TestResolveRoomTokenOverrideNotPersisted(t *testing.T) {
	d := openTokenTestDB(t)
	raw, hash, err := resolveRoomToken(d, "default", "gr_live_custom")
	if err != nil || raw != "gr_live_custom" || hash != auth.HashToken("gr_live_custom") {
		t.Fatalf("override: %q %q %v", raw, hash, err)
	}
	if n := settingsCount(t, d); n != 0 {
		t.Fatalf("override persisted raw: %d", n)
	}
}
