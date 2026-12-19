package db

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func notesFixture(t *testing.T) (*DB, string, string) {
	t.Helper()
	d := openTestDB(t)
	if _, err := d.EnsureDefaultRoom("r1", "Room", "api", ""); err != nil {
		t.Fatal(err)
	}
	a, err := d.CreateUser("Ann", false)
	if err != nil {
		t.Fatal(err)
	}
	b, err := d.CreateUser("Bo", false)
	if err != nil {
		t.Fatal(err)
	}
	return d, a.ID, b.ID
}

func activeTexts(t *testing.T, d *DB, user, skill string) []string {
	t.Helper()
	rows, err := d.ListActiveMisconceptions("r1", []string{user}, skill)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range rows {
		out = append(out, r.Text)
	}
	return out
}

func TestMisconceptionAddAndDedupe(t *testing.T) {
	d, ann, bo := notesFixture(t)

	row, res, err := d.AddMisconception(ann, "r1", "eig", "  Treats an eigenvector as\nits eigenvalue. ", 0)
	if err != nil || res != NoteAdded || row.Text != "Treats an eigenvector as its eigenvalue." || row.Status != NoteActive {
		t.Fatalf("add = (%+v, %v, %v)", row, res, err)
	}
	// Same words, different case/punctuation: refreshed, not duplicated; its counter restarts.
	d.sql.Exec(`UPDATE misconception_notes SET correct_since = 1 WHERE id = ?`, row.ID)
	qid, _ := d.InsertQuestion(&QuestionInput{RoomID: "r1", SkillKey: "eig", QType: "single", Title: "q", PayloadJSON: "{}", DedupSignature: "d"})
	dup, res, err := d.AddMisconception(ann, "r1", "eig", "treats an EIGENVECTOR as its eigenvalue", qid)
	if err != nil || res != NoteDuplicate || dup.ID != row.ID || dup.CorrectSince != 0 || dup.SourceQuestionID == nil || *dup.SourceQuestionID != qid {
		t.Fatalf("dup = (%+v, %v, %v)", dup, res, err)
	}
	if got := activeTexts(t, d, ann, "eig"); len(got) != 1 {
		t.Fatalf("expected one active note, got %v", got)
	}
	// Another skill, another learner: independent.
	if _, res, _ := d.AddMisconception(ann, "r1", "det", "Treats an eigenvector as its eigenvalue.", 0); res != NoteAdded {
		t.Fatalf("other skill should add, got %v", res)
	}
	if _, res, _ := d.AddMisconception(bo, "r1", "eig", "Treats an eigenvector as its eigenvalue.", 0); res != NoteAdded {
		t.Fatalf("other user should add, got %v", res)
	}
	// "none"-style and empty diagnoses are rejected, never stored.
	for _, txt := range []string{"", "   ", "none", "None.", "N/A", "slip", "No misconception"} {
		if _, res, err := d.AddMisconception(ann, "r1", "eig", txt, 0); err != nil || res != NoteRejected {
			t.Fatalf("%q: got (%v, %v), want rejected", txt, res, err)
		}
	}
	// Overlong text is bounded.
	long, _, _ := d.AddMisconception(ann, "r1", "lin", strings.Repeat("word ", 200), 0)
	if n := len([]rune(long.Text)); n > MaxNoteChars {
		t.Fatalf("note has %d chars, cap %d", n, MaxNoteChars)
	}
}

func TestMisconceptionDismissedNeverReAdded(t *testing.T) {
	d, ann, bo := notesFixture(t)
	row, _, _ := d.AddMisconception(ann, "r1", "eig", "Believes every square matrix has real eigenvalues", 0)

	// Only the owner may dismiss; everyone else (and unknown IDs) sees "not found".
	if err := d.DismissMisconception(row.ID, "r1", bo); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("non-owner dismiss err = %v, want ErrNoRows", err)
	}
	if err := d.DismissMisconception(row.ID, "other-room", ann); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("wrong-room dismiss err = %v", err)
	}
	if err := d.DismissMisconception(9999, "r1", ann); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unknown dismiss err = %v", err)
	}
	if got := activeTexts(t, d, ann, ""); len(got) != 1 {
		t.Fatalf("failed dismisses must not change anything, got %v", got)
	}
	if err := d.DismissMisconception(row.ID, "r1", ann); err != nil {
		t.Fatalf("owner dismiss: %v", err)
	}
	if got := activeTexts(t, d, ann, ""); len(got) != 0 {
		t.Fatalf("dismissed note still active: %v", got)
	}

	// Variants of the dismissed text (case, punctuation, even another skill) are blocked.
	for _, v := range []string{
		"Believes every square matrix has real eigenvalues",
		"believes EVERY square matrix has real eigenvalues!!",
		"- \"Believes every square matrix has real eigenvalues.\"",
	} {
		for _, skill := range []string{"eig", "det"} {
			if _, res, err := d.AddMisconception(ann, "r1", skill, v, 0); err != nil || res != NoteBlocked {
				t.Fatalf("%q/%s: got (%v, %v), want blocked", v, skill, res, err)
			}
		}
	}
	if got := activeTexts(t, d, ann, ""); len(got) != 0 {
		t.Fatalf("blocked notes leaked into active: %v", got)
	}
	// It is that learner's dismissal only.
	if _, res, _ := d.AddMisconception(bo, "r1", "eig", "Believes every square matrix has real eigenvalues", 0); res != NoteAdded {
		t.Fatalf("other learner should still get it, got %v", res)
	}
	// A genuinely different diagnosis is fine.
	if _, res, _ := d.AddMisconception(ann, "r1", "eig", "Forgets to subtract lambda on the diagonal", 0); res != NoteAdded {
		t.Fatalf("different text should add, got %v", res)
	}
	// Dismissed notes never appear in the learner's panel list.
	rows, _ := d.ListUserMisconceptions("r1", ann, time.Hour)
	for _, r := range rows {
		if r.Status == NoteDismissed {
			t.Fatalf("dismissed note listed: %+v", r)
		}
	}
}

