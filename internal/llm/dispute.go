package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"

	"github.com/amuhak/lockin/internal/agent"
	"github.com/amuhak/lockin/internal/question"
	"github.com/amuhak/lockin/internal/room"
	"github.com/amuhak/lockin/internal/usage"
)

// disputeTutorRule makes the tutor's opinion of the key readable by the server.
const disputeTutorRule = ` The learner disputes the answer key: solve the question yourself before replying, and say plainly whether the key is right. Being unhappy with a score or sounding certain is not evidence. After your reply add one last line: "KEY: WRONG" if the keyed answer is wrong, or another option is just as right, or no single answer follows from the question as written; otherwise "KEY: RIGHT".`

// refereePrompt reviews a disputed key. It never sees what the learner wrote, so nobody can talk it
// round.
const refereePrompt = `You are the referee for a disputed quiz answer key. Someone claims the key is wrong; many such claims are mistaken, and some are right. Work the question out from scratch. Then check the official explanation line by line, looking for a false step, a wrong count or arithmetic slip, a misread definition, or a claim that a concrete example disproves. For choice questions test EVERY option on its own, with concrete inputs where possible, including those the key calls wrong: the key is wrong if another option is also right as worded, or if a keyed option contains a false statement. For numeric questions the key is right if your value lies within the tolerance. The key is also wrong if the question as written has no unique answer. A mistake that sits only in the explanation does not make the key wrong. Output ONLY valid JSON: {"why": "one or two sentences with the decisive fact", "key": "right"} or "key": "wrong".`

