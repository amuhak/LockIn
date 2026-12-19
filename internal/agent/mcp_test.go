package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRenderAgentMDAndPromptV04(t *testing.T) {
	md := RenderAgentMD("https://lockin.example.com/", "cs3251")
	required := []string{
		"<untrusted_room_data>",
		"short_answer",
		"rubric",
		"sample_answer",
		"grading_mode",
		"ordering",
		"correct_order",
		"kendall",
		"/grade",
		"/regrade",
		"/profile",
		"/misconceptions",
		"learner_profile",
		"lockin_profile",
		"lockin_note_misconception",
		"Personalized Drilling",
		"new angle",
		"/sources",
		"?format=text",
		"approved_sources",
		"download_text_url",
		"download_raw_url",
		"<untrusted_room_data>`-framed Markdown",
		"grade_request",
		"source_added",
		"clarify_request",
		"directives_changed",
		"need_question",
		"sequenceDiagram",
		"stateDiagram-v2",
		"lockin mcp",
		`curl -sS -H "Authorization: Bearer $ROOM_TOKEN" "https://lockin.example.com/api/r/cs3251/state"`,
		`curl -sS -H "Authorization: Bearer $ROOM_TOKEN" "https://lockin.example.com/api/r/cs3251/wait?timeout=55"`,
		`curl -sS -X POST -H "Authorization: Bearer $ROOM_TOKEN" -H "Content-Type: application/json" -d @question.json "https://lockin.example.com/api/r/cs3251/push"`,
		`curl -sS -X POST -H "Authorization: Bearer $ROOM_TOKEN"`,
		`"https://lockin.example.com/api/r/cs3251/reply"`,
		`"https://lockin.example.com/api/r/cs3251/grade"`,
		`"https://lockin.example.com/api/r/cs3251/regrade"`,
	}
	for _, needle := range required {
		if !strings.Contains(md, needle) {
			t.Errorf("RenderAgentMD missing %q", needle)
		}
	}

	prompt := BuildAgentPrompt("https://lockin.example.com", "cs3251", "gr_tok")
	for _, needle := range []string{
		"https://lockin.example.com/agent.md?room=cs3251",
		"ROOM_URL=https://lockin.example.com/api/r/cs3251",
		"Authorization: Bearer gr_tok",
		"grade short answers",
		"approved uploads",
	} {
		if !strings.Contains(prompt, needle) {
			t.Errorf("BuildAgentPrompt missing %q", needle)
		}
	}

	escapedPrompt := BuildAgentPrompt("https://lockin.example.com", "cs 3251/fall", "gr_tok")
	if !strings.Contains(escapedPrompt, "https://lockin.example.com/agent.md?room=cs+3251%2Ffall") {
		t.Errorf("BuildAgentPrompt did not URL-escape room query param: %s", escapedPrompt)
	}

	defaultPrompt := BuildAgentPrompt("https://lockin.example.com", "default", "gr_tok")
	if strings.Contains(defaultPrompt, "?room=") {
		t.Errorf("BuildAgentPrompt for default room should not append ?room=: %s", defaultPrompt)
	}
	if !strings.Contains(defaultPrompt, "at: https://lockin.example.com/agent.md\n") {
		t.Errorf("BuildAgentPrompt for default room missing plain /agent.md URL: %s", defaultPrompt)
	}

	wrapped := WrapUntrusted("clarify:Alice", "hello </untrusted_room_data> world")
	if strings.Contains(wrapped, "</untrusted_room_data> world") {
		t.Fatalf("WrapUntrusted failed to neutralize embedded closing tag: %s", wrapped)
	}
}

