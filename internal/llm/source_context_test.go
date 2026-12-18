package llm

import (
	"strings"
	"testing"

	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/mastery"
)

// Retrieved chunks must be injected whole when the ~1,400-token budget allows,
// while still leaving room for the practice-exam excerpt.
func TestBuildSourceContextPromptKeepsChunksWhole(t *testing.T) {
	database, _, _ := openTestRoomEnv(t, "api")

	var notes []db.SourceChunkInput
	bodies := map[string]string{}
	for i, letter := range []string{"x", "y", "z"} {
		body := strings.Repeat(letter, 1990) + " fin."
		bodies[letter] = body
		notes = append(notes, db.SourceChunkInput{SkillKey: "routing", PageRef: "p." + string(rune('1'+i)), Heading: "Routing " + letter, Content: body})
	}
	if err := database.CreateSourceWithChunks(&db.SourceRow{
		ID: "src_notes", RoomID: "default", Filename: "notes.md", Tag: "notes",
		SHA256: "n1", ByteSize: 1, StoragePath: "/tmp/n", Enabled: true, Approved: true,
	}, notes); err != nil {
		t.Fatal(err)
	}
	examBody := strings.Repeat("q", 790) + " fin."
	if err := database.CreateSourceWithChunks(&db.SourceRow{
		ID: "src_exam", RoomID: "default", Filename: "exam.md", Tag: "practice_exam",
		SHA256: "e1", ByteSize: 1, StoragePath: "/tmp/e", Enabled: true, Approved: true,
	}, []db.SourceChunkInput{{PageRef: "p.1", Heading: "Q1", Content: examBody}}); err != nil {
		t.Fatal(err)
	}

	eng := NewEngine(database, EngineConfig{})
	got := eng.buildSourceContextPrompt("default", mastery.TargetRecommendation{SkillKey: "routing", DisplayName: "Routing"})

	if n := len([]rune(got)); n > maxSourceChunkChars {
		t.Fatalf("source context %d chars exceeds budget %d", n, maxSourceChunkChars)
	}
	if !strings.Contains(got, examBody) {
		t.Fatalf("expected whole practice-exam excerpt in prompt")
	}
	whole := 0
	for letter, body := range bodies {
		if strings.Contains(got, strings.Repeat(letter, 50)) {
			if !strings.Contains(got, body) {
				t.Fatalf("skill chunk %q was truncated although the budget fits it", letter)
			}
			whole++
		}
	}
	if whole < 2 {
		t.Fatalf("expected at least 2 whole skill chunks within budget, got %d", whole)
	}
}
