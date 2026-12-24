// Package server wires the HTTP/SSE router, security headers, static UI caching
// & gzip compaction, device/account authentication, multi-room management,
// room library ingestion, exports/imports, and Coding-Agent Bridge endpoints.
package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/amuhak/lockin/internal/agent"
	"github.com/amuhak/lockin/internal/auth"
	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/export"
	"github.com/amuhak/lockin/internal/library"
	"github.com/amuhak/lockin/internal/llm"
	"github.com/amuhak/lockin/internal/question"
	"github.com/amuhak/lockin/internal/room"
	"github.com/amuhak/lockin/internal/usage"
	"github.com/amuhak/lockin/internal/vision"
	"github.com/amuhak/lockin/ui"
)

const (
	deviceSessionTTL = 30 * 24 * time.Hour
	maxPushBodyBytes = 1 << 20 // 1 MiB
	maxAPIBodyBytes  = 256 << 10
	maxImportBytes   = 2 << 20 // 2 MiB
	sseKeepalive     = 15 * time.Second
	// maxAgentWaitSec caps the agent long-poll so it answers before proxies give up (Cloudflare: 100s).
	maxAgentWaitSec   = 90
	loginRateLimit    = 10 // attempts per minute, per client IP and per username
	joinRateLimit     = 60 // new-member joins per minute, per client IP
	registerRateLimit = 10 // attempts per minute, per client IP
	defaultAppVersion = "dev"
)

// Options configures the HTTP Server.
type Options struct {
	RoomID             string
	DefaultRoomID      string
	Manager            *room.Manager
	UIDir              string
	TokenHash          string
	TrustNames         bool
	SSEKeepalive       time.Duration
	Hosted             bool
	InviteCode         string
	LLM                *llm.Engine
	Library            *library.Store
	ExtractorCmd       string
	Vision             vision.Config // zero value (no URL/model) leaves images and PDFs text-only
	AutoApproveUploads bool
	Version            string
	JoinRateLimit      int  // new-member joins per minute per client IP (0 = default 60, <0 unlimited)
	NoTrustProxy       bool // ignore X-Forwarded-For from loopback peers when keying per-IP rate limits
	// TrustedProxies are extra peer ranges (besides loopback) whose X-Forwarded-For is trusted for
	// per-IP rate limits, e.g. the Docker network a published port arrives from. Never grants host trust.
	TrustedProxies []netip.Prefix

	// Admins lists usernames (case-insensitive) that may use the admin page. Empty disables it
	// when hosted; local mode always treats the loopback operator as admin.
	Admins []string
}

type cachedAsset struct {
	raw          []byte
	gz           []byte // non-nil only when gzip is smaller & asset is compressible
	etag         string
	contentType  string
	immutable    bool
	compressible bool
}

type userDTO struct {
	ID          string  `json:"id"`
	Username    *string `json:"username,omitempty"`
	DisplayName string  `json:"display_name"`
	IsGuest     bool    `json:"is_guest"`
}

type roomDTO struct {
	ID                string  `json:"id"`
	Title             string  `json:"title"`
	OwnerID           *string `json:"owner_id,omitempty"`
	IsOwner           bool    `json:"is_owner"`
	BrainMode         string  `json:"brain_mode"`
	TargetPolicy      string  `json:"target_policy"`
	AllowGuests       bool    `json:"allow_guests"`
	AllowGuestUploads bool    `json:"allow_guest_uploads"`
	// OwnerOnlyDownloads: only the owner may download source files.
	OwnerOnlyDownloads bool   `json:"owner_only_downloads"`
	State              string `json:"state"`
	CreatedAt          int64  `json:"created_at"`
	// Setup is true until the host presses START; the question settings follow.
	Setup         bool     `json:"setup"`
	QuestionTypes []string `json:"question_types"`
	Difficulty    string   `json:"difficulty"`
	TimerSec      int      `json:"timer_sec"`
	Interview     bool     `json:"interview"`
}

type sourceDTO struct {
	ID             string  `json:"id"`
	RoomID         string  `json:"room_id"`
	Filename       string  `json:"filename"`
	Tag            string  `json:"tag"`
	SHA256         string  `json:"sha256"`
	ByteSize       int64   `json:"byte_size"`
	Enabled        bool    `json:"enabled"`
	Approved       bool    `json:"approved"`
	UploadedBy     *string `json:"uploaded_by,omitempty"`
	UploadedByName string  `json:"uploaded_by_name"`
	CreatedAt      int64   `json:"created_at"`
	ChunkCount     int     `json:"chunk_count"`
	// UsedInQuestions counts distinct questions generated from this source's passages.
	UsedInQuestions int `json:"used_in_questions"`
	// IndexStatus: converting | processing | ready | failed | unread ("" for sources awaiting approval).
	IndexStatus string `json:"index_status,omitempty"`
	IndexError  string `json:"index_error,omitempty"`
	// ProgressDone/ProgressTotal count converted pages while index_status is "converting".
	ProgressDone  int `json:"progress_done,omitempty"`
	ProgressTotal int `json:"progress_total,omitempty"`
	// ConversionFlag is set when the vision model's output still looked like a placeholder
	// ("$$...$$", empty, "[...]") after a retry; the content may be incomplete.
	ConversionFlag string `json:"conversion_flag,omitempty"`

	// Upload-only diagnostics (e.g. most PDF pages had no extractable text).
	EmptyPagesSkipped int      `json:"empty_pages_skipped,omitempty"`
	Warnings          []string `json:"warnings,omitempty"`
}

// Server serves the LockIn web app, SSE event streams, player/hosted REST API,
// room document library, exports/imports, and coding-agent bridge.
type Server struct {
	db           *db.DB
	auth         *auth.Manager
	mgr          *room.Manager
	hub          *room.Hub
	libStore     *library.Store
	visionConv   *vision.Converter // nil when no vision model is configured
	convQ        *convertQueue
	conv         convState
	baseCtx      context.Context // parent of every conversion job; cancelled by Close
	baseCancel   context.CancelFunc
	opts         Options
	admins       map[string]bool
	mux          *http.ServeMux
	assets       map[string]cachedAsset
	sseKeepalive time.Duration
	version      string
}

// New builds and routes a single-room Server backed by database, auth Manager, and Hub.
// Preserves full v0.1 compatibility while supporting all v0.2–v0.4 features.
func New(database *db.DB, authMgr *auth.Manager, hub *room.Hub, opts Options) (*Server, error) {
	if database == nil || authMgr == nil || hub == nil {
		return nil, errors.New("server.New: db, auth, and hub are required")
	}
	roomID := normalizeDefaultRoomID(&opts)

	mgr := opts.Manager
	if mgr == nil {
		mgr = room.NewManager(database, room.ManagerConfig{
			TrustNames: opts.TrustNames,
		})
		mgr.RegisterExistingHub(roomID, hub)
		opts.Manager = mgr
	} else {
		mgr.RegisterExistingHub(roomID, hub)
	}

	return newServer(database, authMgr, mgr, hub, opts)
}

// NewMulti builds and routes a multi-room and hosted-mode Server backed by a room.Manager.
func NewMulti(database *db.DB, authMgr *auth.Manager, mgr *room.Manager, opts Options) (*Server, error) {
	if database == nil || authMgr == nil || mgr == nil {
		return nil, errors.New("server.NewMulti: db, auth, and manager are required")
	}
	roomID := normalizeDefaultRoomID(&opts)
	opts.Manager = mgr

	var defaultHub *room.Hub
	if h, err := mgr.GetOrLoad(roomID); err == nil {
		defaultHub = h
	}
	return newServer(database, authMgr, mgr, defaultHub, opts)
}

func normalizeDefaultRoomID(opts *Options) string {
	roomID := strings.TrimSpace(opts.DefaultRoomID)
	if roomID == "" {
		roomID = strings.TrimSpace(opts.RoomID)
	}
	if roomID == "" {
		roomID = "default"
	}
	opts.DefaultRoomID = roomID
	opts.RoomID = roomID
	return roomID
}

func newServer(database *db.DB, authMgr *auth.Manager, mgr *room.Manager, defaultHub *room.Hub, opts Options) (*Server, error) {
	if opts.SSEKeepalive <= 0 {
		opts.SSEKeepalive = sseKeepalive
	}
	ver := strings.TrimSpace(opts.Version)
	if ver == "" {
		ver = defaultAppVersion
	}
	libStore := opts.Library
	if libStore == nil {
		libStore = &library.Store{RootDir: filepath.Join(os.TempDir(), "lockin_library")}
	}

	s := &Server{
		db:           database,
		auth:         authMgr,
		mgr:          mgr,
		hub:          defaultHub,
		libStore:     libStore,
		opts:         opts,
		mux:          http.NewServeMux(),
		assets:       make(map[string]cachedAsset),
		sseKeepalive: opts.SSEKeepalive,
		version:      ver,
		admins:       parseAdmins(opts.Admins),
	}

	s.baseCtx, s.baseCancel = context.WithCancel(context.Background())
	if opts.Vision.Enabled() {
		vcfg := opts.Vision
		if vcfg.Logf == nil {
			vcfg.Logf = log.Printf
		}
		s.visionConv = vision.NewConverter(vcfg, visionDBCache{db: database})
		s.visionConv.SetUsageSink(database)
		s.convQ = newConvertQueue(s.visionConv.Config().Concurrency, s.runConvertJob)
	}

	// Embedded assets are always loaded: --ui-dir layers over them per file.
	if err := s.preloadEmbeddedUI(); err != nil {
		return nil, fmt.Errorf("server.New: preload embedded ui: %w", err)
	}

	s.registerRoutes()
	return s, nil
}

func (s *Server) defaultRoomID() string {
	if s.opts.DefaultRoomID != "" {
		return s.opts.DefaultRoomID
	}
	if s.opts.RoomID != "" {
		return s.opts.RoomID
	}
	return "default"
}

func (s *Server) hasFallbackLLM() bool {
	return s.opts.LLM != nil && s.opts.LLM.HasLLM()
}

// Handler returns the root HTTP handler wrapped with strict security headers.
func (s *Server) Handler() http.Handler {
	return s.securityHeadersMiddleware(s.mux)
}

func (s *Server) securityHeadersMiddleware(next http.Handler) http.Handler {
	const csp = "default-src 'self'; script-src 'self'; worker-src 'self'; style-src 'self' 'unsafe-inline'; font-src 'self' data:; img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", csp)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) preloadEmbeddedUI() error {
	sub, err := fs.Sub(ui.DistFS, "dist")
	if err != nil {
		return err
	}
	return fs.WalkDir(sub, ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := fs.ReadFile(sub, rel)
		if err != nil {
			return err
		}
		cleanPath := "/" + path.Clean(rel)
		ct := detectContentType(cleanPath)
		comp := isCompressibleExt(path.Ext(cleanPath))

		var gzBytes []byte
		if comp {
			var buf bytes.Buffer
			gw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
			if err == nil {
				if _, wErr := gw.Write(raw); wErr == nil && gw.Close() == nil {
					if buf.Len() < len(raw) {
						gzBytes = buf.Bytes()
					}
				}
			}
		}

		sum := sha256.Sum256(raw)
		etag := `"` + hex.EncodeToString(sum[:12]) + `"`
		s.assets[cleanPath] = cachedAsset{
			raw:          raw,
			gz:           gzBytes,
			etag:         etag,
			contentType:  ct,
			immutable:    strings.HasPrefix(cleanPath, "/vendor/"),
			compressible: comp,
		}
		return nil
	})
}

func (s *Server) registerRoutes() {
	// Healthcheck
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)

	// Documentation for coding agents
	s.mux.HandleFunc("GET /agent.md", s.handleAgentMD)

	// Global / Hosted Auth & Multi-Room Management API
	s.mux.HandleFunc("GET /api/meta", s.handleGlobalMeta)
	s.mux.HandleFunc("GET /api/auth/me", s.handleAuthMe)
	s.mux.HandleFunc("POST /api/auth/register", s.handleAuthRegister)
	s.mux.HandleFunc("POST /api/auth/login", s.handleAuthLogin)
	s.mux.HandleFunc("POST /api/auth/logout", s.handleAuthLogout)
	s.mux.HandleFunc("GET /api/me/mastery", s.handleMyMastery)
	s.mux.HandleFunc("GET /api/me/stats", s.handleMyStats)
	s.mux.HandleFunc("GET /api/admin/stats", s.handleAdminStats)
	s.mux.HandleFunc("GET /admin", s.handleAdminHTML)
	s.mux.HandleFunc("GET /api/rooms", s.handleListRooms)
	s.mux.HandleFunc("POST /api/rooms", s.handleCreateRoom)
	s.mux.HandleFunc("PATCH /api/rooms/{id}/settings", s.handleUpdateRoomSettings)
	s.mux.HandleFunc("POST /api/rooms/{id}/start", s.handleStartRoom)
	s.mux.HandleFunc("DELETE /api/rooms/{id}", s.handleDeleteRoom)

	// Per-room HTML SPA shell
	s.mux.HandleFunc("GET /r/{id}", s.handleRoomHTML)
	s.mux.HandleFunc("GET /r/{id}/{$}", s.handleRoomHTMLTrailingSlash)

	// Player API (multi-room aware)
	s.mux.HandleFunc("GET /api/r/{id}/meta", s.handleMeta)
	s.mux.HandleFunc("POST /api/r/{id}/agent-token/rotate", s.handleRotateAgentToken)
	s.mux.HandleFunc("GET /api/r/{id}/snapshot", s.handleSnapshot)
	s.mux.HandleFunc("POST /api/r/{id}/join", s.handleJoin)
	s.mux.HandleFunc("POST /api/r/{id}/pair/create", s.handlePairCreate)
	s.mux.HandleFunc("POST /api/r/{id}/pair/claim", s.handlePairClaim)
	s.mux.HandleFunc("GET /api/r/{id}/events", s.handleSSE)
	s.mux.HandleFunc("POST /api/r/{id}/presence", s.handlePresence)
	s.mux.HandleFunc("POST /api/r/{id}/draft", s.handleDraft)
	s.mux.HandleFunc("POST /api/r/{id}/lockin", s.handleLockIn)
	s.mux.HandleFunc("POST /api/r/{id}/unlock", s.handleUnlock)
	s.mux.HandleFunc("POST /api/r/{id}/submit", s.handleSubmitOrReveal)
	s.mux.HandleFunc("POST /api/r/{id}/reveal", s.handleSubmitOrReveal)
	s.mux.HandleFunc("POST /api/r/{id}/skip", s.handleSkip)
	s.mux.HandleFunc("POST /api/r/{id}/vote-next", s.handleVoteNext)
	s.mux.HandleFunc("POST /api/r/{id}/force-next", s.handleForceNext)
	s.mux.HandleFunc("POST /api/r/{id}/add-time", s.handleAddTime)
	s.mux.HandleFunc("POST /api/r/{id}/next", s.handleNext)
	s.mux.HandleFunc("POST /api/r/{id}/self-grade", s.handleSelfGrade)
	s.mux.HandleFunc("POST /api/r/{id}/fallback-api", s.handleFallbackAPI)
	s.mux.HandleFunc("POST /api/r/{id}/clarify", s.handleClarify)
	s.mux.HandleFunc("POST /api/r/{id}/directives", s.handleAddDirective)
	s.mux.HandleFunc("DELETE /api/r/{id}/directives/{dir_id}", s.handleDeleteDirective)
	s.mux.HandleFunc("GET /api/r/{id}/weak-spots", s.handleWeakSpots)
	s.mux.HandleFunc("POST /api/r/{id}/weak-spots/{note_id}/dismiss", s.handleDismissWeakSpot)
	s.mux.HandleFunc("GET /api/r/{id}/history", s.handleHistoryList)
	s.mux.HandleFunc("GET /api/r/{id}/history/{q_id}", s.handleHistoryDetail)

	// Room Library & Export/Import API
	s.mux.HandleFunc("GET /api/r/{id}/sources", s.handleListSources)
	s.mux.HandleFunc("POST /api/r/{id}/sources", s.handleUploadSource)
	s.mux.HandleFunc("PATCH /api/r/{id}/sources/{source_id}", s.handlePatchSource)
	s.mux.HandleFunc("POST /api/r/{id}/sources/{source_id}/approve", s.handleApproveSource)
	s.mux.HandleFunc("POST /api/r/{id}/sources/{source_id}/pages", s.handleUploadSourcePages)
	s.mux.HandleFunc("DELETE /api/r/{id}/sources/{source_id}", s.handleDeleteSource)
	s.mux.HandleFunc("GET /api/r/{id}/sources/{source_id}", s.handleGetSource)
	s.mux.HandleFunc("GET /api/r/{id}/export", s.handleExport)
	s.mux.HandleFunc("POST /api/r/{id}/import", s.handleImportPack)

	// Agent Bridge API (Per-room Bearer token protected)
	s.mux.HandleFunc("GET /api/r/{id}/state", s.requireAgentBearer(s.handleAgentState))
	s.mux.HandleFunc("GET /api/r/{id}/wait", s.requireAgentBearer(s.handleAgentWait))
	s.mux.HandleFunc("POST /api/r/{id}/push", s.requireAgentBearer(s.handleAgentPush))
	s.mux.HandleFunc("POST /api/r/{id}/reply", s.requireAgentBearer(s.handleAgentReply))
	s.mux.HandleFunc("POST /api/r/{id}/grade", s.requireAgentBearer(s.handleAgentGrade))
	s.mux.HandleFunc("POST /api/r/{id}/regrade", s.requireAgentBearer(s.handleAgentRegrade))
	s.mux.HandleFunc("GET /api/r/{id}/profile", s.requireAgentBearer(s.handleAgentProfile))
	s.mux.HandleFunc("POST /api/r/{id}/misconceptions", s.requireAgentBearer(s.handleAgentMisconception))

	// Static UI (must come last)
	s.mux.HandleFunc("GET /", s.handleStatic)
}

