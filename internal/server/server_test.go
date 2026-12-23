package server

import (
	"archive/zip"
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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/auth"
	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/export"
	"github.com/amuhak/lockin/internal/library"
	"github.com/amuhak/lockin/internal/llm"
	"github.com/amuhak/lockin/internal/room"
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
	dbPath := filepath.Join(t.TempDir(), "lockin_test.db")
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

	// 6. Player joins -> gets HttpOnly lockin_sid cookie -> opens live SSE stream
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
	for _, secret := range []string{`"correct"`, `"explanation"`, `"accepted_values"`, `"expr"`, `Secret explanation`} {
		if strings.Contains(firstData, secret) {
			t.Fatalf("ANTI-CHEAT VIOLATION: secret %q leaked in ACTIVE SSE frame: %s", secret, firstData)
		}
	}
	// The answer 148 must not appear as a value. Check decoded values rather than raw bytes:
	// random hex ids (e.g. usr_..b1488..) can contain "148" by chance.
	var frame any
	if err := json.Unmarshal([]byte(firstData), &frame); err != nil {
		t.Fatalf("decode ACTIVE SSE frame: %v", err)
	}
	if path, leaked := findAnswerValue(frame, "", 148); leaked {
		t.Fatalf("ANTI-CHEAT VIOLATION: answer 148 leaked at %s in ACTIVE SSE frame: %s", path, firstData)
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

// findAnswerValue reports the path of a number equal to answer, or of a non-id string
// containing it, anywhere in a decoded JSON value.
func findAnswerValue(v any, path string, answer float64) (string, bool) {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			if k == "id" || strings.HasSuffix(k, "_id") {
				continue
			}
			if p, ok := findAnswerValue(child, path+"."+k, answer); ok {
				return p, true
			}
		}
	case []any:
		for i, child := range x {
			if p, ok := findAnswerValue(child, fmt.Sprintf("%s[%d]", path, i), answer); ok {
				return p, true
			}
		}
	case float64:
		return path, x == answer
	case string:
		return path, strings.Contains(x, strconv.FormatFloat(answer, 'f', -1, 64))
	}
	return "", false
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
	// A second device using the same name must not become A (and, since #47, is rejected outright).
	rB, rawB := doReq(t, devB, "POST", roomBase+"/join", map[string]string{"display_name": "Amulya"}, nil)

	var resA, resB struct {
		Me room.UserView `json:"me"`
	}
	_ = json.Unmarshal(rawA, &resA)
	_ = json.Unmarshal(rawB, &resB)
	if resA.Me.ID == "" || resB.Me.ID != "" || rB.StatusCode != http.StatusConflict {
		t.Fatalf("same-name impersonation occurred! A=%+v B=%+v status=%d", resA.Me, resB.Me, rB.StatusCode)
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

func TestServerHealthzAndCSPWorkerSrc(t *testing.T) {
	env := setupTestServer(t, false, room.Config{})
	resp, raw := doReq(t, &http.Client{}, "GET", env.ts.URL+"/healthz", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz expected 200, got %d body=%s", resp.StatusCode, string(raw))
	}
	var hz struct {
		OK      bool   `json:"ok"`
		Hosted  bool   `json:"hosted"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &hz); err != nil {
		t.Fatal(err)
	}
	if !hz.OK || hz.Hosted || hz.Version == "" {
		t.Fatalf("unexpected /healthz response: %+v", hz)
	}

	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "worker-src 'self'") {
		t.Fatalf("expected worker-src 'self' in CSP header, got %q", csp)
	}
}

func TestServerShortAnswerGradingAndSelfGradeLifecycle(t *testing.T) {
	env := setupTestServer(t, false, room.Config{})
	roomBase := env.ts.URL + "/api/r/" + env.roomID

	player := newClientWithJar(t)
	rJoin, rawJoin := doReq(t, player, "POST", roomBase+"/join", map[string]string{"display_name": "GraderLearner"}, nil)
	if rJoin.StatusCode != http.StatusOK {
		t.Fatalf("join failed: %d", rJoin.StatusCode)
	}
	var joinRes struct {
		Me room.UserView `json:"me"`
	}
	_ = json.Unmarshal(rawJoin, &joinRes)

	// 1. AI-graded short_answer -> lockin -> GRADING -> agent /wait gets grade_request -> /grade -> REVEALED
	aiShort := map[string]any{
		"title":         "AIMD Geometric Intuition",
		"skill":         "tcp_aimd",
		"difficulty":    3,
		"type":          "short_answer",
		"timer_sec":     90,
		"prompt":        "Explain why AIMD moves rates toward the x=y fairness line.",
		"rubric":        []string{"Additive step parallel to x=y", "Multiplicative backoff halves difference"},
		"sample_answer": "AI preserves |x-y| and MD halves |x-y|.",
		"grading_mode":  "ai",
		"explanation":   "Proportional decrease shrinks the rate gap.",
	}
	rPush1, rawPush1 := doReq(t, &http.Client{}, "POST", roomBase+"/push", aiShort, map[string]string{
		"Authorization": "Bearer " + env.token,
	})
	if rPush1.StatusCode != http.StatusCreated {
		t.Fatalf("push short_answer failed: %d %s", rPush1.StatusCode, string(rawPush1))
	}
	var pr1 room.PushResult
	_ = json.Unmarshal(rawPush1, &pr1)

	rLock1, _ := doReq(t, player, "POST", roomBase+"/lockin", map[string]any{
		"question_id": pr1.ID,
		"text":        "Additive steps add equally while multiplicative decrease shrinks the gap.",
	}, nil)
	if rLock1.StatusCode != http.StatusOK {
		t.Fatalf("lockin failed: %d", rLock1.StatusCode)
	}

	_, rawSnap1 := doReq(t, player, "GET", roomBase+"/snapshot", nil, nil)
	var snap1 room.PublicRoomState
	_ = json.Unmarshal(rawSnap1, &snap1)
	if snap1.State != room.StateGrading {
		t.Fatalf("expected GRADING state, got %q", snap1.State)
	}

	rWait, rawWait := doReq(t, &http.Client{}, "GET", roomBase+"/wait?timeout=1", nil, map[string]string{
		"Authorization": "Bearer " + env.token,
	})
	if rWait.StatusCode != http.StatusOK {
		t.Fatalf("wait failed: %d", rWait.StatusCode)
	}
	var waitRes room.WaitResult
	_ = json.Unmarshal(rawWait, &waitRes)
	if waitRes.Event != "grade_request" || waitRes.GradeRequest == nil || len(waitRes.GradeRequest.Submissions) != 1 {
		t.Fatalf("expected grade_request with 1 submission, got %+v", waitRes)
	}

	rGrade, rawGrade := doReq(t, &http.Client{}, "POST", roomBase+"/grade", map[string]any{
		"question_id": pr1.ID,
		"grades": []map[string]any{
			{"user_id": joinRes.Me.ID, "score": 0.9, "feedback": "Strong geometric intuition."},
		},
	}, map[string]string{"Authorization": "Bearer " + env.token})
	if rGrade.StatusCode != http.StatusOK {
		t.Fatalf("grade failed: %d %s", rGrade.StatusCode, string(rawGrade))
	}

	_, rawSnap2 := doReq(t, player, "GET", roomBase+"/snapshot", nil, nil)
	var snap2 room.PublicRoomState
	_ = json.Unmarshal(rawSnap2, &snap2)
	if snap2.State != room.StateRevealed || snap2.MySubmission == nil || snap2.MySubmission.Score == nil || *snap2.MySubmission.Score != 0.9 {
		t.Fatalf("expected REVEALED with score 0.9, got state=%q sub=%+v", snap2.State, snap2.MySubmission)
	}

	// 2. Self-graded short_answer -> lockin -> REVEALED with self_grade_required -> /self-grade
	selfShort := map[string]any{
		"title":         "DNS Root Hints",
		"skill":         "dns_hierarchy",
		"difficulty":    2,
		"type":          "short_answer",
		"timer_sec":     60,
		"prompt":        "What is the role of DNS root name servers?",
		"rubric":        []string{"Directs resolvers to TLD name servers"},
		"sample_answer": "Root servers return referrals to authoritative TLD servers.",
		"grading_mode":  "self",
		"explanation":   "Root servers point to .com, .edu, etc. TLD servers.",
	}
	rPush2, rawPush2 := doReq(t, &http.Client{}, "POST", roomBase+"/push", selfShort, map[string]string{
		"Authorization": "Bearer " + env.token,
	})
	if rPush2.StatusCode != http.StatusCreated {
		t.Fatalf("push self short_answer failed: %d %s", rPush2.StatusCode, string(rawPush2))
	}
	var pr2 room.PushResult
	_ = json.Unmarshal(rawPush2, &pr2)

	doReq(t, player, "POST", roomBase+"/force-next", `{}`, nil)
	doReq(t, player, "POST", roomBase+"/lockin", map[string]any{
		"question_id": pr2.ID,
		"text":        "They refer recursive resolvers to TLD servers.",
	}, nil)

	_, rawSnap3 := doReq(t, player, "GET", roomBase+"/snapshot", nil, nil)
	var snap3 room.PublicRoomState
	_ = json.Unmarshal(rawSnap3, &snap3)
	if snap3.State != room.StateRevealed || !snap3.SelfGradeRequired {
		t.Fatalf("expected REVEALED with SelfGradeRequired=true, got state=%q self_grade_required=%v", snap3.State, snap3.SelfGradeRequired)
	}

	rSelf, rawSelf := doReq(t, player, "POST", roomBase+"/self-grade", map[string]any{
		"question_id": pr2.ID,
		"score":       0.5,
	}, nil)
	if rSelf.StatusCode != http.StatusOK {
		t.Fatalf("self-grade failed: %d %s", rSelf.StatusCode, string(rawSelf))
	}

	_, rawSnap4 := doReq(t, player, "GET", roomBase+"/snapshot", nil, nil)
	var snap4 room.PublicRoomState
	_ = json.Unmarshal(rawSnap4, &snap4)
	if snap4.SelfGradeRequired || snap4.MySubmission == nil || snap4.MySubmission.Score == nil || *snap4.MySubmission.Score != 0.5 {
		t.Fatalf("expected SelfGradeRequired=false and score=0.5, got %+v", snap4)
	}
}

func TestServerOrderingAndRegradeAudit(t *testing.T) {
	env := setupTestServer(t, false, room.Config{})
	roomBase := env.ts.URL + "/api/r/" + env.roomID

	player := newClientWithJar(t)
	doReq(t, player, "POST", roomBase+"/join", map[string]string{"display_name": "OrderTester"}, nil)

	orderQ := map[string]any{
		"title":      "HTTP Request Lifecycle",
		"skill":      "http_basics",
		"difficulty": 2,
		"type":       "ordering",
		"timer_sec":  60,
		"prompt":     "Order the steps of a non-persistent HTTP/1.0 fetch.",
		"items": []map[string]string{
			{"id": "1", "text": "DNS lookup"},
			{"id": "2", "text": "TCP handshake"},
			{"id": "3", "text": "HTTP GET sent"},
		},
		"correct_order": []string{"1", "2", "3"},
		"scoring":       "kendall",
		"explanation":   "Resolve IP, open TCP, send HTTP GET.",
	}
	rPush, rawPush := doReq(t, &http.Client{}, "POST", roomBase+"/push", orderQ, map[string]string{
		"Authorization": "Bearer " + env.token,
	})
	if rPush.StatusCode != http.StatusCreated {
		t.Fatalf("push ordering failed: %d %s", rPush.StatusCode, string(rawPush))
	}
	var pr room.PushResult
	_ = json.Unmarshal(rawPush, &pr)

	// Submit reversed order ["3", "2", "1"] -> Kendall score 0.0
	doReq(t, player, "POST", roomBase+"/lockin", map[string]any{
		"question_id": pr.ID,
		"order":       []string{"3", "2", "1"},
	}, nil)

	_, rawSnap := doReq(t, player, "GET", roomBase+"/snapshot", nil, nil)
	var snap room.PublicRoomState
	_ = json.Unmarshal(rawSnap, &snap)
	if snap.State != room.StateRevealed || snap.MySubmission == nil || snap.MySubmission.Score == nil || *snap.MySubmission.Score != 0.0 {
		t.Fatalf("expected 0.0 score for reversed order, got %+v", snap.MySubmission)
	}

	// Agent applies audited /regrade changing correct_order to ["3", "2", "1"]
	patchedQ := map[string]any{
		"title":      "HTTP Request Lifecycle (Reversed)",
		"skill":      "http_basics",
		"difficulty": 2,
		"type":       "ordering",
		"timer_sec":  60,
		"prompt":     "Order from last to first.",
		"items": []map[string]string{
			{"id": "1", "text": "DNS lookup"},
			{"id": "2", "text": "TCP handshake"},
			{"id": "3", "text": "HTTP GET sent"},
		},
		"correct_order": []string{"3", "2", "1"},
		"scoring":       "kendall",
		"explanation":   "Updated reverse ordering convention.",
	}
	rReg, rawReg := doReq(t, &http.Client{}, "POST", roomBase+"/regrade", map[string]any{
		"question_id": pr.ID,
		"question":    patchedQ,
		"reason":      "Prompt asked reverse chronological order.",
		"approved_by": "host",
	}, map[string]string{"Authorization": "Bearer " + env.token})
	if rReg.StatusCode != http.StatusOK {
		t.Fatalf("regrade failed: %d %s", rReg.StatusCode, string(rawReg))
	}

	// Score should now be retroactively updated to 1.0, and history detail should show revision audit log!
	rHist, rawHist := doReq(t, player, "GET", fmt.Sprintf("%s/history/%d", roomBase, pr.ID), nil, nil)
	if rHist.StatusCode != http.StatusOK {
		t.Fatalf("history detail failed: %d %s", rHist.StatusCode, string(rawHist))
	}
	var det room.HistoryDetail
	if err := json.Unmarshal(rawHist, &det); err != nil {
		t.Fatal(err)
	}
	if det.MyScore == nil || *det.MyScore != 1.0 {
		t.Fatalf("expected retroactive score 1.0 after regrade, got %v", det.MyScore)
	}
	if len(det.Revisions) != 1 || det.Revisions[0].Reason != "Prompt asked reverse chronological order." || det.Revisions[0].ApprovedBy != "host" {
		t.Fatalf("expected 1 audited revision in history detail, got %+v", det.Revisions)
	}
}

func buildTestDOCXBytes(t *testing.T, heading, body string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	docXML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body>
    <w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>%s</w:t></w:r></w:p>
    <w:p><w:r><w:t>%s</w:t></w:r></w:p>
  </w:body>
</w:document>`, heading, body)
	if _, err := io.WriteString(w, docXML); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestServerRoomLibraryUploadAndFormats(t *testing.T) {
	env := setupTestServer(t, false, room.Config{})
	roomBase := env.ts.URL + "/api/r/" + env.roomID

	host := newClientWithJar(t)
	rJoin, _ := doReq(t, host, "POST", roomBase+"/join", map[string]string{"display_name": "HostLib"}, nil)
	if rJoin.StatusCode != http.StatusOK {
		t.Fatalf("join failed: %d", rJoin.StatusCode)
	}

	// 1. Upload .txt
	txtContent := []byte("# Congestion Control\nTCP Reno uses fast recovery after 3 duplicate ACKs.")
	rTxt, rawTxt := doMultipartUpload(t, host, roomBase+"/sources", "file", "notes.txt", txtContent, map[string]string{"tag": "notes"})
	if rTxt.StatusCode != http.StatusCreated {
		t.Fatalf("txt upload failed: %d %s", rTxt.StatusCode, string(rawTxt))
	}
	var txtSrc struct {
		ID         string `json:"id"`
		ChunkCount int    `json:"chunk_count"`
		Approved   bool   `json:"approved"`
	}
	_ = json.Unmarshal(rawTxt, &txtSrc)
	if !txtSrc.Approved || txtSrc.ChunkCount == 0 {
		t.Fatalf("expected approved txt source with chunks, got %+v", txtSrc)
	}

	// Duplicate SHA-256 -> 409 Conflict
	rDup, _ := doMultipartUpload(t, host, roomBase+"/sources", "file", "notes_copy.txt", txtContent, map[string]string{"tag": "notes"})
	if rDup.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate SHA-256 expected 409 Conflict, got %d", rDup.StatusCode)
	}

	// 2. Upload .docx
	docxBytes := buildTestDOCXBytes(t, "BGP Path Selection", "Prefer shortest AS_PATH after local preference.")
	rDocx, rawDocx := doMultipartUpload(t, host, roomBase+"/sources", "file", "bgp.docx", docxBytes, map[string]string{"tag": "reference"})
	if rDocx.StatusCode != http.StatusCreated {
		t.Fatalf("docx upload failed: %d %s", rDocx.StatusCode, string(rawDocx))
	}
	var docxSrc struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rawDocx, &docxSrc)

	// 3. Upload .pdf with browser-extracted pages JSON
	pdfPages := `[{"page":1,"heading":"TLS 1.3 Handshake","text":"1-RTT handshake with forward secrecy via ECDHE."}]`
	rPdf, rawPdf := doMultipartUpload(t, host, roomBase+"/sources", "file", "tls.pdf", []byte("%PDF-1.4\n%mock"), map[string]string{
		"tag":             "practice_exam",
		"extracted_pages": pdfPages,
	})
	if rPdf.StatusCode != http.StatusCreated {
		t.Fatalf("pdf upload failed: %d %s", rPdf.StatusCode, string(rawPdf))
	}
	var pdfSrc struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rawPdf, &pdfSrc)

	// 4. GET /sources lists all 3 + used_bytes + quota_bytes
	rList, rawList := doReq(t, host, "GET", roomBase+"/sources", nil, nil)
	if rList.StatusCode != http.StatusOK {
		t.Fatalf("GET /sources failed: %d %s", rList.StatusCode, string(rawList))
	}
	var listRes struct {
		Sources    []map[string]any `json:"sources"`
		UsedBytes  int64            `json:"used_bytes"`
		QuotaBytes int64            `json:"quota_bytes"`
	}
	_ = json.Unmarshal(rawList, &listRes)
	if len(listRes.Sources) != 3 || listRes.UsedBytes <= 0 || listRes.QuotaBytes != library.MaxRoomQuotaBytes {
		t.Fatalf("unexpected /sources list: %+v", listRes)
	}

	// 5. GET /sources/{id}?format=text returns Markdown; raw returns attachment
	rText, rawText := doReq(t, &http.Client{}, "GET", roomBase+"/sources/"+docxSrc.ID+"?format=text", nil, map[string]string{
		"Authorization": "Bearer " + env.token,
	})
	if rText.StatusCode != http.StatusOK || !strings.Contains(rText.Header.Get("Content-Type"), "text/markdown") || !strings.Contains(string(rawText), "Prefer shortest AS_PATH") {
		t.Fatalf("GET ?format=text failed: status=%d ct=%q body=%s", rText.StatusCode, rText.Header.Get("Content-Type"), string(rawText))
	}

	// The bare download serves the canonical Markdown (the original is never stored for text).
	rRaw, rawBytes := doReq(t, host, "GET", roomBase+"/sources/"+txtSrc.ID, nil, nil)
	if rRaw.StatusCode != http.StatusOK || !strings.Contains(rRaw.Header.Get("Content-Disposition"), "attachment") || !bytes.Equal(rawBytes, append(bytes.TrimSpace(txtContent), '\n')) {
		t.Fatalf("GET source download failed: status=%d disp=%q body=%q", rRaw.StatusCode, rRaw.Header.Get("Content-Disposition"), rawBytes)
	}
	if rGone, _ := doReq(t, host, "GET", roomBase+"/sources/"+txtSrc.ID+"?format=raw", nil, nil); rGone.StatusCode != http.StatusNotFound {
		t.Fatalf("?format=raw after conversion should be 404, got %d", rGone.StatusCode)
	}

	// 6. PATCH toggle enabled & DELETE source
	rPatch, rawPatch := doReq(t, host, "PATCH", roomBase+"/sources/"+pdfSrc.ID, map[string]bool{"enabled": false}, nil)
	if rPatch.StatusCode != http.StatusOK || !strings.Contains(string(rawPatch), `"enabled":false`) {
		t.Fatalf("PATCH source failed: %d %s", rPatch.StatusCode, string(rawPatch))
	}

	rDel, _ := doReq(t, host, "DELETE", roomBase+"/sources/"+pdfSrc.ID, nil, nil)
	if rDel.StatusCode != http.StatusOK {
		t.Fatalf("DELETE source failed: %d", rDel.StatusCode)
	}
	rGone, _ := doReq(t, host, "GET", roomBase+"/sources/"+pdfSrc.ID, nil, nil)
	if rGone.StatusCode != http.StatusNotFound {
		t.Fatalf("deleted source expected 404, got %d", rGone.StatusCode)
	}
}

