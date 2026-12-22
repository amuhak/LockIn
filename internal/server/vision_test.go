package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/auth"
	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/library"
	"github.com/amuhak/lockin/internal/room"
	"github.com/amuhak/lockin/internal/vision"
)

// pngEnd is the tail of every PNG; test pages carry their label after it, where decoders ignore it.
const pngEnd = "IEND\xaeB`\x82"

var (
	testPNGOnce sync.Once
	testPNGData []byte
)

// pngLabel returns a real, decodable PNG with label appended after the IEND chunk.
func pngLabel(label string) []byte {
	testPNGOnce.Do(func() {
		img := image.NewRGBA(image.Rect(0, 0, 32, 32))
		for i := range img.Pix {
			img.Pix[i] = byte(i*7 + i/13)
		}
		var buf bytes.Buffer
		_ = png.Encode(&buf, img)
		testPNGData = buf.Bytes()
	})
	return append(append([]byte(nil), testPNGData...), label...)
}

// fakeVL is a fake OpenAI-compatible vision server. Each image is a real PNG with its label after IEND; the
// reply for a label is "# Heading <label>\n\nContent of <label> with $x^2$."
type fakeVL struct {
	mu      sync.Mutex
	calls   [][]string // image labels per request
	fail    bool       // answer every request with HTTP 500
	garble  bool       // multi-page replies come back without markers
	srv     *httptest.Server
	lastReq map[string]any

	truncate bool                         // finish_reason "length" on every reply
	override func(labels []string) string // when set, the reply content for single-image requests
	hold     chan struct{}                // when set, requests wait here (or for the client to give up)
	entered  chan struct{}                // receives one value per request that reaches the handler
	gaveUp   chan struct{}                // receives one value per request whose client disconnected while held
	usage    map[string]any               // when set, the "usage" object of every successful reply
}

