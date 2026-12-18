package server

import (
	"encoding/json"
	"net/http"
	"testing"
)

// Uploaded sources report a processing status: text is ready at once in a room without a
// built-in AI, and an image with no vision model is flagged as unread instead of "enabled".
func TestSourceIndexStatusInList(t *testing.T) {
	srv, ts := newHostedTestServer(t)
	owner := registerAccount(t, ts, "statusowner")
	rm := newHostedRoom(t, srv, ts, owner, "Status", true)
	if r, raw := doReq(t, owner, "POST", rm.roomBase+"/join", `{}`, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("join: %d %s", r.StatusCode, raw)
	}

	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89")
	for name, data := range map[string][]byte{
		"notes.md": []byte("# Eigenvalues\nAn eigenvector v of A satisfies Av = lambda v for some scalar lambda."),
		"pic.png":  png,
	} {
		if r, raw := doMultipartUpload(t, owner, rm.roomBase+"/sources", "file", name, data, nil); r.StatusCode >= 300 {
			t.Fatalf("upload %s: %d %s", name, r.StatusCode, raw)
		}
	}

	r, raw := doReq(t, owner, "GET", rm.roomBase+"/sources", nil, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("list: %d %s", r.StatusCode, raw)
	}
	var res struct {
		Sources []struct {
			Filename    string `json:"filename"`
			IndexStatus string `json:"index_status"`
		} `json:"sources"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"notes.md": "ready", "pic.png": "unread"}
	if len(res.Sources) != len(want) {
		t.Fatalf("got %d sources: %s", len(res.Sources), raw)
	}
	for _, s := range res.Sources {
		if s.IndexStatus != want[s.Filename] {
			t.Errorf("%s: index_status = %q, want %q", s.Filename, s.IndexStatus, want[s.Filename])
		}
	}
}