func (s *Server) resolveHub(w http.ResponseWriter, r *http.Request) (string, *room.Hub, bool) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		id = s.defaultRoomID()
	}
	hub, err := s.mgr.GetOrLoad(id)
	if err != nil {
		if errors.Is(err, room.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
			writeErrorJSON(w, r, http.StatusNotFound, "unknown room id")
			return "", nil, false
		}
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return "", nil, false
	}
	return id, hub, true
}

func (s *Server) expectedRoomTokenHash(roomID string, hub *room.Hub) string {
	meta := hub.RoomMetaSnapshot()
	if meta.AgentTokenHash != nil && *meta.AgentTokenHash != "" {
		return *meta.AgentTokenHash
	}
	if roomID == s.defaultRoomID() && s.opts.TokenHash != "" {
		return s.opts.TokenHash
	}
	return ""
}

func (s *Server) requireAgentBearer(next func(http.ResponseWriter, *http.Request, string, *room.Hub)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		roomID, hub, ok := s.resolveHub(w, r)
		if !ok {
			return
		}
		expectedHash := s.expectedRoomTokenHash(roomID, hub)
		if expectedHash == "" || !auth.VerifyBearer(r, expectedHash) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="lockin-agent"`)
			writeErrorJSON(w, r, http.StatusUnauthorized, "invalid or missing room agent bearer token")
			return
		}
		next(w, r, roomID, hub)
	}
}

func (s *Server) requireUser(w http.ResponseWriter, r *http.Request) (*db.User, string, bool) {
	user, tokHash, err := s.auth.AuthenticateRequest(r)
	if err != nil || user == nil {
		writeErrorJSON(w, r, http.StatusUnauthorized, "not joined in room (missing or invalid device cookie)")
		return nil, "", false
	}
	return user, tokHash, true
}

func (s *Server) requireAccountUser(w http.ResponseWriter, r *http.Request) (*db.User, bool) {
	user, _, ok := s.requireUser(w, r)
	if !ok {
		return nil, false
	}
	if user.IsGuest {
		writeErrorJSON(w, r, http.StatusForbidden, "signed-in account required (guests are not permitted)")
		return nil, false
	}
	return user, true
}

func (s *Server) requireRoomMemberOrOwner(w http.ResponseWriter, r *http.Request, hub *room.Hub) (*db.User, string, bool) {
	user, _, ok := s.requireUser(w, r)
	if !ok {
		return nil, "", false
	}
	meta := hub.RoomMetaSnapshot()
	if s.opts.Hosted && !user.IsGuest && meta.OwnerID != nil && *meta.OwnerID == user.ID {
		if !hub.HasPlayer(user.ID) {
			_, _ = hub.JoinAccount(user, "host")
		}
		return user, "host", true
	}
	role, member := hub.PlayerRole(user.ID)
	if !member {
		writeErrorJSON(w, r, http.StatusForbidden, "join the room before accessing room resources")
		return nil, "", false
	}
	if role == "" {
		role = "player"
	}
	if s.isTrustedLocalOperator(r) {
		role = "host"
	}
	return user, role, true
}

// isTrustedLocalOperator reports a local-mode request from the machine running the server.
// Loopback requests carrying proxy forwarding headers (e.g. Tailscale Funnel) are not trusted.
func (s *Server) isTrustedLocalOperator(r *http.Request) bool {
	return !s.opts.Hosted &&
		isLoopbackRemote(r.RemoteAddr) &&
		len(r.Header.Values("X-Forwarded-For")) == 0 &&
		len(r.Header.Values("Forwarded")) == 0
}

// requireRoomReader gates read-only room routes. Hosted rooms with allow_guests=false are
// readable only by signed-in accounts (who may join them) and existing members.
func (s *Server) requireRoomReader(w http.ResponseWriter, r *http.Request, hub *room.Hub) (*db.User, bool) {
	user, _, err := s.auth.AuthenticateRequest(r)
	if err != nil {
		user = nil
	}
	if !s.opts.Hosted {
		return user, true
	}
	meta := hub.RoomMetaSnapshot()
	if meta.AllowGuests {
		return user, true
	}
	if user != nil && (!user.IsGuest || hub.HasPlayer(user.ID)) {
		return user, true
	}
	writeErrorJSON(w, r, http.StatusForbidden, "guest access is disabled for this room; sign in first")
	return nil, false
}

// resolveAgentOrMember authenticates either a room agent bearer token OR a joined room member/owner.
func (s *Server) resolveAgentOrMember(w http.ResponseWriter, r *http.Request, roomID string, hub *room.Hub) (isAgent bool, isHost bool, user *db.User, ok bool) {
	if strings.TrimSpace(r.Header.Get("Authorization")) != "" {
		expectedHash := s.expectedRoomTokenHash(roomID, hub)
		if expectedHash == "" || !auth.VerifyBearer(r, expectedHash) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="lockin-agent"`)
			writeErrorJSON(w, r, http.StatusUnauthorized, "invalid or missing room agent bearer token")
			return false, false, nil, false
		}
		return true, false, nil, true
	}
	u, role, memberOK := s.requireRoomMemberOrOwner(w, r, hub)
	if !memberOK {
		return false, false, nil, false
	}
	return false, role == "host", u, true
}

func (s *Server) isRoomHost(user *db.User, hub *room.Hub) bool {
	if user == nil || hub == nil {
		return false
	}
	meta := hub.RoomMetaSnapshot()
	if s.opts.Hosted && !user.IsGuest && meta.OwnerID != nil && *meta.OwnerID == user.ID {
		return true
	}
	snap := hub.Snapshot(user.ID)
	return snap.Me != nil && snap.Me.Role == "host"
}

func (s *Server) isRoomManageAuthorized(user *db.User, hub *room.Hub) bool {
	if user == nil || hub == nil {
		return false
	}
	meta := hub.RoomMetaSnapshot()
	if s.opts.Hosted {
		return !user.IsGuest && meta.OwnerID != nil && *meta.OwnerID == user.ID
	}
	snap := hub.Snapshot(user.ID)
	return snap.Me != nil && snap.Me.Role == "host"
}

func toUserDTO(u *db.User) *userDTO {
	if u == nil {
		return nil
	}
	return &userDTO{
		ID:          u.ID,
		Username:    u.Username,
		DisplayName: u.DisplayName,
		IsGuest:     u.IsGuest,
	}
}

func toRoomDTO(r db.Room, viewerID string) roomDTO {
	isOwner := viewerID != "" && r.OwnerID != nil && *r.OwnerID == viewerID
	qs := room.QuestionSettingsOf(r)
	return roomDTO{
		Setup:              r.Setup,
		QuestionTypes:      qs.QuestionTypes,
		Difficulty:         qs.Difficulty,
		TimerSec:           qs.TimerSec,
		Interview:          qs.Interview,
		ID:                 r.ID,
		Title:              r.Title,
		OwnerID:            r.OwnerID,
		IsOwner:            isOwner,
		BrainMode:          r.BrainMode,
		TargetPolicy:       r.TargetPolicy,
		AllowGuests:        r.AllowGuests,
		AllowGuestUploads:  r.AllowGuestUploads,
		OwnerOnlyDownloads: r.OwnerOnlyDownloads,
		State:              r.State,
		CreatedAt:          r.CreatedAt,
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if err := s.db.SQL().PingContext(r.Context()); err != nil {
		writeJSON(w, r, http.StatusServiceUnavailable, map[string]any{
			"ok":    false,
			"error": "db ping failed",
		})
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{
		"ok":      true,
		"hosted":  s.opts.Hosted,
		"version": s.version,
	})
}

func (s *Server) handleAgentMD(w http.ResponseWriter, r *http.Request) {
	roomID := strings.TrimSpace(r.URL.Query().Get("room"))
	if roomID == "" {
		roomID = s.defaultRoomID()
	}
	baseURL := requestBaseURL(r)
	var settings *agent.RoomSettings
	// Read the row directly: this endpoint is unauthenticated and must not load Hubs.
	if meta, err := s.db.GetRoom(roomID); err == nil {
		qs := room.QuestionSettingsOf(*meta)
		settings = &agent.RoomSettings{Setup: meta.Setup, QuestionTypes: qs.QuestionTypes, Difficulty: qs.Difficulty, TimerSec: qs.TimerSec, Interview: qs.Interview}
	}
	md := agent.RenderAgentMDWithSettings(baseURL, roomID, settings)
	raw := []byte(md)

	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Add("Vary", "Accept-Encoding")
	if acceptsGzip(r) {
		if gz, ok := gzipCompress(raw); ok && len(gz) < len(raw) {
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(gz)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func (s *Server) handleGlobalMeta(w http.ResponseWriter, r *http.Request) {
	var uDTO, guestDTO *userDTO
	if user, _, err := s.auth.AuthenticateRequest(r); err == nil && user != nil {
		// In hosted mode, guest device cookies do not represent signed-in dashboard accounts.
		if !s.opts.Hosted || !user.IsGuest {
			uDTO = toUserDTO(user)
		} else {
			guestDTO = toUserDTO(user)
		}
	}
	writeJSON(w, r, http.StatusOK, map[string]any{
		"hosted":           s.opts.Hosted,
		"invite_required":  s.opts.InviteCode != "",
		"user":             uDTO,
		"guest":            guestDTO,
		"has_fallback_llm": s.hasFallbackLLM(),
		"is_admin":         s.adminEnabled() && s.requestIsAdmin(r),
	})
}

func (s *Server) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	user, _, err := s.auth.AuthenticateRequest(r)
	if err != nil || user == nil {
		writeJSON(w, r, http.StatusUnauthorized, map[string]any{
			"user":  nil,
			"error": "not authenticated",
		})
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{
		"user":     toUserDTO(user),
		"is_admin": s.adminEnabled() && s.isAdmin(r, user),
	})
}

func (s *Server) handleAuthRegister(w http.ResponseWriter, r *http.Request) {
	if !s.opts.Hosted {
		writeErrorJSON(w, r, http.StatusNotFound, "account registration is only enabled in hosted mode")
		return
	}
	if !s.auth.AllowRate("register:ip:"+s.clientIP(r), registerRateLimit, time.Minute) {
		writeErrorJSON(w, r, http.StatusTooManyRequests, auth.ErrRateLimited.Error())
		return
	}
	var req struct {
		Username    string `json:"username"`
		DisplayName string `json:"display_name"`
		Password    string `json:"password"`
		InviteCode  string `json:"invite_code"`
		// KeepGuestProgress turns this device's guest into the new account instead of starting empty.
		KeepGuestProgress bool `json:"keep_guest_progress"`
	}
	if err := decodeJSONBody(r, &req, maxAPIBodyBytes); err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
		return
	}

	var u *db.User
	var err error
	if req.KeepGuestProgress {
		guest, _, _ := s.auth.AuthenticateRequest(r) // nil or an account: UpgradeGuest refuses
		u, err = s.auth.UpgradeGuest(guest, req.Username, req.DisplayName, req.Password, req.InviteCode, s.opts.InviteCode)
	} else {
		u, err = s.auth.RegisterAccount(req.Username, req.DisplayName, req.Password, req.InviteCode, s.opts.InviteCode)
	}
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrNoGuest), errors.Is(err, auth.ErrDisplayNameTaken):
			writeErrorJSON(w, r, http.StatusConflict, err.Error())
		case errors.Is(err, auth.ErrInvalidInviteCode):
			writeErrorJSON(w, r, http.StatusForbidden, err.Error())
		case errors.Is(err, auth.ErrUsernameTaken):
			writeErrorJSON(w, r, http.StatusConflict, err.Error())
		case errors.Is(err, auth.ErrWeakAuthInput):
			writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
		case errors.Is(err, auth.ErrBusy):
			writeBusy(w, r)
		default:
			writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		}
		return
	}

	if req.KeepGuestProgress && s.mgr != nil {
		s.mgr.PromoteGuest(u.ID, u.DisplayName)
	}

	if err := s.auth.IssueDeviceCookie(w, r, u.ID, deviceSessionTTL); err != nil {
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, r, http.StatusCreated, map[string]any{
		"user": toUserDTO(u),
	})
}

