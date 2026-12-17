package server

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amuhak/grind/internal/auth"
	"github.com/amuhak/grind/internal/db"
	"github.com/amuhak/grind/internal/room"
)

type testEnv struct {
	db     *db.DB
	hub    *room.Hub
	srv    *Server
	ts     *httptest.Server
	token  string
	roomID string
}

func setupTestServer(t *testing.T, trustNames bool, cfg room.Config) *testEnv {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "grind_test.db")
	database, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	rawTok, tokHash, err := auth.GenerateRoomToken()
	if err != nil {
		t.Fatal(err)
	}
	roomID := cfg.RoomID
	if roomID == "" {
		roomID = "default"
		cfg.RoomID = roomID
	}
	cfg.TrustNames = trustNames
	if _, err := database.EnsureDefaultRoom(roomID, "CS3251 Exam Prep", "agent", tokHash); err != nil {
		t.Fatal(err)
	}
	authMgr, err := auth.NewManager(database)
	if err != nil {
		t.Fatal(err)
	}
	hub, err := room.NewHub(database, cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(database, authMgr, hub, Options{
		RoomID:       roomID,
		RawRoomToken: rawTok,
		TokenHash:    tokHash,
		TrustNames:   trustNames,
		SSEKeepalive: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		hub.Close()
		_ = database.Close()
	})
	return &testEnv{
		db:     database,
		hub:    hub,
		srv:    srv,
		ts:     ts,
		token:  rawTok,
		roomID: roomID,
	}
}

func newClientWithJar(t *testing.T) *http.Client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, Timeout: 10 * time.Second}
}

func doReq(t *testing.T, c *http.Client, method, urlStr string, body any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		switch v := body.(type) {
		case []byte:
			r = bytes.NewReader(v)
		case string:
			r = strings.NewReader(v)
		default:
			b, _ := json.Marshal(v)
			r = bytes.NewReader(b)
		}
	}
	req, err := http.NewRequest(method, urlStr, r)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s failed: %v", method, urlStr, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, raw
}

