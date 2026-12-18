package llm

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/room"
)

// Issue #19: when the LLM is unreachable (transport/API errors, not just invalid output), the
// engine must still fall back to a due spaced-rep replay.
func TestTransportErrorFallsBackToSpacedReplay(t *testing.T) {
	database, _, h := openTestRoomEnv(t, "api")
	uid := joinOnlinePlayer(t, h, "Dana")

	qSeed, _ := json.Marshal(map[string]any{
		"title": "Seeded Miss", "skill": "tcp_rtt", "difficulty": 2, "type": "numeric", "timer_sec": 60,
		"prompt": "Compute 10 + 5.", "explanation": "10 + 5 = 15.",
		"answer": map[string]any{"value": 15, "expr": "10+5", "tolerance": 0.1},
	})
	pushed, err := h.PushQuestion(qSeed)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.LockIn(uid, room.AnswerInput{QuestionID: pushed.ID, Value: "99"}); err != nil {
		t.Fatal(err)
	}
	if err := database.UpsertReviewSchedule("default", pushed.ID, -4); err != nil {
		t.Fatal(err)
	}
	if err := h.VoteOrAdvance(uid, true, false); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"down"}`))
	}))
	defer srv.Close()

	eng := NewEngine(database, EngineConfig{
		LLM:            ModelConfig{BaseURL: srv.URL, Model: "down"},
		RetryBaseDelay: time.Millisecond,
	})
	defer eng.CloseAll()
	eng.StartRoom(h)

	waitUntil(t, 5*time.Second, "spaced-rep replay after LLM transport failure", func() bool {
		st := h.Snapshot(uid)
		if st.State != room.StateActive || st.Question == nil {
			return false
		}
		b, _ := json.Marshal(st.Question)
		return strings.Contains(string(b), `"is_spaced_replay":true`)
	})
	if calls.Load() == 0 {
		t.Fatal("expected the LLM to be called")
	}
}
