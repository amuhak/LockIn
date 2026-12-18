package server

import (
	"net/http"
	"testing"

	"github.com/amuhak/lockin/internal/room"
)

// Issue #46: POST /lockin with no answer and no saved draft is a 400, not a graded-0 lock.
func TestLockInWithoutAnswerRejected(t *testing.T) {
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
	for _, body := range []string{`{}`, `{"value":"  "}`} {
		if r, raw := doReq(t, p1, "POST", base+"/lockin", body, nil); r.StatusCode != http.StatusBadRequest {
			t.Fatalf("lockin %s: want 400, got %d %s", body, r.StatusCode, string(raw))
		}
	}
	if r, raw := doReq(t, p1, "POST", base+"/draft", `{"value":"5"}`, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("draft: %d %s", r.StatusCode, string(raw))
	}
	if r, raw := doReq(t, p1, "POST", base+"/lockin", `{}`, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("lockin from saved draft: %d %s", r.StatusCode, string(raw))
	}
}
