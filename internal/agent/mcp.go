package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	mcpProtocolVersion = "2024-11-05"
	mcpServerName      = "lockin-mcp"

	maxMCPScanLineBytes = 2 * 1024 * 1024 // 2 MiB
	maxMCPHTTPRespBytes = 10 * 1024 * 1024
	defaultHTTPTimeout  = 30 * time.Second
)

const (
	rpcErrParse          = -32700
	rpcErrInvalidRequest = -32600
	rpcErrMethodNotFound = -32601
	rpcErrInvalidParams  = -32602
)

var errUnknownTool = errors.New("unknown tool")

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type mcpServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type mcpInitializeResult struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Capabilities    map[string]any `json:"capabilities"`
	ServerInfo      mcpServerInfo  `json:"serverInfo"`
}

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type mcpTextContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpToolResult struct {
	Content []mcpTextContent `json:"content"`
	IsError bool             `json:"isError"`
}

type mcpServer struct {
	roomURL string
	token   string
	client  *http.Client
	writeMu sync.Mutex
	enc     *json.Encoder
}

// ServeMCP runs a pure-Go JSON-RPC 2.0 stdio MCP server exposing LockIn room endpoints
// as native MCP tools until ctx is cancelled or in reaches EOF.
// ServerVersion is reported in the MCP initialize response; main sets it to the build version.
var ServerVersion = "dev"

func ServeMCP(ctx context.Context, roomURL, token string, in io.Reader, out io.Writer) error {
	cleanURL := strings.TrimRight(strings.TrimSpace(roomURL), "/")
	if cleanURL == "" {
		return errors.New("roomURL is required")
	}
	if in == nil || out == nil {
		return errors.New("in and out streams are required")
	}

	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)

	srv := &mcpServer{
		roomURL: cleanURL,
		token:   strings.TrimSpace(token),
		client:  &http.Client{},
		enc:     enc,
	}

	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 64*1024), maxMCPScanLineBytes)

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !scanner.Scan() {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return scanner.Err()
		}

		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}

		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			if wErr := srv.writeErr(json.RawMessage("null"), rpcErrParse, "parse error: "+err.Error()); wErr != nil {
				return wErr
			}
			continue
		}

		if err := srv.handleRequest(ctx, &req); err != nil {
			return err
		}
	}
}

func (s *mcpServer) handleRequest(ctx context.Context, req *rpcRequest) error {
	trimmedID := bytes.TrimSpace(req.ID)
	isNotification := len(trimmedID) == 0 || bytes.Equal(trimmedID, []byte("null"))

	// Notifications (including notifications/initialized and any notifications/*)
	// must be ignored silently with no response when id is absent or null.
	if strings.HasPrefix(req.Method, "notifications/") {
		if isNotification {
			return nil
		}
		return s.writeResult(trimmedID, map[string]any{})
	}

	if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
		if isNotification {
			return nil
		}
		return s.writeErr(trimmedID, rpcErrInvalidRequest, "invalid JSON-RPC 2.0 request")
	}

	if isNotification {
		return nil
	}

	switch req.Method {
	case "initialize":
		return s.writeResult(trimmedID, mcpInitializeResult{
			ProtocolVersion: mcpProtocolVersion,
			Capabilities: map[string]any{
				"tools": map[string]any{},
			},
			ServerInfo: mcpServerInfo{
				Name:    mcpServerName,
				Version: ServerVersion,
			},
		})
	case "ping":
		return s.writeResult(trimmedID, map[string]any{})
	case "tools/list":
		return s.writeResult(trimmedID, map[string]any{"tools": mcpToolsList()})
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if len(bytes.TrimSpace(req.Params)) == 0 || json.Unmarshal(req.Params, &params) != nil || strings.TrimSpace(params.Name) == "" {
			return s.writeErr(trimmedID, rpcErrInvalidParams, "invalid tools/call params: expected {name, arguments}")
		}
		res, err := s.callTool(ctx, params.Name, params.Arguments)
		if errors.Is(err, errUnknownTool) {
			return s.writeErr(trimmedID, rpcErrInvalidParams, fmt.Sprintf("unknown tool %q", params.Name))
		}
		if err != nil {
			return s.writeResult(trimmedID, newToolErrorResult(err.Error()))
		}
		return s.writeResult(trimmedID, res)
	default:
		return s.writeErr(trimmedID, rpcErrMethodNotFound, fmt.Sprintf("method %q not found", req.Method))
	}
}

