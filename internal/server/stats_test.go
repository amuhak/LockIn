package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/auth"
	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/library"
	"github.com/amuhak/lockin/internal/llm"
	"github.com/amuhak/lockin/internal/room"
	"github.com/amuhak/lockin/internal/usage"
)

func newAdminServer(t *testing.T, admins []string) (*Server, *httptest.Server, *db.DB) {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "admin.db"))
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
	srv, err := NewMulti(database, authMgr, mgr, Options{Hosted: true, Library: &library.Store{RootDir: t.TempDir()}, Admins: admins})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts, database
}

func statusOf(t *testing.T, c *http.Client, url string) (int, []byte) {
	t.Helper()
	r, raw := doReq(t, c, "GET", url, nil, nil)
	return r.StatusCode, raw
}

func TestAdminDisabledWhenNoAdminsConfigured(t *testing.T) {
	_, ts, _ := newAdminServer(t, nil)
	c := registerAccount(t, ts, "someone")
	if code, _ := statusOf(t, c, ts.URL+"/api/admin/stats"); code != http.StatusNotFound {
		t.Errorf("/api/admin/stats = %d, want 404 when LOCKIN_ADMINS is empty", code)
	}
	if code, _ := statusOf(t, c, ts.URL+"/admin"); code != http.StatusNotFound {
		t.Errorf("/admin = %d, want 404", code)
	}
	_, raw := doReq(t, c, "GET", ts.URL+"/api/meta", nil, nil)
	if strings.Contains(string(raw), `"is_admin":true`) {
		t.Errorf("meta claims admin: %s", raw)
	}
	// Blank entries (an empty env var split on commas) must not enable it.
	_, ts2, _ := newAdminServer(t, []string{"", " "})
	if code, _ := statusOf(t, registerAccount(t, ts2, "xyz"), ts2.URL+"/api/admin/stats"); code != http.StatusNotFound {
		t.Errorf("blank admin entries enabled the page: %d", code)
	}
}

