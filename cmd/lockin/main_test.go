package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/export"
	"github.com/amuhak/lockin/internal/llm"
)

func mapGetenv(env map[string]string) func(string) string {
	return func(k string) string {
		if env == nil {
			return ""
		}
		return env[k]
	}
}

func TestParseServeConfigDefaults(t *testing.T) {
	cfg, err := parseServeConfig(nil, mapGetenv(nil))
	if err != nil {
		t.Fatalf("parseServeConfig(nil): %v", err)
	}
	if cfg.Port != 8080 {
		t.Errorf("Port = %d, want 8080", cfg.Port)
	}
	if cfg.Bind != "0.0.0.0" {
		t.Errorf("Bind = %q, want 0.0.0.0", cfg.Bind)
	}
	if cfg.DBPath != "lockin.db" {
		t.Errorf("DBPath = %q, want lockin.db", cfg.DBPath)
	}
	if cfg.UploadsDir != "uploads" {
		t.Errorf("UploadsDir = %q, want uploads", cfg.UploadsDir)
	}
	if cfg.RoomID != "default" {
		t.Errorf("RoomID = %q, want default", cfg.RoomID)
	}
	if cfg.Title != "LockIn Study Room" {
		t.Errorf("Title = %q, want LockIn Study Room", cfg.Title)
	}
	if cfg.Hosted {
		t.Errorf("Hosted = true, want false")
	}
	if cfg.BrainMode != "agent" {
		t.Errorf("BrainMode = %q, want agent", cfg.BrainMode)
	}
	if cfg.TargetPolicy != "shared_then_rotate" {
		t.Errorf("TargetPolicy = %q, want shared_then_rotate", cfg.TargetPolicy)
	}
	if cfg.LLMMaxConcurrency != 2 {
		t.Errorf("LLMMaxConcurrency = %d, want 2", cfg.LLMMaxConcurrency)
	}
}

func TestParseServeConfigDataDirDerivation(t *testing.T) {
	// 1. CLI --data-dir derives <data-dir>/lockin.db and <data-dir>/uploads
	dataDir := filepath.Join("var", "lib", "lockin")
	cfg, err := parseServeConfig([]string{"--data-dir", dataDir}, mapGetenv(nil))
	if err != nil {
		t.Fatalf("parseServeConfig(--data-dir): %v", err)
	}
	wantDB := filepath.Join(dataDir, "lockin.db")
	wantUploads := filepath.Join(dataDir, "uploads")
	if cfg.DBPath != wantDB {
		t.Errorf("DBPath = %q, want %q", cfg.DBPath, wantDB)
	}
	if cfg.UploadsDir != wantUploads {
		t.Errorf("UploadsDir = %q, want %q", cfg.UploadsDir, wantUploads)
	}

	// 2. LOCKIN_DATA_DIR env var derives both paths unless explicitly overridden
	cfgEnv, err := parseServeConfig(nil, mapGetenv(map[string]string{
		"LOCKIN_DATA_DIR": "/data",
	}))
	if err != nil {
		t.Fatalf("parseServeConfig(LOCKIN_DATA_DIR): %v", err)
	}
	if cfgEnv.DBPath != filepath.Join("/data", "lockin.db") {
		t.Errorf("DBPath = %q, want %q", cfgEnv.DBPath, filepath.Join("/data", "lockin.db"))
	}
	if cfgEnv.UploadsDir != filepath.Join("/data", "uploads") {
		t.Errorf("UploadsDir = %q, want %q", cfgEnv.UploadsDir, filepath.Join("/data", "uploads"))
	}

	// 3. Explicit LOCKIN_DB overrides LOCKIN_DATA_DIR derivation while uploads stays derived
	cfgPartialEnv, err := parseServeConfig(nil, mapGetenv(map[string]string{
		"LOCKIN_DATA_DIR": "/data",
		"LOCKIN_DB":       "/custom/study.db",
	}))
	if err != nil {
		t.Fatalf("parseServeConfig(LOCKIN_DATA_DIR+LOCKIN_DB): %v", err)
	}
	if cfgPartialEnv.DBPath != "/custom/study.db" {
		t.Errorf("DBPath = %q, want /custom/study.db", cfgPartialEnv.DBPath)
	}
	if cfgPartialEnv.UploadsDir != filepath.Join("/data", "uploads") {
		t.Errorf("UploadsDir = %q, want %q", cfgPartialEnv.UploadsDir, filepath.Join("/data", "uploads"))
	}

	// 4. Explicit CLI --uploads-dir overrides derived uploads while --db stays derived
	cfgPartialCLI, err := parseServeConfig([]string{"--data-dir", "/data", "--uploads-dir", "/fast/uploads"}, mapGetenv(nil))
	if err != nil {
		t.Fatalf("parseServeConfig(partial CLI): %v", err)
	}
	if cfgPartialCLI.DBPath != filepath.Join("/data", "lockin.db") {
		t.Errorf("DBPath = %q, want %q", cfgPartialCLI.DBPath, filepath.Join("/data", "lockin.db"))
	}
	if cfgPartialCLI.UploadsDir != "/fast/uploads" {
		t.Errorf("UploadsDir = %q, want /fast/uploads", cfgPartialCLI.UploadsDir)
	}
}