func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if !s.opts.Hosted {
		writeErrorJSON(w, r, http.StatusNotFound, "account login is only enabled in hosted mode")
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		// MergeGuest moves this device's guest progress into the account being logged in to.
		MergeGuest bool `json:"merge_guest"`
	}
	if err := decodeJSONBody(r, &req, maxAPIBodyBytes); err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
		return
	}

	// Per-client-IP and per-username sliding windows bound online password guessing.
	if !s.auth.AllowRate("login:ip:"+s.clientIP(r), loginRateLimit, time.Minute) ||
		!s.auth.AllowRate("login:user:"+strings.ToLower(strings.TrimSpace(req.Username)), loginRateLimit, time.Minute) {
		writeErrorJSON(w, r, http.StatusTooManyRequests, auth.ErrRateLimited.Error())
		return
	}

	u, err := s.auth.AuthenticatePassword(req.Username, req.Password)
	if err != nil {
		if errors.Is(err, auth.ErrInvalidCredentials) {
			writeErrorJSON(w, r, http.StatusUnauthorized, err.Error())
			return
		}
		if errors.Is(err, auth.ErrBusy) {
			writeBusy(w, r)
			return
		}
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	// Merge before replacing the cookie: if it fails, the guest can still try again.
	merged := false
	if req.MergeGuest {
		if guest, _, gErr := s.auth.AuthenticateRequest(r); gErr == nil && guest != nil && guest.IsGuest {
			switch mErr := s.db.MergeGuest(guest.ID, u.ID); {
			case mErr == nil:
				merged = true
				if s.mgr != nil {
					s.mgr.MergeGuest(guest.ID, u)
				}
			case errors.Is(mErr, sql.ErrNoRows): // merged by an earlier submit
			default:
				writeErrorJSON(w, r, http.StatusInternalServerError, "could not add the guest progress; nothing was changed")
				return
			}
		}
	}

	if err := s.auth.IssueDeviceCookie(w, r, u.ID, deviceSessionTTL); err != nil {
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, r, http.StatusOK, map[string]any{
		"user":         toUserDTO(u),
		"guest_merged": merged,
	})
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	s.auth.ClearDeviceCookie(w, r)
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleMyMastery(w http.ResponseWriter, r *http.Request) {
	user, ok := s.requireAccountUser(w, r)
	if !ok {
		return
	}
	rows, err := s.db.ListUserCrossRoomMastery(user.ID)
	if err != nil {
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if rows == nil {
		rows = []db.MasteryRow{}
	}
	writeJSON(w, r, http.StatusOK, map[string]any{
		"mastery": rows,
	})
}

func (s *Server) handleListRooms(w http.ResponseWriter, r *http.Request) {
	var user *db.User
	if s.opts.Hosted {
		var ok bool
		user, ok = s.requireAccountUser(w, r)
		if !ok {
			return
		}
	} else {
		var ok bool
		user, _, ok = s.requireUser(w, r)
		if !ok {
			return
		}
	}

	allRooms, err := s.db.ListRooms()
	if err != nil {
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	userRooms, err := s.db.ListRoomsForUser(user.ID)
	if err != nil {
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	memberOrOwned := make(map[string]bool, len(userRooms))
	for _, rm := range userRooms {
		memberOrOwned[rm.ID] = true
	}

	dtos := make([]roomDTO, 0, len(allRooms))
	for _, rm := range allRooms {
		isOwner := rm.OwnerID != nil && *rm.OwnerID == user.ID
		if memberOrOwned[rm.ID] || isOwner || rm.AllowGuests {
			dtos = append(dtos, toRoomDTO(rm, user.ID))
		}
	}

	writeJSON(w, r, http.StatusOK, map[string]any{
		"rooms": dtos,
	})
}

func (s *Server) handleCreateRoom(w http.ResponseWriter, r *http.Request) {
	var user *db.User
	if s.opts.Hosted {
		var ok bool
		user, ok = s.requireAccountUser(w, r)
		if !ok {
			return
		}
	} else {
		var ok bool
		user, _, ok = s.requireUser(w, r)
		if !ok {
			return
		}
	}

	var req struct {
		Title              string   `json:"title"`
		BrainMode          string   `json:"brain_mode"`
		TargetPolicy       string   `json:"target_policy"`
		AllowGuests        *bool    `json:"allow_guests"`
		AllowGuestUploads  *bool    `json:"allow_guest_uploads"`
		OwnerOnlyDownloads *bool    `json:"owner_only_downloads"`
		QuestionTypes      []string `json:"question_types"`
		Difficulty         string   `json:"difficulty"`
		TimerSec           *int     `json:"timer_sec"`
		Interview          bool     `json:"interview"`
	}
	if err := decodeJSONBody(r, &req, maxAPIBodyBytes); err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
		return
	}

	// Optional question settings (the UI sets them on the setup screen instead).
	var qTypes []string
	if req.QuestionTypes != nil {
		var terr error
		if qTypes, terr = question.NormalizeTypes(req.QuestionTypes); terr != nil {
			writeErrorJSON(w, r, http.StatusBadRequest, terr.Error())
			return
		}
	}
	difficulty := strings.TrimSpace(req.Difficulty)
	if difficulty == "" {
		difficulty = question.DifficultyAdaptive
	}
	if !question.ValidDifficultySetting(difficulty) {
		writeErrorJSON(w, r, http.StatusBadRequest, "difficulty must be a level from 1 to 5, or adaptive")
		return
	}
	timerSec := 0
	if req.TimerSec != nil {
		timerSec = *req.TimerSec
	}
	if !question.ValidTimerSetting(timerSec) {
		writeErrorJSON(w, r, http.StatusBadRequest, "timer_sec must be 0 (AI decides), 30, 60, 90, or 120")
		return
	}

	title, err := validateRoomTitle(req.Title)
	if err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
		return
	}
	brainMode := strings.TrimSpace(req.BrainMode)
	if brainMode == "" {
		brainMode = "agent"
	}
	if !isValidBrainMode(brainMode) {
		writeErrorJSON(w, r, http.StatusBadRequest, "brain_mode must be agent, api, or hybrid")
		return
	}
	targetPolicy := strings.TrimSpace(req.TargetPolicy)
	if targetPolicy == "" {
		targetPolicy = db.DefaultTargetPolicy
	}
	if !isValidTargetPolicy(targetPolicy) {
		writeErrorJSON(w, r, http.StatusBadRequest, "target_policy must be shared_then_rotate, weakest_active, rotating_focus, or group_average")
		return
	}

	allowGuests := true
	if req.AllowGuests != nil {
		allowGuests = *req.AllowGuests
	}
	allowGuestUploads := false
	if req.AllowGuestUploads != nil {
		allowGuestUploads = *req.AllowGuestUploads
	}
	ownerOnlyDownloads := false
	if req.OwnerOnlyDownloads != nil {
		ownerOnlyDownloads = *req.OwnerOnlyDownloads
	}

	rawTok, tokHash, err := auth.GenerateRoomToken()
	if err != nil {
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	ownerID := user.ID
	var hub *room.Hub
	for attempt := 0; attempt < 5; attempt++ {
		slug, slugErr := generateRoomSlug(title)
		if slugErr != nil {
			writeErrorJSON(w, r, http.StatusInternalServerError, slugErr.Error())
			return
		}
		h, createErr := s.mgr.CreateRoom(&db.Room{
			ID:                 slug,
			OwnerID:            &ownerID,
			Title:              title,
			BrainMode:          brainMode,
			TargetPolicy:       targetPolicy,
			AllowGuests:        allowGuests,
			AllowGuestUploads:  allowGuestUploads,
			OwnerOnlyDownloads: ownerOnlyDownloads,
			AgentTokenHash:     &tokHash,
			// Hosted rooms open on the host's setup screen; nothing is generated until START.
			// Local mode has no setup step and starts immediately.
			Setup:         s.opts.Hosted,
			QuestionTypes: qTypes,
			Difficulty:    difficulty,
			TimerSec:      timerSec,
			Interview:     req.Interview,
		})
		if createErr == nil {
			hub = h
			break
		}
		if errors.Is(createErr, db.ErrConflict) {
			continue
		}
		writeErrorJSON(w, r, http.StatusInternalServerError, createErr.Error())
		return
	}
	if hub == nil {
		writeErrorJSON(w, r, http.StatusInternalServerError, "failed to allocate unique room slug")
		return
	}

	// The owner is a member but not yet present: Q1 must not start its timer until they (or
	// anyone) actually open the room.
	if _, err := hub.AddMemberAbsent(user, "host"); err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	if s.opts.LLM != nil {
		s.opts.LLM.RefreshRoom(hub)
	}

	meta := hub.RoomMetaSnapshot()
	// The raw agent token exists only here: it is stored hashed and never shown again
	// (rotate via POST /api/r/{id}/agent-token/rotate).
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, r, http.StatusCreated, struct {
		roomDTO
		AgentToken string `json:"agent_token"`
	}{toRoomDTO(meta, user.ID), rawTok})
}

func (s *Server) handleUpdateRoomSettings(w http.ResponseWriter, r *http.Request) {
	roomID, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, _, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	if !s.isRoomManageAuthorized(user, hub) {
		writeErrorJSON(w, r, http.StatusForbidden, "only the room owner/host may update room settings")
		return
	}

	var req struct {
		Title              *string   `json:"title"`
		BrainMode          *string   `json:"brain_mode"`
		TargetPolicy       *string   `json:"target_policy"`
		AllowGuests        *bool     `json:"allow_guests"`
		AllowGuestUploads  *bool     `json:"allow_guest_uploads"`
		OwnerOnlyDownloads *bool     `json:"owner_only_downloads"`
		QuestionTypes      *[]string `json:"question_types"`
		Difficulty         *string   `json:"difficulty"`
		TimerSec           *int      `json:"timer_sec"`
		Interview          *bool     `json:"interview"`
	}
	if err := decodeJSONBody(r, &req, maxAPIBodyBytes); err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
		return
	}

	var cleanTypes *[]string
	if req.QuestionTypes != nil {
		t, terr := question.NormalizeTypes(*req.QuestionTypes)
		if terr != nil {
			writeErrorJSON(w, r, http.StatusBadRequest, terr.Error())
			return
		}
		cleanTypes = &t
	}
	var cleanDifficulty *string
	if req.Difficulty != nil {
		d := strings.TrimSpace(*req.Difficulty)
		if !question.ValidDifficultySetting(d) {
			writeErrorJSON(w, r, http.StatusBadRequest, "difficulty must be a level from 1 to 5, or adaptive")
			return
		}
		cleanDifficulty = &d
	}
	if req.TimerSec != nil && !question.ValidTimerSetting(*req.TimerSec) {
		writeErrorJSON(w, r, http.StatusBadRequest, "timer_sec must be 0 (AI decides), 30, 60, 90, or 120")
		return
	}

	var cleanTitle *string
	if req.Title != nil {
		t, err := validateRoomTitle(*req.Title)
		if err != nil {
			writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
			return
		}
		cleanTitle = &t
	}
	var cleanBrain *string
	if req.BrainMode != nil {
		b := strings.TrimSpace(*req.BrainMode)
		if !isValidBrainMode(b) {
			writeErrorJSON(w, r, http.StatusBadRequest, "brain_mode must be agent, api, or hybrid")
			return
		}
		cleanBrain = &b
	}
	var cleanPolicy *string
	if req.TargetPolicy != nil {
		p := strings.TrimSpace(*req.TargetPolicy)
		if !isValidTargetPolicy(p) {
			writeErrorJSON(w, r, http.StatusBadRequest, "target_policy must be shared_then_rotate, weakest_active, rotating_focus, or group_average")
			return
		}
		cleanPolicy = &p
	}

	updated, err := s.mgr.UpdateRoomSettings(
		roomID,
		cleanTitle,
		cleanBrain,
		cleanPolicy,
		req.AllowGuests,
		req.AllowGuestUploads,
		req.OwnerOnlyDownloads,
		nil,
		nil,
	)
	if err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	if cleanTypes != nil || cleanDifficulty != nil || req.TimerSec != nil || req.Interview != nil {
		updated, err = s.mgr.UpdateQuestionSettings(roomID, cleanTypes, cleanDifficulty, req.TimerSec, req.Interview)
		if err != nil {
			writeRoomErrJSON(w, r, err)
			return
		}
	}

	if s.opts.LLM != nil {
		s.opts.LLM.RefreshRoom(hub)
	}
	writeJSON(w, r, http.StatusOK, toRoomDTO(*updated, user.ID))
}

// handleStartRoom ends the setup phase (host only, idempotent): the brain may now generate
// and the room serves its first question.
func (s *Server) handleStartRoom(w http.ResponseWriter, r *http.Request) {
	_, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, _, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	if !s.isRoomManageAuthorized(user, hub) {
		writeErrorJSON(w, r, http.StatusForbidden, "only the room owner/host may start the room")
		return
	}
	if err := hub.Start(); err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, toRoomDTO(hub.RoomMetaSnapshot(), user.ID))
}

