// Package room manages live multiplayer room state, SSE broadcasting, presence,
// adaptive timers, deterministic grading, spaced-repetition replay, and
// coding-agent long-poll coordination.
package room

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/amuhak/grind/internal/agent"
	"github.com/amuhak/grind/internal/db"
	"github.com/amuhak/grind/internal/question"
)

const (
	StateWaitingForQ = "WAITING_FOR_Q"
	StateActive      = "ACTIVE"
	StatePaused      = "PAUSED"
	StateGrading     = "GRADING"
	StateRevealed    = "REVEALED"

	defaultDirectiveFlushDelay = 5 * time.Second
	defaultBrainOfflineAfter   = 90 * time.Second
	defaultTickInterval        = 1 * time.Second
	directiveRateWindow        = 1 * time.Minute
	directiveRateMax           = 5
)

var (
	ErrInvalidState = errors.New("room: action not valid in current state")
	ErrRateLimited  = errors.New("room: directive rate limit exceeded (max 5 per minute)")
	ErrNoSpacedRep  = errors.New("room: no spaced-repetition questions due")
	ErrBadInput     = errors.New("room: invalid request payload")
	ErrNotFound     = errors.New("room: resource not found")
)

// ValidationRejectedError carries structured 422 validation errors on /push.
type ValidationRejectedError struct {
	Errors []question.ValidationError `json:"details"`
}

func (e *ValidationRejectedError) Error() string {
	if len(e.Errors) == 0 {
		return "question validation failed"
	}
	return fmt.Sprintf("question validation failed: %s", e.Errors[0].Error())
}

// Config configures room runtime timings and policies.
type Config struct {
	RoomID              string
	TrustNames          bool
	DirectiveFlushDelay time.Duration
	BrainOfflineAfter   time.Duration
	TickInterval        time.Duration
	RNG                 *rand.Rand
	NowFunc             func() time.Time
}

// SSEMessage represents a typed event pushed to connected browser SSE clients.
type SSEMessage struct {
	Event string
	Data  []byte
}

// UserView identifies a participant cleanly in JSON snapshots.
type UserView struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role"`
}

// PlayerSnapshot describes live player telemetry for the right rail & vote counters.
type PlayerSnapshot struct {
	ID          string  `json:"id"`
	UserID      string  `json:"user_id"`
	DisplayName string  `json:"display_name"`
	Role        string  `json:"role"`
	Online      bool    `json:"online"`
	IsIdle      bool    `json:"is_idle"`
	HasDraft    bool    `json:"has_draft"`
	IsLockedIn  bool    `json:"is_locked_in"`
	VotedNext   bool    `json:"voted_next"`
	Score       float64 `json:"score"`
	Attempts    int     `json:"attempts"`
}

// SubmissionView holds player answer telemetry (other players' picks are only
// populated once the question reaches REVEALED).
type SubmissionView struct {
	UserID      string   `json:"user_id"`
	DisplayName string   `json:"display_name"`
	Selected    []string `json:"selected,omitempty"`
	Value       string   `json:"value,omitempty"`
	IsLockedIn  bool     `json:"is_locked_in"`
	Score       *float64 `json:"score,omitempty"`
	Feedback    string   `json:"feedback,omitempty"`
}

// HistoryItem summarizes a revealed question for RECENT LOG & History list.
type HistoryItem struct {
	ID             int64    `json:"id"`
	SeqNum         int      `json:"seq_num"`
	Title          string   `json:"title"`
	Skill          string   `json:"skill"`
	Type           string   `json:"type"`
	IsSpacedReplay bool     `json:"is_spaced_replay"`
	MyScore        *float64 `json:"my_score,omitempty"`
}

// HistoryDetail returns full revealed question review + clarifies for history inspection.
type HistoryDetail struct {
	Question    question.RevealedQuestionDTO `json:"question"`
	Clarify     []db.ClarifyRow              `json:"clarify"`
	MyScore     *float64                     `json:"my_score,omitempty"`
	Submissions []SubmissionView             `json:"submissions,omitempty"`
}

// DirectiveDTO serializes an active room steering directive cleanly.
type DirectiveDTO struct {
	ID         int64  `json:"id"`
	AuthorName string `json:"author_name"`
	Text       string `json:"text"`
	Remaining  *int   `json:"remaining"`
	Active     bool   `json:"active"`
}

// PublicRoomState is serialized to browsers via /meta, /snapshot, and SSE.
// Question uses PublicQuestionDTO while ACTIVE/PAUSED so answers never leak on wire.
type PublicRoomState struct {
	RoomID             string           `json:"room_id"`
	Title              string           `json:"title"`
	BrainMode          string           `json:"brain_mode"`
	State              string           `json:"state"`
	TimerRemaining     *int             `json:"timer_remaining"`
	BufferCount        int              `json:"buffer_count"`
	SpacedRepDue       int              `json:"spaced_rep_due"`
	BrainOnline        bool             `json:"brain_online"`
	LastAgentHeartbeat int64            `json:"last_agent_heartbeat,omitempty"`
	ClarifyStreaming   bool             `json:"clarify_streaming"`
	Me                 *UserView        `json:"me,omitempty"`
	Question           any              `json:"question,omitempty"`
	MySubmission       *SubmissionView  `json:"my_submission,omitempty"`
	Submissions        []SubmissionView `json:"submissions,omitempty"`
	Players            []PlayerSnapshot `json:"players"`
	Directives         []DirectiveDTO   `json:"directives"`
	Clarify            []db.ClarifyRow  `json:"clarify,omitempty"`
	History            []HistoryItem    `json:"history"`
}

// UntrustedText marks user-generated text passed to an AI agent inside boundary tags.
type UntrustedText struct {
	ID          int64  `json:"id,omitempty"`
	AuthorName  string `json:"author_name,omitempty"`
	Remaining   *int   `json:"remaining,omitempty"`
	WrappedText string `json:"wrapped_text"`
}

// ClarifyWaitContext packages an Ask Why request cleanly for GET /wait.
type ClarifyWaitContext struct {
	MessageID      int64           `json:"message_id"`
	AuthorName     string          `json:"author_name"`
	IsDispute      bool            `json:"is_dispute"`
	WrappedText    string          `json:"wrapped_text"`
	QuestionTitle  string          `json:"question_title"`
	QuestionPrompt string          `json:"question_prompt"`
	Explanation    string          `json:"explanation"`
	Thread         []UntrustedText `json:"thread,omitempty"`
}

// WaitResult is the JSON response returned by GET /api/r/{id}/wait.
type WaitResult struct {
	Event              string              `json:"event"` // clarify_request | directives_changed | need_question | noop
	QuestionID         int64               `json:"question_id,omitempty"`
	Clarify            *ClarifyWaitContext `json:"clarify,omitempty"`
	Directives         []UntrustedText     `json:"directives,omitempty"`
	BufferCount        int                 `json:"buffer_count"`
	RoomState          string              `json:"room_state"`
	Mastery            []db.MasteryRow     `json:"mastery,omitempty"`
	RecentTitles       []string            `json:"recent_titles,omitempty"`
	SuggestedSkill     string              `json:"suggested_skill,omitempty"`
	SuggestedDiff      int                 `json:"suggested_difficulty,omitempty"`
}

// AgentQuestionBrief summarizes the current question for GET /state without full bloat.
type AgentQuestionBrief struct {
	ID     int64  `json:"id"`
	SeqNum int    `json:"seq_num"`
	Title  string `json:"title"`
	Skill  string `json:"skill"`
	Type   string `json:"q_type"`
}

// AgentStateSnapshot is the compact snapshot returned to GET /api/r/{id}/state.
type AgentStateSnapshot struct {
	RoomID       string              `json:"room_id"`
	Title        string              `json:"title"`
	BrainMode    string              `json:"brain_mode"`
	State        string              `json:"state"`
	BufferCount  int                 `json:"buffer_count"`
	SpacedRepDue int                 `json:"spaced_rep_due"`
	Question     *AgentQuestionBrief `json:"current_question,omitempty"`
	Players      []PlayerSnapshot    `json:"players"`
	Mastery      []db.MasteryRow     `json:"mastery"`
	Directives   []UntrustedText     `json:"directives"`
	RecentTitles []string            `json:"recent_titles"`
}

// PushResult is returned by POST /push.
type PushResult struct {
	ID          int64  `json:"id"`
	Status      string `json:"status"`
	SeqNum      int    `json:"seq_num,omitempty"`
	BufferCount int    `json:"buffer_count"`
}

