package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/amuhak/lockin/internal/db"
)

var chunkIDRe = regexp.MustCompile(`chunk_id=(\d+)`)

func seedIndexSource(t *testing.T, database *db.DB, sourceID string, n int) {
	t.Helper()
	inputs := make([]db.SourceChunkInput, 0, n)
	for i := range n {
		inputs = append(inputs, db.SourceChunkInput{
			PageRef: fmt.Sprintf("p.%d", i+1),
			Heading: fmt.Sprintf("Section %d", i+1),
			Content: fmt.Sprintf("Body text for section %d about routing.", i+1),
		})
	}
	if err := database.CreateSourceWithChunks(&db.SourceRow{
		ID: sourceID, RoomID: "default", Filename: sourceID + ".md", Tag: "notes",
		SHA256: sourceID, ByteSize: 1, StoragePath: "/tmp/" + sourceID, Enabled: true, Approved: true,
	}, inputs); err != nil {
		t.Fatalf("CreateSourceWithChunks: %v", err)
	}
}

// A large source must be classified in bounded batches (not one call whose JSON
// reply truncates), and skills created by earlier batches must be offered to later ones.
func TestIndexSourceBatchesLargeSources(t *testing.T) {
	database, _, _ := openTestRoomEnv(t, "api")
	const total = 95
	seedIndexSource(t, database, "src_big", total)

	var mu sync.Mutex
	var batchSizes []int
	var prompts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeChatRequest(t, r)
		userMsg := req.Messages[len(req.Messages)-1].Content
		matches := chunkIDRe.FindAllStringSubmatch(userMsg, -1)
		if len(matches) == 0 { // the call that orders the finished topics
			_, _ = w.Write(openaiReply("{}"))
			return
		}

		mu.Lock()
		call := len(batchSizes)
		batchSizes = append(batchSizes, len(matches))
		prompts = append(prompts, userMsg)
		mu.Unlock()

		key := fmt.Sprintf("topic_batch_%d", call)
		var assignments []map[string]any
		for _, m := range matches {
			id, _ := strconv.ParseInt(m[1], 10, 64)
			assignments = append(assignments, map[string]any{"chunk_id": id, "skill_keys": []string{key}})
		}
		resp, _ := json.Marshal(map[string]any{
			"skills":      []map[string]string{{"skill_key": key, "display_name": key}},
			"assignments": assignments,
		})
		_, _ = w.Write(openaiReply(string(resp)))
	}))
	defer srv.Close()

	eng := NewEngine(database, EngineConfig{LLM: ModelConfig{BaseURL: srv.URL, Model: "indexer"}})
	if err := eng.IndexSource(context.Background(), "default", "src_big"); err != nil {
		t.Fatalf("IndexSource: %v", err)
	}

	if want := (total + indexSourceBatchSize - 1) / indexSourceBatchSize; len(batchSizes) != want {
		t.Fatalf("expected %d batched calls for %d chunks, got %d (%v)", want, total, len(batchSizes), batchSizes)
	}
	sum := 0
	for _, n := range batchSizes {
		if n > indexSourceBatchSize {
			t.Fatalf("batch of %d chunks exceeds limit %d", n, indexSourceBatchSize)
		}
		sum += n
	}
	if sum != total {
		t.Fatalf("expected every chunk sent exactly once (%d), got %d", total, sum)
	}
	if !strings.Contains(prompts[1], "topic_batch_0") || !strings.Contains(prompts[2], "topic_batch_1") {
		t.Fatalf("later batches must see skills created by earlier batches")
	}

	chunks, err := database.GetSourceChunks("src_big")
	if err != nil {
		t.Fatalf("GetSourceChunks: %v", err)
	}
	for _, c := range chunks {
		if c.SkillKey == "" {
			t.Fatalf("chunk %d left unassigned", c.ID)
		}
	}
}

// A chunk is read to its end and can teach several topics, each of which then finds it.
func TestIndexSourceFindsEveryTopicOfAChunk(t *testing.T) {
	database, _, _ := openTestRoomEnv(t, "api")
	text := strings.Repeat("Longest prefix matching picks the most specific route. ", 30) + "Poisoned reverse stops small loops."
	if err := database.CreateSourceWithChunks(&db.SourceRow{
		ID: "src", RoomID: "default", Filename: "a.md", Tag: "notes", SHA256: "src", ByteSize: 1, StoragePath: "/tmp/a", Enabled: true, Approved: true,
	}, []db.SourceChunkInput{{Heading: "Routing", Content: text}}); err != nil {
		t.Fatal(err)
	}
	chunks, _ := database.GetSourceChunks("src")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeChatRequest(t, r)
		if !strings.Contains(req.Messages[1].Content, "Poisoned reverse") {
			t.Error("the end of the chunk was cut off")
		}
		_, _ = w.Write(openaiReply(fmt.Sprintf(`{"skills":[{"skill_key":"lpm","display_name":"Longest Prefix Matching"},{"skill_key":"poisoned_reverse","display_name":"Poisoned Reverse"}],
			"assignments":[{"chunk_id":%d,"skill_keys":["lpm","poisoned_reverse","lpm"]}]}`, chunks[0].ID)))
	}))
	defer srv.Close()
	eng := NewEngine(database, EngineConfig{LLM: ModelConfig{BaseURL: srv.URL, Model: "indexer"}})
	for range 2 { // reading a file again changes nothing
		if err := eng.IndexSource(context.Background(), "default", "src"); err != nil {
			t.Fatal(err)
		}
	}
	if skills, _ := database.ListRoomSkills("default"); len(skills) != 2 {
		t.Fatalf("topics = %+v, want 2", skills)
	}
	for _, key := range []string{"lpm", "poisoned_reverse"} {
		if got, err := database.ListChunksBySkill("default", key, 5); err != nil || len(got) != 1 {
			t.Fatalf("chunks teaching %s = %+v, %v", key, got, err)
		}
		if got, err := database.RankChunks("default", db.BuildFTSQuery("reverse"), key, "", 5); err != nil || len(got) != 1 {
			t.Fatalf("ranked chunks teaching %s = %+v, %v", key, got, err)
		}
	}
	if n, err := database.FreshPassagesBySkill("default"); err != nil || n["lpm"] != 1 || n["poisoned_reverse"] != 1 {
		t.Fatalf("fresh passages per topic = %v, %v, want 1 each", n, err)
	}
	files, err := database.CountQuestionsByFile("default")
	if _, ok := files["poisoned_reverse"]; err != nil || !ok {
		t.Fatalf("a second topic belongs to no file: %v, %v", files, err)
	}
}