func (s *Server) handleDeleteRoom(w http.ResponseWriter, r *http.Request) {
	roomID, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, _, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	if !s.isRoomManageAuthorized(user, hub) {
		writeErrorJSON(w, r, http.StatusForbidden, "only the room owner/host may delete this room")
		return
	}

	sources, _ := s.db.ListRoomSources(roomID)
	if s.opts.LLM != nil {
		s.opts.LLM.StopRoom(roomID)
	}
	if err := s.mgr.DeleteRoom(roomID); err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	for i := range sources {
		s.forgetSource(&sources[i])
	}
	s.db.DeleteVisionCacheForRoom(roomID)
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRoomHTML(w http.ResponseWriter, r *http.Request) {
	roomID := strings.TrimSpace(r.PathValue("id"))
	if roomID == "" {
		http.NotFound(w, r)
		return
	}
	// An unknown (e.g. deleted) room still gets the UI shell with a 404 status: its API calls
	// 404 too, so the page shows "This room was deleted" with a way back instead of bare text.
	status := http.StatusOK
	if _, err := s.db.GetRoom(roomID); err != nil {
		status = http.StatusNotFound
	}

	var raw []byte
	if s.opts.UIDir != "" {
		raw, _ = s.readDiskUI("/index.html")
	}
	if raw == nil {
		asset, ok := s.assets["/index.html"]
		if !ok {
			http.NotFound(w, r)
			return
		}
		raw = asset.raw
	}

	rewritten := rewriteRoomHTML(raw)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Add("Vary", "Accept-Encoding")
	if acceptsGzip(r) {
		if gz, ok := gzipCompress(rewritten); ok && len(gz) < len(rewritten) {
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(status)
			_, _ = w.Write(gz)
			return
		}
	}
	w.WriteHeader(status)
	_, _ = w.Write(rewritten)
}

// handleRoomHTMLTrailingSlash redirects /r/{id}/ to /r/{id}: the room shell uses ../ asset
// paths, which would resolve under /r/ when served with a trailing slash.
func (s *Server) handleRoomHTMLTrailingSlash(w http.ResponseWriter, r *http.Request) {
	roomID := strings.TrimSpace(r.PathValue("id"))
	if roomID == "" {
		http.NotFound(w, r)
		return
	}
	// Relative target ("../{id}") resolves against /r/{id}/ and also survives path-prefix proxies.
	target := "../" + url.PathEscape(roomID)
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	w.Header().Set("Location", target)
	w.WriteHeader(http.StatusMovedPermanently)
}

func rewriteRoomHTML(raw []byte) []byte {
	replacer := strings.NewReplacer(
		"./vendor/", "../vendor/",
		"./style.min.css", "../style.min.css",
		"./style.css", "../style.css",
		"./tokens.css", "../tokens.css",
		"./app.min.js", "../app.min.js",
		"./app.js", "../app.js",
	)
	return []byte(replacer.Replace(string(raw)))
}

func (s *Server) handleMeta(w http.ResponseWriter, r *http.Request) {
	roomID, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	roomMeta := hub.RoomMetaSnapshot()

	user, ok := s.requireRoomReader(w, r, hub)
	if !ok {
		return
	}
	var uid string
	if user != nil {
		uid = user.ID
		if s.opts.Hosted && !user.IsGuest && !hub.HasPlayer(user.ID) {
			_, _ = hub.JoinAccount(user, "")
		}
	}
	snap := hub.Snapshot(uid)
	baseURL := requestBaseURL(r)

	// Local mode: the operator on loopback is host. Hosted mode: only the owner/host member.
	isHost := s.isTrustedLocalOperator(r)
	if snap.Me != nil && snap.Me.Role == "host" {
		isHost = true
	}
	if s.opts.Hosted && user != nil && !user.IsGuest && roomMeta.OwnerID != nil && *roomMeta.OwnerID == user.ID {
		isHost = true
	}

	resp := map[string]any{
		"room_id":               roomID,
		"title":                 snap.Title,
		"brain_mode":            snap.BrainMode,
		"target_policy":         roomMeta.TargetPolicy,
		"allow_guests":          roomMeta.AllowGuests,
		"allow_guest_uploads":   roomMeta.AllowGuestUploads,
		"owner_only_downloads":  roomMeta.OwnerOnlyDownloads,
		"setup":                 roomMeta.Setup,
		"question_types":        snap.QuestionTypes,
		"difficulty":            snap.Difficulty,
		"timer_sec":             snap.TimerSec,
		"interview":             snap.Interview,
		"hosted":                s.opts.Hosted,
		"has_fallback_llm":      s.hasFallbackLLM(),
		"trust_names":           s.opts.TrustNames,
		"me":                    snap.Me,
		"is_host":               isHost,
		"agent_md_url":          agent.AgentMDURL(baseURL, roomID),
		"room_url":              baseURL + "/api/r/" + roomID,
		"agent_prompt_template": agent.BuildAgentPrompt(baseURL, roomID, ""),
		"room_state":            snap,
	}
	writeJSON(w, r, http.StatusOK, resp)
}

// handleRotateAgentToken issues a fresh agent bearer token (host only), stores only its
// hash, and returns the raw token exactly once. The previous token stops working at once.
func (s *Server) handleRotateAgentToken(w http.ResponseWriter, r *http.Request) {
	roomID, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, _, _ := s.auth.AuthenticateRequest(r)
	if !s.isTrustedLocalOperator(r) && !s.isRoomHost(user, hub) {
		writeErrorJSON(w, r, http.StatusForbidden, "only the room host may rotate the agent token")
		return
	}
	rawTok, tokHash, err := auth.GenerateRoomToken()
	if err != nil {
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if _, err := s.mgr.UpdateRoomSettings(roomID, nil, nil, nil, nil, nil, nil, &tokHash, nil); err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, r, http.StatusOK, map[string]any{
		"agent_token":  rawTok,
		"agent_prompt": agent.BuildAgentPrompt(requestBaseURL(r), roomID, rawTok),
	})
}

func (s *Server) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	_, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, ok := s.requireRoomReader(w, r, hub)
	if !ok {
		return
	}
	var uid string
	if user != nil {
		uid = user.ID
	}
	writeJSON(w, r, http.StatusOK, hub.Snapshot(uid))
}

func (s *Server) handleJoin(w http.ResponseWriter, r *http.Request) {
	_, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	roomMeta := hub.RoomMetaSnapshot()
	cookieUser, _, _ := s.auth.AuthenticateRequest(r)

	if s.opts.Hosted && !roomMeta.AllowGuests {
		if cookieUser == nil || cookieUser.IsGuest {
			writeErrorJSON(w, r, http.StatusForbidden, "guest access is disabled for this room; sign in first")
			return
		}
	}

	var req struct {
		DisplayName string `json:"display_name"`
	}

	if cookieUser != nil && !cookieUser.IsGuest {
		bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, maxAPIBodyBytes+1))
		if err != nil {
			writeErrorJSON(w, r, http.StatusBadRequest, "failed reading request body")
			return
		}
		if int64(len(bodyBytes)) > maxAPIBodyBytes {
			writeErrorJSON(w, r, http.StatusBadRequest, "request body too large")
			return
		}
		if len(bytes.TrimSpace(bodyBytes)) > 0 {
			if !utf8.Valid(bodyBytes) {
				writeErrorJSON(w, r, http.StatusBadRequest, "request body is not valid UTF-8")
				return
			}
			if err := json.Unmarshal(bodyBytes, &req); err != nil {
				writeErrorJSON(w, r, http.StatusBadRequest, "invalid JSON")
				return
			}
		}
		if s.opts.Hosted || strings.TrimSpace(req.DisplayName) == "" {
			userView, err := hub.JoinAccount(cookieUser, "")
			if err != nil {
				writeRoomErrJSON(w, r, err)
				return
			}
			writeJSON(w, r, http.StatusOK, map[string]any{
				"me":         userView,
				"room_state": hub.Snapshot(userView.ID),
			})
			return
		}
	} else {
		if err := decodeJSONBody(r, &req, maxAPIBodyBytes); err != nil {
			writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
			return
		}
	}

	// Anonymous joiners are guests in hosted mode; in local mode only the loopback operator may
	// claim a vacant host seat (never simply whoever joins first).
	joinRole := "player"
	if s.opts.Hosted {
		joinRole = "guest"
	}
	// A device that already belongs to this room rejoins as the same user (no new member, so
	// it neither counts against the room cap nor the per-IP join rate limit).
	if cookieUser != nil && hub.HasPlayer(cookieUser.ID) {
		userView, err := hub.JoinAccount(cookieUser, "")
		if err != nil {
			writeRoomErrJSON(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, map[string]any{
			"me":         userView,
			"room_state": hub.Snapshot(userView.ID),
		})
		return
	}
	if limit := s.opts.JoinRateLimit; limit >= 0 {
		if limit == 0 {
			limit = joinRateLimit
		}
		if !s.auth.AllowRate("join:ip:"+s.clientIP(r), limit, time.Minute) {
			w.Header().Set("Retry-After", "60")
			writeErrorJSON(w, r, http.StatusTooManyRequests, "too many joins from your network; try again in a minute")
			return
		}
	}
	// A guest from another room keeps one identity (and cookie) everywhere: a fresh one here
	// would orphan the progress behind the cookie it replaces.
	sameGuest := s.opts.Hosted && cookieUser != nil && cookieUser.IsGuest
	var userView *room.UserView
	var err error
	if sameGuest {
		userView, err = hub.JoinGuest(cookieUser, req.DisplayName)
	} else {
		userView, err = hub.JoinWithRole(req.DisplayName, joinRole, s.isTrustedLocalOperator(r))
	}
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, room.ErrBadInput):
			status = http.StatusBadRequest
		case errors.Is(err, room.ErrRoomFull), errors.Is(err, room.ErrNameTaken):
			status = http.StatusConflict
		}
		writeErrorJSON(w, r, status, err.Error())
		return
	}

	if sameGuest {
		if s.mgr != nil && userView.DisplayName != cookieUser.DisplayName {
			s.mgr.RenamePlayer(userView.ID, userView.DisplayName)
		}
	} else if err := s.auth.IssueDeviceCookie(w, r, userView.ID, deviceSessionTTL); err != nil {
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, r, http.StatusOK, map[string]any{
		"me":         userView,
		"room_state": hub.Snapshot(userView.ID),
	})
}

func (s *Server) handlePairCreate(w http.ResponseWriter, r *http.Request) {
	roomID, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, _, ok := s.requireRoomMemberOrOwner(w, r, hub)
	if !ok {
		return
	}
	code, expiresAt, err := s.auth.CreatePairCode(roomID, user.ID)
	if err != nil {
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{
		"code":       code,
		"expires_at": expiresAt,
		"expires_in": int(auth.PairCodeTTL.Seconds()),
	})
}

func (s *Server) handlePairClaim(w http.ResponseWriter, r *http.Request) {
	roomID, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := decodeJSONBody(r, &req, maxAPIBodyBytes); err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
		return
	}

	targetUID, err := s.auth.ClaimPairCodeWithLimit(roomID, req.Code, s.clientIP(r))
	if err != nil {
		if errors.Is(err, auth.ErrRateLimited) {
			writeErrorJSON(w, r, http.StatusTooManyRequests, err.Error())
			return
		}
		writeErrorJSON(w, r, http.StatusGone, "invalid, already used, or expired pair code")
		return
	}

	targetUser, err := s.db.GetUser(targetUID)
	if err != nil {
		writeErrorJSON(w, r, http.StatusNotFound, "paired user no longer exists")
		return
	}

	// Rebind an existing guest/device session if present, otherwise issue a fresh cookie for
	// targetUID. Never rebind a signed-in account session: that would silently sign the browser
	// out of its own account and into a room-scoped identity.
	if cur, tokHash, err := s.auth.AuthenticateRequest(r); err == nil && tokHash != "" {
		if !cur.IsGuest {
			if _, scope, serr := s.db.GetUserAndScopeBySessionHash(tokHash, time.Now().Unix()); serr == nil && scope == "" {
				if cur.ID != targetUID {
					writeErrorJSON(w, r, http.StatusConflict, "this browser is signed in to another account; pair a different device or log out first")
					return
				}
				// Already this account with a full session: nothing to pair.
				hub.RefreshMember(targetUser)
				snap := hub.Snapshot(targetUID)
				writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "me": snap.Me, "room_state": snap})
				return
			}
		}
		if err := s.db.RebindSessionUser(tokHash, targetUID, roomID); err != nil {
			if err := s.auth.IssueScopedDeviceCookie(w, r, targetUID, roomID, deviceSessionTTL); err != nil {
				writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
				return
			}
		}
	} else {
		if err := s.auth.IssueScopedDeviceCookie(w, r, targetUID, roomID, deviceSessionTTL); err != nil {
			writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
			return
		}
	}

	hub.RefreshMember(targetUser)
	snap := hub.Snapshot(targetUID)
	writeJSON(w, r, http.StatusOK, map[string]any{
		"me":         snap.Me,
		"room_state": snap,
	})
}

func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	_, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	user, ok := s.requireRoomReader(w, r, hub)
	if !ok {
		return
	}
	var uid string
	if user != nil {
		uid = user.ID
	}

	// Crucial headers for reverse-proxy compatibility (nginx, Tailscale Funnel, cloudflared).
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	client, initial := hub.SubscribeSSE(uid)
	defer hub.UnsubscribeSSE(client)

	if err := writeSSEFrame(w, flusher, initial); err != nil {
		return
	}

	ticker := time.NewTicker(s.sseKeepalive)
	defer ticker.Stop()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-client.Events():
			if !ok {
				return
			}
			if err := writeSSEFrame(w, flusher, msg); err != nil {
				return
			}
		case <-ticker.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func writeSSEFrame(w io.Writer, flusher http.Flusher, msg room.SSEMessage) error {
	if msg.Event != "" {
		if _, err := fmt.Fprintf(w, "event: %s\n", msg.Event); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w, "data: %s\n\n", msg.Data); err != nil {
		return err
	}
	flusher.Flush()
	return nil
}

