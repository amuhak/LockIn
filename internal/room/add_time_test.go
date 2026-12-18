package room

import (
	"errors"
	"testing"
)

func TestAddTimeExtendsAndCaps(t *testing.T) {
	d, hub := openTestHub(t, Config{})
	u, err := d.CreateAccountUser("addtime", "Adder", "hash")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hub.AddMemberAbsent(u, "host"); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.AddTime(u.ID, 30); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("no question yet: want ErrInvalidState, got %v", err)
	}
	if _, err := hub.PushQuestion(sampleMCQ("Add Time", "timer", "Which property holds under steady state conditions in this model?")); err != nil {
		t.Fatal(err)
	}
	c, _ := hub.SubscribeSSE(u.ID)
	defer hub.UnsubscribeSSE(c)
	before := *hub.Snapshot(u.ID).TimerRemaining

	rem, err := hub.AddTime(u.ID, 30)
	if err != nil || rem != before+30 || *hub.Snapshot(u.ID).TimerRemaining != before+30 {
		t.Fatalf("AddTime: rem=%d err=%v, want %d", rem, err, before+30)
	}
	if _, err := hub.AddTime(u.ID, 0); !errors.Is(err, ErrBadInput) {
		t.Fatalf("0 seconds: want ErrBadInput, got %v", err)
	}
	for i := 0; i < 40; i++ {
		_, _ = hub.AddTime(u.ID, 30)
	}
	if got := *hub.Snapshot(u.ID).TimerRemaining; got != MaxTimerRemaining {
		t.Fatalf("cap: rem=%d, want %d", got, MaxTimerRemaining)
	}
	if _, err := hub.AddTime(u.ID, 30); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("at cap: want ErrInvalidState, got %v", err)
	}
}
