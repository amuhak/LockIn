package room

import (
	"errors"
	"testing"

	"github.com/amuhak/lockin/internal/db"
)

func masteryAttempts(t *testing.T, database *db.DB, userID, skill string) int {
	t.Helper()
	rows, err := database.ListRoomMastery("default")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.UserID == userID && r.SkillKey == skill {
			return r.Attempts
		}
	}
	return 0
}

// Regression for #12: self-grade only applies to ungraded short_answer submissions, once,
// and late agent grades must not override a self-grade.
func TestHubSelfGradeOnlyOnceOnUngradedShortAnswer(t *testing.T) {
	database, hub := openTestHub(t, Config{})
	p1, err := hub.Join("Amulya")
	if err != nil {
		t.Fatal(err)
	}

	// Deterministically graded numeric question: wrong answer scores 0 and cannot be self-graded up.
	numRes, err := hub.PushQuestion(tcpNumericQuestion("Self Grade Numeric", 60))
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.LockIn(p1.ID, AnswerInput{Value: "1"}); err != nil {
		t.Fatal(err)
	}
	snap := hub.Snapshot(p1.ID)
	if snap.State != StateRevealed || snap.MySubmission == nil || snap.MySubmission.Score == nil || *snap.MySubmission.Score != 0 {
		t.Fatalf("expected revealed numeric miss with score 0, got state=%s sub=%+v", snap.State, snap.MySubmission)
	}
	for i := 0; i < 3; i++ {
		if err := hub.SubmitSelfGrade(p1.ID, numRes.ID, 1.0); !errors.Is(err, ErrInvalidState) {
			t.Fatalf("self-grade on numeric question: expected ErrInvalidState, got %v", err)
		}
	}
	if sc := hub.Snapshot(p1.ID).MySubmission.Score; sc == nil || *sc != 0 {
		t.Fatalf("numeric score was overwritten by self-grade: %v", sc)
	}
	if got := masteryAttempts(t, database, p1.ID, "tcp_rtt"); got != 1 {
		t.Fatalf("expected 1 mastery attempt for tcp_rtt, got %d", got)
	}

	// Self-graded short_answer: first self-grade succeeds, repeats are rejected.
	saRes, err := hub.PushQuestion(sampleShortAnswer("Self Grade Once", "tcp_aimd", "self", "Contrast additive increase and multiplicative decrease effects on the fairness gap."))
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.VoteOrAdvance(p1.ID, true, false); err != nil {
		t.Fatal(err)
	}
	if err := hub.LockIn(p1.ID, AnswerInput{Text: "AI keeps the gap, MD halves it."}); err != nil {
		t.Fatal(err)
	}
	if snap := hub.Snapshot(p1.ID); snap.State != StateRevealed || !snap.SelfGradeRequired {
		t.Fatalf("expected REVEALED awaiting self-grade, got state=%s required=%v", snap.State, snap.SelfGradeRequired)
	}
	if err := hub.SubmitSelfGrade(p1.ID, saRes.ID, 0.5); err != nil {
		t.Fatalf("first self-grade failed: %v", err)
	}
	for i := 0; i < 4; i++ {
		if err := hub.SubmitSelfGrade(p1.ID, saRes.ID, 1.0); !errors.Is(err, ErrInvalidState) {
			t.Fatalf("repeat self-grade %d: expected ErrInvalidState, got %v", i, err)
		}
	}
	if got := masteryAttempts(t, database, p1.ID, "tcp_aimd"); got != 1 {
		t.Fatalf("expected 1 mastery attempt for tcp_aimd after repeated self-grades, got %d", got)
	}

	// A late agent grade after the self-grade is ignored (no overwrite, no extra mastery step).
	if err := hub.SubmitGrades(saRes.ID, []GradeSubmissionInput{{UserID: p1.ID, Score: 1.0, Feedback: "late"}}); err != nil {
		t.Fatalf("late SubmitGrades: %v", err)
	}
	sub := hub.Snapshot(p1.ID).MySubmission
	if sub == nil || sub.Score == nil || *sub.Score != 0.5 || sub.Feedback != selfGradedFeedback {
		t.Fatalf("late agent grade overrode self-grade: %+v", sub)
	}
	if got := masteryAttempts(t, database, p1.ID, "tcp_aimd"); got != 1 {
		t.Fatalf("late agent grade double-counted mastery: attempts=%d", got)
	}
}
