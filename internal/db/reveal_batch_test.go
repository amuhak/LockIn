package db

import (
	"math"
	"testing"
)

func seedRevealQuestion(t *testing.T, d *DB) (qID int64, users []string) {
	t.Helper()
	if _, err := d.EnsureDefaultRoom("r1", "Room 1", "hybrid", ""); err != nil {
		t.Fatalf("EnsureDefaultRoom: %v", err)
	}
	for _, n := range []string{"Alice", "Bob"} {
		u, err := d.CreateUser(n, false)
		if err != nil {
			t.Fatalf("CreateUser: %v", err)
		}
		users = append(users, u.ID)
	}
	qID, err := d.InsertQuestion(&QuestionInput{
		RoomID: "r1", SkillKey: "tcp", Difficulty: 2, QType: "numeric",
		Title: "Q", PayloadJSON: `{"answer":1}`, DedupSignature: "Q",
	})
	if err != nil {
		t.Fatalf("InsertQuestion: %v", err)
	}
	for _, u := range users {
		if err := d.UpsertSubmission(&SubmissionInput{QuestionID: qID, UserID: u, AnswerJSON: `{"v":1}`, IsLockedIn: true}); err != nil {
			t.Fatalf("UpsertSubmission: %v", err)
		}
	}
	return qID, users
}

// Issue #60: ApplyRevealGrades must be equivalent to UpsertSubmission + UpdateUserSkillMastery
// per player, but atomic.
func TestApplyRevealGradesMatchesPerPlayerWrites(t *testing.T) {
	batch := openTestDB(t)
	seq := openTestDB(t)
	qB, uB := seedRevealQuestion(t, batch)
	qS, uS := seedRevealQuestion(t, seq)

	if err := batch.ApplyRevealGrades("r1", "tcp", qB, []RevealGrade{
		{UserID: uB[0], AnswerJSON: `{"v":1}`, IsLockedIn: true, Score: 1, Feedback: "ok"},
		{UserID: uB[1], AnswerJSON: `{"v":1}`, IsLockedIn: true, Score: 0.25, Feedback: "meh", MissNote: "missed 'Q'"},
	}); err != nil {
		t.Fatalf("ApplyRevealGrades: %v", err)
	}
	for i, g := range []struct {
		sc   float64
		fb   string
		note string
	}{{1, "ok", ""}, {0.25, "meh", "missed 'Q'"}} {
		sc, fb := g.sc, g.fb
		if err := seq.UpsertSubmission(&SubmissionInput{QuestionID: qS, UserID: uS[i], AnswerJSON: `{"v":1}`, IsLockedIn: true, Score: &sc, Feedback: &fb}); err != nil {
			t.Fatal(err)
		}
		if err := seq.UpdateUserSkillMastery(uS[i], "r1", "tcp", g.sc, g.note); err != nil {
			t.Fatal(err)
		}
	}

	mb, _ := batch.ListRoomMastery("r1")
	ms, _ := seq.ListRoomMastery("r1")
	if len(mb) != 2 || len(ms) != 2 {
		t.Fatalf("mastery rows: batch=%d seq=%d, want 2", len(mb), len(ms))
	}
	find := func(rows []MasteryRow, uid string) MasteryRow {
		for _, r := range rows {
			if r.UserID == uid {
				return r
			}
		}
		t.Fatalf("no mastery row for %s", uid)
		return MasteryRow{}
	}
	for i := range uB {
		a, b := find(mb, uB[i]), find(ms, uS[i])
		if math.Abs(a.Mastery-b.Mastery) > 1e-12 || a.Difficulty != b.Difficulty || a.Attempts != b.Attempts ||
			a.ConsecHigh != b.ConsecHigh || a.ConsecLow != b.ConsecLow || (a.LastMissNote == nil) != (b.LastMissNote == nil) {
			t.Fatalf("mastery mismatch: batch=%+v seq=%+v", a, b)
		}
	}
	sb, _ := batch.ListSubmissionsForQuestion(qB)
	for _, s := range sb {
		if s.Score == nil || s.Feedback == nil {
			t.Fatalf("submission not graded: %+v", s)
		}
	}
}

func TestApplyRevealGradesIsAtomic(t *testing.T) {
	d := openTestDB(t)
	q, users := seedRevealQuestion(t, d)
	err := d.ApplyRevealGrades("r1", "tcp", q, []RevealGrade{
		{UserID: users[0], AnswerJSON: `{"v":1}`, IsLockedIn: true, Score: 1, Feedback: "ok"},
		{UserID: "no-such-user", AnswerJSON: `{}`, Score: 1, Feedback: "ok"},
	})
	if err == nil {
		t.Fatal("expected FK error for unknown user")
	}
	subs, _ := d.ListSubmissionsForQuestion(q)
	for _, s := range subs {
		if s.Score != nil {
			t.Fatalf("partial write leaked: %+v", s)
		}
	}
	if rows, _ := d.ListRoomMastery("r1"); len(rows) != 0 {
		t.Fatalf("partial mastery leaked: %+v", rows)
	}
}

// The first answer on a skill counts from the level of its question, also when it is replayed.
func TestFirstAnswerCountsFromTheQuestionsLevel(t *testing.T) {
	d := openTestDB(t)
	_, users := seedRevealQuestion(t, d)
	q, err := d.InsertQuestion(&QuestionInput{
		RoomID: "r1", SkillKey: "tries", Difficulty: 4, QType: "numeric", Title: "Hard", PayloadJSON: `{"answer":1}`, DedupSignature: "Hard",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyRevealGrades("r1", "tries", q, []RevealGrade{
		{UserID: users[0], AnswerJSON: `{}`, Score: 1}, {UserID: users[1], AnswerJSON: `{}`, Score: 0},
	}); err != nil {
		t.Fatal(err)
	}
	check := func(when string) {
		t.Helper()
		for i, want := range []int{4, 3} {
			var got int
			if err := d.SQL().QueryRow(`SELECT difficulty FROM user_skill_mastery WHERE user_id = ? AND skill_key = 'tries'`, users[i]).Scan(&got); err != nil || got != want {
				t.Fatalf("%s: player %d is at level %d (%v), want %d", when, i, got, err, want)
			}
		}
	}
	check("after the reveal")
	for _, u := range users {
		if err := d.RebuildUserSkillMastery(u, "r1", "tries"); err != nil {
			t.Fatal(err)
		}
	}
	check("after a replay")
}
