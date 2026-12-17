package question

import (
	"encoding/json"
	"errors"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

func testRNG() *rand.Rand {
	return rand.New(rand.NewPCG(42, 99))
}

func TestToPublicDTO_StripsAllSecrets(t *testing.T) {
	raw := []byte(`{
		"title": "TCP TimeoutInterval (Kurose & Ross Convention)",
		"skill": "tcp_congestion_control",
		"difficulty": 3,
		"type": "numeric",
		"timer_sec": 120,
		"prompt": "Compute the updated TimeoutInterval in ms when EstimatedRTT = 80 ms, DevRTT = 12 ms, SampleRTT = 112 ms, alpha = 1/8, beta = 1/4.",
		"visual": {
			"type": "latex",
			"content": "\\text{TimeoutInterval} = \\text{EstimatedRTT}' + 4\\cdot\\text{DevRTT}'",
			"alt": "TimeoutInterval formula"
		},
		"answer": {
			"value": 148,
			"accepted_values": [148, 152],
			"expr": "84 + 4*(0.75*12 + 0.25*abs(112 - 84))",
			"tolerance": 0.5,
			"unit": "ms",
			"accept_fractions": true,
			"convention_note": "148 ms uses updated EstimatedRTT; 152 ms uses prior SRTT."
		},
		"explanation": "EstimatedRTT' = 84 ms, DevRTT' = 16 ms, TimeoutInterval = 148 ms.",
		"source_ref": "Lecture18_TCP.pdf, p.14"
	}`)

	nq, errs := ValidateAndNormalize(raw, nil, testRNG())
	if len(errs) > 0 {
		t.Fatalf("unexpected validation errors: %v", errs)
	}

	pub := nq.Payload.ToPublicDTO(7, 1, false)
	pubBytes, err := json.Marshal(pub)
	if err != nil {
		t.Fatalf("marshal PublicQuestionDTO: %v", err)
	}
	pubJSON := string(pubBytes)

	forbidden := []string{"correct", "explanation", "accepted_values", "expr", "148", "152", "convention_note"}
	for _, needle := range forbidden {
		if strings.Contains(pubJSON, needle) {
			t.Fatalf("PublicQuestionDTO JSON leaked %q: %s", needle, pubJSON)
		}
	}

	if pub.NumericHint == nil || pub.NumericHint.Unit != "ms" || !pub.NumericHint.AcceptFractions {
		t.Fatalf("expected NumericHint with unit=ms and accept_fractions=true, got %+v", pub.NumericHint)
	}

	rev := nq.Payload.ToRevealedDTO(7, 1, true)
	if rev.Answer == nil || rev.Answer.Value != 148 || len(rev.Answer.AcceptedValues) != 2 || rev.Explanation == "" || !rev.IsSpacedReplay {
		t.Fatalf("unexpected RevealedQuestionDTO: %+v", rev)
	}
}

func TestToPublicDTO_StripsMCQCorrectAndExplanation(t *testing.T) {
	raw := []byte(`{
		"title": "Transport Layer Multiplexing",
		"skill": "transport",
		"type": "single",
		"prompt": "Which header fields identify a UDP socket?",
		"options": [
			{"key": "a", "text": "Source and destination IP only"},
			{"key": "b", "text": "Destination IP and destination port"},
			{"key": "c", "text": "Four-tuple of source/dest IP and port"},
			{"key": "d", "text": "MAC address and port"}
		],
		"correct": ["b"],
		"explanation": "UDP demultiplexes using only destination IP and destination port."
	}`)

	nq, errs := ValidateAndNormalize(raw, nil, testRNG())
	if len(errs) > 0 {
		t.Fatalf("unexpected validation errors: %v", errs)
	}

	pub := nq.Payload.ToPublicDTO(11, 2, false)
	b, err := json.Marshal(pub)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	s := string(b)
	for _, needle := range []string{`"correct"`, `"explanation"`} {
		if strings.Contains(s, needle) {
			t.Fatalf("PublicQuestionDTO JSON leaked %s: %s", needle, s)
		}
	}
}

func TestValidate_BadExprRejected(t *testing.T) {
	tests := []struct {
		name     string
		expr     string
		wantCode string
	}{
		{
			name:     "Mismatched expr value",
			expr:     "84 + 4*(0.75*12 + 0.25*abs(112 - 84))",
			wantCode: "expr_mismatch",
		},
		{
			name:     "Malformed expr syntax",
			expr:     "84 + unknownFunc(12)",
			wantCode: "invalid_expr",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(`{
				"title": "Bad Expr",
				"type": "numeric",
				"prompt": "Compute X.",
				"answer": {"value": 999, "expr": "` + tc.expr + `", "tolerance": 0.5},
				"explanation": "Explanation"
			}`)
			_, errs := ValidateAndNormalize(raw, nil, testRNG())
			if len(errs) == 0 {
				t.Fatalf("expected validation error, got none")
			}
			if errs[0].Code != tc.wantCode {
				t.Fatalf("got code %q, want %q (errs: %v)", errs[0].Code, tc.wantCode, errs)
			}
		})
	}
}

func TestValidate_AntiLeakBold(t *testing.T) {
	rawLeak := []byte(`{
		"title": "Bold Leak",
		"type": "single",
		"prompt": "Which protocol is reliable?",
		"options": [
			{"id": "A", "text": "**TCP**"},
			{"id": "B", "text": "UDP"},
			{"id": "C", "text": "ICMP"}
		],
		"correct": ["A"],
		"explanation": "TCP provides reliable byte-stream delivery."
	}`)
	_, errs := ValidateAndNormalize(rawLeak, nil, testRNG())
	if len(errs) == 0 || errs[0].Code != "answer_leak" {
		t.Fatalf("expected answer_leak error, got %v", errs)
	}

	// Bold in both correct and wrong options is formatting, not a leak.
	rawNoLeak := []byte(`{
		"title": "Uniform Bold",
		"type": "single",
		"prompt": "Which protocol is reliable?",
		"options": [
			{"id": "A", "text": "**TCP** (Transmission Control Protocol)"},
			{"id": "B", "text": "**UDP** (User Datagram Protocol)"},
			{"id": "C", "text": "**ICMP** (Control Message Protocol)"}
		],
		"correct": ["A"],
		"explanation": "TCP provides reliable delivery."
	}`)
	if _, errs := ValidateAndNormalize(rawNoLeak, nil, testRNG()); len(errs) > 0 {
		t.Fatalf("expected uniform bold to pass, got %v", errs)
	}
}

