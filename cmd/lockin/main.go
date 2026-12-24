// Command lockin runs the single-binary LockIn study server and Coding-Agent CLI bridge.
package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/amuhak/lockin/internal/agent"
	"github.com/amuhak/lockin/internal/auth"
	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/export"
	"github.com/amuhak/lockin/internal/library"
	"github.com/amuhak/lockin/internal/llm"
	"github.com/amuhak/lockin/internal/question"
	"github.com/amuhak/lockin/internal/room"
	"github.com/amuhak/lockin/internal/server"
	"github.com/amuhak/lockin/internal/vision"
	"github.com/amuhak/lockin/ui"
)

// version is stamped at build time from the release tag (-ldflags "-X main.version=0.5.0").
var version = "dev"

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}

	sub := os.Args[1]
	args := os.Args[2:]

	var err error
	switch sub {
	case "serve":
		err = runServe(args)
	case "eject-ui":
		err = runEjectUI(args)
	case "state":
		err = runState(args)
	case "wait":
		err = runWait(args)
	case "push":
		err = runPush(args)
	case "reply":
		err = runReply(args)
	case "grade":
		err = runGrade(args)
	case "regrade":
		err = runRegrade(args)
	case "mcp":
		err = runMCP(args)
	case "bench":
		err = runBench(args)
	case "export":
		err = runExport(args)
	case "import":
		err = runImport(args)
	case "version", "-v", "--version":
		fmt.Printf("lockin v%s\n", version)
		return
	case "help", "-h", "--help":
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n\n", sub)
		printUsage()
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Fprintf(os.Stderr, `LockIn v%s — Single-Binary Adaptive Multiplayer Study Server

Usage:
  lockin serve      Start local or hosted multiplayer study server & LLM/agent bridge
  lockin eject-ui   Extract embedded HTML/CSS/JS/vendor assets for live customization
  lockin state      Fetch compact room snapshot from /state
  lockin wait       Long-poll GET /wait for prioritized agent work
  lockin push       Validate and push a question JSON (stdin or file) to /push
  lockin reply      Post an Ask Why / Dispute reply to /reply
  lockin grade      Submit rubric grades for a GRADING short_answer question to /grade
  lockin regrade    Submit an audited question revision patch to /regrade
  lockin mcp        Run stdio JSON-RPC 2.0 MCP server for a LockIn room
  lockin bench      Benchmark an OpenAI-compatible LLM against LockIn validation + verifier
  lockin export     Export misses or replay pack (from --url or offline --db)
  lockin import     Import a .lockin.json replay pack into a room via /import
  lockin version    Print binary version

Run 'lockin <subcommand> -h' for flags.
`, version)
}

type serveConfig struct {
	Port               int
	Bind               string
	DataDir            string
	DBPath             string
	UploadsDir         string
	RoomID             string
	Title              string
	RoomToken          string
	Hosted             bool
	InviteCode         string
	Admins             string // comma-separated usernames allowed on /admin; "" disables it when hosted
	BrainMode          string
	TargetPolicy       string
	AutoApproveUploads bool
	TrustNames         bool
	UIDir              string
	Extractor          string
	LLMURL             string
	LLMAPIKey          string
	LLMModel           string
	VerifierURL        string
	CodeReviewURL      string
	CodeReviewModel    string
	VerifierAPIKey     string
	VerifierModel      string
	LLMMaxConcurrency  int
	LLMThinkingTokens  int
	LLMReasoningEffort string
	VisionURL          string // vision model; defaults to the primary --llm-* values
	VisionAPIKey       string
	VisionModel        string
	VisionPagesPerCall int
	VisionConcurrency  int
	MaxPlayers         int           // per-room member cap; 0 = unlimited
	NoTrustProxy       bool          // ignore X-Forwarded-For from loopback peers (rate-limit IPs)
	TrustedProxies     string        // comma-separated CIDRs/IPs whose X-Forwarded-For is also trusted
	JoinRateLimit      int           // new-member joins per minute per client IP; 0 = unlimited
	ClarifyTimeout     time.Duration // unanswered Ask Why hold; 0 = room default (60s)
	DisconnectGrace    time.Duration // dropped stream counts as idle after this; 0 = default (15s); <0 disables
	LongQuestionGrace  time.Duration // extra blur grace on numeric/short_answer; 0 = default (60s); <0 disables
	BackupDir          string        // periodic + pre-migration backups; "" = <db dir>/backups
	BackupInterval     time.Duration // periodic backup cadence; 0 disables periodic backups
	BackupKeep         int           // newest periodic backups retained
}