func (s *Server) handlePresence(w http.ResponseWriter, r *http.Request) {
	_, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, _, ok := s.requireRoomMemberOrOwner(w, r, hub)
	if !ok {
		return
	}
	var req struct {
		Focused bool `json:"focused"`
	}
	if err := decodeJSONBody(r, &req, maxAPIBodyBytes); err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
		return
	}
	hub.SetPresence(user.ID, req.Focused)
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDraft(w http.ResponseWriter, r *http.Request) {
	_, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, _, ok := s.requireRoomMemberOrOwner(w, r, hub)
	if !ok {
		return
	}
	var in room.AnswerInput
	if err := decodeJSONBody(r, &in, maxAPIBodyBytes); err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if err := hub.SaveDraft(user.ID, in); err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

// handleUnlock reopens the caller's locked-in answer for editing (CHANGE ANSWER).
func (s *Server) handleUnlock(w http.ResponseWriter, r *http.Request) {
	_, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, _, ok := s.requireRoomMemberOrOwner(w, r, hub)
	if !ok {
		return
	}
	var req struct {
		QuestionID int64 `json:"question_id"`
	}
	if err := decodeJSONBody(r, &req, maxAPIBodyBytes); err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if err := hub.Unlock(user.ID, req.QuestionID); err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleLockIn(w http.ResponseWriter, r *http.Request) {
	_, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, _, ok := s.requireRoomMemberOrOwner(w, r, hub)
	if !ok {
		return
	}
	var in room.AnswerInput
	if err := decodeJSONBody(r, &in, maxAPIBodyBytes); err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if err := hub.LockIn(user.ID, in); err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleSubmitOrReveal(w http.ResponseWriter, r *http.Request) {
	_, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, _, ok := s.requireRoomMemberOrOwner(w, r, hub)
	if !ok {
		return
	}
	// If answer payload fields were passed to /submit, save draft silently before reveal.
	var in room.AnswerInput
	body, err := io.ReadAll(io.LimitReader(r.Body, maxAPIBodyBytes))
	if err == nil && len(bytes.TrimSpace(body)) > 0 {
		if !utf8.Valid(body) {
			writeErrorJSON(w, r, http.StatusBadRequest, "invalid UTF-8 JSON body")
			return
		}
		if json.Unmarshal(body, &in) == nil && (len(in.Selected) > 0 || len(in.Choices) > 0 || len(in.Order) > 0 || in.Choice != "" || in.Value != "" || in.Text != "") {
			_ = hub.SaveDraft(user.ID, in)
		}
	}
	if err := hub.SubmitAndReveal(user.ID); err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleSkip(w http.ResponseWriter, r *http.Request) {
	_, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, _, ok := s.requireRoomMemberOrOwner(w, r, hub)
	if !ok {
		return
	}
	if err := hub.SubmitAndReveal(user.ID); err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleVoteNext(w http.ResponseWriter, r *http.Request) {
	_, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, _, ok := s.requireRoomMemberOrOwner(w, r, hub)
	if !ok {
		return
	}
	if err := hub.VoteOrAdvance(user.ID, false, false); err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleForceNext(w http.ResponseWriter, r *http.Request) {
	_, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, _, ok := s.requireRoomMemberOrOwner(w, r, hub)
	if !ok {
		return
	}
	if err := hub.VoteOrAdvance(user.ID, true, false); err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

// handleAddTime extends the current question's timer (default +30s). Any member may use it,
// like force-next; the hub caps the total.
func (s *Server) handleAddTime(w http.ResponseWriter, r *http.Request) {
	_, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, _, ok := s.requireRoomMemberOrOwner(w, r, hub)
	if !ok {
		return
	}
	var req struct {
		Seconds int `json:"seconds"`
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, maxAPIBodyBytes))
	if err == nil && len(bytes.TrimSpace(bodyBytes)) > 0 {
		if err := json.Unmarshal(bodyBytes, &req); err != nil {
			writeErrorJSON(w, r, http.StatusBadRequest, "invalid JSON body")
			return
		}
	}
	if req.Seconds == 0 {
		req.Seconds = 30
	}
	rem, err := hub.AddTime(user.ID, req.Seconds)
	if err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "timer_remaining": rem})
}

func (s *Server) handleNext(w http.ResponseWriter, r *http.Request) {
	_, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, _, ok := s.requireRoomMemberOrOwner(w, r, hub)
	if !ok {
		return
	}
	var req struct {
		Force     bool `json:"force"`
		SpacedRep bool `json:"spaced_rep"`
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, maxAPIBodyBytes))
	if err == nil && len(bytes.TrimSpace(bodyBytes)) > 0 {
		if !utf8.Valid(bodyBytes) {
			writeErrorJSON(w, r, http.StatusBadRequest, "invalid UTF-8 JSON body")
			return
		}
		if err := json.Unmarshal(bodyBytes, &req); err != nil {
			writeErrorJSON(w, r, http.StatusBadRequest, "invalid JSON payload")
			return
		}
	}
	if err := hub.VoteOrAdvance(user.ID, req.Force, req.SpacedRep); err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleSelfGrade(w http.ResponseWriter, r *http.Request) {
	_, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, _, ok := s.requireRoomMemberOrOwner(w, r, hub)
	if !ok {
		return
	}
	var req struct {
		QuestionID int64   `json:"question_id"`
		Score      float64 `json:"score"`
	}
	if err := decodeJSONBody(r, &req, maxAPIBodyBytes); err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if err := hub.SubmitSelfGrade(user.ID, req.QuestionID, req.Score); err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleFallbackAPI(w http.ResponseWriter, r *http.Request) {
	roomID, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, role, ok := s.requireRoomMemberOrOwner(w, r, hub)
	if !ok {
		return
	}
	if role != "host" {
		writeErrorJSON(w, r, http.StatusForbidden, "only the room host can switch the room to the fallback API")
		return
	}
	if !s.hasFallbackLLM() {
		writeErrorJSON(w, r, http.StatusBadRequest, "fallback LLM is not configured on this server")
		return
	}

	apiMode := "api"
	updated, err := s.mgr.UpdateRoomSettings(roomID, nil, &apiMode, nil, nil, nil, nil, nil, nil)
	if err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	s.opts.LLM.RefreshRoom(hub)

	writeJSON(w, r, http.StatusOK, map[string]any{
		"ok":         true,
		"brain_mode": updated.BrainMode,
		"room_state": hub.Snapshot(user.ID),
	})
}

func (s *Server) handleClarify(w http.ResponseWriter, r *http.Request) {
	_, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, _, ok := s.requireRoomMemberOrOwner(w, r, hub)
	if !ok {
		return
	}
	var req struct {
		QuestionID int64  `json:"question_id"`
		Content    string `json:"content"`
		IsDispute  bool   `json:"is_dispute"`
	}
	if err := decodeJSONBody(r, &req, maxAPIBodyBytes); err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
		return
	}
	msg, err := hub.PostClarify(user.ID, req.QuestionID, req.Content, req.IsDispute)
	if err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusCreated, msg)
}

func (s *Server) handleAddDirective(w http.ResponseWriter, r *http.Request) {
	_, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, role, ok := s.requireRoomMemberOrOwner(w, r, hub)
	if !ok {
		return
	}
	if !s.guestMayPostUntrusted(w, r, hub, role) {
		return
	}
	var req struct {
		Text      string `json:"text"`
		Remaining *int   `json:"remaining"`
	}
	if err := decodeJSONBody(r, &req, maxAPIBodyBytes); err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
		return
	}
	row, err := hub.AddDirective(user.ID, req.Text, req.Remaining)
	if err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusCreated, row)
}

func (s *Server) handleDeleteDirective(w http.ResponseWriter, r *http.Request) {
	_, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, role, ok := s.requireRoomMemberOrOwner(w, r, hub)
	if !ok {
		return
	}
	if !s.guestMayPostUntrusted(w, r, hub, role) {
		return
	}
	dirID, err := strconv.ParseInt(r.PathValue("dir_id"), 10, 64)
	if err != nil || dirID <= 0 {
		writeErrorJSON(w, r, http.StatusBadRequest, "invalid directive id")
		return
	}
	if err := hub.DeleteDirective(user.ID, dirID); err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

// guestMayPostUntrusted blocks guest-role steering directives unless the room trusts guest
// content (allow_guest_uploads), matching DESIGN.md §4 "guests ... optionally cannot post directives".
func (s *Server) guestMayPostUntrusted(w http.ResponseWriter, r *http.Request, hub *room.Hub, role string) bool {
	if role == "guest" && !hub.RoomMetaSnapshot().AllowGuestUploads {
		writeErrorJSON(w, r, http.StatusForbidden, "guests cannot post directives in this room")
		return false
	}
	return true
}

// handleWeakSpots returns the caller's own misconception notes (active and recently resolved),
// grouped by skill with their mastery, and how much of the room they have covered. Nobody else's notes are ever included.
func (s *Server) handleWeakSpots(w http.ResponseWriter, r *http.Request) {
	_, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, _, ok := s.requireRoomMemberOrOwner(w, r, hub)
	if !ok {
		return
	}
	skills, err := hub.WeakSpots(user.ID)
	if err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	covered, total, err := hub.TopicsCovered(user.ID)
	if err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"skills": skills, "topics_covered": covered, "topics_total": total})
}

// handleDismissWeakSpot lets a learner dismiss one of their own notes. A note owned by someone
// else (or an unknown ID) is a 404, so IDs cannot be probed.
func (s *Server) handleDismissWeakSpot(w http.ResponseWriter, r *http.Request) {
	_, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, _, ok := s.requireRoomMemberOrOwner(w, r, hub)
	if !ok {
		return
	}
	noteID, err := strconv.ParseInt(r.PathValue("note_id"), 10, 64)
	if err != nil || noteID <= 0 {
		writeErrorJSON(w, r, http.StatusBadRequest, "invalid note id")
		return
	}
	if err := hub.DismissWeakSpot(user.ID, noteID); err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleHistoryList(w http.ResponseWriter, r *http.Request) {
	_, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, ok := s.requireRoomReader(w, r, hub)
	if !ok {
		return
	}
	var uid string
	if user != nil {
		uid = user.ID
	}
	items, err := hub.ListHistory(uid, 50)
	if err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleHistoryDetail(w http.ResponseWriter, r *http.Request) {
	_, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	qID, err := strconv.ParseInt(r.PathValue("q_id"), 10, 64)
	if err != nil || qID <= 0 {
		writeErrorJSON(w, r, http.StatusBadRequest, "invalid question id")
		return
	}
	user, ok := s.requireRoomReader(w, r, hub)
	if !ok {
		return
	}
	var uid string
	if user != nil {
		uid = user.ID
	}
	detail, err := hub.GetHistoryDetail(uid, qID)
	if err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, detail)
}

func (s *Server) handleListSources(w http.ResponseWriter, r *http.Request) {
	roomID, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	if _, _, _, authOK := s.resolveAgentOrMember(w, r, roomID, hub); !authOK {
		return
	}

	sources, err := s.db.ListRoomSources(roomID)
	if err != nil {
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	usedBytes, err := s.db.RoomStorageBytes(roomID)
	if err != nil {
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	states, _ := s.db.SourceIndexStates(roomID)
	s.settleStalledUploads(roomID, states)
	if s.visionConv != nil {
		states, _ = s.db.SourceIndexStates(roomID) // settling may have changed statuses
	}
	usage, _ := s.db.SourceUsageCounts(roomID)
	dtos := make([]sourceDTO, 0, len(sources))
	for _, src := range sources {
		chunks, _ := s.db.GetSourceChunks(src.ID)
		dto := withIndexState(toSourceDTO(src, len(chunks)), states)
		dto.UsedInQuestions = usage[src.ID]
		dtos = append(dtos, dto)
	}

	writeJSON(w, r, http.StatusOK, map[string]any{
		"sources":     dtos,
		"used_bytes":  usedBytes,
		"quota_bytes": library.MaxRoomQuotaBytes,
		// vision_enabled tells the browser it may rasterize PDF pages for conversion.
		"vision_enabled": s.visionConv != nil,
	})
}

func (s *Server) handleUploadSource(w http.ResponseWriter, r *http.Request) {
	roomID, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, role, ok := s.requireRoomMemberOrOwner(w, r, hub)
	if !ok {
		return
	}
	roomMeta := hub.RoomMetaSnapshot()
	if (role == "guest" || (user.IsGuest && role != "host")) && !roomMeta.AllowGuestUploads {
		// Local-mode anonymous players are guest accounts with the "player" role, so only a
		// guest-role member is denied for being a guest; everyone else hits the host-only rule.
		msg := "uploads are limited to the host in this room"
		if role == "guest" {
			msg = "guest uploads are disabled for this room"
		}
		writeErrorJSON(w, r, http.StatusForbidden, msg)
		return
	}

	// Parts are streamed, never spooled: the body cap allows a .zip, but the file part's limit is
	// decided from its sanitized filename as soon as it arrives (25 MiB, or 90 MiB for a zip that
	// first wins an unpack slot), so a refused upload costs at most that much memory and no disk.
	r.Body = http.MaxBytesReader(w, r.Body, library.MaxZipUploadBytes+(2<<20))
	mr, err := r.MultipartReader()
	if err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, "invalid multipart upload: "+err.Error())
		return
	}
	tooBig := func(err error) bool {
		var maxErr *http.MaxBytesError
		return errors.As(err, &maxErr)
	}
	const maxFormFieldBytes = 16 << 20 // extracted_pages carries a PDF's whole text layer
	var (
		data      []byte
		haveFile  bool
		cleanName string
		fields    = map[string]string{}
	)
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			if tooBig(err) {
				writeErrorJSON(w, r, http.StatusRequestEntityTooLarge, "upload exceeds 90 MiB limit (25 MiB for files other than .zip)")
				return
			}
			writeErrorJSON(w, r, http.StatusBadRequest, "invalid multipart upload: "+err.Error())
			return
		}
		switch name := part.FormName(); {
		case name == "file" && part.FileName() != "" && !haveFile:
			haveFile = true
			cleanName = library.SanitizeFilename(part.FileName())
			if cleanName == "" {
				writeErrorJSON(w, r, http.StatusBadRequest, "invalid or unsafe filename")
				return
			}
			limit, limitMsg := int64(library.MaxUploadBytes), "file size exceeds 25 MiB limit"
			if library.IsZipName(cleanName) {
				limit, limitMsg = library.MaxZipUploadBytes, "zip size exceeds 90 MiB limit"
				// Take the unpack slot before reading the archive into memory, so at most
				// cap(zipSlots) archives are ever resident at once. The name is sanitized first:
				// that is what dispatches below, so a name only sanitizing turns into ".zip"
				// ("x.zip.") must not dodge the slot.
				select {
				case zipSlots <- struct{}{}:
					defer func() { <-zipSlots }()
				default:
					w.Header().Set("Retry-After", "5")
					writeErrorJSON(w, r, http.StatusTooManyRequests, "the server is busy unpacking other zip files; retry shortly")
					return
				}
			}
			data, err = io.ReadAll(io.LimitReader(part, limit+1))
			if err != nil {
				if tooBig(err) {
					writeErrorJSON(w, r, http.StatusRequestEntityTooLarge, limitMsg)
					return
				}
				writeErrorJSON(w, r, http.StatusBadRequest, "failed reading uploaded file")
				return
			}
			if int64(len(data)) > limit {
				writeErrorJSON(w, r, http.StatusRequestEntityTooLarge, limitMsg)
				return
			}
		case name == "tag" || name == "extracted_pages" || name == "page_count":
			b, err := io.ReadAll(io.LimitReader(part, maxFormFieldBytes+1))
			if err != nil {
				if tooBig(err) {
					writeErrorJSON(w, r, http.StatusRequestEntityTooLarge, "upload exceeds 90 MiB limit (25 MiB for files other than .zip)")
					return
				}
				writeErrorJSON(w, r, http.StatusBadRequest, "invalid multipart upload: "+err.Error())
				return
			}
			if len(b) > maxFormFieldBytes {
				writeErrorJSON(w, r, http.StatusRequestEntityTooLarge, "form field "+name+" is too large")
				return
			}
			fields[name] = string(b)
		}
	}
	if !haveFile {
		writeErrorJSON(w, r, http.StatusBadRequest, "missing multipart file field")
		return
	}
	if len(data) == 0 {
		writeErrorJSON(w, r, http.StatusBadRequest, "uploaded file is empty")
		return
	}

	tag := strings.TrimSpace(fields["tag"])
	if tag == "" {
		tag = "notes"
	}
	if tag != "notes" && tag != "practice_exam" && tag != "reference" {
		writeErrorJSON(w, r, http.StatusBadRequest, "tag must be notes, practice_exam, or reference")
		return
	}

	up := sourceIngest{
		zipName:  cleanName,
		roomID:   roomID,
		role:     role,
		user:     user,
		roomMeta: roomMeta,
		tag:      tag,
	}

	if library.IsZipName(cleanName) {
		s.handleZipUpload(w, r, hub, up, data)
		return
	}

	up.name = cleanName
	up.data = data
	up.clientPages = []byte(strings.TrimSpace(fields["extracted_pages"]))
	if n, err := strconv.Atoi(strings.TrimSpace(fields["page_count"])); err == nil && n > 0 {
		up.pageCount = n
	}
	res, ierr := s.ingestSource(r.Context(), up)
	if ierr != nil {
		if ierr.status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "10")
		}
		writeErrorJSON(w, r, ierr.status, ierr.msg)
		return
	}
	if res.src.Approved {
		s.notifyAndIndexApprovedSource(hub, roomID, roomMeta.BrainMode, res.src)
	}
	if res.convert != "" {
		s.queueConversion(res.convert, roomID, res.src.ID)
	}
	writeJSON(w, r, http.StatusCreated, res.dto)
}