func TestAdminGatingHosted(t *testing.T) {
	_, ts, _ := newAdminServer(t, []string{"Boss, other "}) // case-insensitive, comma separated, trimmed
	anon := newClientWithJar(t)
	if code, _ := statusOf(t, anon, ts.URL+"/api/admin/stats"); code != http.StatusUnauthorized {
		t.Errorf("anonymous = %d, want 401", code)
	}
	user := registerAccount(t, ts, "plain")
	if code, _ := statusOf(t, user, ts.URL+"/api/admin/stats"); code != http.StatusForbidden {
		t.Errorf("non-admin = %d, want 403", code)
	}
	boss := registerAccount(t, ts, "boss")
	code, raw := statusOf(t, boss, ts.URL+"/api/admin/stats")
	if code != http.StatusOK {
		t.Fatalf("admin = %d %s", code, raw)
	}
	var st struct {
		Totals []any `json:"totals"`
		Users  []struct {
			Username string `json:"username"`
		} `json:"users"`
		Rooms []any `json:"rooms"`
		Daily []any `json:"daily"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	if st.Totals == nil || st.Rooms == nil || len(st.Daily) != 30 || len(st.Users) != 2 {
		t.Errorf("stats shape = %s", raw)
	}

	// The page shell is served to anyone once enabled; its data stays behind the API.
	if code, body := statusOf(t, user, ts.URL+"/admin"); code != http.StatusOK || !strings.Contains(string(body), "<html") {
		t.Errorf("/admin shell = %d", code)
	}
	for name, c := range map[string]*http.Client{"plain": user, "boss": boss} {
		_, raw := doReq(t, c, "GET", ts.URL+"/api/meta", nil, nil)
		var meta struct {
			IsAdmin bool `json:"is_admin"`
		}
		_ = json.Unmarshal(raw, &meta)
		if meta.IsAdmin != (name == "boss") {
			t.Errorf("%s: /api/meta is_admin = %v", name, meta.IsAdmin)
		}
	}
}

func TestAdminGuestAndLookalikeUsernamesAreNotAdmin(t *testing.T) {
	_, ts, _ := newAdminServer(t, []string{"boss"})
	guest := newClientWithJar(t) // an anonymous room joiner is a guest, never an admin
	fx := newHostedRoom(t, nil, ts, registerAccount(t, ts, "host"), "Guests Welcome", true)
	if r, raw := doReq(t, guest, "POST", fx.roomBase+"/join", `{"display_name":"boss"}`, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("guest join: %d %s", r.StatusCode, raw)
	}
	if code, _ := statusOf(t, guest, ts.URL+"/api/admin/stats"); code != http.StatusForbidden {
		t.Errorf("guest named boss = %d, want 403", code)
	}
	if code, _ := statusOf(t, registerAccount(t, ts, "bossman"), ts.URL+"/api/admin/stats"); code != http.StatusForbidden {
		t.Errorf("username that merely contains the admin name = %d, want 403", code)
	}
}

func TestAdminLocalModeOperatorOnly(t *testing.T) {
	env := setupTestServer(t, false, room.Config{})
	for _, tc := range []struct {
		name, remote string
		headers      map[string]string
		want         int
	}{
		{"loopback operator", "127.0.0.1:5000", nil, http.StatusOK},
		{"LAN peer", "192.168.1.50:5000", nil, http.StatusForbidden},
		{"proxied loopback", "127.0.0.1:5000", map[string]string{"X-Forwarded-For": "198.51.100.3"}, http.StatusForbidden},
	} {
		if rec := serveFrom(env.srv, "GET", "/api/admin/stats", tc.remote, "", tc.headers); rec.Code != tc.want {
			t.Errorf("%s: /api/admin/stats = %d, want %d", tc.name, rec.Code, tc.want)
		}
	}
	if rec := serveFrom(env.srv, "GET", "/admin", "127.0.0.1:5000", "", nil); rec.Code != http.StatusOK {
		t.Errorf("local /admin = %d, want 200", rec.Code)
	}
}

func TestMeStatsNumbers(t *testing.T) {
	_, ts, database := newAdminServer(t, []string{"boss"})
	c := registerAccount(t, ts, "learner")
	if code, _ := statusOf(t, newClientWithJar(t), ts.URL+"/api/me/stats"); code != http.StatusUnauthorized {
		t.Errorf("anonymous /api/me/stats = %d, want 401", code)
	}
	u, err := database.GetUserByUsername("learner")
	if err != nil {
		t.Fatal(err)
	}
	other, _ := database.CreateAccountUser("other", "Other", "pw")
	if _, err := database.CreateRoom(&db.Room{ID: "r1", OwnerID: &u.ID, Title: "R1"}); err != nil {
		t.Fatal(err)
	}
	for i, sc := range []float64{1.0, 1.0, 0.6} {
		qid, err := database.InsertQuestion(&db.QuestionInput{RoomID: "r1", Status: "revealed", QType: "numeric", Title: "Q", PayloadJSON: "{}", DedupSignature: string(rune('a' + i))})
		if err != nil {
			t.Fatal(err)
		}
		sc := sc
		_ = database.UpsertSubmission(&db.SubmissionInput{QuestionID: qid, UserID: u.ID, AnswerJSON: "{}", IsLockedIn: true, Score: &sc})
		_ = database.UpsertSubmission(&db.SubmissionInput{QuestionID: qid, UserID: other.ID, AnswerJSON: "{}", IsLockedIn: true, Score: &sc})
	}
	database.RecordUsage(usage.Record{Tag: usage.Tag{RoomID: "r1", UserID: u.ID, Purpose: "clarify"}, PromptTokens: 120, CompletionTokens: 30, OK: true})
	database.RecordUsage(usage.Record{Tag: usage.Tag{RoomID: "r1", UserID: other.ID, Purpose: "clarify"}, PromptTokens: 5000, CompletionTokens: 500, OK: true})
	database.RecordUsage(usage.Record{Tag: usage.Tag{RoomID: "r1", Purpose: "generate"}, PromptTokens: 9000, CompletionTokens: 900, OK: true})

	code, raw := statusOf(t, c, ts.URL+"/api/me/stats")
	if code != http.StatusOK {
		t.Fatalf("/api/me/stats = %d %s", code, raw)
	}
	var st struct {
		Answered int `json:"answered"`
		Correct  int `json:"correct"`
		Tokens   []struct {
			Purpose          string `json:"purpose"`
			Calls            int    `json:"calls"`
			PromptTokens     int    `json:"prompt_tokens"`
			CompletionTokens int    `json:"completion_tokens"`
		} `json:"tokens"`
		Daily []struct {
			Day          string `json:"day"`
			PromptTokens int    `json:"prompt_tokens"`
		} `json:"daily"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	if st.Answered != 3 || st.Correct != 2 {
		t.Errorf("answered/correct = %d/%d, want 3/2", st.Answered, st.Correct)
	}
	if len(st.Tokens) != 1 || st.Tokens[0].Purpose != "clarify" || st.Tokens[0].Calls != 1 || st.Tokens[0].PromptTokens != 120 || st.Tokens[0].CompletionTokens != 30 {
		t.Errorf("tokens = %+v, want only my own clarify call", st.Tokens)
	}
	if len(st.Daily) != 30 || st.Daily[29].Day != time.Now().UTC().Format("2006-01-02") || st.Daily[29].PromptTokens != 120 {
		t.Errorf("daily = %+v", st.Daily)
	}
}

func TestVisionConversionRecordsUploaderUsage(t *testing.T) {
	fake := newFakeVL(t)
	fake.usage = map[string]any{"prompt_tokens": 640, "completion_tokens": 33}
	e := newVisionEnv(t, fake, 5)
	if status, dto := e.upload(t, "board.png", pngLabel("usage"), nil); status != http.StatusCreated {
		t.Fatalf("upload: %d %v", status, dto)
	}
	e.wait()

	code, raw := statusOf(t, e.owner, e.ts.URL+"/api/me/stats")
	if code != http.StatusOK {
		t.Fatalf("me/stats: %d %s", code, raw)
	}
	var st struct {
		Tokens []struct {
			Purpose          string `json:"purpose"`
			PromptTokens     int    `json:"prompt_tokens"`
			CompletionTokens int    `json:"completion_tokens"`
		} `json:"tokens"`
	}
	_ = json.Unmarshal(raw, &st)
	found := false
	for _, tk := range st.Tokens {
		if tk.Purpose == "vision" && tk.PromptTokens == 640 && tk.CompletionTokens == 33 {
			found = true
		}
	}
	if !found {
		t.Fatalf("uploader's stats = %s, want vision 640/33", raw)
	}
	st2, err := e.db.GetAdminStats()
	if err != nil {
		t.Fatal(err)
	}
	if len(st2.Rooms) != 1 || st2.Rooms[0].RoomID != e.roomID || totalOf(st2.Rooms[0].Tokens, "vision") != 640 {
		t.Errorf("room stats = %+v, want the vision tokens on the upload's room", st2.Rooms)
	}
}

func totalOf(list []db.PurposeTokens, purpose string) int64 {
	for _, p := range list {
		if p.Purpose == purpose {
			return p.PromptTokens
		}
	}
	return 0
}

func TestSourceIndexingRecordsUploaderUsage(t *testing.T) {
	chunkRe := regexp.MustCompile(`chunk_id=(\d+)`)
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var as []map[string]any
		for _, m := range chunkRe.FindAllStringSubmatch(string(body), -1) {
			id, _ := strconv.Atoi(m[1])
			as = append(as, map[string]any{"chunk_id": id, "skill_keys": []string{"eigen"}})
		}
		content, _ := json.Marshal(map[string]any{
			"skills":      []map[string]string{{"skill_key": "eigen", "display_name": "Eigen"}},
			"assignments": as,
		})
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": string(content)}}},
			"usage":   map[string]any{"prompt_tokens": 222, "completion_tokens": 22},
		})
	}))
	defer llmSrv.Close()

	database, err := db.Open(filepath.Join(t.TempDir(), "idx.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	authMgr, _ := auth.NewManager(database)
	mgr := room.NewManager(database, room.ManagerConfig{})
	t.Cleanup(mgr.CloseAll)
	eng := llm.NewEngine(database, llm.EngineConfig{LLM: llm.ModelConfig{BaseURL: llmSrv.URL, Model: "idx"}})
	t.Cleanup(eng.CloseAll)
	srv, err := NewMulti(database, authMgr, mgr, Options{Hosted: true, Library: &library.Store{RootDir: t.TempDir()}, LLM: eng, AutoApproveUploads: true})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	owner := registerAccount(t, ts, "indexer")
	r, raw := doReq(t, owner, "POST", ts.URL+"/api/rooms", map[string]any{"title": "Idx", "brain_mode": "api"}, nil)
	var rm struct {
		ID string `json:"id"`
	}
	if r.StatusCode != http.StatusCreated || json.Unmarshal(raw, &rm) != nil {
		t.Fatalf("create room: %d %s", r.StatusCode, raw)
	}
	base := ts.URL + "/api/r/" + rm.ID
	if r, raw := doReq(t, owner, "POST", base+"/join", `{}`, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("join: %d %s", r.StatusCode, raw)
	}
	note := []byte("# Eigenvalues\nAn eigenvector v of A satisfies Av = lambda v for some scalar lambda.")
	if r, raw := doMultipartUpload(t, owner, base+"/sources", "file", "notes.md", note, nil); r.StatusCode >= 300 {
		t.Fatalf("upload: %d %s", r.StatusCode, raw)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		u, _ := database.GetUserByUsername("indexer")
		st, err := database.GetMyStats(u.ID)
		if err == nil && totalOf(st.Tokens, "index_source") == 222 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("uploader never got index_source usage: %+v %v", st, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