func parseServeConfig(args []string, getenv func(string) string) (*serveConfig, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}

	defPort, err := envInt(getenv, "LOCKIN_PORT", 8080)
	if err != nil {
		return nil, err
	}
	defHosted, err := envBool(getenv, "LOCKIN_HOSTED", false)
	if err != nil {
		return nil, err
	}
	defAutoApprove, err := envBool(getenv, "LOCKIN_AUTO_APPROVE_UPLOADS", false)
	if err != nil {
		return nil, err
	}
	defTrustNames, err := envBool(getenv, "LOCKIN_TRUST_NAMES", false)
	if err != nil {
		return nil, err
	}
	defLLMConcurrency, err := envInt(getenv, "LOCKIN_LLM_MAX_CONCURRENCY", 2)
	if err != nil {
		return nil, err
	}
	defLLMThinking, err := envInt(getenv, "LOCKIN_LLM_THINKING_TOKENS", 0)
	if err != nil {
		return nil, err
	}

	defVisionPages, err := envInt(getenv, "LOCKIN_VISION_PAGES_PER_CALL", vision.DefaultPagesPerCall)
	if err != nil {
		return nil, err
	}
	defVisionConcurrency, err := envInt(getenv, "LOCKIN_VISION_CONCURRENCY", vision.DefaultConcurrency)
	if err != nil {
		return nil, err
	}

	defMaxPlayers, err := envInt(getenv, "LOCKIN_MAX_PLAYERS", 100)
	if err != nil {
		return nil, err
	}
	defJoinRate, err := envInt(getenv, "LOCKIN_JOIN_RATE_LIMIT", 60)
	if err != nil {
		return nil, err
	}
	defNoTrustProxy, err := envBool(getenv, "LOCKIN_NO_TRUST_PROXY", false)
	if err != nil {
		return nil, err
	}
	defClarify, err := envDuration(getenv, "LOCKIN_CLARIFY_TIMEOUT", 0)
	if err != nil {
		return nil, err
	}
	defDisconnect, err := envDuration(getenv, "LOCKIN_DISCONNECT_GRACE", 0)
	if err != nil {
		return nil, err
	}
	defLongQuestion, err := envDuration(getenv, "LOCKIN_LONG_QUESTION_GRACE", 0)
	if err != nil {
		return nil, err
	}

	defBackupInterval, err := envDuration(getenv, "LOCKIN_BACKUP_INTERVAL", 24*time.Hour)
	if err != nil {
		return nil, err
	}
	defBackupKeep, err := envInt(getenv, "LOCKIN_BACKUP_KEEP", db.DefaultBackupKeep)
	if err != nil {
		return nil, err
	}

	envDB := strings.TrimSpace(getenv("LOCKIN_DB"))
	envUploads := strings.TrimSpace(getenv("LOCKIN_UPLOADS_DIR"))

	fsFlags := flag.NewFlagSet("serve", flag.ContinueOnError)
	cfg := &serveConfig{}

	fsFlags.IntVar(&cfg.Port, "port", defPort, "HTTP listen port (env: LOCKIN_PORT)")
	fsFlags.StringVar(&cfg.Bind, "bind", envStr(getenv, "LOCKIN_BIND", "0.0.0.0"), "Bind address (env: LOCKIN_BIND)")
	fsFlags.StringVar(&cfg.DataDir, "data-dir", envStr(getenv, "LOCKIN_DATA_DIR", ""), "Base persistent data directory for lockin.db and uploads (env: LOCKIN_DATA_DIR)")
	fsFlags.StringVar(&cfg.DBPath, "db", envDB, "SQLite database file path (env: LOCKIN_DB)")
	fsFlags.StringVar(&cfg.UploadsDir, "uploads-dir", envUploads, "Room library uploads directory (env: LOCKIN_UPLOADS_DIR)")
	fsFlags.StringVar(&cfg.RoomID, "room", envStr(getenv, "LOCKIN_ROOM", "default"), "Default room ID in local mode (env: LOCKIN_ROOM)")
	fsFlags.StringVar(&cfg.Title, "title", envStr(getenv, "LOCKIN_TITLE", "LockIn Study Room"), "Default room display title (env: LOCKIN_TITLE)")
	fsFlags.StringVar(&cfg.RoomToken, "room-token", envStr(getenv, "LOCKIN_ROOM_TOKEN", ""), "Override room agent bearer token (env: LOCKIN_ROOM_TOKEN)")
	fsFlags.BoolVar(&cfg.Hosted, "hosted", defHosted, "Enable hosted multi-room account mode (env: LOCKIN_HOSTED)")
	fsFlags.StringVar(&cfg.InviteCode, "invite-code", envStr(getenv, "LOCKIN_INVITE_CODE", ""), "Optional invite code required for registration in hosted mode (env: LOCKIN_INVITE_CODE)")
	fsFlags.StringVar(&cfg.Admins, "admins", envStr(getenv, "LOCKIN_ADMINS", ""), "Comma-separated usernames allowed on the /admin usage page; empty disables it in hosted mode (env: LOCKIN_ADMINS)")
	fsFlags.StringVar(&cfg.BrainMode, "brain-mode", envStr(getenv, "LOCKIN_BRAIN_MODE", "agent"), "Room brain mode: agent, api, or hybrid (env: LOCKIN_BRAIN_MODE)")
	fsFlags.StringVar(&cfg.TargetPolicy, "target-policy", envStr(getenv, "LOCKIN_TARGET_POLICY", "shared_then_rotate"), "Adaptive target policy: shared_then_rotate, weakest_active, rotating_focus, or group_average (env: LOCKIN_TARGET_POLICY)")
	fsFlags.BoolVar(&cfg.AutoApproveUploads, "auto-approve-uploads", defAutoApprove, "Automatically approve uploaded library sources (env: LOCKIN_AUTO_APPROVE_UPLOADS)")
	fsFlags.BoolVar(&cfg.TrustNames, "trust-names", defTrustNames, "Allow joining by existing display name without pair code (env: LOCKIN_TRUST_NAMES)")
	fsFlags.StringVar(&cfg.UIDir, "ui-dir", envStr(getenv, "LOCKIN_UI_DIR", ""), "Optional directory to override embedded UI assets live (env: LOCKIN_UI_DIR)")
	fsFlags.StringVar(&cfg.Extractor, "extractor", envStr(getenv, "LOCKIN_EXTRACTOR", ""), "Optional host-side PDF extractor command hook (env: LOCKIN_EXTRACTOR)")
	fsFlags.StringVar(&cfg.LLMURL, "llm-url", envStr(getenv, "LOCKIN_LLM_URL", ""), "OpenAI-compatible LLM base URL (env: LOCKIN_LLM_URL)")
	fsFlags.StringVar(&cfg.LLMAPIKey, "llm-api-key", envStr(getenv, "LOCKIN_LLM_API_KEY", ""), "Primary LLM API key (env: LOCKIN_LLM_API_KEY)")
	fsFlags.StringVar(&cfg.LLMModel, "llm-model", envStr(getenv, "LOCKIN_LLM_MODEL", ""), "Primary LLM model name (env: LOCKIN_LLM_MODEL)")
	fsFlags.StringVar(&cfg.VerifierURL, "verifier-url", envStr(getenv, "LOCKIN_VERIFIER_URL", ""), "Optional secondary verifier/tutor LLM base URL (env: LOCKIN_VERIFIER_URL)")
	fsFlags.StringVar(&cfg.CodeReviewURL, "code-review-url", envStr(getenv, "LOCKIN_CODE_REVIEW_URL", ""), "Optional LLM base URL whose model can run code; reviews each answer key as an extra check (env: LOCKIN_CODE_REVIEW_URL)")
	fsFlags.StringVar(&cfg.CodeReviewModel, "code-review-model", envStr(getenv, "LOCKIN_CODE_REVIEW_MODEL", ""), "Model name for --code-review-url (env: LOCKIN_CODE_REVIEW_MODEL)")
	fsFlags.StringVar(&cfg.VerifierAPIKey, "verifier-api-key", envStr(getenv, "LOCKIN_VERIFIER_API_KEY", ""), "Secondary verifier LLM API key (env: LOCKIN_VERIFIER_API_KEY)")
	fsFlags.StringVar(&cfg.VerifierModel, "verifier-model", envStr(getenv, "LOCKIN_VERIFIER_MODEL", ""), "Secondary verifier LLM model name (env: LOCKIN_VERIFIER_MODEL)")
	fsFlags.IntVar(&cfg.LLMMaxConcurrency, "llm-max-concurrency", defLLMConcurrency, "Max concurrent outbound LLM requests across rooms (env: LOCKIN_LLM_MAX_CONCURRENCY)")
	fsFlags.StringVar(&cfg.LLMReasoningEffort, "llm-reasoning-effort", envStr(getenv, "LOCKIN_LLM_REASONING_EFFORT", ""), "reasoning_effort sent to the LLM (and to the vision model on the same URL), e.g. low, medium, high; empty sends none (env: LOCKIN_LLM_REASONING_EFFORT)")
	fsFlags.IntVar(&cfg.LLMThinkingTokens, "llm-thinking-tokens", defLLMThinking, "Tokens (and matching time) a model may spend on thinking per LLM call, on top of the answer; 0 adds none (env: LOCKIN_LLM_THINKING_TOKENS)")
	fsFlags.StringVar(&cfg.VisionURL, "vision-url", envStr(getenv, "LOCKIN_VISION_URL", ""), "OpenAI-compatible vision model base URL used to convert images and PDFs to Markdown; defaults to --llm-url (env: LOCKIN_VISION_URL)")
	fsFlags.StringVar(&cfg.VisionAPIKey, "vision-api-key", envStr(getenv, "LOCKIN_VISION_API_KEY", ""), "Vision model API key; defaults to --llm-api-key (env: LOCKIN_VISION_API_KEY)")
	fsFlags.StringVar(&cfg.VisionModel, "vision-model", envStr(getenv, "LOCKIN_VISION_MODEL", ""), "Vision model name; defaults to --llm-model (env: LOCKIN_VISION_MODEL)")
	fsFlags.IntVar(&cfg.VisionPagesPerCall, "vision-pages-per-call", defVisionPages, "Pages sent per vision request; 5 measured fastest (env: LOCKIN_VISION_PAGES_PER_CALL)")
	fsFlags.IntVar(&cfg.VisionConcurrency, "vision-concurrency", defVisionConcurrency, "Concurrent vision requests; 1 suits a local GPU (env: LOCKIN_VISION_CONCURRENCY)")
	fsFlags.IntVar(&cfg.MaxPlayers, "max-players", defMaxPlayers, "Max players per room, 0 = unlimited (env: LOCKIN_MAX_PLAYERS)")
	fsFlags.IntVar(&cfg.JoinRateLimit, "join-rate-limit", defJoinRate, "Max new joins per minute per client IP, 0 = unlimited (env: LOCKIN_JOIN_RATE_LIMIT)")
	fsFlags.BoolVar(&cfg.NoTrustProxy, "no-trust-proxy", defNoTrustProxy, "Do not trust X-Forwarded-For from loopback proxies when rate-limiting by IP (env: LOCKIN_NO_TRUST_PROXY)")
	fsFlags.StringVar(&cfg.TrustedProxies, "trusted-proxies", envStr(getenv, "LOCKIN_TRUSTED_PROXIES", ""), "Comma-separated CIDRs/IPs (besides loopback) whose X-Forwarded-For is trusted for rate limits, e.g. a Docker network (env: LOCKIN_TRUSTED_PROXIES)")
	fsFlags.DurationVar(&cfg.ClarifyTimeout, "clarify-timeout", defClarify, "How long an unanswered Ask Why blocks vote-to-next, Go duration, 0 = default 60s (env: LOCKIN_CLARIFY_TIMEOUT)")
	fsFlags.DurationVar(&cfg.DisconnectGrace, "disconnect-grace", defDisconnect, "Dropped stream counts as idle only after this, Go duration, 0 = default 15s, <0 disables (env: LOCKIN_DISCONNECT_GRACE)")
	fsFlags.DurationVar(&cfg.LongQuestionGrace, "long-question-grace", defLongQuestion, "Extra blur grace on numeric/short_answer while active, Go duration, 0 = default 60s, <0 disables (env: LOCKIN_LONG_QUESTION_GRACE)")
	fsFlags.StringVar(&cfg.BackupDir, "backup-dir", envStr(getenv, "LOCKIN_BACKUP_DIR", ""), "Directory for database backups; default <db dir>/backups (env: LOCKIN_BACKUP_DIR)")
	fsFlags.DurationVar(&cfg.BackupInterval, "backup-interval", defBackupInterval, "Periodic database backup interval, Go duration, 0 disables (env: LOCKIN_BACKUP_INTERVAL)")
	fsFlags.IntVar(&cfg.BackupKeep, "backup-keep", defBackupKeep, "Periodic backups to retain (env: LOCKIN_BACKUP_KEEP)")

	if err := fsFlags.Parse(args); err != nil {
		return nil, err
	}

	setFlags := make(map[string]bool)
	fsFlags.Visit(func(f *flag.Flag) {
		setFlags[f.Name] = true
	})

	cfg.Bind = strings.TrimSpace(cfg.Bind)
	cfg.DataDir = strings.TrimSpace(cfg.DataDir)
	cfg.DBPath = strings.TrimSpace(cfg.DBPath)
	cfg.UploadsDir = strings.TrimSpace(cfg.UploadsDir)
	cfg.BackupDir = strings.TrimSpace(cfg.BackupDir)
	cfg.RoomID = strings.TrimSpace(cfg.RoomID)
	if cfg.RoomID == "" {
		cfg.RoomID = "default"
	}
	cfg.Title = strings.TrimSpace(cfg.Title)
	if cfg.Title == "" {
		cfg.Title = "LockIn Study Room"
	}
	cfg.RoomToken = strings.TrimSpace(cfg.RoomToken)
	cfg.InviteCode = strings.TrimSpace(cfg.InviteCode)
	if _, err := parseTrustedProxies(cfg.TrustedProxies); err != nil {
		return nil, err
	}
	cfg.BrainMode = strings.ToLower(strings.TrimSpace(cfg.BrainMode))
	cfg.TargetPolicy = strings.ToLower(strings.TrimSpace(cfg.TargetPolicy))
	cfg.UIDir = strings.TrimSpace(cfg.UIDir)
	cfg.Extractor = strings.TrimSpace(cfg.Extractor)
	cfg.LLMURL = strings.TrimSpace(cfg.LLMURL)
	cfg.LLMAPIKey = strings.TrimSpace(cfg.LLMAPIKey)
	cfg.LLMModel = strings.TrimSpace(cfg.LLMModel)
	cfg.VisionURL = strings.TrimSpace(cfg.VisionURL)
	cfg.VisionAPIKey = strings.TrimSpace(cfg.VisionAPIKey)
	cfg.VisionModel = strings.TrimSpace(cfg.VisionModel)
	// Each vision setting falls back to its primary LLM counterpart independently, so a bare
	// --vision-model reuses the primary endpoint and key.
	if cfg.VisionURL == "" {
		cfg.VisionURL = cfg.LLMURL
	}
	if cfg.VisionAPIKey == "" {
		cfg.VisionAPIKey = cfg.LLMAPIKey
	}
	if cfg.VisionModel == "" {
		cfg.VisionModel = cfg.LLMModel
	}
	cfg.VerifierURL = strings.TrimSpace(cfg.VerifierURL)
	cfg.VerifierAPIKey = strings.TrimSpace(cfg.VerifierAPIKey)
	cfg.VerifierModel = strings.TrimSpace(cfg.VerifierModel)

	if !setFlags["db"] && envDB == "" {
		if cfg.DataDir != "" {
			cfg.DBPath = filepath.Join(cfg.DataDir, "lockin.db")
		} else {
			cfg.DBPath = "lockin.db"
		}
	}
	if !setFlags["uploads-dir"] && envUploads == "" {
		if cfg.DataDir != "" {
			cfg.UploadsDir = filepath.Join(cfg.DataDir, "uploads")
		} else {
			cfg.UploadsDir = "uploads"
		}
	}

	if cfg.DBPath == "" {
		return nil, errors.New("--db path must not be empty")
	}
	if cfg.UploadsDir == "" {
		return nil, errors.New("--uploads-dir must not be empty")
	}
	if cfg.BackupInterval < 0 {
		return nil, fmt.Errorf("--backup-interval must be >= 0, got %s", cfg.BackupInterval)
	}
	if cfg.BackupKeep < 1 {
		return nil, fmt.Errorf("--backup-keep must be >= 1, got %d", cfg.BackupKeep)
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		return nil, fmt.Errorf("--port must be between 1 and 65535, got %d", cfg.Port)
	}
	switch cfg.BrainMode {
	case "agent", "api", "hybrid":
	default:
		return nil, fmt.Errorf("invalid --brain-mode %q (must be agent, api, or hybrid)", cfg.BrainMode)
	}
	switch cfg.TargetPolicy {
	case "shared_then_rotate", "weakest_active", "rotating_focus", "group_average":
	default:
		return nil, fmt.Errorf("invalid --target-policy %q (must be shared_then_rotate, weakest_active, rotating_focus, or group_average)", cfg.TargetPolicy)
	}
	if cfg.LLMMaxConcurrency < 1 {
		return nil, fmt.Errorf("--llm-max-concurrency must be >= 1, got %d", cfg.LLMMaxConcurrency)
	}
	if cfg.LLMThinkingTokens < 0 || cfg.LLMThinkingTokens > 100000 {
		return nil, fmt.Errorf("--llm-thinking-tokens must be between 0 and 100000, got %d", cfg.LLMThinkingTokens)
	}

	if cfg.VisionPagesPerCall < 1 {
		return nil, fmt.Errorf("--vision-pages-per-call must be >= 1, got %d", cfg.VisionPagesPerCall)
	}
	if cfg.VisionConcurrency < 1 {
		return nil, fmt.Errorf("--vision-concurrency must be >= 1, got %d", cfg.VisionConcurrency)
	}

	if cfg.MaxPlayers < 0 {
		return nil, fmt.Errorf("--max-players must be >= 0, got %d", cfg.MaxPlayers)
	}
	if cfg.JoinRateLimit < 0 {
		return nil, fmt.Errorf("--join-rate-limit must be >= 0, got %d", cfg.JoinRateLimit)
	}
	if cfg.ClarifyTimeout < 0 {
		return nil, fmt.Errorf("--clarify-timeout must be >= 0, got %s", cfg.ClarifyTimeout)
	}

	return cfg, nil
}

