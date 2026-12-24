// Package llm implements LockIn's OpenAI-compatible LLM client, fair per-room
// concurrency queue, JSON/LaTeX repair sanitizer, built-in Mastery Engine
// worker, and reliability benchmark runner.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/amuhak/lockin/internal/usage"
)

const (
	defaultModelTimeout   = 90 * time.Second
	defaultMaxConcurrency = 2
	defaultRetryBaseDelay = 150 * time.Millisecond
	maxChatAttempts       = 5
	maxResponseBodyBytes  = 2 << 20 // 2 MiB safety cap on LLM responses
)

// ModelConfig configures an OpenAI-compatible chat completions endpoint.
type ModelConfig struct {
	BaseURL string        `json:"base_url"`
	APIKey  string        `json:"api_key"`
	Model   string        `json:"model"`
	Timeout time.Duration `json:"timeout"`
	// ReasoningEffort is sent as reasoning_effort (low, medium, high...) when set. Models that
	// default to maximum effort can think for minutes per question without it.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	// NoThinking asks for an answer without a thinking phase, for quick judgements.
	NoThinking bool `json:"-"`
}

func (c ModelConfig) normalized() ModelConfig {
	if c.Timeout <= 0 {
		c.Timeout = defaultModelTimeout
	}
	c.BaseURL = strings.TrimSpace(c.BaseURL)
	c.APIKey = strings.TrimSpace(c.APIKey)
	c.Model = strings.TrimSpace(c.Model)
	c.ReasoningEffort = strings.TrimSpace(c.ReasoningEffort)
	return c
}

// ChatCompletionsURL normalizes BaseURL so both http://host:8001 and
// http://host:8001/v1 resolve cleanly to .../v1/chat/completions.
func (c ModelConfig) ChatCompletionsURL() string {
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if base == "" {
		return ""
	}
	if strings.HasSuffix(base, "/chat/completions") {
		return base
	}
	if strings.HasSuffix(base, "/v1") {
		return base + "/chat/completions"
	}
	return base + "/v1/chat/completions"
}

// EngineConfig configures the primary generation LLM, optional verifier/tutor
// model (used in hybrid mode or split setups), and global concurrency limit.
type EngineConfig struct {
	LLM            ModelConfig   `json:"llm"`
	Verifier       ModelConfig   `json:"verifier"`
	CodeReviewer   ModelConfig   `json:"code_reviewer"` // optional: a server whose model can run code
	MaxConcurrency int           `json:"max_concurrency"`
	ThinkingTokens int           `json:"thinking_tokens"` // see Client.SetThinkingTokens
	RetryBaseDelay time.Duration `json:"-"`
	HealthEvery    time.Duration `json:"-"` // how often to check that the LLM server runs; 0: never
}

// ChatMessage represents a single role/content turn in an OpenAI chat request.
type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type queueWaiter struct {
	ch        chan struct{}
	granted   bool
	cancelled bool
}

// FairQueue is a round-robin per-roomID concurrency limiter bounded by maxSlots.
// Waiters within the same room are served FIFO while rooms rotate round-robin.
type FairQueue struct {
	mu          sync.Mutex
	maxSlots    int
	inUse       int
	activeRooms []string
	waiters     map[string][]*queueWaiter
}

// NewFairQueue creates a FairQueue allowing up to maxSlots concurrent callers.
func NewFairQueue(maxSlots int) *FairQueue {
	if maxSlots <= 0 {
		maxSlots = defaultMaxConcurrency
	}
	return &FairQueue{
		maxSlots: maxSlots,
		waiters:  make(map[string][]*queueWaiter),
	}
}