// AnswerInput accepts draft/lock-in fields from both UI and REST callers.
type AnswerInput struct {
	QuestionID int64    `json:"question_id"`
	Selected   []string `json:"selected,omitempty"`
	Choice     string   `json:"choice,omitempty"`
	Choices    []string `json:"choices,omitempty"`
	Value      string   `json:"value,omitempty"`
	Text       string   `json:"text,omitempty"`
}

// SSEClient represents a subscribed SSE stream receiver.
type SSEClient struct {
	userID string
	ch     chan SSEMessage
}

// Events returns the read-only SSE event channel for this subscriber.
func (c *SSEClient) Events() <-chan SSEMessage {
	return c.ch
}

type playerRuntime struct {
	userID      string
	displayName string
	role        string
	sseConns    int
	online      bool
	blurred     bool
	hasDraft    bool
	isLockedIn  bool
	votedNext   bool
	sub         question.AnswerSubmission
}

// Hub owns the live in-memory coordination for a single study room backed by SQLite.
type Hub struct {
	mu  sync.Mutex
	db  *db.DB
	cfg Config
	rng *rand.Rand
	now func() time.Time

	room         *db.Room
	currentRow   *db.QuestionRow
	currentPay   *question.QuestionPayload
	timerRem     int
	hasTimer     bool
	clarifyBusy  bool
	dirChanged   bool
	flushTimer   *time.Timer
	lastAgentHB  time.Time
	brainOnline  bool
	closed       bool

	players   map[string]*playerRuntime
	dirEdits  map[string][]time.Time
	sseSubs   map[*SSEClient]struct{}
	waiters   map[chan struct{}]struct{}
	stopBgCh  chan struct{}
	bgDoneCh  chan struct{}

	// Cached SQLite-backed read-mostly room snapshot fields (invalidated on DB mutations).
	dbCacheValid     bool
	cachedBufCount   int
	cachedDueReviews int
	cachedScores     map[string]db.UserScoreSummary
	cachedDirectives []DirectiveDTO
	cachedHistItems  []HistoryItem
	cachedHistScores []map[string]float64
	cachedRevQID     int64
	cachedRevSubs    []SubmissionView
	cachedRevSubsMap map[string]SubmissionView
	cachedRevClarify []db.ClarifyRow
}

// NewHub initializes a room Hub from persistent SQLite state and starts its timer/heartbeat loop.
func NewHub(database *db.DB, cfg Config) (*Hub, error) {
	if database == nil {
		return nil, errors.New("room.NewHub: database must not be nil")
	}
	if cfg.RoomID == "" {
		cfg.RoomID = "default"
	}
	if cfg.DirectiveFlushDelay <= 0 {
		cfg.DirectiveFlushDelay = defaultDirectiveFlushDelay
	}
	if cfg.BrainOfflineAfter <= 0 {
		cfg.BrainOfflineAfter = defaultBrainOfflineAfter
	}
	if cfg.TickInterval <= 0 {
		cfg.TickInterval = defaultTickInterval
	}
	rng := cfg.RNG
	if rng == nil {
		rng = rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), 0x9e3779b97f4a7c15))
	}
	nowFn := cfg.NowFunc
	if nowFn == nil {
		nowFn = time.Now
	}

	r, err := database.GetRoom(cfg.RoomID)
	if err != nil {
		return nil, fmt.Errorf("room.NewHub: load room: %w", err)
	}

	h := &Hub{
		db:       database,
		cfg:      cfg,
		rng:      rng,
		now:      nowFn,
		room:     r,
		players:  make(map[string]*playerRuntime),
		dirEdits: make(map[string][]time.Time),
		sseSubs:  make(map[*SSEClient]struct{}),
		waiters:  make(map[chan struct{}]struct{}),
		stopBgCh: make(chan struct{}),
		bgDoneCh: make(chan struct{}),
	}

	if err := h.hydrateLocked(); err != nil {
		return nil, fmt.Errorf("room.NewHub: hydrate: %w", err)
	}

	go h.runLoop()
	return h, nil
}

func (h *Hub) hydrateLocked() error {
	members, err := h.db.ListRoomMembers(h.cfg.RoomID)
	if err != nil {
		return err
	}
	for _, m := range members {
		h.players[m.UserID] = &playerRuntime{
			userID:      m.UserID,
			displayName: m.DisplayName,
			role:        m.Role,
			online:      false,
			blurred:     true,
		}
	}

	if h.room.CurrentQID != nil {
		qRow, err := h.db.GetQuestion(*h.room.CurrentQID)
		if err == nil {
			var pay question.QuestionPayload
			if json.Unmarshal([]byte(qRow.PayloadJSON), &pay) == nil {
				h.currentRow = qRow
				h.currentPay = &pay
				if h.room.TimerRemaining != nil {
					h.timerRem = *h.room.TimerRemaining
					h.hasTimer = true
				} else {
					h.timerRem = pay.TimerSec
					h.hasTimer = true
				}
				subs, err := h.db.ListSubmissionsForQuestion(qRow.ID)
				if err == nil {
					for _, s := range subs {
						pr := h.players[s.UserID]
						if pr == nil {
							continue
						}
						var ans question.AnswerSubmission
						_ = json.Unmarshal([]byte(s.AnswerJSON), &ans)
						pr.sub = ans
						pr.hasDraft = hasAnswerContent(ans)
						pr.isLockedIn = s.IsLockedIn
					}
				}
			}
		}
	}
	if h.currentRow == nil && h.room.State != StateWaitingForQ {
		h.room.State = StateWaitingForQ
		_ = h.db.UpdateRoomState(h.room.ID, StateWaitingForQ, nil, nil)
	}
	return nil
}

// Close stops the room background ticker and any pending debounce timers.
func (h *Hub) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	if h.flushTimer != nil {
		h.flushTimer.Stop()
		h.flushTimer = nil
	}
	for ch := range h.waiters {
		close(ch)
		delete(h.waiters, ch)
	}
	close(h.stopBgCh)
	h.mu.Unlock()

	<-h.bgDoneCh
}

func (h *Hub) runLoop() {
	defer close(h.bgDoneCh)
	ticker := time.NewTicker(h.cfg.TickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-h.stopBgCh:
			return
		case <-ticker.C:
			h.onTick()
		}
	}
}

func (h *Hub) onTick() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}

	var msgs []sseDispatch
	changed := false

	// Brain offline decay check.
	if h.brainOnline && !h.lastAgentHB.IsZero() && h.now().Sub(h.lastAgentHB) > h.cfg.BrainOfflineAfter {
		h.brainOnline = false
		changed = true
	}

	// Timer tick when ACTIVE.
	if h.room.State == StateActive && h.currentRow != nil {
		if h.activeConnectedCountLocked() == 0 {
			h.transitionToPausedLocked()
			changed = true
		} else if h.hasTimer && h.timerRem > 0 {
			h.timerRem--
			rem := h.timerRem
			h.room.TimerRemaining = &rem
			if h.timerRem <= 0 {
				if err := h.revealCurrentLocked(); err == nil {
					changed = true
				}
			} else {
				// Broadcast every 5s or on final 10s so clients stay tight without spam.
				if h.timerRem%5 == 0 || h.timerRem <= 10 {
					changed = true
				}
			}
		}
	}

	if changed {
		msgs = h.buildPerClientStateLocked()
	}
	h.mu.Unlock()

	deliverSSE(msgs)
}

type sseDispatch struct {
	client *SSEClient
	msg    SSEMessage
	state  *PublicRoomState
}

func deliverSSE(items []sseDispatch) {
	for _, it := range items {
		msg := it.msg
		if it.state != nil {
			raw, _ := json.Marshal(it.state)
			msg = SSEMessage{Event: "state", Data: raw}
		}
		select {
		case it.client.ch <- msg:
		default:
			// Slow consumer buffer full; drop stale snapshot safely.
		}
	}
}

func hasAnswerContent(sub question.AnswerSubmission) bool {
	if strings.TrimSpace(sub.Choice) != "" || strings.TrimSpace(sub.Text) != "" {
		return true
	}
	return len(sub.Choices) > 0
}

