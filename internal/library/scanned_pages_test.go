package library

import "testing"

// Pages with a heading but no text (e.g. scanned pages labelled "Page N") must
// not become chunks whose content is just the heading.
func TestChunkPagesDropsHeadingOnlyPages(t *testing.T) {
	scanned := []ExtractedPage{
		{PageRef: "p.1", Heading: "Page 1", Text: ""},
		{PageRef: "p.2", Heading: "Page 2", Text: "  \n "},
	}
	if chunks := ChunkPages(scanned, 0); len(chunks) != 0 {
		t.Fatalf("expected no chunks for text-less pages, got %+v", chunks)
	}

	mixed := []ExtractedPage{
		{PageRef: "p.1", Heading: "Page 1", Text: ""},
		{PageRef: "p.2", Heading: "OSPF", Text: "OSPF floods link-state advertisements."},
		{PageRef: "p.3", Heading: "Page 3", Text: ""},
	}
	chunks := ChunkPages(mixed, 0)
	if len(chunks) != 1 || chunks[0].PageRef != "p.2" || chunks[0].Content != "OSPF floods link-state advertisements." {
		t.Fatalf("expected only the p.2 text chunk, got %+v", chunks)
	}
}
