package question

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
)

// AnswerSubmission represents a player's submitted answer payload.
type AnswerSubmission struct {
	Choice  string   `json:"choice,omitempty"`
	Choices []string `json:"choices,omitempty"`
	Text    string   `json:"text,omitempty"`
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
