// Package vision converts page images (uploaded images, rasterized PDF pages) into
// faithful Markdown through an OpenAI-compatible vision model.
//
// Pages are sent several per call (Config.PagesPerCall) with explicit per-page markers so the
// reply can be split back apart. When a batch's markers come back missing or garbled, those
// pages are retried one per call. Results are cached by file SHA-256 plus page index.
package vision

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultPagesPerCall measured fastest (100 pages: 7.7 min at 5 per call, 15.6 min at 1).
	// Calls of 20+ pages drifted page labels and 100 overflowed a 262k context.
	DefaultPagesPerCall = 5
	// DefaultConcurrency suits a single local GPU.
	DefaultConcurrency = 1

	defaultTimeout       = 15 * time.Minute
	maxTokensPerPage     = 4096
	maxTokensCap         = 32768
	maxResponseBytes     = 8 << 20
	maxHTTPAttempts      = 3
	defaultRetryBaseWait = 500 * time.Millisecond
)

// Config selects the vision endpoint and how pages are batched.
type Config struct {
	BaseURL      string
	APIKey       string
	Model        string
	PagesPerCall int                              // pages per request; <=0 means DefaultPagesPerCall
	Concurrency  int                              // concurrent requests; <=0 means DefaultConcurrency
	Timeout      time.Duration                    // per request; 0 means 15 minutes
	RetryBase    time.Duration                    // base backoff between HTTP retries; 0 means 500ms
	Logf         func(format string, args ...any) // optional: notes when a batch falls back to one page per call
}

// Enabled reports whether a vision endpoint is configured.
func (c Config) Enabled() bool {
	return strings.TrimSpace(c.BaseURL) != "" && strings.TrimSpace(c.Model) != ""
}

// ChatCompletionsURL resolves BaseURL (with or without /v1) to the chat completions endpoint.
func (c Config) ChatCompletionsURL() string {
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	switch {
	case base == "":
		return ""
	case strings.HasSuffix(base, "/chat/completions"):
		return base
	case strings.HasSuffix(base, "/v1"):
		return base + "/chat/completions"
	}
	return base + "/v1/chat/completions"
}

// Cache stores converted pages keyed by file SHA-256, a scope and the page index.
// Scope is "" for content the server hashed itself (uploaded images) and the room ID for PDF
// pages, whose images come from the browser and so must not be shared across rooms.
type Cache interface {
	GetPage(sha256, scope string, page int) (markdown string, ok bool)
	PutPage(sha256, scope string, page int, markdown string)
}

// PageLoader returns the image bytes and MIME type of page i (0-based). It is called lazily, so
// callers can stream pages from disk instead of holding a whole document in memory.
type PageLoader func(i int) (data []byte, mime string, err error)

// Converter turns page images into Markdown. It is safe for concurrent use; Concurrency bounds
// the number of in-flight batches across all callers.
type Converter struct {
	cfg   Config
	http  *http.Client
	cache Cache
	sem   chan struct{}
}

// NewConverter builds a Converter. cache may be nil.
func NewConverter(cfg Config, cache Cache) *Converter {
	if cfg.PagesPerCall <= 0 {
		cfg.PagesPerCall = DefaultPagesPerCall
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = DefaultConcurrency
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}
	if cfg.RetryBase <= 0 {
		cfg.RetryBase = defaultRetryBaseWait
	}
	return &Converter{
		cfg:   cfg,
		http:  &http.Client{},
		cache: cache,
		sem:   make(chan struct{}, cfg.Concurrency),
	}
}

// Config returns the effective configuration.
func (c *Converter) Config() Config { return c.cfg }

