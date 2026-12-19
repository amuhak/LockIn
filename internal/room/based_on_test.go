package room

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/amuhak/lockin/internal/db"
)

// based_on names uploaded passages, so it must reach clients only once the question is revealed.
func TestBasedOnOnlyAfterReveal(t *testing.T) {
	database, hub := openTestHub(t, Config{})
	if err := database.CreateSourceWithChunks(&db.SourceRow{
		ID: "s1", RoomID: "default", Filename: "notes.md", Tag: "notes",
		SHA256: "s1", ByteSize: 1, StoragePath: "/tmp/s1", Enabled: true, Approved: true,
	}, []db.SourceChunkInput{
		{Heading: "Steady state", PageRef: "line 3", Content: "alpha"},
		{Heading: "Steady state", PageRef: "line 3", Content: "alpha again"},
		{PageRef: "p.4", Content: "beta"},
		{Heading: "Latency", Content: "gamma"},
		{Heading: "Overflow", Content: "delta"},
	}); err != nil {
		t.Fatal(err)
	}
	chunks, _ := database.GetSourceChunks("s1")
	ids := make([]int64, len(chunks))
	for i, c := range chunks {
		ids[i] = c.ID
	}

	p1, err := hub.Join("Ada")
	if err != nil {
		t.Fatal(err)
	}
	c, _ := hub.SubscribeSSE(p1.ID)
	defer hub.UnsubscribeSSE(c)

	res, err := hub.PushQuestionFromChunks(sampleMCQ("Based", "steady", "Which property holds under steady state conditions in this model?"), ids)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != "active" {
		t.Fatalf("status = %q, want active", res.Status)
	}

	active := hub.Snapshot(p1.ID)
	if active.State != StateActive {
		t.Fatalf("state = %s", active.State)
	}
	if b, _ := json.Marshal(active); strings.Contains(string(b), "based_on") || strings.Contains(string(b), "notes.md") {
		t.Fatalf("active-state payload leaks source links: %s", b)
	}

	if err := hub.LockIn(p1.ID, AnswerInput{Selected: []string{"A"}}); err != nil {
		t.Fatal(err)
	}
	rev := hub.Snapshot(p1.ID)
	if rev.State != StateRevealed {
		t.Fatalf("state = %s, want REVEALED", rev.State)
	}
	b, _ := json.Marshal(rev.Question)
	var dto struct {
		BasedOn []map[string]string `json:"based_on"`
	}
	if err := json.Unmarshal(b, &dto); err != nil {
		t.Fatal(err)
	}
	want := []map[string]string{
		{"source_name": "notes.md", "heading": "Steady state", "page": "line 3"},
		{"source_name": "notes.md", "page": "p.4"},
		{"source_name": "notes.md", "heading": "Latency"},
	}
	if len(dto.BasedOn) != len(want) {
		t.Fatalf("based_on = %v, want %v (deduped, max 3)", dto.BasedOn, want)
	}
	for i := range want {
		for k, v := range want[i] {
			if dto.BasedOn[i][k] != v {
				t.Fatalf("based_on[%d] = %v, want %v", i, dto.BasedOn[i], want[i])
			}
		}
	}

	// History detail of the revealed question carries it as well.
	det, err := hub.GetHistoryDetail(p1.ID, res.ID)
	if err != nil || len(det.Question.BasedOn) != 3 {
		t.Fatalf("history detail based_on = %+v, err %v", det, err)
	}
}

func TestAgentPushedQuestionHasNoBasedOn(t *testing.T) {
	_, hub := openTestHub(t, Config{})
	p1, _ := hub.Join("Ada")
	c, _ := hub.SubscribeSSE(p1.ID)
	defer hub.UnsubscribeSSE(c)
	if _, err := hub.PushQuestion(sampleMCQ("Agent", "steady", "Which property holds under steady state conditions in this model?")); err != nil {
		t.Fatal(err)
	}
	if err := hub.LockIn(p1.ID, AnswerInput{Selected: []string{"A"}}); err != nil {
		t.Fatal(err)
	}
	rev := hub.Snapshot(p1.ID)
	if rev.State != StateRevealed {
		t.Fatalf("state = %s", rev.State)
	}
	if b, _ := json.Marshal(rev.Question); strings.Contains(string(b), "based_on") {
		t.Fatalf("agent-pushed question must omit based_on: %s", b)
	}
}
