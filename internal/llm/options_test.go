package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/amuhak/lockin/internal/question"
)

func TestShortenRightOption(t *testing.T) {
	long := "Its predecessor, because the next pointer there must be rewired to the successor"
	ask := func(right, reply string) (norm *question.NormalizedQuestion, calls int) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			_, _ = w.Write(openaiReply(reply))
		}))
		defer srv.Close()
		raw, _ := json.Marshal(map[string]any{
			"type": "single", "skill": "lists", "difficulty": 2, "title": "Unlinking", "prompt": "Which node is needed to unlink one from a singly linked list?",
			"options": []map[string]string{{"id": "a", "text": right}, {"id": "b", "text": "The tail of the whole list"}, {"id": "c", "text": "The head"}, {"id": "d", "text": "Nothing else at all"}},
			"correct": []string{"a"}, "explanation": "The predecessor points at the node.",
		})
		norm, verrs := question.ValidateRegradePayload(raw)
		if len(verrs) > 0 {
			t.Fatal(verrs)
		}
		cfg := EngineConfig{LLM: ModelConfig{BaseURL: srv.URL, Model: "m"}}
		eng := NewEngine(nil, cfg)
		defer eng.CloseAll()
		eng.shortenRightOption(context.Background(), cfg, "r", norm)
		return norm, calls
	}
	text := func(n *question.NormalizedQuestion, id string) string {
		for _, o := range n.Payload.Options {
			if o.ID == id {
				return o.Text
			}
		}
		return ""
	}

	const short = "Its predecessor"
	norm, _ := ask(long, `{"option":" `+short+` "}`)
	if text(norm, "A") != short || !strings.Contains(string(norm.CanonicalJSON), `"`+short+`"`) || norm.Payload.Correct[0] != "A" {
		t.Errorf("the right option was not shortened: %s", norm.CanonicalJSON)
	}
	if text(norm, "B") != "The tail of the whole list" || text(norm, "C") != "The head" || text(norm, "D") != "Nothing else at all" {
		t.Errorf("a wrong option changed: %s", norm.CanonicalJSON)
	}
	for _, reply := range []string{"not json", `{"option":""}`, `{"option":"The head"}`, `{"option":"` + long + ` of the removed node"}`} {
		if norm, _ := ask(long, reply); text(norm, "A") != long {
			t.Errorf("reply %s changed the question to %q", reply, text(norm, "A"))
		}
	}
	if _, calls := ask("Its predecessor in the list", "{}"); calls != 0 {
		t.Error("options of similar length were sent for rewriting")
	}
}
