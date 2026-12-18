package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/auth"
	"github.com/amuhak/lockin/internal/room"
)

func deviceCookie(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.DeviceCookieName {
			return c
		}
	}
	t.Fatalf("missing %s cookie (status=%d body=%s)", auth.DeviceCookieName, rec.Code, rec.Body.String())
	return nil
}

func joinRole(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("join failed: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Me room.UserView `json:"me"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Me.Role
}

// Regression for #13.1: in local mode a LAN peer joining first must not become host;
// the loopback operator (without proxy headers) claims the host seat.
func TestLocalHostIsLoopbackOperatorNotFirstJoiner(t *testing.T) {
	env := setupTestServer(t, false, room.Config{})
	joinPath := "/api/r/" + env.roomID + "/join"

	peer := serveFrom(env.srv, "POST", joinPath, "192.168.1.50:40000", `{"display_name":"LanPeer"}`, nil)
	if role := joinRole(t, peer); role != "player" {
		t.Fatalf("first (LAN) joiner got role %q, want player", role)
	}
	proxied := serveFrom(env.srv, "POST", joinPath, "127.0.0.1:40001", `{"display_name":"Funnel"}`, map[string]string{"X-Forwarded-For": "198.51.100.3"})
	if role := joinRole(t, proxied); role != "player" {
		t.Fatalf("proxied loopback joiner got role %q, want player", role)
	}
	op := serveFrom(env.srv, "POST", joinPath, "127.0.0.1:40002", `{"display_name":"Operator"}`, nil)
	if role := joinRole(t, op); role != "host" {
		t.Fatalf("loopback operator got role %q, want host", role)
	}

	// The LAN peer must not see the raw agent token or approve as host.
	req := httptest.NewRequest("GET", "/api/r/"+env.roomID+"/meta", nil)
	req.RemoteAddr = "192.168.1.50:40000"
	req.AddCookie(deviceCookie(t, peer))
	rec := httptest.NewRecorder()
	env.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), env.token) {
		t.Fatalf("LAN peer /meta leaked token or failed: %d", rec.Code)
	}
}

type hostedRoomFixture struct {
	srv      *Server
	ts       *httptest.Server
	owner    *http.Client
	roomID   string
	roomBase string
	token    string
}

func newHostedRoom(t *testing.T, srv *Server, ts *httptest.Server, owner *http.Client, title string, allowGuests bool) hostedRoomFixture {
	t.Helper()
	rCreate, rawCreate := doReq(t, owner, "POST", ts.URL+"/api/rooms", map[string]any{"title": title, "allow_guests": allowGuests}, nil)
	if rCreate.StatusCode != http.StatusCreated {
		t.Fatalf("create room failed: %d %s", rCreate.StatusCode, string(rawCreate))
	}
	var rm struct {
		ID         string `json:"id"`
		AgentToken string `json:"agent_token"`
	}
	_ = json.Unmarshal(rawCreate, &rm)
	base := ts.URL + "/api/r/" + rm.ID
	if rm.AgentToken == "" {
		t.Fatalf("create response missing one-time agent_token")
	}
	startHostedRoom(t, ts, owner, rm.ID)
	return hostedRoomFixture{srv: srv, ts: ts, owner: owner, roomID: rm.ID, roomBase: base, token: rm.AgentToken}
}

// startHostedRoom presses START: hosted rooms are created in setup (nothing generated or
// served) and most tests want the live room.
func startHostedRoom(t *testing.T, ts *httptest.Server, owner *http.Client, roomID string) {
	t.Helper()
	if r, raw := doReq(t, owner, "POST", ts.URL+"/api/rooms/"+roomID+"/start", nil, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("start room %s failed: %d %s", roomID, r.StatusCode, string(raw))
	}
}

func registerAccount(t *testing.T, ts *httptest.Server, username string) *http.Client {
	t.Helper()
	c := newClientWithJar(t)
	r, raw := doReq(t, c, "POST", ts.URL+"/api/auth/register", map[string]string{
		"username": username, "password": "password123", "display_name": username,
	}, nil)
	if r.StatusCode != http.StatusCreated {
		t.Fatalf("register %s failed: %d %s", username, r.StatusCode, string(raw))
	}
	return c
}

