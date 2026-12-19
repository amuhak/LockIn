package db

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Misconception note lifecycle statuses.
const (
	NoteActive    = "active"
	NoteResolved  = "resolved"
	NoteDismissed = "dismissed"
)

const (
	// MaxActiveNotesPerSkill bounds the rolling list kept per (user, room, skill); adding one
	// more resolves the oldest.
	MaxActiveNotesPerSkill = 5
	// MaxNoteChars bounds one note's text.
	MaxNoteChars = 240
	// NoteResolveAfterCorrect is how many correct answers on a note's skill (after it was
	// created) resolve it.
	NoteResolveAfterCorrect = 2

	noteSimilarity = 0.8
)

// AddNoteResult says what AddMisconception did with a proposed note.
type AddNoteResult string

const (
	NoteAdded     AddNoteResult = "added"
	NoteDuplicate AddNoteResult = "duplicate" // matched an active note, which was refreshed
	NoteBlocked   AddNoteResult = "dismissed" // matched a note the learner dismissed
	NoteRejected  AddNoteResult = "rejected"  // empty or "none"-style text
)

// MisconceptionRow is one stored misconception note.
type MisconceptionRow struct {
	ID               int64  `json:"id"`
	UserID           string `json:"user_id"`
	RoomID           string `json:"room_id"`
	SkillKey         string `json:"skill_key"`
	Text             string `json:"text"`
	SourceQuestionID *int64 `json:"source_question_id,omitempty"`
	Status           string `json:"status"`
	CorrectSince     int    `json:"correct_since"`
	CreatedAt        int64  `json:"created_at"`
	UpdatedAt        int64  `json:"updated_at"`
	ResolvedAt       *int64 `json:"resolved_at,omitempty"`
}

// CleanNoteText collapses whitespace and control characters to single spaces, strips wrapping
// quotes and a leading bullet, and bounds the result to MaxNoteChars runes.
func CleanNoteText(s string) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			space = true
			continue
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
		}
		space = false
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	out = strings.TrimLeft(out, "-*• ")
	out = strings.Trim(out, "\"'`“”‘’ ")
	if utf8.RuneCountInString(out) > MaxNoteChars {
		out = strings.TrimSpace(string([]rune(out)[:MaxNoteChars-1])) + "…"
	}
	return out
}

// NormalizeNoteText lower-cases s and reduces it to space-separated letters and digits, the
// form used to dedupe notes and to match dismissed ones.
func NormalizeNoteText(s string) string {
	return strings.Join(noteTokens(s), " ")
}

