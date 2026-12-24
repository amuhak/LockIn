// Package room manages live multiplayer room state, SSE broadcasting, presence,
// adaptive timers, deterministic grading, spaced-repetition replay, and
// coding-agent long-poll coordination.
package room

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/amuhak/lockin/internal/agent"
	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/mastery"
	"github.com/amuhak/lockin/internal/profile"
	"github.com/amuhak/lockin/internal/question"
)

const (
	StateWaitingForQ = "WAITING_FOR_Q"
	StateActive      = "ACTIVE"
	StatePaused      = "PAUSED"
	StateGrading     = "GRADING"
	StateRevealed    = "REVEALED"

	defaultDirectiveFlushDelay = 5 * time.Second
	defaultBrainOfflineAfter   = 90 * time.Second
	defaultGradingTimeout      = 30 * time.Second
	defaultTickInterval        = 1 * time.Second
	defaultClarifyTimeout      = 60 * time.Second
	defaultDisconnectGrace     = 15 * time.Second
	defaultBroadcastInterval   = 150 * time.Millisecond
	defaultMaxPlayers          = 100
	defaultLongQuestionGrace   = 60 * time.Second
	maxDirectiveRemaining      = 100
	directiveRateWindow        = 1 * time.Minute
	directiveRateMax           = 5
)

var (
	ErrInvalidState = errors.New("room: action not valid in current state")
	ErrRateLimited  = errors.New("room: directive rate limit exceeded (max 5 per minute)")
	ErrNoSpacedRep  = errors.New("room: no spaced-repetition questions due")
	ErrBadInput     = errors.New("room: invalid request payload")
	ErrNotFound     = errors.New("room: resource not found")
	ErrRoomFull     = errors.New("room: this room is full")
	ErrNameTaken    = errors.New("room: that display name is already taken")

	// ErrAnswerLocked rejects answer changes after lock-in until the player unlocks (409).
	ErrAnswerLocked = fmt.Errorf("%w: answer is locked in (unlock to change it)", ErrInvalidState)

	// ErrRoomInSetup rejects question pushes while the host is still on the setup screen (409).
	ErrRoomInSetup = fmt.Errorf("%w: the host is still setting up this room; questions are accepted after START", ErrInvalidState)
)

// QuestionSettings is the host-chosen question policy every brain (built-in engine or coding
// agent) must follow. It is embedded flat into snapshots so agents and the UI read the same keys.
type QuestionSettings struct {
	QuestionTypes []string `json:"question_types"` // allow-list; never empty on the wire
	Difficulty    string   `json:"difficulty"`     // easy | medium | hard | adaptive
	TimerSec      int      `json:"timer_sec"`      // 0 = the brain decides per question
	Interview     bool     `json:"interview"`      // practice for a spoken interview: nothing that needs paper
}

// QuestionSettingsOf extracts the effective question settings from a room row.
func QuestionSettingsOf(r db.Room) QuestionSettings {
	d := r.Difficulty
	if d == "" {
		d = question.DifficultyAdaptive
	}
	return QuestionSettings{
		QuestionTypes: slices.Clone(question.EffectiveTypes(r.QuestionTypes)),
		Difficulty:    d,
		TimerSec:      r.TimerSec,
		Interview:     r.Interview,
	}
}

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
	GradingTimeout      time.Duration
	TickInterval        time.Duration
	ClarifyTimeout      time.Duration // how long an unanswered Ask Why blocks vote-to-next (default 60s)
	DisconnectGrace     time.Duration // dropped SSE stream counts as idle only after this (default 15s; <0 disables)
	LongQuestionGrace   time.Duration // extra blur grace on numeric/short_answer while ACTIVE (default 60s; <0 disables)
	MaxPlayers          int           // max members per room (default 100; <0 unlimited); existing members may always rejoin
	BroadcastInterval   time.Duration // min gap between coalesced SSE state broadcasts (default 150ms; <0 broadcasts every change immediately)
	RNG                 *rand.Rand
	NowFunc             func() time.Time
	OnUserActivity      func(roomID string)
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
	Order       []string `json:"order,omitempty"`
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
	Cancelled      bool     `json:"cancelled,omitempty"` // key was wrong, counts for nothing
	MyScore        *float64 `json:"my_score,omitempty"`
}

// HistoryDetail returns full revealed question review + clarifies for history inspection.
type HistoryDetail struct {
	Question question.RevealedQuestionDTO `json:"question"`
	Clarify  []db.ClarifyRow              `json:"clarify"`
	MyScore  *float64                     `json:"my_score,omitempty"`
	// MySubmission is the caller's own answer (nil if they did not answer); an ungraded
	// short_answer here can still be self-graded via POST /self-grade with this question_id.
	MySubmission *SubmissionView          `json:"my_submission,omitempty"`
	Submissions  []SubmissionView         `json:"submissions,omitempty"`
	Revisions    []db.QuestionRevisionRow `json:"revisions,omitempty"`
}

// BrainStep is what the built-in AI is doing about the next question.
type BrainStep struct {
	Stage    string `json:"stage"` // read | write | check | solve | review
	Topic    string `json:"topic,omitempty"`
	Attempt  int    `json:"attempt"` // 1-based
	Attempts int    `json:"attempts"`
	// Rejected is why the previous draft was dropped: too_easy | too_hard | repeat | busywork |
	// wrong_key | invalid. Never the reviewer's own words, which can give answers away.
	Rejected string `json:"rejected,omitempty"`
	// Done of Total uploaded files are read (stage read: the room has no topics yet).
	Done  int `json:"done,omitempty"`
	Total int `json:"total,omitempty"`
}

