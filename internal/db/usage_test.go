package db

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/usage"
)

func usageRec(roomID, userID, purpose string, prompt, completion int) usage.Record {
	return usage.Record{
		Tag:          usage.Tag{RoomID: roomID, UserID: userID, Purpose: purpose},
		Model:        "m",
		PromptTokens: prompt, CompletionTokens: completion, OK: true,
	}
}

type usageFixture struct {
	d            *DB
	alice, bob   *User
	roomA, roomB *Room
}

func newUsageFixture(t *testing.T) usageFixture {
	t.Helper()
	d := openTestDB(t)
	alice, err := d.CreateAccountUser("alice", "Alice A", "pw")
	if err != nil {
		t.Fatal(err)
	}
	bob, err := d.CreateAccountUser("bob", "Bob B", "pw")
	if err != nil {
		t.Fatal(err)
	}
	ra, err := d.CreateRoom(&Room{ID: "room-a", OwnerID: &alice.ID, Title: "Alpha Room"})
	if err != nil {
		t.Fatal(err)
	}
	rb, err := d.CreateRoom(&Room{ID: "room-b", OwnerID: &bob.ID, Title: "Beta Room"})
	if err != nil {
		t.Fatal(err)
	}
	return usageFixture{d: d, alice: alice, bob: bob, roomA: ra, roomB: rb}
}

// answer inserts a revealed question in roomID with one scored submission per (user, score).
func (f usageFixture) answer(t *testing.T, roomID string, scores map[string]float64) {
	t.Helper()
	qid, err := f.d.InsertQuestion(&QuestionInput{
		RoomID: roomID, Status: "revealed", SkillKey: "s", Difficulty: 1, QType: "numeric",
		Title: "Q", PayloadJSON: "{}", DedupSignature: fmt.Sprintf("sig-%s-%d", roomID, time.Now().UnixNano()),
	})
	if err != nil {
		t.Fatal(err)
	}
	for uid, sc := range scores {
		sc := sc
		if err := f.d.UpsertSubmission(&SubmissionInput{QuestionID: qid, UserID: uid, AnswerJSON: "{}", IsLockedIn: true, Score: &sc}); err != nil {
			t.Fatal(err)
		}
	}
}

func totalFor(list []PurposeTokens, purpose string) PurposeTokens {
	for _, p := range list {
		if p.Purpose == purpose {
			return p
		}
	}
	return PurposeTokens{}
}