// unlimitedIfZero maps the CLI convention (0 = unlimited) onto the library one (<0 = unlimited).
func unlimitedIfZero(n int) int {
	if n == 0 {
		return -1
	}
	return n
}

func envStr(getenv func(string) string, key, fallback string) string {
	if v := strings.TrimSpace(getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envInt(getenv func(string) string, key string, fallback int) (int, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return fallback, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid %s=%q: %w", key, raw, err)
	}
	return v, nil
}

func envDuration(getenv func(string) string, key string, fallback time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return fallback, nil
	}
	v, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid %s=%q: %w", key, raw, err)
	}
	return v, nil
}

func envBool(getenv func(string) string, key string, fallback bool) (bool, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return fallback, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("invalid %s=%q: %w", key, raw, err)
	}
	return v, nil
}

func runServe(args []string) error {
	cfg, err := parseServeConfig(args, os.Getenv)
	if err != nil {
		return err
	}

	if cfg.UIDir != "" {
		info, statErr := os.Stat(cfg.UIDir)
		if statErr != nil || !info.IsDir() {
			return fmt.Errorf("--ui-dir %q is not an accessible directory", cfg.UIDir)
		}
	}

	if cfg.DBPath != ":memory:" && !strings.HasPrefix(cfg.DBPath, "file:") {
		if dir := filepath.Dir(cfg.DBPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("create db dir: %w", err)
			}
		}
	}
	if err := os.MkdirAll(cfg.UploadsDir, 0o755); err != nil {
		return fmt.Errorf("create uploads dir: %w", err)
	}
	libStore := &library.Store{RootDir: cfg.UploadsDir}

	backupDir := cfg.BackupDir
	if backupDir == "" {
		backupDir = db.DefaultBackupDir(cfg.DBPath)
	}
	database, err := db.OpenWithOptions(cfg.DBPath, db.Options{BackupDir: backupDir})
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	defer database.Close()
	stopBackups := database.StartPeriodicBackups(db.BackupConfig{
		Dir:      backupDir,
		Interval: cfg.BackupInterval,
		Keep:     cfg.BackupKeep,
		Logf: func(format string, args ...any) {
			fmt.Fprintf(os.Stderr, "lockin: "+format+"\n", args...)
		},
	})
	defer stopBackups() // runs before database.Close

	authMgr, err := auth.NewManager(database)
	if err != nil {
		return fmt.Errorf("init auth: %w", err)
	}

	llmEng := llm.NewEngine(database, llm.EngineConfig{
		LLM: llm.ModelConfig{
			BaseURL: cfg.LLMURL,
			APIKey:  cfg.LLMAPIKey,
			Model:   cfg.LLMModel,

			ReasoningEffort: cfg.LLMReasoningEffort,
		},
		Verifier: llm.ModelConfig{
			BaseURL: cfg.VerifierURL,
			APIKey:  cfg.VerifierAPIKey,
			Model:   cfg.VerifierModel,
		},
		// Low effort is enough: the code settles the question, and most reviews then take seconds.
		CodeReviewer:   llm.ModelConfig{BaseURL: strings.TrimSpace(cfg.CodeReviewURL), Model: strings.TrimSpace(cfg.CodeReviewModel), ReasoningEffort: "low"},
		MaxConcurrency: cfg.LLMMaxConcurrency,
		ThinkingTokens: cfg.LLMThinkingTokens,
		HealthEvery:    10 * time.Second,
	})
	defer llmEng.CloseAll()

	mgr := room.NewManager(database, room.ManagerConfig{
		TrustNames:        cfg.TrustNames,
		MaxPlayers:        unlimitedIfZero(cfg.MaxPlayers),
		ClarifyTimeout:    cfg.ClarifyTimeout,
		DisconnectGrace:   cfg.DisconnectGrace,
		LongQuestionGrace: cfg.LongQuestionGrace,
		OnHubOpen:         llmEng.StartRoom,
		OnHubClose:        llmEng.StopRoom,
	})
	defer mgr.CloseAll()

	var rawToken, tokHash string
	if !cfg.Hosted {
		rawToken, tokHash, err = resolveRoomToken(database, cfg.RoomID, cfg.RoomToken)
		if err != nil {
			return err
		}
		rm, err := database.EnsureDefaultRoom(cfg.RoomID, cfg.Title, cfg.BrainMode, tokHash)
		if err != nil {
			return fmt.Errorf("ensure room: %w", err)
		}
		if err := syncDefaultRoomSettings(database, rm, cfg, tokHash); err != nil {
			return err
		}
		if _, err := mgr.GetOrLoad(cfg.RoomID); err != nil {
			return fmt.Errorf("load default room: %w", err)
		}
	}
	if err := scrubLegacyRoomTokens(database); err != nil {
		return err
	}

	visionCfg := vision.Config{
		BaseURL:      cfg.VisionURL,
		APIKey:       cfg.VisionAPIKey,
		Model:        cfg.VisionModel,
		PagesPerCall: cfg.VisionPagesPerCall,
		Concurrency:  cfg.VisionConcurrency,
	}
	if cfg.VisionURL == cfg.LLMURL {
		visionCfg.Effort = strings.TrimSpace(cfg.LLMReasoningEffort)
	}
	srv, err := server.NewMulti(database, authMgr, mgr, server.Options{
		RoomID:             cfg.RoomID,
		DefaultRoomID:      cfg.RoomID,
		Manager:            mgr,
		UIDir:              cfg.UIDir,
		TokenHash:          tokHash,
		TrustNames:         cfg.TrustNames,
		Hosted:             cfg.Hosted,
		InviteCode:         cfg.InviteCode,
		Admins:             strings.Split(cfg.Admins, ","),
		LLM:                llmEng,
		Library:            libStore,
		ExtractorCmd:       cfg.Extractor,
		Vision:             visionCfg,
		AutoApproveUploads: cfg.AutoApproveUploads,
		Version:            version,
		JoinRateLimit:      unlimitedIfZero(cfg.JoinRateLimit),
		NoTrustProxy:       cfg.NoTrustProxy,
		TrustedProxies:     mustParseTrustedProxies(cfg.TrustedProxies),
	})
	if err != nil {
		return fmt.Errorf("init http server: %w", err)
	}
	defer srv.Close() // stop background vision conversions on shutdown

	addr := fmt.Sprintf("%s:%d", cfg.Bind, cfg.Port)
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	printServeBanner(cfg, rawToken, llmEng.HasLLM())

	// Re-queue source indexing a restart interrupted, and give older uploads a status.
	go srv.ResumeSourceIndexing()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		return nil
	}
}

