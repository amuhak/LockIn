package vision

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type memCache struct {
	mu sync.Mutex
	m  map[string]string
}

func (c *memCache) key(sha, scope string, p int) string {
	return fmt.Sprintf("%s|%s|%d", sha, scope, p)
}
func (c *memCache) GetPage(sha, scope string, p int) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[c.key(sha, scope, p)]
	return v, ok
}
func (c *memCache) PutPage(sha, scope string, p int, md string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]string{}
	}
	c.m[c.key(sha, scope, p)] = md
}

// fakeVision answers chat completions. Each page image's bytes are "img-<n>" (n = 1-based page).
type fakeVision struct {
	mu       sync.Mutex
	calls    [][]int // page numbers per request
	maxInfl  int
	infl     int
	reply    func(pages []int, call int) string // nil = well-formed marker reply
	status   func(call int) int                 // nil = 200
	lastBody map[string]any
	finish   func(pages []int, maxTokens int) string // finish_reason; nil = "stop"
	maxToks  []int
	strictAt map[int]bool // call numbers whose prompt carried the strict "never abbreviate" instruction
}

func (f *fakeVision) wasStrict(call int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.strictAt[call]
}

func (f *fakeVision) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		var raw map[string]any
		body := make([]byte, 0)
		buf := make([]byte, 4096)
		for {
			n, err := r.Body.Read(buf)
			body = append(body, buf[:n]...)
			if err != nil {
				break
			}
		}
		_ = json.Unmarshal(body, &req)
		_ = json.Unmarshal(body, &raw)
		var pages []int
		strict := false
		for _, m := range req.Messages {
			parts, ok := m.Content.([]any)
			if !ok {
				continue
			}
			for _, p := range parts {
				pm := p.(map[string]any)
				if pm["type"] == "text" {
					if txt, _ := pm["text"].(string); strings.Contains(txt, "never output a placeholder") {
						strict = true
					}
				}
				if pm["type"] != "image_url" {
					continue
				}
				u := pm["image_url"].(map[string]any)["url"].(string)
				i := strings.Index(u, "base64,")
				dec, _ := base64.StdEncoding.DecodeString(u[i+len("base64,"):])
				var n int
				fmt.Sscanf(string(dec), "img-%d", &n)
				pages = append(pages, n)
			}
		}
		f.mu.Lock()
		f.calls = append(f.calls, pages)
		call := len(f.calls)
		if strict {
			if f.strictAt == nil {
				f.strictAt = map[int]bool{}
			}
			f.strictAt[call] = true
		}
		f.infl++
		if f.infl > f.maxInfl {
			f.maxInfl = f.infl
		}
		f.lastBody = raw
		mt, _ := raw["max_tokens"].(float64)
		f.maxToks = append(f.maxToks, int(mt))
		f.mu.Unlock()
		defer func() { f.mu.Lock(); f.infl--; f.mu.Unlock() }()
		time.Sleep(5 * time.Millisecond)

		if f.status != nil {
			if code := f.status(call); code != 200 {
				http.Error(w, "boom", code)
				return
			}
		}
		var content string
		if f.reply != nil {
			content = f.reply(pages, call)
		} else {
			content = wellFormed(pages)
		}
		reason := "stop"
		if f.finish != nil {
			reason = f.finish(pages, int(mt))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": content}, "finish_reason": reason}},
		})
	})
}

func pageText(n int) string {
	return fmt.Sprintf("# Page %d heading\n\nBody of page %d with $x^2$.", n, n)
}

func wellFormed(pages []int) string {
	if len(pages) == 1 {
		return pageText(pages[0])
	}
	var b strings.Builder
	for _, n := range pages {
		fmt.Fprintf(&b, "<<<PAGE %d>>>\n%s\n\n", n, pageText(n))
	}
	return b.String()
}

func loader(i int) ([]byte, string, error) {
	return []byte(fmt.Sprintf("img-%d", i+1)), "image/png", nil
}

func newConv(t *testing.T, f *fakeVision, ppc, conc int, cache Cache) *Converter {
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	return NewConverter(Config{BaseURL: srv.URL, Model: "fake-vl", PagesPerCall: ppc, Concurrency: conc, RetryBase: time.Millisecond}, cache)
}

