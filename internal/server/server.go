// Package server wires the HTTP/SSE router, security headers, static UI caching
// & gzip compaction, device-cookie authentication, and Coding-Agent Bridge endpoints.
package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/amuhak/grind/internal/agent"
	"github.com/amuhak/grind/internal/auth"
	"github.com/amuhak/grind/internal/db"
	"github.com/amuhak/grind/internal/room"
	"github.com/amuhak/grind/ui"
)

const (
	deviceSessionTTL = 30 * 24 * time.Hour
	maxPushBodyBytes = 1 << 20 // 1 MiB
	maxAPIBodyBytes  = 256 << 10
	sseKeepalive     = 15 * time.Second
)

// Options configures the HTTP Server.
type Options struct {
	RoomID       string
	UIDir        string
	RawRoomToken string
	TokenHash    string
	TrustNames   bool
	SSEKeepalive time.Duration
}

type cachedAsset struct {
	raw          []byte
	gz           []byte // non-nil only when gzip is smaller & asset is compressible
	etag         string
	contentType  string
	immutable    bool
	compressible bool
}

// Server serves the Grind web app, SSE event streams, player REST API, and agent bridge.
type Server struct {
	db           *db.DB
	auth         *auth.Manager
	hub          *room.Hub
	opts         Options
	mux          *http.ServeMux
	assets       map[string]cachedAsset
	sseKeepalive time.Duration
}

// New builds and routes a complete Server backed by database, auth Manager, and Hub.
func New(database *db.DB, authMgr *auth.Manager, hub *room.Hub, opts Options) (*Server, error) {
	if database == nil || authMgr == nil || hub == nil {
		return nil, errors.New("server.New: db, auth, and hub are required")
	}
	if opts.RoomID == "" {
		opts.RoomID = "default"
	}
	if opts.SSEKeepalive <= 0 {
		opts.SSEKeepalive = sseKeepalive
	}

	s := &Server{
		db:           database,
		auth:         authMgr,
		hub:          hub,
		opts:         opts,
		mux:          http.NewServeMux(),
		assets:       make(map[string]cachedAsset),
		sseKeepalive: opts.SSEKeepalive,
	}

	if opts.UIDir == "" {
		if err := s.preloadEmbeddedUI(); err != nil {
			return nil, fmt.Errorf("server.New: preload embedded ui: %w", err)
		}
	}

	s.registerRoutes()
	return s, nil
}

// Handler returns the root HTTP handler wrapped with strict security headers.
func (s *Server) Handler() http.Handler {
	return s.securityHeadersMiddleware(s.mux)
}

func (s *Server) securityHeadersMiddleware(next http.Handler) http.Handler {
	const csp = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; font-src 'self' data:; img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'"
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
	// Documentation for coding agents
	s.mux.HandleFunc("GET /agent.md", s.handleAgentMD)

	// Player API
	s.mux.HandleFunc("GET /api/r/{id}/meta", s.handleMeta)
	s.mux.HandleFunc("GET /api/r/{id}/snapshot", s.handleSnapshot)
	s.mux.HandleFunc("POST /api/r/{id}/join", s.handleJoin)
	s.mux.HandleFunc("POST /api/r/{id}/pair/create", s.handlePairCreate)
	s.mux.HandleFunc("POST /api/r/{id}/pair/claim", s.handlePairClaim)
	s.mux.HandleFunc("GET /api/r/{id}/events", s.handleSSE)
	s.mux.HandleFunc("POST /api/r/{id}/presence", s.handlePresence)
	s.mux.HandleFunc("POST /api/r/{id}/draft", s.handleDraft)
	s.mux.HandleFunc("POST /api/r/{id}/lockin", s.handleLockIn)
	s.mux.HandleFunc("POST /api/r/{id}/submit", s.handleSubmitOrReveal)
	s.mux.HandleFunc("POST /api/r/{id}/reveal", s.handleSubmitOrReveal)
	s.mux.HandleFunc("POST /api/r/{id}/skip", s.handleSkip)
	s.mux.HandleFunc("POST /api/r/{id}/vote-next", s.handleVoteNext)
	s.mux.HandleFunc("POST /api/r/{id}/force-next", s.handleForceNext)
	s.mux.HandleFunc("POST /api/r/{id}/next", s.handleNext)
	s.mux.HandleFunc("POST /api/r/{id}/clarify", s.handleClarify)
	s.mux.HandleFunc("POST /api/r/{id}/directives", s.handleAddDirective)
	s.mux.HandleFunc("DELETE /api/r/{id}/directives/{dir_id}", s.handleDeleteDirective)
	s.mux.HandleFunc("GET /api/r/{id}/history", s.handleHistoryList)
	s.mux.HandleFunc("GET /api/r/{id}/history/{q_id}", s.handleHistoryDetail)

	// Agent Bridge API (Bearer token protected)
	s.mux.HandleFunc("GET /api/r/{id}/state", s.requireAgentBearer(s.handleAgentState))
	s.mux.HandleFunc("GET /api/r/{id}/wait", s.requireAgentBearer(s.handleAgentWait))
	s.mux.HandleFunc("POST /api/r/{id}/push", s.requireAgentBearer(s.handleAgentPush))
	s.mux.HandleFunc("POST /api/r/{id}/reply", s.requireAgentBearer(s.handleAgentReply))

	// Static UI (must come last)
	s.mux.HandleFunc("GET /", s.handleStatic)
}