func syncDefaultRoomSettings(database *db.DB, rm *db.Room, cfg *serveConfig, tokHash string) error {
	var (
		bmPtr  *string
		tpPtr  *string
		tokPtr *string
	)
	if rm.BrainMode != cfg.BrainMode {
		bm := cfg.BrainMode
		bmPtr = &bm
	}
	if rm.TargetPolicy != cfg.TargetPolicy {
		tp := cfg.TargetPolicy
		tpPtr = &tp
	}
	existingHash := ""
	if rm.AgentTokenHash != nil {
		existingHash = *rm.AgentTokenHash
	}
	if existingHash != tokHash {
		th := tokHash
		tokPtr = &th
	}
	if bmPtr != nil || tpPtr != nil || tokPtr != nil {
		if _, err := database.UpdateRoomSettings(cfg.RoomID, nil, bmPtr, tpPtr, nil, nil, nil, tokPtr, nil); err != nil {
			return fmt.Errorf("sync room settings: %w", err)
		}
	}
	return nil
}

func printServeBanner(cfg *serveConfig, rawToken string, hasLLM bool) {
	displayHost := cfg.Bind
	if displayHost == "" || displayHost == "0.0.0.0" || displayHost == "::" {
		displayHost = "localhost"
	}
	baseURL := fmt.Sprintf("http://%s:%d", displayHost, cfg.Port)

	modeLabel := "LOCAL (single room)"
	if cfg.Hosted {
		if cfg.InviteCode != "" {
			modeLabel = "HOSTED (multi-room accounts, invite-gated)"
		} else {
			modeLabel = "HOSTED (multi-room accounts)"
		}
	}

	uiSource := "embedded (dist/ minified+gzip)"
	if cfg.UIDir != "" {
		uiSource = "live dir (" + cfg.UIDir + ")"
	}

	llmStatus := "disabled (external coding agent only)"
	if hasLLM {
		modelName := cfg.LLMModel
		if modelName == "" {
			modelName = "<unspecified model>"
		}
		llmStatus = fmt.Sprintf("enabled (%s @ %s, concurrency=%d)", modelName, cfg.LLMURL, cfg.LLMMaxConcurrency)
	}

	visionStatus := "disabled (images and PDFs keep their text-only handling)"
	if cfg.VisionURL != "" && cfg.VisionModel != "" {
		visionStatus = fmt.Sprintf("enabled (%s @ %s, %d pages/call, concurrency=%d)", cfg.VisionModel, cfg.VisionURL, cfg.VisionPagesPerCall, cfg.VisionConcurrency)
	}

	verifierStatus := "disabled"
	if cfg.VerifierURL != "" {
		vModel := cfg.VerifierModel
		if vModel == "" {
			vModel = cfg.LLMModel
		}
		verifierStatus = fmt.Sprintf("enabled (%s @ %s)", vModel, cfg.VerifierURL)
	} else if hasLLM {
		verifierStatus = "using primary LLM"
	}

	fmt.Printf("LOCKIN v%s READY [%s]\n", version, modeLabel)
	fmt.Printf("  Web UI      : %s\n", baseURL)
	fmt.Printf("  Healthz     : %s/healthz\n", baseURL)
	fmt.Printf("  Agent Spec  : %s/agent.md\n", baseURL)
	if !cfg.Hosted {
		fmt.Printf("  Room URL    : %s/api/r/%s\n", baseURL, cfg.RoomID)
		if rawToken != "" {
			fmt.Printf("  Room Token  : %s  (shown once; stored hashed)\n", rawToken)
		} else {
			fmt.Printf("  Room Token  : (stored hashed; use COPY AGENT PROMPT in the UI to issue a new one)\n")
		}
		fmt.Printf("  Room Policy : brain=%s target=%s\n", cfg.BrainMode, cfg.TargetPolicy)
	}
	fmt.Printf("  UI Source   : %s\n", uiSource)
	fmt.Printf("  DB Path     : %s\n", cfg.DBPath)
	fmt.Printf("  Uploads Dir : %s\n", cfg.UploadsDir)
	fmt.Printf("  LLM Engine  : %s\n", llmStatus)
	fmt.Printf("  Verifier    : %s\n", verifierStatus)
	if cfg.CodeReviewURL != "" {
		fmt.Printf("  Code review : enabled (%s @ %s)\n", cfg.CodeReviewModel, cfg.CodeReviewURL)
	}
	fmt.Printf("  Vision      : %s\n\n", visionStatus)

	if !cfg.Hosted {
		if rawToken != "" {
			fmt.Println("=== COPY-PASTE CODING-AGENT PROMPT ===")
			fmt.Println(agent.BuildAgentPrompt(baseURL, cfg.RoomID, rawToken))
			fmt.Println("======================================")
		}
	}
}