func TestConvertPagesBatchesAndSplitsMarkers(t *testing.T) {
	f := &fakeVision{}
	c := newConv(t, f, 5, 1, nil)
	var prog []int
	out, err := c.ConvertPages(context.Background(), "sha", "", 12, loader, func(d, n int) { prog = append(prog, d) })
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 12 {
		t.Fatalf("got %d pages", len(out))
	}
	for i, md := range out {
		if md != pageText(i+1) {
			t.Errorf("page %d = %q", i+1, md)
		}
	}
	want := [][]int{{1, 2, 3, 4, 5}, {6, 7, 8, 9, 10}, {11, 12}}
	if !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls = %v, want %v", f.calls, want)
	}
	if len(prog) != 3 || prog[len(prog)-1] != 12 {
		t.Errorf("progress = %v", prog)
	}
	// Request shape: image_url data URIs, temperature 0, system prompt carries the rules.
	msgs := f.lastBody["messages"].([]any)
	sys := msgs[0].(map[string]any)["content"].(string)
	for _, must := range []string{"pipe tables", `\$`, "$$...$$", "*Figure:"} {
		if !strings.Contains(sys, must) {
			t.Errorf("system prompt missing %q", must)
		}
	}
	if f.lastBody["temperature"].(float64) != 0 || f.lastBody["model"] != "fake-vl" {
		t.Errorf("unexpected body: %v", f.lastBody)
	}
}

func TestConvertPagesRetriesBadMarkersOnePerCall(t *testing.T) {
	f := &fakeVision{
		reply: func(pages []int, call int) string {
			if len(pages) > 1 && pages[0] == 6 {
				// Garbled: page 8's marker is missing.
				return "<<<PAGE 6>>>\nsix\n<<<PAGE 7>>>\nseven\nnine\n<<<PAGE 9>>>\nx\n<<<PAGE 10>>>\ny"
			}
			return wellFormed(pages)
		},
	}
	c := newConv(t, f, 5, 1, nil)
	out, err := c.ConvertPages(context.Background(), "", "", 10, loader, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, md := range out {
		if md != pageText(i+1) {
			t.Errorf("page %d = %q", i+1, md)
		}
	}
	// First batch fine; second batch retried as five single-page calls.
	want := [][]int{{1, 2, 3, 4, 5}, {6, 7, 8, 9, 10}, {6}, {7}, {8}, {9}, {10}}
	if !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls = %v, want %v", f.calls, want)
	}
}

func TestConvertPagesCacheHit(t *testing.T) {
	f := &fakeVision{}
	cache := &memCache{}
	c := newConv(t, f, 5, 1, cache)
	if _, err := c.ConvertPages(context.Background(), "abc", "room1", 6, loader, nil); err != nil {
		t.Fatal(err)
	}
	n := len(f.calls)
	var last int
	out, err := c.ConvertPages(context.Background(), "abc", "room1", 6, loader, func(d, _ int) { last = d })
	if err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != n {
		t.Errorf("cache hit still called the model: %d -> %d calls", n, len(f.calls))
	}
	if out[2] != pageText(3) || last != 6 {
		t.Errorf("cached output wrong: %q progress=%d", out[2], last)
	}
	// A different scope is a miss.
	if _, err := c.ConvertPages(context.Background(), "abc", "room2", 1, loader, nil); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != n+1 {
		t.Errorf("other scope should miss the cache")
	}
	// Partial cache: only the missing pages are sent.
	cache.m = map[string]string{cache.key("part", "", 0): "cached zero", cache.key("part", "", 1): "cached one"}
	f.calls = nil
	out, err = c.ConvertPages(context.Background(), "part", "", 4, loader, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.calls, [][]int{{3, 4}}) || out[0] != "cached zero" || out[3] != pageText(4) {
		t.Errorf("partial cache: calls=%v out=%q", f.calls, out)
	}
}

