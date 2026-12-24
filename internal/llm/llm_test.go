package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/room"
)

func openTestRoomEnv(t *testing.T, brainMode string) (*db.DB, *room.Manager, *room.Hub) {
	t.Helper()
	database, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	if _, err := database.EnsureDefaultRoom("default", "LLM Test Room", brainMode, "tok_hash"); err != nil {
		_ = database.Close()
		t.Fatalf("EnsureDefaultRoom: %v", err)
	}
	mgr := room.NewManager(database, room.ManagerConfig{
		TickInterval:        50 * time.Millisecond,
		DirectiveFlushDelay: 50 * time.Millisecond,
		BrainOfflineAfter:   150 * time.Millisecond,
		GradingTimeout:      5 * time.Second,
	})
	h, err := mgr.GetOrLoad("default")
	if err != nil {
		mgr.CloseAll()
		_ = database.Close()
		t.Fatalf("GetOrLoad: %v", err)
	}
	t.Cleanup(func() {
		mgr.CloseAll()
		_ = database.Close()
	})
	return database, mgr, h
}

func openaiReply(content string) []byte {
	b, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{
			{"message": map[string]string{"role": "assistant", "content": content}},
		},
	})
	return b
}

func decodeChatRequest(t *testing.T, r *http.Request) chatCompletionRequest {
	t.Helper()
	// Handlers run off the test goroutine, so no t.Fatal here. A failed read means the client
	// already gave up (its context ended as the test wound down): abort the handler quietly.
	body, err := io.ReadAll(r.Body)
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	var req chatCompletionRequest
	if err := json.Unmarshal(body, &req); err != nil {
		t.Errorf("decode chat request: %v", err)
		panic(http.ErrAbortHandler)
	}
	return req
}