func TestServerSecurityHeadersAgentBridgeAndAntiCheatSSE(t *testing.T) {
	env := setupTestServer(t, false, room.Config{})
	base := env.ts.URL
	roomBase := base + "/api/r/" + env.roomID

	// 1. Strict CSP & security headers on HTML shell
	resp, _ := doReq(t, &http.Client{}, "GET", base+"/", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET / status=%d", resp.StatusCode)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self'") || strings.Contains(csp, "script-src 'self' 'unsafe-inline'") {
		t.Fatalf("unexpected strict CSP script-src: %q", csp)
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing nosniff header")
	}

	// 2. /agent.md documents <untrusted_room_data> guardrails
	resp, mdBytes := doReq(t, &http.Client{}, "GET", base+"/agent.md", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(mdBytes), "<untrusted_room_data>") {
		t.Fatalf("GET /agent.md missing untrusted_room_data rules")
	}

	// 3. Unauthorized agent calls must fail with 401
	for _, tc := range []struct{ method, url string }{
		{"GET", roomBase + "/state"},
		{"GET", roomBase + "/wait?timeout=1"},
		{"POST", roomBase + "/push"},
		{"POST", roomBase + "/reply"},
	} {
		r401, _ := doReq(t, &http.Client{}, tc.method, tc.url, `{}`, nil)
		if r401.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s %s without token expected 401, got %d", tc.method, tc.url, r401.StatusCode)
		}
	}

	// 4. Reject bad answer.expr, bold-only leak, XSS SVG with 422
	badExpr := map[string]any{
		"title": "Bad Expr", "skill": "tcp", "type": "numeric", "prompt": "Compute",
		"answer":      map[string]any{"value": 999, "expr": "84 + 4*16", "tolerance": 0.5},
		"explanation": "mismatch",
	}
	r422, raw422 := doReq(t, &http.Client{}, "POST", roomBase+"/push", badExpr, map[string]string{
		"Authorization": "Bearer " + env.token,
	})
	if r422.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(raw422), "expr_mismatch") {
		t.Fatalf("expected 422 expr_mismatch, got status=%d body=%s", r422.StatusCode, string(raw422))
	}

	xssSVG := map[string]any{
		"title": "XSS SVG", "skill": "sec", "type": "single", "prompt": "Check",
		"visual":      map[string]string{"type": "svg", "content": `<svg><script>alert(1)</script></svg>`},
		"options":     []map[string]string{{"id": "A", "text": "One"}, {"id": "B", "text": "Two"}},
		"correct":     []string{"A"},
		"explanation": "unsafe",
	}
	rXSS, _ := doReq(t, &http.Client{}, "POST", roomBase+"/push", xssSVG, map[string]string{
		"Authorization": "Bearer " + env.token,
	})
	if rXSS.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on XSS SVG, got %d", rXSS.StatusCode)
	}

	// 5. Push valid numeric TCP RTT question -> 201 Created
	goodNumeric := map[string]any{
		"title":      "TCP TimeoutInterval",
		"skill":      "tcp_congestion",
		"difficulty": 3,
		"type":       "numeric",
		"timer_sec":  90,
		"prompt":     "Compute updated TimeoutInterval for SampleRTT=112, Est=80, Dev=12.",
		"answer": map[string]any{
			"value":            148,
			"accepted_values":  []float64{148, 152},
			"expr":             "84 + 4*(0.75*12 + 0.25*abs(112-84))",
			"tolerance":        0.5,
			"unit":             "ms",
			"accept_fractions": true,
			"convention_note":  "148 updated / 152 prior SRTT.",
		},
		"explanation": "Secret explanation should never leak before REVEALED.",
	}
	rPush, _ := doReq(t, &http.Client{}, "POST", roomBase+"/push", goodNumeric, map[string]string{
		"Authorization": "Bearer " + env.token,
	})
	if rPush.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d", rPush.StatusCode)
	}

	// 6. Player joins -> gets HttpOnly grind_sid cookie -> opens live SSE stream
	playerClient := newClientWithJar(t)
	rJoin, _ := doReq(t, playerClient, "POST", roomBase+"/join", map[string]string{"display_name": "Amulya"}, nil)
	if rJoin.StatusCode != http.StatusOK {
		t.Fatalf("join failed: %d", rJoin.StatusCode)
	}

	// Verify GET /events proxy headers & anti-cheat DTO stripping over real SSE wire
	sseReq, _ := http.NewRequest("GET", roomBase+"/events", nil)
	sseResp, err := playerClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()

	if sseResp.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("expected X-Accel-Buffering: no, got %q", sseResp.Header.Get("X-Accel-Buffering"))
	}
	if !strings.Contains(sseResp.Header.Get("Cache-Control"), "no-cache") {
		t.Fatalf("expected Cache-Control: no-cache, got %q", sseResp.Header.Get("Cache-Control"))
	}
	if sseResp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("SSE must never use Content-Encoding: %q", sseResp.Header.Get("Content-Encoding"))
	}

	reader := bufio.NewReader(sseResp.Body)
	firstData := readNextSSEData(t, reader)
	for _, secret := range []string{`"correct"`, `"explanation"`, `"accepted_values"`, `"expr"`, `148`, `Secret explanation`} {
		if strings.Contains(firstData, secret) {
			t.Fatalf("ANTI-CHEAT VIOLATION: secret %q leaked in ACTIVE SSE frame: %s", secret, firstData)
		}
	}
	if !strings.Contains(firstData, `"numeric_hint"`) || !strings.Contains(firstData, `"unit":"ms"`) {
		t.Fatalf("expected numeric_hint unit ms in active SSE DTO: %s", firstData)
	}

	// Player locks in -> triggers reveal -> next SSE frame MUST contain answer & explanation!
	rLock, _ := doReq(t, playerClient, "POST", roomBase+"/lockin", map[string]any{"value": "148"}, nil)
	if rLock.StatusCode != http.StatusOK {
		t.Fatalf("lockin failed: %d", rLock.StatusCode)
	}
	revData := readNextSSEDataUntil(t, reader, `"state":"REVEALED"`)
	if !strings.Contains(revData, `"value":148`) || !strings.Contains(revData, `"Secret explanation should never leak before REVEALED."`) {
		t.Fatalf("expected revealed answer & explanation in SSE frame, got: %s", revData)
	}
}

func readNextSSEData(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	var data string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("read SSE: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(line, "data:") {
			data = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		}
		if line == "" && data != "" {
			return data
		}
	}
}

func readNextSSEDataUntil(t *testing.T, r *bufio.Reader, substr string) string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		d := readNextSSEData(t, r)
		if strings.Contains(d, substr) {
			return d
		}
	}
	t.Fatalf("timed out waiting for SSE frame containing %q", substr)
	return ""
}