func (h *Hub) isEffectivelyIdleLocked(p *playerRuntime) bool {
	if !p.online {
		return true
	}
	if h.room.State == StateActive {
		// Smart idle: connected player who has saved a draft or locked in is never marked idle mid-round.
		return p.blurred && !p.hasDraft && !p.isLockedIn
	}
	return p.blurred
}

func (h *Hub) activeConnectedCountLocked() int {
	n := 0
	for _, p := range h.players {
		if p.online && !h.isEffectivelyIdleLocked(p) {
			n++
		}
	}
	return n
}

func (h *Hub) ensurePlayerLocked(userID, displayName, role string) *playerRuntime {
	pr, ok := h.players[userID]
	if !ok {
		pr = &playerRuntime{
			userID:      userID,
			displayName: displayName,
			role:        role,
		}
		h.players[userID] = pr
	} else {
		if displayName != "" {
			pr.displayName = displayName
		}
		if role != "" {
			pr.role = role
		}
	}
	return pr
}

// Join registers or merges a participant in the room.
// If TrustNames is false (default), a new browser gets its own user_id to prevent impersonation.
func (h *Hub) Join(displayName string) (*UserView, error) {
	name := strings.TrimSpace(displayName)
	if name == "" || len([]rune(name)) > 40 {
		return nil, fmt.Errorf("%w: display_name must be 1..40 characters", ErrBadInput)
	}
	for _, r := range name {
		if unicode.IsControl(r) || r == '<' || r == '>' {
			return nil, fmt.Errorf("%w: display_name contains invalid characters", ErrBadInput)
		}
	}

	h.mu.Lock()
	var user *db.User
	role := "player"

	if h.cfg.TrustNames {
		existing, err := h.db.FindUserByNameInRoom(h.cfg.RoomID, name)
		if err != nil {
			h.mu.Unlock()
			return nil, err
		}
		if existing != nil {
			user = existing
			if pr, ok := h.players[user.ID]; ok && pr.role != "" {
				role = pr.role
			}
		}
	}

	if user == nil {
		if len(h.players) == 0 {
			role = "host"
		}
		created, err := h.db.CreateUser(name, true)
		if err != nil {
			h.mu.Unlock()
			return nil, err
		}
		user = created
	}

	if err := h.db.UpsertRoomMember(h.cfg.RoomID, user.ID, role); err != nil {
		h.mu.Unlock()
		return nil, err
	}

	pr := h.ensurePlayerLocked(user.ID, user.DisplayName, role)
	pr.online = true
	pr.blurred = false
	h.dbCacheValid = false
	h.maybeResumeFromPausedLocked()
	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()

	deliverSSE(msgs)
	return &UserView{ID: user.ID, DisplayName: user.DisplayName, Role: role}, nil
}

// RefreshMember ensures an authenticated user (e.g. via pair claim) is loaded in Hub memory as online.
func (h *Hub) RefreshMember(user *db.User) {
	if user == nil {
		return
	}
	h.mu.Lock()
	role := "player"
	if pr, ok := h.players[user.ID]; ok && pr.role != "" {
		role = pr.role
	} else if members, err := h.db.ListRoomMembers(h.cfg.RoomID); err == nil {
		for _, m := range members {
			if m.UserID == user.ID {
				role = m.Role
				break
			}
		}
	}
	_ = h.db.UpsertRoomMember(h.cfg.RoomID, user.ID, role)
	pr := h.ensurePlayerLocked(user.ID, user.DisplayName, role)
	pr.online = true
	pr.blurred = false
	h.dbCacheValid = false
	h.maybeResumeFromPausedLocked()
	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()

	deliverSSE(msgs)
}

// SubscribeSSE registers a live SSE stream for userID (which may be empty for pre-join lobby)
// and returns the client handle plus an initial state snapshot event.
func (h *Hub) SubscribeSSE(userID string) (*SSEClient, SSEMessage) {
	c := &SSEClient{
		userID: userID,
		ch:     make(chan SSEMessage, 16),
	}

	var msgs []sseDispatch
	h.mu.Lock()
	h.sseSubs[c] = struct{}{}
	if userID != "" {
		if pr, ok := h.players[userID]; ok {
			pr.sseConns++
			pr.online = true
			pr.blurred = false
			h.maybeResumeFromPausedLocked()
		}
	}
	initial := h.buildStateSSEForUserLocked(userID)
	msgs = h.buildPerClientStateLocked()
	h.mu.Unlock()

	// Broadcast updated online/idle state to sibling clients.
	deliverSSE(excludeClient(msgs, c))
	return c, initial
}

// UnsubscribeSSE removes an SSE stream and updates live online/idle/paused/vote thresholds.
func (h *Hub) UnsubscribeSSE(c *SSEClient) {
	if c == nil {
		return
	}

	h.mu.Lock()
	delete(h.sseSubs, c)
	if c.userID != "" {
		if pr, ok := h.players[c.userID]; ok {
			if pr.sseConns > 0 {
				pr.sseConns--
			}
			if pr.sseConns == 0 {
				pr.online = false
				pr.blurred = true
				switch h.room.State {
				case StateActive:
					if h.activeConnectedCountLocked() == 0 {
						h.transitionToPausedLocked()
					}
				case StateRevealed:
					h.maybeAdvanceAfterRevealLocked()
				}
			}
		}
	}
	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()

	deliverSSE(msgs)
}

func excludeClient(items []sseDispatch, skip *SSEClient) []sseDispatch {
	out := make([]sseDispatch, 0, len(items))
	for _, it := range items {
		if it.client != skip {
			out = append(out, it)
		}
	}
	return out
}

// SetPresence updates browser focus/blur telemetry and re-evaluates pause or vote-to-next rules.
func (h *Hub) SetPresence(userID string, focused bool) {
	h.mu.Lock()
	pr, ok := h.players[userID]
	if !ok {
		h.mu.Unlock()
		return
	}
	wasOnline := pr.online
	wasBlurred := pr.blurred
	prevState := h.room.State

	pr.online = true
	pr.blurred = !focused

	switch h.room.State {
	case StatePaused:
		if focused {
			h.maybeResumeFromPausedLocked()
		}
	case StateActive:
		if !focused && h.activeConnectedCountLocked() == 0 {
			h.transitionToPausedLocked()
		} else if focused {
			h.maybeResumeFromPausedLocked()
		}
	case StateRevealed:
		if !focused {
			h.maybeAdvanceAfterRevealLocked()
		}
	}

	if wasOnline && wasBlurred == pr.blurred && prevState == h.room.State {
		h.mu.Unlock()
		return
	}

	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()

	deliverSSE(msgs)
}

func (h *Hub) transitionToPausedLocked() {
	if h.room.State != StateActive {
		return
	}
	h.room.State = StatePaused
	rem := h.timerRem
	h.room.TimerRemaining = &rem
	_ = h.db.UpdateRoomState(h.room.ID, StatePaused, h.room.CurrentQID, &rem)
}

func (h *Hub) maybeResumeFromPausedLocked() {
	if h.room.State == StatePaused && h.activeConnectedCountLocked() >= 1 && h.currentRow != nil {
		h.room.State = StateActive
		rem := h.timerRem
		h.room.TimerRemaining = &rem
		_ = h.db.UpdateRoomState(h.room.ID, StateActive, h.room.CurrentQID, &rem)
	}
}

func parseAnswerInput(in AnswerInput) question.AnswerSubmission {
	var sub question.AnswerSubmission
	if len(in.Selected) > 0 {
		sub.Choices = append(sub.Choices, in.Selected...)
	} else if len(in.Choices) > 0 {
		sub.Choices = append(sub.Choices, in.Choices...)
	}
	if strings.TrimSpace(in.Choice) != "" {
		sub.Choice = strings.TrimSpace(in.Choice)
	}
	if strings.TrimSpace(in.Value) != "" {
		sub.Text = strings.TrimSpace(in.Value)
	} else if in.Text != "" {
		sub.Text = in.Text
	}
	return sub
}

