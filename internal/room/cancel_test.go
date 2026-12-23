package room

import (
	"strings"
	"testing"

	"github.com/amuhak/lockin/internal/db"
)

func TestCancelQuestionUndoesItForEveryone(t *testing.T) {
	database, h := openTestHub(t, Config{})
	ann, _ := h.Join("Ann")
	bo, _ := h.Join("Bo")
	add := func(skill string, seq int64, status string, replayOf *int64, scores map[string]float64) int64 {
		t.Helper()
		id, err := database.InsertQuestion(&db.QuestionInput{
			RoomID: "default", Status: status, SkillKey: skill, Difficulty: 3, QType: "numeric", Title: "Q",
			PayloadJSON:    `{"title":"Q","skill":"` + skill + `","type":"numeric","prompt":"P","explanation":"E","answer":{"value":10}}`,
			IsSpacedReplay: replayOf != nil, SourceQuestionID: replayOf,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := database.SQL().Exec(`UPDATE questions SET seq_num = ? WHERE id = ?`, seq, id); err != nil {
			t.Fatal(err)
		}
		for uid, sc := range scores {
			if err := database.UpsertSubmission(&db.SubmissionInput{QuestionID: id, UserID: uid, AnswerJSON: `{"value":"8"}`, IsLockedIn: true, Score: &sc}); err != nil {
				t.Fatal(err)
			}
			if err := database.RebuildUserSkillMastery(uid, "default", skill); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	good := add("arrays", 1, "revealed", nil, map[string]float64{ann.ID: 1})
	bad := add("arrays", 2, "revealed", nil, map[string]float64{ann.ID: 0, bo.ID: 1})
	replay := add("arrays", 3, "revealed", &bad, map[string]float64{ann.ID: 0})
	queued := add("arrays", 4, "buffered", &bad, nil)
	if err := database.UpsertReviewSchedule("default", bad, 2); err != nil {
		t.Fatal(err)
	}

	// Cancelling the replay cancels the original too: they share the wrong key.
	if err := h.CancelQuestion(replay, "It is 8, not 10.", "verifier"); err != nil {
		t.Fatal(err)
	}

	scores, _ := database.GetRoomUserScores("default")
	if s := scores[ann.ID]; s.Answered != 1 || s.TotalScore != 1 {
		t.Errorf("Ann = %+v, want only the good question to count", s)
	}
	if s, ok := scores[bo.ID]; ok {
		t.Errorf("Bo = %+v, want no counted questions", s)
	}
	rows, _ := database.ListRoomMastery("default")
	if len(rows) != 1 || rows[0].UserID != ann.ID || rows[0].Attempts != 1 {
		t.Errorf("mastery = %+v, want Ann's one good attempt", rows)
	}
	if n, _ := database.CountDueReviews("default", 1000); n != 0 {
		t.Errorf("%d reviews still due", n)
	}
	if q, _ := database.GetQuestion(queued); q.Status != "flushed" {
		t.Errorf("queued replay is %s, want flushed", q.Status)
	}
	for id, want := range map[int64]bool{good: false, bad: true, replay: true} {
		d, err := h.GetHistoryDetail(ann.ID, id)
		if err != nil || d.Question.Cancelled != want {
			t.Errorf("question %d cancelled = %v (err %v), want %v", id, d.Question.Cancelled, err, want)
		}
	}
	thread, _ := database.ListClarifyMessages(replay)
	if len(thread) != 1 || thread[0].SenderType != "system" || !strings.Contains(thread[0].Content, "It is 8, not 10.") {
		t.Errorf("thread = %+v, want the reason", thread)
	}

	if err := h.CancelQuestion(bad, "again", "verifier"); err != nil {
		t.Fatal(err)
	}
	if revs, _ := database.ListQuestionRevisions(bad); len(revs) != 1 {
		t.Errorf("%d revisions after cancelling twice, want 1", len(revs))
	}
	if err := h.CancelQuestion(queued, "x", "verifier"); err == nil {
		t.Error("cancelled a question that was never revealed")
	}
}
