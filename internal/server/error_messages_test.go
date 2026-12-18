package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/amuhak/lockin/internal/room"
)

func errBody(t *testing.T, raw []byte) string {
	t.Helper()
	var b struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw, &b); err != nil || b.Error == "" {
		t.Fatalf("expected {\"error\":...}, got %s", string(raw))
	}
	return b.Error
}

func noInternalPrefix(t *testing.T, what, msg string) {
	t.Helper()
	if internalPrefixRE.MatchString(msg) {
		t.Fatalf("%s: user-facing error leaks a sentinel prefix: %q", what, msg)
	}
	for _, bad := range []string{"display_name", "invalid request payload", "validation failed", "1 players"} {
		if strings.Contains(msg, bad) {
			t.Fatalf("%s: user-facing error leaks %q: %q", what, bad, msg)
		}
	}
}

// Issue #47: user-facing errors carry no sentinel prefixes and pluralize correctly.
func TestUserFacingErrorsAreClean(t *testing.T) {
	srv, target := newJoinLimitServer(t, 1, -1)
	if code, _ := joinAs(srv, target, "203.0.113.1:1", "Solo", ""); code != http.StatusOK {
		t.Fatalf("first join: %d", code)
	}
	rec := serveFrom(srv, "POST", target, "203.0.113.2:1", `{"display_name":"Late"}`, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("room full: want 409, got %d", rec.Code)
	}
	msg := errBody(t, rec.Body.Bytes())
	noInternalPrefix(t, "room full", msg)
	if !strings.Contains(msg, "1 player") {
		t.Fatalf("room full message should say \"1 player\": %q", msg)
	}

	rec = serveFrom(srv, "POST", target, "203.0.113.3:1", `{"display_name":"a<b"}`, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid name: want 400, got %d", rec.Code)
	}
	noInternalPrefix(t, "invalid name", errBody(t, rec.Body.Bytes()))

	// Hosted: wrong password and weak registration input.
	_, ts := newHostedTestServer(t)
	registerAccount(t, ts, "cleanuser")
	c := newClientWithJar(t)
	r, raw := doReq(t, c, "POST", ts.URL+"/api/auth/login", map[string]string{"username": "cleanuser", "password": "wrongpassword"}, nil)
	if r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad login: want 401, got %d", r.StatusCode)
	}
	msg = errBody(t, raw)
	noInternalPrefix(t, "bad login", msg)
	if !strings.Contains(msg, "invalid username or password") {
		t.Fatalf("bad login message lost its meaning: %q", msg)
	}
	r, raw = doReq(t, c, "POST", ts.URL+"/api/auth/register", map[string]string{"username": "x", "password": "short", "display_name": "x"}, nil)
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("weak register: want 400, got %d", r.StatusCode)
	}
	noInternalPrefix(t, "weak register", errBody(t, raw))
}

// Issue #47: a second anonymous joiner cannot reuse a member's display name (409); the member's
// own device still rejoins, even with a different name in the body.
func TestDuplicateDisplayNameRejected(t *testing.T) {
	env := setupTestServer(t, false, room.Config{})
	base := "/api/r/" + env.roomID + "/join"
	rec := serveFrom(env.srv, "POST", base, "203.0.113.1:1", `{"display_name":"Alice"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("first join: %d %s", rec.Code, rec.Body.String())
	}
	cookie := deviceCookie(t, rec)

	for _, name := range []string{"Alice", "  alice  "} {
		dup := serveFrom(env.srv, "POST", base, "203.0.113.2:1", `{"display_name":"`+name+`"}`, nil)
		if dup.Code != http.StatusConflict {
			t.Fatalf("duplicate %q: want 409, got %d %s", name, dup.Code, dup.Body.String())
		}
		msg := errBody(t, dup.Body.Bytes())
		noInternalPrefix(t, "duplicate name", msg)
		if !strings.Contains(msg, "already") {
			t.Fatalf("duplicate message should explain itself: %q", msg)
		}
	}
	if n := len(env.hub.Snapshot("").Players); n != 1 {
		t.Fatalf("duplicate join created a member: %d players", n)
	}

	// Cookie rejoin of the same member keeps working.
	again := serveWithCookie(env.srv, "POST", base, "203.0.113.1:1", `{"display_name":"Alice"}`, cookie)
	if again.Code != http.StatusOK {
		t.Fatalf("rejoin with cookie: want 200, got %d %s", again.Code, again.Body.String())
	}
	// A distinct name still joins.
	if ok := serveFrom(env.srv, "POST", base, "203.0.113.3:1", `{"display_name":"Bob"}`, nil); ok.Code != http.StatusOK {
		t.Fatalf("distinct name: %d", ok.Code)
	}
}