// SaveDraft silently persists a player's current answer draft without notifying the group.
func (h *Hub) SaveDraft(userID string, in AnswerInput) error {
	h.mu.Lock()
	if h.currentRow == nil || (h.room.State != StateActive && h.room.State != StatePaused) {
		h.mu.Unlock()
		return ErrInvalidState
	}
	if in.QuestionID != 0 && in.QuestionID != h.currentRow.ID {
		h.mu.Unlock()
		return ErrInvalidState
	}
	pr, ok := h.players[userID]
	if !ok {
		h.mu.Unlock()
		return ErrNotFound
	}

	sub := parseAnswerInput(in)
	rawAns, err := json.Marshal(sub)
	if err != nil {
		h.mu.Unlock()
		return err
	}
	if err := h.db.UpsertSubmission(&db.SubmissionInput{
		QuestionID: h.currentRow.ID,
		UserID:     userID,
		AnswerJSON: string(rawAns),
		IsLockedIn: pr.isLockedIn,
	}); err != nil {
		h.mu.Unlock()
		return err
	}

	pr.online = true
	pr.blurred = false
	pr.sub = sub
	pr.hasDraft = hasAnswerContent(sub)
	h.maybeResumeFromPausedLocked()
	// Intentionally do NOT broadcast group-wide lock-in alerts on draft save.
	h.mu.Unlock()
	return nil
}

// LockIn commits a player's answer, broadcasts their green lock-in LED, and auto-reveals
// immediately if every active connected player has locked in.
func (h *Hub) LockIn(userID string, in AnswerInput) error {
	h.mu.Lock()
	if h.currentRow == nil || (h.room.State != StateActive && h.room.State != StatePaused) {
		h.mu.Unlock()
		return ErrInvalidState
	}
	if in.QuestionID != 0 && in.QuestionID != h.currentRow.ID {
		h.mu.Unlock()
		return ErrInvalidState
	}
	pr, ok := h.players[userID]
	if !ok {
		h.mu.Unlock()
		return ErrNotFound
	}

	sub := pr.sub
	if hasAnswerContent(parseAnswerInput(in)) || len(in.Selected) > 0 || in.Value != "" || in.Text != "" || in.Choice != "" {
		sub = parseAnswerInput(in)
	}
	rawAns, err := json.Marshal(sub)
	if err != nil {
		h.mu.Unlock()
		return err
	}
	if err := h.db.UpsertSubmission(&db.SubmissionInput{
		QuestionID: h.currentRow.ID,
		UserID:     userID,
		AnswerJSON: string(rawAns),
		IsLockedIn: true,
	}); err != nil {
		h.mu.Unlock()
		return err
	}

	pr.online = true
	pr.blurred = false
	pr.sub = sub
	pr.hasDraft = hasAnswerContent(sub)
	pr.isLockedIn = true
	h.maybeResumeFromPausedLocked()

	if h.allActiveLockedInLocked() {
		if err := h.revealCurrentLocked(); err != nil {
			h.mu.Unlock()
			return err
		}
	}

	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()

	deliverSSE(msgs)
	return nil
}

func (h *Hub) allActiveLockedInLocked() bool {
	active := 0
	locked := 0
	for _, p := range h.players {
		if !h.isEffectivelyIdleLocked(p) {
			active++
			if p.isLockedIn {
				locked++
			}
		}
	}
	return active >= 1 && locked == active
}

// SubmitAndReveal transitions the current question immediately to REVEALED and grades all submissions/drafts.
func (h *Hub) SubmitAndReveal(userID string) error {
	h.mu.Lock()
	if h.currentRow == nil || (h.room.State != StateActive && h.room.State != StatePaused) {
		h.mu.Unlock()
		return ErrInvalidState
	}
	if pr, ok := h.players[userID]; ok {
		pr.online = true
		pr.blurred = false
	}
	if err := h.revealCurrentLocked(); err != nil {
		h.mu.Unlock()
		return err
	}
	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()

	deliverSSE(msgs)
	return nil
}

func (h *Hub) revealCurrentLocked() error {
	if h.currentRow == nil || h.currentPay == nil {
		return ErrInvalidState
	}
	qID := h.currentRow.ID
	seq := int64(0)
	if h.currentRow.SeqNum != nil {
		seq = *h.currentRow.SeqNum
	}

	subs, err := h.db.ListSubmissionsForQuestion(qID)
	if err != nil {
		return err
	}
	subMap := make(map[string]db.SubmissionRow, len(subs))
	for _, s := range subs {
		subMap[s.UserID] = s
	}

	// Grade all submissions + silent drafts for room participants.
	for _, sub := range subs {
		score, feedback, gErr := question.Grade(h.currentPay, []byte(sub.AnswerJSON))
		if gErr != nil {
			score = 0
			feedback = gErr.Error()
		}
		sc := score
		fb := feedback
		if err := h.db.UpsertSubmission(&db.SubmissionInput{
			QuestionID: qID,
			UserID:     sub.UserID,
			AnswerJSON: sub.AnswerJSON,
			IsLockedIn: sub.IsLockedIn,
			Score:      &sc,
			Feedback:   &fb,
		}); err != nil {
			return err
		}

		missNote := ""
		if score < 1.0 {
			missNote = fmt.Sprintf("missed '%s'", h.currentRow.Title)
		}
		if err := h.db.UpdateUserSkillMastery(sub.UserID, h.cfg.RoomID, h.currentRow.SkillKey, score, missNote); err != nil {
			return err
		}

		if h.currentRow.IsSpacedReplay && h.currentRow.SourceQuestionID != nil {
			_ = h.db.AdvanceOrClearReviewSchedule(h.cfg.RoomID, *h.currentRow.SourceQuestionID, score >= 1.0, seq)
		} else if score < 1.0 {
			_ = h.db.UpsertReviewSchedule(h.cfg.RoomID, qID, seq)
		}
	}

	// Reset vote-next flags on fresh reveal.
	for _, pr := range h.players {
		pr.votedNext = false
	}

	if err := h.db.MarkQuestionRevealed(qID); err != nil {
		return err
	}
	_ = h.db.DecrementDirectiveCounts(h.cfg.RoomID)

	zero := 0
	h.timerRem = 0
	h.room.State = StateRevealed
	h.room.TimerRemaining = &zero
	if err := h.db.UpdateRoomState(h.cfg.RoomID, StateRevealed, &qID, &zero); err != nil {
		return err
	}

	h.dbCacheValid = false
	h.notifyWaitersLocked()
	return nil
}

// VoteOrAdvance handles Vote Next, Force Next, and Spaced-Rep Replay actions.
func (h *Hub) VoteOrAdvance(userID string, force bool, spacedRep bool) error {
	h.mu.Lock()
	if pr, ok := h.players[userID]; ok {
		pr.online = true
		pr.blurred = false
	}

	if spacedRep {
		if err := h.enqueueSpacedRepLocked(); err != nil {
			h.mu.Unlock()
			return err
		}
		msgs := h.buildPerClientStateLocked()
		h.mu.Unlock()
		deliverSSE(msgs)
		return nil
	}

	if h.room.State != StateRevealed {
		h.mu.Unlock()
		return ErrInvalidState
	}

	if force {
		if err := h.popOrWaitLocked(); err != nil {
			h.mu.Unlock()
			return err
		}
	} else {
		pr, ok := h.players[userID]
		if !ok {
			h.mu.Unlock()
			return ErrNotFound
		}
		pr.votedNext = true
		h.maybeAdvanceAfterRevealLocked()
	}

	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()
	deliverSSE(msgs)
	return nil
}

func (h *Hub) maybeAdvanceAfterRevealLocked() {
	if h.room.State != StateRevealed || h.clarifyBusy {
		return
	}
	active := 0
	voted := 0
	for _, p := range h.players {
		if !h.isEffectivelyIdleLocked(p) {
			active++
			if p.votedNext {
				voted++
			}
		}
	}
	if active >= 1 && voted == active {
		_ = h.popOrWaitLocked()
	}
}

func (h *Hub) popOrWaitLocked() error {
	for _, pr := range h.players {
		pr.hasDraft = false
		pr.isLockedIn = false
		pr.votedNext = false
		pr.sub = question.AnswerSubmission{}
	}
	h.clarifyBusy = false

	nextQ, err := h.db.PopNextBufferedQuestion(h.cfg.RoomID)
	if err != nil {
		return err
	}
	if nextQ == nil {
		h.currentRow = nil
		h.currentPay = nil
		h.hasTimer = false
		h.timerRem = 0
		h.room.State = StateWaitingForQ
		h.room.CurrentQID = nil
		h.room.TimerRemaining = nil
		if err := h.db.UpdateRoomState(h.cfg.RoomID, StateWaitingForQ, nil, nil); err != nil {
			return err
		}
		h.dbCacheValid = false
		h.notifyWaitersLocked()
		return nil
	}

	var pay question.QuestionPayload
	if err := json.Unmarshal([]byte(nextQ.PayloadJSON), &pay); err != nil {
		return fmt.Errorf("corrupt question payload: %w", err)
	}
	h.activateQuestionInMemoryLocked(nextQ, &pay)
	h.dbCacheValid = false
	h.notifyWaitersLocked()
	return nil
}

