package llm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/amuhak/lockin/internal/mastery"
	"github.com/amuhak/lockin/internal/question"
	"github.com/amuhak/lockin/internal/usage"
)

const maxBenchSampleErrors = 10

// BenchReport summarizes reliability, JSON repair, validation, blind
// verification, latency, and visual distribution metrics across a benchmark run.
type BenchReport struct {
	Model              string         `json:"model"`
	Turns              int            `json:"turns"`
	Accepted           int            `json:"accepted"`
	Rejected           int            `json:"rejected"`
	JSONRepaired       int            `json:"json_repaired"`
	ValidationFailures int            `json:"validation_failures"`
	VerifierPassed     int            `json:"verifier_passed"`
	VerifierFailed     int            `json:"verifier_failed"`
	LLMErrors          int            `json:"llm_errors"`
	TotalDuration      time.Duration  `json:"total_duration"`
	AvgLatencyMs       float64        `json:"avg_latency_ms"`
	VisualCounts       map[string]int `json:"visual_counts"`
	TypeCounts         map[string]int `json:"type_counts"`
	SampleErrors       []string       `json:"sample_errors,omitempty"`
}

var benchTopics = []struct {
	skill string
	name  string
	diff  int
}{
	{skill: "tcp_congestion_control", name: "TCP Congestion Control", diff: 3},
	{skill: "asymptotic_complexity", name: "Asymptotic Complexity", diff: 2},
	{skill: "http_caching_tls", name: "HTTP Caching and TLS", diff: 3},
	{skill: "virtual_memory_paging", name: "Virtual Memory and Paging", diff: 4},
	{skill: "sql_indexes_transactions", name: "SQL Indexes and Transactions", diff: 3},
}

// RunBench executes turns flat-prompt question generations against cfg,
// validates every candidate via question.ValidateAndNormalize, runs blind
// verification on single/multiple choice questions, and aggregates statistics.
func RunBench(ctx context.Context, cfg ModelConfig, turns int) (*BenchReport, error) {
	return RunBenchWithClient(ctx, NewClient(1), cfg, turns)
}

// RunBenchWithClient runs RunBench using the provided Client instance.
func RunBenchWithClient(ctx context.Context, client *Client, cfg ModelConfig, turns int) (*BenchReport, error) {
	cfg = cfg.normalized()
	if cfg.BaseURL == "" {
		return nil, errors.New("llm.RunBench: ModelConfig.BaseURL is required")
	}
	if cfg.Model == "" {
		return nil, errors.New("llm.RunBench: ModelConfig.Model is required")
	}
	if client == nil {
		client = NewClient(1)
	}
	if turns <= 0 {
		turns = 10
	}

	ctx = usage.With(ctx, usage.Tag{Purpose: usage.PurposeBench})
	report := &BenchReport{
		Model:        cfg.Model,
		Turns:        turns,
		VisualCounts: make(map[string]int),
		TypeCounts:   make(map[string]int),
	}

	addSampleError := func(msg string) {
		if len(report.SampleErrors) < maxBenchSampleErrors {
			report.SampleErrors = append(report.SampleErrors, truncateChars(msg, 240))
		}
	}

	var recentTitles []string
	var recentDedup []question.DedupRecord

	startAll := time.Now()
	var totalTurnDuration time.Duration

	for i := 0; i < turns; i++ {
		if err := ctx.Err(); err != nil {
			report.TotalDuration = time.Since(startAll)
			if i > 0 {
				report.AvgLatencyMs = float64(totalTurnDuration.Milliseconds()) / float64(i)
			}
			return report, err
		}

		topic := benchTopics[i%len(benchTopics)]
		msgs := buildGenerationMessages(generationPromptInput{
			Target: mastery.TargetRecommendation{
				SkillKey:    topic.skill,
				DisplayName: topic.name,
				Difficulty:  topic.diff,
				Reason:      "bench_rotation",
				AvgMastery:  0.40,
			},
			RecentTitles: recentTitles,
		})

		turnStart := time.Now()
		rawJSON, repaired, err := client.ChatCompletionJSON(ctx, "bench", cfg, msgs, 0.7, 1600)
		if repaired {
			report.JSONRepaired++
		}
		if err != nil {
			totalTurnDuration += time.Since(turnStart)
			report.LLMErrors++
			report.Rejected++
			addSampleError(fmt.Sprintf("turn %d llm: %v", i+1, err))
			continue
		}

		norm, verrs := question.ValidateAndNormalize(rawJSON, recentDedup, nil)
		if len(verrs) > 0 {
			totalTurnDuration += time.Since(turnStart)
			report.ValidationFailures++
			report.Rejected++
			addSampleError(fmt.Sprintf("turn %d validate: %s", i+1, formatValidationErrors(verrs)))
			continue
		}

		report.TypeCounts[norm.QType]++
		if norm.Payload.Visual != nil && strings.TrimSpace(norm.Payload.Visual.Type) != "" {
			report.VisualCounts[norm.Payload.Visual.Type]++
		}

		if norm.QType == "single" || norm.QType == "multiple" {
			verified, hint, vErr := verifyChoiceQuestion(ctx, client, "bench", cfg, norm.Payload)
			totalTurnDuration += time.Since(turnStart)
			if vErr != nil {
				report.LLMErrors++
				report.VerifierFailed++
				report.Rejected++
				addSampleError(fmt.Sprintf("turn %d verifier error: %v", i+1, vErr))
				continue
			}
			if !verified {
				report.VerifierFailed++
				report.Rejected++
				addSampleError(fmt.Sprintf("turn %d verifier rejected: %s", i+1, hint))
				continue
			}
			report.VerifierPassed++
		} else {
			totalTurnDuration += time.Since(turnStart)
		}

		report.Accepted++
		recentTitles = append(recentTitles, norm.Title)
		if len(recentTitles) > 15 {
			recentTitles = recentTitles[len(recentTitles)-15:]
		}
		recentDedup = append(recentDedup, question.DedupRecord{
			Title:     norm.Title,
			Signature: norm.DedupSignature,
		})
		if len(recentDedup) > 30 {
			recentDedup = recentDedup[len(recentDedup)-30:]
		}
	}

	report.TotalDuration = time.Since(startAll)
	if turns > 0 {
		report.AvgLatencyMs = float64(totalTurnDuration.Milliseconds()) / float64(turns)
	}
	return report, nil
}
