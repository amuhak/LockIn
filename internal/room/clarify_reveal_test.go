package room

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Regression for #11: Ask Why / disputes must be rejected until the question is revealed,
// otherwise the agent receives (and broadcasts) the canonical explanation mid-round.
func TestHubPostClarifyRejectedBeforeReveal(t *testing.T) {
	database, hub := openTestHub(t, Config{})

	p1, err := hub.Join("Amulya")
	if err != nil {
		t.Fatal(err)
	}
	res, err := hub.PushQuestion(sampleMCQ("Clarify Gate Q1", "dns", "Identify which transport protocol DNS uses for ordinary recursive queries."))
	if err != nil {
		t.Fatal(err)
	}
	if st := hub.Snapshot(p1.ID).State; st != StateActive {
		t.Fatalf("expected ACTIVE, got %s", st)
	}

	for _, dispute := range []bool{false, true} {
		if _, err := hub.PostClarify(p1.ID, 0, "what's the answer?", dispute); !errors.Is(err, ErrInvalidState) {
			t.Fatalf("PostClarify(dispute=%v) during ACTIVE: expected ErrInvalidState, got %v", dispute, err)
		}
		if _, err := hub.PostClarify(p1.ID, res.ID, "what's the answer?", dispute); !errors.Is(err, ErrInvalidState) {
			t.Fatalf("PostClarify(explicit qid, dispute=%v) during ACTIVE: expected ErrInvalidState, got %v", dispute, err)
		}
	}
	if msgs, _ := database.ListClarifyMessages(res.ID); len(msgs) != 0 {
		t.Fatalf("rejected clarify must not be stored, got %d messages", len(msgs))
	}
	if hub.Snapshot(p1.ID).ClarifyStreaming {
		t.Fatalf("rejected clarify must not set clarify_streaming")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if w, err := hub.Wait(ctx, 100*time.Millisecond); err == nil && w.Event == "clarify_request" {
		t.Fatalf("agent received clarify_request before reveal: %+v", w)
	}

	// Unknown question IDs are rejected too.
	if _, err := hub.PostClarify(p1.ID, res.ID+999, "why?", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("PostClarify on unknown question: expected ErrNotFound, got %v", err)
	}

	if err := hub.SubmitAndReveal(p1.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.PostClarify(p1.ID, 0, "Why UDP?", false); err != nil {
		t.Fatalf("PostClarify after reveal failed: %v", err)
	}
}
