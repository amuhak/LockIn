package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/question"
	"github.com/amuhak/lockin/internal/room"
	"github.com/amuhak/lockin/internal/usage"
)

type usageLog struct {
	mu   sync.Mutex
	recs []usage.Record
}

func (u *usageLog) RecordUsage(r usage.Record) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.recs = append(u.recs, r)
}

func (u *usageLog) purpose(p string) []usage.Record {
	u.mu.Lock()
	defer u.mu.Unlock()
	var out []usage.Record
	for _, r := range u.recs {
		if r.Purpose == p {
			out = append(out, r)
		}
	}
	return out
}

func (u *usageLog) all() []usage.Record {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]usage.Record(nil), u.recs...)
}

// replyUsage is openaiReply with a usage object.
func replyUsage(content string, prompt, completion int) []byte {
	b, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{{"message": map[string]string{"role": "assistant", "content": content}}},
		"usage":   map[string]int{"prompt_tokens": prompt, "completion_tokens": completion, "total_tokens": prompt + completion},
	})
	return b
}

func numericQuestionJSON() string {
	b, _ := json.Marshal(map[string]any{
		"title": "Usage Q", "skill": "eig", "difficulty": 2, "type": "numeric", "timer_sec": 60,
		"prompt": "Compute 6*7.", "explanation": "Multiply.",
		"answer": map[string]any{"value": 42, "expr": "6*7", "tolerance": 0.01},
	})
	return string(b)
}

func mustChoiceQuestion(t *testing.T) *question.QuestionPayload {
	t.Helper()
	return &question.QuestionPayload{
		Title: "Handshake", Type: "single", Prompt: "Which flag opens a TCP connection?",
		Options: []question.Option{{ID: "A", Text: "SYN"}, {ID: "B", Text: "FIN"}, {ID: "C", Text: "RST"}, {ID: "D", Text: "URG"}},
		Correct: []string{"A"},
	}
}

func TestUsageTaggedForGeneration(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decodeChatRequest(t, r)
		_, _ = w.Write(replyUsage(numericQuestionJSON(), 321, 123))
	}))
	defer srv.Close()

	database, _, h := openTestRoomEnv(t, "api")
	eng := NewEngine(database, EngineConfig{LLM: ModelConfig{BaseURL: srv.URL, Model: "gen-model"}, RetryBaseDelay: 2 * time.Millisecond})
	defer eng.CloseAll()
	log := &usageLog{}
	eng.Client().SetUsageSink(log)
	eng.StartRoom(h)
	joinOnlinePlayer(t, h, "Alice")

	waitUntil(t, 4*time.Second, "a generation call is recorded", func() bool { return len(log.purpose(usage.PurposeGenerate)) > 0 })
	got := log.purpose(usage.PurposeGenerate)[0]
	want := usage.Record{Tag: usage.Tag{RoomID: "default", Purpose: usage.PurposeGenerate}, Model: "gen-model", PromptTokens: 321, CompletionTokens: 123, OK: true}
	if got != want {
		t.Fatalf("record = %+v, want %+v (shared generation has a room but no user)", got, want)
	}
}

func TestUsageTaggedForVerifier(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decodeChatRequest(t, r)
		_, _ = w.Write(replyUsage(`{"correct":["A"]}`, 50, 5))
	}))
	defer srv.Close()
	client := NewClient(1)
	log := &usageLog{}
	client.SetUsageSink(log)

	q := mustChoiceQuestion(t)
	if _, _, err := verifyChoiceQuestion(context.Background(), client, "room-v", ModelConfig{BaseURL: srv.URL, Model: "ver"}, q); err != nil {
		t.Fatal(err)
	}
	recs := log.all()
	if len(recs) != 1 || recs[0].Purpose != usage.PurposeVerify || recs[0].RoomID != "room-v" || recs[0].UserID != "" || recs[0].PromptTokens != 50 {
		t.Fatalf("records = %+v, want one verify row for room-v", recs)
	}
}

