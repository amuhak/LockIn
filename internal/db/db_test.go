package db

import (
	"database/sql"
	"errors"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openTestDB(t *testing.T) *DB {
	t.Helper()
	d, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) failed: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func TestOpenPragmasAndWAL(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	d, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open(file) failed: %v", err)
	}

	var fk int
	if err := d.SQL().QueryRow("PRAGMA foreign_keys;").Scan(&fk); err != nil {
		t.Fatalf("query foreign_keys: %v", err)
	}
	if fk != 1 {
		t.Fatalf("expected foreign_keys=1, got %d", fk)
	}

	var journal string
	if err := d.SQL().QueryRow("PRAGMA journal_mode;").Scan(&journal); err != nil {
		t.Fatalf("query journal_mode: %v", err)
	}
	if !strings.EqualFold(journal, "wal") {
		t.Fatalf("expected journal_mode=wal, got %q", journal)
	}

	var busy int
	if err := d.SQL().QueryRow("PRAGMA busy_timeout;").Scan(&busy); err != nil {
		t.Fatalf("query busy_timeout: %v", err)
	}
	if busy != 5000 {
		t.Fatalf("expected busy_timeout=5000, got %d", busy)
	}
	_ = d.Close()

	// Re-open existing file DB to ensure schema execution is idempotent.
	d2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("re-Open(file) failed: %v", err)
	}
	_ = d2.Close()

	// Verify :memory: handling.
	mem := openTestDB(t)
	var memJournal string
	if err := mem.SQL().QueryRow("PRAGMA journal_mode;").Scan(&memJournal); err != nil {
		t.Fatalf("query memory journal_mode: %v", err)
	}
	if !strings.EqualFold(memJournal, "memory") {
		t.Fatalf("expected :memory: journal_mode=memory, got %q", memJournal)
	}
}

func TestForeignKeyCascades(t *testing.T) {
	d := openTestDB(t)

	if _, err := d.EnsureDefaultRoom("r1", "CS 3251", "agent", "hash1"); err != nil {
		t.Fatalf("EnsureDefaultRoom: %v", err)
	}
	u, err := d.CreateUser("Alice", false)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if err := d.UpsertRoomMember("r1", u.ID, "host"); err != nil {
		t.Fatalf("UpsertRoomMember: %v", err)
	}

	qID, err := d.InsertQuestion(&QuestionInput{
		RoomID:         "r1",
		Status:         "buffered",
		SkillKey:       "tcp",
		Difficulty:     2,
		QType:          "numeric",
		Title:          "TCP RTO",
		PayloadJSON:    `{"title":"TCP RTO"}`,
		DedupSignature: "tcp rto",
	})
	if err != nil {
		t.Fatalf("InsertQuestion: %v", err)
	}
	score := 0.5
	if err := d.UpsertSubmission(&SubmissionInput{
		QuestionID: qID,
		UserID:     u.ID,
		AnswerJSON: `{"value":100}`,
		IsLockedIn: true,
		Score:      &score,
	}); err != nil {
		t.Fatalf("UpsertSubmission: %v", err)
	}
	if _, err := d.InsertClarifyMessage(&ClarifyInput{
		QuestionID: qID,
		UserID:     &u.ID,
		SenderType: "user",
		SenderName: u.DisplayName,
		Content:    "Why 148?",
	}); err != nil {
		t.Fatalf("InsertClarifyMessage: %v", err)
	}
	if _, err := d.InsertDirective("r1", u.ID, u.DisplayName, "Harder", nil); err != nil {
		t.Fatalf("InsertDirective: %v", err)
	}
	if err := d.UpdateUserSkillMastery(u.ID, "r1", "tcp", 0.5, "off by 4"); err != nil {
		t.Fatalf("UpdateUserSkillMastery: %v", err)
	}
	if err := d.UpsertReviewSchedule("r1", qID, 1); err != nil {
		t.Fatalf("UpsertReviewSchedule: %v", err)
	}

	if _, err := d.SQL().Exec(`DELETE FROM rooms WHERE id = ?`, "r1"); err != nil {
		t.Fatalf("delete room: %v", err)
	}

	tables := []string{
		"questions",
		"submissions",
		"clarify_messages",
		"directives",
		"user_skill_mastery",
		"review_schedule",
		"room_members",
	}
	for _, tbl := range tables {
		var count int
		if err := d.SQL().QueryRow("SELECT COUNT(*) FROM " + tbl).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", tbl, err)
		}
		if count != 0 {
			t.Fatalf("expected 0 rows in %s after room cascade delete, got %d", tbl, count)
		}
	}
}