// SetBrainStep reports progress on the next question (nil when none is being written). Only a
// waiting room hears about it: later questions are written while an earlier one is played.
func (h *Hub) SetBrainStep(step *BrainStep) {
	h.mu.Lock()
	same := step != nil && h.brainStep != nil && *step == *h.brainStep
	h.brainStep = step
	var msgs []sseDispatch
	if !same && h.room.State == StateWaitingForQ {
		msgs = h.buildPerClientStateLocked()
	}
	h.mu.Unlock()
	deliverSSE(msgs)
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
// Question uses PublicQuestionDTO while ACTIVE/GRADING/PAUSED so answers never leak on wire.
type PublicRoomState struct {
	RoomID            string `json:"room_id"`
	Title             string `json:"title"`
	BrainMode         string `json:"brain_mode"`
	TargetPolicy      string `json:"target_policy"`
	AllowGuests       bool   `json:"allow_guests"`
	AllowGuestUploads bool   `json:"allow_guest_uploads"`
	// OwnerOnlyDownloads: only the owner may download source files (listing stays visible).
	OwnerOnlyDownloads bool   `json:"owner_only_downloads"`
	State              string `json:"state"`
	// Setup is true until the host presses START; no question is generated or served before.
	Setup bool `json:"setup"`
	QuestionSettings
	TimerRemaining     *int       `json:"timer_remaining"`
	BufferCount        int        `json:"buffer_count"`
	SpacedRepDue       int        `json:"spaced_rep_due"`
	BrainOnline        bool       `json:"brain_online"`
	BrainStep          *BrainStep `json:"brain_step,omitempty"` // only in WAITING_FOR_Q
	LastAgentHeartbeat int64      `json:"last_agent_heartbeat,omitempty"`
	ClarifyStreaming   bool       `json:"clarify_streaming"`
	SelfGradeRequired  bool       `json:"self_grade_required,omitempty"`
	// WeakRev changes whenever this caller's weak-spot notes may have changed (a diagnosis
	// landed, a note resolved or was dismissed); the client refetches its own notes then. It is
	// per user (personal state only), so it reveals nothing about other members' notes.
	WeakRev int64     `json:"weak_rev"`
	Me      *UserView `json:"me,omitempty"`
	// Per-caller capabilities (mirroring the server-side checks) so the UI never offers
	// controls that would be rejected. Local loopback operators are hosts via /meta is_host.
	IsHost       bool             `json:"is_host"`
	CanUpload    bool             `json:"can_upload"`
	CanSteer     bool             `json:"can_steer"`
	Question     any              `json:"question,omitempty"`
	MySubmission *SubmissionView  `json:"my_submission,omitempty"`
	Submissions  []SubmissionView `json:"submissions,omitempty"`
	Players      []PlayerSnapshot `json:"players"`
	Directives   []DirectiveDTO   `json:"directives"`
	Clarify      []db.ClarifyRow  `json:"clarify,omitempty"`
	History      []HistoryItem    `json:"history"`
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
	// AskerID is the learner who sent the message (usage attribution only; never sent to agents).
	AskerID string `json:"-"`
}

// GradeSubmissionItem wraps a single learner's short-answer submission for AI/agent grading.
type GradeSubmissionItem struct {
	UserID        string `json:"user_id"`
	DisplayName   string `json:"display_name"`
	WrappedAnswer string `json:"wrapped_answer"`
}

// GradeWaitContext packages a short-answer grading request for GET /wait.
type GradeWaitContext struct {
	QuestionTitle  string                `json:"question_title"`
	QuestionPrompt string                `json:"question_prompt"`
	SampleAnswer   string                `json:"sample_answer"`
	Rubric         []string              `json:"rubric"`
	Submissions    []GradeSubmissionItem `json:"submissions"`
}

// GradeSubmissionInput specifies an individual rubric score and feedback returned by an AI/agent grader.
type GradeSubmissionInput struct {
	UserID   string  `json:"user_id"`
	Score    float64 `json:"score"`
	Feedback string  `json:"feedback"`
	// Misconception optionally records a one-line diagnosis of why a wrong answer was wrong; it
	// follows the same dedupe, dismissed-note and cap rules as POST /misconceptions.
	Misconception string `json:"misconception,omitempty"`
}

// SourceWaitContext packages an approved library upload notification for GET /wait.
type SourceWaitContext struct {
	SourceID        string `json:"source_id"`
	Filename        string `json:"filename"`
	Tag             string `json:"tag"`
	UploadedBy      string `json:"uploaded_by"`
	DownloadTextURL string `json:"download_text_url"`
	DownloadRawURL  string `json:"download_raw_url"`
}

// WaitResult is the JSON response returned by GET /api/r/{id}/wait.
type WaitResult struct {
	Event          string              `json:"event"` // clarify_request | grade_request | source_added | directives_changed | need_question | noop
	QuestionID     int64               `json:"question_id,omitempty"`
	Clarify        *ClarifyWaitContext `json:"clarify,omitempty"`
	GradeRequest   *GradeWaitContext   `json:"grade_request,omitempty"`
	SourceAdded    *SourceWaitContext  `json:"source_added,omitempty"`
	Directives     []UntrustedText     `json:"directives,omitempty"`
	BufferCount    int                 `json:"buffer_count"`
	RoomState      string              `json:"room_state"`
	Mastery        []db.MasteryRow     `json:"mastery,omitempty"`
	RecentTitles   []string            `json:"recent_titles,omitempty"`
	SuggestedSkill string              `json:"suggested_skill,omitempty"`
	SuggestedDiff  int                 `json:"suggested_difficulty,omitempty"`
	// LearnerProfile accompanies need_question: why the skill was targeted plus the targeted
	// learner(s)' error log and misconception notes, every learner-derived string wrapped
	// as untrusted. Write the question to drill these (see /agent.md).
	LearnerProfile *profile.LearnerProfile `json:"learner_profile,omitempty"`
	// Settings (flattened) accompany need_question / directives_changed: the host's allowed
	// types, difficulty and timer that every pushed question must respect.
	*QuestionSettings

	// dequeuedSource is the queued source a source_added result consumed, kept so an
	// undelivered response can be re-queued via RequeueUndelivered.
	dequeuedSource *db.SourceRow
}

// AgentSourceBrief lists an approved, enabled library source in GET /state.
type AgentSourceBrief struct {
	ID              string `json:"id"`
	Filename        string `json:"filename"`
	Tag             string `json:"tag"`
	DownloadTextURL string `json:"download_text_url"`
	DownloadRawURL  string `json:"download_raw_url"`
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
	RoomID       string `json:"room_id"`
	Title        string `json:"title"`
	BrainMode    string `json:"brain_mode"`
	TargetPolicy string `json:"target_policy,omitempty"`
	State        string `json:"state"`
	// Setup is true while the host is configuring the room: /wait yields no need_question
	// and /push is refused (409) until START.
	Setup bool `json:"setup"`
	QuestionSettings
	BufferCount  int                 `json:"buffer_count"`
	SpacedRepDue int                 `json:"spaced_rep_due"`
	Question     *AgentQuestionBrief `json:"current_question,omitempty"`
	Players      []PlayerSnapshot    `json:"players"`
	Mastery      []db.MasteryRow     `json:"mastery"`
	Skills       []db.RoomSkillRow   `json:"skills,omitempty"`
	Directives   []UntrustedText     `json:"directives"`
	RecentTitles []string            `json:"recent_titles"`
	Sources      []AgentSourceBrief  `json:"approved_sources"`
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
	Order      []string `json:"order,omitempty"`
}

// maxPendingSSEEvents bounds the per-client queue of non-state events (clarify, directives, ...).
const maxPendingSSEEvents = 64

type queuedSSEEvent struct {
	id  uint64
	msg SSEMessage
}

// SSEClient represents a subscribed SSE stream receiver. State snapshots are "latest wins"
// (a single slot that is overwritten); other events go through a small FIFO queue and are
// delivered ahead of the pending state.
type SSEClient struct {
	userID string
	out    chan SSEMessage
	notify chan struct{} // cap 1: new data pending
	done   chan struct{}
	stop   sync.Once

	mu       sync.Mutex
	state    SSEMessage
	hasState bool
	stateSeq uint64
	events   []queuedSSEEvent
	eventSeq uint64
}

func newSSEClient(userID string) *SSEClient {
	c := &SSEClient{
		userID: userID,
		out:    make(chan SSEMessage),
		notify: make(chan struct{}, 1),
		done:   make(chan struct{}),
	}
	go c.pump()
	return c
}

// Events returns the read-only SSE event channel for this subscriber.
func (c *SSEClient) Events() <-chan SSEMessage {
	return c.out
}

func (c *SSEClient) wake() {
	select {
	case c.notify <- struct{}{}:
	default:
	}
}

func (c *SSEClient) push(msg SSEMessage) {
	c.mu.Lock()
	if msg.Event == "state" {
		c.state, c.hasState = msg, true
		c.stateSeq++
	} else {
		if len(c.events) >= maxPendingSSEEvents {
			c.events = c.events[1:] // slow consumer: drop oldest
		}
		c.eventSeq++
		c.events = append(c.events, queuedSSEEvent{id: c.eventSeq, msg: msg})
	}
	c.mu.Unlock()
	c.wake()
}

func (c *SSEClient) close() {
	c.stop.Do(func() { close(c.done) })
}

// pump moves pending messages to the unbuffered out channel. It re-evaluates on every new
// push while blocked on a slow reader, so the state eventually sent is always the latest.
func (c *SSEClient) pump() {
	for {
		c.mu.Lock()
		var (
			msg     SSEMessage
			isEvent bool
			id      uint64
			ok      bool
		)
		switch {
		case len(c.events) > 0:
			msg, isEvent, id, ok = c.events[0].msg, true, c.events[0].id, true
		case c.hasState:
			msg, id, ok = c.state, c.stateSeq, true
		}
		c.mu.Unlock()

		if !ok {
			select {
			case <-c.notify:
				continue
			case <-c.done:
				return
			}
		}
		select {
		case c.out <- msg:
			c.mu.Lock()
			if isEvent {
				if len(c.events) > 0 && c.events[0].id == id {
					c.events = c.events[1:]
					if len(c.events) == 0 {
						c.events = nil
					}
				}
			} else if c.stateSeq == id {
				c.hasState = false
				c.state = SSEMessage{}
			}
			c.mu.Unlock()
		case <-c.notify:
		case <-c.done:
			return
		}
	}
}

type playerRuntime struct {
	userID      string
	displayName string
	role        string
	guestUser   bool // users.is_guest (anonymous device identity, incl. local-mode players)
	sseConns    int
	online      bool
	blurred     bool
	hasDraft    bool
	isLockedIn  bool
	votedNext   bool
	sub         question.AnswerSubmission

	offlineAt time.Time // when the last SSE stream dropped (zero once DisconnectGrace has been processed)
	blurredAt time.Time // when the player last reported blur
}

// Hub owns the live in-memory coordination for a single study room backed by SQLite.
type Hub struct {
	mu  sync.Mutex
	db  *db.DB
	cfg Config
	rng *rand.Rand
	now func() time.Time

	room               *db.Room
	currentRow         *db.QuestionRow
	currentPay         *question.QuestionPayload
	timerRem           int
	hasTimer           bool
	gradingDeadline    time.Time
	turnCounter        int
	currentTurnCounted bool
	dirChanged         bool
	flushTimer         *time.Timer
	stateDirty         bool        // SSE state broadcast pending (coalesced)
	bcastTimer         *time.Timer // scheduled flush of pending state broadcast
	lastBroadcast      time.Time   // wall-clock time of the last state flush
	flushMu            sync.Mutex  // serializes flushState build+deliver so snapshots arrive in build order
	lastAgentHB        time.Time
	brainOnline        bool
	engineOnline       bool
	brainStep          *BrainStep // replaced, never modified: snapshots share it
	closed             bool

	scoredObs  ScoredObserver   // told after learners are scored (see SetScoredObserver)
	clarifyObs ClarifyObserver  // told when a learner posts Ask Why (see SetClarifyObserver)
	notesRev   map[string]int64 // per user; bumped when that user's weak-spot notes change (weak_rev)

	// Unanswered Ask Why messages on the current question (message ID -> posted at), and the
	// highest such ID already handed to the brain via a clarify_request.
	clarifyPending      map[int64]time.Time
	clarifyDispatchedID int64

	players        map[string]*playerRuntime
	dirEdits       map[string][]time.Time
	pendingSources []db.SourceRow
	sseSubs        map[*SSEClient]struct{}
	waiters        map[chan struct{}]struct{}
	stopBgCh       chan struct{}
	bgDoneCh       chan struct{}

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
	skillNameFor     int64 // question ID that skillName belongs to
	skillName        string
	cachedRevBasedOn []question.BasedOnRef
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
	if cfg.GradingTimeout <= 0 {
		cfg.GradingTimeout = defaultGradingTimeout
	}
	if cfg.TickInterval <= 0 {
		cfg.TickInterval = defaultTickInterval
	}
	if cfg.ClarifyTimeout <= 0 {
		cfg.ClarifyTimeout = defaultClarifyTimeout
	}
	if cfg.MaxPlayers == 0 {
		cfg.MaxPlayers = defaultMaxPlayers
	}
	if cfg.BroadcastInterval == 0 {
		cfg.BroadcastInterval = defaultBroadcastInterval
	}
	switch {
	case cfg.DisconnectGrace == 0:
		cfg.DisconnectGrace = defaultDisconnectGrace
	case cfg.DisconnectGrace < 0:
		cfg.DisconnectGrace = 0
	}
	switch {
	case cfg.LongQuestionGrace == 0:
		cfg.LongQuestionGrace = defaultLongQuestionGrace
	case cfg.LongQuestionGrace < 0:
		cfg.LongQuestionGrace = 0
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
		notesRev: make(map[string]int64),
		dirEdits: make(map[string][]time.Time),
		sseSubs:  make(map[*SSEClient]struct{}),
		waiters:  make(map[chan struct{}]struct{}),
		stopBgCh: make(chan struct{}),
		bgDoneCh: make(chan struct{}),

		clarifyPending: make(map[int64]time.Time),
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
			guestUser:   m.IsGuest,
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
	if h.room.State == StateGrading {
		h.gradingDeadline = h.now().Add(h.cfg.GradingTimeout)
	}
	if curSeq, err := h.db.MaxQuestionSeq(h.cfg.RoomID); err == nil {
		h.turnCounter = int(curSeq)
	}
	if h.room.State == StateActive {
		h.currentTurnCounted = true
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
	if h.bcastTimer != nil {
		h.bcastTimer.Stop()
		h.bcastTimer = nil
	}
	for c := range h.sseSubs {
		c.close()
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

	// Brain offline decay check (external coding-agent heartbeat).
	if h.brainOnline && !h.lastAgentHB.IsZero() && h.now().Sub(h.lastAgentHB) > h.cfg.BrainOfflineAfter {
		h.brainOnline = false
		if !h.engineOnline {
			changed = true
		}
	}

	// Disconnect grace expired: the player now counts as idle (pause/vote re-evaluated below).
	for _, p := range h.players {
		if !p.online && !p.offlineAt.IsZero() && h.now().Sub(p.offlineAt) >= h.cfg.DisconnectGrace {
			p.offlineAt = time.Time{}
			changed = true
		}
	}

	// Expire unanswered Ask Why requests, then re-evaluate vote-to-next (a timed-out request or
	// a brain that went offline must not hold the room on REVEALED).
	for id, at := range h.clarifyPending {
		if h.now().Sub(at) >= h.cfg.ClarifyTimeout {
			delete(h.clarifyPending, id)
			changed = true
		}
	}
	if h.room.State == StateRevealed {
		h.maybeAdvanceAfterRevealLocked()
		if h.room.State != StateRevealed {
			changed = true
		}
	}

	// Short-answer GRADING timeout auto-fallback to REVEALED (self-grade).
	if h.room.State == StateGrading && !h.gradingDeadline.IsZero() && !h.now().Before(h.gradingDeadline) {
		if err := h.finalizeRevealWithoutAIGradesLocked(); err == nil {
			changed = true
		}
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
}

func deliverSSE(items []sseDispatch) {
	for _, it := range items {
		it.client.push(it.msg)
	}
}

// scheduleStateBroadcastLocked marks the room state dirty. With coalescing enabled the
// actual broadcast runs at most once per BroadcastInterval (the first change after a quiet
// period goes out immediately).
func (h *Hub) scheduleStateBroadcastLocked() {
	if h.closed {
		return
	}
	h.stateDirty = true
	if h.bcastTimer != nil {
		return
	}
	delay := h.cfg.BroadcastInterval - time.Since(h.lastBroadcast)
	if delay < 0 {
		delay = 0
	}
	h.bcastTimer = time.AfterFunc(delay, h.flushState)
}

func (h *Hub) flushState() {
	// Delivery happens after h.mu is released; without this, an older flush could push its
	// snapshot after a newer one and the latest-wins slot would keep the stale state.
	h.flushMu.Lock()
	defer h.flushMu.Unlock()
	h.mu.Lock()
	h.bcastTimer = nil
	if h.closed || !h.stateDirty {
		h.mu.Unlock()
		return
	}
	h.stateDirty = false
	h.lastBroadcast = time.Now()
	msgs := h.buildAllClientStatesLocked()
	h.mu.Unlock()
	deliverSSE(msgs)
}

func hasAnswerContent(sub question.AnswerSubmission) bool {
	if strings.TrimSpace(sub.Choice) != "" || strings.TrimSpace(sub.Text) != "" {
		return true
	}
	return len(sub.Choices) > 0 || len(sub.Order) > 0
}

func (h *Hub) effectiveBrainOnlineLocked() bool {
	return h.brainOnline || h.engineOnline
}

func (h *Hub) emitUserActivity() {
	if h.cfg.OnUserActivity != nil {
		h.cfg.OnUserActivity(h.cfg.RoomID)
	}
}

// SetBrainEngineOnline updates whether the built-in LLM engine is actively serving this room.
func (h *Hub) SetBrainEngineOnline(online bool) {
	h.mu.Lock()
	wasEffective := h.effectiveBrainOnlineLocked()
	h.engineOnline = online
	nowEffective := h.effectiveBrainOnlineLocked()
	var msgs []sseDispatch
	if wasEffective != nowEffective {
		msgs = h.buildPerClientStateLocked()
	}
	h.mu.Unlock()
	deliverSSE(msgs)
}

// IsEnginePaused reports whether background LLM prefetching should pause because no active
// (non-idle) players are currently connected or the hub is closed.
func (h *Hub) IsEnginePaused() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closed || h.activeConnectedCountLocked() == 0
}

// HasPlayer reports whether userID is registered as a participant in this room.
func (h *Hub) HasPlayer(userID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.players[userID]
	return ok
}

// PlayerRole returns userID's role in this room and whether they are a member.
func (h *Hub) PlayerRole(userID string) (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	pr, ok := h.players[userID]
	if !ok {
		return "", false
	}
	return pr.role, true
}

// RoomMetaSnapshot returns a copy of the room's durable metadata/settings row.
func (h *Hub) RoomMetaSnapshot() db.Room {
	h.mu.Lock()
	defer h.mu.Unlock()
	cp := *h.room
	if h.room.OwnerID != nil {
		v := *h.room.OwnerID
		cp.OwnerID = &v
	}
	if h.room.AgentTokenHash != nil {
		v := *h.room.AgentTokenHash
		cp.AgentTokenHash = &v
	}
	if h.room.LLMConfigJSON != nil {
		v := *h.room.LLMConfigJSON
		cp.LLMConfigJSON = &v
	}
	if h.room.CurrentQID != nil {
		v := *h.room.CurrentQID
		cp.CurrentQID = &v
	}
	if h.room.TimerRemaining != nil {
		v := *h.room.TimerRemaining
		cp.TimerRemaining = &v
	}
	cp.QuestionTypes = slices.Clone(h.room.QuestionTypes)
	return cp
}

// IsSetup reports whether the host has not yet pressed START.
func (h *Hub) IsSetup() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.room.Setup
}

// Start ends the setup phase: from now on the brain may generate and the room serves questions.
// It is idempotent. A question already buffered (e.g. an imported pack) is served at once.
func (h *Hub) Start() error {
	h.mu.Lock()
	if !h.room.Setup {
		h.mu.Unlock()
		return nil
	}
	if err := h.db.SetRoomSetup(h.cfg.RoomID, false); err != nil {
		h.mu.Unlock()
		return err
	}
	h.room.Setup = false
	if h.room.State == StateWaitingForQ && h.currentRow == nil {
		popped, err := h.db.PopNextBufferedQuestion(h.cfg.RoomID)
		if err == nil && popped != nil {
			var pay question.QuestionPayload
			if json.Unmarshal([]byte(popped.PayloadJSON), &pay) == nil {
				h.activateQuestionInMemoryLocked(popped, &pay)
			}
		}
	}
	h.dbCacheValid = false
	h.notifyWaitersLocked()
	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()

	deliverSSE(msgs)
	return nil
}

// TargetRecommendation returns the next recommended skill, difficulty, and focus user
// under the room's active target_policy.
func (h *Hub) TargetRecommendation() mastery.TargetRecommendation {
	rec, _ := h.NextTarget()
	return rec
}

// NextTarget returns the next target together with its learner profile (error log and active
// misconceptions of the targeted learner(s)), both computed from one consistent snapshot.
func (h *Hub) NextTarget(avoid ...string) (mastery.TargetRecommendation, *profile.LearnerProfile) {
	h.mu.Lock()
	defer h.mu.Unlock()
	mRows, _ := h.db.ListRoomMastery(h.cfg.RoomID)
	rec := h.selectTargetLocked(mRows, avoid...)
	return rec, h.learnerProfileLocked(rec, mRows)
}

func (h *Hub) isEffectivelyIdleLocked(p *playerRuntime) bool {
	if !p.online {
		// A dropped SSE stream (page refresh, network blip) only counts after DisconnectGrace.
		if p.offlineAt.IsZero() || h.now().Sub(p.offlineAt) >= h.cfg.DisconnectGrace {
			return true
		}
	}
	if h.room.State == StateActive {
		// Smart idle: connected player who has saved a draft or locked in is never marked idle mid-round.
		if !p.blurred || p.hasDraft || p.isLockedIn {
			return false
		}
		// Extended grace on long numeric/short_answer questions (alt-tab to a calculator/notes).
		if h.currentPay != nil && (h.currentPay.Type == "numeric" || h.currentPay.Type == "short_answer") &&
			!p.blurredAt.IsZero() && h.now().Sub(p.blurredAt) < h.cfg.LongQuestionGrace {
			return false
		}
		return true
	}
	return p.blurred
}

func (h *Hub) activeConnectedCountLocked() int {
	n := 0
	for _, p := range h.players {
		if !h.isEffectivelyIdleLocked(p) {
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

// Join registers or merges a participant in the room with the "player" role.
// If TrustNames is false (default), a new browser gets its own user_id to prevent impersonation.
func (h *Hub) Join(displayName string) (*UserView, error) {
	return h.JoinWithRole(displayName, "player", false)
}

// JoinWithRole registers a new anonymous participant with role ("player" or "guest").
// When claimHostIfVacant is set and no current member is host, the joiner becomes host instead;
// callers must only set it for a trusted operator (never merely for the first joiner).
func (h *Hub) JoinWithRole(displayName, role string, claimHostIfVacant bool) (*UserView, error) {
	if role == "" {
		role = "player"
	}
	if role != "player" && role != "guest" {
		return nil, fmt.Errorf("%w: invalid join role %q", ErrBadInput, role)
	}
	name, err := cleanJoinName(displayName)
	if err != nil {
		return nil, err
	}

	h.mu.Lock()
	var user *db.User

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

	if user == nil && h.nameInUseLocked(name) {
		h.mu.Unlock()
		return nil, fmt.Errorf("%w; choose a different name", ErrNameTaken)
	}

	if !(claimHostIfVacant && !h.hasHostLocked()) { // a vacant host seat can always be claimed
		if err := h.checkCapacityLocked(user); err != nil {
			h.mu.Unlock()
			return nil, err
		}
	}

	if user == nil {
		if claimHostIfVacant && !h.hasHostLocked() {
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
	pr.guestUser = user.IsGuest
	pr.online = true
	pr.blurred = false
	h.dbCacheValid = false
	h.maybeResumeFromPausedLocked()
	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()

	deliverSSE(msgs)
	h.emitUserActivity()
	return &UserView{ID: user.ID, DisplayName: user.DisplayName, Role: role}, nil
}

func cleanJoinName(displayName string) (string, error) {
	name := strings.TrimSpace(displayName)
	if name == "" || len([]rune(name)) > 40 {
		return "", fmt.Errorf("%w: display_name must be 1..40 characters", ErrBadInput)
	}
	for _, r := range name {
		if unicode.IsControl(r) || r == '<' || r == '>' {
			return "", fmt.Errorf("%w: display_name contains invalid characters", ErrBadInput)
		}
	}
	return name, nil
}

// JoinGuest adds a guest who already has an identity from another room to this one, keeping
// their user ID so their progress stays together. A different displayName renames them
// everywhere; the caller must then pass the new name to Manager.RenamePlayer.
func (h *Hub) JoinGuest(user *db.User, displayName string) (*UserView, error) {
	if user == nil || !user.IsGuest {
		return nil, fmt.Errorf("%w: guest user is required", ErrBadInput)
	}
	name, err := cleanJoinName(displayName)
	if err != nil {
		return nil, err
	}

	h.mu.Lock()
	if pr, ok := h.players[user.ID]; !ok || !strings.EqualFold(strings.TrimSpace(pr.displayName), name) {
		if h.nameInUseLocked(name) {
			h.mu.Unlock()
			return nil, fmt.Errorf("%w; choose a different name", ErrNameTaken)
		}
	}
	if err := h.checkCapacityLocked(user); err != nil {
		h.mu.Unlock()
		return nil, err
	}
	if name != user.DisplayName {
		if err := h.db.RenameGuest(user.ID, name); err != nil {
			h.mu.Unlock()
			if errors.Is(err, db.ErrConflict) {
				return nil, fmt.Errorf("%w in another room you joined; choose a different name", ErrNameTaken)
			}
			return nil, err
		}
	}
	if err := h.db.UpsertRoomMember(h.cfg.RoomID, user.ID, "guest"); err != nil {
		h.mu.Unlock()
		return nil, err
	}
	pr := h.ensurePlayerLocked(user.ID, name, "guest")
	pr.guestUser = true
	pr.online = true
	pr.blurred = false
	h.dbCacheValid = false
	h.maybeResumeFromPausedLocked()
	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()

	deliverSSE(msgs)
	h.emitUserActivity()
	return &UserView{ID: user.ID, DisplayName: name, Role: "guest"}, nil
}

// renamePlayer updates a member's display name in memory and tells connected clients.
func (h *Hub) renamePlayer(userID, displayName string) {
	h.mu.Lock()
	pr, ok := h.players[userID]
	if !ok || pr.displayName == displayName {
		h.mu.Unlock()
		return
	}
	pr.displayName = displayName
	h.dbCacheValid = false
	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()
	deliverSSE(msgs)
}

// promoteGuest gives a member who just became an account the player role in memory.
func (h *Hub) promoteGuest(userID, displayName string) {
	h.mu.Lock()
	pr, ok := h.players[userID]
	if !ok {
		h.mu.Unlock()
		return
	}
	pr.displayName = displayName
	pr.guestUser = false
	if pr.role == "guest" {
		pr.role = "player"
	}
	h.dbCacheValid = false
	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()
	deliverSSE(msgs)
}

// mergeGuest replaces a guest with the account that absorbed them (see db.MergeGuest). An answer
// in progress carries over unless the account already has one. The guest's streams are closed:
// their browser reconnects as the account.
func (h *Hub) mergeGuest(guestID string, account *db.User) {
	h.mu.Lock()
	g, ok := h.players[guestID]
	if !ok {
		h.mu.Unlock()
		return
	}
	delete(h.players, guestID)
	for c := range h.sseSubs {
		if c.userID == guestID {
			delete(h.sseSubs, c)
			c.close()
		}
	}
	pr, had := h.players[account.ID]
	if !had {
		role := g.role
		if role == "guest" {
			role = "player"
		}
		pr = h.ensurePlayerLocked(account.ID, account.DisplayName, role)
		pr.blurred = true // present once their own stream connects
	}
	if !pr.hasDraft && !pr.isLockedIn {
		pr.sub, pr.hasDraft, pr.isLockedIn = g.sub, g.hasDraft, g.isLockedIn
	}
	pr.votedNext = pr.votedNext || g.votedNext
	h.bumpNotesRevLocked(account.ID)
	h.dbCacheValid = false
	switch h.room.State {
	case StateActive:
		if h.activeConnectedCountLocked() == 0 {
			h.transitionToPausedLocked()
		}
	case StateRevealed:
		h.maybeAdvanceAfterRevealLocked()
	}
	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()
	deliverSSE(msgs)
}

// checkCapacityLocked rejects a join that would add a new member beyond MaxPlayers.
// user is nil for a brand-new account; existing members may always rejoin.
func (h *Hub) checkCapacityLocked(user *db.User) error {
	if h.cfg.MaxPlayers < 0 {
		return nil
	}
	if user != nil {
		if _, ok := h.players[user.ID]; ok {
			return nil
		}
	}
	if len(h.players) >= h.cfg.MaxPlayers {
		unit := "players"
		if h.cfg.MaxPlayers == 1 {
			unit = "player"
		}
		return fmt.Errorf("%w (limit: %d %s)", ErrRoomFull, h.cfg.MaxPlayers, unit)
	}
	return nil
}

// nameInUseLocked reports whether a current member already uses name (case-insensitive), so
// two players never share an ambiguous display name in telemetry and grades.
func (h *Hub) nameInUseLocked(name string) bool {
	for _, p := range h.players {
		if strings.EqualFold(strings.TrimSpace(p.displayName), name) {
			return true
		}
	}
	return false
}

func (h *Hub) hasHostLocked() bool {
	for _, p := range h.players {
		if p.role == "host" {
			return true
		}
	}
	return false
}

// JoinAccount joins an authenticated (--hosted) user to the room using their durable user ID
// and persisted role ("host", "player", or "guest").
func (h *Hub) JoinAccount(user *db.User, role string) (*UserView, error) {
	return h.joinAccount(user, role, true)
}

// AddMemberAbsent registers an account's durable membership and role like JoinAccount but does
// not mark it present: it counts as idle until its first join, SSE stream or presence ping.
// Room creation uses it so the owner's HTTP create call does not start Q1's timer before the
// owner has actually opened the room.
func (h *Hub) AddMemberAbsent(user *db.User, role string) (*UserView, error) {
	return h.joinAccount(user, role, false)
}

func (h *Hub) joinAccount(user *db.User, role string, present bool) (*UserView, error) {
	if user == nil || strings.TrimSpace(user.ID) == "" {
		return nil, fmt.Errorf("%w: user is required", ErrBadInput)
	}
	cleanRole := strings.TrimSpace(role)

	h.mu.Lock()
	if cleanRole == "" {
		if h.room.OwnerID != nil && *h.room.OwnerID == user.ID {
			cleanRole = "host"
		} else if pr, ok := h.players[user.ID]; ok && pr.role != "" {
			cleanRole = pr.role
		} else if members, err := h.db.ListRoomMembers(h.cfg.RoomID); err == nil {
			for _, m := range members {
				if m.UserID == user.ID && m.Role != "" {
					cleanRole = m.Role
					break
				}
			}
		}
		if cleanRole == "" {
			if user.IsGuest {
				cleanRole = "guest"
			} else {
				cleanRole = "player"
			}
		}
	}
	if cleanRole != "host" && cleanRole != "player" && cleanRole != "guest" {
		h.mu.Unlock()
		return nil, fmt.Errorf("%w: invalid role %q", ErrBadInput, cleanRole)
	}
	if cleanRole != "host" {
		if err := h.checkCapacityLocked(user); err != nil {
			h.mu.Unlock()
			return nil, err
		}
	}

	if err := h.db.UpsertRoomMember(h.cfg.RoomID, user.ID, cleanRole); err != nil {
		h.mu.Unlock()
		return nil, err
	}
	pr := h.ensurePlayerLocked(user.ID, user.DisplayName, cleanRole)
	pr.guestUser = user.IsGuest
	if present {
		pr.online = true
		pr.blurred = false
	}
	h.dbCacheValid = false
	h.maybeResumeFromPausedLocked()
	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()

	deliverSSE(msgs)
	if present {
		h.emitUserActivity()
	}
	return &UserView{ID: user.ID, DisplayName: user.DisplayName, Role: cleanRole}, nil
}

// ApplyRoomSettings updates live room settings in memory and broadcasts SSE updates immediately.
func (h *Hub) ApplyRoomSettings(r *db.Room) {
	if r == nil {
		return
	}
	h.mu.Lock()
	h.room.Title = r.Title
	h.room.BrainMode = r.BrainMode
	h.room.TargetPolicy = r.TargetPolicy
	h.room.AllowGuests = r.AllowGuests
	h.room.AllowGuestUploads = r.AllowGuestUploads
	h.room.OwnerOnlyDownloads = r.OwnerOnlyDownloads
	h.room.OwnerID = r.OwnerID
	h.room.AgentTokenHash = r.AgentTokenHash
	h.room.LLMConfigJSON = r.LLMConfigJSON
	h.room.QuestionTypes = slices.Clone(r.QuestionTypes)
	if (h.room.Difficulty != r.Difficulty || h.room.Interview != r.Interview) && !h.room.Setup {
		h.scheduleDirectiveFlushLocked() // questions waiting in the buffer follow the old settings
	}
	h.room.Difficulty = r.Difficulty
	h.room.TimerSec = r.TimerSec
	h.room.Interview = r.Interview
	// Setup is deliberately not copied: only Start() clears it.
	h.dbCacheValid = false
	h.notifyWaitersLocked()
	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()

	deliverSSE(msgs)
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
	h.emitUserActivity()
}

// SubscribeSSE registers a live SSE stream for userID (which may be empty for pre-join lobby)
// and returns the client handle plus an initial state snapshot event.
func (h *Hub) SubscribeSSE(userID string) (*SSEClient, SSEMessage) {
	c := newSSEClient(userID)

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

	// Broadcast updated online/idle state to sibling clients (no-op when coalescing).
	deliverSSE(excludeClient(msgs, c))
	if userID != "" {
		h.emitUserActivity()
	}
	return c, initial
}

// UnsubscribeSSE removes an SSE stream and updates live online/idle/paused/vote thresholds.
func (h *Hub) UnsubscribeSSE(c *SSEClient) {
	if c == nil {
		return
	}

	h.mu.Lock()
	delete(h.sseSubs, c)
	c.close()
	if c.userID != "" {
		if pr, ok := h.players[c.userID]; ok {
			if pr.sseConns > 0 {
				pr.sseConns--
			}
			if pr.sseConns == 0 {
				pr.online = false
				pr.offlineAt = h.now()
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
	if !focused && !pr.blurred {
		pr.blurredAt = h.now()
	}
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
	if focused {
		h.emitUserActivity()
	}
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
		if !h.currentTurnCounted {
			h.turnCounter++
			h.currentTurnCounted = true
		}
		rem := h.timerRem
		h.room.TimerRemaining = &rem
		_ = h.db.UpdateRoomState(h.room.ID, StateActive, h.room.CurrentQID, &rem)
		h.notifyWaitersLocked()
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
	if len(in.Order) > 0 {
		sub.Order = append(sub.Order, in.Order...)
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
	if pr.isLockedIn {
		h.mu.Unlock()
		return ErrAnswerLocked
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
		IsLockedIn: false,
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
	h.emitUserActivity()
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
	parsed := parseAnswerInput(in)
	if hasAnswerContent(parsed) || len(in.Selected) > 0 || len(in.Choices) > 0 || len(in.Order) > 0 || in.Value != "" || in.Text != "" || in.Choice != "" {
		sub = parsed
	}
	if pr.isLockedIn {
		// Re-locking is idempotent; changing a locked answer requires Unlock first.
		cur, _ := json.Marshal(pr.sub)
		next, _ := json.Marshal(sub)
		h.mu.Unlock()
		if string(cur) != string(next) {
			return ErrAnswerLocked
		}
		return nil
	}
	if !hasAnswerContent(sub) {
		// Nothing selected or typed (and no saved draft): locking would grade a blank answer as 0.
		h.mu.Unlock()
		return fmt.Errorf("%w: choose or enter an answer before locking in", ErrBadInput)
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
	h.emitUserActivity()
	return nil
}

// Unlock reopens a locked-in answer for editing during ACTIVE/PAUSED. The stored answer is
// kept as a draft (silent failsafe) until the player locks in again.
func (h *Hub) Unlock(userID string, qID int64) error {
	h.mu.Lock()
	if h.currentRow == nil || (h.room.State != StateActive && h.room.State != StatePaused) {
		h.mu.Unlock()
		return ErrInvalidState
	}
	if qID != 0 && qID != h.currentRow.ID {
		h.mu.Unlock()
		return ErrInvalidState
	}
	pr, ok := h.players[userID]
	if !ok {
		h.mu.Unlock()
		return ErrNotFound
	}
	if !pr.isLockedIn {
		h.mu.Unlock()
		return nil
	}
	rawAns, err := json.Marshal(pr.sub)
	if err != nil {
		h.mu.Unlock()
		return err
	}
	if err := h.db.UpsertSubmission(&db.SubmissionInput{
		QuestionID: h.currentRow.ID,
		UserID:     userID,
		AnswerJSON: string(rawAns),
		IsLockedIn: false,
	}); err != nil {
		h.mu.Unlock()
		return err
	}
	pr.online = true
	pr.blurred = false
	pr.isLockedIn = false
	h.maybeResumeFromPausedLocked()
	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()

	deliverSSE(msgs)
	h.emitUserActivity()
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
	h.emitUserActivity()
	return nil
}

func (h *Hub) revealCurrentLocked() error {
	if h.currentRow == nil || h.currentPay == nil {
		return ErrInvalidState
	}
	qID := h.currentRow.ID

	subs, err := h.db.ListSubmissionsForQuestion(qID)
	if err != nil {
		return err
	}

	if h.currentPay.Type == "short_answer" {
		nonEmpty := 0
		var misses []db.RevealGrade
		missNote := fmt.Sprintf("missed '%s'", h.currentRow.Title)
		for _, sub := range subs {
			var ans question.AnswerSubmission
			_ = json.Unmarshal([]byte(sub.AnswerJSON), &ans)
			if strings.TrimSpace(ans.Text) == "" {
				misses = append(misses, db.RevealGrade{
					UserID:     sub.UserID,
					AnswerJSON: sub.AnswerJSON,
					IsLockedIn: sub.IsLockedIn,
					Score:      0,
					Feedback:   "No answer submitted",
					MissNote:   missNote,
				})
			} else {
				nonEmpty++
			}
		}
		if err := h.db.ApplyRevealGrades(h.cfg.RoomID, h.currentRow.SkillKey, qID, misses); err != nil {
			return err
		}

		if question.NeedsAsyncGrading(h.currentPay) && nonEmpty > 0 {
			zero := 0
			h.timerRem = 0
			h.room.State = StateGrading
			h.room.TimerRemaining = &zero
			h.gradingDeadline = h.now().Add(h.cfg.GradingTimeout)
			if err := h.db.UpdateRoomState(h.cfg.RoomID, StateGrading, &qID, &zero); err != nil {
				return err
			}
			h.dbCacheValid = false
			h.notifyWaitersLocked()
			return nil
		}

		return h.finalizeRevealLocked(qID)
	}

	// Deterministic grading for single, multiple, numeric, and ordering. All writes go in one
	// transaction: per-player commits (each an fsync) made a 1000-player reveal take ~1s.
	grades := make([]db.RevealGrade, 0, len(subs))
	for _, sub := range subs {
		score, feedback, gErr := question.Grade(h.currentPay, []byte(sub.AnswerJSON))
		if gErr != nil {
			score = 0
			feedback = gErr.Error()
		}
		missNote := ""
		if score < 1.0 {
			missNote = fmt.Sprintf("missed '%s'", h.currentRow.Title)
		}
		grades = append(grades, db.RevealGrade{
			UserID:     sub.UserID,
			AnswerJSON: sub.AnswerJSON,
			IsLockedIn: sub.IsLockedIn,
			Score:      score,
			Feedback:   feedback,
			MissNote:   missNote,
		})
	}
	if err := h.db.ApplyRevealGrades(h.cfg.RoomID, h.currentRow.SkillKey, qID, grades); err != nil {
		return err
	}

	return h.finalizeRevealLocked(qID)
}

// updateReviewScheduleLocked applies a single per-submission grade that arrives outside the
// reveal (late AI grades, self-grades, regrades). It can only reset the item to Leitner box 1
// on a miss and never promotes: promotion is decided exactly once per reveal by
// applyRevealScheduleLocked. Repeated resets are idempotent (due = seq + box-1 interval).
func (h *Hub) updateReviewScheduleLocked(qID, seq int64, isReplay bool, sourceQID *int64, score float64) {
	if score >= 1.0 {
		return
	}
	target := qID
	if isReplay && sourceQID != nil {
		target = *sourceQID
	}
	_ = h.db.UpsertReviewSchedule(h.cfg.RoomID, target, seq)
}

// applyRevealScheduleLocked applies exactly one Leitner update per reveal from the aggregate of
// all scored submissions: any miss (score < 1.0) enrolls/resets the item to box 1, and a replay
// is promoted one box only if every scored submission was fully correct. Unscored submissions
// (short answers still awaiting an AI grade or self-grade) are ignored; if nothing is scored the
// schedule is left untouched.
func (h *Hub) applyRevealScheduleLocked(qID int64) {
	row := h.currentRow
	if row == nil || row.ID != qID {
		r, err := h.db.GetQuestion(qID)
		if err != nil {
			return
		}
		row = r
	}
	subs, err := h.db.ListSubmissionsForQuestion(qID)
	if err != nil {
		return
	}
	scored := 0
	for _, s := range subs {
		if s.Score != nil {
			scored++
		}
	}
	if scored == 0 {
		return
	}
	allCorrect := aggregateAllCorrect(subs)
	seq := int64(0)
	if row.SeqNum != nil {
		seq = *row.SeqNum
	}
	if row.IsSpacedReplay && row.SourceQuestionID != nil {
		_ = h.db.SetReviewScheduleBox(h.cfg.RoomID, *row.SourceQuestionID, allCorrect, seq)
	} else if !allCorrect {
		_ = h.db.UpsertReviewSchedule(h.cfg.RoomID, qID, seq)
	}
}

func (h *Hub) finalizeRevealWithoutAIGradesLocked() error {
	if h.currentRow == nil || h.room.State != StateGrading {
		return ErrInvalidState
	}
	return h.finalizeRevealLocked(h.currentRow.ID)
}

func (h *Hub) finalizeRevealLocked(qID int64) error {
	h.applyRevealScheduleLocked(qID)
	for _, pr := range h.players {
		pr.votedNext = false
	}

	if err := h.db.MarkQuestionRevealed(qID); err != nil {
		return err
	}
	_ = h.db.DecrementDirectiveCounts(h.cfg.RoomID)

	zero := 0
	h.timerRem = 0
	h.gradingDeadline = time.Time{}
	h.room.State = StateRevealed
	h.room.TimerRemaining = &zero
	if err := h.db.UpdateRoomState(h.cfg.RoomID, StateRevealed, &qID, &zero); err != nil {
		return err
	}

	h.dbCacheValid = false
	h.bumpNotesRevLocked() // a reveal can resolve any answerer's notes
	h.notifyScoredLocked(qID, nil)
	h.notifyWaitersLocked()
	return nil
}

// SubmitGrades applies AI/agent rubric scores and feedback for a short_answer question
// and transitions GRADING -> REVEALED if qID is the currently grading question.
func (h *Hub) SubmitGrades(qID int64, grades []GradeSubmissionInput) error {
	if qID <= 0 || len(grades) == 0 {
		return fmt.Errorf("%w: question_id and non-empty grades are required", ErrBadInput)
	}
	for i, g := range grades {
		if strings.TrimSpace(g.UserID) == "" {
			return fmt.Errorf("%w: grades[%d].user_id is required", ErrBadInput, i)
		}
		if math.IsNaN(g.Score) || math.IsInf(g.Score, 0) || g.Score < 0.0 || g.Score > 1.0 {
			return fmt.Errorf("%w: grades[%d].score must be between 0.0 and 1.0", ErrBadInput, i)
		}
	}

	h.mu.Lock()
	qRow, err := h.db.GetQuestion(qID)
	if err != nil || qRow.RoomID != h.cfg.RoomID {
		h.mu.Unlock()
		return ErrNotFound
	}

	seq := int64(0)
	if qRow.SeqNum != nil {
		seq = *qRow.SeqNum
	}

	// Late agent grades must not override (or double-count mastery on top of) a learner's self-grade.
	selfGraded := make(map[string]bool)
	// hadScore tracks submissions that already carry a score (from the reveal, an earlier grade
	// call, or earlier in this one): re-grading them must replace, not stack on, the old mastery step.
	hadScore := make(map[string]bool)
	if subs, err := h.db.ListSubmissionsForQuestion(qID); err == nil {
		for _, sub := range subs {
			if sub.Score != nil {
				hadScore[sub.UserID] = true
				if sub.Feedback != nil && *sub.Feedback == selfGradedFeedback {
					selfGraded[sub.UserID] = true
				}
			}
		}
	}

	var notes []MisconceptionInput
	for _, g := range grades {
		uid := strings.TrimSpace(g.UserID)
		if selfGraded[uid] {
			continue
		}
		if g.Score < 1.0 && strings.TrimSpace(g.Misconception) != "" {
			notes = append(notes, MisconceptionInput{UserID: uid, SkillKey: qRow.SkillKey, Text: g.Misconception, QuestionID: qID})
		}
		fb := strings.TrimSpace(g.Feedback)
		if err := h.db.UpdateSubmissionGrade(qID, uid, g.Score, fb); err != nil {
			h.mu.Unlock()
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: submission not found for user %s", ErrNotFound, uid)
			}
			return err
		}
		if hadScore[uid] {
			// Idempotent re-grade (#29): recompute mastery from the stored scores instead of
			// applying a second EMA step for the same submission.
			if err := h.db.RebuildUserSkillMastery(uid, h.cfg.RoomID, qRow.SkillKey); err != nil {
				h.mu.Unlock()
				return err
			}
			h.withdrawRegradedNotesLocked(qID, map[string]float64{uid: g.Score})
		} else {
			missNote := ""
			if g.Score < 1.0 {
				missNote = fmt.Sprintf("missed '%s'", qRow.Title)
			}
			if err := h.db.UpdateUserSkillMastery(uid, h.cfg.RoomID, qRow.SkillKey, g.Score, missNote); err != nil {
				h.mu.Unlock()
				return err
			}
		}
		hadScore[uid] = true
		h.updateReviewScheduleLocked(qID, seq, qRow.IsSpacedReplay, qRow.SourceQuestionID, g.Score)
	}

	if h.room.State == StateGrading && h.currentRow != nil && h.currentRow.ID == qID {
		if err := h.finalizeRevealLocked(qID); err != nil {
			h.mu.Unlock()
			return err
		}
	} else {
		h.dbCacheValid = false
		graded := make([]string, 0, len(grades))
		for _, g := range grades {
			graded = append(graded, strings.TrimSpace(g.UserID))
		}
		h.bumpNotesRevLocked(graded...)
		h.notifyScoredLocked(qID, graded)
		h.notifyWaitersLocked()
	}

	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()

	deliverSSE(msgs)
	// Agent-written diagnoses ride on the grade call; a bad one must not fail the grade itself.
	for _, n := range notes {
		_, _, _ = h.AddMisconception(n)
	}
	return nil
}

// selfGradedFeedback marks a submission whose score came from SubmitSelfGrade.
const selfGradedFeedback = "Self-graded."

// SubmitSelfGrade records a learner's 0 / 0.5 / 1.0 self-evaluation on a revealed short_answer
// submission that is still ungraded. Each submission can be self-graded at most once.
func (h *Hub) SubmitSelfGrade(userID string, qID int64, score float64) error {
	var normScore float64
	switch {
	case math.Abs(score-0.0) <= 1e-6:
		normScore = 0.0
	case math.Abs(score-0.5) <= 1e-6:
		normScore = 0.5
	case math.Abs(score-1.0) <= 1e-6:
		normScore = 1.0
	default:
		return fmt.Errorf("%w: self-grade score must be 0.0, 0.5, or 1.0", ErrBadInput)
	}

	h.mu.Lock()
	if _, ok := h.players[userID]; !ok {
		h.mu.Unlock()
		return ErrNotFound
	}
	targetQID := qID
	if targetQID == 0 && h.currentRow != nil {
		targetQID = h.currentRow.ID
	}
	if targetQID <= 0 {
		h.mu.Unlock()
		return ErrInvalidState
	}

	qRow, err := h.db.GetQuestion(targetQID)
	if err != nil || qRow.RoomID != h.cfg.RoomID {
		h.mu.Unlock()
		return ErrNotFound
	}
	if qRow.Status != "revealed" {
		h.mu.Unlock()
		return ErrInvalidState
	}
	if qRow.QType != "short_answer" {
		h.mu.Unlock()
		return fmt.Errorf("%w: self-grading only applies to short_answer questions", ErrInvalidState)
	}
	// Only a submission still awaiting a grade (score IS NULL, i.e. self_grade_required) may be
	// self-graded, and only once: otherwise any score could be overwritten and mastery pumped.
	subs, err := h.db.ListSubmissionsForQuestion(targetQID)
	if err != nil {
		h.mu.Unlock()
		return err
	}
	found := false
	for _, sub := range subs {
		if sub.UserID != userID {
			continue
		}
		found = true
		if sub.Score != nil {
			h.mu.Unlock()
			return fmt.Errorf("%w: submission is already graded", ErrInvalidState)
		}
	}
	if !found {
		h.mu.Unlock()
		return ErrNotFound
	}

	if err := h.db.UpdateSubmissionGrade(targetQID, userID, normScore, selfGradedFeedback); err != nil {
		h.mu.Unlock()
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}

	missNote := ""
	if normScore < 1.0 {
		missNote = fmt.Sprintf("missed '%s'", qRow.Title)
	}
	if err := h.db.UpdateUserSkillMastery(userID, h.cfg.RoomID, qRow.SkillKey, normScore, missNote); err != nil {
		h.mu.Unlock()
		return err
	}

	seq := int64(0)
	if qRow.SeqNum != nil {
		seq = *qRow.SeqNum
	}
	h.updateReviewScheduleLocked(targetQID, seq, qRow.IsSpacedReplay, qRow.SourceQuestionID, normScore)

	h.dbCacheValid = false
	h.bumpNotesRevLocked(userID)
	h.notifyScoredLocked(targetQID, []string{userID})
	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()

	deliverSSE(msgs)
	h.emitUserActivity()
	return nil
}

// VoteOrAdvance handles Vote Next, Force Next, and Spaced-Rep Replay actions.
// MaxTimerRemaining caps how far AddTime can push the current question's clock.
const MaxTimerRemaining = 10 * 60

// AddTime extends the current question's timer by seconds (ACTIVE or PAUSED only), capped at
// MaxTimerRemaining. It returns the new remaining time.
func (h *Hub) AddTime(userID string, seconds int) (int, error) {
	if seconds < 1 || seconds > 120 {
		return 0, fmt.Errorf("%w: seconds must be 1..120", ErrBadInput)
	}
	h.mu.Lock()
	if h.currentRow == nil || !h.hasTimer || (h.room.State != StateActive && h.room.State != StatePaused) {
		h.mu.Unlock()
		return 0, ErrInvalidState
	}
	if h.timerRem >= MaxTimerRemaining {
		h.mu.Unlock()
		return 0, fmt.Errorf("%w: timer is already at the %d-minute maximum", ErrInvalidState, MaxTimerRemaining/60)
	}
	if pr, ok := h.players[userID]; ok {
		pr.online = true
		pr.blurred = false
	}
	h.timerRem = min(h.timerRem+seconds, MaxTimerRemaining)
	rem := h.timerRem
	h.room.TimerRemaining = &rem
	_ = h.db.UpdateRoomState(h.room.ID, h.room.State, h.room.CurrentQID, &rem)
	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()
	deliverSSE(msgs)
	return rem, nil
}

func (h *Hub) VoteOrAdvance(userID string, force bool, spacedRep bool) error {
	h.mu.Lock()
	if pr, ok := h.players[userID]; ok {
		pr.online = true
		pr.blurred = false
	}

	if spacedRep {
		if err := h.enqueueSpacedRepLocked(true); err != nil {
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
	h.emitUserActivity()
	return nil
}

func (h *Hub) maybeAdvanceAfterRevealLocked() {
	if h.room.State != StateRevealed || h.clarifyBusyLocked() {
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
	h.resetClarifyPendingLocked()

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
	h.gradingDeadline = time.Time{}
	h.currentTurnCounted = false
	rem := h.timerRem
	qID := row.ID
	h.room.CurrentQID = &qID
	h.room.TimerRemaining = &rem

	nextState := StateActive
	if h.activeConnectedCountLocked() == 0 {
		nextState = StatePaused
	} else {
		h.turnCounter++
		h.currentTurnCounted = true
	}
	h.room.State = nextState
	_ = h.db.UpdateRoomState(h.cfg.RoomID, nextState, &qID, &rem)
}

// EnqueueSpacedReplayFallback buffers a replay of the next due spaced-repetition item as a
// zero-cost fallback when question generation fails. Unlike the Replay button it never
// force-activates over a REVEALED explanation (it is only promoted immediately if the room is
// idle in WAITING_FOR_Q), and it is a no-op if a replay of that item is already queued or being
// answered. Returns ErrNoSpacedRep if nothing is due.
func (h *Hub) EnqueueSpacedReplayFallback() error {
	h.mu.Lock()
	if err := h.enqueueSpacedRepLocked(false); err != nil {
		h.mu.Unlock()
		return err
	}
	h.notifyWaitersLocked()
	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()
	deliverSSE(msgs)
	return nil
}

// enqueueSpacedRepLocked buffers a replay of the next due review item (reusing an already
// buffered replay of the same item instead of stacking duplicates) and activates it right away
// when the room is WAITING_FOR_Q, or when REVEALED and activateFromRevealed is set (explicit
// user Replay action).
func (h *Hub) enqueueSpacedRepLocked(activateFromRevealed bool) error {
	if h.room.Setup {
		return ErrRoomInSetup
	}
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
	origID := origRow.ID

	isReplayOfOrig := func(r *db.QuestionRow) bool {
		return r != nil && r.IsSpacedReplay && r.SourceQuestionID != nil && *r.SourceQuestionID == origID
	}
	if h.room.State != StateRevealed && h.room.State != StateWaitingForQ && isReplayOfOrig(h.currentRow) {
		return nil // already being answered; review_schedule updates at its reveal
	}

	var replayID int64
	buffered, err := h.db.ListQuestionsByStatus(h.cfg.RoomID, "buffered")
	if err != nil {
		return err
	}
	for i := range buffered {
		if isReplayOfOrig(&buffered[i]) {
			replayID = buffered[i].ID
			break
		}
	}

	if replayID == 0 {
		// Clear recent dedup constraint when replaying known spaced-rep item, while re-shuffling options cleanly.
		norm, verrs := question.ValidateAndNormalize([]byte(origRow.PayloadJSON), nil, h.rng)
		if len(verrs) > 0 {
			return fmt.Errorf("replay normalize failed: %s", verrs[0].Error())
		}
		replayID, err = h.db.InsertQuestion(&db.QuestionInput{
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
	}

	if h.room.State == StateWaitingForQ || (h.room.State == StateRevealed && activateFromRevealed) {
		// Activate this replay right now cleanly.
		for _, pr := range h.players {
			pr.hasDraft = false
			pr.isLockedIn = false
			pr.votedNext = false
			pr.sub = question.AnswerSubmission{}
		}
		h.resetClarifyPendingLocked()
		if err := h.db.ActivateQuestion(h.cfg.RoomID, replayID); err != nil {
			return err
		}
		row, err := h.db.GetQuestion(replayID)
		if err != nil {
			return err
		}
		var pay question.QuestionPayload
		if err := json.Unmarshal([]byte(row.PayloadJSON), &pay); err != nil {
			return fmt.Errorf("corrupt replay payload: %w", err)
		}
		h.activateQuestionInMemoryLocked(row, &pay)
		h.dbCacheValid = false
		return nil
	}
	h.dbCacheValid = false
	return nil
}

// clarifyBusyLocked reports whether an Ask Why on the current question is still awaiting a reply
// and should hold vote-to-next. Requests older than cfg.ClarifyTimeout, or any request while no
// brain (agent or built-in engine) is online, never block.
func (h *Hub) clarifyBusyLocked() bool {
	if !h.effectiveBrainOnlineLocked() {
		return false
	}
	now := h.now()
	for _, at := range h.clarifyPending {
		if now.Sub(at) < h.cfg.ClarifyTimeout {
			return true
		}
	}
	return false
}

// resolveClarifyPendingLocked clears the pending Ask Why requests answered by a brain reply on the
// current question: those up to the last one dispatched via clarify_request (the brain saw the
// whole thread up to it), or all of them if none was dispatched (e.g. a direct API reply).
func (h *Hub) resolveClarifyPendingLocked() {
	for id := range h.clarifyPending {
		if h.clarifyDispatchedID == 0 || id <= h.clarifyDispatchedID {
			delete(h.clarifyPending, id)
		}
	}
	h.clarifyDispatchedID = 0
}

func (h *Hub) resetClarifyPendingLocked() {
	clear(h.clarifyPending)
	h.clarifyDispatchedID = 0
}

// unansweredClarifyLocked returns the newest still-pending Ask Why on the current question that the
// DB no longer reports as pending because a reply (to an earlier message) was posted after it.
func (h *Hub) unansweredClarifyLocked() *db.ClarifyRow {
	if h.currentRow == nil || len(h.clarifyPending) == 0 {
		return nil
	}
	now := h.now()
	var newest int64
	for id, at := range h.clarifyPending {
		if now.Sub(at) < h.cfg.ClarifyTimeout && id > newest {
			newest = id
		}
	}
	if newest == 0 {
		return nil
	}
	msgs, err := h.db.ListClarifyMessages(h.currentRow.ID)
	if err != nil {
		return nil
	}
	for i := range msgs {
		if msgs[i].ID == newest {
			return &msgs[i]
		}
	}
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
	// Ask Why / disputes hand the canonical explanation to the agent/LLM and broadcast the reply,
	// so they are only allowed once the target question has been revealed.
	qRow, err := h.db.GetQuestion(targetQID)
	if err != nil || qRow.RoomID != h.cfg.RoomID {
		h.mu.Unlock()
		return nil, ErrNotFound
	}
	if qRow.Status != "revealed" {
		h.mu.Unlock()
		return nil, fmt.Errorf("%w: ask why is only available after the question is revealed", ErrInvalidState)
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
		h.clarifyPending[row.ID] = h.now()
	}
	h.dbCacheValid = false
	h.notifyWaitersLocked()
	h.notifyClarifyLocked(targetQID, userID)

	clarifyList, _ := h.db.ListClarifyMessages(targetQID)
	clarifyPayload, _ := json.Marshal(map[string]any{
		"question_id": targetQID,
		"messages":    clarifyList,
		"streaming":   h.clarifyBusyLocked(),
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
	h.emitUserActivity()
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
		senderName = "LOCKIN AI"
	}

	h.mu.Lock()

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

	if h.currentRow != nil && targetQID == h.currentRow.ID {
		h.resolveClarifyPendingLocked()
	}
	h.dbCacheValid = false
	h.maybeAdvanceAfterRevealLocked()

	streaming := false
	if h.currentRow != nil && targetQID == h.currentRow.ID {
		streaming = h.clarifyBusyLocked()
	}
	clarifyList, _ := h.db.ListClarifyMessages(targetQID)
	clarifyPayload, _ := json.Marshal(map[string]any{
		"question_id": targetQID,
		"messages":    clarifyList,
		"streaming":   streaming,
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
	if remaining != nil && (*remaining < 1 || *remaining > maxDirectiveRemaining) {
		return nil, fmt.Errorf("%w: directive remaining must be 1..%d (omit to pin)", ErrBadInput, maxDirectiveRemaining)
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
	h.emitUserActivity()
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
	h.emitUserActivity()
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
	h.AgentSeen()
	return h.PushQuestionFromChunks(rawBody, nil)
}

// PushQuestionFromChunks is PushQuestion for a question generated from uploaded sources: it also
// records chunkIDs (the passages in the generation prompt) so the reveal can say what the
// question was based on. Agent/MCP pushes use PushQuestion and carry no chunks.
func (h *Hub) PushQuestionFromChunks(rawBody []byte, chunkIDs []int64) (*PushResult, error) {
	h.mu.Lock()
	if h.room.Setup {
		h.mu.Unlock()
		return nil, ErrRoomInSetup
	}
	if verr := h.disallowedTypeErrLocked(rawBody); verr != nil {
		h.mu.Unlock()
		return nil, verr
	}
	if h.room.TimerSec > 0 {
		rawBody = overrideTimerSec(rawBody, h.room.TimerSec)
	}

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
		SourceChunkIDs: chunkIDs,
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

// disallowedTypeErrLocked rejects a pushed question whose type the host switched off. Unknown
// types fall through to normal validation, which reports the full list of supported types.
func (h *Hub) disallowedTypeErrLocked(raw []byte) *ValidationRejectedError {
	var probe struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &probe) != nil {
		return nil
	}
	// Normalize exactly as the validator does, so "Short_Answer" or " numeric " cannot slip past.
	probe.Type = strings.ToLower(strings.TrimSpace(probe.Type))
	if !slices.Contains(question.AllTypes, probe.Type) {
		return nil
	}
	if question.TypeAllowed(h.room.QuestionTypes, probe.Type) {
		return nil
	}
	return &ValidationRejectedError{Errors: []question.ValidationError{{
		Field: "type",
		Code:  "type_not_allowed",
		Message: fmt.Sprintf("question type %q is disabled in this room; allowed types: %s",
			probe.Type, strings.Join(question.EffectiveTypes(h.room.QuestionTypes), ", ")),
	}}}
}

// overrideTimerSec forces timer_sec on a raw question object (the host fixed the time per
// question). Unparseable bodies are returned unchanged so validation reports the real error.
func overrideTimerSec(raw []byte, sec int) []byte {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return raw
	}
	m["timer_sec"] = json.RawMessage(strconv.Itoa(sec))
	out, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return out
}

// ImportPack validates and inserts a batch of question payloads into the room buffer,
// activating the first valid question if the room is currently WAITING_FOR_Q.
func (h *Hub) ImportPack(questions []json.RawMessage) (imported int, errs []string, err error) {
	if len(questions) == 0 {
		return 0, nil, nil
	}

	h.mu.Lock()
	dedupRows, err := h.db.ListRecentDedupInfo(h.cfg.RoomID, 50)
	if err != nil {
		h.mu.Unlock()
		return 0, nil, err
	}
	recent := make([]question.DedupRecord, 0, len(dedupRows))
	for _, r := range dedupRows {
		recent = append(recent, question.DedupRecord{Title: r.Title, Signature: r.DedupSignature})
	}

	for i, raw := range questions {
		norm, verrs := question.ValidateAndNormalize(raw, recent, h.rng)
		if len(verrs) > 0 {
			errs = append(errs, fmt.Sprintf("question[%d]: %s", i, verrs[0].Error()))
			continue
		}
		qID, insertErr := h.db.InsertQuestion(&db.QuestionInput{
			RoomID:         h.cfg.RoomID,
			Status:         "buffered",
			SkillKey:       norm.Skill,
			Difficulty:     norm.Difficulty,
			QType:          norm.QType,
			Title:          norm.Title,
			PayloadJSON:    string(norm.CanonicalJSON),
			DedupSignature: norm.DedupSignature,
		})
		if insertErr != nil {
			h.mu.Unlock()
			return imported, errs, insertErr
		}
		recent = append(recent, question.DedupRecord{Title: norm.Title, Signature: norm.DedupSignature})
		imported++

		if h.room.State == StateWaitingForQ && !h.room.Setup {
			popped, popErr := h.db.PopNextBufferedQuestion(h.cfg.RoomID)
			if popErr == nil && popped != nil && popped.ID == qID {
				h.activateQuestionInMemoryLocked(popped, norm.Payload)
			} else if popErr == nil && popped != nil {
				var pPay question.QuestionPayload
				if json.Unmarshal([]byte(popped.PayloadJSON), &pPay) == nil {
					h.activateQuestionInMemoryLocked(popped, &pPay)
				}
			}
		}
	}

	if imported > 0 {
		h.dbCacheValid = false
		h.notifyWaitersLocked()
	}
	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()

	deliverSSE(msgs)
	return imported, errs, nil
}

// NotifySourceAdded queues an enabled, host-approved library source notification for /wait.
func (h *Hub) NotifySourceAdded(src db.SourceRow) {
	if !src.Approved || !src.Enabled {
		return
	}
	if src.RoomID != "" && src.RoomID != h.cfg.RoomID {
		return
	}

	h.mu.Lock()
	alreadyQueued := false
	for _, existing := range h.pendingSources {
		if existing.ID == src.ID {
			alreadyQueued = true
			break
		}
	}
	if !alreadyQueued {
		h.pendingSources = append(h.pendingSources, src)
	}
	h.dbCacheValid = false
	h.notifyWaitersLocked()
	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()

	deliverSSE(msgs)
}

// RegradeQuestion applies an audited payload revision to qID, reloads active memory if current,
// retroactively recalculates scores and mastery for deterministic question types, and appends a
// system note to the question's clarify thread.
func (h *Hub) RegradeQuestion(qID int64, rawPatched []byte, reason, approvedBy string) (*db.QuestionRevisionRow, error) {
	if qID <= 0 {
		return nil, fmt.Errorf("%w: question_id is required", ErrBadInput)
	}
	cleanReason := strings.TrimSpace(reason)
	if cleanReason == "" {
		return nil, fmt.Errorf("%w: reason is required", ErrBadInput)
	}
	cleanApprovedBy := strings.TrimSpace(approvedBy)
	if cleanApprovedBy == "" {
		cleanApprovedBy = "agent"
	}

	norm, verrs := question.ValidateRegradePayload(rawPatched)
	if len(verrs) > 0 {
		return nil, &ValidationRejectedError{Errors: verrs}
	}

	h.mu.Lock()
	existingRow, err := h.db.GetQuestion(qID)
	if err != nil || existingRow.RoomID != h.cfg.RoomID {
		h.mu.Unlock()
		return nil, ErrNotFound
	}
	h.touchAgentHeartbeatLocked()

	rev, err := h.db.ApplyQuestionRevision(
		qID,
		string(norm.CanonicalJSON),
		norm.Title,
		norm.Skill,
		norm.Difficulty,
		norm.DedupSignature,
		cleanReason,
		cleanApprovedBy,
	)
	if err != nil {
		h.mu.Unlock()
		return nil, err
	}

	updatedRow, err := h.db.GetQuestion(qID)
	if err != nil {
		h.mu.Unlock()
		return nil, err
	}
	if h.currentRow != nil && h.currentRow.ID == qID {
		h.currentRow = updatedRow
		h.currentPay = norm.Payload
	}

	if updatedRow.Status == "revealed" {
		if err := h.applyRegradeScoresLocked(existingRow, updatedRow, norm.QType, norm.Payload); err != nil {
			h.mu.Unlock()
			return nil, err
		}
	}

	_, _ = h.db.InsertClarifyMessage(&db.ClarifyInput{
		QuestionID: qID,
		SenderType: "system",
		SenderName: "SYSTEM",
		Content:    "Question regraded: " + cleanReason,
	})

	h.dbCacheValid = false
	h.notifyWaitersLocked()

	var dispatches []sseDispatch
	if h.currentRow != nil && h.currentRow.ID == qID && updatedRow.Status == "revealed" {
		clarifyList, _ := h.db.ListClarifyMessages(qID)
		clarifyPayload, _ := json.Marshal(map[string]any{
			"question_id": qID,
			"messages":    clarifyList,
			"streaming":   h.clarifyBusyLocked(),
		})
		for client := range h.sseSubs {
			dispatches = append(dispatches, sseDispatch{
				client: client,
				msg:    SSEMessage{Event: "clarify", Data: clarifyPayload},
			})
		}
	}
	dispatches = append(dispatches, h.buildPerClientStateLocked()...)
	h.mu.Unlock()

	deliverSSE(dispatches)
	return rev, nil
}

// applyRegradeScoresLocked re-scores a revealed question after a payload revision and makes
// mastery and the Leitner schedule reflect the corrected scores instead of stacking a second
// attempt on top of the original one:
//   - Mastery is rebuilt from the stored submission scores, so the regraded attempt replaces the
//     original (attempts/streaks are not double-counted) and a skill change moves the attempt
//     from the old skill to the new one (short_answer included).
//   - Leitner promotion is never re-run; only a flip of the aggregate result is applied. A newly
//     introduced miss resets the item to box 1; if a missed first-time question is now
//     all-correct, the box-1 enrollment its own reveal created is removed (unless a later replay
//     has touched it since).
func (h *Hub) applyRegradeScoresLocked(oldRow, row *db.QuestionRow, qType string, pay *question.QuestionPayload) error {
	subs, err := h.db.ListSubmissionsForQuestion(row.ID)
	if err != nil {
		return err
	}
	wasAllCorrect := aggregateAllCorrect(subs)
	regraded := false
	switch qType {
	case "single", "multiple", "numeric", "ordering":
		for i, sub := range subs {
			score, feedback, gErr := question.Grade(pay, []byte(sub.AnswerJSON))
			if gErr != nil {
				continue
			}
			if err := h.db.UpdateSubmissionGrade(row.ID, sub.UserID, score, feedback); err != nil {
				return err
			}
			sc := score
			subs[i].Score = &sc
			regraded = true
		}
	}

	skillChanged := oldRow.SkillKey != row.SkillKey
	if regraded || skillChanged {
		seen := make(map[string]bool, len(subs))
		for _, sub := range subs {
			if sub.Score == nil || seen[sub.UserID] {
				continue
			}
			seen[sub.UserID] = true
			if err := h.db.RebuildUserSkillMastery(sub.UserID, h.cfg.RoomID, row.SkillKey); err != nil {
				return err
			}
			if skillChanged {
				if err := h.db.RebuildUserSkillMastery(sub.UserID, h.cfg.RoomID, oldRow.SkillKey); err != nil {
					return err
				}
			}
		}
	}

	if regraded {
		newScores := make(map[string]float64, len(subs))
		for _, sub := range subs {
			if sub.Score != nil {
				newScores[sub.UserID] = *sub.Score
			}
		}
		h.withdrawRegradedNotesLocked(row.ID, newScores)
	}
	if !regraded {
		return nil
	}
	seq := int64(0)
	if row.SeqNum != nil {
		seq = *row.SeqNum
	}
	switch nowAllCorrect := aggregateAllCorrect(subs); {
	case wasAllCorrect && !nowAllCorrect:
		h.updateReviewScheduleLocked(row.ID, seq, row.IsSpacedReplay, row.SourceQuestionID, 0)
	case !wasAllCorrect && nowAllCorrect && !row.IsSpacedReplay:
		_ = h.db.ClearFreshReviewEnrollment(h.cfg.RoomID, row.ID, seq)
	}
	return nil
}

// aggregateAllCorrect reports whether every scored submission is fully correct (vacuously true
// when nothing is scored).
func aggregateAllCorrect(subs []db.SubmissionRow) bool {
	for _, sub := range subs {
		if sub.Score != nil && *sub.Score < 1.0 {
			return false
		}
	}
	return true
}

// AgentSeen records a sign of life from an external coding agent. The built-in engine shares some of
// the agent's calls and must not count as one, or a room would look online after its LLM stopped.
func (h *Hub) AgentSeen() {
	h.mu.Lock()
	h.touchAgentHeartbeatLocked()
	h.mu.Unlock()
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
// 1. clarify_request -> 2. grade_request -> 3. source_added -> 4. directives_changed -> 5. need_question (buffer < 2) -> noop.
func (h *Hub) Wait(ctx context.Context, timeout time.Duration) (*WaitResult, error) {
	return h.waitInternal(ctx, timeout, true, true, true)
}

// WaitForEngineWork polls room work for the built-in LLM engine without claiming an external
// coding-agent heartbeat. Asking for work does not mark the engine online: its LLM may be down, see
// SetBrainEngineOnline. When includeClarifyAndGrade is false (e.g. hybrid mode), clarify_request
// and grade_request are left for the external agent.
func (h *Hub) WaitForEngineWork(ctx context.Context, timeout time.Duration, includeClarifyAndGrade bool) (*WaitResult, error) {
	return h.waitInternal(ctx, timeout, false, includeClarifyAndGrade, false)
}

func (h *Hub) waitInternal(
	ctx context.Context,
	timeout time.Duration,
	isExternalAgent bool,
	includeClarifyAndGrade bool,
	includeSources bool,
) (*WaitResult, error) {
	if timeout <= 0 {
		timeout = 55 * time.Second
	}
	if timeout > 60*time.Second {
		timeout = 60 * time.Second
	}
	deadline := h.now().Add(timeout)

	for {
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			return nil, context.Canceled
		}
		// Never dequeue work for a caller that has already gone away.
		if err := ctx.Err(); err != nil {
			h.mu.Unlock()
			return nil, err
		}

		var becameOnline bool
		if isExternalAgent {
			wasEffective := h.effectiveBrainOnlineLocked()
			h.touchAgentHeartbeatLocked()
			becameOnline = !wasEffective && h.effectiveBrainOnlineLocked()
		}

		res, ready := h.checkPendingWaitWorkFilteredLocked(includeClarifyAndGrade, includeSources)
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
			if res2, ready2 := h.checkPendingWaitWorkFilteredLocked(includeClarifyAndGrade, includeSources); ready2 {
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
			res, ready := h.checkPendingWaitWorkFilteredLocked(includeClarifyAndGrade, includeSources)
			if !ready {
				res = h.makeNoopWaitLocked()
			}
			h.mu.Unlock()
			return res, nil
		}
	}
}

// RequeueUndelivered returns the source consumed by a source_added result to the head
// of the queue. Call it when the /wait response could not be delivered to the agent.
func (h *Hub) RequeueUndelivered(res *WaitResult) {
	if res == nil || res.dequeuedSource == nil {
		return
	}
	src := *res.dequeuedSource
	h.mu.Lock()
	defer h.mu.Unlock()
	if slices.ContainsFunc(h.pendingSources, func(p db.SourceRow) bool { return p.ID == src.ID }) {
		return
	}
	h.pendingSources = append([]db.SourceRow{src}, h.pendingSources...)
	h.notifyWaitersLocked()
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
	return h.checkPendingWaitWorkFilteredLocked(true, true)
}

func (h *Hub) checkPendingWaitWorkFilteredLocked(includeClarifyAndGrade, includeSources bool) (*WaitResult, bool) {
	buf, _ := h.db.CountBufferedQuestions(h.cfg.RoomID)
	masteryRows, _ := h.db.ListRoomMastery(h.cfg.RoomID)

	if includeClarifyAndGrade {
		// Priority 1: Pending Ask Why / Dispute message.
		pending, err := h.db.GetLatestPendingClarify(h.cfg.RoomID)
		if err == nil && pending == nil {
			pending = h.unansweredClarifyLocked()
		}
		if err == nil && pending != nil {
			if h.currentRow != nil && pending.QuestionID == h.currentRow.ID && pending.ID > h.clarifyDispatchedID {
				h.clarifyDispatchedID = pending.ID
			}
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
					AskerID:        derefStr(pending.UserID),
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

		// Priority 2: Short-answer question awaiting rubric grading.
		if h.room.State == StateGrading && h.currentRow != nil && h.currentPay != nil {
			subs, _ := h.db.ListSubmissionsForQuestion(h.currentRow.ID)
			items := make([]GradeSubmissionItem, 0, len(subs))
			for _, s := range subs {
				if s.Score != nil {
					continue
				}
				var ans question.AnswerSubmission
				_ = json.Unmarshal([]byte(s.AnswerJSON), &ans)
				if strings.TrimSpace(ans.Text) == "" {
					continue
				}
				items = append(items, GradeSubmissionItem{
					UserID:        s.UserID,
					DisplayName:   s.DisplayName,
					WrappedAnswer: agent.WrapUntrusted("answer:"+s.DisplayName, ans.Text),
				})
			}
			if len(items) > 0 {
				return &WaitResult{
					Event:       "grade_request",
					QuestionID:  h.currentRow.ID,
					BufferCount: buf,
					RoomState:   h.room.State,
					GradeRequest: &GradeWaitContext{
						QuestionTitle:  h.currentPay.Title,
						QuestionPrompt: h.currentPay.Prompt,
						SampleAnswer:   h.currentPay.SampleAnswer,
						Rubric:         slices.Clone(h.currentPay.Rubric),
						Submissions:    items,
					},
				}, true
			}
		}
	}

	// Priority 3: Approved uploaded library sources (FIFO).
	if includeSources && len(h.pendingSources) > 0 {
		src := h.pendingSources[0]
		h.pendingSources = h.pendingSources[1:]
		uploadedBy := src.UploadedByName
		if uploadedBy == "" && src.UploadedBy != nil {
			uploadedBy = *src.UploadedBy
		}
		textURL, rawURL := h.sourceDownloadURLs(src.ID)
		return &WaitResult{
			Event:          "source_added",
			BufferCount:    buf,
			RoomState:      h.room.State,
			dequeuedSource: &src,
			SourceAdded: &SourceWaitContext{
				SourceID:        src.ID,
				Filename:        wrapUntrustedField("source_filename", src.Filename),
				Tag:             wrapUntrustedField("source_tag", src.Tag),
				UploadedBy:      wrapUntrustedField("source_uploaded_by", uploadedBy),
				DownloadTextURL: textURL,
				DownloadRawURL:  rawURL,
			},
		}, true
	}

	// Nothing below is generation work: during setup the host has not started the room, so
	// directive edits stay pending (they ride along on the first need_question after START).
	if h.room.Setup {
		return nil, false
	}
	settings := QuestionSettingsOf(*h.room)

	// Priority 4: Debounced directive change & buffer flush.
	if h.dirChanged {
		h.dirChanged = false
		return &WaitResult{
			QuestionSettings: &settings,
			Event:            "directives_changed",
			BufferCount:      buf,
			RoomState:        h.room.State,
			Directives:       h.wrappedDirectivesLocked(),
			Mastery:          masteryRows,
			RecentTitles:     h.recentTitlesLocked(10),
		}, true
	}

	// Priority 5: Low question buffer (< 2); not while PAUSED (nobody is active to answer).
	if buf < 2 && h.room.State != StatePaused {
		rec := h.selectTargetLocked(masteryRows)
		skill, diff := h.suggestionFromLocked(rec)
		diff = question.ClampDifficulty(settings.Difficulty, diff)
		return &WaitResult{
			LearnerProfile:   h.learnerProfileLocked(rec, masteryRows),
			QuestionSettings: &settings,
			Event:            "need_question",
			BufferCount:      buf,
			RoomState:        h.room.State,
			Directives:       h.wrappedDirectivesLocked(),
			Mastery:          masteryRows,
			RecentTitles:     h.recentTitlesLocked(10),
			SuggestedSkill:   skill,
			SuggestedDiff:    diff,
		}, true
	}

	return nil, false
}

// wrapUntrustedField frames a non-empty user-supplied string for agents; empty stays empty.
func wrapUntrustedField(label, v string) string {
	if v == "" {
		return ""
	}
	return agent.WrapUntrusted(label, v)
}

// sourceDownloadURLs returns server-root-relative URLs for the extracted Markdown
// (?format=text) and raw uploaded file of sourceID in this room.
func (h *Hub) sourceDownloadURLs(sourceID string) (textURL, rawURL string) {
	rawURL = "/api/r/" + url.PathEscape(h.cfg.RoomID) + "/sources/" + url.PathEscape(sourceID)
	return rawURL + "?format=text", rawURL
}

func (h *Hub) activeUserIDsLocked() []string {
	ids := make([]string, 0, len(h.players))
	for _, pr := range h.players {
		if !h.isEffectivelyIdleLocked(pr) {
			ids = append(ids, pr.userID)
		}
	}
	sort.Strings(ids)
	return ids
}

// selectTargetLocked applies the room's targeting policy. shared_then_rotate also sees each
// learner's active misconception counts and rotates on the number of questions generated so far
// (not on revealed turns) so back-to-back generations for the buffer aim at different players.
func (h *Hub) selectTargetLocked(masteryRows []db.MasteryRow, avoid ...string) mastery.TargetRecommendation {
	skills, _ := h.db.ListRoomSkills(h.cfg.RoomID)
	active := h.activeUserIDsLocked()
	opts := mastery.Options{Avoid: avoid}
	opts.RecentSkills, _ = h.db.RecentQuestionSkills(h.cfg.RoomID, mastery.MaxSkillRest)
	opts.AskedCounts, _ = h.db.CountQuestionsBySkill(h.cfg.RoomID)
	opts.FileAskedCounts, _ = h.db.CountQuestionsByFile(h.cfg.RoomID)
	opts.FreshPassages, _ = h.db.FreshPassagesBySkill(h.cfg.RoomID)
	opts.Answers, _ = h.db.RecentAnswers(h.cfg.RoomID, 60)
	turn := h.turnCounter
	if strings.TrimSpace(h.room.TargetPolicy) == mastery.PolicySharedThenRotate {
		opts.ActiveNotes, _ = h.db.CountActiveMisconceptions(h.cfg.RoomID)
		if n, err := h.db.CountGeneratedQuestions(h.cfg.RoomID); err == nil {
			turn = n
		}
	}
	return mastery.SelectTargetWith(h.room.TargetPolicy, active, skills, masteryRows, turn, opts)
}

// learnerProfileLocked builds the weakness profile for rec; a lookup failure degrades to an
// empty profile rather than blocking question generation.
func (h *Hub) learnerProfileLocked(rec mastery.TargetRecommendation, masteryRows []db.MasteryRow) *profile.LearnerProfile {
	names := make(map[string]string, len(h.players))
	for id, pr := range h.players {
		names[id] = pr.displayName
	}
	prof, err := profile.Build(h.db, h.cfg.RoomID, rec, h.activeUserIDsLocked(), names, masteryRows)
	if err != nil || prof == nil {
		return &profile.LearnerProfile{SkillKey: rec.SkillKey, SkillName: rec.DisplayName, Kind: profile.KindGroup, Reason: rec.Reason}
	}
	return prof
}

func (h *Hub) suggestionFromLocked(rec mastery.TargetRecommendation) (string, int) {
	diff := rec.Difficulty
	if diff < 1 || diff > 5 {
		diff = 2
	}
	skill := rec.SkillKey
	if skill == "" {
		skill = "general"
	}
	return skill, diff
}

// GetAgentState returns the compact, untrusted-data-wrapped room snapshot for GET /state.
func (h *Hub) GetAgentState() AgentStateSnapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.touchAgentHeartbeatLocked()

	buf, _ := h.db.CountBufferedQuestions(h.cfg.RoomID)
	curSeq, _ := h.db.MaxQuestionSeq(h.cfg.RoomID)
	due, _ := h.db.CountDueReviews(h.cfg.RoomID, curSeq)
	masteryRows, _ := h.db.ListRoomMastery(h.cfg.RoomID)
	skills, _ := h.db.ListRoomSkills(h.cfg.RoomID)
	sources := h.approvedSourcesLocked()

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
		RoomID:           h.cfg.RoomID,
		Title:            h.room.Title,
		BrainMode:        h.room.BrainMode,
		TargetPolicy:     h.room.TargetPolicy,
		State:            h.room.State,
		Setup:            h.room.Setup,
		QuestionSettings: QuestionSettingsOf(*h.room),
		BufferCount:      buf,
		SpacedRepDue:     due,
		Question:         brief,
		Players:          h.buildPlayersLocked(),
		Mastery:          masteryRows,
		Skills:           skills,
		Directives:       h.wrappedDirectivesLocked(),
		RecentTitles:     h.recentTitlesLocked(12),
		Sources:          sources,
	}
}

// approvedSourcesLocked lists host-approved, enabled library sources for GET /state.
func (h *Hub) approvedSourcesLocked() []AgentSourceBrief {
	rows, _ := h.db.ListRoomSources(h.cfg.RoomID)
	out := make([]AgentSourceBrief, 0, len(rows))
	for _, src := range rows {
		if !src.Approved || !src.Enabled {
			continue
		}
		textURL, rawURL := h.sourceDownloadURLs(src.ID)
		out = append(out, AgentSourceBrief{
			ID:              src.ID,
			Filename:        wrapUntrustedField("source_filename", src.Filename),
			Tag:             wrapUntrustedField("source_tag", src.Tag),
			DownloadTextURL: textURL,
			DownloadRawURL:  rawURL,
		})
	}
	return out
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
	revs, _ := h.db.ListQuestionRevisions(qID)

	var myScore *float64
	var mySub *SubmissionView
	views := make([]SubmissionView, 0, len(subs))
	for _, s := range subs {
		v := submissionRowToView(s)
		if userID != "" && s.UserID == userID {
			mine := v
			mySub = &mine
			if s.Score != nil {
				sc := *s.Score
				myScore = &sc
			}
		}
		views = append(views, v)
	}

	dto := pay.ToRevealedDTO(row.ID, seq, row.IsSpacedReplay)
	dto.SkillDisplay, _ = h.db.SkillDisplayName(h.cfg.RoomID, pay.Skill)
	dto.BasedOn = h.basedOn(qID)
	return &HistoryDetail{
		Question:     dto,
		Clarify:      clarify,
		MyScore:      myScore,
		MySubmission: mySub,
		Submissions:  views,
		Revisions:    revs,
	}, nil
}

// currentSkillNameLocked is the room's display name for the live question's skill. State is built
// for every event, so the name is looked up once per question.
func (h *Hub) currentSkillNameLocked() string {
	if h.skillNameFor != h.currentRow.ID {
		h.skillNameFor = h.currentRow.ID
		h.skillName, _ = h.db.SkillDisplayName(h.cfg.RoomID, h.currentPay.Skill)
	}
	return h.skillName
}

// maxBasedOn caps the "Based on" passages shown with a revealed question.
const maxBasedOn = 3

// basedOn lists the source passages a question was generated from. Call it only for revealed
// questions: it is the one place the links are exposed, so nothing leaks before the reveal.
func (h *Hub) basedOn(qID int64) []question.BasedOnRef {
	refs, err := h.db.QuestionBasedOn(qID, maxBasedOn)
	if err != nil || len(refs) == 0 {
		return nil
	}
	out := make([]question.BasedOnRef, len(refs))
	for i, r := range refs {
		out[i] = question.BasedOnRef{SourceName: r.SourceName, Heading: r.Heading, Page: r.Page}
	}
	return out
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
			Cancelled:      payloadCancelled(entry.Question.PayloadJSON),
		})
	}

	h.cachedRevQID = revQID
	h.cachedRevSubs = nil
	h.cachedRevSubsMap = nil
	h.cachedRevClarify = nil
	h.cachedRevBasedOn = nil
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
		h.cachedRevBasedOn = h.basedOn(revQID)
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
		TargetPolicy:       h.room.TargetPolicy,
		AllowGuests:        h.room.AllowGuests,
		AllowGuestUploads:  h.room.AllowGuestUploads,
		OwnerOnlyDownloads: h.room.OwnerOnlyDownloads,
		State:              h.room.State,
		Setup:              h.room.Setup,
		QuestionSettings:   QuestionSettingsOf(*h.room),
		TimerRemaining:     timerRem,
		BufferCount:        h.cachedBufCount,
		SpacedRepDue:       h.cachedDueReviews,
		BrainOnline:        h.effectiveBrainOnlineLocked(),
		LastAgentHeartbeat: lastHB,
		ClarifyStreaming:   h.clarifyBusyLocked(),
		Players:            h.buildPlayersWithScoresLocked(h.cachedScores),
		Directives:         h.cachedDirectives,
		History:            histPreview,
	}

	if h.room.State == StateWaitingForQ {
		st.BrainStep = h.brainStep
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
			revDTO := h.currentPay.ToRevealedDTO(h.currentRow.ID, seq, h.currentRow.IsSpacedReplay)
			revDTO.SkillDisplay = h.currentSkillNameLocked()
			revDTO.BasedOn = h.cachedRevBasedOn
			sb.base.Question = revDTO
			sb.base.Submissions = h.cachedRevSubs
			sb.revealedSubsMap = h.cachedRevSubsMap
			sb.base.Clarify = h.cachedRevClarify
			if h.currentPay.Type == "short_answer" {
				for _, sv := range h.cachedRevSubs {
					if sv.Score == nil {
						sb.base.SelfGradeRequired = true
						break
					}
				}
			}
		} else {
			pubDTO := h.currentPay.ToPublicDTO(h.currentRow.ID, seq, h.currentRow.IsSpacedReplay)
			pubDTO.SkillDisplay = h.currentSkillNameLocked()
			sb.base.Question = pubDTO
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
		st.WeakRev = h.notesRev[userID]
		if pr, ok := h.players[userID]; ok {
			st.Me = &UserView{ID: pr.userID, DisplayName: pr.displayName, Role: pr.role}
			st.IsHost, st.CanUpload, st.CanSteer = h.capabilitiesLocked(pr)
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
					Order:       slices.Clone(pr.sub.Order),
					IsLockedIn:  pr.isLockedIn,
				}
			}
		}
	}
	return st
}

// capabilitiesLocked mirrors the server's upload (handleUploadSource) and directive
// (guestMayPostUntrusted) gates for a member.
func (h *Hub) capabilitiesLocked(pr *playerRuntime) (isHost, canUpload, canSteer bool) {
	isHost = pr.role == "host"
	guestTrusted := h.room.AllowGuestUploads
	canUpload = isHost || guestTrusted || (pr.role != "guest" && !pr.guestUser)
	canSteer = pr.role != "guest" || guestTrusted
	return isHost, canUpload, canSteer
}

// buildPerClientStateLocked is called after every state change. With coalescing (default) it
// only marks the state dirty and returns nil; the flush builds and delivers all snapshots.
// With BroadcastInterval < 0 it returns the per-client snapshots for immediate delivery.
func (h *Hub) buildPerClientStateLocked() []sseDispatch {
	if len(h.sseSubs) == 0 {
		return nil
	}
	if h.cfg.BroadcastInterval >= 0 {
		h.scheduleStateBroadcastLocked()
		return nil
	}
	return h.buildAllClientStatesLocked()
}

// stateWireShared is PublicRoomState minus the per-user fields (shadowed to nil + omitempty),
// so the shared part can be marshaled once per flush.
type stateWireShared struct {
	PublicRoomState
	Me           *UserView       `json:"me,omitempty"`
	IsHost       *bool           `json:"is_host,omitempty"`
	CanUpload    *bool           `json:"can_upload,omitempty"`
	CanSteer     *bool           `json:"can_steer,omitempty"`
	MySubmission *SubmissionView `json:"my_submission,omitempty"`
	History      []HistoryItem   `json:"history,omitempty"`
	WeakRev      *int64          `json:"weak_rev,omitempty"` // personal: see stateWirePersonal
}

type stateWirePersonal struct {
	Me           *UserView       `json:"me,omitempty"`
	IsHost       bool            `json:"is_host"`
	CanUpload    bool            `json:"can_upload"`
	CanSteer     bool            `json:"can_steer"`
	MySubmission *SubmissionView `json:"my_submission,omitempty"`
	History      []HistoryItem   `json:"history"`
	WeakRev      int64           `json:"weak_rev"`
}

// buildAllClientStatesLocked marshals the shared snapshot once and splices a small per-user
// section (me, capabilities, my_submission, history scores) onto it for each subscriber. The result is
// byte-equivalent (modulo key order) to marshaling a personalized PublicRoomState.
func (h *Hub) buildAllClientStatesLocked() []sseDispatch {
	if len(h.sseSubs) == 0 {
		return nil
	}
	sb := h.buildSharedBaseLocked()
	shared, err := json.Marshal(stateWireShared{PublicRoomState: sb.base})
	if err != nil || len(shared) < 2 {
		return nil
	}
	shared = shared[:len(shared)-1] // drop closing '}'
	perUser := make(map[string][]byte)
	out := make([]sseDispatch, 0, len(h.sseSubs))
	for client := range h.sseSubs {
		data, ok := perUser[client.userID]
		if !ok {
			st := h.personalizeSharedStateLocked(sb, client.userID)
			personal, _ := json.Marshal(stateWirePersonal{Me: st.Me, IsHost: st.IsHost, CanUpload: st.CanUpload, CanSteer: st.CanSteer, MySubmission: st.MySubmission, History: st.History, WeakRev: st.WeakRev})
			data = make([]byte, 0, len(shared)+len(personal))
			data = append(data, shared...)
			data = append(data, ',')
			data = append(data, personal[1:]...)
			perUser[client.userID] = data
		}
		out = append(out, sseDispatch{client: client, msg: SSEMessage{Event: "state", Data: data}})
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
		Order:       slices.Clone(ans.Order),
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
				Cancelled:      payloadCancelled(entry.Question.PayloadJSON),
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
