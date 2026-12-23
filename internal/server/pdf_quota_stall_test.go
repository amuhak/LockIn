package server

import (
	"bytes"
	"fmt"
	"image"
	"image/png"
	"math/rand"
	"mime/multipart"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/amuhak/lockin/internal/library"
)

// Suspected stall: two big PDFs uploaded together each hold quota (raw bytes + page images) until
// converted to Markdown, so neither can finish. The browser (ui/app.js uploadOneSourceFile)
// creates the source with quota waits, then uploads page batches with {quota:false}: a page
// batch that is refused for quota is never waited on; the browser POSTs abort=1 and the PDF
// settles on its text layer, releasing its pages. These tests drive that exact sequence.

var (
	noisePNGOnce sync.Once
	noisePNGData []byte
)

// noisePage is a decodable ~64 KiB PNG (incompressible pixels) labelled after IEND, so a page
// costs real quota while the fake vision model still sees a short label.
func noisePage(label string) []byte {
	noisePNGOnce.Do(func() {
		img := image.NewRGBA(image.Rect(0, 0, 128, 128))
		rand.New(rand.NewSource(1)).Read(img.Pix)
		var buf bytes.Buffer
		_ = png.Encode(&buf, img)
		noisePNGData = buf.Bytes()
	})
	return append(append([]byte(nil), noisePNGData...), label...)
}