func joinOnlinePlayer(t *testing.T, h *room.Hub, name string) string {
	t.Helper()
	u, err := h.Join(name)
	if err != nil {
		t.Fatalf("Join(%s): %v", name, err)
	}
	c, _ := h.SubscribeSSE(u.ID)
	t.Cleanup(func() {
		h.UnsubscribeSSE(c)
	})
	return u.ID
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestModelConfigURLNormalization(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"http://host:8001", "http://host:8001/v1/chat/completions"},
		{"http://host:8001/", "http://host:8001/v1/chat/completions"},
		{"http://host:8001/v1", "http://host:8001/v1/chat/completions"},
		{"http://host:8001/v1/", "http://host:8001/v1/chat/completions"},
		{"https://openrouter.ai/api/v1", "https://openrouter.ai/api/v1/chat/completions"},
		{"http://host:8001/v1/chat/completions", "http://host:8001/v1/chat/completions"},
		{"", ""},
	}
	for _, tc := range cases {
		cfg := (ModelConfig{BaseURL: tc.in}).normalized()
		if cfg.Timeout != 90*time.Second {
			t.Fatalf("expected default timeout 90s, got %v", cfg.Timeout)
		}
		if got := cfg.ChatCompletionsURL(); got != tc.want {
			t.Errorf("ChatCompletionsURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestExtractAndRepairJSON(t *testing.T) {
	t.Run("think block plus fence and unescaped latex", func(t *testing.T) {
		raw := "<think>\nLet me compute \\frac{1}{2} + \\alpha carefully.\n</think>\n" +
			"Here is the JSON:\n```json\n" +
			`{"title":"Wave","visual":{"type":"latex","content":"$\alpha + \sigma + \underline{x} + \u03b2$"},"explanation":"Uses \pi and \theta.","answer":{"value":3.5,"expr":"7/2"}}` +
			"\n```\n"

		out, err := ExtractAndRepairJSON(raw)
		if err != nil {
			t.Fatalf("ExtractAndRepairJSON error: %v", err)
		}
		if !json.Valid(out) {
			t.Fatalf("expected valid JSON, got: %s", string(out))
		}
		var parsed struct {
			Title       string `json:"title"`
			Explanation string `json:"explanation"`
			Visual      struct {
				Type    string `json:"type"`
				Content string `json:"content"`
			} `json:"visual"`
			Answer struct {
				Value float64 `json:"value"`
			} `json:"answer"`
		}
		if err := json.Unmarshal(out, &parsed); err != nil {
			t.Fatalf("json.Unmarshal repaired output: %v\nraw=%s", err, string(out))
		}
		if parsed.Title != "Wave" || parsed.Answer.Value != 3.5 {
			t.Fatalf("unexpected parsed fields: %+v", parsed)
		}
		if !strings.Contains(parsed.Visual.Content, `\alpha`) || !strings.Contains(parsed.Visual.Content, `\sigma`) || !strings.Contains(parsed.Visual.Content, `\underline{x}`) {
			t.Fatalf("expected LaTeX commands preserved, got %q", parsed.Visual.Content)
		}
		// Valid \u03b2 (beta) must remain decoded as β rather than double-escaped.
		if !strings.Contains(parsed.Visual.Content, "β") {
			t.Fatalf("expected valid \\u03b2 escape to decode as β, got %q", parsed.Visual.Content)
		}
	})

	t.Run("already valid escaped latex passes untouched", func(t *testing.T) {
		raw := `{"visual":{"type":"latex","content":"$\\frac{1}{2} + \\text{ok} + \\alpha$"}}`
		out, repaired, err := extractAndRepairJSON(raw)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if repaired {
			t.Fatalf("expected repaired=false for already valid JSON")
		}
		var m map[string]map[string]string
		if err := json.Unmarshal(out, &m); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if m["visual"]["content"] != `$\frac{1}{2} + \text{ok} + \alpha$` {
			t.Fatalf("unexpected content: %q", m["visual"]["content"])
		}
	})

	t.Run("prose around array", func(t *testing.T) {
		raw := "Result:\n[{\"id\":\"A\"},{\"id\":\"B\"}]\nDone."
		out, err := ExtractAndRepairJSON(raw)
		if err != nil {
			t.Fatalf("ExtractAndRepairJSON array error: %v", err)
		}
		if string(out) != `[{"id":"A"},{"id":"B"}]` {
			t.Fatalf("got %s", string(out))
		}
	})
}

func TestFairQueueRoundRobinAndCancel(t *testing.T) {
	fq := NewFairQueue(1)

	rel0, err := fq.Acquire(context.Background(), "seed")
	if err != nil {
		t.Fatalf("seed acquire: %v", err)
	}

	var orderMu sync.Mutex
	var order []string
	var wg sync.WaitGroup

	enqueue := func(roomID, label string) {
		entered := make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Wait until queued before returning to caller.
			close(entered)
			rel, err := fq.Acquire(context.Background(), roomID)
			if err != nil {
				t.Errorf("acquire %s: %v", label, err)
				return
			}
			orderMu.Lock()
			order = append(order, label)
			orderMu.Unlock()
			rel()
		}()
		<-entered
		// Give goroutine time to register in FairQueue under mu.
		waitUntil(t, time.Second, "waiter queued for "+label, func() bool {
			fq.mu.Lock()
			defer fq.mu.Unlock()
			return len(fq.waiters[roomID]) > 0
		})
	}

	// Queue 3 items for roomA first, then 2 items for roomB.
	enqueue("roomA", "A1")
	waitUntil(t, time.Second, "A1 queued", func() bool {
		fq.mu.Lock()
		defer fq.mu.Unlock()
		return len(fq.waiters["roomA"]) == 1
	})
	enqueue("roomA", "A2")
	waitUntil(t, time.Second, "A2 queued", func() bool {
		fq.mu.Lock()
		defer fq.mu.Unlock()
		return len(fq.waiters["roomA"]) == 2
	})
	enqueue("roomA", "A3")
	waitUntil(t, time.Second, "A3 queued", func() bool {
		fq.mu.Lock()
		defer fq.mu.Unlock()
		return len(fq.waiters["roomA"]) == 3
	})
	enqueue("roomB", "B1")
	waitUntil(t, time.Second, "B1 queued", func() bool {
		fq.mu.Lock()
		defer fq.mu.Unlock()
		return len(fq.waiters["roomB"]) == 1
	})
	enqueue("roomB", "B2")
	waitUntil(t, time.Second, "B2 queued", func() bool {
		fq.mu.Lock()
		defer fq.mu.Unlock()
		return len(fq.waiters["roomB"]) == 2
	})

	// Also queue one cancelled waiter on roomC to verify ctx cancellation does not leak slots.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancelDone := make(chan error, 1)
	go func() {
		_, err := fq.Acquire(cancelCtx, "roomC")
		cancelDone <- err
	}()
	waitUntil(t, time.Second, "roomC queued", func() bool {
		fq.mu.Lock()
		defer fq.mu.Unlock()
		return len(fq.waiters["roomC"]) == 1
	})
	cancel()
	if err := <-cancelDone; err == nil {
		t.Fatalf("expected cancelled Acquire error")
	}

	// Release seed slot and verify strict round-robin: A1, B1, A2, B2, A3.
	rel0()
	wg.Wait()

	want := []string{"A1", "B1", "A2", "B2", "A3"}
	if !slices.Equal(order, want) {
		t.Fatalf("round-robin order = %v, want %v", order, want)
	}

	// Confirm zero leaked slots: acquiring with a fresh context must succeed immediately.
	ctx, c2 := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer c2()
	relLast, err := fq.Acquire(ctx, "verify")
	if err != nil {
		t.Fatalf("slot leaked after cancellations and releases: %v", err)
	}
	relLast()
}

func TestRetry503AndPushSuccessInAPIMode(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(agreeingSolver(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		n := attempts.Add(1)
		if n <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"overloaded"}`))
			return
		}
		q := map[string]any{
			"title":       fmt.Sprintf("TCP Timeout Drill %d", n),
			"skill":       "tcp_rtt",
			"difficulty":  2,
			"type":        "numeric",
			"timer_sec":   90,
			"prompt":      fmt.Sprintf("If EstimatedRTT=80 ms and DevRTT=%d ms, compute TimeoutInterval = EstimatedRTT + 4*DevRTT.", 10+n),
			"explanation": "TimeoutInterval = EstimatedRTT + 4*DevRTT.",
			"answer": map[string]any{
				"value":     float64(80 + 4*(10+n)),
				"expr":      fmt.Sprintf("80 + 4*(%d)", 10+n),
				"tolerance": 0.1,
				"unit":      "ms",
			},
		}
		qb, _ := json.Marshal(q)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(openaiReply(string(qb)))
	}))
	defer srv.Close()

	database, _, h := openTestRoomEnv(t, "api")
	eng := NewEngine(database, EngineConfig{
		LLM: ModelConfig{
			BaseURL: srv.URL, // without /v1 suffix to test URL normalization end-to-end
			Model:   "test-model",
		},
		MaxConcurrency: 2,
		RetryBaseDelay: 5 * time.Millisecond,
	})
	defer eng.CloseAll()

	if !eng.HasLLM() {
		t.Fatalf("expected HasLLM()=true")
	}

	// Start paused (0 active players): LLM must NOT be called yet.
	eng.StartRoom(h)
	time.Sleep(120 * time.Millisecond)
	if got := attempts.Load(); got != 0 {
		t.Fatalf("expected 0 LLM calls while room is paused, got %d", got)
	}

	// Join an active player: engine wakes, retries two 503s, and pushes ACTIVE + buffered Qs.
	uid := joinOnlinePlayer(t, h, "Alice")
	waitUntil(t, 4*time.Second, "room becomes ACTIVE with buffer>=1", func() bool {
		st := h.Snapshot(uid)
		return st.State == room.StateActive && st.BrainOnline && st.BufferCount >= 1
	})
	if attempts.Load() < 3 {
		t.Fatalf("expected >=3 attempts (2 retries + success), got %d", attempts.Load())
	}

	// Wait for BrainOfflineAfter decay (from PushQuestion) and verify shutting down the LLM sets BrainOnline=false.
	eng.StopRoom("default")
	srv.Close()

	eng2 := NewEngine(database, EngineConfig{
		LLM:            ModelConfig{BaseURL: srv.URL + "/v1", Model: "test-model"},
		RetryBaseDelay: 2 * time.Millisecond,
	})
	defer eng2.CloseAll()

	// Drain buffer to force another need_question when room is active.
	_, _ = database.FlushBufferedQuestions("default")
	eng2.StartRoom(h)
	waitUntil(t, 3*time.Second, "BrainOnline becomes false after exhausted retries", func() bool {
		return !h.Snapshot(uid).BrainOnline
	})
}

func TestHybridModeVerifierGateAndRetry(t *testing.T) {
	var genCalls atomic.Int32
	var verCalls atomic.Int32

	genSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := genCalls.Add(1)
		req := decodeChatRequest(t, r)
		var q map[string]any
		if n == 1 {
			// Generator emits ambiguous/wrong option key B while prompt implies A.
			q = map[string]any{
				"title":       "Slow Start Growth Ambiguous",
				"skill":       "tcp_congestion",
				"difficulty":  2,
				"type":        "single",
				"timer_sec":   60,
				"prompt":      "During TCP Slow Start with zero loss, how does cwnd grow per RTT?",
				"explanation": "It doubles each RTT.",
				"options": []map[string]string{
					{"id": "A", "text": "Doubles every RTT"},
					{"id": "B", "text": "Stays constant forever"},
					{"id": "C", "text": "Drops to zero"},
					{"id": "D", "text": "Increases by 0.1 MSS"},
				},
				"correct": []string{"B"}, // deliberately wrong so verifier rejects!
			}
		} else if n == 2 {
			// Verify retry feedback mentions verifier disagreement.
			joined := ""
			for _, m := range req.Messages {
				joined += m.Content + "\n"
			}
			if !strings.Contains(joined, "verifier") {
				t.Errorf("expected retry feedback to mention verifier disagreement, got: %s", joined)
			}
			q = map[string]any{
				"title":       "AIMD Congestion Avoidance",
				"skill":       "tcp_congestion",
				"difficulty":  2,
				"type":        "single",
				"timer_sec":   60,
				"prompt":      "In TCP congestion avoidance without packet loss, how does cwnd evolve each RTT?",
				"explanation": "Congestion avoidance increases cwnd linearly by ~1 MSS per RTT.",
				"options": []map[string]string{
					{"id": "A", "text": "Increases linearly by 1 MSS per RTT"},
					{"id": "B", "text": "Doubles exponentially every RTT"},
					{"id": "C", "text": "Halves every ACK"},
					{"id": "D", "text": "Resets to 1 MSS every RTT"},
				},
				"correct": []string{"A"},
			}
		} else {
			q = map[string]any{
				"title":       fmt.Sprintf("HTTP Caching ETag Semantics %d", n),
				"skill":       "http_caching",
				"difficulty":  3,
				"type":        "single",
				"timer_sec":   60,
				"prompt":      fmt.Sprintf("Which HTTP status code confirms a cached ETag remains fresh on revalidation (%d)?", n),
				"explanation": "304 Not Modified tells the client its cached representation is still valid.",
				"options": []map[string]string{
					{"id": "A", "text": "304 Not Modified"},
					{"id": "B", "text": "502 Bad Gateway"},
					{"id": "C", "text": "415 Unsupported Media Type"},
					{"id": "D", "text": "201 Created"},
				},
				"correct": []string{"A"},
			}
		}
		qb, _ := json.Marshal(q)
		_, _ = w.Write(openaiReply(string(qb)))
	}))
	defer genSrv.Close()

	verSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeChatRequest(t, r)
		if strings.HasPrefix(req.Messages[0].Content, "Rate how hard") || req.Messages[0].Content == busyworkPrompt || strings.HasPrefix(req.Messages[0].Content, "Compare a new") {
			_, _ = w.Write(openaiReply(`{"route":"r","trap":"none","level":2,"repeats":0}`))
			return
		}
		if strings.Contains(req.Messages[0].Content, "referee for a disputed") {
			_, _ = w.Write(openaiReply(`{"why":"checks out","key":"right"}`))
			return
		}
		verCalls.Add(1)
		userMsg := req.Messages[len(req.Messages)-1].Content

		// Blind verifier MUST NOT receive generator's "correct" or "explanation"!
		if strings.Contains(userMsg, `"correct"`) || strings.Contains(userMsg, `"explanation"`) {
			t.Errorf("blind verifier leaked answer/explanation: %s", userMsg)
		}

		// Parse options from blind payload so we identify the true option ID even after shuffle.
		idx := strings.Index(userMsg, "{")
		var payload struct {
			Prompt  string            `json:"prompt"`
			Options []json.RawMessage `json:"options"`
		}
		if err := json.Unmarshal([]byte(userMsg[idx:]), &payload); err != nil {
			t.Fatalf("unmarshal blind payload: %v", err)
		}
		type opt struct {
			ID   string `json:"id"`
			Text string `json:"text"`
		}
		chosen := "A"
		for _, rawOpt := range payload.Options {
			var o opt
			_ = json.Unmarshal(rawOpt, &o)
			if strings.Contains(o.Text, "Doubles every RTT") ||
				strings.Contains(o.Text, "Increases linearly by 1 MSS") ||
				strings.Contains(o.Text, "304 Not Modified") {
				chosen = o.ID
				break
			}
		}
		resp, _ := json.Marshal(map[string]any{"correct": []string{chosen}})
		_, _ = w.Write(openaiReply(string(resp)))
	}))
	defer verSrv.Close()

	database, _, h := openTestRoomEnv(t, "hybrid")
	uid := joinOnlinePlayer(t, h, "Bob")

	eng := NewEngine(database, EngineConfig{
		LLM:            ModelConfig{BaseURL: genSrv.URL + "/v1", Model: "fast-gen"},
		Verifier:       ModelConfig{BaseURL: verSrv.URL + "/v1", Model: "strong-verifier"},
		MaxConcurrency: 2,
		RetryBaseDelay: 5 * time.Millisecond,
	})
	defer eng.CloseAll()

	eng.StartRoom(h)
	waitUntil(t, 4*time.Second, "hybrid room active after verifier retry", func() bool {
		st := h.Snapshot(uid)
		return st.State == room.StateActive && st.BufferCount >= 1
	})

	if genCalls.Load() < 2 {
		t.Fatalf("expected >=2 generator calls due to verifier rejection on turn 1, got %d", genCalls.Load())
	}
	if verCalls.Load() < 2 {
		t.Fatalf("expected >=2 verifier calls, got %d", verCalls.Load())
	}
}

func TestClarifyRequestAndGradeRequest(t *testing.T) {
	var clarifySawVerifier atomic.Bool
	var gradeSawVerifier atomic.Bool

	genSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("expected clarify and grade to route to Verifier, not LLM")
		http.Error(w, "unexpected generator call", http.StatusInternalServerError)
	}))
	defer genSrv.Close()

	verSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeChatRequest(t, r)
		sys := req.Messages[0].Content
		if strings.Contains(sys, "rubric grader") {
			gradeSawVerifier.Store(true)
			userMsg := req.Messages[len(req.Messages)-1].Content
			// Extract user_id from prompt line: user_id="..."
			uid := ""
			if idx := strings.Index(userMsg, `user_id="`); idx >= 0 {
				rest := userMsg[idx+len(`user_id="`):]
				if end := strings.IndexByte(rest, '"'); end >= 0 {
					uid = rest[:end]
				}
			}
			resp, _ := json.Marshal(map[string]any{
				"grades": []map[string]any{
					{"user_id": uid, "score": 0.85, "feedback": "Covers additive increase and proportional backoff cleanly."},
				},
			})
			_, _ = w.Write(openaiReply(string(resp)))
			return
		}
		if strings.Contains(sys, "study tutor") {
			clarifySawVerifier.Store(true)
			_, _ = w.Write(openaiReply("AIMD shifts rates along a 45-degree line on increase and scales toward origin on loss."))
			return
		}
		http.Error(w, "unexpected prompt", http.StatusBadRequest)
	}))
	defer verSrv.Close()

	// api mode: the engine owns clarify/grade (hybrid leaves them to the agent).
	database, _, h := openTestRoomEnv(t, "api")
	uid := joinOnlinePlayer(t, h, "Clara")

	// Push 1 short_answer question directly so buffer=0? Wait: we keep buffer >= 2 so engine doesn't call genSrv!
	shortQ := func(title, prompt string) []byte {
		b, _ := json.Marshal(map[string]any{
			"title":         title,
			"skill":         "tcp_aimd",
			"difficulty":    3,
			"type":          "short_answer",
			"timer_sec":     60,
			"prompt":        prompt,
			"rubric":        []string{"Mentions additive increase", "Mentions multiplicative decrease"},
			"sample_answer": "Additive increase adds equal rate; multiplicative decrease halves both proportionally.",
			"grading_mode":  "ai",
			"explanation":   "Equal steps + proportional decrease shrink |x-y|.",
		})
		return b
	}
	res1, err := h.PushQuestion(shortQ("AIMD Fairness Q1", "Explain why AIMD converges to fairness."))
	if err != nil {
		t.Fatalf("PushQuestion 1: %v", err)
	}
	// Pre-fill 2 buffered questions so WaitForEngineWork won't trigger need_question on genSrv.
	if _, err := h.PushQuestion(shortQ("DNS Iterative Resolution", "Describe how an iterative DNS resolver queries root, TLD, and authoritative servers.")); err != nil {
		t.Fatalf("PushQuestion 2: %v", err)
	}
	if _, err := h.PushQuestion(shortQ("BGP Valley Free Routing", "State the valley-free export rule between customer, peer, and provider ASes.")); err != nil {
		t.Fatalf("PushQuestion 3: %v", err)
	}

	eng := NewEngine(database, EngineConfig{
		LLM:            ModelConfig{BaseURL: genSrv.URL, Model: "gen"},
		Verifier:       ModelConfig{BaseURL: verSrv.URL, Model: "ver"},
		RetryBaseDelay: 5 * time.Millisecond,
	})
	defer eng.CloseAll()
	eng.StartRoom(h)

	// Lock in short answer -> transitions to GRADING -> engine grades -> REVEALED.
	if err := h.LockIn(uid, room.AnswerInput{
		QuestionID: res1.ID,
		Text:       "Additive increase adds constant rate while multiplicative decrease halves rates.",
	}); err != nil {
		t.Fatalf("LockIn: %v", err)
	}

	waitUntil(t, 4*time.Second, "short_answer graded and revealed", func() bool {
		st := h.Snapshot(uid)
		return st.State == room.StateRevealed && st.MySubmission != nil && st.MySubmission.Score != nil
	})
	if !gradeSawVerifier.Load() {
		t.Fatalf("expected grade_request to route to Verifier")
	}
	if got := *h.Snapshot(uid).MySubmission.Score; got != 0.85 {
		t.Fatalf("expected score 0.85, got %v", got)
	}

	// Post Ask Why clarify message -> engine posts reply via Verifier.
	if _, err := h.PostClarify(uid, res1.ID, "Why does multiplicative decrease shrink the gap?", false); err != nil {
		t.Fatalf("PostClarify: %v", err)
	}

	waitUntil(t, 4*time.Second, "clarify AI reply posted", func() bool {
		st := h.Snapshot(uid)
		for _, m := range st.Clarify {
			if m.SenderType == "ai" {
				return true
			}
		}
		return false
	})
	if !clarifySawVerifier.Load() {
		t.Fatalf("expected clarify_request to route to Verifier")
	}
}