func TestMisconceptionCapResolvesOldest(t *testing.T) {
	d, ann, _ := notesFixture(t)
	var ids []int64
	for i := 0; i < MaxActiveNotesPerSkill+2; i++ {
		row, res, err := d.AddMisconception(ann, "r1", "eig", fmt.Sprintf("distinct confusion number%d about eigen things", i), 0)
		if err != nil || res != NoteAdded {
			t.Fatal(res, err)
		}
		ids = append(ids, row.ID)
		// Distinct timestamps keep "oldest" well defined.
		d.sql.Exec(`UPDATE misconception_notes SET created_at = ? WHERE id = ?`, 1000+i, row.ID)
	}
	active, _ := d.ListActiveMisconceptions("r1", []string{ann}, "eig")
	if len(active) != MaxActiveNotesPerSkill {
		t.Fatalf("%d active notes, want cap %d", len(active), MaxActiveNotesPerSkill)
	}
	for _, id := range ids[:2] {
		got, _ := d.GetMisconception(id)
		if got.Status != NoteResolved || got.ResolvedAt == nil {
			t.Fatalf("oldest note %d should be resolved, got %+v", id, got)
		}
	}
	// The cap is per skill.
	if _, res, _ := d.AddMisconception(ann, "r1", "det", "another quite different idea entirely here", 0); res != NoteAdded {
		t.Fatal(res)
	}
	if n := len(activeTexts(t, d, ann, "")); n != MaxActiveNotesPerSkill+1 {
		t.Fatalf("expected %d active across skills, got %d", MaxActiveNotesPerSkill+1, n)
	}
}

func TestMisconceptionResolvesAfterTwoCorrect(t *testing.T) {
	d, ann, bo := notesFixture(t)
	row, _, _ := d.AddMisconception(ann, "r1", "eig", "Mixes up eigenvalue and eigenvector", 0)
	other, _, _ := d.AddMisconception(ann, "r1", "det", "Thinks det(A+B)=det(A)+det(B)", 0)
	bos, _, _ := d.AddMisconception(bo, "r1", "eig", "Mixes up eigenvalue and eigenvector", 0)

	step := func(user, skill string, score float64) {
		t.Helper()
		if err := d.UpdateUserSkillMastery(user, "r1", skill, score, ""); err != nil {
			t.Fatal(err)
		}
	}
	status := func(id int64) (string, int) {
		g, _ := d.GetMisconception(id)
		return g.Status, g.CorrectSince
	}

	step(ann, "eig", 0.5) // partial credit is not "correct"
	step(ann, "eig", 0.0)
	if s, n := status(row.ID); s != NoteActive || n != 0 {
		t.Fatalf("after misses: %s/%d", s, n)
	}
	step(ann, "eig", 1.0)
	if s, n := status(row.ID); s != NoteActive || n != 1 {
		t.Fatalf("after one correct: %s/%d", s, n)
	}
	step(ann, "det", 1.0) // other skill / other user don't count
	step(bo, "eig", 1.0)
	if s, n := status(row.ID); s != NoteActive || n != 1 {
		t.Fatalf("unrelated correct answers moved it: %s/%d", s, n)
	}
	if s, n := status(other.ID); s != NoteActive || n != 1 {
		t.Fatalf("det note after its own correct: %s/%d", s, n)
	}
	step(ann, "eig", 1.0)
	s, n := status(row.ID)
	if s != NoteResolved || n != 2 {
		t.Fatalf("after two correct: %s/%d, want resolved/2", s, n)
	}
	if g, _ := d.GetMisconception(row.ID); g.ResolvedAt == nil {
		t.Fatal("resolved_at not set")
	}
	if s, n := status(bos.ID); s != NoteActive || n != 1 {
		t.Fatalf("bo's note: %s/%d", s, n)
	}

	// A resolved note stays visible (recently resolved) but is not active; reapplying creates a new one.
	rows, _ := d.ListUserMisconceptions("r1", ann, time.Hour)
	var sawResolved bool
	for _, r := range rows {
		if r.ID == row.ID && r.Status == NoteResolved {
			sawResolved = true
		}
	}
	if !sawResolved {
		t.Fatalf("resolved note missing from panel list: %+v", rows)
	}
	if again, res, _ := d.AddMisconception(ann, "r1", "eig", "Mixes up eigenvalue and eigenvector", 0); res != NoteAdded || again.ID == row.ID {
		t.Fatalf("a recurring misconception after resolution must be a new active note, got %v %+v", res, again)
	}
}

