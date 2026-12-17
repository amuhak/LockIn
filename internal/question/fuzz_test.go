package question

import (
	"encoding/json"
	"math"
	"math/rand/v2"
	"regexp"
	"strings"
	"testing"
)

var svgEventAttrRe = regexp.MustCompile(`(?i)\son[a-z]+\s*=`)

func FuzzEvalExpr(f *testing.F) {
	seeds := []string{
		"84 + 4*(0.75*12 + 0.25*abs(112 - 84))",
		"(1 - 0.125)*100 + 0.125*140",
		"1e-3",
		"2^3^2",
		"abs(-5)",
		"min(1,2)",
		"max(1, 2, 3)",
		"1/0",
		"10/(5-5)",
		"(((())))",
		"garbage!@#$",
		"",
		"   ",
		"pi * e",
		"sqrt(16) + floor(3.7) + ceil(2.1) + round(2.5)",
		"ln(e) + log(1) + log2(1024) + log10(1000)",
		"exp(1) + pow(2, 10)",
		"ln(-1)",
		"sqrt(-4)",
		"exp(10000)",
		"pow(2, 1024)",
		strings.Repeat("(", 70) + "1" + strings.Repeat(")", 70),
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, s string) {
		v, err := EvalExpr(s)
		if err == nil {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				t.Fatalf("EvalExpr(%q) returned non-finite value %v with nil error", s, v)
			}
		}
	})
}

func FuzzParseNumericInput(f *testing.F) {
	type seed struct {
		raw             string
		unit            string
		acceptFractions bool
	}
	seeds := []seed{
		{"148 ms", "ms", true},
		{"148ms", "ms", false},
		{"-3/8", "", true},
		{"-3/8", "", false},
		{"1,024.5e-2", "", false},
		{"1,024.5e-2 MB", "MB", true},
		{"NaN", "", true},
		{"Inf", "", false},
		{"-Inf", "ms", true},
		{"1/0", "", true},
		{"0/0", "ms", true},
		{"3/4 ms", "ms", true},
		{"", "", false},
		{"0x10", "", true},
		{"1_000", "", false},
		{"1,,000", "", false},
	}
	for _, tc := range seeds {
		f.Add(tc.raw, tc.unit, tc.acceptFractions)
	}

	f.Fuzz(func(t *testing.T, raw string, unit string, acceptFractions bool) {
		v, err := ParseNumericInput(raw, unit, acceptFractions)
		if err == nil {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				t.Fatalf("ParseNumericInput(%q, %q, %v) returned non-finite value %v with nil error", raw, unit, acceptFractions, v)
			}
		}
	})
}