func TestValidate_SVGSecurityAndBraunSVG(t *testing.T) {
	unsafeSVGs := []struct {
		name string
		svg  string
	}{
		{
			name: "script tag",
			svg:  `<svg viewBox="0 0 100 100"><script>alert(1)</script></svg>`,
		},
		{
			name: "onload attribute",
			svg:  `<svg viewBox="0 0 100 100" onload="alert(1)"><rect width="10" height="10"/></svg>`,
		},
		{
			name: "foreignObject",
			svg:  `<svg viewBox="0 0 100 100"><foreignObject><div>xss</div></foreignObject></svg>`,
		},
		{
			name: "style element",
			svg:  `<svg viewBox="0 0 100 100"><style>body{background:red}</style></svg>`,
		},
		{
			name: "javascript href on allowed element",
			svg:  `<svg viewBox="0 0 100 100"><text href="javascript:alert(1)">hi</text></svg>`,
		},
		{
			name: "external http xlink:href",
			svg:  `<svg xmlns:xlink="http://www.w3.org/1999/xlink" viewBox="0 0 100 100"><text xlink:href="https://evil.example/x">hi</text></svg>`,
		},
	}

	for _, tc := range unsafeSVGs {
		t.Run("Reject_"+tc.name, func(t *testing.T) {
			payload, _ := json.Marshal(map[string]any{
				"title":       "SVG Test",
				"type":        "single",
				"prompt":      "Inspect the diagram.",
				"visual":      map[string]string{"type": "svg", "content": tc.svg, "alt": "diagram"},
				"options":     []map[string]string{{"id": "A", "text": "One"}, {"id": "B", "text": "Two"}},
				"correct":     []string{"A"},
				"explanation": "Because.",
			})
			_, errs := ValidateAndNormalize(payload, nil, testRNG())
			if len(errs) == 0 || errs[0].Code != "unsafe_svg" {
				t.Fatalf("expected unsafe_svg for %s, got %v", tc.name, errs)
			}
		})
	}

	safeSVG := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 640 240"><title>TCP Congestion Window</title><desc>AIMD sawtooth</desc><defs><marker id="arrow" markerWidth="6" markerHeight="6" refX="5" refY="3" orient="auto"><path d="M0,0 L6,3 L0,6 Z" fill="#8C8A80"/></marker></defs><g stroke="#8C8A80" stroke-width="1.25" fill="none"><line x1="40" y1="200" x2="600" y2="200" marker-end="url(#arrow)"/><polyline points="40,180 200,80 200,130 360,40" stroke="#D4602C"/><circle cx="200" cy="80" r="4" fill="#4D9E6A"/><rect x="350" y="30" width="12" height="12"/><text x="45" y="30" fill="#D4D2C8" font-family="IBM Plex Mono"><tspan>cwnd</tspan></text></g></svg>`
	payload, _ := json.Marshal(map[string]any{
		"title":       "Braun SVG Test",
		"type":        "single",
		"prompt":      "What happens at cwnd peak?",
		"visual":      map[string]string{"type": "svg", "content": safeSVG, "alt": "AIMD sawtooth"},
		"options":     []map[string]string{{"id": "A", "text": "Halves"}, {"id": "B", "text": "Doubles"}},
		"correct":     []string{"A"},
		"explanation": "Triple duplicate ACK halves cwnd.",
	})
	if _, errs := ValidateAndNormalize(payload, nil, testRNG()); len(errs) > 0 {
		t.Fatalf("expected safe Braun SVG to pass, got %v", errs)
	}
}

func TestValidate_LatexAndMermaid(t *testing.T) {
	badLatex := []byte(`{
		"title": "Unbalanced Latex",
		"type": "single",
		"prompt": "Evaluate.",
		"visual": {"type": "latex", "content": "$x^2 + y^2"},
		"options": [{"id": "A", "text": "1"}, {"id": "B", "text": "2"}],
		"correct": ["A"],
		"explanation": "Balanced check."
	}`)
	if _, errs := ValidateAndNormalize(badLatex, nil, testRNG()); len(errs) == 0 || errs[0].Code != "unbalanced_latex" {
		t.Fatalf("expected unbalanced_latex, got %v", errs)
	}

	goodLatex := []byte(`{
		"title": "Balanced Latex",
		"type": "single",
		"prompt": "Evaluate.",
		"visual": {"type": "latex", "content": "Cost is \\$50 and $x^2 + y^2 = r^2$ or $$E=mc^2$$"},
		"options": [{"id": "A", "text": "1"}, {"id": "B", "text": "2"}],
		"correct": ["A"],
		"explanation": "Balanced."
	}`)
	if _, errs := ValidateAndNormalize(goodLatex, nil, testRNG()); len(errs) > 0 {
		t.Fatalf("expected balanced latex to pass, got %v", errs)
	}

	goodMermaid := []byte(`{
		"title": "TCP States",
		"type": "single",
		"prompt": "Which transition follows SYN-ACK?",
		"visual": {"type": "mermaid", "content": "stateDiagram-v2\n    SYN_SENT --> ESTABLISHED: ACK"},
		"options": [{"id": "A", "text": "ESTABLISHED"}, {"id": "B", "text": "CLOSED"}],
		"correct": ["A"],
		"explanation": "Three-way handshake completes."
	}`)
	if _, errs := ValidateAndNormalize(goodMermaid, nil, testRNG()); len(errs) > 0 {
		t.Fatalf("expected valid mermaid to pass, got %v", errs)
	}

	badMermaid := []byte(`{
		"title": "Bad Mermaid",
		"type": "single",
		"prompt": "Inspect.",
		"visual": {"type": "mermaid", "content": "invalidDiagram\n  A --> B"},
		"options": [{"id": "A", "text": "1"}, {"id": "B", "text": "2"}],
		"correct": ["A"],
		"explanation": "Bad header."
	}`)
	if _, errs := ValidateAndNormalize(badMermaid, nil, testRNG()); len(errs) == 0 || errs[0].Code != "invalid_mermaid_header" {
		t.Fatalf("expected invalid_mermaid_header, got %v", errs)
	}
}

