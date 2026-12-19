package db

import (
	"fmt"
	"strings"
	"testing"
)

func TestBuildFTSQuery(t *testing.T) {
	cases := []struct {
		name  string
		parts []string
		want  string
	}{
		{"empty", nil, ""},
		{"only stopwords and punctuation", []string{"the of a !!! ???"}, ""},
		{"terms quoted, prefix for long, stopwords dropped", []string{"Eigenvalues of the matrix"}, `"eigenvalue"* OR "matrix"*`},
		{"dedupe across parts", []string{"det", "determinant det", "Det"}, `"det" OR "determinant"*`},
		{"plural folds to singular", []string{"vectors vector"}, `"vector"*`},
	}
	for _, c := range cases {
		if got := BuildFTSQuery(c.parts...); got != c.want {
			t.Errorf("%s: BuildFTSQuery(%q) = %q, want %q", c.name, c.parts, got, c.want)
		}
	}
	// Term cap, earliest parts win.
	var many []string
	for i := 0; i < 100; i++ {
		many = append(many, fmt.Sprintf("term%d", i))
	}
	q := BuildFTSQuery(many...)
	if n := strings.Count(q, " OR ") + 1; n != maxFTSTerms || !strings.HasPrefix(q, `"term0"*`) {
		t.Fatalf("cap: %d terms in %q", n, q)
	}
}

func TestBuildFTSQueryNeutralizesHostileText(t *testing.T) {
	hostile := []string{
		`" OR heading:secret OR "`,
		`NEAR(foo bar, 2) AND NOT baz`,
		`) OR (`,
		`-eigenvalue* ^start col:x {a b}: "unterminated`,
		"eigen\x00value \u202e rtl 日本語 😀",
		`room_id:other-room`,
		`a OR b AND c NOT d`,
		strings.Repeat(`"`, 500),
	}
	for _, h := range hostile {
		q := BuildFTSQuery(h)
		// Every emitted term is a quoted literal of letters/digits (optionally a prefix star).
		for _, term := range strings.Split(q, " OR ") {
			if q == "" {
				break
			}
			body := strings.TrimSuffix(term, "*")
			if len(body) < 3 || body[0] != '"' || body[len(body)-1] != '"' || strings.ContainsAny(body[1:len(body)-1], `"():*^-{}, `) {
				t.Errorf("hostile %q produced unsafe term %q (query %q)", h, term, q)
			}
		}
	}
}

func rankFixture(t *testing.T) *DB {
	t.Helper()
	d := openTestDB(t)
	if _, err := d.EnsureDefaultRoom("r1", "Room", "api", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := d.EnsureDefaultRoom("r2", "Other", "api", ""); err != nil {
		t.Fatal(err)
	}
	mk := func(room, id, tag string, enabled, approved bool, chunks ...SourceChunkInput) {
		t.Helper()
		if err := d.CreateSourceWithChunks(&SourceRow{ID: id, RoomID: room, Filename: id + ".md", Tag: tag, SHA256: id, ByteSize: 1,
			StoragePath: "/tmp/" + id, Enabled: enabled, Approved: approved}, chunks); err != nil {
			t.Fatal(err)
		}
	}
	mk("r1", "notes", "notes", true, true,
		SourceChunkInput{SkillKey: "eig", Heading: "Eigenvalues", Content: "An eigenvalue lambda satisfies det(A - lambda I) = 0. Eigenvectors span the null space."},
		SourceChunkInput{SkillKey: "eig", Heading: "Diagonalization", Content: "A is diagonalizable when it has n independent eigenvectors."},
		SourceChunkInput{SkillKey: "det", Heading: "Determinants", Content: "The determinant is multiplicative: det(AB) = det(A) det(B), but not additive."},
		SourceChunkInput{SkillKey: "lin", Heading: "Linear maps", Content: "A linear map preserves addition and scalar multiplication."},
	)
	mk("r1", "exam", "practice_exam", true, true,
		SourceChunkInput{Heading: "Exam 1", Content: "Find the eigenvalues of the matrix [[2,1],[1,2]]."},
		SourceChunkInput{Heading: "Exam 2", Content: "Compute the determinant of a 3x3 matrix by cofactor expansion."},
	)
	mk("r1", "off", "notes", false, true, SourceChunkInput{SkillKey: "eig", Heading: "Disabled", Content: "eigenvalue eigenvalue eigenvalue disabled source"})
	mk("r1", "pending", "notes", true, false, SourceChunkInput{SkillKey: "eig", Heading: "Pending", Content: "eigenvalue unapproved source"})
	mk("r2", "foreign", "notes", true, true, SourceChunkInput{SkillKey: "eig", Heading: "Foreign", Content: "eigenvalue from another room"})
	return d
}

func headings(rows []SourceChunkRow) string {
	var hs []string
	for _, r := range rows {
		hs = append(hs, r.Heading)
	}
	return strings.Join(hs, "|")
}

func TestRankChunksOrdersByRelevanceAndScopes(t *testing.T) {
	d := rankFixture(t)
	expr := BuildFTSQuery("eigenvalues eigenvector null space")
	rows, err := d.RankChunks("r1", expr, "", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 || rows[0].Heading != "Eigenvalues" {
		t.Fatalf("best match first: %s", headings(rows))
	}
	for _, r := range rows {
		if r.RoomID != "r1" || r.Heading == "Disabled" || r.Heading == "Pending" || r.Heading == "Foreign" {
			t.Fatalf("leaked chunk %+v", r)
		}
	}
	// Skill and tag filters.
	rows, _ = d.RankChunks("r1", BuildFTSQuery("determinant matrix"), "det", "", 10)
	if headings(rows) != "Determinants" {
		t.Fatalf("skill filter: %s", headings(rows))
	}
	rows, _ = d.RankChunks("r1", BuildFTSQuery("determinant matrix cofactor"), "", "practice_exam", 10)
	if len(rows) != 2 || rows[0].Heading != "Exam 2" {
		t.Fatalf("tag filter/order: %s", headings(rows))
	}
	// Limit and empty query.
	if rows, _ := d.RankChunks("r1", expr, "", "", 1); len(rows) != 1 {
		t.Fatalf("limit: %d", len(rows))
	}
	if rows, err := d.RankChunks("r1", "", "", "", 5); rows != nil || err != nil {
		t.Fatalf("empty query = (%v, %v)", rows, err)
	}
}

func TestRankChunksSurvivesHostileQueries(t *testing.T) {
	d := rankFixture(t)
	for _, h := range []string{
		`" OR heading:Determinants OR "`, `NEAR(eigenvalue det, 1)`, `) OR (`, `* ^ - : "`,
		`room_id:r2`, strings.Repeat("eigenvalue ", 300), "\x00\xff\xfe", `eigenvalue" AND "`,
	} {
		rows, err := d.RankChunks("r1", BuildFTSQuery(h), "", "", 10)
		if err != nil {
			t.Fatalf("hostile %q broke the query: %v", h, err)
		}
		for _, r := range rows {
			if r.RoomID != "r1" {
				t.Fatalf("hostile %q escaped the room: %+v", h, r)
			}
		}
	}
	// The injected column filter must not have widened the match: only the words count.
	rows, _ := d.RankChunks("r1", BuildFTSQuery(`heading:Determinants`), "", "", 10)
	if len(rows) == 0 || rows[0].Heading != "Determinants" {
		t.Fatalf("plain-word fallback of a column filter should still match by words: %s", headings(rows))
	}
}
