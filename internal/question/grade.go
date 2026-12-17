package question

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
)

// ErrManualGradingRequired indicates that a question cannot be deterministically graded
// synchronously (e.g. short_answer questions graded by AI or self-evaluation).
var ErrManualGradingRequired = errors.New("question requires manual or async grading")

// NeedsAsyncGrading reports whether a question requires asynchronous AI grading.
func NeedsAsyncGrading(q *QuestionPayload) bool {
	return q != nil && q.Type == "short_answer" && (q.GradingMode == "" || q.GradingMode == "ai")
}

// AnswerSubmission represents a player's submitted answer payload.
type AnswerSubmission struct {
	Choice  string   `json:"choice,omitempty"`
	Choices []string `json:"choices,omitempty"`
	Text    string   `json:"text,omitempty"`
	Order   []string `json:"order,omitempty"`
}

// Grade deterministically evaluates a player's JSON-encoded AnswerSubmission
// against a validated QuestionPayload and returns score in [0.0, 1.0] plus feedback.
func Grade(q *QuestionPayload, answerJSON []byte) (score float64, feedback string, err error) {
	if q == nil {
		return 0, "", errors.New("question payload is nil")
	}

	var sub AnswerSubmission
	if len(bytes.TrimSpace(answerJSON)) > 0 {
		if err := json.Unmarshal(answerJSON, &sub); err != nil {
			return 0, "", fmt.Errorf("invalid answer JSON: %w", err)
		}
	}

	switch q.Type {
	case "single":
		return gradeSingle(q, sub)
	case "multiple":
		return gradeMultiple(q, sub)
	case "numeric":
		return gradeNumeric(q, sub)
	case "short_answer":
		return 0, "", ErrManualGradingRequired
	case "ordering":
		return gradeOrdering(q, sub)
	default:
		return 0, "", fmt.Errorf("unsupported question type %q", q.Type)
	}
}

func gradeSingle(q *QuestionPayload, sub AnswerSubmission) (float64, string, error) {
	if len(q.Correct) == 0 {
		return 0, "", errors.New("single question has no correct answer configured")
	}
	sel := strings.TrimSpace(sub.Choice)
	if sel == "" && len(sub.Choices) > 0 {
		sel = strings.TrimSpace(sub.Choices[0])
	}
	sel = strings.ToUpper(sel)
	if sel == "" {
		return 0.0, "No answer submitted", nil
	}
	expected := strings.ToUpper(strings.TrimSpace(q.Correct[0]))
	if sel == expected {
		return 1.0, "Correct.", nil
	}
	return 0.0, fmt.Sprintf("Incorrect (selected %s, expected %s).", sel, expected), nil
}

func gradeMultiple(q *QuestionPayload, sub AnswerSubmission) (float64, string, error) {
	if len(q.Correct) == 0 {
		return 0, "", errors.New("multiple question has no correct answers configured")
	}

	selected := make(map[string]bool)
	for _, c := range sub.Choices {
		norm := strings.ToUpper(strings.TrimSpace(c))
		if norm != "" {
			selected[norm] = true
		}
	}
	if len(selected) == 0 && strings.TrimSpace(sub.Choice) != "" {
		selected[strings.ToUpper(strings.TrimSpace(sub.Choice))] = true
	}
	if len(selected) == 0 {
		return 0.0, "No answer submitted", nil
	}

	correctSet := make(map[string]bool, len(q.Correct))
	for _, c := range q.Correct {
		correctSet[strings.ToUpper(strings.TrimSpace(c))] = true
	}

	hits := 0
	for sel := range selected {
		if !correctSet[sel] {
			return 0.0, fmt.Sprintf("Incorrect (option %s is not correct).", sel), nil
		}
		hits++
	}

	if hits == len(correctSet) {
		return 1.0, "Correct.", nil
	}
	if q.Scoring == "exact" {
		return 0.0, "Incomplete selection (exact scoring).", nil
	}
	return 0.5, "Partially correct (subset of correct options selected).", nil
}

func gradeNumeric(q *QuestionPayload, sub AnswerSubmission) (float64, string, error) {
	if q.Answer == nil {
		return 0, "", errors.New("numeric question has no answer configured")
	}
	raw := strings.TrimSpace(sub.Text)
	if raw == "" {
		return 0.0, "No answer submitted", nil
	}

	val, parseErr := ParseNumericInput(raw, q.Answer.Unit, q.Answer.AcceptFractions)
	if parseErr != nil {
		return 0.0, fmt.Sprintf("Invalid numeric answer: %v", parseErr), nil
	}

	tol := math.Max(q.Answer.Tolerance, 1e-9)
	matched := math.Abs(val-q.Answer.Value) <= tol
	if !matched {
		for _, av := range q.Answer.AcceptedValues {
			if math.Abs(val-av) <= tol {
				matched = true
				break
			}
		}
	}

	if matched {
		if q.Answer.ConventionNote != "" {
			return 1.0, "Correct. " + q.Answer.ConventionNote, nil
		}
		return 1.0, "Correct.", nil
	}

	fb := fmt.Sprintf("Incorrect (submitted %g, expected %g).", val, q.Answer.Value)
	if q.Answer.ConventionNote != "" {
		fb += " " + q.Answer.ConventionNote
	}
	return 0.0, fb, nil
}

func gradeOrdering(q *QuestionPayload, sub AnswerSubmission) (float64, string, error) {
	if len(q.CorrectOrder) == 0 {
		return 0, "", errors.New("ordering question has no correct_order configured")
	}
	if len(sub.Order) == 0 {
		return 0.0, "No ordering submitted", nil
	}

	expected := make([]string, len(q.CorrectOrder))
	posInExpected := make(map[string]int, len(q.CorrectOrder))
	for i, id := range q.CorrectOrder {
		norm := strings.ToUpper(strings.TrimSpace(id))
		expected[i] = norm
		posInExpected[norm] = i
	}

	if len(sub.Order) != len(expected) {
		return 0.0, "Incomplete or invalid ordering.", nil
	}

	subOrder := make([]string, len(sub.Order))
	seen := make(map[string]bool, len(sub.Order))
	for i, id := range sub.Order {
		norm := strings.ToUpper(strings.TrimSpace(id))
		if norm == "" || seen[norm] {
			return 0.0, "Incomplete or invalid ordering.", nil
		}
		if _, ok := posInExpected[norm]; !ok {
			return 0.0, "Incomplete or invalid ordering.", nil
		}
		seen[norm] = true
		subOrder[i] = norm
	}

	if slices.Equal(subOrder, expected) {
		return 1.0, "Correct.", nil
	}
	if q.Scoring == "exact" {
		return 0.0, "Incorrect order (exact scoring).", nil
	}

	n := len(subOrder)
	totalPairs := n * (n - 1) / 2
	if totalPairs == 0 {
		return 0.0, "Incomplete or invalid ordering.", nil
	}

	concordant := 0
	for i := 0; i < n; i++ {
		for j := i + 1; j < n; j++ {
			if posInExpected[subOrder[i]] < posInExpected[subOrder[j]] {
				concordant++
			}
		}
	}

	score := float64(concordant) / float64(totalPairs)
	if score < 0.0 {
		score = 0.0
	} else if score > 1.0 {
		score = 1.0
	}
	return score, fmt.Sprintf("Partially ordered (%d/%d pairs in relative order).", concordant, totalPairs), nil
}