func TestIndexSourceMergeOnly(t *testing.T) {
	database, _, _ := openTestRoomEnv(t, "api")

	// Pre-populate existing skill that MUST NOT be deleted or renamed.
	if err := database.UpsertRoomSkillsMergeOnly("default", []db.RoomSkillRow{
		{RoomID: "default", SkillKey: "tcp_basics", DisplayName: "TCP Basics"},
	}); err != nil {
		t.Fatalf("seed room_skills: %v", err)
	}

	src := &db.SourceRow{
		ID:          "src_notes_1",
		RoomID:      "default",
		Filename:    "lecture_tcp.md",
		Tag:         "notes",
		SHA256:      "deadbeef",
		ByteSize:    256,
		StoragePath: "/tmp/lecture_tcp.md",
		Enabled:     true,
		Approved:    true,
	}
	if err := database.CreateSourceWithChunks(src, []db.SourceChunkInput{
		{PageRef: "p.1", Heading: "Handshake", Content: "TCP uses SYN, SYN-ACK, ACK."},
		{PageRef: "p.2", Heading: "Slow Start", Content: "Congestion window doubles every RTT."},
	}); err != nil {
		t.Fatalf("CreateSourceWithChunks: %v", err)
	}
	chunks, err := database.GetSourceChunks("src_notes_1")
	if err != nil || len(chunks) != 2 {
		t.Fatalf("GetSourceChunks: %v (len=%d)", err, len(chunks))
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeChatRequest(t, r)
		userMsg := req.Messages[len(req.Messages)-1].Content
		if !strings.Contains(userMsg, "tcp_basics") {
			t.Errorf("expected existing skill tcp_basics in IndexSource prompt")
		}
		resp, _ := json.Marshal(map[string]any{
			"skills": []map[string]string{
				{"skill_key": "tcp_basics", "display_name": "Attempted Rename Should Not Overwrite"},
				{"skill_key": "congestion_control", "display_name": "Congestion Control"},
			},
			"assignments": []map[string]any{
				{"chunk_id": chunks[0].ID, "skill_keys": []string{"tcp_basics"}},
				{"chunk_id": chunks[1].ID, "skill_keys": []string{"congestion_control"}},
			},
		})
		_, _ = w.Write(openaiReply(string(resp)))
	}))
	defer srv.Close()

	eng := NewEngine(database, EngineConfig{
		LLM: ModelConfig{BaseURL: srv.URL, Model: "indexer"},
	})
	if err := eng.IndexSource(context.Background(), "default", "src_notes_1"); err != nil {
		t.Fatalf("IndexSource: %v", err)
	}

	skills, err := database.ListRoomSkills("default")
	if err != nil {
		t.Fatalf("ListRoomSkills: %v", err)
	}
	if len(skills) != 2 {
		t.Fatalf("expected 2 merged skills, got %+v", skills)
	}
	byKey := map[string]string{}
	for _, s := range skills {
		byKey[s.SkillKey] = s.DisplayName
	}
	if byKey["tcp_basics"] != "TCP Basics" {
		t.Fatalf("expected existing tcp_basics display_name preserved, got %q", byKey["tcp_basics"])
	}
	if byKey["congestion_control"] != "Congestion Control" {
		t.Fatalf("expected new skill congestion_control merged, got %q", byKey["congestion_control"])
	}

	updatedChunks, err := database.GetSourceChunks("src_notes_1")
	if err != nil {
		t.Fatalf("GetSourceChunks after index: %v", err)
	}
	if updatedChunks[0].SkillKey != "tcp_basics" || updatedChunks[1].SkillKey != "congestion_control" {
		t.Fatalf("unexpected chunk skill assignments: %+v", updatedChunks)
	}
}