func TestFTS5SyncTriggers(t *testing.T) {
	d := openTestDB(t)

	for _, rid := range []string{"r1", "r2"} {
		if _, err := d.EnsureDefaultRoom(rid, rid, "api", ""); err != nil {
			t.Fatalf("EnsureDefaultRoom(%s): %v", rid, err)
		}
		if _, err := d.SQL().Exec(`
			INSERT INTO sources (id, room_id, filename, tag, sha256, byte_size, storage_path, created_at)
			VALUES (?, ?, 'notes.md', 'notes', 'abc', 100, '/tmp/notes.md', ?)`,
			"src_"+rid, rid, time.Now().Unix(),
		); err != nil {
			t.Fatalf("insert source %s: %v", rid, err)
		}
	}

	res, err := d.SQL().Exec(`
		INSERT INTO source_chunks (source_id, room_id, skill_key, page_ref, heading, content)
		VALUES ('src_r1', 'r1', 'tcp', 'p.1', 'Congestion Control', 'TCP Reno uses AIMD window scaling.')`,
	)
	if err != nil {
		t.Fatalf("insert chunk r1: %v", err)
	}
	chunkR1ID, _ := res.LastInsertId()

	if _, err := d.SQL().Exec(`
		INSERT INTO source_chunks (source_id, room_id, skill_key, page_ref, heading, content)
		VALUES ('src_r2', 'r2', 'tcp', 'p.1', 'Congestion Control', 'TCP Reno fast retransmit on 3 dup ACKs.')`,
	); err != nil {
		t.Fatalf("insert chunk r2: %v", err)
	}

	countFTS := func(roomID, query string) int {
		var n int
		err := d.SQL().QueryRow(`
			SELECT COUNT(*) FROM source_chunks_fts
			WHERE source_chunks_fts MATCH ? AND room_id = ?`,
			query, roomID,
		).Scan(&n)
		if err != nil {
			t.Fatalf("fts query (%s, %s): %v", roomID, query, err)
		}
		return n
	}

	if got := countFTS("r1", "Reno"); got != 1 {
		t.Fatalf("expected 1 FTS hit for Reno in r1, got %d", got)
	}
	if got := countFTS("r2", "Reno"); got != 1 {
		t.Fatalf("expected 1 FTS hit for Reno in r2, got %d", got)
	}

	// Update r1 chunk content -> trigger source_chunks_au should delete old & index new.
	if _, err := d.SQL().Exec(`
		UPDATE source_chunks SET content = 'BBR paces packets using bottleneck bandwidth.' WHERE id = ?`,
		chunkR1ID,
	); err != nil {
		t.Fatalf("update chunk r1: %v", err)
	}

	if got := countFTS("r1", "Reno"); got != 0 {
		t.Fatalf("expected 0 FTS hits for Reno in r1 after update, got %d", got)
	}
	if got := countFTS("r1", "BBR"); got != 1 {
		t.Fatalf("expected 1 FTS hit for BBR in r1 after update, got %d", got)
	}
	if got := countFTS("r2", "Reno"); got != 1 {
		t.Fatalf("expected r2 Reno hit untouched, got %d", got)
	}

	// Delete r1 chunk -> trigger source_chunks_ad should remove it from FTS index.
	if _, err := d.SQL().Exec(`DELETE FROM source_chunks WHERE id = ?`, chunkR1ID); err != nil {
		t.Fatalf("delete chunk r1: %v", err)
	}
	if got := countFTS("r1", "BBR"); got != 0 {
		t.Fatalf("expected 0 FTS hits for BBR in r1 after delete, got %d", got)
	}
	if got := countFTS("r2", "Reno"); got != 1 {
		t.Fatalf("expected r2 Reno hit still present, got %d", got)
	}
}