func TestRecordUsageStoresAttributionAndNullsUnknownIDs(t *testing.T) {
	f := newUsageFixture(t)
	f.d.RecordUsage(usageRec("room-a", f.alice.ID, "clarify", 10, 2))
	f.d.RecordUsage(usageRec("no-such-room", "no-such-user", "generate", 5, 1)) // FK-safe: stored without links
	f.d.RecordUsage(usage.Record{Tag: usage.Tag{Purpose: "vision"}})            // 0 tokens, not ok

	rows, err := f.d.sql.Query(`SELECT COALESCE(room_id,''), room_title, COALESCE(user_id,''), purpose, prompt_tokens, completion_tokens, ok FROM llm_usage ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type row struct {
		room, title, user, purpose string
		p, c, ok                   int
	}
	var got []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.room, &r.title, &r.user, &r.purpose, &r.p, &r.c, &r.ok); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	want := []row{
		{"room-a", "Alpha Room", f.alice.ID, "clarify", 10, 2, 1},
		{"", "", "", "generate", 5, 1, 1},
		{"", "", "", "vision", 0, 0, 0},
	}
	if len(got) != len(want) {
		t.Fatalf("rows = %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestMyStatsCountsAnsweredCorrectAndOwnTokens(t *testing.T) {
	f := newUsageFixture(t)
	f.answer(t, "room-a", map[string]float64{f.alice.ID: 1.0, f.bob.ID: 0.4})
	f.answer(t, "room-a", map[string]float64{f.alice.ID: 0.5})
	f.answer(t, "room-b", map[string]float64{f.alice.ID: 1.0})
	// An unscored (locked, not yet graded) submission is not "answered".
	qid, _ := f.d.InsertQuestion(&QuestionInput{RoomID: "room-b", Status: "active", QType: "numeric", Title: "U", PayloadJSON: "{}", DedupSignature: "unscored"})
	_ = f.d.UpsertSubmission(&SubmissionInput{QuestionID: qid, UserID: f.alice.ID, AnswerJSON: "{}", IsLockedIn: true})

	f.d.RecordUsage(usageRec("room-a", f.alice.ID, "clarify", 100, 10))
	f.d.RecordUsage(usageRec("room-b", f.alice.ID, "clarify", 50, 5))
	f.d.RecordUsage(usageRec("room-a", f.alice.ID, "diagnose", 30, 3))
	f.d.RecordUsage(usageRec("room-a", f.bob.ID, "clarify", 999, 99)) // someone else's
	f.d.RecordUsage(usageRec("room-a", "", "generate", 777, 77))      // nobody's

	st, err := f.d.GetMyStats(f.alice.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Answered != 3 || st.Correct != 2 {
		t.Errorf("answered/correct = %d/%d, want 3/2", st.Answered, st.Correct)
	}
	if c := totalFor(st.Tokens, "clarify"); c.Calls != 2 || c.PromptTokens != 150 || c.CompletionTokens != 15 {
		t.Errorf("clarify = %+v", c)
	}
	if d := totalFor(st.Tokens, "diagnose"); d.Calls != 1 || d.PromptTokens != 30 {
		t.Errorf("diagnose = %+v", d)
	}
	if g := totalFor(st.Tokens, "generate"); g.Calls != 0 {
		t.Errorf("shared generation leaked into a user's own stats: %+v", g)
	}
	if len(st.Daily) != statsDays {
		t.Fatalf("daily has %d days, want %d zero-filled", len(st.Daily), statsDays)
	}
	last := st.Daily[len(st.Daily)-1]
	if last.Day != time.Now().UTC().Format("2006-01-02") || last.Calls != 3 || last.PromptTokens != 180 {
		t.Errorf("today = %+v, want 3 calls / 180 prompt tokens", last)
	}
	if st.Daily[0].Calls != 0 {
		t.Errorf("oldest day should be empty: %+v", st.Daily[0])
	}

	empty, err := f.d.GetMyStats("nobody")
	if err != nil || empty.Answered != 0 || len(empty.Tokens) != 0 || len(empty.Daily) != statsDays {
		t.Errorf("unknown user = %+v, %v", empty, err)
	}
}

func TestDailyTokensWindowIsThirtyUTCDays(t *testing.T) {
	f := newUsageFixture(t)
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	ins := func(at time.Time, p int) {
		if _, err := f.d.sql.Exec(`INSERT INTO llm_usage (created_at, purpose, prompt_tokens) VALUES (?, 'generate', ?)`, at.Unix(), p); err != nil {
			t.Fatal(err)
		}
	}
	ins(now.AddDate(0, 0, -29), 1)                        // oldest day in the window
	ins(now.AddDate(0, 0, -30), 1000)                     // just outside
	ins(time.Date(2026, 12, 19, 0, 0, 1, 0, time.UTC), 7) // today, early
	days, err := f.d.dailyTokens(now, "1 = 1")
	if err != nil {
		t.Fatal(err)
	}
	if len(days) != 30 || days[0].Day != "2026-11-20" || days[29].Day != "2026-12-19" {
		t.Fatalf("window = %s..%s (%d days)", days[0].Day, days[len(days)-1].Day, len(days))
	}
	if days[0].PromptTokens != 1 || days[29].PromptTokens != 7 {
		t.Errorf("edges = %+v / %+v", days[0], days[29])
	}
	var sum int64
	for _, d := range days {
		sum += d.PromptTokens
	}
	if sum != 8 {
		t.Errorf("sum = %d, the 30-days-ago row must be excluded", sum)
	}
}

func TestAdminStatsPerUserRoomAndTotals(t *testing.T) {
	f := newUsageFixture(t)
	f.answer(t, "room-a", map[string]float64{f.alice.ID: 1.0, f.bob.ID: 0.0})
	f.answer(t, "room-b", map[string]float64{f.bob.ID: 1.0})
	guest, _ := f.d.CreateUser("Idle Guest", true) // guests without activity are not listed

	f.d.RecordUsage(usageRec("room-a", "", "generate", 1000, 500))
	f.d.RecordUsage(usageRec("room-a", "", "verify", 200, 20))
	f.d.RecordUsage(usageRec("room-a", f.alice.ID, "clarify", 40, 4))
	f.d.RecordUsage(usageRec("room-b", f.bob.ID, "diagnose", 60, 6))
	f.d.RecordUsage(usageRec("", "", "bench", 1, 1))

	st, err := f.d.GetAdminStats()
	if err != nil {
		t.Fatal(err)
	}
	if g := totalFor(st.Totals, "generate"); g.Calls != 1 || g.PromptTokens != 1000 || g.CompletionTokens != 500 {
		t.Errorf("generate total = %+v", g)
	}
	var calls int64
	for _, p := range st.Totals {
		calls += p.Calls
	}
	if calls != 5 {
		t.Errorf("total calls = %d, want 5 (roomless bench included)", calls)
	}

	users := map[string]AdminUserStats{}
	for _, u := range st.Users {
		users[u.Username+"|"+u.DisplayName] = u
	}
	if _, ok := users["|Idle Guest"]; ok || guest == nil {
		t.Errorf("idle guest listed: %+v", users)
	}
	a, b := users["alice|Alice A"], users["bob|Bob B"]
	if a.Answered != 1 || a.Correct != 1 || a.Calls != 1 || a.PromptTokens != 40 || a.LastActivity == 0 {
		t.Errorf("alice = %+v", a)
	}
	if b.Answered != 2 || b.Correct != 1 || b.Calls != 1 || b.CompletionTokens != 6 {
		t.Errorf("bob = %+v", b)
	}

	if len(st.Rooms) != 2 || st.Rooms[0].RoomID != "room-a" {
		t.Fatalf("rooms = %+v, want room-a (most tokens) first", st.Rooms)
	}
	ra := st.Rooms[0]
	if ra.Title != "Alpha Room" || ra.Owner != "alice" || ra.Generated != 1 || ra.Answered != 2 || ra.Correct != 1 || ra.Calls != 3 {
		t.Errorf("room-a = %+v", ra)
	}
	if g := totalFor(ra.Tokens, "generate"); g.PromptTokens != 1000 {
		t.Errorf("room-a generate tokens = %+v", ra.Tokens)
	}
	if ra.PromptTokens != 1240 || ra.CompletionTokens != 524 {
		t.Errorf("room-a token totals = %+v", ra.TokenTotals)
	}
}

func TestTotalsSurviveRoomAndUserDeletion(t *testing.T) {
	f := newUsageFixture(t)
	f.d.RecordUsage(usageRec("room-a", f.alice.ID, "clarify", 100, 10))
	f.d.RecordUsage(usageRec("room-a", "", "generate", 400, 40))

	if err := f.d.DeleteRoom("room-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.sql.Exec(`DELETE FROM users WHERE id = ?`, f.alice.ID); err != nil {
		t.Fatal(err)
	}

	st, err := f.d.GetAdminStats()
	if err != nil {
		t.Fatal(err)
	}
	if g := totalFor(st.Totals, "generate"); g.PromptTokens != 400 {
		t.Errorf("generate total after delete = %+v", g)
	}
	if c := totalFor(st.Totals, "clarify"); c.PromptTokens != 100 {
		t.Errorf("clarify total after delete = %+v", c)
	}
	var deleted *AdminRoomStats
	for i := range st.Rooms {
		if st.Rooms[i].Deleted {
			deleted = &st.Rooms[i]
		}
	}
	if deleted == nil || deleted.Title != "Alpha Room" || deleted.RoomID != "" || deleted.PromptTokens != 500 || deleted.Calls != 2 {
		t.Fatalf("deleted room row = %+v (rooms %+v)", deleted, st.Rooms)
	}
	var n int
	if err := f.d.sql.QueryRow(`SELECT COUNT(*) FROM llm_usage WHERE room_id IS NULL AND user_id IS NULL`).Scan(&n); err != nil || n != 2 {
		t.Errorf("rows with both links nulled = %d (%v), want 2", n, err)
	}
}

// llm_usage is additive: opening a database created before it exists keeps every other row.
func TestLLMUsageTableAddedToExistingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pre-usage.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := d.CreateAccountUser("keeper", "Keeper", "pw")
	if _, err := d.sql.Exec(`DROP TABLE llm_usage`); err != nil {
		t.Fatal(err)
	}
	_ = d.Close()

	d2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen without llm_usage: %v", err)
	}
	defer d2.Close()
	if got, err := d2.GetUser(u.ID); err != nil || got.DisplayName != "Keeper" {
		t.Fatalf("existing user lost: %+v %v", got, err)
	}
	d2.RecordUsage(usageRec("", u.ID, "clarify", 1, 1))
	if st, err := d2.GetMyStats(u.ID); err != nil || len(st.Tokens) != 1 {
		t.Fatalf("stats after additive create: %+v %v", st, err)
	}
}

func TestRecordUsageOnClosedDBDoesNotPanic(t *testing.T) {
	d, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
	d.RecordUsage(usageRec("r", "u", "clarify", 1, 1)) // logs, returns
}