func TestServerDeviceIsolationAndPairHandoff(t *testing.T) {
	env := setupTestServer(t, false, room.Config{})
	roomBase := env.ts.URL + "/api/r/" + env.roomID

	devA := newClientWithJar(t)
	devB := newClientWithJar(t)
	phoneC := newClientWithJar(t)

	_, rawA := doReq(t, devA, "POST", roomBase+"/join", map[string]string{"display_name": "Amulya"}, nil)
	_, rawB := doReq(t, devB, "POST", roomBase+"/join", map[string]string{"display_name": "Amulya"}, nil)

	var resA, resB struct {
		Me room.UserView `json:"me"`
	}
	_ = json.Unmarshal(rawA, &resA)
	_ = json.Unmarshal(rawB, &resB)
	if resA.Me.ID == "" || resB.Me.ID == "" || resA.Me.ID == resB.Me.ID {
		t.Fatalf("same-name impersonation occurred! A=%+v B=%+v", resA.Me, resB.Me)
	}

	// Device A generates a 4-digit pair code -> Phone C claims it and gets A's user_id!
	rPair, rawPair := doReq(t, devA, "POST", roomBase+"/pair/create", `{}`, nil)
	if rPair.StatusCode != 200 {
		t.Fatalf("pair/create failed: %d", rPair.StatusCode)
	}
	var pairRes struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rawPair, &pairRes)

	rClaim, rawClaim := doReq(t, phoneC, "POST", roomBase+"/pair/claim", map[string]string{"code": pairRes.Code}, nil)
	if rClaim.StatusCode != 200 {
		t.Fatalf("pair/claim failed: %d body=%s", rClaim.StatusCode, string(rawClaim))
	}
	var claimRes struct {
		Me room.UserView `json:"me"`
	}
	_ = json.Unmarshal(rawClaim, &claimRes)
	if claimRes.Me.ID != resA.Me.ID {
		t.Fatalf("expected paired phone to inherit user_id %s, got %s", resA.Me.ID, claimRes.Me.ID)
	}

	// Re-using same code must fail with 410 Gone
	rReuse, _ := doReq(t, devB, "POST", roomBase+"/pair/claim", map[string]string{"code": pairRes.Code}, nil)
	if rReuse.StatusCode != http.StatusGone {
		t.Fatalf("expected 410 Gone on reused pair code, got %d", rReuse.StatusCode)
	}
}

func TestServerDirectiveRateLimitAndWebCompaction(t *testing.T) {
	env := setupTestServer(t, false, room.Config{})
	base := env.ts.URL
	roomBase := base + "/api/r/" + env.roomID

	p := newClientWithJar(t)
	doReq(t, p, "POST", roomBase+"/join", map[string]string{"display_name": "Amulya"}, nil)
	for i := 0; i < 5; i++ {
		r, _ := doReq(t, p, "POST", roomBase+"/directives", map[string]any{"text": fmt.Sprintf("Shorter %d", i)}, nil)
		if r.StatusCode != http.StatusCreated {
			t.Fatalf("directive %d expected 201, got %d", i, r.StatusCode)
		}
	}
	r6, _ := doReq(t, p, "POST", roomBase+"/directives", map[string]any{"text": "Too many"}, nil)
	if r6.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 6th directive, got %d", r6.StatusCode)
	}

	// Check gzip compaction & ETag 304 on embedded UI assets (bypass auto-decompression using raw Transport)
	rawClient := &http.Client{
		Transport: &http.Transport{DisableCompression: true},
	}

	reqGz, _ := http.NewRequest("GET", base+"/app.min.js", nil)
	reqGz.Header.Set("Accept-Encoding", "gzip")
	respGz, err := rawClient.Do(reqGz)
	if err != nil {
		t.Fatal(err)
	}
	gzBytes, _ := io.ReadAll(respGz.Body)
	respGz.Body.Close()

	if respGz.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected Content-Encoding: gzip on /app.min.js, got %q", respGz.Header.Get("Content-Encoding"))
	}
	if !strings.Contains(respGz.Header.Get("Vary"), "Accept-Encoding") {
		t.Fatalf("missing Vary: Accept-Encoding")
	}
	gr, err := gzip.NewReader(bytes.NewReader(gzBytes))
	if err != nil {
		t.Fatalf("invalid gzip stream: %v", err)
	}
	plainMinJS, err := io.ReadAll(gr)
	gr.Close()
	if err != nil {
		t.Fatal(err)
	}
	rawAppJS, err := os.ReadFile(filepath.Join("..", "..", "ui", "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	if len(gzBytes) >= len(plainMinJS) || len(plainMinJS) >= len(rawAppJS) {
		t.Fatalf("expected rawAppJS (%d) > minJS (%d) > gzJS (%d)", len(rawAppJS), len(plainMinJS), len(gzBytes))
	}

	// Verify ETag / If-None-Match 304
	etag := respGz.Header.Get("ETag")
	if etag == "" {
		t.Fatalf("missing ETag header")
	}
	req304, _ := http.NewRequest("GET", base+"/app.min.js", nil)
	req304.Header.Set("If-None-Match", etag)
	resp304, err := rawClient.Do(req304)
	if err != nil {
		t.Fatal(err)
	}
	resp304.Body.Close()
	if resp304.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304 Not Modified on matching ETag, got %d", resp304.StatusCode)
	}

	// Verify .woff2 is immutable and NEVER double-compressed
	reqFont, _ := http.NewRequest("GET", base+"/vendor/katex/fonts/KaTeX_Main-Regular.woff2", nil)
	reqFont.Header.Set("Accept-Encoding", "gzip")
	respFont, err := rawClient.Do(reqFont)
	if err != nil {
		t.Fatal(err)
	}
	respFont.Body.Close()
	if respFont.StatusCode != 200 {
		t.Fatalf("font GET failed: %d", respFont.StatusCode)
	}
	if respFont.Header.Get("Content-Encoding") != "" {
		t.Fatalf(".woff2 should not be gzipped, got %q", respFont.Header.Get("Content-Encoding"))
	}
	if !strings.Contains(respFont.Header.Get("Cache-Control"), "immutable") {
		t.Fatalf("vendor font missing immutable Cache-Control: %q", respFont.Header.Get("Cache-Control"))
	}
}