func TestParseServeConfigEnvAndCLIOverride(t *testing.T) {
	env := map[string]string{
		"LOCKIN_PORT":                 "9090",
		"LOCKIN_BIND":                 "127.0.0.1",
		"LOCKIN_DATA_DIR":             "/srv/lockin",
		"LOCKIN_ROOM":                 "cs3251",
		"LOCKIN_TITLE":                "Networking Room",
		"LOCKIN_ROOM_TOKEN":           "tok-env",
		"LOCKIN_HOSTED":               "true",
		"LOCKIN_INVITE_CODE":          "fall2026",
		"LOCKIN_BRAIN_MODE":           "hybrid",
		"LOCKIN_TARGET_POLICY":        "rotating_focus",
		"LOCKIN_AUTO_APPROVE_UPLOADS": "true",
		"LOCKIN_TRUST_NAMES":          "true",
		"LOCKIN_UI_DIR":               "/tmp/ui",
		"LOCKIN_EXTRACTOR":            "pdftotext",
		"LOCKIN_LLM_URL":              "http://localhost:11434/v1",
		"LOCKIN_LLM_API_KEY":          "sk-env",
		"LOCKIN_LLM_MODEL":            "qwen2.5:14b",
		"LOCKIN_VERIFIER_URL":         "https://openrouter.ai/api/v1",
		"LOCKIN_VERIFIER_API_KEY":     "sk-ver-env",
		"LOCKIN_VERIFIER_MODEL":       "claude-haiku",
		"LOCKIN_LLM_MAX_CONCURRENCY":  "4",
	}

	cfg, err := parseServeConfig(nil, mapGetenv(env))
	if err != nil {
		t.Fatalf("parseServeConfig(env): %v", err)
	}
	if cfg.Port != 9090 || cfg.Bind != "127.0.0.1" || !cfg.Hosted || cfg.InviteCode != "fall2026" {
		t.Fatalf("unexpected basic env config: %+v", cfg)
	}
	if cfg.BrainMode != "hybrid" || cfg.TargetPolicy != "rotating_focus" {
		t.Fatalf("unexpected brain/policy env config: %+v", cfg)
	}
	if !cfg.AutoApproveUploads || !cfg.TrustNames || cfg.Extractor != "pdftotext" {
		t.Fatalf("unexpected upload/trust env config: %+v", cfg)
	}
	if cfg.LLMURL != "http://localhost:11434/v1" || cfg.LLMModel != "qwen2.5:14b" || cfg.LLMMaxConcurrency != 4 {
		t.Fatalf("unexpected LLM env config: %+v", cfg)
	}
	if cfg.VerifierURL != "https://openrouter.ai/api/v1" || cfg.VerifierModel != "claude-haiku" {
		t.Fatalf("unexpected verifier env config: %+v", cfg)
	}

	// Explicit CLI flags must override env vars.
	cliCfg, err := parseServeConfig([]string{
		"--port", "7070",
		"--hosted=false",
		"--brain-mode", "api",
		"--target-policy", "group_average",
		"--llm-max-concurrency", "8",
		"--db", "/override/custom.db",
	}, mapGetenv(env))
	if err != nil {
		t.Fatalf("parseServeConfig(cli override): %v", err)
	}
	if cliCfg.Port != 7070 {
		t.Errorf("Port = %d, want 7070", cliCfg.Port)
	}
	if cliCfg.Hosted {
		t.Errorf("Hosted = true, want false after --hosted=false override")
	}
	if cliCfg.BrainMode != "api" {
		t.Errorf("BrainMode = %q, want api", cliCfg.BrainMode)
	}
	if cliCfg.TargetPolicy != "group_average" {
		t.Errorf("TargetPolicy = %q, want group_average", cliCfg.TargetPolicy)
	}
	if cliCfg.LLMMaxConcurrency != 8 {
		t.Errorf("LLMMaxConcurrency = %d, want 8", cliCfg.LLMMaxConcurrency)
	}
	if cliCfg.DBPath != "/override/custom.db" {
		t.Errorf("DBPath = %q, want /override/custom.db", cliCfg.DBPath)
	}

	// Empty string env vars (as in .env / docker-compose defaults) must not break parsing.
	emptyEnvCfg, err := parseServeConfig(nil, mapGetenv(map[string]string{
		"LOCKIN_PORT":                 "",
		"LOCKIN_HOSTED":               "",
		"LOCKIN_BRAIN_MODE":           "",
		"LOCKIN_TARGET_POLICY":        "",
		"LOCKIN_AUTO_APPROVE_UPLOADS": "",
		"LOCKIN_LLM_MAX_CONCURRENCY":  "",
	}))
	if err != nil {
		t.Fatalf("parseServeConfig(empty env values): %v", err)
	}
	if emptyEnvCfg.Port != 8080 || emptyEnvCfg.BrainMode != "agent" || emptyEnvCfg.TargetPolicy != "shared_then_rotate" {
		t.Fatalf("unexpected defaults with empty env strings: %+v", emptyEnvCfg)
	}
}

func TestParseServeConfigValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		args []string
		env  map[string]string
	}{
		{name: "invalid brain-mode CLI", args: []string{"--brain-mode", "magic"}},
		{name: "invalid brain-mode env", env: map[string]string{"LOCKIN_BRAIN_MODE": "solo"}},
		{name: "invalid target-policy CLI", args: []string{"--target-policy", "random"}},
		{name: "invalid target-policy env", env: map[string]string{"LOCKIN_TARGET_POLICY": "oldest"}},
		{name: "invalid port CLI", args: []string{"--port", "70000"}},
		{name: "invalid port env", env: map[string]string{"LOCKIN_PORT": "notanint"}},
		{name: "invalid hosted bool env", env: map[string]string{"LOCKIN_HOSTED": "maybe"}},
		{name: "invalid concurrency CLI", args: []string{"--llm-max-concurrency", "0"}},
		{name: "invalid concurrency env", env: map[string]string{"LOCKIN_LLM_MAX_CONCURRENCY": "abc"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseServeConfig(tc.args, mapGetenv(tc.env)); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestRunBench(t *testing.T) {
	var turn atomic.Int32
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []llm.ChatMessage `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		sysPrompt := ""
		if len(req.Messages) > 0 {
			sysPrompt = req.Messages[0].Content
		}

		var content string
		if strings.Contains(sysPrompt, "referee for a disputed") {
			content = `{"why":"checks out","key":"right"}`
		} else if strings.Contains(sysPrompt, "blind answer-key verifier") {
			// Find which option ID holds the shuffled correct text.
			correctID := "A"
			if idx := strings.Index(req.Messages[1].Content, "{"); idx >= 0 {
				var blind struct {
					Options []struct {
						ID   string `json:"id"`
						Text string `json:"text"`
					} `json:"options"`
				}
				if err := json.Unmarshal([]byte(req.Messages[1].Content[idx:]), &blind); err == nil {
					for _, opt := range blind.Options {
						if strings.Contains(opt.Text, "doubles per RTT") ||
							strings.Contains(opt.Text, "O(log n)") ||
							strings.Contains(opt.Text, "Cache-Control") {
							correctID = opt.ID
							break
						}
					}
				}
			}
			b, _ := json.Marshal(map[string][]string{"correct": {correctID}})
			content = string(b)
		} else {
			n := turn.Add(1)
			prompts := []string{
				"What happens during TCP slow start?",
				"Which asymptotic bound describes binary search on a sorted array?",
				"What HTTP header controls shared proxy cache freshness?",
			}
			titles := []string{
				"TCP Slow Start",
				"Binary Search Complexity",
				"HTTP Cache-Control",
			}
			correctOpts := []string{
				"cwnd doubles per RTT",
				"O(log n) worst-case comparisons",
				"Cache-Control max-age directive",
			}
			idx := int(n-1) % len(prompts)
			qObj := map[string]any{
				"title":       titles[idx],
				"skill":       "tcp_congestion_control",
				"difficulty":  2,
				"type":        "single",
				"timer_sec":   60,
				"prompt":      prompts[idx],
				"explanation": "Derived directly from protocol/algorithm invariants.",
				"options": []map[string]string{
					{"id": "A", "text": correctOpts[idx]},
					{"id": "B", "text": "Constant fixed overhead independent of input"},
					{"id": "C", "text": "Drops connection immediately"},
					{"id": "D", "text": "Requires quadratic state space"},
				},
				"correct": []string{"A"},
			}
			rawQ, _ := json.Marshal(qObj)
			content = string(rawQ)
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{"content": content}},
			},
		})
	}))
	defer mockLLM.Close()

	var jsonBuf bytes.Buffer
	err := runBenchWithWriter([]string{
		"--llm-url", mockLLM.URL,
		"--llm-model", "test-model",
		"--turns", "2",
		"--json",
	}, mapGetenv(nil), &jsonBuf)
	if err != nil {
		t.Fatalf("runBenchWithWriter(--json): %v", err)
	}

	var rep llm.BenchReport
	if err := json.Unmarshal(jsonBuf.Bytes(), &rep); err != nil {
		t.Fatalf("decode BenchReport JSON: %v\nraw=%s", err, jsonBuf.String())
	}
	if rep.Model != "test-model" || rep.Turns != 2 || rep.Accepted != 2 || rep.Rejected != 0 || rep.VerifierPassed != 2 {
		t.Fatalf("unexpected BenchReport: %+v", rep)
	}

	var textBuf bytes.Buffer
	err = runBenchWithWriter([]string{
		"--llm-url", mockLLM.URL,
		"--llm-model", "test-model",
		"--turns", "1",
	}, mapGetenv(nil), &textBuf)
	if err != nil {
		t.Fatalf("runBenchWithWriter(table): %v", err)
	}
	outStr := textBuf.String()
	if !strings.Contains(outStr, "LOCKIN BENCHMARK REPORT") || !strings.Contains(outStr, "test-model") {
		t.Fatalf("unexpected benchmark summary output:\n%s", outStr)
	}
}

func TestRunExportOfflineDB(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	database, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	if _, err := database.EnsureDefaultRoom("r1", "CS3251 Cram", "agent", ""); err != nil {
		t.Fatalf("EnsureDefaultRoom: %v", err)
	}
	u, err := database.CreateUser("Alice", true)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	q1Payload := `{"title":"Missed Question Alpha","skill":"tcp","difficulty":2,"type":"single","timer_sec":60,"prompt":"Why does AIMD converge?","options":[{"id":"A","text":"Proportional backoff"},{"id":"B","text":"Random delay"}],"correct":["A"],"explanation":"Multiplicative decrease halves |x-y|."}`
	q1ID, err := database.InsertQuestion(&db.QuestionInput{
		RoomID:         "r1",
		Status:         "buffered",
		SkillKey:       "tcp",
		Difficulty:     2,
		QType:          "single",
		Title:          "Missed Question Alpha",
		PayloadJSON:    q1Payload,
		DedupSignature: "sig-alpha",
	})
	if err != nil {
		t.Fatalf("InsertQuestion q1: %v", err)
	}
	if err := database.MarkQuestionRevealed(q1ID); err != nil {
		t.Fatalf("MarkQuestionRevealed q1: %v", err)
	}
	score0 := 0.0
	if err := database.UpsertSubmission(&db.SubmissionInput{
		QuestionID: q1ID,
		UserID:     u.ID,
		AnswerJSON: `["B"]`,
		IsLockedIn: true,
		Score:      &score0,
	}); err != nil {
		t.Fatalf("UpsertSubmission q1: %v", err)
	}
	if _, err := database.InsertClarifyMessage(&db.ClarifyInput{
		QuestionID: q1ID,
		SenderType: "agent",
		SenderName: "LOCKIN AI",
		Content:    "Additive steps keep |x-y| constant while multiplicative decrease halves it.",
	}); err != nil {
		t.Fatalf("InsertClarifyMessage: %v", err)
	}

	q2Payload := `{"title":"Mastered Question Beta","skill":"dns","difficulty":1,"type":"single","timer_sec":60,"prompt":"What port does DNS use?","options":[{"id":"A","text":"53"},{"id":"B","text":"80"}],"correct":["A"],"explanation":"DNS listens on UDP/TCP 53."}`
	q2ID, err := database.InsertQuestion(&db.QuestionInput{
		RoomID:         "r1",
		Status:         "buffered",
		SkillKey:       "dns",
		Difficulty:     1,
		QType:          "single",
		Title:          "Mastered Question Beta",
		PayloadJSON:    q2Payload,
		DedupSignature: "sig-beta",
	})
	if err != nil {
		t.Fatalf("InsertQuestion q2: %v", err)
	}
	if err := database.MarkQuestionRevealed(q2ID); err != nil {
		t.Fatalf("MarkQuestionRevealed q2: %v", err)
	}
	score1 := 1.0
	if err := database.UpsertSubmission(&db.SubmissionInput{
		QuestionID: q2ID,
		UserID:     u.ID,
		AnswerJSON: `["A"]`,
		IsLockedIn: true,
		Score:      &score1,
	}); err != nil {
		t.Fatalf("UpsertSubmission q2: %v", err)
	}
	_ = database.Close()

	// 1. Default misses-md excludes mastered q2 and includes missed q1 + clarify
	var mdBuf bytes.Buffer
	if err := runExportWithWriter([]string{"--db", dbPath, "--room", "r1"}, mapGetenv(nil), &mdBuf); err != nil {
		t.Fatalf("runExport misses-md: %v", err)
	}
	md := mdBuf.String()
	if !strings.Contains(md, "Missed Question Alpha") || strings.Contains(md, "Mastered Question Beta") {
		t.Fatalf("unexpected misses-md output:\n%s", md)
	}
	if !strings.Contains(md, "Multiplicative decrease halves") || !strings.Contains(md, "Additive steps keep") {
		t.Fatalf("expected explanation and clarify in misses-md:\n%s", md)
	}

	// 2. --all includes both q1 and q2
	var allBuf bytes.Buffer
	if err := runExportWithWriter([]string{"--db", dbPath, "--room", "r1", "--all"}, mapGetenv(nil), &allBuf); err != nil {
		t.Fatalf("runExport --all: %v", err)
	}
	if !strings.Contains(allBuf.String(), "Missed Question Alpha") || !strings.Contains(allBuf.String(), "Mastered Question Beta") {
		t.Fatalf("expected both questions in --all export:\n%s", allBuf.String())
	}

	// 3. misses-tex writes file via --out
	texOut := filepath.Join(tmpDir, "sheet.tex")
	if err := runExportWithWriter([]string{"--db", dbPath, "--room", "r1", "--format", "misses-tex", "--out", texOut}, mapGetenv(nil), &bytes.Buffer{}); err != nil {
		t.Fatalf("runExport misses-tex: %v", err)
	}
	texBytes, err := os.ReadFile(texOut)
	if err != nil {
		t.Fatalf("read texOut: %v", err)
	}
	if !strings.Contains(string(texBytes), `\documentclass`) || !strings.Contains(string(texBytes), "Missed Question Alpha") {
		t.Fatalf("unexpected misses-tex output:\n%s", string(texBytes))
	}

	// 4. pack-json round-trips through export.ParsePackJSON with all revealed questions
	var packBuf bytes.Buffer
	if err := runExportWithWriter([]string{"--db", dbPath, "--room", "r1", "--format", "pack-json"}, mapGetenv(nil), &packBuf); err != nil {
		t.Fatalf("runExport pack-json: %v", err)
	}
	pack, err := export.ParsePackJSON(packBuf.Bytes())
	if err != nil {
		t.Fatalf("ParsePackJSON: %v", err)
	}
	if pack.RoomTitle != "CS3251 Cram" || len(pack.Questions) != 2 {
		t.Fatalf("unexpected pack: title=%q questions=%d", pack.RoomTitle, len(pack.Questions))
	}

	// 5. Missing room / invalid format fail cleanly
	if err := runExportWithWriter([]string{"--db", dbPath, "--room", "nonexistent"}, mapGetenv(nil), &bytes.Buffer{}); err == nil {
		t.Fatal("expected error for unknown room")
	}
	if err := runExportWithWriter([]string{"--db", dbPath, "--room", "r1", "--format", "csv"}, mapGetenv(nil), &bytes.Buffer{}); err == nil {
		t.Fatal("expected error for invalid format")
	}
}

func TestParseTrustedProxies(t *testing.T) {
	got, err := parseTrustedProxies(" 172.16.0.0/12, 10.1.2.3 ,,fd00::/8")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"172.16.0.0/12", "10.1.2.3/32", "fd00::/8"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i].String() != want[i] {
			t.Errorf("entry %d = %s, want %s", i, got[i], want[i])
		}
	}
	if _, err := parseTrustedProxies("172.16.0.0/12,not-an-ip"); err == nil {
		t.Fatal("expected an error for an invalid entry")
	}
}

func TestParseServeConfigAdmins(t *testing.T) {
	cfg, err := parseServeConfig(nil, mapGetenv(nil))
	if err != nil || cfg.Admins != "" {
		t.Fatalf("default admins = %q, %v; want empty (admin page disabled)", cfg.Admins, err)
	}
	cfg, err = parseServeConfig(nil, mapGetenv(map[string]string{"LOCKIN_ADMINS": "Alice, bob"}))
	if err != nil || cfg.Admins != "Alice, bob" {
		t.Fatalf("env admins = %q, %v", cfg.Admins, err)
	}
	cfg, err = parseServeConfig([]string{"--admins", "carol"}, mapGetenv(map[string]string{"LOCKIN_ADMINS": "Alice"}))
	if err != nil || cfg.Admins != "carol" {
		t.Fatalf("flag must override env: %q, %v", cfg.Admins, err)
	}
}