// Acquire blocks until a concurrency slot is granted to roomID or ctx is cancelled.
// The returned release function is idempotent and must be called when work completes.
func (q *FairQueue) Acquire(ctx context.Context, roomID string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if roomID == "" {
		roomID = "_default"
	}

	q.mu.Lock()
	if q.inUse < q.maxSlots && len(q.activeRooms) == 0 {
		q.inUse++
		q.mu.Unlock()
		return q.makeRelease(), nil
	}

	w := &queueWaiter{ch: make(chan struct{})}
	if len(q.waiters[roomID]) == 0 {
		q.activeRooms = append(q.activeRooms, roomID)
	}
	q.waiters[roomID] = append(q.waiters[roomID], w)
	q.mu.Unlock()

	select {
	case <-w.ch:
		rel := q.makeRelease()
		if err := ctx.Err(); err != nil {
			rel()
			return nil, err
		}
		return rel, nil
	case <-ctx.Done():
		q.mu.Lock()
		if w.granted {
			// Slot was handed off concurrently; release it cleanly to avoid leaks.
			q.mu.Unlock()
			q.releaseSlot()
			return nil, ctx.Err()
		}
		w.cancelled = true
		q.removeWaiterLocked(roomID, w)
		q.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (q *FairQueue) makeRelease() func() {
	var once sync.Once
	return func() {
		once.Do(q.releaseSlot)
	}
}

func (q *FairQueue) removeWaiterLocked(roomID string, target *queueWaiter) {
	list := q.waiters[roomID]
	for i, w := range list {
		if w == target {
			list = append(list[:i], list[i+1:]...)
			break
		}
	}
	if len(list) > 0 {
		q.waiters[roomID] = list
		return
	}
	delete(q.waiters, roomID)
	for i, rid := range q.activeRooms {
		if rid == roomID {
			q.activeRooms = append(q.activeRooms[:i], q.activeRooms[i+1:]...)
			break
		}
	}
}

func (q *FairQueue) releaseSlot() {
	q.mu.Lock()
	for len(q.activeRooms) > 0 {
		rid := q.activeRooms[0]
		q.activeRooms = q.activeRooms[1:]

		list := q.waiters[rid]
		if len(list) == 0 {
			delete(q.waiters, rid)
			continue
		}

		w := list[0]
		list = list[1:]
		if len(list) > 0 {
			q.waiters[rid] = list
			q.activeRooms = append(q.activeRooms, rid)
		} else {
			delete(q.waiters, rid)
		}

		if w.cancelled {
			continue
		}
		w.granted = true
		close(w.ch)
		q.mu.Unlock()
		return
	}

	if q.inUse > 0 {
		q.inUse--
	}
	q.mu.Unlock()
}

// Client calls OpenAI-compatible Chat Completions endpoints with bounded
// round-robin per-room concurrency, retries with exponential backoff, and JSON repair.
type Client struct {
	thinkingTokens int // extra max_tokens per call; see SetThinkingTokens
	httpClient     *http.Client
	queue          *FairQueue
	retryBaseDelay time.Duration
	usageSink      usage.Sink // nil: usage is not recorded

	noThinkingBudget sync.Map // server URLs that rejected reasoning_budget_tokens
}

// SetUsageSink makes the client report every HTTP response (retries included) to sink, tagged
// from the request context (see usage.With). Call before the client is used.
func (c *Client) SetUsageSink(sink usage.Sink) { c.usageSink = sink }

// thinkingTokensPerSecond is the slowest generation speed the extra request time allows for.
const thinkingTokensPerSecond = 40

// SetThinkingTokens lets models that think before they answer spend n tokens per call on it, on
// top of the call's own limit, and extends the request timeout to match. Servers that support a
// thinking limit (llama.cpp's reasoning_budget_tokens) end the thinking there and the model still
// answers; elsewhere one that thinks longer returns nothing. Call before the client is used.
func (c *Client) SetThinkingTokens(n int) { c.thinkingTokens = max(n, 0) }

// thinkingTime is the extra time a call gets for its thinking tokens.
func (c *Client) thinkingTime() time.Duration {
	return time.Duration(c.thinkingTokens) * time.Second / thinkingTokensPerSecond
}

// recordUsage reports one attempt. It never fails the call and runs outside every lock.
func (c *Client) recordUsage(ctx context.Context, model string, u usage.Usage, ok bool) {
	if c.usageSink == nil {
		return
	}
	tag := usage.From(ctx)
	if tag.Purpose == "" {
		tag.Purpose = usage.PurposeOther
	}
	defer func() { _ = recover() }()
	c.usageSink.RecordUsage(usage.Record{
		Tag:              tag,
		Model:            model,
		PromptTokens:     max(u.PromptTokens, 0),
		CompletionTokens: max(u.CompletionTokens, 0),
		OK:               ok,
	})
}

// NewClient constructs a Client bounded by maxConcurrency concurrent requests.
func NewClient(maxConcurrency int) *Client {
	return NewClientWithRetryDelay(maxConcurrency, defaultRetryBaseDelay)
}

// NewClientWithRetryDelay constructs a Client with an explicit retry backoff base delay.
func NewClientWithRetryDelay(maxConcurrency int, retryBaseDelay time.Duration) *Client {
	if maxConcurrency <= 0 {
		maxConcurrency = defaultMaxConcurrency
	}
	if retryBaseDelay <= 0 {
		retryBaseDelay = defaultRetryBaseDelay
	}
	return &Client{
		httpClient:     &http.Client{},
		queue:          NewFairQueue(maxConcurrency),
		retryBaseDelay: retryBaseDelay,
	}
}

type chatCompletionRequest struct {
	Model       string        `json:"model"`
	Messages    []ChatMessage `json:"messages"`
	Temperature float64       `json:"temperature"`
	MaxTokens   int           `json:"max_tokens,omitempty"`

	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	// ReasoningBudget is llama.cpp's limit on thinking tokens alone.
	ReasoningBudget *int `json:"reasoning_budget_tokens,omitempty"`
}

type chatCompletionResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
	Usage json.RawMessage `json:"usage,omitempty"`
}

type httpStatusError struct {
	statusCode int
	body       string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("llm: HTTP %d: %s", e.statusCode, e.body)
}

func (e *httpStatusError) retryable() bool {
	return e.statusCode == http.StatusTooManyRequests || e.statusCode >= 500
}

// ChatCompletion sends a chat completions request through the fair per-room queue
// with 5 total attempts and exponential backoff (150ms, 300ms, 600ms, 1200ms) on
// HTTP 429, 5xx, and transient network failures.
func (c *Client) ChatCompletion(
	ctx context.Context,
	roomID string,
	cfg ModelConfig,
	messages []ChatMessage,
	temperature float64,
	maxTokens int,
) (string, error) {
	cfg = cfg.normalized()
	endpoint := cfg.ChatCompletionsURL()
	if endpoint == "" {
		return "", errors.New("llm: ModelConfig.BaseURL is required")
	}
	if cfg.Model == "" {
		return "", errors.New("llm: ModelConfig.Model is required")
	}

	if maxTokens > 0 {
		maxTokens += c.thinkingTokens
	}
	reqPayload := chatCompletionRequest{
		Model:       cfg.Model,
		Messages:    messages,
		Temperature: temperature,
		MaxTokens:   maxTokens,

		ReasoningEffort: cfg.ReasoningEffort,
	}
	if _, rejected := c.noThinkingBudget.Load(endpoint); !rejected && maxTokens > 0 {
		if budget := c.thinkingTokens; cfg.NoThinking {
			reqPayload.ReasoningBudget = new(int) // llama.cpp ignores reasoning_effort "none"; 0 works
		} else if budget > 0 {
			reqPayload.ReasoningBudget = &budget
		}
	}
	bodyBytes, err := json.Marshal(reqPayload)
	if err != nil {
		return "", fmt.Errorf("llm: marshal request: %w", err)
	}

	release, err := c.queue.Acquire(ctx, roomID)
	if err != nil {
		return "", err
	}
	defer release()

	var lastErr error
	for attempt := 0; attempt < maxChatAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}

		content, err := c.doChatRequest(ctx, endpoint, cfg, bodyBytes)
		if err == nil {
			return content, nil
		}
		lastErr = err

		if ctx.Err() != nil {
			return "", ctx.Err()
		}

		var statusErr *httpStatusError
		if errors.As(err, &statusErr) && statusErr.statusCode >= 400 && statusErr.statusCode < 500 &&
			reqPayload.ReasoningBudget != nil && strings.Contains(statusErr.body, "reasoning_budget_tokens") {
			// Strict servers such as OpenAI's refuse fields they do not know: go on without it.
			c.noThinkingBudget.Store(endpoint, true)
			reqPayload.ReasoningBudget = nil
			if bodyBytes, err = json.Marshal(reqPayload); err != nil {
				return "", fmt.Errorf("llm: marshal request: %w", err)
			}
			continue
		}
		if errors.As(err, &statusErr) && !statusErr.retryable() {
			return "", err
		}

		if attempt == maxChatAttempts-1 {
			break
		}

		delay := c.retryBaseDelay << attempt
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}

	return "", fmt.Errorf("llm: failed after %d attempts: %w", maxChatAttempts, lastErr)
}

