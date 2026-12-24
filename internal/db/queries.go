package db

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// DefaultTargetPolicy is the targeting policy of rooms created without an explicit choice.
const DefaultTargetPolicy = "shared_then_rotate"

// ErrConflict indicates a unique-constraint violation (e.g. duplicate username or room ID).
var ErrConflict = errors.New("db: unique conflict")

// ErrDisplayNameTaken indicates a display name already used by someone else in a shared room.
var ErrDisplayNameTaken = errors.New("db: display name taken in a shared room")

// Room represents a study room row in SQLite.
type Room struct {
	ID                string
	OwnerID           *string
	Title             string
	BrainMode         string
	TargetPolicy      string
	AllowGuests       bool
	AllowGuestUploads bool
	// OwnerOnlyDownloads limits source-file downloads to the room owner (agent bearer excepted).
	OwnerOnlyDownloads bool
	AgentTokenHash     *string
	LLMConfigJSON      *string
	State              string
	CurrentQID         *int64
	TimerRemaining     *int
	CreatedAt          int64

	// Setup is true until the host presses START: nothing is generated or served meanwhile.
	// The zero value (false) is "already started", so legacy rows and local mode need no flag.
	Setup bool
	// QuestionTypes is the allowed-type allow-list; empty means all five types.
	QuestionTypes []string
	// Difficulty is easy|medium|hard|adaptive ("" is treated as adaptive).
	Difficulty string
	// TimerSec overrides every question's timer when non-zero; 0 lets the brain decide.
	TimerSec int
	// Interview marks practice for a spoken interview: no question may need paper.
	Interview bool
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
	// RoomScope, when non-empty, restricts the session to /api/r/{RoomScope}/*
	// (a device paired into one room). Empty means a full account/device session.
	RoomScope string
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
	// SourceChunkIDs are the source chunks the generation prompt drew on, in prompt order.
	// Chunks deleted since are skipped.
	SourceChunkIDs []int64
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

// SourceRow represents an uploaded library source document in a room.
type SourceRow struct {
	ID             string  `json:"id"`
	RoomID         string  `json:"room_id"`
	Filename       string  `json:"filename"`
	Tag            string  `json:"tag"`
	SHA256         string  `json:"sha256"`
	ByteSize       int64   `json:"byte_size"`
	StoragePath    string  `json:"storage_path"`
	Enabled        bool    `json:"enabled"`
	Approved       bool    `json:"approved"`
	UploadedBy     *string `json:"uploaded_by,omitempty"`
	UploadedByName string  `json:"uploaded_by_name"`
	CreatedAt      int64   `json:"created_at"`
}

// SourceChunkInput specifies a parsed document chunk to insert and FTS-index.
type SourceChunkInput struct {
	SkillKey string `json:"skill_key"`
	PageRef  string `json:"page_ref"`
	Heading  string `json:"heading"`
	Content  string `json:"content"`
}

// SourceChunkRow represents a stored chunk from an uploaded source.
type SourceChunkRow struct {
	ID       int64  `json:"id"`
	SourceID string `json:"source_id"`
	RoomID   string `json:"room_id"`
	SkillKey string `json:"skill_key"`
	PageRef  string `json:"page_ref"`
	Heading  string `json:"heading"`
	Content  string `json:"content"`
}

// RoomSkillRow represents a canonical skill entry in a room's merge-only skill catalog.
type RoomSkillRow struct {
	RoomID      string `json:"room_id"`
	SkillKey    string `json:"skill_key"`
	DisplayName string `json:"display_name"`
	CreatedAt   int64  `json:"created_at"`
	Stage       int    `json:"stage,omitempty"`   // 1 foundation, 2 core, 3 advanced, 0 not rated yet
	OnExam      bool   `json:"on_exam,omitempty"` // one of the room's practice exams tests it
}

// QuestionRevisionRow represents an audited regrade patch applied to a question.
type QuestionRevisionRow struct {
	ID                  int64  `json:"id"`
	QuestionID          int64  `json:"question_id"`
	OriginalPayloadJSON string `json:"original_payload_json"`
	PatchedPayloadJSON  string `json:"patched_payload_json"`
	Reason              string `json:"reason"`
	ApprovedBy          string `json:"approved_by"`
	CreatedAt           int64  `json:"created_at"`
}

// ExportQuestionRow bundles a revealed question with its clarify thread and optional user score for export.
type ExportQuestionRow struct {
	QuestionRow
	Clarify   []ClarifyRow `json:"clarify"`
	UserScore *float64     `json:"user_score,omitempty"`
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

func isUniqueConstraintErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") || strings.Contains(msg, "(2067)")
}

func checkRowsAffected(res sql.Result, op string) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s: rows affected: %w", op, err)
	}
	if n == 0 {
		return fmt.Errorf("%s: %w", op, sql.ErrNoRows)
	}
	return nil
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
		) VALUES (?, ?, ?, ?, 1, 0, ?, 'WAITING_FOR_Q', ?)`,
		id, title, brainMode, DefaultTargetPolicy, nullStr(agentTokenHash), now,
	)
	if err != nil {
		return nil, fmt.Errorf("db.EnsureDefaultRoom: %w", err)
	}
	return d.GetRoom(id)
}

func scanRoom(s rowScanner) (*Room, error) {
	var r Room
	var ownerID, agentTokenHash, llmConfig sql.NullString
	var allowGuests, allowGuestUploads, ownerOnlyDownloads, setupPending int
	var currentQID, timerRemaining sql.NullInt64
	var questionTypes string

	err := s.Scan(
		&r.ID, &ownerID, &r.Title, &r.BrainMode, &r.TargetPolicy, &allowGuests,
		&allowGuestUploads, &ownerOnlyDownloads, &agentTokenHash, &llmConfig, &r.State,
		&currentQID, &timerRemaining, &r.CreatedAt,
		&setupPending, &questionTypes, &r.Difficulty, &r.TimerSec, &r.Interview,
	)
	if err != nil {
		return nil, err
	}

	r.OwnerID = strPtr(ownerID)
	r.AllowGuests = allowGuests != 0
	r.AllowGuestUploads = allowGuestUploads != 0
	r.OwnerOnlyDownloads = ownerOnlyDownloads != 0
	r.AgentTokenHash = strPtr(agentTokenHash)
	r.LLMConfigJSON = strPtr(llmConfig)
	r.CurrentQID = int64Ptr(currentQID)
	r.TimerRemaining = intPtr(timerRemaining)
	r.Setup = setupPending != 0
	r.QuestionTypes = splitTypes(questionTypes)
	if r.Difficulty == "" {
		r.Difficulty = "adaptive"
	}
	return &r, nil
}

func splitTypes(csv string) []string {
	var out []string
	for _, t := range strings.Split(csv, ",") {
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func scanRooms(rows *sql.Rows, op string) ([]Room, error) {
	var out []Room
	for rows.Next() {
		r, err := scanRoom(rows)
		if err != nil {
			return nil, fmt.Errorf("%s: scan: %w", op, err)
		}
		out = append(out, *r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: rows: %w", op, err)
	}
	return out, nil
}

// GetRoom fetches a room by ID.
func (d *DB) GetRoom(id string) (*Room, error) {
	row := d.sql.QueryRow(`
		SELECT id, owner_id, title, brain_mode, target_policy, allow_guests,
		       allow_guest_uploads, owner_only_downloads, agent_token_hash, llm_config_json, state,
		       current_q_id, timer_remaining, created_at,
		       setup_pending, question_types, difficulty, timer_sec, interview
		FROM rooms
		WHERE id = ?`, id,
	)
	r, err := scanRoom(row)
	if err != nil {
		return nil, fmt.Errorf("db.GetRoom: %w", err)
	}
	return r, nil
}

// CreateRoom inserts a new study room with sensible defaults and returns the stored row.
func (d *DB) CreateRoom(r *Room) (*Room, error) {
	if r == nil {
		return nil, errors.New("db.CreateRoom: input is nil")
	}
	id := strings.TrimSpace(r.ID)
	if id == "" {
		suffix, err := randHex(6)
		if err != nil {
			return nil, fmt.Errorf("db.CreateRoom: rand: %w", err)
		}
		id = "rm_" + suffix
	}
	targetPolicy := strings.TrimSpace(r.TargetPolicy)
	if targetPolicy == "" {
		targetPolicy = DefaultTargetPolicy
	}
	brainMode := strings.TrimSpace(r.BrainMode)
	if brainMode == "" {
		brainMode = "agent"
	}
	state := strings.TrimSpace(r.State)
	if state == "" {
		state = "WAITING_FOR_Q"
	}
	difficulty := strings.TrimSpace(r.Difficulty)
	if difficulty == "" {
		difficulty = "adaptive"
	}
	createdAt := r.CreatedAt
	if createdAt == 0 {
		createdAt = time.Now().Unix()
	}

	_, err := d.sql.Exec(`
		INSERT INTO rooms (
			id, owner_id, title, brain_mode, target_policy, allow_guests,
			allow_guest_uploads, owner_only_downloads, agent_token_hash, llm_config_json, state,
			current_q_id, timer_remaining, created_at,
			setup_pending, question_types, difficulty, timer_sec, interview
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, nullStrPtr(r.OwnerID), r.Title, brainMode, targetPolicy,
		boolToInt(r.AllowGuests), boolToInt(r.AllowGuestUploads), boolToInt(r.OwnerOnlyDownloads),
		nullStrPtr(r.AgentTokenHash), nullStrPtr(r.LLMConfigJSON),
		state, nullInt64Ptr(r.CurrentQID), nullIntPtr(r.TimerRemaining), createdAt,
		boolToInt(r.Setup), strings.Join(r.QuestionTypes, ","), difficulty, r.TimerSec, boolToInt(r.Interview),
	)
	if err != nil {
		if isUniqueConstraintErr(err) {
			return nil, fmt.Errorf("db.CreateRoom: %w", ErrConflict)
		}
		return nil, fmt.Errorf("db.CreateRoom: %w", err)
	}
	return d.GetRoom(id)
}

