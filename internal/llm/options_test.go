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

func TestEvenOptions(t *testing.T) {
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
		eng.evenOptions(context.Background(), cfg, "r", norm)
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

	const filled = "The tail of the whole list, since removal has to start from the end and walk back to it"
	norm, _ := ask(long, `{"options":{"B":"`+filled+`","C":"changed too","D":""}}`)
	if text(norm, "B") != filled || !strings.Contains(string(norm.CanonicalJSON), filled) {
		t.Errorf("the wrong option was not filled up: %s", norm.CanonicalJSON)
	}
	if text(norm, "A") != long || text(norm, "C") != "The head" || text(norm, "D") != "Nothing else at all" || norm.Payload.Correct[0] != "A" {
		t.Errorf("more than the two longest wrong options changed, or one was emptied: %s", norm.CanonicalJSON)
	}
	if norm, _ := ask(long, "not json"); text(norm, "B") != "The tail of the whole list" {
		t.Error("an unusable reply changed the question")
	}
	if _, calls := ask("Its predecessor in the list", "{}"); calls != 0 {
		t.Error("options of similar length were sent for rewriting")
	}
}
