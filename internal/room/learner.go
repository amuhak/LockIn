package room

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/mastery"
	"github.com/amuhak/lockin/internal/profile"
)

// ScoredObserver is told, off the hub's lock and in its own goroutine, that learners were
// scored on a question (at reveal, or by a late AI/agent/self grade). userIDs is nil when every
// submission on the question was scored. The built-in engine uses it to diagnose wrong answers;
// it must not assume the room is still in the same state.
type ScoredObserver func(roomID string, questionID int64, userIDs []string)

// SetScoredObserver installs (or, with nil, removes) the scored-answer observer.
func (h *Hub) SetScoredObserver(fn ScoredObserver) {
	h.mu.Lock()
	h.scoredObs = fn
	h.mu.Unlock()
}

// notifyScoredLocked calls the observer in a new goroutine so a slow or blocked observer can
// never delay the room.
func (h *Hub) notifyScoredLocked(qID int64, userIDs []string) {
	fn := h.scoredObs
	if fn == nil || h.closed {
		return
	}
	roomID := h.cfg.RoomID
	go fn(roomID, qID, userIDs)
}

// ClarifyObserver is told, in its own goroutine, that userID posted an Ask Why / dispute
// message on a revealed question. The engine uses it to re-run that learner's diagnosis once
// with the thread.
type ClarifyObserver func(roomID string, questionID int64, userID string)

// SetClarifyObserver installs (or, with nil, removes) the Ask Why observer.
func (h *Hub) SetClarifyObserver(fn ClarifyObserver) {
	h.mu.Lock()
	h.clarifyObs = fn
	h.mu.Unlock()
}

func (h *Hub) notifyClarifyLocked(qID int64, userID string) {
	fn := h.clarifyObs
	if fn == nil || h.closed {
		return
	}
	roomID := h.cfg.RoomID
	go fn(roomID, qID, userID)
}

// bumpNotesRevLocked advances weak_rev for the given users (every member when none are given).
func (h *Hub) bumpNotesRevLocked(userIDs ...string) {
	if len(userIDs) == 0 {
		for id := range h.players {
			h.notesRev[id]++
		}
		return
	}
	for _, id := range userIDs {
		h.notesRev[id]++
	}
}

// withdrawRegradedNotesLocked hides notes diagnosed from answers that a regrade made correct: a note
// about a mistake the learner no longer made would mislead the question writer.
func (h *Hub) withdrawRegradedNotesLocked(qID int64, scores map[string]float64) {
	var changed []string
	for uid, sc := range scores {
		if sc >= db.DiagnosisMaxScore {
			if err := h.db.WithdrawQuestionNotes(h.cfg.RoomID, uid, qID); err == nil {
				changed = append(changed, uid)
			}
		}
	}
	if len(changed) > 0 {
		h.bumpNotesRevLocked(changed...)
	}
}

// NotesChanged tells clients that the given users' weak-spot notes changed (a diagnosis
// landed), so those clients refetch their own. Safe to call from any goroutine.
func (h *Hub) NotesChanged(userIDs ...string) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.bumpNotesRevLocked(userIDs...)
	msgs := h.buildPerClientStateLocked()
	h.mu.Unlock()
	deliverSSE(msgs)
}

// WeakSpotNote is one misconception note as the learner who owns it sees it.
type WeakSpotNote struct {
	ID           int64  `json:"id"`
	Text         string `json:"text"`
	Status       string `json:"status"` // active | resolved
	CorrectSince int    `json:"correct_since"`
	NeedCorrect  int    `json:"need_correct"`
	CreatedAt    int64  `json:"created_at"`
	ResolvedAt   *int64 `json:"resolved_at,omitempty"`
}

// WeakSpotSkill groups a learner's notes for one skill with their mastery there.
type WeakSpotSkill struct {
	SkillKey    string         `json:"skill_key"`
	DisplayName string         `json:"display_name"`
	Mastery     float64        `json:"mastery"`
	Attempts    int            `json:"attempts"`
	Notes       []WeakSpotNote `json:"notes"`
}

