package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"github.com/amuhak/lockin/internal/question"
	"github.com/amuhak/lockin/internal/usage"
)

const (
	// earlierRoomQuestions and earlierSkillQuestions bound the list a new question is compared with.
	earlierRoomQuestions  = 16
	earlierSkillQuestions = 6
)

// screenPrompt rates a new question and compares it with earlier ones. Without thinking it takes a
// few seconds. Measured on 106 questions with blind grades: none of those it
// put at level 2 was rated hard, so rejecting them is safe. It rarely says 5 and cannot tell 4
// from 5.
const screenPrompt = `Rate how hard a quiz question is for someone who has studied the topic well and works with pen and paper. Levels:
1 = recall: one fact, definition or lookup, answered at once.
2 = direct use: one idea or formula applied to the given data, or a short procedure followed step by step. Many steps, long code or big numbers do not raise the level.
3 = exam problem: must choose the method or join two ideas, with no surprise once the method is chosen.
4 = interview problem: the obvious first approach fails or gives a tempting wrong answer, and one real insight is needed.
5 = expert: several insights that depend on each other; most strong candidates would not finish it.
First name the shortest route to the answer, then what a prepared learner would get wrong. If the prompt or the options give the idea away, rate it lower. Be strict: most questions are 2 or 3.
Then compare it with the numbered earlier questions. It repeats one of them if it is the same problem in new clothes: the same steps lead to the answer, and only the story, numbers, names or wording differ. It does not repeat one that tests the same idea from another angle, such as asking for another quantity, going backwards from the result, or a case where the idea fails. Sharing a topic or a formula is not enough.
Output ONLY valid JSON: {"route": "one sentence", "trap": "one sentence, or none", "level": 1-5, "repeats": number of the earlier question, or 0}`

// earlierQuestions lists the gist of questions already asked, for screenQuestion: the latest in the
// room, since clones also turn up under another skill's name, and the latest on skill.
func (e *Engine) earlierQuestions(roomID, skill string) []string {
	if e.db == nil {
		return nil
	}
	rows, err := e.db.ListEarlierQuestions(roomID, skill, earlierRoomQuestions, earlierSkillQuestions)
	if err != nil {
		log.Printf("lockin: room %s: %v", roomID, err)
		return nil
	}
	oneLine := func(s string, n int) string { return truncateChars(strings.Join(strings.Fields(s), " "), n) }
	out := make([]string, len(rows))
	for i, q := range rows {
		out[i] = fmt.Sprintf("%s: %s [solution: %s]", oneLine(q.Title, 100), oneLine(q.Prompt, 180), oneLine(q.Explanation, 160))
	}
	return out
}

// screenQuestion returns why a new question should not be served, or "": it is far from the wanted
// level, or it is an earlier question in new clothes. On the last try a question at the wrong level
// passes, since that beats no question. When the check itself fails the question passes too.
func (e *Engine) screenQuestion(ctx context.Context, cfg EngineConfig, roomID string, q *question.QuestionPayload, level int, earlier []string, lastTry bool) string {
	model := pickVerifierOrLLM(cfg)
	model.NoThinking = true
	var u strings.Builder
	u.WriteString("Earlier questions:\n")
	for i, s := range earlier {
		fmt.Fprintf(&u, "%d. %s\n", i+1, s)
	}
	if len(earlier) == 0 {
		u.WriteString("none\n")
	}
	u.WriteString("\nQuestion to rate:\n" + disputedQuestionJSON(q))
	raw, _, err := e.client.ChatCompletionJSON(usage.With(ctx, usage.Tag{RoomID: roomID, Purpose: usage.PurposeVerify}), roomID, model, []ChatMessage{
		{Role: "system", Content: screenPrompt},
		{Role: "user", Content: u.String()},
	}, 0.2, 600)
	var r struct {
		Route   string `json:"route"`
		Level   int    `json:"level"`
		Repeats int    `json:"repeats"`
	}
	if err == nil {
		err = json.Unmarshal(raw, &r)
	}
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("lockin: room %s: difficulty check skipped: %v", roomID, err)
		}
		return ""
	}
	if r.Repeats > 0 && r.Repeats <= len(earlier) {
		return "it repeats an earlier question in new clothes: " + truncateChars(earlier[r.Repeats-1], 200) + " Ask something that needs different steps."
	}
	if lastTry || r.Level < 1 || r.Level > 5 {
		return ""
	}
	// The rating is coarse, so only a clear miss counts. Level 5 is held to the same bar as 4.
	switch want := min(level, hardLevel); {
	case r.Level <= want-2:
		return fmt.Sprintf("too easy: a reviewer rates it level %d and level %d is wanted. The whole solution is: %s Write one where that kind of direct route does not work.", r.Level, level, truncateChars(r.Route, 200))
	case r.Level >= want+2:
		return fmt.Sprintf("too hard: a reviewer rates it level %d and level %d is wanted. Write a simpler one.", r.Level, level)
	}
	return ""
}