// sourceIngest is one file to ingest into a room's library, with the uploader's context.
type sourceIngest struct {
	roomID      string
	role        string
	user        *db.User
	roomMeta    db.Room
	tag         string
	name        string // already passed through library.SanitizeFilename
	data        []byte
	clientPages []byte // browser pdf.js extraction JSON, optional
	zipName     string // archive filename (zip uploads only)
	pageCount   int    // PDF only: page images will follow via POST /sources/{id}/pages
}

type ingestError struct {
	status int
	code   string // library.Skip* code when the failure is a per-file skip reason
	msg    string
}

type ingestResult struct {
	src     db.SourceRow
	dto     sourceDTO
	convert string // job kind to queue once the upload as a whole has succeeded ("" = none)
}

// ingestSource runs the duplicate check, hosted quota check, Markdown conversion, storage and DB
// insert for one file. It is shared by single-file uploads and each entry of a .zip upload, so
// both obey identical rules. Quota accounting reads live DB state, so entries ingested earlier
// count. Every source stores one canonical Markdown document; originals are not kept once that
// exists. Images (and PDFs announcing page images) are converted later by the vision queue, so
// they start out "converting" and keep their original until that finishes.
// It does NOT notify/index the source: callers do that once the whole upload has succeeded.
func (s *Server) ingestSource(ctx context.Context, in sourceIngest) (*ingestResult, *ingestError) {
	data := in.data
	if int64(len(data)) > library.MaxUploadBytes {
		return nil, &ingestError{http.StatusRequestEntityTooLarge, library.SkipTooLarge, "file size exceeds 25 MiB limit"}
	}

	shaHex := library.ComputeSHA256(data)
	if existing, err := s.db.GetSourceBySHA256(in.roomID, shaHex); err == nil && existing != nil {
		return nil, &ingestError{http.StatusConflict, library.SkipDuplicate, "duplicate file already uploaded to this room"}
	}

	conv, err := library.Convert(ctx, in.name, data, in.clientPages, library.ExtractionConfig{ExtractorCmd: s.opts.ExtractorCmd})
	// A PDF whose pages arrive as images needs no text layer: scanned PDFs are the point.
	pagesMode := in.pageCount > 0 && s.visionConv != nil && library.IsPDFName(in.name)
	if pagesMode {
		if in.pageCount > maxPDFPages {
			return nil, &ingestError{http.StatusBadRequest, library.SkipExtractFailed, fmt.Sprintf("page_count %d exceeds the %d page limit", in.pageCount, maxPDFPages)}
		}
		if !bytes.HasPrefix(data, []byte("%PDF-")) {
			return nil, &ingestError{http.StatusBadRequest, library.SkipExtractFailed, "file is not a PDF (missing %PDF- header)"}
		}
	}
	if err != nil {
		if !pagesMode {
			code := library.SkipExtractFailed
			if strings.HasPrefix(err.Error(), "unsupported file type") {
				code = library.SkipUnsupportedType
			}
			return nil, &ingestError{http.StatusBadRequest, code, err.Error()}
		}
		conv = &library.Conversion{Kind: library.KindPDF}
	}

	// What is stored: Markdown for text kinds, otherwise the original. An original on disk
	// counts by its raw size (a failed or pending vision conversion is never free); once a
	// conversion succeeds ReplaceSourceContent shrinks byte_size to the Markdown.
	async := (conv.Kind == library.KindImage && s.visionConv != nil) || pagesMode
	keepOriginal := conv.Kind != library.KindText
	byteSize := int64(len(conv.Markdown))
	if keepOriginal {
		byteSize = int64(len(data))
	}
	if async {
		n, err := s.db.CountConvertingSources(in.roomID)
		if err != nil {
			return nil, &ingestError{http.StatusInternalServerError, "", err.Error()}
		}
		if n >= maxConvertingPerRoom {
			return nil, &ingestError{http.StatusTooManyRequests, library.SkipQueueFull, fmt.Sprintf("the conversion queue for this room is full (%d files waiting); retry shortly", maxConvertingPerRoom)}
		}
	}

	if s.opts.Hosted {
		usedBytes, err := s.db.RoomStorageBytes(in.roomID)
		if err != nil {
			return nil, &ingestError{http.StatusInternalServerError, "", err.Error()}
		}
		if usedBytes+byteSize > library.MaxRoomQuotaBytes {
			return nil, &ingestError{http.StatusRequestEntityTooLarge, library.SkipOverQuota, "room storage quota (100 MiB) exceeded"}
		}
	}

	extra := db.SourceCreate{Markdown: conv.Markdown}
	var dbChunks []db.SourceChunkInput
	switch {
	case conv.Kind == library.KindImage && s.visionConv != nil:
		extra.IndexStatus, extra.ProgressTotal = db.SourceIndexConverting, 1
	case conv.Kind == library.KindImage:
		safeName := library.SanitizeFilename(in.name)
		if safeName == "" {
			safeName = "image"
		}
		dbChunks = []db.SourceChunkInput{{PageRef: "image", Heading: safeName, Content: library.ImagePlaceholder(safeName)}}
	default:
		dbChunks = markdownChunks(conv.Markdown, in.name)
	}
	if pagesMode {
		extra.IndexStatus, extra.ProgressTotal = db.SourceIndexConverting, in.pageCount
	}

	sourceID, err := generateSourceID()
	if err != nil {
		return nil, &ingestError{http.StatusInternalServerError, "", err.Error()}
	}
	storagePath := ""
	if keepOriginal {
		storagePath, err = s.libStore.SaveFile(in.roomID, sourceID, in.name, data)
		if err != nil {
			return nil, &ingestError{http.StatusInternalServerError, "", err.Error()}
		}
	}

	approved := true
	if (in.roomMeta.BrainMode == "agent" || in.roomMeta.BrainMode == "hybrid") && in.role != "host" && !s.opts.AutoApproveUploads {
		approved = false
	}

	uploaderID := in.user.ID
	srcRow := &db.SourceRow{
		ID:             sourceID,
		RoomID:         in.roomID,
		Filename:       in.name,
		Tag:            in.tag,
		SHA256:         shaHex,
		ByteSize:       byteSize,
		StoragePath:    storagePath,
		Enabled:        true,
		Approved:       approved,
		UploadedBy:     &uploaderID,
		UploadedByName: in.user.DisplayName,
	}
	if err := s.db.CreateSource(srcRow, dbChunks, extra); err != nil {
		if storagePath != "" {
			_ = s.libStore.DeleteFile(storagePath)
		}
		if errors.Is(err, db.ErrConflict) {
			return nil, &ingestError{http.StatusConflict, library.SkipDuplicate, "duplicate source conflict"}
		}
		return nil, &ingestError{http.StatusInternalServerError, "", err.Error()}
	}

	savedSrc, err := s.db.GetSource(in.roomID, sourceID)
	if err != nil {
		savedSrc = srcRow
	}
	dto := toSourceDTO(*savedSrc, len(dbChunks))
	dto.EmptyPagesSkipped = conv.EmptyPagesSkipped
	dto.Warnings = conv.Warnings
	dto.IndexStatus, dto.ProgressTotal = extra.IndexStatus, extra.ProgressTotal
	res := &ingestResult{src: *savedSrc, dto: dto}
	if conv.Kind == library.KindImage && s.visionConv != nil {
		res.convert = jobImage
	}
	return res, nil
}

// zipUploadResponse is the JSON summary of a .zip upload.
type zipUploadResponse struct {
	Archive      bool              `json:"archive"`
	Filename     string            `json:"filename"`
	Added        []zipAddedDTO     `json:"added"`
	Skipped      []library.ZipSkip `json:"skipped"`
	AddedCount   int               `json:"added_count"`
	SkippedCount int               `json:"skipped_count"`
}

// zipAddedDTO is a source created from a zip entry; Entry is the entry's path inside the archive.
type zipAddedDTO struct {
	sourceDTO
	Entry string `json:"entry"`
}

// zipSlots bounds concurrent zip unpacking server-wide. handleUploadSource takes a slot before
// it reads a zip upload into memory and holds it until the upload is done, so at most
// cap(zipSlots) archives (each up to 90 MiB, plus ~2x25 MiB for the entry being unpacked) are
// resident at once. Non-zip uploads read at most 25 MiB each and need no slot.
var zipSlots = make(chan struct{}, 2)

// handleZipUpload unpacks an uploaded .zip and ingests each entry through ingestSource.
//
// Atomicity: entries are ingested one at a time, each committed on its own with live quota
// accounting. Per-entry problems (unsupported, duplicate, over quota, too large, encrypted,
// nested, unsafe path...) only skip that entry. If a HARD limit trips (entry count, whole-zip
// decompressed ceiling, compression ratio, corrupt/lying entry, timeout) the zip is rolled back:
// every source this zip already added is deleted (DB rows, chunks and files) and nothing is
// announced or indexed, so quota accounting returns to its pre-upload state.
//
// The caller must hold a zipSlots slot (taken before the archive was read into memory).
func (s *Server) handleZipUpload(w http.ResponseWriter, r *http.Request, hub *room.Hub, up sourceIngest, zipData []byte) {
	ctx, cancel := context.WithTimeout(r.Context(), library.BulkZipTimeout)
	defer cancel()

	var added []db.SourceRow
	var dtos []zipAddedDTO
	var toConvert []ingestResult

	entryCap := func() library.EntryCap {
		c := library.EntryCap{Max: library.MaxUploadBytes, Code: library.SkipTooLarge}
		if s.opts.Hosted {
			used, err := s.db.RoomStorageBytes(up.roomID)
			if err == nil {
				if remaining := library.MaxRoomQuotaBytes - used; remaining < c.Max {
					c = library.EntryCap{Max: remaining, Code: library.SkipOverQuota}
				}
			}
		}
		return c
	}

	skipped, err := library.WalkZip(ctx, zipData, library.ZipLimits{}, entryCap,
		func(displayName, baseName string, data []byte) error {
			in := up
			in.name = baseName
			in.data = data
			res, ierr := s.ingestSource(ctx, in)
			if ierr != nil {
				if ierr.code == "" {
					return errors.New(ierr.msg) // storage/DB failure: abort and roll back
				}
				reason := ierr.msg
				if ierr.code == library.SkipExtractFailed && strings.EqualFold(filepath.Ext(baseName), ".pdf") && strings.TrimSpace(s.opts.ExtractorCmd) == "" {
					reason = "PDFs inside a zip cannot be text-extracted; upload PDFs directly"
				}
				return &library.SkipError{Code: ierr.code, Reason: reason}
			}
			added = append(added, res.src)
			dtos = append(dtos, zipAddedDTO{sourceDTO: res.dto, Entry: displayName})
			if res.convert != "" {
				toConvert = append(toConvert, *res)
			}
			return nil
		})
	if err != nil {
		for _, src := range added {
			if derr := s.db.DeleteSource(up.roomID, src.ID); derr != nil {
				log.Printf("lockin: zip rollback: delete source %s in room %s: %v", src.ID, up.roomID, derr)
			}
			s.forgetSource(&src)
		}
		status := http.StatusInternalServerError
		var zerr *library.ZipError
		if errors.As(err, &zerr) {
			switch zerr.Kind {
			case library.ZipCorrupt:
				status = http.StatusBadRequest
			case library.ZipTimeout:
				status = http.StatusRequestTimeout
			default:
				status = http.StatusRequestEntityTooLarge
			}
			writeErrorJSON(w, r, status, zerr.Msg+"; nothing from this zip was added")
			return
		}
		writeErrorJSON(w, r, status, err.Error()+"; nothing from this zip was added")
		return
	}

	for _, src := range added {
		if src.Approved {
			s.notifyAndIndexApprovedSource(hub, up.roomID, up.roomMeta.BrainMode, src)
		}
	}
	for _, res := range toConvert {
		s.queueConversion(res.convert, up.roomID, res.src.ID)
	}
	if dtos == nil {
		dtos = []zipAddedDTO{}
	}
	if skipped == nil {
		skipped = []library.ZipSkip{}
	}
	writeJSON(w, r, http.StatusCreated, zipUploadResponse{
		Archive:      true,
		Filename:     up.zipName,
		Added:        dtos,
		Skipped:      skipped,
		AddedCount:   len(dtos),
		SkippedCount: len(skipped),
	})
}

func (s *Server) handlePatchSource(w http.ResponseWriter, r *http.Request) {
	roomID, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, role, ok := s.requireRoomMemberOrOwner(w, r, hub)
	if !ok {
		return
	}
	sourceID := strings.TrimSpace(r.PathValue("source_id"))
	if sourceID == "" {
		writeErrorJSON(w, r, http.StatusBadRequest, "missing source_id")
		return
	}

	prev, err := s.db.GetSource(roomID, sourceID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErrorJSON(w, r, http.StatusNotFound, "source not found")
			return
		}
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	var req struct {
		Enabled  *bool `json:"enabled"`
		Approved *bool `json:"approved"`
	}
	if err := decodeJSONBody(r, &req, maxAPIBodyBytes); err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
		return
	}

	if req.Approved != nil && role != "host" {
		writeErrorJSON(w, r, http.StatusForbidden, "only the room host can approve sources")
		return
	}
	if req.Enabled != nil && !canManageSource(role, user, *prev) {
		writeErrorJSON(w, r, http.StatusForbidden, "only the host or uploader may enable or disable this source")
		return
	}

	updated, err := s.db.UpdateSourceFlags(roomID, sourceID, req.Enabled, req.Approved)
	if err != nil {
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	if !prev.Approved && updated.Approved {
		roomMeta := hub.RoomMetaSnapshot()
		s.notifyAndIndexApprovedSource(hub, roomID, roomMeta.BrainMode, *updated)
	}

	chunks, _ := s.db.GetSourceChunks(sourceID)
	writeJSON(w, r, http.StatusOK, toSourceDTO(*updated, len(chunks)))
}