func (h *Hub) activateQuestionInMemoryLocked(row *db.QuestionRow, pay *question.QuestionPayload) {
	h.currentRow = row
	h.currentPay = pay
	h.timerRem = pay.TimerSec
	h.hasTimer = true
	rem := h.timerRem
	qID := row.ID
	h.room.CurrentQID = &qID
	h.room.TimerRemaining = &rem

	nextState := StateActive
	if h.activeConnectedCountLocked() == 0 {
		nextState = StatePaused
	}
	h.room.State = nextState
	_ = h.db.UpdateRoomState(h.cfg.RoomID, nextState, &qID, &rem)
}

func (h *Hub) enqueueSpacedRepLocked() error {
	curSeq, err := h.db.MaxQuestionSeq(h.cfg.RoomID)
	if err != nil {
		return err
	}
	origRow, _, err := h.db.GetNextDueReviewQuestion(h.cfg.RoomID, curSeq)
	if err != nil {
		return err
	}
	if origRow == nil {
		return ErrNoSpacedRep
	}

	var origPay question.QuestionPayload
	if err := json.Unmarshal([]byte(origRow.PayloadJSON), &origPay); err != nil {
		return err
	}
	// Clear recent dedup constraint when replaying known spaced-rep item, while re-shuffling options cleanly.
	norm, verrs := question.ValidateAndNormalize([]byte(origRow.PayloadJSON), nil, h.rng)
	if len(verrs) > 0 {
		return fmt.Errorf("replay normalize failed: %s", verrs[0].Error())
	}

	origID := origRow.ID
	newID, err := h.db.InsertQuestion(&db.QuestionInput{
		RoomID:           h.cfg.RoomID,
		Status:           "buffered",
		SkillKey:         norm.Skill,
		Difficulty:       norm.Difficulty,
		QType:            norm.QType,
		Title:            norm.Title,
		PayloadJSON:      string(norm.CanonicalJSON),
		DedupSignature:   norm.DedupSignature,
		IsSpacedReplay:   true,
		SourceQuestionID: &origID,
	})
	if err != nil {
		return err
	}

	if h.room.State == StateWaitingForQ || h.room.State == StateRevealed {
		// Force-activate this replay right now cleanly.
		for _, pr := range h.players {
			pr.hasDraft = false
			pr.isLockedIn = false
			pr.votedNext = false
			pr.sub = question.AnswerSubmission{}
		}
		h.clarifyBusy = false
		if err := h.db.ActivateQuestion(h.cfg.RoomID, newID); err != nil {
			return err
		}
		row, err := h.db.GetQuestion(newID)
		if err != nil {
			return err
		}
		h.activateQuestionInMemoryLocked(row, norm.Payload)
		h.dbCacheValid = false
		return nil
	}
	h.dbCacheValid = false
	_ = origPay
	return nil
}

// PostClarify saves a player's Ask Why / Dispute message, marks clarify_streaming true,
// wakes the coding agent on /wait, and broadcasts SSE updates.
func (h *Hub) PostClarify(userID string, qID int64, content string, isDispute bool) (*db.ClarifyRow, error) {
	clean := strings.TrimSpace(content)
	if clean == "" {
		return nil, fmt.Errorf("%w: clarify content cannot be empty", ErrBadInput)
	}

	h.mu.Lock()
	pr, ok := h.players[userID]
	if !ok {
		h.mu.Unlock()
		return nil, ErrNotFound
	}
	targetQID := qID
	if targetQID == 0 && h.currentRow != nil {
		targetQID = h.currentRow.ID
	}
	if targetQID == 0 {
		h.mu.Unlock()
		return nil, ErrInvalidState
	}

	uid := userID
	row, err := h.db.InsertClarifyMessage(&db.ClarifyInput{
		QuestionID: targetQID,
		UserID:     &uid,
		SenderType: "user",
		SenderName: pr.displayName,
		IsDispute:  isDispute,
		Content:    clean,
	})
	if err != nil {
		h.mu.Unlock()
		return nil, err
	}

	if h.currentRow != nil && targetQID == h.currentRow.ID {
		h.clarifyBusy = true
	}
	h.dbCacheValid = false
	h.notifyWaitersLocked()

	clarifyList, _ := h.db.ListClarifyMessages(targetQID)
	clarifyPayload, _ := json.Marshal(map[string]any{
		"question_id": targetQID,
		"messages":    clarifyList,
		"streaming":   h.clarifyBusy,
	})
	var dispatches []sseDispatch
	for client := range h.sseSubs {
		dispatches = append(dispatches, sseDispatch{
			client: client,
			msg:    SSEMessage{Event: "clarify", Data: clarifyPayload},
		})
	}
	dispatches = append(dispatches, h.buildPerClientStateLocked()...)
	h.mu.Unlock()

	deliverSSE(dispatches)
	return row, nil
}

// PostAgentReply posts the AI/agent response to a clarify thread, clears clarify_streaming,
// re-evaluates Vote-to-Next, and broadcasts SSE updates.
func (h *Hub) PostAgentReply(qID int64, senderName, content string) (*db.ClarifyRow, error) {
	clean := strings.TrimSpace(content)
	if clean == "" {
		return nil, fmt.Errorf("%w: reply content cannot be empty", ErrBadInput)
	}
	if strings.TrimSpace(senderName) == "" {
		senderName = "GRIND AI"
	}

	h.mu.Lock()
	h.touchAgentHeartbeatLocked()

	targetQID := qID
	if targetQID == 0 {
		if pending, err := h.db.GetLatestPendingClarify(h.cfg.RoomID); err == nil && pending != nil {
			targetQID = pending.QuestionID
		} else if h.currentRow != nil {
			targetQID = h.currentRow.ID
		}
	}
	if targetQID == 0 {
		h.mu.Unlock()
		return nil, ErrInvalidState
	}

	row, err := h.db.InsertClarifyMessage(&db.ClarifyInput{
		QuestionID: targetQID,
		SenderType: "ai",
		SenderName: senderName,
		Content:    clean,
	})
	if err != nil {
		h.mu.Unlock()
		return nil, err
	}

	h.clarifyBusy = false
	h.dbCacheValid = false
	h.maybeAdvanceAfterRevealLocked()

	clarifyList, _ := h.db.ListClarifyMessages(targetQID)
	clarifyPayload, _ := json.Marshal(map[string]any{
		"question_id": targetQID,
		"messages":    clarifyList,
		"streaming":   false,
	})
	var dispatches []sseDispatch
	for client := range h.sseSubs {
		dispatches = append(dispatches, sseDispatch{
			client: client,
			msg:    SSEMessage{Event: "clarify", Data: clarifyPayload},
		})
	}
	dispatches = append(dispatches, h.buildPerClientStateLocked()...)
	h.mu.Unlock()

	deliverSSE(dispatches)
	return row, nil
}

// AddDirective adds a steering directive with per-user rate limiting (5/min) and
// schedules a debounced buffer flush + agent wake.
func (h *Hub) AddDirective(userID, text string, remaining *int) (*db.DirectiveRow, error) {
	clean := strings.TrimSpace(text)
	if clean == "" || len([]rune(clean)) > 240 {
		return nil, fmt.Errorf("%w: directive text must be 1..240 chars", ErrBadInput)
	}

	h.mu.Lock()
	pr, ok := h.players[userID]
	if !ok {
		h.mu.Unlock()
		return nil, ErrNotFound
	}
	if !h.allowDirectiveEditLocked(userID) {
		h.mu.Unlock()
		return nil, ErrRateLimited
	}

	row, err := h.db.InsertDirective(h.cfg.RoomID, userID, pr.displayName, clean, remaining)
	if err != nil {
		h.mu.Unlock()
		return nil, err
	}

	h.dbCacheValid = false
	h.scheduleDirectiveFlushLocked()
	dispatches := h.buildDirectivesSSELocked()
	dispatches = append(dispatches, h.buildPerClientStateLocked()...)
	h.mu.Unlock()

	deliverSSE(dispatches)
	return row, nil
}

