package library

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestChunkMarkdownSplitsAtHeadings(t *testing.T) {
	body := strings.Repeat("Words about the topic. ", 40) // ~920 chars
	md := "# Course\n\nintro line\n\n## Alpha\n\n" + body + "\n\n## Beta\n\n" + body + "\n\n## Gamma\n\n" + body + "\n"
	chunks := ChunkMarkdown(md, 2200, "notes.md")
	if len(chunks) < 2 {
		t.Fatalf("expected several chunks, got %d", len(chunks))
	}
	for i, c := range chunks {
		if len(c.Content) > 2200 {
			t.Errorf("chunk %d is %d chars, over the 2200 bound", i, len(c.Content))
		}
		if i > 0 && !strings.HasPrefix(c.Content, "## ") {
			t.Errorf("chunk %d does not start at a heading: %.40q", i, c.Content)
		}
	}
	if chunks[0].Heading != "Course" {
		t.Errorf("first heading = %q", chunks[0].Heading)
	}
	if chunks[0].PageRef != "line 1" {
		t.Errorf("first page ref = %q", chunks[0].PageRef)
	}
}

func TestChunkMarkdownKeepsTablesWhole(t *testing.T) {
	var rows []string
	rows = append(rows, "| Name | Value |", "| --- | --- |")
	for i := 0; i < 70; i++ { // ~1.7k+ chars of table
		rows = append(rows, fmt.Sprintf("| row number %d | value %d |", i, i*i))
	}
	table := strings.Join(rows, "\n")
	if len(table) < 1500 {
		t.Fatalf("test table too small: %d", len(table))
	}
	md := "## T\n\n" + strings.Repeat("filler text ", 60) + "\n\n" + table + "\n\n" + strings.Repeat("after text ", 60)
	chunks := ChunkMarkdown(md, 2200, "doc")
	holders := 0
	for _, c := range chunks {
		n := strings.Count(c.Content, "| row number")
		if n > 0 {
			holders++
			if n != 70 {
				t.Fatalf("table split: chunk holds %d of 70 rows", n)
			}
			if !strings.Contains(c.Content, "| --- | --- |") {
				t.Error("separator row separated from rows")
			}
		}
	}
	if holders != 1 {
		t.Fatalf("table spread over %d chunks", holders)
	}
}

func TestChunkMarkdownKeepsFencesAndMathWhole(t *testing.T) {
	code := "```python\n" + strings.Repeat("x = 1\n\n# not a heading\n\n", 60) + "```"
	math := "$$\n\\begin{aligned}\n" + strings.Repeat("a &= b \\\\\n\n", 50) + "\\end{aligned}\n$$"
	md := "# Doc\n\n" + strings.Repeat("lead ", 100) + "\n\n" + code + "\n\n" + strings.Repeat("mid ", 100) + "\n\n" + math + "\n\n" + strings.Repeat("tail ", 100)
	chunks := ChunkMarkdown(md, 1000, "doc")

	var codeChunks, mathChunks int
	for _, c := range chunks {
		if strings.Contains(c.Content, "```python") {
			codeChunks++
			if strings.Count(c.Content, "```") != 2 {
				t.Errorf("fence not intact in chunk: %d fences", strings.Count(c.Content, "```"))
			}
			if strings.Count(c.Content, "x = 1") != 60 {
				t.Errorf("code lost lines: %d", strings.Count(c.Content, "x = 1"))
			}
		}
		if strings.Contains(c.Content, "\\begin{aligned}") {
			mathChunks++
			if strings.Count(c.Content, "$$") != 2 || !strings.Contains(c.Content, "\\end{aligned}") {
				t.Errorf("math block split: %q", c.Content[:60])
			}
		}
		// A "# not a heading" line inside a fence must not start a section.
		if strings.HasPrefix(c.Content, "# not a heading") {
			t.Error("heading detected inside a code fence")
		}
	}
	if codeChunks != 1 || mathChunks != 1 {
		t.Errorf("code in %d chunks, math in %d chunks; want 1 each", codeChunks, mathChunks)
	}
}

