package room

import (
	"math"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/db"
)

// gradedMastery runs one short-answer question for a fresh hub, applies the given SubmitGrades
// calls in order, and returns the resulting mastery row.
func gradedMastery(t *testing.T, calls ...[]GradeSubmissionInput) db.MasteryRow {
	t.Helper()
	database, hub := openTestHub(t, Config{GradingTimeout: 5 * time.Second})
	p, err := hub.Join("Ann")
	if err != nil {
		t.Fatal(err)
	}
	res, err := hub.PushQuestion(sampleShortAnswer("Idem Q", "tcp_idem", "ai", ""))
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.LockIn(p.ID, AnswerInput{Text: "some answer"}); err != nil {
		t.Fatal(err)
	}
	// The sole player locking in reveals immediately (-> GRADING for AI-graded short answers).
	for _, grades := range calls {
		for i := range grades {
			grades[i].UserID = p.ID
		}
		if err := hub.SubmitGrades(res.ID, grades); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := database.ListRoomMastery("default")
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListRoomMastery = (%+v, %v), want 1 row", rows, err)
	}
	return rows[0]
}

func sameMastery(t *testing.T, label string, got, want db.MasteryRow) {
	t.Helper()
	if math.Abs(got.Mastery-want.Mastery) > 1e-12 || got.Attempts != want.Attempts ||
		got.Difficulty != want.Difficulty || got.ConsecHigh != want.ConsecHigh || got.ConsecLow != want.ConsecLow {
		t.Fatalf("%s: got %+v, want %+v", label, got, want)
	}
}

func g(score float64) []GradeSubmissionInput { return []GradeSubmissionInput{{Score: score}} }

// Issue #29: grading the same submission again replaces its effect instead of stacking a
// second EMA step.
func TestSubmitGradesIsIdempotent(t *testing.T) {
	once := gradedMastery(t, g(0.2))
	if once.Attempts != 1 {
		t.Fatalf("baseline attempts = %d, want 1", once.Attempts)
	}
	sameMastery(t, "same score twice", gradedMastery(t, g(0.2), g(0.2)), once)
	sameMastery(t, "same score thrice", gradedMastery(t, g(0.2), g(0.2), g(0.2)), once)

	// Different scores: equals grading once with the second score.
	sameMastery(t, "0.2 then 1.0", gradedMastery(t, g(0.2), g(1.0)), gradedMastery(t, g(1.0)))
	sameMastery(t, "1.0 then 0.0", gradedMastery(t, g(1.0), g(0.0)), gradedMastery(t, g(0.0)))

	// Duplicate entries for one user within a single call: the last one wins.
	sameMastery(t, "duplicate in one call",
		gradedMastery(t, []GradeSubmissionInput{{Score: 0.2}, {Score: 0.9}}), gradedMastery(t, g(0.9)))
}
