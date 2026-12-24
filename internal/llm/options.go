package llm

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/amuhak/lockin/internal/question"
)

const evenOptionsPrompt = `The right option of a multiple-choice question gives itself away by being the longest. You get two of its wrong options, each with the number of words to add.

Add one short clause of that many words to the end or the middle of each: the mistaken reason someone would give, or a detail that follows from the same mistake. Change nothing else. The option must stay clearly wrong, must not hint that it is wrong, and must not say anything the right option says.

Reply with JSON only: {"options": {"<id>": "<the whole option with the clause added>", ...}}`

const (
	// standsOut is how many times longer than every wrong option the right one may be, and
	// standsOutBy how many characters, before the wrong ones are filled up. Smaller gaps stay:
	// if the right option never were the longest, that would be a clue too.
	standsOut   = 1.1
	standsOutBy = 8
)

// evenOptions adds detail to two wrong options of a single-choice question whose right option is
// clearly the longest. The writer puts the reasoning there however it is asked not to, and picking
// the longest option was right in 35 of 64 questions. Without a usable reply nothing changes.
func (e *Engine) evenOptions(ctx context.Context, cfg EngineConfig, roomID string, norm *question.NormalizedQuestion) {
	q := norm.Payload
	if q.Type != "single" || len(q.Correct) != 1 {
		return
	}
	size := utf8.RuneCountInString
	var right string
	var wrong []int // indexes, longest first
	for i, o := range q.Options {
		if o.ID == q.Correct[0] {
			right = o.Text
		} else {
			wrong = append(wrong, i)
		}
	}
	if len(wrong) < 2 {
		return
	}
	slices.SortStableFunc(wrong, func(a, b int) int { return size(q.Options[b].Text) - size(q.Options[a].Text) })
	if longest := size(q.Options[wrong[0]].Text); float64(size(right)) <= standsOut*float64(longest) || size(right)-longest < standsOutBy {
		return
	}
	wrong = wrong[:2]

	type fill struct {
		Text  string `json:"text"`
		Words int    `json:"words_to_add"`
	}
	fills := map[string]fill{}
	for _, i := range wrong {
		missing := float64(size(right)-size(q.Options[i].Text)) / 6 // characters per word
		fills[q.Options[i].ID] = fill{q.Options[i].Text, max(3, int(math.Round(missing))+1)}
	}
	user, err := json.Marshal(map[string]any{"question": q.Prompt, "right_option": right, "wrong_options": fills})
	if err != nil {
		return
	}
	var reply struct {
		Options map[string]string `json:"options"`
	}
	if !e.quickJSON(ctx, cfg, roomID, evenOptionsPrompt, string(user), &reply) {
		return
	}
	filled := *q
	filled.Options = slices.Clone(q.Options)
	for _, i := range wrong {
		old, now := q.Options[i].Text, strings.TrimSpace(reply.Options[q.Options[i].ID])
		if size(now) <= size(old) || size(now) > 2*size(right) {
			continue
		}
		filled.Options[i].Text = now
	}
	canonical, err := json.Marshal(&filled)
	if err != nil {
		return
	}
	if again, verrs := question.ValidateRegradePayload(canonical); len(verrs) == 0 {
		norm.Payload, norm.CanonicalJSON = again.Payload, again.CanonicalJSON
	}
}
