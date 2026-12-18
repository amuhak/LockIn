package export

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/amuhak/lockin/internal/question"
)

func floatPtr(v float64) *float64 { return &v }

func sampleExportQuestions() []ExportQuestion {
	return []ExportQuestion{
		{
			SeqNum:     1,
			Title:      "TCP TimeoutInterval & 50% Buffer",
			Skill:      "tcp_congestion",
			QType:      "numeric",
			Difficulty: 3,
			Prompt:     `Compute TimeoutInterval when $EstimatedRTT_1 = 80$ and $$DevRTT_{new} = 12 + \alpha_0$$ at 50% load & #1 _edge {case}.`,
			NumericValue: floatPtr(148),
			NumericUnit:  "ms",
			Explanation:  `Use $\text{Timeout} = 84 + 4(16) = 148$ ms (note 100% accuracy & _var).`,
			SourceRef:    "Lecture_18.pdf, p.14",
			RawPayload:   json.RawMessage(`{"title":"TCP TimeoutInterval","type":"numeric","answer":{"value":148,"unit":"ms"}}`),
			UserScore:    floatPtr(0.0),
			Clarify: []ClarifyEntry{
				{SenderType: "user", SenderName: "alice", Content: "Why use updated EstimatedRTT_1?"},
				{SenderType: "ai", SenderName: "LockIn AI", Content: "Kurose & Ross updates $EstimatedRTT'$ first."},
			},
		},
		{
			SeqNum:     2,
			Title:      "HTTP Methods",
			Skill:      "http_basics",
			QType:      "single",
			Difficulty: 2,
			Prompt:     "Which method is idempotent & safe?",
			Options: []question.Option{
				{ID: "A", Text: "POST"},
				{ID: "B", Text: "GET"},
			},
			Correct:     []string{"B"},
			Explanation: "GET has no side effects.",
			SourceRef:   "RFC_9110.txt",
			RawPayload:  json.RawMessage(`{"title":"HTTP Methods","type":"single","correct":["B"]}`),
			UserScore:   floatPtr(0.0),
		},
		{
			SeqNum:     3,
			Title:      "Handshake Order",
			Skill:      "tcp_handshake",
			QType:      "ordering",
			Difficulty: 2,
			Prompt:     "Order the TCP 3-way handshake.",
			Items: []question.Option{
				{ID: "1", Text: "SYN"},
				{ID: "2", Text: "SYN-ACK"},
				{ID: "3", Text: "ACK"},
			},
			CorrectOrder: []string{"1", "2", "3"},
			Explanation:  "Client sends SYN, server SYN-ACK, client ACK.",
			RawPayload:   json.RawMessage(`{"title":"Handshake Order","type":"ordering","correct_order":["1","2","3"]}`),
		},
		{
			SeqNum:       4,
			Title:        "Congestion Avoidance",
			Skill:        "tcp_congestion",
			QType:        "short_answer",
			Difficulty:   4,
			Prompt:       "Explain AIMD.",
			Rubric:       []string{"Additive increase (+1 MSS/RTT)", "Multiplicative decrease (halve cwnd)"},
			SampleAnswer: "Increase linearly by 1 MSS per RTT; halve on loss.",
			Explanation:  "Stabilizes shared bottleneck fairness.",
			RawPayload:   json.RawMessage(`{"title":"Congestion Avoidance","type":"short_answer"}`),
		},
	}
}

func TestExportMissesMarkdown(t *testing.T) {
	qs := sampleExportQuestions()
	md := ExportMissesMarkdown("CS 3251 Cram", qs)

	checks := []string{
		"# CS 3251 Cram — Study Sheet (4 questions)",
		"## Q001 · TCP TimeoutInterval & 50% Buffer",
		"**Canonical Answer:** 148 ms",
		"**Source:** Lecture_18.pdf, p.14",
		"**Ask Why / Clarify:**",
		"**alice** (user): Why use updated EstimatedRTT_1?",
		"**Canonical Answer:** B (GET)",
		"**Canonical Answer:** 1 (SYN) -> 2 (SYN-ACK) -> 3 (ACK)",
		"**Rubric:**",
		"- Additive increase (+1 MSS/RTT)",
	}
	for _, want := range checks {
		if !strings.Contains(md, want) {
			t.Errorf("Markdown missing %q\nGot:\n%s", want, md)
		}
	}

	emptyMD := ExportMissesMarkdown("", nil)
	if !strings.Contains(emptyMD, "No questions to export.") {
		t.Fatalf("unexpected empty markdown: %s", emptyMD)
	}
}