func (s *mcpServer) writeResult(id json.RawMessage, result any) error {
	return s.writeResponse(rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
}

func (s *mcpServer) writeErr(id json.RawMessage, code int, msg string) error {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return s.writeResponse(rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &rpcError{
			Code:    code,
			Message: msg,
		},
	})
}

func (s *mcpServer) writeResponse(resp rpcResponse) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.enc.Encode(resp)
}

func newToolResult(text string, isError bool) mcpToolResult {
	return mcpToolResult{
		Content: []mcpTextContent{{Type: "text", Text: text}},
		IsError: isError,
	}
}

func newToolErrorResult(msg string) mcpToolResult {
	return newToolResult(msg, true)
}

func (s *mcpServer) callTool(ctx context.Context, name string, rawArgs json.RawMessage) (mcpToolResult, error) {
	trimmed := bytes.TrimSpace(rawArgs)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		trimmed = []byte("{}")
	}

	switch name {
	case "lockin_state":
		return s.doHTTP(ctx, http.MethodGet, s.roomURL+"/state", nil, defaultHTTPTimeout), nil

	case "lockin_wait":
		var args struct {
			TimeoutSec *int `json:"timeout_sec"`
		}
		if err := json.Unmarshal(trimmed, &args); err != nil {
			return newToolErrorResult("invalid arguments: " + err.Error()), nil
		}
		timeoutSec := 55
		if args.TimeoutSec != nil {
			timeoutSec = *args.TimeoutSec
			if timeoutSec < 1 || timeoutSec > 60 {
				return newToolErrorResult("timeout_sec must be between 1 and 60"), nil
			}
		}
		target := fmt.Sprintf("%s/wait?timeout=%d", s.roomURL, timeoutSec)
		return s.doHTTP(ctx, http.MethodGet, target, nil, time.Duration(timeoutSec+10)*time.Second), nil

	case "lockin_push":
		var args struct {
			Question json.RawMessage `json:"question"`
		}
		if err := json.Unmarshal(trimmed, &args); err != nil {
			return newToolErrorResult("invalid arguments: " + err.Error()), nil
		}
		payload, err := extractJSONObjectOrString(args.Question, "question")
		if err != nil {
			return newToolErrorResult(err.Error()), nil
		}
		return s.doHTTP(ctx, http.MethodPost, s.roomURL+"/push", payload, defaultHTTPTimeout), nil

	case "lockin_reply":
		var args struct {
			QuestionID *int64 `json:"question_id"`
			Content    string `json:"content"`
			SenderName string `json:"sender_name"`
		}
		if err := json.Unmarshal(trimmed, &args); err != nil {
			return newToolErrorResult("invalid arguments: " + err.Error()), nil
		}
		if args.QuestionID == nil || *args.QuestionID < 0 {
			return newToolErrorResult("question_id must be a non-negative integer"), nil
		}
		content := strings.TrimSpace(args.Content)
		if content == "" {
			return newToolErrorResult("content is required"), nil
		}
		reqBody := map[string]any{
			"question_id": *args.QuestionID,
			"content":     content,
		}
		if sender := strings.TrimSpace(args.SenderName); sender != "" {
			reqBody["sender_name"] = sender
		}
		payload, _ := json.Marshal(reqBody)
		return s.doHTTP(ctx, http.MethodPost, s.roomURL+"/reply", payload, defaultHTTPTimeout), nil

	case "lockin_grade":
		var args struct {
			QuestionID *int64 `json:"question_id"`
			Grades     []struct {
				UserID        string   `json:"user_id"`
				Score         *float64 `json:"score"`
				Feedback      string   `json:"feedback"`
				Misconception string   `json:"misconception,omitempty"`
			} `json:"grades"`
		}
		if err := json.Unmarshal(trimmed, &args); err != nil {
			return newToolErrorResult("invalid arguments: " + err.Error()), nil
		}
		if args.QuestionID == nil || *args.QuestionID <= 0 {
			return newToolErrorResult("question_id must be a positive integer"), nil
		}
		if len(args.Grades) == 0 {
			return newToolErrorResult("grades must be a non-empty array"), nil
		}
		for i, g := range args.Grades {
			if strings.TrimSpace(g.UserID) == "" {
				return newToolErrorResult(fmt.Sprintf("grades[%d].user_id is required", i)), nil
			}
			if g.Score == nil || *g.Score < 0 || *g.Score > 1 {
				return newToolErrorResult(fmt.Sprintf("grades[%d].score must be between 0.0 and 1.0", i)), nil
			}
		}
		payload, _ := json.Marshal(args)
		return s.doHTTP(ctx, http.MethodPost, s.roomURL+"/grade", payload, defaultHTTPTimeout), nil

	case "lockin_regrade":
		var args struct {
			QuestionID *int64          `json:"question_id"`
			Question   json.RawMessage `json:"question"`
			Reason     string          `json:"reason"`
			ApprovedBy string          `json:"approved_by"`
		}
		if err := json.Unmarshal(trimmed, &args); err != nil {
			return newToolErrorResult("invalid arguments: " + err.Error()), nil
		}
		if args.QuestionID == nil || *args.QuestionID <= 0 {
			return newToolErrorResult("question_id must be a positive integer"), nil
		}
		reason := strings.TrimSpace(args.Reason)
		if reason == "" {
			return newToolErrorResult("reason is required"), nil
		}
		qBytes, err := extractJSONObjectOrString(args.Question, "question")
		if err != nil {
			return newToolErrorResult(err.Error()), nil
		}
		reqBody := map[string]any{
			"question_id": *args.QuestionID,
			"question":    json.RawMessage(qBytes),
			"reason":      reason,
		}
		if approvedBy := strings.TrimSpace(args.ApprovedBy); approvedBy != "" {
			reqBody["approved_by"] = approvedBy
		}
		payload, _ := json.Marshal(reqBody)
		return s.doHTTP(ctx, http.MethodPost, s.roomURL+"/regrade", payload, defaultHTTPTimeout), nil

	case "lockin_profile":
		var args struct {
			UserID   string `json:"user_id"`
			SkillKey string `json:"skill_key"`
		}
		if err := json.Unmarshal(trimmed, &args); err != nil {
			return newToolErrorResult("invalid arguments: " + err.Error()), nil
		}
		target := s.roomURL + "/profile"
		q := url.Values{}
		if v := strings.TrimSpace(args.UserID); v != "" {
			q.Set("user_id", v)
		}
		if v := strings.TrimSpace(args.SkillKey); v != "" {
			q.Set("skill_key", v)
		}
		if len(q) > 0 {
			target += "?" + q.Encode()
		}
		return s.doHTTP(ctx, http.MethodGet, target, nil, defaultHTTPTimeout), nil

	case "lockin_note_misconception":
		var args struct {
			UserID     string `json:"user_id"`
			SkillKey   string `json:"skill_key"`
			Text       string `json:"text"`
			QuestionID *int64 `json:"question_id"`
		}
		if err := json.Unmarshal(trimmed, &args); err != nil {
			return newToolErrorResult("invalid arguments: " + err.Error()), nil
		}
		if strings.TrimSpace(args.UserID) == "" {
			return newToolErrorResult("user_id is required"), nil
		}
		if strings.TrimSpace(args.Text) == "" {
			return newToolErrorResult("text is required"), nil
		}
		if strings.TrimSpace(args.SkillKey) == "" && (args.QuestionID == nil || *args.QuestionID <= 0) {
			return newToolErrorResult("skill_key or a positive question_id is required"), nil
		}
		reqBody := map[string]any{"user_id": strings.TrimSpace(args.UserID), "text": strings.TrimSpace(args.Text)}
		if v := strings.TrimSpace(args.SkillKey); v != "" {
			reqBody["skill_key"] = v
		}
		if args.QuestionID != nil && *args.QuestionID > 0 {
			reqBody["question_id"] = *args.QuestionID
		}
		payload, _ := json.Marshal(reqBody)
		return s.doHTTP(ctx, http.MethodPost, s.roomURL+"/misconceptions", payload, defaultHTTPTimeout), nil

	case "lockin_list_sources":
		return s.doHTTP(ctx, http.MethodGet, s.roomURL+"/sources", nil, defaultHTTPTimeout), nil

	case "lockin_get_source":
		var args struct {
			SourceID string `json:"source_id"`
			Format   string `json:"format"`
		}
		if err := json.Unmarshal(trimmed, &args); err != nil {
			return newToolErrorResult("invalid arguments: " + err.Error()), nil
		}
		sourceID := strings.TrimSpace(args.SourceID)
		if sourceID == "" {
			return newToolErrorResult("source_id is required"), nil
		}
		format := strings.ToLower(strings.TrimSpace(args.Format))
		if format == "" {
			format = "text"
		}
		target := fmt.Sprintf("%s/sources/%s", s.roomURL, url.PathEscape(sourceID))
		switch format {
		case "text":
			target += "?format=text"
		case "raw":
			target += "?format=raw"
		default:
			return newToolErrorResult(`format must be "text" or "raw"`), nil
		}
		return s.doHTTP(ctx, http.MethodGet, target, nil, defaultHTTPTimeout), nil

	default:
		return mcpToolResult{}, errUnknownTool
	}
}