func (s *Server) handleApproveSource(w http.ResponseWriter, r *http.Request) {
	roomID, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	_, role, ok := s.requireRoomMemberOrOwner(w, r, hub)
	if !ok {
		return
	}
	if role != "host" {
		writeErrorJSON(w, r, http.StatusForbidden, "only the room host can approve sources")
		return
	}

	sourceID := strings.TrimSpace(r.PathValue("source_id"))
	prev, err := s.db.GetSource(roomID, sourceID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErrorJSON(w, r, http.StatusNotFound, "source not found")
			return
		}
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	approved := true
	updated, err := s.db.UpdateSourceFlags(roomID, sourceID, nil, &approved)
	if err != nil {
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	if !prev.Approved && updated.Approved {
		roomMeta := hub.RoomMetaSnapshot()
		s.notifyAndIndexApprovedSource(hub, roomID, roomMeta.BrainMode, *updated)
	}

	chunks, _ := s.db.GetSourceChunks(sourceID)
	writeJSON(w, r, http.StatusOK, toSourceDTO(*updated, len(chunks)))
}

// canManageSource reports whether the caller may enable/disable or delete src: the room host
// or the member who uploaded it. Approval stays host-only and is checked separately.
func canManageSource(role string, user *db.User, src db.SourceRow) bool {
	if role == "host" {
		return true
	}
	return user != nil && src.UploadedBy != nil && *src.UploadedBy == user.ID
}

func (s *Server) handleDeleteSource(w http.ResponseWriter, r *http.Request) {
	roomID, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, role, ok := s.requireRoomMemberOrOwner(w, r, hub)
	if !ok {
		return
	}

	sourceID := strings.TrimSpace(r.PathValue("source_id"))
	src, err := s.db.GetSource(roomID, sourceID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErrorJSON(w, r, http.StatusNotFound, "source not found")
			return
		}
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	if !canManageSource(role, user, *src) {
		writeErrorJSON(w, r, http.StatusForbidden, "only the host or uploader may delete this source")
		return
	}

	if err := s.db.DeleteSource(roomID, sourceID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErrorJSON(w, r, http.StatusNotFound, "source not found")
			return
		}
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	s.forgetSource(src)
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleGetSource(w http.ResponseWriter, r *http.Request) {
	roomID, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	isAgent, isHost, user, authOK := s.resolveAgentOrMember(w, r, roomID, hub)
	if !authOK {
		return
	}
	sourceID := strings.TrimSpace(r.PathValue("source_id"))
	src, err := s.db.GetSource(roomID, sourceID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErrorJSON(w, r, http.StatusNotFound, "source not found")
			return
		}
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	isUploader := user != nil && src.UploadedBy != nil && *src.UploadedBy == user.ID
	// owner_only_downloads: the room's agent (bearer) keeps reading sources, and so does the
	// person who uploaded the file; every other human except the owner is refused.
	if !isAgent && !isHost && !isUploader && hub.RoomMetaSnapshot().OwnerOnlyDownloads {
		writeErrorJSON(w, r, http.StatusForbidden, "the room owner has disabled source downloads")
		return
	}

	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format != "raw" {
		// Every source is served as its canonical Markdown: ?format=text (framed as untrusted
		// room data) and the bare download alike, since originals are deleted once converted.
		if format == "text" {
			if !src.Approved && !isHost {
				writeErrorJSON(w, r, http.StatusForbidden, "source is pending host approval")
				return
			}
		} else if isAgent && !src.Approved {
			writeErrorJSON(w, r, http.StatusForbidden, "source is pending host approval")
			return
		} else if !isAgent && !src.Approved && !isHost && !isUploader {
			writeErrorJSON(w, r, http.StatusForbidden, "source is pending host approval")
			return
		}
		md, err := s.db.GetSourceMarkdown(roomID, sourceID)
		if err != nil {
			writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		if md == "" {
			if st, _ := s.db.GetSourceIndexState(sourceID); st.Status == db.SourceIndexConverting {
				writeErrorJSON(w, r, http.StatusConflict, "source is still being converted to Markdown; retry shortly")
				return
			}
			// Sources from before canonical Markdown (or an unread image): rebuild from chunks,
			// or hand over the stored original for the bare download as before.
			if format != "text" && src.StoragePath != "" {
				s.serveOriginal(w, r, src)
				return
			}
			chunkRows, err := s.db.GetSourceChunks(sourceID)
			if err != nil {
				writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
				return
			}
			libChunks := make([]library.Chunk, 0, len(chunkRows))
			for _, c := range chunkRows {
				libChunks = append(libChunks, library.Chunk{
					SkillKey: c.SkillKey,
					PageRef:  c.PageRef,
					Heading:  c.Heading,
					Content:  c.Content,
				})
			}
			md = library.FormatExtractedMarkdown(src.Filename, src.Tag, libChunks)
		}
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if format == "text" || isAgent {
			md = agent.WrapUntrusted("source:"+src.ID, md)
		}
		if format != "text" {
			w.Header().Set("Content-Disposition", contentDisposition(sourceMarkdownName(src.Filename)))
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, md)
		return
	}

	if isAgent && !src.Approved {
		writeErrorJSON(w, r, http.StatusForbidden, "source is pending host approval")
		return
	}
	if !isAgent && !src.Approved && !isHost && !isUploader {
		writeErrorJSON(w, r, http.StatusForbidden, "source is pending host approval")
		return
	}
	if src.StoragePath == "" {
		writeErrorJSON(w, r, http.StatusNotFound, "original deleted after conversion to Markdown; fetch the Markdown instead")
		return
	}
	s.serveOriginal(w, r, src)
}

// serveOriginal streams a source's stored original file (only sources that still have one).
func (s *Server) serveOriginal(w http.ResponseWriter, r *http.Request, src *db.SourceRow) {
	raw, err := s.libStore.ReadFile(src.StoragePath)
	if err != nil {
		writeErrorJSON(w, r, http.StatusNotFound, "stored source file unavailable")
		return
	}
	safeName := library.SanitizeFilename(src.Filename)
	if safeName == "" {
		safeName = "source.bin"
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, safeName))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

// notifyAndIndexApprovedSource queues source_added for an external coding agent and,
// in api/hybrid mode, runs built-in skill indexing. This goroutine is the only
// built-in indexing trigger: the engine worker never consumes source_added.
func (s *Server) notifyAndIndexApprovedSource(hub *room.Hub, roomID, brainMode string, src db.SourceRow) {
	if st, err := s.db.GetSourceIndexState(src.ID); err == nil && st.Status == db.SourceIndexConverting {
		// Announced and indexed by afterConversion once the Markdown exists. Page images can take
		// hours, so a PDF's text layer already gives the room its topics.
		if chunks, _ := s.db.GetSourceChunks(src.ID); len(chunks) > 0 && s.hasFallbackLLM() && (brainMode == "api" || brainMode == "hybrid") {
			ctx := context.Background()
			if src.UploadedBy != nil {
				ctx = usage.With(ctx, usage.Tag{UserID: *src.UploadedBy})
			}
			go func() {
				if err := s.opts.LLM.IndexSource(ctx, roomID, src.ID); err != nil {
					log.Printf("lockin: early skill indexing of %s in room %s stopped: %v", src.ID, roomID, err)
				}
			}()
		}
		return
	}
	hub.NotifySourceAdded(src)
	s.startSourceIndexing(roomID, brainMode, src.ID, src.Filename, s.sourceIsPlaceholderOnly(src.ID))
}

// sourceIsPlaceholderOnly reports whether every stored chunk is an unread-image placeholder.
func (s *Server) sourceIsPlaceholderOnly(sourceID string) bool {
	chunks, err := s.db.GetSourceChunks(sourceID)
	if err != nil || len(chunks) == 0 {
		return false
	}
	for _, c := range chunks {
		if !library.IsPlaceholderText(c.Content) {
			return false
		}
	}
	return true
}

// startSourceIndexing records a source's processing status and, in api/hybrid rooms with a
// built-in AI, queues skill indexing (the engine runs one source at a time). Sources whose text is
// only an unread-image placeholder are marked unread instead of being indexed.
func (s *Server) startSourceIndexing(roomID, brainMode, sourceID, filename string, placeholderOnly bool) {
	if placeholderOnly {
		_ = s.db.SetSourceIndexStatus(sourceID, db.SourceIndexUnread, "")
		return
	}
	if !s.hasFallbackLLM() || (brainMode != "api" && brainMode != "hybrid") {
		// Agent rooms: the text is extracted and searchable; the agent reads it on its own.
		_ = s.db.SetSourceIndexStatus(sourceID, db.SourceIndexReady, "")
		return
	}
	_ = s.db.SetSourceIndexStatus(sourceID, db.SourceIndexProcessing, "")
	uploader := ""
	if src, err := s.db.GetSource(roomID, sourceID); err == nil && src.UploadedBy != nil {
		uploader = *src.UploadedBy
	}
	go func() {
		ctx := usage.With(context.Background(), usage.Tag{UserID: uploader})
		if err := s.opts.LLM.IndexSource(ctx, roomID, sourceID); err != nil {
			log.Printf("lockin: skill indexing for source %s (%s) in room %s failed: %v", sourceID, filename, roomID, err)
			_ = s.db.SetSourceIndexStatus(sourceID, db.SourceIndexFailed, "skill indexing failed; see the server log")
			return
		}
		_ = s.db.SetSourceIndexStatus(sourceID, db.SourceIndexReady, "")
	}()
}

// ResumeSourceIndexing settles sources left without a final status: indexing interrupted by a
// restart is re-queued, and sources uploaded before statuses existed get one.
func (s *Server) ResumeSourceIndexing() {
	// Vision work first: interrupted conversions restart and unread images are backfilled.
	s.resumeConversions()
	cands, err := s.db.ListSourceIndexCandidates(library.ImagePlaceholderPrefix)
	if err != nil {
		log.Printf("lockin: resume source indexing: %v", err)
		return
	}
	for _, c := range cands {
		placeholderOnly := c.Chunks > 0 && c.Placeholders == c.Chunks
		if c.Status == "" && !placeholderOnly && c.Untagged == 0 {
			_ = s.db.SetSourceIndexStatus(c.SourceID, db.SourceIndexReady, "")
			continue
		}
		s.startSourceIndexing(c.RoomID, c.BrainMode, c.SourceID, c.SourceID, placeholderOnly)
	}
}

func toSourceDTO(src db.SourceRow, chunkCount int) sourceDTO {
	return sourceDTO{
		ID:             src.ID,
		RoomID:         src.RoomID,
		Filename:       src.Filename,
		Tag:            src.Tag,
		SHA256:         src.SHA256,
		ByteSize:       src.ByteSize,
		Enabled:        src.Enabled,
		Approved:       src.Approved,
		UploadedBy:     src.UploadedBy,
		UploadedByName: src.UploadedByName,
		CreatedAt:      src.CreatedAt,
		ChunkCount:     chunkCount,
	}
}

// withIndexState fills a DTO's processing status from the room's status map.
func withIndexState(dto sourceDTO, states map[string]db.SourceIndexState) sourceDTO {
	if st, ok := states[dto.ID]; ok {
		dto.IndexStatus, dto.IndexError = st.Status, st.Error
		dto.ProgressDone, dto.ProgressTotal = st.ProgressDone, st.ProgressTotal
		dto.ConversionFlag = st.Flag
	}
	return dto
}

func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	roomID, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	_, _, user, authOK := s.resolveAgentOrMember(w, r, roomID, hub)
	if !authOK {
		return
	}

	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "" {
		format = "misses-md"
	}
	if format != "misses-md" && format != "misses-tex" && format != "pack-json" {
		writeErrorJSON(w, r, http.StatusBadRequest, "format must be misses-md, misses-tex, or pack-json")
		return
	}

	scope := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("scope")))
	if scope == "" {
		if format == "pack-json" {
			scope = "all"
		} else {
			scope = "misses"
		}
	}
	if scope != "misses" && scope != "all" {
		writeErrorJSON(w, r, http.StatusBadRequest, "scope must be misses or all")
		return
	}

	userID := ""
	if user != nil {
		userID = user.ID
	}
	qRows, err := s.db.ListRoomQuestionsForExport(roomID, scope == "misses", userID)
	if err != nil {
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	exportQs := make([]export.ExportQuestion, 0, len(qRows))
	for _, qRow := range qRows {
		var pay question.QuestionPayload
		_ = json.Unmarshal([]byte(qRow.PayloadJSON), &pay)

		seq := 0
		if qRow.SeqNum != nil {
			seq = int(*qRow.SeqNum)
		}

		clarifyRows, _ := s.db.ListClarifyMessages(qRow.ID)
		clarify := make([]export.ClarifyEntry, 0, len(clarifyRows))
		for _, c := range clarifyRows {
			clarify = append(clarify, export.ClarifyEntry{
				SenderType: c.SenderType,
				SenderName: c.SenderName,
				Content:    c.Content,
			})
		}

		var userScore *float64
		if userID != "" {
			if subs, sErr := s.db.ListSubmissionsForQuestion(qRow.ID); sErr == nil {
				for _, sub := range subs {
					if sub.UserID == userID && sub.Score != nil {
						sc := *sub.Score
						userScore = &sc
						break
					}
				}
			}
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
			UserScore:    userScore,
			Clarify:      clarify,
		})
	}

	roomTitle := hub.RoomMetaSnapshot().Title
	switch format {
	case "misses-md":
		md := export.ExportMissesMarkdown(roomTitle, exportQs)
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="lockin-misses.md"`)
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, md)
	case "misses-tex":
		tex := export.ExportMissesLaTeX(roomTitle, exportQs)
		w.Header().Set("Content-Type", "application/x-tex; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="lockin-cheatsheet.tex"`)
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, tex)
	case "pack-json":
		raw, err := export.ExportPackJSON(roomTitle, exportQs)
		if err != nil {
			writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="lockin-pack.lockin.json"`)
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
	}
}

func (s *Server) handleImportPack(w http.ResponseWriter, r *http.Request) {
	_, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	_, role, ok := s.requireRoomMemberOrOwner(w, r, hub)
	if !ok {
		return
	}
	if role != "host" {
		writeErrorJSON(w, r, http.StatusForbidden, "only the room host can import replay packs")
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxImportBytes+1))
	if err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, "failed reading replay pack body")
		return
	}
	if len(body) > maxImportBytes {
		writeErrorJSON(w, r, http.StatusRequestEntityTooLarge, "replay pack exceeds 2 MiB limit")
		return
	}
	if !utf8.Valid(body) {
		writeErrorJSON(w, r, http.StatusBadRequest, "invalid UTF-8 JSON body")
		return
	}

	pack, err := export.ParsePackJSON(body)
	if err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
		return
	}

	imported, errs, err := hub.ImportPack(pack.Questions)
	if err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	if errs == nil {
		errs = []string{}
	}
	writeJSON(w, r, http.StatusOK, map[string]any{
		"imported": imported,
		"errors":   errs,
	})
}

func (s *Server) handleAgentState(w http.ResponseWriter, r *http.Request, _ string, hub *room.Hub) {
	writeJSON(w, r, http.StatusOK, hub.GetAgentState())
}

func (s *Server) handleAgentWait(w http.ResponseWriter, r *http.Request, _ string, hub *room.Hub) {
	timeoutSec := 55
	if raw := r.URL.Query().Get("timeout"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			// Cap below the ~100s origin timeout of common reverse proxies (Cloudflare returns 524).
			timeoutSec = min(parsed, maxAgentWaitSec)
		}
	}
	res, err := hub.Wait(r.Context(), time.Duration(timeoutSec)*time.Second)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return
		}
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if r.Context().Err() != nil {
		hub.RequeueUndelivered(res)
		return
	}
	writeJSON(w, r, http.StatusOK, res)
	// Flush to surface a dropped long-poll so a dequeued source_added is not lost.
	if err := http.NewResponseController(w).Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		hub.RequeueUndelivered(res)
	}
}

func (s *Server) handleAgentPush(w http.ResponseWriter, r *http.Request, _ string, hub *room.Hub) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxPushBodyBytes+1))
	if err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, "failed reading body")
		return
	}
	if len(body) > maxPushBodyBytes {
		writeErrorJSON(w, r, http.StatusRequestEntityTooLarge, "question payload exceeds 1 MiB")
		return
	}
	if !utf8.Valid(body) {
		writeErrorJSON(w, r, http.StatusBadRequest, "invalid UTF-8 JSON body")
		return
	}

	res, err := hub.PushQuestion(body)
	if err != nil {
		var rej *room.ValidationRejectedError
		if errors.As(err, &rej) {
			writeJSON(w, r, http.StatusUnprocessableEntity, map[string]any{
				"error":   rej.Error(),
				"details": rej.Errors,
			})
			return
		}
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusCreated, res)
}

func (s *Server) handleAgentReply(w http.ResponseWriter, r *http.Request, _ string, hub *room.Hub) {
	var req struct {
		QuestionID int64  `json:"question_id"`
		Content    string `json:"content"`
		SenderName string `json:"sender_name"`
	}
	if err := decodeJSONBody(r, &req, maxAPIBodyBytes); err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
		return
	}
	hub.AgentSeen()
	msg, err := hub.PostAgentReply(req.QuestionID, req.SenderName, req.Content)
	if err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusCreated, msg)
}

func (s *Server) handleAgentGrade(w http.ResponseWriter, r *http.Request, _ string, hub *room.Hub) {
	var req struct {
		QuestionID int64                       `json:"question_id"`
		Grades     []room.GradeSubmissionInput `json:"grades"`
	}
	if err := decodeJSONBody(r, &req, maxAPIBodyBytes); err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
		return
	}
	hub.AgentSeen()
	if err := hub.SubmitGrades(req.QuestionID, req.Grades); err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

// handleAgentProfile returns the learner profile (targeting reason, error log, active
// misconceptions; learner text wrapped as untrusted) for the room's next question, or for
// ?user_id= / ?skill_key= when the agent wants to drill someone specific.
func (s *Server) handleAgentProfile(w http.ResponseWriter, r *http.Request, _ string, hub *room.Hub) {
	prof, err := hub.ProfileFor(r.URL.Query().Get("user_id"), r.URL.Query().Get("skill_key"))
	if err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, prof)
}

// handleAgentMisconception records an agent-written diagnosis for one learner.
func (s *Server) handleAgentMisconception(w http.ResponseWriter, r *http.Request, _ string, hub *room.Hub) {
	var req room.MisconceptionInput
	if err := decodeJSONBody(r, &req, maxAPIBodyBytes); err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
		return
	}
	res, row, err := hub.AddMisconception(req)
	if err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	status := http.StatusCreated
	if res != db.NoteAdded {
		status = http.StatusOK // refreshed, dismissed by the learner, or not a diagnosis
	}
	writeJSON(w, r, status, map[string]any{"result": res, "note": row})
}

func (s *Server) handleAgentRegrade(w http.ResponseWriter, r *http.Request, _ string, hub *room.Hub) {
	var req struct {
		QuestionID int64           `json:"question_id"`
		Question   json.RawMessage `json:"question"`
		Reason     string          `json:"reason"`
		ApprovedBy string          `json:"approved_by"`
	}
	if err := decodeJSONBody(r, &req, maxPushBodyBytes); err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if len(bytes.TrimSpace(req.Question)) == 0 {
		writeErrorJSON(w, r, http.StatusBadRequest, "question payload is required")
		return
	}
	rev, err := hub.RegradeQuestion(req.QuestionID, req.Question, req.Reason, req.ApprovedBy)
	if err != nil {
		var rej *room.ValidationRejectedError
		if errors.As(err, &rej) {
			writeJSON(w, r, http.StatusUnprocessableEntity, map[string]any{
				"error":   rej.Error(),
				"details": rej.Errors,
			})
			return
		}
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, rev)
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	reqPath := path.Clean("/" + strings.TrimPrefix(r.URL.Path, "/"))
	if reqPath == "/" || reqPath == "/index.html" {
		reqPath = "/index.html"
	}

	// --ui-dir layers over the embedded assets: a file on disk wins, anything
	// missing falls back to the embedded copy.
	if s.opts.UIDir != "" {
		if raw, ok := s.readDiskUI(reqPath); ok {
			writeLiveStatic(w, r, reqPath, raw)
			return
		}
	}

	asset, ok := s.assets[reqPath]
	if !ok {
		// An ejected index.html references the unminified sources (app.js,
		// style.css, tokens.css), which dist/ does not carry.
		if s.opts.UIDir != "" {
			if raw, err := fs.ReadFile(ui.SourceFS, strings.TrimPrefix(reqPath, "/")); err == nil {
				writeLiveStatic(w, r, reqPath, raw)
				return
			}
		}
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", asset.contentType)
	w.Header().Set("ETag", asset.etag)
	if asset.immutable {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}

	if match := r.Header.Get("If-None-Match"); match != "" && strings.Contains(match, asset.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	if asset.compressible && len(asset.gz) > 0 {
		w.Header().Add("Vary", "Accept-Encoding")
		if acceptsGzip(r) {
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(asset.gz)
			return
		}
	}

	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(asset.raw)
}

// readDiskUI reads reqPath from UIDir. os.Root confines the lookup to UIDir,
// so neither ".." nor a symlink can escape it. Directories and missing files
// report false so the caller falls back to the embedded assets.
func (s *Server) readDiskUI(reqPath string) ([]byte, bool) {
	rel := strings.TrimPrefix(reqPath, "/")
	if !filepath.IsLocal(filepath.FromSlash(rel)) {
		return nil, false
	}
	root, err := os.OpenRoot(s.opts.UIDir)
	if err != nil {
		return nil, false
	}
	defer root.Close()
	f, err := root.Open(filepath.FromSlash(rel))
	if err != nil {
		return nil, false
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, false
	}
	return raw, true
}

// writeLiveStatic serves an uncached (disk or source) UI file.
func writeLiveStatic(w http.ResponseWriter, r *http.Request, reqPath string, raw []byte) {
	ct := detectContentType(reqPath)
	w.Header().Set("Content-Type", ct)
	if strings.HasPrefix(reqPath, "/vendor/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}

	if isCompressibleExt(path.Ext(reqPath)) {
		w.Header().Add("Vary", "Accept-Encoding")
		if acceptsGzip(r) {
			if gz, ok := gzipCompress(raw); ok && len(gz) < len(raw) {
				w.Header().Set("Content-Encoding", "gzip")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(gz)
				return
			}
		}
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func writeRoomErrJSON(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, room.ErrRateLimited):
		writeErrorJSON(w, r, http.StatusTooManyRequests, err.Error())
	case errors.Is(err, room.ErrInvalidState), errors.Is(err, room.ErrRoomFull), errors.Is(err, room.ErrNameTaken):
		writeErrorJSON(w, r, http.StatusConflict, err.Error())
	case errors.Is(err, room.ErrNoSpacedRep), errors.Is(err, room.ErrNotFound):
		writeErrorJSON(w, r, http.StatusNotFound, err.Error())
	case errors.Is(err, room.ErrBadInput):
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
	default:
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
	}
}

// writeBusy answers 503 with Retry-After when the Argon2 limiter is saturated.
func writeBusy(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Retry-After", "1")
	writeErrorJSON(w, r, http.StatusServiceUnavailable, auth.ErrBusy.Error())
}

// internalPrefixRE matches the "room: "/"auth: " sentinel prefixes of internal errors.
var internalPrefixRE = regexp.MustCompile(`(^|: )(room|auth): `)

// userMessage turns an internal error string into a message fit for end users: no sentinel
// prefixes, no generic sentinel text ahead of a specific detail, and no JSON field names.
func userMessage(msg string) string {
	msg = internalPrefixRE.ReplaceAllString(msg, "$1")
	for _, generic := range []string{"invalid request payload: ", "username or password validation failed: "} {
		msg = strings.TrimPrefix(msg, generic)
	}
	return strings.ReplaceAll(msg, "display_name", "display name")
}

func writeErrorJSON(w http.ResponseWriter, r *http.Request, status int, msg string) {
	writeJSON(w, r, status, map[string]string{"error": userMessage(msg)})
}

func writeJSON(w http.ResponseWriter, r *http.Request, status int, payload any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, `{"error":"json encode failed"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Add("Vary", "Accept-Encoding")
	if len(raw) >= 256 && acceptsGzip(r) {
		if gz, ok := gzipCompress(raw); ok && len(gz) < len(raw) {
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(status)
			_, _ = w.Write(gz)
			return
		}
	}
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func decodeJSONBody(r *http.Request, dst any, maxBytes int64) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return errors.New("failed reading request body")
	}
	if int64(len(body)) > maxBytes {
		return errors.New("request body too large")
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return errors.New("empty request body")
	}
	if !utf8.Valid(body) {
		return errors.New("request body is not valid UTF-8")
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	return nil
}

func acceptsGzip(r *http.Request) bool {
	if r == nil {
		return false
	}
	ae := strings.ToLower(r.Header.Get("Accept-Encoding"))
	return strings.Contains(ae, "gzip")
}

var gzipWriterPool = sync.Pool{
	New: func() any {
		return gzip.NewWriter(io.Discard)
	},
}

func gzipCompress(raw []byte) ([]byte, bool) {
	var buf bytes.Buffer
	gw := gzipWriterPool.Get().(*gzip.Writer)
	gw.Reset(&buf)
	_, wErr := gw.Write(raw)
	cErr := gw.Close()
	gw.Reset(io.Discard)
	gzipWriterPool.Put(gw)
	if wErr != nil || cErr != nil {
		return nil, false
	}
	return buf.Bytes(), true
}

func isCompressibleExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".html", ".htm", ".js", ".mjs", ".css", ".svg", ".json", ".md", ".txt":
		return true
	default:
		return false
	}
}

