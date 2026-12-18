package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/amuhak/lockin/internal/auth"
	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/room"
)

// assertNoPlaintext fails if needle appears in any cell of any table.
func assertNoPlaintext(t *testing.T, d *db.DB, needle string) {
	t.Helper()
	tables, err := d.SQL().Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for tables.Next() {
		var n string
		_ = tables.Scan(&n)
		names = append(names, n)
	}
	tables.Close()
	for _, n := range names {
		rows, err := d.SQL().Query("SELECT * FROM " + n)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			_ = rows.Scan(ptrs...)
			for _, v := range vals {
				if strings.Contains(fmt.Sprint(v), needle) {
					rows.Close()
					t.Fatalf("plaintext agent token found in table %s", n)
				}
			}
		}
		rows.Close()
	}
}

func bearerStatus(t *testing.T, base, tok string) int {
	t.Helper()
	r, _ := doReq(t, &http.Client{}, "GET", base+"/state", nil, map[string]string{"Authorization": "Bearer " + tok})
	return r.StatusCode
}

func TestHostedAgentTokenShownOnceAndRotates(t *testing.T) {
	srv, ts := newHostedTestServer(t)
	owner := registerAccount(t, ts, "tokowner")
	rm := newHostedRoom(t, srv, ts, owner, "Token Room", true)
	old := rm.token
	if !strings.HasPrefix(old, "gr_live_") {
		t.Fatalf("unexpected token %q", old)
	}
	assertNoPlaintext(t, srv.db, old)
	row, err := srv.db.GetRoom(rm.roomID)
	if err != nil || row.AgentTokenHash == nil || *row.AgentTokenHash != auth.HashToken(old) {
		t.Fatalf("rooms.agent_token_hash should be the hash of the issued token: %v %v", row, err)
	}
	if got := bearerStatus(t, rm.roomBase, old); got != http.StatusOK {
		t.Fatalf("issued token: %d", got)
	}

	// /meta never carries a token, even for the owner.
	_, rawMeta := doReq(t, owner, "GET", rm.roomBase+"/meta", nil, nil)
	if strings.Contains(string(rawMeta), old) || strings.Contains(string(rawMeta), "agent_token\"") {
		t.Fatalf("/meta leaked a token: %s", rawMeta)
	}

	// Non-hosts cannot rotate: a joined guest, another account, and an anonymous caller.
	guest := newClientWithJar(t)
	doReq(t, guest, "POST", rm.roomBase+"/join", map[string]string{"display_name": "Gus"}, nil)
	mate := registerAccount(t, ts, "tokmate")
	for name, c := range map[string]*http.Client{"guest": guest, "other account": mate, "anonymous": {}} {
		if r, _ := doReq(t, c, "POST", rm.roomBase+"/agent-token/rotate", nil, nil); r.StatusCode != http.StatusForbidden {
			t.Fatalf("%s rotate: want 403, got %d", name, r.StatusCode)
		}
	}
	if got := bearerStatus(t, rm.roomBase, old); got != http.StatusOK {
		t.Fatalf("failed rotations must not invalidate the token: %d", got)
	}

	r, raw := doReq(t, owner, "POST", rm.roomBase+"/agent-token/rotate", nil, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("owner rotate: %d %s", r.StatusCode, raw)
	}
	var out struct {
		AgentToken  string `json:"agent_token"`
		AgentPrompt string `json:"agent_prompt"`
	}
	_ = json.Unmarshal(raw, &out)
	if out.AgentToken == "" || out.AgentToken == old || !strings.Contains(out.AgentPrompt, out.AgentToken) {
		t.Fatalf("bad rotate response: %s", raw)
	}
	if got := bearerStatus(t, rm.roomBase, old); got != http.StatusUnauthorized {
		t.Fatalf("old token after rotate: want 401, got %d", got)
	}
	if got := bearerStatus(t, rm.roomBase, out.AgentToken); got != http.StatusOK {
		t.Fatalf("new token: want 200, got %d", got)
	}
	assertNoPlaintext(t, srv.db, old)
	assertNoPlaintext(t, srv.db, out.AgentToken)
	row, _ = srv.db.GetRoom(rm.roomID)
	if *row.AgentTokenHash != auth.HashToken(out.AgentToken) {
		t.Fatal("stored hash is not the new token's hash")
	}
}

func TestLocalAgentTokenRotateRequiresLocalOperator(t *testing.T) {
	env := setupTestServer(t, false, room.Config{})
	base := "/api/r/" + env.roomID
	rotate := func(peer string, hdr map[string]string) *httptest.ResponseRecorder {
		return serveFrom(env.srv, "POST", base+"/agent-token/rotate", peer, "", hdr)
	}
	if rec := rotate("192.168.1.9:5000", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("LAN peer: want 403, got %d", rec.Code)
	}
	// Loopback behind a proxy (forwarding headers) is not the local operator.
	if rec := rotate("127.0.0.1:5000", map[string]string{"X-Forwarded-For": "203.0.113.5"}); rec.Code != http.StatusForbidden {
		t.Fatalf("loopback+XFF: want 403, got %d", rec.Code)
	}
	if got := bearerStatus(t, env.ts.URL+base, env.token); got != http.StatusOK {
		t.Fatalf("token must survive rejected rotations: %d", got)
	}
	rec := rotate("127.0.0.1:5000", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("local operator rotate: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		AgentToken string `json:"agent_token"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if got := bearerStatus(t, env.ts.URL+base, env.token); got != http.StatusUnauthorized {
		t.Fatalf("old token: want 401, got %d", got)
	}
	if got := bearerStatus(t, env.ts.URL+base, out.AgentToken); got != http.StatusOK {
		t.Fatalf("new token: want 200, got %d", got)
	}
	assertNoPlaintext(t, env.db, out.AgentToken)
}