func TestUsersSessionsAndRoomState(t *testing.T) {
	d := openTestDB(t)

	s1, err := d.GetOrCreateServerSecret()
	if err != nil || len(s1) != 32 {
		t.Fatalf("GetOrCreateServerSecret: len=%d err=%v", len(s1), err)
	}
	s2, err := d.GetOrCreateServerSecret()
	if err != nil || string(s1) != string(s2) {
		t.Fatalf("expected persisted secret to stay identical across calls")
	}

	room, err := d.EnsureDefaultRoom("default", "Default Room", "agent", "tokhash1")
	if err != nil {
		t.Fatalf("EnsureDefaultRoom: %v", err)
	}
	if room.State != "WAITING_FOR_Q" || room.TargetPolicy != "weakest_active" {
		t.Fatalf("unexpected room defaults: %+v", room)
	}
	if err := d.UpdateRoomTokenHash("default", "tokhash2"); err != nil {
		t.Fatalf("UpdateRoomTokenHash: %v", err)
	}
	qID := int64(42)
	rem := 90
	if err := d.UpdateRoomState("default", "PAUSED", &qID, &rem); err != nil {
		t.Fatalf("UpdateRoomState: %v", err)
	}
	gotRoom, err := d.GetRoom("default")
	if err != nil {
		t.Fatalf("GetRoom: %v", err)
	}
	if gotRoom.State != "PAUSED" || *gotRoom.CurrentQID != 42 || *gotRoom.TimerRemaining != 90 || *gotRoom.AgentTokenHash != "tokhash2" {
		t.Fatalf("unexpected updated room: %+v", gotRoom)
	}

	u1, err := d.CreateUser("Alice", false)
	if err != nil {
		t.Fatalf("CreateUser u1: %v", err)
	}
	u2, err := d.CreateUser("Bob", true)
	if err != nil {
		t.Fatalf("CreateUser u2: %v", err)
	}
	if err := d.UpsertRoomMember("default", u1.ID, "host"); err != nil {
		t.Fatalf("UpsertRoomMember u1: %v", err)
	}
	if err := d.UpsertRoomMember("default", u2.ID, "guest"); err != nil {
		t.Fatalf("UpsertRoomMember u2: %v", err)
	}
	if err := d.UpsertRoomMember("default", u2.ID, "player"); err != nil {
		t.Fatalf("UpsertRoomMember promote u2: %v", err)
	}

	found, err := d.FindUserByNameInRoom("default", "alice")
	if err != nil || found == nil || found.ID != u1.ID {
		t.Fatalf("FindUserByNameInRoom(alice) = (%+v, %v)", found, err)
	}
	members, err := d.ListRoomMembers("default")
	if err != nil || len(members) != 2 || members[1].Role != "player" {
		t.Fatalf("ListRoomMembers = (%+v, %v)", members, err)
	}

	now := time.Now().Unix()
	if err := d.CreateSession("hash_active", u2.ID, now+3600); err != nil {
		t.Fatalf("CreateSession active: %v", err)
	}
	if err := d.CreateSession("hash_expired", u2.ID, now-10); err != nil {
		t.Fatalf("CreateSession expired: %v", err)
	}
	sessUser, err := d.GetUserBySessionHash("hash_active", now)
	if err != nil || sessUser.ID != u2.ID {
		t.Fatalf("GetUserBySessionHash(active) = (%+v, %v)", sessUser, err)
	}
	if _, err := d.GetUserBySessionHash("hash_expired", now); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected sql.ErrNoRows for expired session, got %v", err)
	}
	if err := d.RebindSessionUser("hash_active", u1.ID); err != nil {
		t.Fatalf("RebindSessionUser: %v", err)
	}
	rebound, err := d.GetUserBySessionHash("hash_active", now)
	if err != nil || rebound.ID != u1.ID {
		t.Fatalf("expected rebound user %s, got (%+v, %v)", u1.ID, rebound, err)
	}
}