func detectContentType(p string) string {
	ext := strings.ToLower(path.Ext(p))
	switch ext {
	case ".html":
		return "text/html; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".woff2":
		return "font/woff2"
	case ".svg":
		return "image/svg+xml"
	case ".json":
		return "application/json; charset=utf-8"
	default:
		if mt := mime.TypeByExtension(ext); mt != "" {
			return mt
		}
		return "application/octet-stream"
	}
}

func requestBaseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	host := r.Host
	if host == "" {
		host = "localhost:8080"
	}
	return scheme + "://" + host
}

// remoteIP returns the TCP peer IP, ignoring forwarding headers.
func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return strings.TrimSpace(host)
}

// clientIP is the identity used for per-IP rate limits only. When the TCP peer is
// loopback (a local reverse proxy such as nginx or Tailscale Funnel) and proxy trust is
// on, it is the rightmost X-Forwarded-For entry, i.e. the address the proxy appended;
// earlier entries are client-supplied. It falls back to the peer IP when the header is
// absent or unparseable. It must never feed an authorization decision: forwarded
// headers never grant host/local-operator trust (see isTrustedLocalOperator).
func (s *Server) clientIP(r *http.Request) string {
	peer := remoteIP(r)
	if s.opts.NoTrustProxy || !(isLoopbackRemote(r.RemoteAddr) || s.isTrustedProxyPeer(peer)) {
		return peer
	}
	vals := r.Header.Values("X-Forwarded-For")
	if len(vals) == 0 {
		return peer
	}
	parts := strings.Split(vals[len(vals)-1], ",")
	entry := strings.TrimSpace(parts[len(parts)-1])
	if host, _, err := net.SplitHostPort(entry); err == nil {
		entry = host
	}
	entry = strings.Trim(entry, "[]")
	if ip := net.ParseIP(entry); ip != nil {
		return ip.String()
	}
	return peer
}

func (s *Server) isTrustedProxyPeer(peer string) bool {
	addr, err := netip.ParseAddr(peer)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, p := range s.opts.TrustedProxies {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func isLoopbackRemote(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(strings.TrimSpace(host))
	return ip != nil && ip.IsLoopback()
}

func validateRoomTitle(raw string) (string, error) {
	clean := strings.TrimSpace(raw)
	if clean == "" || utf8.RuneCountInString(clean) > 80 {
		return "", errors.New("room title must be 1 to 80 characters")
	}
	for _, r := range clean {
		if unicode.IsControl(r) || r == '<' || r == '>' {
			return "", errors.New("room title contains disallowed characters")
		}
	}
	return clean, nil
}

func isValidBrainMode(mode string) bool {
	return mode == "agent" || mode == "api" || mode == "hybrid"
}

func isValidTargetPolicy(policy string) bool {
	return policy == "shared_then_rotate" || policy == "weakest_active" || policy == "rotating_focus" || policy == "group_average"
}

func generateRoomSlug(title string) (string, error) {
	var b strings.Builder
	prevDash := true
	for _, r := range strings.ToLower(strings.TrimSpace(title)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() < 32 {
			b.WriteByte('-')
			prevDash = true
		}
		if b.Len() >= 32 {
			break
		}
	}
	base := strings.Trim(b.String(), "-")
	if base == "" {
		base = "room"
	}

	// 64 random bits: room links double as capabilities for allow_guests rooms.
	rnd := make([]byte, 8)
	if _, err := rand.Read(rnd); err != nil {
		return "", fmt.Errorf("generate room slug: %w", err)
	}
	return base + "-" + hex.EncodeToString(rnd), nil
}

func generateSourceID() (string, error) {
	rnd := make([]byte, 12)
	if _, err := rand.Read(rnd); err != nil {
		return "", fmt.Errorf("generate source id: %w", err)
	}
	return "src_" + hex.EncodeToString(rnd), nil
}