// resolveRoomToken returns the default room's agent token and its hash. Only the hash is
// persisted (rooms.agent_token_hash), so rawToken is non-empty only when it is known right
// now: freshly generated, passed via --room-token, or migrated from a legacy plaintext
// row (shown one last time). Otherwise rawToken is "" and the stored hash is reused.
func resolveRoomToken(database *db.DB, roomID, override string) (rawToken, hash string, err error) {
	if override != "" {
		return override, auth.HashToken(override), nil
	}

	var legacy string
	err = database.SQL().QueryRow(`SELECT value FROM settings WHERE key = ?`, legacyRoomTokenKey(roomID)).Scan(&legacy)
	if err == nil && legacy != "" {
		return legacy, auth.HashToken(legacy), nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", "", fmt.Errorf("read legacy token: %w", err)
	}

	rm, err := database.GetRoom(roomID)
	if err == nil && rm.AgentTokenHash != nil && *rm.AgentTokenHash != "" {
		return "", *rm.AgentTokenHash, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", "", fmt.Errorf("read room: %w", err)
	}

	raw, hash, err := auth.GenerateRoomToken()
	if err != nil {
		return "", "", fmt.Errorf("generate token: %w", err)
	}
	return raw, hash, nil
}

func legacyRoomTokenKey(roomID string) string { return "room_token_" + roomID }

// scrubLegacyRoomTokens deletes plaintext agent tokens that older versions kept in the
// settings table. The matching hashes already live in rooms.agent_token_hash.
func scrubLegacyRoomTokens(database *db.DB) error {
	if _, err := database.SQL().Exec(`DELETE FROM settings WHERE key LIKE 'room\_token\_%' ESCAPE '\'`); err != nil {
		return fmt.Errorf("remove legacy plaintext room tokens: %w", err)
	}
	return nil
}

