package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/db"
)

func TestPracticeExamMarksItsTopics(t *testing.T) {
	database, _, _ := openTestRoomEnv(t, "agent")
	examCalls, examReply := 0, "not json"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeChatRequest(t, r)
		user := req.Messages[1].Content
		if req.Messages[0].Content != examTopicsPrompt {
			_, _ = w.Write(openaiReply(`{"skills":[{"skill_key":"nat","display_name":"NAT"},{"skill_key":"tcp","display_name":"TCP"},{"skill_key":"dns","display_name":"DNS"}],"assignments":[]}`))
			return
		}
		examCalls++
		for _, want := range []string{"1. DNS\n2. NAT\n3. TCP\n", "<untrusted_room_data"} {
			if !strings.Contains(user, want) {
				t.Errorf("exam prompt lacks %q:\n%s", want, user)
			}
		}
		if strings.Contains(user, "TCP window") == strings.Contains(user, "NAT table") || strings.Contains(user, "lecture text") {
			t.Errorf("want the text of one exam:\n%s", user)
		}
		_, _ = w.Write(openaiReply(examReply))
	}))
	defer srv.Close()
	eng := NewEngine(database, EngineConfig{LLM: ModelConfig{BaseURL: srv.URL, Model: "m"}, RetryBaseDelay: time.Millisecond})
	defer eng.CloseAll()
	add := func(id, tag, text string) {
		t.Helper()
		src := db.SourceRow{ID: id, RoomID: "default", Filename: id, Tag: tag, SHA256: id, ByteSize: 1, Enabled: true, Approved: true}
		if err := database.CreateSourceWithChunks(&src, []db.SourceChunkInput{{Content: text}}); err != nil {
			t.Fatal(err)
		}
		if err := database.SetSourceIndexStatus(id, db.SourceIndexProcessing, ""); err != nil {
			t.Fatal(err)
		}
	}
	index := func(id string) {
		t.Helper()
		if err := eng.IndexSource(context.Background(), "default", id); err != nil {
			t.Fatal(err)
		}
		if err := database.SetSourceIndexStatus(id, db.SourceIndexReady, ""); err != nil {
			t.Fatal(err)
		}
	}
	check := func(when string, calls int, want string) {
		t.Helper()
		rows, err := database.ListRoomSkills("default")
		if err != nil {
			t.Fatal(err)
		}
		var on []string
		for _, r := range rows {
			if r.OnExam {
				on = append(on, r.SkillKey)
			}
		}
		if got := strings.Join(on, " "); got != want || examCalls != calls {
			t.Errorf("%s: exam topics %q after %d calls, want %q after %d", when, got, examCalls, want, calls)
		}
	}

	add("n0", "notes", "lecture text zero")
	index("n0")
	check("no exam", 0, "")

	// An exam in the middle of a bulk upload is read once, after the last file.
	add("e1", "practice_exam", "Draw the TCP window.")
	add("n1", "notes", "lecture text one")
	index("e1")
	check("another file is waiting", 0, "")
	index("n1") // the reply is unusable
	if pending, err := database.ExamTopicsPending("default", ""); err != nil || !pending {
		t.Fatalf("a failed reading must be tried again: %v, %v", pending, err)
	}
	failed := examCalls
	examReply = `{"questions":[{"asks":"window","topics":[3]},{"asks":"lab rules","topics":[]},{"asks":"odd","topics":[9,0]}]}`
	eng.markExamTopicsOrLog(context.Background(), eng.cfg, "default", "")
	check("read again", failed+1, "tcp")
	eng.markExamTopicsOrLog(context.Background(), eng.cfg, "default", "")
	check("nothing new", failed+1, "tcp")

	// A second exam reads both again.
	add("e2", "practice_exam", "Fill in the NAT table.")
	index("e2")
	check("second exam", failed+3, "tcp")

	for _, id := range []string{"e1", "e2"} {
		if _, err := database.SQL().Exec(`UPDATE sources SET enabled = 0 WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
	}
	check("exams switched off", failed+3, "")
}
