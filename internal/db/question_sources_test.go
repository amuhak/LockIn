package db

import (
	"reflect"
	"testing"
)

func seedSourceWithChunks(t *testing.T, d *DB, id, name string, chunks []SourceChunkInput) []SourceChunkRow {
	t.Helper()
	if err := d.CreateSourceWithChunks(&SourceRow{
		ID: id, RoomID: "default", Filename: name, Tag: "notes",
		SHA256: id, ByteSize: 1, StoragePath: "/tmp/" + id, Enabled: true, Approved: true,
	}, chunks); err != nil {
		t.Fatal(err)
	}
	rows, err := d.GetSourceChunks(id)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func insertLinkedQuestion(t *testing.T, d *DB, title string, chunkIDs []int64) int64 {
	t.Helper()
	id, err := d.InsertQuestion(&QuestionInput{
		RoomID: "default", Status: "revealed", QType: "single", Title: title, DedupSignature: title,
		PayloadJSON: `{}`, SourceChunkIDs: chunkIDs,
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestQuestionSourcesLinksBasedOnAndUsage(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.EnsureDefaultRoom("default", "R", "api", "h"); err != nil {
		t.Fatal(err)
	}
	notes := seedSourceWithChunks(t, d, "s_notes", "notes.md", []SourceChunkInput{
		{Heading: "Eigenvalues", PageRef: "line 1", Content: "a"},
		{Heading: "Eigenvalues", PageRef: "line 1", Content: "a2"}, // same triple: deduped
		{Heading: "Diagonalization", PageRef: "line 9", Content: "b"},
	})
	pdf := seedSourceWithChunks(t, d, "s_pdf", "ch3.pdf", []SourceChunkInput{
		{PageRef: "p.4", Content: "c"},
		{PageRef: "p.5", Content: "d"},
	})
	unused := seedSourceWithChunks(t, d, "s_unused", "unused.md", []SourceChunkInput{{Content: "e"}})
	_ = unused

	// Prompt order: pdf p.4 first, then notes; a missing chunk id is skipped, not an error.
	q1 := insertLinkedQuestion(t, d, "q1", []int64{pdf[0].ID, notes[0].ID, 999999, notes[1].ID, notes[2].ID, pdf[1].ID})
	q2 := insertLinkedQuestion(t, d, "q2", []int64{notes[2].ID})
	pushed := insertLinkedQuestion(t, d, "pushed", nil)

	got, err := d.QuestionBasedOn(q1, 3)
	if err != nil {
		t.Fatal(err)
	}
	want := []BasedOnRef{
		{SourceName: "ch3.pdf", Page: "p.4"},
		{SourceName: "notes.md", Heading: "Eigenvalues", Page: "line 1"},
		{SourceName: "notes.md", Heading: "Diagonalization", Page: "line 9"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("QuestionBasedOn = %+v, want %+v", got, want)
	}
	if all, _ := d.QuestionBasedOn(q1, 0); len(all) != 4 {
		t.Fatalf("unlimited QuestionBasedOn = %+v, want 4 distinct passages", all)
	}
	if none, err := d.QuestionBasedOn(pushed, 3); err != nil || len(none) != 0 {
		t.Fatalf("pushed question: %+v, %v", none, err)
	}

	usage, err := d.SourceUsageCounts("default")
	if err != nil {
		t.Fatal(err)
	}
	if usage["s_notes"] != 2 || usage["s_pdf"] != 1 {
		t.Fatalf("usage = %+v, want notes=2 (distinct questions, not chunks) pdf=1", usage)
	}
	if _, ok := usage["s_unused"]; ok {
		t.Fatalf("unused source must be absent: %+v", usage)
	}

	// Deleting a source removes its links; the other source's links stay.
	if err := d.DeleteSource("default", "s_notes"); err != nil {
		t.Fatal(err)
	}
	usage, _ = d.SourceUsageCounts("default")
	if _, ok := usage["s_notes"]; ok || usage["s_pdf"] != 1 {
		t.Fatalf("usage after delete = %+v", usage)
	}
	got, _ = d.QuestionBasedOn(q1, 3)
	if len(got) != 2 || got[0].SourceName != "ch3.pdf" || got[1].Page != "p.5" {
		t.Fatalf("based_on after delete = %+v", got)
	}
	if rest, _ := d.QuestionBasedOn(q2, 3); len(rest) != 0 {
		t.Fatalf("q2 only used the deleted source: %+v", rest)
	}
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM question_sources WHERE source_id = 's_notes'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("dangling links: %d %v", n, err)
	}
}

func TestReplayReportsOriginalsBasedOn(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.EnsureDefaultRoom("default", "R", "api", "h"); err != nil {
		t.Fatal(err)
	}
	chunks := seedSourceWithChunks(t, d, "s_notes", "notes.md", []SourceChunkInput{
		{Heading: "Eigenvalues", Content: "lambda"},
	})
	orig := insertLinkedQuestion(t, d, "orig", []int64{chunks[0].ID})
	replay, err := d.InsertQuestion(&QuestionInput{
		RoomID: "default", QType: "single", Title: "orig", DedupSignature: "orig-r",
		PayloadJSON: `{}`, IsSpacedReplay: true, SourceQuestionID: &orig,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.QuestionBasedOn(replay, 3)
	if err != nil {
		t.Fatal(err)
	}
	want := []BasedOnRef{{SourceName: "notes.md", Heading: "Eigenvalues"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("replay based_on = %+v, want %+v", got, want)
	}
	usage, err := d.SourceUsageCounts("default")
	if err != nil {
		t.Fatal(err)
	}
	if usage["s_notes"] != 1 {
		t.Fatalf("usage = %d, want 1 (a replay is not a new use)", usage["s_notes"])
	}
}

func TestBasedOnSurvivesReconversionAndCountsOnlyRevealed(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.EnsureDefaultRoom("default", "R", "api", "h"); err != nil {
		t.Fatal(err)
	}
	chunks := seedSourceWithChunks(t, d, "s_pdf", "ch3.pdf", []SourceChunkInput{
		{PageRef: "p.4", Content: "text layer"},
	})
	seen := insertLinkedQuestion(t, d, "seen", []int64{chunks[0].ID})
	if _, err := d.InsertQuestion(&QuestionInput{
		RoomID: "default", Status: "buffered", QType: "single", Title: "queued", DedupSignature: "queued",
		PayloadJSON: `{}`, SourceChunkIDs: []int64{chunks[0].ID},
	}); err != nil {
		t.Fatal(err)
	}

	// Vision conversion finishing replaces every chunk of the source.
	if err := d.ReplaceSourceContent("default", "s_pdf", SourceContent{
		Markdown: "# Vision", Chunks: []SourceChunkInput{{Heading: "Vision", PageRef: "p.4", Content: "vision md"}},
	}); err != nil {
		t.Fatal(err)
	}
	got, err := d.QuestionBasedOn(seen, 3)
	if err != nil {
		t.Fatal(err)
	}
	if want := []BasedOnRef{{SourceName: "ch3.pdf", Page: "p.4"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("based_on after reconversion = %+v, want %+v", got, want)
	}
	usage, err := d.SourceUsageCounts("default")
	if err != nil {
		t.Fatal(err)
	}
	if usage["s_pdf"] != 1 {
		t.Fatalf("usage = %d, want 1 (survives reconversion; buffered question not counted)", usage["s_pdf"])
	}
}

func TestBasedOnDropsHeadingThatRepeatsFilename(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.EnsureDefaultRoom("default", "R", "api", "h"); err != nil {
		t.Fatal(err)
	}
	chunks := seedSourceWithChunks(t, d, "s_cof", "Cofactors.md", []SourceChunkInput{
		{Heading: "Cofactors.md", PageRef: "line 1", Content: "C_ij"},
	})
	q := insertLinkedQuestion(t, d, "q", []int64{chunks[0].ID})
	got, err := d.QuestionBasedOn(q, 3)
	if err != nil {
		t.Fatal(err)
	}
	if want := []BasedOnRef{{SourceName: "Cofactors.md", Page: "line 1"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("based_on = %+v, want %+v", got, want)
	}
}

// Passages that only filled up the prompt are not named when one on the topic itself was there.
func TestBasedOnNamesThePassagesOnTheTopic(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.EnsureDefaultRoom("default", "R", "api", "h"); err != nil {
		t.Fatal(err)
	}
	c := seedSourceWithChunks(t, d, "s", "n.md", []SourceChunkInput{
		{Heading: "Tries", Content: "a", SkillKey: "tries"}, {Heading: "BFS", Content: "b", SkillKey: "bfs"}})
	ask := func(skill string, chunks ...int64) []BasedOnRef {
		id, err := d.InsertQuestion(&QuestionInput{RoomID: "default", Status: "revealed", QType: "single", Title: skill,
			SkillKey: skill, DedupSignature: skill, PayloadJSON: `{}`, SourceChunkIDs: chunks})
		if err != nil {
			t.Fatal(err)
		}
		got, err := d.QuestionBasedOn(id, 3)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := ask("tries", c[1].ID, c[0].ID); len(got) != 1 || got[0].Heading != "Tries" {
		t.Errorf("based on %+v, want only Tries", got)
	}
	if got := ask("heaps", c[1].ID, c[0].ID); len(got) != 2 {
		t.Errorf("no passage on the topic: based on %+v, want both", got)
	}
	if got, err := d.QuestionMaterial(1); err != nil || !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("material = %q, %v; want the passage on the topic first", got, err)
	}
	perFile, err := d.CountQuestionsByFile("default")
	if err != nil || perFile["tries"] != 1 || perFile["bfs"] != 1 {
		t.Errorf("questions by file = %v, %v; want 1 for both topics of the file", perFile, err)
	}
	// One question on tries: its passage counts half for both topics that share it.
	if err := d.SetChunkSkills(c[0].ID, []string{"tries", "graphs"}); err != nil {
		t.Fatal(err)
	}
	fresh, err := d.FreshPassagesBySkill("default")
	if want := map[string]float64{"tries": 0.5, "graphs": 0.5, "bfs": 1}; err != nil || !reflect.DeepEqual(fresh, want) {
		t.Errorf("fresh passages = %v, %v; want %v", fresh, err, want)
	}
}

func TestRecentAnswers(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.EnsureDefaultRoom("default", "R", "api", "h"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.sql.Exec(`INSERT INTO users (id, display_name, created_at) VALUES ('u', 'U', 0)`); err != nil {
		t.Fatal(err)
	}
	for i, status := range []string{"revealed", "revealed", "revealed", "revealed", "flushed"} {
		id := insertLinkedQuestion(t, d, status+string(rune('a'+i)), nil)
		if _, err := d.sql.Exec(`UPDATE questions SET status=?, seq_num=?, difficulty=?, skill_key='k', is_spaced_replay=? WHERE id=?`, status, i+1, i+1, i == 2, id); err != nil {
			t.Fatal(err)
		}
		if _, err := d.sql.Exec(`INSERT INTO submissions (question_id,user_id,answer_json,score,submitted_at) VALUES (?,'u','{}',1,0)`, id); err != nil {
			t.Fatal(err)
		}
	}
	got, err := d.RecentAnswers("default", 2)
	want := []AnswerRow{{"u", "k", 2, 1}, {"u", "k", 4, 1}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("RecentAnswers = %+v, %v; want %+v", got, err, want)
	}
}