func TestValidate_CrossRefDisablesShuffleAndNormalShuffleRemapsCorrect(t *testing.T) {
	crossRefCases := []struct {
		name string
		optC string
	}{
		{name: "All of the above", optC: "All of the above"},
		{name: "Both A and B", optC: "Both A and B"},
		{name: "None of the above", optC: "None of the above"},
	}

	for _, tc := range crossRefCases {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]any{
				"title":  "Cross Ref",
				"type":   "single",
				"prompt": "Which statement holds?",
				"options": []map[string]string{
					{"id": "A", "text": "First statement"},
					{"id": "B", "text": "Second statement"},
					{"id": "C", "text": tc.optC},
				},
				"correct":     []string{"C"},
				"explanation": "Both hold.",
			})
			nq, errs := ValidateAndNormalize(raw, nil, testRNG())
			if len(errs) > 0 {
				t.Fatalf("unexpected errors: %v", errs)
			}
			if nq.Payload.Shuffle == nil || *nq.Payload.Shuffle {
				t.Fatalf("expected shuffle to be forced false for %q", tc.optC)
			}
			if nq.Payload.Options[2].ID != "C" || nq.Payload.Options[2].Text != tc.optC || nq.Payload.Correct[0] != "C" {
				t.Fatalf("expected option order and correct preserved, got options=%+v correct=%v", nq.Payload.Options, nq.Payload.Correct)
			}
		})
	}

	// Normal MCQ should shuffle and remap Correct to match the moved correct text.
	rawNormal := []byte(`{
		"title": "Normal Shuffle",
		"type": "multiple",
		"prompt": "Select reliable protocols.",
		"options": [
			{"id": "A", "text": "TCP_CORRECT"},
			{"id": "B", "text": "UDP_WRONG"},
			{"id": "C", "text": "QUIC_CORRECT"},
			{"id": "D", "text": "IP_WRONG"}
		],
		"correct": ["A", "C"],
		"explanation": "TCP and QUIC provide reliability."
	}`)
	nq, errs := ValidateAndNormalize(rawNormal, nil, rand.New(rand.NewPCG(12345, 67890)))
	if len(errs) > 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	if nq.Payload.ExactCount != 2 || nq.Payload.Scoring != "partial_half" {
		t.Fatalf("unexpected defaults: exact_count=%d scoring=%q", nq.Payload.ExactCount, nq.Payload.Scoring)
	}
	correctMap := map[string]bool{}
	for _, cid := range nq.Payload.Correct {
		correctMap[cid] = true
	}
	for i, opt := range nq.Payload.Options {
		wantID := string(rune('A' + i))
		if opt.ID != wantID {
			t.Fatalf("option %d has ID %q, want %q", i, opt.ID, wantID)
		}
		isCorrectText := strings.HasSuffix(opt.Text, "_CORRECT")
		if correctMap[opt.ID] != isCorrectText {
			t.Fatalf("remapped correct mismatch for %+v (correct=%v)", opt, nq.Payload.Correct)
		}
	}
}

func TestValidate_SmartDedup(t *testing.T) {
	mcq1 := []byte(`{
		"title": "DNS Record Types",
		"type": "single",
		"prompt": "Which DNS record type maps a hostname to an IPv4 address?",
		"options": [{"id": "A", "text": "A"}, {"id": "B", "text": "MX"}],
		"correct": ["A"],
		"explanation": "A records map hostnames to IPv4 addresses."
	}`)
	nq1, errs := ValidateAndNormalize(mcq1, nil, testRNG())
	if len(errs) > 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	recent := []DedupRecord{{Title: nq1.Title, Signature: nq1.DedupSignature}}

	mcqDup := []byte(`{
		"title": "DNS Record Types",
		"type": "single",
		"prompt": "Which DNS record maps a hostname to an IPv4 address in DNS?",
		"options": [{"id": "A", "text": "A"}, {"id": "B", "text": "AAAA"}],
		"correct": ["A"],
		"explanation": "A records map hostnames to IPv4 addresses."
	}`)
	if _, errs := ValidateAndNormalize(mcqDup, recent, testRNG()); len(errs) == 0 || errs[0].Code != "duplicate_question" {
		t.Fatalf("expected duplicate_question for similar MCQ, got %v", errs)
	}

	// Numeric drill 1
	num1 := []byte(`{
		"title": "TCP TimeoutInterval",
		"type": "numeric",
		"prompt": "Suppose EstimatedRTT = 80 ms, DevRTT = 12 ms, SampleRTT = 112 ms. Compute TimeoutInterval.",
		"answer": {"value": 148, "expr": "84 + 4*(0.75*12 + 0.25*abs(112 - 84))", "tolerance": 0.5, "unit": "ms"},
		"explanation": "148 ms."
	}`)
	nqNum1, errs := ValidateAndNormalize(num1, recent, testRNG())
	if len(errs) > 0 {
		t.Fatalf("unexpected errors on num1: %v", errs)
	}
	recent = append(recent, DedupRecord{Title: nqNum1.Title, Signature: nqNum1.DedupSignature})

	// Exact same numeric constants -> rejected
	if _, errs := ValidateAndNormalize(num1, recent, testRNG()); len(errs) == 0 || errs[0].Code != "duplicate_question" {
		t.Fatalf("expected duplicate_question for identical numeric drill, got %v", errs)
	}

	// Fresh numbers on the exact same formula -> accepted!
	numFresh := []byte(`{
		"title": "TCP TimeoutInterval",
		"type": "numeric",
		"prompt": "Suppose EstimatedRTT = 100 ms, DevRTT = 16 ms, SampleRTT = 132 ms. Compute TimeoutInterval.",
		"answer": {"value": 180, "expr": "104 + 4*(0.75*16 + 0.25*abs(132 - 104))", "tolerance": 0.5, "unit": "ms"},
		"explanation": "180 ms."
	}`)
	if _, errs := ValidateAndNormalize(numFresh, recent, testRNG()); len(errs) > 0 {
		t.Fatalf("expected fresh-number numeric drill to pass dedup, got %v", errs)
	}
}

func TestValidate_DefaultsAndBounds(t *testing.T) {
	raw := []byte(`{
		"title": "Defaults Check",
		"type": "single",
		"prompt": "Pick one.",
		"options": [{"key": "a", "text": "Alpha"}, {"key": "b", "text": "Beta"}],
		"correct": ["a"],
		"explanation": "Alpha is first."
	}`)
	nq, errs := ValidateAndNormalize(raw, nil, testRNG())
	if len(errs) > 0 {
		t.Fatalf("unexpected validation errors: %v", errs)
	}
	if nq.Skill != "general" || nq.Difficulty != 2 || nq.Payload.TimerSec != 90 {
		t.Fatalf("unexpected defaults: skill=%q diff=%d timer=%d", nq.Skill, nq.Difficulty, nq.Payload.TimerSec)
	}

	badBounds := []byte(`{
		"title": "Bounds Check",
		"type": "single",
		"difficulty": 6,
		"timer_sec": 10,
		"prompt": "Pick one.",
		"options": [{"id": "A", "text": "Alpha"}, {"id": "B", "text": "Beta"}],
		"correct": ["A"],
		"explanation": "Alpha."
	}`)
	_, errs = ValidateAndNormalize(badBounds, nil, testRNG())
	if len(errs) < 2 {
		t.Fatalf("expected out_of_range errors for difficulty and timer_sec, got %v", errs)
	}
}

