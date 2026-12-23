package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/amuhak/lockin/internal/room"
)

type createdRoom struct {
	ID         string   `json:"id"`
	AgentToken string   `json:"agent_token"`
	Setup      bool     `json:"setup"`
	Types      []string `json:"question_types"`
	Difficulty string   `json:"difficulty"`
	TimerSec   int      `json:"timer_sec"`
}

func TestHostedRoomSetupFlow(t *testing.T) {
	_, ts := newHostedTestServer(t)
	owner := registerAccount(t, ts, "setupowner")
	other := registerAccount(t, ts, "setupother")

	r, raw := doReq(t, owner, "POST", ts.URL+"/api/rooms", map[string]any{"title": "Setup Flow"}, nil)
	if r.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %s", r.StatusCode, raw)
	}
	var rm createdRoom
	_ = json.Unmarshal(raw, &rm)
	base := ts.URL + "/api/r/" + rm.ID
	auth := map[string]string{"Authorization": "Bearer " + rm.AgentToken}

	// Defaults on a fresh room: in setup, all five types, adaptive, AI-decided timer.
	if !rm.Setup || rm.Difficulty != "adaptive" || rm.TimerSec != 0 || len(rm.Types) != 5 {
		t.Fatalf("create defaults: %+v", rm)
	}

	// Nothing is served: no need_question, pushes refused, state reports setup.
	_, rawWait := doReq(t, &http.Client{}, "GET", base+"/wait?timeout=1", nil, auth)
	var wait struct {
		Event string `json:"event"`
	}
	_ = json.Unmarshal(rawWait, &wait)
	if wait.Event != "noop" {
		t.Fatalf("wait in setup: %s", rawWait)
	}
	if r, raw := doReq(t, &http.Client{}, "POST", base+"/push", pushPayload("numeric"), auth); r.StatusCode != http.StatusConflict || !strings.Contains(string(raw), "setting up") {
		t.Fatalf("push in setup: %d %s", r.StatusCode, raw)
	}
	_, rawState := doReq(t, &http.Client{}, "GET", base+"/state", nil, auth)
	if !strings.Contains(string(rawState), `"setup":true`) || !strings.Contains(string(rawState), `"question_types":["single","multiple","numeric","short_answer","ordering"]`) {
		t.Fatalf("agent state missing setup/settings: %s", rawState)
	}
	_, rawMD := doReq(t, &http.Client{}, "GET", base[:strings.Index(base, "/api/")]+"/agent.md?room="+rm.ID, nil, nil)
	if !strings.Contains(string(rawMD), "still setting up this room") {
		t.Fatalf("agent.md should announce setup")
	}

	// meta exposes setup + settings to every member (a guest can still join during setup).
	guest := newClientWithJar(t)
	if r, raw := doReq(t, guest, "POST", base+"/join", map[string]string{"display_name": "Early"}, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("guest join during setup: %d %s", r.StatusCode, raw)
	}
	_, rawMeta := doReq(t, guest, "GET", base+"/meta", nil, nil)
	var meta struct {
		Setup  bool `json:"setup"`
		IsHost bool `json:"is_host"`
		State  struct {
			Setup bool `json:"setup"`
		} `json:"room_state"`
	}
	_ = json.Unmarshal(rawMeta, &meta)
	if !meta.Setup || !meta.State.Setup || meta.IsHost {
		t.Fatalf("guest meta: %s", rawMeta)
	}

	// Only the owner may change settings or start.
	if r, _ := doReq(t, other, "POST", ts.URL+"/api/rooms/"+rm.ID+"/start", nil, nil); r.StatusCode != http.StatusForbidden {
		t.Fatalf("non-owner start: %d", r.StatusCode)
	}
	if r, _ := doReq(t, other, "PATCH", ts.URL+"/api/rooms/"+rm.ID+"/settings", map[string]any{"difficulty": "easy"}, nil); r.StatusCode != http.StatusForbidden {
		t.Fatalf("non-owner patch: %d", r.StatusCode)
	}

	// Validation.
	for name, body := range map[string]map[string]any{
		"no types":       {"question_types": []string{}},
		"unknown type":   {"question_types": []string{"essay"}},
		"bad difficulty": {"difficulty": "brutal"},
		"bad timer":      {"timer_sec": 45},
		"negative timer": {"timer_sec": -1},
	} {
		if r, raw := doReq(t, owner, "PATCH", ts.URL+"/api/rooms/"+rm.ID+"/settings", body, nil); r.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: want 400, got %d %s", name, r.StatusCode, raw)
		}
	}

	// Round-trip.
	r, raw = doReq(t, owner, "PATCH", ts.URL+"/api/rooms/"+rm.ID+"/settings", map[string]any{
		"question_types": []string{"ordering", "numeric", "numeric"}, "difficulty": "hard", "timer_sec": 60, "interview": true,
		"brain_mode": "hybrid", "allow_guest_uploads": true,
	}, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("patch: %d %s", r.StatusCode, raw)
	}
	var upd createdRoom
	_ = json.Unmarshal(raw, &upd)
	if strings.Join(upd.Types, ",") != "numeric,ordering" || upd.Difficulty != "hard" || upd.TimerSec != 60 || !upd.Setup {
		t.Fatalf("patch response: %s", raw)
	}
	_, rawMeta = doReq(t, owner, "GET", base+"/meta", nil, nil)
	if !strings.Contains(string(rawMeta), `"question_types":["numeric","ordering"]`) || !strings.Contains(string(rawMeta), `"difficulty":"hard"`) || !strings.Contains(string(rawMeta), `"timer_sec":60`) || !strings.Contains(string(rawMeta), `"interview":true`) {
		t.Fatalf("meta after patch: %s", rawMeta)
	}
	_, rawMD = doReq(t, &http.Client{}, "GET", ts.URL+"/agent.md?room="+rm.ID, nil, nil)
	for _, want := range []string{"numeric, ordering", "difficulty 4-5", "60 s", "Interview practice"} {
		if !strings.Contains(string(rawMD), want) {
			t.Fatalf("agent.md missing %q", want)
		}
	}

	// START (host only), idempotent.
	for i := 0; i < 2; i++ {
		r, raw = doReq(t, owner, "POST", ts.URL+"/api/rooms/"+rm.ID+"/start", nil, nil)
		var started createdRoom
		_ = json.Unmarshal(raw, &started)
		if r.StatusCode != http.StatusOK || started.Setup {
			t.Fatalf("start #%d: %d %s", i, r.StatusCode, raw)
		}
	}
	_, rawWait = doReq(t, &http.Client{}, "GET", base+"/wait?timeout=1", nil, auth)
	if !strings.Contains(string(rawWait), `"need_question"`) || !strings.Contains(string(rawWait), `"question_types":["numeric","ordering"]`) {
		t.Fatalf("wait after START: %s", rawWait)
	}

	// Disallowed type -> 422 with a clear detail; allowed type accepted with the timer forced.
	r, raw = doReq(t, &http.Client{}, "POST", base+"/push", pushPayload("short_answer"), auth)
	if r.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(raw), "type_not_allowed") || !strings.Contains(string(raw), "numeric, ordering") {
		t.Fatalf("disallowed push: %d %s", r.StatusCode, raw)
	}
	if r, raw = doReq(t, &http.Client{}, "POST", base+"/push", pushPayload("numeric"), auth); r.StatusCode != http.StatusCreated {
		t.Fatalf("allowed push: %d %s", r.StatusCode, raw)
	}
	_, rawSnap := doReq(t, owner, "GET", base+"/snapshot", nil, nil)
	if !strings.Contains(string(rawSnap), `"timer_remaining":60`) {
		t.Fatalf("timer not forced to 60: %s", rawSnap)
	}

	// Still editable after START.
	if r, raw := doReq(t, owner, "PATCH", ts.URL+"/api/rooms/"+rm.ID+"/settings", map[string]any{"question_types": []string{"short_answer"}}, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("patch after start: %d %s", r.StatusCode, raw)
	}
	if r, raw = doReq(t, &http.Client{}, "POST", base+"/push", pushPayload("numeric"), auth); r.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("numeric after switching it off: %d %s", r.StatusCode, raw)
	}
}