func (c *Client) doChatRequest(
	ctx context.Context,
	endpoint string,
	cfg ModelConfig,
	bodyBytes []byte,
) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, cfg.Timeout+c.thinkingTime())
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", fmt.Errorf("llm: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	if err != nil {
		return "", fmt.Errorf("llm: read response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		c.recordUsage(ctx, cfg.Model, usage.Usage{}, false)
		msg := strings.TrimSpace(string(rawBody))
		if len(msg) > 256 {
			msg = msg[:256] + "..."
		}
		return "", &httpStatusError{statusCode: resp.StatusCode, body: msg}
	}

	var parsed chatCompletionResponse
	if err := json.Unmarshal(rawBody, &parsed); err != nil {
		c.recordUsage(ctx, cfg.Model, usage.Usage{}, false)
		return "", fmt.Errorf("llm: decode response JSON: %w", err)
	}
	used := usage.Parse(parsed.Usage)
	// Tokens were spent whether or not the reply turns out usable; ok marks the usable ones.
	callOK := false
	defer func() { c.recordUsage(ctx, cfg.Model, used, callOK) }()
	if parsed.Error != nil && parsed.Error.Message != "" {
		return "", fmt.Errorf("llm: api error: %s", parsed.Error.Message)
	}
	if len(parsed.Choices) == 0 {
		return "", errors.New("llm: response contained no choices")
	}
	content := strings.TrimSpace(parsed.Choices[0].Message.Content)
	if content == "" {
		if parsed.Choices[0].FinishReason == "length" {
			return "", errors.New("llm: the model used its whole token limit before answering; raise LOCKIN_LLM_THINKING_TOKENS or lower LOCKIN_LLM_REASONING_EFFORT")
		}
		return "", errors.New("llm: response choice content was empty")
	}
	callOK = true
	return content, nil
}