func TestChunkMarkdownOnelineMathAndStrayDollars(t *testing.T) {
	md := "Cost is $$5 and $$ here.\n\n$$ E = mc^2 $$\n\nplain\n"
	chunks := ChunkMarkdown(md, 2200, "d")
	if len(chunks) != 1 || !strings.Contains(chunks[0].Content, "$$ E = mc^2 $$") {
		t.Fatalf("chunks = %+v", chunks)
	}
	// A "$$" with no closing partner must not swallow the rest of the document into a block.
	md = "$$ opens but never closes\n\n" + strings.Repeat("paragraph. ", 200) + "\n\n" + strings.Repeat("more. ", 200)
	chunks = ChunkMarkdown(md, 1000, "d")
	if len(chunks) < 2 {
		t.Fatalf("stray $$ swallowed the document: %d chunks", len(chunks))
	}
}

func TestChunkMarkdownPageMarkers(t *testing.T) {
	md := VisionPagesMarkdown([]string{"# One\n\nfirst page text", "second page text", "", "fourth page text"})
	if strings.Contains(md, "page 3") {
		t.Fatalf("blank page should be skipped:\n%s", md)
	}
	chunks := ChunkMarkdown(md, 2200, "x.pdf")
	if len(chunks) != 1 {
		t.Fatalf("got %d chunks", len(chunks))
	}
	if chunks[0].PageRef != "p.1-4" {
		t.Errorf("page ref = %q, want p.1-4", chunks[0].PageRef)
	}
	if strings.Contains(chunks[0].Content, "<!--") {
		t.Errorf("page markers leaked into chunk content: %q", chunks[0].Content)
	}

	// Big pages: each chunk refers to the page it sits on.
	big := strings.Repeat("sentence about vectors. ", 60)
	md = VisionPagesMarkdown([]string{"## A\n\n" + big, "## B\n\n" + big, "## C\n\n" + big})
	chunks = ChunkMarkdown(md, 1500, "x.pdf")
	if len(chunks) < 3 {
		t.Fatalf("got %d chunks", len(chunks))
	}
	if chunks[0].PageRef != "p.1" || chunks[len(chunks)-1].PageRef != "p.3" {
		t.Errorf("refs = %q ... %q", chunks[0].PageRef, chunks[len(chunks)-1].PageRef)
	}
}

func TestChunkMarkdownHugeAtomicBlocksAreBounded(t *testing.T) {
	code := "```go\n" + strings.Repeat("fmt.Println(\"line\")\n", 2000) + "```"
	chunks := ChunkMarkdown("# big.go\n\n"+code, 2200, "big.go")
	if len(chunks) < 5 {
		t.Fatalf("giant fence should be split, got %d chunks", len(chunks))
	}
	for i, c := range chunks {
		if strings.Count(c.Content, "```")%2 != 0 {
			t.Errorf("chunk %d has an unbalanced fence", i)
		}
		if len(c.Content) > 2200+200 {
			t.Errorf("chunk %d too large: %d", i, len(c.Content))
		}
	}
}

func TestChunkMarkdownNoHeadingOnlyChunks(t *testing.T) {
	md := "# Title\n\n## Sub\n\n" + strings.Repeat("a ", 1500)
	for _, c := range ChunkMarkdown(md, 1000, "d") {
		if strings.TrimSpace(strings.Trim(strings.TrimSpace(c.Content), "# ")) == "" || c.Content == "# Title\n\n## Sub" {
			t.Errorf("heading-only chunk %q", c.Content)
		}
	}
}