func TestUsageTaggedForClarifyGradeAndDiagnosis(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeChatRequest(t, r)
		sys := req.Messages[0].Content
		user := req.Messages[len(req.Messages)-1].Content
		switch {
		case strings.Contains(sys, "rubric grader"):
			uid := ""
			if i := strings.Index(user, `user_id="`); i >= 0 {
				rest := user[i+len(`user_id="`):]
				uid = rest[:strings.IndexByte(rest, '"')]
			}
			g, _ := json.Marshal(map[string]any{"grades": []map[string]any{{"user_id": uid, "score": 0.2, "feedback": "Thin."}}})
			_, _ = w.Write(replyUsage(string(g), 700, 70))
		case strings.Contains(sys, "study tutor"):
			_, _ = w.Write(replyUsage("Because the gap shrinks.", 400, 40))
		case strings.Contains(sys, "diagnose why one learner"):
			_, _ = w.Write(replyUsage(`{"diagnosis":"Confuses decrease with increase here"}`, 300, 30))
		default:
			t.Errorf("unexpected prompt: %.60s", sys)
			http.Error(w, "unexpected", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	database, _, h := openTestRoomEnv(t, "api")
	uid := joinOnlinePlayer(t, h, "Clara")
	shortQ := func(title string) []byte {
		b, _ := json.Marshal(map[string]any{
			"title": title, "skill": "tcp_aimd", "difficulty": 3, "type": "short_answer", "timer_sec": 60,
			"prompt": "Explain " + title + ".", "rubric": []string{"Mentions additive increase"},
			"sample_answer": "Additive increase.", "grading_mode": "ai", "explanation": "Equal steps.",
		})
		return b
	}
	first, err := h.PushQuestion(shortQ("AIMD fairness"))
	if err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{"DNS iteration", "BGP valley-free"} { // keep the buffer full: no generation calls
		if _, err := h.PushQuestion(shortQ(title)); err != nil {
			t.Fatal(err)
		}
	}

	eng := NewEngine(database, EngineConfig{LLM: ModelConfig{BaseURL: srv.URL, Model: "m"}, RetryBaseDelay: 2 * time.Millisecond})
	defer eng.CloseAll()
	log := &usageLog{}
	eng.Client().SetUsageSink(log)
	eng.StartRoom(h)

	if err := h.LockIn(uid, room.AnswerInput{QuestionID: first.ID, Text: "Not sure."}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 4*time.Second, "graded", func() bool { return h.Snapshot(uid).State == room.StateRevealed })
	if _, err := h.PostClarify(uid, first.ID, "Why does the gap shrink?", false); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 4*time.Second, "clarify, grade and diagnosis recorded", func() bool {
		return len(log.purpose(usage.PurposeClarify)) > 0 && len(log.purpose(usage.PurposeGrade)) > 0 && len(log.purpose(usage.PurposeDiagnose)) > 0
	})

	grade := log.purpose(usage.PurposeGrade)[0]
	if grade.RoomID != "default" || grade.UserID != "" || grade.PromptTokens != 700 || grade.CompletionTokens != 70 || !grade.OK {
		t.Errorf("grade record = %+v (one call grades every learner: room, no user)", grade)
	}
	clarify := log.purpose(usage.PurposeClarify)[0]
	if clarify.RoomID != "default" || clarify.UserID != uid || clarify.PromptTokens != 400 {
		t.Errorf("clarify record = %+v, want user = the asker %q", clarify, uid)
	}
	diag := log.purpose(usage.PurposeDiagnose)[0]
	if diag.RoomID != "default" || diag.UserID != uid || diag.PromptTokens != 300 {
		t.Errorf("diagnose record = %+v, want user = the diagnosed learner %q", diag, uid)
	}
}

func TestUsageTaggedForSkillIndexing(t *testing.T) {
	database, _, _ := openTestRoomEnv(t, "api")
	seedIndexSource(t, database, "src_usage", 3)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeChatRequest(t, r)
		user := req.Messages[len(req.Messages)-1].Content
		var as []map[string]any
		for _, m := range chunkIDRe.FindAllStringSubmatch(user, -1) {
			id := 0
			for _, c := range m[1] {
				id = id*10 + int(c-'0')
			}
			as = append(as, map[string]any{"chunk_id": id, "skill_keys": []string{"routing"}})
		}
		b, _ := json.Marshal(map[string]any{
			"skills": []map[string]string{{"skill_key": "routing", "display_name": "Routing"}}, "assignments": as,
		})
		_, _ = w.Write(replyUsage(string(b), 80, 8))
	}))
	defer srv.Close()

	eng := NewEngine(database, EngineConfig{LLM: ModelConfig{BaseURL: srv.URL, Model: "idx"}})
	log := &usageLog{}
	eng.Client().SetUsageSink(log)
	ctx := usage.With(context.Background(), usage.Tag{UserID: "uploader-1"})
	if err := eng.IndexSource(ctx, "default", "src_usage"); err != nil {
		t.Fatal(err)
	}
	recs := log.purpose(usage.PurposeIndexSource)
	if len(recs) != 1 {
		t.Fatalf("records = %+v, want one index_source row", log.all())
	}
	if r := recs[0]; r.RoomID != "default" || r.UserID != "uploader-1" || r.PromptTokens != 80 || r.CompletionTokens != 8 {
		t.Errorf("record = %+v", r)
	}
}

func TestUsageBenchTag(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decodeChatRequest(t, r)
		_, _ = w.Write(replyUsage(numericQuestionJSON(), 10, 2))
	}))
	defer srv.Close()
	client := NewClientWithRetryDelay(1, time.Millisecond)
	log := &usageLog{}
	client.SetUsageSink(log)
	if _, err := RunBenchWithClient(context.Background(), client, ModelConfig{BaseURL: srv.URL, Model: "b"}, 1); err != nil {
		t.Fatal(err)
	}
	recs := log.all()
	if len(recs) == 0 || recs[0].Purpose != usage.PurposeBench || recs[0].RoomID != "" {
		t.Fatalf("records = %+v, want bench rows with no room", recs)
	}
}

