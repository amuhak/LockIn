package room

import (
	"context"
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
		if rec.Reason != "drilling "+byID[rec.TargetUserID] {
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