func TestConvertTextAndCode(t *testing.T) {
	ctx := context.Background()
	c, err := Convert(ctx, "notes.md", []byte("# Eigen\r\nAv = \\lambda v\r\n"), nil, ExtractionConfig{})
	if err != nil || c.Kind != KindText || c.Markdown != "# Eigen\nAv = \\lambda v\n" {
		t.Fatalf("md: %+v %v", c, err)
	}
	c, err = Convert(ctx, "a.go", []byte("package main\n// ``` in a comment\n"), nil, ExtractionConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(c.Markdown, "# a.go\n\n````go\npackage main") || !strings.HasSuffix(c.Markdown, "\n````\n") {
		t.Fatalf("code markdown = %q", c.Markdown)
	}
	c, err = Convert(ctx, "pic.png", []byte("\x89PNG..."), nil, ExtractionConfig{})
	if err != nil || c.Kind != KindImage || c.ImageMIME != "image/png" || c.Markdown != "" {
		t.Fatalf("image: %+v %v", c, err)
	}
	c, err = Convert(ctx, "x.pdf", []byte("%PDF"), []byte(`[{"page":2,"text":"hello"},{"page":3,"text":""},{"page":4,"text":"world"}]`), ExtractionConfig{})
	if err != nil || c.Kind != KindPDF || c.EmptyPagesSkipped != 1 {
		t.Fatalf("pdf: %+v %v", c, err)
	}
	if c.Markdown != "<!-- page 2 -->\n\nhello\n\n<!-- page 4 -->\n\nworld\n" {
		t.Errorf("pdf markdown = %q", c.Markdown)
	}
	if _, err := Convert(ctx, "x.exe", []byte("MZ"), nil, ExtractionConfig{}); err == nil || !strings.HasPrefix(err.Error(), "unsupported file type") {
		t.Errorf("unsupported error = %v", err)
	}
}

const docxHead = `<?xml version="1.0" encoding="UTF-8"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>`
const docxTail = `</w:body></w:document>`

func TestDOCXToMarkdown(t *testing.T) {
	doc := docxHead +
		`<w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>Networks</w:t></w:r></w:p>` +
		`<w:p><w:r><w:t xml:space="preserve">Plain, </w:t></w:r><w:r><w:rPr><w:b/></w:rPr><w:t>bold</w:t></w:r><w:r><w:t xml:space="preserve"> and </w:t></w:r><w:r><w:rPr><w:i/></w:rPr><w:t xml:space="preserve">italic </w:t></w:r><w:r><w:t>costs $5 * 2.</w:t></w:r></w:p>` +
		`<w:p><w:pPr><w:pStyle w:val="Heading2"/></w:pPr><w:r><w:t>Layers</w:t></w:r></w:p>` +
		`<w:p><w:pPr><w:numPr><w:ilvl w:val="0"/><w:numId w:val="1"/></w:numPr></w:pPr><w:r><w:t>Link</w:t></w:r></w:p>` +
		`<w:p><w:pPr><w:numPr><w:ilvl w:val="1"/><w:numId w:val="1"/></w:numPr></w:pPr><w:r><w:t>Ethernet</w:t></w:r></w:p>` +
		`<w:p><w:pPr><w:numPr><w:ilvl w:val="0"/><w:numId w:val="2"/></w:numPr></w:pPr><w:r><w:t>First</w:t></w:r></w:p>` +
		`<w:p><w:pPr><w:numPr><w:ilvl w:val="0"/><w:numId w:val="2"/></w:numPr></w:pPr><w:r><w:t>Second</w:t></w:r></w:p>` +
		`<w:tbl><w:tr><w:tc><w:p><w:r><w:t>Layer</w:t></w:r></w:p></w:tc><w:tc><w:p><w:r><w:t>PDU | unit</w:t></w:r></w:p></w:tc></w:tr>` +
		`<w:tr><w:tc><w:p><w:r><w:t>3</w:t></w:r></w:p></w:tc><w:tc><w:p><w:r><w:t>Packet</w:t></w:r></w:p></w:tc></w:tr></w:tbl>` +
		`<w:p><w:r><w:t>After the table.</w:t></w:r></w:p>` + docxTail
	numbering := `<?xml version="1.0"?><w:numbering xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">` +
		`<w:abstractNum w:abstractNumId="0"><w:lvl w:ilvl="0"><w:numFmt w:val="bullet"/></w:lvl><w:lvl w:ilvl="1"><w:numFmt w:val="bullet"/></w:lvl></w:abstractNum>` +
		`<w:abstractNum w:abstractNumId="1"><w:lvl w:ilvl="0"><w:numFmt w:val="decimal"/></w:lvl></w:abstractNum>` +
		`<w:num w:numId="1"><w:abstractNumId w:val="0"/></w:num><w:num w:numId="2"><w:abstractNumId w:val="1"/></w:num></w:numbering>`
	raw := buildSyntheticDOCX(t, doc, map[string][]byte{"word/numbering.xml": []byte(numbering)})

	got, err := DOCXToMarkdown(raw)
	if err != nil {
		t.Fatal(err)
	}
	want := "# Networks\n\n" +
		"Plain, **bold** and *italic* costs \\$5 \\* 2.\n\n" +
		"## Layers\n\n" +
		"- Link\n  - Ethernet\n1. First\n1. Second\n\n" +
		"| Layer | PDU \\| unit |\n| --- | --- |\n| 3 | Packet |\n\n" +
		"After the table.\n"
	if got != want {
		t.Errorf("docx markdown:\n%s\nwant:\n%s", got, want)
	}

	if _, err := DOCXToMarkdown(buildSyntheticDOCX(t, docxHead+docxTail, nil)); err == nil {
		t.Error("empty docx should error")
	}
}

func TestPPTXToMarkdown(t *testing.T) {
	slide := func(body string) string {
		return `<?xml version="1.0"?><p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"><p:cSld><p:spTree>` + body + `</p:spTree></p:cSld></p:sld>`
	}
	titleSp := func(text string) string {
		return `<p:sp><p:nvSpPr><p:nvPr><p:ph type="title"/></p:nvPr></p:nvSpPr><p:txBody><a:p><a:r><a:t>` + text + `</a:t></a:r></a:p></p:txBody></p:sp>`
	}
	bodySp := func(paras ...string) string {
		s := `<p:sp><p:nvSpPr><p:nvPr><p:ph idx="1"/></p:nvPr></p:nvSpPr><p:txBody>`
		for i := 0; i+1 < len(paras); i += 2 {
			s += `<a:p><a:pPr lvl="` + paras[i] + `"/><a:r><a:t>` + paras[i+1] + `</a:t></a:r></a:p>`
		}
		return s + `</p:txBody></p:sp>`
	}
	raw := buildSyntheticPPTX(t, map[string]string{
		"ppt/slides/slide2.xml":  slide(`<p:sp><p:txBody><a:p><a:r><a:t>Untitled intro</a:t></a:r></a:p><a:p><a:r><a:t>detail</a:t></a:r></a:p></p:txBody></p:sp>`),
		"ppt/slides/slide1.xml":  slide(titleSp("TCP &amp; UDP") + bodySp("0", "Reliable stream", "1", "Retransmits", "2", "Timers", "0", "UDP: datagrams")),
		"ppt/slides/slide10.xml": slide(titleSp("Table") + `<a:tbl><a:tr><a:tc><a:txBody><a:p><a:r><a:t>k</a:t></a:r></a:p></a:txBody></a:tc><a:tc><a:txBody><a:p><a:r><a:t>v</a:t></a:r></a:p></a:txBody></a:tc></a:tr><a:tr><a:tc><a:txBody><a:p><a:r><a:t>1</a:t></a:r></a:p></a:txBody></a:tc><a:tc><a:txBody><a:p><a:r><a:t>2</a:t></a:r></a:p></a:txBody></a:tc></a:tr></a:tbl>`),
		"ppt/slides/slide3.xml":  slide(``),
	}, nil)
	got, err := PPTXToMarkdown(raw)
	if err != nil {
		t.Fatal(err)
	}
	want := "<!-- slide 1 -->\n\n## TCP & UDP\n\n- Reliable stream\n  - Retransmits\n    - Timers\n- UDP: datagrams\n\n" +
		"<!-- slide 2 -->\n\n## Untitled intro\n\n- detail\n\n" +
		"<!-- slide 10 -->\n\n## Table\n\n| k | v |\n| --- | --- |\n| 1 | 2 |\n"
	if got != want {
		t.Errorf("pptx markdown:\n%s\nwant:\n%s", got, want)
	}
	if n := strings.Count(got, "\n## "); n != 3 {
		t.Errorf("want one ## section per slide, got %d", n)
	}
	chunks := ChunkMarkdown(got, 2200, "deck.pptx")
	if len(chunks) != 1 || chunks[0].PageRef != "slide 1-10" {
		t.Errorf("pptx chunks = %+v", chunks)
	}
}

// maxChunk is the largest chunk the chunker may emit for any input: the hard cap on one unit
// plus the headings glued to it.
const maxChunk = 8*2200 + 2200

func assertBoundedChunks(t *testing.T, chunks []Chunk) {
	t.Helper()
	for i, c := range chunks {
		if len(c.Content) > maxChunk {
			t.Fatalf("chunk %d is %d bytes, over the hard cap %d", i, len(c.Content), maxChunk)
		}
	}
}

func TestChunkMarkdownEndlessHeadingsAreBounded(t *testing.T) {
	md := strings.Repeat("# h\n", 500_000) // 2 MB of heading lines, no body
	start := time.Now()
	chunks := ChunkMarkdown(md, 2200, "d")
	if len(chunks) < 1000 {
		t.Fatalf("heading lines were glued into %d chunks", len(chunks))
	}
	assertBoundedChunks(t, chunks)
	if d := time.Since(start); d > 30*time.Second { // generous: the race detector is ~20x slower
		t.Errorf("took %s", d)
	}
	// One enormous heading line is split too.
	assertBoundedChunks(t, ChunkMarkdown("# "+strings.Repeat("x", 2<<20), 2200, "d"))
}

func TestChunkMarkdownUnclosedOrHugeMathCannotSwallowDocument(t *testing.T) {
	// An unclosed $$ block that runs to the end of the document...
	md := "$$\nopen\n" + strings.Repeat("line of text that is not math at all\n", 50_000)
	assertBoundedChunks(t, ChunkMarkdown(md, 2200, "d"))
	// ...a single paragraph line holding $$ that is far over the cap...
	md = "intro\n\n" + strings.Repeat("word $$ ", 100_000) + "\n\nafter"
	chunks := ChunkMarkdown(md, 2200, "d")
	assertBoundedChunks(t, chunks)
	if !strings.Contains(chunks[len(chunks)-1].Content, "after") {
		t.Error("document tail lost")
	}
	// ...and a giant closed $$ block.
	md = "$$\n" + strings.Repeat("a = b \\\\\n", 200_000) + "$$\n\ntail"
	assertBoundedChunks(t, ChunkMarkdown(md, 2200, "d"))
}

func TestChunkMarkdownIsLinear(t *testing.T) {
	md := strings.Repeat("a\n\n", 2_000_000) // 6 MB of one-character paragraphs
	start := time.Now()
	chunks := ChunkMarkdown(md, 2200, "d")
	d := time.Since(start)
	assertBoundedChunks(t, chunks)
	if d > 30*time.Second {
		t.Errorf("6 MB of tiny paragraphs took %s; the chunker is not linear", d)
	}
	t.Logf("6 MB of tiny paragraphs: %d chunks in %s", len(chunks), d)
}
