// Package export provides missed-question study sheet exporters (Markdown and
// dense printable B&W two-column LaTeX) and .lockin.json replay pack serialization.
package export

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/amuhak/lockin/internal/question"
)

const (
	// PackFormat is the canonical format identifier for .lockin.json replay packs.
	PackFormat = "lockin-pack"
	// PackVersion is the current schema version for ReplayPack.
	PackVersion = 1
)

// ClarifyEntry represents a single message in a question's shared "Ask Why" thread.
type ClarifyEntry struct {
	SenderType string `json:"sender_type"`
	SenderName string `json:"sender_name"`
	Content    string `json:"content"`
}

// ExportQuestion holds the normalized question, canonical answer, user score,
// and clarify Q&A thread exported for study sheets or replay packs.
type ExportQuestion struct {
	SeqNum       int
	Title        string
	Skill        string
	QType        string
	Difficulty   int
	Prompt       string
	Options      []question.Option
	Correct      []string
	Items        []question.Option
	CorrectOrder []string
	Rubric       []string
	SampleAnswer string
	NumericValue *float64
	NumericUnit  string
	Explanation  string
	SourceRef    string
	RawPayload   json.RawMessage
	UserScore    *float64
	Clarify      []ClarifyEntry
}

// ReplayPack is the portable .lockin.json archive format for replaying question sets.
type ReplayPack struct {
	Format     string            `json:"format"`
	Version    int               `json:"version"`
	RoomTitle  string            `json:"room_title"`
	ExportedAt int64             `json:"exported_at"`
	Questions  []json.RawMessage `json:"questions"`
}

// ExportMissesMarkdown renders missed questions into a clean, readable Markdown study sheet
// containing the prompt, canonical answer, explanation, source reference, and clarify Q&A.
func ExportMissesMarkdown(roomTitle string, qs []ExportQuestion) string {
	var b strings.Builder
	title := strings.TrimSpace(roomTitle)
	if title == "" {
		title = "LockIn Study Room"
	}
	fmt.Fprintf(&b, "# %s — Study Sheet (%d questions)\n\n", title, len(qs))

	if len(qs) == 0 {
		b.WriteString("No questions to export.\n")
		return b.String()
	}

	for i, q := range qs {
		if i > 0 {
			b.WriteString("\n---\n\n")
		}
		seq := q.SeqNum
		if seq <= 0 {
			seq = i + 1
		}
		qTitle := strings.TrimSpace(q.Title)
		if qTitle == "" {
			qTitle = "Question"
		}
		fmt.Fprintf(&b, "## Q%03d · %s\n\n", seq, qTitle)

		var meta []string
		if q.Skill != "" {
			meta = append(meta, fmt.Sprintf("Skill: `%s`", q.Skill))
		}
		if q.QType != "" {
			meta = append(meta, fmt.Sprintf("Type: `%s`", q.QType))
		}
		if q.Difficulty > 0 {
			meta = append(meta, fmt.Sprintf("Difficulty: %d/5", q.Difficulty))
		}
		if q.UserScore != nil {
			meta = append(meta, fmt.Sprintf("Score: %.0f%%", *q.UserScore*100))
		}
		if len(meta) > 0 {
			b.WriteString(strings.Join(meta, " | "))
			b.WriteString("\n\n")
		}

		if strings.TrimSpace(q.Prompt) != "" {
			b.WriteString(strings.TrimSpace(q.Prompt))
			b.WriteString("\n\n")
		}

		if len(q.Options) > 0 {
			for _, opt := range q.Options {
				fmt.Fprintf(&b, "- **%s.** %s\n", opt.ID, opt.Text)
			}
			b.WriteByte('\n')
		} else if len(q.Items) > 0 {
			for _, item := range q.Items {
				fmt.Fprintf(&b, "- **%s.** %s\n", item.ID, item.Text)
			}
			b.WriteByte('\n')
		}

		if ans := formatCanonicalAnswerText(q); ans != "" {
			fmt.Fprintf(&b, "**Canonical Answer:** %s\n\n", ans)
		}

		if len(q.Rubric) > 0 {
			b.WriteString("**Rubric:**\n")
			for _, r := range q.Rubric {
				fmt.Fprintf(&b, "- %s\n", r)
			}
			b.WriteByte('\n')
		}

		if strings.TrimSpace(q.Explanation) != "" {
			fmt.Fprintf(&b, "**Explanation:** %s\n\n", strings.TrimSpace(q.Explanation))
		}

		if strings.TrimSpace(q.SourceRef) != "" {
			fmt.Fprintf(&b, "**Source:** %s\n\n", strings.TrimSpace(q.SourceRef))
		}

		if len(q.Clarify) > 0 {
			b.WriteString("**Ask Why / Clarify:**\n")
			for _, c := range q.Clarify {
				sender := strings.TrimSpace(c.SenderName)
				if sender == "" {
					sender = c.SenderType
				}
				fmt.Fprintf(&b, "- **%s** (%s): %s\n", sender, c.SenderType, strings.TrimSpace(c.Content))
			}
			b.WriteByte('\n')
		}
	}

	return b.String()
}

