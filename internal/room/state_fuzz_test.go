package room

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/question"
)

const (
	fuzzOpJoin uint8 = iota
	fuzzOpSubscribeSSE
	fuzzOpUnsubscribeSSE
	fuzzOpPresenceTrue
	fuzzOpPresenceFalse
	fuzzOpSaveDraft
	fuzzOpLockIn
	fuzzOpSubmitAndReveal
	fuzzOpVoteNext
	fuzzOpForceNext
	fuzzOpSpacedRepReplay
	fuzzOpPushQuestion
	fuzzOpPostClarify
	fuzzOpPostAgentReply
	fuzzOpDirective
	fuzzOpTick
)

func encodeFuzzOp(playerIdx int, op uint8) byte {
	return byte(((playerIdx & 0x03) << 4) | (int(op) & 0x0F))
}

func encodeFuzzOpAlt(playerIdx int, op uint8, alt byte) byte {
	return byte(((int(alt) & 0x03) << 6) | ((playerIdx & 0x03) << 4) | (int(op) & 0x0F))
}

// buildFuzzQuestion returns a deterministic, dedup-unique question JSON payload
// alternating across single, multiple, and numeric types with SECRET_STATE_CANARY
// embedded in explanation so any pre-reveal leak is immediately caught.
func buildFuzzQuestion(step, seq int) []byte {
	qTypeIdx := seq % 3
	// Use unique per-seq alphanumeric tokens so Jaccard dedup never rejects valid test questions.
	uniq := fmt.Sprintf("u%da u%db u%dc u%dd u%de u%df", seq, seq, seq, seq, seq, seq)
	title := fmt.Sprintf("Step%d_Q#%d %s", step, seq, uniq)

	switch qTypeIdx {
	case 0: // single
		q := map[string]any{
			"title":      title,
			"skill":      fmt.Sprintf("skill_%d", seq%4),
			"difficulty": (seq % 5) + 1,
			"type":       "single",
			"timer_sec":  15,
			"prompt":     fmt.Sprintf("Step%d_Q#%d single prompt evaluating %s under steady load.", step, seq, uniq),
			"options": []map[string]string{
				{"id": "A", "text": fmt.Sprintf("Primary invariant alpha %s", uniq)},
				{"id": "B", "text": fmt.Sprintf("Secondary candidate beta %s", uniq)},
				{"id": "C", "text": fmt.Sprintf("Tertiary candidate gamma %s", uniq)},
				{"id": "D", "text": fmt.Sprintf("Quaternary candidate delta %s", uniq)},
			},
			"correct":     []string{"A"},
			"explanation": fmt.Sprintf("SECRET_STATE_CANARY single explanation for %s.", uniq),
		}
		b, _ := json.Marshal(q)
		return b
	case 1: // multiple
		q := map[string]any{
			"title":      title,
			"skill":      fmt.Sprintf("skill_%d", seq%4),
			"difficulty": (seq % 5) + 1,
			"type":       "multiple",
			"timer_sec":  15,
			"prompt":     fmt.Sprintf("Step%d_Q#%d multiple prompt inspecting %s properties.", step, seq, uniq),
			"options": []map[string]string{
				{"id": "A", "text": fmt.Sprintf("Property one %s", uniq)},
				{"id": "B", "text": fmt.Sprintf("Property two %s", uniq)},
				{"id": "C", "text": fmt.Sprintf("Property three %s", uniq)},
				{"id": "D", "text": fmt.Sprintf("Property four %s", uniq)},
			},
			"correct":     []string{"A", "C"},
			"exact_count": 2,
			"explanation": fmt.Sprintf("SECRET_STATE_CANARY multiple explanation for %s.", uniq),
		}
		b, _ := json.Marshal(q)
		return b
	default: // numeric
		q := map[string]any{
			"title":      title,
			"skill":      fmt.Sprintf("skill_%d", seq%4),
			"difficulty": (seq % 5) + 1,
			"type":       "numeric",
			"timer_sec":  15,
			"prompt":     fmt.Sprintf("Step%d_Q#%d numeric flow %d compute 100 plus 48 for %s.", step, seq, seq*13+7, uniq),
			"answer": map[string]any{
				"value":           148,
				"accepted_values": []float64{148},
				"expr":            "100 + 48",
				"tolerance":       0.5,
				"unit":            "ms",
			},
			"explanation": fmt.Sprintf("SECRET_STATE_CANARY numeric explanation for %s.", uniq),
		}
		b, _ := json.Marshal(q)
		return b
	}
}

