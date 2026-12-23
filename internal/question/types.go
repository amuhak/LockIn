// Package question defines canonical question schemas, DTO answer-stripping,
// safe mathematical expression evaluation, validation guardrails, deduplication,
// and deterministic grading for LockIn v0.1.
package question

import (
	"encoding/json"
	"strings"
)

// Option represents a single choice in a single-select or multi-select question.
// It accepts both "id" and "key" during JSON unmarshaling for LLM compatibility,
// and always serializes canonically as "id".
type Option struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// UnmarshalJSON decodes an Option, falling back to "key" if "id" is omitted.
func (o *Option) UnmarshalJSON(data []byte) error {
	type optionAlias struct {
		ID   string `json:"id"`
		Key  string `json:"key"`
		Text string `json:"text"`
	}
	var aux optionAlias
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	id := strings.TrimSpace(aux.ID)
	if id == "" {
		id = strings.TrimSpace(aux.Key)
	}
	o.ID = id
	o.Text = aux.Text
	return nil
}

// Visual holds an optional structured visual aid attached to a question.
type Visual struct {
	Type    string `json:"type,omitempty"`
	Content string `json:"content,omitempty"`
	Alt     string `json:"alt,omitempty"`
}

// NumericAnswer holds the canonical grading configuration for a numeric question.
type NumericAnswer struct {
	Value           float64   `json:"value"`
	AcceptedValues  []float64 `json:"accepted_values,omitempty"`
	Expr            string    `json:"expr,omitempty"`
	Tolerance       float64   `json:"tolerance,omitempty"`
	Unit            string    `json:"unit,omitempty"`
	AcceptFractions bool      `json:"accept_fractions,omitempty"`
	ConventionNote  string    `json:"convention_note,omitempty"`
}

// QuestionPayload is the canonical validated payload persisted in SQLite.
type QuestionPayload struct {
	Title       string         `json:"title"`
	Skill       string         `json:"skill"`
	Difficulty  int            `json:"difficulty"`
	Type        string         `json:"type"`
	TimerSec    int            `json:"timer_sec"`
	Prompt      string         `json:"prompt"`
	Visual      *Visual        `json:"visual,omitempty"`
	Options     []Option       `json:"options,omitempty"`
	Correct     []string       `json:"correct,omitempty"`
	ExactCount  int            `json:"exact_count,omitempty"`
	Scoring     string         `json:"scoring,omitempty"`
	Shuffle     *bool          `json:"shuffle,omitempty"`
	Answer       *NumericAnswer `json:"answer,omitempty"`
	Rubric       []string       `json:"rubric,omitempty"`
	SampleAnswer string         `json:"sample_answer,omitempty"`
	GradingMode  string         `json:"grading_mode,omitempty"` // "ai" | "self"
	Items        []Option       `json:"items,omitempty"`
	CorrectOrder []string       `json:"correct_order,omitempty"`
	Explanation  string         `json:"explanation"`
	SourceRef    string         `json:"source_ref,omitempty"`
	// Cancelled marks a revealed question whose key turned out to be wrong: it counts for nothing.
	// Only a cancellation sets it; validation clears it.
	Cancelled bool `json:"cancelled,omitempty"`
	// Contested says why a question was cancelled: the reviewers could not agree on its key.
	Contested bool `json:"contested,omitempty"`
}

// NumericHint exposes non-secret input formatting hints for numeric questions.
type NumericHint struct {
	Unit            string `json:"unit,omitempty"`
	AcceptFractions bool   `json:"accept_fractions,omitempty"`
}

// PublicQuestionDTO is sent to clients during ACTIVE, GRADING, and PAUSED states.
// It structurally omits Correct, Answer, and Explanation so answers cannot leak.
type PublicQuestionDTO struct {
	ID             int64        `json:"id"`
	SeqNum         int          `json:"seq_num"`
	Title          string       `json:"title"`
	Skill          string       `json:"skill"`
	SkillDisplay   string       `json:"skill_display,omitempty"` // the room's name for Skill; filled by the room hub
	Difficulty     int          `json:"difficulty"`
	Type           string       `json:"type"`
	TimerSec       int          `json:"timer_sec"`
	Prompt         string       `json:"prompt"`
	Visual         *Visual      `json:"visual,omitempty"`
	Options        []Option     `json:"options,omitempty"`
	ExactCount     int          `json:"exact_count,omitempty"`
	Items          []Option     `json:"items,omitempty"`
	GradingMode    string       `json:"grading_mode,omitempty"`
	NumericHint    *NumericHint `json:"numeric_hint,omitempty"`
	SourceRef      string       `json:"source_ref,omitempty"`
	IsSpacedReplay bool         `json:"is_spaced_replay"`
}