func FuzzValidateAndNormalize(f *testing.F) {
	validSingle := `{"title":"UDP Demultiplexing","skill":"transport","difficulty":2,"type":"single","timer_sec":60,"prompt":"Which fields identify a UDP socket?","options":[{"id":"A","text":"Source IP and port"},{"id":"B","text":"Destination IP and port"}],"correct":["B"],"explanation":"UDP uses destination IP and port."}`
	validMultiple := `{"title":"TCP Flags","skill":"transport","difficulty":3,"type":"multiple","scoring":"partial","timer_sec":90,"prompt":"Select handshake flags.","options":[{"id":"A","text":"SYN"},{"id":"B","text":"ACK"},{"id":"C","text":"URG"}],"correct":["A","B"],"explanation":"Three-way handshake uses SYN and ACK."}`
	validNumeric := `{"title":"TCP TimeoutInterval","skill":"tcp_congestion_control","difficulty":3,"type":"numeric","timer_sec":120,"prompt":"Compute TimeoutInterval in ms.","answer":{"value":148,"accepted_values":[148,152],"expr":"84 + 4*(0.75*12 + 0.25*abs(112 - 84))","tolerance":0.5,"unit":"ms","accept_fractions":true,"convention_note":"148 uses updated SRTT."},"explanation":"TimeoutInterval = 148 ms."}`
	validBraunSVG := `{"title":"AIMD Sawtooth","skill":"congestion","type":"single","prompt":"Inspect cwnd.","visual":{"type":"svg","content":"<svg xmlns=\"http://www.w3.org/2000/svg\" viewBox=\"0 0 640 240\"><g stroke=\"#8C8A80\" fill=\"none\"><polyline points=\"40,180 200,80 200,130\" stroke=\"#D4602C\"/><circle cx=\"200\" cy=\"80\" r=\"4\" fill=\"#4D9E6A\"/><text x=\"45\" y=\"30\">cwnd</text></g></svg>","alt":"cwnd"},"options":[{"id":"A","text":"Halves"},{"id":"B","text":"Doubles"}],"correct":["A"],"explanation":"Multiplicative decrease."}`
	validLatex := `{"title":"RTT Formula","skill":"tcp","type":"single","prompt":"Choose formula.","visual":{"type":"latex","content":"$\\text{TimeoutInterval} = \\text{EstimatedRTT} + 4 \\cdot \\text{DevRTT}$"},"options":[{"id":"A","text":"Option one"},{"id":"B","text":"Option two"}],"correct":["A"],"explanation":"Standard RFC 6298."}`
	validMermaid := `{"title":"TCP State Machine","skill":"tcp","type":"single","prompt":"What follows SYN-ACK?","visual":{"type":"mermaid","content":"stateDiagram-v2\n    SYN_SENT --> ESTABLISHED: ACK"},"options":[{"id":"A","text":"ESTABLISHED"},{"id":"B","text":"LISTEN"}],"correct":["A"],"explanation":"Handshake completes."}`

	xssScriptSVG := `{"title":"XSS Script","type":"single","prompt":"Test.","visual":{"type":"svg","content":"<svg viewBox=\"0 0 100 100\"><script>alert(1)</script></svg>"},"options":[{"id":"A","text":"One"},{"id":"B","text":"Two"}],"correct":["A"],"explanation":"Blocked."}`
	xssForeignObjSVG := `{"title":"XSS ForeignObject","type":"single","prompt":"Test.","visual":{"type":"svg","content":"<svg viewBox=\"0 0 100 100\"><foreignObject><div>xss</div></foreignObject></svg>"},"options":[{"id":"A","text":"One"},{"id":"B","text":"Two"}],"correct":["A"],"explanation":"Blocked."}`
	xssOnloadSVG := `{"title":"XSS Onload","type":"single","prompt":"Test.","visual":{"type":"svg","content":"<svg viewBox=\"0 0 100 100\" onload=\"alert(1)\"><rect width=\"10\" height=\"10\"/></svg>"},"options":[{"id":"A","text":"One"},{"id":"B","text":"Two"}],"correct":["A"],"explanation":"Blocked."}`
	xssJavascriptSVG := `{"title":"XSS JS Href","type":"single","prompt":"Test.","visual":{"type":"svg","content":"<svg viewBox=\"0 0 100 100\"><text href=\"javascript:alert(1)\">hi</text></svg>"},"options":[{"id":"A","text":"One"},{"id":"B","text":"Two"}],"correct":["A"],"explanation":"Blocked."}`

	seeds := [][]byte{
		[]byte(validSingle),
		[]byte(validMultiple),
		[]byte(validNumeric),
		[]byte(validBraunSVG),
		[]byte(validLatex),
		[]byte(validMermaid),
		[]byte(xssScriptSVG),
		[]byte(xssForeignObjSVG),
		[]byte(xssOnloadSVG),
		[]byte(xssJavascriptSVG),
		[]byte("{"),
		[]byte("null"),
		[]byte("[]"),
		[]byte(""),
		[]byte(`{"type":"numeric","answer":{}}`),
	}
	for _, s := range seeds {
		f.Add(s)
	}

	forbiddenKeys := map[string]bool{
		"correct":         true,
		"explanation":     true,
		"accepted_values": true,
		"expr":            true,
	}

	validSubBytes, _ := json.Marshal(AnswerSubmission{
		Choice:  "A",
		Choices: []string{"A", "B"},
		Text:    "148 ms",
	})
	submissionProbes := [][]byte{
		validSubBytes,
		nil,
		[]byte(`{}`),
		[]byte(`{"text":"1/0"}`),
		[]byte(`{"choice":"b"}`),
		[]byte(`{malformed`),
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		norm, verrs := ValidateAndNormalize(data, nil, rand.New(rand.NewPCG(1, 2)))
		if len(verrs) != 0 || norm == nil {
			return
		}

		// (a) Public DTO must never leak secret JSON fields.
		pub := norm.Payload.ToPublicDTO(1, 1, false)
		pubBytes, err := json.Marshal(pub)
		if err != nil {
			t.Fatalf("json.Marshal(ToPublicDTO) failed: %v", err)
		}
		pubJSON := string(pubBytes)
		for k := range forbiddenKeys {
			if strings.Contains(pubJSON, `"`+k+`":`) {
				t.Fatalf("PublicQuestionDTO JSON leaked field %q: %s", k, pubJSON)
			}
		}
		var decoded any
		if err := json.Unmarshal(pubBytes, &decoded); err != nil {
			t.Fatalf("json.Unmarshal(pubBytes) failed: %v", err)
		}
		if key, leaked := findForbiddenJSONKey(decoded, forbiddenKeys); leaked {
			t.Fatalf("PublicQuestionDTO JSON leaked object key %q: %s", key, pubJSON)
		}

		// (b) SVG visual must never contain dangerous XSS patterns.
		if norm.Payload.Visual != nil && strings.EqualFold(norm.Payload.Visual.Type, "svg") {
			lowerSVG := strings.ToLower(norm.Payload.Visual.Content)
			for _, bad := range []string{"<script", "<foreignobject", "javascript:"} {
				if strings.Contains(lowerSVG, bad) {
					t.Fatalf("validated SVG contains forbidden substring %q: %s", bad, norm.Payload.Visual.Content)
				}
			}
			if svgEventAttrRe.MatchString(lowerSVG) {
				t.Fatalf("validated SVG contains event handler attribute: %s", norm.Payload.Visual.Content)
			}
		}

		// (c) Grade must never panic and must return score in [0.0, 1.0] when err == nil.
		probes := append([][]byte{data}, submissionProbes...)
		for _, rawSub := range probes {
			score, _, gerr := Grade(norm.Payload, rawSub)
			if gerr == nil {
				if math.IsNaN(score) || score < 0.0 || score > 1.0 {
					t.Fatalf("Grade returned out-of-range score %v for submission %q", score, rawSub)
				}
			}
		}
	})
}

func findForbiddenJSONKey(v any, forbidden map[string]bool) (string, bool) {
	switch node := v.(type) {
	case map[string]any:
		for k, child := range node {
			if forbidden[strings.ToLower(k)] {
				return k, true
			}
			if found, ok := findForbiddenJSONKey(child, forbidden); ok {
				return found, true
			}
		}
	case []any:
		for _, child := range node {
			if found, ok := findForbiddenJSONKey(child, forbidden); ok {
				return found, true
			}
		}
	}
	return "", false
}
