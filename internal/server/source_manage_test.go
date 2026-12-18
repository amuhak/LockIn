package server

import (
	"encoding/json"
	"net/http"
	"testing"
)

// Regression for #52: enable/disable and delete are allowed for the room host or the source's
// uploader only; approval stays host-only.
func TestSourceEnableDisableHostOrUploader(t *testing.T) {
	srv, ts := newHostedTestServer(t)
	owner := registerAccount(t, ts, "srcowner")
	rm := newHostedRoom(t, srv, ts, owner, "Source Rights", true)
	uploader := registerAccount(t, ts, "srcupload")
	other := registerAccount(t, ts, "srcother")
	for name, c := range map[string]*http.Client{"uploader": uploader, "other": other} {
		if r, raw := doReq(t, c, "POST", rm.roomBase+"/join", `{}`, nil); r.StatusCode != http.StatusOK {
			t.Fatalf("%s join: %d %s", name, r.StatusCode, string(raw))
		}
	}

	upload := func(c *http.Client, name string) string {
		t.Helper()
		r, raw := doMultipartUpload(t, c, rm.roomBase+"/sources", "file", name, []byte("# Notes\nSome text for "+name), map[string]string{"tag": "notes"})
		if r.StatusCode != http.StatusCreated {
			t.Fatalf("upload %s: %d %s", name, r.StatusCode, string(raw))
		}
		var src struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(raw, &src)
		if src.ID == "" {
			t.Fatalf("upload %s returned no id: %s", name, string(raw))
		}
		return src.ID
	}
	hostSrc := upload(owner, "host.txt")
	mySrc := upload(uploader, "mine.txt")

	patch := func(c *http.Client, id string, body map[string]any) int {
		t.Helper()
		r, _ := doReq(t, c, "PATCH", rm.roomBase+"/sources/"+id, body, nil)
		return r.StatusCode
	}
	disable := map[string]any{"enabled": false}
	enable := map[string]any{"enabled": true}

	// Non-host, non-uploader: 403 for both sources.
	if code := patch(other, mySrc, disable); code != http.StatusForbidden {
		t.Fatalf("other disabling uploader's source: want 403, got %d", code)
	}
	if code := patch(other, hostSrc, disable); code != http.StatusForbidden {
		t.Fatalf("other disabling host's source: want 403, got %d", code)
	}
	// Uploader may toggle their own source.
	if code := patch(uploader, mySrc, disable); code != http.StatusOK {
		t.Fatalf("uploader disabling own source: want 200, got %d", code)
	}
	if code := patch(uploader, mySrc, enable); code != http.StatusOK {
		t.Fatalf("uploader enabling own source: want 200, got %d", code)
	}
	// Uploader may not touch the host's source.
	if code := patch(uploader, hostSrc, disable); code != http.StatusForbidden {
		t.Fatalf("uploader disabling host's source: want 403, got %d", code)
	}
	// Host may toggle any source.
	if code := patch(owner, mySrc, disable); code != http.StatusOK {
		t.Fatalf("host disabling member source: want 200, got %d", code)
	}
	if code := patch(owner, hostSrc, disable); code != http.StatusOK {
		t.Fatalf("host disabling own source: want 200, got %d", code)
	}
	// Approval remains host-only, even for the uploader.
	if code := patch(uploader, mySrc, map[string]any{"approved": true}); code != http.StatusForbidden {
		t.Fatalf("uploader approving own source: want 403, got %d", code)
	}

	// Delete follows the same rule: non-uploader non-host is refused, uploader succeeds.
	if r, _ := doReq(t, other, "DELETE", rm.roomBase+"/sources/"+mySrc, nil, nil); r.StatusCode != http.StatusForbidden {
		t.Fatalf("other deleting member source: want 403, got %d", r.StatusCode)
	}
	if r, raw := doReq(t, uploader, "DELETE", rm.roomBase+"/sources/"+mySrc, nil, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("uploader deleting own source: want 200, got %d %s", r.StatusCode, string(raw))
	}
}