func TestQuestionsSubmissionsClarifyDirectives(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.EnsureDefaultRoom("r1", "Room 1", "agent", ""); err != nil {
		t.Fatalf("EnsureDefaultRoom: %v", err)
	}
	u1, err := d.CreateUser("Alice", false)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	q1ID, err := d.InsertQuestion(&QuestionInput{
		RoomID: "r1", SkillKey: "dns", Difficulty: 2, QType: "single",
		Title: "Q1", PayloadJSON: `{"title":"Q1"}`, DedupSignature: "dns q1",
	})
	if err != nil {
		t.Fatalf("InsertQuestion q1: %v", err)
	}
	q2ID, err := d.InsertQuestion(&QuestionInput{
		RoomID: "r1", SkillKey: "tcp", Difficulty: 3, QType: "numeric",
		Title: "Q2", PayloadJSON: `{"title":"Q2"}`, DedupSignature: "tcp q2",
	})
	if err != nil {
		t.Fatalf("InsertQuestion q2: %v", err)
	}
	if _, err := d.InsertQuestion(&QuestionInput{
		RoomID: "r1", SkillKey: "udp", Difficulty: 1, QType: "single",
		Title: "Q3", PayloadJSON: `{"title":"Q3"}`, DedupSignature: "udp q3",
	}); err != nil {
		t.Fatalf("InsertQuestion q3: %v", err)
	}

	if cnt, err := d.CountBufferedQuestions("r1"); err != nil || cnt != 3 {
		t.Fatalf("CountBufferedQuestions = (%d, %v), want 3", cnt, err)
	}
	popped, err := d.PopNextBufferedQuestion("r1")
	if err != nil || popped == nil || popped.ID != q1ID || popped.SeqNum == nil || *popped.SeqNum != 1 || popped.Status != "active" {
		t.Fatalf("PopNextBufferedQuestion = (%+v, %v)", popped, err)
	}
	if err := d.MarkQuestionRevealed(q1ID); err != nil {
		t.Fatalf("MarkQuestionRevealed: %v", err)
	}
	if err := d.ActivateQuestion("r1", q2ID); err != nil {
		t.Fatalf("ActivateQuestion: %v", err)
	}
	q2, err := d.GetQuestion(q2ID)
	if err != nil || q2.SeqNum == nil || *q2.SeqNum != 2 || q2.Status != "active" {
		t.Fatalf("GetQuestion(q2) = (%+v, %v)", q2, err)
	}

	flushed, err := d.FlushBufferedQuestions("r1")
	if err != nil || flushed != 1 {
		t.Fatalf("FlushBufferedQuestions = (%d, %v), want 1", flushed, err)
	}
	if empty, err := d.PopNextBufferedQuestion("r1"); err != nil || empty != nil {
		t.Fatalf("expected (nil, nil) on empty buffer, got (%+v, %v)", empty, err)
	}
	dedups, err := d.ListRecentDedupInfo("r1", 10)
	if err != nil || len(dedups) != 2 {
		t.Fatalf("ListRecentDedupInfo = (%+v, %v), want 2 non-flushed", dedups, err)
	}
	revealed, err := d.ListRevealedQuestions("r1", 10)
	if err != nil || len(revealed) != 1 || revealed[0].ID != q1ID {
		t.Fatalf("ListRevealedQuestions = (%+v, %v)", revealed, err)
	}

	// Submissions & user score summary
	if err := d.UpsertSubmission(&SubmissionInput{
		QuestionID: q1ID, UserID: u1.ID, AnswerJSON: `{"choice":"A"}`, IsLockedIn: false,
	}); err != nil {
		t.Fatalf("UpsertSubmission draft: %v", err)
	}
	s1 := 1.0
	fb := "Exact"
	if err := d.UpsertSubmission(&SubmissionInput{
		QuestionID: q1ID, UserID: u1.ID, AnswerJSON: `{"choice":"B"}`, IsLockedIn: true, Score: &s1, Feedback: &fb,
	}); err != nil {
		t.Fatalf("UpsertSubmission graded: %v", err)
	}
	subs, err := d.ListSubmissionsForQuestion(q1ID)
	if err != nil || len(subs) != 1 || !subs[0].IsLockedIn || *subs[0].Score != 1.0 {
		t.Fatalf("ListSubmissionsForQuestion = (%+v, %v)", subs, err)
	}
	scores, err := d.GetRoomUserScores("r1")
	if err != nil || scores[u1.ID].Answered != 1 || scores[u1.ID].Correct != 1 || scores[u1.ID].TotalScore != 1.0 {
		t.Fatalf("GetRoomUserScores = (%+v, %v)", scores, err)
	}

	// Clarify pending detection
	c1, err := d.InsertClarifyMessage(&ClarifyInput{
		QuestionID: q1ID, UserID: &u1.ID, SenderType: "user", SenderName: "Alice", Content: "Why B?",
	})
	if err != nil {
		t.Fatalf("InsertClarifyMessage user: %v", err)
	}
	pending, err := d.GetLatestPendingClarify("r1")
	if err != nil || pending == nil || pending.ID != c1.ID {
		t.Fatalf("GetLatestPendingClarify = (%+v, %v)", pending, err)
	}
	if _, err := d.InsertClarifyMessage(&ClarifyInput{
		QuestionID: q1ID, SenderType: "ai", SenderName: "Coach", Content: "Because RFC...",
	}); err != nil {
		t.Fatalf("InsertClarifyMessage ai: %v", err)
	}
	pendingAfterAI, err := d.GetLatestPendingClarify("r1")
	if err != nil || pendingAfterAI != nil {
		t.Fatalf("expected no pending clarify after ai reply, got (%+v, %v)", pendingAfterAI, err)
	}
	msgs, err := d.ListClarifyMessages(q1ID)
	if err != nil || len(msgs) != 2 {
		t.Fatalf("ListClarifyMessages = (%+v, %v)", msgs, err)
	}

	// Directives decrement & deactivate
	rem2 := 2
	dTemp, err := d.InsertDirective("r1", u1.ID, "Alice", "Shorter", &rem2)
	if err != nil {
		t.Fatalf("InsertDirective temp: %v", err)
	}
	dPin, err := d.InsertDirective("r1", u1.ID, "Alice", "Numeric only", nil)
	if err != nil {
		t.Fatalf("InsertDirective pin: %v", err)
	}
	if err := d.DecrementDirectiveCounts("r1"); err != nil {
		t.Fatalf("DecrementDirectiveCounts 1: %v", err)
	}
	active, err := d.ListActiveDirectives("r1")
	if err != nil || len(active) != 2 || *active[0].Remaining != 1 || active[1].Remaining != nil {
		t.Fatalf("ListActiveDirectives after 1st dec = (%+v, %v)", active, err)
	}
	if err := d.DecrementDirectiveCounts("r1"); err != nil {
		t.Fatalf("DecrementDirectiveCounts 2: %v", err)
	}
	active, err = d.ListActiveDirectives("r1")
	if err != nil || len(active) != 1 || active[0].ID != dPin.ID {
		t.Fatalf("expected only pinned directive after 2nd dec, got (%+v, %v)", active, err)
	}
	_ = dTemp
	if err := d.DeactivateDirective("r1", dPin.ID); err != nil {
		t.Fatalf("DeactivateDirective: %v", err)
	}
	active, err = d.ListActiveDirectives("r1")
	if err != nil || len(active) != 0 {
		t.Fatalf("expected 0 active directives, got (%+v, %v)", active, err)
	}
}