func runEjectUI(args []string) error {
	fsFlags := flag.NewFlagSet("eject-ui", flag.ContinueOnError)
	outDir := fsFlags.String("out", "./ui", "Output directory for ejected source UI files")
	force := fsFlags.Bool("force", false, "Overwrite existing files in output directory")
	if err := fsFlags.Parse(args); err != nil {
		return err
	}
	files, err := ejectedUIFiles()
	if err != nil {
		return err
	}
	if err := ejectUI(*outDir, files, *force); err != nil {
		return err
	}
	fmt.Printf("Ejected %d UI files to %s\nRun `lockin serve --ui-dir %s` to hot-serve your edits.\n", len(files), *outDir, *outDir)
	return nil
}

// ejectedUIFiles collects the readable sources (ui.SourceFS) plus every
// vendor asset (dist/vendor -> vendor), keyed by slash path relative to the
// output directory. Together they form a complete --ui-dir tree.
func ejectedUIFiles() (map[string][]byte, error) {
	files := make(map[string][]byte)
	collect := func(fsys fs.FS, root, strip string) error {
		return fs.WalkDir(fsys, root, func(rel string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			raw, err := fs.ReadFile(fsys, rel)
			if err != nil {
				return err
			}
			files[strings.TrimPrefix(rel, strip)] = raw
			return nil
		})
	}
	if err := collect(ui.SourceFS, ".", ""); err != nil {
		return nil, err
	}
	if err := collect(ui.DistFS, "dist/vendor", "dist/"); err != nil {
		return nil, err
	}
	return files, nil
}

// ejectUI writes files under outDir. All writes go through os.Root, so no
// entry (or symlink inside outDir) can land outside it. Without force, any
// existing destination aborts the eject before anything is written.
func ejectUI(outDir string, files map[string][]byte, force bool) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(outDir)
	if err != nil {
		return err
	}
	defer root.Close()

	names := make([]string, 0, len(files))
	for name := range files {
		if !filepath.IsLocal(filepath.FromSlash(name)) {
			return fmt.Errorf("refusing to eject non-local path %q", name)
		}
		names = append(names, name)
	}
	sort.Strings(names)
	if !force {
		for _, name := range names {
			if _, err := root.Lstat(filepath.FromSlash(name)); err == nil {
				return fmt.Errorf("%s already exists (re-run with --force to overwrite)", filepath.Join(outDir, filepath.FromSlash(name)))
			}
		}
	}
	for _, name := range names {
		rel := filepath.FromSlash(name)
		if dir := filepath.Dir(rel); dir != "." {
			if err := root.MkdirAll(dir, 0o755); err != nil {
				return err
			}
		}
		if err := root.WriteFile(rel, files[name], 0o644); err != nil {
			return err
		}
	}
	return nil
}

func defaultRoomURL() string {
	if v := strings.TrimSpace(os.Getenv("LOCKIN_ROOM_URL")); v != "" {
		return v
	}
	return "http://127.0.0.1:8080/api/r/default"
}

func runState(args []string) error {
	fsFlags := flag.NewFlagSet("state", flag.ContinueOnError)
	roomURL := fsFlags.String("url", defaultRoomURL(), "Base room API URL")
	token := fsFlags.String("token", os.Getenv("LOCKIN_ROOM_TOKEN"), "Room agent bearer token")
	if err := fsFlags.Parse(args); err != nil {
		return err
	}
	status, body, err := doAgentRequest("GET", strings.TrimRight(*roomURL, "/")+"/state", *token, nil, 15*time.Second)
	if err != nil {
		return err
	}
	fmt.Println(string(body))
	if status >= 400 {
		return fmt.Errorf("HTTP %d", status)
	}
	return nil
}

func runWait(args []string) error {
	fsFlags := flag.NewFlagSet("wait", flag.ContinueOnError)
	roomURL := fsFlags.String("url", defaultRoomURL(), "Base room API URL")
	token := fsFlags.String("token", os.Getenv("LOCKIN_ROOM_TOKEN"), "Room agent bearer token")
	timeoutSec := fsFlags.Int("timeout", 55, "Long-poll timeout in seconds (1..60)")
	if err := fsFlags.Parse(args); err != nil {
		return err
	}
	target := fmt.Sprintf("%s/wait?timeout=%d", strings.TrimRight(*roomURL, "/"), *timeoutSec)
	status, body, err := doAgentRequest("GET", target, *token, nil, time.Duration(*timeoutSec+10)*time.Second)
	if err != nil {
		return err
	}
	fmt.Println(string(body))
	if status >= 400 {
		return fmt.Errorf("HTTP %d", status)
	}
	return nil
}

func runPush(args []string) error {
	fsFlags := flag.NewFlagSet("push", flag.ContinueOnError)
	roomURL := fsFlags.String("url", defaultRoomURL(), "Base room API URL")
	token := fsFlags.String("token", os.Getenv("LOCKIN_ROOM_TOKEN"), "Room agent bearer token")
	if err := fsFlags.Parse(args); err != nil {
		return err
	}

	raw, err := readInputBytes(fsFlags, "question JSON")
	if err != nil {
		return err
	}

	status, body, err := doAgentRequest("POST", strings.TrimRight(*roomURL, "/")+"/push", *token, raw, 20*time.Second)
	if err != nil {
		return err
	}
	fmt.Println(string(body))
	if status >= 400 {
		return fmt.Errorf("HTTP %d", status)
	}
	return nil
}

func runReply(args []string) error {
	fsFlags := flag.NewFlagSet("reply", flag.ContinueOnError)
	roomURL := fsFlags.String("url", defaultRoomURL(), "Base room API URL")
	token := fsFlags.String("token", os.Getenv("LOCKIN_ROOM_TOKEN"), "Room agent bearer token")
	qID := fsFlags.Int64("q", 0, "Target question ID (optional; defaults to latest pending)")
	sender := fsFlags.String("sender", "LOCKIN AI", "Sender display label")
	if err := fsFlags.Parse(args); err != nil {
		return err
	}

	content := strings.TrimSpace(strings.Join(fsFlags.Args(), " "))
	if content == "" {
		raw, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		content = strings.TrimSpace(string(raw))
	}
	if content == "" {
		return errors.New("reply content is required as argument or stdin")
	}

	payload, _ := json.Marshal(map[string]any{
		"question_id": *qID,
		"sender_name": *sender,
		"content":     content,
	})
	status, body, err := doAgentRequest("POST", strings.TrimRight(*roomURL, "/")+"/reply", *token, payload, 20*time.Second)
	if err != nil {
		return err
	}
	fmt.Println(string(body))
	if status >= 400 {
		return fmt.Errorf("HTTP %d", status)
	}
	return nil
}

