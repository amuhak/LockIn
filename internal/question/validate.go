package question

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ValidationError describes a single actionable validation failure on a question payload.
type ValidationError struct {
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e ValidationError) Error() string {
	if e.Field == "" {
		return fmt.Sprintf("[%s] %s", e.Code, e.Message)
	}
	return fmt.Sprintf("%s [%s]: %s", e.Field, e.Code, e.Message)
}

// DedupRecord holds a previously accepted question's title and dedup signature.
type DedupRecord struct {
	Title     string
	Signature string
}

// NormalizedQuestion holds the validated, normalized, and deterministically shuffled question.
type NormalizedQuestion struct {
	Payload        *QuestionPayload
	CanonicalJSON  []byte
	DedupSignature string
	Skill          string
	Difficulty     int
	QType          string
	Title          string
	Warnings       []string
}

var (
	emphasisLeakRe = regexp.MustCompile(
		`\*\*[^*]+\*\*` +
			`|__[^_]+__` +
			`|(?:^|[^\w*])\*[^\s*](?:[^*]*[^\s*])?\*(?:$|[^\w*])` +
			`|\b_[^\s_](?:[^_]*[^\s_])?_\b` +
			`|(?is)<b(?:\s[^>]*)?>.*?\S.*?</b>` +
			`|(?is)<strong(?:\s[^>]*)?>.*?\S.*?</strong>`,
	)
	crossRefRe      = regexp.MustCompile(`(?i)\b(?:(?:all|none)\s+of\s+(?:the\s+above|these)|both\s+[a-f]\s+(?:and|&)\s+[a-f]|neither\s+[a-f]\s+nor\s+[a-f]|(?:options?|choices?)\s+[a-f](?:\s*(?:[/,&]|and|or)\s*[a-f])*|[a-f](?:\s*,\s*[a-f])+\s*(?:,?\s*(?:and|or)\s+[a-f])?|[a-f]\s*(?:&|\band\b|\bor\b)\s*[a-f])\b`)
	numericLitRe    = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])([+-]?\d+(?:,\d{3})*(?:\.\d+)?(?:e[+-]?\d+)?)`)
	svgEventRawRe   = regexp.MustCompile(`(?i)\son[a-z]+\s*=`)
	erCardinalityRe = regexp.MustCompile(`[|o}]{2}(?:--|\.\.)[|o{]{2}`)
)

var allowedMermaidHeaders = map[string]bool{
	"flowchart":       true,
	"graph":           true,
	"sequenceDiagram": true,
	"stateDiagram":    true,
	"stateDiagram-v2": true,
	"classDiagram":    true,
	"erDiagram":       true,
	"xychart-beta":    true,
}

var allowedSVGElements = map[string]bool{
	"svg":      true,
	"g":        true,
	"path":     true,
	"rect":     true,
	"circle":   true,
	"ellipse":  true,
	"line":     true,
	"polyline": true,
	"polygon":  true,
	"text":     true,
	"tspan":    true,
	"defs":     true,
	"marker":   true,
	"title":    true,
	"desc":     true,
}

var stopwords = map[string]bool{
	"a": true, "an": true, "and": true, "are": true, "as": true, "at": true,
	"be": true, "been": true, "being": true, "but": true, "by": true,
	"can": true, "could": true, "did": true, "do": true, "does": true,
	"each": true, "else": true, "every": true, "for": true, "from": true,
	"had": true, "has": true, "have": true, "how": true, "if": true,
	"in": true, "into": true, "is": true, "it": true, "its": true,
	"just": true, "may": true, "might": true, "more": true, "most": true,
	"must": true, "no": true, "not": true, "of": true, "on": true,
	"only": true, "or": true, "other": true, "should": true, "some": true,
	"such": true, "than": true, "that": true, "the": true, "their": true,
	"then": true, "there": true, "these": true, "they": true, "this": true,
	"those": true, "to": true, "too": true, "very": true, "was": true,
	"were": true, "what": true, "when": true, "which": true, "who": true,
	"whom": true, "whose": true, "why": true, "will": true, "with": true,
	"would": true,
}

// ValidateAndNormalize parses raw JSON, validates schema, math expressions,
// anti-leak rules, cross-reference shuffle guard, visuals, and smart dedup,
// and returns the canonical normalized question or actionable validation errors.
func ValidateAndNormalize(raw []byte, recent []DedupRecord, rng *rand.Rand) (*NormalizedQuestion, []ValidationError) {
	return validateAndNormalizeInternal(raw, recent, rng, true, true)
}

// ValidateRegradePayload parses, normalizes, and validates a stored question payload
// without running duplicate detection against history and without re-shuffling options
// or ordering items, preserving IDs so existing player submissions remain aligned.
func ValidateRegradePayload(raw []byte) (*NormalizedQuestion, []ValidationError) {
	return validateAndNormalizeInternal(raw, nil, nil, false, false)
}

func validateAndNormalizeInternal(raw []byte, recent []DedupRecord, rng *rand.Rand, checkDedup bool, allowShuffle bool) (*NormalizedQuestion, []ValidationError) {
	var q QuestionPayload
	if err := json.Unmarshal(raw, &q); err != nil {
		return nil, []ValidationError{{
			Field:   "",
			Code:    "invalid_json",
			Message: err.Error(),
		}}
	}

	normalizeStrings(&q)
	q.Cancelled, q.Contested = false, false

	var errs []ValidationError
	if q.Title == "" {
		errs = append(errs, ValidationError{Field: "title", Code: "required", Message: "title is required"})
	}
	if q.Prompt == "" {
		errs = append(errs, ValidationError{Field: "prompt", Code: "required", Message: "prompt is required"})
	} else if promptAloudRe.MatchString(q.Prompt) || thinkingAloudRe.MatchString(q.Prompt) {
		errs = append(errs, ValidationError{Field: "prompt", Code: "thinking_aloud", Message: "prompt corrects itself midway; write only the final question"})
	}
	if q.Explanation == "" {
		errs = append(errs, ValidationError{Field: "explanation", Code: "required", Message: "explanation is required"})
	} else if thinkingAloudRe.MatchString(q.Explanation) {
		errs = append(errs, ValidationError{Field: "explanation", Code: "thinking_aloud", Message: "explanation corrects itself midway (\"wait\", \"let me recompute\"); write only the final, correct reasoning"})
	}

	if q.Skill == "" {
		q.Skill = "general"
	}
	if q.Difficulty == 0 {
		q.Difficulty = 2
	} else if q.Difficulty < 1 || q.Difficulty > 5 {
		errs = append(errs, ValidationError{
			Field:   "difficulty",
			Code:    "out_of_range",
			Message: fmt.Sprintf("difficulty must be between 1 and 5, got %d", q.Difficulty),
		})
	}
	if q.TimerSec == 0 {
		q.TimerSec = 90
	} else if q.TimerSec < 15 || q.TimerSec > 600 {
		errs = append(errs, ValidationError{
			Field:   "timer_sec",
			Code:    "out_of_range",
			Message: fmt.Sprintf("timer_sec must be between 15 and 600, got %d", q.TimerSec),
		})
	}

	switch q.Type {
	case "numeric":
		errs = append(errs, validateNumeric(&q)...)
	case "single", "multiple":
		errs = append(errs, validateChoiceQuestion(&q, rng, allowShuffle)...)
	case "short_answer":
		errs = append(errs, validateShortAnswer(&q)...)
	case "ordering":
		errs = append(errs, validateOrdering(&q, rng, allowShuffle)...)
	default:
		errs = append(errs, ValidationError{
			Field:   "type",
			Code:    "invalid_type",
			Message: fmt.Sprintf("unsupported question type %q; expected single, multiple, numeric, short_answer, or ordering", q.Type),
		})
	}

	if q.Visual != nil && q.Visual.Type != "" {
		errs = append(errs, validateVisual(q.Visual)...)
	}

	if len(errs) > 0 {
		return nil, errs
	}

	sig := ComputeDedupSignature(&q)
	if checkDedup && isDuplicate(&q, sig, recent) {
		return nil, []ValidationError{{
			Field:   "prompt",
			Code:    "duplicate_question",
			Message: "question is too similar to a recently seen question",
		}}
	}

	canonical, err := json.Marshal(&q)
	if err != nil {
		return nil, []ValidationError{{
			Field:   "",
			Code:    "marshal_error",
			Message: err.Error(),
		}}
	}

	var warnings []string
	if w := checkChoiceLengthBias(&q); w != "" {
		warnings = append(warnings, w)
	}
	if q.Visual != nil && q.Visual.Type != "" && q.Visual.Type != "text" && strings.TrimSpace(q.Visual.Alt) == "" {
		warnings = append(warnings, "visual.alt missing for screen-reader accessibility")
	}

	return &NormalizedQuestion{
		Payload:        &q,
		CanonicalJSON:  canonical,
		DedupSignature: sig,
		Skill:          q.Skill,
		Difficulty:     q.Difficulty,
		QType:          q.Type,
		Title:          q.Title,
		Warnings:       warnings,
	}, nil
}

func normalizeStrings(q *QuestionPayload) {
	q.Title = strings.TrimSpace(q.Title)
	q.Skill = strings.TrimSpace(q.Skill)
	q.Type = strings.ToLower(strings.TrimSpace(q.Type))
	q.Prompt = strings.TrimSpace(q.Prompt)
	q.Explanation = strings.TrimSpace(q.Explanation)
	q.SourceRef = strings.TrimSpace(q.SourceRef)
	q.Scoring = strings.ToLower(strings.TrimSpace(q.Scoring))
	q.SampleAnswer = strings.TrimSpace(q.SampleAnswer)
	q.GradingMode = strings.ToLower(strings.TrimSpace(q.GradingMode))

	if q.Visual != nil {
		q.Visual.Type = strings.ToLower(strings.TrimSpace(q.Visual.Type))
		q.Visual.Content = strings.TrimSpace(q.Visual.Content)
		q.Visual.Alt = strings.TrimSpace(q.Visual.Alt)
	}
	for i := range q.Options {
		q.Options[i].ID = strings.ToUpper(strings.TrimSpace(q.Options[i].ID))
		q.Options[i].Text = strings.TrimSpace(q.Options[i].Text)
	}
	for i := range q.Correct {
		q.Correct[i] = strings.ToUpper(strings.TrimSpace(q.Correct[i]))
	}
	for i := range q.Rubric {
		q.Rubric[i] = strings.TrimSpace(q.Rubric[i])
	}
	for i := range q.Items {
		q.Items[i].ID = strings.ToUpper(strings.TrimSpace(q.Items[i].ID))
		q.Items[i].Text = strings.TrimSpace(q.Items[i].Text)
	}
	for i := range q.CorrectOrder {
		q.CorrectOrder[i] = strings.ToUpper(strings.TrimSpace(q.CorrectOrder[i]))
	}
	if q.Answer != nil {
		q.Answer.Expr = strings.TrimSpace(q.Answer.Expr)
		q.Answer.Unit = strings.TrimSpace(q.Answer.Unit)
		q.Answer.ConventionNote = strings.TrimSpace(q.Answer.ConventionNote)
	}
}

func validateNumeric(q *QuestionPayload) []ValidationError {
	var errs []ValidationError
	if len(q.Options) > 0 {
		errs = append(errs, ValidationError{
			Field:   "options",
			Code:    "unexpected_options",
			Message: "numeric questions must not define options",
		})
	}
	if len(q.Correct) > 0 {
		errs = append(errs, ValidationError{
			Field:   "correct",
			Code:    "unexpected_correct",
			Message: "numeric questions must not define correct option IDs",
		})
	}
	if q.Answer == nil {
		errs = append(errs, ValidationError{
			Field:   "answer",
			Code:    "required",
			Message: "numeric questions require an answer object",
		})
		return errs
	}

	if math.IsNaN(q.Answer.Value) || math.IsInf(q.Answer.Value, 0) {
		errs = append(errs, ValidationError{
			Field:   "answer.value",
			Code:    "invalid_number",
			Message: "answer.value must be finite",
		})
	}
	if math.IsNaN(q.Answer.Tolerance) || math.IsInf(q.Answer.Tolerance, 0) || q.Answer.Tolerance < 0 {
		errs = append(errs, ValidationError{
			Field:   "answer.tolerance",
			Code:    "invalid_tolerance",
			Message: "answer.tolerance must be finite and >= 0",
		})
	}
	for i, v := range q.Answer.AcceptedValues {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			errs = append(errs, ValidationError{
				Field:   fmt.Sprintf("answer.accepted_values[%d]", i),
				Code:    "invalid_number",
				Message: "accepted_values entries must be finite",
			})
		}
	}

	if q.Answer.Expr != "" && len(errs) == 0 {
		evalVal, err := EvalExpr(q.Answer.Expr)
		if err != nil {
			errs = append(errs, ValidationError{
				Field:   "answer.expr",
				Code:    "invalid_expr",
				Message: fmt.Sprintf("failed to evaluate answer.expr %q: %v", q.Answer.Expr, err),
			})
		} else {
			checkTol := math.Max(q.Answer.Tolerance, 1e-6)
			if math.Abs(evalVal-q.Answer.Value) > checkTol {
				errs = append(errs, ValidationError{
					Field:   "answer.expr",
					Code:    "expr_mismatch",
					Message: fmt.Sprintf("answer.expr evaluated to %g, expected %g (within tolerance %g)", evalVal, q.Answer.Value, checkTol),
				})
			}
		}
	}
	return errs
}

func validateChoiceQuestion(q *QuestionPayload, rng *rand.Rand, allowShuffle bool) []ValidationError {
	var errs []ValidationError
	if q.Answer != nil {
		errs = append(errs, ValidationError{
			Field:   "answer",
			Code:    "unexpected_answer",
			Message: fmt.Sprintf("%s questions must not define numeric answer", q.Type),
		})
	}
	if len(q.Options) < 2 || len(q.Options) > 6 {
		errs = append(errs, ValidationError{
			Field:   "options",
			Code:    "invalid_option_count",
			Message: fmt.Sprintf("expected between 2 and 6 options, got %d", len(q.Options)),
		})
		return errs
	}

	optSet := make(map[string]bool, len(q.Options))
	for i, opt := range q.Options {
		if opt.ID == "" {
			errs = append(errs, ValidationError{
				Field:   fmt.Sprintf("options[%d].id", i),
				Code:    "required",
				Message: "option id is required",
			})
		} else if len(opt.ID) != 1 || opt.ID[0] < 'A' || opt.ID[0] > 'F' {
			errs = append(errs, ValidationError{
				Field:   fmt.Sprintf("options[%d].id", i),
				Code:    "invalid_option_id",
				Message: fmt.Sprintf("option id %q must be A..F", opt.ID),
			})
		} else if optSet[opt.ID] {
			errs = append(errs, ValidationError{
				Field:   fmt.Sprintf("options[%d].id", i),
				Code:    "duplicate_option_id",
				Message: fmt.Sprintf("duplicate option id %q", opt.ID),
			})
		} else {
			optSet[opt.ID] = true
		}

		if opt.Text == "" {
			errs = append(errs, ValidationError{
				Field:   fmt.Sprintf("options[%d].text", i),
				Code:    "required",
				Message: "option text is required",
			})
		}
	}

	dedupCorrect := make([]string, 0, len(q.Correct))
	correctSet := make(map[string]bool, len(q.Correct))
	for i, cid := range q.Correct {
		if cid == "" {
			errs = append(errs, ValidationError{
				Field:   fmt.Sprintf("correct[%d]", i),
				Code:    "required",
				Message: "correct option id cannot be empty",
			})
			continue
		}
		if len(optSet) > 0 && !optSet[cid] {
			errs = append(errs, ValidationError{
				Field:   fmt.Sprintf("correct[%d]", i),
				Code:    "unknown_correct_id",
				Message: fmt.Sprintf("correct id %q does not match any option", cid),
			})
			continue
		}
		if !correctSet[cid] {
			correctSet[cid] = true
			dedupCorrect = append(dedupCorrect, cid)
		}
	}
	q.Correct = dedupCorrect

	if q.Type == "single" {
		if len(q.Correct) != 1 {
			errs = append(errs, ValidationError{
				Field:   "correct",
				Code:    "invalid_correct_count",
				Message: fmt.Sprintf("single-choice questions must have exactly 1 correct answer, got %d", len(q.Correct)),
			})
		}
	} else {
		if len(q.Correct) < 1 {
			errs = append(errs, ValidationError{
				Field:   "correct",
				Code:    "invalid_correct_count",
				Message: "multiple-choice questions must have at least 1 correct answer",
			})
		}
		if q.ExactCount < 0 {
			errs = append(errs, ValidationError{
				Field:   "exact_count",
				Code:    "invalid_exact_count",
				Message: "exact_count cannot be negative",
			})
		} else if q.ExactCount == 0 {
			q.ExactCount = len(q.Correct)
		} else if q.ExactCount != len(q.Correct) {
			errs = append(errs, ValidationError{
				Field:   "exact_count",
				Code:    "exact_count_mismatch",
				Message: fmt.Sprintf("exact_count (%d) does not match number of correct options (%d)", q.ExactCount, len(q.Correct)),
			})
		}
		if q.Scoring == "" {
			q.Scoring = "partial_half"
		} else if q.Scoring != "partial_half" && q.Scoring != "exact" {
			errs = append(errs, ValidationError{
				Field:   "scoring",
				Code:    "invalid_scoring",
				Message: fmt.Sprintf("unsupported scoring %q; expected partial_half or exact", q.Scoring),
			})
		}
	}

	if len(errs) > 0 {
		return errs
	}

	// Anti-leak check: reject emphasis formatting present on >=1 correct option and 0 wrong options.
	correctEmphasis := 0
	wrongEmphasis := 0
	for _, opt := range q.Options {
		if emphasisLeakRe.MatchString(opt.Text) {
			if correctSet[opt.ID] {
				correctEmphasis++
			} else {
				wrongEmphasis++
			}
		}
	}
	if correctEmphasis >= 1 && wrongEmphasis == 0 {
		errs = append(errs, ValidationError{
			Field:   "options",
			Code:    "answer_leak",
			Message: "emphasis formatting (markdown or HTML) appears in correct option(s) but in none of the incorrect options",
		})
		return errs
	}

	// Cross-reference & shuffle guard.
	hasCrossRef := false
	for _, opt := range q.Options {
		if crossRefRe.MatchString(opt.Text) {
			hasCrossRef = true
			break
		}
	}
	if !allowShuffle {
		return nil
	}
	// An explanation that names options by letter would point at the wrong ones once shuffled.
	if hasCrossRef || explanationNamesLetters(q.Explanation) {
		f := false
		q.Shuffle = &f
		return nil
	}

	if q.Shuffle == nil || *q.Shuffle {
		shuffleOptionsAndRemap(q, rng)
		t := true
		q.Shuffle = &t
	}
	return nil
}

func validateShortAnswer(q *QuestionPayload) []ValidationError {
	var errs []ValidationError
	if len(q.Options) > 0 {
		errs = append(errs, ValidationError{
			Field:   "options",
			Code:    "unexpected_options",
			Message: "short_answer questions must not define options",
		})
	}
	if len(q.Correct) > 0 {
		errs = append(errs, ValidationError{
			Field:   "correct",
			Code:    "unexpected_correct",
			Message: "short_answer questions must not define correct option IDs",
		})
	}
	if q.Answer != nil {
		errs = append(errs, ValidationError{
			Field:   "answer",
			Code:    "unexpected_answer",
			Message: "short_answer questions must not define numeric answer",
		})
	}
	if len(q.Items) > 0 {
		errs = append(errs, ValidationError{
			Field:   "items",
			Code:    "unexpected_items",
			Message: "short_answer questions must not define ordering items",
		})
	}
	if len(q.CorrectOrder) > 0 {
		errs = append(errs, ValidationError{
			Field:   "correct_order",
			Code:    "unexpected_correct_order",
			Message: "short_answer questions must not define correct_order",
		})
	}

	if q.SampleAnswer == "" {
		errs = append(errs, ValidationError{
			Field:   "sample_answer",
			Code:    "required",
			Message: "sample_answer is required for short_answer questions",
		})
	}
	if len(q.Rubric) < 1 || len(q.Rubric) > 10 {
		errs = append(errs, ValidationError{
			Field:   "rubric",
			Code:    "invalid_rubric_count",
			Message: fmt.Sprintf("expected between 1 and 10 rubric entries, got %d", len(q.Rubric)),
		})
	} else {
		for i, entry := range q.Rubric {
			if entry == "" {
				errs = append(errs, ValidationError{
					Field:   fmt.Sprintf("rubric[%d]", i),
					Code:    "required",
					Message: "rubric entry cannot be empty",
				})
			}
		}
	}

	if q.GradingMode == "" {
		q.GradingMode = "ai"
	} else if q.GradingMode != "ai" && q.GradingMode != "self" {
		errs = append(errs, ValidationError{
			Field:   "grading_mode",
			Code:    "invalid_grading_mode",
			Message: fmt.Sprintf("unsupported grading_mode %q; expected ai or self", q.GradingMode),
		})
	}
	return errs
}

func validateOrdering(q *QuestionPayload, rng *rand.Rand, allowShuffle bool) []ValidationError {
	var errs []ValidationError
	if len(q.Options) > 0 {
		errs = append(errs, ValidationError{
			Field:   "options",
			Code:    "unexpected_options",
			Message: "ordering questions must not define options",
		})
	}
	if len(q.Correct) > 0 {
		errs = append(errs, ValidationError{
			Field:   "correct",
			Code:    "unexpected_correct",
			Message: "ordering questions must not define correct option IDs",
		})
	}
	if q.Answer != nil {
		errs = append(errs, ValidationError{
			Field:   "answer",
			Code:    "unexpected_answer",
			Message: "ordering questions must not define numeric answer",
		})
	}
	if len(q.Rubric) > 0 {
		errs = append(errs, ValidationError{
			Field:   "rubric",
			Code:    "unexpected_rubric",
			Message: "ordering questions must not define rubric",
		})
	}
	if q.SampleAnswer != "" {
		errs = append(errs, ValidationError{
			Field:   "sample_answer",
			Code:    "unexpected_sample_answer",
			Message: "ordering questions must not define sample_answer",
		})
	}

	if q.Scoring == "" {
		q.Scoring = "kendall"
	} else if q.Scoring != "kendall" && q.Scoring != "exact" {
		errs = append(errs, ValidationError{
			Field:   "scoring",
			Code:    "invalid_scoring",
			Message: fmt.Sprintf("unsupported scoring %q; expected kendall or exact", q.Scoring),
		})
	}

	if len(q.Items) < 2 || len(q.Items) > 8 {
		errs = append(errs, ValidationError{
			Field:   "items",
			Code:    "invalid_item_count",
			Message: fmt.Sprintf("expected between 2 and 8 items, got %d", len(q.Items)),
		})
		return errs
	}

	itemSet := make(map[string]bool, len(q.Items))
	for i, item := range q.Items {
		if item.ID == "" {
			errs = append(errs, ValidationError{
				Field:   fmt.Sprintf("items[%d].id", i),
				Code:    "required",
				Message: "item id is required",
			})
		} else if !isValidItemID(item.ID) {
			errs = append(errs, ValidationError{
				Field:   fmt.Sprintf("items[%d].id", i),
				Code:    "invalid_item_id",
				Message: fmt.Sprintf("item id %q must be 1..16 printable non-whitespace characters", item.ID),
			})
		} else if itemSet[item.ID] {
			errs = append(errs, ValidationError{
				Field:   fmt.Sprintf("items[%d].id", i),
				Code:    "duplicate_item_id",
				Message: fmt.Sprintf("duplicate item id %q", item.ID),
			})
		} else {
			itemSet[item.ID] = true
		}

		if item.Text == "" {
			errs = append(errs, ValidationError{
				Field:   fmt.Sprintf("items[%d].text", i),
				Code:    "required",
				Message: "item text is required",
			})
		}
	}

	if len(q.CorrectOrder) != len(q.Items) {
		errs = append(errs, ValidationError{
			Field:   "correct_order",
			Code:    "invalid_correct_order",
			Message: fmt.Sprintf("correct_order length (%d) must match items length (%d)", len(q.CorrectOrder), len(q.Items)),
		})
	}

	seenOrder := make(map[string]bool, len(q.CorrectOrder))
	for i, cid := range q.CorrectOrder {
		if cid == "" {
			errs = append(errs, ValidationError{
				Field:   fmt.Sprintf("correct_order[%d]", i),
				Code:    "required",
				Message: "correct_order entry cannot be empty",
			})
			continue
		}
		if len(itemSet) > 0 && !itemSet[cid] {
			errs = append(errs, ValidationError{
				Field:   fmt.Sprintf("correct_order[%d]", i),
				Code:    "unknown_item_id",
				Message: fmt.Sprintf("correct_order id %q does not match any item", cid),
			})
			continue
		}
		if seenOrder[cid] {
			errs = append(errs, ValidationError{
				Field:   fmt.Sprintf("correct_order[%d]", i),
				Code:    "duplicate_item_id",
				Message: fmt.Sprintf("duplicate id %q in correct_order", cid),
			})
			continue
		}
		seenOrder[cid] = true
	}
	if len(errs) == 0 && len(seenOrder) != len(itemSet) {
		errs = append(errs, ValidationError{
			Field:   "correct_order",
			Code:    "invalid_correct_order",
			Message: "correct_order must be an exact permutation of items",
		})
	}

	if len(errs) > 0 {
		return errs
	}

	if allowShuffle && (q.Shuffle == nil || *q.Shuffle) {
		shuffleOrderingAndRemap(q, rng)
		t := true
		q.Shuffle = &t
	}
	return nil
}

func isValidItemID(id string) bool {
	if len(id) == 0 || len(id) > 16 {
		return false
	}
	for _, r := range id {
		if !unicode.IsPrint(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

// thinkingAloudRe matches a model second-guessing itself inside text meant for the learner.
var thinkingAloudRe = regexp.MustCompile(`(?:^|[.!?:;]\s+)(?:Wait|Hmm|Actually, wait)\b\s*[,.:!-]|(?i:\blet me (?:re-?(?:compute|calculate|check|do|think|consider)|double.check)\b|\b(?:re-?)?checking (?:this |it )?directly:)`)

// promptAloudRe matches a prompt that takes back what it just said: "The price is 49? No — it is 48."
var promptAloudRe = regexp.MustCompile(`\?\s+No\s*[—–:-]\s|(?i:\bscratch that\b|(?:^|[.?!]\s+)correction:)`)

// letterRefRe matches prose that names an option by its letter: "option B", "(C)", "D: ...", or a
// sentence opening with a bare letter ("B must grow"). "A" opens ordinary sentences, so a bare
// "A" only counts before a verb-like word. A false match merely skips the shuffle.
var letterRefRe = regexp.MustCompile(`(?i:\b(?:options?|choices?|answers?)\s+)\(?[A-H]\b|\([A-H]\)|(?:^|[.;:!?]\s+)(?:[B-H](?:\s+[a-z]|\s*[:,)])|A(?:\s+(?:is|does|has|uses|was|can|cannot|fails|omits|ignores|allocates)\b|\s*[:,)]))`)

// ordinalRefRe matches "the first and third statements".
var ordinalRefRe = regexp.MustCompile(`(?i)\b(?:first|second|third|fourth|fifth|sixth|last)(?:,? (?:and|or) (?:the )?\w+)? (?:options?|statements?|choices?)\b`)

func explanationNamesLetters(explanation string) bool {
	return letterRefRe.MatchString(explanation) || ordinalRefRe.MatchString(explanation)
}

func shuffleOptionsAndRemap(q *QuestionPayload, rng *rand.Rand) {
	swap := func(i, j int) {
		q.Options[i], q.Options[j] = q.Options[j], q.Options[i]
	}
	if rng != nil {
		rng.Shuffle(len(q.Options), swap)
	} else {
		rand.Shuffle(len(q.Options), swap)
	}

	oldToNew := make(map[string]string, len(q.Options))
	for i := range q.Options {
		newID := string(rune('A' + i))
		oldToNew[q.Options[i].ID] = newID
		q.Options[i].ID = newID
	}
	for i, oldID := range q.Correct {
		q.Correct[i] = oldToNew[oldID]
	}
	slices.Sort(q.Correct)
}

func shuffleOrderingAndRemap(q *QuestionPayload, rng *rand.Rand) {
	swap := func(i, j int) {
		q.Items[i], q.Items[j] = q.Items[j], q.Items[i]
	}
	for attempt := 0; attempt < 16; attempt++ {
		if rng != nil {
			rng.Shuffle(len(q.Items), swap)
		} else {
			rand.Shuffle(len(q.Items), swap)
		}
		if len(q.Items) < 2 || !itemsMatchCorrectOrder(q.Items, q.CorrectOrder) {
			break
		}
	}
	if len(q.Items) >= 2 && itemsMatchCorrectOrder(q.Items, q.CorrectOrder) {
		q.Items[0], q.Items[1] = q.Items[1], q.Items[0]
	}

	oldToNew := make(map[string]string, len(q.Items))
	for i := range q.Items {
		newID := string(rune('A' + i))
		oldToNew[q.Items[i].ID] = newID
		q.Items[i].ID = newID
	}
	for i, oldID := range q.CorrectOrder {
		q.CorrectOrder[i] = oldToNew[oldID]
	}
}

func itemsMatchCorrectOrder(items []Option, correctOrder []string) bool {
	if len(items) != len(correctOrder) {
		return false
	}
	for i := range items {
		if items[i].ID != correctOrder[i] {
			return false
		}
	}
	return true
}

func checkChoiceLengthBias(q *QuestionPayload) string {
	if (q.Type != "single" && q.Type != "multiple") || len(q.Options) < 3 {
		return ""
	}
	correctSet := make(map[string]bool, len(q.Correct))
	for _, cid := range q.Correct {
		correctSet[cid] = true
	}
	var correctSum, correctCount int
	var wrongLens []int
	for _, opt := range q.Options {
		n := utf8.RuneCountInString(opt.Text)
		if correctSet[opt.ID] {
			correctSum += n
			correctCount++
		} else {
			wrongLens = append(wrongLens, n)
		}
	}
	if correctCount == 0 || len(wrongLens) == 0 {
		return ""
	}
	sort.Ints(wrongLens)
	var medianWrong float64
	m := len(wrongLens)
	if m%2 == 1 {
		medianWrong = float64(wrongLens[m/2])
	} else {
		medianWrong = float64(wrongLens[m/2-1]+wrongLens[m/2]) / 2.0
	}
	if medianWrong < 8 {
		return ""
	}
	avgCorrect := float64(correctSum) / float64(correctCount)
	if avgCorrect > 2.2*medianWrong {
		return "correct option(s) are noticeably longer than distractors"
	}
	return ""
}

func validateVisual(v *Visual) []ValidationError {
	if v.Content == "" {
		return []ValidationError{{
			Field:   "visual.content",
			Code:    "required",
			Message: "visual.content is required when visual.type is specified",
		}}
	}

	switch v.Type {
	case "text":
		return nil
	case "latex":
		if !hasBalancedLatexDollars(v.Content) {
			return []ValidationError{{
				Field:   "visual.content",
				Code:    "unbalanced_latex",
				Message: "latex content has unbalanced $ or $$ delimiters",
			}}
		}
		return nil
	case "mermaid":
		fields := strings.Fields(v.Content)
		if len(fields) == 0 || !allowedMermaidHeaders[fields[0]] {
			return []ValidationError{{
				Field:   "visual.content",
				Code:    "invalid_mermaid_header",
				Message: "mermaid diagram must begin with a valid diagram header (flowchart, graph, sequenceDiagram, stateDiagram, stateDiagram-v2, classDiagram, erDiagram, xychart-beta)",
			}}
		}
		if err := hasBalancedMermaidBrackets(v.Content, fields[0]); err != nil {
			return []ValidationError{{
				Field:   "visual.content",
				Code:    "invalid_mermaid_syntax",
				Message: err.Error(),
			}}
		}
		return nil
	case "svg":
		if err := validateSafeSVG(v.Content); err != nil {
			return []ValidationError{{
				Field:   "visual.content",
				Code:    "unsafe_svg",
				Message: err.Error(),
			}}
		}
		return nil
	default:
		return []ValidationError{{
			Field:   "visual.type",
			Code:    "invalid_visual_type",
			Message: fmt.Sprintf("unsupported visual.type %q", v.Type),
		}}
	}
}

func hasBalancedLatexDollars(s string) bool {
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); {
		if s[i] == '\\' && i+1 < len(s) {
			i += 2
			continue
		}
		if s[i] == '$' {
			if i+1 < len(s) && s[i+1] == '$' {
				if inSingle {
					return false
				}
				inDouble = !inDouble
				i += 2
				continue
			}
			if inDouble {
				return false
			}
			inSingle = !inSingle
		}
		i++
	}
	return !inSingle && !inDouble
}

func hasBalancedMermaidBrackets(content string, header string) error {
	scanText := content
	if header == "erDiagram" {
		// ER relationship cardinality markers (e.g. ||--o{, }|..|{) legitimately use asymmetric braces.
		scanText = erCardinalityRe.ReplaceAllString(scanText, " ")
	}
	inQuote := false
	stack := make([]byte, 0, 16)
	for i := 0; i < len(scanText); i++ {
		ch := scanText[i]
		if inQuote {
			if ch == '\\' && i+1 < len(scanText) {
				i++
				continue
			}
			if ch == '"' {
				inQuote = false
			}
			continue
		}
		if ch == '%' && i+1 < len(scanText) && scanText[i+1] == '%' {
			for i < len(scanText) && scanText[i] != '\n' {
				i++
			}
			continue
		}
		if ch == '"' {
			inQuote = true
			continue
		}
		switch ch {
		case '(', '[', '{':
			stack = append(stack, ch)
		case ')', ']', '}':
			var wantOpen byte
			switch ch {
			case ')':
				wantOpen = '('
			case ']':
				wantOpen = '['
			case '}':
				wantOpen = '{'
			}
			if len(stack) == 0 {
				return fmt.Errorf("unmatched closing %q in mermaid diagram", ch)
			}
			if stack[len(stack)-1] != wantOpen {
				return fmt.Errorf("mismatched %q (expected closing for %q) in mermaid diagram", ch, stack[len(stack)-1])
			}
			stack = stack[:len(stack)-1]
		}
	}
	if len(stack) > 0 {
		return fmt.Errorf("unclosed %q in mermaid diagram", stack[len(stack)-1])
	}
	return nil
}

func validateSafeSVG(raw string) error {
	lowerRaw := strings.ToLower(raw)
	if strings.Contains(lowerRaw, "<![cdata[") || strings.Contains(lowerRaw, "<!--") {
		return fmt.Errorf("SVG comments and CDATA sections are forbidden")
	}
	if strings.Contains(lowerRaw, "<script") || strings.Contains(lowerRaw, ":script") || strings.Contains(lowerRaw, "foreignobject") {
		return fmt.Errorf("forbidden SVG script or foreignObject content")
	}
	if svgEventRawRe.MatchString(raw) {
		return fmt.Errorf("forbidden event handler pattern in SVG")
	}

	dec := xml.NewDecoder(strings.NewReader(raw))
	hasRootSVG := false

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("invalid SVG XML: %w", err)
		}

		switch t := tok.(type) {
		case xml.Comment:
			return fmt.Errorf("SVG XML comments are forbidden")
		case xml.Directive:
			return fmt.Errorf("SVG XML directives are forbidden")
		case xml.CharData:
			cd := strings.ToLower(string(t))
			if strings.Contains(cd, "<script") || strings.Contains(cd, ":script") || strings.Contains(cd, "foreignobject") || strings.Contains(cd, "javascript:") {
				return fmt.Errorf("forbidden text content inside SVG")
			}
		case xml.ProcInst:
			if !strings.EqualFold(t.Target, "xml") {
				return fmt.Errorf("SVG processing instruction %q is forbidden", t.Target)
			}
		case xml.StartElement:
			tag := strings.ToLower(t.Name.Local)
			if !hasRootSVG {
				if tag != "svg" {
					return fmt.Errorf("SVG root element must be <svg>, got <%s>", t.Name.Local)
				}
				hasRootSVG = true
			}
			if !allowedSVGElements[tag] {
				return fmt.Errorf("forbidden SVG element <%s>", t.Name.Local)
			}
			for _, attr := range t.Attr {
				if err := validateSVGAttr(attr); err != nil {
					return err
				}
			}
		}
	}

	if !hasRootSVG {
		return fmt.Errorf("empty SVG document")
	}
	return nil
}

func validateSVGAttr(attr xml.Attr) error {
	// Namespace declarations (xmlns / xmlns:xlink) are safe XML metadata.
	if attr.Name.Space == "xmlns" || (attr.Name.Space == "" && strings.EqualFold(attr.Name.Local, "xmlns")) {
		return nil
	}

	name := strings.ToLower(attr.Name.Local)
	if strings.HasPrefix(name, "on") {
		return fmt.Errorf("forbidden SVG event attribute %q", attr.Name.Local)
	}

	compact := stripWhitespaceAndControl(strings.ToLower(attr.Value))
	if strings.Contains(compact, "javascript:") || strings.Contains(compact, "vbscript:") {
		return fmt.Errorf("forbidden script URI in attribute %q", attr.Name.Local)
	}

	if name == "href" || strings.HasSuffix(name, ":href") || name == "src" {
		if strings.HasPrefix(compact, "http://") || strings.HasPrefix(compact, "https://") || strings.HasPrefix(compact, "//") || strings.HasPrefix(compact, "data:text/html") {
			return fmt.Errorf("external or unsafe URI in attribute %q is forbidden", attr.Name.Local)
		}
	}

	if name == "style" {
		if strings.Contains(compact, "http://") || strings.Contains(compact, "https://") ||
			strings.Contains(compact, "url(") || strings.Contains(compact, "//") ||
			strings.Contains(compact, "\\") || strings.Contains(compact, "@import") ||
			strings.Contains(compact, "expression(") || strings.Contains(compact, "data:") {
			return fmt.Errorf("unsafe CSS value in SVG style attribute")
		}
	}
	return nil
}

func stripWhitespaceAndControl(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// ComputeDedupSignature produces a normalized signature for duplicate detection.
// For single/multiple questions it emits sorted stopword-stripped tokens.
// For numeric questions it emits "skel:<tokens>|vals:<sorted constants>" so
// fresh-number numeric drills on the same formula are not falsely rejected.
func ComputeDedupSignature(q *QuestionPayload) string {
	combined := q.Title + " " + q.Prompt
	if q.Type == "ordering" && len(q.Items) > 0 {
		var b strings.Builder
		b.WriteString(combined)
		for _, item := range q.Items {
			b.WriteByte(' ')
			b.WriteString(item.Text)
		}
		combined = b.String()
	}
	if q.Type == "numeric" {
		vals := make([]string, 0)
		skelText := replaceNumericLiterals(combined, func(num float64) {
			vals = append(vals, strconv.FormatFloat(num, 'g', -1, 64))
		})
		sort.Strings(vals)
		skelTokens := extractTokens(skelText, true)
		return "skel:" + strings.Join(skelTokens, " ") + "|vals:" + strings.Join(vals, ",")
	}
	tokens := extractTokens(combined, false)
	return strings.Join(tokens, " ")
}

func replaceNumericLiterals(s string, onNum func(float64)) string {
	matches := numericLitRe.FindAllStringSubmatchIndex(s, -1)
	if len(matches) == 0 {
		return s
	}
	var b strings.Builder
	last := 0
	for _, m := range matches {
		numStart, numEnd := m[2], m[3]
		b.WriteString(s[last:numStart])
		rawNum := strings.ReplaceAll(s[numStart:numEnd], ",", "")
		if v, err := strconv.ParseFloat(rawNum, 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) {
			onNum(v)
			b.WriteString(" <num> ")
		} else {
			b.WriteString(s[numStart:numEnd])
		}
		last = numEnd
	}
	b.WriteString(s[last:])
	return b.String()
}

func extractTokens(s string, keepNumPlaceholder bool) []string {
	if keepNumPlaceholder {
		s = strings.ReplaceAll(s, "<num>", " numplaceholder ")
	}
	lower := strings.ToLower(s)
	words := strings.FieldsFunc(lower, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	seen := make(map[string]bool, len(words))
	var out []string
	for _, w := range words {
		if keepNumPlaceholder && w == "numplaceholder" {
			w = "<NUM>"
		} else if stopwords[w] {
			continue
		}
		if !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	sort.Strings(out)
	return out
}

func isDuplicate(q *QuestionPayload, sig string, recent []DedupRecord) bool {
	if len(recent) == 0 {
		return false
	}
	if q.Type == "numeric" {
		skelA, valsA, okA := parseNumericSignature(sig)
		if !okA || len(skelA) == 0 {
			return false
		}
		for _, rec := range recent {
			skelB, valsB, okB := parseNumericSignature(rec.Signature)
			if !okB || len(skelB) == 0 {
				continue
			}
			if jaccardSimilarity(skelA, skelB) >= 0.85 && slices.Equal(valsA, valsB) {
				return true
			}
		}
		return false
	}

	toksA := strings.Fields(sig)
	if len(toksA) == 0 {
		return false
	}
	for _, rec := range recent {
		if strings.HasPrefix(rec.Signature, "skel:") {
			continue
		}
		var toksB []string
		if rec.Signature != "" {
			toksB = strings.Fields(rec.Signature)
		} else if rec.Title != "" {
			toksB = extractTokens(rec.Title, false)
		}
		if len(toksB) == 0 {
			continue
		}
		if jaccardSimilarity(toksA, toksB) >= 0.50 {
			return true
		}
	}
	return false
}

func parseNumericSignature(sig string) (skel []string, vals []string, ok bool) {
	if !strings.HasPrefix(sig, "skel:") {
		return nil, nil, false
	}
	rest := strings.TrimPrefix(sig, "skel:")
	parts := strings.SplitN(rest, "|vals:", 2)
	if len(parts) != 2 {
		return nil, nil, false
	}
	skel = strings.Fields(parts[0])
	if parts[1] != "" {
		vals = strings.Split(parts[1], ",")
	}
	return skel, vals, true
}

func jaccardSimilarity(a, b []string) float64 {
	if len(a) == 0 && len(b) == 0 {
		return 1.0
	}
	if len(a) == 0 || len(b) == 0 {
		return 0.0
	}
	setA := make(map[string]bool, len(a))
	for _, s := range a {
		setA[s] = true
	}
	inter := 0
	seenB := make(map[string]bool, len(b))
	for _, s := range b {
		if seenB[s] {
			continue
		}
		seenB[s] = true
		if setA[s] {
			inter++
		}
	}
	union := len(setA) + len(seenB) - inter
	if union == 0 {
		return 0.0
	}
	return float64(inter) / float64(union)
}
