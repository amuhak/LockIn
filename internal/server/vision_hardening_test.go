package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/library"
	"github.com/amuhak/lockin/internal/room"
)

// fillRoom adds a source that makes the room use `bytes` of its quota.
func (e *visionEnv) fillRoom(t *testing.T, bytes int64) {
	t.Helper()
	err := e.db.CreateSource(&db.SourceRow{
		ID: fmt.Sprintf("src_fill_%d", bytes), RoomID: e.roomID, Filename: "fill.md", Tag: "notes",
		SHA256: fmt.Sprintf("fill%d", bytes), ByteSize: bytes, Enabled: true, Approved: true,
	}, nil, db.SourceCreate{})
	if err != nil {
		t.Fatal(err)
	}
}

func (e *visionEnv) used(t *testing.T) int64 {
	t.Helper()
	_, u := e.list(t)
	return u
}

func (e *visionEnv) state(t *testing.T, id string) db.SourceIndexState {
	t.Helper()
	st, err := e.db.GetSourceIndexState(id)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func (e *visionEnv) cacheRows(t *testing.T) int {
	t.Helper()
	var n int
	if err := e.db.SQL().QueryRow(`SELECT COUNT(*) FROM vision_cache`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func waitFor(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitSignal(t *testing.T, ch chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// --- 1. quota -------------------------------------------------------------------------------

func TestQuotaCountsRawOriginalUntilConversionSucceeds(t *testing.T) {
	fake := newFakeVL(t)
	fake.fail = true
	e := newVisionEnv(t, fake, 5)

	raw := pngLabel("quota")
	e.upload(t, "q.png", raw, nil)
	e.wait()
	src := e.source(t, "q.png")
	if src.IndexStatus != "failed" {
		t.Fatalf("status = %q", src.IndexStatus)
	}
	// A failed conversion leaves the original on disk, so it must keep counting.
	if src.ByteSize != int64(len(raw)) || e.used(t) != int64(len(raw)) {
		t.Errorf("failed image byte_size=%d used=%d, want %d", src.ByteSize, e.used(t), len(raw))
	}

	// While converting it counts too, then shrinks to the Markdown size.
	fake.mu.Lock()
	fake.fail, fake.hold, fake.entered = false, make(chan struct{}), make(chan struct{}, 4)
	hold, entered := fake.hold, fake.entered
	fake.mu.Unlock()
	raw2 := pngLabel("second")
	e.upload(t, "q2.png", raw2, nil)
	waitSignal(t, entered, "vision call")
	if got := e.source(t, "q2.png").ByteSize; got != int64(len(raw2)) {
		t.Errorf("converting image byte_size = %d, want raw %d", got, len(raw2))
	}
	close(hold)
	e.wait()
	done := e.source(t, "q2.png")
	if md := e.markdown(t, done.ID); done.ByteSize != int64(len(md)) {
		t.Errorf("converted byte_size = %d, want Markdown %d", done.ByteSize, len(md))
	}
}

func TestQuotaRejectsImageAndPagesThatDoNotFit(t *testing.T) {
	fake := newFakeVL(t)
	e := newVisionEnv(t, fake, 5)

	// An image whose raw size does not fit is refused up front.
	raw := pngLabel("big")
	e.fillRoom(t, library.MaxRoomQuotaBytes-int64(len(raw))+1)
	if status, dto := e.upload(t, "big.png", raw, nil); status != http.StatusRequestEntityTooLarge {
		t.Errorf("over-quota image = %d %v, want 413", status, dto)
	}
	if fake.callCount() != 0 {
		t.Error("an over-quota image must not reach the vision model")
	}

	// Page images count against the quota as they arrive.
	e2 := newVisionEnv(t, fake, 5)
	pdf := []byte("%PDF-1.4 quota")
	_, dto := e2.upload(t, "q.pdf", pdf, map[string]string{"page_count": "3", "extracted_pages": "[]"})
	id := dto["id"].(string)
	page := pngLabel("p")
	if code, body := e2.pdfPagesBatch(t, id, 1, page, page); code != http.StatusOK {
		t.Fatalf("pages: %d %s", code, body)
	}
	if got, want := e2.used(t), int64(len(pdf)+2*len(page)); got != want {
		t.Errorf("used = %d, want PDF + 2 page images = %d", got, want)
	}
	e2.fillRoom(t, library.MaxRoomQuotaBytes-e2.used(t)-int64(len(page))+1)
	if code, body := e2.pdfPagesBatch(t, id, 3, page); code != http.StatusRequestEntityTooLarge {
		t.Errorf("page over quota = %d %s, want 413", code, body)
	}
	if have, _, _ := e2.store.PagesPresent(e2.roomID, id); len(have) != 2 {
		t.Errorf("pages stored = %d, want the 2 that fit", len(have))
	}
}

func TestPagesModeNeedsPDFHeaderAndSanePageCount(t *testing.T) {
	e := newVisionEnv(t, newFakeVL(t), 5)
	if status, _ := e.upload(t, "x.pdf", []byte("not a pdf at all"), map[string]string{"page_count": "3"}); status != http.StatusBadRequest {
		t.Errorf("fake PDF with page_count = %d, want 400", status)
	}
	if status, _ := e.upload(t, "x.pdf", []byte("%PDF-1.4 many"), map[string]string{"page_count": "2001", "extracted_pages": "[]"}); status != http.StatusBadRequest {
		t.Errorf("page_count 2001 = %d, want 400", status)
	}
	if status, _ := e.upload(t, "y.pdf", []byte("%PDF-1.4 max"), map[string]string{"page_count": "2000", "extracted_pages": "[]"}); status != http.StatusCreated {
		t.Errorf("page_count 2000 = %d, want 201", status)
	}
}

func TestRoomCapsConcurrentConversions(t *testing.T) {
	fake := newFakeVL(t)
	e := newVisionEnv(t, fake, 5)
	for i := 0; i < maxConvertingPerRoom; i++ {
		err := e.db.CreateSource(&db.SourceRow{
			ID: fmt.Sprintf("src_conv_%d", i), RoomID: e.roomID, Filename: fmt.Sprintf("c%d.png", i), Tag: "notes",
			SHA256: fmt.Sprintf("conv%d", i), ByteSize: 10, Enabled: true, Approved: true,
		}, nil, db.SourceCreate{IndexStatus: db.SourceIndexConverting, ProgressTotal: 1})
		if err != nil {
			t.Fatal(err)
		}
	}
	r, raw := doMultipartUpload(t, e.owner, e.base+"/sources", "file", "one-more.png", pngLabel("more"), nil)
	if r.StatusCode != http.StatusTooManyRequests || r.Header.Get("Retry-After") == "" {
		t.Errorf("source over the cap = %d (Retry-After %q) %s, want 429 with Retry-After", r.StatusCode, r.Header.Get("Retry-After"), raw)
	}
	// Text uploads convert synchronously and are not held back.
	if status, _ := e.upload(t, "notes.md", []byte("# fine\nstill ok"), nil); status != http.StatusCreated {
		t.Errorf("text upload while the queue is full = %d", status)
	}
}

// --- 2. page images -------------------------------------------------------------------------

func TestPagesRejectTinyAndUndecodableImages(t *testing.T) {
	e := newVisionEnv(t, newFakeVL(t), 5)
	_, dto := e.upload(t, "v.pdf", []byte("%PDF-1.4 v"), map[string]string{"page_count": "3", "extracted_pages": "[]"})
	id := dto["id"].(string)
	junk := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0x41}, 200)...)
	for name, body := range map[string][]byte{
		"tiny":            []byte("\x89PNG\r\n\x1a\n"),
		"junk header":     junk,
		"jpeg magic only": append([]byte("\xff\xd8\xff"), bytes.Repeat([]byte{0}, 200)...),
		"text":            bytes.Repeat([]byte("not an image "), 20),
	} {
		if code, _ := e.pdfPagesBatch(t, id, 1, body); code != http.StatusBadRequest {
			t.Errorf("%s page = %d, want 400", name, code)
		}
	}
	if have, _, _ := e.store.PagesPresent(e.roomID, id); len(have) != 0 {
		t.Errorf("rejected pages were stored: %v", have)
	}
	if left := e.storedFiles(t); len(left) != 1 { // just the PDF: no temp files either
		t.Errorf("leftover files: %v", left)
	}
}

func TestPageCapHoldsAcrossConcurrentRequests(t *testing.T) {
	e := newVisionEnv(t, newFakeVL(t), 5)
	page := pngLabel("cap")
	old := library.MaxPageImagesBytes
	library.MaxPageImagesBytes = int64(3*len(page) + len(page)/2)
	defer func() { library.MaxPageImagesBytes = old }()

	_, dto := e.upload(t, "cap.pdf", []byte("%PDF-1.4 cap"), map[string]string{"page_count": "12", "extracted_pages": "[]"})
	id := dto["id"].(string)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, refused := 0, 0
	for i := 1; i <= 12; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			code, _ := e.pdfPagesBatch(t, id, n, page)
			mu.Lock()
			defer mu.Unlock()
			switch code {
			case http.StatusOK:
				ok++
			case http.StatusRequestEntityTooLarge:
				refused++
			default:
				t.Errorf("page %d: unexpected %d", n, code)
			}
		}(i)
	}
	wg.Wait()
	have, onDisk, _ := e.store.PagesPresent(e.roomID, id)
	if ok != 3 || refused != 9 || len(have) != 3 {
		t.Errorf("accepted %d refused %d stored %d; want 3/9/3 under a cap of 3.5 pages", ok, refused, len(have))
	}
	if st := e.state(t, id); st.PagesBytes != onDisk || onDisk > library.MaxPageImagesBytes {
		t.Errorf("pages_bytes=%d on disk=%d cap=%d", st.PagesBytes, onDisk, library.MaxPageImagesBytes)
	}
}

