package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/question"
)

// agreeingSolver answers the blind numeric check with the key of the last question gen wrote.
func agreeingSolver(gen http.HandlerFunc) http.Handler {
	var mu sync.Mutex
	last := "0"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return // the client went away, as when a test ends mid-call
		}
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(string(body), "referee for a disputed") {
			_, _ = w.Write(openaiReply(`{"why":"checks out","key":"right"}`))
			return
		}
		if strings.Contains(string(body), "Rate how hard a quiz question is") || strings.Contains(string(body), "Compare a new quiz question") || strings.Contains(string(body), `verdict\": \"worthwhile`) {
			_, _ = w.Write(openaiReply(`{"route":"r","trap":"none","level":2,"repeats":0}`))
			return
		}
		if strings.Contains(string(body), "blind answer-key verifier") {
			_, _ = w.Write(openaiReply(`{"value":` + last + `}`))
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		rec := httptest.NewRecorder()
		gen(rec, r)
		if m := regexp.MustCompile(`value\\":([0-9.]+)`).FindStringSubmatch(rec.Body.String()); m != nil {
			last = m[1]
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	})
}

func numericQuestion(tol float64) *question.QuestionPayload {
	return &question.QuestionPayload{
		Title: "Correlation", Type: "numeric", Prompt: "Correlation of X and Y?",
		Explanation: "secret working",
		Answer:      &question.NumericAnswer{Value: 0.5071, Expr: "6/sqrt(140)", Tolerance: tol},
	}
}

func TestVerifyNumericQuestion(t *testing.T) {
	cases := []struct {
		name, reply string
		ok          bool
		hint        string
	}{
		{"agrees within tolerance", `{"value":0.5099}`, true, ""},
		{"disagrees", `{"value":0.676123}`, false, "0.676123"},
		{"no unique answer", `{"value":null}`, false, "no unique answer"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				req := decodeChatRequest(t, r)
				user := req.Messages[len(req.Messages)-1].Content
				for _, leak := range []string{"0.5071", "sqrt(140)", "secret working"} {
					if strings.Contains(user, leak) {
						t.Errorf("verifier was shown the key: %s", user)
					}
				}
				_, _ = w.Write(openaiReply(c.reply))
			}))
			defer srv.Close()
			ok, hint, err := verifyNumericQuestion(context.Background(), NewClient(1), "r", ModelConfig{BaseURL: srv.URL, Model: "m"}, numericQuestion(0.005))
			if err != nil || ok != c.ok || !strings.Contains(hint, c.hint) {
				t.Fatalf("ok=%v hint=%q err=%v", ok, hint, err)
			}
		})
	}
}

func TestVerifyChoiceRejectsWhenNoOptionIsRight(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if sys := decodeChatRequest(t, r).Messages[0].Content; !strings.Contains(sys, `{"correct": []}`) {
			t.Errorf("verifier is not told it may reject every option: %s", sys)
		}
		_, _ = w.Write(openaiReply(`{"correct":[]}`))
	}))
	defer srv.Close()
	ok, hint, err := verifyChoiceQuestion(context.Background(), NewClient(1), "r", ModelConfig{BaseURL: srv.URL, Model: "m"}, mustChoiceQuestion(t))
	if err != nil || ok || !strings.Contains(hint, "no correct option") {
		t.Fatalf("ok=%v hint=%q err=%v", ok, hint, err)
	}
}

func TestPickType(t *testing.T) {
	all := []string{"single", "multiple", "numeric", "ordering"}
	if got := pickType(all, []string{"numeric", "single", "numeric", "single"}); got != "multiple" {
		t.Errorf("after only single and numeric: %q, want multiple", got)
	}
	// Followed for a long run, every type appears and the common ones lead.
	var recent []string
	count := map[string]int{}
	for range 60 {
		p := pickType(all, recent[:min(len(recent), typeWindow)])
		count[p]++
		recent = append([]string{p}, recent...)
	}
	for _, ty := range all {
		if count[ty] < 8 {
			t.Errorf("type %s used %d times in 60", ty, count[ty])
		}
	}
	if count["single"] <= count["multiple"] || count["multiple"] <= count["numeric"] {
		t.Errorf("the choice types should lead: %v", count)
	}
}

