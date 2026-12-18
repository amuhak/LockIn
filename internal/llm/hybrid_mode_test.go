package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/room"
)

func TestHybridEngineLeavesClarifyAndGradeToAgent(t *testing.T) {
	var llmCalls atomic.Int32
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		llmCalls.Add(1)
		http.Error(w, "engine must not handle clarify/grade in hybrid", http.StatusInternalServerError)
	}))
	defer llmSrv.Close()

	_, _, h := openTestRoomEnv(t, "hybrid")
	uid := joinOnlinePlayer(t, h, "Hana")
	shortQ := func(title string) []byte {
		b, _ := json.Marshal(map[string]any{
			"title": title, "skill": "tcp_aimd", "difficulty": 2, "type": "short_answer", "timer_sec": 60,
			"prompt": "Explain " + title + ".", "rubric": []string{"Mentions the key idea"},
			"sample_answer": "The key idea.", "grading_mode": "ai", "explanation": "Because.",
		})
		return b
	}
	first, err := h.PushQuestion(shortQ("AIMD fairness"))
	if err != nil {
		t.Fatal(err)
	}
	// Keep the buffer >= 2 so the engine has no generation work either.
	for _, title := range []string{"DNS iteration", "BGP valley-free"} {
		if _, err := h.PushQuestion(shortQ(title)); err != nil {
			t.Fatal(err)
		}
	}

	eng := NewEngine(nil, EngineConfig{
		LLM:            ModelConfig{BaseURL: llmSrv.URL, Model: "gen"},
		Verifier:       ModelConfig{BaseURL: llmSrv.URL, Model: "ver"},
		RetryBaseDelay: 5 * time.Millisecond,
	})
	defer eng.CloseAll()
	eng.StartRoom(h)

	if err := h.LockIn(uid, room.AnswerInput{QuestionID: first.ID, Text: "Additive increase, multiplicative decrease."}); err != nil {
		t.Fatalf("LockIn: %v", err)
	}
	time.Sleep(400 * time.Millisecond)

	if n := llmCalls.Load(); n != 0 {
		t.Fatalf("engine made %d model calls for grading in hybrid mode", n)
	}
	if st := h.Snapshot(uid); st.State != room.StateGrading {
		t.Fatalf("engine graded the short answer in hybrid mode (state=%s)", st.State)
	}
	res, err := h.Wait(context.Background(), 100*time.Millisecond)
	if err != nil || res.Event != "grade_request" {
		t.Fatalf("expected grade_request left for the agent, got %+v (err=%v)", res, err)
	}

	// The agent grades; Ask Why is only allowed once the question is revealed.
	if err := h.SubmitGrades(first.ID, []room.GradeSubmissionInput{{UserID: uid, Score: 1}}); err != nil {
		t.Fatalf("SubmitGrades: %v", err)
	}
	if _, err := h.PostClarify(uid, first.ID, "Why does this converge?", false); err != nil {
		t.Fatalf("PostClarify: %v", err)
	}
	time.Sleep(400 * time.Millisecond)

	if n := llmCalls.Load(); n != 0 {
		t.Fatalf("engine made %d model calls for clarify in hybrid mode", n)
	}
	res, err = h.Wait(context.Background(), 100*time.Millisecond)
	if err != nil || res.Event != "clarify_request" {
		t.Fatalf("expected clarify_request left for the agent, got %+v (err=%v)", res, err)
	}
}

func TestHybridModeWarning(t *testing.T) {
	gen := ModelConfig{BaseURL: "http://gen"}
	ver := ModelConfig{BaseURL: "http://ver"}
	cases := []struct {
		name, mode string
		cfg        EngineConfig
		want       string
	}{
		{"api never warns", "api", EngineConfig{LLM: gen}, ""},
		{"hybrid fully configured", "hybrid", EngineConfig{LLM: gen, Verifier: ver}, ""},
		{"hybrid without verifier", "hybrid", EngineConfig{LLM: gen}, "not cross-model"},
		{"hybrid without llm", "hybrid", EngineConfig{}, "behaves like agent mode"},
	}
	for _, tc := range cases {
		got := hybridModeWarning(tc.mode, tc.cfg)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: hybridModeWarning = %q, want substring %q", tc.name, got, tc.want)
		}
	}
}
