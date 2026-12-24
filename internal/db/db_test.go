package db

import (
	"database/sql"
	"errors"
	"fmt"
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
	if room.State != "WAITING_FOR_Q" || room.TargetPolicy != DefaultTargetPolicy {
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
	if err := d.RebindSessionUser("hash_active", u1.ID, ""); err != nil {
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

func TestAccountsSessionsAndCrossRoomMastery(t *testing.T) {
	d := openTestDB(t)

	u1, err := d.CreateAccountUser("Alice", "Alice Smith", "argon2id$hash1")
	if err != nil {
		t.Fatalf("CreateAccountUser: %v", err)
	}
	if u1.IsGuest || u1.Username == nil || *u1.Username != "Alice" {
		t.Fatalf("unexpected user: %+v", u1)
	}

	if _, err := d.CreateAccountUser("alice", "Alice Clone", "argon2id$hash2"); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict on case-insensitive duplicate username, got %v", err)
	}

	got, err := d.GetUserByUsername("ALICE")
	if err != nil || got.ID != u1.ID || got.DisplayName != "Alice Smith" {
		t.Fatalf("GetUserByUsername(ALICE) = (%+v, %v)", got, err)
	}
	if _, err := d.GetUserByUsername("nobody"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected sql.ErrNoRows for unknown username, got %v", err)
	}

	now := time.Now().Unix()
	if err := d.CreateSession("tok_hash_1", u1.ID, now+3600); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := d.DeleteSession("tok_hash_1"); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, err := d.GetUserBySessionHash("tok_hash_1", now); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected sql.ErrNoRows after DeleteSession, got %v", err)
	}
	// Idempotent delete
	if err := d.DeleteSession("tok_hash_1"); err != nil {
		t.Fatalf("DeleteSession idempotent: %v", err)
	}

	if _, err := d.EnsureDefaultRoom("r1", "Room 1", "api", ""); err != nil {
		t.Fatalf("EnsureDefaultRoom r1: %v", err)
	}
	if _, err := d.EnsureDefaultRoom("r2", "Room 2", "api", ""); err != nil {
		t.Fatalf("EnsureDefaultRoom r2: %v", err)
	}
	if err := d.UpdateUserSkillMastery(u1.ID, "r1", "tcp", 1.0, ""); err != nil {
		t.Fatalf("UpdateUserSkillMastery r1: %v", err)
	}
	if err := d.UpdateUserSkillMastery(u1.ID, "r2", "dns", 0.0, "glue record"); err != nil {
		t.Fatalf("UpdateUserSkillMastery r2: %v", err)
	}

	cross, err := d.ListUserCrossRoomMastery(u1.ID)
	if err != nil || len(cross) != 2 {
		t.Fatalf("ListUserCrossRoomMastery = (%+v, %v), want 2", cross, err)
	}
}

func TestMultiRoomCRUD(t *testing.T) {
	d := openTestDB(t)

	owner, err := d.CreateAccountUser("host1", "Host One", "pw1")
	if err != nil {
		t.Fatalf("CreateAccountUser owner: %v", err)
	}
	member, err := d.CreateAccountUser("player1", "Player One", "pw2")
	if err != nil {
		t.Fatalf("CreateAccountUser member: %v", err)
	}

	r1, err := d.CreateRoom(&Room{
		ID:        "r-first",
		OwnerID:   &owner.ID,
		Title:     "First Room",
		CreatedAt: 100,
	})
	if err != nil {
		t.Fatalf("CreateRoom r1: %v", err)
	}
	if r1.TargetPolicy != DefaultTargetPolicy || r1.BrainMode != "agent" || r1.State != "WAITING_FOR_Q" {
		t.Fatalf("unexpected CreateRoom defaults: %+v", r1)
	}
	if _, err := d.CreateRoom(&Room{ID: "r-first", Title: "Dup"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict on duplicate room ID, got %v", err)
	}

	r2, err := d.CreateRoom(&Room{
		ID:        "r-second",
		Title:     "Second Room",
		BrainMode: "hybrid",
		CreatedAt: 200,
	})
	if err != nil {
		t.Fatalf("CreateRoom r2: %v", err)
	}
	r3, err := d.CreateRoom(&Room{
		ID:        "r-third",
		Title:     "Third Room",
		CreatedAt: 300,
	})
	if err != nil {
		t.Fatalf("CreateRoom r3: %v", err)
	}

	if err := d.UpsertRoomMember(r2.ID, member.ID, "player"); err != nil {
		t.Fatalf("UpsertRoomMember: %v", err)
	}
	if err := d.UpsertRoomMember(r2.ID, owner.ID, "player"); err != nil {
		t.Fatalf("UpsertRoomMember owner in r2: %v", err)
	}

	allRooms, err := d.ListRooms()
	if err != nil || len(allRooms) != 3 {
		t.Fatalf("ListRooms = (%+v, %v)", allRooms, err)
	}
	if allRooms[0].ID != r3.ID || allRooms[1].ID != r2.ID || allRooms[2].ID != r1.ID {
		t.Fatalf("expected created_at DESC order, got %+v", allRooms)
	}

	ownerRooms, err := d.ListRoomsForUser(owner.ID)
	if err != nil || len(ownerRooms) != 2 || ownerRooms[0].ID != r2.ID || ownerRooms[1].ID != r1.ID {
		t.Fatalf("ListRoomsForUser(owner) = (%+v, %v)", ownerRooms, err)
	}
	memberRooms, err := d.ListRoomsForUser(member.ID)
	if err != nil || len(memberRooms) != 1 || memberRooms[0].ID != r2.ID {
		t.Fatalf("ListRoomsForUser(member) = (%+v, %v)", memberRooms, err)
	}

	newTitle := "Updated Title"
	newPolicy := "rotating_focus"
	allowGuests := false
	allowUploads := true
	ownerOnly := true
	llmCfg := `{"model":"gpt-4o-mini"}`
	updated, err := d.UpdateRoomSettings(r1.ID, &newTitle, nil, &newPolicy, &allowGuests, &allowUploads, &ownerOnly, nil, &llmCfg)
	if err != nil {
		t.Fatalf("UpdateRoomSettings: %v", err)
	}
	if updated.Title != newTitle || updated.TargetPolicy != newPolicy || updated.BrainMode != "agent" ||
		updated.AllowGuests || !updated.AllowGuestUploads || !updated.OwnerOnlyDownloads || updated.LLMConfigJSON == nil || *updated.LLMConfigJSON != llmCfg {
		t.Fatalf("unexpected updated room: %+v", updated)
	}

	emptyCfg := ""
	cleared, err := d.UpdateRoomSettings(r1.ID, nil, nil, nil, nil, nil, nil, nil, &emptyCfg)
	if err != nil || cleared.LLMConfigJSON != nil {
		t.Fatalf("expected cleared LLMConfigJSON, got (%+v, %v)", cleared, err)
	}
	if !cleared.OwnerOnlyDownloads {
		t.Fatal("a nil ownerOnlyDownloads must leave the flag unchanged")
	}
	if _, err := d.UpdateRoomSettings("missing-room", &newTitle, nil, nil, nil, nil, nil, nil, nil); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected sql.ErrNoRows for missing room, got %v", err)
	}

	if err := d.DeleteRoom(r3.ID); err != nil {
		t.Fatalf("DeleteRoom: %v", err)
	}
	if err := d.DeleteRoom(r3.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected sql.ErrNoRows deleting missing room, got %v", err)
	}
}

func TestSourcesFTS5AndMergeOnlySkills(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.EnsureDefaultRoom("r1", "Room 1", "api", ""); err != nil {
		t.Fatalf("EnsureDefaultRoom r1: %v", err)
	}
	if _, err := d.EnsureDefaultRoom("r2", "Room 2", "api", ""); err != nil {
		t.Fatalf("EnsureDefaultRoom r2: %v", err)
	}
	uploader, err := d.CreateAccountUser("bob", "Bob Builder", "pw")
	if err != nil {
		t.Fatalf("CreateAccountUser: %v", err)
	}

	src1 := &SourceRow{
		ID:          "src1",
		RoomID:      "r1",
		Filename:    "tcp.pdf",
		Tag:         "notes",
		SHA256:      "deadbeef01",
		ByteSize:    2048,
		StoragePath: "/data/src1.pdf",
		Enabled:     true,
		Approved:    true,
		UploadedBy:  &uploader.ID,
		CreatedAt:   100,
	}
	err = d.CreateSourceWithChunks(src1, []SourceChunkInput{
		{SkillKey: "tcp", PageRef: "p.1", Heading: "TCP Reno", Content: "AIMD window scaling with fast retransmit."},
		{SkillKey: "", PageRef: "p.2", Heading: "BBR", Content: "BBR paces packets via bottleneck bandwidth."},
	})
	if err != nil {
		t.Fatalf("CreateSourceWithChunks src1: %v", err)
	}

	src2 := &SourceRow{
		ID:          "src2",
		RoomID:      "r1",
		Filename:    "midterm.pdf",
		Tag:         "practice_exam",
		SHA256:      "deadbeef02",
		ByteSize:    1024,
		StoragePath: "/data/src2.pdf",
		Enabled:     true,
		Approved:    false, // pending host approval
		CreatedAt:   200,
	}
	if err := d.CreateSourceWithChunks(src2, []SourceChunkInput{
		{SkillKey: "tcp", PageRef: "q.1", Heading: "Exam Q1", Content: "Compute TCP Reno throughput."},
	}); err != nil {
		t.Fatalf("CreateSourceWithChunks src2: %v", err)
	}

	// Other room source should never leak into r1 queries.
	srcR2 := &SourceRow{
		ID:          "src_r2",
		RoomID:      "r2",
		Filename:    "other.pdf",
		Tag:         "notes",
		SHA256:      "deadbeef03",
		ByteSize:    512,
		StoragePath: "/data/src_r2.pdf",
		Enabled:     true,
		Approved:    true,
		CreatedAt:   300,
	}
	if err := d.CreateSourceWithChunks(srcR2, []SourceChunkInput{
		{SkillKey: "tcp", PageRef: "p.1", Heading: "Other", Content: "TCP Reno in room 2."},
	}); err != nil {
		t.Fatalf("CreateSourceWithChunks srcR2: %v", err)
	}

	sources, err := d.ListRoomSources("r1")
	if err != nil || len(sources) != 2 {
		t.Fatalf("ListRoomSources = (%+v, %v)", sources, err)
	}
	if sources[0].ID != "src2" || sources[1].ID != "src1" || sources[1].UploadedByName != "Bob Builder" {
		t.Fatalf("unexpected ListRoomSources result: %+v", sources)
	}

	gotSrc, err := d.GetSource("r1", "src1")
	if err != nil || gotSrc.UploadedByName != "Bob Builder" {
		t.Fatalf("GetSource = (%+v, %v)", gotSrc, err)
	}
	bySHA, err := d.GetSourceBySHA256("r1", "deadbeef01")
	if err != nil || bySHA.ID != "src1" {
		t.Fatalf("GetSourceBySHA256 = (%+v, %v)", bySHA, err)
	}
	bytesTotal, err := d.RoomStorageBytes("r1")
	if err != nil || bytesTotal != 3072 {
		t.Fatalf("RoomStorageBytes = (%d, %v), want 3072", bytesTotal, err)
	}

	chunks, err := d.GetSourceChunks("src1")
	if err != nil || len(chunks) != 2 {
		t.Fatalf("GetSourceChunks = (%+v, %v)", chunks, err)
	}

	// Only src1 is enabled & approved right now.
	skillChunks, err := d.ListChunksBySkill("r1", "tcp", 10)
	if err != nil || len(skillChunks) != 1 || skillChunks[0].SourceID != "src1" {
		t.Fatalf("ListChunksBySkill = (%+v, %v)", skillChunks, err)
	}
	examChunks, err := d.ListChunksByTag("r1", "practice_exam", 10)
	if err != nil || len(examChunks) != 0 {
		t.Fatalf("expected 0 unapproved practice_exam chunks, got (%+v, %v)", examChunks, err)
	}

	// Assign skill to second chunk in src1.
	if err := d.SetChunkSkills(chunks[1].ID, []string{"routing", "tcp"}); err != nil {
		t.Fatalf("SetChunkSkills: %v", err)
	}
	skillChunks, err = d.ListChunksBySkill("r1", "tcp", 10)
	if err != nil || len(skillChunks) != 2 {
		t.Fatalf("expected 2 tcp chunks after SetChunkSkills, got (%+v, %v)", skillChunks, err)
	}

	// Approve src2 -> now visible in tag & FTS queries.
	approvedTrue := true
	if _, err := d.UpdateSourceFlags("r1", "src2", nil, &approvedTrue); err != nil {
		t.Fatalf("UpdateSourceFlags approve: %v", err)
	}
	examChunks, err = d.ListChunksByTag("r1", "practice_exam", 10)
	if err != nil || len(examChunks) != 1 || examChunks[0].SourceID != "src2" {
		t.Fatalf("ListChunksByTag after approve = (%+v, %v)", examChunks, err)
	}

	// FTS search with adversarial punctuation and FTS5 operators must never syntax-error.
	ftsHits, err := d.SearchChunksFTS("r1", `TCP: (Reno) * "AND" OR NOT NEAR/2 ???!!!`, 10)
	if err != nil {
		t.Fatalf("SearchChunksFTS adversarial query failed: %v", err)
	}
	if len(ftsHits) != 2 {
		t.Fatalf("expected 2 FTS hits in r1, got %d: %+v", len(ftsHits), ftsHits)
	}
	for _, h := range ftsHits {
		if h.RoomID != "r1" {
			t.Fatalf("FTS leaked chunk from another room: %+v", h)
		}
	}

	// Punctuation-only or empty query should safely return no hits and nil error.
	if emptyHits, err := d.SearchChunksFTS("r1", "??? --- () \"\"", 10); err != nil || len(emptyHits) != 0 {
		t.Fatalf("expected (nil, nil) for punctuation-only query, got (%+v, %v)", emptyHits, err)
	}

	// Disable src1 -> excluded from FTS & skill queries.
	enabledFalse := false
	if _, err := d.UpdateSourceFlags("r1", "src1", &enabledFalse, nil); err != nil {
		t.Fatalf("UpdateSourceFlags disable: %v", err)
	}
	ftsHits, err = d.SearchChunksFTS("r1", "BBR", 10)
	if err != nil || len(ftsHits) != 0 {
		t.Fatalf("expected disabled src1 excluded from FTS, got (%+v, %v)", ftsHits, err)
	}

	// Merge-only room skills.
	if err := d.UpsertRoomSkillsMergeOnly("r1", []RoomSkillRow{
		{SkillKey: "tcp", DisplayName: "tcp"},
		{SkillKey: "dns", DisplayName: "DNS Resolution"},
	}); err != nil {
		t.Fatalf("UpsertRoomSkillsMergeOnly 1: %v", err)
	}
	// Second merge upgrades tcp's placeholder display name, leaves dns intact when DisplayName is empty, and adds bgp.
	if err := d.UpsertRoomSkillsMergeOnly("r1", []RoomSkillRow{
		{SkillKey: "tcp", DisplayName: "TCP Congestion Control"},
		{SkillKey: "dns", DisplayName: ""},
		{SkillKey: "bgp", DisplayName: ""},
	}); err != nil {
		t.Fatalf("UpsertRoomSkillsMergeOnly 2: %v", err)
	}
	roomSkills, err := d.ListRoomSkills("r1")
	if err != nil || len(roomSkills) != 3 {
		t.Fatalf("ListRoomSkills = (%+v, %v)", roomSkills, err)
	}
	skillNames := make(map[string]string, len(roomSkills))
	for _, s := range roomSkills {
		skillNames[s.SkillKey] = s.DisplayName
	}
	if skillNames["tcp"] != "TCP Congestion Control" || skillNames["dns"] != "DNS Resolution" || skillNames["bgp"] != "bgp" {
		t.Fatalf("unexpected merge-only skill names: %+v", skillNames)
	}

	// DeleteSource cascades chunks and FTS.
	if err := d.DeleteSource("r1", "src2"); err != nil {
		t.Fatalf("DeleteSource: %v", err)
	}
	if err := d.DeleteSource("r1", "src2"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected sql.ErrNoRows deleting missing source, got %v", err)
	}
	if remChunks, err := d.GetSourceChunks("src2"); err != nil || len(remChunks) != 0 {
		t.Fatalf("expected 0 chunks after DeleteSource, got (%+v, %v)", remChunks, err)
	}
}

func TestRegradeRevisionsAndExport(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.EnsureDefaultRoom("r1", "Room 1", "hybrid", ""); err != nil {
		t.Fatalf("EnsureDefaultRoom: %v", err)
	}
	u1, err := d.CreateUser("Alice", false)
	if err != nil {
		t.Fatalf("CreateUser u1: %v", err)
	}
	u2, err := d.CreateUser("Bob", false)
	if err != nil {
		t.Fatalf("CreateUser u2: %v", err)
	}

	q1ID, err := d.InsertQuestion(&QuestionInput{
		RoomID: "r1", SkillKey: "tcp", Difficulty: 2, QType: "numeric",
		Title: "Old Title", PayloadJSON: `{"answer":10}`, DedupSignature: "old sig",
	})
	if err != nil {
		t.Fatalf("InsertQuestion q1: %v", err)
	}
	q2ID, err := d.InsertQuestion(&QuestionInput{
		RoomID: "r1", SkillKey: "dns", Difficulty: 3, QType: "single",
		Title: "DNS Q2", PayloadJSON: `{"answer":"A"}`, DedupSignature: "dns q2",
	})
	if err != nil {
		t.Fatalf("InsertQuestion q2: %v", err)
	}

	// Reveal q1 then q2 so seq_num is 1, 2.
	if _, err := d.PopNextBufferedQuestion("r1"); err != nil {
		t.Fatalf("PopNext q1: %v", err)
	}
	if err := d.MarkQuestionRevealed(q1ID); err != nil {
		t.Fatalf("Reveal q1: %v", err)
	}
	if _, err := d.PopNextBufferedQuestion("r1"); err != nil {
		t.Fatalf("PopNext q2: %v", err)
	}
	if err := d.MarkQuestionRevealed(q2ID); err != nil {
		t.Fatalf("Reveal q2: %v", err)
	}

	// Submissions: Alice missed q1 (0.0) and got q2 right (1.0); Bob got q1 right (1.0) and missed q2 (0.5).
	zero, half, one := 0.0, 0.5, 1.0
	if err := d.UpsertSubmission(&SubmissionInput{QuestionID: q1ID, UserID: u1.ID, AnswerJSON: `{"v":9}`, IsLockedIn: true, Score: &zero}); err != nil {
		t.Fatalf("UpsertSubmission u1 q1: %v", err)
	}
	if err := d.UpsertSubmission(&SubmissionInput{QuestionID: q1ID, UserID: u2.ID, AnswerJSON: `{"v":10}`, IsLockedIn: true, Score: &one}); err != nil {
		t.Fatalf("UpsertSubmission u2 q1: %v", err)
	}
	if err := d.UpsertSubmission(&SubmissionInput{QuestionID: q2ID, UserID: u1.ID, AnswerJSON: `{"c":"A"}`, IsLockedIn: true, Score: &one}); err != nil {
		t.Fatalf("UpsertSubmission u1 q2: %v", err)
	}
	if err := d.UpsertSubmission(&SubmissionInput{QuestionID: q2ID, UserID: u2.ID, AnswerJSON: `{"c":"B"}`, IsLockedIn: true, Score: &half}); err != nil {
		t.Fatalf("UpsertSubmission u2 q2: %v", err)
	}

	// Audited revision on q1 + regrade Alice to 1.0.
	rev, err := d.ApplyQuestionRevision(q1ID, `{"answer":9}`, "Fixed Title", "tcp_reno", 3, "new sig", "dispute upheld", "agent")
	if err != nil {
		t.Fatalf("ApplyQuestionRevision: %v", err)
	}
	if rev.OriginalPayloadJSON != `{"answer":10}` || rev.PatchedPayloadJSON != `{"answer":9}` || rev.ApprovedBy != "agent" {
		t.Fatalf("unexpected revision: %+v", rev)
	}
	revs, err := d.ListQuestionRevisions(q1ID)
	if err != nil || len(revs) != 1 || revs[0].ID != rev.ID {
		t.Fatalf("ListQuestionRevisions = (%+v, %v)", revs, err)
	}
	q1Updated, err := d.GetQuestion(q1ID)
	if err != nil || q1Updated.Title != "Fixed Title" || q1Updated.SkillKey != "tcp_reno" || q1Updated.Difficulty != 3 {
		t.Fatalf("unexpected updated question: %+v", q1Updated)
	}

	if err := d.UpdateSubmissionGrade(q1ID, u1.ID, 1.0, "Regraded after key fix"); err != nil {
		t.Fatalf("UpdateSubmissionGrade: %v", err)
	}
	if err := d.UpdateSubmissionGrade(q1ID, "nonexistent", 1.0, ""); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected sql.ErrNoRows on missing submission, got %v", err)
	}

	// Export all revealed ordered seq_num ASC, id ASC -> [q1, q2].
	allExp, err := d.ListRoomQuestionsForExport("r1", false, "")
	if err != nil || len(allExp) != 2 || allExp[0].ID != q1ID || allExp[1].ID != q2ID {
		t.Fatalf("ListRoomQuestionsForExport(all) = (%+v, %v)", allExp, err)
	}

	// Misses for any user -> only q2 (since Alice q1 was regraded to 1.0, Bob missed q2 at 0.5).
	anyMisses, err := d.ListRoomQuestionsForExport("r1", true, "")
	if err != nil || len(anyMisses) != 1 || anyMisses[0].ID != q2ID {
		t.Fatalf("ListRoomQuestionsForExport(misses, all) = (%+v, %v)", anyMisses, err)
	}

	// Misses for Alice -> 0, misses for Bob -> q2.
	aliceMisses, err := d.ListRoomQuestionsForExport("r1", true, u1.ID)
	if err != nil || len(aliceMisses) != 0 {
		t.Fatalf("expected 0 misses for Alice, got (%+v, %v)", aliceMisses, err)
	}
	bobMisses, err := d.ListRoomQuestionsForExport("r1", true, u2.ID)
	if err != nil || len(bobMisses) != 1 || bobMisses[0].ID != q2ID {
		t.Fatalf("expected q2 miss for Bob, got (%+v, %v)", bobMisses, err)
	}
}