// DeleteDirective deactivates a steering directive and schedules the debounced buffer flush.
func (h *Hub) DeleteDirective(userID string, id int64) error {
	h.mu.Lock()
	if _, ok := h.players[userID]; !ok {
		h.mu.Unlock()
		return ErrNotFound
	}
	if !h.allowDirectiveEditLocked(userID) {
		h.mu.Unlock()
		return ErrRateLimited
	}
	if err := h.db.DeactivateDirective(h.cfg.RoomID, id); err != nil {
		h.mu.Unlock()
		return ErrNotFound
	}

	h.dbCacheValid = false
	h.scheduleDirectiveFlushLocked()
	dispatches := h.buildDirectivesSSELocked()
	dispatches = append(dispatches, h.buildPerClientStateLocked()...)
	h.mu.Unlock()

	deliverSSE(dispatches)
	return nil
}

func (h *Hub) allowDirectiveEditLocked(userID string) bool {
	now := h.now()
	cutoff := now.Add(-directiveRateWindow)
	// Periodically prune stale entries from departed users to prevent unbounded map growth.
	if len(h.dirEdits) > 64 {
		for uid, tsList := range h.dirEdits {
			if len(tsList) == 0 || !tsList[len(tsList)-1].After(cutoff) {
				delete(h.dirEdits, uid)
			}
		}
	}
	prev := h.dirEdits[userID]
	kept := prev[:0]
	for _, ts := range prev {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= directiveRateMax {
		h.dirEdits[userID] = kept
		return false
	}
	kept = append(kept, now)
	h.dirEdits[userID] = kept
	return true
}

func (h *Hub) scheduleDirectiveFlushLocked() {
	if h.closed {
		return
	}
	if h.flushTimer != nil {
		h.flushTimer.Stop()
	}
	h.flushTimer = time.AfterFunc(h.cfg.DirectiveFlushDelay, h.executeDirectiveFlush)
}

func (h *Hub) executeDirectiveFlush() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.flushTimer = nil
	_, _ = h.db.FlushBufferedQuestions(h.cfg.RoomID)
	h.dbCacheValid = false
	h.dirChanged = true
	h.notifyWaitersLocked()
	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()

	deliverSSE(msgs)
}

func (h *Hub) buildDirectivesSSELocked() []sseDispatch {
	dirs := h.listDirectivesLocked()
	raw, _ := json.Marshal(dirs)
	var out []sseDispatch
	for c := range h.sseSubs {
		out = append(out, sseDispatch{client: c, msg: SSEMessage{Event: "directives", Data: raw}})
	}
	return out
}

// PushQuestion validates, checks answer.expr / anti-leak / visuals / dedup, persists the question,
// and immediately promotes it to ACTIVE if the room was WAITING_FOR_Q.
func (h *Hub) PushQuestion(rawBody []byte) (*PushResult, error) {
	h.mu.Lock()
	h.touchAgentHeartbeatLocked()

	dedupRows, err := h.db.ListRecentDedupInfo(h.cfg.RoomID, 50)
	if err != nil {
		h.mu.Unlock()
		return nil, err
	}
	recent := make([]question.DedupRecord, 0, len(dedupRows))
	for _, r := range dedupRows {
		recent = append(recent, question.DedupRecord{Title: r.Title, Signature: r.DedupSignature})
	}

	norm, verrs := question.ValidateAndNormalize(rawBody, recent, h.rng)
	if len(verrs) > 0 {
		h.mu.Unlock()
		return nil, &ValidationRejectedError{Errors: verrs}
	}

	qID, err := h.db.InsertQuestion(&db.QuestionInput{
		RoomID:         h.cfg.RoomID,
		Status:         "buffered",
		SkillKey:       norm.Skill,
		Difficulty:     norm.Difficulty,
		QType:          norm.QType,
		Title:          norm.Title,
		PayloadJSON:    string(norm.CanonicalJSON),
		DedupSignature: norm.DedupSignature,
	})
	if err != nil {
		h.mu.Unlock()
		return nil, err
	}

	status := "buffered"
	seqNum := 0
	if h.room.State == StateWaitingForQ {
		popped, err := h.db.PopNextBufferedQuestion(h.cfg.RoomID)
		if err == nil && popped != nil {
			status = popped.Status
			if popped.SeqNum != nil {
				seqNum = int(*popped.SeqNum)
			}
			h.activateQuestionInMemoryLocked(popped, norm.Payload)
		}
	}

	bufCount, _ := h.db.CountBufferedQuestions(h.cfg.RoomID)
	h.dbCacheValid = false
	h.notifyWaitersLocked()
	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()

	deliverSSE(msgs)
	return &PushResult{
		ID:          qID,
		Status:      status,
		SeqNum:      seqNum,
		BufferCount: bufCount,
	}, nil
}

func (h *Hub) touchAgentHeartbeatLocked() bool {
	wasOnline := h.brainOnline
	h.lastAgentHB = h.now()
	h.brainOnline = true
	return !wasOnline
}

func (h *Hub) notifyWaitersLocked() {
	for ch := range h.waiters {
		close(ch)
		delete(h.waiters, ch)
	}
}

// Wait implements the coding-agent priority long-poll:
// 1. clarify_request -> 2. directives_changed -> 3. need_question (buffer < 2) -> noop.
func (h *Hub) Wait(ctx context.Context, timeout time.Duration) (*WaitResult, error) {
	if timeout <= 0 {
		timeout = 55 * time.Second
	}
	if timeout > 60*time.Second {
		timeout = 60 * time.Second
	}
	deadline := h.now().Add(timeout)

	for {
		h.mu.Lock()
		becameOnline := h.touchAgentHeartbeatLocked()
		res, ready := h.checkPendingWaitWorkLocked()
		if ready {
			var msgs []sseDispatch
			if becameOnline {
				msgs = h.buildPerClientStateLocked()
			}
			h.mu.Unlock()
			deliverSSE(msgs)
			return res, nil
		}

		rem := deadline.Sub(h.now())
		if rem <= 0 {
			snap := h.makeNoopWaitLocked()
			var msgs []sseDispatch
			if becameOnline {
				msgs = h.buildPerClientStateLocked()
			}
			h.mu.Unlock()
			deliverSSE(msgs)
			return snap, nil
		}
		if becameOnline {
			msgs := h.buildPerClientStateLocked()
			h.mu.Unlock()
			deliverSSE(msgs)
			// Re-acquire before blocking wait so we don't hold h.mu across deliverSSE.
			h.mu.Lock()
			if h.closed {
				h.mu.Unlock()
				return nil, context.Canceled
			}
			if res2, ready2 := h.checkPendingWaitWorkLocked(); ready2 {
				h.mu.Unlock()
				return res2, nil
			}
		}

		ch := make(chan struct{})
		h.waiters[ch] = struct{}{}
		h.mu.Unlock()

		timer := time.NewTimer(rem)
		select {
		case <-ctx.Done():
			timer.Stop()
			h.mu.Lock()
			delete(h.waiters, ch)
			h.mu.Unlock()
			return nil, ctx.Err()
		case <-ch:
			timer.Stop()
			// Re-evaluate priority queue immediately.
		case <-timer.C:
			h.mu.Lock()
			delete(h.waiters, ch)
			res, ready := h.checkPendingWaitWorkLocked()
			if !ready {
				res = h.makeNoopWaitLocked()
			}
			h.mu.Unlock()
			return res, nil
		}
	}
}

func (h *Hub) makeNoopWaitLocked() *WaitResult {
	buf, _ := h.db.CountBufferedQuestions(h.cfg.RoomID)
	return &WaitResult{
		Event:       "noop",
		BufferCount: buf,
		RoomState:   h.room.State,
	}
}