func runGrade(args []string) error {
	fsFlags := flag.NewFlagSet("grade", flag.ContinueOnError)
	roomURL := fsFlags.String("url", defaultRoomURL(), "Base room API URL")
	token := fsFlags.String("token", os.Getenv("LOCKIN_ROOM_TOKEN"), "Room agent bearer token")
	qID := fsFlags.Int64("q", 0, "Target short_answer question ID")
	userID := fsFlags.String("user", "", "User ID (single-grade flag mode)")
	score := fsFlags.Float64("score", -1, "Score 0.0..1.0 (single-grade flag mode)")
	feedback := fsFlags.String("feedback", "", "Feedback text (single-grade flag mode)")
	if err := fsFlags.Parse(args); err != nil {
		return err
	}

	var payload []byte
	singleMode := strings.TrimSpace(*userID) != "" || *score >= 0 || strings.TrimSpace(*feedback) != ""
	if singleMode {
		if *qID <= 0 {
			return errors.New("--q (question ID) must be > 0 in single-grade flag mode")
		}
		if strings.TrimSpace(*userID) == "" {
			return errors.New("--user is required in single-grade flag mode")
		}
		if *score < 0 || *score > 1 {
			return errors.New("--score must be between 0.0 and 1.0")
		}
		var err error
		payload, err = json.Marshal(map[string]any{
			"question_id": *qID,
			"grades": []map[string]any{{
				"user_id":  strings.TrimSpace(*userID),
				"score":    *score,
				"feedback": strings.TrimSpace(*feedback),
			}},
		})
		if err != nil {
			return err
		}
	} else {
		raw, err := readInputBytes(fsFlags, "grade JSON")
		if err != nil {
			return err
		}
		if !json.Valid(raw) {
			return errors.New("invalid grade JSON input")
		}
		payload = raw
		if *qID > 0 {
			var obj map[string]any
			if err := json.Unmarshal(raw, &obj); err == nil {
				if existing, ok := obj["question_id"]; !ok || existing == nil || existing == float64(0) {
					obj["question_id"] = *qID
					if updated, mErr := json.Marshal(obj); mErr == nil {
						payload = updated
					}
				}
			}
		}
	}

	status, body, err := doAgentRequest("POST", strings.TrimRight(*roomURL, "/")+"/grade", *token, payload, 20*time.Second)
	if err != nil {
		return err
	}
	fmt.Println(string(body))
	if status >= 400 {
		return fmt.Errorf("HTTP %d", status)
	}
	return nil
}

func runRegrade(args []string) error {
	fsFlags := flag.NewFlagSet("regrade", flag.ContinueOnError)
	roomURL := fsFlags.String("url", defaultRoomURL(), "Base room API URL")
	token := fsFlags.String("token", os.Getenv("LOCKIN_ROOM_TOKEN"), "Room agent bearer token")
	qID := fsFlags.Int64("q", 0, "Target question ID to regrade")
	reason := fsFlags.String("reason", "", "Audit reason for revision and regrade")
	approvedBy := fsFlags.String("by", "", "Approver label recorded in question_revisions")
	if err := fsFlags.Parse(args); err != nil {
		return err
	}

	if *qID <= 0 {
		return errors.New("--q (question ID) must be > 0")
	}
	if strings.TrimSpace(*reason) == "" {
		return errors.New("--reason is required")
	}

	raw, err := readInputBytes(fsFlags, "patched question JSON")
	if err != nil {
		return err
	}
	if !json.Valid(raw) || raw[0] != '{' {
		return errors.New("patched question input must be a valid JSON object")
	}

	reqBody := map[string]any{
		"question_id": *qID,
		"question":    json.RawMessage(raw),
		"reason":      strings.TrimSpace(*reason),
	}
	if by := strings.TrimSpace(*approvedBy); by != "" {
		reqBody["approved_by"] = by
	}
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return err
	}

	status, body, err := doAgentRequest("POST", strings.TrimRight(*roomURL, "/")+"/regrade", *token, payload, 20*time.Second)
	if err != nil {
		return err
	}
	fmt.Println(string(body))
	if status >= 400 {
		return fmt.Errorf("HTTP %d", status)
	}
	return nil
}