func (e *visionEnv) abortPages(t *testing.T, id string) int {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("abort", "1")
	_ = mw.Close()
	req, _ := http.NewRequest("POST", e.base+"/sources/"+id+"/pages", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := e.owner.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// anyConverting is the browser's roomHasConversions().
func (e *visionEnv) anyConverting(t *testing.T) bool {
	srcs, _ := e.list(t)
	for _, s := range srcs {
		if s.IndexStatus == "converting" {
			return true
		}
	}
	return false
}

type twoPDFs struct {
	e          *visionEnv
	ids        [2]string
	names      [2]string
	pagesTotal int
}

const (
	quotaHeadroom = 1280 << 10 // quota left for the two PDFs: their page images (~1.5 MiB) cannot both fit
	pdfPages      = 12
	pdfBatch      = 3
)

// startTwoPDFs fills the room to quotaHeadroom below the quota and creates two PDFs that
// announce pdfPages pages each. scanned PDFs have no text layer.
func startTwoPDFs(t *testing.T, scanned bool) (*twoPDFs, *fakeVL) {
	fake := newFakeVL(t)
	e := newVisionEnv(t, fake, 5)
	e.fillRoom(t, library.MaxRoomQuotaBytes-quotaHeadroom)
	p := &twoPDFs{e: e, names: [2]string{"a.pdf", "b.pdf"}, pagesTotal: pdfPages}
	for i, name := range p.names {
		layer := fmt.Sprintf(`[{"page":1,"text":"text layer of %s"}]`, name)
		if scanned {
			layer = "[]"
		}
		raw := append([]byte("%PDF-1.4 "+name), bytes.Repeat([]byte{'x'}, 10<<10)...)
		status, dto := e.upload(t, name, raw, map[string]string{"page_count": fmt.Sprint(pdfPages), "extracted_pages": layer})
		if status != http.StatusCreated {
			t.Fatalf("create %s: %d %v", name, status, dto)
		}
		p.ids[i] = dto["id"].(string)
	}
	return p, fake
}

func TestTwoBigPDFsDoNotStallOnPageQuota(t *testing.T) {
	for _, scanned := range []bool{false, true} {
		name := map[bool]string{false: "text layer", true: "scanned"}[scanned]
		t.Run(name, func(t *testing.T) {
			p, fake := startTwoPDFs(t, scanned)
			e := p.e
			quota := int64(library.MaxRoomQuotaBytes)
			if !e.anyConverting(t) {
				t.Fatal("setup: both PDFs should be converting")
			}

			// A third PDF that does not fit while the other two hold quota: the browser would wait
			// (they are converting). Its creation holds nothing, so waiting on it cannot deadlock.
			free := quota - e.used(t)
			third := append([]byte("%PDF-1.4 third"), bytes.Repeat([]byte{'y'}, int(free))...)
			if status, _ := e.upload(t, "c.pdf", third, map[string]string{"page_count": "2", "extracted_pages": "[]"}); status != http.StatusRequestEntityTooLarge {
				t.Fatalf("third PDF while the room is full = %d, want 413", status)
			}

			// Interleave page batches of the two PDFs like two parallel browser uploads. A refused
			// batch is handled like uploadOneSourceFile does: no waiting, abort, text layer.
			next := [2]int{1, 1}
			done := [2]bool{}
			refused := [2]bool{}
			for round := 0; !(done[0] && done[1]); round++ {
				if round > 100 {
					t.Fatalf("page upload did not finish: next=%v done=%v refused=%v", next, done, refused)
				}
				for i := range p.ids {
					if done[i] {
						continue
					}
					var files [][]byte
					for n := next[i]; n < next[i]+pdfBatch && n <= pdfPages; n++ {
						files = append(files, noisePage(fmt.Sprintf("%c%d", 'A'+i, n)))
					}
					code, body := e.pdfPagesBatch(t, p.ids[i], next[i], files...)
					switch code {
					case http.StatusOK:
						next[i] += len(files)
						done[i] = next[i] > pdfPages
					case http.StatusRequestEntityTooLarge:
						if !strings.Contains(body, "quota") {
							t.Fatalf("%s: 413 that is not about quota: %s", p.names[i], body)
						}
						refused[i], done[i] = true, true
						if got := e.abortPages(t, p.ids[i]); got != http.StatusOK {
							t.Fatalf("abort %s = %d", p.names[i], got)
						}
					default:
						t.Fatalf("%s batch at page %d: %d %s", p.names[i], next[i], code, body)
					}
					if used := e.used(t); used > quota {
						t.Fatalf("room over quota: %d > %d", used, quota)
					}
				}
			}
			e.wait()

			if refused[0] == refused[1] {
				t.Fatalf("expected exactly one PDF to hit the page quota, got refused=%v", refused)
			}
			if e.anyConverting(t) {
				srcs, _ := e.list(t)
				t.Fatalf("a PDF is still converting after both uploads ended: %+v", srcs)
			}
			for i, n := range p.names {
				s := e.source(t, n)
				switch {
				case !refused[i]:
					if s.IndexStatus != "ready" {
						t.Errorf("%s (fit) = %+v, want ready via vision", n, s)
					}
					if md := e.markdown(t, p.ids[i]); !strings.Contains(md, fmt.Sprintf("Content of %c12", 'A'+i)) {
						t.Errorf("%s was not converted from its page images", n)
					}
				case scanned:
					if s.IndexStatus != "failed" {
						t.Errorf("%s (refused, no text layer) = %+v, want failed", n, s)
					}
				default:
					if s.IndexStatus != "ready" || s.ChunkCount == 0 {
						t.Errorf("%s (refused) = %+v, want ready on its text layer", n, s)
					}
					if s.ConversionFlag == "" {
						t.Errorf("%s fell back to its text layer without telling the user", n)
					}
					if md := e.markdown(t, p.ids[i]); !strings.Contains(md, "text layer of "+n) {
						t.Errorf("%s markdown = %q", n, md)
					}
				}
				if have, _, _ := e.store.PagesPresent(e.roomID, p.ids[i]); len(have) != 0 {
					t.Errorf("%s left %d page images on disk", n, len(have))
				}
			}
			if fake.callCount() == 0 {
				t.Error("the PDF that fit was never sent to the vision model")
			}

			// With both settled, the quota the PDFs held is back: the third one now fits.
			if status, dto := e.upload(t, "c.pdf", third, map[string]string{"page_count": "2", "extracted_pages": "[]"}); status != http.StatusCreated {
				t.Errorf("third PDF after the others settled = %d %v, want 201", status, dto)
			}
		})
	}
}

// If the browser waited on a page-quota refusal instead of aborting, two PDFs could block each
// other for good: every retry is refused while both hold their pages. This is why page batches
// pass {quota:false}. The server's backstop still ends it: a PDF with no page activity settles
// on its text layer (stalledUploadTimeout) and frees the room.
func TestTwoBigPDFsWaitingOnPageQuotaOnlyEndViaStallTimeout(t *testing.T) {
	p, _ := startTwoPDFs(t, false)
	e := p.e
	// Fill the room to the brim with pages of both PDFs.
	next := [2]int{1, 1}
	stuck := [2]bool{}
	for !(stuck[0] && stuck[1]) {
		for i := range p.ids {
			if stuck[i] {
				continue
			}
			code, _ := e.pdfPagesBatch(t, p.ids[i], next[i], noisePage(fmt.Sprintf("%c%d", 'A'+i, next[i])))
			if code == http.StatusRequestEntityTooLarge {
				stuck[i] = true
			} else if code == http.StatusOK {
				next[i]++
			} else {
				t.Fatalf("batch: %d", code)
			}
		}
	}
	// Both are incomplete and both are refused, however often they retry.
	for i := range p.ids {
		if next[i] > pdfPages {
			t.Fatalf("%s completed; the scenario needs both incomplete", p.names[i])
		}
		for try := 0; try < 3; try++ {
			if code, _ := e.pdfPagesBatch(t, p.ids[i], next[i], noisePage("retry")); code != http.StatusRequestEntityTooLarge {
				t.Fatalf("retry %d of %s = %d, want 413 (deadlocked on each other)", try, p.names[i], code)
			}
		}
	}
	if !e.anyConverting(t) {
		t.Fatal("both PDFs should still be converting")
	}

	old := stalledUploadTimeout
	stalledUploadTimeout = 0
	defer func() { stalledUploadTimeout = old }()
	e.list(t) // listing settles stalled uploads
	e.wait()
	if e.anyConverting(t) {
		srcs, _ := e.list(t)
		t.Fatalf("stalled PDFs were not settled: %+v", srcs)
	}
	for _, n := range p.names {
		if s := e.source(t, n); s.IndexStatus != "ready" || s.ChunkCount == 0 {
			t.Errorf("%s = %+v, want ready on its text layer", n, s)
		}
	}
	if used := e.used(t); used >= library.MaxRoomQuotaBytes-quotaHeadroom+(100<<10) {
		t.Errorf("quota not released after settling: used %d", used)
	}
}