func (h *Hub) checkPendingWaitWorkLocked() (*WaitResult, bool) {
	buf, _ := h.db.CountBufferedQuestions(h.cfg.RoomID)
	mastery, _ := h.db.ListRoomMastery(h.cfg.RoomID)

	// Priority 1: Pending Ask Why / Dispute message.
	if pending, err := h.db.GetLatestPendingClarify(h.cfg.RoomID); err == nil && pending != nil {
		qRow, _ := h.db.GetQuestion(pending.QuestionID)
		var pay question.QuestionPayload
		if qRow != nil {
			_ = json.Unmarshal([]byte(qRow.PayloadJSON), &pay)
		}
		msgs, _ := h.db.ListClarifyMessages(pending.QuestionID)
		thread := make([]UntrustedText, 0, len(msgs))
		for _, m := range msgs {
			thread = append(thread, UntrustedText{
				AuthorName:  m.SenderName,
				WrappedText: agent.WrapUntrusted(m.SenderType+":"+m.SenderName, m.Content),
			})
		}
		qTitle := pay.Title
		if qTitle == "" && qRow != nil {
			qTitle = qRow.Title
		}
		return &WaitResult{
			Event:       "clarify_request",
			QuestionID:  pending.QuestionID,
			BufferCount: buf,
			RoomState:   h.room.State,
			Clarify: &ClarifyWaitContext{
				MessageID:      pending.ID,
				AuthorName:     pending.SenderName,
				IsDispute:      pending.IsDispute,
				WrappedText:    agent.WrapUntrusted("clarify:"+pending.SenderName, pending.Content),
				QuestionTitle:  qTitle,
				QuestionPrompt: pay.Prompt,
				Explanation:    pay.Explanation,
				Thread:         thread,
			},
		}, true
	}

	// Priority 2: Debounced directive change & buffer flush.
	if h.dirChanged {
		h.dirChanged = false
		return &WaitResult{
			Event:        "directives_changed",
			BufferCount:  buf,
			RoomState:    h.room.State,
			Directives:   h.wrappedDirectivesLocked(),
			Mastery:      mastery,
			RecentTitles: h.recentTitlesLocked(10),
		}, true
	}

	// Priority 3: Low question buffer (< 2).
	if buf < 2 {
		skill, diff := h.suggestTargetLocked(mastery)
		return &WaitResult{
			Event:          "need_question",
			BufferCount:    buf,
			RoomState:      h.room.State,
			Directives:     h.wrappedDirectivesLocked(),
			Mastery:        mastery,
			RecentTitles:   h.recentTitlesLocked(10),
			SuggestedSkill: skill,
			SuggestedDiff:  diff,
		}, true
	}

	return nil, false
}

func (h *Hub) suggestTargetLocked(mastery []db.MasteryRow) (string, int) {
	if len(mastery) == 0 {
		return "general", 2
	}
	bestSkill := mastery[0].SkillKey
	bestScore := mastery[0].Mastery
	bestDiff := mastery[0].Difficulty
	for _, m := range mastery[1:] {
		pr := h.players[m.UserID]
		active := pr != nil && pr.online
		// Prefer active weaker players under weakest_active policy.
		adjScore := m.Mastery
		if !active {
			adjScore += 0.5
		}
		if adjScore < bestScore {
			bestScore = adjScore
			bestSkill = m.SkillKey
			bestDiff = m.Difficulty
		}
	}
	if bestDiff < 1 || bestDiff > 5 {
		bestDiff = 2
	}
	return bestSkill, bestDiff
}

// GetAgentState returns the compact, untrusted-data-wrapped room snapshot for GET /state.
func (h *Hub) GetAgentState() AgentStateSnapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.touchAgentHeartbeatLocked()

	buf, _ := h.db.CountBufferedQuestions(h.cfg.RoomID)
	curSeq, _ := h.db.MaxQuestionSeq(h.cfg.RoomID)
	due, _ := h.db.CountDueReviews(h.cfg.RoomID, curSeq)
	mastery, _ := h.db.ListRoomMastery(h.cfg.RoomID)

	var brief *AgentQuestionBrief
	if h.currentRow != nil {
		seq := 0
		if h.currentRow.SeqNum != nil {
			seq = int(*h.currentRow.SeqNum)
		}
		brief = &AgentQuestionBrief{
			ID:     h.currentRow.ID,
			SeqNum: seq,
			Title:  h.currentRow.Title,
			Skill:  h.currentRow.SkillKey,
			Type:   h.currentRow.QType,
		}
	}

	return AgentStateSnapshot{
		RoomID:       h.cfg.RoomID,
		Title:        h.room.Title,
		BrainMode:    h.room.BrainMode,
		State:        h.room.State,
		BufferCount:  buf,
		SpacedRepDue: due,
		Question:     brief,
		Players:      h.buildPlayersLocked(),
		Mastery:      mastery,
		Directives:   h.wrappedDirectivesLocked(),
		RecentTitles: h.recentTitlesLocked(12),
	}
}

// Snapshot returns the player-safe PublicRoomState for userID (answers stripped unless REVEALED).
func (h *Hub) Snapshot(userID string) PublicRoomState {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.buildPublicStateLocked(userID)
}

// ListHistory returns revealed questions for the room along with caller's score.
func (h *Hub) ListHistory(userID string, limit int) ([]HistoryItem, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.buildHistoryLocked(userID, limit), nil
}

// GetHistoryDetail returns a revealed question's full review payload and Clarify thread.
func (h *Hub) GetHistoryDetail(userID string, qID int64) (*HistoryDetail, error) {
	row, err := h.db.GetQuestion(qID)
	if err != nil {
		return nil, ErrNotFound
	}
	if row.RoomID != h.cfg.RoomID || row.Status != "revealed" {
		return nil, ErrNotFound
	}
	var pay question.QuestionPayload
	if err := json.Unmarshal([]byte(row.PayloadJSON), &pay); err != nil {
		return nil, err
	}
	seq := 0
	if row.SeqNum != nil {
		seq = int(*row.SeqNum)
	}
	clarify, _ := h.db.ListClarifyMessages(qID)
	subs, _ := h.db.ListSubmissionsForQuestion(qID)

	var myScore *float64
	views := make([]SubmissionView, 0, len(subs))
	for _, s := range subs {
		v := submissionRowToView(s)
		if userID != "" && s.UserID == userID && s.Score != nil {
			sc := *s.Score
			myScore = &sc
		}
		views = append(views, v)
	}

	return &HistoryDetail{
		Question:    pay.ToRevealedDTO(row.ID, seq, row.IsSpacedReplay),
		Clarify:     clarify,
		MyScore:     myScore,
		Submissions: views,
	}, nil
}

type sharedStateBase struct {
	base            PublicRoomState
	historyScores   []map[string]float64
	revealedSubsMap map[string]SubmissionView
	isRevealed      bool
}

func (h *Hub) ensureDBCacheLocked() {
	revQID := int64(0)
	if h.room.State == StateRevealed && h.currentRow != nil {
		revQID = h.currentRow.ID
	}
	if h.dbCacheValid && h.cachedRevQID == revQID {
		return
	}

	h.cachedBufCount, _ = h.db.CountBufferedQuestions(h.cfg.RoomID)
	curSeq, _ := h.db.MaxQuestionSeq(h.cfg.RoomID)
	h.cachedDueReviews, _ = h.db.CountDueReviews(h.cfg.RoomID, curSeq)
	h.cachedScores, _ = h.db.GetRoomUserScores(h.cfg.RoomID)
	h.cachedDirectives = h.listDirectivesLocked()

	revWithScores, _ := h.db.ListRevealedQuestionsWithScores(h.cfg.RoomID, 50)
	h.cachedHistItems = make([]HistoryItem, 0, len(revWithScores))
	h.cachedHistScores = make([]map[string]float64, 0, len(revWithScores))
	for _, entry := range revWithScores {
		seq := 0
		if entry.Question.SeqNum != nil {
			seq = int(*entry.Question.SeqNum)
		}
		h.cachedHistScores = append(h.cachedHistScores, entry.Scores)
		h.cachedHistItems = append(h.cachedHistItems, HistoryItem{
			ID:             entry.Question.ID,
			SeqNum:         seq,
			Title:          entry.Question.Title,
			Skill:          entry.Question.SkillKey,
			Type:           entry.Question.QType,
			IsSpacedReplay: entry.Question.IsSpacedReplay,
		})
	}

	h.cachedRevQID = revQID
	h.cachedRevSubs = nil
	h.cachedRevSubsMap = nil
	h.cachedRevClarify = nil
	if revQID != 0 {
		subs, _ := h.db.ListSubmissionsForQuestion(revQID)
		h.cachedRevSubs = make([]SubmissionView, 0, len(subs))
		h.cachedRevSubsMap = make(map[string]SubmissionView, len(subs))
		for _, s := range subs {
			sv := submissionRowToView(s)
			h.cachedRevSubs = append(h.cachedRevSubs, sv)
			h.cachedRevSubsMap[s.UserID] = sv
		}
		h.cachedRevClarify, _ = h.db.ListClarifyMessages(revQID)
	}
	h.dbCacheValid = true
}

