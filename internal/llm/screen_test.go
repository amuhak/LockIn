package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/question"
)

func TestScreenQuestion(t *testing.T) {
	reply := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeChatRequest(t, r)
		if req.ReasoningBudget == nil || *req.ReasoningBudget != 0 {
			t.Error("the quick check must ask for no thinking")
		}
		if rating := strings.HasPrefix(req.Messages[0].Content, "Rate how hard"); rating == strings.Contains(req.Messages[1].Content, "2. Old two") {
			t.Errorf("only the comparison should list the earlier questions:\n%s", req.Messages[1].Content)
		}
		_, _ = w.Write(openaiReply(reply))
	}))
	defer srv.Close()
	database, _, _ := openTestRoomEnv(t, "api")
	cfg := EngineConfig{LLM: ModelConfig{BaseURL: srv.URL, Model: "m"}, RetryBaseDelay: time.Millisecond}
	eng := NewEngine(database, cfg)
	defer eng.CloseAll()
	eng.client.SetThinkingTokens(10000)
	q := &question.QuestionPayload{Title: "T", Type: "numeric", Prompt: "P"}
	for _, c := range []struct {
		name, reply string
		level       int
		lastTry     bool
		want        string
	}{
		{"easy one at level 4", `{"route":"Use the formula.","level":2,"repeats":0}`, 4, false, "too easy"},
		{"easy one at level 5", `{"route":"Use the formula.","level":2,"repeats":0}`, 5, false, "too easy"},
		{"level 3 passes at 5: the rating rarely goes higher", `{"route":"r","level":3,"repeats":0}`, 5, false, ""},
		{"one level off passes", `{"route":"r","level":2,"repeats":0}`, 3, false, ""},
		{"hard one at level 1", `{"route":"r","level":3,"repeats":0}`, 1, false, "too hard"},
		{"wrong level on the last try", `{"route":"r","level":1,"repeats":0}`, 4, true, ""},
		{"repeat", `{"route":"r","level":4,"repeats":2}`, 4, true, "Old two"},
		{"repeat number out of range", `{"route":"r","level":4,"repeats":9}`, 4, false, ""},
		{"no usable reply", `sorry`, 4, false, ""},
	} {
		reply = c.reply
		got := eng.screenQuestion(context.Background(), cfg, "default", q, c.level, []string{"Old one", "Old two"}, c.lastTry)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestEarlierQuestionsComeFromTheRoomAndTheSkill(t *testing.T) {
	database, _, h := openTestRoomEnv(t, "agent")
	eng := NewEngine(database, EngineConfig{})
	defer eng.CloseAll()
	ann, bo := joinOnlinePlayer(t, h, "Ann"), joinOnlinePlayer(t, h, "Bo")
	pushAndAnswer(t, h, ann, bo)
	got := eng.earlierQuestions("default", "whatever")
	if len(got) != 1 || !strings.Contains(got[0], "[solution: ") {
		t.Errorf("earlier questions = %q", got)
	}
}