// --- 3. page-image leaks --------------------------------------------------------------------

func TestPageCommitRacesWithDeleteAbortAndFallbackLeaveNothing(t *testing.T) {
	e := newVisionEnv(t, newFakeVL(t), 5)
	mk := func(name string) string {
		_, dto := e.upload(t, name, []byte("%PDF-1.4 "+name), map[string]string{"page_count": "3", "extracted_pages": `[{"page":1,"text":"layer of ` + name + `"}]`})
		return dto["id"].(string)
	}
	stage := func(id string) *library.StagedPage {
		p, err := e.store.StagePage(e.roomID, id, bytes.NewReader(pngLabel("late")))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	// A page staged before the source is deleted must not land afterwards.
	del := mk("del.pdf")
	p := stage(del)
	if r, _ := doReq(t, e.owner, "DELETE", e.base+"/sources/"+del, nil, nil); r.StatusCode != http.StatusOK {
		t.Fatal("delete failed")
	}
	if code, _ := e.srv.commitPage(e.roomID, del, p, 1, 3); code != http.StatusConflict {
		t.Errorf("commit after delete = %d, want 409", code)
	}

	// ...nor after an abort (fallback to the text layer).
	ab := mk("ab.pdf")
	p = stage(ab)
	e.pdfPagesBatchRaw(t, ab, map[string]string{"abort": "1"})
	if code, _ := e.srv.commitPage(e.roomID, ab, p, 1, 3); code != http.StatusConflict {
		t.Errorf("commit after abort = %d, want 409", code)
	}
	if code, _ := e.pdfPagesBatch(t, ab, 1, pngLabel("x")); code != http.StatusConflict {
		t.Errorf("POST after abort = %d, want 409", code)
	}
	for _, f := range e.storedFiles(t) {
		t.Errorf("leftover file after the races: %s", f)
	}
	if left, err := os.ReadDir(e.root); err == nil && len(left) != 0 {
		t.Errorf("leftover directories under the uploads root: %v", left)
	}
}

// pdfPagesBatchRaw posts only plain form fields (no page parts).
func (e *visionEnv) pdfPagesBatchRaw(t *testing.T, id string, fields map[string]string) int {
	t.Helper()
	r, raw := doMultipartFields(t, e.owner, e.base+"/sources/"+id+"/pages", fields)
	_ = raw
	return r.StatusCode
}

func TestFailedConversionRemovesPageImages(t *testing.T) {
	fake := newFakeVL(t)
	fake.fail = true
	e := newVisionEnv(t, fake, 5)
	// No text layer, so there is nothing to fall back on: the conversion fails.
	_, dto := e.upload(t, "scan.pdf", []byte("%PDF-1.4 scan"), map[string]string{"page_count": "2", "extracted_pages": "[]"})
	id := dto["id"].(string)
	e.pdfPagesBatch(t, id, 1, pngLabel("s1"), pngLabel("s2"))
	e.wait()
	s := e.source(t, "scan.pdf")
	if s.IndexStatus != "failed" {
		t.Fatalf("status = %q", s.IndexStatus)
	}
	if dirs := e.store.ListPagesDirs(); len(dirs) != 0 {
		t.Errorf("page images left after a failed conversion: %v", dirs)
	}
	if st := e.state(t, id); st.PagesBytes != 0 {
		t.Errorf("pages_bytes = %d after failure", st.PagesBytes)
	}
}

func TestStartupSweepsOrphanPageDirs(t *testing.T) {
	fake := newFakeVL(t)
	e := newVisionEnv(t, fake, 5)
	_, dto := e.upload(t, "wait.pdf", []byte("%PDF-1.4 wait"), map[string]string{"page_count": "4", "extracted_pages": `[{"page":1,"text":"t"}]`})
	waiting := dto["id"].(string)
	e.pdfPagesBatch(t, waiting, 1, pngLabel("w1"))
	_, d2 := e.upload(t, "done.md", []byte("# done\ntext"), nil)
	ready := d2["id"].(string)
	for _, id := range []string{"src_ghost", ready} {
		if _, _, err := e.store.SavePage(e.roomID, id, 1, bytes.NewReader(pngLabel("orphan"))); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(e.store.ListPagesDirs()); n != 3 {
		t.Fatalf("setup: %d page dirs", n)
	}
	e.srv = e.newServer(t, fake, 5)
	e.srv.ResumeSourceIndexing()
	e.wait()
	dirs := e.store.ListPagesDirs()
	// The incomplete upload (1 of 4 pages) settled on its text layer, so nothing is waiting.
	if len(dirs) != 0 {
		t.Errorf("orphan page dirs survived startup: %v", dirs)
	}
}

// --- 4. fallback ----------------------------------------------------------------------------

func TestFallbackSettlesOnTextLayerMarkdown(t *testing.T) {
	fake := newFakeVL(t)
	fake.fail = true
	e := newVisionEnv(t, fake, 5)
	_, dto := e.upload(t, "fb.pdf", []byte("%PDF-1.4 fb"), map[string]string{"page_count": "1", "extracted_pages": `[{"page":1,"text":"layer text only"}]`})
	id := dto["id"].(string)
	e.pdfPagesBatch(t, id, 1, pngLabel("f"))
	e.wait()
	src, _ := e.db.GetSource(e.roomID, id)
	md := e.markdown(t, id)
	if src.StoragePath != "" || src.ByteSize != int64(len(md)) || e.used(t) != int64(len(md)) {
		t.Errorf("after fallback: path=%q byte_size=%d used=%d markdown=%d", src.StoragePath, src.ByteSize, e.used(t), len(md))
	}
	if len(e.storedFiles(t)) != 0 {
		t.Errorf("files left: %v", e.storedFiles(t))
	}
}

// --- 5. truncation --------------------------------------------------------------------------

func TestTruncatedVisionReplyFailsWithoutCachingOrDeletingOriginal(t *testing.T) {
	fake := newFakeVL(t)
	fake.truncate = true
	e := newVisionEnv(t, fake, 5)
	e.upload(t, "long.png", pngLabel("long"), nil)
	e.wait()
	s := e.source(t, "long.png")
	if s.IndexStatus != "failed" {
		t.Fatalf("truncated image status = %q, want failed", s.IndexStatus)
	}
	if len(e.storedFiles(t)) != 1 {
		t.Errorf("original must be kept: %v", e.storedFiles(t))
	}
	if n := e.cacheRows(t); n != 0 {
		t.Errorf("a truncated transcript was cached (%d rows)", n)
	}
	if md, _ := e.db.GetSourceMarkdown(e.roomID, s.ID); md != "" {
		t.Errorf("truncated output stored as Markdown: %q", md)
	}
}

// --- 7. cancellation and deadlines ----------------------------------------------------------

func TestDeletingASourceCancelsItsConversion(t *testing.T) {
	fake := newFakeVL(t)
	fake.hold, fake.entered, fake.gaveUp = make(chan struct{}), make(chan struct{}, 4), make(chan struct{}, 4)
	e := newVisionEnv(t, fake, 5)
	status, dto := e.upload(t, "gone.png", pngLabel("gone"), nil)
	if status != http.StatusCreated {
		t.Fatal(status)
	}
	waitSignal(t, fake.entered, "the vision call to start")
	if r, _ := doReq(t, e.owner, "DELETE", e.base+"/sources/"+dto["id"].(string), nil, nil); r.StatusCode != http.StatusOK {
		t.Fatal("delete failed")
	}
	waitSignal(t, fake.gaveUp, "the in-flight vision request to be cancelled")
	finished := make(chan struct{})
	go func() { e.wait(); close(finished) }()
	waitSignal(t, finished, "the conversion job to end")
	if len(e.storedFiles(t)) != 0 || e.cacheRows(t) != 0 {
		t.Errorf("deleted source left files %v / cache rows %d", e.storedFiles(t), e.cacheRows(t))
	}
}

func TestDeletingARoomCancelsConversionsAndDropsCache(t *testing.T) {
	fake := newFakeVL(t)
	e := newVisionEnv(t, fake, 5)
	e.upload(t, "cached.png", pngLabel("room cache"), nil)
	e.wait()
	_, dto := e.upload(t, "p.pdf", []byte("%PDF-1.4 rc"), map[string]string{"page_count": "1", "extracted_pages": "[]"})
	e.pdfPagesBatch(t, dto["id"].(string), 1, pngLabel("rc1"))
	e.wait()
	if e.cacheRows(t) != 2 {
		t.Fatalf("cache rows = %d, want 2", e.cacheRows(t))
	}
	if r, raw := doReq(t, e.owner, "DELETE", e.ts.URL+"/api/rooms/"+e.roomID, nil, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("delete room: %d %s", r.StatusCode, raw)
	}
	// The PDF page row is room-scoped and goes with the room; the image row is keyed by the
	// image's own hash and stays (it reveals nothing the hash holder does not already have).
	if n := e.cacheRows(t); n != 1 {
		t.Errorf("cache rows after room delete = %d, want only the global image row", n)
	}
}

func TestConversionJobHasADeadline(t *testing.T) {
	fake := newFakeVL(t)
	fake.hold, fake.entered = make(chan struct{}), make(chan struct{}, 4)
	defer close(fake.hold)
	old := convertJobBase
	convertJobBase = 150 * time.Millisecond
	defer func() { convertJobBase = old }()
	e := newVisionEnv(t, fake, 5)
	e.upload(t, "hang.png", pngLabel("hang"), nil)
	finished := make(chan struct{})
	go func() { e.wait(); close(finished) }()
	waitSignal(t, finished, "the deadline to end a hung job")
	if s := e.source(t, "hang.png"); s.IndexStatus != "failed" {
		t.Errorf("hung conversion status = %q, want failed", s.IndexStatus)
	}
}

func TestServerCloseStopsRunningConversions(t *testing.T) {
	fake := newFakeVL(t)
	fake.hold, fake.entered, fake.gaveUp = make(chan struct{}), make(chan struct{}, 4), make(chan struct{}, 4)
	e := newVisionEnv(t, fake, 5)
	e.upload(t, "shut.png", pngLabel("shut"), nil)
	waitSignal(t, fake.entered, "the vision call to start")
	e.srv.Close()
	waitSignal(t, fake.gaveUp, "shutdown to cancel the request")
	e.wait()
}

// --- 8. vision cache ------------------------------------------------------------------------

func TestPDFPageCacheIsKeyedOnImageBytesAndDeletedWithSource(t *testing.T) {
	fake := newFakeVL(t)
	e := newVisionEnv(t, fake, 5)
	pages := [][]byte{pngLabel("A"), pngLabel("B")}
	_, d1 := e.upload(t, "one.pdf", []byte("%PDF-1.4 one"), map[string]string{"page_count": "2", "extracted_pages": "[]"})
	e.pdfPagesBatch(t, d1["id"].(string), 1, pages...)
	e.wait()
	calls := fake.callCount()

	// A different PDF whose page images are identical reuses the transcripts...
	_, d2 := e.upload(t, "two.pdf", []byte("%PDF-1.4 two"), map[string]string{"page_count": "2", "extracted_pages": "[]"})
	e.pdfPagesBatch(t, d2["id"].(string), 1, pages...)
	e.wait()
	if fake.callCount() != calls {
		t.Errorf("identical page images were sent to the model again")
	}
	// ...but a PDF that merely claims the same page count / hash gets nothing for new images.
	_, d3 := e.upload(t, "three.pdf", []byte("%PDF-1.4 three"), map[string]string{"page_count": "2", "extracted_pages": "[]"})
	e.pdfPagesBatch(t, d3["id"].(string), 1, pngLabel("C"), pngLabel("D"))
	e.wait()
	if fake.callCount() == calls {
		t.Errorf("new page images were served from the cache")
	}
	if md := e.markdown(t, d3["id"].(string)); strings.Contains(md, "Content of A") || !strings.Contains(md, "Content of C") {
		t.Errorf("wrong transcript for new images: %q", md)
	}

	before := e.cacheRows(t)
	if r, _ := doReq(t, e.owner, "DELETE", e.base+"/sources/"+d3["id"].(string), nil, nil); r.StatusCode != http.StatusOK {
		t.Fatal("delete failed")
	}
	if after := e.cacheRows(t); after >= before {
		t.Errorf("cache rows %d -> %d: deleting a source must drop its room-scoped rows", before, after)
	}
}

// --- 9. crash windows -----------------------------------------------------------------------

func TestContentSwapClearsConvertingStatusAtomically(t *testing.T) {
	e := newVisionEnv(t, newFakeVL(t), 5)
	_, dto := e.upload(t, "atomic.png", pngLabel("atomic"), nil)
	e.wait()
	id := dto["id"].(string)
	// Put it back mid-conversion and swap content: one statement must settle everything.
	_ = e.db.SetSourceIndexStatus(id, db.SourceIndexConverting, "")
	_ = e.db.SetSourceProgress(id, 3, 7)
	if err := e.db.ReplaceSourceContent(e.roomID, id, db.SourceContent{Markdown: "# x", ClearOriginal: true}); err != nil {
		t.Fatal(err)
	}
	st := e.state(t, id)
	if st.Status != "" || st.ProgressTotal != 0 || st.ProgressDone != 0 || st.PagesBytes != 0 {
		t.Errorf("state after the swap = %+v", st)
	}
}

func TestResumeSettlesConvertingSourceWithoutOriginal(t *testing.T) {
	fake := newFakeVL(t)
	e := newVisionEnv(t, fake, 5)
	_, dto := e.upload(t, "crash.png", pngLabel("crash"), nil)
	e.wait()
	id := dto["id"].(string)
	// Simulate a crash after the old non-atomic content swap deleted the original.
	_ = e.db.SetSourceIndexStatus(id, db.SourceIndexConverting, "")
	if s := e.source(t, "crash.png"); s.ChunkCount == 0 {
		t.Fatal("setup: converted content missing")
	}
	e.srv = e.newServer(t, fake, 5)
	e.srv.ResumeSourceIndexing()
	e.wait()
	if s := e.source(t, "crash.png"); s.IndexStatus != "ready" {
		t.Errorf("stuck converting source after restart: %+v", s)
	}
	// A converting source with neither original nor content is failed, not left spinning.
	_ = e.db.CreateSource(&db.SourceRow{ID: "src_hollow", RoomID: e.roomID, Filename: "hollow.png", Tag: "notes", SHA256: "hollow", Enabled: true, Approved: true},
		nil, db.SourceCreate{IndexStatus: db.SourceIndexConverting, ProgressTotal: 1})
	e.srv = e.newServer(t, fake, 5)
	e.srv.ResumeSourceIndexing()
	e.wait()
	if s := e.source(t, "hollow.png"); s.IndexStatus != "failed" {
		t.Errorf("hollow converting source: %+v", s)
	}
}

func TestApprovalDuringConversionStillAnnouncesTheSource(t *testing.T) {
	fake := newFakeVL(t)
	fake.hold, fake.entered = make(chan struct{}), make(chan struct{}, 4)
	e := newVisionEnv(t, fake, 5)
	pushTestQuestion(t, e.base, e.token, 1)
	pushTestQuestion(t, e.base, e.token, 2)
	agentHdr := map[string]string{"Authorization": "Bearer " + e.token}

	peer := registerAccount(t, e.ts, "approvalpeer")
	if r, raw := doReq(t, peer, "POST", e.base+"/join", `{}`, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("join: %d %s", r.StatusCode, raw)
	}
	r, raw := doMultipartUpload(t, peer, e.base+"/sources", "file", "peer.png", pngLabel("peer"), nil)
	var up struct {
		ID       string `json:"id"`
		Approved bool   `json:"approved"`
	}
	_ = json.Unmarshal(raw, &up)
	if r.StatusCode != http.StatusCreated || up.Approved {
		t.Fatalf("peer upload: %d %s", r.StatusCode, raw)
	}
	waitSignal(t, fake.entered, "the vision call to start")
	if r, raw := doReq(t, e.owner, "POST", e.base+"/sources/"+up.ID+"/approve", `{}`, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("approve: %d %s", r.StatusCode, raw)
	}
	close(fake.hold)
	e.wait()
	r2, raw2 := doReq(t, &http.Client{}, "GET", e.base+"/wait?timeout=1", nil, agentHdr)
	var wr room.WaitResult
	_ = json.Unmarshal(raw2, &wr)
	if r2.StatusCode != http.StatusOK || wr.Event != "source_added" || wr.SourceAdded == nil || wr.SourceAdded.SourceID != up.ID {
		t.Fatalf("approved-mid-conversion source was never announced: %d %s", r2.StatusCode, raw2)
	}
}

// --- 10. error messages ---------------------------------------------------------------------

func TestIndexErrorDoesNotLeakInternals(t *testing.T) {
	fake := newFakeVL(t)
	fake.fail = true
	e := newVisionEnv(t, fake, 5)
	e.upload(t, "leak.png", pngLabel("leak"), nil)
	e.wait()
	s := e.source(t, "leak.png")
	for _, bad := range []string{fake.srv.URL, "127.0.0.1", e.root, filepath.ToSlash(e.root), "HTTP 500", "down"} {
		if strings.Contains(s.IndexError, bad) {
			t.Errorf("index_error %q leaks %q", s.IndexError, bad)
		}
	}
	if !strings.Contains(s.IndexError, "vision conversion failed") {
		t.Errorf("index_error = %q", s.IndexError)
	}
}

// --- 11. retries ----------------------------------------------------------------------------

func TestFailedImageRetriesAreCappedAcrossRestarts(t *testing.T) {
	fake := newFakeVL(t)
	fake.fail = true
	e := newVisionEnv(t, fake, 5)
	e.upload(t, "retry.png", pngLabel("retry"), nil)
	e.wait()
	for i := 0; i < 6; i++ {
		e.srv = e.newServer(t, fake, 5)
		e.srv.ResumeSourceIndexing()
		e.wait()
	}
	var attempts int
	_ = e.db.SQL().QueryRow(`SELECT convert_attempts FROM sources WHERE filename = 'retry.png'`).Scan(&attempts)
	if attempts != maxConvertAttempts {
		t.Errorf("attempts = %d after repeated restarts, want the cap %d", attempts, maxConvertAttempts)
	}
	if s := e.source(t, "retry.png"); s.IndexStatus != "failed" {
		t.Errorf("status = %q", s.IndexStatus)
	}
}

// doMultipartFields POSTs a multipart body holding only plain form fields.
func doMultipartFields(t *testing.T, c *http.Client, urlStr string, fields map[string]string) (*http.Response, []byte) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, v := range fields {
		_ = mw.WriteField(k, v)
	}
	_ = mw.Close()
	req, _ := http.NewRequest("POST", urlStr, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw
}
