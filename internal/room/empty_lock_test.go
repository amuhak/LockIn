package room

import (
	"errors"
	"testing"
)

// Issue #46: locking in with nothing selected/typed (and no draft) is rejected with ErrBadInput;
// a saved draft still locks, and a timer expiry leaves an unanswered player unanswered.
func TestLockInRejectsEmptyAnswer(t *testing.T) {
	_, hub := openTestHub(t, Config{})
	p1, _ := hub.Join("Ada")
	if _, err := hub.Join("Bob"); err != nil {
		t.Fatal(err)
	}
	res, err := hub.PushQuestion(sampleMCQ("Empty Lock", "locks", "Which property holds under steady state conditions in this model?"))
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range []AnswerInput{
		{QuestionID: res.ID},
		{QuestionID: res.ID, Selected: []string{}},
		{QuestionID: res.ID, Text: "   "},
	} {
		if err := hub.LockIn(p1.ID, in); !errors.Is(err, ErrBadInput) {
			t.Fatalf("empty lock-in %+v: want ErrBadInput, got %v", in, err)
		}
	}
	if snap := hub.Snapshot(p1.ID); snap.MySubmission != nil && snap.MySubmission.IsLockedIn {
		t.Fatalf("empty lock-in must not lock: %+v", snap.MySubmission)
	}
	// A silent draft is a valid basis for a bare lock-in.
	if err := hub.SaveDraft(p1.ID, AnswerInput{QuestionID: res.ID, Selected: []string{"A"}}); err != nil {
		t.Fatal(err)
	}
	if err := hub.LockIn(p1.ID, AnswerInput{QuestionID: res.ID}); err != nil {
		t.Fatalf("lock-in from saved draft: %v", err)
	}
}

func TestTimerExpiryWithNoDraftLeavesPlayerUnanswered(t *testing.T) {
	_, hub := openTestHub(t, Config{})
	p1, _ := hub.Join("Ada")
	p2, _ := hub.Join("Bob")
	for _, p := range []*UserView{p1, p2} {
		c, _ := hub.SubscribeSSE(p.ID)
		defer hub.UnsubscribeSSE(c)
	}
	res, err := hub.PushQuestion(sampleMCQ("Expiry", "locks", "Which property holds under steady state conditions in this model?"))
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.SaveDraft(p1.ID, AnswerInput{QuestionID: res.ID, Selected: []string{"C"}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 70 && hub.Snapshot(p1.ID).State == StateActive; i++ {
		hub.onTick()
	}
	if st := hub.Snapshot(p1.ID).State; st != StateRevealed {
		t.Fatalf("expected REVEALED after timer expiry, got %s", st)
	}
	s1 := hub.Snapshot(p1.ID)
	if s1.MySubmission == nil || s1.MySubmission.Score == nil || *s1.MySubmission.Score != 1 {
		t.Fatalf("silent draft should be graded at expiry, got %+v", s1.MySubmission)
	}
	if s2 := hub.Snapshot(p2.ID); s2.MySubmission != nil && s2.MySubmission.IsLockedIn {
		t.Fatalf("unanswered player must stay unanswered, got %+v", s2.MySubmission)
	}
}