// ListRooms returns all rooms ordered newest first.
func (d *DB) ListRooms() ([]Room, error) {
	rows, err := d.sql.Query(`
		SELECT id, owner_id, title, brain_mode, target_policy, allow_guests,
		       allow_guest_uploads, owner_only_downloads, agent_token_hash, llm_config_json, state,
		       current_q_id, timer_remaining, created_at,
		       setup_pending, question_types, difficulty, timer_sec, interview
		FROM rooms
		ORDER BY created_at DESC, rowid DESC`,
	)
	if err != nil {
		return nil, fmt.Errorf("db.ListRooms: %w", err)
	}
	defer rows.Close()
	return scanRooms(rows, "db.ListRooms")
}

// ListRoomsForUser returns rooms owned by or joined by userID ordered newest first.
func (d *DB) ListRoomsForUser(userID string) ([]Room, error) {
	rows, err := d.sql.Query(`
		SELECT r.id, r.owner_id, r.title, r.brain_mode, r.target_policy, r.allow_guests,
		       r.allow_guest_uploads, r.owner_only_downloads, r.agent_token_hash, r.llm_config_json, r.state,
		       r.current_q_id, r.timer_remaining, r.created_at,
		       r.setup_pending, r.question_types, r.difficulty, r.timer_sec, r.interview
		FROM rooms r
		WHERE r.owner_id = ?
		   OR EXISTS (
		       SELECT 1 FROM room_members rm
		       WHERE rm.room_id = r.id AND rm.user_id = ?
		   )
		ORDER BY r.created_at DESC, r.rowid DESC`, userID, userID,
	)
	if err != nil {
		return nil, fmt.Errorf("db.ListRoomsForUser: %w", err)
	}
	defer rows.Close()
	return scanRooms(rows, "db.ListRoomsForUser")
}

// UpdateRoomSettings applies partial settings updates to roomID and returns the updated Room.
func (d *DB) UpdateRoomSettings(
	roomID string,
	title *string,
	brainMode *string,
	targetPolicy *string,
	allowGuests *bool,
	allowGuestUploads *bool,
	ownerOnlyDownloads *bool,
	agentTokenHash *string,
	llmConfigJSON *string,
) (*Room, error) {
	var sets []string
	var args []any

	if title != nil {
		sets = append(sets, "title = ?")
		args = append(args, *title)
	}
	if brainMode != nil {
		sets = append(sets, "brain_mode = ?")
		args = append(args, *brainMode)
	}
	if targetPolicy != nil {
		sets = append(sets, "target_policy = ?")
		args = append(args, *targetPolicy)
	}
	if allowGuests != nil {
		sets = append(sets, "allow_guests = ?")
		args = append(args, boolToInt(*allowGuests))
	}
	if allowGuestUploads != nil {
		sets = append(sets, "allow_guest_uploads = ?")
		args = append(args, boolToInt(*allowGuestUploads))
	}
	if ownerOnlyDownloads != nil {
		sets = append(sets, "owner_only_downloads = ?")
		args = append(args, boolToInt(*ownerOnlyDownloads))
	}
	if agentTokenHash != nil {
		sets = append(sets, "agent_token_hash = ?")
		args = append(args, nullStr(*agentTokenHash))
	}
	if llmConfigJSON != nil {
		sets = append(sets, "llm_config_json = ?")
		args = append(args, nullStr(*llmConfigJSON))
	}

	if len(sets) > 0 {
		args = append(args, roomID)
		query := "UPDATE rooms SET " + strings.Join(sets, ", ") + " WHERE id = ?"
		res, err := d.sql.Exec(query, args...)
		if err != nil {
			return nil, fmt.Errorf("db.UpdateRoomSettings: %w", err)
		}
		if err := checkRowsAffected(res, "db.UpdateRoomSettings"); err != nil {
			return nil, err
		}
	}

	return d.GetRoom(roomID)
}

// UpdateRoomQuestionSettings applies partial question-setting updates (allowed types,
// difficulty, per-question timer, interview practice) to roomID and returns the updated Room. Callers validate.
func (d *DB) UpdateRoomQuestionSettings(roomID string, types *[]string, difficulty *string, timerSec *int, interview *bool) (*Room, error) {
	var sets []string
	var args []any
	if types != nil {
		sets = append(sets, "question_types = ?")
		args = append(args, strings.Join(*types, ","))
	}
	if difficulty != nil {
		sets = append(sets, "difficulty = ?")
		args = append(args, *difficulty)
	}
	if timerSec != nil {
		sets = append(sets, "timer_sec = ?")
		args = append(args, *timerSec)
	}
	if interview != nil {
		sets = append(sets, "interview = ?")
		args = append(args, boolToInt(*interview))
	}
	if len(sets) > 0 {
		args = append(args, roomID)
		res, err := d.sql.Exec("UPDATE rooms SET "+strings.Join(sets, ", ")+" WHERE id = ?", args...)
		if err != nil {
			return nil, fmt.Errorf("db.UpdateRoomQuestionSettings: %w", err)
		}
		if err := checkRowsAffected(res, "db.UpdateRoomQuestionSettings"); err != nil {
			return nil, err
		}
	}
	return d.GetRoom(roomID)
}

// SetRoomSetup sets or clears the room's setup flag (START clears it).
func (d *DB) SetRoomSetup(roomID string, setup bool) error {
	res, err := d.sql.Exec(`UPDATE rooms SET setup_pending = ? WHERE id = ?`, boolToInt(setup), roomID)
	if err != nil {
		return fmt.Errorf("db.SetRoomSetup: %w", err)
	}
	return checkRowsAffected(res, "db.SetRoomSetup")
}

