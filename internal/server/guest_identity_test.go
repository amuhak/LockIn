package server

import (
	"encoding/json"
	"net/http"
	"testing"
)

type joinReply struct {
	Me struct {
		ID          string `json:"id"`
		DisplayName string `json:"display_name"`
		Role        string `json:"role"`
	} `json:"me"`
}

func guestJoin(t *testing.T, c *http.Client, base, name string, want int) joinReply {
	t.Helper()
	r, raw := doReq(t, c, "POST", base+"/join", map[string]string{"display_name": name}, nil)
	if r.StatusCode != want {
		t.Fatalf("join %s as %q: want %d, got %d %s", base, name, want, r.StatusCode, raw)
	}
	var out joinReply
	_ = json.Unmarshal(raw, &out)
	return out
}

func memberNames(t *testing.T, c *http.Client, base string) map[string]string {
	t.Helper()
	_, raw := doReq(t, c, "GET", base+"/snapshot", nil, nil)
	var snap struct {
		Players []struct {
			ID   string `json:"id"`
			Name string `json:"display_name"`
		} `json:"players"`
	}
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, p := range snap.Players {
		out[p.ID] = p.Name
	}
	return out
}

// A guest who opens a second room keeps the same user, so the first room's progress is not
// orphaned behind a replaced cookie.
func TestGuestKeepsOneIdentityAcrossRooms(t *testing.T) {
	srv, ts := newHostedTestServer(t)
	owner := registerAccount(t, ts, "owner")
	a := newHostedRoom(t, srv, ts, owner, "Room A", true)
	b := newHostedRoom(t, srv, ts, owner, "Room B", true)

	guest := newClientWithJar(t)
	inA := guestJoin(t, guest, a.roomBase, "Sam", http.StatusOK)
	inB := guestJoin(t, guest, b.roomBase, "Sam", http.StatusOK)
	if inA.Me.ID != inB.Me.ID || inB.Me.Role != "guest" {
		t.Fatalf("second room made a new identity: %+v vs %+v", inA.Me, inB.Me)
	}
	if again := guestJoin(t, guest, a.roomBase, "Sam", http.StatusOK); again.Me.ID != inA.Me.ID {
		t.Fatalf("first room lost the guest: %+v", again.Me)
	}

	_, raw := doReq(t, guest, "GET", ts.URL+"/api/meta", nil, nil)
	var meta struct {
		User  *struct{} `json:"user"`
		Guest *struct {
			Name string `json:"display_name"`
		} `json:"guest"`
	}
	_ = json.Unmarshal(raw, &meta)
	if meta.User != nil || meta.Guest == nil || meta.Guest.Name != "Sam" {
		t.Fatalf("meta should name the guest without calling them signed in: %s", raw)
	}
}

func TestGuestRenameAppliesToEveryRoom(t *testing.T) {
	srv, ts := newHostedTestServer(t)
	owner := registerAccount(t, ts, "owner")
	a := newHostedRoom(t, srv, ts, owner, "Room A", true)
	b := newHostedRoom(t, srv, ts, owner, "Room B", true)

	guestJoin(t, newClientWithJar(t), a.roomBase, "Robin", http.StatusOK)
	guestJoin(t, newClientWithJar(t), b.roomBase, "Sam", http.StatusOK)
	guest := newClientWithJar(t)
	me := guestJoin(t, guest, a.roomBase, "Sam", http.StatusOK).Me

	// "Sam" is someone else in B, and "Robin" is someone else in A.
	guestJoin(t, guest, b.roomBase, "sam", http.StatusConflict)
	guestJoin(t, guest, b.roomBase, "Robin", http.StatusConflict)
	if got := memberNames(t, guest, a.roomBase)[me.ID]; got != "Sam" {
		t.Fatalf("a refused join must not rename the guest, got %q", got)
	}
	if got := guestJoin(t, guest, b.roomBase, "Sammy", http.StatusOK).Me; got.ID != me.ID || got.DisplayName != "Sammy" {
		t.Fatalf("rename join: %+v", got)
	}
	if got := memberNames(t, guest, a.roomBase)[me.ID]; got != "Sammy" {
		t.Fatalf("room A still shows %q", got)
	}
}
