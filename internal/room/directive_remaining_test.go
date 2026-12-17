package room

import (
	"errors"
	"testing"
)

// Issue #25: directive `remaining: N` must be a sane positive count.
func TestAddDirectiveValidatesRemaining(t *testing.T) {
	_, hub := openTestHub(t, Config{})
	u, _ := hub.Join("Ann")
	for _, n := range []int{0, -3, maxDirectiveRemaining + 1, 1 << 30} {
		n := n
		if _, err := hub.AddDirective(u.ID, "focus on TCP", &n); !errors.Is(err, ErrBadInput) {
			t.Fatalf("remaining=%d: expected ErrBadInput, got %v", n, err)
		}
	}
	for _, n := range []int{1, maxDirectiveRemaining} {
		n := n
		if _, err := hub.AddDirective(u.ID, "focus on TCP", &n); err != nil {
			t.Fatalf("remaining=%d: unexpected error %v", n, err)
		}
	}
	if _, err := hub.AddDirective(u.ID, "pinned directive", nil); err != nil {
		t.Fatalf("pinned directive: %v", err)
	}
}