func TestGrade_SingleMultipleNumeric(t *testing.T) {
	// Single choice
	qSingle := &QuestionPayload{
		Type:    "single",
		Correct: []string{"B"},
	}
	if s, _, err := Grade(qSingle, []byte(`{"choice":"b"}`)); err != nil || s != 1.0 {
		t.Fatalf("single match: got (%v, %v), want (1.0, nil)", s, err)
	}
	if s, _, err := Grade(qSingle, []byte(`{"choice":"A"}`)); err != nil || s != 0.0 {
		t.Fatalf("single wrong: got (%v, %v), want (0.0, nil)", s, err)
	}
	if s, _, err := Grade(qSingle, []byte(`{}`)); err != nil || s != 0.0 {
		t.Fatalf("single empty: got (%v, %v), want (0.0, nil)", s, err)
	}

	// Multiple choice partial_half & exact
	qMultPartial := &QuestionPayload{
		Type:    "multiple",
		Correct: []string{"A", "C"},
		Scoring: "partial_half",
	}
	if s, _, err := Grade(qMultPartial, []byte(`{"choices":["a","c","a"]}`)); err != nil || s != 1.0 {
		t.Fatalf("multiple all correct: got (%v, %v), want (1.0, nil)", s, err)
	}
	if s, _, err := Grade(qMultPartial, []byte(`{"choices":["A"]}`)); err != nil || s != 0.5 {
		t.Fatalf("multiple subset partial_half: got (%v, %v), want (0.5, nil)", s, err)
	}
	if s, _, err := Grade(qMultPartial, []byte(`{"choices":["A","B"]}`)); err != nil || s != 0.0 {
		t.Fatalf("multiple with wrong: got (%v, %v), want (0.0, nil)", s, err)
	}

	qMultExact := &QuestionPayload{
		Type:    "multiple",
		Correct: []string{"A", "C"},
		Scoring: "exact",
	}
	if s, _, err := Grade(qMultExact, []byte(`{"choices":["A"]}`)); err != nil || s != 0.0 {
		t.Fatalf("multiple subset exact: got (%v, %v), want (0.0, nil)", s, err)
	}

	// Numeric with AcceptedValues + Unit
	qNum := &QuestionPayload{
		Type: "numeric",
		Answer: &NumericAnswer{
			Value:          148,
			AcceptedValues: []float64{148, 152},
			Tolerance:      0.5,
			Unit:           "ms",
			ConventionNote: "148 ms (Kurose & Ross) or 152 ms (RFC 6298).",
		},
	}
	if s, fb, err := Grade(qNum, []byte(`{"text":"148 ms"}`)); err != nil || s != 1.0 || !strings.Contains(fb, "RFC 6298") {
		t.Fatalf("numeric 148 ms: got (%v, %q, %v)", s, fb, err)
	}
	if s, _, err := Grade(qNum, []byte(`{"text":"152MS"}`)); err != nil || s != 1.0 {
		t.Fatalf("numeric 152MS: got (%v, %v), want (1.0, nil)", s, err)
	}
	if s, _, err := Grade(qNum, []byte(`{"text":"149.0"}`)); err != nil || s != 0.0 {
		t.Fatalf("numeric out-of-tolerance: got (%v, %v), want (0.0, nil)", s, err)
	}
	if s, _, err := Grade(qNum, []byte(`{"text":"not-a-number"}`)); err != nil || s != 0.0 {
		t.Fatalf("numeric garbage: got (%v, %v), want (0.0, nil)", s, err)
	}

	// Numeric with fraction
	qFrac := &QuestionPayload{
		Type: "numeric",
		Answer: &NumericAnswer{
			Value:           0.375,
			Tolerance:       1e-6,
			AcceptFractions: true,
		},
	}
	if s, _, err := Grade(qFrac, []byte(`{"text":"3/8"}`)); err != nil || s != 1.0 {
		t.Fatalf("numeric fraction 3/8: got (%v, %v), want (1.0, nil)", s, err)
	}
}

func TestShortAnswer_ValidationDTOAndGrading(t *testing.T) {
	raw := []byte(`{
		"title": "TCP Congestion Collapse",
		"skill": "tcp_congestion_control",
		"type": "short_answer",
		"prompt": "Explain why packet loss in a congested router triggers throughput collapse without congestion control.",
		"rubric": [
			"  Mentions queue overflow and packet drops  ",
			"Explains sender retransmissions amplifying offered load"
		],
		"sample_answer": "  When buffers overflow, packets are dropped and senders retransmit, increasing offered load while goodput drops.  ",
		"explanation": "Retransmissions consume bottleneck bandwidth while dropping useful delivery."
	}`)

	nq, errs := ValidateAndNormalize(raw, nil, testRNG())
	if len(errs) > 0 {
		t.Fatalf("unexpected validation errors: %v", errs)
	}
	if nq.Payload.GradingMode != "ai" {
		t.Fatalf("expected default grading_mode=ai, got %q", nq.Payload.GradingMode)
	}
	if !NeedsAsyncGrading(nq.Payload) {
		t.Fatalf("expected NeedsAsyncGrading=true for ai short_answer")
	}

	pub := nq.Payload.ToPublicDTO(21, 3, false)
	pubBytes, err := json.Marshal(pub)
	if err != nil {
		t.Fatalf("marshal PublicQuestionDTO: %v", err)
	}
	pubJSON := string(pubBytes)
	for _, needle := range []string{`"rubric"`, `"sample_answer"`, `"correct_order"`, `"explanation"`, "When buffers overflow", "Mentions queue overflow"} {
		if strings.Contains(pubJSON, needle) {
			t.Fatalf("PublicQuestionDTO leaked %q: %s", needle, pubJSON)
		}
	}
	if pub.GradingMode != "ai" {
		t.Fatalf("expected PublicQuestionDTO.GradingMode=ai, got %q", pub.GradingMode)
	}

	rev := nq.Payload.ToRevealedDTO(21, 3, false)
	if len(rev.Rubric) != 2 || rev.SampleAnswer == "" || rev.Explanation == "" {
		t.Fatalf("expected RevealedQuestionDTO to expose rubric, sample_answer, explanation; got %+v", rev)
	}

	if _, _, err := Grade(nq.Payload, []byte(`{"text":"Buffers overflow and retransmissions waste capacity."}`)); !errors.Is(err, ErrManualGradingRequired) {
		t.Fatalf("expected ErrManualGradingRequired, got %v", err)
	}

	// Self-grading mode
	rawSelf := []byte(`{
		"title": "Self Graded",
		"type": "short_answer",
		"prompt": "Define RTT.",
		"grading_mode": " SELF ",
		"rubric": ["Defines round-trip time"],
		"sample_answer": "Time for a small packet to travel from client to server and back.",
		"explanation": "RTT measures two-way propagation plus queueing."
	}`)
	nqSelf, errs := ValidateAndNormalize(rawSelf, nil, testRNG())
	if len(errs) > 0 {
		t.Fatalf("unexpected validation errors for self mode: %v", errs)
	}
	if nqSelf.Payload.GradingMode != "self" || NeedsAsyncGrading(nqSelf.Payload) {
		t.Fatalf("expected grading_mode=self and NeedsAsyncGrading=false, got mode=%q", nqSelf.Payload.GradingMode)
	}

	// Invalid short_answer cases
	badCases := []struct {
		name     string
		payload  string
		wantCode string
	}{
		{
			name:     "missing sample_answer",
			payload:  `{"title":"T","type":"short_answer","prompt":"P","rubric":["R1"],"explanation":"E"}`,
			wantCode: "required",
		},
		{
			name:     "empty rubric",
			payload:  `{"title":"T","type":"short_answer","prompt":"P","rubric":[],"sample_answer":"S","explanation":"E"}`,
			wantCode: "invalid_rubric_count",
		},
		{
			name:     "blank rubric item",
			payload:  `{"title":"T","type":"short_answer","prompt":"P","rubric":["ok","   "],"sample_answer":"S","explanation":"E"}`,
			wantCode: "required",
		},
		{
			name:     "invalid grading_mode",
			payload:  `{"title":"T","type":"short_answer","prompt":"P","rubric":["R1"],"sample_answer":"S","grading_mode":"magic","explanation":"E"}`,
			wantCode: "invalid_grading_mode",
		},
		{
			name:     "unexpected options",
			payload:  `{"title":"T","type":"short_answer","prompt":"P","rubric":["R1"],"sample_answer":"S","options":[{"id":"A","text":"X"}],"explanation":"E"}`,
			wantCode: "unexpected_options",
		},
		{
			name:     "unexpected items",
			payload:  `{"title":"T","type":"short_answer","prompt":"P","rubric":["R1"],"sample_answer":"S","items":[{"id":"1","text":"X"}],"explanation":"E"}`,
			wantCode: "unexpected_items",
		},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, errs := ValidateAndNormalize([]byte(tc.payload), nil, testRNG())
			if len(errs) == 0 || errs[0].Code != tc.wantCode {
				t.Fatalf("got %v, want first code %q", errs, tc.wantCode)
			}
		})
	}
}

