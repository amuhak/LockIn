package llm

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A single failed LLM task must not flip the room's brain to offline (the UI flashed
// "BRAIN OFFLINE" on every rejected generation); only consecutive failures do.
func TestEngineReportsOfflineOnlyAfterRepeatedFailures(t *testing.T) {
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "model unavailable", http.StatusBadRequest)
	}))
	defer llmSrv.Close()

	_, _, h := openTestRoomEnv(t, "api")
	uid := joinOnlinePlayer(t, h, "Olu")

	eng := NewEngine(nil, EngineConfig{
		LLM:            ModelConfig{BaseURL: llmSrv.URL, Model: "gen"},
		Verifier:       ModelConfig{BaseURL: llmSrv.URL, Model: "ver"},
		RetryBaseDelay: time.Millisecond,
	})
	defer eng.CloseAll()
	start := time.Now()
	eng.StartRoom(h)
	for !h.Snapshot(uid).BrainOnline {
		if time.Since(start) > 2*time.Second {
			t.Fatal("engine never reported online")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Failures land at ~0s, ~0.5s and ~1.5s (backoff 0.5s x n), so the third, and the
	// first offline report, cannot come before ~1.5s.
	offline := false
	var wentOffline time.Duration
	for deadline := start.Add(8 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if !h.Snapshot(uid).BrainOnline {
			offline, wentOffline = true, time.Since(start)
			break
		}
	}
	if !offline {
		t.Fatal("brain never reported offline despite every LLM call failing")
	}
	if wentOffline < 1200*time.Millisecond {
		t.Fatalf("brain reported offline after %v; expected only after %d consecutive failures (>= ~1.5s)", wentOffline, engineOfflineAfterFailures)
	}
}