// refereeUser is the referee's user message. material is the source text the question was written
// from, if known. Without it a reviewer passed keys that contradict the slides, and rejected ones
// that follow them (its own knowledge was of another version of the same system).
func refereeUser(q *question.QuestionPayload, material string) string {
	s := "Disputed question:\n" + disputedQuestionJSON(q)
	if material != "" {
		s = "Material of the learner's course. Where it states a fact, a rule or a convention, or works the same example, it decides. Judge what it does not cover by general knowledge; missing from it does not mean wrong.\n" + material + "\n\n" + s
	}
	return s
}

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
func refereeKey(ctx context.Context, client *Client, roomID string, cfg ModelConfig, q *question.QuestionPayload, material string) (wrong bool, why string, err error) {
	ctx = usage.With(ctx, usage.Tag{RoomID: roomID, Purpose: usage.PurposeVerify})
	raw, _, err := client.ChatCompletionJSON(ctx, roomID, cfg, []ChatMessage{
		{Role: "system", Content: refereePrompt},
		{Role: "user", Content: refereeUser(q, material)},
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
func verifyByReferee(material string) questionVerifier {
	return func(ctx context.Context, client *Client, roomID string, cfg ModelConfig, q *question.QuestionPayload) (bool, string, error) {
		wrong, why, err := refereeKey(ctx, client, roomID, cfg, q, material)
		if err != nil || !wrong {
			return err == nil, "", err
		}
		return false, "a reviewer found the key wrong: " + why, nil
	}
}

// withReferee runs a blind solve and the referee at the same time; both must accept the key. They
// miss different things: a blind solver often falls for the same trap as the author, while the
// referee, who reads the explanation, can overlook a slip in it. The first rejection or error ends
// the other call.
func withReferee(blind questionVerifier, material string) questionVerifier {
	return func(ctx context.Context, client *Client, roomID string, cfg ModelConfig, q *question.QuestionPayload) (bool, string, error) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		type result struct {
			ok   bool
			hint string
			err  error
		}
		results := make(chan result, 2)
		for _, verify := range []questionVerifier{blind, verifyByReferee(material)} {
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

// codeReviewRule goes after refereePrompt for a model that has a code sandbox.
const codeReviewRule = ` You can run Python, and g++ through subprocess. Whenever the question can be computed, traced, enumerated, simulated or compiled, write and run the code that settles it before you decide, and trust its output over the explanation. Undefined behaviour and memory ordering are decided by the standard, not by one run. Do not search the web. End with the JSON object on its own line.`

// codeReviewTimeout is generous: most reviews take seconds, but a brute force can take minutes.
const codeReviewTimeout = 4 * time.Minute

// The reply mixes prose with the verdict, so the last verdict is looked up instead of parsing it all.
var (
	reviewKeyRe = regexp.MustCompile(`"key"\s*:\s*"(right|wrong)"`)
	reviewWhyRe = regexp.MustCompile(`"why"\s*:\s*("(?:[^"\\]|\\.)*")`)
)

// codeReviewKey asks the code reviewer, when one is configured, whether q's key is wrong. It catches
// slips in traces and counts that every check by reasoning alone repeats. It is an extra check on
// another service, so when it is down or gives no verdict the question passes.
func (e *Engine) codeReviewKey(ctx context.Context, cfg EngineConfig, roomID string, q *question.QuestionPayload, material string) (wrong bool, why string) {
	if strings.TrimSpace(cfg.CodeReviewer.BaseURL) == "" {
		return false, ""
	}
	ctx, cancel := context.WithTimeout(usage.With(ctx, usage.Tag{RoomID: roomID, Purpose: usage.PurposeVerify}), codeReviewTimeout)
	defer cancel()
	reply, err := e.client.ChatCompletion(ctx, roomID, cfg.CodeReviewer, []ChatMessage{
		{Role: "system", Content: refereePrompt + codeReviewRule},
		{Role: "user", Content: refereeUser(q, material)},
	}, 0.2, 600)
	if err != nil {
		log.Printf("lockin: room %s: code review skipped: %v", roomID, err)
		return false, ""
	}
	keys := reviewKeyRe.FindAllStringSubmatch(reply, -1)
	if len(keys) == 0 {
		log.Printf("lockin: room %s: code review gave no verdict", roomID)
		return false, ""
	}
	if whys := reviewWhyRe.FindAllStringSubmatch(reply, -1); len(whys) > 0 {
		_ = json.Unmarshal([]byte(repairJSONStringEscapes(whys[len(whys)-1][1])), &why)
	}
	return keys[len(keys)-1][1] == "wrong", truncateChars(strings.TrimSpace(why), 500)
}

// settleDispute has the key of a question checked after the tutor found it wrong. The question is
// cancelled for everyone either way: as wrong when a reviewer agrees with the tutor, as contested
// when none does. A learner who only insists gets nowhere, since the tutor must find the key wrong
// first. When the check cannot run the question still counts.
func (e *Engine) settleDispute(ctx context.Context, h *room.Hub, cfg EngineConfig, roomID string, qID int64, q *question.QuestionPayload) {
	material := e.questionMaterial(qID)
	wrong, why, err := refereeKey(ctx, e.client, roomID, pickVerifierOrLLM(cfg), q, material)
	if !wrong {
		// The two reviewers miss different mistakes, so either may confirm the tutor.
		if w, codeWhy := e.codeReviewKey(ctx, cfg, roomID, q, material); w {
			wrong, why, err = true, codeWhy, nil
		}
	}
	switch {
	case err != nil:
		log.Printf("lockin: room %s: checking the disputed key of question %d failed: %v", roomID, qID, err)
		h.PostSystemNote(qID, "The independent key check could not run, so the question still counts. Dispute it again to retry.")
	case wrong:
		if err := h.CancelQuestion(qID, why, "verifier"); err != nil {
			log.Printf("lockin: room %s: cancelling question %d failed: %v", roomID, qID, err)
		}
	default:
		if err := h.ContestQuestion(qID, "The check says: "+why, "verifier"); err != nil {
			log.Printf("lockin: room %s: voiding contested question %d failed: %v", roomID, qID, err)
		}
	}
}

// questionMaterial returns the source text a stored question was written from, or "".
func (e *Engine) questionMaterial(qID int64) string {
	if e.db == nil {
		return ""
	}
	texts, err := e.db.QuestionMaterial(qID)
	if err != nil {
		log.Printf("lockin: material of question %d: %v", qID, err)
	}
	var b strings.Builder
	for _, t := range texts {
		if b.Len() > 0 && b.Len()+len(t) > maxSourceChunkChars {
			break
		}
		b.WriteString(agent.WrapUntrusted("source", truncateChars(t, maxSourceChunkChars)) + "\n")
	}
	return strings.TrimSpace(b.String())
}