// ExportMissesLaTeX renders missed questions into a dense, printable black-and-white
// two-column LaTeX document, escaping special LaTeX characters outside $...$ / $$...$$ math.
func ExportMissesLaTeX(roomTitle string, qs []ExportQuestion) string {
	var b strings.Builder
	title := strings.TrimSpace(roomTitle)
	if title == "" {
		title = "LockIn Study Sheet"
	}

	b.WriteString(`\documentclass[9pt,twocolumn]{article}
\usepackage[utf8]{inputenc}
\usepackage[T1]{fontenc}
\usepackage[margin=0.45in]{geometry}
\usepackage{amsmath,amssymb}
\usepackage{enumitem}
\setlist{nosep,leftmargin=1.4em}
\setlength{\columnsep}{0.22in}
\setlength{\parindent}{0pt}
\setlength{\parskip}{3pt}
\pagestyle{plain}

\begin{document}
`)

	fmt.Fprintf(&b, "\\section*{%s (%d Questions)}\n\n", escapeLaTeXPreservingMath(title), len(qs))

	if len(qs) == 0 {
		b.WriteString("No questions to export.\n\\end{document}\n")
		return b.String()
	}

	for i, q := range qs {
		seq := q.SeqNum
		if seq <= 0 {
			seq = i + 1
		}
		qTitle := strings.TrimSpace(q.Title)
		if qTitle == "" {
			qTitle = "Question"
		}

		header := fmt.Sprintf("Q%03d: %s", seq, qTitle)
		if q.Skill != "" {
			header += fmt.Sprintf(" [%s]", q.Skill)
		}
		fmt.Fprintf(&b, "\\subsection*{%s}\n", escapeLaTeXPreservingMath(header))

		if strings.TrimSpace(q.Prompt) != "" {
			b.WriteString(escapeLaTeXPreservingMath(strings.TrimSpace(q.Prompt)))
			b.WriteString("\n\n")
		}

		if len(q.Options) > 0 {
			b.WriteString("\\begin{itemize}\n")
			for _, opt := range q.Options {
				fmt.Fprintf(&b, "\\item \\textbf{%s.} %s\n", escapeLaTeXPreservingMath(opt.ID), escapeLaTeXPreservingMath(opt.Text))
			}
			b.WriteString("\\end{itemize}\n")
		} else if len(q.Items) > 0 {
			b.WriteString("\\begin{itemize}\n")
			for _, item := range q.Items {
				fmt.Fprintf(&b, "\\item \\textbf{%s.} %s\n", escapeLaTeXPreservingMath(item.ID), escapeLaTeXPreservingMath(item.Text))
			}
			b.WriteString("\\end{itemize}\n")
		}

		if ans := formatCanonicalAnswerText(q); ans != "" {
			fmt.Fprintf(&b, "\\textbf{Answer:} %s\n\n", escapeLaTeXPreservingMath(ans))
		}

		if len(q.Rubric) > 0 {
			b.WriteString("\\textbf{Rubric:}\n\\begin{itemize}\n")
			for _, r := range q.Rubric {
				fmt.Fprintf(&b, "\\item %s\n", escapeLaTeXPreservingMath(r))
			}
			b.WriteString("\\end{itemize}\n")
		}

		if strings.TrimSpace(q.Explanation) != "" {
			fmt.Fprintf(&b, "\\textbf{Explanation:} %s\n\n", escapeLaTeXPreservingMath(strings.TrimSpace(q.Explanation)))
		}

		if strings.TrimSpace(q.SourceRef) != "" {
			fmt.Fprintf(&b, "\\textbf{Source:} %s\n\n", escapeLaTeXPreservingMath(strings.TrimSpace(q.SourceRef)))
		}

		if len(q.Clarify) > 0 {
			b.WriteString("\\textbf{Clarify Q\\&A:}\n\\begin{itemize}\n")
			for _, c := range q.Clarify {
				sender := strings.TrimSpace(c.SenderName)
				if sender == "" {
					sender = c.SenderType
				}
				fmt.Fprintf(&b, "\\item \\textbf{%s:} %s\n",
					escapeLaTeXPreservingMath(sender),
					escapeLaTeXPreservingMath(strings.TrimSpace(c.Content)))
			}
			b.WriteString("\\end{itemize}\n")
		}

		b.WriteString("\\hrulefill\n\n")
	}

	b.WriteString("\\end{document}\n")
	return b.String()
}