func TestConvertImageSingleCallNoMarkers(t *testing.T) {
	f := &fakeVision{reply: func(p []int, _ int) string { return "```markdown\n# Title\n\n$$a=b$$\n```" }}
	c := newConv(t, f, 5, 1, nil)
	md, err := c.ConvertImage(context.Background(), "", "image/jpeg", []byte("img-1"))
	if err != nil {
		t.Fatal(err)
	}
	if md != "# Title\n\n$$a=b$$" {
		t.Errorf("md = %q", md)
	}
}

func TestConvertPagesRetriesTransientHTTPErrors(t *testing.T) {
	f := &fakeVision{status: func(call int) int {
		if call <= 2 {
			return 503
		}
		return 200
	}}
	c := newConv(t, f, 5, 1, nil)
	out, err := c.ConvertPages(context.Background(), "", "", 2, loader, nil)
	if err != nil || out[1] != pageText(2) {
		t.Fatalf("err=%v out=%q", err, out)
	}
	if len(f.calls) != 3 {
		t.Errorf("calls = %d, want 3", len(f.calls))
	}

	// A hard failure surfaces.
	f2 := &fakeVision{status: func(int) int { return 401 }}
	c2 := newConv(t, f2, 5, 1, nil)
	if _, err := c2.ConvertPages(context.Background(), "", "", 1, loader, nil); err == nil || len(f2.calls) != 1 {
		t.Fatalf("expected a single failed call, got err=%v calls=%d", err, len(f2.calls))
	}
}

