package question

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"regexp"
	"strings"
	"testing"
	"time"
)

var dosSVGEventAttrRe = regexp.MustCompile(`(?i)\son[a-z]+\s*=`)

const maxAdversarialDuration = 100 * time.Millisecond

func buildSingleChoiceVisualJSON(prompt string, svgContent string) ([]byte, error) {
	payload := struct {
		Title       string   `json:"title"`
		Skill       string   `json:"skill"`
		Difficulty  int      `json:"difficulty"`
		Type        string   `json:"type"`
		TimerSec    int      `json:"timer_sec"`
		Prompt      string   `json:"prompt"`
		Visual      *Visual  `json:"visual"`
		Options     []Option `json:"options"`
		Correct     []string `json:"correct"`
		Explanation string   `json:"explanation"`
	}{
		Title:      "Network Topology Visual Analysis",
		Skill:      "networking",
		Difficulty: 2,
		Type:       "single",
		TimerSec:   60,
		Prompt:     prompt,
		Visual: &Visual{
			Type:    "svg",
			Content: svgContent,
			Alt:     "network diagram",
		},
		Options: []Option{
			{ID: "A", Text: "Primary route via node R1"},
			{ID: "B", Text: "Backup route via node R2"},
		},
		Correct:     []string{"A"},
		Explanation: "Node R1 provides the minimum RTT path.",
	}
	return json.Marshal(payload)
}

func buildSingleChoiceTextJSON(prompt string, optText string) ([]byte, error) {
	payload := struct {
		Title       string   `json:"title"`
		Skill       string   `json:"skill"`
		Difficulty  int      `json:"difficulty"`
		Type        string   `json:"type"`
		TimerSec    int      `json:"timer_sec"`
		Prompt      string   `json:"prompt"`
		Options     []Option `json:"options"`
		Correct     []string `json:"correct"`
		Explanation string   `json:"explanation"`
	}{
		Title:      "Adversarial Complexity Probe",
		Skill:      "tcp_congestion_control",
		Difficulty: 3,
		Type:       "single",
		TimerSec:   90,
		Prompt:     prompt,
		Options: []Option{
			{ID: "A", Text: optText},
			{ID: "B", Text: "None of the above"},
			{ID: "C", Text: "Standard RFC 6298 backoff"},
		},
		Correct:     []string{"C"},
		Explanation: "Standard RFC 6298 specifies exponential backoff.",
	}
	return json.Marshal(payload)
}

func buildWorstCaseDedupHistory(count int) []DedupRecord {
	vocab := []string{
		"congestion", "window", "slowstart", "ssthresh", "aimd", "reno", "cubic",
		"timeout", "retransmission", "dupack", "fastrecovery", "rtt", "srtt", "devrtt",
		"bandwidth", "delay", "product", "bottleneck", "queueing", "bufferbloat",
		"red", "ecn", "marked", "packet", "dropped", "router", "forwarding", "prefix",
		"longest", "match", "bgp", "aspath", "localpref", "ospf", "dijkstra", "rip",
		"bellman", "ford", "distance", "vector", "link", "state", "flooding", "lsa",
		"arp", "mac", "ethernet", "csma", "collision", "backoff", "vlan", "trunk",
		"spanning", "tree", "bridge", "switch", "subnet", "cidr", "mask", "nat",
		"dhcp", "dns", "recursive", "authoritative", "cname", "mx", "ttl", "tls",
		"handshake", "syn", "ack", "fin", "rst", "mss", "mtu", "fragmentation",
	}

	records := make([]DedupRecord, count)
	for i := 0; i < count; i++ {
		var sigWords []string
		// Produce ~400 chars of varied technical prose tokens per record.
		idx := (i * 17) % len(vocab)
		sigLen := 0
		for sigLen < 390 {
			tok := fmt.Sprintf("%s%d", vocab[idx], i)
			sigWords = append(sigWords, tok)
			sigLen += len(tok) + 1
			idx = (idx + 7) % len(vocab)
		}
		records[i] = DedupRecord{
			Title:     fmt.Sprintf("Protocol Analysis Scenario %d", i),
			Signature: strings.Join(sigWords, " "),
		}
	}
	return records
}

