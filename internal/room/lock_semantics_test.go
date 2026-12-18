package room

import (
	"errors"
	"testing"
)

// Regression for #37: a locked-in answer cannot be changed by drafts or a different lock-in
// until the player explicitly unlocks; the graded answer is the locked one.
func TestHubLockInRejectsChangesUntilUnlock(t *testing.T) {
	_, hub := openTestHub(t, Config{})
	p1, err := hub.Join("Ada")
	if err != nil {
		t.Fatal(err)
	}
	p2, err := hub.Join("Bob") // keeps the question ACTIVE after p1 locks in
	if err != nil {
		t.Fatal(err)
	}
	res, err := hub.PushQuestion(sampleMCQ("Lock Semantics", "locks", "Which property holds under steady state conditions in this model?"))
	if err != nil {
		t.Fatal(err)
	}

	// Silent draft failsafe still works before lock-in.
	if err := hub.SaveDraft(p1.ID, AnswerInput{QuestionID: res.ID, Selected: []string{"B"}}); err != nil {
		t.Fatalf("pre-lock draft: %v", err)
	}
	if err := hub.LockIn(p1.ID, AnswerInput{QuestionID: res.ID, Selected: []string{"A"}}); err != nil {
		t.Fatalf("lock-in: %v", err)
	}
	if err := hub.SaveDraft(p1.ID, AnswerInput{QuestionID: res.ID, Selected: []string{"C"}}); !errors.Is(err, ErrAnswerLocked) || !errors.Is(err, ErrInvalidState) {
		t.Fatalf("draft after lock-in: want ErrAnswerLocked (409), got %v", err)
	}
	if err := hub.LockIn(p1.ID, AnswerInput{QuestionID: res.ID, Selected: []string{"D"}}); !errors.Is(err, ErrAnswerLocked) {
		t.Fatalf("different lock-in while locked: want ErrAnswerLocked, got %v", err)
	}
	if err := hub.LockIn(p1.ID, AnswerInput{QuestionID: res.ID, Selected: []string{"A"}}); err != nil {
		t.Fatalf("idempotent re-lock: %v", err)
	}
	snap := hub.Snapshot(p1.ID)
	if snap.MySubmission == nil || !snap.MySubmission.IsLockedIn || len(snap.MySubmission.Selected) != 1 || snap.MySubmission.Selected[0] != "A" {
		t.Fatalf("locked answer changed: %+v", snap.MySubmission)
	}

	// Unlock → draft allowed again → lock a new answer.
	if err := hub.Unlock(p1.ID, res.ID); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	if snap := hub.Snapshot(p1.ID); snap.MySubmission == nil || snap.MySubmission.IsLockedIn {
		t.Fatalf("expected unlocked draft after Unlock, got %+v", snap.MySubmission)
	}
	if err := hub.SaveDraft(p1.ID, AnswerInput{QuestionID: res.ID, Selected: []string{"B"}}); err != nil {
		t.Fatalf("draft after unlock: %v", err)
	}
	if err := hub.LockIn(p1.ID, AnswerInput{QuestionID: res.ID, Selected: []string{"C"}}); err != nil {
		t.Fatalf("re-lock after unlock: %v", err)
	}
	if err := hub.SaveDraft(p1.ID, AnswerInput{QuestionID: res.ID, Selected: []string{"B"}}); !errors.Is(err, ErrAnswerLocked) {
		t.Fatalf("draft after re-lock: want ErrAnswerLocked, got %v", err)
	}

	// The locked answer (C, correct) is what gets graded.
	if err := hub.LockIn(p2.ID, AnswerInput{QuestionID: res.ID, Selected: []string{"B"}}); err != nil {
		t.Fatal(err)
	}
	snap = hub.Snapshot(p1.ID)
	if snap.State != StateRevealed || snap.MySubmission == nil || snap.MySubmission.Score == nil || *snap.MySubmission.Score != 1 {
		t.Fatalf("expected locked answer C graded 1.0, got state=%s sub=%+v", snap.State, snap.MySubmission)
	}
	if err := hub.Unlock(p1.ID, res.ID); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("unlock after reveal: want ErrInvalidState, got %v", err)
	}
}

// Regression for #42: an ungraded short answer can still be self-graded from Session History
// after the room has advanced, and the history detail exposes the caller's own submission.
func TestHubSelfGradeFromHistoryAfterAdvance(t *testing.T) {
	_, hub := openTestHub(t, Config{})
	p1, err := hub.Join("Ada")
	if err != nil {
		t.Fatal(err)
	}
	p2, err := hub.Join("Bob")
	if err != nil {
		t.Fatal(err)
	}
	sa, err := hub.PushQuestion(sampleShortAnswer("History Self Grade", "tcp_aimd", "self", ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hub.PushQuestion(sampleMCQ("Next One", "locks", "Which property holds under steady state conditions in this model?")); err != nil {
		t.Fatal(err)
	}
	if err := hub.LockIn(p1.ID, AnswerInput{QuestionID: sa.ID, Text: "AI keeps the gap; MD halves it."}); err != nil {
		t.Fatal(err)
	}
	if err := hub.LockIn(p2.ID, AnswerInput{QuestionID: sa.ID, Text: "No idea but trying."}); err != nil {
		t.Fatal(err)
	}
	if st := hub.Snapshot(p1.ID); st.State != StateRevealed || !st.SelfGradeRequired {
		t.Fatalf("expected REVEALED awaiting self-grade, got %s/%v", st.State, st.SelfGradeRequired)
	}
	if err := hub.VoteOrAdvance(p2.ID, true, false); err != nil {
		t.Fatal(err)
	}
	if st := hub.Snapshot(p1.ID); st.State != StateActive || st.MySubmission != nil {
		t.Fatalf("expected next question ACTIVE, got %s", st.State)
	}

	d, err := hub.GetHistoryDetail(p1.ID, sa.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.MySubmission == nil || d.MySubmission.Score != nil || d.MySubmission.Value == "" || d.MyScore != nil {
		t.Fatalf("history detail should expose caller's ungraded submission, got %+v score=%v", d.MySubmission, d.MyScore)
	}
	if err := hub.SubmitSelfGrade(p1.ID, sa.ID, 1.0); err != nil {
		t.Fatalf("self-grade from history: %v", err)
	}
	d, _ = hub.GetHistoryDetail(p1.ID, sa.ID)
	if d.MyScore == nil || *d.MyScore != 1 || d.MySubmission == nil || d.MySubmission.Score == nil {
		t.Fatalf("self-grade from history not recorded: %+v", d.MySubmission)
	}
	if err := hub.SubmitSelfGrade(p1.ID, sa.ID, 0); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("repeat self-grade: want ErrInvalidState, got %v", err)
	}
}