// ChatCompletionJSON executes ChatCompletion and runs ExtractAndRepairJSON on the
// response, returning the valid JSON bytes along with whether extraction/repair was needed.
func (c *Client) ChatCompletionJSON(
	ctx context.Context,
	roomID string,
	cfg ModelConfig,
	messages []ChatMessage,
	temperature float64,
	maxTokens int,
) ([]byte, bool, error) {
	raw, err := c.ChatCompletion(ctx, roomID, cfg, messages, temperature, maxTokens)
	if err != nil {
		return nil, false, err
	}
	return extractAndRepairJSON(raw)
}

// ExtractAndRepairJSON strips <think> blocks, extracts JSON from markdown code
// fences or the first balanced {...}/[...] span, and repairs single unescaped
// backslashes inside string literals (e.g. unescaped LaTeX like \alpha).
func ExtractAndRepairJSON(raw string) ([]byte, error) {
	out, _, err := extractAndRepairJSON(raw)
	return out, err
}

func extractAndRepairJSON(raw string) ([]byte, bool, error) {
	trimmedRaw := strings.TrimSpace(raw)
	if trimmedRaw != "" && (trimmedRaw[0] == '{' || trimmedRaw[0] == '[') && json.Valid([]byte(trimmedRaw)) {
		// Valid JSON can still hold single-backslash LaTeX that decodes to control
		// characters (\frac -> form feed + "rac"), so run the escape repair anyway.
		if fixed := repairJSONStringEscapes(trimmedRaw); fixed != trimmedRaw && json.Valid([]byte(fixed)) {
			return []byte(fixed), true, nil
		}
		return []byte(trimmedRaw), false, nil
	}

	cleaned := stripThinkBlocks(trimmedRaw)
	cleaned = extractFencedBlock(cleaned)
	candidate, ok := extractFirstJSONSpan(cleaned)
	if !ok {
		candidate = strings.TrimSpace(cleaned)
	}
	if candidate == "" {
		return nil, false, errors.New("llm: no JSON object or array found in completion")
	}

	repaired := repairJSONStringEscapes(candidate)
	if json.Valid([]byte(repaired)) {
		return []byte(repaired), true, nil
	}

	noTrailing := stripTrailingCommas(repaired)
	if json.Valid([]byte(noTrailing)) {
		return []byte(noTrailing), true, nil
	}
	if json.Valid([]byte(candidate)) {
		return []byte(candidate), true, nil
	}

	return nil, false, errors.New("llm: failed to parse or repair JSON completion")
}