func (s *Server) validateRoomID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if id == "" {
		id = s.opts.RoomID
	}
	if id != s.opts.RoomID {
		writeErrorJSON(w, r, http.StatusNotFound, "unknown room id")
		return "", false
	}
	return id, true
}

func (s *Server) requireAgentBearer(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.validateRoomID(w, r); !ok {
			return
		}
		if s.opts.TokenHash == "" || !auth.VerifyBearer(r, s.opts.TokenHash) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="grind-agent"`)
			writeErrorJSON(w, r, http.StatusUnauthorized, "invalid or missing room agent bearer token")
			return
		}
		next(w, r)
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

func (s *Server) handleAgentMD(w http.ResponseWriter, r *http.Request) {
	baseURL := requestBaseURL(r)
	md := agent.RenderAgentMD(baseURL, s.opts.RoomID)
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

func (s *Server) handleMeta(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.validateRoomID(w, r); !ok {
		return
	}
	var uid string
	if user, _, err := s.auth.AuthenticateRequest(r); err == nil && user != nil {
		uid = user.ID
	}
	snap := s.hub.Snapshot(uid)
	baseURL := requestBaseURL(r)

	isHost := isLoopbackRemote(r.RemoteAddr)
	if snap.Me != nil && snap.Me.Role == "host" {
		isHost = true
	}

	tokForPrompt := ""
	if isHost {
		tokForPrompt = s.opts.RawRoomToken
	}

	resp := map[string]any{
		"room_id":               s.opts.RoomID,
		"title":                 snap.Title,
		"brain_mode":            snap.BrainMode,
		"trust_names":           s.opts.TrustNames,
		"me":                    snap.Me,
		"is_host":               isHost,
		"agent_md_url":          baseURL + "/agent.md",
		"room_url":              baseURL + "/api/r/" + s.opts.RoomID,
		"agent_prompt_template": agent.BuildAgentPrompt(baseURL, s.opts.RoomID, tokForPrompt),
		"room_state":            snap,
	}
	if isHost && s.opts.RawRoomToken != "" {
		resp["agent_token"] = s.opts.RawRoomToken
	}
	writeJSON(w, r, http.StatusOK, resp)
}

func (s *Server) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.validateRoomID(w, r); !ok {
		return
	}
	var uid string
	if user, _, err := s.auth.AuthenticateRequest(r); err == nil && user != nil {
		uid = user.ID
	}
	writeJSON(w, r, http.StatusOK, s.hub.Snapshot(uid))
}

func (s *Server) handleJoin(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.validateRoomID(w, r); !ok {
		return
	}
	var req struct {
		DisplayName string `json:"display_name"`
	}
	if err := decodeJSONBody(r, &req, maxAPIBodyBytes); err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
		return
	}

	userView, err := s.hub.Join(req.DisplayName)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, room.ErrBadInput) {
			status = http.StatusBadRequest
		}
		writeErrorJSON(w, r, status, err.Error())
		return
	}

	if err := s.auth.IssueDeviceCookie(w, r, userView.ID, deviceSessionTTL); err != nil {
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, r, http.StatusOK, map[string]any{
		"me":         userView,
		"room_state": s.hub.Snapshot(userView.ID),
	})
}

func (s *Server) handlePairCreate(w http.ResponseWriter, r *http.Request) {
	roomID, ok := s.validateRoomID(w, r)
	if !ok {
		return
	}
	user, _, ok := s.requireUser(w, r)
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
	roomID, ok := s.validateRoomID(w, r)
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

	targetUID, err := s.auth.ClaimPairCode(roomID, req.Code)
	if err != nil {
		writeErrorJSON(w, r, http.StatusGone, "invalid, already used, or expired pair code")
		return
	}

	targetUser, err := s.db.GetUser(targetUID)
	if err != nil {
		writeErrorJSON(w, r, http.StatusNotFound, "paired user no longer exists")
		return
	}

	// Rebind existing cookie session if present, otherwise issue a fresh cookie for targetUID.
	if _, tokHash, err := s.auth.AuthenticateRequest(r); err == nil && tokHash != "" {
		if err := s.db.RebindSessionUser(tokHash, targetUID); err != nil {
			if err := s.auth.IssueDeviceCookie(w, r, targetUID, deviceSessionTTL); err != nil {
				writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
				return
			}
		}
	} else {
		if err := s.auth.IssueDeviceCookie(w, r, targetUID, deviceSessionTTL); err != nil {
			writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
			return
		}
	}

	s.hub.RefreshMember(targetUser)
	snap := s.hub.Snapshot(targetUID)
	writeJSON(w, r, http.StatusOK, map[string]any{
		"me":         snap.Me,
		"room_state": snap,
	})
}

func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.validateRoomID(w, r); !ok {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	var uid string
	if user, _, err := s.auth.AuthenticateRequest(r); err == nil && user != nil {
		uid = user.ID
	}

	// Crucial headers for reverse-proxy compatibility (nginx, Tailscale Funnel, cloudflared).
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	client, initial := s.hub.SubscribeSSE(uid)
	defer s.hub.UnsubscribeSSE(client)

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
	if _, ok := s.validateRoomID(w, r); !ok {
		return
	}
	user, _, ok := s.requireUser(w, r)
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
	s.hub.SetPresence(user.ID, req.Focused)
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDraft(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.validateRoomID(w, r); !ok {
		return
	}
	user, _, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	var in room.AnswerInput
	if err := decodeJSONBody(r, &in, maxAPIBodyBytes); err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.hub.SaveDraft(user.ID, in); err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleLockIn(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.validateRoomID(w, r); !ok {
		return
	}
	user, _, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	var in room.AnswerInput
	if err := decodeJSONBody(r, &in, maxAPIBodyBytes); err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.hub.LockIn(user.ID, in); err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleSubmitOrReveal(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.validateRoomID(w, r); !ok {
		return
	}
	user, _, ok := s.requireUser(w, r)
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
		if json.Unmarshal(body, &in) == nil && (len(in.Selected) > 0 || len(in.Choices) > 0 || in.Choice != "" || in.Value != "" || in.Text != "") {
			_ = s.hub.SaveDraft(user.ID, in)
		}
	}
	if err := s.hub.SubmitAndReveal(user.ID); err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleSkip(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.validateRoomID(w, r); !ok {
		return
	}
	user, _, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	if err := s.hub.SubmitAndReveal(user.ID); err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleVoteNext(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.validateRoomID(w, r); !ok {
		return
	}
	user, _, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	if err := s.hub.VoteOrAdvance(user.ID, false, false); err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleForceNext(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.validateRoomID(w, r); !ok {
		return
	}
	user, _, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	if err := s.hub.VoteOrAdvance(user.ID, true, false); err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleNext(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.validateRoomID(w, r); !ok {
		return
	}
	user, _, ok := s.requireUser(w, r)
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
	if err := s.hub.VoteOrAdvance(user.ID, req.Force, req.SpacedRep); err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleClarify(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.validateRoomID(w, r); !ok {
		return
	}
	user, _, ok := s.requireUser(w, r)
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
	msg, err := s.hub.PostClarify(user.ID, req.QuestionID, req.Content, req.IsDispute)
	if err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusCreated, msg)
}

func (s *Server) handleAddDirective(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.validateRoomID(w, r); !ok {
		return
	}
	user, _, ok := s.requireUser(w, r)
	if !ok {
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
	row, err := s.hub.AddDirective(user.ID, req.Text, req.Remaining)
	if err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusCreated, row)
}

func (s *Server) handleDeleteDirective(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.validateRoomID(w, r); !ok {
		return
	}
	user, _, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	dirID, err := strconv.ParseInt(r.PathValue("dir_id"), 10, 64)
	if err != nil || dirID <= 0 {
		writeErrorJSON(w, r, http.StatusBadRequest, "invalid directive id")
		return
	}
	if err := s.hub.DeleteDirective(user.ID, dirID); err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleHistoryList(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.validateRoomID(w, r); !ok {
		return
	}
	var uid string
	if user, _, err := s.auth.AuthenticateRequest(r); err == nil && user != nil {
		uid = user.ID
	}
	items, err := s.hub.ListHistory(uid, 50)
	if err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleHistoryDetail(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.validateRoomID(w, r); !ok {
		return
	}
	qID, err := strconv.ParseInt(r.PathValue("q_id"), 10, 64)
	if err != nil || qID <= 0 {
		writeErrorJSON(w, r, http.StatusBadRequest, "invalid question id")
		return
	}
	var uid string
	if user, _, err := s.auth.AuthenticateRequest(r); err == nil && user != nil {
		uid = user.ID
	}
	detail, err := s.hub.GetHistoryDetail(uid, qID)
	if err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, detail)
}

func (s *Server) handleAgentState(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, r, http.StatusOK, s.hub.GetAgentState())
}

func (s *Server) handleAgentWait(w http.ResponseWriter, r *http.Request) {
	timeoutSec := 55
	if raw := r.URL.Query().Get("timeout"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			timeoutSec = parsed
		}
	}
	res, err := s.hub.Wait(r.Context(), time.Duration(timeoutSec)*time.Second)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return
		}
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, r, http.StatusOK, res)
}

func (s *Server) handleAgentPush(w http.ResponseWriter, r *http.Request) {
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

	res, err := s.hub.PushQuestion(body)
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

func (s *Server) handleAgentReply(w http.ResponseWriter, r *http.Request) {
	var req struct {
		QuestionID int64  `json:"question_id"`
		Content    string `json:"content"`
		SenderName string `json:"sender_name"`
	}
	if err := decodeJSONBody(r, &req, maxAPIBodyBytes); err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
		return
	}
	msg, err := s.hub.PostAgentReply(req.QuestionID, req.SenderName, req.Content)
	if err != nil {
		writeRoomErrJSON(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusCreated, msg)
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	reqPath := path.Clean("/" + strings.TrimPrefix(r.URL.Path, "/"))
	if reqPath == "/" || reqPath == "/index.html" {
		reqPath = "/index.html"
	}

	if s.opts.UIDir != "" {
		s.serveDiskStatic(w, r, reqPath)
		return
	}

	asset, ok := s.assets[reqPath]
	if !ok {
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

func (s *Server) serveDiskStatic(w http.ResponseWriter, r *http.Request, reqPath string) {
	rel := strings.TrimPrefix(reqPath, "/")
	full := filepath.Join(s.opts.UIDir, filepath.FromSlash(rel))
	// Prevent directory traversal outside UIDir.
	cleanBase, _ := filepath.Abs(s.opts.UIDir)
	cleanTarget, err := filepath.Abs(full)
	if err != nil || (!strings.HasPrefix(cleanTarget, cleanBase+string(filepath.Separator)) && cleanTarget != cleanBase) {
		http.NotFound(w, r)
		return
	}
	raw, err := os.ReadFile(cleanTarget)
	if err != nil {
		http.NotFound(w, r)
		return
	}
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
	case errors.Is(err, room.ErrInvalidState):
		writeErrorJSON(w, r, http.StatusConflict, err.Error())
	case errors.Is(err, room.ErrNoSpacedRep), errors.Is(err, room.ErrNotFound):
		writeErrorJSON(w, r, http.StatusNotFound, err.Error())
	case errors.Is(err, room.ErrBadInput):
		writeErrorJSON(w, r, http.StatusBadRequest, err.Error())
	default:
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
	}
}

func writeErrorJSON(w http.ResponseWriter, r *http.Request, status int, msg string) {
	writeJSON(w, r, status, map[string]string{"error": msg})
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

func isLoopbackRemote(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(strings.TrimSpace(host))
	return ip != nil && ip.IsLoopback()
}