// recentlyResolved is how long resolved notes stay visible in the weak-spots panel.
const recentlyResolved = 3 * 24 * time.Hour

// WeakSpots returns userID's own active (and recently resolved) notes grouped by skill,
// weakest skill first. Nobody else's notes are ever returned.
func (h *Hub) WeakSpots(userID string) ([]WeakSpotSkill, error) {
	notes, err := h.db.ListUserMisconceptions(h.cfg.RoomID, userID, recentlyResolved)
	if err != nil {
		return nil, err
	}
	skills, _ := h.db.ListRoomSkills(h.cfg.RoomID)
	display := make(map[string]string, len(skills))
	for _, s := range skills {
		display[s.SkillKey] = s.DisplayName
	}
	rows, _ := h.db.ListRoomMastery(h.cfg.RoomID)
	type ms struct {
		m  float64
		at int
	}
	mast := make(map[string]ms)
	for _, r := range rows {
		if r.UserID == userID {
			mast[r.SkillKey] = ms{r.Mastery, r.Attempts}
		}
	}

	out := []WeakSpotSkill{}
	idx := map[string]int{}
	for _, n := range notes {
		i, ok := idx[n.SkillKey]
		if !ok {
			name := display[n.SkillKey]
			if name == "" {
				name = n.SkillKey
			}
			st, has := mast[n.SkillKey]
			if !has {
				st = ms{m: 0.30}
			}
			out = append(out, WeakSpotSkill{SkillKey: n.SkillKey, DisplayName: name, Mastery: st.m, Attempts: st.at, Notes: []WeakSpotNote{}})
			i = len(out) - 1
			idx[n.SkillKey] = i
		}
		out[i].Notes = append(out[i].Notes, WeakSpotNote{
			ID: n.ID, Text: n.Text, Status: n.Status, CorrectSince: n.CorrectSince,
			NeedCorrect: db.NoteResolveAfterCorrect, CreatedAt: n.CreatedAt, ResolvedAt: n.ResolvedAt,
		})
	}
	// Skills with active notes first, then by mastery ascending.
	hasActive := func(s WeakSpotSkill) bool {
		for _, n := range s.Notes {
			if n.Status == db.NoteActive {
				return true
			}
		}
		return false
	}
	sort.SliceStable(out, func(i, j int) bool {
		ai, aj := hasActive(out[i]), hasActive(out[j])
		if ai != aj {
			return ai
		}
		return out[i].Mastery < out[j].Mastery
	})
	return out, nil
}

// TopicsCovered returns how many of the room's topics userID has answered a question on, and how
// many topics there are.
func (h *Hub) TopicsCovered(userID string) (covered, total int, err error) {
	skills, err := h.db.ListRoomSkills(h.cfg.RoomID)
	if err != nil {
		return 0, 0, err
	}
	rows, err := h.db.ListRoomMastery(h.cfg.RoomID)
	if err != nil {
		return 0, 0, err
	}
	answered := make(map[string]bool)
	for _, r := range rows {
		if r.UserID == userID && r.Attempts > 0 {
			answered[r.SkillKey] = true
		}
	}
	for _, s := range skills {
		if answered[s.SkillKey] {
			covered++
		}
	}
	return covered, len(skills), nil
}

