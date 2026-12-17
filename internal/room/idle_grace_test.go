package room

import (
	"context"
	"testing"
	"time"
)

// Issue #21: a page refresh / network blip during REVEALED must not instantly drop the player
// from the vote threshold; only after DisconnectGrace does the disconnect count as idle.
func TestDisconnectGraceDuringRevealedVote(t *testing.T) {
	clk := newFakeClock()
	_, hub := openTestHub(t, Config{NowFunc: clk.Now, TickInterval: time.Hour, DisconnectGrace: 15 * time.Second, BrainOfflineAfter: time.Hour})
	a, _ := hub.Join("Ann")
	b, _ := hub.Join("Bob")
	ca, _ := hub.SubscribeSSE(a.ID)
	defer hub.UnsubscribeSSE(ca)
	cb, _ := hub.SubscribeSSE(b.ID)

	if _, err := hub.PushQuestion(sampleMCQ("Grace Q1", "dns", "Identify the UDP port and recursive resolver steps for an authoritative DNS lookup.")); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.PushQuestion(sampleMCQ("Grace Q2", "dns", "Contrast CNAME alias indirection with MX mail exchanger preference records in zone files.")); err != nil {
		t.Fatal(err)
	}
	if err := hub.SubmitAndReveal(a.ID); err != nil {
		t.Fatal(err)
	}
	if err := hub.VoteOrAdvance(a.ID, false, false); err != nil {
		t.Fatal(err)
	}

	hub.UnsubscribeSSE(cb) // Bob refreshes
	if st := hub.Snapshot(a.ID).State; st != StateRevealed {
		t.Fatalf("refresh must not instantly count as idle and auto-advance, got %s", st)
	}
	clk.Advance(5 * time.Second)
	hub.onTick()
	cb2, _ := hub.SubscribeSSE(b.ID) // back within grace
	if st := hub.Snapshot(a.ID).State; st != StateRevealed {
		t.Fatalf("expected REVEALED after reconnect within grace, got %s", st)
	}

	hub.UnsubscribeSSE(cb2) // Bob leaves for real
	clk.Advance(16 * time.Second)
	hub.onTick()
	if st := hub.Snapshot(a.ID).State; st != StateActive {
		t.Fatalf("expected auto-advance once Bob's disconnect grace expired, got %s", st)
	}
}

// Issue #21: a reconnect blip during ACTIVE must not pause the room; a real disconnect does
// after the grace window.
func TestDisconnectGraceDuringActive(t *testing.T) {
	clk := newFakeClock()
	_, hub := openTestHub(t, Config{NowFunc: clk.Now, TickInterval: time.Hour, DisconnectGrace: 15 * time.Second})
	a, _ := hub.Join("Ann")
	c, _ := hub.SubscribeSSE(a.ID)
	if _, err := hub.PushQuestion(sampleMCQ("Grace Active", "dns", "Identify the UDP port and recursive resolver steps for an authoritative DNS lookup.")); err != nil {
		t.Fatal(err)
	}
	hub.UnsubscribeSSE(c)
	if st := hub.Snapshot(a.ID).State; st != StateActive {
		t.Fatalf("blip must not pause, got %s", st)
	}
	clk.Advance(16 * time.Second)
	hub.onTick()
	if st := hub.Snapshot(a.ID).State; st != StatePaused {
		t.Fatalf("expected PAUSED after disconnect grace, got %s", st)
	}
}

// Issue #21: on a numeric/short_answer question a solo player alt-tabbing to a calculator before
// typing gets an extended grace before the room pauses; MCQs keep the immediate behavior.
func TestLongQuestionBlurGrace(t *testing.T) {
	clk := newFakeClock()
	_, hub := openTestHub(t, Config{NowFunc: clk.Now, TickInterval: time.Hour, LongQuestionGrace: 60 * time.Second})
	a, _ := hub.Join("Ann")
	c, _ := hub.SubscribeSSE(a.ID)
	defer hub.UnsubscribeSSE(c)

	if _, err := hub.PushQuestion(tcpNumericQuestion("Grace Numeric", 300)); err != nil {
		t.Fatal(err)
	}
	hub.SetPresence(a.ID, false)
	if st := hub.Snapshot(a.ID).State; st != StateActive {
		t.Fatalf("blur on a numeric question should get the extended grace, got %s", st)
	}
	clk.Advance(30 * time.Second)
	hub.onTick()
	if st := hub.Snapshot(a.ID).State; st != StateActive {
		t.Fatalf("still within grace, got %s", st)
	}
	clk.Advance(31 * time.Second)
	hub.onTick()
	if st := hub.Snapshot(a.ID).State; st != StatePaused {
		t.Fatalf("expected PAUSED after the long-question grace, got %s", st)
	}

	// Focus resumes; MCQ blur pauses immediately as before.
	hub.SetPresence(a.ID, true)
	if err := hub.SubmitAndReveal(a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.PushQuestion(sampleMCQ("Grace MCQ", "dns", "Contrast CNAME alias indirection with MX mail exchanger preference records in zone files.")); err != nil {
		t.Fatal(err)
	}
	if err := hub.VoteOrAdvance(a.ID, true, false); err != nil {
		t.Fatal(err)
	}
	if st := hub.Snapshot(a.ID).State; st != StateActive {
		t.Fatalf("expected MCQ ACTIVE, got %s", st)
	}
	hub.SetPresence(a.ID, false)
	if st := hub.Snapshot(a.ID).State; st != StatePaused {
		t.Fatalf("MCQ blur should pause immediately, got %s", st)
	}
}

// Issue #21: an external agent must not be asked for questions while the room is PAUSED.
func TestNoNeedQuestionWhilePaused(t *testing.T) {
	_, hub := openTestHub(t, Config{DisconnectGrace: -1})
	a, _ := hub.Join("Ann")
	c, _ := hub.SubscribeSSE(a.ID)
	if _, err := hub.PushQuestion(sampleMCQ("Paused Q", "dns", "Identify the UDP port and recursive resolver steps for an authoritative DNS lookup.")); err != nil {
		t.Fatal(err)
	}
	hub.UnsubscribeSSE(c)
	if st := hub.Snapshot(a.ID).State; st != StatePaused {
		t.Fatalf("expected PAUSED, got %s", st)
	}
	res, err := hub.Wait(context.Background(), 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if res.Event == "need_question" {
		t.Fatalf("need_question must be suppressed while PAUSED, got %+v", res)
	}
}