// ConvertPages converts pages 0..n-1 and returns their Markdown in order. Cached pages are not
// sent to the model. progress, when non-nil, is called with the number of finished pages after
// each batch (cache hits count immediately). If any page fails the whole call fails.
func (c *Converter) ConvertPages(ctx context.Context, sha256, scope string, n int, load PageLoader, progress func(done, total int)) ([]string, error) {
	if n <= 0 {
		return nil, errors.New("vision: no pages to convert")
	}
	out := make([]string, n)
	var todo []int
	done := 0
	for i := 0; i < n; i++ {
		if c.cache != nil && sha256 != "" {
			if md, ok := c.cache.GetPage(sha256, scope, i); ok {
				out[i] = md
				done++
				continue
			}
		}
		todo = append(todo, i)
	}

	var mu sync.Mutex
	report := func(delta int) {
		mu.Lock()
		done += delta
		d := done
		mu.Unlock()
		if progress != nil {
			progress(d, n)
		}
	}
	if done > 0 && progress != nil {
		progress(done, n)
	}

	var batches [][]int
	for len(todo) > 0 {
		k := c.cfg.PagesPerCall
		if k > len(todo) {
			k = len(todo)
		}
		batches = append(batches, todo[:k])
		todo = todo[k:]
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	var firstErr error
	var errOnce sync.Once
	for _, b := range batches {
		// Acquire before spawning: keeps dispatch in document order and bounds how many
		// batches of page images are held in memory at once.
		select {
		case c.sem <- struct{}{}:
		case <-ctx.Done():
			continue
		}
		if ctx.Err() != nil {
			<-c.sem
			break
		}
		wg.Add(1)
		go func(batch []int) {
			defer wg.Done()
			defer func() { <-c.sem }()
			res, err := c.convertBatch(ctx, batch, load)
			if err != nil {
				errOnce.Do(func() { firstErr = err; cancel() })
				return
			}
			for i, idx := range batch {
				out[idx] = res[i]
				if c.cache != nil && sha256 != "" {
					c.cache.PutPage(sha256, scope, idx, res[i])
				}
			}
			report(len(batch))
		}(b)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ConvertImage converts a single image to Markdown (page 0 of a one-page document).
func (c *Converter) ConvertImage(ctx context.Context, sha256, mime string, data []byte) (string, error) {
	res, err := c.ConvertPages(ctx, sha256, "", 1, func(int) ([]byte, string, error) { return data, mime, nil }, nil)
	if err != nil {
		return "", err
	}
	return res[0], nil
}

// convertBatch returns the Markdown for each page index in batch, in order.
func (c *Converter) convertBatch(ctx context.Context, batch []int, load PageLoader) ([]string, error) {
	if len(batch) == 1 {
		md, err := c.convertSingle(ctx, batch[0], load)
		if err != nil {
			return nil, err
		}
		return []string{md}, nil
	}

	images, err := loadImages(batch, load)
	if err != nil {
		return nil, err
	}
	reply, err := c.call(ctx, batch, images)
	if err == nil {
		if parts, ok := SplitPages(reply, labels(batch)); ok {
			return parts, nil
		}
		c.logf("vision: pages %v came back without usable page markers (%d bytes, markers found: %v); retrying one page per call",
			labels(batch), len(reply), markerNumbers(reply))
	} else if !isBadRequest(err) {
		return nil, err
	} else {
		c.logf("vision: pages %v rejected (%v); retrying one page per call", labels(batch), err)
	}

	// Markers missing/garbled (or the request was too big): one page per call.
	out := make([]string, len(batch))
	for i, idx := range batch {
		md, err := c.convertSingle(ctx, idx, load)
		if err != nil {
			return nil, err
		}
		out[i] = md
	}
	return out, nil
}

func (c *Converter) logf(format string, args ...any) {
	if c.cfg.Logf != nil {
		c.cfg.Logf(format, args...)
	}
}

func (c *Converter) convertSingle(ctx context.Context, idx int, load PageLoader) (string, error) {
	images, err := loadImages([]int{idx}, load)
	if err != nil {
		return "", err
	}
	reply, err := c.call(ctx, []int{idx}, images)
	if err != nil {
		return "", err
	}
	return CleanSinglePage(reply, idx+1), nil
}

type pageImage struct {
	data []byte
	mime string
}

func loadImages(batch []int, load PageLoader) ([]pageImage, error) {
	imgs := make([]pageImage, 0, len(batch))
	for _, idx := range batch {
		data, mime, err := load(idx)
		if err != nil {
			return nil, fmt.Errorf("vision: load page %d: %w", idx+1, err)
		}
		if mime == "" {
			mime = "image/png"
		}
		imgs = append(imgs, pageImage{data: data, mime: mime})
	}
	return imgs, nil
}

func labels(batch []int) []int {
	out := make([]int, len(batch))
	for i, idx := range batch {
		out[i] = idx + 1
	}
	return out
}

type statusError struct {
	code int
	body string
}

func (e *statusError) Error() string { return fmt.Sprintf("vision: HTTP %d: %s", e.code, e.body) }

func isBadRequest(err error) bool {
	var se *statusError
	return errors.As(err, &se) && (se.code == http.StatusBadRequest || se.code == http.StatusRequestEntityTooLarge)
}

type contentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *imageURL `json:"image_url,omitempty"`
}

type imageURL struct {
	URL string `json:"url"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type chatRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	Temperature float64       `json:"temperature"`
	MaxTokens   int           `json:"max_tokens"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// call sends one chat-completions request holding the given pages and returns the raw reply.
func (c *Converter) call(ctx context.Context, batch []int, images []pageImage) (string, error) {
	endpoint := c.cfg.ChatCompletionsURL()
	if endpoint == "" || strings.TrimSpace(c.cfg.Model) == "" {
		return "", errors.New("vision: endpoint and model must be configured")
	}

	var parts []contentPart
	multi := len(batch) > 1
	parts = append(parts, contentPart{Type: "text", Text: userPrompt(labels(batch), multi)})
	for i, idx := range batch {
		parts = append(parts, contentPart{Type: "text", Text: fmt.Sprintf("Page %d:", idx+1)})
		parts = append(parts, contentPart{
			Type:     "image_url",
			ImageURL: &imageURL{URL: "data:" + images[i].mime + ";base64," + base64.StdEncoding.EncodeToString(images[i].data)},
		})
	}
	maxTok := maxTokensPerPage * len(batch)
	if maxTok > maxTokensCap {
		maxTok = maxTokensCap
	}
	body, err := json.Marshal(chatRequest{
		Model: c.cfg.Model,
		Messages: []chatMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: parts},
		},
		Temperature: 0,
		MaxTokens:   maxTok,
	})
	if err != nil {
		return "", fmt.Errorf("vision: marshal request: %w", err)
	}

	var lastErr error
	for attempt := 0; attempt < maxHTTPAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		reply, err := c.doRequest(ctx, endpoint, body)
		if err == nil {
			return reply, nil
		}
		lastErr = err
		var se *statusError
		if errors.As(err, &se) && se.code != http.StatusTooManyRequests && se.code < 500 {
			return "", err // 4xx other than 429 will not improve by retrying
		}
		if attempt == maxHTTPAttempts-1 {
			break
		}
		timer := time.NewTimer(c.cfg.RetryBase << attempt)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}
	return "", fmt.Errorf("vision: failed after %d attempts: %w", maxHTTPAttempts, lastErr)
}

func (c *Converter) doRequest(ctx context.Context, endpoint string, body []byte) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if key := strings.TrimSpace(c.cfg.APIKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return "", fmt.Errorf("vision: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(raw))
		if len(msg) > 300 {
			msg = msg[:300] + "..."
		}
		return "", &statusError{code: resp.StatusCode, body: msg}
	}
	var parsed chatResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("vision: decode response: %w", err)
	}
	if parsed.Error != nil && parsed.Error.Message != "" {
		return "", fmt.Errorf("vision: api error: %s", parsed.Error.Message)
	}
	if len(parsed.Choices) == 0 {
		return "", errors.New("vision: response contained no choices")
	}
	return parsed.Choices[0].Message.Content, nil
}