func TestMisconceptionResolvesViaRevealGrades(t *testing.T) {
	d, ann, _ := notesFixture(t)
	row, _, _ := d.AddMisconception(ann, "r1", "eig", "Mixes up eigenvalue and eigenvector", 0)
	for i := 0; i < 2; i++ {
		qid, _ := d.InsertQuestion(&QuestionInput{RoomID: "r1", SkillKey: "eig", QType: "single", Title: fmt.Sprintf("q%d", i), PayloadJSON: "{}", DedupSignature: fmt.Sprint(i)})
		if err := d.ApplyRevealGrades("r1", "eig", qid, []RevealGrade{{UserID: ann, AnswerJSON: `{"choice":"A"}`, Score: 1.0}}); err != nil {
			t.Fatal(err)
		}
	}
	if g, _ := d.GetMisconception(row.ID); g.Status != NoteResolved {
		t.Fatalf("reveal path did not resolve: %+v", g)
	}
}

func TestDiagnosisClaimIsOnce(t *testing.T) {
	d, ann, _ := notesFixture(t)
	qid, _ := d.InsertQuestion(&QuestionInput{RoomID: "r1", SkillKey: "eig", QType: "single", Title: "q", PayloadJSON: "{}", DedupSignature: "x"})
	if ok, err := d.ClaimDiagnosis(qid, ann); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, _ := d.ClaimDiagnosis(qid, ann); ok {
		t.Fatal("second claim should fail")
	}
	_ = d.ReleaseDiagnosis(qid, ann)
	if ok, _ := d.ClaimDiagnosis(qid, ann); !ok {
		t.Fatal("claim after release should succeed")
	}
}

func TestListRecentMissesAndGeneratedCount(t *testing.T) {
	d, ann, bo := notesFixture(t)
	mk := func(skill string, score float64, user string) int64 {
		qid, _ := d.InsertQuestion(&QuestionInput{RoomID: "r1", SkillKey: skill, QType: "single", Title: "t", PayloadJSON: `{"type":"single"}`, DedupSignature: fmt.Sprint(time.Now().UnixNano())})
		_ = d.MarkQuestionRevealed(qid)
		sc, fb := score, "fb"
		_ = d.UpsertSubmission(&SubmissionInput{QuestionID: qid, UserID: user, AnswerJSON: `{"choice":"A"}`, IsLockedIn: true, Score: &sc, Feedback: &fb})
		return qid
	}
	var missIDs []int64
	for i := 0; i < 7; i++ {
		missIDs = append(missIDs, mk("eig", 0, ann))
	}
	mk("eig", 1.0, ann) // correct: not a miss
	mk("det", 0, ann)   // other skill
	mk("eig", 0, bo)    // other user
	got, err := d.ListRecentMisses("r1", ann, "eig", 5)
	if err != nil || len(got) != 5 {
		t.Fatalf("got %d misses, err %v", len(got), err)
	}
	if got[0].QuestionID != missIDs[6] || got[4].QuestionID != missIDs[2] {
		t.Fatalf("misses not newest-first: %v", got)
	}
	n, err := d.CountGeneratedQuestions("r1")
	if err != nil || n != 10 {
		t.Fatalf("CountGeneratedQuestions = %d, %v", n, err)
	}
}

func TestListUserClarifyMessagesOnlyOwnUserMessages(t *testing.T) {
	d, ann, bo := notesFixture(t)
	qid, _ := d.InsertQuestion(&QuestionInput{RoomID: "r1", SkillKey: "eig", QType: "single", Title: "q", PayloadJSON: "{}", DedupSignature: "c"})
	for i, u := range []*string{&ann, &bo, &ann} {
		_, _ = d.InsertClarifyMessage(&ClarifyInput{QuestionID: qid, UserID: u, SenderType: "user", SenderName: "x", Content: fmt.Sprintf("m%d", i)})
	}
	_, _ = d.InsertClarifyMessage(&ClarifyInput{QuestionID: qid, SenderType: "ai", SenderName: "AI", Content: "answer"})
	msgs, err := d.ListUserClarifyMessages(qid, ann, 5)
	if err != nil || len(msgs) != 2 || msgs[0].Content != "m0" || msgs[1].Content != "m2" {
		t.Fatalf("got %+v, %v", msgs, err)
	}
}

func TestMisconceptionNotesCascadeWithUser(t *testing.T) {
	d, ann, _ := notesFixture(t)
	_, _, _ = d.AddMisconception(ann, "r1", "eig", "some note about things here", 0)
	if _, err := d.sql.Exec(`DELETE FROM users WHERE id = ?`, ann); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = d.sql.QueryRow(`SELECT COUNT(*) FROM misconception_notes`).Scan(&n)
	if n != 0 {
		t.Fatalf("notes survived user deletion: %d", n)
	}
}
