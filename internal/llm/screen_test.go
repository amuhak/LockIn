package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/question"
	"github.com/amuhak/lockin/internal/room"
)

func TestScreenQuestion(t *testing.T) {
	reply := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeChatRequest(t, r)
		if req.ReasoningBudget == nil || *req.ReasoningBudget != 0 {
			t.Error("the quick check must ask for no thinking")
		}
		if comparing := strings.HasPrefix(req.Messages[0].Content, "Compare"); comparing != strings.Contains(req.Messages[1].Content, "2. Old two") {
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
		{"busywork, even on the last try", `{"level":4,"repeats":0,"work":"Add ten prices.","verdict":"busywork"}`, 4, true, "Add ten prices."},
		{"worthwhile", `{"level":4,"repeats":0,"work":"None.","verdict":"worthwhile"}`, 4, false, ""},
		{"repeat", `{"route":"r","level":4,"repeats":2}`, 4, false, "Old two"},
		{"repeat on the last try", `{"route":"r","level":4,"repeats":2}`, 4, true, ""},
		{"repeat number out of range", `{"route":"r","level":4,"repeats":9}`, 4, false, ""},
		{"no usable reply", `sorry`, 4, false, ""},
	} {
		reply = c.reply
		got := eng.screenQuestion(context.Background(), cfg, "default", q, c.level, false, []string{"Old one", "Old two"}, c.lastTry)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestInterviewRoomsGetTheirOwnRules(t *testing.T) {
	prompt := func(interview bool) string {
		return buildGenerationMessages(generationPromptInput{RoomTitle: "Quant Dev", Settings: room.QuestionSettings{
			QuestionTypes: []string{"single"}, Difficulty: "4", Interview: interview,
		}})[1].Content
	}
	exam, interview := prompt(false), prompt(true)
	if !strings.Contains(exam, hardQuestionRules) || strings.Contains(exam, interviewQuestionRules) {
		t.Error("an exam room at level 4 needs the hard rules only")
	}
	if strings.Contains(exam, examQuestionRules) || strings.Contains(interview, examQuestionRules) {
		t.Error("the exam rules are for the lower levels of exam rooms")
	}
	if low := buildGenerationMessages(generationPromptInput{Settings: room.QuestionSettings{QuestionTypes: []string{"single"}, Difficulty: "3"}})[1].Content; !strings.Contains(low, examQuestionRules) || strings.Contains(low, hardQuestionRules) {
		t.Error("an exam room at level 3 needs the exam rules only")
	}
	for d, want := range map[string]bool{"1": true, "2": true, "3": false} {
		for _, iv := range []bool{true, false} {
			got := buildGenerationMessages(generationPromptInput{Settings: room.QuestionSettings{QuestionTypes: []string{"single"}, Difficulty: d, Interview: iv}})[1].Content
			if strings.Contains(got, beginnerRule) != want {
				t.Errorf("level %s, interview %v: explains terms = %v, want %v", d, iv, !want, want)
			}
		}
	}
	if strings.Contains(interview, hardQuestionRules) || !strings.Contains(interview, interviewQuestionRules) {
		t.Error("an interview room needs the interview rules only")
	}
	if !strings.Contains(interview, question.LevelRule(4, true)) || !strings.Contains(interview, "Quant Dev") {
		t.Errorf("missing the interview level or the room's title:\n%s", interview)
	}
}

func TestFreshStartDropsTheDraft(t *testing.T) {
	base := []ChatMessage{{Role: "system", Content: "S"}, {Role: "user", Content: "U"}}
	q := &question.QuestionPayload{Title: "Sort costs", Prompt: "Add up\n\nthese costs."}
	got := appendFreshStart(appendRetryFeedback(base, "OLD JSON", "bad key"), q, "busywork", "the angle")
	if len(got) != 2 || strings.Contains(got[1].Content, "OLD JSON") {
		t.Fatalf("the draft is still there: %+v", got)
	}
	for _, want := range []string{"U", `"Sort costs"`, "Add up these costs.", "busywork", "different idea"} {
		if !strings.Contains(got[1].Content, want) {
			t.Errorf("missing %q in %q", want, got[1].Content)
		}
	}
}

func TestEarlierQuestionsComeFromTheRoomAndTheSkill(t *testing.T) {
	database, _, h := openTestRoomEnv(t, "agent")
	eng := NewEngine(database, EngineConfig{})
	defer eng.CloseAll()
	ann, bo := joinOnlinePlayer(t, h, "Ann"), joinOnlinePlayer(t, h, "Bo")
	pushAndAnswer(t, h, ann, bo)
	got := eng.earlierQuestions("default", "whatever", "")
	if len(got) != 1 || !strings.Contains(got[0], "[solution: ") {
		t.Errorf("earlier questions = %q", got)
	}

	// Ann missed it, so she may get the idea again; Bo had it right.
	waitUntil(t, 3*time.Second, "the reveal", func() bool { return h.Snapshot(ann).State == room.StateRevealed })
	n := func(learner string) (int, int) {
		return len(eng.earlierQuestions("default", "eig", learner)), len(eng.recentSkillStems("default", "eig", learner))
	}
	if a, b := n(ann); a != 0 || b != 0 {
		t.Errorf("Ann's open miss counts as asked before (%d, %d)", a, b)
	}
	if a, b := n(bo); a != 1 || b != 1 {
		t.Errorf("Bo's right answer does not count as asked before (%d, %d)", a, b)
	}
	// Once she gets a later question on the skill right, both count for her too.
	id, err := database.InsertQuestion(&db.QuestionInput{RoomID: "default", Status: "revealed", SkillKey: "eig", QType: "numeric", Title: "Later", PayloadJSON: `{"prompt":"And 41 + 2?"}`, DedupSignature: "later"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.SQL().Exec(`INSERT INTO submissions (question_id, user_id, answer_json, score, submitted_at) VALUES (?, ?, '{}', 1, 0)`, id, ann); err != nil {
		t.Fatal(err)
	}
	if a, b := n(ann); a != 2 || b != 2 {
		t.Errorf("after a right answer Ann's miss still does not count (%d, %d)", a, b)
	}
}
