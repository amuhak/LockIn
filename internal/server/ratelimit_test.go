package server

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/amuhak/grind/internal/auth"
	"github.com/amuhak/grind/internal/db"
	"github.com/amuhak/grind/internal/library"
	"github.com/amuhak/grind/internal/room"
)

// newHostedTestServer builds a --hosted multi-room server for auth/authz regression tests.
func newHostedTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "hosted_authz.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	authMgr, err := auth.NewManager(database)
	if err != nil {
		t.Fatal(err)
	}
	mgr := room.NewManager(database, room.ManagerConfig{})
	t.Cleanup(mgr.CloseAll)
	srv, err := NewMulti(database, authMgr, mgr, Options{
		Hosted:  true,
		Library: &library.Store{RootDir: t.TempDir()},
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

func serveFrom(srv *Server, method, target, remoteAddr, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.RemoteAddr = remoteAddr
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// Regression for #10: /pair/claim is rate limited per client IP (forwarding headers ignored).
func TestPairClaimRateLimitedPerIP(t *testing.T) {
	env := setupTestServer(t, false, room.Config{})
	target := "/api/r/" + env.roomID + "/pair/claim"
	const attacker = "203.0.113.9:5555"

	for i := 0; i < 10; i++ {
		rec := serveFrom(env.srv, "POST", target, attacker, `{"code":"ZZZZZZ"}`, nil)
		if rec.Code != http.StatusGone {
			t.Fatalf("guess %d expected 410, got %d", i, rec.Code)
		}
	}
	rec := serveFrom(env.srv, "POST", target, attacker, `{"code":"ZZZZZZ"}`, map[string]string{"X-Forwarded-For": "192.0.2.77"})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("11th guess from same IP (spoofed XFF) expected 429, got %d", rec.Code)
	}

	// Another client is unaffected by the attacker's bucket.
	rec = serveFrom(env.srv, "POST", target, "203.0.113.10:5555", `{"code":"ZZZZZZ"}`, nil)
	if rec.Code != http.StatusGone {
		t.Fatalf("other IP expected 410, got %d", rec.Code)
	}
}

// Regression for #10: /api/auth/login is rate limited per client IP and per username.
func TestLoginRateLimited(t *testing.T) {
	srv, ts := newHostedTestServer(t)
	rReg, _ := doReq(t, newClientWithJar(t), "POST", ts.URL+"/api/auth/register", map[string]string{
		"username": "victim", "password": "password123", "display_name": "Victim",
	}, nil)
	if rReg.StatusCode != http.StatusCreated {
		t.Fatalf("register failed: %d", rReg.StatusCode)
	}

	const attacker = "203.0.113.50:1234"
	for i := 0; i < 10; i++ {
		rec := serveFrom(srv, "POST", "/api/auth/login", attacker, `{"username":"victim","password":"wrong-guess"}`, nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("guess %d expected 401, got %d", i, rec.Code)
		}
	}
	rec := serveFrom(srv, "POST", "/api/auth/login", attacker, `{"username":"victim","password":"password123"}`, nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("11th attempt from same IP expected 429, got %d", rec.Code)
	}

	// Per-username budget also caps guesses spread across IPs.
	rec = serveFrom(srv, "POST", "/api/auth/login", "203.0.113.51:1234", `{"username":"victim","password":"wrong-guess"}`, nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("username-level limit expected 429 from a fresh IP, got %d", rec.Code)
	}

	// A different account from a different IP still works.
	rec = serveFrom(srv, "POST", "/api/auth/login", "203.0.113.52:1234", `{"username":"someoneelse","password":"x"}`, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unrelated login expected 401, got %d", rec.Code)
	}
}