func buildAnswerForSnapshot(snap PublicRoomState, wrong bool) AnswerInput {
	switch q := snap.Question.(type) {
	case question.PublicQuestionDTO:
		switch q.Type {
		case "single":
			if wrong {
				return AnswerInput{Choice: "D", Selected: []string{"D"}}
			}
			return AnswerInput{Choice: "A", Selected: []string{"A"}}
		case "multiple":
			if wrong {
				return AnswerInput{Selected: []string{"B", "D"}}
			}
			return AnswerInput{Selected: []string{"A", "C"}}
		case "numeric":
			if wrong {
				return AnswerInput{Value: "999"}
			}
			return AnswerInput{Value: "148"}
		}
	case question.RevealedQuestionDTO:
		switch q.Type {
		case "single":
			return AnswerInput{Choice: "A", Selected: []string{"A"}}
		case "multiple":
			return AnswerInput{Selected: []string{"A", "C"}}
		case "numeric":
			return AnswerInput{Value: "148"}
		}
	}
	return AnswerInput{Choice: "A", Selected: []string{"A"}, Value: "148"}
}

func firstJoinedUID(pIDs [4]string) string {
	for _, id := range pIDs {
		if id != "" {
			return id
		}
	}
	return ""
}

func checkNoSecretLeak(t *testing.T, snap PublicRoomState, contextLabel string) {
	t.Helper()
	if snap.State == StateRevealed {
		return
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("%s: json.Marshal(snap) failed: %v", contextLabel, err)
	}
	s := string(raw)
	for _, forbidden := range []string{"SECRET_STATE_CANARY", "explanation", "accepted_values", "expr", "correct"} {
		if strings.Contains(s, forbidden) {
			t.Fatalf("%s: pre-reveal snapshot leaked %q in state %s: %s", contextLabel, forbidden, snap.State, s)
		}
	}
}

func checkRoomInvariants(t *testing.T, h *Hub, pIDs [4]string, step int, op uint8) {
	t.Helper()
	uid := firstJoinedUID(pIDs)
	snap := h.Snapshot(uid)

	// a) State MUST be one of WAITING_FOR_Q, ACTIVE, PAUSED, REVEALED.
	switch snap.State {
	case StateWaitingForQ, StateActive, StatePaused, StateRevealed:
	default:
		t.Fatalf("step %d (op=%d): invalid room state %q", step, op, snap.State)
	}

	// b) (State == WAITING_FOR_Q) MUST equal (Question == nil).
	if (snap.State == StateWaitingForQ) != (snap.Question == nil) {
		t.Fatalf("step %d (op=%d): state=%s but questionNil=%v", step, op, snap.State, snap.Question == nil)
	}

	// c) If TimerRemaining != nil, *TimerRemaining >= 0.
	if snap.TimerRemaining != nil && *snap.TimerRemaining < 0 {
		t.Fatalf("step %d (op=%d): negative TimerRemaining=%d", step, op, *snap.TimerRemaining)
	}

	// d) If State != REVEALED, JSON-marshaled snapshot MUST NEVER contain secret keys/canary.
	checkNoSecretLeak(t, snap, fmt.Sprintf("step %d (op=%d, uid=%s)", step, op, uid))
	if uid != "" {
		checkNoSecretLeak(t, h.Snapshot(""), fmt.Sprintf("step %d (op=%d, anon)", step, op))
	}

	// e) While State == PAUSED, onTick() MUST never decrement TimerRemaining if still PAUSED.
	if snap.State == StatePaused {
		if snap.TimerRemaining == nil {
			t.Fatalf("step %d (op=%d): PAUSED state has nil TimerRemaining", step, op)
		}
		timerBefore := *snap.TimerRemaining
		h.onTick()
		afterTick := h.Snapshot(uid)
		if afterTick.State == StatePaused {
			if afterTick.TimerRemaining == nil || *afterTick.TimerRemaining != timerBefore {
				t.Fatalf("step %d (op=%d): TimerRemaining mutated while PAUSED: before=%d after=%v",
					step, op, timerBefore, afterTick.TimerRemaining)
			}
		}
	}

	// f) While State == REVEALED && ClarifyStreaming == true, VoteOrAdvance(uid, false, false)
	// MUST NOT transition away from REVEALED.
	if snap.State == StateRevealed && snap.ClarifyStreaming && uid != "" {
		_ = h.VoteOrAdvance(uid, false, false)
		afterVote := h.Snapshot(uid)
		if afterVote.State != StateRevealed {
			t.Fatalf("step %d (op=%d): VoteOrAdvance(false,false) left REVEALED while ClarifyStreaming=true (got %s)",
				step, op, afterVote.State)
		}
	}
}