// DeleteRoom deletes a room by ID (cascading to questions, sources, and members).
func (d *DB) DeleteRoom(roomID string) error {
	res, err := d.sql.Exec(`DELETE FROM rooms WHERE id = ?`, roomID)
	if err != nil {
		return fmt.Errorf("db.DeleteRoom: %w", err)
	}
	return checkRowsAffected(res, "db.DeleteRoom")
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

// scopedScanner appends a trailing session room_scope column to a user row scan.
type scopedScanner struct {
	row   rowScanner
	scope *string
}

func (s scopedScanner) Scan(dest ...any) error {
	return s.row.Scan(append(dest, s.scope)...)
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

// CreateAccountUser inserts a registered non-guest account with a unique username.
// Returns ErrConflict if an account with the same username (case-insensitive) already exists.
func (d *DB) CreateAccountUser(username, displayName, passwordHash string) (*User, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return nil, errors.New("db.CreateAccountUser: username must not be empty")
	}
	displayName = strings.TrimSpace(displayName)
	if displayName == "" {
		displayName = username
	}

	idSuffix, err := randHex(12)
	if err != nil {
		return nil, fmt.Errorf("db.CreateAccountUser: rand: %w", err)
	}
	id := "usr_" + idSuffix
	now := time.Now().Unix()

	err = d.withTx(func(tx *sql.Tx) error {
		var exists int
		err := tx.QueryRow(`SELECT 1 FROM users WHERE username = ? COLLATE NOCASE LIMIT 1`, username).Scan(&exists)
		if err == nil {
			return ErrConflict
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		_, err = tx.Exec(`
			INSERT INTO users (id, username, display_name, password_hash, is_guest, created_at)
			VALUES (?, ?, ?, ?, 0, ?)`,
			id, username, displayName, nullStr(passwordHash), now,
		)
		if err != nil && isUniqueConstraintErr(err) {
			return ErrConflict
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("db.CreateAccountUser: %w", err)
	}

	u := username
	var pwPtr *string
	if passwordHash != "" {
		pw := passwordHash
		pwPtr = &pw
	}
	return &User{
		ID:           id,
		Username:     &u,
		DisplayName:  displayName,
		PasswordHash: pwPtr,
		IsGuest:      false,
		CreatedAt:    now,
	}, nil
}

// GetUserByUsername fetches a registered user by username (case-insensitive).
// UpdatePasswordHash replaces userID's password hash only if it still equals oldHash,
// so a concurrent password change is never overwritten by a login-time upgrade.
func (d *DB) UpdatePasswordHash(userID, oldHash, newHash string) error {
	res, err := d.sql.Exec(`UPDATE users SET password_hash = ? WHERE id = ? AND password_hash = ?`, newHash, userID, oldHash)
	if err != nil {
		return fmt.Errorf("db.UpdatePasswordHash: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("db.UpdatePasswordHash: hash changed concurrently or user gone")
	}
	return nil
}

func (d *DB) GetUserByUsername(username string) (*User, error) {
	row := d.sql.QueryRow(`
		SELECT id, username, display_name, password_hash, is_guest, created_at
		FROM users
		WHERE username = ? COLLATE NOCASE`, strings.TrimSpace(username),
	)
	u, err := scanUser(row)
	if err != nil {
		return nil, fmt.Errorf("db.GetUserByUsername: %w", err)
	}
	return u, nil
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

// nameTakenElsewhere reports whether another member of any room userID belongs to already uses
// displayName (case-insensitive). A user has one name everywhere, so a rename must fit them all.
func nameTakenElsewhere(tx *sql.Tx, userID, displayName string) (bool, error) {
	var n int
	err := tx.QueryRow(`
		SELECT COUNT(*)
		FROM room_members mine
		JOIN room_members other ON other.room_id = mine.room_id AND other.user_id <> mine.user_id
		JOIN users u ON u.id = other.user_id
		WHERE mine.user_id = ? AND TRIM(u.display_name) = ? COLLATE NOCASE`,
		userID, displayName,
	).Scan(&n)
	return n > 0, err
}

// RenameGuest changes a guest's display name in every room they joined. Returns ErrConflict if
// someone else in one of those rooms has that name, sql.ErrNoRows if userID is not a guest.
func (d *DB) RenameGuest(userID, displayName string) error {
	displayName = strings.TrimSpace(displayName)
	if displayName == "" {
		return errors.New("db.RenameGuest: display name must not be empty")
	}
	err := d.withTx(func(tx *sql.Tx) error {
		taken, err := nameTakenElsewhere(tx, userID, displayName)
		if err != nil {
			return err
		}
		if taken {
			return ErrConflict
		}
		res, err := tx.Exec(`UPDATE users SET display_name = ? WHERE id = ? AND is_guest = 1`, displayName, userID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return sql.ErrNoRows
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("db.RenameGuest: %w", err)
	}
	return nil
}

// UpgradeGuest turns a guest into a registered account in place, so everything recorded under
// their user ID stays theirs. Their full sessions end (the caller issues a new one); sessions of
// devices paired into one room are kept. Returns ErrConflict for a taken username,
// ErrDisplayNameTaken for a taken display name, sql.ErrNoRows if userID is no longer a guest.
func (d *DB) UpgradeGuest(userID, username, displayName, passwordHash string) (*User, error) {
	if strings.TrimSpace(username) == "" || strings.TrimSpace(displayName) == "" || passwordHash == "" {
		return nil, errors.New("db.UpgradeGuest: username, display name and password hash are required")
	}
	err := d.withTx(func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM users WHERE username = ? COLLATE NOCASE`, username).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrConflict
		}
		taken, err := nameTakenElsewhere(tx, userID, displayName)
		if err != nil {
			return err
		}
		if taken {
			return ErrDisplayNameTaken
		}
		res, err := tx.Exec(`
			UPDATE users SET username = ?, display_name = ?, password_hash = ?, is_guest = 0
			WHERE id = ? AND is_guest = 1`, username, displayName, passwordHash, userID)
		if err != nil {
			if isUniqueConstraintErr(err) {
				return ErrConflict
			}
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return sql.ErrNoRows
		}
		if _, err := tx.Exec(`UPDATE room_members SET role = 'player' WHERE user_id = ? AND role = 'guest'`, userID); err != nil {
			return err
		}
		_, err = tx.Exec(`DELETE FROM sessions WHERE user_id = ? AND room_scope = ''`, userID)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("db.UpgradeGuest: %w", err)
	}
	return d.GetUser(userID)
}

// CreateSession stores a hashed device or auth session token (full, unscoped).
func (d *DB) CreateSession(tokenHash, userID string, expiresAt int64) error {
	return d.CreateScopedSession(tokenHash, userID, "", expiresAt)
}

// CreateScopedSession stores a session limited to roomScope ("" = unscoped).
func (d *DB) CreateScopedSession(tokenHash, userID, roomScope string, expiresAt int64) error {
	now := time.Now().Unix()
	_, err := d.sql.Exec(`
		INSERT INTO sessions (token_hash, user_id, expires_at, created_at, room_scope)
		VALUES (?, ?, ?, ?, ?)`,
		tokenHash, userID, expiresAt, now, roomScope,
	)
	if err != nil {
		return fmt.Errorf("db.CreateSession: %w", err)
	}
	return nil
}

// GetUserBySessionHash resolves an unexpired session token hash to its user.
func (d *DB) GetUserBySessionHash(tokenHash string, nowUnix int64) (*User, error) {
	u, _, err := d.GetUserAndScopeBySessionHash(tokenHash, nowUnix)
	return u, err
}

// GetUserAndScopeBySessionHash resolves an unexpired session to its user and room scope.
func (d *DB) GetUserAndScopeBySessionHash(tokenHash string, nowUnix int64) (*User, string, error) {
	var scope string
	row := d.sql.QueryRow(`
		SELECT u.id, u.username, u.display_name, u.password_hash, u.is_guest, u.created_at, s.room_scope
		FROM sessions s
		JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = ? AND s.expires_at > ?`,
		tokenHash, nowUnix,
	)
	u, err := scanUser(scopedScanner{row: row, scope: &scope})
	if err != nil {
		return nil, "", fmt.Errorf("db.GetUserBySessionHash: %w", err)
	}
	return u, scope, nil
}

// RebindSessionUser reassigns an existing session token hash to newUserID, limited to
// roomScope ("" = unscoped). Used for device pairing.
func (d *DB) RebindSessionUser(tokenHash, newUserID, roomScope string) error {
	res, err := d.sql.Exec(`UPDATE sessions SET user_id = ?, room_scope = ? WHERE token_hash = ?`, newUserID, roomScope, tokenHash)
	if err != nil {
		return fmt.Errorf("db.RebindSessionUser: %w", err)
	}
	return checkRowsAffected(res, "db.RebindSessionUser")
}

// DeleteSession deletes a persisted session by its token hash.
func (d *DB) DeleteSession(tokenHash string) error {
	if _, err := d.sql.Exec(`DELETE FROM sessions WHERE token_hash = ?`, tokenHash); err != nil {
		return fmt.Errorf("db.DeleteSession: %w", err)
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

	tx, err := d.sql.Begin()
	if err != nil {
		return 0, fmt.Errorf("db.InsertQuestion: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(`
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
	for _, cid := range q.SourceChunkIDs {
		if _, err := tx.Exec(`
			INSERT OR IGNORE INTO question_sources (question_id, source_id, chunk_id, heading, page_ref)
			SELECT ?, source_id, id, COALESCE(heading, ''), COALESCE(page_ref, '')
			FROM source_chunks WHERE id = ?`, id, cid); err != nil {
			return 0, fmt.Errorf("db.InsertQuestion: link chunk: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("db.InsertQuestion: commit: %w", err)
	}
	return id, nil
}

// BasedOnRef names the source passage a question drew on.
type BasedOnRef struct {
	SourceName string `json:"source_name"`
	Heading    string `json:"heading,omitempty"`
	Page       string `json:"page,omitempty"`
}

// QuestionBasedOn returns up to limit distinct passages the question was generated from, in the
// order the prompt used them. Passages on the question's own topic are the only ones named when there
// are any: the prompt is filled up with loosely matching ones. A spaced-repetition replay reports its
// original's passages. Empty for agent-pushed questions.
func (d *DB) QuestionBasedOn(questionID int64, limit int) ([]BasedOnRef, error) {
	rows, err := d.sql.Query(`
		SELECT s.filename, qs.heading, qs.page_ref
		FROM question_sources qs
		JOIN sources s ON s.id = qs.source_id
		JOIN questions q ON q.id = qs.question_id
		WHERE qs.question_id = (SELECT COALESCE(source_question_id, id) FROM questions WHERE id = ?)
		  AND ((qs.chunk_id, q.skill_key) IN (SELECT chunk_id, skill_key FROM chunk_topics) OR NOT EXISTS (
			SELECT 1 FROM question_sources o JOIN chunk_topics t ON t.chunk_id = o.chunk_id
			WHERE o.question_id = q.id AND t.skill_key = q.skill_key))
		ORDER BY qs.rowid`, questionID)
	if err != nil {
		return nil, fmt.Errorf("db.QuestionBasedOn: %w", err)
	}
	defer rows.Close()
	var out []BasedOnRef
	seen := map[BasedOnRef]bool{}
	for rows.Next() {
		var r BasedOnRef
		if err := rows.Scan(&r.SourceName, &r.Heading, &r.Page); err != nil {
			return nil, fmt.Errorf("db.QuestionBasedOn: scan: %w", err)
		}
		if r.Heading == r.SourceName {
			r.Heading = "" // a document without headings is chunked under its filename
		}
		if seen[r] {
			continue
		}
		seen[r] = true
		if limit > 0 && len(out) >= limit {
			break
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// QuestionMaterial returns the text of the passages a question was written from, those on its own
// topic first. A replay reports its original's.
func (d *DB) QuestionMaterial(questionID int64) ([]string, error) {
	rows, err := d.sql.Query(`
		SELECT c.content FROM question_sources qs
		JOIN source_chunks c ON c.id = qs.chunk_id
		JOIN questions q ON q.id = qs.question_id
		WHERE qs.question_id = (SELECT COALESCE(source_question_id, id) FROM questions WHERE id = ?)
		ORDER BY (c.id, q.skill_key) IN (SELECT chunk_id, skill_key FROM chunk_topics) DESC, qs.rowid`, questionID)
	if err != nil {
		return nil, fmt.Errorf("db.QuestionMaterial: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, fmt.Errorf("db.QuestionMaterial: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// SourceUsageCounts returns, per source in roomID, the number of distinct revealed questions that
// drew on at least one of its chunks (buffered, flushed or still-active questions don't count).
// Sources never used are absent.
func (d *DB) SourceUsageCounts(roomID string) (map[string]int, error) {
	rows, err := d.sql.Query(`
		SELECT qs.source_id, COUNT(DISTINCT qs.question_id)
		FROM question_sources qs
		JOIN sources s ON s.id = qs.source_id
		JOIN questions q ON q.id = qs.question_id
		WHERE s.room_id = ? AND q.status = 'revealed'
		GROUP BY qs.source_id`, roomID)
	if err != nil {
		return nil, fmt.Errorf("db.SourceUsageCounts: %w", err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, fmt.Errorf("db.SourceUsageCounts: scan: %w", err)
		}
		out[id] = n
	}
	return out, rows.Err()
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

func scanQuestionRows(rows *sql.Rows, op string) ([]QuestionRow, error) {
	var out []QuestionRow
	for rows.Next() {
		q, err := scanQuestionRow(rows)
		if err != nil {
			return nil, fmt.Errorf("%s: scan: %w", op, err)
		}
		out = append(out, *q)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: rows: %w", op, err)
	}
	return out, nil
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
	return scanQuestionRows(rows, "db.ListQuestionsByStatus")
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

// ListRecentSkillPrompts returns the prompts of the room's latest questions on skill, newest first,
// leaving out replays and open misses of learner.
func (d *DB) ListRecentSkillPrompts(roomID, skill, learner string, limit int) ([]string, error) {
	rows, err := d.sql.Query(`
		SELECT COALESCE(json_extract(q.payload_json, '$.prompt'), q.title)
		FROM questions q
		WHERE q.room_id = ? AND q.skill_key = ? AND q.is_spaced_replay = 0 AND `+notOpenMiss+`
		ORDER BY q.id DESC
		LIMIT ?`, roomID, skill, learner, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("db.ListRecentSkillPrompts: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("db.ListRecentSkillPrompts: scan: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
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
	return scanQuestionRows(rows, "db.ListRevealedQuestions")
}

// ListRoomQuestionsForExport returns revealed questions in roomID ordered by seq_num ASC, id ASC.
// When missesOnly is true, it filters to questions with at least one submission (or userID's
// submission when userID != "") having score < 1.0.
func (d *DB) ListRoomQuestionsForExport(roomID string, missesOnly bool, userID string) ([]QuestionRow, error) {
	var (
		query strings.Builder
		args  []any
	)
	query.WriteString(`
		SELECT q.id, q.room_id, q.seq_num, q.status, q.skill_key, q.difficulty, q.q_type, q.title,
		       q.payload_json, q.dedup_signature, q.is_spaced_replay, q.source_question_id, q.created_at
		FROM questions q
		WHERE q.room_id = ? AND q.status = 'revealed'`)
	args = append(args, roomID)

	if missesOnly {
		if userID != "" {
			query.WriteString(`
		  AND EXISTS (
		      SELECT 1 FROM submissions s
		      WHERE s.question_id = q.id AND s.user_id = ? AND s.score IS NOT NULL AND s.score < 1.0
		  )`)
			args = append(args, userID)
		} else {
			query.WriteString(`
		  AND EXISTS (
		      SELECT 1 FROM submissions s
		      WHERE s.question_id = q.id AND s.score IS NOT NULL AND s.score < 1.0
		  )`)
		}
	}
	query.WriteString(` ORDER BY COALESCE(q.seq_num, q.id) ASC, q.id ASC`)

	rows, err := d.sql.Query(query.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("db.ListRoomQuestionsForExport: %w", err)
	}
	defer rows.Close()
	return scanQuestionRows(rows, "db.ListRoomQuestionsForExport")
}

// UpsertSubmission stores or updates a player's draft/locked-in/graded submission.
func (d *DB) UpsertSubmission(sub *SubmissionInput) error {
	if sub == nil {
		return errors.New("db.UpsertSubmission: input is nil")
	}
	if err := upsertSubmissionExec(d.sql, sub); err != nil {
		return fmt.Errorf("db.UpsertSubmission: %w", err)
	}
	return nil
}

// sqlExecer is satisfied by *sql.DB and *sql.Tx.
type sqlExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func upsertSubmissionExec(x sqlExecer, sub *SubmissionInput) error {
	now := time.Now().Unix()
	_, err := x.Exec(`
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
	return err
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

type masteryState struct {
	mastery    float64
	difficulty int
	consecHigh int
	consecLow  int
	attempts   int
}

func initialMasteryState() masteryState {
	return masteryState{
		mastery:    0.30,
		difficulty: 2,
	}
}

func clampScore(score float64) float64 {
	if score < 0 {
		return 0
	}
	if score > 1 {
		return 1
	}
	return score
}

// stepMasteryState applies one EMA (alpha=0.25) and difficulty hysteresis (1..5) update.
func stepMasteryState(st masteryState, score float64) masteryState {
	score = clampScore(score)
	st.mastery = 0.75*st.mastery + 0.25*score
	st.attempts++

	switch {
	case score >= 0.9:
		st.consecHigh++
		st.consecLow = 0
	case score < 0.5:
		st.consecLow++
		st.consecHigh = 0
	default:
		st.consecHigh = 0
		st.consecLow = 0
	}

	// Hysteresis step with level-change counter reset to avoid double-stepping on a single streak.
	if (st.mastery >= 0.80 && score >= 0.5) || st.consecHigh >= 2 {
		if st.difficulty < 5 {
			st.difficulty++
			st.consecHigh = 0
			st.consecLow = 0
		}
	} else if (st.mastery <= 0.35 && score < 0.9) || st.consecLow >= 2 {
		if st.difficulty > 1 {
			st.difficulty--
			st.consecHigh = 0
			st.consecLow = 0
		}
	}
	return st
}

func upsertUserSkillMasteryTx(
	tx *sql.Tx,
	userID, roomID, skillKey string,
	st masteryState,
	lastMissNote sql.NullString,
	nowUnix int64,
) error {
	_, err := tx.Exec(`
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
		userID, roomID, skillKey, st.mastery, st.difficulty,
		st.consecHigh, st.consecLow, st.attempts, lastMissNote, nowUnix,
	)
	return err
}

// UpdateUserSkillMastery updates EMA mastery (alpha=0.25, m0=0.30) and difficulty hysteresis (1..5).
func (d *DB) UpdateUserSkillMastery(userID, roomID, skillKey string, score float64, missNote string) error {
	err := d.withTx(func(tx *sql.Tx) error {
		return stepUserSkillMasteryTx(tx, userID, roomID, skillKey, score, missNote)
	})
	if err != nil {
		return fmt.Errorf("db.UpdateUserSkillMastery: %w", err)
	}
	return nil
}

func stepUserSkillMasteryTx(tx *sql.Tx, userID, roomID, skillKey string, score float64, missNote string) error {
	score = clampScore(score)
	now := time.Now().Unix()

	st := initialMasteryState()
	var prevMissNote sql.NullString

	err := tx.QueryRow(`
		SELECT mastery, difficulty, consec_high, consec_low, attempts, last_miss_note
		FROM user_skill_mastery
		WHERE user_id = ? AND room_id = ? AND skill_key = ?`,
		userID, roomID, skillKey,
	).Scan(&st.mastery, &st.difficulty, &st.consecHigh, &st.consecLow, &st.attempts, &prevMissNote)
	if errors.Is(err, sql.ErrNoRows) {
		// A first answer counts from the level of the question it answers.
		err = tx.QueryRow(`
			SELECT q.difficulty
			FROM submissions s
			JOIN questions q ON q.id = s.question_id
			WHERE s.user_id = ? AND q.room_id = ? AND q.skill_key = ?
			ORDER BY q.id DESC LIMIT 1`,
			userID, roomID, skillKey,
		).Scan(&st.difficulty)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	st = stepMasteryState(st, score)
	noteToStore := prevMissNote
	if missNote != "" {
		noteToStore = sql.NullString{String: missNote, Valid: true}
	}

	if err := upsertUserSkillMasteryTx(tx, userID, roomID, skillKey, st, noteToStore, now); err != nil {
		return err
	}
	if score >= 1.0 {
		return bumpMisconceptionsTx(tx, userID, roomID, skillKey, now)
	}
	return nil
}

// RevealGrade is one scored submission to persist at reveal time.
type RevealGrade struct {
	UserID     string
	AnswerJSON string
	IsLockedIn bool
	Score      float64
	Feedback   string
	MissNote   string // stored as last_miss_note when non-empty
}

// ApplyRevealGrades stores the score/feedback of every submission for questionID and steps each
// player's skill mastery once, all in a single transaction (one commit/fsync instead of two
// per player). On any error nothing is applied.
func (d *DB) ApplyRevealGrades(roomID, skillKey string, questionID int64, grades []RevealGrade) error {
	if len(grades) == 0 {
		return nil
	}
	err := d.withTx(func(tx *sql.Tx) error {
		for _, g := range grades {
			sc, fb := g.Score, g.Feedback
			if err := upsertSubmissionExec(tx, &SubmissionInput{
				QuestionID: questionID,
				UserID:     g.UserID,
				AnswerJSON: g.AnswerJSON,
				IsLockedIn: g.IsLockedIn,
				Score:      &sc,
				Feedback:   &fb,
			}); err != nil {
				return err
			}
			if err := stepUserSkillMasteryTx(tx, g.UserID, roomID, skillKey, g.Score, g.MissNote); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("db.ApplyRevealGrades: %w", err)
	}
	return nil
}

// RebuildUserSkillMastery replays all scored submissions for (userID, roomID, skillKey)
// in chronological order from initial EMA/hysteresis defaults and upserts the exact
// recomputed user_skill_mastery row, or deletes any stale row if zero scored submissions exist.
func (d *DB) RebuildUserSkillMastery(userID, roomID, skillKey string) error {
	err := d.withTx(func(tx *sql.Tx) error {
		return rebuildUserSkillMasteryTx(tx, userID, roomID, skillKey)
	})
	if err != nil {
		return fmt.Errorf("db.RebuildUserSkillMastery: %w", err)
	}
	return nil
}

func rebuildUserSkillMasteryTx(tx *sql.Tx, userID, roomID, skillKey string) error {
	now := time.Now().Unix()
	rows, err := tx.Query(`
			SELECT s.score, COALESCE(q.title, ''), COALESCE(s.feedback, ''), q.difficulty
			FROM submissions s
			JOIN questions q ON q.id = s.question_id
			WHERE s.user_id = ?
			  AND q.room_id = ?
			  AND q.skill_key = ?
			  AND s.score IS NOT NULL
			ORDER BY COALESCE(q.seq_num, q.id) ASC, s.submitted_at ASC, q.id ASC`,
		userID, roomID, skillKey,
	)
	if err != nil {
		return err
	}
	defer rows.Close()

	type scoredSub struct {
		score    float64
		title    string
		feedback string
		level    int
	}
	var subs []scoredSub
	for rows.Next() {
		var sub scoredSub
		if err := rows.Scan(&sub.score, &sub.title, &sub.feedback, &sub.level); err != nil {
			return err
		}
		subs = append(subs, sub)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	if len(subs) == 0 {
		_, err := tx.Exec(`
				DELETE FROM user_skill_mastery
				WHERE user_id = ? AND room_id = ? AND skill_key = ?`,
			userID, roomID, skillKey,
		)
		return err
	}

	st := initialMasteryState()
	st.difficulty = subs[0].level // as in stepUserSkillMasteryTx
	var lastMissNote sql.NullString
	for _, sub := range subs {
		sc := clampScore(sub.score)
		st = stepMasteryState(st, sc)
		if sc < 1.0 {
			if t := strings.TrimSpace(sub.title); t != "" {
				lastMissNote = sql.NullString{String: fmt.Sprintf("missed '%s'", t), Valid: true}
			} else if fb := strings.TrimSpace(sub.feedback); fb != "" {
				lastMissNote = sql.NullString{String: fb, Valid: true}
			}
		}
	}

	return upsertUserSkillMasteryTx(tx, userID, roomID, skillKey, st, lastMissNote, now)
}

func scanMasteryRows(rows *sql.Rows, op string) ([]MasteryRow, error) {
	var out []MasteryRow
	for rows.Next() {
		var m MasteryRow
		var missNote sql.NullString
		if err := rows.Scan(
			&m.UserID, &m.RoomID, &m.SkillKey, &m.Mastery, &m.Difficulty,
			&m.ConsecHigh, &m.ConsecLow, &m.Attempts, &missNote, &m.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("%s: scan: %w", op, err)
		}
		m.LastMissNote = strPtr(missNote)
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: rows: %w", op, err)
	}
	return out, nil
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
	return scanMasteryRows(rows, "db.ListRoomMastery")
}

// ListUserCrossRoomMastery returns all skill mastery rows for userID across all rooms.
func (d *DB) ListUserCrossRoomMastery(userID string) ([]MasteryRow, error) {
	rows, err := d.sql.Query(`
		SELECT user_id, room_id, skill_key, mastery, difficulty,
		       consec_high, consec_low, attempts, last_miss_note, updated_at
		FROM user_skill_mastery
		WHERE user_id = ?
		ORDER BY room_id ASC, skill_key ASC`, userID,
	)
	if err != nil {
		return nil, fmt.Errorf("db.ListUserCrossRoomMastery: %w", err)
	}
	defer rows.Close()
	return scanMasteryRows(rows, "db.ListUserCrossRoomMastery")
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

// ClearFreshReviewEnrollment removes questionID's review entry only if it is still exactly the
// box-1 enrollment made when that question was revealed at enrolledAtSeq (i.e. no later replay
// has touched it). Used when a regrade turns a missed first-time question into all-correct.
func (d *DB) ClearFreshReviewEnrollment(roomID string, questionID int64, enrolledAtSeq int64) error {
	_, err := d.sql.Exec(`
		DELETE FROM review_schedule
		WHERE room_id = ? AND question_id = ? AND box = 1 AND due_after_seq = ?`,
		roomID, questionID, enrolledAtSeq+leitnerBox1Interval,
	)
	if err != nil {
		return fmt.Errorf("db.ClearFreshReviewEnrollment: %w", err)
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

// SetReviewScheduleBox updates the Leitner review schedule once per question reveal using
// the room's aggregate correctness across all players: if aggregateAllCorrect is false, it
// enrolls or resets questionID to box 1 (+4); if true, it promotes an existing box
// (1->2 +12, 2->3 +30, >=3 cleared) and is a no-op if unscheduled.
func (d *DB) SetReviewScheduleBox(roomID string, questionID int64, aggregateAllCorrect bool, currentSeq int64) error {
	return d.AdvanceOrClearReviewSchedule(roomID, questionID, aggregateAllCorrect, currentSeq)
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

// UpdateSubmissionGrade updates the score and feedback for an existing submission.
func (d *DB) UpdateSubmissionGrade(questionID int64, userID string, score float64, feedback string) error {
	res, err := d.sql.Exec(`
		UPDATE submissions
		SET score = ?, feedback = ?
		WHERE question_id = ? AND user_id = ?`,
		score, nullStr(feedback), questionID, userID,
	)
	if err != nil {
		return fmt.Errorf("db.UpdateSubmissionGrade: %w", err)
	}
	return checkRowsAffected(res, "db.UpdateSubmissionGrade")
}

// ApplyQuestionRevision atomically records an audited payload revision and updates the question row.
func (d *DB) ApplyQuestionRevision(
	questionID int64,
	patchedPayloadJSON, title, skillKey string,
	difficulty int,
	dedupSig, reason, approvedBy string,
) (*QuestionRevisionRow, error) {
	now := time.Now().Unix()
	var rev QuestionRevisionRow

	err := d.withTx(func(tx *sql.Tx) error {
		var (
			origPayload string
			origTitle   string
			origSkill   sql.NullString
			origDiff    sql.NullInt64
			origDedup   string
		)
		err := tx.QueryRow(`
			SELECT payload_json, title, skill_key, difficulty, dedup_signature
			FROM questions
			WHERE id = ?`, questionID,
		).Scan(&origPayload, &origTitle, &origSkill, &origDiff, &origDedup)
		if err != nil {
			return err
		}

		res, err := tx.Exec(`
			INSERT INTO question_revisions (
				question_id, original_payload_json, patched_payload_json, reason, approved_by, created_at
			) VALUES (?, ?, ?, ?, ?, ?)`,
			questionID, origPayload, patchedPayloadJSON, reason, approvedBy, now,
		)
		if err != nil {
			return err
		}
		revID, err := res.LastInsertId()
		if err != nil {
			return err
		}

		newTitle := origTitle
		if title != "" {
			newTitle = title
		}
		newSkill := origSkill
		if skillKey != "" {
			newSkill = sql.NullString{String: skillKey, Valid: true}
		}
		newDiff := origDiff
		if difficulty > 0 {
			newDiff = sql.NullInt64{Int64: int64(difficulty), Valid: true}
		}
		newDedup := origDedup
		if dedupSig != "" {
			newDedup = dedupSig
		}

		if _, err := tx.Exec(`
			UPDATE questions
			SET payload_json = ?, title = ?, skill_key = ?, difficulty = ?, dedup_signature = ?
			WHERE id = ?`,
			patchedPayloadJSON, newTitle, newSkill, newDiff, newDedup, questionID,
		); err != nil {
			return err
		}

		rev = QuestionRevisionRow{
			ID:                  revID,
			QuestionID:          questionID,
			OriginalPayloadJSON: origPayload,
			PatchedPayloadJSON:  patchedPayloadJSON,
			Reason:              reason,
			ApprovedBy:          approvedBy,
			CreatedAt:           now,
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("db.ApplyQuestionRevision: %w", err)
	}
	return &rev, nil
}

// ListQuestionRevisions returns all audited revisions for questionID in chronological order.
func (d *DB) ListQuestionRevisions(questionID int64) ([]QuestionRevisionRow, error) {
	rows, err := d.sql.Query(`
		SELECT id, question_id, original_payload_json, patched_payload_json, reason, approved_by, created_at
		FROM question_revisions
		WHERE question_id = ?
		ORDER BY id ASC`, questionID,
	)
	if err != nil {
		return nil, fmt.Errorf("db.ListQuestionRevisions: %w", err)
	}
	defer rows.Close()

	var out []QuestionRevisionRow
	for rows.Next() {
		var r QuestionRevisionRow
		if err := rows.Scan(
			&r.ID, &r.QuestionID, &r.OriginalPayloadJSON, &r.PatchedPayloadJSON,
			&r.Reason, &r.ApprovedBy, &r.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("db.ListQuestionRevisions: scan: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db.ListQuestionRevisions: rows: %w", err)
	}
	return out, nil
}

func scanSourceRow(s rowScanner) (*SourceRow, error) {
	var src SourceRow
	var enabled, approved int
	var uploadedBy sql.NullString
	err := s.Scan(
		&src.ID, &src.RoomID, &src.Filename, &src.Tag, &src.SHA256,
		&src.ByteSize, &src.StoragePath, &enabled, &approved,
		&uploadedBy, &src.UploadedByName, &src.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	src.Enabled = enabled != 0
	src.Approved = approved != 0
	src.UploadedBy = strPtr(uploadedBy)
	return &src, nil
}

func scanSourceChunkRows(rows *sql.Rows, op string) ([]SourceChunkRow, error) {
	var out []SourceChunkRow
	for rows.Next() {
		var c SourceChunkRow
		if err := rows.Scan(
			&c.ID, &c.SourceID, &c.RoomID, &c.SkillKey, &c.PageRef, &c.Heading, &c.Content,
		); err != nil {
			return nil, fmt.Errorf("%s: scan: %w", op, err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: rows: %w", op, err)
	}
	return out, nil
}

// CreateSourceWithChunks inserts a source document and all of its chunks atomically.
func (d *DB) CreateSourceWithChunks(src *SourceRow, chunks []SourceChunkInput) error {
	return d.CreateSource(src, chunks, SourceCreate{})
}

// SourceCreate carries the optional extras stored with a new source: its canonical Markdown,
// its first processing status and the page count when pages are still to be converted.
type SourceCreate struct {
	Markdown      string
	IndexStatus   string
	ProgressTotal int
}

// CreateSource inserts a source document, its chunks and SourceCreate extras atomically.
func (d *DB) CreateSource(src *SourceRow, chunks []SourceChunkInput, extra SourceCreate) error {
	if src == nil {
		return errors.New("db.CreateSourceWithChunks: source is nil")
	}
	if strings.TrimSpace(src.ID) == "" {
		suffix, err := randHex(12)
		if err != nil {
			return fmt.Errorf("db.CreateSourceWithChunks: rand: %w", err)
		}
		src.ID = "src_" + suffix
	}
	if strings.TrimSpace(src.Tag) == "" {
		src.Tag = "notes"
	}
	if src.CreatedAt == 0 {
		src.CreatedAt = time.Now().Unix()
	}

	err := d.withTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`
			INSERT INTO sources (
				id, room_id, filename, tag, sha256, byte_size, storage_path,
				enabled, approved, uploaded_by, created_at, markdown, index_status, progress_total
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			src.ID, src.RoomID, src.Filename, src.Tag, src.SHA256, src.ByteSize,
			src.StoragePath, boolToInt(src.Enabled), boolToInt(src.Approved),
			nullStrPtr(src.UploadedBy), src.CreatedAt, extra.Markdown, extra.IndexStatus, extra.ProgressTotal,
		); err != nil {
			return err
		}

		if len(chunks) == 0 {
			return nil
		}

		stmt, err := tx.Prepare(`
			INSERT INTO source_chunks (source_id, room_id, skill_key, page_ref, heading, content)
			VALUES (?, ?, ?, ?, ?, ?)`,
		)
		if err != nil {
			return err
		}
		defer stmt.Close()

		for _, c := range chunks {
			if _, err := stmt.Exec(
				src.ID, src.RoomID, nullStr(c.SkillKey), nullStr(c.PageRef), nullStr(c.Heading), c.Content,
			); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		if isUniqueConstraintErr(err) {
			return fmt.Errorf("db.CreateSourceWithChunks: %w", ErrConflict)
		}
		return fmt.Errorf("db.CreateSourceWithChunks: %w", err)
	}
	return nil
}

// ListRoomSources returns all sources uploaded to roomID ordered newest first.
func (d *DB) ListRoomSources(roomID string) ([]SourceRow, error) {
	rows, err := d.sql.Query(`
		SELECT s.id, s.room_id, s.filename, s.tag, s.sha256, s.byte_size, s.storage_path,
		       s.enabled, s.approved, s.uploaded_by, COALESCE(u.display_name, ''), s.created_at
		FROM sources s
		LEFT JOIN users u ON u.id = s.uploaded_by
		WHERE s.room_id = ?
		ORDER BY s.created_at DESC, s.rowid DESC`, roomID,
	)
	if err != nil {
		return nil, fmt.Errorf("db.ListRoomSources: %w", err)
	}
	defer rows.Close()

	var out []SourceRow
	for rows.Next() {
		src, err := scanSourceRow(rows)
		if err != nil {
			return nil, fmt.Errorf("db.ListRoomSources: scan: %w", err)
		}
		out = append(out, *src)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db.ListRoomSources: rows: %w", err)
	}
	return out, nil
}

// GetSource fetches a single source scoped to roomID.
func (d *DB) GetSource(roomID, sourceID string) (*SourceRow, error) {
	row := d.sql.QueryRow(`
		SELECT s.id, s.room_id, s.filename, s.tag, s.sha256, s.byte_size, s.storage_path,
		       s.enabled, s.approved, s.uploaded_by, COALESCE(u.display_name, ''), s.created_at
		FROM sources s
		LEFT JOIN users u ON u.id = s.uploaded_by
		WHERE s.room_id = ? AND s.id = ?`, roomID, sourceID,
	)
	src, err := scanSourceRow(row)
	if err != nil {
		return nil, fmt.Errorf("db.GetSource: %w", err)
	}
	return src, nil
}

// GetSourceBySHA256 fetches a source in roomID matching sha256Hex.
func (d *DB) GetSourceBySHA256(roomID, sha256Hex string) (*SourceRow, error) {
	row := d.sql.QueryRow(`
		SELECT s.id, s.room_id, s.filename, s.tag, s.sha256, s.byte_size, s.storage_path,
		       s.enabled, s.approved, s.uploaded_by, COALESCE(u.display_name, ''), s.created_at
		FROM sources s
		LEFT JOIN users u ON u.id = s.uploaded_by
		WHERE s.room_id = ? AND s.sha256 = ?
		LIMIT 1`, roomID, sha256Hex,
	)
	src, err := scanSourceRow(row)
	if err != nil {
		return nil, fmt.Errorf("db.GetSourceBySHA256: %w", err)
	}
	return src, nil
}

// UpdateSourceFlags toggles enabled and/or approved on a source in roomID.
func (d *DB) UpdateSourceFlags(roomID, sourceID string, enabled *bool, approved *bool) (*SourceRow, error) {
	var sets []string
	var args []any

	if enabled != nil {
		sets = append(sets, "enabled = ?")
		args = append(args, boolToInt(*enabled))
	}
	if approved != nil {
		sets = append(sets, "approved = ?")
		args = append(args, boolToInt(*approved))
	}

	if len(sets) > 0 {
		args = append(args, roomID, sourceID)
		query := "UPDATE sources SET " + strings.Join(sets, ", ") + " WHERE room_id = ? AND id = ?"
		res, err := d.sql.Exec(query, args...)
		if err != nil {
			return nil, fmt.Errorf("db.UpdateSourceFlags: %w", err)
		}
		if err := checkRowsAffected(res, "db.UpdateSourceFlags"); err != nil {
			return nil, err
		}
	}

	return d.GetSource(roomID, sourceID)
}

// DeleteSource removes a source in roomID (cascading to source_chunks and FTS5).
func (d *DB) DeleteSource(roomID, sourceID string) error {
	res, err := d.sql.Exec(`DELETE FROM sources WHERE room_id = ? AND id = ?`, roomID, sourceID)
	if err != nil {
		return fmt.Errorf("db.DeleteSource: %w", err)
	}
	return checkRowsAffected(res, "db.DeleteSource")
}

// RoomStorageBytes returns the total byte size of all sources stored in roomID.
func (d *DB) RoomStorageBytes(roomID string) (int64, error) {
	var total int64
	if err := d.sql.QueryRow(`SELECT COALESCE(SUM(byte_size + pages_bytes), 0) FROM sources WHERE room_id = ?`, roomID).Scan(&total); err != nil {
		return 0, fmt.Errorf("db.RoomStorageBytes: %w", err)
	}
	return total, nil
}

// GetSourceChunks returns all chunks belonging to sourceID ordered by insertion ID.
func (d *DB) GetSourceChunks(sourceID string) ([]SourceChunkRow, error) {
	rows, err := d.sql.Query(`
		SELECT id, source_id, room_id, COALESCE(skill_key, ''), COALESCE(page_ref, ''),
		       COALESCE(heading, ''), content
		FROM source_chunks
		WHERE source_id = ?
		ORDER BY id ASC`, sourceID,
	)
	if err != nil {
		return nil, fmt.Errorf("db.GetSourceChunks: %w", err)
	}
	defer rows.Close()
	return scanSourceChunkRows(rows, "db.GetSourceChunks")
}

// ListChunksBySkill returns chunks in roomID tagged with skillKey from enabled & approved sources.
func (d *DB) ListChunksBySkill(roomID, skillKey string, limit int) ([]SourceChunkRow, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := d.sql.Query(`
		SELECT sc.id, sc.source_id, sc.room_id, COALESCE(sc.skill_key, ''),
		       COALESCE(sc.page_ref, ''), COALESCE(sc.heading, ''), sc.content
		FROM source_chunks sc
		JOIN sources s ON s.id = sc.source_id
		WHERE sc.room_id = ?
		  AND `+chunkTeaches+`
		  AND s.enabled = 1
		  AND s.approved = 1
		ORDER BY RANDOM()
		LIMIT ?`, roomID, skillKey, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("db.ListChunksBySkill: %w", err)
	}
	defer rows.Close()
	return scanSourceChunkRows(rows, "db.ListChunksBySkill")
}

// ListChunksByTag returns chunks in roomID belonging to enabled & approved sources with tag.
func (d *DB) ListChunksByTag(roomID, tag string, limit int) ([]SourceChunkRow, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := d.sql.Query(`
		SELECT sc.id, sc.source_id, sc.room_id, COALESCE(sc.skill_key, ''),
		       COALESCE(sc.page_ref, ''), COALESCE(sc.heading, ''), sc.content
		FROM source_chunks sc
		JOIN sources s ON s.id = sc.source_id
		WHERE sc.room_id = ?
		  AND s.tag = ?
		  AND s.enabled = 1
		  AND s.approved = 1
		ORDER BY RANDOM()
		LIMIT ?`, roomID, tag, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("db.ListChunksByTag: %w", err)
	}
	defer rows.Close()
	return scanSourceChunkRows(rows, "db.ListChunksByTag")
}

// sanitizeFTSQuery extracts alphanumeric tokens and joins them as quoted FTS5 OR terms
// so arbitrary punctuation or FTS operators in user input can never cause syntax errors.
func sanitizeFTSQuery(query string) string {
	const maxTokens = 32
	var tokens []string
	var cur strings.Builder

	flush := func() {
		if cur.Len() == 0 {
			return
		}
		if len(tokens) < maxTokens {
			tokens = append(tokens, `"`+cur.String()+`"`)
		}
		cur.Reset()
	}

	for _, r := range query {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else {
			flush()
			if len(tokens) >= maxTokens {
				break
			}
		}
	}
	flush()

	return strings.Join(tokens, " OR ")
}

// SearchChunksFTS runs an FTS5 search scoped to enabled & approved sources in roomID.
// Arbitrary punctuation in query is sanitized into quoted alphanumeric OR tokens.
func (d *DB) SearchChunksFTS(roomID, query string, limit int) ([]SourceChunkRow, error) {
	ftsExpr := sanitizeFTSQuery(query)
	if ftsExpr == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 10
	}

	rows, err := d.sql.Query(`
		SELECT sc.id, sc.source_id, sc.room_id, COALESCE(sc.skill_key, ''),
		       COALESCE(sc.page_ref, ''), COALESCE(sc.heading, ''), sc.content
		FROM source_chunks_fts fts
		JOIN source_chunks sc ON sc.id = fts.rowid
		JOIN sources s ON s.id = sc.source_id
		WHERE source_chunks_fts MATCH ?
		  AND sc.room_id = ?
		  AND s.enabled = 1
		  AND s.approved = 1
		ORDER BY bm25(source_chunks_fts) ASC, sc.id ASC
		LIMIT ?`, ftsExpr, roomID, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("db.SearchChunksFTS: %w", err)
	}
	defer rows.Close()
	return scanSourceChunkRows(rows, "db.SearchChunksFTS")
}

// UpsertRoomSkillsMergeOnly merges skills into room_skills without deleting or renaming skill_keys.
func (d *DB) UpsertRoomSkillsMergeOnly(roomID string, skills []RoomSkillRow) error {
	if len(skills) == 0 {
		return nil
	}
	now := time.Now().Unix()
	err := d.withTx(func(tx *sql.Tx) error {
		for _, s := range skills {
			key := strings.TrimSpace(s.SkillKey)
			if key == "" {
				continue
			}
			createdAt := s.CreatedAt
			if createdAt == 0 {
				createdAt = now
			}
			display := strings.TrimSpace(s.DisplayName)
			if display == "" {
				// Insert skill_key as fallback display_name for brand new rows without overwriting existing names.
				if _, err := tx.Exec(`
					INSERT INTO room_skills (room_id, skill_key, display_name, created_at)
					VALUES (?, ?, ?, ?)
					ON CONFLICT(room_id, skill_key) DO NOTHING`,
					roomID, key, key, createdAt,
				); err != nil {
					return err
				}
				continue
			}
			if _, err := tx.Exec(`
				INSERT INTO room_skills (room_id, skill_key, display_name, created_at)
				VALUES (?, ?, ?, ?)
				ON CONFLICT(room_id, skill_key) DO UPDATE SET
					display_name = excluded.display_name
				WHERE room_skills.display_name = room_skills.skill_key
				   OR excluded.display_name != ''`,
				roomID, key, display, createdAt,
			); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("db.UpsertRoomSkillsMergeOnly: %w", err)
	}
	return nil
}

// SkillDisplayName returns the room's name for a skill, or "" when it has none.
func (d *DB) SkillDisplayName(roomID, skillKey string) (string, error) {
	var name string
	err := d.sql.QueryRow(`SELECT display_name FROM room_skills WHERE room_id = ? AND skill_key = ?`, roomID, skillKey).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("db.SkillDisplayName: %w", err)
	}
	return name, nil
}

// ListRoomSkills returns the room's canonical skill catalog ordered by creation and key.
func (d *DB) ListRoomSkills(roomID string) ([]RoomSkillRow, error) {
	rows, err := d.sql.Query(`
		SELECT room_id, skill_key, display_name, created_at, stage,
		       COALESCE(on_exam, 0) <> 0 AND EXISTS(
		           SELECT 1 FROM sources s WHERE s.room_id = room_skills.room_id AND `+usablePracticeExam+`)
		FROM room_skills
		WHERE room_id = ?
		ORDER BY created_at ASC, skill_key ASC`, roomID,
	)
	if err != nil {
		return nil, fmt.Errorf("db.ListRoomSkills: %w", err)
	}
	defer rows.Close()

	var out []RoomSkillRow
	for rows.Next() {
		var r RoomSkillRow
		if err := rows.Scan(&r.RoomID, &r.SkillKey, &r.DisplayName, &r.CreatedAt, &r.Stage, &r.OnExam); err != nil {
			return nil, fmt.Errorf("db.ListRoomSkills: scan: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db.ListRoomSkills: rows: %w", err)
	}
	return out, nil
}

// SetSkillStages stores the stage of each listed skill (see RoomSkillRow.Stage).
func (d *DB) SetSkillStages(roomID string, stages map[string]int) error {
	err := d.withTx(func(tx *sql.Tx) error {
		for key, stage := range stages {
			if _, err := tx.Exec(`UPDATE room_skills SET stage = ? WHERE room_id = ? AND skill_key = ?`, stage, roomID, key); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("db.SetSkillStages: %w", err)
	}
	return nil
}

// SetChunkSkills stores the topics a chunk teaches, the main one first.
func (d *DB) SetChunkSkills(chunkID int64, skillKeys []string) error {
	if len(skillKeys) == 0 {
		return nil
	}
	err := d.withTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE source_chunks SET skill_key = ? WHERE id = ?`, skillKeys[0], chunkID); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM chunk_skills WHERE chunk_id = ?`, chunkID); err != nil {
			return err
		}
		for _, key := range skillKeys[1:] {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO chunk_skills (chunk_id, skill_key) VALUES (?, ?)`, chunkID, key); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("db.SetChunkSkills: %w", err)
	}
	return nil
}

// Source index states shown per source in the UI.
const (
	SourceIndexProcessing = "processing" // queued for or undergoing built-in skill indexing
	SourceIndexReady      = "ready"      // text extracted (and skill-indexed when a built-in AI runs)
	SourceIndexFailed     = "failed"     // skill indexing failed; see index_error
	SourceIndexUnread     = "unread"     // only a placeholder was stored (e.g. an image with no vision model)
	SourceIndexConverting = "converting" // a vision model is turning images/PDF pages into Markdown
)

// SourceIndexState is a source's processing status. ProgressDone/ProgressTotal count converted
// pages while the status is converting.
type SourceIndexState struct {
	Status        string
	Error         string
	ProgressDone  int
	ProgressTotal int
	PagesBytes    int64  // rasterized page images on disk (set by GetSourceIndexState only)
	Flag          string // set when the vision output still looked like a placeholder (SourceIndexStates only)
}

// SetSourceIndexStatus records a source's processing status (errMsg only for failures).
func (d *DB) SetSourceIndexStatus(sourceID, status, errMsg string) error {
	if len(errMsg) > 500 {
		errMsg = errMsg[:500]
	}
	if _, err := d.sql.Exec(`UPDATE sources SET index_status = ?, index_error = ? WHERE id = ?`, status, errMsg, sourceID); err != nil {
		return fmt.Errorf("db.SetSourceIndexStatus: %w", err)
	}
	return nil
}

// SourceIndexStates returns the processing status of every source in a room, keyed by source ID.
func (d *DB) SourceIndexStates(roomID string) (map[string]SourceIndexState, error) {
	rows, err := d.sql.Query(`SELECT id, index_status, index_error, progress_done, progress_total, convert_flag FROM sources WHERE room_id = ?`, roomID)
	if err != nil {
		return nil, fmt.Errorf("db.SourceIndexStates: %w", err)
	}
	defer rows.Close()
	out := map[string]SourceIndexState{}
	for rows.Next() {
		var id string
		var st SourceIndexState
		if err := rows.Scan(&id, &st.Status, &st.Error, &st.ProgressDone, &st.ProgressTotal, &st.Flag); err != nil {
			return nil, fmt.Errorf("db.SourceIndexStates: %w", err)
		}
		out[id] = st
	}
	return out, rows.Err()
}

// SourceIndexCandidate is an approved source whose processing status may need (re)computing at startup.
type SourceIndexCandidate struct {
	RoomID, SourceID, BrainMode, Status string
	Chunks, Untagged, Placeholders      int
}

// ListSourceIndexCandidates returns approved sources that are mid-processing (interrupted by a
// restart) or have no recorded status yet (uploaded before statuses existed).
func (d *DB) ListSourceIndexCandidates(placeholderPrefix string) ([]SourceIndexCandidate, error) {
	rows, err := d.sql.Query(`
		SELECT s.room_id, s.id, r.brain_mode, s.index_status,
		       (SELECT COUNT(*) FROM source_chunks k WHERE k.source_id = s.id),
		       (SELECT COUNT(*) FROM source_chunks k WHERE k.source_id = s.id AND COALESCE(k.skill_key, '') = ''
		                                             AND substr(k.content, 1, length(?)) <> ?),
		       (SELECT COUNT(*) FROM source_chunks k WHERE k.source_id = s.id AND substr(k.content, 1, length(?)) = ?)
		FROM sources s JOIN rooms r ON r.id = s.room_id
		WHERE s.approved = 1 AND s.index_status IN ('', ?)
		ORDER BY s.created_at`, placeholderPrefix, placeholderPrefix, placeholderPrefix, placeholderPrefix, SourceIndexProcessing)
	if err != nil {
		return nil, fmt.Errorf("db.ListSourceIndexCandidates: %w", err)
	}
	defer rows.Close()
	var out []SourceIndexCandidate
	for rows.Next() {
		var c SourceIndexCandidate
		if err := rows.Scan(&c.RoomID, &c.SourceID, &c.BrainMode, &c.Status, &c.Chunks, &c.Untagged, &c.Placeholders); err != nil {
			return nil, fmt.Errorf("db.ListSourceIndexCandidates: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