func TestOrdering_ValidationShuffleDTOAndGrading(t *testing.T) {
	raw := []byte(`{
		"title": "TCP 3-Way Handshake",
		"skill": "tcp_handshake",
		"type": "ordering",
		"prompt": "Order the steps of a TCP connection establishment from first to last.",
		"items": [
			{"id": "step1", "text": "Client sends SYN"},
			{"key": "step2", "text": "Server sends SYN-ACK"},
			{"id": "step3", "text": "Client sends ACK"},
			{"id": "step4", "text": "Application data flows"}
		],
		"correct_order": ["step1", "step2", "step3", "step4"],
		"explanation": "SYN -> SYN-ACK -> ACK precedes data transfer."
	}`)

	nq, errs := ValidateAndNormalize(raw, nil, testRNG())
	if len(errs) > 0 {
		t.Fatalf("unexpected validation errors: %v", errs)
	}
	if nq.Payload.Scoring != "kendall" {
		t.Fatalf("expected default scoring=kendall, got %q", nq.Payload.Scoring)
	}
	if nq.Payload.Shuffle == nil || !*nq.Payload.Shuffle {
		t.Fatalf("expected shuffle=true by default")
	}

	// Verify items were shuffled (not identity) and relabeled sequentially A..D in display order
	// with CorrectOrder remapped accurately so IDs never leak answer order.
	if len(nq.Payload.Items) != 4 {
		t.Fatalf("expected 4 items, got %d", len(nq.Payload.Items))
	}
	itemTextByID := map[string]string{}
	displayIDs := make([]string, len(nq.Payload.Items))
	for i, it := range nq.Payload.Items {
		wantID := string(rune('A' + i))
		if it.ID != wantID {
			t.Fatalf("item %d has ID %q, want %q", i, it.ID, wantID)
		}
		displayIDs[i] = it.ID
		itemTextByID[it.ID] = it.Text
	}
	if slices.Equal(displayIDs, nq.Payload.CorrectOrder) {
		t.Fatalf("shuffled display order %v must not equal CorrectOrder %v", displayIDs, nq.Payload.CorrectOrder)
	}
	wantTexts := []string{
		"Client sends SYN",
		"Server sends SYN-ACK",
		"Client sends ACK",
		"Application data flows",
	}
	gotTexts := make([]string, len(nq.Payload.CorrectOrder))
	for i, cid := range nq.Payload.CorrectOrder {
		gotTexts[i] = itemTextByID[cid]
	}
	if !slices.Equal(gotTexts, wantTexts) {
		t.Fatalf("remapped CorrectOrder %v points to %v, want %v", nq.Payload.CorrectOrder, gotTexts, wantTexts)
	}

	pub := nq.Payload.ToPublicDTO(33, 4, false)
	pubBytes, err := json.Marshal(pub)
	if err != nil {
		t.Fatalf("marshal PublicQuestionDTO: %v", err)
	}
	pubJSON := string(pubBytes)
	for _, needle := range []string{`"correct_order"`, `"explanation"`, `"rubric"`, `"sample_answer"`, "STEP1", "STEP2"} {
		if strings.Contains(pubJSON, needle) {
			t.Fatalf("PublicQuestionDTO leaked %s: %s", needle, pubJSON)
		}
	}
	if len(pub.Items) != 4 {
		t.Fatalf("expected 4 items in PublicQuestionDTO, got %d", len(pub.Items))
	}

	rev := nq.Payload.ToRevealedDTO(33, 4, false)
	if !slices.Equal(rev.CorrectOrder, nq.Payload.CorrectOrder) || rev.Explanation == "" {
		t.Fatalf("unexpected RevealedQuestionDTO: %+v", rev)
	}

	// Grading: kendall concordance against remapped CorrectOrder
	exactSub, _ := json.Marshal(map[string]any{"order": nq.Payload.CorrectOrder})
	if s, _, err := Grade(nq.Payload, exactSub); err != nil || s != 1.0 {
		t.Fatalf("ordering exact match: got (%v, %v), want (1.0, nil)", s, err)
	}
	// Swap last two in CorrectOrder -> 5/6 concordant pairs
	c0, c1, c2, c3 := nq.Payload.CorrectOrder[0], nq.Payload.CorrectOrder[1], nq.Payload.CorrectOrder[2], nq.Payload.CorrectOrder[3]
	partialSub, _ := json.Marshal(map[string]any{"order": []string{c0, c1, c3, c2}})
	if s, fb, err := Grade(nq.Payload, partialSub); err != nil || math.Abs(s-5.0/6.0) > 1e-9 {
		t.Fatalf("ordering partial match: got (%v, %q, %v), want (%v, nil)", s, fb, err, 5.0/6.0)
	}
	// Completely reversed -> 0.0
	revSub, _ := json.Marshal(map[string]any{"order": []string{c3, c2, c1, c0}})
	if s, _, err := Grade(nq.Payload, revSub); err != nil || s != 0.0 {
		t.Fatalf("ordering reversed: got (%v, %v), want (0.0, nil)", s, err)
	}
	// Incomplete / duplicate / unknown -> 0.0
	for _, badSub := range [][]string{
		nil,
		{c0, c1},
		{c0, c0, c2, c3},
		{c0, c1, c2, "UNKNOWN"},
	} {
		rawSub := []byte(`{}`)
		if badSub != nil {
			rawSub, _ = json.Marshal(map[string]any{"order": badSub})
		}
		if s, _, err := Grade(nq.Payload, rawSub); err != nil || s != 0.0 {
			t.Fatalf("ordering invalid submission %s: got (%v, %v), want (0.0, nil)", rawSub, s, err)
		}
	}

	// Exact scoring mode
	qExact := &QuestionPayload{
		Type:         "ordering",
		Scoring:      "exact",
		CorrectOrder: []string{"A", "B", "C"},
	}
	if s, _, err := Grade(qExact, []byte(`{"order":["A","C","B"]}`)); err != nil || s != 0.0 {
		t.Fatalf("ordering exact partial: got (%v, %v), want (0.0, nil)", s, err)
	}
	if s, _, err := Grade(qExact, []byte(`{"order":["A","B","C"]}`)); err != nil || s != 1.0 {
		t.Fatalf("ordering exact match: got (%v, %v), want (1.0, nil)", s, err)
	}

	// Validation error cases for ordering
	badOrdering := []struct {
		name     string
		payload  string
		wantCode string
	}{
		{
			name:     "too few items",
			payload:  `{"title":"T","type":"ordering","prompt":"P","items":[{"id":"1","text":"One"}],"correct_order":["1"],"explanation":"E"}`,
			wantCode: "invalid_item_count",
		},
		{
			name:     "invalid item id whitespace",
			payload:  `{"title":"T","type":"ordering","prompt":"P","items":[{"id":"A B","text":"One"},{"id":"2","text":"Two"}],"correct_order":["A B","2"],"explanation":"E"}`,
			wantCode: "invalid_item_id",
		},
		{
			name:     "non permutation correct_order",
			payload:  `{"title":"T","type":"ordering","prompt":"P","items":[{"id":"1","text":"One"},{"id":"2","text":"Two"}],"correct_order":["1","3"],"explanation":"E"}`,
			wantCode: "unknown_item_id",
		},
		{
			name:     "invalid scoring",
			payload:  `{"title":"T","type":"ordering","prompt":"P","scoring":"partial_half","items":[{"id":"1","text":"One"},{"id":"2","text":"Two"}],"correct_order":["1","2"],"explanation":"E"}`,
			wantCode: "invalid_scoring",
		},
		{
			name:     "unexpected rubric",
			payload:  `{"title":"T","type":"ordering","prompt":"P","rubric":["R"],"items":[{"id":"1","text":"One"},{"id":"2","text":"Two"}],"correct_order":["1","2"],"explanation":"E"}`,
			wantCode: "unexpected_rubric",
		},
	}
	for _, tc := range badOrdering {
		t.Run(tc.name, func(t *testing.T) {
			_, errs := ValidateAndNormalize([]byte(tc.payload), nil, testRNG())
			if len(errs) == 0 || errs[0].Code != tc.wantCode {
				t.Fatalf("got %v, want first code %q", errs, tc.wantCode)
			}
		})
	}
}

