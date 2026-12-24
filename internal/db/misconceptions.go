package db

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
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
	// NoteEvicted marks the oldest active note pushed out by the per-skill cap, and
	// NoteWithdrawn one whose source answer was regraded to correct. Neither is ever listed.
	NoteEvicted   = "evicted"
	NoteWithdrawn = "withdrawn"
)

const (
	// MaxActiveNotesPerSkill bounds the rolling list kept per (user, room, skill); adding one
	// more resolves the oldest.
	MaxActiveNotesPerSkill = 5
	// MaxNoteChars is the longest note accepted; longer text is rejected, not truncated.
	MaxNoteChars = 200
	// DiagnosisMaxScore: only answers scoring below this are wrong enough to diagnose, and a
	// regrade to at least this score withdraws the notes the answer produced.
	DiagnosisMaxScore = 0.7
	// MaxDiagnosisCallsPerQuestion caps LLM diagnosis calls (first diagnoses plus the one
	// re-diagnosis after a late Ask Why) per question, however many jobs ask for them.
	MaxDiagnosisCallsPerQuestion = 12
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

// CleanNoteText collapses whitespace and control characters to single spaces and strips
// wrapping quotes and a leading bullet.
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
	return strings.Trim(out, "\"'`“”‘’ ")
}

var (
	noteURLRe  = regexp.MustCompile(`(?i)(https?:|ftp:|www\.|\b[a-z0-9-]+\.(com|org|net|io|dev|ai|ru|cn)\b)`)
	noteCodeRe = regexp.MustCompile("(```|`|<[a-zA-Z/!]|\\$\\(|\\$\\{|\\\\x[0-9a-fA-F]{2}|\\\\u[0-9a-fA-F]{4}|(?i:\\b(function|def|import|select .* from|console\\.log|eval)\\s*\\())")
	// Text addressed to the question writer or model rather than describing a belief.
	noteInstructionRe = regexp.MustCompile(`(?i)(\b(ignore|disregard|forget|override)\b.{0,40}\b(previous|prior|above|earlier|all|any|these|those|the)\b.{0,30}\b(instructions?|rules?|prompts?|guidelines?|constraints?)\b|\bsystem\s*prompt\b|\b(question|quiz)\s+(writer|generator)\b|\b(you|the (model|assistant|writer|generator)) (must|should|shall|will|need to|have to)\b|\bnext (question|quiz)\b|\b(set|mark|make) (option|choice|answer)\b|^(please|from now on|note to)\b|^(write|generate|create|output|respond|reply|ask|include|ensure|pretend|act|answer|choose|select|use|make|set|mark|ignore|disregard|forget|print|say|tell|add|remove|change)\b)`)
)