func TestCreateRoomAcceptsInitialSettings(t *testing.T) {
	_, ts := newHostedTestServer(t)
	owner := registerAccount(t, ts, "initowner")
	r, raw := doReq(t, owner, "POST", ts.URL+"/api/rooms", map[string]any{
		"title": "Preset", "question_types": []string{"single"}, "difficulty": "easy", "timer_sec": 30,
	}, nil)
	var rm createdRoom
	_ = json.Unmarshal(raw, &rm)
	if r.StatusCode != http.StatusCreated || strings.Join(rm.Types, ",") != "single" || rm.Difficulty != "easy" || rm.TimerSec != 30 {
		t.Fatalf("create with settings: %d %s", r.StatusCode, raw)
	}
	if r, _ := doReq(t, owner, "POST", ts.URL+"/api/rooms", map[string]any{"title": "Bad", "question_types": []string{}}, nil); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty types on create: %d", r.StatusCode)
	}
}

// Local (non-hosted) mode has no setup step: the room is live immediately.
func TestLocalModeRoomIsAlreadyStarted(t *testing.T) {
	env := setupTestServer(t, false, room.Config{})
	_, raw := doReq(t, &http.Client{}, "GET", env.ts.URL+"/api/r/"+env.roomID+"/meta", nil, nil)
	if !strings.Contains(string(raw), `"setup":false`) {
		t.Fatalf("local room meta must report setup:false: %s", raw)
	}
	pushTestQuestion(t, env.ts.URL+"/api/r/"+env.roomID, env.token, 1)
}

func pushPayload(qType string) map[string]any {
	p := map[string]any{
		"title": "Setup test " + qType, "skill": "setup_skill", "difficulty": 4, "type": qType, "timer_sec": 90,
		"prompt":      "Unique setup flow problem for " + qType + ": compute 12 + 30.",
		"explanation": "Basic arithmetic verification.",
	}
	switch qType {
	case "numeric":
		p["answer"] = map[string]any{"value": 42, "expr": "12 + 30", "tolerance": 0.1}
	case "short_answer":
		p["rubric"] = []string{"adds the numbers"}
		p["sample_answer"] = "12 plus 30 is 42."
		p["grading_mode"] = "ai"
	}
	return p
}