func newFakeVL(t *testing.T) *fakeVL {
	f := &fakeVL{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		var labels []string
		var nums []string
		for _, m := range req["messages"].([]any) {
			parts, ok := m.(map[string]any)["content"].([]any)
			if !ok {
				continue
			}
			for _, p := range parts {
				pm := p.(map[string]any)
				if pm["type"] == "text" {
					if mm := regexp.MustCompile(`^Page (\d+):$`).FindStringSubmatch(pm["text"].(string)); mm != nil {
						nums = append(nums, mm[1])
					}
				}
				if pm["type"] == "image_url" {
					u := pm["image_url"].(map[string]any)["url"].(string)
					dec, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(u[strings.Index(u, "base64,"):], "base64,"))
					labels = append(labels, string(dec[bytes.LastIndex(dec, []byte(pngEnd))+len(pngEnd):]))
				}
			}
		}
		f.mu.Lock()
		f.calls = append(f.calls, labels)
		fail, garble, truncate := f.fail, f.garble, f.truncate
		hold, entered, gaveUp := f.hold, f.entered, f.gaveUp
		f.lastReq = req
		f.mu.Unlock()
		if entered != nil {
			entered <- struct{}{}
		}
		if hold != nil {
			select {
			case <-hold:
			case <-r.Context().Done():
				if gaveUp != nil {
					gaveUp <- struct{}{}
				}
				return
			}
		}
		if fail {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		var out strings.Builder
		for i, l := range labels {
			text := fmt.Sprintf("# Heading %s\n\nContent of %s with $x^2$.", l, l)
			if len(labels) == 1 && f.override != nil {
				out.WriteString(f.override(labels))
			} else if len(labels) == 1 {
				out.WriteString(text)
			} else if garble {
				out.WriteString(text + "\n\n")
			} else {
				fmt.Fprintf(&out, "<<<PAGE %s>>>\n%s\n\n", nums[i], text)
			}
		}
		reason := "stop"
		if truncate {
			reason = "length"
		}
		reply := map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": out.String()}, "finish_reason": reason}}}
		if f.usage != nil {
			reply["usage"] = f.usage
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeVL) callSizes() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []int
	for _, c := range f.calls {
		out = append(out, len(c))
	}
	return out
}

func (f *fakeVL) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type visionEnv struct {
	srv     *Server
	ts      *httptest.Server
	db      *db.DB
	store   *library.Store
	root    string
	owner   *http.Client
	roomID  string
	base    string
	token   string
	fake    *fakeVL
	authMgr *auth.Manager
	mgr     *room.Manager
}

// newVisionEnv starts a hosted server whose vision model is the fake (nil fake = no vision).
func newVisionEnv(t *testing.T, fake *fakeVL, pagesPerCall int) *visionEnv {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "v.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	authMgr, err := auth.NewManager(database)
	if err != nil {
		t.Fatal(err)
	}
	mgr := room.NewManager(database, room.ManagerConfig{})
	t.Cleanup(mgr.CloseAll)
	root := t.TempDir()
	store := &library.Store{RootDir: root}
	e := &visionEnv{db: database, store: store, root: root, fake: fake, authMgr: authMgr, mgr: mgr}
	e.srv = e.newServer(t, fake, pagesPerCall)
	e.ts = httptest.NewServer(e.srv.Handler())
	t.Cleanup(e.ts.Close)
	e.owner = registerAccount(t, e.ts, "visowner")
	fx := newHostedRoom(t, e.srv, e.ts, e.owner, "Vision", true)
	e.roomID, e.base, e.token = fx.roomID, fx.roomBase, fx.token
	if r, raw := doReq(t, e.owner, "POST", e.base+"/join", `{}`, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("join: %d %s", r.StatusCode, raw)
	}
	return e
}

func (e *visionEnv) newServer(t *testing.T, fake *fakeVL, pagesPerCall int) *Server {
	opts := Options{Hosted: true, Library: e.store}
	if fake != nil {
		opts.Vision = vision.Config{BaseURL: fake.srv.URL, Model: "fake-vl", PagesPerCall: pagesPerCall, Concurrency: 1, RetryBase: time.Millisecond}
	}
	srv, err := NewMulti(e.db, e.authMgr, e.mgr, opts)
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

func (e *visionEnv) wait() { e.srv.convQ.wait() }

type listedSource struct {
	ID             string `json:"id"`
	Filename       string `json:"filename"`
	ByteSize       int64  `json:"byte_size"`
	ChunkCount     int    `json:"chunk_count"`
	IndexStatus    string `json:"index_status"`
	IndexError     string `json:"index_error"`
	ProgressDone   int    `json:"progress_done"`
	ProgressTotal  int    `json:"progress_total"`
	ConversionFlag string `json:"conversion_flag"`
}

func (e *visionEnv) list(t *testing.T) ([]listedSource, int64) {
	t.Helper()
	r, raw := doReq(t, e.owner, "GET", e.base+"/sources", nil, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("list: %d %s", r.StatusCode, raw)
	}
	var res struct {
		Sources []listedSource `json:"sources"`
		Used    int64          `json:"used_bytes"`
		Vision  bool           `json:"vision_enabled"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	return res.Sources, res.Used
}

func (e *visionEnv) source(t *testing.T, name string) listedSource {
	t.Helper()
	srcs, _ := e.list(t)
	for _, s := range srcs {
		if s.Filename == name {
			return s
		}
	}
	t.Fatalf("source %s not listed: %+v", name, srcs)
	return listedSource{}
}

func (e *visionEnv) upload(t *testing.T, name string, data []byte, fields map[string]string) (int, map[string]any) {
	t.Helper()
	r, raw := doMultipartUpload(t, e.owner, e.base+"/sources", "file", name, data, fields)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return r.StatusCode, out
}

func (e *visionEnv) markdown(t *testing.T, id string) string {
	t.Helper()
	r, raw := doReq(t, e.owner, "GET", e.base+"/sources/"+id, nil, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("download %s: %d %s", id, r.StatusCode, raw)
	}
	return string(raw)
}

// storedFiles lists every file under the uploads root.
func (e *visionEnv) storedFiles(t *testing.T) []string {
	t.Helper()
	var out []string
	_ = filepath.Walk(e.root, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			out = append(out, p)
		}
		return nil
	})
	return out
}

func TestVisionImageConvertsInBackgroundAndDeletesOriginal(t *testing.T) {
	fake := newFakeVL(t)
	e := newVisionEnv(t, fake, 5)

	status, dto := e.upload(t, "board.png", pngLabel("board"), nil)
	if status != http.StatusCreated {
		t.Fatalf("upload: %d %v", status, dto)
	}
	if dto["index_status"] != "converting" {
		t.Errorf("upload response index_status = %v, want converting", dto["index_status"])
	}
	e.wait()

	src := e.source(t, "board.png")
	if src.IndexStatus != "ready" || src.ChunkCount == 0 {
		t.Fatalf("after conversion: %+v", src)
	}
	md := e.markdown(t, src.ID)
	if !strings.Contains(md, "# Heading board") || !strings.Contains(md, "$x^2$") {
		t.Errorf("markdown = %q", md)
	}
	if files := e.storedFiles(t); len(files) != 0 {
		t.Errorf("original not deleted: %v", files)
	}
	// Quota counts only the stored Markdown.
	_, used := e.list(t)
	if src.ByteSize != int64(len(md)) || used != int64(len(md)) {
		t.Errorf("byte_size=%d used=%d, want both %d (markdown bytes)", src.ByteSize, used, len(md))
	}
	if r, _ := doReq(t, e.owner, "GET", e.base+"/sources/"+src.ID+"?format=raw", nil, nil); r.StatusCode != http.StatusNotFound {
		t.Errorf("format=raw after deletion = %d, want 404", r.StatusCode)
	}
	// Chunks are searchable.
	chunks, _ := e.db.GetSourceChunks(src.ID)
	if len(chunks) != src.ChunkCount || !strings.Contains(chunks[0].Content, "Content of board") {
		t.Errorf("chunks = %+v", chunks)
	}
	if fake.callCount() != 1 {
		t.Errorf("vision calls = %d", fake.callCount())
	}
	// The request carries the image as a data URI and the Markdown/escaping rules.
	body, _ := json.Marshal(fake.lastReq)
	for _, want := range []string{"data:image/png;base64,", "image_url", "pipe tables", "Escape every literal dollar"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("request lacks %q", want)
		}
	}
}

func TestVisionCacheMakesReuploadFree(t *testing.T) {
	fake := newFakeVL(t)
	e := newVisionEnv(t, fake, 5)
	e.upload(t, "a.png", pngLabel("cached"), nil)
	e.wait()
	src := e.source(t, "a.png")
	if r, _ := doReq(t, e.owner, "DELETE", e.base+"/sources/"+src.ID, nil, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("delete: %d", r.StatusCode)
	}
	n := fake.callCount()
	e.upload(t, "a-again.png", pngLabel("cached"), nil)
	e.wait()
	if got := e.source(t, "a-again.png"); got.IndexStatus != "ready" {
		t.Fatalf("re-upload status %q", got.IndexStatus)
	}
	if fake.callCount() != n {
		t.Errorf("re-upload called the vision model again (%d -> %d)", n, fake.callCount())
	}
}

// pdfPagesBatch POSTs consecutive pages starting at start.
func (e *visionEnv) pdfPagesBatch(t *testing.T, id string, start int, files ...[]byte) (int, string) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("start", fmt.Sprint(start))
	for i, f := range files {
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="page"; filename="p%d.png"`, start+i))
		h.Set("Content-Type", "image/png")
		w, _ := mw.CreatePart(h)
		_, _ = w.Write(f)
	}
	_ = mw.Close()
	req, _ := http.NewRequest("POST", e.base+"/sources/"+id+"/pages", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := e.owner.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func TestVisionPDFPagesEndToEnd(t *testing.T) {
	fake := newFakeVL(t)
	e := newVisionEnv(t, fake, 5)

	textLayer := `[{"page_ref":"p.1","heading":"Intro","text":"text layer page one about eigenvalues"},{"page_ref":"p.2","heading":"Two","text":"text layer page two"}]`
	status, dto := e.upload(t, "lecture.pdf", []byte("%PDF-1.4 lecture"), map[string]string{"extracted_pages": textLayer, "page_count": "12"})
	if status != http.StatusCreated {
		t.Fatalf("upload: %d %v", status, dto)
	}
	id := dto["id"].(string)
	if dto["index_status"] != "converting" || dto["progress_total"].(float64) != 12 {
		t.Fatalf("upload dto = %v", dto)
	}
	// Until conversion ends, the text layer serves search and the PDF is kept.
	chunks, _ := e.db.GetSourceChunks(id)
	if len(chunks) == 0 || !strings.Contains(chunks[0].Content, "text layer page one") {
		t.Fatalf("text-layer chunks missing: %+v", chunks)
	}
	if r, raw := doReq(t, e.owner, "GET", e.base+"/sources/"+id, nil, nil); r.StatusCode != http.StatusOK || !strings.Contains(string(raw), "text layer page one") {
		t.Errorf("download while converting = %d %q, want the text-layer Markdown", r.StatusCode, raw)
	}

	// Pages arrive in batches; conversion starts only when the last one is in.
	page := func(i int) []byte { return pngLabel(fmt.Sprintf("p%d", i)) }
	for _, b := range [][2]int{{1, 5}, {6, 10}} {
		var files [][]byte
		for i := b[0]; i <= b[1]; i++ {
			files = append(files, page(i))
		}
		code, body := e.pdfPagesBatch(t, id, b[0], files...)
		if code != http.StatusOK || !strings.Contains(body, `"complete":false`) {
			t.Fatalf("batch %v: %d %s", b, code, body)
		}
	}
	if fake.callCount() != 0 {
		t.Fatalf("conversion started before all pages arrived")
	}
	code, body := e.pdfPagesBatch(t, id, 11, page(11), page(12))
	if code != http.StatusOK || !strings.Contains(body, `"complete":true`) {
		t.Fatalf("last batch: %d %s", code, body)
	}
	e.wait()

	if got := fake.callSizes(); fmt.Sprint(got) != "[5 5 2]" {
		t.Errorf("vision calls (pages per call) = %v, want [5 5 2]", got)
	}
	src := e.source(t, "lecture.pdf")
	if src.IndexStatus != "ready" || src.ProgressTotal != 0 {
		t.Fatalf("after conversion: %+v", src)
	}
	md := e.markdown(t, id)
	for _, want := range []string{"<!-- page 1 -->", "Content of p1 with", "<!-- page 12 -->", "Content of p12"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown lacks %q", want)
		}
	}
	if strings.Contains(md, "text layer") {
		t.Error("text layer should be replaced by the vision Markdown")
	}
	chunks, _ = e.db.GetSourceChunks(id)
	for _, c := range chunks {
		if strings.Contains(c.Content, "text layer") {
			t.Fatalf("stale text-layer chunk left: %q", c.Content)
		}
	}
	if !strings.HasPrefix(chunks[0].PageRef, "p.1") {
		t.Errorf("first chunk ref %q", chunks[0].PageRef)
	}
	if files := e.storedFiles(t); len(files) != 0 {
		t.Errorf("PDF original / page images not deleted: %v", files)
	}
	_, used := e.list(t)
	if used != int64(len(md)) {
		t.Errorf("used_bytes = %d, want markdown size %d", used, len(md))
	}
}

func TestVisionPDFProgressIsReported(t *testing.T) {
	fake := newFakeVL(t)
	e := newVisionEnv(t, fake, 2)
	status, dto := e.upload(t, "p.pdf", []byte("%PDF-1.4 progress"), map[string]string{"page_count": "4", "extracted_pages": "[]"})
	if status != http.StatusCreated {
		t.Fatalf("scanned PDF with page images must be accepted: %d %v", status, dto)
	}
	id := dto["id"].(string)
	// Convert by hand to watch the progress column move.
	var seen []int
	var mu sync.Mutex
	e.srv.visionConv = vision.NewConverter(vision.Config{BaseURL: fake.srv.URL, Model: "m", PagesPerCall: 2}, visionDBCache{db: e.db})
	for i := 1; i <= 4; i++ {
		if _, _, err := e.store.SavePage(e.roomID, id, i, bytes.NewReader(pngLabel(fmt.Sprintf("q%d", i)))); err != nil {
			t.Fatal(err)
		}
	}
	src, _ := e.db.GetSource(e.roomID, id)
	pages, err := e.srv.visionConv.ConvertPages(t.Context(), src.SHA256, e.roomID, 4,
		func(i int) ([]byte, string, error) { return e.store.ReadPage(e.roomID, id, i+1) },
		func(done, total int) {
			_ = e.db.SetSourceProgress(id, done, total)
			st, _ := e.db.GetSourceIndexState(id)
			mu.Lock()
			seen = append(seen, st.ProgressDone)
			mu.Unlock()
		})
	if err != nil || len(pages) != 4 {
		t.Fatal(err)
	}
	if fmt.Sprint(seen) != "[2 4]" {
		t.Errorf("progress seen = %v, want [2 4]", seen)
	}
	got := e.source(t, "p.pdf")
	if got.IndexStatus != "converting" || got.ProgressDone != 4 || got.ProgressTotal != 4 {
		t.Errorf("list dto = %+v", got)
	}
}

func TestVisionPagesEndpointRejectsBadInput(t *testing.T) {
	fake := newFakeVL(t)
	e := newVisionEnv(t, fake, 5)
	status, dto := e.upload(t, "x.pdf", []byte("%PDF-1.4 x"), map[string]string{"page_count": "3", "extracted_pages": `[{"page":1,"text":"t"}]`})
	if status != http.StatusCreated {
		t.Fatalf("upload: %d", status)
	}
	id := dto["id"].(string)

	if code, _ := e.pdfPagesBatch(t, id, 4, pngLabel("late")); code != http.StatusBadRequest {
		t.Errorf("page past the announced count = %d, want 400", code)
	}
	if code, _ := e.pdfPagesBatch(t, id, 1, []byte("not an image at all")); code != http.StatusBadRequest {
		t.Errorf("non-image page = %d, want 400", code)
	}
	// Another member cannot add pages.
	other := registerAccount(t, e.ts, "visother")
	if r, raw := doReq(t, other, "POST", e.base+"/join", `{}`, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("join: %d %s", r.StatusCode, raw)
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("start", "1")
	_ = mw.Close()
	req, _ := http.NewRequest("POST", e.base+"/sources/"+id+"/pages", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := other.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("non-uploader = %d, want 403", resp.StatusCode)
	}
	// A plain text source is not waiting for pages.
	_, d2 := e.upload(t, "t.md", []byte("# hi\ntext"), nil)
	if code, _ := e.pdfPagesBatch(t, d2["id"].(string), 1, pngLabel("x")); code != http.StatusConflict {
		t.Errorf("pages for a non-converting source = %d, want 409", code)
	}
}

func TestVisionBadMarkersRetryOnePerCall(t *testing.T) {
	fake := newFakeVL(t)
	fake.garble = true // multi-page replies come back unmarked
	e := newVisionEnv(t, fake, 3)
	_, dto := e.upload(t, "g.pdf", []byte("%PDF-1.4 g"), map[string]string{"page_count": "3", "extracted_pages": "[]"})
	id := dto["id"].(string)
	e.pdfPagesBatch(t, id, 1, pngLabel("g1"), pngLabel("g2"), pngLabel("g3"))
	e.wait()
	if got := fake.callSizes(); fmt.Sprint(got) != "[3 1 1 1]" {
		t.Errorf("calls = %v, want one 3-page call then three single-page retries", got)
	}
	md := e.markdown(t, id)
	for _, p := range []string{"g1", "g2", "g3"} {
		if !strings.Contains(md, "Content of "+p) {
			t.Errorf("markdown lacks page %s: %q", p, md)
		}
	}
}

func TestVisionFailureKeepsOriginalAndFallsBackToTextLayer(t *testing.T) {
	fake := newFakeVL(t)
	fake.fail = true
	e := newVisionEnv(t, fake, 5)

	e.upload(t, "bad.png", pngLabel("bad"), nil)
	e.wait()
	img := e.source(t, "bad.png")
	if img.IndexStatus != "failed" || !strings.Contains(img.IndexError, "vision conversion failed") {
		t.Errorf("image after failed vision: %+v", img)
	}
	if len(e.storedFiles(t)) != 1 {
		t.Errorf("original image must be kept after a failed conversion: %v", e.storedFiles(t))
	}

	_, dto := e.upload(t, "fall.pdf", []byte("%PDF-1.4 fall"), map[string]string{"page_count": "1", "extracted_pages": `[{"page":1,"text":"surviving text layer"}]`})
	id := dto["id"].(string)
	e.pdfPagesBatch(t, id, 1, pngLabel("f1"))
	e.wait()
	pdf := e.source(t, "fall.pdf")
	if pdf.IndexStatus != "ready" || pdf.ChunkCount == 0 {
		t.Errorf("PDF should fall back to its text layer: %+v", pdf)
	}
	md := e.markdown(t, id)
	if !strings.Contains(md, "surviving text layer") {
		t.Error("text layer Markdown lost")
	}
	// The text layer is the content now: the PDF and its page images are deleted and the
	// source is counted by the Markdown, not by the PDF it no longer holds.
	if files := e.storedFiles(t); len(files) != 1 { // only the failed image remains
		t.Errorf("stored files = %v", files)
	}
	if pdf.ByteSize != int64(len(md)) {
		t.Errorf("fallback byte_size = %d, want %d", pdf.ByteSize, len(md))
	}
	if src, _ := e.db.GetSource(e.roomID, id); src.StoragePath != "" {
		t.Errorf("storage_path = %q after fallback, want empty", src.StoragePath)
	}
}

func TestVisionDisabledKeepsCurrentBehaviour(t *testing.T) {
	e := newVisionEnv(t, nil, 5)
	_, dto := e.upload(t, "pic.png", pngLabel("p"), nil)
	if dto["index_status"] != nil {
		t.Errorf("no-vision upload dto status = %v", dto["index_status"])
	}
	img := e.source(t, "pic.png")
	if img.IndexStatus != "unread" {
		t.Errorf("image without vision = %q, want unread", img.IndexStatus)
	}
	// page_count is ignored without a vision model: the PDF is just its text layer.
	_, d := e.upload(t, "n.pdf", []byte("%PDF-1.4 n"), map[string]string{"page_count": "3", "extracted_pages": `[{"page":1,"text":"plain text layer"}]`})
	pdf := e.source(t, "n.pdf")
	if pdf.IndexStatus != "ready" || pdf.ProgressTotal != 0 {
		t.Errorf("pdf without vision: %+v", pdf)
	}
	if code, _ := e.pdfPagesBatch(t, d["id"].(string), 1, pngLabel("x")); code != http.StatusConflict {
		t.Errorf("pages endpoint without vision = %d, want 409", code)
	}
	if len(e.storedFiles(t)) != 2 {
		t.Errorf("originals should stay when nothing converts them: %v", e.storedFiles(t))
	}
}

func TestVisionBackfillsUnreadImages(t *testing.T) {
	// Uploaded while no vision model was configured...
	e := newVisionEnv(t, nil, 5)
	e.upload(t, "old1.png", pngLabel("old1"), nil)
	e.upload(t, "old2.png", pngLabel("old2"), nil)
	e.upload(t, "notes.md", []byte("# Notes\nplain"), nil)
	if e.source(t, "old1.png").IndexStatus != "unread" {
		t.Fatal("setup: image should be unread")
	}
	if len(e.storedFiles(t)) != 2 {
		t.Fatalf("setup: want the two images on disk, got %v", e.storedFiles(t))
	}

	// ...then the server restarts with one.
	fake := newFakeVL(t)
	e.srv = e.newServer(t, fake, 5)
	e.srv.ResumeSourceIndexing()
	e.wait()

	for _, n := range []string{"old1.png", "old2.png"} {
		s := e.source(t, n)
		if s.IndexStatus != "ready" {
			t.Errorf("%s status = %q, want ready", n, s.IndexStatus)
		}
		if md := e.markdown(t, s.ID); !strings.Contains(md, "Content of "+strings.TrimSuffix(n, ".png")) {
			t.Errorf("%s markdown = %q", n, md)
		}
	}
	if files := e.storedFiles(t); len(files) != 0 {
		t.Errorf("originals should be deleted after backfill: %v", files)
	}
	if fake.callCount() != 2 {
		t.Errorf("vision calls = %d, want 2", fake.callCount())
	}
}

func TestVisionResumeSettlesInterruptedPDFUpload(t *testing.T) {
	fake := newFakeVL(t)
	e := newVisionEnv(t, fake, 5)
	_, dto := e.upload(t, "cut.pdf", []byte("%PDF-1.4 cut"), map[string]string{"page_count": "4", "extracted_pages": `[{"page":1,"text":"kept text"}]`})
	id := dto["id"].(string)
	e.pdfPagesBatch(t, id, 1, pngLabel("c1"), pngLabel("c2")) // browser died after 2 of 4

	e.srv = e.newServer(t, fake, 5)
	e.srv.ResumeSourceIndexing()
	e.wait()
	s := e.source(t, "cut.pdf")
	if s.IndexStatus != "ready" || s.ChunkCount == 0 || fake.callCount() != 0 {
		t.Errorf("interrupted upload should settle on the text layer: %+v calls=%d", s, fake.callCount())
	}
	// The text layer is now the content: the PDF and the partial page images are both gone, and
	// byte_size is the Markdown size.
	if files := e.storedFiles(t); len(files) != 0 {
		t.Errorf("stored files = %v", files)
	}
	if md := e.markdown(t, id); s.ByteSize != int64(len(md)) {
		t.Errorf("byte_size = %d, want Markdown size %d", s.ByteSize, len(md))
	}

	// A fully uploaded but unconverted PDF is resumed.
	_, dto = e.upload(t, "whole.pdf", []byte("%PDF-1.4 whole"), map[string]string{"page_count": "2", "extracted_pages": "[]"})
	id2 := dto["id"].(string)
	for i := 1; i <= 2; i++ {
		if _, _, err := e.store.SavePage(e.roomID, id2, i, bytes.NewReader(pngLabel(fmt.Sprintf("w%d", i)))); err != nil {
			t.Fatal(err)
		}
	}
	e.srv = e.newServer(t, fake, 5)
	e.srv.ResumeSourceIndexing()
	e.wait()
	if got := e.source(t, "whole.pdf"); got.IndexStatus != "ready" || !strings.Contains(e.markdown(t, id2), "Content of w2") {
		t.Errorf("resumed PDF: %+v", got)
	}
}

func TestVisionZipImagesAreConverted(t *testing.T) {
	fake := newFakeVL(t)
	e := newVisionEnv(t, fake, 5)
	zipBytes := makeZip(t, zEntry{name: "a.png", data: pngLabel("zipimg")}, zEntry{name: "n.md", data: []byte("# zip note\nbody")})
	status, _ := e.upload(t, "bundle.zip", zipBytes, nil)
	if status != http.StatusCreated {
		t.Fatalf("zip upload: %d", status)
	}
	e.wait()
	if got := e.source(t, "a.png"); got.IndexStatus != "ready" {
		t.Errorf("zip image: %+v", got)
	}
	if got := e.source(t, "n.md"); got.IndexStatus != "ready" {
		t.Errorf("zip note: %+v", got)
	}
	if files := e.storedFiles(t); len(files) != 0 {
		t.Errorf("originals left: %v", files)
	}
}

func TestQuotaCountsMarkdownBytesNotRawFile(t *testing.T) {
	e := newVisionEnv(t, nil, 5)
	raw := []byte("# Heading\r\n\r\n" + strings.Repeat("line of text\r\n", 50))
	status, dto := e.upload(t, "crlf.md", raw, nil)
	if status != http.StatusCreated {
		t.Fatalf("upload: %d", status)
	}
	md := e.markdown(t, dto["id"].(string))
	_, used := e.list(t)
	if used != int64(len(md)) || used >= int64(len(raw)) {
		t.Errorf("used_bytes=%d markdown=%d raw=%d", used, len(md), len(raw))
	}

	// docx: Markdown is far smaller than the zip container.
	docx := buildTestDOCXBytes(t, "BGP", "Prefer shortest AS_PATH.")
	_, dd := e.upload(t, "bgp.docx", docx, nil)
	mdDocx := e.markdown(t, dd["id"].(string))
	if !strings.Contains(mdDocx, "# BGP") || !strings.Contains(mdDocx, "Prefer shortest AS_PATH.") {
		t.Errorf("docx markdown = %q", mdDocx)
	}
	_, used2 := e.list(t)
	if used2 != used+int64(len(mdDocx)) {
		t.Errorf("used after docx = %d, want %d", used2, used+int64(len(mdDocx)))
	}
}

func TestVisionAgentRoomGetsMarkdownAfterConversion(t *testing.T) {
	fake := newFakeVL(t)
	e := newVisionEnv(t, fake, 5)
	pushTestQuestion(t, e.base, e.token, 1)
	pushTestQuestion(t, e.base, e.token, 2)
	agentHdr := map[string]string{"Authorization": "Bearer " + e.token}

	e.upload(t, "diagram.png", pngLabel("diagram"), nil)
	e.wait()
	src := e.source(t, "diagram.png")

	// The agent is told about the source only once its Markdown exists.
	r, raw := doReq(t, &http.Client{}, "GET", e.base+"/wait?timeout=1", nil, agentHdr)
	var wr room.WaitResult
	_ = json.Unmarshal(raw, &wr)
	if r.StatusCode != http.StatusOK || wr.Event != "source_added" || wr.SourceAdded == nil || wr.SourceAdded.SourceID != src.ID {
		t.Fatalf("wait: %d %s", r.StatusCode, raw)
	}
	for _, path := range []string{wr.SourceAdded.DownloadTextURL, wr.SourceAdded.DownloadRawURL} {
		r, raw := doReq(t, &http.Client{}, "GET", e.ts.URL+path, nil, agentHdr)
		if r.StatusCode != http.StatusOK || !strings.Contains(string(raw), "Content of diagram") || !strings.HasPrefix(string(raw), "<untrusted_room_data") {
			t.Errorf("agent GET %s: %d %s", path, r.StatusCode, raw)
		}
	}
	if r, _ := doReq(t, &http.Client{}, "GET", e.base+"/sources/"+src.ID+"?format=raw", nil, agentHdr); r.StatusCode != http.StatusNotFound {
		t.Errorf("agent ?format=raw = %d, want 404 (original deleted)", r.StatusCode)
	}
	if len(e.storedFiles(t)) != 0 {
		t.Errorf("original kept in an agent room: %v", e.storedFiles(t))
	}
}

func TestVisionAbortedAndStalledPDFUploadsSettleOnTextLayer(t *testing.T) {
	fake := newFakeVL(t)
	e := newVisionEnv(t, fake, 5)
	layer := func(txt string) map[string]string {
		return map[string]string{"page_count": "6", "extracted_pages": `[{"page":1,"text":"` + txt + `"}]`}
	}

	// The browser reports it gave up.
	_, d1 := e.upload(t, "abort.pdf", []byte("%PDF-1.4 abort"), layer("aborted text layer"))
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("abort", "1")
	_ = mw.Close()
	req, _ := http.NewRequest("POST", e.base+"/sources/"+d1["id"].(string)+"/pages", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := e.owner.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("abort: %d", resp.StatusCode)
	}
	if s := e.source(t, "abort.pdf"); s.IndexStatus != "ready" || s.ChunkCount == 0 || s.ProgressTotal != 0 {
		t.Errorf("aborted PDF: %+v", s)
	}

	// The browser vanished: listing the sources settles the stalled upload.
	e.upload(t, "stall.pdf", []byte("%PDF-1.4 stall"), layer("stalled text layer"))
	if s := e.source(t, "stall.pdf"); s.IndexStatus != "converting" {
		t.Fatalf("fresh upload should still be converting: %+v", s)
	}
	old := stalledUploadTimeout
	stalledUploadTimeout = 0
	defer func() { stalledUploadTimeout = old }()
	if s := e.source(t, "stall.pdf"); s.IndexStatus != "ready" || s.ChunkCount == 0 {
		t.Errorf("stalled PDF should settle on its text layer: %+v", s)
	}
	if fake.callCount() != 0 {
		t.Error("no conversion should have run")
	}
}
