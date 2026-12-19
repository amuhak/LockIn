package llm

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/db"
)

// A generated question remembers the source chunks that were in its prompt.
func TestGeneratedQuestionPersistsSourceLinks(t *testing.T) {
	database, _, h := openTestRoomEnv(t, "api")
	joinOnlinePlayer(t, h, "Eve")
	if err := database.CreateSourceWithChunks(&db.SourceRow{
		ID: "src_notes", RoomID: "default", Filename: "notes.md", Tag: "notes",
		SHA256: "aaa", ByteSize: 50, StoragePath: "/tmp/n.md", Enabled: true, Approved: true,
	}, []db.SourceChunkInput{
		{SkillKey: "general", PageRef: "p.1", Heading: "Arithmetic", Content: "Multiplication of 6 and 7 gives 42."},
	}); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q, _ := json.Marshal(map[string]any{
			"title": "Product of six and seven", "skill": "math", "difficulty": 2, "type": "numeric", "timer_sec": 60,
			"prompt":      "Compute 6*7.",
			"explanation": "6*7 = 42",
			"answer":      map[string]any{"value": 42, "expr": "6*7", "tolerance": 0.01},
		})
		_, _ = w.Write(openaiReply(string(q)))
	}))
	defer srv.Close()

	eng := NewEngine(database, EngineConfig{
		LLM:            ModelConfig{BaseURL: srv.URL, Model: "gen"},
		RetryBaseDelay: 2 * time.Millisecond,
	})
	defer eng.CloseAll()
	eng.StartRoom(h)

	var refs []db.BasedOnRef
	waitUntil(t, 4*time.Second, "generated question linked to its source chunk", func() bool {
		var qid int64
		if err := database.SQL().QueryRow(`SELECT question_id FROM question_sources LIMIT 1`).Scan(&qid); err != nil {
			return false
		}
		refs, _ = database.QuestionBasedOn(qid, 3)
		return len(refs) > 0
	})
	if len(refs) != 1 || refs[0].SourceName != "notes.md" || refs[0].Heading != "Arithmetic" || refs[0].Page != "p.1" {
		t.Fatalf("based_on = %+v", refs)
	}
	// Usage counts only questions someone has seen revealed.
	if usage, _ := database.SourceUsageCounts("default"); usage["src_notes"] != 0 {
		t.Fatalf("usage before reveal = %+v", usage)
	}
	if _, err := database.SQL().Exec(`UPDATE questions SET status = 'revealed'`); err != nil {
		t.Fatal(err)
	}
	if usage, _ := database.SourceUsageCounts("default"); usage["src_notes"] != 1 {
		t.Fatalf("usage after reveal = %+v", usage)
	}
}
