package room

import (
	"github.com/amuhak/lockin/internal/db"
	"errors"
	"strings"
	"testing"
)

// Issue #47: new anonymous members cannot reuse a current member's display name; trusted-name
// rejoin and account rejoin of the same member are unaffected.
func TestJoinRejectsDuplicateDisplayName(t *testing.T) {
	_, hub := openTestHub(t, Config{})
	a, err := hub.Join("Alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hub.Join(" alice "); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("duplicate name: want ErrNameTaken, got %v", err)
	}
	if n := len(hub.Snapshot("").Players); n != 1 {
		t.Fatalf("expected 1 member, got %d", n)
	}
	// Same member rejoins through the account/cookie path.
	if _, err := hub.JoinAccount(&db.User{ID: a.ID, DisplayName: a.DisplayName}, ""); err != nil {
		t.Fatalf("rejoin existing member: %v", err)
	}

	_, trust := openTestHub(t, Config{TrustNames: true})
	if _, err := trust.Join("Alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := trust.Join("Alice"); err != nil {
		t.Fatalf("trust-names rejoin must still work: %v", err)
	}
}

func TestRoomFullMessagePluralizes(t *testing.T) {
	_, hub := openTestHub(t, Config{MaxPlayers: 1})
	if _, err := hub.Join("Solo"); err != nil {
		t.Fatal(err)
	}
	_, err := hub.Join("Late")
	if !errors.Is(err, ErrRoomFull) || strings.Contains(err.Error(), "1 players") {
		t.Fatalf("want ErrRoomFull without \"1 players\", got %v", err)
	}
}
