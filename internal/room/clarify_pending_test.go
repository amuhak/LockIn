package room

import (
	"context"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Unix(1_800_000_000, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// revealedWithPendingClarify joins players, reveals Q1 (Q2 buffered), posts an Ask Why from the
// first player and has every player vote next.
func revealedWithPendingClarify(t *testing.T, cfg Config, names ...string) (*Hub, []string) {
	t.Helper()
	cfg.TickInterval = time.Hour // tests drive onTick manually
	_, hub := openTestHub(t, cfg)
	var ids []string
	for _, n := range names {
		u, err := hub.Join(n)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, u.ID)
	}
	prompts := map[string]string{
		"Clarify Q1": "Identify the UDP port and recursive resolver steps for an authoritative DNS lookup.",
		"Clarify Q2": "Contrast CNAME alias indirection with MX mail exchanger preference records in zone files.",
	}
	for _, title := range []string{"Clarify Q1", "Clarify Q2"} {
		if _, err := hub.PushQuestion(sampleMCQ(title, "dns", prompts[title])); err != nil {
			t.Fatal(err)
		}
	}
	if err := hub.SubmitAndReveal(ids[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.PostClarify(ids[0], 0, "Why UDP?", false); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if err := hub.VoteOrAdvance(id, false, false); err != nil {
			t.Fatal(err)
		}
	}
	if st := hub.Snapshot(ids[0]).State; st != StateRevealed {
		t.Fatalf("pending Ask Why with brain online should hold REVEALED, got %s", st)
	}
	return hub, ids
}

// Issue #18: an unanswered Ask Why must stop blocking vote-to-next after ClarifyTimeout.
func TestClarifyPendingTimesOut(t *testing.T) {
	clk := newFakeClock()
	hub, ids := revealedWithPendingClarify(t, Config{NowFunc: clk.Now, ClarifyTimeout: 60 * time.Second, BrainOfflineAfter: time.Hour}, "Ann")

	clk.Advance(59 * time.Second)
	hub.onTick()
	if st := hub.Snapshot(ids[0]).State; st != StateRevealed {
		t.Fatalf("advanced before clarify timeout: %s", st)
	}
	clk.Advance(2 * time.Second)
	hub.onTick()
	if st := hub.Snapshot(ids[0]).State; st != StateActive {
		t.Fatalf("expected auto-advance after clarify timeout, got %s", st)
	}
}

// Issue #18: with the brain offline nobody will answer, so Ask Why must not block.
func TestClarifyPendingIgnoredWhenBrainOffline(t *testing.T) {
	clk := newFakeClock()
	hub, ids := revealedWithPendingClarify(t, Config{NowFunc: clk.Now, ClarifyTimeout: time.Hour, BrainOfflineAfter: 10 * time.Second}, "Ann")

	clk.Advance(11 * time.Second)
	hub.onTick()
	snap := hub.Snapshot(ids[0])
	if snap.State != StateActive {
		t.Fatalf("expected auto-advance once the brain went offline, got %s", snap.State)
	}
}

// Issue #18: one reply must only clear the requests the brain was shown; an Ask Why posted
// after the brain picked up the first one keeps blocking and is re-offered on /wait.
func TestClarifyReplyClearsOnlyAnsweredRequests(t *testing.T) {
	clk := newFakeClock()
	hub, ids := revealedWithPendingClarify(t, Config{NowFunc: clk.Now, BrainOfflineAfter: time.Hour}, "Ann", "Bob")

	ctx := context.Background()
	first, err := hub.Wait(ctx, time.Second)
	if err != nil || first.Event != "clarify_request" {
		t.Fatalf("expected clarify_request, got %+v (%v)", first, err)
	}
	second, err := hub.PostClarify(ids[1], 0, "And why not TCP?", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hub.PostAgentReply(0, "LOCKIN AI", "UDP: single round trip."); err != nil {
		t.Fatal(err)
	}
	snap := hub.Snapshot(ids[0])
	if snap.State != StateRevealed || !snap.ClarifyStreaming {
		t.Fatalf("second Ask Why still pending: want REVEALED+streaming, got %s streaming=%v", snap.State, snap.ClarifyStreaming)
	}

	again, err := hub.Wait(ctx, time.Second)
	if err != nil || again.Event != "clarify_request" || again.Clarify == nil || again.Clarify.MessageID != second.ID {
		t.Fatalf("expected the unanswered Ask Why %d to be re-offered, got %+v (%v)", second.ID, again, err)
	}
	if _, err := hub.PostAgentReply(0, "LOCKIN AI", "TCP handshake costs an extra RTT."); err != nil {
		t.Fatal(err)
	}
	if st := hub.Snapshot(ids[0]).State; st != StateActive {
		t.Fatalf("expected auto-advance once all Ask Why requests were answered, got %s", st)
	}
}