func formatCanonicalAnswerText(q ExportQuestion) string {
	switch q.QType {
	case "numeric":
		if q.NumericValue == nil {
			return ""
		}
		val := strconv.FormatFloat(*q.NumericValue, 'g', -1, 64)
		if strings.TrimSpace(q.NumericUnit) != "" {
			return val + " " + strings.TrimSpace(q.NumericUnit)
		}
		return val
	case "ordering":
		if len(q.CorrectOrder) == 0 {
			return ""
		}
		itemText := make(map[string]string, len(q.Items))
		for _, it := range q.Items {
			itemText[it.ID] = it.Text
		}
		parts := make([]string, 0, len(q.CorrectOrder))
		for _, id := range q.CorrectOrder {
			if txt, ok := itemText[id]; ok && txt != "" {
				parts = append(parts, fmt.Sprintf("%s (%s)", id, txt))
			} else {
				parts = append(parts, id)
			}
		}
		return strings.Join(parts, " -> ")
	case "short_answer":
		return strings.TrimSpace(q.SampleAnswer)
	default:
		if len(q.Correct) > 0 {
			optText := make(map[string]string, len(q.Options))
			for _, opt := range q.Options {
				optText[opt.ID] = opt.Text
			}
			parts := make([]string, 0, len(q.Correct))
			for _, id := range q.Correct {
				if txt, ok := optText[id]; ok && txt != "" {
					parts = append(parts, fmt.Sprintf("%s (%s)", id, txt))
				} else {
					parts = append(parts, id)
				}
			}
			return strings.Join(parts, ", ")
		}
		if q.NumericValue != nil {
			val := strconv.FormatFloat(*q.NumericValue, 'g', -1, 64)
			if q.NumericUnit != "" {
				return val + " " + q.NumericUnit
			}
			return val
		}
		return strings.TrimSpace(q.SampleAnswer)
	}
}

// escapeLaTeXPreservingMath escapes LaTeX special characters outside matched
// $...$ and $$...$$ math segments so embedded KaTeX/LaTeX equations survive intact.
func escapeLaTeXPreservingMath(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 16)

	i := 0
	for i < len(s) {
		// Preserve already-escaped dollar signs outside math mode.
		if s[i] == '\\' && i+1 < len(s) && s[i+1] == '$' {
			b.WriteString(`\$`)
			i += 2
			continue
		}

		// Display math: $$...$$
		if i+1 < len(s) && s[i] == '$' && s[i+1] == '$' {
			if end := findClosingDisplayMath(s, i+2); end >= 0 {
				b.WriteString(s[i : end+2])
				i = end + 2
				continue
			}
			b.WriteString(`\$\$`)
			i += 2
			continue
		}

		// Inline math: $...$
		if s[i] == '$' {
			if end := findClosingInlineMath(s, i+1); end >= 0 {
				b.WriteString(s[i : end+1])
				i = end + 1
				continue
			}
			b.WriteString(`\$`)
			i++
			continue
		}

		writeEscapedLaTeXChar(&b, s[i])
		i++
	}
	return b.String()
}

func isUnescapedAt(s string, idx int) bool {
	backslashes := 0
	for j := idx - 1; j >= 0 && s[j] == '\\'; j-- {
		backslashes++
	}
	return backslashes%2 == 0
}

func findClosingDisplayMath(s string, start int) int {
	for i := start; i+1 < len(s); i++ {
		if s[i] == '$' && s[i+1] == '$' && isUnescapedAt(s, i) {
			return i
		}
	}
	return -1
}

func findClosingInlineMath(s string, start int) int {
	for i := start; i < len(s); i++ {
		if s[i] == '$' && isUnescapedAt(s, i) {
			if i+1 < len(s) && s[i+1] == '$' {
				continue
			}
			return i
		}
	}
	return -1
}

func writeEscapedLaTeXChar(b *strings.Builder, c byte) {
	switch c {
	case '%':
		b.WriteString(`\%`)
	case '&':
		b.WriteString(`\&`)
	case '#':
		b.WriteString(`\#`)
	case '_':
		b.WriteString(`\_`)
	case '{':
		b.WriteString(`\{`)
	case '}':
		b.WriteString(`\}`)
	case '^':
		b.WriteString(`\textasciicircum{}`)
	case '~':
		b.WriteString(`\textasciitilde{}`)
	case '\\':
		b.WriteString(`\textbackslash{}`)
	default:
		b.WriteByte(c)
	}
}