func (h *Hub) buildSharedBaseLocked() sharedStateBase {
	h.ensureDBCacheLocked()

	var timerRem *int
	if h.hasTimer {
		v := h.timerRem
		timerRem = &v
	}
	var lastHB int64
	if !h.lastAgentHB.IsZero() {
		lastHB = h.lastAgentHB.Unix()
	}

	histPreview := h.cachedHistItems
	if len(histPreview) > 12 {
		histPreview = histPreview[:12]
	}

	st := PublicRoomState{
		RoomID:             h.cfg.RoomID,
		Title:              h.room.Title,
		BrainMode:          h.room.BrainMode,
		State:              h.room.State,
		TimerRemaining:     timerRem,
		BufferCount:        h.cachedBufCount,
		SpacedRepDue:       h.cachedDueReviews,
		BrainOnline:        h.brainOnline,
		LastAgentHeartbeat: lastHB,
		ClarifyStreaming:   h.clarifyBusy,
		Players:            h.buildPlayersWithScoresLocked(h.cachedScores),
		Directives:         h.cachedDirectives,
		History:            histPreview,
	}

	sb := sharedStateBase{
		base:          st,
		historyScores: h.cachedHistScores,
		isRevealed:    h.room.State == StateRevealed,
	}

	if h.currentRow != nil && h.currentPay != nil {
		seq := 0
		if h.currentRow.SeqNum != nil {
			seq = int(*h.currentRow.SeqNum)
		}
		if h.room.State == StateRevealed {
			sb.base.Question = h.currentPay.ToRevealedDTO(h.currentRow.ID, seq, h.currentRow.IsSpacedReplay)
			sb.base.Submissions = h.cachedRevSubs
			sb.revealedSubsMap = h.cachedRevSubsMap
			sb.base.Clarify = h.cachedRevClarify
		} else {
			sb.base.Question = h.currentPay.ToPublicDTO(h.currentRow.ID, seq, h.currentRow.IsSpacedReplay)
		}
	}
	return sb
}

func (h *Hub) personalizeSharedStateLocked(sb sharedStateBase, userID string) PublicRoomState {
	st := sb.base
	if len(sb.base.History) > 0 {
		items := make([]HistoryItem, len(sb.base.History))
		copy(items, sb.base.History)
		if userID != "" {
			for i := range items {
				if sc, ok := sb.historyScores[i][userID]; ok {
					v := sc
					items[i].MyScore = &v
				}
			}
		}
		st.History = items
	}

	if userID != "" {
		if pr, ok := h.players[userID]; ok {
			st.Me = &UserView{ID: pr.userID, DisplayName: pr.displayName, Role: pr.role}
		}
		if sb.isRevealed {
			if sv, ok := sb.revealedSubsMap[userID]; ok {
				copySV := sv
				st.MySubmission = &copySV
			}
		} else if h.currentRow != nil && h.currentPay != nil {
			if pr, ok := h.players[userID]; ok && (pr.hasDraft || pr.isLockedIn) {
				st.MySubmission = &SubmissionView{
					UserID:      pr.userID,
					DisplayName: pr.displayName,
					Selected:    slices.Clone(pr.sub.Choices),
					Value:       pr.sub.Text,
					IsLockedIn:  pr.isLockedIn,
				}
			}
		}
	}
	return st
}

func (h *Hub) buildPerClientStateLocked() []sseDispatch {
	if len(h.sseSubs) == 0 {
		return nil
	}
	sb := h.buildSharedBaseLocked()
	out := make([]sseDispatch, 0, len(h.sseSubs))
	for client := range h.sseSubs {
		st := h.personalizeSharedStateLocked(sb, client.userID)
		out = append(out, sseDispatch{
			client: client,
			state:  &st,
		})
	}
	return out
}

func (h *Hub) buildStateSSEForUserLocked(userID string) SSEMessage {
	st := h.buildPublicStateLocked(userID)
	raw, _ := json.Marshal(st)
	return SSEMessage{Event: "state", Data: raw}
}

func (h *Hub) buildPublicStateLocked(userID string) PublicRoomState {
	sb := h.buildSharedBaseLocked()
	return h.personalizeSharedStateLocked(sb, userID)
}

func submissionRowToView(s db.SubmissionRow) SubmissionView {
	var ans question.AnswerSubmission
	_ = json.Unmarshal([]byte(s.AnswerJSON), &ans)
	sel := ans.Choices
	if len(sel) == 0 && ans.Choice != "" {
		sel = []string{ans.Choice}
	}
	return SubmissionView{
		UserID:      s.UserID,
		DisplayName: s.DisplayName,
		Selected:    sel,
		Value:       ans.Text,
		IsLockedIn:  s.IsLockedIn,
		Score:       s.Score,
		Feedback:    derefStr(s.Feedback),
	}
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (h *Hub) buildPlayersLocked() []PlayerSnapshot {
	scores, _ := h.db.GetRoomUserScores(h.cfg.RoomID)
	return h.buildPlayersWithScoresLocked(scores)
}

func (h *Hub) buildPlayersWithScoresLocked(scores map[string]db.UserScoreSummary) []PlayerSnapshot {
	out := make([]PlayerSnapshot, 0, len(h.players))
	for _, pr := range h.players {
		sc := scores[pr.userID]
		out = append(out, PlayerSnapshot{
			ID:          pr.userID,
			UserID:      pr.userID,
			DisplayName: pr.displayName,
			Role:        pr.role,
			Online:      pr.online,
			IsIdle:      h.isEffectivelyIdleLocked(pr),
			HasDraft:    pr.hasDraft,
			IsLockedIn:  pr.isLockedIn,
			VotedNext:   pr.votedNext,
			Score:       sc.TotalScore,
			Attempts:    sc.Answered,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].DisplayName < out[j].DisplayName
	})
	return out
}

func (h *Hub) listDirectivesLocked() []DirectiveDTO {
	rows, _ := h.db.ListActiveDirectives(h.cfg.RoomID)
	out := make([]DirectiveDTO, 0, len(rows))
	for _, r := range rows {
		out = append(out, DirectiveDTO{
			ID:         r.ID,
			AuthorName: r.AuthorName,
			Text:       r.Text,
			Remaining:  r.Remaining,
			Active:     r.Active,
		})
	}
	return out
}

func (h *Hub) wrappedDirectivesLocked() []UntrustedText {
	rows, _ := h.db.ListActiveDirectives(h.cfg.RoomID)
	out := make([]UntrustedText, 0, len(rows))
	for _, r := range rows {
		out = append(out, UntrustedText{
			ID:          r.ID,
			AuthorName:  r.AuthorName,
			Remaining:   r.Remaining,
			WrappedText: agent.WrapUntrusted("directive:"+r.AuthorName, r.Text),
		})
	}
	return out
}

func (h *Hub) recentTitlesLocked(limit int) []string {
	rows, _ := h.db.ListRecentDedupInfo(h.cfg.RoomID, limit)
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Title)
	}
	return out
}

func (h *Hub) buildHistoryLocked(userID string, limit int) []HistoryItem {
	h.ensureDBCacheLocked()
	if limit <= 0 {
		limit = len(h.cachedHistItems)
	}
	if limit > len(h.cachedHistItems) && len(h.cachedHistItems) == 50 {
		revWithScores, _ := h.db.ListRevealedQuestionsWithScores(h.cfg.RoomID, limit)
		out := make([]HistoryItem, 0, len(revWithScores))
		for _, entry := range revWithScores {
			seq := 0
			if entry.Question.SeqNum != nil {
				seq = int(*entry.Question.SeqNum)
			}
			var myScore *float64
			if userID != "" {
				if sc, ok := entry.Scores[userID]; ok {
					v := sc
					myScore = &v
				}
			}
			out = append(out, HistoryItem{
				ID:             entry.Question.ID,
				SeqNum:         seq,
				Title:          entry.Question.Title,
				Skill:          entry.Question.SkillKey,
				Type:           entry.Question.QType,
				IsSpacedReplay: entry.Question.IsSpacedReplay,
				MyScore:        myScore,
			})
		}
		return out
	}

	n := min(limit, len(h.cachedHistItems))
	out := make([]HistoryItem, n)
	copy(out, h.cachedHistItems[:n])
	if userID != "" {
		for i := range out {
			if sc, ok := h.cachedHistScores[i][userID]; ok {
				v := sc
				out[i].MyScore = &v
			}
		}
	}
	return out
}