func TestValidateRegradePayload_PreservesIDsAndSkipsDedup(t *testing.T) {
	// Stored MCQ with specific option order and IDs (already shuffled in DB).
	rawMCQ := []byte(`{
		"title": "Stored MCQ",
		"type": "single",
		"prompt": "Which port is HTTPS?",
		"options": [
			{"id": "A", "text": "80"},
			{"id": "B", "text": "443"},
			{"id": "C", "text": "22"},
			{"id": "D", "text": "53"}
		],
		"correct": ["B"],
		"shuffle": true,
		"explanation": "HTTPS uses TCP port 443."
	}`)

	// ValidateAndNormalize with matching DedupRecord would reject as duplicate,
	// whereas ValidateRegradePayload must succeed and preserve exact option order & IDs.
	nq, errs := ValidateRegradePayload(rawMCQ)
	if len(errs) > 0 {
		t.Fatalf("unexpected ValidateRegradePayload errors for MCQ: %v", errs)
	}
	if nq.Payload.Options[0].ID != "A" || nq.Payload.Options[0].Text != "80" ||
		nq.Payload.Options[1].ID != "B" || nq.Payload.Options[1].Text != "443" ||
		!slices.Equal(nq.Payload.Correct, []string{"B"}) {
		t.Fatalf("ValidateRegradePayload altered options or correct IDs: options=%+v correct=%v", nq.Payload.Options, nq.Payload.Correct)
	}

	// Stored ordering question must preserve exact item slice order and IDs.
	rawOrder := []byte(`{
		"title": "Stored Ordering",
		"type": "ordering",
		"prompt": "Order layers.",
		"items": [
			{"id": "L4", "text": "Transport"},
			{"id": "L2", "text": "Link"},
			{"id": "L3", "text": "Network"}
		],
		"correct_order": ["L2", "L3", "L4"],
		"shuffle": true,
		"explanation": "Link -> Network -> Transport."
	}`)
	nqOrd, errs := ValidateRegradePayload(rawOrder)
	if len(errs) > 0 {
		t.Fatalf("unexpected ValidateRegradePayload errors for ordering: %v", errs)
	}
	gotIDs := []string{nqOrd.Payload.Items[0].ID, nqOrd.Payload.Items[1].ID, nqOrd.Payload.Items[2].ID}
	if !slices.Equal(gotIDs, []string{"L4", "L2", "L3"}) {
		t.Fatalf("ValidateRegradePayload re-shuffled ordering items: got %v, want [L4 L2 L3]", gotIDs)
	}

	// Still enforces schema/expr/anti-leak validation.
	badExpr := []byte(`{
		"title": "Bad Regrade",
		"type": "numeric",
		"prompt": "Compute X.",
		"answer": {"value": 100, "expr": "10 + 10", "tolerance": 0.1},
		"explanation": "20."
	}`)
	if _, errs := ValidateRegradePayload(badExpr); len(errs) == 0 || errs[0].Code != "expr_mismatch" {
		t.Fatalf("expected expr_mismatch on invalid regrade payload, got %v", errs)
	}
}