// FuzzSVGPolyglotAndNamespaces tests XML/SVG validation against polyglot XSS payloads,
// namespace tricks, CDATA/comments, DTD entity expansion, CSS/style bypasses, and deep nesting.
func FuzzSVGPolyglotAndNamespaces(f *testing.F) {
	deepG := `<svg viewBox="0 0 100 100">` +
		strings.Repeat("<g>", 200) +
		`<rect width="10" height="10"/>` +
		strings.Repeat("</g>", 200) +
		`</svg>`

	normalBraunSVG := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 640 240"><g stroke="#8C8A80" fill="none"><rect x="20" y="20" width="600" height="200" stroke="#1E1E1C"/><polyline points="40,180 200,80 200,130 420,50" stroke="#D4602C" stroke-width="2"/><circle cx="200" cy="80" r="4" fill="#4D9E6A"/><text x="45" y="40" fill="#1E1E1C">cwnd</text></g></svg>`

	seeds := []string{
		// Namespaced tags
		`<svg:script>alert(1)</svg:script>`,
		`<svg xmlns:x="http://www.w3.org/1999/xhtml"><x:script>alert(1)</x:script></svg>`,
		`<svg xmlns:x="http://www.w3.org/1999/xhtml"><x:foreignObject><div>xss</div></x:foreignObject></svg>`,
		// CDATA & XML comments
		`<![CDATA[<script>]]>`,
		`<svg viewBox="0 0 100 100"><![CDATA[<script>alert(1)</script>]]></svg>`,
		`<!--><script>alert(1)</script>-->`,
		`<svg viewBox="0 0 100 100"><!--><script>alert(1)</script>--></svg>`,
		`<svg viewBox="0 0 100 100"><!-- <script>alert(1)</script> --><rect width="10" height="10"/></svg>`,
		// DTD / Billion-Laughs entity expansion
		`<!DOCTYPE svg [<!ENTITY a "aaaaaaaaaa">]><svg><text>&a;</text></svg>`,
		`<!DOCTYPE svg [<!ENTITY a "aaaaaaaaaa"><!ENTITY b "&a;&a;&a;&a;&a;"><!ENTITY c "&b;&b;&b;&b;&b;">]><svg><text>&c;</text></svg>`,
		// Mixed-case attributes & CSS/URI tricks
		`<svg viewBox="0 0 100 100" OnLoAd="alert(1)"><rect width="10" height="10"/></svg>`,
		`<svg viewBox="0 0 100 100"><rect width="10" height="10" ONBEGIN="alert(1)"/></svg>`,
		`<svg viewBox="0 0 100 100" sTyLe="background:url(//evil.test/x)"><rect width="10" height="10"/></svg>`,
		`<svg viewBox="0 0 100 100" style="background:url(javascript:alert(1))"><rect width="10" height="10"/></svg>`,
		`<svg viewBox="0 0 100 100" style="width: \75rl(x)"><rect width="10" height="10"/></svg>`,
		`<svg viewBox="0 0 100 100"><text href="data:text/html,<script>alert(1)</script>">hi</text></svg>`,
		// Deep XML nesting (200 nested <g> elements)
		deepG,
		// Normal valid Braun/Rams SVG
		normalBraunSVG,
	}

	for _, s := range seeds {
		f.Add(s)
	}

	forbiddenSubstrings := []string{
		"<script",
		":script",
		"<foreignobject",
		":foreignobject",
		"javascript:",
		"data:text/html",
		"url(",
	}

	f.Fuzz(func(t *testing.T, svg string) {
		if len(svg) > 32*1024 {
			svg = svg[:32*1024]
		}
		jsonBytes, err := buildSingleChoiceVisualJSON("Inspect the diagram and choose the valid path.", svg)
		if err != nil {
			t.Fatalf("buildSingleChoiceVisualJSON failed: %v", err)
		}

		rng := rand.New(rand.NewPCG(1, 2))
		start := time.Now()
		norm, verrs := ValidateAndNormalize(jsonBytes, nil, rng)
		elapsed := time.Since(start)

		if elapsed >= maxAdversarialDuration {
			// Confirm once to rule out OS scheduler preemption under parallel fuzz workers.
			retryStart := time.Now()
			norm, verrs = ValidateAndNormalize(jsonBytes, nil, rand.New(rand.NewPCG(1, 2)))
			retryElapsed := time.Since(retryStart)
			if retryElapsed >= maxAdversarialDuration {
				t.Fatalf("ValidateAndNormalize took %v (retry %v >= %v) on SVG input %q", elapsed, retryElapsed, maxAdversarialDuration, svg)
			}
		}

		if len(verrs) == 0 && norm != nil && norm.Payload != nil && norm.Payload.Visual != nil {
			lower := strings.ToLower(norm.Payload.Visual.Content)
			for _, bad := range forbiddenSubstrings {
				if strings.Contains(lower, bad) {
					t.Fatalf("SVG filter bypass: accepted SVG containing forbidden substring %q; content=%q", bad, norm.Payload.Visual.Content)
				}
			}
			if dosSVGEventAttrRe.MatchString(lower) {
				t.Fatalf("SVG filter bypass: accepted SVG containing event handler attribute; content=%q", norm.Payload.Visual.Content)
			}
		}
	})
}