// DismissWeakSpot dismisses note noteID on behalf of userID. Only the note's owner may; any
// other caller gets ErrNotFound so note IDs are not probeable.
func (h *Hub) DismissWeakSpot(userID string, noteID int64) error {
	if noteID <= 0 {
		return fmt.Errorf("%w: invalid note id", ErrBadInput)
	}
	if err := h.db.DismissMisconception(noteID, h.cfg.RoomID, userID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	h.NotesChanged(userID)
	return nil
}

// MisconceptionInput is a diagnosis written by a coding agent for one learner.
type MisconceptionInput struct {
	UserID     string `json:"user_id"`
	SkillKey   string `json:"skill_key"`
	Text       string `json:"text"`
	QuestionID int64  `json:"question_id,omitempty"`
}

// AddMisconception records an agent-written diagnosis under the same dedupe, dismissed-note and
// cap rules as the built-in diagnoser. The learner must be a member of this room. SkillKey
// defaults to the question's skill when QuestionID is given.
func (h *Hub) AddMisconception(in MisconceptionInput) (db.AddNoteResult, *db.MisconceptionRow, error) {
	uid := strings.TrimSpace(in.UserID)
	if uid == "" || strings.TrimSpace(in.Text) == "" {
		return "", nil, fmt.Errorf("%w: user_id and text are required", ErrBadInput)
	}
	if !h.HasPlayer(uid) {
		return "", nil, ErrNotFound
	}
	skill := strings.TrimSpace(in.SkillKey)
	if in.QuestionID > 0 {
		q, err := h.db.GetQuestion(in.QuestionID)
		if err != nil || q.RoomID != h.cfg.RoomID {
			return "", nil, ErrNotFound
		}
		if skill == "" {
			skill = q.SkillKey
		}
	}
	if skill == "" {
		return "", nil, fmt.Errorf("%w: skill_key (or a question_id with a skill) is required", ErrBadInput)
	}
	if len([]rune(skill)) > 120 {
		return "", nil, fmt.Errorf("%w: skill_key is too long", ErrBadInput)
	}
	row, res, err := h.db.AddMisconception(uid, h.cfg.RoomID, skill, in.Text, in.QuestionID)
	if err != nil {
		return "", nil, err
	}
	if res == db.NoteAdded || res == db.NoteDuplicate {
		h.NotesChanged(uid)
		return res, &row, nil
	}
	return res, nil, nil
}

// AgentProfile is the GET /profile response: the target and the learner profile behind it.
type AgentProfile struct {
	Target         mastery.TargetRecommendation `json:"target"`
	LearnerProfile *profile.LearnerProfile      `json:"learner_profile"`
}

// ProfileFor returns the learner profile a coding agent should write its next question from.
// With no arguments it is the room's next target (what need_question carries). userID and/or
// skillKey narrow it: a specific learner's weak spots, optionally on a specific skill (default:
// that learner's weakest skill under the room's policy).
func (h *Hub) ProfileFor(userID, skillKey string) (AgentProfile, error) {
	userID, skillKey = strings.TrimSpace(userID), strings.TrimSpace(skillKey)
	if userID == "" && skillKey == "" {
		rec, prof := h.NextTarget()
		return AgentProfile{Target: rec, LearnerProfile: prof}, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if userID != "" {
		if _, ok := h.players[userID]; !ok {
			return AgentProfile{}, ErrNotFound
		}
	}
	mRows, _ := h.db.ListRoomMastery(h.cfg.RoomID)
	rec := h.selectTargetLocked(mRows)
	if userID != "" {
		rec = mastery.TargetRecommendation{SkillKey: skillKey, TargetUserID: userID, Difficulty: 2, Reason: "requested learner"}
		if skillKey == "" {
			// That learner's weakest skill.
			best := -1.0
			for _, r := range mRows {
				if r.UserID == userID && (best < 0 || r.Mastery < best) {
					best, rec.SkillKey = r.Mastery, r.SkillKey
				}
			}
		}
		for _, r := range mRows {
			if r.UserID == userID && r.SkillKey == rec.SkillKey {
				rec.Difficulty = r.Difficulty
			}
		}
	} else {
		rec.SkillKey = skillKey
	}
	if skills, err := h.db.ListRoomSkills(h.cfg.RoomID); err == nil {
		for _, sk := range skills {
			if sk.SkillKey == rec.SkillKey {
				rec.DisplayName = sk.DisplayName
			}
		}
	}
	return AgentProfile{Target: rec, LearnerProfile: h.learnerProfileLocked(rec, mRows)}, nil
}

// PlayerNames maps member user IDs to display names.
func (h *Hub) PlayerNames() map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make(map[string]string, len(h.players))
	for id, pr := range h.players {
		out[id] = pr.displayName
	}
	return out
}
