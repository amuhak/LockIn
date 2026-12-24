package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/llm"
)

// Reading a PDF's page images can take hours. Its text layer gives the room topics meanwhile, and
// the source stays marked as converting.
func TestPDFTextLayerGivesTopicsWhilePagesConvert(t *testing.T) {
	e := newVisionEnv(t, nil, 5)
	asked := make(chan string, 4)
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		asked <- string(body)
		reply, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]string{
			"role": "assistant", "content": `{"skills":[{"skill_key":"paging","display_name":"Paging"}],"assignments":[]}`}}}})
		_, _ = w.Write(reply)
	}))
	defer ai.Close()
	eng := llm.NewEngine(e.db, llm.EngineConfig{LLM: llm.ModelConfig{BaseURL: ai.URL, Model: "m"}})
	defer eng.CloseAll()
	e.srv.opts.LLM = eng
	hub, err := e.mgr.GetOrLoad(e.roomID)
	if err != nil {
		t.Fatal(err)
	}

	src := db.SourceRow{ID: "s1", RoomID: e.roomID, Filename: "lec.pdf", Tag: "notes", SHA256: "x", ByteSize: 1, Enabled: true, Approved: true}
	if err := e.db.CreateSourceWithChunks(&src, []db.SourceChunkInput{{Content: "The MMU walks the page table."}}); err != nil {
		t.Fatal(err)
	}
	if err := e.db.SetSourceIndexStatus("s1", db.SourceIndexConverting, ""); err != nil {
		t.Fatal(err)
	}

	e.srv.notifyAndIndexApprovedSource(hub, e.roomID, "agent", src) // the agent reads it on its own
	e.srv.notifyAndIndexApprovedSource(hub, e.roomID, "api", src)
	waitFor(t, "a topic from the text layer", 5*time.Second, func() bool {
		skills, _ := e.db.ListRoomSkills(e.roomID)
		return len(skills) == 1 && skills[0].SkillKey == "paging"
	})
	if body := <-asked; !strings.Contains(body, "walks the page table") || len(asked) != 0 {
		t.Errorf("indexing request (and %d more): %s", len(asked), body)
	}
	if st := e.state(t, "s1"); st.Status != db.SourceIndexConverting {
		t.Errorf("status = %q, want still converting", st.Status)
	}
}