func TestServerExportAndImportPack(t *testing.T) {
	env := setupTestServer(t, false, room.Config{})
	roomBase := env.ts.URL + "/api/r/" + env.roomID

	player := newClientWithJar(t)
	doReq(t, player, "POST", roomBase+"/join", map[string]string{"display_name": "Exporter"}, nil)

	qMiss := map[string]any{
		"title":      "Missed Question Alpha",
		"skill":      "bgp_policy",
		"difficulty": 3,
		"type":       "numeric",
		"timer_sec":  60,
		"prompt":     "Compute $x = 6 \\times 7$.",
		"answer":     map[string]any{"value": 42, "expr": "6*7", "tolerance": 0.1, "unit": "hops"},
		"explanation": "Six times seven equals 42.",
	}
	qHit := map[string]any{
		"title":      "Correct Question Beta",
		"skill":      "dns_ttl",
		"difficulty": 1,
		"type":       "numeric",
		"timer_sec":  60,
		"prompt":     "Compute $y = 5 + 5$.",
		"answer":     map[string]any{"value": 10, "expr": "5+5", "tolerance": 0.1},
		"explanation": "Five plus five equals 10.",
	}
	doReq(t, &http.Client{}, "POST", roomBase+"/push", qMiss, map[string]string{"Authorization": "Bearer " + env.token})
	doReq(t, &http.Client{}, "POST", roomBase+"/push", qHit, map[string]string{"Authorization": "Bearer " + env.token})

	// Miss Q1 (answer 99 instead of 42) and ask clarify
	doReq(t, player, "POST", roomBase+"/lockin", map[string]any{"value": "99"}, nil)
	doReq(t, player, "POST", roomBase+"/clarify", map[string]any{"content": "Why 42?"}, nil)
	doReq(t, &http.Client{}, "POST", roomBase+"/reply", map[string]any{"content": "Because 6*7=42."}, map[string]string{"Authorization": "Bearer " + env.token})

	// Advance & answer Q2 correctly (10)
	doReq(t, player, "POST", roomBase+"/force-next", `{}`, nil)
	doReq(t, player, "POST", roomBase+"/lockin", map[string]any{"value": "10"}, nil)

	// Export misses-md (only Q1!)
	rMd, rawMd := doReq(t, player, "GET", roomBase+"/export?format=misses-md", nil, nil)
	if rMd.StatusCode != http.StatusOK || !strings.Contains(string(rawMd), "Missed Question Alpha") || strings.Contains(string(rawMd), "Correct Question Beta") || !strings.Contains(string(rawMd), "Why 42?") {
		t.Fatalf("misses-md export unexpected: status=%d body=%s", rMd.StatusCode, string(rawMd))
	}

	// Export misses-tex (preserves $...$ math)
	rTex, rawTex := doReq(t, player, "GET", roomBase+"/export?format=misses-tex", nil, nil)
	if rTex.StatusCode != http.StatusOK || !strings.Contains(string(rawTex), `\documentclass`) || !strings.Contains(string(rawTex), `$x = 6 \times 7$`) {
		t.Fatalf("misses-tex export unexpected: status=%d body=%s", rTex.StatusCode, string(rawTex))
	}

	// Export pack-json (defaults to scope=all -> contains both Q1 and Q2)
	rPack, rawPack := doReq(t, player, "GET", roomBase+"/export?format=pack-json", nil, nil)
	if rPack.StatusCode != http.StatusOK {
		t.Fatalf("pack-json export failed: %d", rPack.StatusCode)
	}
	pack, err := export.ParsePackJSON(rawPack)
	if err != nil || len(pack.Questions) != 2 {
		t.Fatalf("expected 2 questions in exported pack, got err=%v len=%d", err, len(pack.Questions))
	}

	// Import a fresh pack into the room buffer
	freshPack := map[string]any{
		"format":  export.PackFormat,
		"version": export.PackVersion,
		"questions": []map[string]any{
			{
				"title":      "Imported Replay Q1",
				"skill":      "quic_basics",
				"difficulty": 2,
				"type":       "numeric",
				"timer_sec":  60,
				"prompt":     "Compute 11 + 22.",
				"answer":     map[string]any{"value": 33, "expr": "11+22", "tolerance": 0.1},
				"explanation": "11+22 = 33.",
			},
		},
	}
	rImp, rawImp := doReq(t, player, "POST", roomBase+"/import", freshPack, nil)
	if rImp.StatusCode != http.StatusOK {
		t.Fatalf("POST /import failed: %d %s", rImp.StatusCode, string(rawImp))
	}
	var impRes struct {
		Imported int      `json:"imported"`
		Errors   []string `json:"errors"`
	}
	_ = json.Unmarshal(rawImp, &impRes)
	if impRes.Imported != 1 || len(impRes.Errors) != 0 {
		t.Fatalf("unexpected import result: %+v", impRes)
	}
}

