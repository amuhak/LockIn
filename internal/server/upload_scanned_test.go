package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/amuhak/lockin/internal/room"
)

// Mostly-scanned PDFs must not index "Page N" heading-only chunks, and the
// uploader must be told that most pages had no extractable text.
func TestUploadMostlyScannedPDFWarnsAndSkipsEmptyPages(t *testing.T) {
	env := setupTestServer(t, false, room.Config{})
	roomBase := env.ts.URL + "/api/r/" + env.roomID

	host := newClientWithJar(t)
	if rJoin, _ := doReq(t, host, "POST", roomBase+"/join", map[string]string{"display_name": "HostScan"}, nil); rJoin.StatusCode != http.StatusOK {
		t.Fatalf("join failed: %d", rJoin.StatusCode)
	}

	pages := `[
		{"page":1,"heading":"Intro","text":"Distance-vector routing converges via Bellman-Ford."},
		{"page":2,"heading":"Page 2","text":""},
		{"page":3,"heading":"Page 3","text":"   "},
		{"page":4,"heading":"Page 4","text":""}
	]`
	resp, raw := doMultipartUpload(t, host, roomBase+"/sources", "file", "scan.pdf", []byte("%PDF-1.4\n%scan"), map[string]string{
		"tag":             "notes",
		"extracted_pages": pages,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload failed: %d %s", resp.StatusCode, raw)
	}
	var out struct {
		ID                string   `json:"id"`
		ChunkCount        int      `json:"chunk_count"`
		EmptyPagesSkipped int      `json:"empty_pages_skipped"`
		Warnings          []string `json:"warnings"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out.EmptyPagesSkipped != 3 || len(out.Warnings) == 0 || !strings.Contains(out.Warnings[0], "3 of 4") {
		t.Fatalf("expected warning about 3 of 4 empty pages, got %s", raw)
	}

	chunks, err := env.db.GetSourceChunks(out.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) != out.ChunkCount || len(chunks) == 0 {
		t.Fatalf("expected %d chunks, got %d", out.ChunkCount, len(chunks))
	}
	for _, c := range chunks {
		if strings.Contains(c.Content, "Page 2") || strings.Contains(c.Content, "Page 4") {
			t.Fatalf("empty scanned page leaked into chunk content: %q", c.Content)
		}
	}
}
