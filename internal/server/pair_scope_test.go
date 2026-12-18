package server

import (
	"encoding/json"
	"net/http"
	"testing"
)

// A device paired into one room acts as that user in that room only; everywhere else it
// reads as signed out (account endpoints, other rooms).
func TestPairClaimIsRoomScoped(t *testing.T) {
	srv, ts := newHostedTestServer(t)
	owner := registerAccount(t, ts, "scopeowner")
	roomA := newHostedRoom(t, srv, ts, owner, "Room A", true)
	roomB := newHostedRoom(t, srv, ts, owner, "Room B", true)

	if r, raw := doReq(t, owner, "POST", roomA.roomBase+"/join", `{}`, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("owner join A: %d %s", r.StatusCode, raw)
	}
	r, raw := doReq(t, owner, "POST", roomA.roomBase+"/pair/create", `{}`, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("pair/create: %d %s", r.StatusCode, raw)
	}
	var pc struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(raw, &pc)

	phone := newClientWithJar(t)
	if r, raw := doReq(t, phone, "POST", roomA.roomBase+"/pair/claim", map[string]string{"code": pc.Code}, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("pair/claim: %d %s", r.StatusCode, raw)
	}

	// Works in its own room, as the owner.
	r, raw = doReq(t, phone, "GET", roomA.roomBase+"/meta", nil, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("meta in room: %d %s", r.StatusCode, raw)
	}
	var meta struct {
		IsHost bool `json:"is_host"`
		Me     *struct {
			ID string `json:"id"`
		} `json:"me"`
	}
	_ = json.Unmarshal(raw, &meta)
	if meta.Me == nil || !meta.IsHost {
		t.Fatalf("paired device should act as the owner in its room: %s", raw)
	}
	if r, raw := doReq(t, phone, "POST", roomA.roomBase+"/presence", `{}`, nil); r.StatusCode == http.StatusUnauthorized || r.StatusCode == http.StatusForbidden {
		t.Fatalf("presence in own room denied: %d %s", r.StatusCode, raw)
	}

	// Denied on account-level endpoints.
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/auth/me"},
		{"GET", "/api/rooms"},
		{"POST", "/api/rooms"},
		{"DELETE", "/api/rooms/" + roomA.roomID},
		{"PATCH", "/api/rooms/" + roomA.roomID + "/settings"},
		{"GET", "/api/me/mastery"},
	} {
		var body any
		if tc.method != "GET" && tc.method != "DELETE" {
			body = map[string]any{"title": "x"}
		}
		r, raw := doReq(t, phone, tc.method, ts.URL+tc.path, body, nil)
		if r.StatusCode != http.StatusUnauthorized && r.StatusCode != http.StatusForbidden {
			t.Fatalf("%s %s with paired device: want 401/403, got %d %s", tc.method, tc.path, r.StatusCode, raw)
		}
	}
	// /api/meta reports no signed-in user.
	r, raw = doReq(t, phone, "GET", ts.URL+"/api/meta", nil, nil)
	var gm struct {
		User any `json:"user"`
	}
	_ = json.Unmarshal(raw, &gm)
	if r.StatusCode != http.StatusOK || gm.User != nil {
		t.Fatalf("/api/meta for paired device: want user=null, got %d %s", r.StatusCode, raw)
	}

	// Denied in another room (even though the owner owns it).
	for _, tc := range []struct{ method, path string }{
		{"GET", "/meta"}, {"POST", "/presence"}, {"POST", "/pair/create"}, {"POST", "/agent-token/rotate"},
	} {
		r, raw := doReq(t, phone, tc.method, roomB.roomBase+tc.path, `{}`, nil)
		if tc.path == "/meta" {
			var m struct {
				IsHost bool `json:"is_host"`
				Me     any  `json:"me"`
			}
			_ = json.Unmarshal(raw, &m)
			if m.IsHost || m.Me != nil {
				t.Fatalf("room B meta leaked identity to paired device: %s", raw)
			}
			continue
		}
		if r.StatusCode != http.StatusUnauthorized && r.StatusCode != http.StatusForbidden {
			t.Fatalf("%s room B%s with paired device: want 401/403, got %d %s", tc.method, tc.path, r.StatusCode, raw)
		}
	}

	// The owner's own session is unaffected.
	if r, raw := doReq(t, owner, "GET", ts.URL+"/api/rooms", nil, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("owner /api/rooms: %d %s", r.StatusCode, raw)
	}
}

// Claiming a code from a browser signed in to a different account must not silently replace that
// account session; the same account claiming its own code keeps its full session.
func TestPairClaimDoesNotHijackSignedInAccount(t *testing.T) {
	srv, ts := newHostedTestServer(t)
	owner := registerAccount(t, ts, "pairowner2")
	other := registerAccount(t, ts, "pairother2")
	room := newHostedRoom(t, srv, ts, owner, "Room", true)
	if r, raw := doReq(t, owner, "POST", room.roomBase+"/join", `{}`, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("owner join: %d %s", r.StatusCode, raw)
	}
	newCode := func() string {
		r, raw := doReq(t, owner, "POST", room.roomBase+"/pair/create", `{}`, nil)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("pair/create: %d %s", r.StatusCode, raw)
		}
		var pc struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(raw, &pc)
		return pc.Code
	}

	if r, raw := doReq(t, other, "POST", room.roomBase+"/pair/claim", map[string]string{"code": newCode()}, nil); r.StatusCode != http.StatusConflict {
		t.Fatalf("claim from another signed-in account: want 409, got %d %s", r.StatusCode, raw)
	}
	if r, raw := doReq(t, other, "GET", ts.URL+"/api/auth/me", nil, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("other account lost its session: %d %s", r.StatusCode, raw)
	}

	if r, raw := doReq(t, owner, "POST", room.roomBase+"/pair/claim", map[string]string{"code": newCode()}, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("owner claiming own code: %d %s", r.StatusCode, raw)
	}
	if r, raw := doReq(t, owner, "GET", ts.URL+"/api/rooms", nil, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("owner session was downgraded to room scope: %d %s", r.StatusCode, raw)
	}
}
