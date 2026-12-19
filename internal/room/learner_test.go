package room

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/db"
)

func twoOnlinePlayers(t *testing.T, h *Hub) (string, string) {
	t.Helper()
	a, err := h.Join("Ann")
	if err != nil {
		t.Fatal(err)
	}
	b, err := h.Join("Bo")
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := h.SubscribeSSE(a.ID)
	cb, _ := h.SubscribeSSE(b.ID)
	t.Cleanup(func() { h.UnsubscribeSSE(ca); h.UnsubscribeSSE(cb) })
	return a.ID, b.ID
}

func TestDefaultPolicyIsSharedThenRotateAndRotatesOnGeneration(t *testing.T) {
	database, h := openTestHub(t, Config{TickInterval: 40 * time.Millisecond})
	if got := h.RoomMetaSnapshot().TargetPolicy; got != "shared_then_rotate" {
		t.Fatalf("default room policy = %q", got)
	}
	ann, bo := twoOnlinePlayers(t, h)
	if err := database.UpsertRoomSkillsMergeOnly("default", []db.RoomSkillRow{
		{RoomID: "default", SkillKey: "eig", DisplayName: "Eigenvalues"},
		{RoomID: "default", SkillKey: "det", DisplayName: "Determinants"},
	}); err != nil {
		t.Fatal(err)
	}
	// Ann is weak at eig, Bo at det; neither is weak at the other's, so no shared spot.
	for _, s := range []struct {
		u, skill string
		score    float64
	}{{ann, "eig", 0}, {ann, "det", 1}, {ann, "det", 1}, {ann, "det", 1}, {bo, "det", 0}, {bo, "eig", 1}, {bo, "eig", 1}, {bo, "eig", 1}} {
		if err := database.UpdateUserSkillMastery(s.u, "default", s.skill, s.score, ""); err != nil {
			t.Fatal(err)
		}
	}

	byID := map[string]string{ann: "Ann", bo: "Bo"}
	var order []string
	var skills []string
	for i := 0; i < 4; i++ {
		rec, prof := h.NextTarget()
		if rec.TargetUserID == "" || prof == nil || prof.Kind != "individual" {
			t.Fatalf("turn %d: %+v / %+v", i, rec, prof)
		}
		if rec.Reason != "drilling one learner" {
			t.Fatalf("turn %d reason = %q", i, rec.Reason)
		}
		order = append(order, rec.TargetUserID)
		skills = append(skills, rec.SkillKey)
		// Pushing a question (buffered or active) advances the rotation immediately.
		prompts := []string{"Which statement describes spectral decomposition?", "Name the effect of row swaps on a determinant", "Choose the correct rank nullity relation", "Identify an orthogonal projection property"}
		if _, err := h.PushQuestion(sampleMCQ("Rotation Q"+string(rune('A'+i)), "eig", prompts[i])); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i < len(order); i++ {
		if order[i] == order[i-1] {
			t.Fatalf("the same learner was targeted twice in a row: %v", order)
		}
	}
	for i, u := range order {
		want := map[string]string{ann: "eig", bo: "det"}[u]
		if skills[i] != want {
			t.Fatalf("turn %d targeted %s's skill %s, want their weakest %s", i, byID[u], skills[i], want)
		}
	}
}

func TestSharedWeakSpotTargetsEveryoneAndProfileHasBoth(t *testing.T) {
	database, h := openTestHub(t, Config{TickInterval: 40 * time.Millisecond})
	ann, bo := twoOnlinePlayers(t, h)
	for _, u := range []string{ann, bo} {
		_ = database.UpdateUserSkillMastery(u, "default", "eig", 0, "")
		_ = database.UpdateUserSkillMastery(u, "default", "det", 1, "")
	}
	rec, prof := h.NextTarget()
	if rec.Reason != "shared weak spot" || rec.SkillKey != "eig" || len(rec.TargetUserIDs) != 2 {
		t.Fatalf("rec = %+v", rec)
	}
	if prof.Kind != "shared" || len(prof.Players) != 2 {
		t.Fatalf("profile = %+v", prof)
	}
}

func TestScoredObserverFiresOnRevealAndNeverBlocks(t *testing.T) {
	_, h := openTestHub(t, Config{TickInterval: 40 * time.Millisecond})
	ann, bo := twoOnlinePlayers(t, h)
	var calls atomic.Int32
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	h.SetScoredObserver(func(roomID string, qID int64, users []string) {
		calls.Add(1)
		<-block // a stuck observer must not hold up the room
	})
	res, err := h.PushQuestion(tcpNumericQuestion("Observed", 30))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := h.LockIn(ann, AnswerInput{QuestionID: res.ID, Value: "1"}); err != nil {
		t.Fatal(err)
	}
	if err := h.LockIn(bo, AnswerInput{QuestionID: res.ID, Value: "148"}); err != nil {
		t.Fatal(err)
	}
	if h.Snapshot(ann).State != StateRevealed {
		t.Fatalf("state = %s", h.Snapshot(ann).State)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("reveal took %v with a blocked observer", d)
	}
	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if calls.Load() != 1 {
		t.Fatalf("observer called %d times, want 1", calls.Load())
	}
	// And the room can still advance.
	if err := h.VoteOrAdvance(ann, true, false); err != nil {
		t.Fatalf("advance with a stuck observer: %v", err)
	}
	h.SetScoredObserver(nil)
}

func TestNeedQuestionWaitResultCarriesLearnerProfile(t *testing.T) {
	database, h := openTestHub(t, Config{TickInterval: 40 * time.Millisecond})
	ann, _ := twoOnlinePlayers(t, h)
	_ = database.UpdateUserSkillMastery(ann, "default", "eig", 0, "")
	_, _, _ = database.AddMisconception(ann, "default", "eig", "Adds the diagonal entries", 0)
	if _, err := database.SQL().Exec(`UPDATE rooms SET target_policy = 'weakest_active' WHERE id = 'default'`); err != nil {
		t.Fatal(err)
	}
	h.ApplyRoomSettings(mustRoom(t, database))

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	res, err := h.Wait(ctx, 2*time.Second)
	if err != nil || res == nil || res.Event != "need_question" {
		t.Fatalf("Wait = %+v, %v", res, err)
	}
	if res.LearnerProfile == nil || len(res.LearnerProfile.Players) != 1 || len(res.LearnerProfile.Players[0].Misconceptions) != 1 {
		t.Fatalf("learner_profile = %+v", res.LearnerProfile)
	}
}

func mustRoom(t *testing.T, d *db.DB) *db.Room {
	t.Helper()
	r, err := d.GetRoom("default")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func activeNotes(t *testing.T, d *db.DB, user string) []db.MisconceptionRow {
	t.Helper()
	rows, err := d.ListActiveMisconceptions("default", []string{user}, "")
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// A regrade that makes a learner's answer correct must hide the notes diagnosed from it
// (withdrawn, not shown as resolved), and leave the other learner and other notes alone.
func TestRegradeWithdrawsNotesFromAnswersThatBecomeCorrect(t *testing.T) {
	database, h := openTestHub(t, Config{TickInterval: 40 * time.Millisecond})
	ann, bo := twoOnlinePlayers(t, h)
	res, err := h.PushQuestion(tcpNumericQuestion("Regrade Q", 30))
	if err != nil {
		t.Fatal(err)
	}
	_ = h.LockIn(ann, AnswerInput{QuestionID: res.ID, Value: "99"})
	_ = h.LockIn(bo, AnswerInput{QuestionID: res.ID, Value: "7"})
	if h.Snapshot(ann).State != StateRevealed {
		t.Fatalf("not revealed: %s", h.Snapshot(ann).State)
	}
	annNote, _, _ := database.AddMisconception(ann, "default", "tcp_rtt", "Misreads the DevRTT term as the sample RTT", res.ID)
	annOther, _, _ := database.AddMisconception(ann, "default", "tcp_rtt", "Drops the factor of four in the timeout formula", 0)
	boNote, _, _ := database.AddMisconception(bo, "default", "tcp_rtt", "Adds the RTT estimates instead of weighting them", res.ID)
	before := h.Snapshot(ann).WeakRev

	// The key is corrected to 99: Ann is now right, Bo still wrong.
	patched, _ := json.Marshal(map[string]any{
		"title": "Regrade Q", "skill": "tcp_rtt", "difficulty": 3, "type": "numeric", "timer_sec": 30,
		"prompt":      "Using Kurose & Ross, EstimatedRTT=80 ms, DevRTT=12 ms, SampleRTT=112 ms. Compute TimeoutInterval (ms).",
		"answer":      map[string]any{"value": 99, "expr": "99", "tolerance": 0.5},
		"explanation": "Key corrected.",
	})
	if _, err := h.RegradeQuestion(res.ID, patched, "key was wrong", "host"); err != nil {
		t.Fatalf("RegradeQuestion: %v", err)
	}
	for id, want := range map[int64]string{annNote.ID: db.NoteWithdrawn, annOther.ID: db.NoteActive, boNote.ID: db.NoteActive} {
		if g, _ := database.GetMisconception(id); g.Status != want {
			t.Errorf("note %d = %s, want %s", id, g.Status, want)
		}
	}
	if h.Snapshot(ann).WeakRev == before {
		t.Error("ann's weak_rev should move so her panel drops the withdrawn note")
	}
	rows, _ := database.ListUserMisconceptions("default", ann, 24*time.Hour)
	for _, r := range rows {
		if r.ID == annNote.ID {
			t.Fatal("withdrawn note listed")
		}
	}
}

func TestAgentRegradeOfShortAnswerWithdrawsNote(t *testing.T) {
	database, h := openTestHub(t, Config{TickInterval: 40 * time.Millisecond})
	ann, _ := twoOnlinePlayers(t, h)
	q, _ := json.Marshal(map[string]any{
		"title": "Why", "skill": "eig", "difficulty": 2, "type": "short_answer", "timer_sec": 60,
		"prompt": "Explain why 0 is never an eigenvector.", "rubric": []string{"nonzero"}, "sample_answer": "Eigenvectors are nonzero.",
		"grading_mode": "ai", "explanation": "By definition.",
	})
	res, err := h.PushQuestion(q)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.LockIn(ann, AnswerInput{QuestionID: res.ID, Text: "because it is boring"}); err != nil {
		t.Fatal(err)
	}
	if err := h.SubmitGrades(res.ID, []GradeSubmissionInput{{UserID: ann, Score: 0.1, Feedback: "misses it", Misconception: "Thinks zero is excluded for being uninteresting"}}); err != nil {
		t.Fatal(err)
	}
	if n := len(activeNotes(t, database, ann)); n != 1 {
		t.Fatalf("expected the agent's note, got %d", n)
	}
	// The same call again (an idempotent re-grade) with a now-correct score withdraws it.
	if err := h.SubmitGrades(res.ID, []GradeSubmissionInput{{UserID: ann, Score: 1.0, Feedback: "actually fine"}}); err != nil {
		t.Fatal(err)
	}
	if n := len(activeNotes(t, database, ann)); n != 0 {
		t.Fatalf("re-grade to correct left %d active notes", n)
	}
}

func TestWeakRevIsPerUser(t *testing.T) {
	_, h := openTestHub(t, Config{TickInterval: 40 * time.Millisecond})
	ann, bo := twoOnlinePlayers(t, h)
	a0, b0 := h.Snapshot(ann).WeakRev, h.Snapshot(bo).WeakRev
	h.NotesChanged(bo)
	if h.Snapshot(ann).WeakRev != a0 {
		t.Fatal("another member's note change moved my weak_rev")
	}
	if h.Snapshot(bo).WeakRev != b0+1 {
		t.Fatalf("bo's weak_rev = %d, want %d", h.Snapshot(bo).WeakRev, b0+1)
	}
	// On the wire (SSE state), weak_rev is in the personal section, never the shared one.
	c, first := h.SubscribeSSE(ann)
	defer h.UnsubscribeSSE(c)
	var st struct {
		WeakRev *int64 `json:"weak_rev"`
	}
	if err := json.Unmarshal(first.Data, &st); err != nil || st.WeakRev == nil || *st.WeakRev != a0 {
		t.Fatalf("sse weak_rev = %v (%v), want %d", st.WeakRev, err, a0)
	}
	h.NotesChanged(bo)
	msg := waitStateEvent(t, c)
	var st2 struct {
		WeakRev *int64 `json:"weak_rev"`
	}
	_ = json.Unmarshal(msg.Data, &st2)
	if st2.WeakRev == nil || *st2.WeakRev != a0 {
		t.Fatalf("ann's pushed state shows weak_rev %v after bo's change, want %d", st2.WeakRev, a0)
	}
}

func waitStateEvent(t *testing.T, c *SSEClient) SSEMessage {
	t.Helper()
	timeout := time.After(3 * time.Second)
	for {
		select {
		case m := <-c.Events():
			if m.Event == "state" {
				return m
			}
		case <-timeout:
			t.Fatal("no state event")
		}
	}
}

func TestClarifyObserverFiresForAskWhyOnly(t *testing.T) {
	_, h := openTestHub(t, Config{TickInterval: 40 * time.Millisecond})
	ann, bo := twoOnlinePlayers(t, h)
	res, _ := h.PushQuestion(tcpNumericQuestion("Observed", 30))
	_ = h.LockIn(ann, AnswerInput{QuestionID: res.ID, Value: "1"})
	_ = h.LockIn(bo, AnswerInput{QuestionID: res.ID, Value: "148"})
	got := make(chan string, 4)
	h.SetClarifyObserver(func(roomID string, qID int64, userID string) { got <- userID })
	if _, err := h.PostClarify(ann, res.ID, "why is it 148?", false); err != nil {
		t.Fatal(err)
	}
	select {
	case u := <-got:
		if u != ann {
			t.Fatalf("observer told about %s", u)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("clarify observer never fired")
	}
}