func TestEMAMasteryAndHysteresis(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.EnsureDefaultRoom("r1", "Room 1", "api", ""); err != nil {
		t.Fatalf("EnsureDefaultRoom: %v", err)
	}
	u, err := d.CreateUser("Alice", false)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// Turn 1: m0=0.30, score=1.0 -> m = 0.75*0.30 + 0.25*1.0 = 0.475, consec_high=1, diff=2
	if err := d.UpdateUserSkillMastery(u.ID, "r1", "tcp", 1.0, ""); err != nil {
		t.Fatalf("UpdateUserSkillMastery 1: %v", err)
	}
	rows, err := d.ListRoomMastery("r1")
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListRoomMastery 1: (%+v, %v)", rows, err)
	}
	if math.Abs(rows[0].Mastery-0.475) > 1e-9 || rows[0].Difficulty != 2 || rows[0].ConsecHigh != 1 {
		t.Fatalf("turn 1 unexpected: %+v", rows[0])
	}

	// Turn 2: score=1.0 -> m = 0.60625, consec_high>=2 triggers diff 2 -> 3
	if err := d.UpdateUserSkillMastery(u.ID, "r1", "tcp", 1.0, ""); err != nil {
		t.Fatalf("UpdateUserSkillMastery 2: %v", err)
	}
	rows, _ = d.ListRoomMastery("r1")
	if math.Abs(rows[0].Mastery-0.60625) > 1e-9 || rows[0].Difficulty != 3 {
		t.Fatalf("turn 2 unexpected: %+v", rows[0])
	}

	// Drive mastery >= 0.80 to climb up to difficulty 5 (clamped at 5).
	for i := 0; i < 6; i++ {
		if err := d.UpdateUserSkillMastery(u.ID, "r1", "tcp", 1.0, ""); err != nil {
			t.Fatalf("UpdateUserSkillMastery climb %d: %v", i, err)
		}
	}
	rows, _ = d.ListRoomMastery("r1")
	if rows[0].Difficulty != 5 || rows[0].Mastery < 0.80 {
		t.Fatalf("expected difficulty=5 and mastery>=0.80, got %+v", rows[0])
	}

	// 2 consecutive misses (score=0.0) should step difficulty down via consec_low>=2 even before m<=0.35.
	for i := 0; i < 2; i++ {
		if err := d.UpdateUserSkillMastery(u.ID, "r1", "tcp", 0.0, "forgot slow start"); err != nil {
			t.Fatalf("UpdateUserSkillMastery miss %d: %v", i, err)
		}
	}
	rows, _ = d.ListRoomMastery("r1")
	if rows[0].Difficulty != 4 || rows[0].LastMissNote == nil || *rows[0].LastMissNote != "forgot slow start" {
		t.Fatalf("expected difficulty=4 and miss note, got %+v", rows[0])
	}

	// Repeated misses drop difficulty down to 1 (clamped at 1).
	for i := 0; i < 8; i++ {
		if err := d.UpdateUserSkillMastery(u.ID, "r1", "tcp", 0.0, "missed again"); err != nil {
			t.Fatalf("UpdateUserSkillMastery drop %d: %v", i, err)
		}
	}
	rows, _ = d.ListRoomMastery("r1")
	if rows[0].Difficulty != 1 || rows[0].Mastery > 0.35 {
		t.Fatalf("expected difficulty=1 and mastery<=0.35, got %+v", rows[0])
	}
}

