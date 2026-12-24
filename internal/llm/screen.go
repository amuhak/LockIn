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

// interviewLevelPrompt is levelPrompt for spoken interview practice, where nothing is worked out on
// paper and the difficulty is in the follow-up.
const interviewLevelPrompt = `Rate how hard a question is in a spoken technical interview for a junior role. The candidate knows the usual tutorials. Levels:
1 = a definition, or what something is for.
2 = the standard explanation found in any tutorial.
3 = must compare two things, choose between them or give the reason behind a rule.
4 = a follow-up: the memorised answer is wrong or not enough here, and only someone who knows the mechanism gets it. Many candidates who sound prepared get it wrong.
5 = a senior follow-up: two mechanisms or trade-offs interact, and knowing only one leads to a convincing wrong answer.
First say the answer in one sentence, then what a weak candidate would say. If the prompt or the options give the answer away, rate it lower. Output ONLY valid JSON: {"route": "one sentence", "trap": "one sentence, or none", "level": 1-5}`

// repeatPrompt looks for clones, which slip past the title check. It is a separate call because
// asking both at once made the level rating more lenient. It is cautious: in a test it caught 5 of
// 16 look-alikes and flagged none of 16 unrelated questions.
const repeatPrompt = `Compare a new quiz question with the numbered earlier questions. It repeats one of them if it is the same problem in new clothes: the same steps lead to the answer, and only the story, numbers, names or wording differ. It does not repeat one that tests the same idea from another angle, such as asking for another quantity, going backwards from the result, or a case where the idea fails. Sharing a topic or a formula is not enough. First name the shortest route to the new question's answer. Output ONLY valid JSON: {"route": "one sentence", "repeats": number of the earlier question, or 0}`

// busyworkPrompt finds questions that cost effort but teach nothing. The level rating misses them:
// bookkeeping takes long, which looks like difficulty.
const busyworkPrompt = `Judge whether a quiz question is worth asking. The learner prepares for a written exam or a technical interview and has pen and paper. A good question is short, and the learner keeps something they can use again: how to carry out a method, why something is so, what happens, what breaks, or which option to choose.
Reject it as busywork if any of these holds:
- Most of the effort is adding up or comparing totals made from numbers invented for this question (costs, prices, sizes, counts, fills), even when a real concept is involved.
- It needs a cost model or rule set that exists only in this question.
- The same step is repeated more than about ten times.
- It asks for something nobody would need: a cell of a survey table, a slide's wording, a list for its own sake.
Accept it if the numbers are few and the reasoning that connects them is the point. Accept it if it runs a standard method of the field once on a small example (a scheduling policy on a few processes, a shortest-path step on a small graph, row reduction of a small matrix, packets over two links): exams ask exactly that.
How hard it is does not matter: a question can be hard and still be busywork.
First name what a learner keeps, then the work left once that is seen. Output ONLY valid JSON: {"idea": "one sentence, or none", "work": "one sentence", "verdict": "worthwhile" or "busywork"}`

// interviewWorthPrompt is busyworkPrompt for spoken interview practice.
const interviewWorthPrompt = `A question is about to be asked in a spoken technical interview. The candidate has no paper, no calculator and one to two minutes, and answers aloud. Decide whether it works there.
It is busywork if the candidate would want paper: summing or comparing several numbers, more than two steps of arithmetic, tracing an algorithm or a list of operations, keeping many values in mind, reading more than about 15 lines of code, or learning a cost model or rules made up for this question.
It is worthwhile if a candidate who understands the topic can answer by thinking and explaining, even if it is hard. A short puzzle whose answer follows in the head once the idea is seen is worthwhile.
First say what the candidate must do in their head after understanding the question. Output ONLY valid JSON: {"work": "one sentence", "verdict": "worthwhile" or "busywork"}`

// earlierQuestions lists the gist of questions already asked, for screenQuestion: the latest in the
// room, since clones also turn up under another skill's name, and the latest on skill. What learner
// missed and has not made up for is left out: they should get that idea again in other clothes.
func (e *Engine) earlierQuestions(roomID, skill, learner string) []string {
	if e.db == nil {
		return nil
	}
	rows, err := e.db.ListEarlierQuestions(roomID, skill, learner, earlierRoomQuestions, earlierSkillQuestions)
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
// level, it is busywork, or it is an earlier question in new clothes. On the last try the wrong level
// and a likeness to an earlier question pass: the alternative is a word-for-word replay or no
// question. A check that fails passes too.
func (e *Engine) screenQuestion(ctx context.Context, cfg EngineConfig, roomID string, q *question.QuestionPayload, level int, interview bool, earlier []string, lastTry bool) string {
	rating, worth := levelPrompt, busyworkPrompt
	if interview {
		rating, worth = interviewLevelPrompt, interviewWorthPrompt
	}
	var rated, compared, judged screenReply
	var wg sync.WaitGroup
	if !lastTry {
		wg.Go(func() { rated = e.quickCheck(ctx, cfg, roomID, rating, disputedQuestionJSON(q)) })
	}
	wg.Go(func() { judged = e.quickCheck(ctx, cfg, roomID, worth, disputedQuestionJSON(q)) })
	if len(earlier) > 0 && !lastTry {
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
	if judged.Verdict == "busywork" {
		return "busywork: the effort is not in an idea. " + truncateChars(judged.Work, 200) + " Ask something whose answer the learner can use again."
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

// screenRejection names the kind of rejection screenQuestion gave, for the waiting screen.
func screenRejection(why string) string {
	switch {
	case strings.HasPrefix(why, "too easy"):
		return "too_easy"
	case strings.HasPrefix(why, "too hard"):
		return "too_hard"
	case strings.HasPrefix(why, "it repeats"):
		return "repeat"
	}
	return "busywork"
}

type screenReply struct {
	Route   string `json:"route"`
	Level   int    `json:"level"`
	Repeats int    `json:"repeats"`
	Work    string `json:"work"`
	Verdict string `json:"verdict"`
}

// quickCheck asks for a judgement without a thinking phase. A failed call returns the zero reply.
func (e *Engine) quickCheck(ctx context.Context, cfg EngineConfig, roomID, system, user string) screenReply {
	var r screenReply
	if !e.quickJSON(ctx, cfg, roomID, system, user, &r) {
		return screenReply{}
	}
	return r
}

// quickJSON fills out with the answer to a small request made without a thinking phase, and
// reports whether that worked.
func (e *Engine) quickJSON(ctx context.Context, cfg EngineConfig, roomID, system, user string, out any) bool {
	model := pickVerifierOrLLM(cfg)
	model.NoThinking = true
	raw, _, err := e.client.ChatCompletionJSON(usage.With(ctx, usage.Tag{RoomID: roomID, Purpose: usage.PurposeVerify}), roomID, model, []ChatMessage{
		{Role: "system", Content: system},
		{Role: "user", Content: user},
	}, 0.2, 600)
	if err == nil {
		err = json.Unmarshal(raw, out)
	}
	if err != nil && ctx.Err() == nil {
		log.Printf("lockin: room %s: quick check of a new question skipped: %v", roomID, err)
	}
	return err == nil
}
