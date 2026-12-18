package room

import (
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/db"
)

// openFileHub is like openTestHub but backed by an on-disk WAL database so commit cost is real.
func openFileHub(t *testing.T, cfg Config) (*db.DB, *Hub) {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "lockin.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	cfg.RoomID = "default"
	if _, err := database.EnsureDefaultRoom(cfg.RoomID, "Test Room", "agent", "hash_tok"); err != nil {
		t.Fatalf("EnsureDefaultRoom: %v", err)
	}
	cfg.RNG = rand.New(rand.NewPCG(42, 99))
	h, err := NewHub(database, cfg)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() {
		h.Close()
		_ = database.Close()
	})
	return database, h
}

// Issue #60: revealing with many players writes all grades in one transaction (was two fsync-ing
// commits per player, ~0.7s at 1000 players). Timing is logged, not asserted, to stay CI-stable.
func TestRevealManyPlayersSpeed(t *testing.T) {
	n := 300
	database, hub := openFileHub(t, Config{MaxPlayers: -1})
	var ids []string
	for i := 0; i < n; i++ {
		u, err := hub.Join(fmt.Sprintf("P%04d", i))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, u.ID)
	}
	if _, err := hub.PushQuestion(sampleMCQ("Perf Q", "tcp", "Which property always holds?")); err != nil {
		t.Fatal(err)
	}
	right, wrong := currentCorrectChoice(t, hub)
	for i, id := range ids[:n-1] {
		c := right
		if i%3 == 0 {
			c = wrong
		}
		if err := hub.SaveDraft(id, AnswerInput{Choice: c}); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now()
	if err := hub.SubmitAndReveal(ids[0]); err != nil {
		t.Fatal(err)
	}
	d := time.Since(start)
	t.Logf("reveal of %d submissions: %v", n-1, d)
	if st := hub.Snapshot(ids[0]).State; st != StateRevealed {
		t.Fatalf("expected REVEALED, got %s", st)
	}
	var cnt int
	if err := database.SQL().QueryRow(`SELECT COUNT(*) FROM user_skill_mastery`).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != n-1 {
		t.Fatalf("mastery rows = %d, want %d", cnt, n-1)
	}
}