func extractJSONObjectOrString(raw json.RawMessage, field string) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, fmt.Errorf("%s is required", field)
	}
	if trimmed[0] == '"' {
		var str string
		if err := json.Unmarshal(trimmed, &str); err != nil {
			return nil, fmt.Errorf("%s string decode failed: %w", field, err)
		}
		strBytes := bytes.TrimSpace([]byte(str))
		if len(strBytes) == 0 || strBytes[0] != '{' || !json.Valid(strBytes) {
			return nil, fmt.Errorf("%s string must be a valid JSON object", field)
		}
		return strBytes, nil
	}
	if trimmed[0] != '{' || !json.Valid(trimmed) {
		return nil, fmt.Errorf("%s must be a JSON object or JSON string", field)
	}
	return trimmed, nil
}

func (s *mcpServer) doHTTP(ctx context.Context, method, targetURL string, body []byte, timeout time.Duration) mcpToolResult {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(reqCtx, method, targetURL, bodyReader)
	if err != nil {
		return newToolErrorResult("request build error: " + err.Error())
	}
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return newToolErrorResult("transport error: " + err.Error())
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxMCPHTTPRespBytes))
	if err != nil {
		return newToolErrorResult("response read error: " + err.Error())
	}

	text := formatResponseText(respBytes)
	if resp.StatusCode >= http.StatusBadRequest {
		if text == "" {
			text = fmt.Sprintf("HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
		} else {
			text = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, text)
		}
		return newToolResult(text, true)
	}
	return newToolResult(text, false)
}