func TestRunBench(t *testing.T) {
	var callNum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeChatRequest(t, r)
		sys := req.Messages[0].Content
		if strings.Contains(sys, "referee for a disputed") {
			_, _ = w.Write(openaiReply(`{"why":"checks out","key":"right"}`))
			return
		}
		if strings.Contains(sys, "blind answer-key verifier") {
			_, _ = w.Write(openaiReply(`{"correct":["A"],"value":42}`))
			return
		}

		n := callNum.Add(1)
		switch n {
		case 1:
			// Valid numeric with LaTeX repair needed (\alpha).
			raw := "```json\n" +
				`{"title":"Bench Numeric 1","skill":"math","difficulty":2,"type":"numeric","timer_sec":60,"prompt":"Compute 6*7","visual":{"type":"latex","content":"$\alpha = 6 \cdot 7$","alt":"product expression"},"explanation":"6*7 = 42","answer":{"value":42,"expr":"6*7","tolerance":0.01}}` +
				"\n```"
			_, _ = w.Write(openaiReply(raw))
		case 2:
			// Valid single-choice with SVG visual (verified by blind verifier).
			q, _ := json.Marshal(map[string]any{
				"title":      "Bench MCQ 2",
				"skill":      "tcp",
				"difficulty": 2,
				"type":       "single",
				"timer_sec":  60,
				"prompt":     "Which signal initiates a TCP handshake?",
				"visual": map[string]string{
					"type":    "svg",
					"content": `<svg viewBox="0 0 640 240" xmlns="http://www.w3.org/2000/svg"><rect x="10" y="10" width="100" height="40" stroke="#8C8A80" fill="none"/></svg>`,
					"alt":     "Handshake diagram",
				},
				"options": []map[string]string{
					{"id": "A", "text": "SYN"},
					{"id": "B", "text": "FIN"},
					{"id": "C", "text": "RST"},
					{"id": "D", "text": "URG"},
				},
				"shuffle":     false,
				"explanation": "Client initiates with SYN.",
				"correct":     []string{"A"},
			})
			_, _ = w.Write(openaiReply(string(q)))
		default:
			// Validation failure (missing prompt/explanation).
			_, _ = w.Write(openaiReply(`{"title":"Broken Question","type":"single"}`))
		}
	}))
	defer srv.Close()

	client := NewClientWithRetryDelay(1, 2*time.Millisecond)
	report, err := RunBenchWithClient(context.Background(), client, ModelConfig{
		BaseURL: srv.URL,
		Model:   "bench-model",
	}, 3)
	if err != nil {
		t.Fatalf("RunBenchWithClient: %v", err)
	}

	if report.Turns != 3 || report.Accepted != 2 || report.Rejected != 1 {
		t.Fatalf("unexpected report counts: %+v", report)
	}
	if report.JSONRepaired != 1 {
		t.Fatalf("expected JSONRepaired=1, got %d", report.JSONRepaired)
	}
	if report.ValidationFailures != 1 {
		t.Fatalf("expected ValidationFailures=1, got %d", report.ValidationFailures)
	}
	if report.VerifierPassed != 2 || report.VerifierFailed != 0 {
		t.Fatalf("unexpected verifier stats: %+v", report)
	}
	if report.VisualCounts["latex"] != 1 || report.VisualCounts["svg"] != 1 {
		t.Fatalf("unexpected visual counts: %+v", report.VisualCounts)
	}
	if report.TypeCounts["numeric"] != 1 || report.TypeCounts["single"] != 1 {
		t.Fatalf("unexpected type counts: %+v", report)
	}
}

