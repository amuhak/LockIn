package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/amuhak/lockin/internal/room"
)

type capsSnap struct {
	IsHost    bool           `json:"is_host"`
	CanUpload bool           `json:"can_upload"`
	CanSteer  bool           `json:"can_steer"`
	Me        *room.UserView `json:"me"`
}

func decodeCaps(t *testing.T, raw []byte) capsSnap {
	t.Helper()
	var s capsSnap
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("decode snapshot: %v (%s)", err, string(raw))
	}
	return s
}

func serveWithCookie(srv *Server, method, target, remote, body string, c *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	if body != "" {
		req = httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	req.RemoteAddr = remote
	if c != nil {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// Regression for #42: public state exposes per-caller is_host/can_upload/can_steer that match
// the server's own upload and directive gates (local-mode LAN players are guest identities).
func TestPublicStateCapabilitiesPerRole(t *testing.T) {
	env := setupTestServer(t, false, room.Config{})
	base := "/api/r/" + env.roomID

	op := serveFrom(env.srv, "POST", base+"/join", "127.0.0.1:41000", `{"display_name":"Operator"}`, nil)
	opCookie := deviceCookie(t, op)
	peer := serveFrom(env.srv, "POST", base+"/join", "192.168.1.50:41001", `{"display_name":"LanPeer"}`, nil)
	peerCookie := deviceCookie(t, peer)

	opSnap := decodeCaps(t, serveWithCookie(env.srv, "GET", base+"/snapshot", "127.0.0.1:41000", "", opCookie).Body.Bytes())
	if !opSnap.IsHost || !opSnap.CanUpload || !opSnap.CanSteer {
		t.Fatalf("local operator caps = %+v, want host/upload/steer", opSnap)
	}
	peerSnap := decodeCaps(t, serveWithCookie(env.srv, "GET", base+"/snapshot", "192.168.1.50:41001", "", peerCookie).Body.Bytes())
	if peerSnap.IsHost || peerSnap.CanUpload || !peerSnap.CanSteer {
		t.Fatalf("LAN player caps = %+v, want !host !upload steer", peerSnap)
	}
	// can_upload=false must match the server's actual verdict.
	if rec := serveWithCookie(env.srv, "POST", base+"/sources", "192.168.1.50:41001", "", peerCookie); rec.Code != http.StatusForbidden {
		t.Fatalf("LAN player upload: want 403 matching can_upload=false, got %d %s", rec.Code, rec.Body.String())
	} else if !strings.Contains(rec.Body.String(), "uploads are limited to the host in this room") || strings.Contains(rec.Body.String(), "guest") {
		// Regression: a non-guest-role player must not be told "guest uploads are disabled".
		t.Fatalf("LAN player upload message = %s, want host-only wording", rec.Body.String())
	}

	// Hosted: owner is host; signed-in classmate may upload/steer; guest-link joiner may not.
	srv, ts := newHostedTestServer(t)
	owner := registerAccount(t, ts, "capsowner")
	rm := newHostedRoom(t, srv, ts, owner, "Caps Room", true)
	classmate := registerAccount(t, ts, "capsmate")
	guest := newClientWithJar(t)
	if r, raw := doReq(t, guest, "POST", rm.roomBase+"/join", map[string]string{"display_name": "LinkGuest"}, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("guest join: %d %s", r.StatusCode, string(raw))
	}
	if r, _ := doReq(t, classmate, "GET", rm.roomBase+"/meta", nil, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("classmate meta: %d", r.StatusCode)
	}
	for name, tc := range map[string]struct {
		c                      *http.Client
		host, upload, steering bool
	}{
		"owner":     {owner, true, true, true},
		"classmate": {classmate, false, true, true},
		"guest":     {guest, false, false, false},
	} {
		_, raw := doReq(t, tc.c, "GET", rm.roomBase+"/snapshot", nil, nil)
		s := decodeCaps(t, raw)
		if s.IsHost != tc.host || s.CanUpload != tc.upload || s.CanSteer != tc.steering {
			t.Fatalf("%s caps = host:%v upload:%v steer:%v, want %v/%v/%v", name, s.IsHost, s.CanUpload, s.CanSteer, tc.host, tc.upload, tc.steering)
		}
	}
	if r, _ := doReq(t, guest, "POST", rm.roomBase+"/directives", `{"text":"harder"}`, nil); r.StatusCode != http.StatusForbidden {
		t.Fatalf("guest directive: want 403 matching can_steer=false, got %d", r.StatusCode)
	}
}

// Regression for #37: /draft after /lockin is 409 until POST /unlock; unlock is member-only.
func TestDraftRejectedAfterLockInUntilUnlock(t *testing.T) {
	env := setupTestServer(t, false, room.Config{})
	base := env.ts.URL + "/api/r/" + env.roomID
	p1 := newClientWithJar(t)
	p2 := newClientWithJar(t)
	for name, c := range map[string]*http.Client{"Ada": p1, "Bob": p2} {
		if r, raw := doReq(t, c, "POST", base+"/join", map[string]string{"display_name": name}, nil); r.StatusCode != http.StatusOK {
			t.Fatalf("join %s: %d %s", name, r.StatusCode, string(raw))
		}
	}
	pushTestQuestion(t, base, env.token, 1)

	mustStatus := func(c *http.Client, path, body string, want int) {
		t.Helper()
		if r, raw := doReq(t, c, "POST", base+path, body, nil); r.StatusCode != want {
			t.Fatalf("POST %s %s: want %d, got %d %s", path, body, want, r.StatusCode, string(raw))
		}
	}
	mustStatus(p1, "/draft", `{"value":"5"}`, http.StatusOK)
	mustStatus(p1, "/lockin", `{"value":"7"}`, http.StatusOK)
	mustStatus(p1, "/draft", `{"value":"9"}`, http.StatusConflict)
	mustStatus(p1, "/lockin", `{"value":"9"}`, http.StatusConflict)
	mustStatus(newClientWithJar(t), "/unlock", `{}`, http.StatusUnauthorized)
	mustStatus(p1, "/unlock", `{}`, http.StatusOK)
	mustStatus(p1, "/draft", `{"value":"9"}`, http.StatusOK)

	_, raw := doReq(t, p1, "GET", base+"/snapshot", nil, nil)
	var snap struct {
		MySubmission *room.SubmissionView `json:"my_submission"`
	}
	_ = json.Unmarshal(raw, &snap)
	if snap.MySubmission == nil || snap.MySubmission.IsLockedIn || snap.MySubmission.Value != "9" {
		t.Fatalf("after unlock+draft want unlocked draft 9, got %+v", snap.MySubmission)
	}
}