// FuzzDedupAndRegexComplexity probes regex backtracking and deduplication complexity
// against 50 worst-case ~400-char DedupRecords, pathological markdown bold patterns,
// long cross-reference chains, and prompts up to 16 KB.
func FuzzDedupAndRegexComplexity(f *testing.F) {
	worstCaseRecent := buildWorstCaseDedupHistory(50)

	type seed struct {
		prompt  string
		optText string
	}
	seeds := []seed{
		{
			prompt:  "Which mechanism governs TCP congestion window recovery after three duplicate ACKs?",
			optText: "Fast recovery halves cwnd without resetting ssthresh to one MSS.",
		},
		{
			prompt:  "Analyze the **bold** marker behavior across a long prompt.",
			optText: strings.Repeat("**", 2000) + "a",
		},
		{
			prompt:  "Evaluate unclosed markdown bold patterns.",
			optText: strings.Repeat("**abc", 1000),
		},
		{
			prompt:  "Evaluate alternating star runs inside bold markers.",
			optText: "**" + strings.Repeat("a*", 2000) + "**",
		},
		{
			prompt:  "Evaluate long cross-reference chains.",
			optText: strings.Repeat("All of the above and Option A and both B and C ", 150),
		},
		{
			prompt:  strings.Repeat("TCP congestion control cwnd ssthresh RTO SRTT DevRTT AIMD ", 280),
			optText: strings.Repeat("choices A none of the above A and B ", 100),
		},
	}
	for _, s := range seeds {
		f.Add(s.prompt, s.optText)
	}

	f.Fuzz(func(t *testing.T, prompt string, optText string) {
		if len(prompt) > 16*1024 {
			prompt = prompt[:16*1024]
		}
		if len(optText) > 16*1024 {
			optText = optText[:16*1024]
		}

		jsonBytes, err := buildSingleChoiceTextJSON(prompt, optText)
		if err != nil {
			t.Fatalf("buildSingleChoiceTextJSON failed: %v", err)
		}

		rng := rand.New(rand.NewPCG(7, 11))
		start := time.Now()
		_, _ = ValidateAndNormalize(jsonBytes, worstCaseRecent, rng)
		elapsed := time.Since(start)

		if elapsed >= maxAdversarialDuration {
			// Confirm once to rule out OS scheduler preemption under parallel fuzz workers.
			retryStart := time.Now()
			_, _ = ValidateAndNormalize(jsonBytes, worstCaseRecent, rand.New(rand.NewPCG(7, 11)))
			retryElapsed := time.Since(retryStart)
			if retryElapsed >= maxAdversarialDuration {
				t.Fatalf("ValidateAndNormalize took %v (retry %v >= %v) on prompt_len=%d opt_len=%d", elapsed, retryElapsed, maxAdversarialDuration, len(prompt), len(optText))
			}
		}
	})
}

// BenchmarkValidateWorstCase50History measures ValidateAndNormalize throughput
// against a 50-record ~400-char worst-case deduplication history.
func BenchmarkValidateWorstCase50History(b *testing.B) {
	worstCaseRecent := buildWorstCaseDedupHistory(50)
	largePrompt := strings.Repeat("Describe how QUIC connection migration preserves transport continuity across NAT rebinding events. ", 20)
	raw, err := buildSingleChoiceTextJSON(largePrompt, "Connection IDs decouple endpoint identity from 4-tuple changes.")
	if err != nil {
		b.Fatalf("buildSingleChoiceTextJSON failed: %v", err)
	}
	rng := rand.New(rand.NewPCG(42, 99))

	// Sanity check before timing.
	if norm, errs := ValidateAndNormalize(raw, worstCaseRecent, rng); len(errs) != 0 || norm == nil {
		b.Fatalf("expected valid benchmark payload, got errs=%v", errs)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		norm, errs := ValidateAndNormalize(raw, worstCaseRecent, rng)
		if len(errs) != 0 || norm == nil {
			b.Fatalf("unexpected validation failure: %v", errs)
		}
	}
}

// BenchmarkEvalExprDeep measures EvalExpr performance on a 60-deep expression
// combining nested parentheses and mathematical functions.
func BenchmarkEvalExprDeep(b *testing.B) {
	funcs := []string{"abs(", "sqrt(", "floor(", "ceil(", "round("}
	var expr strings.Builder
	// 29 nested parentheses + 29 nested math functions + max(min(...)) = depth 60 (<= maxExprDepth 64).
	expr.WriteString(strings.Repeat("(", 29))
	for i := 0; i < 29; i++ {
		expr.WriteString(funcs[i%len(funcs)])
	}
	expr.WriteString("max(2, min(3, 4)) + pow(2, 3) + log2(1024) + ln(e) + abs(-1)")
	expr.WriteString(strings.Repeat(")", 58))

	deepExpr := expr.String()
	val, err := EvalExpr(deepExpr)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
		b.Fatalf("expected valid 60-deep expression, got val=%v err=%v", val, err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v, err := EvalExpr(deepExpr)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			b.Fatalf("EvalExpr failed: val=%v err=%v", v, err)
		}
	}
}