func stripThinkBlocks(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lower := strings.ToLower(s)
	i := 0
	for i < len(s) {
		startRel := strings.Index(lower[i:], "<think>")
		if startRel < 0 {
			b.WriteString(s[i:])
			break
		}
		b.WriteString(s[i : i+startRel])
		afterOpen := i + startRel + len("<think>")
		endRel := strings.Index(lower[afterOpen:], "</think>")
		if endRel < 0 {
			// Unclosed <think> block: stop before it.
			break
		}
		i = afterOpen + endRel + len("</think>")
	}
	return strings.TrimSpace(b.String())
}

func extractFencedBlock(s string) string {
	idx := strings.Index(s, "```")
	if idx < 0 {
		return s
	}
	afterOpen := idx + 3
	// Skip optional fence language tag (e.g. "json", "JSON") up to the first newline.
	nl := strings.IndexByte(s[afterOpen:], '\n')
	if nl < 0 {
		return s
	}
	bodyStart := afterOpen + nl + 1
	closeIdx := strings.LastIndex(s[bodyStart:], "```")
	if closeIdx < 0 {
		return strings.TrimSpace(s[bodyStart:])
	}
	return strings.TrimSpace(s[bodyStart : bodyStart+closeIdx])
}

func extractFirstJSONSpan(s string) (string, bool) {
	start := -1
	var openCh, closeCh byte
	for i := 0; i < len(s); i++ {
		if s[i] == '{' || s[i] == '[' {
			start = i
			openCh = s[i]
			if openCh == '{' {
				closeCh = '}'
			} else {
				closeCh = ']'
			}
			break
		}
	}
	if start < 0 {
		return "", false
	}

	depth := 0
	inString := false
	for i := start; i < len(s); i++ {
		ch := s[i]
		if inString {
			if ch == '\\' {
				// Skip escaped next character if present so \" doesn't end the string.
				if i+1 < len(s) {
					next := s[i+1]
					if next == '"' || next == '\\' || next == '/' ||
						next == 'b' || next == 'f' || next == 'n' || next == 'r' || next == 't' || next == 'u' {
						i++
					}
				}
				continue
			}
			if ch == '"' {
				inString = false
			}
			continue
		}

		switch ch {
		case '"':
			inString = true
		case openCh:
			depth++
		case closeCh:
			depth--
			if depth == 0 {
				return s[start : i+1], true
			}
		}
	}
	return s[start:], true
}

// latexCommandsShadowingEscapes lists LaTeX command names that begin with a JSON
// escape letter (b, f, n, r, t). A single-backslash "\frac" in model output is a
// valid JSON escape (form feed + "rac"), so these are repaired to "\\frac".
var latexCommandsShadowingEscapes = func() map[string]bool {
	m := make(map[string]bool)
	for _, name := range strings.Fields(`
		backslash backepsilon bar barwedge because begin beta beth bf bfseries big bigcap bigcirc
		bigcup bigg biggl biggm biggr bigl bigm bigodot bigoplus bigotimes bigr bigsqcup
		bigstar bigtriangledown bigtriangleup biguplus bigvee bigwedge binom blacklozenge
		blacksquare blacktriangle blacktriangledown blacktriangleleft blacktriangleright bm
		bmatrix bmod boldsymbol bot bowtie box boxdot boxed boxminus boxplus boxtimes
		brace brack breve bullet bumpeq
		fallingdotseq fbox flat footnote footnotesize forall frac frak frown
		nabla natural ncong ne nearrow neg neq nequiv newline nexists ngeq ngtr nleftarrow
		nLeftarrow nleftrightarrow nleq nless nmid nolimits noindent normalsize not notin nparallel
		nprec nrightarrow nRightarrow nsim nsubseteq nsucc nsupseteq ntriangleleft ntriangleright
		nu nvdash nwarrow
		raisebox rangle rbrace rbrack rceil ref restriction rfloor rgroup rho rightarrow rightharpoondown
		rightharpoonup rightleftarrows rightleftharpoons rightrightarrows rightsquigarrow
		rightthreetimes right risingdotseq rm rmoustache rtimes rvert rVert
		tag tan tanh tau tbinom text textbf textcolor textit textnormal textrm textsc textsf
		textstyle texttt textup tfrac therefore theta thetasym thickapprox thicksim thinspace
		tilde times tiny to top triangle triangledown triangleleft trianglelefteq triangleq
		triangleright trianglerighteq tt twoheadleftarrow twoheadrightarrow`) {
		m[name] = true
	}
	return m
}()

