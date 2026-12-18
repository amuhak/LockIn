package room

import (
	"testing"
)

// A room's owner is registered at creation but not present. Q1 must sit PAUSED with its full
// timer until someone actually connects, then run.
func TestQ1WaitsForFirstPresentPlayer(t *testing.T) {
	d, hub := openTestHub(t, Config{})
	owner, err := d.CreateAccountUser("ownerq1", "Owner", "hash")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hub.AddMemberAbsent(owner, "host"); err != nil {
		t.Fatal(err)
	}
	if !hub.HasPlayer(owner.ID) {
		t.Fatal("owner must be a member")
	}

	_, err = hub.PushQuestion(sampleMCQ("Absent Owner", "waits", "Which property holds under steady state conditions in this model?"))
	if err != nil {
		t.Fatal(err)
	}
	snap := hub.Snapshot(owner.ID)
	if snap.State != StatePaused || snap.Question == nil {
		t.Fatalf("Q1 with nobody present: state=%s, want PAUSED with Q1 issued", snap.State)
	}
	full := *snap.TimerRemaining
	for i := 0; i < 300; i++ {
		hub.onTick()
	}
	snap = hub.Snapshot(owner.ID)
	if snap.State != StatePaused || *snap.TimerRemaining != full {
		t.Fatalf("timer ran with nobody present: state=%s rem=%d want PAUSED rem=%d", snap.State, *snap.TimerRemaining, full)
	}

	// The owner opens the room (SSE stream): Q1 goes ACTIVE and the clock runs.
	c, _ := hub.SubscribeSSE(owner.ID)
	defer hub.UnsubscribeSSE(c)
	if st := hub.Snapshot(owner.ID).State; st != StateActive {
		t.Fatalf("after owner connects: state=%s, want ACTIVE", st)
	}
	hub.onTick()
	if rem := *hub.Snapshot(owner.ID).TimerRemaining; rem >= full {
		t.Fatalf("timer should run once present: rem=%d full=%d", rem, full)
	}
}
