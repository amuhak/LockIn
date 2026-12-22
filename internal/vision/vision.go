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
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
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
	// DefaultPagesPerCall measured fastest (100 pages: 7.7 min at 5 per call, 15.6 min at 1).
	// Calls of 20+ pages drifted page labels and 100 overflowed a 262k context.
	DefaultPagesPerCall = 5
	// DefaultConcurrency suits a single local GPU.
	DefaultConcurrency = 1

	defaultTimeout       = 5 * time.Minute
	maxTokensPerPage     = 4096
	maxTokensCap         = 32768
	singlePageTokens     = 8192 // first budget for a one-page call; a truncated reply retries at maxTokensCap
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
	Effort       string                           // sent as reasoning_effort when set
	Timeout      time.Duration                    // per request; 0 means 5 minutes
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
	sink  usage.Sink // nil: usage is not recorded
}

// SetUsageSink makes the converter report every HTTP response (retries included) to sink, tagged
// from the request context (see usage.With). Call before the converter is used.
func (c *Converter) SetUsageSink(sink usage.Sink) { c.sink = sink }

func (c *Converter) recordUsage(ctx context.Context, u usage.Usage, ok bool) {
	if c.sink == nil {
		return
	}
	tag := usage.From(ctx)
	if tag.Purpose == "" {
		tag.Purpose = usage.PurposeVision
	}
	defer func() { _ = recover() }()
	c.sink.RecordUsage(usage.Record{
		Tag:              tag,
		Model:            c.cfg.Model,
		PromptTokens:     u.PromptTokens,
		CompletionTokens: u.CompletionTokens,
		OK:               ok,
	})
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

// cacheKey addresses one cached page transcript.
type cacheKey struct {
	sha, scope string
	page       int
}

// ConvertPages converts pages 0..n-1 and returns their Markdown in order, caching each page
// under (sha256, scope, page index). Cached pages are not sent to the model. progress, when
// non-nil, is called with the number of finished pages after each batch (cache hits count
// immediately). If any page fails the whole call fails.
func (c *Converter) ConvertPages(ctx context.Context, sha256 string, scope string, n int, load PageLoader, progress func(done, total int)) ([]string, error) {
	pages, err := c.ConvertPagesDetailed(ctx, sha256, scope, n, load, progress)
	return markdownOf(pages), err
}

// Page is one converted page. Flag is non-empty when the transcription still looked like a
// placeholder (empty, "$$...$$", "[...]", "content omitted") after one strict retry; such a page
// is returned as-is for the caller to mark, and never cached.
type Page struct {
	Markdown string
	Flag     string
}

func markdownOf(pages []Page) []string {
	if pages == nil {
		return nil
	}
	out := make([]string, len(pages))
	for i, p := range pages {
		out[i] = p.Markdown
	}
	return out
}

// ConvertPagesDetailed is ConvertPages that also reports which pages stayed placeholders.
func (c *Converter) ConvertPagesDetailed(ctx context.Context, sha256 string, scope string, n int, load PageLoader, progress func(done, total int)) ([]Page, error) {
	return c.convertPages(ctx, n, load, progress, func(i int) (cacheKey, bool) {
		return cacheKey{sha256, scope, i}, sha256 != ""
	})
}

// ConvertPagesByContent is ConvertPages for page images that came from an untrusted client: each
// page is cached under the SHA-256 of its own image bytes, scoped to scope, so a transcript can
// only ever be reused for an identical image.
func (c *Converter) ConvertPagesByContent(ctx context.Context, scope string, n int, load PageLoader, progress func(done, total int)) ([]string, error) {
	pages, err := c.ConvertPagesByContentDetailed(ctx, scope, n, load, progress)
	return markdownOf(pages), err
}

// ConvertPagesByContentDetailed is ConvertPagesByContent that also reports flagged pages.
func (c *Converter) ConvertPagesByContentDetailed(ctx context.Context, scope string, n int, load PageLoader, progress func(done, total int)) ([]Page, error) {
	return c.convertPages(ctx, n, load, progress, func(i int) (cacheKey, bool) {
		data, _, err := load(i)
		if err != nil {
			return cacheKey{}, false
		}
		sum := sha256.Sum256(data)
		return cacheKey{hex.EncodeToString(sum[:]), scope, 0}, true
	})
}

// WithCache returns a Converter sharing this one's HTTP client and concurrency limit but using
// cache (nil disables caching).
func (c *Converter) WithCache(cache Cache) *Converter {
	cp := *c
	cp.cache = cache
	return &cp
}

func (c *Converter) convertPages(ctx context.Context, n int, load PageLoader, progress func(done, total int), keyOf func(int) (cacheKey, bool)) ([]Page, error) {
	if n <= 0 {
		return nil, errors.New("vision: no pages to convert")
	}
	out := make([]Page, n)
	keys := make([]cacheKey, n)
	cacheable := make([]bool, n)
	var todo []int
	done := 0
	for i := 0; i < n; i++ {
		if c.cache != nil {
			keys[i], cacheable[i] = keyOf(i)
		}
		if cacheable[i] {
			// A cached placeholder (stored before bad results were kept out of the cache) is a miss.
			if md, ok := c.cache.GetPage(keys[i].sha, keys[i].scope, keys[i].page); ok {
				if bad, _ := LooksPlaceholder(md); !bad {
					out[i] = Page{Markdown: md}
					done++
					continue
				}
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
				if cacheable[idx] && res[i].Flag == "" {
					c.cache.PutPage(keys[idx].sha, keys[idx].scope, keys[idx].page, res[i].Markdown)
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
	p, err := c.ConvertImageDetailed(ctx, sha256, mime, data)
	return p.Markdown, err
}

// ConvertImageDetailed is ConvertImage that also reports a placeholder result.
func (c *Converter) ConvertImageDetailed(ctx context.Context, sha256, mime string, data []byte) (Page, error) {
	res, err := c.ConvertPagesDetailed(ctx, sha256, "", 1, func(int) ([]byte, string, error) { return data, mime, nil }, nil)
	if err != nil {
		return Page{}, err
	}
	return res[0], nil
}

// convertBatch returns the Markdown for each page index in batch, in order.
func (c *Converter) convertBatch(ctx context.Context, batch []int, load PageLoader) ([]Page, error) {
	if len(batch) == 1 {
		p, err := c.convertSingle(ctx, batch[0], load)
		if err != nil {
			return nil, err
		}
		return []Page{p}, nil
	}

	images, err := loadImages(batch, load)
	if err != nil {
		return nil, err
	}
	reply, truncated, err := c.call(ctx, batch, images, min(maxTokensPerPage*len(batch), maxTokensCap), false)
	if err == nil && truncated {
		c.logf("vision: pages %v hit the output token limit; retrying one page per call", labels(batch))
	} else if err == nil {
		if parts, ok := SplitPages(reply, labels(batch)); ok {
			// A page that came back as a placeholder is redone alone, with a strict prompt.
			out := make([]Page, len(parts))
			for i, md := range parts {
				p, err := c.refine(ctx, batch[i], images[i:i+1], md)
				if err != nil {
					return nil, err
				}
				out[i] = p
			}
			return out, nil
		}
		c.logf("vision: pages %v came back without usable page markers (%d bytes, markers found: %v); retrying one page per call",
			labels(batch), len(reply), markerNumbers(reply))
	} else if !isBadRequest(err) {
		return nil, err
	} else {
		c.logf("vision: pages %v rejected (%v); retrying one page per call", labels(batch), err)
	}

	// Markers missing/garbled (or the request was too big): one page per call.
	out := make([]Page, len(batch))
	for i, idx := range batch {
		p, err := c.convertSingle(ctx, idx, load)
		if err != nil {
			return nil, err
		}
		out[i] = p
	}
	return out, nil
}

func (c *Converter) logf(format string, args ...any) {
	if c.cfg.Logf != nil {
		c.cfg.Logf(format, args...)
	}
}

func (c *Converter) convertSingle(ctx context.Context, idx int, load PageLoader) (Page, error) {
	images, err := loadImages([]int{idx}, load)
	if err != nil {
		return Page{}, err
	}
	md, err := c.singleReply(ctx, idx, images, false)
	if err != nil {
		return Page{}, err
	}
	return c.refine(ctx, idx, images, md)
}

// singleReply transcribes one page. A reply cut off at max_tokens is never accepted as the page:
// retry once with the largest budget, then give up rather than store half a page as the whole.
func (c *Converter) singleReply(ctx context.Context, idx int, images []pageImage, strict bool) (string, error) {
	for _, budget := range []int{singlePageTokens, maxTokensCap} {
		reply, truncated, err := c.call(ctx, []int{idx}, images, budget, strict)
		if err != nil {
			return "", err
		}
		if !truncated {
			return CleanSinglePage(reply, idx+1), nil
		}
		c.logf("vision: page %d hit the %d token output limit", idx+1, budget)
	}
	return "", fmt.Errorf("vision: page %d reply was truncated at %d tokens", idx+1, maxTokensCap)
}

// refine accepts a page's Markdown, or, when it looks like a placeholder, asks once more on its
// own with a strict prompt. A page that is still bad is returned flagged (the longer of the two
// replies); a failed retry (other than cancellation) keeps the first reply, flagged.
func (c *Converter) refine(ctx context.Context, idx int, images []pageImage, md string) (Page, error) {
	bad, why := LooksPlaceholder(md)
	if !bad {
		return Page{Markdown: md}, nil
	}
	c.logf("vision: page %d looks like a placeholder (%s); retrying with a strict prompt", idx+1, why)
	retry, err := c.singleReply(ctx, idx, images, true)
	if err != nil {
		if ctx.Err() != nil {
			return Page{}, err
		}
		c.logf("vision: strict retry of page %d failed: %v", idx+1, err)
		return Page{Markdown: md, Flag: why}, nil
	}
	bad2, why2 := LooksPlaceholder(retry)
	if !bad2 {
		return Page{Markdown: retry}, nil
	}
	c.logf("vision: page %d is still a placeholder after the strict retry (%s)", idx+1, why2)
	if len(retry) > len(md) {
		md = retry
	}
	return Page{Markdown: md, Flag: why2}, nil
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

	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

type chatResponse struct {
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

// call sends one chat-completions request holding the given pages and returns the raw reply.
func (c *Converter) call(ctx context.Context, batch []int, images []pageImage, maxTok int, strict bool) (string, bool, error) {
	endpoint := c.cfg.ChatCompletionsURL()
	if endpoint == "" || strings.TrimSpace(c.cfg.Model) == "" {
		return "", false, errors.New("vision: endpoint and model must be configured")
	}

	var parts []contentPart
	multi := len(batch) > 1
	prompt := userPrompt(labels(batch), multi)
	if strict {
		prompt += strictSuffix
	}
	parts = append(parts, contentPart{Type: "text", Text: prompt})
	for i, idx := range batch {
		parts = append(parts, contentPart{Type: "text", Text: fmt.Sprintf("Page %d:", idx+1)})
		parts = append(parts, contentPart{
			Type:     "image_url",
			ImageURL: &imageURL{URL: "data:" + images[i].mime + ";base64," + base64.StdEncoding.EncodeToString(images[i].data)},
		})
	}
	body, err := json.Marshal(chatRequest{
		Model: c.cfg.Model,
		Messages: []chatMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: parts},
		},
		Temperature: 0,
		MaxTokens:   maxTok,

		ReasoningEffort: c.cfg.Effort,
	})
	if err != nil {
		return "", false, fmt.Errorf("vision: marshal request: %w", err)
	}

	var lastErr error
	for attempt := 0; attempt < maxHTTPAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		reply, truncated, err := c.doRequest(ctx, endpoint, body)
		if err == nil {
			return reply, truncated, nil
		}
		lastErr = err
		var se *statusError
		if errors.As(err, &se) && se.code != http.StatusTooManyRequests && se.code < 500 {
			return "", false, err // 4xx other than 429 will not improve by retrying
		}
		if attempt == maxHTTPAttempts-1 {
			break
		}
		timer := time.NewTimer(c.cfg.RetryBase << attempt)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", false, ctx.Err()
		case <-timer.C:
		}
	}
	return "", false, fmt.Errorf("vision: failed after %d attempts: %w", maxHTTPAttempts, lastErr)
}

func (c *Converter) doRequest(ctx context.Context, endpoint string, body []byte) (string, bool, error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Content-Type", "application/json")
	if key := strings.TrimSpace(c.cfg.APIKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return "", false, fmt.Errorf("vision: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		c.recordUsage(ctx, usage.Usage{}, false)
		msg := strings.TrimSpace(string(raw))
		if len(msg) > 300 {
			msg = msg[:300] + "..."
		}
		return "", false, &statusError{code: resp.StatusCode, body: msg}
	}
	var parsed chatResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		c.recordUsage(ctx, usage.Usage{}, false)
		return "", false, fmt.Errorf("vision: decode response: %w", err)
	}
	used := usage.Parse(parsed.Usage)
	if parsed.Error != nil && parsed.Error.Message != "" {
		c.recordUsage(ctx, used, false)
		return "", false, fmt.Errorf("vision: api error: %s", parsed.Error.Message)
	}
	if len(parsed.Choices) == 0 {
		c.recordUsage(ctx, used, false)
		return "", false, errors.New("vision: response contained no choices")
	}
	c.recordUsage(ctx, used, true)
	return parsed.Choices[0].Message.Content, parsed.Choices[0].FinishReason == "length", nil
}
