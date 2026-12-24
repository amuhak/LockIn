package llm

import (
	"context"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/amuhak/lockin/internal/room"
)

const (
	healthCheckTimeout = 3 * time.Second
	// offlinePoll is how often a room without its LLM looks for work it can still do.
	offlinePoll = 2 * time.Second
)

// serverState is what a health check can tell about an LLM server.
type serverState int

const (
	serverUnknown serverState = iota // no answer in time: it may only be busy
	serverUp
	serverDown
)

// serverHealth asks the server's /health, which costs no tokens. Any answer counts as up, a 404 of
// a server without that page too, except the 502 and 503 of a dead backend or a loading model.
func (c *Client) serverHealth(ctx context.Context, cfg ModelConfig) serverState {
	base := strings.TrimSuffix(strings.TrimSuffix(cfg.ChatCompletionsURL(), "/chat/completions"), "/v1")
	ctx, cancel := context.WithTimeout(ctx, healthCheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/health", nil)
	if err != nil {
		return serverUnknown
	}
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return serverUnknown
		}
		return serverDown
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable {
		return serverDown
	}
	return serverUp
}

// serverWatch follows whether a room's LLM server is running, so players hear that it is gone
// before the questions run out and not only once one is missing.
type serverWatch struct {
	client *Client
	cfg    ModelConfig
	hub    *room.Hub
	roomID string
	every  time.Duration // 0: never check

	mu   sync.Mutex // held while the room is told, so its status always matches down
	down bool
}

func (w *serverWatch) isDown() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.down
}

// worked notes that the LLM just did a task.
func (w *serverWatch) worked() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.down {
		w.hub.SetBrainEngineOnline(true)
	}
}

// check asks the server and reports a change to the room.
func (w *serverWatch) check(ctx context.Context) {
	if w.every <= 0 {
		return
	}
	state := w.client.serverHealth(ctx, w.cfg)
	if ctx.Err() != nil || state == serverUnknown {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if down := state == serverDown; w.down != down {
		w.down = down
		log.Printf("lockin: room %s: LLM server is %s", w.roomID, map[bool]string{true: "down", false: "back"}[down])
		w.hub.SetBrainEngineOnline(!down)
	}
}

func (w *serverWatch) run(ctx context.Context) {
	for w.every > 0 && sleepWithCtx(ctx, w.every) {
		w.check(ctx)
	}
}
