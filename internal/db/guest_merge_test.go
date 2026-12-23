package db

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

type mergeFixture struct {
	d              *DB
	guest, account string
	qn             int
}

func newMergeFixture(t *testing.T) *mergeFixture {
	t.Helper()
	d, err := Open(filepath.Join(t.TempDir(), "merge.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	for _, id := range []string{"r1", "r2"} {
		if _, err := d.CreateRoom(&Room{ID: id, Title: id}); err != nil {
			t.Fatal(err)
		}
	}
	g, err := d.CreateUser("Sam", true)
	if err != nil {
		t.Fatal(err)
	}
	a, err := d.CreateAccountUser("sam", "Sam A", "hash")
	if err != nil {
		t.Fatal(err)
	}
	return &mergeFixture{d: d, guest: g.ID, account: a.ID}
}

func (f *mergeFixture) question(t *testing.T, room, skill string) int64 {
	t.Helper()
	f.qn++
	id, err := f.d.InsertQuestion(&QuestionInput{RoomID: room, Status: "completed", SkillKey: skill, Difficulty: 2, QType: "numeric", Title: "Q", PayloadJSON: "{}", DedupSignature: string(rune('a' + f.qn))})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *mergeFixture) answer(t *testing.T, user string, q int64, room, skill string, score *float64) {
	t.Helper()
	if err := f.d.UpsertSubmission(&SubmissionInput{QuestionID: q, UserID: user, AnswerJSON: `"` + user + `"`, IsLockedIn: true, Score: score}); err != nil {
		t.Fatal(err)
	}
	if score != nil {
		if err := f.d.UpdateUserSkillMastery(user, room, skill, *score, ""); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *mergeFixture) str(t *testing.T, query string, args ...any) string {
	t.Helper()
	var s sql.NullString
	if err := f.d.sql.QueryRow(query, args...).Scan(&s); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return s.String
}

func (f *mergeFixture) merge(t *testing.T) {
	t.Helper()
	if err := f.d.MergeGuest(f.guest, f.account); err != nil {
		t.Fatal(err)
	}
	if got := f.str(t, `SELECT COUNT(*) FROM users WHERE id = ?`, f.guest); got != "0" {
		t.Fatal("guest row still exists")
	}
	if got := f.str(t, `SELECT COUNT(*) FROM pragma_foreign_key_check`); got != "0" {
		t.Fatalf("%s broken foreign keys", got)
	}
}

func score(v float64) *float64 { return &v }

func TestMergeGuestSubmissionClashes(t *testing.T) {
	f := newMergeFixture(t)
	both, onlyGuest, draft := f.question(t, "r1", "s"), f.question(t, "r1", "s"), f.question(t, "r1", "s")
	f.answer(t, f.guest, both, "r1", "s", score(1))
	f.answer(t, f.account, both, "r1", "s", score(0))
	f.answer(t, f.guest, onlyGuest, "r1", "s", score(1))
	f.answer(t, f.guest, draft, "r1", "s", score(1))
	f.answer(t, f.account, draft, "r1", "s", nil)
	f.merge(t)

	owner := func(q int64) string {
		return f.str(t, `SELECT group_concat(answer_json) FROM submissions WHERE question_id = ?`, q)
	}
	if got := owner(both); got != `"`+f.account+`"` {
		t.Fatalf("answered as both: want the account's answer, got %s", got)
	}
	for _, q := range []int64{onlyGuest, draft} {
		if got := owner(q); got != `"`+f.guest+`"` {
			t.Fatalf("question %d: want the guest's scored answer moved, got %s", q, got)
		}
	}
	// 0 (kept) + 1 + 1: replayed from the three surviving answers.
	if got := f.str(t, `SELECT attempts FROM user_skill_mastery WHERE user_id = ? AND skill_key = 's'`, f.account); got != "3" {
		t.Fatalf("combined skill should count 3 answers, got %s", got)
	}
}

func TestMergeGuestMasteryWithoutAllAnswers(t *testing.T) {
	f := newMergeFixture(t)
	add := func(user, skill string, n int) {
		for i := 0; i < n; i++ {
			if err := f.d.UpdateUserSkillMastery(user, "r1", skill, 1, ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	add(f.guest, "guest_more", 5)
	add(f.account, "guest_more", 2)
	add(f.guest, "account_more", 2)
	add(f.account, "account_more", 5)
	add(f.guest, "guest_only", 1)
	f.merge(t)
	for skill, want := range map[string]string{"guest_more": "5", "account_more": "5", "guest_only": "1"} {
		if got := f.str(t, `SELECT attempts FROM user_skill_mastery WHERE user_id = ? AND skill_key = ?`, f.account, skill); got != want {
			t.Fatalf("%s: want %s attempts, got %s", skill, want, got)
		}
	}
}

func TestMergeGuestRolesNotesAndSessions(t *testing.T) {
	f := newMergeFixture(t)
	for _, m := range [][3]string{{"r1", f.guest, "guest"}, {"r2", f.guest, "guest"}, {"r1", f.account, "host"}} {
		if err := f.d.UpsertRoomMember(m[0], m[1], m[2]); err != nil {
			t.Fatal(err)
		}
	}
	note := func(user, text string) int64 {
		row, _, err := f.d.AddMisconception(user, "r1", "s", text, 0)
		if err != nil {
			t.Fatal(err)
		}
		return row.ID
	}
	dismissed := note(f.account, "Forgets to divide by the total probability of the evidence")
	if _, err := f.d.sql.Exec(`UPDATE misconception_notes SET status = 'dismissed' WHERE id = ?`, dismissed); err != nil {
		t.Fatal(err)
	}
	note(f.guest, "Forgets to divide by the total probability of the evidence")
	kept := note(f.guest, "Treats pairwise independence as mutual independence")
	if err := f.d.CreateScopedSession("tok", f.guest, "r1", 1<<40); err != nil {
		t.Fatal(err)
	}
	f.merge(t)

	if r1, r2 := f.str(t, `SELECT role FROM room_members WHERE room_id='r1' AND user_id=?`, f.account), f.str(t, `SELECT role FROM room_members WHERE room_id='r2' AND user_id=?`, f.account); r1 != "host" || r2 != "player" {
		t.Fatalf("roles: r1=%s r2=%s, want host and player", r1, r2)
	}
	if got := f.str(t, `SELECT group_concat(id) FROM misconception_notes WHERE user_id = ? AND status = 'active'`, f.account); got != f.str(t, `SELECT ?`, kept) {
		t.Fatalf("active notes %s, want only %d (the other was dismissed)", got, kept)
	}
	if got := f.str(t, `SELECT COUNT(*) FROM sessions`); got != "0" {
		t.Fatal("a device paired as the guest got into the account")
	}
}

func TestMergeGuestRefusesNonGuests(t *testing.T) {
	f := newMergeFixture(t)
	for _, c := range [][2]string{{f.account, f.account}, {f.account, f.guest}, {f.guest, f.guest}, {"nope", f.account}} {
		if err := f.d.MergeGuest(c[0], c[1]); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("merge %v: want ErrNoRows, got %v", c, err)
		}
	}
}
