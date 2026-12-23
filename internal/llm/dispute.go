package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"strings"

	"github.com/amuhak/lockin/internal/question"
	"github.com/amuhak/lockin/internal/room"
	"github.com/amuhak/lockin/internal/usage"
)

// disputeTutorRule makes the tutor's opinion of the key readable by the server.
const disputeTutorRule = ` The learner disputes the answer key: solve the question yourself before replying, and say plainly whether the key is right. Being unhappy with a score or sounding certain is not evidence. After your reply add one last line: "KEY: WRONG" if the keyed answer is wrong, or another option is just as right, or no single answer follows from the question as written; otherwise "KEY: RIGHT".`

// refereePrompt reviews a disputed key. It never sees what the learner wrote, so nobody can talk it
// round.
const refereePrompt = `You are the referee for a disputed quiz answer key. Someone claims the key is wrong; many such claims are mistaken, and some are right. Work the question out from scratch. Then check the official explanation line by line, looking for a false step, a wrong count or arithmetic slip, a misread definition, or a claim that a concrete example disproves. For choice questions test EVERY option on its own, with concrete inputs where possible, including those the key calls wrong: the key is wrong if another option is also right as worded, or if a keyed option contains a false statement. For numeric questions the key is right if your value lies within the tolerance. The key is also wrong if the question as written has no unique answer. A mistake that sits only in the explanation does not make the key wrong. Output ONLY valid JSON: {"why": "one or two sentences with the decisive fact", "key": "right"} or "key": "wrong".`

var keyVerdictRe = regexp.MustCompile(`(?im)^[\s*_` + "`" + `]*KEY:\s*(WRONG|RIGHT)[\s*_.` + "`" + `]*$`)

// splitKeyVerdict removes the verdict line from a tutor reply to a dispute and reports whether the
// tutor found the key wrong.
func splitKeyVerdict(reply string) (text string, keyWrong bool) {
	m := keyVerdictRe.FindAllStringSubmatch(reply, -1)
	if len(m) == 0 {
		return reply, false
	}
	return strings.TrimSpace(keyVerdictRe.ReplaceAllString(reply, "")), strings.EqualFold(m[len(m)-1][1], "WRONG")
}

// disputedQuestionJSON is the full question with its key and explanation.
func disputedQuestionJSON(q *question.QuestionPayload) string {
	b, _ := json.Marshal(struct {
		Title        string                  `json:"title"`
		Type         string                  `json:"type"`
		Prompt       string                  `json:"prompt"`
		Visual       *question.Visual        `json:"visual,omitempty"`
		Options      []question.Option       `json:"options,omitempty"`
		Items        []question.Option       `json:"items,omitempty"`
		Correct      []string                `json:"key,omitempty"`
		Answer       *question.NumericAnswer `json:"key_value,omitempty"`
		CorrectOrder []string                `json:"key_order,omitempty"`
		Explanation  string                  `json:"official_explanation"`
	}{q.Title, q.Type, q.Prompt, q.Visual, q.Options, q.Items, q.Correct, q.Answer, q.CorrectOrder, q.Explanation})
	return string(b)
}

// refereeKey asks for a second opinion on a disputed key.
func refereeKey(ctx context.Context, client *Client, roomID string, cfg ModelConfig, q *question.QuestionPayload) (wrong bool, why string, err error) {
	ctx = usage.With(ctx, usage.Tag{RoomID: roomID, Purpose: usage.PurposeVerify})
	raw, _, err := client.ChatCompletionJSON(ctx, roomID, cfg, []ChatMessage{
		{Role: "system", Content: refereePrompt},
		{Role: "user", Content: "Disputed question:\n" + disputedQuestionJSON(q)},
	}, 0.2, 600)
	if err != nil {
		return false, "", err
	}
	var resp struct {
		Why string `json:"why"`
		Key string `json:"key"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return false, "", err
	}
	why = truncateChars(strings.TrimSpace(resp.Why), 500)
	switch strings.ToLower(strings.TrimSpace(resp.Key)) {
	case "wrong":
		return true, why, nil
	case "right":
		return false, why, nil
	}
	return false, "", fmt.Errorf("key review gave no verdict (key %q)", resp.Key)
}

// verifyByReferee has the referee review a new question's key and explanation before it is served.
func verifyByReferee(ctx context.Context, client *Client, roomID string, cfg ModelConfig, q *question.QuestionPayload) (bool, string, error) {
	wrong, why, err := refereeKey(ctx, client, roomID, cfg, q)
	if err != nil || !wrong {
		return err == nil, "", err
	}
	return false, "a reviewer found the key wrong: " + why, nil
}

// withReferee runs a blind solve and the referee at the same time; both must accept the key. They
// miss different things: a blind solver often falls for the same trap as the author, while the
// referee, who reads the explanation, can overlook a slip in it. The first rejection or error ends
// the other call.
func withReferee(blind questionVerifier) questionVerifier {
	return func(ctx context.Context, client *Client, roomID string, cfg ModelConfig, q *question.QuestionPayload) (bool, string, error) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		type result struct {
			ok   bool
			hint string
			err  error
		}
		results := make(chan result, 2)
		for _, verify := range []questionVerifier{blind, verifyByReferee} {
			go func() {
				ok, hint, err := verify(ctx, client, roomID, cfg, q)
				results <- result{ok, hint, err}
			}()
		}
		for range 2 {
			if r := <-results; r.err != nil || !r.ok {
				return false, r.hint, r.err
			}
		}
		return true, "", nil
	}
}

// settleDispute cancels a question for everyone when the referee confirms the tutor's finding that
// its key is wrong, and says so in the thread either way.
func (e *Engine) settleDispute(ctx context.Context, h *room.Hub, cfg EngineConfig, roomID string, qID int64, q *question.QuestionPayload) {
	wrong, why, err := refereeKey(ctx, e.client, roomID, pickVerifierOrLLM(cfg), q)
	switch {
	case err != nil:
		log.Printf("lockin: room %s: checking the disputed key of question %d failed: %v", roomID, qID, err)
		h.PostSystemNote(qID, "The independent key check could not run, so the question still counts. Dispute it again to retry.")
	case wrong:
		if err := h.CancelQuestion(qID, why, "verifier"); err != nil {
			log.Printf("lockin: room %s: cancelling question %d failed: %v", roomID, qID, err)
		}
	default:
		h.PostSystemNote(qID, "The independent key check disagrees with the tutor, so the question still counts. "+why)
	}
}