// A failed batch is retried as two halves; a half that still fails must be reported,
// and must not discard the other batches' work.
func TestIndexSourceReportsBatchFailureAndKeepsOtherBatches(t *testing.T) {
	database, _, _ := openTestRoomEnv(t, "api")
	seedIndexSource(t, database, "src_partial", 2*indexSourceBatchSize)
	seeded, _ := database.GetSourceChunks("src_partial")
	poison := fmt.Sprintf("chunk_id=%d ", seeded[0].ID)

	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeChatRequest(t, r)
		mu.Lock()
		calls++
		mu.Unlock()
		if strings.Contains(req.Messages[len(req.Messages)-1].Content, poison) {
			_, _ = w.Write(openaiReply("I could not classify these chunks."))
			return
		}
		var assignments []map[string]any
		for _, m := range chunkIDRe.FindAllStringSubmatch(req.Messages[len(req.Messages)-1].Content, -1) {
			id, _ := strconv.ParseInt(m[1], 10, 64)
			assignments = append(assignments, map[string]any{"chunk_id": id, "skill_keys": []string{"routing"}})
		}
		resp, _ := json.Marshal(map[string]any{"assignments": assignments})
		_, _ = w.Write(openaiReply(string(resp)))
	}))
	defer srv.Close()

	eng := NewEngine(database, EngineConfig{LLM: ModelConfig{BaseURL: srv.URL, Model: "indexer"}})
	err := eng.IndexSource(context.Background(), "default", "src_partial")
	if err == nil {
		t.Fatalf("expected IndexSource to report the failed batch")
	}
	half := indexSourceBatchSize / 2
	if !strings.Contains(err.Error(), fmt.Sprintf("chunks 1-%d ", half)) {
		t.Fatalf("expected error to name the failed chunk range, got %v", err)
	}

	chunks, _ := database.GetSourceChunks("src_partial")
	assigned := 0
	for _, c := range chunks {
		if c.SkillKey == "routing" {
			assigned++
		}
	}
	if want := 2*indexSourceBatchSize - half; assigned != want {
		t.Fatalf("expected %d chunks assigned (all but the failing half), got %d", want, assigned)
	}
	if calls != 4 { // batch 1, its two halves, batch 2
		t.Fatalf("expected 4 LLM calls, got %d", calls)
	}
}

// Boilerplate gets no topic: an empty key leaves the chunk unassigned and adds no skill.
func TestIndexSourceSkipsUntestableChunks(t *testing.T) {
	database, _, _ := openTestRoomEnv(t, "api")
	seedIndexSource(t, database, "src_mix", 2)
	chunks, err := database.GetSourceChunks("src_mix")
	if err != nil {
		t.Fatal(err)
	}
	var system string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeChatRequest(t, r)
		system = req.Messages[0].Content
		body, _ := json.Marshal(map[string]any{
			"skills": []map[string]any{{"skill_key": "", "display_name": "None"}, {"skill_key": "routing", "display_name": "Routing"}},
			"assignments": []map[string]any{
				{"chunk_id": chunks[0].ID, "skill_keys": []string{""}},
				{"chunk_id": chunks[1].ID, "skill_keys": []string{"routing"}},
			},
		})
		_, _ = w.Write(openaiReply(string(body)))
	}))
	defer srv.Close()
	engine := NewEngine(database, EngineConfig{LLM: ModelConfig{BaseURL: srv.URL, Model: "indexer"}})
	if err := engine.IndexSource(context.Background(), "default", "src_mix"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(system, "gets an empty list") {
		t.Fatal("prompt does not allow a chunk without a topic")
	}
	skills, err := database.ListRoomSkills("default")
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 1 || skills[0].SkillKey != "routing" {
		t.Fatalf("skills: %+v, want only routing", skills)
	}
	chunks, _ = database.GetSourceChunks("src_mix")
	if chunks[0].SkillKey != "" || chunks[1].SkillKey != "routing" {
		t.Fatalf("chunk skills: %q %q", chunks[0].SkillKey, chunks[1].SkillKey)
	}
}