func TestServerHighConcurrencyStress(t *testing.T) {
	env := setupTestServer(t, false, room.Config{
		DirectiveFlushDelay: 15 * time.Millisecond,
	})
	base := env.ts.URL
	roomBase := base + "/api/r/" + env.roomID

	var wg sync.WaitGroup
	errs := make(chan error, 64)

	// Push 10 unique questions concurrently
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			payload := map[string]any{
				"title":      fmt.Sprintf("Concurrent Stress Q%02d", idx),
				"skill":      fmt.Sprintf("skill_%d", idx%3),
				"difficulty": 2,
				"type":       "numeric",
				"timer_sec":  90,
				"prompt":     fmt.Sprintf("Distinct concurrent packet trace #%d: compute 10 + %d.", idx, idx*3),
				"answer":     map[string]any{"value": float64(10 + idx*3), "expr": fmt.Sprintf("10 + %d", idx*3), "tolerance": 0.1},
				"explanation": "Arithmetic sum.",
			}
			b, _ := json.Marshal(payload)
			req, _ := http.NewRequest("POST", roomBase+"/push", bytes.NewReader(b))
			req.Header.Set("Authorization", "Bearer "+env.token)
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				errs <- err
				return
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusCreated {
				errs <- fmt.Errorf("push %d status %d", idx, resp.StatusCode)
			}
		}(i)
	}

	// 10 players joining, polling meta/snapshot, saving drafts, locking in concurrently
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c := newClientWithJar(t)
			jb, _ := json.Marshal(map[string]string{"display_name": fmt.Sprintf("User%02d", idx)})
			resp, err := c.Post(roomBase+"/join", "application/json", bytes.NewReader(jb))
			if err != nil {
				errs <- err
				return
			}
			resp.Body.Close()
			if resp.StatusCode >= 500 {
				errs <- fmt.Errorf("join %d status %d", idx, resp.StatusCode)
				return
			}

			rMeta, err := c.Get(roomBase + "/meta")
			if err != nil {
				errs <- err
				return
			}
			rMeta.Body.Close()

			dbBody, _ := json.Marshal(map[string]any{"value": "10"})
			rDraft, err := c.Post(roomBase+"/draft", "application/json", bytes.NewReader(dbBody))
			if err != nil {
				errs <- err
				return
			}
			rDraft.Body.Close()
			if rDraft.StatusCode >= 500 {
				errs <- fmt.Errorf("draft %d status %d", idx, rDraft.StatusCode)
			}
		}(i)
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrency stress error: %v", err)
	}
}