// RevealedNumericAnswer contains the revealed answer details for numeric questions.
type RevealedNumericAnswer struct {
	Value          float64   `json:"value"`
	AcceptedValues []float64 `json:"accepted_values,omitempty"`
	Tolerance      float64   `json:"tolerance,omitempty"`
	Unit           string    `json:"unit,omitempty"`
	ConventionNote string    `json:"convention_note,omitempty"`
}

// RevealedQuestionDTO is sent only after the room transitions to REVEALED.
type RevealedQuestionDTO struct {
	PublicQuestionDTO
	Correct      []string               `json:"correct,omitempty"`
	Answer       *RevealedNumericAnswer `json:"answer,omitempty"`
	Rubric       []string               `json:"rubric,omitempty"`
	SampleAnswer string                 `json:"sample_answer,omitempty"`
	CorrectOrder []string               `json:"correct_order,omitempty"`
	Explanation  string                 `json:"explanation"`
	Cancelled    bool                   `json:"cancelled,omitempty"`
	Contested    bool                   `json:"contested,omitempty"`
	// BasedOn lists the uploaded passages the question was generated from. Reveal-only; filled by
	// the room hub (the question package knows nothing of the database).
	BasedOn []BasedOnRef `json:"based_on,omitempty"`
}

// BasedOnRef names one source passage behind a generated question.
type BasedOnRef struct {
	SourceName string `json:"source_name"`
	Heading    string `json:"heading,omitempty"`
	Page       string `json:"page,omitempty"`
}

// ToPublicDTO returns an answer-stripped PublicQuestionDTO safe to send before reveal.
func (q *QuestionPayload) ToPublicDTO(id int64, seqNum int, isSpacedReplay bool) PublicQuestionDTO {
	dto := PublicQuestionDTO{
		ID:             id,
		SeqNum:         seqNum,
		Title:          q.Title,
		Skill:          q.Skill,
		Difficulty:     q.Difficulty,
		Type:           q.Type,
		TimerSec:       q.TimerSec,
		Prompt:         q.Prompt,
		ExactCount:     q.ExactCount,
		GradingMode:    q.GradingMode,
		SourceRef:      q.SourceRef,
		IsSpacedReplay: isSpacedReplay,
	}
	if q.Visual != nil {
		v := *q.Visual
		dto.Visual = &v
	}
	if len(q.Options) > 0 {
		dto.Options = make([]Option, len(q.Options))
		copy(dto.Options, q.Options)
	}
	if len(q.Items) > 0 {
		dto.Items = make([]Option, len(q.Items))
		copy(dto.Items, q.Items)
	}
	if q.Type == "numeric" && q.Answer != nil {
		dto.NumericHint = &NumericHint{
			Unit:            q.Answer.Unit,
			AcceptFractions: q.Answer.AcceptFractions,
		}
	}
	return dto
}

// ToRevealedDTO returns a RevealedQuestionDTO including canonical answers and explanation.
func (q *QuestionPayload) ToRevealedDTO(id int64, seqNum int, isSpacedReplay bool) RevealedQuestionDTO {
	dto := RevealedQuestionDTO{
		PublicQuestionDTO: q.ToPublicDTO(id, seqNum, isSpacedReplay),
		SampleAnswer:      q.SampleAnswer,
		Explanation:       q.Explanation,
		Cancelled:         q.Cancelled,
		Contested:         q.Contested,
	}
	if len(q.Correct) > 0 {
		dto.Correct = make([]string, len(q.Correct))
		copy(dto.Correct, q.Correct)
	}
	if len(q.Rubric) > 0 {
		dto.Rubric = make([]string, len(q.Rubric))
		copy(dto.Rubric, q.Rubric)
	}
	if len(q.CorrectOrder) > 0 {
		dto.CorrectOrder = make([]string, len(q.CorrectOrder))
		copy(dto.CorrectOrder, q.CorrectOrder)
	}
	if q.Type == "numeric" && q.Answer != nil {
		ans := &RevealedNumericAnswer{
			Value:          q.Answer.Value,
			Tolerance:      q.Answer.Tolerance,
			Unit:           q.Answer.Unit,
			ConventionNote: q.Answer.ConventionNote,
		}
		if len(q.Answer.AcceptedValues) > 0 {
			ans.AcceptedValues = make([]float64, len(q.Answer.AcceptedValues))
			copy(ans.AcceptedValues, q.Answer.AcceptedValues)
		}
		dto.Answer = ans
	}
	return dto
}