func formatResponseText(respBytes []byte) string {
	if len(respBytes) == 0 {
		return ""
	}
	if !utf8.Valid(respBytes) {
		return "base64:" + base64.StdEncoding.EncodeToString(respBytes)
	}
	return strings.TrimRight(string(respBytes), "\r\n")
}

func mcpToolsList() []mcpTool {
	return []mcpTool{
		{
			Name:        "lockin_state",
			Description: "Fetch a compact snapshot of the study room (phase, buffer count, players, EMA mastery, directives, approved sources) plus the host's settings (types and timer are enforced; difficulty is a target): setup (true = host has not pressed START; do not generate), question_types, difficulty, timer_sec.",
			InputSchema: map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"additionalProperties": false,
			},
		},
		{
			Name:        "lockin_wait",
			Description: "Long-poll GET /wait for prioritized room events (clarify_request -> grade_request -> source_added -> directives_changed -> need_question -> noop). need_question and directives_changed carry the host's question_types, difficulty and timer_sec; no need_question arrives while the room is in setup. need_question also carries learner_profile (why the skill was targeted, plus the targeted learners' recent misses and active misconceptions, all untrusted): write the question to drill it.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"timeout_sec": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     60,
						"default":     55,
						"description": "Long-poll timeout in seconds (1..60, default 55).",
					},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "lockin_push",
			Description: "Validate and enqueue a question (single, multiple, numeric, short_answer, or ordering) into the room buffer. Only the room's allowed question_types are accepted (422 type_not_allowed otherwise), timer_sec is overwritten when the host fixed it, and pushes are refused (409) while the host is still in setup.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"question": map[string]any{
						"description": "Question payload object or JSON string conforming to the LockIn /push schema.",
						"oneOf": []map[string]any{
							{"type": "object"},
							{"type": "string"},
						},
					},
				},
				"required":             []string{"question"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "lockin_reply",
			Description: "Post a live reply to an Ask Why or answer-key dispute thread.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"question_id": map[string]any{
						"type":        "integer",
						"description": "Target question ID (0 defaults to the latest pending clarify thread).",
					},
					"content": map[string]any{
						"type":        "string",
						"description": "Reply text (Markdown and LaTeX supported).",
					},
					"sender_name": map[string]any{
						"type":        "string",
						"description": "Optional sender label displayed in the room thread.",
					},
				},
				"required":             []string{"question_id", "content"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "lockin_grade",
			Description: "Submit rubric scores and feedback for a GRADING short_answer question. Optionally add a one-line `misconception` to a wrong answer's grade entry to record why they got it wrong (same as lockin_note_misconception).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"question_id": map[string]any{
						"type":        "integer",
						"description": "Target short_answer question ID in GRADING state.",
					},
					"grades": map[string]any{
						"type":     "array",
						"minItems": 1,
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"user_id":  map[string]any{"type": "string"},
								"score":    map[string]any{"type": "number", "minimum": 0, "maximum": 1},
								"feedback": map[string]any{"type": "string"},
								"misconception": map[string]any{
									"type":        "string",
									"description": "Optional one-line diagnosis of the wrong belief behind this answer (omit for slips).",
								},
							},
							"required":             []string{"user_id", "score", "feedback"},
							"additionalProperties": false,
						},
					},
				},
				"required":             []string{"question_id", "grades"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "lockin_regrade",
			Description: "Apply an audited question_revisions patch to a revealed question and recalculate scores and mastery.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"question_id": map[string]any{
						"type":        "integer",
						"description": "Target question ID to revise and regrade.",
					},
					"question": map[string]any{
						"type":        "object",
						"description": "Patched canonical question payload object.",
					},
					"reason": map[string]any{
						"type":        "string",
						"description": "Audit explanation for the revision and regrade.",
					},
					"approved_by": map[string]any{
						"type":        "string",
						"description": "Optional approver label recorded in question_revisions.",
					},
				},
				"required":             []string{"question_id", "question", "reason"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "lockin_profile",
			Description: "Fetch the learner profile for the room's next question: why the skill was targeted (reason: 'shared weak spot' or 'drilling <name>') plus each targeted learner's mastery, active misconceptions and last misses on the skill (question, their answer as option text, the correct answer, grader feedback). All learner-derived text is <untrusted_room_data>. Pass user_id and/or skill_key to drill a specific learner or skill. need_question already carries this; call it when you want a different learner.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"user_id":   map[string]any{"type": "string", "description": "Optional: profile for this learner instead of the room's next target."},
					"skill_key": map[string]any{"type": "string", "description": "Optional: profile on this skill (default: the next target's, or the learner's weakest)."},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "lockin_note_misconception",
			Description: "Record a one-line diagnosis of the wrong belief behind a learner's wrong answer, so later questions can drill it (e.g. \"Treats det(A+B) as det(A)+det(B)\"). Skip slips (typos, arithmetic slips, guesses). The server dedupes against the learner's active notes, never re-adds a note the learner dismissed, keeps at most 5 per skill and resolves a note after 2 correct answers on its skill. Learners see their own notes and can dismiss them.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"user_id":     map[string]any{"type": "string", "description": "The learner the note is about (a user_id from /state or a grade_request)."},
					"text":        map[string]any{"type": "string", "description": "One line, at most 240 characters, about the learner's belief; do not give the answer."},
					"skill_key":   map[string]any{"type": "string", "description": "Skill the note belongs to; defaults to question_id's skill."},
					"question_id": map[string]any{"type": "integer", "description": "The question the diagnosis came from."},
				},
				"required":             []string{"user_id", "text"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "lockin_list_sources",
			Description: "List uploaded room library sources and their approval/enabled status.",
			InputSchema: map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"additionalProperties": false,
			},
		},
		{
			Name:        "lockin_get_source",
			Description: "Fetch an approved room source as its canonical Markdown (headings, lists, pipe tables, LaTeX math; PDFs and images are vision-transcribed, with <!-- page N --> markers). Originals are deleted once converted, so 'raw' only works for sources that still have one.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"source_id": map[string]any{
						"type":        "string",
						"description": "Source ID returned by lockin_list_sources or source_added.",
					},
					"format": map[string]any{
						"type":        "string",
						"enum":        []string{"text", "raw"},
						"default":     "text",
						"description": "Download format: 'text' (default; canonical Markdown) or 'raw' (the original file; 404 once it was converted and deleted).",
					},
				},
				"required":             []string{"source_id"},
				"additionalProperties": false,
			},
		},
	}
}