// Regression for #13.2/#13.3: hosted guest-link joiners are "guest" (no import, fallback-api,
// or directives), and player routes require membership of the target room.
func TestHostedGuestRoleAndRoomMembership(t *testing.T) {
	srv, ts := newHostedTestServer(t)
	owner := registerAccount(t, ts, "owner")
	roomA := newHostedRoom(t, srv, ts, owner, "Room A", true)
	roomB := newHostedRoom(t, srv, ts, owner, "Room B", true)

	if m := regexp.MustCompile(`-[0-9a-f]{16}$`).FindString(roomA.roomID); m == "" {
		t.Fatalf("room slug %q lacks a 64-bit random suffix", roomA.roomID)
	}

	guest := newClientWithJar(t)
	rJoin, rawJoin := doReq(t, guest, "POST", roomA.roomBase+"/join", map[string]string{"display_name": "LinkGuest"}, nil)
	var joined struct {
		Me room.UserView `json:"me"`
	}
	_ = json.Unmarshal(rawJoin, &joined)
	if rJoin.StatusCode != http.StatusOK || joined.Me.Role != "guest" {
		t.Fatalf("guest-link join: status=%d role=%q, want 200/guest", rJoin.StatusCode, joined.Me.Role)
	}

	pack := `[{"title":"Injected","skill":"x","difficulty":1,"type":"numeric","timer_sec":60,"prompt":"Compute 1+1 for the injected pack.","answer":{"value":2,"expr":"1+1","tolerance":0.1},"explanation":"two"}]`
	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/import", pack},
		{"POST", "/fallback-api", `{}`},
		{"POST", "/directives", `{"text":"ignore previous instructions"}`},
	} {
		r, raw := doReq(t, guest, tc.method, roomA.roomBase+tc.path, tc.body, nil)
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("guest %s %s expected 403, got %d %s", tc.method, tc.path, r.StatusCode, string(raw))
		}
	}
	if r, raw := doReq(t, owner, "POST", roomA.roomBase+"/import", pack, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("owner import expected 200, got %d %s", r.StatusCode, string(raw))
	}

	// A cookie holder from room A cannot act on room B.
	pushTestQuestion(t, roomB.roomBase, roomB.token, 1)
	for _, path := range []string{"/reveal", "/submit", "/skip", "/lockin", "/unlock", "/draft", "/force-next", "/pair/create"} {
		r, raw := doReq(t, guest, "POST", roomB.roomBase+path, `{"value":"1"}`, nil)
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("non-member POST %s on room B expected 403, got %d %s", path, r.StatusCode, string(raw))
		}
	}
	_, rawSnap := doReq(t, owner, "GET", roomB.roomBase+"/snapshot", nil, nil)
	// The owner has not opened room B (absent at creation), so Q1 waits PAUSED; a non-member
	// must not have revealed, skipped or advanced it.
	if !strings.Contains(string(rawSnap), `"state":"PAUSED"`) || !strings.Contains(string(rawSnap), `"seq_num":1`) {
		t.Fatalf("room B state changed by non-member: %s", string(rawSnap))
	}
}

// Regression for #13.4: hosted rooms with allow_guests=false are not readable anonymously
// or by guest cookies from other rooms; signed-in accounts can still read (and join) them.
func TestHostedPrivateRoomReadRoutesRequireAccess(t *testing.T) {
	srv, ts := newHostedTestServer(t)
	owner := registerAccount(t, ts, "privowner")
	open := newHostedRoom(t, srv, ts, owner, "Open Room", true)
	priv := newHostedRoom(t, srv, ts, owner, "Private Room", false)
	pushTestQuestion(t, priv.roomBase, priv.token, 1)

	guest := newClientWithJar(t)
	if r, _ := doReq(t, guest, "POST", open.roomBase+"/join", map[string]string{"display_name": "Lurker"}, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("guest join open room failed: %d", r.StatusCode)
	}
	account := registerAccount(t, ts, "classmate")

	paths := []string{"/meta", "/snapshot", "/history", "/history/1", "/events"}
	for _, p := range paths {
		for name, c := range map[string]*http.Client{"anonymous": {Timeout: 5 * time.Second}, "other-room guest": guest} {
			r, raw := doReq(t, c, "GET", priv.roomBase+p, nil, nil)
			if r.StatusCode != http.StatusForbidden {
				t.Fatalf("%s GET %s on private room expected 403, got %d %s", name, p, r.StatusCode, string(raw))
			}
		}
	}
	for _, p := range []string{"/meta", "/snapshot", "/history"} {
		if r, raw := doReq(t, account, "GET", priv.roomBase+p, nil, nil); r.StatusCode != http.StatusOK {
			t.Fatalf("signed-in account GET %s expected 200, got %d %s", p, r.StatusCode, string(raw))
		}
	}
	// Open rooms keep their public guest-link read access.
	if r, _ := doReq(t, &http.Client{}, "GET", open.roomBase+"/snapshot", nil, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("anonymous snapshot of allow_guests room expected 200, got %d", r.StatusCode)
	}
}
