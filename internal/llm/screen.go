package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"

	"github.com/amuhak/lockin/internal/question"
	"github.com/amuhak/lockin/internal/usage"
)

const (
	// earlierRoomQuestions and earlierSkillQuestions bound the list a new question is compared with.
	earlierRoomQuestions  = 16
	earlierSkillQuestions = 6
)

// levelPrompt rates a new question. Without thinking it takes a few seconds. Measured on 106
// questions with blind grades: it put 28 at level 2 and none of those was graded hard, so
// rejecting them is safe. It rarely says 5 and cannot tell 4 from 5.
const levelPrompt = `Rate how hard a quiz question is for someone who has studied the topic well and works with pen and paper. Levels:
1 = recall: one fact, definition or lookup, answered at once.
2 = direct use: one idea or formula applied to the given data, or a short procedure followed step by step. Many steps, long code or big numbers do not raise the level.
3 = exam problem: must choose the method or join two ideas, with no surprise once the method is chosen.
4 = interview problem: the obvious first approach fails or gives a tempting wrong answer, and one real insight is needed.
5 = expert: several insights that depend on each other; most strong candidates would not finish it.
First name the shortest route to the answer, then what a prepared learner would get wrong. If the prompt or the options give the idea away, rate it lower. Be strict: most questions are 2 or 3. Output ONLY valid JSON: {"route": "one sentence", "trap": "one sentence, or none", "level": 1-5}`

// repeatPrompt looks for clones, which slip past the title check. It is a separate call because
// asking both at once made the level rating more lenient. It is cautious: in a test it caught 5 of
// 16 look-alikes and flagged none of 16 unrelated questions.
const repeatPrompt = `Compare a new quiz question with the numbered earlier questions. It repeats one of them if it is the same problem in new clothes: the same steps lead to the answer, and only the story, numbers, names or wording differ. It does not repeat one that tests the same idea from another angle, such as asking for another quantity, going backwards from the result, or a case where the idea fails. Sharing a topic or a formula is not enough. First name the shortest route to the new question's answer. Output ONLY valid JSON: {"route": "one sentence", "repeats": number of the earlier question, or 0}`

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
// passes, since that beats no question. A check that fails passes too.
func (e *Engine) screenQuestion(ctx context.Context, cfg EngineConfig, roomID string, q *question.QuestionPayload, level int, earlier []string, lastTry bool) string {
	var rated, compared screenReply
	var wg sync.WaitGroup
	if !lastTry {
		wg.Go(func() { rated = e.quickCheck(ctx, cfg, roomID, levelPrompt, disputedQuestionJSON(q)) })
	}
	if len(earlier) > 0 {
		var u strings.Builder
		u.WriteString("Earlier questions:\n")
		for i, s := range earlier {
			fmt.Fprintf(&u, "%d. %s\n", i+1, s)
		}
		u.WriteString("\nNew question:\n" + disputedQuestionJSON(q))
		wg.Go(func() { compared = e.quickCheck(ctx, cfg, roomID, repeatPrompt, u.String()) })
	}
	wg.Wait()

	if n := compared.Repeats; n > 0 && n <= len(earlier) {
		return "it repeats an earlier question in new clothes: " + truncateChars(earlier[n-1], 200) + " Ask something that needs different steps."
	}
	if rated.Level < 1 || rated.Level > 5 {
		return ""
	}
	// The rating is coarse, so only a clear miss counts. Level 5 is held to the same bar as 4.
	switch want := min(level, hardLevel); {
	case rated.Level <= want-2:
		return fmt.Sprintf("too easy: a reviewer rates it level %d and level %d is wanted. The whole solution is: %s Write one where that kind of direct route does not work.", rated.Level, level, truncateChars(rated.Route, 200))
	case rated.Level >= want+2:
		return fmt.Sprintf("too hard: a reviewer rates it level %d and level %d is wanted. Write a simpler one.", rated.Level, level)
	}
	return ""
}

type screenReply struct {
	Route   string `json:"route"`
	Level   int    `json:"level"`
	Repeats int    `json:"repeats"`
}

// quickCheck asks for a judgement without a thinking phase. A failed call returns the zero reply.
func (e *Engine) quickCheck(ctx context.Context, cfg EngineConfig, roomID, system, user string) screenReply {
	model := pickVerifierOrLLM(cfg)
	model.NoThinking = true
	raw, _, err := e.client.ChatCompletionJSON(usage.With(ctx, usage.Tag{RoomID: roomID, Purpose: usage.PurposeVerify}), roomID, model, []ChatMessage{
		{Role: "system", Content: system},
		{Role: "user", Content: user},
	}, 0.2, 600)
	var r screenReply
	if err == nil {
		err = json.Unmarshal(raw, &r)
	}
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("lockin: room %s: quick check of a new question skipped: %v", roomID, err)
		}
		return screenReply{}
	}
	return r
}