// isLaTeXCommandAt reports whether s[i] is a backslash followed by an ASCII-letter
// run that is exactly a known LaTeX command shadowing a JSON escape. A run that
// is not a known command (e.g. "\nThe") is left as the JSON escape it encodes.
func isLaTeXCommandAt(s string, i int) bool {
	j := i + 1
	for j < len(s) && ((s[j] >= 'a' && s[j] <= 'z') || (s[j] >= 'A' && s[j] <= 'Z')) {
		j++
	}
	return latexCommandsShadowingEscapes[s[i+1:j]]
}

// repairJSONStringEscapes doubles single backslashes inside JSON string literals
// whenever the following character is not a valid JSON escape (", \, /, b, f, n, r, t, or uXXXX),
// or when a b/f/n/r/t escape actually starts a known LaTeX command (\frac, \theta, \nabla).
func repairJSONStringEscapes(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 16)
	inString := false

	for i := 0; i < len(s); i++ {
		ch := s[i]
		if !inString {
			b.WriteByte(ch)
			if ch == '"' {
				inString = true
			}
			continue
		}

		if ch == '"' {
			b.WriteByte(ch)
			inString = false
			continue
		}

		if ch == '\n' {
			b.WriteString(`\n`)
			continue
		}
		if ch == '\r' {
			b.WriteString(`\r`)
			continue
		}
		if ch == '\t' {
			b.WriteString(`\t`)
			continue
		}

		if ch != '\\' {
			b.WriteByte(ch)
			continue
		}

		if i+1 >= len(s) {
			b.WriteString(`\\`)
			continue
		}

		next := s[i+1]
		switch next {
		case 'b', 'f', 'n', 'r', 't':
			if isLaTeXCommandAt(s, i) {
				b.WriteString(`\\`)
			} else {
				b.WriteByte('\\')
				b.WriteByte(next)
				i++
			}
		case '"', '\\', '/':
			b.WriteByte('\\')
			b.WriteByte(next)
			i++
		case 'u':
			if i+5 < len(s) && isHex4(s[i+2:i+6]) {
				b.WriteString(s[i : i+6])
				i += 5
			} else {
				b.WriteString(`\\`)
			}
		default:
			b.WriteString(`\\`)
		}
	}

	return b.String()
}

func isHex4(s string) bool {
	if len(s) != 4 {
		return false
	}
	for i := 0; i < 4; i++ {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isLower := c >= 'a' && c <= 'f'
		isUpper := c >= 'A' && c <= 'F'
		if !isDigit && !isLower && !isUpper {
			return false
		}
	}
	return true
}

func stripTrailingCommas(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inString := false

	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inString {
			b.WriteByte(ch)
			if ch == '\\' && i+1 < len(s) {
				i++
				b.WriteByte(s[i])
			} else if ch == '"' {
				inString = false
			}
			continue
		}
		if ch == '"' {
			inString = true
			b.WriteByte(ch)
			continue
		}
		if ch == ',' {
			j := i + 1
			for j < len(s) && (s[j] == ' ' || s[j] == '\t' || s[j] == '\n' || s[j] == '\r') {
				j++
			}
			if j < len(s) && (s[j] == '}' || s[j] == ']') {
				continue
			}
		}
		b.WriteByte(ch)
	}
	return b.String()
}