type fuzzExecState struct {
	joined     [4]bool
	pIDs       [4]string
	sseClients [4][]*SSEClient
	dirIDs     []int64
	qSeq       int
	simNow     time.Time
	clockMu    sync.Mutex // the hub's timer goroutines read simNow concurrently
}

func (st *fuzzExecState) now() time.Time {
	st.clockMu.Lock()
	defer st.clockMu.Unlock()
	return st.simNow
}

func (st *fuzzExecState) advance(d time.Duration) {
	st.clockMu.Lock()
	st.simNow = st.simNow.Add(d)
	st.clockMu.Unlock()
}

func executeFuzzStep(t *testing.T, h *Hub, st *fuzzExecState, step int, b byte) {
	t.Helper()
	op := b % 16
	pIdx := int((b >> 4) % 4)
	alt := (b >> 6) & 0x03
	uid := st.pIDs[pIdx]

	switch op {
	case fuzzOpJoin:
		if !st.joined[pIdx] {
			u, err := h.Join(fmt.Sprintf("Player%d", pIdx))
			if err != nil {
				t.Fatalf("step %d: Join(Player%d) unexpected error: %v", step, pIdx, err)
			}
			st.joined[pIdx] = true
			st.pIDs[pIdx] = u.ID
		}
	case fuzzOpSubscribeSSE:
		if len(st.sseClients[pIdx]) < 4 {
			c, _ := h.SubscribeSSE(uid)
			st.sseClients[pIdx] = append(st.sseClients[pIdx], c)
		}
	case fuzzOpUnsubscribeSSE:
		if n := len(st.sseClients[pIdx]); n > 0 {
			c := st.sseClients[pIdx][n-1]
			st.sseClients[pIdx] = st.sseClients[pIdx][:n-1]
			h.UnsubscribeSSE(c)
		}
	case fuzzOpPresenceTrue:
		if uid != "" {
			h.SetPresence(uid, true)
		}
	case fuzzOpPresenceFalse:
		if uid != "" {
			h.SetPresence(uid, false)
		}
	case fuzzOpSaveDraft:
		if uid != "" {
			snap := h.Snapshot(uid)
			ans := buildAnswerForSnapshot(snap, alt == 3)
			err := h.SaveDraft(uid, ans)
			if err != nil && !errors.Is(err, ErrInvalidState) && !errors.Is(err, ErrNotFound) {
				t.Fatalf("step %d: SaveDraft unexpected error: %v", step, err)
			}
		}
	case fuzzOpLockIn:
		if uid != "" {
			snap := h.Snapshot(uid)
			ans := buildAnswerForSnapshot(snap, alt == 3)
			err := h.LockIn(uid, ans)
			if err != nil && !errors.Is(err, ErrInvalidState) && !errors.Is(err, ErrNotFound) {
				t.Fatalf("step %d: LockIn unexpected error: %v", step, err)
			}
		}
	case fuzzOpSubmitAndReveal:
		if uid != "" {
			err := h.SubmitAndReveal(uid)
			if err != nil && !errors.Is(err, ErrInvalidState) {
				t.Fatalf("step %d: SubmitAndReveal unexpected error: %v", step, err)
			}
		}
	case fuzzOpVoteNext:
		if uid != "" {
			err := h.VoteOrAdvance(uid, false, false)
			if err != nil && !errors.Is(err, ErrInvalidState) && !errors.Is(err, ErrNotFound) {
				t.Fatalf("step %d: VoteOrAdvance(vote) unexpected error: %v", step, err)
			}
		}
	case fuzzOpForceNext:
		if uid != "" {
			err := h.VoteOrAdvance(uid, true, false)
			if err != nil && !errors.Is(err, ErrInvalidState) {
				t.Fatalf("step %d: VoteOrAdvance(force) unexpected error: %v", step, err)
			}
		}
	case fuzzOpSpacedRepReplay:
		if uid != "" {
			err := h.VoteOrAdvance(uid, true, true)
			if err != nil && !errors.Is(err, ErrNoSpacedRep) && !errors.Is(err, ErrInvalidState) {
				t.Fatalf("step %d: VoteOrAdvance(spacedRep) unexpected error: %v", step, err)
			}
		}
	case fuzzOpPushQuestion:
		st.qSeq++
		payload := buildFuzzQuestion(step, st.qSeq)
		if _, err := h.PushQuestion(payload); err != nil {
			t.Fatalf("step %d: PushQuestion(%d) unexpected error: %v", step, st.qSeq, err)
		}
	case fuzzOpPostClarify:
		if uid != "" {
			snap := h.Snapshot(uid)
			if snap.Question != nil {
				_, err := h.PostClarify(uid, 0, fmt.Sprintf("Clarify step %d", step), alt%2 == 0)
				if snap.State == StateRevealed && err != nil {
					t.Fatalf("step %d: PostClarify unexpected error: %v", step, err)
				}
				if snap.State != StateRevealed && !errors.Is(err, ErrInvalidState) {
					t.Fatalf("step %d: PostClarify in %s must be rejected with ErrInvalidState, got %v", step, snap.State, err)
				}
			}
		}
	case fuzzOpPostAgentReply:
		_, err := h.PostAgentReply(0, "LOCKIN AI", fmt.Sprintf("Agent reply at step %d", step))
		if err != nil && !errors.Is(err, ErrInvalidState) {
			t.Fatalf("step %d: PostAgentReply unexpected error: %v", step, err)
		}
	case fuzzOpDirective:
		if uid != "" {
			if len(st.dirIDs) > 0 && alt%2 == 1 {
				id := st.dirIDs[len(st.dirIDs)-1]
				st.dirIDs = st.dirIDs[:len(st.dirIDs)-1]
				err := h.DeleteDirective(uid, id)
				if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrRateLimited) {
					t.Fatalf("step %d: DeleteDirective unexpected error: %v", step, err)
				}
			} else {
				var rem *int
				if alt == 0 {
					v := 2
					rem = &v
				}
				row, err := h.AddDirective(uid, fmt.Sprintf("Focus step %d", step), rem)
				if err != nil {
					if !errors.Is(err, ErrRateLimited) && !errors.Is(err, ErrNotFound) {
						t.Fatalf("step %d: AddDirective unexpected error: %v", step, err)
					}
				} else {
					st.dirIDs = append(st.dirIDs, row.ID)
				}
			}
		}
	case fuzzOpTick:
		if alt == 3 {
			// Advance beyond BrainOfflineAfter (90s) to exercise brain offline decay.
			st.advance(95 * time.Second)
		} else {
			st.advance(time.Second)
		}
		h.onTick()
		if alt == 2 {
			wRes, err := h.Wait(context.Background(), time.Nanosecond)
			if err != nil {
				t.Fatalf("step %d: Wait unexpected error: %v", step, err)
			}
			if wRes == nil {
				t.Fatalf("step %d: Wait returned nil result", step)
			}
		}
	}
}