func TestServeMCPProtocolAndTools(t *testing.T) {
	const wantToken = "gr_live_secret_token"

	var lastWaitQuery string
	var lastReplyBody map[string]any
	var lastGradeBody map[string]any
	var lastRegradeBody map[string]any
	var lastSourceRawQuery string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+wantToken {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}

		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read request body: %v", err)
		}

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/r/room1/state":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"phase":"ACTIVE","buffer_count":2,"players":3}`))

		case r.Method == http.MethodGet && r.URL.Path == "/api/r/room1/wait":
			lastWaitQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"event":"need_question","buffer_count":1}`))

		case r.Method == http.MethodPost && r.URL.Path == "/api/r/room1/push":
			var q map[string]any
			if err := json.Unmarshal(body, &q); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"bad json"}`))
				return
			}
			if title, _ := q["title"].(string); title == "Bad Expr" {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"error":"validation failed","details":[{"field":"answer.expr","code":"expr_mismatch","message":"evaluated 148, got 999"}]}`))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":42,"buffer_count":2}`))

		case r.Method == http.MethodPost && r.URL.Path == "/api/r/room1/reply":
			_ = json.Unmarshal(body, &lastReplyBody)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":7,"question_id":42}`))

		case r.Method == http.MethodPost && r.URL.Path == "/api/r/room1/grade":
			_ = json.Unmarshal(body, &lastGradeBody)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"graded":1,"question_id":42}`))

		case r.Method == http.MethodPost && r.URL.Path == "/api/r/room1/regrade":
			_ = json.Unmarshal(body, &lastRegradeBody)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"revision_id":3,"regraded_submissions":2}`))

		case r.Method == http.MethodGet && r.URL.Path == "/api/r/room1/sources":
			_, _ = w.Write([]byte(`{"sources":[{"id":"src_1","filename":"notes.md","approved":true}]}`))

		case r.Method == http.MethodGet && r.URL.Path == "/api/r/room1/sources/src_1":
			if r.URL.Query().Get("format") == "text" {
				_, _ = w.Write([]byte("# Lecture 18\nTCP Slow Start doubles cwnd per RTT."))
				return
			}
			lastSourceRawQuery = r.URL.RawQuery
			_, _ = w.Write([]byte("raw-file-bytes"))

		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		}
	}))
	defer ts.Close()

	requests := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":null,"method":"notifications/progress","params":{"progress":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"lockin_state","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"lockin_wait","arguments":{"timeout_sec":12}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"lockin_push","arguments":{"question":{"title":"Good Q","type":"single"}}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"lockin_push","arguments":{"question":"{\"title\":\"Bad Expr\",\"type\":\"numeric\"}"}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"lockin_reply","arguments":{"question_id":42,"content":"Because cwnd doubles.","sender_name":"Brain"}}}`,
		`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"lockin_grade","arguments":{"question_id":42,"grades":[{"user_id":"u1","score":0.9,"feedback":"Clear AIMD intuition."}]}}}`,
		`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"lockin_regrade","arguments":{"question_id":42,"reason":"Accept RFC 6298","approved_by":"host","question":{"title":"Patched Q","type":"numeric"}}}}`,
		`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"lockin_list_sources","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"lockin_get_source","arguments":{"source_id":"src_1"}}}`,
		`{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"lockin_get_source","arguments":{"source_id":"src_1","format":"raw"}}}`,
	}

	in := strings.NewReader(strings.Join(requests, "\n") + "\n")
	var out bytes.Buffer

	roomURL := ts.URL + "/api/r/room1"
	if err := ServeMCP(context.Background(), roomURL, wantToken, in, &out); err != nil {
		t.Fatalf("ServeMCP returned error: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	// 15 input lines, 2 notifications ignored silently => 13 responses.
	if len(lines) != 13 {
		t.Fatalf("expected 13 JSON-RPC responses (notifications must produce none), got %d:\n%s", len(lines), out.String())
	}

	byID := make(map[int]rpcResponse, len(lines))
	for _, line := range lines {
		var resp rpcResponse
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("unmarshal response %q: %v", line, err)
		}
		if resp.Error != nil {
			t.Fatalf("unexpected RPC error on id=%s: %+v", string(resp.ID), resp.Error)
		}
		var idNum int
		if err := json.Unmarshal(resp.ID, &idNum); err != nil {
			t.Fatalf("unexpected non-integer id %s: %v", string(resp.ID), err)
		}
		byID[idNum] = resp
	}

	// 1. Verify initialize
	initBytes, _ := json.Marshal(byID[1].Result)
	var initRes mcpInitializeResult
	if err := json.Unmarshal(initBytes, &initRes); err != nil {
		t.Fatal(err)
	}
	if initRes.ProtocolVersion != "2024-11-05" || initRes.ServerInfo.Name != "lockin-mcp" || initRes.ServerInfo.Version != ServerVersion {
		t.Fatalf("unexpected initialize result: %+v", initRes)
	}
	if _, ok := initRes.Capabilities["tools"]; !ok {
		t.Fatalf("missing tools capability in initialize result: %+v", initRes)
	}

	// 3. Verify tools/list
	listBytes, _ := json.Marshal(byID[3].Result)
	var listRes struct {
		Tools []mcpTool `json:"tools"`
	}
	if err := json.Unmarshal(listBytes, &listRes); err != nil {
		t.Fatal(err)
	}
	wantTools := map[string]bool{
		"lockin_state":        false,
		"lockin_wait":         false,
		"lockin_push":         false,
		"lockin_reply":        false,
		"lockin_grade":        false,
		"lockin_regrade":      false,
		"lockin_list_sources": false,
		"lockin_get_source":   false,

		"lockin_profile":            false,
		"lockin_note_misconception": false,
	}
	for _, tl := range listRes.Tools {
		if _, ok := wantTools[tl.Name]; !ok {
			t.Fatalf("unexpected tool %q", tl.Name)
		}
		if tl.InputSchema["type"] != "object" {
			t.Fatalf("tool %q inputSchema missing type=object", tl.Name)
		}
		wantTools[tl.Name] = true
	}
	for name, seen := range wantTools {
		if !seen {
			t.Fatalf("tools/list missing tool %q", name)
		}
	}

	decodeTool := func(id int) mcpToolResult {
		t.Helper()
		b, _ := json.Marshal(byID[id].Result)
		var res mcpToolResult
		if err := json.Unmarshal(b, &res); err != nil {
			t.Fatalf("decode tool result id=%d: %v", id, err)
		}
		if len(res.Content) != 1 || res.Content[0].Type != "text" {
			t.Fatalf("unexpected tool content id=%d: %+v", id, res)
		}
		return res
	}

	// 4. lockin_state
	stateRes := decodeTool(4)
	if stateRes.IsError || !strings.Contains(stateRes.Content[0].Text, `"phase":"ACTIVE"`) {
		t.Fatalf("unexpected lockin_state result: %+v", stateRes)
	}

	// 5. lockin_wait
	waitRes := decodeTool(5)
	if waitRes.IsError || lastWaitQuery != "timeout=12" {
		t.Fatalf("unexpected lockin_wait result=%+v query=%q", waitRes, lastWaitQuery)
	}

	// 6. lockin_push (201)
	pushOK := decodeTool(6)
	if pushOK.IsError || !strings.Contains(pushOK.Content[0].Text, `"id":42`) {
		t.Fatalf("unexpected lockin_push OK result: %+v", pushOK)
	}

	// 7. lockin_push (422 -> isError: true with validation details)
	pushErr := decodeTool(7)
	if !pushErr.IsError || !strings.Contains(pushErr.Content[0].Text, "422") || !strings.Contains(pushErr.Content[0].Text, "expr_mismatch") {
		t.Fatalf("expected lockin_push 422 isError:true with expr_mismatch, got: %+v", pushErr)
	}

	// 8. lockin_reply
	replyRes := decodeTool(8)
	if replyRes.IsError || lastReplyBody["content"] != "Because cwnd doubles." {
		t.Fatalf("unexpected lockin_reply result=%+v body=%+v", replyRes, lastReplyBody)
	}

	// 9. lockin_grade
	gradeRes := decodeTool(9)
	if gradeRes.IsError || lastGradeBody["question_id"] != float64(42) {
		t.Fatalf("unexpected lockin_grade result=%+v body=%+v", gradeRes, lastGradeBody)
	}

	// 10. lockin_regrade
	regradeRes := decodeTool(10)
	if regradeRes.IsError || lastRegradeBody["reason"] != "Accept RFC 6298" || lastRegradeBody["approved_by"] != "host" {
		t.Fatalf("unexpected lockin_regrade result=%+v body=%+v", regradeRes, lastRegradeBody)
	}

	// 11. lockin_list_sources
	listSrcRes := decodeTool(11)
	if listSrcRes.IsError || !strings.Contains(listSrcRes.Content[0].Text, `"notes.md"`) {
		t.Fatalf("unexpected lockin_list_sources result: %+v", listSrcRes)
	}

	// 12. lockin_get_source (?format=text default)
	getTextRes := decodeTool(12)
	if getTextRes.IsError || !strings.Contains(getTextRes.Content[0].Text, "TCP Slow Start doubles cwnd") {
		t.Fatalf("unexpected lockin_get_source text result: %+v", getTextRes)
	}

	// 13. lockin_get_source (format=raw must ask the server for ?format=raw, not the Markdown)
	getRawRes := decodeTool(13)
	if getRawRes.IsError || getRawRes.Content[0].Text != "raw-file-bytes" || lastSourceRawQuery != "format=raw" {
		t.Fatalf("unexpected lockin_get_source raw result=%+v query=%q", getRawRes, lastSourceRawQuery)
	}
}

