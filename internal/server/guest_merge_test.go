package server

import (
	"net/http"
	"strings"
	"testing"
)

func guestLogin(t *testing.T, f guestInTwoRooms, c *http.Client, username, password string, merge bool, want int) string {
	t.Helper()
	r, raw := doReq(t, c, "POST", f.ts.URL+"/api/auth/login", map[string]any{
		"username": username, "password": password, "merge_guest": merge,
	}, nil)
	if r.StatusCode != want {
		t.Fatalf("login %s: want %d, got %d %s", username, want, r.StatusCode, raw)
	}
	return string(raw)
}

func TestLoginMergesGuest(t *testing.T) {
	f := newGuestInTwoRooms(t)
	accountID := f.register(t, newClientWithJar(t), "sam", testInvite, false, http.StatusCreated)

	// Answer in a live room as the guest, then merge while that question is still open.
	pushTestQuestion(t, f.a.roomBase, f.a.token, 1)
	_, raw := doReq(t, f.guest, "GET", f.a.roomBase+"/snapshot", nil, nil)
	if !strings.Contains(string(raw), `"state":"ACTIVE"`) {
		t.Fatalf("question not live: %s", raw)
	}
	if r, raw := doReq(t, f.guest, "POST", f.a.roomBase+"/draft", map[string]any{"value": "27"}, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("draft: %d %s", r.StatusCode, raw)
	}

	guestLogin(t, f, f.guest, "sam", "wrong-password", true, http.StatusUnauthorized)
	if role, _ := roleIn(t, f.guest, f.a.roomBase); role != "guest" {
		t.Fatalf("a failed login must leave the guest alone, got %s", role)
	}
	if out := guestLogin(t, f, f.guest, "sam", "password123", true, http.StatusOK); !strings.Contains(out, `"guest_merged":true`) {
		t.Fatalf("not merged: %s", out)
	}
	if n := masteryRooms(t, f.guest, f.ts.URL); n != 2 {
		t.Fatalf("want progress in 2 rooms, got %d", n)
	}
	for _, r := range []hostedRoomFixture{f.a, f.b} {
		if role, _ := roleIn(t, f.guest, r.roomBase); role != "player" {
			t.Fatalf("role in %s: %s", r.roomID, role)
		}
		names := memberNames(t, f.guest, r.roomBase)
		if _, lingers := names[f.id]; lingers || names[accountID] == "" {
			t.Fatalf("%s players after merge: %v", r.roomID, names)
		}
	}
	if _, raw := doReq(t, f.guest, "GET", f.a.roomBase+"/snapshot", nil, nil); !strings.Contains(string(raw), `"27"`) {
		t.Fatalf("draft in the live question was lost: %s", raw)
	}
	if r, raw := doReq(t, f.guest, "POST", f.a.roomBase+"/reveal", nil, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("reveal after merge: %d %s", r.StatusCode, raw)
	}

	// Asking again as an account changes nothing.
	if out := guestLogin(t, f, f.guest, "sam", "password123", true, http.StatusOK); !strings.Contains(out, `"guest_merged":false`) {
		t.Fatalf("second merge: %s", out)
	}
}

func TestLoginWithoutMergeLeavesGuest(t *testing.T) {
	f := newGuestInTwoRooms(t)
	f.register(t, newClientWithJar(t), "sam", testInvite, false, http.StatusCreated)
	guestLogin(t, f, f.guest, "sam", "password123", false, http.StatusOK)
	if n := masteryRooms(t, f.guest, f.ts.URL); n != 0 {
		t.Fatalf("answering no still moved progress (%d rooms)", n)
	}
	if u, err := f.srv.db.GetUser(f.id); err != nil || !u.IsGuest {
		t.Fatalf("guest should still exist: %v %v", u, err)
	}
}