func TestExportMissesLaTeXMathAndEscaping(t *testing.T) {
	qs := sampleExportQuestions()
	tex := ExportMissesLaTeX("CS_3251 & Networks #1", qs)

	required := []string{
		`\documentclass[9pt,twocolumn]{article}`,
		`\section*{CS\_3251 \& Networks \#1 (4 Questions)}`,
		// Prose special chars escaped:
		`TCP TimeoutInterval \& 50\% Buffer`,
		`50\% load \& \#1 \_edge \{case\}`,
		`Lecture\_18.pdf, p.14`,
		// Inline & display math preserved verbatim without escaping _ or { or \:
		`$EstimatedRTT_1 = 80$`,
		`$$DevRTT_{new} = 12 + \alpha_0$$`,
		`$\text{Timeout} = 84 + 4(16) = 148$`,
		`100\% accuracy \& \_var`,
		`\end{document}`,
	}
	for _, want := range required {
		if !strings.Contains(tex, want) {
			t.Errorf("LaTeX output missing %q\nGot:\n%s", want, tex)
		}
	}

	// Ensure lone unclosed '$' is escaped rather than breaking LaTeX math mode.
	lone := escapeLaTeXPreservingMath(`Price is $50 & 10% off $x_1$`)
	// Wait: with $50 ... $x_1$, let's test a genuinely lone unclosed '$':
	unclosed := escapeLaTeXPreservingMath(`Price is $50 & 10%`)
	if unclosed != `Price is \$50 \& 10\%` {
		t.Fatalf("unclosed dollar escape = %q", unclosed)
	}
	_ = lone

	escapedDollar := escapeLaTeXPreservingMath(`Costs \$50 and $x_1 + y_{2}$ & 100%`)
	if escapedDollar != `Costs \$50 and $x_1 + y_{2}$ \& 100\%` {
		t.Fatalf("escaped dollar handling = %q", escapedDollar)
	}
}

func TestExportAndParsePackJSON(t *testing.T) {
	qs := sampleExportQuestions()
	data, err := ExportPackJSON("Networks Room", qs)
	if err != nil {
		t.Fatalf("ExportPackJSON failed: %v", err)
	}

	pack, err := ParsePackJSON(data)
	if err != nil {
		t.Fatalf("ParsePackJSON failed: %v", err)
	}
	if pack.Format != "lockin-pack" || pack.Version != 1 || pack.RoomTitle != "Networks Room" {
		t.Fatalf("unexpected pack metadata: %+v", pack)
	}
	if len(pack.Questions) != len(qs) {
		t.Fatalf("expected %d questions, got %d", len(qs), len(pack.Questions))
	}

	// Also verify ExportPackJSON synthesizes valid JSON when RawPayload is omitted.
	synthData, err := ExportPackJSON("Synth", []ExportQuestion{
		{Title: "Q", Skill: "s", QType: "numeric", NumericValue: floatPtr(42), NumericUnit: "ms"},
	})
	if err != nil {
		t.Fatalf("ExportPackJSON synth failed: %v", err)
	}
	synthPack, err := ParsePackJSON(synthData)
	if err != nil || len(synthPack.Questions) != 1 {
		t.Fatalf("ParsePackJSON synth failed: %v, %+v", err, synthPack)
	}

	// Bare JSON array of question objects must parse cleanly.
	bare := []byte(`[{"title":"Q1","type":"single"},{"title":"Q2","type":"numeric"}]`)
	barePack, err := ParsePackJSON(bare)
	if err != nil {
		t.Fatalf("ParsePackJSON bare array failed: %v", err)
	}
	if barePack.Format != "lockin-pack" || barePack.Version != 1 || len(barePack.Questions) != 2 {
		t.Fatalf("unexpected barePack: %+v", barePack)
	}

	// Invalid inputs must fail.
	if _, err := ParsePackJSON([]byte(`{"format":"other","version":1,"questions":[]}`)); err == nil {
		t.Error("expected error for unsupported format")
	}
	if _, err := ParsePackJSON([]byte(`{"format":"lockin-pack","version":99,"questions":[]}`)); err == nil {
		t.Error("expected error for unsupported version")
	}
	if _, err := ParsePackJSON([]byte(`[123]`)); err == nil {
		t.Error("expected error for non-object question in bare array")
	}
}