func TestRebuildUserSkillMasteryAndReviewBox(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.EnsureDefaultRoom("r1", "Room 1", "hybrid", ""); err != nil {
		t.Fatalf("EnsureDefaultRoom: %v", err)
	}
	u, err := d.CreateUser("Alice", false)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	insertRevealed := func(skill, title string) int64 {
		qID, err := d.InsertQuestion(&QuestionInput{
			RoomID: "r1", SkillKey: skill, Difficulty: 2, QType: "numeric",
			Title: title, PayloadJSON: `{"answer":1}`, DedupSignature: title,
		})
		if err != nil {
			t.Fatalf("InsertQuestion(%s): %v", title, err)
		}
		if _, err := d.PopNextBufferedQuestion("r1"); err != nil {
			t.Fatalf("PopNext(%s): %v", title, err)
		}
		if err := d.MarkQuestionRevealed(qID); err != nil {
			t.Fatalf("Reveal(%s): %v", title, err)
		}
		return qID
	}

	q1ID := insertRevealed("tcp", "Slow Start")
	q2ID := insertRevealed("tcp", "AIMD")
	q3ID := insertRevealed("tcp", "Fast Recovery")

	zero, one := 0.0, 1.0
	if err := d.UpsertSubmission(&SubmissionInput{QuestionID: q1ID, UserID: u.ID, AnswerJSON: `{"v":0}`, IsLockedIn: true, Score: &zero}); err != nil {
		t.Fatalf("sub q1: %v", err)
	}
	if err := d.UpdateUserSkillMastery(u.ID, "r1", "tcp", 0.0, "missed 'Slow Start'"); err != nil {
		t.Fatalf("mastery q1: %v", err)
	}
	if err := d.UpsertSubmission(&SubmissionInput{QuestionID: q2ID, UserID: u.ID, AnswerJSON: `{"v":1}`, IsLockedIn: true, Score: &one}); err != nil {
		t.Fatalf("sub q2: %v", err)
	}
	if err := d.UpdateUserSkillMastery(u.ID, "r1", "tcp", 1.0, ""); err != nil {
		t.Fatalf("mastery q2: %v", err)
	}
	if err := d.UpsertSubmission(&SubmissionInput{QuestionID: q3ID, UserID: u.ID, AnswerJSON: `{"v":0}`, IsLockedIn: true, Score: &zero}); err != nil {
		t.Fatalf("sub q3: %v", err)
	}
	if err := d.UpdateUserSkillMastery(u.ID, "r1", "tcp", 0.0, "missed 'Fast Recovery'"); err != nil {
		t.Fatalf("mastery q3: %v", err)
	}

	// Regrade Q3 from 0.0 -> 1.0 AND move Q2 from "tcp" -> "congestion".
	if err := d.UpdateSubmissionGrade(q3ID, u.ID, 1.0, "Upheld dispute"); err != nil {
		t.Fatalf("UpdateSubmissionGrade q3: %v", err)
	}
	if _, err := d.ApplyQuestionRevision(q2ID, `{"answer":1}`, "AIMD", "congestion", 2, "AIMD", "retag skill", "agent"); err != nil {
		t.Fatalf("ApplyQuestionRevision q2: %v", err)
	}

	if err := d.RebuildUserSkillMastery(u.ID, "r1", "tcp"); err != nil {
		t.Fatalf("RebuildUserSkillMastery(tcp): %v", err)
	}
	if err := d.RebuildUserSkillMastery(u.ID, "r1", "congestion"); err != nil {
		t.Fatalf("RebuildUserSkillMastery(congestion): %v", err)
	}

	rows, err := d.ListRoomMastery("r1")
	if err != nil || len(rows) != 2 {
		t.Fatalf("ListRoomMastery = (%+v, %v), want 2 rows", rows, err)
	}
	bySkill := make(map[string]MasteryRow, len(rows))
	for _, r := range rows {
		bySkill[r.SkillKey] = r
	}

	// "congestion" has 1 submission (Q2=1.0): m=0.475, diff=2, attempts=1, consecHigh=1, no miss note.
	cong := bySkill["congestion"]
	if math.Abs(cong.Mastery-0.475) > 1e-9 || cong.Difficulty != 2 || cong.Attempts != 1 || cong.ConsecHigh != 1 || cong.LastMissNote != nil {
		t.Fatalf("unexpected rebuilt congestion mastery: %+v", cong)
	}

	// "tcp" has 2 submissions (Q1=0.0, Q3=1.0):
	// step 1 (0.0): m=0.225 <= 0.35 -> diff 2->1, consecLow=0
	// step 2 (1.0): m=0.75*0.225 + 0.25*1.0 = 0.41875, diff=1, consecHigh=1
	// last_miss_note must revert from "missed 'Fast Recovery'" to "missed 'Slow Start'".
	tcp := bySkill["tcp"]
	if math.Abs(tcp.Mastery-0.41875) > 1e-9 || tcp.Difficulty != 1 || tcp.Attempts != 2 || tcp.ConsecHigh != 1 || tcp.ConsecLow != 0 {
		t.Fatalf("unexpected rebuilt tcp mastery: %+v", tcp)
	}
	if tcp.LastMissNote == nil || *tcp.LastMissNote != "missed 'Slow Start'" {
		t.Fatalf("expected last_miss_note=\"missed 'Slow Start'\", got %v", tcp.LastMissNote)
	}

	// Regrade Q1 to 1.0 as well: both submissions are now 1.0, diff climbs 2->3, last_miss_note cleared.
	if err := d.UpdateSubmissionGrade(q1ID, u.ID, 1.0, "Regraded"); err != nil {
		t.Fatalf("UpdateSubmissionGrade q1: %v", err)
	}
	if err := d.RebuildUserSkillMastery(u.ID, "r1", "tcp"); err != nil {
		t.Fatalf("RebuildUserSkillMastery(tcp) 2: %v", err)
	}
	rows, _ = d.ListRoomMastery("r1")
	for _, r := range rows {
		if r.SkillKey == "tcp" {
			if math.Abs(r.Mastery-0.60625) > 1e-9 || r.Difficulty != 3 || r.Attempts != 2 || r.ConsecHigh != 0 || r.LastMissNote != nil {
				t.Fatalf("unexpected tcp mastery after all-correct regrade: %+v", r)
			}
		}
	}

	// Stale skill with zero scored submissions must be deleted by RebuildUserSkillMastery.
	if err := d.UpdateUserSkillMastery(u.ID, "r1", "stale_skill", 0.0, "stale"); err != nil {
		t.Fatalf("UpdateUserSkillMastery stale: %v", err)
	}
	if err := d.RebuildUserSkillMastery(u.ID, "r1", "stale_skill"); err != nil {
		t.Fatalf("RebuildUserSkillMastery(stale_skill): %v", err)
	}
	rows, _ = d.ListRoomMastery("r1")
	for _, r := range rows {
		if r.SkillKey == "stale_skill" {
			t.Fatalf("expected stale_skill row deleted, still found: %+v", r)
		}
	}

	// SetReviewScheduleBox aggregate transitions: false -> box 1 (+4), true -> box 2 (+12) -> box 3 (+30) -> cleared.
	if err := d.SetReviewScheduleBox("r1", q1ID, false, 10); err != nil {
		t.Fatalf("SetReviewScheduleBox(false): %v", err)
	}
	if due, err := d.CountDueReviews("r1", 14); err != nil || due != 1 {
		t.Fatalf("expected 1 due review at seq 14, got (%d, %v)", due, err)
	}
	if err := d.SetReviewScheduleBox("r1", q1ID, true, 14); err != nil {
		t.Fatalf("SetReviewScheduleBox(true 1->2): %v", err)
	}
	if due, err := d.CountDueReviews("r1", 25); err != nil || due != 0 {
		t.Fatalf("expected 0 due reviews at seq 25, got (%d, %v)", due, err)
	}
	if due, err := d.CountDueReviews("r1", 26); err != nil || due != 1 {
		t.Fatalf("expected 1 due review at seq 26, got (%d, %v)", due, err)
	}
}