func noteTokens(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

// notesSimilar reports whether two normalized notes say the same thing: identical, or sharing
// at least noteSimilarity of their distinct words (Jaccard) once each has 4 or more words.
func notesSimilar(a, b string) bool {
	if a == b {
		return true
	}
	ta, tb := strings.Fields(a), strings.Fields(b)
	if len(ta) < 4 || len(tb) < 4 {
		return false
	}
	set := make(map[string]bool, len(ta))
	for _, w := range ta {
		set[w] = true
	}
	union := len(set)
	inter := 0
	seen := make(map[string]bool, len(tb))
	for _, w := range tb {
		if seen[w] {
			continue
		}
		seen[w] = true
		if set[w] {
			inter++
		} else {
			union++
		}
	}
	return union > 0 && float64(inter)/float64(union) >= noteSimilarity
}

var noneNotes = map[string]bool{
	"none": true, "no": true, "n a": true, "na": true, "null": true, "slip": true,
	"no misconception": true, "no misconceptions": true,
}

// AddMisconception stores a one-line diagnosis for (userID, roomID, skillKey).
//   - A note matching (normalized) one the learner dismissed in this room is never re-added.
//   - A note matching an active note on the skill refreshes it (and restarts its
//     correct-answer count) instead of duplicating it.
//   - At most MaxActiveNotesPerSkill stay active per skill; the oldest is resolved.
//
// sourceQID is the question the diagnosis came from (0 for none). The returned row is the
// new, refreshed or (for NoteBlocked/NoteRejected) zero-valued note.
func (d *DB) AddMisconception(userID, roomID, skillKey, text string, sourceQID int64) (MisconceptionRow, AddNoteResult, error) {
	text = CleanNoteText(text)
	norm := NormalizeNoteText(text)
	userID, roomID, skillKey = strings.TrimSpace(userID), strings.TrimSpace(roomID), strings.TrimSpace(skillKey)
	if norm == "" || noneNotes[norm] || userID == "" || roomID == "" || skillKey == "" {
		return MisconceptionRow{}, NoteRejected, nil
	}

	var row MisconceptionRow
	result := NoteAdded
	now := time.Now().Unix()
	err := d.withTx(func(tx *sql.Tx) error {
		rows, err := tx.Query(`
			SELECT id, skill_key, norm_text, status
			FROM misconception_notes
			WHERE user_id = ? AND room_id = ? AND status IN ('active', 'dismissed')`, userID, roomID)
		if err != nil {
			return err
		}
		type cand struct {
			id     int64
			skill  string
			norm   string
			status string
		}
		var cands []cand
		for rows.Next() {
			var c cand
			if err := rows.Scan(&c.id, &c.skill, &c.norm, &c.status); err != nil {
				_ = rows.Close()
				return err
			}
			cands = append(cands, c)
		}
		if err := rows.Close(); err != nil {
			return err
		}

		for _, c := range cands {
			if c.status == NoteDismissed && notesSimilar(norm, c.norm) {
				result = NoteBlocked
				return nil
			}
		}
		for _, c := range cands {
			if c.status == NoteActive && c.skill == skillKey && notesSimilar(norm, c.norm) {
				if _, err := tx.Exec(`
					UPDATE misconception_notes
					SET updated_at = ?, correct_since = 0,
					    source_question_id = COALESCE(?, source_question_id)
					WHERE id = ?`, now, nullInt64Positive(sourceQID), c.id); err != nil {
					return err
				}
				result = NoteDuplicate
				got, err := getMisconceptionTx(tx, c.id)
				row = got
				return err
			}
		}

		res, err := tx.Exec(`
			INSERT INTO misconception_notes (
				user_id, room_id, skill_key, text, norm_text, source_question_id,
				status, correct_since, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, 'active', 0, ?, ?)`,
			userID, roomID, skillKey, text, norm, nullInt64Positive(sourceQID), now, now)
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		// Keep the newest MaxActiveNotesPerSkill; resolve the rest (oldest first).
		if _, err := tx.Exec(`
			UPDATE misconception_notes
			SET status = 'resolved', resolved_at = ?, updated_at = ?
			WHERE status = 'active' AND user_id = ? AND room_id = ? AND skill_key = ?
			  AND id NOT IN (
				SELECT id FROM misconception_notes
				WHERE status = 'active' AND user_id = ? AND room_id = ? AND skill_key = ?
				ORDER BY created_at DESC, id DESC
				LIMIT ?)`,
			now, now, userID, roomID, skillKey, userID, roomID, skillKey, MaxActiveNotesPerSkill); err != nil {
			return err
		}
		got, err := getMisconceptionTx(tx, id)
		row = got
		return err
	})
	if err != nil {
		return MisconceptionRow{}, "", fmt.Errorf("db.AddMisconception: %w", err)
	}
	return row, result, nil
}

func nullInt64Positive(v int64) sql.NullInt64 {
	if v <= 0 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: v, Valid: true}
}

const noteColumns = `id, user_id, room_id, skill_key, text, source_question_id, status,
	correct_since, created_at, updated_at, resolved_at`

func scanMisconception(r rowScanner) (MisconceptionRow, error) {
	var m MisconceptionRow
	var src, resolved sql.NullInt64
	if err := r.Scan(&m.ID, &m.UserID, &m.RoomID, &m.SkillKey, &m.Text, &src, &m.Status,
		&m.CorrectSince, &m.CreatedAt, &m.UpdatedAt, &resolved); err != nil {
		return MisconceptionRow{}, err
	}
	if src.Valid {
		v := src.Int64
		m.SourceQuestionID = &v
	}
	if resolved.Valid {
		v := resolved.Int64
		m.ResolvedAt = &v
	}
	return m, nil
}

func getMisconceptionTx(tx *sql.Tx, id int64) (MisconceptionRow, error) {
	return scanMisconception(tx.QueryRow(`SELECT `+noteColumns+` FROM misconception_notes WHERE id = ?`, id))
}

// GetMisconception returns one note by ID.
func (d *DB) GetMisconception(id int64) (MisconceptionRow, error) {
	m, err := scanMisconception(d.sql.QueryRow(`SELECT `+noteColumns+` FROM misconception_notes WHERE id = ?`, id))
	if err != nil {
		return MisconceptionRow{}, fmt.Errorf("db.GetMisconception: %w", err)
	}
	return m, nil
}

