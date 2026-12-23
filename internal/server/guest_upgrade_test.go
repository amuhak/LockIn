package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const testInvite = "letmein"

// guestInTwoRooms is an invite-only server with a guest ("Sam") who has progress in two rooms.
type guestInTwoRooms struct {
	srv   *Server
	ts    *httptest.Server
	a, b  hostedRoomFixture
	guest *http.Client
	id    string
}

func newGuestInTwoRooms(t *testing.T) guestInTwoRooms {
	t.Helper()
	srv, ts := newHostedTestServer(t)
	owner := registerAccount(t, ts, "owner")
	srv.opts.InviteCode = testInvite
	f := guestInTwoRooms{srv: srv, ts: ts, guest: newClientWithJar(t)}
	f.a = newHostedRoom(t, srv, ts, owner, "Room A", true)
	f.b = newHostedRoom(t, srv, ts, owner, "Room B", true)
	f.id = guestJoin(t, f.guest, f.a.roomBase, "Sam", http.StatusOK).Me.ID
	guestJoin(t, f.guest, f.b.roomBase, "Sam", http.StatusOK)
	for _, r := range []hostedRoomFixture{f.a, f.b} {
		if err := srv.db.UpdateUserSkillMastery(f.id, r.roomID, "bayes", 1, ""); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f guestInTwoRooms) register(t *testing.T, c *http.Client, username, code string, keep bool, want int) string {
	t.Helper()
	r, raw := doReq(t, c, "POST", f.ts.URL+"/api/auth/register", map[string]any{
		"username": username, "password": "password123", "invite_code": code, "keep_guest_progress": keep,
	}, nil)
	if r.StatusCode != want {
		t.Fatalf("register %s (keep=%v): want %d, got %d %s", username, keep, want, r.StatusCode, raw)
	}
	var out struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	_ = json.Unmarshal(raw, &out)
	return out.User.ID
}

func masteryRooms(t *testing.T, c *http.Client, url string) int {
	t.Helper()
	r, raw := doReq(t, c, "GET", url+"/api/me/mastery", nil, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("mastery: %d %s", r.StatusCode, raw)
	}
	return strings.Count(string(raw), `"bayes"`)
}

func roleIn(t *testing.T, c *http.Client, base string) (role string, canSteer bool) {
	t.Helper()
	_, raw := doReq(t, c, "GET", base+"/snapshot", nil, nil)
	var snap struct {
		Me *struct {
			Role string `json:"role"`
		} `json:"me"`
		CanSteer bool `json:"can_steer"`
	}
	_ = json.Unmarshal(raw, &snap)
	if snap.Me == nil {
		t.Fatalf("not a member: %s", raw)
	}
	return snap.Me.Role, snap.CanSteer
}

func TestGuestUpgradeKeepsProgress(t *testing.T) {
	f := newGuestInTwoRooms(t)
	if role, steer := roleIn(t, f.guest, f.a.roomBase); role != "guest" || steer {
		t.Fatalf("before: role=%s steer=%v", role, steer)
	}
	oldCookie := cookieHeader(t, f.guest, f.ts.URL)

	if id := f.register(t, f.guest, "sam", testInvite, true, http.StatusCreated); id != f.id {
		t.Fatalf("upgrade made a new user %s, want %s", id, f.id)
	}
	for _, r := range []hostedRoomFixture{f.a, f.b} { // both hubs are live: no reload needed
		if role, steer := roleIn(t, f.guest, r.roomBase); role != "player" || !steer {
			t.Fatalf("after in %s: role=%s steer=%v", r.roomID, role, steer)
		}
	}

	// The pre-upgrade cookie is dead.
	if rec := serveFrom(f.srv, "GET", "/api/auth/me", "192.0.2.1:1", "", map[string]string{"Cookie": oldCookie}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old guest cookie still works: %d", rec.Code)
	}

	// A clean browser logs in and finds the same progress and name.
	other := newClientWithJar(t)
	if r, raw := doReq(t, other, "POST", f.ts.URL+"/api/auth/login", map[string]string{"username": "sam", "password": "password123"}, nil); r.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"Sam"`) {
		t.Fatalf("login: %d %s", r.StatusCode, raw)
	}
	if n := masteryRooms(t, other, f.ts.URL); n != 2 {
		t.Fatalf("want progress in 2 rooms, got %d", n)
	}
}

func TestGuestUpgradeRefusals(t *testing.T) {
	f := newGuestInTwoRooms(t)
	f.register(t, newClientWithJar(t), "taken", testInvite, false, http.StatusCreated)

	f.register(t, f.guest, "sam", "wrong", true, http.StatusForbidden)
	f.register(t, f.guest, "sam", "", true, http.StatusForbidden)
	f.register(t, f.guest, "Taken", testInvite, true, http.StatusConflict)
	if role, _ := roleIn(t, f.guest, f.a.roomBase); role != "guest" {
		t.Fatalf("a refused sign-up must leave the guest alone, got %s", role)
	}

	// Nothing to keep: no session, or already an account.
	f.register(t, newClientWithJar(t), "nobody", testInvite, true, http.StatusConflict)
	f.register(t, f.guest, "sam", testInvite, true, http.StatusCreated)
	f.register(t, f.guest, "sam2", testInvite, true, http.StatusConflict)
	if _, err := f.srv.db.GetUserByUsername("sam2"); err == nil {
		t.Fatal("second submit created an account")
	}
}

func TestGuestUpgradeNameTakenInSharedRoom(t *testing.T) {
	f := newGuestInTwoRooms(t)
	guestJoin(t, newClientWithJar(t), f.b.roomBase, "Robin", http.StatusOK)
	r, raw := doReq(t, f.guest, "POST", f.ts.URL+"/api/auth/register", map[string]any{
		"username": "sam", "password": "password123", "invite_code": testInvite, "display_name": "robin", "keep_guest_progress": true,
	}, nil)
	if r.StatusCode != http.StatusConflict || !strings.Contains(string(raw), "display name") {
		t.Fatalf("want display name conflict, got %d %s", r.StatusCode, raw)
	}
}

// Without the flag a guest's device gets an empty account, as before.
func TestPlainRegisterDoesNotTakeGuestProgress(t *testing.T) {
	f := newGuestInTwoRooms(t)
	if id := f.register(t, f.guest, "fresh", testInvite, false, http.StatusCreated); id == f.id {
		t.Fatal("plain sign-up absorbed the guest")
	}
	if n := masteryRooms(t, f.guest, f.ts.URL); n != 0 {
		t.Fatalf("fresh account has progress in %d rooms", n)
	}
}

// A paired device plays as the guest in one room: it cannot upgrade them, and it stays paired
// when the guest's own device does.
func TestGuestUpgradeAndPairedDevice(t *testing.T) {
	f := newGuestInTwoRooms(t)
	_, raw := doReq(t, f.guest, "POST", f.a.roomBase+"/pair/create", `{}`, nil)
	var pc struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(raw, &pc)
	phone := newClientWithJar(t)
	if r, raw := doReq(t, phone, "POST", f.a.roomBase+"/pair/claim", map[string]string{"code": pc.Code}, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("claim: %d %s", r.StatusCode, raw)
	}
	f.register(t, phone, "sam", testInvite, true, http.StatusConflict)
	f.register(t, f.guest, "sam", testInvite, true, http.StatusCreated)
	if role, _ := roleIn(t, phone, f.a.roomBase); role != "player" {
		t.Fatalf("paired device lost the player: %s", role)
	}
}

func cookieHeader(t *testing.T, c *http.Client, rawURL string) string {
	t.Helper()
	req, err := http.NewRequest("GET", rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, ck := range c.Jar.Cookies(req.URL) {
		return ck.Name + "=" + ck.Value
	}
	t.Fatal("no cookie")
	return ""
}
