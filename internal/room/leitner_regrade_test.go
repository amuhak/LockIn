package room

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/amuhak/lockin/internal/db"
)

func currentCorrectChoice(t *testing.T, h *Hub) (right, wrong string) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.currentPay == nil || len(h.currentPay.Correct) != 1 {
		t.Fatalf("expected an active single-choice question, got %+v", h.currentPay)
	}
	right = h.currentPay.Correct[0]
	for _, o := range h.currentPay.Options {
		if o.ID != right {
			return right, o.ID
		}
	}
	t.Fatal("no wrong option found")
	return "", ""
}

func reviewBox(t *testing.T, database *db.DB, qID int64) int {
	t.Helper()
	row, box, err := database.GetNextDueReviewQuestion("default", 1<<40)
	if err != nil {
		t.Fatalf("GetNextDueReviewQuestion: %v", err)
	}
	if row == nil {
		return 0
	}
	if row.ID != qID {
		t.Fatalf("unexpected scheduled question %d (want %d)", row.ID, qID)
	}
	return box
}

// Issue #17: a replay answered by several players must move the Leitner box once per reveal
// (aggregate result), not once per submission, and the result must not depend on order.
func TestLeitnerScheduleUpdatesOncePerReveal(t *testing.T) {
	database, hub := openTestHub(t, Config{})
	var ids []string
	for _, n := range []string{"Ann", "Bob", "Cat"} {
		u, err := hub.Join(n)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, u.ID)
	}

	res, err := hub.PushQuestion(sampleMCQ("Leitner Q", "tcp", "Which property always holds?"))
	if err != nil {
		t.Fatal(err)
	}
	right, wrong := currentCorrectChoice(t, hub)
	_ = hub.LockIn(ids[0], AnswerInput{Choice: wrong})
	_ = hub.LockIn(ids[1], AnswerInput{Choice: right})
	_ = hub.LockIn(ids[2], AnswerInput{Choice: right})
	if st := hub.Snapshot(ids[0]).State; st != StateRevealed {
		t.Fatalf("expected REVEALED, got %s", st)
	}
	if box := reviewBox(t, database, res.ID); box != 1 {
		t.Fatalf("missed question should be enrolled in box 1, got %d", box)
	}

	replay := func(answers [3]bool) {
		t.Helper()
		// Make the item due now, keeping its current box.
		if _, err := database.SQL().Exec(`UPDATE review_schedule SET due_after_seq = -100 WHERE question_id = ?`, res.ID); err != nil {
			t.Fatal(err)
		}
		if err := hub.VoteOrAdvance("", false, true); err != nil {
			t.Fatalf("spaced replay: %v", err)
		}
		r, w := currentCorrectChoice(t, hub)
		for i, ok := range answers {
			c := w
			if ok {
				c = r
			}
			if err := hub.LockIn(ids[i], AnswerInput{Choice: c}); err != nil {
				t.Fatalf("LockIn: %v", err)
			}
		}
		if st := hub.Snapshot(ids[0]).State; st != StateRevealed {
			t.Fatalf("expected replay REVEALED, got %s", st)
		}
	}

	replay([3]bool{true, true, true})
	if box := reviewBox(t, database, res.ID); box != 2 {
		t.Fatalf("all-correct replay by 3 players should promote exactly one box (1->2), got box %d", box)
	}

	// Mixed result, miss submitted first: must reset to box 1 regardless of submission order.
	replay([3]bool{false, true, true})
	if box := reviewBox(t, database, res.ID); box != 1 {
		t.Fatalf("replay with any miss should reset to box 1, got box %d", box)
	}
}

// Issue #17: a regrade must replace the original attempt in mastery (not stack a second EMA
// step), move the attempt when the skill changes, and undo the review enrollment created by a
// miss that the regrade turned into a correct answer.
func TestRegradeCorrectsMasteryAndScheduleInsteadOfDoubleCounting(t *testing.T) {
	database, hub := openTestHub(t, Config{})
	p1, _ := hub.Join("Ann")

	q := map[string]any{
		"title": "BGP Attr", "skill": "bgp", "difficulty": 2, "type": "single", "timer_sec": 60,
		"prompt":  "Which BGP attribute is evaluated first in outbound route selection?",
		"options": []map[string]string{{"id": "A", "text": "AS_PATH length"}, {"id": "B", "text": "LOCAL_PREF value"}, {"id": "C", "text": "MED metric"}},
		"correct": []string{"A"}, "shuffle": false, "explanation": "Wrong key.",
	}
	raw, _ := json.Marshal(q)
	res, err := hub.PushQuestion(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.LockIn(p1.ID, AnswerInput{Choice: "B"}); err != nil {
		t.Fatal(err)
	}
	if box := reviewBox(t, database, res.ID); box != 1 {
		t.Fatalf("expected miss enrolled in box 1, got %d", box)
	}

	q["correct"] = []string{"B"}
	q["skill"] = "bgp_policy"
	q["explanation"] = "LOCAL_PREF is evaluated before AS_PATH."
	patched, _ := json.Marshal(q)
	if _, err := hub.RegradeQuestion(res.ID, patched, "key fix", "host"); err != nil {
		t.Fatalf("RegradeQuestion: %v", err)
	}

	rows, _ := database.ListRoomMastery("default")
	var got *db.MasteryRow
	for i := range rows {
		if rows[i].UserID != p1.ID {
			continue
		}
		if rows[i].SkillKey == "bgp" {
			t.Fatalf("old skill must not keep the regraded attempt: %+v", rows[i])
		}
		if rows[i].SkillKey == "bgp_policy" {
			got = &rows[i]
		}
	}
	if got == nil {
		t.Fatalf("expected mastery row for new skill, got %+v", rows)
	}
	if got.Attempts != 1 || math.Abs(got.Mastery-0.475) > 1e-9 {
		t.Fatalf("expected one attempt at mastery 0.475, got attempts=%d mastery=%f", got.Attempts, got.Mastery)
	}
	if box := reviewBox(t, database, res.ID); box != 0 {
		t.Fatalf("regrade to all-correct should remove the fresh box-1 enrollment, got box %d", box)
	}

	// Regrading again with the same key must be a no-op for mastery (idempotent).
	if _, err := hub.RegradeQuestion(res.ID, patched, "again", "host"); err != nil {
		t.Fatal(err)
	}
	rows, _ = database.ListRoomMastery("default")
	for _, r := range rows {
		if r.UserID == p1.ID && r.SkillKey == "bgp_policy" && r.Attempts != 1 {
			t.Fatalf("repeated regrade double-counted attempts: %+v", r)
		}
	}
}