func TestUsageEveryAttemptCountedAndMissingUsageIsZero(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch n.Add(1) {
		case 1:
			http.Error(w, "overloaded", http.StatusServiceUnavailable)
		case 2:
			_, _ = w.Write(openaiReply("no usage object here")) // server omits usage
		case 3:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"odd usage"}}],"usage":"n/a"}`))
		case 4:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"float usage"}}],"usage":{"prompt_tokens":12.0,"completion_tokens":null}}`))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":""}}],"usage":{"prompt_tokens":5,"completion_tokens":1}}`))
		}
	}))
	defer srv.Close()
	client := NewClientWithRetryDelay(1, time.Millisecond)
	log := &usageLog{}
	client.SetUsageSink(log)
	cfg := ModelConfig{BaseURL: srv.URL, Model: "m"}
	ctx := usage.With(context.Background(), usage.Tag{RoomID: "r", UserID: "u", Purpose: usage.PurposeClarify})
	msgs := []ChatMessage{{Role: "user", Content: "hi"}}

	for i, want := range []string{"no usage object here", "odd usage", "float usage"} {
		got, err := client.ChatCompletion(ctx, "r", cfg, msgs, 0, 10)
		if err != nil || got != want {
			t.Fatalf("call %d = %q, %v; want %q", i, got, err, want)
		}
	}
	recs := log.all()
	if len(recs) != 4 {
		t.Fatalf("got %d records, want 4 (503 retry + three answers): %+v", len(recs), recs)
	}
	for i, ok := range []bool{false, true, true, true} {
		if recs[i].OK != ok {
			t.Errorf("record %d ok = %v, want %v", i, recs[i].OK, ok)
		}
		if recs[i].Tag != (usage.Tag{RoomID: "r", UserID: "u", Purpose: usage.PurposeClarify}) {
			t.Errorf("record %d tag = %+v", i, recs[i].Tag)
		}
	}
	if recs[1].PromptTokens != 0 || recs[2].PromptTokens != 0 || recs[3].PromptTokens != 12 || recs[3].CompletionTokens != 0 {
		t.Errorf("tokens = %+v, want 0 when usage is missing or malformed", recs)
	}

	// A reply that burns tokens but is unusable still counts, marked not ok.
	n.Store(4)
	if _, err := client.ChatCompletion(ctx, "r", ModelConfig{BaseURL: srv.URL, Model: "m"}, msgs, 0, 10); err == nil {
		t.Fatal("empty content should fail")
	}
	last := log.all()
	for _, r := range last[4:] {
		if r.OK || r.PromptTokens != 5 {
			t.Errorf("empty-content record = %+v, want ok=false with its 5 prompt tokens", r)
		}
	}
}

type panicSink struct{}

func (panicSink) RecordUsage(usage.Record) { panic("sink exploded") }

func TestUsageRecordingFailureNeverFailsTheCall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(replyUsage("fine", 1, 1))
	}))
	defer srv.Close()
	cfg := ModelConfig{BaseURL: srv.URL, Model: "m"}
	msgs := []ChatMessage{{Role: "user", Content: "hi"}}

	client := NewClient(1)
	client.SetUsageSink(panicSink{})
	if got, err := client.ChatCompletion(context.Background(), "r", cfg, msgs, 0, 10); err != nil || got != "fine" {
		t.Fatalf("panicking sink: %q, %v", got, err)
	}

	closed, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	_ = closed.Close() // every insert now errors
	client2 := NewClient(1)
	client2.SetUsageSink(closed)
	if got, err := client2.ChatCompletion(context.Background(), "r", cfg, msgs, 0, 10); err != nil || got != "fine" {
		t.Fatalf("closed-DB sink: %q, %v", got, err)
	}
}

func TestUsageEngineWritesRowsToDB(t *testing.T) {
	srv := httptest.NewServer(agreeingSolver(func(w http.ResponseWriter, r *http.Request) {
		decodeChatRequest(t, r)
		_, _ = w.Write(replyUsage(numericQuestionJSON(), 100, 10))
	}))
	defer srv.Close()
	database, _, h := openTestRoomEnv(t, "api")
	eng := NewEngine(database, EngineConfig{LLM: ModelConfig{BaseURL: srv.URL, Model: "m"}})
	defer eng.CloseAll()
	eng.StartRoom(h)
	joinOnlinePlayer(t, h, "Alice")
	waitUntil(t, 4*time.Second, "usage rows in the DB", func() bool {
		st, err := database.GetAdminStats()
		return err == nil && len(st.Totals) > 0 && slices.ContainsFunc(st.Totals, func(u db.PurposeTokens) bool { return u.Purpose == "generate" && u.PromptTokens >= 100 })
	})
	st, _ := database.GetAdminStats()
	if len(st.Rooms) != 1 || st.Rooms[0].RoomID != "default" || st.Rooms[0].PromptTokens < 100 {
		t.Fatalf("rooms = %+v, want the default room with its generation tokens", st.Rooms)
	}
}