func TestExhaustedRetriesFallbackToSpacedRepAndSourceInjection(t *testing.T) {
	database, _, h := openTestRoomEnv(t, "api")
	uid := joinOnlinePlayer(t, h, "Dana")

	// Seed a missed question enrolled in spaced repetition due immediately.
	qSeed, _ := json.Marshal(map[string]any{
		"title":       "Seeded Missed Question",
		"skill":       "tcp_rtt",
		"difficulty":  2,
		"type":        "numeric",
		"timer_sec":   60,
		"prompt":      "Compute 10 + 5.",
		"explanation": "10 + 5 = 15.",
		"answer":      map[string]any{"value": 15, "expr": "10+5", "tolerance": 0.1},
	})
	pushed, err := h.PushQuestion(qSeed)
	if err != nil {
		t.Fatalf("PushQuestion seed: %v", err)
	}
	if err := h.LockIn(uid, room.AnswerInput{QuestionID: pushed.ID, Value: "99"}); err != nil {
		t.Fatalf("LockIn miss: %v", err)
	}
	// Make review due right away (box 1 interval = +4, so currentSeq=-4 sets due_after_seq=0).
	if err := database.UpsertReviewSchedule("default", pushed.ID, -4); err != nil {
		t.Fatalf("UpsertReviewSchedule: %v", err)
	}
	if err := h.VoteOrAdvance(uid, true, false); err != nil {
		t.Fatalf("VoteOrAdvance to WAITING_FOR_Q: %v", err)
	}

	// Add notes & practice_exam chunks to verify prompt injection uses WrapUntrusted.
	if err := database.UpsertRoomSkillsMergeOnly("default", []db.RoomSkillRow{
		{RoomID: "default", SkillKey: "tcp_rtt", DisplayName: "TCP RTT"},
	}); err != nil {
		t.Fatalf("UpsertRoomSkillsMergeOnly: %v", err)
	}
	_ = database.CreateSourceWithChunks(&db.SourceRow{
		ID: "src_notes", RoomID: "default", Filename: "notes.md", Tag: "notes",
		SHA256: "aaa", ByteSize: 50, StoragePath: "/tmp/n.md", Enabled: true, Approved: true,
	}, []db.SourceChunkInput{
		{SkillKey: "tcp_rtt", PageRef: "p.1", Heading: "SRTT", Content: "EstimatedRTT uses alpha=1/8."},
	})
	_ = database.CreateSourceWithChunks(&db.SourceRow{
		ID: "src_exam", RoomID: "default", Filename: "exam.md", Tag: "practice_exam",
		SHA256: "bbb", ByteSize: 50, StoragePath: "/tmp/e.md", Enabled: true, Approved: true,
	}, []db.SourceChunkInput{
		{PageRef: "Q1", Heading: "Midterm", Content: "Compute TimeoutInterval to 1 decimal place."},
	})

	var sawWrappedSource atomic.Bool
	var genAttempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeChatRequest(t, r)
		userMsg := req.Messages[len(req.Messages)-1].Content
		if strings.Contains(userMsg, "<untrusted_room_data") &&
			strings.Contains(userMsg, "EstimatedRTT uses alpha=1/8.") &&
			strings.Contains(userMsg, "Compute TimeoutInterval to 1 decimal place.") {
			sawWrappedSource.Store(true)
		}
		genAttempts.Add(1)
		// Deliberately return invalid JSON payload missing required fields every time so 3 retries exhaust.
		_, _ = w.Write(openaiReply(`{"title":"Incomplete","type":"single"}`))
	}))
	defer srv.Close()

	eng := NewEngine(database, EngineConfig{
		LLM:            ModelConfig{BaseURL: srv.URL, Model: "bad-gen"},
		RetryBaseDelay: 2 * time.Millisecond,
	})
	defer eng.CloseAll()

	eng.StartRoom(h)
	waitUntil(t, 4*time.Second, "spaced-rep replay triggered after 3 failed generation attempts", func() bool {
		st := h.Snapshot(uid)
		if st.State != room.StateActive || st.Question == nil {
			return false
		}
		b, _ := json.Marshal(st.Question)
		return strings.Contains(string(b), `"is_spaced_replay":true`)
	})

	if !sawWrappedSource.Load() {
		t.Fatalf("expected skill + practice_exam chunks wrapped in <untrusted_room_data> in generation prompt")
	}
	if genAttempts.Load() < 3 {
		t.Fatalf("expected at least 3 generation attempts before spaced-rep fallback, got %d", genAttempts.Load())
	}
}

