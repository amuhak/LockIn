package room

import (
	"github.com/amuhak/lockin/internal/db"
	"errors"
	"fmt"
	"testing"
)

// Issue #35: per-room member cap; existing members can always rejoin.
func TestMaxPlayersCap(t *testing.T) {
	_, hub := openTestHub(t, Config{MaxPlayers: 3, TrustNames: true})
	for i := 0; i < 3; i++ {
		if _, err := hub.Join(fmt.Sprintf("P%d", i)); err != nil {
			t.Fatalf("join %d: %v", i, err)
		}
	}
	if _, err := hub.Join("Overflow"); !errors.Is(err, ErrRoomFull) {
		t.Fatalf("4th join: expected ErrRoomFull, got %v", err)
	}
	// Rejoining an existing member (trust-names lookup) is exempt from the cap.
	u, err := hub.Join("P1")
	if err != nil {
		t.Fatalf("rejoin of existing member rejected: %v", err)
	}
	if _, err := hub.JoinAccount(&db.User{ID: u.ID, DisplayName: u.DisplayName}, ""); err != nil {
		t.Fatalf("JoinAccount of existing member rejected: %v", err)
	}
	if n := len(hub.Snapshot("").Players); n != 3 {
		t.Fatalf("expected 3 players, got %d", n)
	}
}

func TestMaxPlayersDefaultAndUnlimited(t *testing.T) {
	_, def := openTestHub(t, Config{})
	if def.cfg.MaxPlayers != 100 {
		t.Fatalf("default MaxPlayers = %d, want 100", def.cfg.MaxPlayers)
	}
	_, unl := openTestHub(t, Config{MaxPlayers: -1})
	for i := 0; i < 150; i++ {
		if _, err := unl.Join(fmt.Sprintf("P%d", i)); err != nil {
			t.Fatalf("unlimited room rejected join %d: %v", i, err)
		}
	}
}