func TestOrdering_Issue3_OpaqueRelabelAndNeverIdentity(t *testing.T) {
	raw3 := []byte(`{
		"title": "Sequential LLM Ordering",
		"type": "ordering",
		"prompt": "Order DNS resolution steps.",
		"items": [
			{"id": "1", "text": "Stub resolver queries recursive resolver"},
			{"id": "2", "text": "Recursive resolver queries root nameserver"},
			{"id": "3", "text": "Recursive resolver queries TLD nameserver"}
		],
		"correct_order": ["1", "2", "3"],
		"explanation": "Stub -> Root -> TLD."
	}`)

	for seed := uint64(1); seed <= 30; seed++ {
		nq, errs := ValidateAndNormalize(raw3, nil, rand.New(rand.NewPCG(seed, seed+100)))
		if len(errs) > 0 {
			t.Fatalf("seed %d unexpected errors: %v", seed, errs)
		}
		if nq.Payload.Shuffle == nil || !*nq.Payload.Shuffle {
			t.Fatalf("seed %d expected shuffle=true", seed)
		}
		displayIDs := []string{nq.Payload.Items[0].ID, nq.Payload.Items[1].ID, nq.Payload.Items[2].ID}
		if !slices.Equal(displayIDs, []string{"A", "B", "C"}) {
			t.Fatalf("seed %d expected opaque display IDs [A B C], got %v", seed, displayIDs)
		}
		if slices.Equal(nq.Payload.CorrectOrder, []string{"A", "B", "C"}) {
			t.Fatalf("seed %d leaked identity order [A B C]", seed)
		}

		pub := nq.Payload.ToPublicDTO(1, 1, false)
		pubBytes, _ := json.Marshal(pub)
		pubJSON := string(pubBytes)
		for _, leaked := range []string{`"1"`, `"2"`, `"3"`} {
			if strings.Contains(pubJSON, `"id":`+leaked) {
				t.Fatalf("seed %d PublicQuestionDTO leaked original ID %s: %s", seed, leaked, pubJSON)
			}
		}

		textByID := map[string]string{}
		for _, it := range pub.Items {
			textByID[it.ID] = it.Text
		}
		gotTexts := []string{
			textByID[nq.Payload.CorrectOrder[0]],
			textByID[nq.Payload.CorrectOrder[1]],
			textByID[nq.Payload.CorrectOrder[2]],
		}
		wantTexts := []string{
			"Stub resolver queries recursive resolver",
			"Recursive resolver queries root nameserver",
			"Recursive resolver queries TLD nameserver",
		}
		if !slices.Equal(gotTexts, wantTexts) {
			t.Fatalf("seed %d remapped CorrectOrder %v gave %v, want %v", seed, nq.Payload.CorrectOrder, gotTexts, wantTexts)
		}
	}

	// 2-item ordering across many seeds must never end up as identity ["A", "B"].
	raw2 := []byte(`{
		"title": "Two-Step Ordering",
		"type": "ordering",
		"prompt": "Order two steps.",
		"items": [
			{"id": "1", "text": "First step"},
			{"id": "2", "text": "Second step"}
		],
		"correct_order": ["1", "2"],
		"explanation": "First then second."
	}`)
	for seed := uint64(1); seed <= 30; seed++ {
		nq, errs := ValidateAndNormalize(raw2, nil, rand.New(rand.NewPCG(seed, 999)))
		if len(errs) > 0 {
			t.Fatalf("2-item seed %d unexpected errors: %v", seed, errs)
		}
		if !slices.Equal(nq.Payload.CorrectOrder, []string{"B", "A"}) {
			t.Fatalf("2-item seed %d expected CorrectOrder [B A], got %v", seed, nq.Payload.CorrectOrder)
		}
	}

	// Explicit shuffle: false keeps original IDs and order.
	rawNoShuffle := []byte(`{
		"title": "Fixed Ordering",
		"type": "ordering",
		"prompt": "Order two steps.",
		"shuffle": false,
		"items": [
			{"id": "1", "text": "First step"},
			{"id": "2", "text": "Second step"}
		],
		"correct_order": ["1", "2"],
		"explanation": "First then second."
	}`)
	nqFixed, errs := ValidateAndNormalize(rawNoShuffle, nil, testRNG())
	if len(errs) > 0 {
		t.Fatalf("shuffle=false unexpected errors: %v", errs)
	}
	if nqFixed.Payload.Items[0].ID != "1" || !slices.Equal(nqFixed.Payload.CorrectOrder, []string{"1", "2"}) {
		t.Fatalf("shuffle=false altered IDs or order: items=%+v correct=%v", nqFixed.Payload.Items, nqFixed.Payload.CorrectOrder)
	}
}

func TestValidate_Issue8_ExpandedCrossRef(t *testing.T) {
	crossRefTexts := []string{
		"A, B, and C",
		"A & C",
		"A or C",
		"Neither A nor B",
		"All of these",
		"None of these",
		"Both A and B",
		"Options A/B/C",
		"Choices A/B/C",
	}

	for _, text := range crossRefTexts {
		t.Run(text, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]any{
				"title":  "Expanded CrossRef",
				"type":   "single",
				"prompt": "Which holds?",
				"options": []map[string]string{
					{"id": "A", "text": "First"},
					{"id": "B", "text": "Second"},
					{"id": "C", "text": "Third"},
					{"id": "D", "text": text},
				},
				"correct":     []string{"D"},
				"explanation": "D.",
			})
			nq, errs := ValidateAndNormalize(raw, nil, testRNG())
			if len(errs) > 0 {
				t.Fatalf("unexpected errors: %v", errs)
			}
			if nq.Payload.Shuffle == nil || *nq.Payload.Shuffle {
				t.Fatalf("expected shuffle=false for %q", text)
			}
			if nq.Payload.Options[3].ID != "D" || nq.Payload.Options[3].Text != text || nq.Payload.Correct[0] != "D" {
				t.Fatalf("expected order preserved for %q, got options=%+v correct=%v", text, nq.Payload.Options, nq.Payload.Correct)
			}
		})
	}

	// Normal options containing words starting with A-F must still shuffle.
	rawNormal := []byte(`{
		"title": "Normal Option Text",
		"type": "single",
		"prompt": "Which protocol?",
		"options": [
			{"id": "A", "text": "A records map hostnames to IPv4"},
			{"id": "B", "text": "TCP and UDP both use ports"},
			{"id": "C", "text": "BGP or OSPF routes packets"}
		],
		"correct": ["A"],
		"explanation": "A records."
	}`)
	nq, errs := ValidateAndNormalize(rawNormal, nil, testRNG())
	if len(errs) > 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	if nq.Payload.Shuffle == nil || !*nq.Payload.Shuffle {
		t.Fatalf("expected shuffle=true for normal text without cross-refs")
	}
}

