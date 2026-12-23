package llm

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/room"
)

// A waiting room sees each step of the work on its next question, and why a draft was dropped.
func TestWaitingRoomSeesTheAIsSteps(t *testing.T) {
	database, _, h := openTestRoomEnv(t, "api")
	uid := joinOnlinePlayer(t, h, "Alice")
	var mu sync.Mutex
	var seen []string
	drafts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		mu.Lock()
		defer mu.Unlock()
		if st := h.Snapshot(uid); st.BrainStep != nil {
			s := st.BrainStep.Stage + " " + st.BrainStep.Rejected
			if len(seen) == 0 || seen[len(seen)-1] != s {
				seen = append(seen, s)
			}
		}
		reply := `{"level":2,"repeats":0}`
		switch {
		case strings.Contains(body, "Rate how hard a quiz question is"):
			if drafts == 1 {
				reply = `{"level":5}`
			}
		case strings.Contains(body, "referee for a disputed"):
			reply = `{"why":"fine","key":"right"}`
		case strings.Contains(body, "blind answer-key verifier"):
			reply = `{"value":7}`
		case strings.Contains(body, "adaptive question generator"):
			drafts++
			reply = `{"title":"Sum ` + strings.Repeat("I", drafts) + `","skill":"sums","difficulty":2,"type":"numeric","timer_sec":60,"prompt":"What is 3 + 4?","explanation":"3 + 4 = 7.","answer":{"value":7,"expr":"3+4","tolerance":0.1}}`
		}
		_, _ = w.Write(openaiReply(reply))
	}))
	defer srv.Close()
	model := ModelConfig{BaseURL: srv.URL, Model: "m"}
	eng := NewEngine(database, EngineConfig{LLM: model, CodeReviewer: model, RetryBaseDelay: time.Millisecond})
	defer eng.CloseAll()
	eng.StartRoom(h)
	waitUntil(t, 4*time.Second, "the first question", func() bool { return h.Snapshot(uid).State == room.StateActive })

	mu.Lock()
	defer mu.Unlock()
	want := []string{"write ", "check ", "write too_hard", "check too_hard", "solve too_hard", "review too_hard"}
	if !slices.Equal(seen, want) {
		t.Errorf("steps %q, want %q", seen, want)
	}
	if st := h.Snapshot(uid); st.BrainStep != nil {
		t.Errorf("a room that is playing still shows %+v", st.BrainStep)
	}
}
