package library

import (
	"strings"
	"testing"
)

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

// The tail left after splitting an oversized page must absorb following short
// pages rather than become its own undersized chunk (DESIGN.md: ~400-800 tokens).
func TestChunkPagesMergesSplitTailWithFollowingShortPages(t *testing.T) {
	long := strings.Repeat("a", 1990) + " end.\n\n" + strings.Repeat("b", 290) + " end."
	pages := []ExtractedPage{
		{PageRef: "p.1", Heading: "Long", Text: long},
		{PageRef: "p.2", Heading: "Short A", Text: strings.Repeat("c", 200)},
		{PageRef: "p.3", Heading: "Short B", Text: strings.Repeat("d", 200)},
	}
	chunks := ChunkPages(pages, DefaultChunkTargetChars)
	if len(chunks) != 2 {
		t.Fatalf("expected 2 chunks (split head + tail merged with p.2-3), got %d: %+v", len(chunks), chunks)
	}
	tail := chunks[1]
	if tail.PageRef != "p.1-3" || !strings.Contains(tail.Content, "bbb") || !strings.Contains(tail.Content, "ddd") {
		t.Fatalf("expected tail chunk p.1-3 holding p.1 tail and p.2-3, got ref=%q", tail.PageRef)
	}
	for _, c := range chunks {
		if len(c.Content) > DefaultChunkTargetChars {
			t.Fatalf("chunk exceeds target: %d", len(c.Content))
		}
	}
}
