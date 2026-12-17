package question

import (
	"encoding/json"
	"math/rand/v2"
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