func TestConvertPagesBadRequestFallsBackToSingles(t *testing.T) {
	f := &fakeVision{status: func(int) int { return 200 }}
	f.status = func(call int) int {
		if call == 1 {
			return 400 // e.g. the 5-page request overflowed the context window
		}
		return 200
	}
	c := newConv(t, f, 5, 1, nil)
	out, err := c.ConvertPages(context.Background(), "", "", 3, loader, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out[2] != pageText(3) || len(f.calls) != 4 {
		t.Errorf("out=%q calls=%v", out, f.calls)
	}
}

func TestConcurrencyBound(t *testing.T) {
	f := &fakeVision{}
	c := newConv(t, f, 1, 2, nil)
	if _, err := c.ConvertPages(context.Background(), "", "", 8, loader, nil); err != nil {
		t.Fatal(err)
	}
	if f.maxInfl > 2 || f.maxInfl < 2 {
		t.Errorf("max in flight = %d, want 2", f.maxInfl)
	}
}

func TestSplitPagesVariants(t *testing.T) {
	cases := []struct {
		name  string
		reply string
		want  []int
		ok    bool
		out   []string
	}{
		{"plain", "<<<PAGE 1>>>\na\n<<<PAGE 2>>>\nb", []int{1, 2}, true, []string{"a", "b"}},
		{"decorated", "Here you go:\n**<<<PAGE 1>>>**\na\n\n## Page 2\nb", []int{1, 2}, true, []string{"a", "b"}},
		{"crlf", "<<<PAGE 3>>>\r\na\r\n<<<PAGE 4>>>\r\nb\r\n", []int{3, 4}, true, []string{"a", "b"}},
		{"blank page", "<<<PAGE 1>>>\n<<<PAGE 2>>>\nb", []int{1, 2}, true, []string{"", "b"}},
		{"missing", "<<<PAGE 1>>>\na", []int{1, 2}, false, nil},
		{"drifted", "<<<PAGE 2>>>\na\n<<<PAGE 3>>>\nb", []int{1, 2}, false, nil},
		{"duplicate", "<<<PAGE 1>>>\na\n<<<PAGE 1>>>\nb", []int{1, 2}, false, nil},
		{"out of order", "<<<PAGE 2>>>\na\n<<<PAGE 1>>>\nb", []int{1, 2}, false, nil},
		{"extra", "<<<PAGE 1>>>\na\n<<<PAGE 2>>>\nb\n<<<PAGE 3>>>\nc", []int{1, 2}, false, nil},
		{"no markers", "just text", []int{1, 2}, false, nil},
		{"marker inside fence is code", "<<<PAGE 1>>>\n```\n<<<PAGE 9>>>\n```\n<<<PAGE 2>>>\nb", []int{1, 2}, true, []string{"```\n<<<PAGE 9>>>\n```", "b"}},
		{"think block", "<think>hmm\n<<<PAGE 7>>></think>\n<<<PAGE 1>>>\na\n<<<PAGE 2>>>\nb", []int{1, 2}, true, []string{"a", "b"}},
	}
	for _, tc := range cases {
		got, ok := SplitPages(tc.reply, tc.want)
		if ok != tc.ok || (ok && !reflect.DeepEqual(got, tc.out)) {
			t.Errorf("%s: got %q ok=%v, want %q ok=%v", tc.name, got, ok, tc.out, tc.ok)
		}
	}
}

func TestConfigURL(t *testing.T) {
	for in, want := range map[string]string{
		"http://h:8001":                "http://h:8001/v1/chat/completions",
		"http://h:8001/v1":             "http://h:8001/v1/chat/completions",
		"http://h:8001/v1/":            "http://h:8001/v1/chat/completions",
		"http://h/v1/chat/completions": "http://h/v1/chat/completions",
		"":                             "",
	} {
		if got := (Config{BaseURL: in}).ChatCompletionsURL(); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
	if (Config{BaseURL: "http://x"}).Enabled() || !(Config{BaseURL: "http://x", Model: "m"}).Enabled() {
		t.Error("Enabled() wrong")
	}
}

func TestTruncatedReplyIsNeverStoredAsComplete(t *testing.T) {
	// A multi-page reply cut off at max_tokens still has valid-looking markers for the pages it
	// reached; it must be retried page by page with a bigger budget, not accepted.
	f := &fakeVision{finish: func(pages []int, maxTokens int) string {
		if len(pages) > 1 {
			return "length"
		}
		return "stop"
	}}
	cache := &memCache{}
	c := newConv(t, f, 3, 1, cache)
	out, err := c.ConvertPages(context.Background(), "sha", "", 3, loader, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out[2] != pageText(3) || fmt.Sprint(f.calls) != "[[1 2 3] [1] [2] [3]]" {
		t.Errorf("calls=%v out=%q", f.calls, out)
	}
	if f.maxToks[1] <= f.maxToks[0]/3 {
		t.Errorf("single-page retry should have its own budget: %v", f.maxToks)
	}

	// A single page truncated even at the largest budget fails and is not cached.
	f2 := &fakeVision{finish: func([]int, int) string { return "length" }}
	cache2 := &memCache{}
	c2 := newConv(t, f2, 5, 1, cache2)
	if _, err := c2.ConvertPages(context.Background(), "sha", "", 1, loader, nil); err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("err = %v, want a truncation error", err)
	}
	if len(cache2.m) != 0 {
		t.Errorf("truncated page was cached: %v", cache2.m)
	}
	if len(f2.maxToks) != 2 || f2.maxToks[1] != maxTokensCap {
		t.Errorf("budgets tried = %v, want escalation to %d", f2.maxToks, maxTokensCap)
	}
	// Truncated once, complete at the larger budget: accepted.
	f3 := &fakeVision{finish: func(_ []int, mt int) string {
		if mt < maxTokensCap {
			return "length"
		}
		return "stop"
	}}
	c3 := newConv(t, f3, 5, 1, nil)
	if out, err := c3.ConvertPages(context.Background(), "", "", 1, loader, nil); err != nil || out[0] != pageText(1) {
		t.Fatalf("out=%q err=%v", out, err)
	}
}

func TestCleanSinglePageOnlyStripsExactMarker(t *testing.T) {
	if got := CleanSinglePage("# Page 7\n\nbody", 7); got != "# Page 7\n\nbody" {
		t.Errorf("real heading dropped: %q", got)
	}
	if got := CleanSinglePage("Page 3\nbody", 3); got != "Page 3\nbody" {
		t.Errorf("plain text dropped: %q", got)
	}
	if got := CleanSinglePage("<<<PAGE 7>>>\nbody", 7); got != "body" {
		t.Errorf("exact marker kept: %q", got)
	}
}

func TestConvertPagesByContentKeysOnImageBytes(t *testing.T) {
	f := &fakeVision{}
	cache := &memCache{}
	c := newConv(t, f, 5, 1, cache)
	if _, err := c.ConvertPagesByContent(context.Background(), "room1", 3, loader, nil); err != nil {
		t.Fatal(err)
	}
	n := len(f.calls)
	// Same images again (a different PDF, same room): cache hit, whatever the document or index.
	shifted := func(i int) ([]byte, string, error) { return loader(2 - i) }
	out, err := c.ConvertPagesByContent(context.Background(), "room1", 3, shifted, nil)
	if err != nil || len(f.calls) != n || out[0] != pageText(3) {
		t.Errorf("content-keyed cache miss: calls %d -> %d out=%q err=%v", n, len(f.calls), out, err)
	}
	// Another room never sees them; nor does a different image.
	if _, err := c.ConvertPagesByContent(context.Background(), "room2", 1, loader, nil); err != nil || len(f.calls) != n+1 {
		t.Errorf("other room should miss the cache")
	}
}

func TestLooksPlaceholder(t *testing.T) {
	bad := map[string]string{
		"literal dots display":  "# Matrix\n\n$$...$$",
		"ldots display":         "$$\n\\ldots\n$$",
		"unicode ellipsis":      "Result: $$\u2026$$",
		"inline matrix of dots": "so $\\begin{bmatrix}\\ldots & \\ldots\\end{bmatrix}$ holds",
		"matrix of dots":        "$$\\begin{pmatrix} \\ldots & \\ldots \\\\ \\vdots & \\ddots \\end{pmatrix}$$",
		"lone bracket dots":     "Row one\n[...]\nRow three",
		"lone unicode dots":     "[\u2026]",
		"content omitted":       "Content omitted for brevity",
		"omitted note":          "(content omitted)",
		"rest omitted":          "Text.\nRest of the page omitted",
	}
	for name, md := range bad {
		if ok, why := LooksPlaceholder(md); !ok || why == "" {
			t.Errorf("%s: %q not flagged (%v %q)", name, md, ok, why)
		}
	}
	good := map[string]string{
		"page":               pageText(1),
		"real matrix":        "$$\\begin{pmatrix} 1 & \\cdots & n \\\\ \\vdots & \\ddots & \\vdots \\end{pmatrix}$$",
		"inline range":       "for $1, \\ldots, n$ we have",
		"escaped dollars":    "It costs \\$5 and \\$10 in total.",
		"bare dollars":       "It costs $5 and $10 in total.",
		"proof omitted":      "The details are omitted in the proof; see Lemma 2.",
		"figure only":        "# Title\n\n*Figure: a graph of y = x^2*",
		"code ellipsis":      "```py\nx = [1, ..., n]\n```",
		"text with ellipsis": "Wait... what?",
		"inline ldots":       "Let $x_1$, $x_2$, $\\ldots$, $x_n$ be reals.",
		"inline cdots+ldots": "$\\cdots$ and $\\ldots$ are different",
		"table cell cdots":   "| a | b |\n|---|---|\n| $\\cdots$ | 1 |",
		"inline dots":        "so $...$ holds",
		"empty page":         "",
		"whitespace page":    " \n\t ",
		"symbols only":       "---\n***",
		"lone vdots":         "First line\n\n$\\vdots$\n\nLast line",
		"minus and equals":   "Total production $-$ Total internal usage $=$ Total external demand",
		"vdots matrix":       "$$\\begin{pmatrix} a \\\\ \\vdots \\\\ z \\end{pmatrix}$$",
		"empty parens":       "A page about $(\\ )$ ordering",
	}
	for name, md := range good {
		if ok, why := LooksPlaceholder(md); ok {
			t.Errorf("%s: %q flagged as %q", name, md, why)
		}
	}
}

func TestPlaceholderIsRetriedOnceWithStrictPrompt(t *testing.T) {
	f := &fakeVision{}
	f.reply = func(pages []int, call int) string {
		if f.wasStrict(call) {
			return "# Matrix\n\n$$\\begin{pmatrix}1&2\\\\3&4\\end{pmatrix}$$"
		}
		return "# Matrix\n\n$$...$$"
	}
	cache := &memCache{}
	c := newConv(t, f, 5, 1, cache)
	p, err := c.ConvertImageDetailed(context.Background(), "sha", "image/png", []byte("img-1"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Flag != "" || !strings.Contains(p.Markdown, "pmatrix") {
		t.Fatalf("page = %+v, want the strict retry's transcription, unflagged", p)
	}
	if len(f.calls) != 2 || f.wasStrict(1) || !f.wasStrict(2) {
		t.Errorf("calls = %v strict = %v, want one plain call then one strict call", f.calls, f.strictAt)
	}
	if got, ok := cache.GetPage("sha", "", 0); !ok || !strings.Contains(got, "pmatrix") {
		t.Errorf("good retry result not cached: %q %v", got, ok)
	}
}

func TestPlaceholderAfterRetryIsFlaggedAndNeverCached(t *testing.T) {
	f := &fakeVision{reply: func([]int, int) string { return "# M\n\n$$\\ldots$$" }}
	cache := &memCache{}
	c := newConv(t, f, 5, 1, cache)
	p, err := c.ConvertImageDetailed(context.Background(), "sha", "image/png", []byte("img-1"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Flag == "" || !strings.Contains(p.Markdown, "# M") {
		t.Fatalf("page = %+v, want the text kept and flagged", p)
	}
	if len(f.calls) != 2 {
		t.Errorf("model called %d times, want exactly one retry (2 calls)", len(f.calls))
	}
	if len(cache.m) != 0 {
		t.Errorf("flagged page was cached: %v", cache.m)
	}
	// The plain API still returns the text.
	if md, err := c.ConvertImage(context.Background(), "sha", "image/png", []byte("img-1")); err != nil || md == "" {
		t.Errorf("ConvertImage = %q, %v", md, err)
	}
}

// A blank page or a logo slide legitimately transcribes to nothing: accepted, not retried.
func TestEmptyReplyIsAcceptedWithoutRetry(t *testing.T) {
	f := &fakeVision{reply: func([]int, int) string { return "  " }}
	c := newConv(t, f, 5, 1, nil)
	p, err := c.ConvertImageDetailed(context.Background(), "", "image/png", []byte("img-1"))
	if err != nil || p.Markdown != "" || p.Flag != "" || len(f.calls) != 1 {
		t.Fatalf("p=%+v err=%v calls=%d, want one call and no flag", p, err, len(f.calls))
	}
}

// Only the bad page of a batch is redone, alone; the others are kept and cached.
func TestPlaceholderPageInBatchRetriedAlone(t *testing.T) {
	f := &fakeVision{}
	f.reply = func(pages []int, call int) string {
		if len(pages) > 1 {
			return "<<<PAGE 1>>>\n" + pageText(1) + "\n<<<PAGE 2>>>\n$$...$$\n<<<PAGE 3>>>\n" + pageText(3)
		}
		return pageText(pages[0])
	}
	cache := &memCache{}
	c := newConv(t, f, 3, 1, cache)
	out, err := c.ConvertPagesDetailed(context.Background(), "sha", "", 3, loader, nil)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(f.calls) != "[[1 2 3] [2]]" || !f.wasStrict(2) {
		t.Errorf("calls = %v, want the batch then page 2 alone with the strict prompt", f.calls)
	}
	for i, p := range out {
		if p.Flag != "" || p.Markdown != pageText(i+1) {
			t.Errorf("page %d = %+v", i+1, p)
		}
	}
	if len(cache.m) != 3 {
		t.Errorf("cache = %v, want all three pages", cache.m)
	}
}

func TestCachedPlaceholderIsNotTrusted(t *testing.T) {
	f := &fakeVision{}
	cache := &memCache{}
	cache.PutPage("sha", "", 0, "$$...$$")
	c := newConv(t, f, 5, 1, cache)
	out, err := c.ConvertPages(context.Background(), "sha", "", 1, loader, nil)
	if err != nil || out[0] != pageText(1) || len(f.calls) != 1 {
		t.Fatalf("out=%q err=%v calls=%v", out, err, f.calls)
	}
	if got, _ := cache.GetPage("sha", "", 0); got != pageText(1) {
		t.Errorf("cache not repaired: %q", got)
	}
}
