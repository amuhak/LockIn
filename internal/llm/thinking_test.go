package llm

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestThinkingTokensRaiseLimitAndTimeout(t *testing.T) {
	for _, tc := range []struct {
		thinking, maxTokens, want int
		extra                     time.Duration
	}{
		{0, 400, 400, 0},
		{12000, 400, 12400, 300 * time.Second},
		{12000, 0, 0, 300 * time.Second}, // no limit was asked for: stay unlimited
	} {
		got := -1
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = decodeChatRequest(t, r).MaxTokens
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
		}))
		c := NewClientWithRetryDelay(1, time.Millisecond)
		c.SetThinkingTokens(tc.thinking)
		_, err := c.ChatCompletion(context.Background(), "r", ModelConfig{BaseURL: srv.URL, Model: "m"}, []ChatMessage{{Role: "user", Content: "q"}}, 0, tc.maxTokens)
		srv.Close()
		if err != nil || got != tc.want || c.thinkingTime() != tc.extra {
			t.Errorf("thinking %d: max_tokens=%d (want %d), extra time=%v (want %v), err=%v", tc.thinking, got, tc.want, c.thinkingTime(), tc.extra, err)
		}
	}
}

func TestReplyCutOffWhileThinkingNamesTheSetting(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"length","message":{"content":"","reasoning_content":"hmm"}}]}`))
	}))
	defer srv.Close()
	c := NewClientWithRetryDelay(1, time.Millisecond)
	_, err := c.ChatCompletion(context.Background(), "r", ModelConfig{BaseURL: srv.URL, Model: "m"}, []ChatMessage{{Role: "user", Content: "q"}}, 0, 400)
	if err == nil || !strings.Contains(err.Error(), "LOCKIN_LLM_THINKING_TOKENS") {
		t.Fatalf("err = %v, want it to name LOCKIN_LLM_THINKING_TOKENS", err)
	}
}

func TestReasoningEffortIsSentOnlyWhenSet(t *testing.T) {
	for _, effort := range []string{"", "medium"} {
		var body []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ = io.ReadAll(r.Body)
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
		}))
		c := NewClientWithRetryDelay(1, time.Millisecond)
		_, err := c.ChatCompletion(context.Background(), "r", ModelConfig{BaseURL: srv.URL, Model: "m", ReasoningEffort: effort}, []ChatMessage{{Role: "user", Content: "q"}}, 0, 400)
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(body), `"reasoning_effort":"medium"`); got != (effort != "") {
			t.Errorf("effort %q: request body = %s", effort, body)
		}
		if effort == "" && strings.Contains(string(body), "reasoning_effort") {
			t.Errorf("unset effort must be omitted: %s", body)
		}
	}
	base := ModelConfig{BaseURL: "http://a", ReasoningEffort: "medium"}
	if got := mergeModelConfig(base, ModelConfig{BaseURL: "http://b"}).ReasoningEffort; got != "" {
		t.Errorf("effort carried over to another server: %q", got)
	}
	if got := mergeModelConfig(base, ModelConfig{Model: "m2"}).ReasoningEffort; got != "medium" {
		t.Errorf("effort = %q, want medium", got)
	}
}
