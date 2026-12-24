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

	"github.com/amuhak/lockin/internal/db"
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

// Questions wait for the uploads to give the room its first topics.
func TestFirstQuestionWaitsForTheUploads(t *testing.T) {
	database, _, h := openTestRoomEnv(t, "api")
	uid := joinOnlinePlayer(t, h, "Alice")
	prompts := make(chan string, 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeChatRequest(t, r)
		prompts <- req.Messages[len(req.Messages)-1].Content
		_, _ = w.Write(openaiReply("{}"))
	}))
	defer srv.Close()
	src := &db.SourceRow{ID: "s1", RoomID: "default", Filename: "a.md", Tag: "notes", SHA256: "x", ByteSize: 1, Enabled: true, Approved: true}
	if err := database.CreateSourceWithChunks(src, []db.SourceChunkInput{{Content: "TCP uses a handshake."}}); err != nil {
		t.Fatal(err)
	}
	if err := database.SetSourceIndexStatus("s1", db.SourceIndexProcessing, ""); err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(database, EngineConfig{LLM: ModelConfig{BaseURL: srv.URL, Model: "m"}, RetryBaseDelay: time.Millisecond})
	defer eng.CloseAll()
	eng.StartRoom(h)
	waitUntil(t, 3*time.Second, "the reading step", func() bool {
		st := h.Snapshot(uid).BrainStep
		return st != nil && *st == (room.BrainStep{Stage: "read", Total: 1})
	})
	if len(prompts) != 0 {
		t.Fatal("a question was written before any topic was known")
	}
	if err := database.UpsertRoomSkillsMergeOnly("default", []db.RoomSkillRow{{SkillKey: "tcp_handshake", DisplayName: "TCP handshake"}}); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-prompts:
		if !strings.Contains(p, "Target skill_key: tcp_handshake") {
			t.Errorf("the first question is not about the new topic:\n%s", p)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no question was written once topics existed")
	}
}
