package db

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Room represents a study room row in SQLite.
type Room struct {
	ID                string
	OwnerID           *string
	Title             string
	BrainMode         string
	TargetPolicy      string
	AllowGuests       bool
	AllowGuestUploads bool
	AgentTokenHash    *string
	LLMConfigJSON     *string
	State             string
	CurrentQID        *int64
	TimerRemaining    *int
	CreatedAt         int64
}

// User represents a participant or registered account row.
type User struct {
	ID           string
	Username     *string
	DisplayName  string
	PasswordHash *string
	IsGuest      bool
	CreatedAt    int64
}

// Session represents a persisted device or account session.
type Session struct {
	TokenHash string
	UserID    string
	ExpiresAt int64
	CreatedAt int64
}

// RoomMember represents a user's durable membership in a room.
type RoomMember struct {
	RoomID   string
	UserID   string
	Role     string
	JoinedAt int64
}

// RoomMemberInfo combines room membership with user display metadata.
type RoomMemberInfo struct {
	RoomID      string
	UserID      string
	DisplayName string
	Role        string
	IsGuest     bool
	JoinedAt    int64
}

// QuestionInput specifies fields for inserting a newly validated question.
type QuestionInput struct {
	RoomID           string
	Status           string
	SkillKey         string
	Difficulty       int
	QType            string
	Title            string
	PayloadJSON      string
	DedupSignature   string
	IsSpacedReplay   bool
	SourceQuestionID *int64
}

// QuestionRow represents a stored question in the queue or history.
type QuestionRow struct {
	ID               int64
	RoomID           string
	SeqNum           *int64
	Status           string
	SkillKey         string
	Difficulty       int
	QType            string
	Title            string
	PayloadJSON      string
	DedupSignature   string
	IsSpacedReplay   bool
	SourceQuestionID *int64
	CreatedAt        int64
}

// DedupInfo holds compact fields used for question deduplication checks.
type DedupInfo struct {
	ID             int64
	QType          string
	SkillKey       string
	Title          string
	DedupSignature string
}

// SubmissionInput specifies a player's answer/score upsert for a question.
type SubmissionInput struct {
	QuestionID int64
	UserID     string
	AnswerJSON string
	IsLockedIn bool
	Score      *float64
	Feedback   *string
}

// SubmissionRow represents a stored submission joined with display name.
type SubmissionRow struct {
	QuestionID  int64
	UserID      string
	DisplayName string
	AnswerJSON  string
	IsLockedIn  bool
	Score       *float64
	Feedback    *string
	SubmittedAt int64
}

// UserScoreSummary aggregates a user's scored submissions in a room.
type UserScoreSummary struct {
	UserID      string  `json:"user_id"`
	DisplayName string  `json:"display_name"`
	Answered    int     `json:"answered"`
	Correct     int     `json:"correct"`
	TotalScore  float64 `json:"total_score"`
}

// ClarifyInput specifies a message to append to a question's Ask Why / Dispute thread.
type ClarifyInput struct {
	QuestionID int64   `json:"question_id"`
	UserID     *string `json:"user_id,omitempty"`
	SenderType string  `json:"sender_type"`
	SenderName string  `json:"sender_name"`
	IsDispute  bool    `json:"is_dispute"`
	Content    string  `json:"content"`
}

// ClarifyRow represents a stored clarify thread message.
type ClarifyRow struct {
	ID         int64   `json:"id"`
	QuestionID int64   `json:"question_id"`
	UserID     *string `json:"user_id,omitempty"`
	SenderType string  `json:"sender_type"`
	SenderName string  `json:"sender_name"`
	IsDispute  bool    `json:"is_dispute"`
	Content    string  `json:"content"`
	CreatedAt  int64   `json:"created_at"`
}

// DirectiveRow represents a room steering directive.
type DirectiveRow struct {
	ID         int64   `json:"id"`
	RoomID     string  `json:"room_id"`
	UserID     *string `json:"user_id,omitempty"`
	AuthorName string  `json:"author_name"`
	Text       string  `json:"text"`
	Remaining  *int    `json:"remaining"`
	Active     bool    `json:"active"`
	CreatedAt  int64   `json:"created_at"`
}

// MasteryRow represents a user's EMA mastery and hysteresis state for a skill.
type MasteryRow struct {
	UserID       string  `json:"user_id"`
	RoomID       string  `json:"room_id"`
	SkillKey     string  `json:"skill_key"`
	Mastery      float64 `json:"mastery"`
	Difficulty   int     `json:"difficulty"`
	ConsecHigh   int     `json:"consec_high"`
	ConsecLow    int     `json:"consec_low"`
	Attempts     int     `json:"attempts"`
	LastMissNote *string `json:"last_miss_note,omitempty"`
	UpdatedAt    int64   `json:"updated_at"`
}

func (d *DB) withTx(fn func(*sql.Tx) error) error {
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func randHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nullStr(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

func nullStrPtr(p *string) sql.NullString {
	if p == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *p, Valid: true}
}

func nullInt64Ptr(p *int64) sql.NullInt64 {
	if p == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *p, Valid: true}
}

func nullIntPtr(p *int) sql.NullInt64 {
	if p == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*p), Valid: true}
}

func nullFloat64Ptr(p *float64) sql.NullFloat64 {
	if p == nil {
		return sql.NullFloat64{}
	}
	return sql.NullFloat64{Float64: *p, Valid: true}
}

func strPtr(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	v := ns.String
	return &v
}

func int64Ptr(ni sql.NullInt64) *int64 {
	if !ni.Valid {
		return nil
	}
	v := ni.Int64
	return &v
}