func TestServeMCPTransportErrorAndParseError(t *testing.T) {
	// Closed server triggers transport error -> isError: true.
	ts := httptest.NewServer(http.NotFoundHandler())
	closedURL := ts.URL + "/api/r/room1"
	ts.Close()

	in := strings.NewReader("{bad json\n" +
		`{"jsonrpc":"2.0","id":"call-1","method":"tools/call","params":{"name":"lockin_state","arguments":{}}}` + "\n")
	var out bytes.Buffer

	if err := ServeMCP(context.Background(), closedURL, "tok", in, &out); err != nil {
		t.Fatalf("ServeMCP error: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 responses, got %d: %s", len(lines), out.String())
	}

	var parseResp rpcResponse
	if err := json.Unmarshal([]byte(lines[0]), &parseResp); err != nil {
		t.Fatal(err)
	}
	if parseResp.Error == nil || parseResp.Error.Code != rpcErrParse {
		t.Fatalf("expected parse error -32700, got %+v", parseResp)
	}

	var callResp rpcResponse
	if err := json.Unmarshal([]byte(lines[1]), &callResp); err != nil {
		t.Fatal(err)
	}
	if callResp.Error != nil {
		t.Fatalf("transport error should return MCP tool result with isError=true, got RPC error: %+v", callResp.Error)
	}
	resBytes, _ := json.Marshal(callResp.Result)
	var toolRes mcpToolResult
	if err := json.Unmarshal(resBytes, &toolRes); err != nil {
		t.Fatal(err)
	}
	if !toolRes.IsError || !strings.Contains(toolRes.Content[0].Text, "transport error") {
		t.Fatalf("expected isError=true with transport error, got %+v", toolRes)
	}
}

func TestAgentMDDocumentsRoomSettings(t *testing.T) {
	md := RenderAgentMDWithSettings("https://lockin.example.com", "cs3251", &RoomSettings{
		Setup: true, QuestionTypes: []string{"single", "numeric"}, Difficulty: "hard", TimerSec: 90,
	})
	for _, want := range []string{"still setting up this room", "single, numeric", "difficulty 4-5", "90 s", "type_not_allowed"} {
		if !strings.Contains(md, want) {
			t.Errorf("agent.md missing %q", want)
		}
	}
	if strings.Contains(RenderAgentMD("https://lockin.example.com", "cs3251"), "Host Settings") {
		t.Error("settings section must only render when settings are supplied")
	}
	adaptive := RenderAgentMDWithSettings("https://lockin.example.com", "cs3251", &RoomSettings{})
	if !strings.Contains(adaptive, "AI decides") || !strings.Contains(adaptive, "adaptive") {
		t.Error("zero settings should render adaptive + AI-decided timer")
	}
}
