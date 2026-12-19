package server

import (
	"archive/zip"
	"bytes"
	"fmt"
	"mime/multipart"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// Jobs run round-robin across rooms: a room with a long backlog cannot starve a small one.
func TestConvertQueueRoundRobinAcrossRooms(t *testing.T) {
	var mu sync.Mutex
	var order []string
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	q := newConvertQueue(1, func(j convertJob) {
		if j.sourceID == "a0" {
			started <- struct{}{}
			<-gate
		}
		mu.Lock()
		order = append(order, j.sourceID)
		mu.Unlock()
	})
	q.enqueue(convertJob{kind: jobImage, roomID: "A", sourceID: "a0"})
	<-started // a0 is running; everything below queues up behind it
	for i := 1; i <= 4; i++ {
		q.enqueue(convertJob{kind: jobImage, roomID: "A", sourceID: fmt.Sprintf("a%d", i)})
	}
	q.enqueue(convertJob{kind: jobImage, roomID: "B", sourceID: "b1"})
	q.enqueue(convertJob{kind: jobImage, roomID: "B", sourceID: "b2"})
	q.enqueue(convertJob{kind: jobImage, roomID: "C", sourceID: "c1"})
	if q.enqueue(convertJob{kind: jobImage, roomID: "A", sourceID: "a1"}) {
		t.Error("a source already queued was enqueued twice")
	}
	close(gate)
	q.wait()
	if got, want := strings.Join(order, " "), "a0 a1 b1 c1 a2 b2 a3 a4"; got != want {
		t.Errorf("order = %s, want %s", got, want)
	}
}

// A whole folder of images is accepted at once (no skips past 50) and drained by the queue.
func TestManyImagesQueueInsteadOfBeingRejected(t *testing.T) {
	fake := newFakeVL(t)
	fake.hold = make(chan struct{})
	e := newVisionEnv(t, fake, 5)
	const n = 120
	for i := 0; i < n; i++ {
		status, dto := e.upload(t, fmt.Sprintf("img%03d.png", i), pngLabel(fmt.Sprintf("img%03d", i)), nil)
		if status != http.StatusCreated {
			t.Fatalf("image %d = %d %v, want 201", i, status, dto)
		}
		if dto["index_status"] != "converting" {
			t.Fatalf("image %d status = %v, want converting", i, dto["index_status"])
		}
	}
	close(fake.hold)
	e.wait()
	srcs, _ := e.list(t)
	if len(srcs) != n {
		t.Fatalf("listed %d sources, want %d", len(srcs), n)
	}
	for _, s := range srcs {
		if s.IndexStatus == "converting" || s.IndexStatus == "failed" || s.ChunkCount == 0 {
			t.Errorf("%s: status %q chunks %d", s.Filename, s.IndexStatus, s.ChunkCount)
		}
	}
}

// A model that keeps answering with a placeholder gets one strict retry; the result is stored,
// flagged, its original is kept and it is not cached.
func TestPlaceholderConversionIsStoredFlagged(t *testing.T) {
	fake := newFakeVL(t)
	fake.override = func(labels []string) string {
		if strings.Contains(labels[0], "bad") {
			return "# Matrix\n\n$$...$$"
		}
		return "# Fine\n\nreal text"
	}
	e := newVisionEnv(t, fake, 5)
	if status, _ := e.upload(t, "bad.png", pngLabel("bad"), nil); status != http.StatusCreated {
		t.Fatal(status)
	}
	if status, _ := e.upload(t, "good.png", pngLabel("good"), nil); status != http.StatusCreated {
		t.Fatal(status)
	}
	e.wait()
	if n := fake.callCount(); n != 3 { // bad: first try + one strict retry; good: one call
		t.Errorf("vision calls = %d, want 3", n)
	}
	r, raw := doReq(t, e.owner, "GET", e.base+"/sources", nil, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("list: %d", r.StatusCode)
	}
	body := string(raw)
	if strings.Count(body, `"conversion_flag"`) != 1 {
		t.Errorf("want exactly the bad source flagged: %s", body)
	}
	bad, good := e.source(t, "bad.png"), e.source(t, "good.png")
	if bad.IndexStatus == "converting" || bad.ChunkCount == 0 {
		t.Errorf("flagged source not stored: %+v", bad)
	}
	if !strings.Contains(e.markdown(t, bad.ID), "# Matrix") {
		t.Error("flagged Markdown not kept")
	}
	if files := e.storedFiles(t); len(files) != 1 {
		t.Errorf("stored files = %v, want only the flagged source's original", files)
	}
	if bad.ByteSize < 50 || good.ByteSize >= bad.ByteSize {
		t.Errorf("byte sizes bad=%d good=%d: the flagged source should still count its original", bad.ByteSize, good.ByteSize)
	}
}

func storedZip(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range files {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(data)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// bigPNG is a decodable PNG padded after its IEND chunk to n bytes (cheap to ingest).
func bigPNG(n int, seed string) []byte {
	return append(pngLabel(seed), bytes.Repeat([]byte{'p'}, n)...)
}

// The 25 MiB per-upload cap does not apply to a .zip (its limit is 90 MiB); other files keep it.
func TestZipUploadCapIs90MiB(t *testing.T) {
	e := newVisionEnv(t, nil, 5)
	zipData := storedZip(t, map[string][]byte{
		"a.png": bigPNG(13<<20, "a"),
		"b.png": bigPNG(13<<20, "b"),
	})
	if len(zipData) <= 25<<20 {
		t.Fatalf("test zip is only %d bytes", len(zipData))
	}
	status, dto := e.upload(t, "notes.zip", zipData, nil)
	if status != http.StatusCreated || dto["added_count"] != float64(2) {
		t.Fatalf("26 MiB zip = %d %v, want 201 with 2 added", status, dto)
	}
	if status, _ := e.upload(t, "big.png", bigPNG(26<<20, "big"), nil); status != http.StatusRequestEntityTooLarge {
		t.Errorf("26 MiB .png = %d, want 413", status)
	}
	if status, _ := e.upload(t, "huge.zip", bytes.Repeat([]byte{'x'}, 91<<20), nil); status != http.StatusRequestEntityTooLarge {
		t.Errorf("91 MiB zip = %d, want 413", status)
	}
}

// The unpack slot is decided from the sanitized name, the one that dispatches: names that only
// become ".zip" after sanitizing (trailing dots/spaces) must not skip it.
func TestZipSlotCannotBeDodgedWithTrickyNames(t *testing.T) {
	e := newZipEnv(t, false)
	z := makeZip(t, zEntry{name: "a.md", data: []byte("# A\nslot dodge")})
	for _, name := range []string{"x.zip.", "x.zip ", "x.zip..", " x.ZIP. "} {
		for i := 0; i < cap(zipSlots); i++ {
			zipSlots <- struct{}{}
		}
		resp, raw := doMultipartUpload(t, e.client, e.url, "file", name, z, nil)
		for i := 0; i < cap(zipSlots); i++ {
			<-zipSlots
		}
		if resp.StatusCode != http.StatusTooManyRequests {
			t.Errorf("%q with all slots held = %d %s, want 429", name, resp.StatusCode, raw)
		}
	}
	if srcs, _ := e.db.ListRoomSources(e.roomID); len(srcs) != 0 {
		t.Fatalf("refused uploads ingested %d sources", len(srcs))
	}
	// With a free slot the same name works as a zip.
	if resp, raw := doMultipartUpload(t, e.client, e.url, "file", "x.zip.", z, nil); resp.StatusCode != http.StatusCreated {
		t.Errorf("x.zip. with a free slot = %d %s, want 201", resp.StatusCode, raw)
	}
}

func postParts(t *testing.T, e *zipEnv, parts func(mw *multipart.Writer)) (int, string) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	parts(mw)
	_ = mw.Close()
	req, _ := http.NewRequest("POST", e.url, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var raw bytes.Buffer
	_, _ = raw.ReadFrom(resp.Body)
	return resp.StatusCode, raw.String()
}

// Form fields may arrive before or after the file part.
func TestUploadFieldsBeforeFile(t *testing.T) {
	e := newZipEnv(t, false)
	status, raw := postParts(t, e, func(mw *multipart.Writer) {
		_ = mw.WriteField("tag", "practice_exam")
		fw, _ := mw.CreateFormFile("file", "exam.md")
		_, _ = fw.Write([]byte("# Exam\nfields first"))
	})
	if status != http.StatusCreated || !strings.Contains(raw, `"tag":"practice_exam"`) {
		t.Fatalf("tag before file = %d %s", status, raw)
	}
	status, raw = postParts(t, e, func(mw *multipart.Writer) {
		_ = mw.WriteField("tag", "bogus")
		fw, _ := mw.CreateFormFile("file", "bad.md")
		_, _ = fw.Write([]byte("# Bad\nwrong tag"))
	})
	if status != http.StatusBadRequest {
		t.Fatalf("invalid tag before file = %d %s, want 400", status, raw)
	}
	status, raw = postParts(t, e, func(mw *multipart.Writer) {
		_ = mw.WriteField("tag", "notes")
	})
	if status != http.StatusBadRequest || !strings.Contains(raw, "missing multipart file field") {
		t.Fatalf("no file part = %d %s, want 400 missing file", status, raw)
	}
	status, raw = postParts(t, e, func(mw *multipart.Writer) {
		fw, _ := mw.CreateFormFile("file", "empty.md")
		_, _ = fw.Write(nil)
	})
	if status != http.StatusBadRequest || !strings.Contains(raw, "empty") {
		t.Fatalf("empty file = %d %s, want 400 empty", status, raw)
	}
}