func intPtr(ni sql.NullInt64) *int {
	if !ni.Valid {
		return nil
	}
	v := int(ni.Int64)
	return &v
}

func float64Ptr(nf sql.NullFloat64) *float64 {
	if !nf.Valid {
		return nil
	}
	v := nf.Float64
	return &v
}

// GetOrCreateServerSecret returns the persisted 32-byte HMAC secret from the settings table,
// generating and storing a new random secret on first run.
func (d *DB) GetOrCreateServerSecret() ([]byte, error) {
	const key = "server_secret"

	candidateHex, err := randHex(32)
	if err != nil {
		return nil, fmt.Errorf("db.GetOrCreateServerSecret: rand: %w", err)
	}

	var storedHex string
	err = d.withTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO settings (key, value) VALUES (?, ?)`, key, candidateHex); err != nil {
			return err
		}
		return tx.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&storedHex)
	})
	if err != nil {
		return nil, fmt.Errorf("db.GetOrCreateServerSecret: %w", err)
	}

	secret, err := hex.DecodeString(storedHex)
	if err != nil {
		return nil, fmt.Errorf("db.GetOrCreateServerSecret: decode secret: %w", err)
	}
	return secret, nil
}

// EnsureDefaultRoom creates the room if it does not already exist, then returns it.
func (d *DB) EnsureDefaultRoom(id, title, brainMode, agentTokenHash string) (*Room, error) {
	now := time.Now().Unix()
	_, err := d.sql.Exec(`
		INSERT OR IGNORE INTO rooms (
			id, title, brain_mode, target_policy, allow_guests, allow_guest_uploads,
			agent_token_hash, state, created_at
		) VALUES (?, ?, ?, 'weakest_active', 1, 0, ?, 'WAITING_FOR_Q', ?)`,
		id, title, brainMode, nullStr(agentTokenHash), now,
	)
	if err != nil {
		return nil, fmt.Errorf("db.EnsureDefaultRoom: %w", err)
	}
	return d.GetRoom(id)
}

// GetRoom fetches a room by ID.
func (d *DB) GetRoom(id string) (*Room, error) {
	var r Room
	var ownerID, agentTokenHash, llmConfig sql.NullString
	var allowGuests, allowGuestUploads int
	var currentQID, timerRemaining sql.NullInt64

	err := d.sql.QueryRow(`
		SELECT id, owner_id, title, brain_mode, target_policy, allow_guests,
		       allow_guest_uploads, agent_token_hash, llm_config_json, state,
		       current_q_id, timer_remaining, created_at
		FROM rooms
		WHERE id = ?`, id,
	).Scan(
		&r.ID, &ownerID, &r.Title, &r.BrainMode, &r.TargetPolicy, &allowGuests,
		&allowGuestUploads, &agentTokenHash, &llmConfig, &r.State,
		&currentQID, &timerRemaining, &r.CreatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("db.GetRoom: %w", err)
	}

	r.OwnerID = strPtr(ownerID)
	r.AllowGuests = allowGuests != 0
	r.AllowGuestUploads = allowGuestUploads != 0
	r.AgentTokenHash = strPtr(agentTokenHash)
	r.LLMConfigJSON = strPtr(llmConfig)
	r.CurrentQID = int64Ptr(currentQID)
	r.TimerRemaining = intPtr(timerRemaining)
	return &r, nil
}

// UpdateRoomState updates durable room lifecycle fields.
func (d *DB) UpdateRoomState(id, state string, currentQID *int64, timerRemaining *int) error {
	res, err := d.sql.Exec(`
		UPDATE rooms
		SET state = ?, current_q_id = ?, timer_remaining = ?
		WHERE id = ?`,
		state, nullInt64Ptr(currentQID), nullIntPtr(timerRemaining), id,
	)
	if err != nil {
		return fmt.Errorf("db.UpdateRoomState: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db.UpdateRoomState: rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("db.UpdateRoomState: %w", sql.ErrNoRows)
	}
	return nil
}

// UpdateRoomTokenHash rotates or clears the room's scoped agent bearer token hash.
func (d *DB) UpdateRoomTokenHash(id, hash string) error {
	res, err := d.sql.Exec(`UPDATE rooms SET agent_token_hash = ? WHERE id = ?`, nullStr(hash), id)
	if err != nil {
		return fmt.Errorf("db.UpdateRoomTokenHash: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db.UpdateRoomTokenHash: rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("db.UpdateRoomTokenHash: %w", sql.ErrNoRows)
	}
	return nil
}

// CreateUser inserts a new local/guest user row with a generated ID.
func (d *DB) CreateUser(displayName string, isGuest bool) (*User, error) {
	idSuffix, err := randHex(12)
	if err != nil {
		return nil, fmt.Errorf("db.CreateUser: rand: %w", err)
	}
	id := "usr_" + idSuffix
	now := time.Now().Unix()

	_, err = d.sql.Exec(`
		INSERT INTO users (id, display_name, is_guest, created_at)
		VALUES (?, ?, ?, ?)`,
		id, displayName, boolToInt(isGuest), now,
	)
	if err != nil {
		return nil, fmt.Errorf("db.CreateUser: %w", err)
	}

	return &User{
		ID:          id,
		DisplayName: displayName,
		IsGuest:     isGuest,
		CreatedAt:   now,
	}, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanUser(s rowScanner) (*User, error) {
	var u User
	var username, passwordHash sql.NullString
	var isGuest int
	if err := s.Scan(&u.ID, &username, &u.DisplayName, &passwordHash, &isGuest, &u.CreatedAt); err != nil {
		return nil, err
	}
	u.Username = strPtr(username)
	u.PasswordHash = strPtr(passwordHash)
	u.IsGuest = isGuest != 0
	return &u, nil
}

// GetUser fetches a user by ID.
func (d *DB) GetUser(id string) (*User, error) {
	row := d.sql.QueryRow(`
		SELECT id, username, display_name, password_hash, is_guest, created_at
		FROM users
		WHERE id = ?`, id,
	)
	u, err := scanUser(row)
	if err != nil {
		return nil, fmt.Errorf("db.GetUser: %w", err)
	}
	return u, nil
}

// FindUserByNameInRoom finds a member in roomID matching displayName (case-insensitive).
// Returns (nil, nil) if no matching member exists in the room.
func (d *DB) FindUserByNameInRoom(roomID, displayName string) (*User, error) {
	row := d.sql.QueryRow(`
		SELECT u.id, u.username, u.display_name, u.password_hash, u.is_guest, u.created_at
		FROM room_members rm
		JOIN users u ON u.id = rm.user_id
		WHERE rm.room_id = ? AND u.display_name = ? COLLATE NOCASE
		ORDER BY rm.joined_at ASC, rm.rowid ASC
		LIMIT 1`,
		roomID, displayName,
	)
	u, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("db.FindUserByNameInRoom: %w", err)
	}
	return u, nil
}

// CreateSession stores a hashed device or auth session token.
func (d *DB) CreateSession(tokenHash, userID string, expiresAt int64) error {
	now := time.Now().Unix()
	_, err := d.sql.Exec(`
		INSERT INTO sessions (token_hash, user_id, expires_at, created_at)
		VALUES (?, ?, ?, ?)`,
		tokenHash, userID, expiresAt, now,
	)
	if err != nil {
		return fmt.Errorf("db.CreateSession: %w", err)
	}
	return nil
}

// GetUserBySessionHash resolves an unexpired session token hash to its user.
func (d *DB) GetUserBySessionHash(tokenHash string, nowUnix int64) (*User, error) {
	row := d.sql.QueryRow(`
		SELECT u.id, u.username, u.display_name, u.password_hash, u.is_guest, u.created_at
		FROM sessions s
		JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = ? AND s.expires_at > ?`,
		tokenHash, nowUnix,
	)
	u, err := scanUser(row)
	if err != nil {
		return nil, fmt.Errorf("db.GetUserBySessionHash: %w", err)
	}
	return u, nil
}

// RebindSessionUser reassigns an existing session token hash to newUserID (used for device pairing).
func (d *DB) RebindSessionUser(tokenHash, newUserID string) error {
	res, err := d.sql.Exec(`UPDATE sessions SET user_id = ? WHERE token_hash = ?`, newUserID, tokenHash)
	if err != nil {
		return fmt.Errorf("db.RebindSessionUser: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db.RebindSessionUser: rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("db.RebindSessionUser: %w", sql.ErrNoRows)
	}
	return nil
}

// UpsertRoomMember creates or updates a user's membership role in a room.
func (d *DB) UpsertRoomMember(roomID, userID, role string) error {
	now := time.Now().Unix()
	_, err := d.sql.Exec(`
		INSERT INTO room_members (room_id, user_id, role, joined_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(room_id, user_id) DO UPDATE SET role = excluded.role`,
		roomID, userID, role, now,
	)
	if err != nil {
		return fmt.Errorf("db.UpsertRoomMember: %w", err)
	}
	return nil
}

// ListRoomMembers returns durable members for a room ordered by join time.
func (d *DB) ListRoomMembers(roomID string) ([]RoomMemberInfo, error) {
	rows, err := d.sql.Query(`
		SELECT rm.room_id, rm.user_id, u.display_name, rm.role, u.is_guest, rm.joined_at
		FROM room_members rm
		JOIN users u ON u.id = rm.user_id
		WHERE rm.room_id = ?
		ORDER BY rm.joined_at ASC, rm.rowid ASC`, roomID,
	)
	if err != nil {
		return nil, fmt.Errorf("db.ListRoomMembers: %w", err)
	}
	defer rows.Close()

	var members []RoomMemberInfo
	for rows.Next() {
		var m RoomMemberInfo
		var isGuest int
		if err := rows.Scan(&m.RoomID, &m.UserID, &m.DisplayName, &m.Role, &isGuest, &m.JoinedAt); err != nil {
			return nil, fmt.Errorf("db.ListRoomMembers: scan: %w", err)
		}
		m.IsGuest = isGuest != 0
		members = append(members, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db.ListRoomMembers: rows: %w", err)
	}
	return members, nil
}

// InsertQuestion inserts a question (defaulting empty status to "buffered") and returns its ID.
func (d *DB) InsertQuestion(q *QuestionInput) (int64, error) {
	if q == nil {
		return 0, errors.New("db.InsertQuestion: input is nil")
	}
	status := q.Status
	if status == "" {
		status = "buffered"
	}
	now := time.Now().Unix()

	res, err := d.sql.Exec(`
		INSERT INTO questions (
			room_id, status, skill_key, difficulty, q_type, title,
			payload_json, dedup_signature, is_spaced_replay, source_question_id, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		q.RoomID, status, nullStr(q.SkillKey), q.Difficulty, q.QType, q.Title,
		q.PayloadJSON, q.DedupSignature, boolToInt(q.IsSpacedReplay),
		nullInt64Ptr(q.SourceQuestionID), now,
	)
	if err != nil {
		return 0, fmt.Errorf("db.InsertQuestion: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("db.InsertQuestion: last insert id: %w", err)
	}
	return id, nil
}

func scanQuestionRow(s rowScanner) (*QuestionRow, error) {
	var q QuestionRow
	var seqNum, difficulty, sourceQID sql.NullInt64
	var skillKey sql.NullString
	var isReplay int

	err := s.Scan(
		&q.ID, &q.RoomID, &seqNum, &q.Status, &skillKey, &difficulty,
		&q.QType, &q.Title, &q.PayloadJSON, &q.DedupSignature,
		&isReplay, &sourceQID, &q.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	q.SeqNum = int64Ptr(seqNum)
	q.SkillKey = skillKey.String
	if difficulty.Valid {
		q.Difficulty = int(difficulty.Int64)
	}
	q.IsSpacedReplay = isReplay != 0
	q.SourceQuestionID = int64Ptr(sourceQID)
	return &q, nil
}

// PopNextBufferedQuestion atomically claims the oldest buffered question in roomID,
// assigns the next seq_num, marks it 'active', and returns it.
// Returns (nil, nil) if no buffered question is available.
func (d *DB) PopNextBufferedQuestion(roomID string) (*QuestionRow, error) {
	var popped *QuestionRow
	err := d.withTx(func(tx *sql.Tx) error {
		var qID int64
		err := tx.QueryRow(`
			SELECT id FROM questions
			WHERE room_id = ? AND status = 'buffered'
			ORDER BY id ASC
			LIMIT 1`, roomID,
		).Scan(&qID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		var nextSeq int64
		if err := tx.QueryRow(`SELECT COALESCE(MAX(seq_num), 0) + 1 FROM questions WHERE room_id = ?`, roomID).Scan(&nextSeq); err != nil {
			return err
		}

		if _, err := tx.Exec(`UPDATE questions SET status = 'active', seq_num = ? WHERE id = ?`, nextSeq, qID); err != nil {
			return err
		}

		row := tx.QueryRow(`
			SELECT id, room_id, seq_num, status, skill_key, difficulty, q_type, title,
			       payload_json, dedup_signature, is_spaced_replay, source_question_id, created_at
			FROM questions
			WHERE id = ?`, qID,
		)
		popped, err = scanQuestionRow(row)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("db.PopNextBufferedQuestion: %w", err)
	}
	return popped, nil
}

// ActivateQuestion marks a specific question in roomID as 'active' and assigns a seq_num if unset.
func (d *DB) ActivateQuestion(roomID string, qID int64) error {
	err := d.withTx(func(tx *sql.Tx) error {
		var seq sql.NullInt64
		err := tx.QueryRow(`SELECT seq_num FROM questions WHERE id = ? AND room_id = ?`, qID, roomID).Scan(&seq)
		if err != nil {
			return err
		}
		if seq.Valid {
			_, err = tx.Exec(`UPDATE questions SET status = 'active' WHERE id = ?`, qID)
			return err
		}
		var nextSeq int64
		if err := tx.QueryRow(`SELECT COALESCE(MAX(seq_num), 0) + 1 FROM questions WHERE room_id = ?`, roomID).Scan(&nextSeq); err != nil {
			return err
		}
		_, err = tx.Exec(`UPDATE questions SET status = 'active', seq_num = ? WHERE id = ?`, nextSeq, qID)
		return err
	})
	if err != nil {
		return fmt.Errorf("db.ActivateQuestion: %w", err)
	}
	return nil
}

// GetQuestion retrieves a question by ID.
func (d *DB) GetQuestion(id int64) (*QuestionRow, error) {
	row := d.sql.QueryRow(`
		SELECT id, room_id, seq_num, status, skill_key, difficulty, q_type, title,
		       payload_json, dedup_signature, is_spaced_replay, source_question_id, created_at
		FROM questions
		WHERE id = ?`, id,
	)
	q, err := scanQuestionRow(row)
	if err != nil {
		return nil, fmt.Errorf("db.GetQuestion: %w", err)
	}
	return q, nil
}

// ListQuestionsByStatus returns questions in roomID matching status ordered by sequence/ID.
func (d *DB) ListQuestionsByStatus(roomID, status string) ([]QuestionRow, error) {
	rows, err := d.sql.Query(`
		SELECT id, room_id, seq_num, status, skill_key, difficulty, q_type, title,
		       payload_json, dedup_signature, is_spaced_replay, source_question_id, created_at
		FROM questions
		WHERE room_id = ? AND status = ?
		ORDER BY COALESCE(seq_num, id) ASC, id ASC`,
		roomID, status,
	)
	if err != nil {
		return nil, fmt.Errorf("db.ListQuestionsByStatus: %w", err)
	}
	defer rows.Close()

	var out []QuestionRow
	for rows.Next() {
		q, err := scanQuestionRow(rows)
		if err != nil {
			return nil, fmt.Errorf("db.ListQuestionsByStatus: scan: %w", err)
		}
		out = append(out, *q)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db.ListQuestionsByStatus: rows: %w", err)
	}
	return out, nil
}

// MarkQuestionRevealed transitions a question's status to 'revealed'.
func (d *DB) MarkQuestionRevealed(id int64) error {
	res, err := d.sql.Exec(`UPDATE questions SET status = 'revealed' WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("db.MarkQuestionRevealed: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db.MarkQuestionRevealed: rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("db.MarkQuestionRevealed: %w", sql.ErrNoRows)
	}
	return nil
}

// FlushBufferedQuestions marks all buffered questions in roomID as 'flushed' and returns the count.
func (d *DB) FlushBufferedQuestions(roomID string) (int64, error) {
	res, err := d.sql.Exec(`
		UPDATE questions
		SET status = 'flushed'
		WHERE room_id = ? AND status = 'buffered'`, roomID,
	)
	if err != nil {
		return 0, fmt.Errorf("db.FlushBufferedQuestions: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("db.FlushBufferedQuestions: rows affected: %w", err)
	}
	return n, nil
}

// CountBufferedQuestions returns the number of buffered questions waiting in roomID.
func (d *DB) CountBufferedQuestions(roomID string) (int, error) {
	var count int
	err := d.sql.QueryRow(`SELECT COUNT(*) FROM questions WHERE room_id = ? AND status = 'buffered'`, roomID).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("db.CountBufferedQuestions: %w", err)
	}
	return count, nil
}

// ListRecentDedupInfo returns recent non-flushed question signatures for dedup checking.
func (d *DB) ListRecentDedupInfo(roomID string, limit int) ([]DedupInfo, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := d.sql.Query(`
		SELECT id, q_type, COALESCE(skill_key, ''), title, dedup_signature
		FROM questions
		WHERE room_id = ? AND status != 'flushed'
		ORDER BY id DESC
		LIMIT ?`, roomID, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("db.ListRecentDedupInfo: %w", err)
	}
	defer rows.Close()

	var out []DedupInfo
	for rows.Next() {
		var item DedupInfo
		if err := rows.Scan(&item.ID, &item.QType, &item.SkillKey, &item.Title, &item.DedupSignature); err != nil {
			return nil, fmt.Errorf("db.ListRecentDedupInfo: scan: %w", err)
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db.ListRecentDedupInfo: rows: %w", err)
	}
	return out, nil
}

// RevealedQuestionScores holds a revealed question alongside each participant's score.
type RevealedQuestionScores struct {
	Question QuestionRow
	Scores   map[string]float64
}

// ListRevealedQuestionsWithScores fetches recently revealed questions and their per-user
// submission scores in two batch queries (eliminating N+1 queries on history/broadcasts).
func (d *DB) ListRevealedQuestionsWithScores(roomID string, limit int) ([]RevealedQuestionScores, error) {
	qs, err := d.ListRevealedQuestions(roomID, limit)
	if err != nil {
		return nil, err
	}
	if len(qs) == 0 {
		return nil, nil
	}

	out := make([]RevealedQuestionScores, len(qs))
	idxByQID := make(map[int64]int, len(qs))
	placeholders := make([]string, len(qs))
	args := make([]any, len(qs))
	for i := range qs {
		out[i] = RevealedQuestionScores{
			Question: qs[i],
			Scores:   make(map[string]float64),
		}
		idxByQID[qs[i].ID] = i
		placeholders[i] = "?"
		args[i] = qs[i].ID
	}

	query := `SELECT question_id, user_id, score FROM submissions WHERE score IS NOT NULL AND question_id IN (` +
		strings.Join(placeholders, ",") + `)`
	rows, err := d.sql.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("db.ListRevealedQuestionsWithScores: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var qID int64
		var uid string
		var score float64
		if err := rows.Scan(&qID, &uid, &score); err != nil {
			return nil, fmt.Errorf("db.ListRevealedQuestionsWithScores: scan: %w", err)
		}
		if idx, ok := idxByQID[qID]; ok {
			out[idx].Scores[uid] = score
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db.ListRevealedQuestionsWithScores: rows: %w", err)
	}
	return out, nil
}

// ListRevealedQuestions returns recently revealed questions in roomID ordered newest first.
func (d *DB) ListRevealedQuestions(roomID string, limit int) ([]QuestionRow, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := d.sql.Query(`
		SELECT id, room_id, seq_num, status, skill_key, difficulty, q_type, title,
		       payload_json, dedup_signature, is_spaced_replay, source_question_id, created_at
		FROM questions
		WHERE room_id = ? AND status = 'revealed'
		ORDER BY seq_num DESC, id DESC
		LIMIT ?`, roomID, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("db.ListRevealedQuestions: %w", err)
	}
	defer rows.Close()

	var out []QuestionRow
	for rows.Next() {
		q, err := scanQuestionRow(rows)
		if err != nil {
			return nil, fmt.Errorf("db.ListRevealedQuestions: scan: %w", err)
		}
		out = append(out, *q)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db.ListRevealedQuestions: rows: %w", err)
	}
	return out, nil
}

// UpsertSubmission stores or updates a player's draft/locked-in/graded submission.
func (d *DB) UpsertSubmission(sub *SubmissionInput) error {
	if sub == nil {
		return errors.New("db.UpsertSubmission: input is nil")
	}
	now := time.Now().Unix()
	_, err := d.sql.Exec(`
		INSERT INTO submissions (
			question_id, user_id, answer_json, is_locked_in, score, feedback, submitted_at
		) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(question_id, user_id) DO UPDATE SET
			answer_json  = excluded.answer_json,
			is_locked_in = excluded.is_locked_in,
			score        = COALESCE(excluded.score, submissions.score),
			feedback     = COALESCE(excluded.feedback, submissions.feedback),
			submitted_at = excluded.submitted_at`,
		sub.QuestionID, sub.UserID, sub.AnswerJSON, boolToInt(sub.IsLockedIn),
		nullFloat64Ptr(sub.Score), nullStrPtr(sub.Feedback), now,
	)
	if err != nil {
		return fmt.Errorf("db.UpsertSubmission: %w", err)
	}
	return nil
}

// ListSubmissionsForQuestion returns all submissions for a question ordered by submission time.
func (d *DB) ListSubmissionsForQuestion(qID int64) ([]SubmissionRow, error) {
	rows, err := d.sql.Query(`
		SELECT s.question_id, s.user_id, u.display_name, s.answer_json,
		       s.is_locked_in, s.score, s.feedback, s.submitted_at
		FROM submissions s
		JOIN users u ON u.id = s.user_id
		WHERE s.question_id = ?
		ORDER BY s.submitted_at ASC`, qID,
	)
	if err != nil {
		return nil, fmt.Errorf("db.ListSubmissionsForQuestion: %w", err)
	}
	defer rows.Close()

	var out []SubmissionRow
	for rows.Next() {
		var r SubmissionRow
		var isLockedIn int
		var score sql.NullFloat64
		var feedback sql.NullString
		if err := rows.Scan(
			&r.QuestionID, &r.UserID, &r.DisplayName, &r.AnswerJSON,
			&isLockedIn, &score, &feedback, &r.SubmittedAt,
		); err != nil {
			return nil, fmt.Errorf("db.ListSubmissionsForQuestion: scan: %w", err)
		}
		r.IsLockedIn = isLockedIn != 0
		r.Score = float64Ptr(score)
		r.Feedback = strPtr(feedback)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db.ListSubmissionsForQuestion: rows: %w", err)
	}
	return out, nil
}

// GetRoomUserScores computes cumulative score totals per user across scored submissions in roomID.
func (d *DB) GetRoomUserScores(roomID string) (map[string]UserScoreSummary, error) {
	rows, err := d.sql.Query(`
		SELECT s.user_id, u.display_name, COUNT(*) AS answered,
		       COALESCE(SUM(CASE WHEN s.score >= 1.0 THEN 1 ELSE 0 END), 0) AS correct,
		       COALESCE(SUM(s.score), 0.0) AS total_score
		FROM submissions s
		JOIN questions q ON q.id = s.question_id
		JOIN users u ON u.id = s.user_id
		WHERE q.room_id = ? AND s.score IS NOT NULL
		GROUP BY s.user_id, u.display_name`, roomID,
	)
	if err != nil {
		return nil, fmt.Errorf("db.GetRoomUserScores: %w", err)
	}
	defer rows.Close()

	out := make(map[string]UserScoreSummary)
	for rows.Next() {
		var s UserScoreSummary
		if err := rows.Scan(&s.UserID, &s.DisplayName, &s.Answered, &s.Correct, &s.TotalScore); err != nil {
			return nil, fmt.Errorf("db.GetRoomUserScores: scan: %w", err)
		}
		out[s.UserID] = s
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db.GetRoomUserScores: rows: %w", err)
	}
	return out, nil
}

func scanClarifyRow(s rowScanner) (*ClarifyRow, error) {
	var c ClarifyRow
	var userID sql.NullString
	var isDispute int
	if err := s.Scan(
		&c.ID, &c.QuestionID, &userID, &c.SenderType,
		&c.SenderName, &isDispute, &c.Content, &c.CreatedAt,
	); err != nil {
		return nil, err
	}
	c.UserID = strPtr(userID)
	c.IsDispute = isDispute != 0
	return &c, nil
}

// InsertClarifyMessage appends a message to a question's shared Ask Why / Dispute thread.
func (d *DB) InsertClarifyMessage(msg *ClarifyInput) (*ClarifyRow, error) {
	if msg == nil {
		return nil, errors.New("db.InsertClarifyMessage: input is nil")
	}
	now := time.Now().Unix()
	res, err := d.sql.Exec(`
		INSERT INTO clarify_messages (
			question_id, user_id, sender_type, sender_name, is_dispute, content, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		msg.QuestionID, nullStrPtr(msg.UserID), msg.SenderType, msg.SenderName,
		boolToInt(msg.IsDispute), msg.Content, now,
	)
	if err != nil {
		return nil, fmt.Errorf("db.InsertClarifyMessage: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("db.InsertClarifyMessage: last insert id: %w", err)
	}
	return &ClarifyRow{
		ID:         id,
		QuestionID: msg.QuestionID,
		UserID:     msg.UserID,
		SenderType: msg.SenderType,
		SenderName: msg.SenderName,
		IsDispute:  msg.IsDispute,
		Content:    msg.Content,
		CreatedAt:  now,
	}, nil
}

// ListClarifyMessages returns all clarify messages for qID in chronological order.
func (d *DB) ListClarifyMessages(qID int64) ([]ClarifyRow, error) {
	rows, err := d.sql.Query(`
		SELECT id, question_id, user_id, sender_type, sender_name, is_dispute, content, created_at
		FROM clarify_messages
		WHERE question_id = ?
		ORDER BY id ASC`, qID,
	)
	if err != nil {
		return nil, fmt.Errorf("db.ListClarifyMessages: %w", err)
	}
	defer rows.Close()

	var out []ClarifyRow
	for rows.Next() {
		c, err := scanClarifyRow(rows)
		if err != nil {
			return nil, fmt.Errorf("db.ListClarifyMessages: scan: %w", err)
		}
		out = append(out, *c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db.ListClarifyMessages: rows: %w", err)
	}
	return out, nil
}

// GetLatestPendingClarify returns the most recent user clarify message in roomID that has
// no subsequent 'ai' reply on the same question, or (nil, nil) if none is pending.
func (d *DB) GetLatestPendingClarify(roomID string) (*ClarifyRow, error) {
	row := d.sql.QueryRow(`
		SELECT cm.id, cm.question_id, cm.user_id, cm.sender_type, cm.sender_name,
		       cm.is_dispute, cm.content, cm.created_at
		FROM clarify_messages cm
		JOIN questions q ON q.id = cm.question_id
		WHERE q.room_id = ?
		  AND cm.sender_type = 'user'
		  AND NOT EXISTS (
		      SELECT 1 FROM clarify_messages r
		      WHERE r.question_id = cm.question_id
		        AND r.sender_type = 'ai'
		        AND r.id > cm.id
		  )
		ORDER BY cm.id DESC
		LIMIT 1`, roomID,
	)
	c, err := scanClarifyRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("db.GetLatestPendingClarify: %w", err)
	}
	return c, nil
}

// InsertDirective creates an active room steering directive (remaining == nil means pinned).
func (d *DB) InsertDirective(roomID, userID, authorName, text string, remaining *int) (*DirectiveRow, error) {
	now := time.Now().Unix()
	var uid *string
	if userID != "" {
		u := userID
		uid = &u
	}
	res, err := d.sql.Exec(`
		INSERT INTO directives (room_id, user_id, author_name, text, remaining, active, created_at)
		VALUES (?, ?, ?, ?, ?, 1, ?)`,
		roomID, nullStrPtr(uid), authorName, text, nullIntPtr(remaining), now,
	)
	if err != nil {
		return nil, fmt.Errorf("db.InsertDirective: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("db.InsertDirective: last insert id: %w", err)
	}
	return &DirectiveRow{
		ID:         id,
		RoomID:     roomID,
		UserID:     uid,
		AuthorName: authorName,
		Text:       text,
		Remaining:  remaining,
		Active:     true,
		CreatedAt:  now,
	}, nil
}

// DeactivateDirective marks a directive inactive inside roomID.
func (d *DB) DeactivateDirective(roomID string, id int64) error {
	res, err := d.sql.Exec(`UPDATE directives SET active = 0 WHERE room_id = ? AND id = ?`, roomID, id)
	if err != nil {
		return fmt.Errorf("db.DeactivateDirective: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db.DeactivateDirective: rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("db.DeactivateDirective: %w", sql.ErrNoRows)
	}
	return nil
}

// ListActiveDirectives returns active steering directives for roomID in insertion order.
func (d *DB) ListActiveDirectives(roomID string) ([]DirectiveRow, error) {
	rows, err := d.sql.Query(`
		SELECT id, room_id, user_id, author_name, text, remaining, active, created_at
		FROM directives
		WHERE room_id = ? AND active = 1
		ORDER BY id ASC`, roomID,
	)
	if err != nil {
		return nil, fmt.Errorf("db.ListActiveDirectives: %w", err)
	}
	defer rows.Close()

	var out []DirectiveRow
	for rows.Next() {
		var r DirectiveRow
		var userID sql.NullString
		var remaining sql.NullInt64
		var active int
		if err := rows.Scan(
			&r.ID, &r.RoomID, &userID, &r.AuthorName, &r.Text, &remaining, &active, &r.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("db.ListActiveDirectives: scan: %w", err)
		}
		r.UserID = strPtr(userID)
		r.Remaining = intPtr(remaining)
		r.Active = active != 0
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db.ListActiveDirectives: rows: %w", err)
	}
	return out, nil
}

// DecrementDirectiveCounts decrements non-pinned active directives and deactivates expired ones.
func (d *DB) DecrementDirectiveCounts(roomID string) error {
	err := d.withTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`
			UPDATE directives
			SET remaining = remaining - 1
			WHERE room_id = ? AND active = 1 AND remaining IS NOT NULL`, roomID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(`
			UPDATE directives
			SET active = 0
			WHERE room_id = ? AND active = 1 AND remaining IS NOT NULL AND remaining <= 0`, roomID,
		); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("db.DecrementDirectiveCounts: %w", err)
	}
	return nil
}

// UpdateUserSkillMastery updates EMA mastery (alpha=0.25, m0=0.30) and difficulty hysteresis (1..5).
func (d *DB) UpdateUserSkillMastery(userID, roomID, skillKey string, score float64, missNote string) error {
	if score < 0 {
		score = 0
	} else if score > 1 {
		score = 1
	}

	now := time.Now().Unix()
	err := d.withTx(func(tx *sql.Tx) error {
		mastery := 0.30
		difficulty := 2
		consecHigh := 0
		consecLow := 0
		attempts := 0
		var prevMissNote sql.NullString

		err := tx.QueryRow(`
			SELECT mastery, difficulty, consec_high, consec_low, attempts, last_miss_note
			FROM user_skill_mastery
			WHERE user_id = ? AND room_id = ? AND skill_key = ?`,
			userID, roomID, skillKey,
		).Scan(&mastery, &difficulty, &consecHigh, &consecLow, &attempts, &prevMissNote)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		mastery = 0.75*mastery + 0.25*score
		attempts++

		switch {
		case score >= 0.9:
			consecHigh++
			consecLow = 0
		case score < 0.5:
			consecLow++
			consecHigh = 0
		default:
			consecHigh = 0
			consecLow = 0
		}

		// Hysteresis step with level-change counter reset to avoid double-stepping on a single streak.
		if (mastery >= 0.80 && score >= 0.5) || consecHigh >= 2 {
			if difficulty < 5 {
				difficulty++
				consecHigh = 0
				consecLow = 0
			}
		} else if (mastery <= 0.35 && score < 0.9) || consecLow >= 2 {
			if difficulty > 1 {
				difficulty--
				consecHigh = 0
				consecLow = 0
			}
		}

		noteToStore := prevMissNote
		if missNote != "" {
			noteToStore = sql.NullString{String: missNote, Valid: true}
		}

		_, err = tx.Exec(`
			INSERT INTO user_skill_mastery (
				user_id, room_id, skill_key, mastery, difficulty,
				consec_high, consec_low, attempts, last_miss_note, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(user_id, room_id, skill_key) DO UPDATE SET
				mastery        = excluded.mastery,
				difficulty     = excluded.difficulty,
				consec_high    = excluded.consec_high,
				consec_low     = excluded.consec_low,
				attempts       = excluded.attempts,
				last_miss_note = excluded.last_miss_note,
				updated_at     = excluded.updated_at`,
			userID, roomID, skillKey, mastery, difficulty,
			consecHigh, consecLow, attempts, noteToStore, now,
		)
		return err
	})
	if err != nil {
		return fmt.Errorf("db.UpdateUserSkillMastery: %w", err)
	}
	return nil
}

// ListRoomMastery returns all per-user skill mastery rows for roomID.
func (d *DB) ListRoomMastery(roomID string) ([]MasteryRow, error) {
	rows, err := d.sql.Query(`
		SELECT user_id, room_id, skill_key, mastery, difficulty,
		       consec_high, consec_low, attempts, last_miss_note, updated_at
		FROM user_skill_mastery
		WHERE room_id = ?
		ORDER BY user_id ASC, skill_key ASC`, roomID,
	)
	if err != nil {
		return nil, fmt.Errorf("db.ListRoomMastery: %w", err)
	}
	defer rows.Close()

	var out []MasteryRow
	for rows.Next() {
		var m MasteryRow
		var missNote sql.NullString
		if err := rows.Scan(
			&m.UserID, &m.RoomID, &m.SkillKey, &m.Mastery, &m.Difficulty,
			&m.ConsecHigh, &m.ConsecLow, &m.Attempts, &missNote, &m.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("db.ListRoomMastery: scan: %w", err)
		}
		m.LastMissNote = strPtr(missNote)
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db.ListRoomMastery: rows: %w", err)
	}
	return out, nil
}

const (
	leitnerBox1Interval = 4
	leitnerBox2Interval = 12
	leitnerBox3Interval = 30
)

// UpsertReviewSchedule enrolls or resets a missed question into Leitner box 1 (+4 questions).
func (d *DB) UpsertReviewSchedule(roomID string, questionID int64, currentSeq int64) error {
	dueSeq := currentSeq + leitnerBox1Interval
	_, err := d.sql.Exec(`
		INSERT INTO review_schedule (room_id, question_id, box, due_after_seq)
		VALUES (?, ?, 1, ?)
		ON CONFLICT(room_id, question_id) DO UPDATE SET
			box           = 1,
			due_after_seq = excluded.due_after_seq`,
		roomID, questionID, dueSeq,
	)
	if err != nil {
		return fmt.Errorf("db.UpsertReviewSchedule: %w", err)
	}
	return nil
}

// AdvanceOrClearReviewSchedule updates a scheduled review after replay:
// incorrect resets to box 1 (+4); correct promotes box 1->2 (+12), box 2->3 (+30), and clears box >= 3.
func (d *DB) AdvanceOrClearReviewSchedule(roomID string, questionID int64, correct bool, currentSeq int64) error {
	if !correct {
		return d.UpsertReviewSchedule(roomID, questionID, currentSeq)
	}

	err := d.withTx(func(tx *sql.Tx) error {
		var box int
		err := tx.QueryRow(`
			SELECT box FROM review_schedule
			WHERE room_id = ? AND question_id = ?`,
			roomID, questionID,
		).Scan(&box)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		switch box {
		case 1:
			_, err = tx.Exec(`
				UPDATE review_schedule SET box = 2, due_after_seq = ?
				WHERE room_id = ? AND question_id = ?`,
				currentSeq+leitnerBox2Interval, roomID, questionID,
			)
		case 2:
			_, err = tx.Exec(`
				UPDATE review_schedule SET box = 3, due_after_seq = ?
				WHERE room_id = ? AND question_id = ?`,
				currentSeq+leitnerBox3Interval, roomID, questionID,
			)
		default:
			_, err = tx.Exec(`
				DELETE FROM review_schedule
				WHERE room_id = ? AND question_id = ?`,
				roomID, questionID,
			)
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("db.AdvanceOrClearReviewSchedule: %w", err)
	}
	return nil
}

// CountDueReviews returns the number of spaced-repetition questions due at or before currentSeq.
func (d *DB) CountDueReviews(roomID string, currentSeq int64) (int, error) {
	var count int
	err := d.sql.QueryRow(`
		SELECT COUNT(*) FROM review_schedule
		WHERE room_id = ? AND due_after_seq <= ?`,
		roomID, currentSeq,
	).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("db.CountDueReviews: %w", err)
	}
	return count, nil
}

// GetNextDueReviewQuestion returns the earliest due question referenced by review_schedule
// for roomID at or before currentSeq, or (nil, nil) if none is due.
func (d *DB) GetNextDueReviewQuestion(roomID string, currentSeq int64) (*QuestionRow, int, error) {
	var qID int64
	var box int
	err := d.sql.QueryRow(`
		SELECT question_id, box FROM review_schedule
		WHERE room_id = ? AND due_after_seq <= ?
		ORDER BY due_after_seq ASC, box ASC, question_id ASC
		LIMIT 1`,
		roomID, currentSeq,
	).Scan(&qID, &box)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("db.GetNextDueReviewQuestion: %w", err)
	}
	q, err := d.GetQuestion(qID)
	if err != nil {
		return nil, 0, fmt.Errorf("db.GetNextDueReviewQuestion: fetch: %w", err)
	}
	return q, box, nil
}

// MaxQuestionSeq returns the current highest assigned seq_num in roomID (0 if none).
func (d *DB) MaxQuestionSeq(roomID string) (int64, error) {
	var seq int64
	err := d.sql.QueryRow(`SELECT COALESCE(MAX(seq_num), 0) FROM questions WHERE room_id = ?`, roomID).Scan(&seq)
	if err != nil {
		return 0, fmt.Errorf("db.MaxQuestionSeq: %w", err)
	}
	return seq, nil
}