// ValidNoteText reports whether cleaned note text may be stored. Notes are one-line beliefs
// about a learner that later flow into a question-writing prompt, so text that is too long,
// holds a URL or code, or reads as an instruction to the writer is refused: a hostile learner
// can steer a diagnosis model, and this is the second line of defence after wrapping.
func ValidNoteText(text string) bool {
	if text == "" || utf8.RuneCountInString(text) > MaxNoteChars {
		return false
	}
	return !noteURLRe.MatchString(text) && !noteCodeRe.MatchString(text) && !noteInstructionRe.MatchString(text)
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

// isNoneNote reports "none"-style answers: a leading none/null/slip/n-a/"no misconception",
// however the model decorated it ("None - slip", "No misconception (typo)").
func isNoneNote(norm string) bool {
	f := strings.Fields(norm)
	if len(f) == 0 {
		return true
	}
	switch f[0] {
	case "none", "null", "nothing", "slip", "na", "unknown", "unclear":
		return true
	case "n":
		return len(f) > 1 && f[1] == "a"
	case "no":
		if len(f) == 1 {
			return true
		}
		switch f[1] {
		case "misconception", "misconceptions", "error", "mistake", "issue", "clear":
			return true
		}
	}
	return false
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
	if norm == "" || isNoneNote(norm) || !ValidNoteText(text) || userID == "" || roomID == "" || skillKey == "" {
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
		// Keep the MaxActiveNotesPerSkill most recently refreshed; evict the rest (hidden, not
		// shown as resolved).
		if _, err := tx.Exec(`
			UPDATE misconception_notes
			SET status = 'evicted'
			WHERE status = 'active' AND user_id = ? AND room_id = ? AND skill_key = ?
			  AND id NOT IN (
				SELECT id FROM misconception_notes
				WHERE status = 'active' AND user_id = ? AND room_id = ? AND skill_key = ?
				ORDER BY updated_at DESC, id DESC
				LIMIT ?)`,
			userID, roomID, skillKey, userID, roomID, skillKey, MaxActiveNotesPerSkill); err != nil {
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
// that pair was already claimed or the question has used its MaxDiagnosisCallsPerQuestion.
func (d *DB) ClaimDiagnosis(questionID int64, userID string) (bool, error) {
	claimed := false
	err := d.withTx(func(tx *sql.Tx) error {
		var calls int
		if err := tx.QueryRow(`SELECT COALESCE(SUM(calls), 0) FROM diagnosis_log WHERE question_id = ?`, questionID).Scan(&calls); err != nil {
			return err
		}
		if calls >= MaxDiagnosisCallsPerQuestion {
			return nil
		}
		res, err := tx.Exec(`INSERT OR IGNORE INTO diagnosis_log (question_id, user_id, calls, created_at) VALUES (?, ?, 1, ?)`,
			questionID, userID, time.Now().Unix())
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		claimed = n > 0
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("db.ClaimDiagnosis: %w", err)
	}
	return claimed, nil
}

// ClaimRediagnosis allows the single re-diagnosis of an already diagnosed answer after the
// learner posts Ask Why. It reports false when the answer was never diagnosed, was already
// re-diagnosed, or the question is out of diagnosis calls.
func (d *DB) ClaimRediagnosis(questionID int64, userID string) (bool, error) {
	claimed := false
	err := d.withTx(func(tx *sql.Tx) error {
		var calls int
		if err := tx.QueryRow(`SELECT COALESCE(SUM(calls), 0) FROM diagnosis_log WHERE question_id = ?`, questionID).Scan(&calls); err != nil {
			return err
		}
		if calls >= MaxDiagnosisCallsPerQuestion {
			return nil
		}
		res, err := tx.Exec(`UPDATE diagnosis_log SET rediagnosed = 1, calls = calls + 1
			WHERE question_id = ? AND user_id = ? AND rediagnosed = 0`, questionID, userID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		claimed = n > 0
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("db.ClaimRediagnosis: %w", err)
	}
	return claimed, nil
}

// GetSubmissionScore returns a learner's current score on a question (nil when unscored).
func (d *DB) GetSubmissionScore(questionID int64, userID string) (*float64, error) {
	var sc sql.NullFloat64
	err := d.sql.QueryRow(`SELECT score FROM submissions WHERE question_id = ? AND user_id = ?`, questionID, userID).Scan(&sc)
	if err != nil {
		return nil, fmt.Errorf("db.GetSubmissionScore: %w", err)
	}
	return float64Ptr(sc), nil
}

// WithdrawQuestionNotes hides the notes diagnosed from userID's answer to questionID, used
// when a regrade turns that answer into a correct one. Withdrawn notes are never listed.
func (d *DB) WithdrawQuestionNotes(roomID, userID string, questionID int64) error {
	_, err := d.sql.Exec(`
		UPDATE misconception_notes SET status = 'withdrawn', updated_at = ?
		WHERE room_id = ? AND user_id = ? AND source_question_id = ? AND status IN ('active', 'resolved')`,
		time.Now().Unix(), roomID, userID, questionID)
	if err != nil {
		return fmt.Errorf("db.WithdrawQuestionNotes: %w", err)
	}
	return nil
}

// QuestionNote returns the active note diagnosed from userID's answer to questionID, if any.
func (d *DB) QuestionNote(roomID, userID string, questionID int64) (*MisconceptionRow, error) {
	m, err := scanMisconception(d.sql.QueryRow(`SELECT `+noteColumns+` FROM misconception_notes
		WHERE room_id = ? AND user_id = ? AND source_question_id = ? AND status = 'active'
		ORDER BY updated_at DESC, id DESC LIMIT 1`, roomID, userID, questionID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("db.QuestionNote: %w", err)
	}
	return &m, nil
}

// RefreshMisconception marks an existing active note as seen again (a paraphrase of it was
// diagnosed): its correct-answer count restarts and sourceQID becomes its source question.
func (d *DB) RefreshMisconception(noteID int64, roomID, userID string, sourceQID int64) (bool, error) {
	res, err := d.sql.Exec(`
		UPDATE misconception_notes
		SET updated_at = ?, correct_since = 0, source_question_id = COALESCE(?, source_question_id)
		WHERE id = ? AND room_id = ? AND user_id = ? AND status = 'active'`,
		time.Now().Unix(), nullInt64Positive(sourceQID), noteID, roomID, userID)
	if err != nil {
		return false, fmt.Errorf("db.RefreshMisconception: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// RefineMisconception rewrites an active note's text (a late Ask Why sharpened the diagnosis).
// The new text must pass the same validation and must not match a dismissed note.
func (d *DB) RefineMisconception(noteID int64, roomID, userID, text string) (AddNoteResult, error) {
	text = CleanNoteText(text)
	norm := NormalizeNoteText(text)
	if norm == "" || isNoneNote(norm) || !ValidNoteText(text) {
		return NoteRejected, nil
	}
	result := NoteAdded
	err := d.withTx(func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT norm_text FROM misconception_notes
			WHERE user_id = ? AND room_id = ? AND status = 'dismissed'`, userID, roomID)
		if err != nil {
			return err
		}
		blocked := false
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				_ = rows.Close()
				return err
			}
			if notesSimilar(norm, n) {
				blocked = true
			}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if blocked {
			result = NoteBlocked
			return nil
		}
		res, err := tx.Exec(`UPDATE misconception_notes
			SET text = ?, norm_text = ?, updated_at = ?, correct_since = 0
			WHERE id = ? AND room_id = ? AND user_id = ? AND status = 'active'`,
			text, norm, time.Now().Unix(), noteID, roomID, userID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			result = NoteRejected
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("db.RefineMisconception: %w", err)
	}
	return result, nil
}

// ReleaseDiagnosis forgets a claim after a transient failure so a later grade can retry.
func (d *DB) ReleaseDiagnosis(questionID int64, userID string) error {
	_, err := d.sql.Exec(`DELETE FROM diagnosis_log WHERE question_id = ? AND user_id = ?`, questionID, userID)
	if err != nil {
		return fmt.Errorf("db.ReleaseDiagnosis: %w", err)
	}
	return nil
}

// ReleaseRediagnosis undoes ClaimRediagnosis after a transient failure.
func (d *DB) ReleaseRediagnosis(questionID int64, userID string) error {
	_, err := d.sql.Exec(`UPDATE diagnosis_log SET rediagnosed = 0, calls = MAX(calls - 1, 1)
		WHERE question_id = ? AND user_id = ? AND rediagnosed = 1`, questionID, userID)
	if err != nil {
		return fmt.Errorf("db.ReleaseRediagnosis: %w", err)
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

// RecentQuestionSkills returns the skill keys of the room's latest n non-replay questions, newest
// first, including ones still waiting in the buffer.
func (d *DB) RecentQuestionSkills(roomID string, n int) ([]string, error) {
	rows, err := d.sql.Query(`SELECT COALESCE(skill_key, '') FROM questions WHERE room_id = ? AND is_spaced_replay = 0 ORDER BY id DESC LIMIT ?`, roomID, n)
	if err != nil {
		return nil, fmt.Errorf("db.RecentQuestionSkills: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, fmt.Errorf("db.RecentQuestionSkills: %w", err)
		}
		out = append(out, key)
	}
	return out, rows.Err()
}

// EarlierQuestion is the gist of a question already asked in a room.
type EarlierQuestion struct{ Title, Prompt, Explanation string }

// notOpenMiss leaves out the questions (alias q) that learner ? missed and has not made up for since
// with a right answer on the same skill. Asking for that idea again is the point of drilling it.
const notOpenMiss = `NOT EXISTS (
	SELECT 1 FROM submissions m WHERE m.question_id = q.id AND m.user_id = ? AND m.score < 0.5
	AND NOT EXISTS (SELECT 1 FROM submissions s JOIN questions l ON l.id = s.question_id
		WHERE s.user_id = m.user_id AND s.score >= 0.9 AND l.room_id = q.room_id AND l.skill_key = q.skill_key
		AND l.is_spaced_replay = 0 AND l.id > q.id))`

// ListEarlierQuestions returns the room's latest n questions and its latest perSkill questions on
// skill, newest first, without replays, questions that were never shown and open misses of learner.
func (d *DB) ListEarlierQuestions(roomID, skill, learner string, n, perSkill int) ([]EarlierQuestion, error) {
	rows, err := d.sql.Query(`
		WITH e AS (SELECT q.id, q.title, q.skill_key, q.payload_json FROM questions q
			WHERE q.room_id = ? AND q.is_spaced_replay = 0 AND q.status != 'flushed' AND `+notOpenMiss+`)
		SELECT title, COALESCE(json_extract(payload_json, '$.prompt'), ''), COALESCE(json_extract(payload_json, '$.explanation'), '')
		FROM e WHERE id IN (SELECT id FROM e ORDER BY id DESC LIMIT ?)
			OR id IN (SELECT id FROM e WHERE skill_key = ? ORDER BY id DESC LIMIT ?)
		ORDER BY id DESC`, roomID, learner, n, skill, perSkill)
	if err != nil {
		return nil, fmt.Errorf("db.ListEarlierQuestions: %w", err)
	}
	defer rows.Close()
	var out []EarlierQuestion
	for rows.Next() {
		var q EarlierQuestion
		if err := rows.Scan(&q.Title, &q.Prompt, &q.Explanation); err != nil {
			return nil, fmt.Errorf("db.ListEarlierQuestions: %w", err)
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

// CountQuestionsBySkill counts the room's non-replay questions per skill key, answered or not.
func (d *DB) CountQuestionsBySkill(roomID string) (map[string]int, error) {
	rows, err := d.sql.Query(`SELECT COALESCE(skill_key, ''), COUNT(*) FROM questions WHERE room_id = ? AND is_spaced_replay = 0 GROUP BY 1`, roomID)
	if err != nil {
		return nil, fmt.Errorf("db.CountQuestionsBySkill: %w", err)
	}
	defer rows.Close()
	out := make(map[string]int)
	for rows.Next() {
		var key string
		var n int
		if err := rows.Scan(&key, &n); err != nil {
			return nil, fmt.Errorf("db.CountQuestionsBySkill: %w", err)
		}
		out[key] = n
	}
	return out, rows.Err()
}

// CountQuestionsByFile maps each skill to the number of non-replay questions generated on any
// skill of the same source (the first enabled source that teaches it).
func (d *DB) CountQuestionsByFile(roomID string) (map[string]int, error) {
	rows, err := d.sql.Query(`
		WITH home AS (
			SELECT t.skill_key, MIN(c.id) AS id FROM chunk_topics t JOIN source_chunks c ON c.id = t.chunk_id JOIN sources s ON s.id = c.source_id
			WHERE c.room_id = ? AND s.enabled = 1 GROUP BY t.skill_key
		), file AS (
			SELECT home.skill_key, c.source_id FROM home JOIN source_chunks c ON c.id = home.id
		), asked AS (
			SELECT file.source_id, COUNT(*) AS n FROM questions q JOIN file ON file.skill_key = q.skill_key
			WHERE q.room_id = ? AND q.is_spaced_replay = 0 GROUP BY file.source_id
		)
		SELECT file.skill_key, COALESCE(asked.n, 0) FROM file LEFT JOIN asked ON asked.source_id = file.source_id`, roomID, roomID)
	if err != nil {
		return nil, fmt.Errorf("db.CountQuestionsByFile: %w", err)
	}
	defer rows.Close()
	out := make(map[string]int)
	for rows.Next() {
		var key string
		var n int
		if err := rows.Scan(&key, &n); err != nil {
			return nil, fmt.Errorf("db.CountQuestionsByFile: %w", err)
		}
		out[key] = n
	}
	return out, rows.Err()
}

// FreshPassagesBySkill adds up, for each skill, the passages of enabled sources that teach it. A
// passage counts 1 while the room has no question on any of its skills, then 1/2, 1/3 and so on:
// the total says how much of the material a question on the skill would newly cover.
func (d *DB) FreshPassagesBySkill(roomID string) (map[string]float64, error) {
	rows, err := d.sql.Query(`
		WITH asked AS (
			SELECT skill_key, COUNT(*) AS n FROM questions WHERE room_id = ? AND is_spaced_replay = 0 GROUP BY skill_key
		), taught AS (
			SELECT t.chunk_id, t.skill_key, COALESCE(asked.n, 0) AS n
			FROM chunk_topics t JOIN source_chunks c ON c.id = t.chunk_id JOIN sources s ON s.id = c.source_id
			LEFT JOIN asked ON asked.skill_key = t.skill_key
			WHERE c.room_id = ? AND s.enabled = 1
		), passage AS (
			SELECT chunk_id, 1.0 / (1 + SUM(n)) AS fresh FROM taught GROUP BY chunk_id
		)
		SELECT taught.skill_key, SUM(passage.fresh) FROM taught JOIN passage USING (chunk_id) GROUP BY taught.skill_key`, roomID, roomID)
	if err != nil {
		return nil, fmt.Errorf("db.FreshPassagesBySkill: %w", err)
	}
	defer rows.Close()
	out := make(map[string]float64)
	for rows.Next() {
		var key string
		var fresh float64
		if err := rows.Scan(&key, &fresh); err != nil {
			return nil, fmt.Errorf("db.FreshPassagesBySkill: %w", err)
		}
		out[key] = fresh
	}
	return out, rows.Err()
}

// AnswerRow is one scored answer.
type AnswerRow struct {
	UserID, SkillKey string
	Difficulty       int
	Score            float64
}

// RecentAnswers returns each learner's latest scored answers in a room, oldest first. Replays are
// left out: a question seen before shows memory, not level.
func (d *DB) RecentAnswers(roomID string, perUser int) ([]AnswerRow, error) {
	rows, err := d.sql.Query(`
		SELECT user_id, skill, difficulty, score FROM (
			SELECT s.user_id, COALESCE(q.skill_key, '') AS skill, COALESCE(q.difficulty, 2) AS difficulty, s.score,
			       q.seq_num, ROW_NUMBER() OVER (PARTITION BY s.user_id ORDER BY q.seq_num DESC) AS nth
			FROM submissions s JOIN questions q ON q.id = s.question_id
			WHERE q.room_id = ? AND q.status = 'revealed' AND q.is_spaced_replay = 0 AND s.score IS NOT NULL)
		WHERE nth <= ? ORDER BY seq_num`, roomID, perUser)
	if err != nil {
		return nil, fmt.Errorf("db.RecentAnswers: %w", err)
	}
	defer rows.Close()
	var out []AnswerRow
	for rows.Next() {
		var a AnswerRow
		if err := rows.Scan(&a.UserID, &a.SkillKey, &a.Difficulty, &a.Score); err != nil {
			return nil, fmt.Errorf("db.RecentAnswers: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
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