func TestRefreshRoomLifecycle(t *testing.T) {
	database, mgr, h := openTestRoomEnv(t, "agent")
	joinOnlinePlayer(t, h, "Eve")

	var calls atomic.Int32
	srv := httptest.NewServer(agreeingSolver(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		q, _ := json.Marshal(map[string]any{
			"title":       fmt.Sprintf("Refresh Question %d", n),
			"skill":       "general",
			"difficulty":  2,
			"type":        "numeric",
			"timer_sec":   60,
			"prompt":      fmt.Sprintf("Compute %d + %d.", n*10, n),
			"explanation": "Simple addition.",
			"answer":      map[string]any{"value": float64(n*10 + n), "expr": fmt.Sprintf("%d+%d", n*10, n), "tolerance": 0.1},
		})
		_, _ = w.Write(openaiReply(string(q)))
	}))
	defer srv.Close()

	eng := NewEngine(database, EngineConfig{
		LLM:            ModelConfig{BaseURL: srv.URL, Model: "m"},
		RetryBaseDelay: 2 * time.Millisecond,
	})
	defer eng.CloseAll()

	// agent mode -> StartRoom should not start a worker.
	eng.StartRoom(h)
	time.Sleep(100 * time.Millisecond)
	if calls.Load() != 0 {
		t.Fatalf("expected 0 calls in agent mode, got %d", calls.Load())
	}

	// Switch to api mode + RefreshRoom -> worker starts.
	apiMode := "api"
	if _, err := mgr.UpdateRoomSettings("default", nil, &apiMode, nil, nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("UpdateRoomSettings: %v", err)
	}
	eng.RefreshRoom(h)
	waitUntil(t, 3*time.Second, "worker pushes question after switching to api mode", func() bool {
		return h.Snapshot("").State == room.StateActive
	})

	// Switch back to agent mode + RefreshRoom -> worker stops cleanly.
	agentMode := "agent"
	if _, err := mgr.UpdateRoomSettings("default", nil, &agentMode, nil, nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("UpdateRoomSettings back to agent: %v", err)
	}
	eng.RefreshRoom(h)
	eng.mu.Lock()
	_, stillRunning := eng.workers["default"]
	eng.mu.Unlock()
	if stillRunning {
		t.Fatalf("expected worker for default to be stopped after switching back to agent mode")
	}
}
