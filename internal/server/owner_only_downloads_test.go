package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestOwnerOnlyDownloads(t *testing.T) {
	srv, ts := newHostedTestServer(t)
	owner := registerAccount(t, ts, "ood_owner")
	member := registerAccount(t, ts, "ood_member")
	fx := newHostedRoom(t, srv, ts, owner, "Owner Only Downloads", true)

	if r, raw := doReq(t, member, "POST", fx.roomBase+"/join", `{}`, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("member join: %d %s", r.StatusCode, raw)
	}
	guest := newClientWithJar(t)
	if r, raw := doReq(t, guest, "POST", fx.roomBase+"/join", map[string]string{"display_name": "LinkGuest"}, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("guest join: %d %s", r.StatusCode, raw)
	}

	r, raw := doMultipartUpload(t, owner, fx.roomBase+"/sources", "file", "notes.txt", []byte("# Lecture\nAIMD halves the window on loss."), map[string]string{"tag": "notes"})
	if r.StatusCode != http.StatusCreated {
		t.Fatalf("owner upload: %d %s", r.StatusCode, raw)
	}
	var src struct {
		ID       string `json:"id"`
		Approved bool   `json:"approved"`
	}
	_ = json.Unmarshal(raw, &src)
	if !src.Approved {
		if r, raw := doReq(t, owner, "POST", fx.roomBase+"/sources/"+src.ID+"/approve", `{}`, nil); r.StatusCode != http.StatusOK {
			t.Fatalf("approve: %d %s", r.StatusCode, raw)
		}
	}

	srcURL := fx.roomBase + "/sources/" + src.ID
	agent := map[string]string{"Authorization": "Bearer " + fx.token}
	type who struct {
		name    string
		c       *http.Client
		headers map[string]string
	}
	get := func(w who, suffix string) (int, string) {
		t.Helper()
		resp, body := doReq(t, w.c, "GET", srcURL+suffix, nil, w.headers)
		return resp.StatusCode, string(body)
	}
	patch := func(c *http.Client, v bool) (*http.Response, []byte) {
		t.Helper()
		return doReq(t, c, "PATCH", ts.URL+"/api/rooms/"+fx.roomID+"/settings", map[string]any{"owner_only_downloads": v}, nil)
	}
	flagInMeta := func(c *http.Client) bool {
		t.Helper()
		_, raw := doReq(t, c, "GET", fx.roomBase+"/meta", nil, nil)
		var m struct {
			OwnerOnlyDownloads bool `json:"owner_only_downloads"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("meta: %v %s", err, raw)
		}
		return m.OwnerOnlyDownloads
	}
	ownerW, memberW, guestW := who{"owner", owner, nil}, who{"member", member, nil}, who{"guest", guest, nil}
	agentW := who{"agent", &http.Client{}, agent}
	suffixes := []string{"", "?format=text"}

	// Default off: every reader can download.
	if flagInMeta(member) {
		t.Fatal("owner_only_downloads must default to false")
	}
	for _, w := range []who{ownerW, memberW, guestW, agentW} {
		for _, sfx := range suffixes {
			if code, body := get(w, sfx); code != http.StatusOK || !strings.Contains(body, "AIMD halves") {
				t.Fatalf("flag off: %s GET %q = %d %s, want 200", w.name, sfx, code, body)
			}
		}
	}

	// Only the owner may change the setting.
	for _, c := range []*http.Client{member, guest} {
		if resp, body := patch(c, true); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("non-owner PATCH = %d %s, want 403", resp.StatusCode, body)
		}
	}
	if flagInMeta(owner) {
		t.Fatal("rejected PATCH changed the flag")
	}
	resp, body := patch(owner, true)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"owner_only_downloads":true`) {
		t.Fatalf("owner PATCH = %d %s", resp.StatusCode, body)
	}
	if !flagInMeta(member) {
		t.Fatal("/meta does not expose owner_only_downloads=true")
	}

	// On: owner and agent still download; member and guest get 403 with the reason.
	for _, w := range []who{ownerW, agentW} {
		for _, sfx := range suffixes {
			if code, body := get(w, sfx); code != http.StatusOK || !strings.Contains(body, "AIMD halves") {
				t.Fatalf("flag on: %s GET %q = %d %s, want 200", w.name, sfx, code, body)
			}
		}
	}
	for _, w := range []who{memberW, guestW} {
		for _, sfx := range suffixes {
			if code, body := get(w, sfx); code != http.StatusForbidden || !strings.Contains(body, "the room owner has disabled source downloads") {
				t.Fatalf("flag on: %s GET %q = %d %s, want 403", w.name, sfx, code, body)
			}
		}
	}
	// Whoever uploaded a file keeps access to that file, and only that file.
	r, raw = doMultipartUpload(t, member, fx.roomBase+"/sources", "file", "mine.txt", []byte("# Mine\nSlow start doubles the window."), map[string]string{"tag": "notes"})
	if r.StatusCode != http.StatusCreated {
		t.Fatalf("member upload: %d %s", r.StatusCode, raw)
	}
	var mine struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &mine)
	mineURL := fx.roomBase + "/sources/" + mine.ID
	if r, raw := doReq(t, member, "GET", mineURL, nil, nil); r.StatusCode != http.StatusOK || !strings.Contains(string(raw), "Slow start") {
		t.Fatalf("flag on: uploader GET own file = %d %s, want 200", r.StatusCode, raw)
	}
	if r, raw := doReq(t, guest, "GET", mineURL, nil, nil); r.StatusCode != http.StatusForbidden {
		t.Fatalf("flag on: guest GET member's file = %d %s, want 403", r.StatusCode, raw)
	}
	// The source list stays visible to members and guests.
	for _, c := range []*http.Client{member, guest} {
		_, raw := doReq(t, c, "GET", fx.roomBase+"/sources", nil, nil)
		if !strings.Contains(string(raw), "notes.txt") {
			t.Fatalf("source list hidden while owner-only: %s", raw)
		}
	}

	// Off again: members can download.
	if resp, body := patch(owner, false); resp.StatusCode != http.StatusOK {
		t.Fatalf("owner PATCH off = %d %s", resp.StatusCode, body)
	}
	if code, body := get(memberW, ""); code != http.StatusOK {
		t.Fatalf("flag off again: member GET = %d %s", code, body)
	}
}

func TestCreateRoomOwnerOnlyDownloads(t *testing.T) {
	_, ts := newHostedTestServer(t)
	owner := registerAccount(t, ts, "ood_creator")
	for _, want := range []bool{false, true} {
		body := map[string]any{"title": "Created Room"}
		if want {
			body["owner_only_downloads"] = true
		}
		r, raw := doReq(t, owner, "POST", ts.URL+"/api/rooms", body, nil)
		if r.StatusCode != http.StatusCreated {
			t.Fatalf("create: %d %s", r.StatusCode, raw)
		}
		var dto struct {
			OwnerOnlyDownloads bool `json:"owner_only_downloads"`
		}
		_ = json.Unmarshal(raw, &dto)
		if dto.OwnerOnlyDownloads != want {
			t.Fatalf("created room owner_only_downloads = %v, want %v", dto.OwnerOnlyDownloads, want)
		}
	}
}
