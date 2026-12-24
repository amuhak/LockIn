package llm

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/db"
)

func TestTopicsAreStagedOnce(t *testing.T) {
	database, _, _ := openTestRoomEnv(t, "agent")
	calls, reply := 0, "not json"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if req := decodeChatRequest(t, r); !strings.Contains(req.Messages[1].Content, "\n8. Topic 7\n") {
			t.Errorf("prompt:\n%s", req.Messages[1].Content)
		}
		_, _ = w.Write(openaiReply(reply))
	}))
	defer srv.Close()
	cfg := EngineConfig{LLM: ModelConfig{BaseURL: srv.URL, Model: "m"}, RetryBaseDelay: time.Millisecond}
	eng := NewEngine(database, cfg)
	defer eng.CloseAll()
	add := func(from, to int) {
		var rows []db.RoomSkillRow
		for i := from; i < to; i++ {
			rows = append(rows, db.RoomSkillRow{SkillKey: fmt.Sprintf("t%02d", i), DisplayName: fmt.Sprintf("Topic %d", i)})
		}
		if err := database.UpsertRoomSkillsMergeOnly("default", rows); err != nil {
			t.Fatal(err)
		}
	}
	stages := func() (out string) {
		rows, err := database.ListRoomSkills("default")
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			out += fmt.Sprint(r.Stage)
		}
		return out
	}

	add(0, minStagedTopics-1)
	if err := eng.stageTopics(context.Background(), cfg, "default"); err != nil || calls != 0 {
		t.Fatalf("a small room needs no order: %d calls, %v", calls, err)
	}
	add(7, 8)
	if err := eng.stageTopics(context.Background(), cfg, "default"); err == nil || stages() != "00000000" {
		t.Fatalf("an unusable reply must leave the topics unrated: %s, %v", stages(), err)
	}
	reply = `{"1":1,"2":3,"3":2,"4":7,"6":1,"7":1,"8":3}`
	if err := eng.stageTopics(context.Background(), cfg, "default"); err != nil || stages() != "13222113" {
		t.Fatalf("stages %s, %v", stages(), err)
	}
	calls = 0
	if err := eng.stageTopics(context.Background(), cfg, "default"); err != nil || calls != 0 {
		t.Fatalf("rated topics were rated again: %d calls, %v", calls, err)
	}
}