func TestSpacedRepetitionSchedule(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.EnsureDefaultRoom("r1", "Room 1", "api", ""); err != nil {
		t.Fatalf("EnsureDefaultRoom: %v", err)
	}
	qID, err := d.InsertQuestion(&QuestionInput{
		RoomID: "r1", SkillKey: "tcp", Difficulty: 2, QType: "numeric",
		Title: "SR Q", PayloadJSON: `{}`, DedupSignature: "sr q",
	})
	if err != nil {
		t.Fatalf("InsertQuestion: %v", err)
	}

	// Box 1: +4
	if err := d.UpsertReviewSchedule("r1", qID, 10); err != nil {
		t.Fatalf("UpsertReviewSchedule: %v", err)
	}
	if due, err := d.CountDueReviews("r1", 13); err != nil || due != 0 {
		t.Fatalf("CountDueReviews(13) = (%d, %v), want 0", due, err)
	}
	if due, err := d.CountDueReviews("r1", 14); err != nil || due != 1 {
		t.Fatalf("CountDueReviews(14) = (%d, %v), want 1", due, err)
	}

	// Box 1 -> Box 2: +12
	if err := d.AdvanceOrClearReviewSchedule("r1", qID, true, 14); err != nil {
		t.Fatalf("Advance box 1->2: %v", err)
	}
	if due, _ := d.CountDueReviews("r1", 25); due != 0 {
		t.Fatalf("expected not due at seq 25, got %d", due)
	}
	if due, _ := d.CountDueReviews("r1", 26); due != 1 {
		t.Fatalf("expected due at seq 26, got %d", due)
	}

	// Box 2 -> Box 3: +30
	if err := d.AdvanceOrClearReviewSchedule("r1", qID, true, 26); err != nil {
		t.Fatalf("Advance box 2->3: %v", err)
	}
	if due, _ := d.CountDueReviews("r1", 55); due != 0 {
		t.Fatalf("expected not due at seq 55, got %d", due)
	}
	if due, _ := d.CountDueReviews("r1", 56); due != 1 {
		t.Fatalf("expected due at seq 56, got %d", due)
	}

	// Incorrect resets back to Box 1: +4
	if err := d.AdvanceOrClearReviewSchedule("r1", qID, false, 56); err != nil {
		t.Fatalf("Reset to box 1: %v", err)
	}
	if due, _ := d.CountDueReviews("r1", 59); due != 0 {
		t.Fatalf("expected not due at seq 59, got %d", due)
	}
	if due, _ := d.CountDueReviews("r1", 60); due != 1 {
		t.Fatalf("expected due at seq 60, got %d", due)
	}

	// Promote 1 -> 2 -> 3 -> cleared
	if err := d.AdvanceOrClearReviewSchedule("r1", qID, true, 60); err != nil {
		t.Fatalf("Advance 1->2: %v", err)
	}
	if err := d.AdvanceOrClearReviewSchedule("r1", qID, true, 72); err != nil {
		t.Fatalf("Advance 2->3: %v", err)
	}
	if err := d.AdvanceOrClearReviewSchedule("r1", qID, true, 102); err != nil {
		t.Fatalf("Clear box 3: %v", err)
	}
	if due, _ := d.CountDueReviews("r1", 10000); due != 0 {
		t.Fatalf("expected review cleared after box 3, got due=%d", due)
	}
}