func TestValidate_Issue8_ExpandedAntiLeakEmphasis(t *testing.T) {
	leakTexts := []struct {
		name string
		text string
	}{
		{name: "double asterisk", text: "**TCP**"},
		{name: "double underscore", text: "__TCP__"},
		{name: "single asterisk", text: "*TCP*"},
		{name: "single underscore", text: "Use _TCP_ here"},
		{name: "html b tag", text: "<b>TCP</b>"},
		{name: "html strong tag", text: "<STRONG>TCP</STRONG>"},
	}

	for _, tc := range leakTexts {
		t.Run("Reject_"+tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]any{
				"title":  "Emphasis Leak",
				"type":   "single",
				"prompt": "Which protocol?",
				"options": []map[string]string{
					{"id": "A", "text": tc.text},
					{"id": "B", "text": "UDP"},
					{"id": "C", "text": "ICMP"},
				},
				"correct":     []string{"A"},
				"explanation": "TCP.",
			})
			_, errs := ValidateAndNormalize(raw, nil, testRNG())
			if len(errs) == 0 || errs[0].Code != "answer_leak" {
				t.Fatalf("expected answer_leak for %q, got %v", tc.text, errs)
			}
		})
	}

	// Math multiplication and snake_case identifiers must NOT trigger false-positive answer_leak.
	safeTechTexts := []string{
		"Bandwidth * RTT * 2",
		"a*b + c*d",
		"tcp_reno_fast_recovery",
	}
	for _, safeText := range safeTechTexts {
		t.Run("Allow_"+safeText, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]any{
				"title":  "Technical Non-Emphasis",
				"type":   "single",
				"prompt": "Pick the expression.",
				"options": []map[string]string{
					{"id": "A", "text": safeText},
					{"id": "B", "text": "None"},
					{"id": "C", "text": "Other"},
				},
				"correct":     []string{"A"},
				"explanation": "Technical formula.",
			})
			if _, errs := ValidateAndNormalize(raw, nil, testRNG()); len(errs) > 0 {
				t.Fatalf("unexpected error for %q: %v", safeText, errs)
			}
		})
	}
}

func TestValidate_Issue8_WarningsLengthBiasAndVisualAlt(t *testing.T) {
	// Length bias warning: median wrong >= 8 runes, avg correct > 2.2 * median wrong.
	rawBiased := []byte(`{
		"title": "Length Bias Test",
		"type": "single",
		"prompt": "Pick the accurate description.",
		"options": [
			{"id": "A", "text": "TCP congestion control halves cwnd upon three duplicate ACKs during fast recovery"},
			{"id": "B", "text": "Drops packets"},
			{"id": "C", "text": "Resets socket"},
			{"id": "D", "text": "Ignores ACKs"}
		],
		"correct": ["A"],
		"explanation": "Fast recovery halves cwnd."
	}`)
	nq, errs := ValidateAndNormalize(rawBiased, nil, testRNG())
	if len(errs) > 0 {
		t.Fatalf("expected non-fatal warning, got errors: %v", errs)
	}
	if !slices.Contains(nq.Warnings, "correct option(s) are noticeably longer than distractors") {
		t.Fatalf("expected length bias warning, got %v", nq.Warnings)
	}

	// Missing visual.alt warning for non-text visual types.
	rawMissingAlt := []byte(`{
		"title": "Missing Alt",
		"type": "single",
		"prompt": "Inspect formula.",
		"visual": {"type": "latex", "content": "$x = y$", "alt": "   "},
		"options": [
			{"id": "A", "text": "Equal values"},
			{"id": "B", "text": "Unequal values"}
		],
		"correct": ["A"],
		"explanation": "x equals y."
	}`)
	nqAlt, errs := ValidateAndNormalize(rawMissingAlt, nil, testRNG())
	if len(errs) > 0 {
		t.Fatalf("expected non-fatal warning, got errors: %v", errs)
	}
	if !slices.Contains(nqAlt.Warnings, "visual.alt missing for screen-reader accessibility") {
		t.Fatalf("expected visual.alt warning, got %v", nqAlt.Warnings)
	}

	// Text visual without alt should NOT warn.
	rawTextVisual := []byte(`{
		"title": "Text Visual",
		"type": "single",
		"prompt": "Inspect log.",
		"visual": {"type": "text", "content": "SYN -> SYN-ACK -> ACK"},
		"options": [
			{"id": "A", "text": "Handshake"},
			{"id": "B", "text": "Teardown"}
		],
		"correct": ["A"],
		"explanation": "Handshake."
	}`)
	nqText, errs := ValidateAndNormalize(rawTextVisual, nil, testRNG())
	if len(errs) > 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	if len(nqText.Warnings) != 0 {
		t.Fatalf("expected zero warnings for text visual, got %v", nqText.Warnings)
	}
}

func TestValidate_Issue8_MermaidBalancedBrackets(t *testing.T) {
	validDiagrams := []struct {
		name    string
		content string
	}{
		{
			name:    "balanced flowchart with quotes and comments",
			content: "flowchart TD\n    %% comment with unbalanced ( [ {\n    A[\"Node (with [unmatched] text)\"] --> B{Decision?}\n    B -->|Yes| C([Done])",
		},
		{
			name:    "erDiagram with cardinality braces",
			content: "erDiagram\n    CUSTOMER ||--o{ ORDER : places\n    ORDER }|..|{ LINE-ITEM : contains\n    CUSTOMER {\n        string name\n    }",
		},
		{
			name:    "xychart-beta",
			content: "xychart-beta\n    x-axis [1, 2, 3]\n    y-axis \"RTT (ms)\" 0 --> 100\n    line [10, 20, 30]",
		},
	}

	for _, tc := range validDiagrams {
		t.Run("Valid_"+tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]any{
				"title":       "Valid Mermaid",
				"type":        "single",
				"prompt":      "Inspect diagram.",
				"visual":      map[string]string{"type": "mermaid", "content": tc.content, "alt": "diagram"},
				"options":     []map[string]string{{"id": "A", "text": "One"}, {"id": "B", "text": "Two"}},
				"correct":     []string{"A"},
				"explanation": "Valid.",
			})
			if _, errs := ValidateAndNormalize(raw, nil, testRNG()); len(errs) > 0 {
				t.Fatalf("expected valid mermaid %q to pass, got %v", tc.name, errs)
			}
		})
	}

	invalidDiagrams := []struct {
		name    string
		content string
	}{
		{
			name:    "unclosed square bracket",
			content: "flowchart TD\n    A[Start --> B[End]",
		},
		{
			name:    "mismatched paren and bracket",
			content: "flowchart TD\n    A(Start] --> B",
		},
		{
			name:    "unmatched closing brace",
			content: "classDiagram\n    class TCP }",
		},
		{
			name:    "unclosed paren outside quotes",
			content: "flowchart TD\n    A(\"ok\") --> B(broken",
		},
	}

	for _, tc := range invalidDiagrams {
		t.Run("Reject_"+tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]any{
				"title":       "Invalid Mermaid",
				"type":        "single",
				"prompt":      "Inspect diagram.",
				"visual":      map[string]string{"type": "mermaid", "content": tc.content, "alt": "diagram"},
				"options":     []map[string]string{{"id": "A", "text": "One"}, {"id": "B", "text": "Two"}},
				"correct":     []string{"A"},
				"explanation": "Invalid.",
			})
			_, errs := ValidateAndNormalize(raw, nil, testRNG())
			if len(errs) == 0 || errs[0].Code != "invalid_mermaid_syntax" {
				t.Fatalf("expected invalid_mermaid_syntax for %q, got %v", tc.name, errs)
			}
		})
	}
}