// ExportPackJSON serializes questions into a ReplayPack JSON document with
// Format="lockin-pack" and Version=1, using each question's RawPayload when present
// or synthesizing a canonical JSON object from its structured fields.
func ExportPackJSON(roomTitle string, qs []ExportQuestion) ([]byte, error) {
	rawQuestions := make([]json.RawMessage, 0, len(qs))
	for i, q := range qs {
		trimmed := bytes.TrimSpace(q.RawPayload)
		if len(trimmed) > 0 {
			if !json.Valid(trimmed) {
				return nil, fmt.Errorf("question %d has invalid RawPayload JSON", i)
			}
			rawQuestions = append(rawQuestions, json.RawMessage(trimmed))
			continue
		}
		synthesized, err := marshalSyntheticPayload(q)
		if err != nil {
			return nil, fmt.Errorf("marshal question %d: %w", i, err)
		}
		rawQuestions = append(rawQuestions, synthesized)
	}

	pack := ReplayPack{
		Format:     PackFormat,
		Version:    PackVersion,
		RoomTitle:  roomTitle,
		ExportedAt: time.Now().Unix(),
		Questions:  rawQuestions,
	}
	return json.MarshalIndent(pack, "", "  ")
}

func marshalSyntheticPayload(q ExportQuestion) (json.RawMessage, error) {
	payload := struct {
		Title        string                  `json:"title"`
		Skill        string                  `json:"skill"`
		Difficulty   int                     `json:"difficulty"`
		Type         string                  `json:"type"`
		Prompt       string                  `json:"prompt"`
		Options      []question.Option       `json:"options,omitempty"`
		Correct      []string                `json:"correct,omitempty"`
		Items        []question.Option       `json:"items,omitempty"`
		CorrectOrder []string                `json:"correct_order,omitempty"`
		Rubric       []string                `json:"rubric,omitempty"`
		SampleAnswer string                  `json:"sample_answer,omitempty"`
		Answer       *question.NumericAnswer `json:"answer,omitempty"`
		Explanation  string                  `json:"explanation"`
		SourceRef    string                  `json:"source_ref,omitempty"`
	}{
		Title:        q.Title,
		Skill:        q.Skill,
		Difficulty:   q.Difficulty,
		Type:         q.QType,
		Prompt:       q.Prompt,
		Options:      q.Options,
		Correct:      q.Correct,
		Items:        q.Items,
		CorrectOrder: q.CorrectOrder,
		Rubric:       q.Rubric,
		SampleAnswer: q.SampleAnswer,
		Explanation:  q.Explanation,
		SourceRef:    q.SourceRef,
	}
	if q.NumericValue != nil {
		payload.Answer = &question.NumericAnswer{
			Value: *q.NumericValue,
			Unit:  q.NumericUnit,
		}
	}
	return json.Marshal(payload)
}

// ParsePackJSON decodes either a ReplayPack JSON object or a bare JSON array
// of question objects into a normalized ReplayPack.
func ParsePackJSON(data []byte) (*ReplayPack, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, errors.New("empty replay pack JSON")
	}

	switch trimmed[0] {
	case '[':
		var questions []json.RawMessage
		if err := json.Unmarshal(trimmed, &questions); err != nil {
			return nil, fmt.Errorf("parse question array: %w", err)
		}
		for i, q := range questions {
			qTrim := bytes.TrimSpace(q)
			if len(qTrim) == 0 || qTrim[0] != '{' {
				return nil, fmt.Errorf("question entry %d must be a JSON object", i)
			}
		}
		return &ReplayPack{
			Format:    PackFormat,
			Version:   PackVersion,
			Questions: questions,
		}, nil

	case '{':
		var pack ReplayPack
		if err := json.Unmarshal(trimmed, &pack); err != nil {
			return nil, fmt.Errorf("parse replay pack: %w", err)
		}
		if pack.Format != "" && pack.Format != PackFormat {
			return nil, fmt.Errorf("unsupported replay pack format %q", pack.Format)
		}
		if pack.Format == "" {
			pack.Format = PackFormat
		}
		if pack.Version != 0 && pack.Version != PackVersion {
			return nil, fmt.Errorf("unsupported replay pack version %d", pack.Version)
		}
		if pack.Version == 0 {
			pack.Version = PackVersion
		}
		for i, q := range pack.Questions {
			qTrim := bytes.TrimSpace(q)
			if len(qTrim) == 0 || qTrim[0] != '{' {
				return nil, fmt.Errorf("question entry %d must be a JSON object", i)
			}
		}
		return &pack, nil

	default:
		return nil, errors.New("replay pack must be a JSON object or JSON array")
	}
}