// A skill the brain cannot write a new question on must not be picked again straight away.
func TestExhaustedSkillRests(t *testing.T) {
	database, _, h := openTestRoomEnv(t, "api")
	if err := database.UpsertRoomSkillsMergeOnly("default", []db.RoomSkillRow{
		{RoomID: "default", SkillKey: "stuck", DisplayName: "Stuck"},
		{RoomID: "default", SkillKey: "fine", DisplayName: "Fine"},
	}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeChatRequest(t, r)
		if strings.Contains(req.Messages[0].Content, "referee for a disputed") {
			_, _ = w.Write(openaiReply(`{"why":"checks out","key":"right"}`))
			return
		}
		if strings.Contains(req.Messages[0].Content, "blind answer-key verifier") {
			_, _ = w.Write(openaiReply(`{"value":4}`))
			return
		}
		user := req.Messages[1].Content
		skill := strings.Fields(strings.SplitN(user, "Target skill_key: ", 2)[1])[0]
		mu.Lock()
		asked = append(asked, skill)
		mu.Unlock()
		if skill == "stuck" {
			_, _ = w.Write(openaiReply(`{"title":"broken"}`))
			return
		}
		b, _ := json.Marshal(map[string]any{
			"title": "Two plus two", "skill": skill, "difficulty": 2, "type": "numeric", "timer_sec": 60,
			"prompt": "What is two plus two?", "explanation": "Counting on from two gives four.",
			"answer": map[string]any{"value": 4, "expr": "2+2", "tolerance": 0.01},
		})
		_, _ = w.Write(openaiReply(string(b)))
	}))
	defer srv.Close()

	eng := NewEngine(database, EngineConfig{LLM: ModelConfig{BaseURL: srv.URL, Model: "m"}, RetryBaseDelay: time.Millisecond})
	defer eng.CloseAll()
	joinOnlinePlayer(t, h, "Alice")
	eng.restSkill("default", "fine") // so "stuck" is certain to be tried first
	eng.StartRoom(h)

	waitUntil(t, 15*time.Second, "a question on the other skill", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.Contains(asked, "fine") || len(asked) > 12
	})
	mu.Lock()
	defer mu.Unlock()
	if !slices.Contains(asked, "stuck") || !slices.Contains(asked, "fine") {
		t.Fatalf("skills asked: %v; want the stuck one first, then the other", asked)
	}
}

func TestPromptListsEarlierQuestionsOnTheSkill(t *testing.T) {
	msgs := buildGenerationMessages(generationPromptInput{
		SkillStems: []string{"Smallest number of trees N"},
		PreferType: "ordering",
	})
	if u := msgs[1].Content; !strings.Contains(u, "Smallest number of trees N") || !strings.Contains(u, "DIFFERENT idea") {
		t.Fatalf("prompt lacks the earlier question: %s", u)
	}
}

func TestGeneratedSkillUsesTheRoomsKey(t *testing.T) {
	database, _, _ := openTestRoomEnv(t, "agent")
	if err := database.UpsertRoomSkillsMergeOnly("default", []db.RoomSkillRow{
		{RoomID: "default", SkillKey: "undefined_behaviour", DisplayName: "Undefined Behaviour"},
		{RoomID: "default", SkillKey: "cache_geometry", DisplayName: "Cache Geometry: Lines, Sets and Ways"},
	}); err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(database, EngineConfig{})
	defer eng.CloseAll()
	for in, want := range map[string]string{
		"undefined_behaviour":                  "undefined_behaviour",
		"Undefined Behaviour":                  "undefined_behaviour",
		"cache geometry: lines, sets and ways": "cache_geometry",
		"Brand New-Topic":                      "brand_new_topic",
		"\u6982\u7387":                         "\u6982\u7387",
	} {
		raw, _ := json.Marshal(map[string]any{"skill": in, "answer": map[string]any{"value": 0.1}})
		var got struct {
			Skill  string
			Answer struct{ Value float64 }
		}
		if err := json.Unmarshal(eng.withSkillKey("default", raw), &got); err != nil || got.Skill != want || got.Answer.Value != 0.1 {
			t.Errorf("%q -> %+v (err %v), want %q", in, got, err, want)
		}
	}
	if got := eng.withSkillKey("default", []byte("not json")); string(got) != "not json" {
		t.Errorf("broken JSON changed to %q", got)
	}
}
