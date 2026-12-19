package profile

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"

	"github.com/amuhak/lockin/internal/question"
)

// Per-field length bounds for the error log (runes).
const (
	maxStemChars     = 200
	maxAnswerChars   = 160
	maxCorrectChars  = 160
	maxFeedbackChars = 200
	maxExplainChars  = 300
)

// Miss is one rendered error-log entry: what was asked, what the learner answered (option
// text, not IDs), what was right, and what the grader said.
type Miss struct {
	QuestionID    int64
	Stem          string
	YourAnswer    string
	CorrectAnswer string
	Feedback      string
	// Explanation is the question's own explanation; kept for the diagnoser, not shown in
	// the error log.
	Explanation string
}

// Blank reports whether the learner gave no usable answer, which says nothing about how they
// think and is left out of the error log.
func (m Miss) Blank() bool { return m.YourAnswer == "" }

// Text renders the entry as the plain lines shown inside an untrusted block.
func (m Miss) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Question: %s\n", m.Stem)
	fmt.Fprintf(&b, "Their answer: %s\n", m.YourAnswer)
	fmt.Fprintf(&b, "Correct answer: %s", m.CorrectAnswer)
	if m.Feedback != "" {
		fmt.Fprintf(&b, "\nGrader feedback: %s", m.Feedback)
	}
	return b.String()
}

// RenderMiss turns a stored question payload and answer into a bounded, readable Miss. It
// returns false when the payload cannot be parsed.
func RenderMiss(questionID int64, qType, title, payloadJSON, answerJSON, feedback string) (Miss, bool) {
	var pay question.QuestionPayload
	if err := json.Unmarshal([]byte(payloadJSON), &pay); err != nil {
		return Miss{}, false
	}
	var ans question.AnswerSubmission
	if strings.TrimSpace(answerJSON) != "" {
		_ = json.Unmarshal([]byte(answerJSON), &ans)
	}
	if pay.Type == "" {
		pay.Type = qType
	}

	stem := strings.TrimSpace(pay.Prompt)
	if stem == "" {
		stem = strings.TrimSpace(title)
	}
	m := Miss{
		QuestionID:    questionID,
		Stem:          oneLine(stem, maxStemChars),
		YourAnswer:    oneLine(renderAnswer(&pay, ans), maxAnswerChars),
		CorrectAnswer: oneLine(renderCorrect(&pay), maxCorrectChars),
		Feedback:      oneLine(feedbackFor(pay.Type, feedback), maxFeedbackChars),
		Explanation:   oneLine(pay.Explanation, maxExplainChars),
	}
	return m, true
}

func optionText(opts []question.Option, id string) string {
	id = strings.TrimSpace(id)
	for _, o := range opts {
		if strings.EqualFold(strings.TrimSpace(o.ID), id) {
			return fmt.Sprintf("%s) %s", strings.ToUpper(strings.TrimSpace(o.ID)), strings.TrimSpace(o.Text))
		}
	}
	return id
}

func joinOptionTexts(opts []question.Option, ids []string, sep string) string {
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		if strings.TrimSpace(id) == "" {
			continue
		}
		parts = append(parts, optionText(opts, id))
	}
	return strings.Join(parts, sep)
}

func renderAnswer(p *question.QuestionPayload, a question.AnswerSubmission) string {
	switch p.Type {
	case "single":
		id := strings.TrimSpace(a.Choice)
		if id == "" && len(a.Choices) > 0 {
			id = a.Choices[0]
		}
		if strings.TrimSpace(id) == "" {
			return ""
		}
		return optionText(p.Options, id)
	case "multiple":
		ids := a.Choices
		if len(ids) == 0 && strings.TrimSpace(a.Choice) != "" {
			ids = []string{a.Choice}
		}
		return joinOptionTexts(p.Options, ids, "; ")
	case "numeric":
		t := strings.TrimSpace(a.Text)
		if t != "" && p.Answer != nil && p.Answer.Unit != "" && !strings.Contains(t, p.Answer.Unit) {
			t += " " + p.Answer.Unit
		}
		return t
	case "ordering":
		return joinOptionTexts(p.Items, a.Order, " > ")
	default: // short_answer and anything else
		return strings.TrimSpace(a.Text)
	}
}

func renderCorrect(p *question.QuestionPayload) string {
	switch p.Type {
	case "single":
		return joinOptionTexts(p.Options, p.Correct, "; ")
	case "multiple":
		return joinOptionTexts(p.Options, p.Correct, "; ")
	case "numeric":
		if p.Answer == nil {
			return ""
		}
		s := fmt.Sprintf("%g", p.Answer.Value)
		if p.Answer.Tolerance > 0 {
			s += fmt.Sprintf(" (±%g)", p.Answer.Tolerance)
		}
		if p.Answer.Unit != "" {
			s += " " + p.Answer.Unit
		}
		return s
	case "ordering":
		return joinOptionTexts(p.Items, p.CorrectOrder, " > ")
	default:
		return strings.TrimSpace(p.SampleAnswer)
	}
}

// feedbackFor drops the deterministic graders' ID-based boilerplate ("Incorrect (selected B,
// expected C)"), which the rendered answers already say better; AI and self-grade feedback and
// the more specific deterministic notes stay.
func feedbackFor(qType, fb string) string {
	fb = strings.TrimSpace(fb)
	if qType != "short_answer" {
		for _, p := range []string{"Incorrect (selected", "Incorrect (option", "Incorrect (submitted", "No answer submitted", "Correct."} {
			if strings.HasPrefix(fb, p) {
				return ""
			}
		}
	}
	return fb
}

// oneLine collapses whitespace and control characters and bounds s to max runes.
func oneLine(s string, max int) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			space = true
			continue
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
		}
		space = false
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if r := []rune(out); len(r) > max {
		out = strings.TrimSpace(string(r[:max-1])) + "…"
	}
	return out
}