func TestServerHostedMultiRoomSSEAndFallbackAPI(t *testing.T) {
	// Mock OpenAI-compatible LLM server
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		qJSON := `{"title":"LLM Generated Fallback Q","skill":"tcp_flow","difficulty":2,"type":"numeric","timer_sec":60,"explanation":"Window is 64 KB.","answer":{"value":64,"expr":"32*2","tolerance":0.1,"unit":"KB"},"prompt":"Compute 32 * 2 KB."}`
		if body, _ := io.ReadAll(r.Body); strings.Contains(string(body), "blind answer-key verifier") {
			qJSON = `{"value":64}`
		} else if strings.Contains(string(body), "referee for a disputed") {
			qJSON = `{"why":"checks out","key":"right"}`
		}
		resp := map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": qJSON}},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(mockLLM.Close)

	dbPath := filepath.Join(t.TempDir(), "hosted_multi.db")
	database, err := db.Open(dbPath)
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

	engine := llm.NewEngine(database, llm.EngineConfig{
		LLM: llm.ModelConfig{
			BaseURL: mockLLM.URL,
			APIKey:  "test-key",
			Model:   "gpt-test",
			Timeout: 5 * time.Second,
		},
		MaxConcurrency: 2,
	})
	t.Cleanup(engine.CloseAll)

	srv, err := NewMulti(database, authMgr, mgr, Options{
		Hosted:  true,
		LLM:     engine,
		Library: &library.Store{RootDir: t.TempDir()},
		Version: "0.4.0",
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// 1. Global /api/meta before login
	_, rawGM1 := doReq(t, &http.Client{}, "GET", ts.URL+"/api/meta", nil, nil)
	if !strings.Contains(string(rawGM1), `"hosted":true`) || !strings.Contains(string(rawGM1), `"has_fallback_llm":true`) {
		t.Fatalf("unexpected /api/meta: %s", string(rawGM1))
	}

	// 2. Register, check /api/auth/me, logout, login
	userClient := newClientWithJar(t)
	rReg, _ := doReq(t, userClient, "POST", ts.URL+"/api/auth/register", map[string]string{
		"username": "hostedpro", "display_name": "Hosted Pro", "password": "password123",
	}, nil)
	if rReg.StatusCode != http.StatusCreated {
		t.Fatalf("register failed: %d", rReg.StatusCode)
	}

	rMe1, rawMe1 := doReq(t, userClient, "GET", ts.URL+"/api/auth/me", nil, nil)
	if rMe1.StatusCode != http.StatusOK || !strings.Contains(string(rawMe1), `"username":"hostedpro"`) {
		t.Fatalf("/api/auth/me failed: %d %s", rMe1.StatusCode, string(rawMe1))
	}

	doReq(t, userClient, "POST", ts.URL+"/api/auth/logout", `{}`, nil)
	rMeOut, _ := doReq(t, userClient, "GET", ts.URL+"/api/auth/me", nil, nil)
	if rMeOut.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", rMeOut.StatusCode)
	}

	rLogin, _ := doReq(t, userClient, "POST", ts.URL+"/api/auth/login", map[string]string{
		"username": "hostedpro", "password": "password123",
	}, nil)
	if rLogin.StatusCode != http.StatusOK {
		t.Fatalf("login failed: %d", rLogin.StatusCode)
	}

	// 3. Create Room A and Room B
	rA, rawA := doReq(t, userClient, "POST", ts.URL+"/api/rooms", map[string]any{
		"title": "Networks Room A", "brain_mode": "agent",
	}, nil)
	if rA.StatusCode != http.StatusCreated {
		t.Fatalf("create room A failed: %d %s", rA.StatusCode, string(rawA))
	}
	var roomA struct {
		ID         string `json:"id"`
		AgentToken string `json:"agent_token"`
	}
	_ = json.Unmarshal(rawA, &roomA)
	startHostedRoom(t, ts, userClient, roomA.ID)

	rB, rawB := doReq(t, userClient, "POST", ts.URL+"/api/rooms", map[string]any{
		"title": "Systems Room B", "brain_mode": "agent",
	}, nil)
	if rB.StatusCode != http.StatusCreated {
		t.Fatalf("create room B failed: %d %s", rB.StatusCode, string(rawB))
	}
	var roomB struct {
		ID         string `json:"id"`
		AgentToken string `json:"agent_token"`
	}
	_ = json.Unmarshal(rawB, &roomB)
	startHostedRoom(t, ts, userClient, roomB.ID)

	// GET /api/rooms lists both
	rRooms, rawRooms := doReq(t, userClient, "GET", ts.URL+"/api/rooms", nil, nil)
	if rRooms.StatusCode != http.StatusOK || !strings.Contains(string(rawRooms), roomA.ID) || !strings.Contains(string(rawRooms), roomB.ID) {
		t.Fatalf("GET /api/rooms missing created rooms: %d %s", rRooms.StatusCode, string(rawRooms))
	}

	// 4. GET /r/{id} rewrites ./ -> ../ and returns 404 on unknown room
	rHTML, rawHTML := doReq(t, userClient, "GET", ts.URL+"/r/"+roomA.ID, nil, nil)
	if rHTML.StatusCode != http.StatusOK || !strings.Contains(string(rawHTML), "../app.min.js") || !strings.Contains(string(rawHTML), "../vendor/") {
		t.Fatalf("GET /r/%s failed or did not rewrite paths: status=%d", roomA.ID, rHTML.StatusCode)
	}
	rHTML404, _ := doReq(t, userClient, "GET", ts.URL+"/r/nonexistent-room-999", nil, nil)
	if rHTML404.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown /r/ route expected 404, got %d", rHTML404.StatusCode)
	}

	// 5. Per-room agent token isolation + multi-room SSE isolation
	_, rawMetaA := doReq(t, userClient, "GET", ts.URL+"/api/r/"+roomA.ID+"/meta", nil, nil)
	var metaA, metaB struct {
		AgentToken string `json:"agent_token"`
		AgentMDURL string `json:"agent_md_url"`
	}
	_ = json.Unmarshal(rawMetaA, &metaA)
	// Tokens come from the one-time create responses, never from /meta.
	metaA.AgentToken, metaB.AgentToken = roomA.AgentToken, roomB.AgentToken
	if metaA.AgentToken == "" || metaB.AgentToken == "" || metaA.AgentToken == metaB.AgentToken {
		t.Fatalf("expected distinct non-empty tokens per room, got A=%q B=%q", metaA.AgentToken, metaB.AgentToken)
	}
	// agent_md_url must be scoped to the room so the doc's base URL matches the prompt (#22).
	if !strings.HasSuffix(metaA.AgentMDURL, "/agent.md?room="+roomA.ID) {
		t.Fatalf("agent_md_url not room-scoped: %q", metaA.AgentMDURL)
	}
	_, rawMDA := doReq(t, &http.Client{}, "GET", metaA.AgentMDURL, nil, nil)
	if !strings.Contains(string(rawMDA), "/api/r/"+roomA.ID+"/wait") {
		t.Fatalf("agent.md from agent_md_url does not target room %s", roomA.ID)
	}

	// Room A token MUST be rejected on Room B
	rCrossTok, _ := doReq(t, &http.Client{}, "GET", ts.URL+"/api/r/"+roomB.ID+"/state", nil, map[string]string{
		"Authorization": "Bearer " + metaA.AgentToken,
	})
	if rCrossTok.StatusCode != http.StatusUnauthorized {
		t.Fatalf("Room A token on Room B expected 401, got %d", rCrossTok.StatusCode)
	}

	// Open SSE stream on Room B, push question to Room A -> Room B MUST remain WAITING_FOR_Q!
	sseReqB, _ := http.NewRequest("GET", ts.URL+"/api/r/"+roomB.ID+"/events", nil)
	sseRespB, err := userClient.Do(sseReqB)
	if err != nil {
		t.Fatal(err)
	}
	defer sseRespB.Body.Close()
	brB := bufio.NewReader(sseRespB.Body)
	initB := readNextSSEData(t, brB)
	if !strings.Contains(initB, `"state":"WAITING_FOR_Q"`) {
		t.Fatalf("Room B initial SSE expected WAITING_FOR_Q, got %s", initB)
	}

	pushTestQuestion(t, ts.URL+"/api/r/"+roomA.ID, metaA.AgentToken, 1)
	_, rawSnapB := doReq(t, userClient, "GET", ts.URL+"/api/r/"+roomB.ID+"/snapshot", nil, nil)
	if !strings.Contains(string(rawSnapB), `"state":"WAITING_FOR_Q"`) {
		t.Fatalf("Room A push leaked into Room B: %s", string(rawSnapB))
	}

	// Lock in answer in Room A to generate mastery, then check GET /api/me/mastery
	doReq(t, userClient, "POST", ts.URL+"/api/r/"+roomA.ID+"/lockin", map[string]any{"value": "27"}, nil)
	rMast, rawMast := doReq(t, userClient, "GET", ts.URL+"/api/me/mastery", nil, nil)
	if rMast.StatusCode != http.StatusOK || !strings.Contains(string(rawMast), roomA.ID) {
		t.Fatalf("GET /api/me/mastery expected Room A mastery row, got %d %s", rMast.StatusCode, string(rawMast))
	}

	// 6. Trigger POST /api/r/{id}/fallback-api on Room B -> switches brain_mode to "api" and mock LLM generates a question!
	rFb, rawFb := doReq(t, userClient, "POST", ts.URL+"/api/r/"+roomB.ID+"/fallback-api", `{}`, nil)
	if rFb.StatusCode != http.StatusOK || !strings.Contains(string(rawFb), `"brain_mode":"api"`) {
		t.Fatalf("fallback-api failed: %d %s", rFb.StatusCode, string(rawFb))
	}

	llmFrame := readNextSSEDataUntil(t, brB, "LLM Generated Fallback Q")
	if !strings.Contains(llmFrame, `"brain_mode":"api"`) {
		t.Fatalf("expected Room B SSE frame with LLM question in api mode, got %s", llmFrame)
	}

	// 7. PATCH /api/rooms/{id}/settings and DELETE /api/rooms/{id}
	rPatch, rawPatch := doReq(t, userClient, "PATCH", ts.URL+"/api/rooms/"+roomA.ID+"/settings", map[string]any{
		"title":         "Renamed Room A",
		"target_policy": "group_average",
	}, nil)
	if rPatch.StatusCode != http.StatusOK || !strings.Contains(string(rawPatch), "Renamed Room A") {
		t.Fatalf("PATCH room settings failed: %d %s", rPatch.StatusCode, string(rawPatch))
	}

	rDel, _ := doReq(t, userClient, "DELETE", ts.URL+"/api/rooms/"+roomA.ID, nil, nil)
	if rDel.StatusCode != http.StatusOK {
		t.Fatalf("DELETE room A failed: %d", rDel.StatusCode)
	}
	rGone, _ := doReq(t, userClient, "GET", ts.URL+"/api/r/"+roomA.ID+"/meta", nil, nil)
	if rGone.StatusCode != http.StatusNotFound {
		t.Fatalf("deleted room A expected 404, got %d", rGone.StatusCode)
	}
}
