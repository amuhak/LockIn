package room

import (
	"testing"
)

func countBufferedReplays(t *testing.T, h *Hub, sourceID int64) int {
	t.Helper()
	rows, err := h.db.ListQuestionsByStatus("default", "buffered")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range rows {
		if r.IsSpacedReplay && r.SourceQuestionID != nil && *r.SourceQuestionID == sourceID {
			n++
		}
	}
	return n
}

// Issue #19: the engine's spaced-replay fallback must only enqueue: never yank a REVEALED room
// off its explanation, and never stack duplicate buffered replays of the same item.
func TestSpacedReplayFallbackOnlyEnqueuesOnce(t *testing.T) {
	database, hub := openTestHub(t, Config{})
	p1, _ := hub.Join("Ann")
	res, err := hub.PushQuestion(sampleMCQ("Replay Seed", "tcp", "Which property always holds?"))
	if err != nil {
		t.Fatal(err)
	}
	_, wrong := currentCorrectChoice(t, hub)
	if err := hub.LockIn(p1.ID, AnswerInput{Choice: wrong}); err != nil {
		t.Fatal(err)
	}
	if err := database.UpsertReviewSchedule("default", res.ID, -100); err != nil {
		t.Fatal(err)
	}

	// REVEALED with an Ask Why outstanding: fallback must not activate anything.
	if _, err := hub.PostClarify(p1.ID, 0, "Why not B?", false); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := hub.EnqueueSpacedReplayFallback(); err != nil {
			t.Fatalf("fallback %d: %v", i, err)
		}
	}
	snap := hub.Snapshot(p1.ID)
	if qid := snapshotQuestionID(snap); snap.State != StateRevealed || qid == nil || *qid != res.ID {
		t.Fatalf("fallback must not leave REVEALED, got %s", snap.State)
	}
	if n := countBufferedReplays(t, hub, res.ID); n != 1 {
		t.Fatalf("expected exactly 1 buffered replay after repeated fallbacks, got %d", n)
	}

	// Explicit Replay button from REVEALED reuses the buffered replay instead of inserting another.
	if err := hub.VoteOrAdvance(p1.ID, false, true); err != nil {
		t.Fatal(err)
	}
	if st := hub.Snapshot(p1.ID).State; st != StateActive {
		t.Fatalf("Replay button should activate the replay, got %s", st)
	}
	if n := countBufferedReplays(t, hub, res.ID); n != 0 {
		t.Fatalf("buffered replay should have been activated, %d left", n)
	}

	// While that replay is ACTIVE (schedule still due until its reveal), fallbacks add nothing.
	for i := 0; i < 2; i++ {
		if err := hub.EnqueueSpacedReplayFallback(); err != nil {
			t.Fatal(err)
		}
	}
	if n := countBufferedReplays(t, hub, res.ID); n != 0 {
		t.Fatalf("fallback duplicated the replay being answered: %d buffered", n)
	}
}