func FuzzRoomStateMachine(f *testing.F) {
	// Seed 1: Empty input
	f.Add([]byte{})

	// Seed 2: Full single-player lifecycle (single -> multiple -> numeric)
	f.Add([]byte{
		encodeFuzzOp(0, fuzzOpJoin),
		encodeFuzzOp(0, fuzzOpSubscribeSSE),
		encodeFuzzOp(0, fuzzOpPushQuestion),
		encodeFuzzOp(0, fuzzOpSaveDraft),
		encodeFuzzOp(0, fuzzOpLockIn),
		encodeFuzzOp(0, fuzzOpPushQuestion),
		encodeFuzzOp(0, fuzzOpVoteNext),
		encodeFuzzOp(0, fuzzOpSubmitAndReveal),
		encodeFuzzOp(0, fuzzOpForceNext),
	})

	// Seed 3: Multi-player smart idle & vote-next decay
	f.Add([]byte{
		encodeFuzzOp(0, fuzzOpJoin),
		encodeFuzzOp(1, fuzzOpJoin),
		encodeFuzzOp(2, fuzzOpJoin),
		encodeFuzzOp(0, fuzzOpSubscribeSSE),
		encodeFuzzOp(1, fuzzOpSubscribeSSE),
		encodeFuzzOp(2, fuzzOpSubscribeSSE),
		encodeFuzzOp(0, fuzzOpPushQuestion),
		encodeFuzzOp(0, fuzzOpPushQuestion),
		encodeFuzzOp(0, fuzzOpSaveDraft),
		encodeFuzzOp(0, fuzzOpPresenceFalse),
		encodeFuzzOp(1, fuzzOpLockIn),
		encodeFuzzOp(2, fuzzOpLockIn),
		encodeFuzzOp(0, fuzzOpLockIn),
		encodeFuzzOp(0, fuzzOpVoteNext),
		encodeFuzzOp(1, fuzzOpVoteNext),
		encodeFuzzOp(2, fuzzOpPresenceFalse),
	})

	// Seed 4: Pause/Resume via SSE disconnect/reconnect + timer countdown to 0
	seed4 := []byte{
		encodeFuzzOp(0, fuzzOpJoin),
		encodeFuzzOp(0, fuzzOpSubscribeSSE),
		encodeFuzzOp(0, fuzzOpPushQuestion),
		encodeFuzzOp(0, fuzzOpSaveDraft),
		encodeFuzzOp(0, fuzzOpUnsubscribeSSE),
		encodeFuzzOp(0, fuzzOpTick),
		encodeFuzzOp(0, fuzzOpTick),
		encodeFuzzOp(0, fuzzOpTick),
		encodeFuzzOp(0, fuzzOpSubscribeSSE),
	}
	for i := 0; i < 16; i++ {
		seed4 = append(seed4, encodeFuzzOp(0, fuzzOpTick))
	}
	f.Add(seed4)

	// Seed 5: Clarify streaming hold + VoteNext blocked + AgentReply unblocks
	f.Add([]byte{
		encodeFuzzOp(0, fuzzOpJoin),
		encodeFuzzOp(0, fuzzOpSubscribeSSE),
		encodeFuzzOp(0, fuzzOpPushQuestion),
		encodeFuzzOp(0, fuzzOpPushQuestion),
		encodeFuzzOp(0, fuzzOpSubmitAndReveal),
		encodeFuzzOp(0, fuzzOpPostClarify),
		encodeFuzzOp(0, fuzzOpVoteNext),
		encodeFuzzOp(0, fuzzOpTick),
		encodeFuzzOp(0, fuzzOpPostAgentReply),
	})

	// Seed 6: Directives add/delete + rate limit + Wait priority checks
	f.Add([]byte{
		encodeFuzzOp(0, fuzzOpJoin),
		encodeFuzzOp(0, fuzzOpSubscribeSSE),
		encodeFuzzOp(0, fuzzOpPushQuestion),
		encodeFuzzOp(0, fuzzOpPushQuestion),
		encodeFuzzOp(0, fuzzOpPushQuestion),
		encodeFuzzOpAlt(0, fuzzOpDirective, 0),
		encodeFuzzOpAlt(0, fuzzOpDirective, 0),
		encodeFuzzOpAlt(0, fuzzOpDirective, 2),
		encodeFuzzOpAlt(0, fuzzOpDirective, 2),
		encodeFuzzOpAlt(0, fuzzOpDirective, 0),
		encodeFuzzOpAlt(0, fuzzOpDirective, 0), // 6th triggers rate limit
		encodeFuzzOpAlt(0, fuzzOpDirective, 1), // delete
		encodeFuzzOpAlt(0, fuzzOpTick, 2),      // Wait
		encodeFuzzOpAlt(0, fuzzOpTick, 3),      // Brain offline decay
	})

	// Seed 7: Spaced-repetition enrollment & replay across 5+ questions
	f.Add([]byte{
		encodeFuzzOp(0, fuzzOpJoin),
		encodeFuzzOp(0, fuzzOpSubscribeSSE),
		encodeFuzzOp(0, fuzzOpPushQuestion),     // Q1
		encodeFuzzOpAlt(0, fuzzOpLockIn, 3),    // wrong answer -> spaced-rep box 1 (due +4)
		encodeFuzzOp(0, fuzzOpPushQuestion),     // Q2
		encodeFuzzOp(0, fuzzOpForceNext),
		encodeFuzzOp(0, fuzzOpSubmitAndReveal),
		encodeFuzzOp(0, fuzzOpPushQuestion),     // Q3
		encodeFuzzOp(0, fuzzOpForceNext),
		encodeFuzzOp(0, fuzzOpSubmitAndReveal),
		encodeFuzzOp(0, fuzzOpPushQuestion),     // Q4
		encodeFuzzOp(0, fuzzOpForceNext),
		encodeFuzzOp(0, fuzzOpSubmitAndReveal),
		encodeFuzzOp(0, fuzzOpPushQuestion),     // Q5
		encodeFuzzOp(0, fuzzOpForceNext),
		encodeFuzzOp(0, fuzzOpSubmitAndReveal),
		encodeFuzzOp(0, fuzzOpSpacedRepReplay),  // trigger spaced-rep replay
		encodeFuzzOp(0, fuzzOpLockIn),
	})

	// Seed 8: Multi-tab SSE for same player
	f.Add([]byte{
		encodeFuzzOp(0, fuzzOpJoin),
		encodeFuzzOp(0, fuzzOpSubscribeSSE),
		encodeFuzzOp(0, fuzzOpSubscribeSSE),
		encodeFuzzOp(0, fuzzOpPushQuestion),
		encodeFuzzOp(0, fuzzOpUnsubscribeSSE), // still 1 SSE open -> stays ACTIVE
		encodeFuzzOp(0, fuzzOpTick),
		encodeFuzzOp(0, fuzzOpUnsubscribeSSE), // 0 SSE open -> PAUSED
		encodeFuzzOp(0, fuzzOpTick),
	})

	// Seed 9: Invalid-state operations in WAITING_FOR_Q & REVEALED
	f.Add([]byte{
		encodeFuzzOp(0, fuzzOpJoin),
		encodeFuzzOp(0, fuzzOpSaveDraft),
		encodeFuzzOp(0, fuzzOpLockIn),
		encodeFuzzOp(0, fuzzOpSubmitAndReveal),
		encodeFuzzOp(0, fuzzOpVoteNext),
		encodeFuzzOp(0, fuzzOpForceNext),
		encodeFuzzOp(0, fuzzOpSpacedRepReplay),
		encodeFuzzOp(0, fuzzOpPostClarify),
		encodeFuzzOp(0, fuzzOpPostAgentReply),
		encodeFuzzOp(0, fuzzOpPushQuestion),
		encodeFuzzOp(0, fuzzOpSubmitAndReveal),
		encodeFuzzOp(0, fuzzOpSaveDraft),
		encodeFuzzOp(0, fuzzOpLockIn),
	})

	// Seed 10: ForceNext while ClarifyStreaming is active
	f.Add([]byte{
		encodeFuzzOp(0, fuzzOpJoin),
		encodeFuzzOp(0, fuzzOpSubscribeSSE),
		encodeFuzzOp(0, fuzzOpPushQuestion),
		encodeFuzzOp(0, fuzzOpPushQuestion),
		encodeFuzzOp(0, fuzzOpSubmitAndReveal),
		encodeFuzzOp(0, fuzzOpPostClarify),
		encodeFuzzOp(0, fuzzOpForceNext),
		encodeFuzzOp(0, fuzzOpPostAgentReply),
	})

	// Seed 11: Presence blur/focus toggle while PAUSED and ACTIVE across 4 players
	f.Add([]byte{
		encodeFuzzOp(0, fuzzOpJoin),
		encodeFuzzOp(1, fuzzOpJoin),
		encodeFuzzOp(2, fuzzOpJoin),
		encodeFuzzOp(3, fuzzOpJoin),
		encodeFuzzOp(0, fuzzOpPushQuestion),
		encodeFuzzOp(0, fuzzOpPresenceFalse),
		encodeFuzzOp(1, fuzzOpPresenceFalse),
		encodeFuzzOp(2, fuzzOpPresenceFalse),
		encodeFuzzOp(3, fuzzOpPresenceFalse), // last active blurs -> PAUSED
		encodeFuzzOp(0, fuzzOpTick),
		encodeFuzzOp(2, fuzzOpPresenceTrue),  // resumes ACTIVE
		encodeFuzzOp(2, fuzzOpSubmitAndReveal),
		encodeFuzzOp(2, fuzzOpForceNext),
	})

	// Seed 12: Lobby SSE before joining + join later
	f.Add([]byte{
		encodeFuzzOp(0, fuzzOpSubscribeSSE),
		encodeFuzzOp(0, fuzzOpPushQuestion),
		encodeFuzzOp(0, fuzzOpTick),
		encodeFuzzOp(0, fuzzOpJoin),
		encodeFuzzOp(0, fuzzOpPresenceTrue),
		encodeFuzzOp(0, fuzzOpLockIn),
		encodeFuzzOp(0, fuzzOpUnsubscribeSSE),
	})

	f.Fuzz(func(t *testing.T, ops []byte) {
		if len(ops) > 80 {
			ops = ops[:80]
		}

		database, err := db.Open(":memory:")
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		defer func() { _ = database.Close() }()

		if _, err := database.EnsureDefaultRoom("default", "Fuzz Room", "agent", "tok_hash"); err != nil {
			t.Fatalf("EnsureDefaultRoom: %v", err)
		}

		st := &fuzzExecState{
			simNow: time.Unix(1700000000, 0),
		}
		h, err := NewHub(database, Config{
			RoomID:              "default",
			DirectiveFlushDelay: 5 * time.Millisecond,
			TickInterval:        24 * time.Hour,
			RNG:                 rand.New(rand.NewPCG(7, 13)),
			NowFunc: func() time.Time {
				return st.now()
			},
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		defer h.Close()

		checkRoomInvariants(t, h, st.pIDs, -1, 0)
		for step, b := range ops {
			executeFuzzStep(t, h, st, step, b)
			checkRoomInvariants(t, h, st.pIDs, step, b%16)
		}
	})
}

func snapshotQuestionID(snap PublicRoomState) *int64 {
	if snap.Question == nil {
		return nil
	}
	switch q := snap.Question.(type) {
	case question.PublicQuestionDTO:
		id := q.ID
		return &id
	case question.RevealedQuestionDTO:
		id := q.ID
		return &id
	}
	return nil
}

func equalInt64Ptr(a, b *int64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func equalIntPtr(a, b *int) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func TestStateMachineRandomizedRestartRecovery(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "recover.db")
	database, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = database.Close() }()

	if _, err := database.EnsureDefaultRoom("default", "Recovery Room", "agent", "tok_hash"); err != nil {
		t.Fatalf("EnsureDefaultRoom: %v", err)
	}

	st := &fuzzExecState{
		simNow: time.Unix(1700000000, 0),
	}
	newConfiguredHub := func() *Hub {
		h, err := NewHub(database, Config{
			RoomID:              "default",
			DirectiveFlushDelay: 5 * time.Millisecond,
			TickInterval:        24 * time.Hour,
			RNG:                 rand.New(rand.NewPCG(7, 13)),
			NowFunc: func() time.Time {
				return st.now()
			},
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		return h
	}

	h := newConfiguredHub()
	defer func() {
		if h != nil {
			h.Close()
		}
	}()

	rng := rand.New(rand.NewPCG(1337, 4242))
	const totalSteps = 200
	const stepsPerRestart = 20 // 200 ops across 10 simulated crashes/restarts

	for step := 0; step < totalSteps; step++ {
		var b byte
		if step < 4 {
			// Ensure all 4 players join early so randomized ops exercise rich multiplayer transitions.
			b = encodeFuzzOp(step, fuzzOpJoin)
		} else {
			b = byte(rng.UintN(256))
		}
		executeFuzzStep(t, h, st, step, b)
		checkRoomInvariants(t, h, st.pIDs, step, b%16)

		if (step+1)%stepsPerRestart == 0 {
			uid := firstJoinedUID(st.pIDs)
			preSnap := h.Snapshot(uid)
			preRoom, err := database.GetRoom("default")
			if err != nil {
				t.Fatalf("step %d: pre-restart GetRoom: %v", step, err)
			}

			// Simulate server crash / restart.
			h.Close()
			h = nil
			st.sseClients = [4][]*SSEClient{}

			h = newConfiguredHub()
			postSnap := h.Snapshot(uid)
			postRoom, err := database.GetRoom("default")
			if err != nil {
				t.Fatalf("step %d: post-restart GetRoom: %v", step, err)
			}

			if postSnap.State != preRoom.State || postSnap.State != preSnap.State {
				t.Fatalf("step %d: restart state mismatch: postSnap=%s preRoom=%s preSnap=%s",
					step, postSnap.State, preRoom.State, preSnap.State)
			}

			postQID := snapshotQuestionID(postSnap)
			preSnapQID := snapshotQuestionID(preSnap)
			if !equalInt64Ptr(postQID, preRoom.CurrentQID) || !equalInt64Ptr(postQID, preSnapQID) || !equalInt64Ptr(postRoom.CurrentQID, preRoom.CurrentQID) {
				t.Fatalf("step %d: restart CurrentQID mismatch: postQID=%v preRoom=%v preSnap=%v",
					step, postQID, preRoom.CurrentQID, preSnapQID)
			}

			if !equalIntPtr(postSnap.TimerRemaining, preRoom.TimerRemaining) {
				t.Fatalf("step %d: restart TimerRemaining mismatch with durable room row: post=%v durable=%v",
					step, postSnap.TimerRemaining, preRoom.TimerRemaining)
			}
			if preRoom.State != StateActive && !equalIntPtr(postSnap.TimerRemaining, preSnap.TimerRemaining) {
				t.Fatalf("step %d: restart TimerRemaining mismatch in non-ACTIVE state (%s): post=%v pre=%v",
					step, preRoom.State, postSnap.TimerRemaining, preSnap.TimerRemaining)
			}

			if len(postSnap.History) != len(preSnap.History) {
				t.Fatalf("step %d: restart History count mismatch: post=%d pre=%d",
					step, len(postSnap.History), len(preSnap.History))
			}

			checkRoomInvariants(t, h, st.pIDs, step, fuzzOpTick)
		}
	}
}
