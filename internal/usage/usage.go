// Package usage carries AI-call attribution (room, user, purpose) through a context.Context and
// defines the record the LLM and vision clients hand to a Sink after every HTTP response.
// It stores counts only: never prompt text, IPs or user agents.
package usage

import (
	"context"
	"encoding/json"
	"math"
)

// Purposes recorded in llm_usage.purpose.
const (
	PurposeGenerate    = "generate"     // question generation
	PurposeVerify      = "verify"       // blind answer-key verifier
	PurposeDiagnose    = "diagnose"     // wrong-answer misconception diagnosis
	PurposeClarify     = "clarify"      // Ask Why / dispute reply
	PurposeGrade       = "grade"        // short-answer rubric grading
	PurposeIndexSource = "index_source" // skill indexing of an uploaded source
	PurposeVision      = "vision"       // image/PDF page to Markdown
	PurposeBench       = "bench"        // `lockin bench`
	PurposeOther       = "other"        // untagged call
)

// Tag says who an AI call was made for. Empty fields mean "none".
type Tag struct {
	RoomID  string
	UserID  string
	Purpose string
}

// Record is one HTTP attempt that got a response. Tokens are 0 when the server omitted usage.
type Record struct {
	Tag
	Model            string
	PromptTokens     int
	CompletionTokens int
	OK               bool
}

// Sink receives records. Implementations must not fail the caller: swallow and log errors.
type Sink interface {
	RecordUsage(Record)
}

// SinkFunc adapts a function to a Sink.
type SinkFunc func(Record)

// RecordUsage calls f.
func (f SinkFunc) RecordUsage(r Record) { f(r) }

type ctxKey struct{}

// With returns ctx carrying t. A non-empty field of t replaces the same field of any tag
// already on ctx, so callers can add a user to a room-level tag.
func With(ctx context.Context, t Tag) context.Context {
	cur := From(ctx)
	if t.RoomID != "" {
		cur.RoomID = t.RoomID
	}
	if t.UserID != "" {
		cur.UserID = t.UserID
	}
	if t.Purpose != "" {
		cur.Purpose = t.Purpose
	}
	return context.WithValue(ctx, ctxKey{}, cur)
}

// From returns the tag on ctx (zero when none).
func From(ctx context.Context) Tag {
	t, _ := ctx.Value(ctxKey{}).(Tag)
	return t
}

// Usage is the token usage of one response.
type Usage struct {
	PromptTokens     int
	CompletionTokens int
}

// Parse reads an OpenAI-compatible `usage` object leniently: a missing, null or malformed object
// (or field) yields 0 instead of an error, so odd servers never break the call being counted.
func Parse(raw json.RawMessage) Usage {
	var v struct {
		Prompt     float64 `json:"prompt_tokens"`
		Completion float64 `json:"completion_tokens"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &v) != nil {
		return Usage{}
	}
	return Usage{PromptTokens: clamp(v.Prompt), CompletionTokens: clamp(v.Completion)}
}

func clamp(f float64) int {
	if math.IsNaN(f) || f < 0 {
		return 0
	}
	return int(min(f, 1<<31))
}