func TestRandomChunkSampling(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.EnsureDefaultRoom("r1", "Room 1", "api", ""); err != nil {
		t.Fatalf("EnsureDefaultRoom: %v", err)
	}

	var chunks []SourceChunkInput
	for i := 1; i <= 12; i++ {
		chunks = append(chunks, SourceChunkInput{
			SkillKey: "tcp",
			PageRef:  fmt.Sprintf("p.%d", i),
			Heading:  fmt.Sprintf("Topic %d", i),
			Content:  fmt.Sprintf("Chunk body number %d about networking.", i),
		})
	}
	err := d.CreateSourceWithChunks(&SourceRow{
		ID:          "src_rand",
		RoomID:      "r1",
		Filename:    "slides.pdf",
		Tag:         "notes",
		SHA256:      "randsha",
		ByteSize:    1000,
		StoragePath: "/tmp/slides.pdf",
		Enabled:     true,
		Approved:    true,
	}, chunks)
	if err != nil {
		t.Fatalf("CreateSourceWithChunks: %v", err)
	}

	seenSkill := make(map[string]bool)
	seenTag := make(map[string]bool)
	for i := 0; i < 20; i++ {
		bySkill, err := d.ListChunksBySkill("r1", "tcp", 2)
		if err != nil || len(bySkill) != 2 {
			t.Fatalf("ListChunksBySkill: len=%d err=%v", len(bySkill), err)
		}
		for _, c := range bySkill {
			seenSkill[c.PageRef] = true
		}

		byTag, err := d.ListChunksByTag("r1", "notes", 2)
		if err != nil || len(byTag) != 2 {
			t.Fatalf("ListChunksByTag: len=%d err=%v", len(byTag), err)
		}
		for _, c := range byTag {
			seenTag[c.PageRef] = true
		}
	}
	if len(seenSkill) <= 2 {
		t.Fatalf("expected ListChunksBySkill RANDOM() to sample >2 distinct chunks across 20 calls, saw %v", seenSkill)
	}
	if len(seenTag) <= 2 {
		t.Fatalf("expected ListChunksByTag RANDOM() to sample >2 distinct chunks across 20 calls, saw %v", seenTag)
	}
}

func TestOpenMigratesSessionsRoomScope(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`
		CREATE TABLE users (id TEXT PRIMARY KEY, username TEXT UNIQUE, display_name TEXT NOT NULL, password_hash TEXT, is_guest INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL);
		CREATE TABLE sessions (token_hash TEXT PRIMARY KEY, user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE, expires_at INTEGER NOT NULL, created_at INTEGER NOT NULL);
		INSERT INTO users VALUES ('u1','a','A',NULL,0,1);
		INSERT INTO sessions VALUES ('h1','u1',9999999999,1);`); err != nil {
		t.Fatal(err)
	}
	_ = old.Close()

	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open on pre-scope schema: %v", err)
	}
	defer d.Close()
	if _, scope, err := d.GetUserAndScopeBySessionHash("h1", 1); err != nil || scope != "" {
		t.Fatalf("legacy session: scope=%q err=%v", scope, err)
	}
	if err := d.CreateScopedSession("h2", "u1", "room-x", 9999999999); err != nil {
		t.Fatal(err)
	}
	if _, scope, err := d.GetUserAndScopeBySessionHash("h2", 1); err != nil || scope != "room-x" {
		t.Fatalf("scoped session: scope=%q err=%v", scope, err)
	}
}
