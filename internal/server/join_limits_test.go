package server

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/auth"
	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/room"
)

func newJoinLimitServer(t *testing.T, maxPlayers, joinRate int) (*Server, string) {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "join.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, tokHash, _ := auth.GenerateRoomToken()
	if _, err := database.EnsureDefaultRoom("default", "Join Limits", "agent", tokHash); err != nil {
		t.Fatal(err)
	}
	authMgr, err := auth.NewManager(database)
	if err != nil {
		t.Fatal(err)
	}
	hub, err := room.NewHub(database, room.Config{RoomID: "default", MaxPlayers: maxPlayers})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(database, authMgr, hub, Options{RoomID: "default", TokenHash: tokHash, SSEKeepalive: time.Second, JoinRateLimit: joinRate})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hub.Close(); _ = database.Close() })
	return srv, "/api/r/default/join"
}

func joinAs(srv *Server, target, ip, name, cookie string) (int, string) {
	hdr := map[string]string{"Content-Type": "application/json"}
	if cookie != "" {
		hdr["Cookie"] = cookie
	}
	rec := serveFrom(srv, "POST", target, ip, fmt.Sprintf(`{"display_name":%q}`, name), hdr)
	c := ""
	for _, ck := range rec.Result().Cookies() {
		c = ck.Name + "=" + ck.Value
	}
	return rec.Code, c
}

// Issue #35: per-IP join rate limit; other IPs and returning devices are unaffected.
func TestJoinRateLimitPerIP(t *testing.T) {
	srv, target := newJoinLimitServer(t, -1, 5)
	const ip = "203.0.113.7:4000"
	var firstCookie string
	for i := 0; i < 5; i++ {
		code, ck := joinAs(srv, target, ip, fmt.Sprintf("P%d", i), "")
		if code != http.StatusOK {
			t.Fatalf("join %d: expected 200, got %d", i, code)
		}
		if i == 0 {
			firstCookie = ck
		}
	}
	if code, _ := joinAs(srv, target, ip, "P5", ""); code != http.StatusTooManyRequests {
		t.Fatalf("6th join from same IP expected 429, got %d", code)
	}
	// Spoofed forwarding header does not help.
	rec := serveFrom(srv, "POST", target, ip, `{"display_name":"Spoof"}`, map[string]string{"X-Forwarded-For": "198.51.100.1"})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("XFF spoof expected 429, got %d", rec.Code)
	}
	// A returning device (existing member cookie) is exempt and keeps its identity.
	if code, _ := joinAs(srv, target, ip, "P0", firstCookie); code != http.StatusOK {
		t.Fatalf("returning member expected 200 despite limit, got %d", code)
	}
	// Another IP has its own budget.
	if code, _ := joinAs(srv, target, "203.0.113.8:4000", "Other", ""); code != http.StatusOK {
		t.Fatalf("other IP expected 200, got %d", code)
	}
}

// Issue #35: room player cap returns 409; rejoin by an existing member is exempt and does
// not create a duplicate member.
func TestJoinRoomFullAndRejoinExempt(t *testing.T) {
	srv, target := newJoinLimitServer(t, 3, -1)
	cookies := make([]string, 3)
	for i := range cookies {
		code, ck := joinAs(srv, target, fmt.Sprintf("203.0.113.%d:1", i+1), fmt.Sprintf("P%d", i), "")
		if code != http.StatusOK {
			t.Fatalf("join %d: %d", i, code)
		}
		cookies[i] = ck
	}
	rec := serveFrom(srv, "POST", target, "203.0.113.50:1", `{"display_name":"Late"}`, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("join past cap expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "players") {
		t.Fatalf("expected a clear message, got %s", rec.Body.String())
	}
	for i, ck := range cookies {
		if code, _ := joinAs(srv, target, "203.0.113.99:1", "Renamed", ck); code != http.StatusOK {
			t.Fatalf("rejoin %d expected 200, got %d", i, code)
		}
	}
	if n := len(srv.hub.Snapshot("").Players); n != 3 {
		t.Fatalf("rejoin created duplicates: %d players", n)
	}
}