func runMCP(args []string) error {
	fsFlags := flag.NewFlagSet("mcp", flag.ContinueOnError)
	roomURL := fsFlags.String("url", defaultRoomURL(), "Base room API URL")
	token := fsFlags.String("token", os.Getenv("LOCKIN_ROOM_TOKEN"), "Room agent bearer token")
	if err := fsFlags.Parse(args); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	agent.ServerVersion = version
	err := agent.ServeMCP(ctx, *roomURL, *token, os.Stdin, os.Stdout)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func runBench(args []string) error {
	return runBenchWithWriter(args, os.Getenv, os.Stdout)
}

func runBenchWithWriter(args []string, getenv func(string) string, out io.Writer) error {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	fsFlags := flag.NewFlagSet("bench", flag.ContinueOnError)
	llmURL := fsFlags.String("llm-url", envStr(getenv, "LOCKIN_LLM_URL", ""), "OpenAI-compatible LLM base URL (env: LOCKIN_LLM_URL)")
	llmKey := fsFlags.String("llm-api-key", envStr(getenv, "LOCKIN_LLM_API_KEY", ""), "LLM API key (env: LOCKIN_LLM_API_KEY)")
	llmModel := fsFlags.String("llm-model", envStr(getenv, "LOCKIN_LLM_MODEL", ""), "LLM model name (env: LOCKIN_LLM_MODEL)")
	turns := fsFlags.Int("turns", 10, "Number of generation turns to run")
	jsonOut := fsFlags.Bool("json", false, "Emit full BenchReport as JSON")
	if err := fsFlags.Parse(args); err != nil {
		return err
	}
	if *turns <= 0 {
		return fmt.Errorf("--turns must be > 0, got %d", *turns)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	report, err := llm.RunBench(ctx, llm.ModelConfig{
		BaseURL: *llmURL,
		APIKey:  *llmKey,
		Model:   *llmModel,
	}, *turns)
	if err != nil {
		return err
	}

	if *jsonOut {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	}

	passRate := 0.0
	if report.Turns > 0 {
		passRate = float64(report.Accepted) * 100.0 / float64(report.Turns)
	}
	fmt.Fprintf(out, "LOCKIN BENCHMARK REPORT\n")
	fmt.Fprintf(out, "  Model               : %s\n", report.Model)
	fmt.Fprintf(out, "  Turns               : %d\n", report.Turns)
	fmt.Fprintf(out, "  Accepted / Rejected : %d / %d (%.1f%%)\n", report.Accepted, report.Rejected, passRate)
	fmt.Fprintf(out, "  JSON Repaired       : %d\n", report.JSONRepaired)
	fmt.Fprintf(out, "  Validation Failures : %d\n", report.ValidationFailures)
	fmt.Fprintf(out, "  Verifier Pass/Fail  : %d / %d\n", report.VerifierPassed, report.VerifierFailed)
	fmt.Fprintf(out, "  LLM Errors          : %d\n", report.LLMErrors)
	fmt.Fprintf(out, "  Total Duration      : %s\n", report.TotalDuration.Round(time.Millisecond))
	fmt.Fprintf(out, "  Avg Latency         : %.1f ms/turn\n", report.AvgLatencyMs)
	if len(report.TypeCounts) > 0 {
		fmt.Fprintf(out, "  Question Types      : %v\n", report.TypeCounts)
	}
	if len(report.VisualCounts) > 0 {
		fmt.Fprintf(out, "  Visual Types        : %v\n", report.VisualCounts)
	}
	if len(report.SampleErrors) > 0 {
		fmt.Fprintf(out, "  Sample Errors:\n")
		for _, se := range report.SampleErrors {
			fmt.Fprintf(out, "    - %s\n", se)
		}
	}
	return nil
}

func runExport(args []string) error {
	return runExportWithWriter(args, os.Getenv, os.Stdout)
}

func runExportWithWriter(args []string, getenv func(string) string, out io.Writer) error {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	fsFlags := flag.NewFlagSet("export", flag.ContinueOnError)
	dbPath := fsFlags.String("db", envStr(getenv, "LOCKIN_DB", "lockin.db"), "SQLite database path for offline export")
	roomID := fsFlags.String("room", envStr(getenv, "LOCKIN_ROOM", "default"), "Room ID for offline export")
	roomURL := fsFlags.String("url", "", "Optional remote room API URL (downloads via GET /export)")
	token := fsFlags.String("token", getenv("LOCKIN_ROOM_TOKEN"), "Room agent bearer token (used with --url)")
	format := fsFlags.String("format", "misses-md", "Export format: misses-md, misses-tex, or pack-json")
	allFlag := fsFlags.Bool("all", false, "Include all revealed questions instead of misses only (for md/tex)")
	outPath := fsFlags.String("out", "", "Output file path (default stdout)")
	if err := fsFlags.Parse(args); err != nil {
		return err
	}

	fmtClean := strings.ToLower(strings.TrimSpace(*format))
	switch fmtClean {
	case "misses-md", "misses-tex", "pack-json":
	default:
		return fmt.Errorf("invalid --format %q (must be misses-md, misses-tex, or pack-json)", *format)
	}

	var output []byte
	if strings.TrimSpace(*roomURL) != "" {
		target := fmt.Sprintf("%s/export?format=%s", strings.TrimRight(strings.TrimSpace(*roomURL), "/"), url.QueryEscape(fmtClean))
		if *allFlag {
			target += "&scope=all"
		}
		status, body, err := doAgentRequest("GET", target, *token, nil, 30*time.Second)
		if err != nil {
			return err
		}
		if status >= 400 {
			return fmt.Errorf("HTTP %d: %s", status, strings.TrimSpace(string(body)))
		}
		output = body
	} else {
		cleanDB := strings.TrimSpace(*dbPath)
		if cleanDB != ":memory:" && !strings.HasPrefix(cleanDB, "file:") {
			if _, err := os.Stat(cleanDB); err != nil {
				return fmt.Errorf("open db %q: %w", cleanDB, err)
			}
		}
		database, err := db.Open(cleanDB)
		if err != nil {
			return fmt.Errorf("open db: %w", err)
		}
		defer database.Close()

		cleanRoom := strings.TrimSpace(*roomID)
		if cleanRoom == "" {
			cleanRoom = "default"
		}
		rm, err := database.GetRoom(cleanRoom)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("room %q not found in %s", cleanRoom, cleanDB)
			}
			return fmt.Errorf("get room %q: %w", cleanRoom, err)
		}

		missesOnly := !*allFlag && fmtClean != "pack-json"
		qRows, err := database.ListRoomQuestionsForExport(cleanRoom, missesOnly, "")
		if err != nil {
			return fmt.Errorf("query export questions: %w", err)
		}

		exportQs := make([]export.ExportQuestion, 0, len(qRows))
		for _, qRow := range qRows {
			var pay question.QuestionPayload
			_ = json.Unmarshal([]byte(qRow.PayloadJSON), &pay)

			seq := 0
			if qRow.SeqNum != nil {
				seq = int(*qRow.SeqNum)
			}

			clarifyRows, _ := database.ListClarifyMessages(qRow.ID)
			clarify := make([]export.ClarifyEntry, 0, len(clarifyRows))
			for _, c := range clarifyRows {
				clarify = append(clarify, export.ClarifyEntry{
					SenderType: c.SenderType,
					SenderName: c.SenderName,
					Content:    c.Content,
				})
			}

			var numVal *float64
			var numUnit string
			if pay.Answer != nil {
				v := pay.Answer.Value
				numVal = &v
				numUnit = pay.Answer.Unit
			}

			exportQs = append(exportQs, export.ExportQuestion{
				SeqNum:       seq,
				Title:        pay.Title,
				Skill:        pay.Skill,
				QType:        pay.Type,
				Difficulty:   pay.Difficulty,
				Prompt:       pay.Prompt,
				Options:      pay.Options,
				Correct:      pay.Correct,
				Items:        pay.Items,
				CorrectOrder: pay.CorrectOrder,
				Rubric:       pay.Rubric,
				SampleAnswer: pay.SampleAnswer,
				NumericValue: numVal,
				NumericUnit:  numUnit,
				Explanation:  pay.Explanation,
				SourceRef:    pay.SourceRef,
				RawPayload:   json.RawMessage(qRow.PayloadJSON),
				Clarify:      clarify,
			})
		}

		switch fmtClean {
		case "misses-md":
			output = []byte(export.ExportMissesMarkdown(rm.Title, exportQs))
		case "misses-tex":
			output = []byte(export.ExportMissesLaTeX(rm.Title, exportQs))
		case "pack-json":
			output, err = export.ExportPackJSON(rm.Title, exportQs)
			if err != nil {
				return err
			}
			output = append(output, '\n')
		}
	}

	if dst := strings.TrimSpace(*outPath); dst != "" {
		if dir := filepath.Dir(dst); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("create export dir: %w", err)
			}
		}
		return os.WriteFile(dst, output, 0o644)
	}
	_, err := out.Write(output)
	return err
}

func runImport(args []string) error {
	fsFlags := flag.NewFlagSet("import", flag.ContinueOnError)
	roomURL := fsFlags.String("url", defaultRoomURL(), "Base room API URL")
	token := fsFlags.String("token", os.Getenv("LOCKIN_ROOM_TOKEN"), "Room agent bearer token")
	if err := fsFlags.Parse(args); err != nil {
		return err
	}

	raw, err := readInputBytes(fsFlags, ".lockin.json pack")
	if err != nil {
		return err
	}
	if _, err := export.ParsePackJSON(raw); err != nil {
		return fmt.Errorf("invalid replay pack: %w", err)
	}

	status, body, err := doAgentRequest("POST", strings.TrimRight(*roomURL, "/")+"/import", *token, raw, 30*time.Second)
	if err != nil {
		return err
	}
	fmt.Println(string(body))
	if status >= 400 {
		return fmt.Errorf("HTTP %d", status)
	}
	return nil
}

func readInputBytes(fsFlags *flag.FlagSet, label string) ([]byte, error) {
	var raw []byte
	var err error
	if fsFlags.NArg() > 0 {
		raw, err = os.ReadFile(fsFlags.Arg(0))
	} else {
		raw, err = io.ReadAll(os.Stdin)
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", label, err)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty %s input", label)
	}
	return trimmed, nil
}

func doAgentRequest(method, urlStr, token string, body []byte, timeout time.Duration) (int, []byte, error) {
	if strings.TrimSpace(token) == "" {
		return 0, nil, errors.New("--token (or LOCKIN_ROOM_TOKEN) is required")
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, urlStr, reader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, respBody, nil
}

// parseTrustedProxies parses a comma-separated list of CIDRs or bare IPs.
func parseTrustedProxies(raw string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if p, err := netip.ParsePrefix(part); err == nil {
			out = append(out, p.Masked())
			continue
		}
		addr, err := netip.ParseAddr(part)
		if err != nil {
			return nil, fmt.Errorf("invalid --trusted-proxies entry %q: want a CIDR or IP", part)
		}
		out = append(out, netip.PrefixFrom(addr.Unmap(), addr.Unmap().BitLen()))
	}
	return out, nil
}

// mustParseTrustedProxies is for values already validated by parseServeConfig.
func mustParseTrustedProxies(raw string) []netip.Prefix {
	out, _ := parseTrustedProxies(raw)
	return out
}
