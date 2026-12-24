package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestServerHealth(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			t.Errorf("asked %s", r.URL.Path)
		}
		w.WriteHeader(status)
	}))
	c := NewClient(1)
	for code, want := range map[int]serverState{200: serverUp, 401: serverUp, 404: serverUp, 502: serverDown, 503: serverDown} {
		status = code
		if got := c.serverHealth(context.Background(), ModelConfig{BaseURL: srv.URL + "/v1"}); got != want {
			t.Errorf("HTTP %d: state %d, want %d", code, got, want)
		}
	}
	srv.Close()
	if got := c.serverHealth(context.Background(), ModelConfig{BaseURL: srv.URL}); got != serverDown {
		t.Errorf("a stopped server: state %d, want down", got)
	}
}

// Players see once that the LLM server went away and once that it is back. The status used to flip
// back to online each time the engine looked for work.
func TestStoppedServerShowsOfflineUntilItIsBack(t *testing.T) {
	var up atomic.Bool
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		if r.URL.Path != "/health" {
			asked.Add(1)
		}
	}))
	defer srv.Close()
	_, _, h := openTestRoomEnv(t, "api")
	uid := joinOnlinePlayer(t, h, "Olu")
	eng := NewEngine(nil, EngineConfig{LLM: ModelConfig{BaseURL: srv.URL, Model: "m"}, RetryBaseDelay: time.Millisecond, HealthEvery: 20 * time.Millisecond})
	defer eng.CloseAll()
	eng.StartRoom(h)

	online := func() bool { return h.Snapshot(uid).BrainOnline }
	time.Sleep(100 * time.Millisecond) // the first check is over
	for end := time.Now().Add(2500 * time.Millisecond); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if online() {
			t.Fatal("shown as online while the server is down")
		}
	}
	if n := asked.Load(); n != 0 {
		t.Errorf("asked a stopped server for %d completions", n)
	}
	up.Store(true)
	waitUntil(t, time.Second, "online again", online)
	waitUntil(t, 5*time.Second, "questions are written again", func() bool { return asked.Load() > 0 })
	if _, err := h.PushQuestionFromChunks([]byte(`{"title":"Sum","skill":"s","difficulty":1,"type":"numeric","timer_sec":60,"prompt":"What is 2+2?","explanation":"It is 4.","answer":{"value":4,"tolerance":0}}`), nil); err != nil {
		t.Fatal(err)
	}
	if hb := h.Snapshot(uid).LastAgentHeartbeat; hb != 0 {
		t.Error("the engine's own question counts as a coding agent, which keeps the room online without the LLM")
	}
	up.Store(false)
	waitUntil(t, time.Second, "offline again", func() bool { return !online() })
}
