package llm

import (
	"encoding/json"
	"testing"
)

func TestExtractAndRepairJSONLaTeXShadowingEscapes(t *testing.T) {
	cases := []struct {
		name string
		raw  string // model output as sent (backslashes are literal)
		want string // decoded "e" field
	}{
		{"issue repro, raw JSON already parses", `{"e":"\frac{1}{2} \theta \beta \nabla \alpha"}`, `\frac{1}{2} \theta \beta \nabla \alpha`},
		{"genuine newline and tab kept", `{"e":"Line one.\nThe answer is 4.\tDone"}`, "Line one.\nThe answer is 4.\tDone"},
		{"genuine CRLF kept", `{"e":"a\r\nb"}`, "a\r\nb"},
		{"mixed escape and LaTeX", `{"e":"$a \times b$\nNext: $\rho$"}`, "$a \\times b$\nNext: $\\rho$"},
		{"text commands", `{"e":"\textbf{x} \text{ok} \tau \to \top \tan"}`, `\textbf{x} \text{ok} \tau \to \top \tan`},
		{"n commands", `{"e":"\neq \ne \nu \neg \not \notin \newline"}`, `\neq \ne \nu \neg \not \notin \newline`},
		{"b f r commands", `{"e":"\bar{x} \binom{n}{k} \bigl( \bigr) \bf \boldsymbol{v} \forall \right) \rangle \rm"}`, `\bar{x} \binom{n}{k} \bigl( \bigr) \bf \boldsymbol{v} \forall \right) \rangle \rm`},
		{"command followed by subscript or digit", `{"e":"\theta_1 \beta2 \frac12"}`, `\theta_1 \beta2 \frac12`},
		{"unknown letter run stays an escape", `{"e":"\news \number \toast"}`, "\news \number \toast"},
		{"already doubled untouched", `{"e":"\\frac{1}{2} \\theta"}`, `\frac{1}{2} \theta`},
		{"unicode escape still decoded", `{"e":"\u03b2 \beta"}`, `β \beta`},
		{"fenced, needs other repairs too", "Here:\n```json\n{\"e\":\"\\tau + \\sigma\"}\n```", `\tau + \sigma`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := ExtractAndRepairJSON(tc.raw)
			if err != nil {
				t.Fatalf("ExtractAndRepairJSON: %v", err)
			}
			var got struct {
				E string `json:"e"`
			}
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatalf("unmarshal %s: %v", out, err)
			}
			if got.E != tc.want {
				t.Fatalf("got %q, want %q (json %s)", got.E, tc.want, out)
			}
		})
	}
}

func TestExtractAndRepairJSONRepairedFlagOnValidInput(t *testing.T) {
	if _, repaired, err := extractAndRepairJSON(`{"e":"Line\nThe end"}`); err != nil || repaired {
		t.Fatalf("plain valid JSON should be untouched: repaired=%v err=%v", repaired, err)
	}
	if _, repaired, err := extractAndRepairJSON(`{"e":"\frac{1}{2}"}`); err != nil || !repaired {
		t.Fatalf("valid JSON with shadowed LaTeX should be reported repaired: repaired=%v err=%v", repaired, err)
	}
}