func (d *DB) queryMisconceptions(op, query string, args ...any) ([]MisconceptionRow, error) {
	rows, err := d.sql.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	defer rows.Close()
	var out []MisconceptionRow
	for rows.Next() {
		m, err := scanMisconception(rows)
		if err != nil {
			return nil, fmt.Errorf("%s: scan: %w", op, err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: rows: %w", op, err)
	}
	return out, nil
}

// ListActiveMisconceptions returns the active notes of userIDs on skillKey in roomID, newest
// first. An empty skillKey matches every skill.
func (d *DB) ListActiveMisconceptions(roomID string, userIDs []string, skillKey string) ([]MisconceptionRow, error) {
	if len(userIDs) == 0 {
		return nil, nil
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(userIDs)), ",")
	args := []any{roomID}
	for _, u := range userIDs {
		args = append(args, u)
	}
	q := `SELECT ` + noteColumns + ` FROM misconception_notes
		WHERE room_id = ? AND status = 'active' AND user_id IN (` + ph + `)`
	if skillKey != "" {
		q += ` AND skill_key = ?`
		args = append(args, skillKey)
	}
	q += ` ORDER BY updated_at DESC, id DESC`
	return d.queryMisconceptions("db.ListActiveMisconceptions", q, args...)
}

// ListUserMisconceptions returns a learner's own notes for the weak-spots panel: every active
// note plus up to 10 notes resolved within resolvedWithin. Dismissed notes are never listed.
func (d *DB) ListUserMisconceptions(roomID, userID string, resolvedWithin time.Duration) ([]MisconceptionRow, error) {
	cutoff := time.Now().Add(-resolvedWithin).Unix()
	active, err := d.queryMisconceptions("db.ListUserMisconceptions", `
		SELECT `+noteColumns+` FROM misconception_notes
		WHERE room_id = ? AND user_id = ? AND status = 'active'
		ORDER BY skill_key ASC, updated_at DESC, id DESC`, roomID, userID)
	if err != nil {
		return nil, err
	}
	resolved, err := d.queryMisconceptions("db.ListUserMisconceptions", `
		SELECT `+noteColumns+` FROM misconception_notes
		WHERE room_id = ? AND user_id = ? AND status = 'resolved' AND COALESCE(resolved_at, 0) >= ?
		ORDER BY resolved_at DESC, id DESC
		LIMIT 10`, roomID, userID, cutoff)
	if err != nil {
		return nil, err
	}
	return append(active, resolved...), nil
}

// CountActiveMisconceptions returns active note counts as user ID -> skill key -> count.
func (d *DB) CountActiveMisconceptions(roomID string) (map[string]map[string]int, error) {
	rows, err := d.sql.Query(`
		SELECT user_id, skill_key, COUNT(*) FROM misconception_notes
		WHERE room_id = ? AND status = 'active'
		GROUP BY user_id, skill_key`, roomID)
	if err != nil {
		return nil, fmt.Errorf("db.CountActiveMisconceptions: %w", err)
	}
	defer rows.Close()
	out := make(map[string]map[string]int)
	for rows.Next() {
		var u, s string
		var n int
		if err := rows.Scan(&u, &s, &n); err != nil {
			return nil, fmt.Errorf("db.CountActiveMisconceptions: scan: %w", err)
		}
		if out[u] == nil {
			out[u] = make(map[string]int)
		}
		out[u][s] = n
	}
	return out, rows.Err()
}

// DismissMisconception marks note noteID dismissed. Only its owner in roomID may do so; any
// other caller (or an unknown ID) gets sql.ErrNoRows, so existence is not revealed.
func (d *DB) DismissMisconception(noteID int64, roomID, userID string) error {
	res, err := d.sql.Exec(`
		UPDATE misconception_notes
		SET status = 'dismissed', updated_at = ?
		WHERE id = ? AND room_id = ? AND user_id = ? AND status IN ('active', 'resolved')`,
		time.Now().Unix(), noteID, roomID, userID)
	if err != nil {
		return fmt.Errorf("db.DismissMisconception: %w", err)
	}
	return checkRowsAffected(res, "db.DismissMisconception")
}

// bumpMisconceptionsTx counts one correct answer on a skill toward the learner's active notes
// and resolves those that reach NoteResolveAfterCorrect.
func bumpMisconceptionsTx(tx *sql.Tx, userID, roomID, skillKey string, now int64) error {
	_, err := tx.Exec(`
		UPDATE misconception_notes
		SET correct_since = correct_since + 1,
		    updated_at = ?,
		    status = CASE WHEN correct_since + 1 >= ? THEN 'resolved' ELSE status END,
		    resolved_at = CASE WHEN correct_since + 1 >= ? THEN ? ELSE resolved_at END
		WHERE user_id = ? AND room_id = ? AND skill_key = ? AND status = 'active'`,
		now, NoteResolveAfterCorrect, NoteResolveAfterCorrect, now, userID, roomID, skillKey)
	return err
}

// ClaimDiagnosis records that (questionID, userID) is being diagnosed. It reports false when
// that pair was already claimed.
func (d *DB) ClaimDiagnosis(questionID int64, userID string) (bool, error) {
	res, err := d.sql.Exec(`INSERT OR IGNORE INTO diagnosis_log (question_id, user_id, created_at) VALUES (?, ?, ?)`,
		questionID, userID, time.Now().Unix())
	if err != nil {
		return false, fmt.Errorf("db.ClaimDiagnosis: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ReleaseDiagnosis forgets a claim after a transient failure so a later grade can retry.
func (d *DB) ReleaseDiagnosis(questionID int64, userID string) error {
	_, err := d.sql.Exec(`DELETE FROM diagnosis_log WHERE question_id = ? AND user_id = ?`, questionID, userID)
	if err != nil {
		return fmt.Errorf("db.ReleaseDiagnosis: %w", err)
	}
	return nil
}

// MissRow is a scored-below-1.0 submission joined with its question, for the error log.
type MissRow struct {
	QuestionID  int64
	UserID      string
	DisplayName string
	Title       string
	QType       string
	PayloadJSON string
	AnswerJSON  string
	Score       float64
	Feedback    string
	SubmittedAt int64
}

// ListRecentMisses returns userID's most recent scored misses (score < 1.0) on skillKey in
// roomID, newest question first.
func (d *DB) ListRecentMisses(roomID, userID, skillKey string, limit int) ([]MissRow, error) {
	if limit <= 0 {
		limit = 5
	}
	rows, err := d.sql.Query(`
		SELECT q.id, s.user_id, u.display_name, q.title, q.q_type, q.payload_json,
		       s.answer_json, s.score, COALESCE(s.feedback, ''), s.submitted_at
		FROM submissions s
		JOIN questions q ON q.id = s.question_id
		JOIN users u ON u.id = s.user_id
		WHERE q.room_id = ? AND s.user_id = ? AND q.skill_key = ?
		  AND q.status = 'revealed' AND s.score IS NOT NULL AND s.score < 1.0
		ORDER BY q.id DESC
		LIMIT ?`, roomID, userID, skillKey, limit)
	if err != nil {
		return nil, fmt.Errorf("db.ListRecentMisses: %w", err)
	}
	defer rows.Close()
	var out []MissRow
	for rows.Next() {
		var m MissRow
		if err := rows.Scan(&m.QuestionID, &m.UserID, &m.DisplayName, &m.Title, &m.QType, &m.PayloadJSON,
			&m.AnswerJSON, &m.Score, &m.Feedback, &m.SubmittedAt); err != nil {
			return nil, fmt.Errorf("db.ListRecentMisses: scan: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ListUserClarifyMessages returns the learner's own Ask Why / dispute messages on a question,
// oldest first, at most limit (the latest ones).
func (d *DB) ListUserClarifyMessages(questionID int64, userID string, limit int) ([]ClarifyRow, error) {
	if limit <= 0 {
		limit = 5
	}
	rows, err := d.sql.Query(`
		SELECT id, question_id, user_id, sender_type, sender_name, is_dispute, content, created_at
		FROM clarify_messages
		WHERE question_id = ? AND user_id = ? AND sender_type = 'user'
		ORDER BY id DESC
		LIMIT ?`, questionID, userID, limit)
	if err != nil {
		return nil, fmt.Errorf("db.ListUserClarifyMessages: %w", err)
	}
	defer rows.Close()
	var out []ClarifyRow
	for rows.Next() {
		c, err := scanClarifyRow(rows)
		if err != nil {
			return nil, fmt.Errorf("db.ListUserClarifyMessages: scan: %w", err)
		}
		out = append(out, *c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// CountGeneratedQuestions counts the room's non-replay questions ever pushed (buffered,
// active or revealed): the stable turn index for per-player rotation, which advances as soon as
// a question is generated even though it may wait in the buffer.
func (d *DB) CountGeneratedQuestions(roomID string) (int, error) {
	var n int
	if err := d.sql.QueryRow(`SELECT COUNT(*) FROM questions WHERE room_id = ? AND is_spaced_replay = 0`, roomID).Scan(&n); err != nil {
		return 0, fmt.Errorf("db.CountGeneratedQuestions: %w", err)
	}
	return n, nil
}
