package library

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Upload kinds returned by Convert.
const (
	KindText  = "text"  // converted to Markdown immediately (text, code, .docx, .pptx)
	KindImage = "image" // needs a vision model
	KindPDF   = "pdf"   // text layer converted now; page images go to a vision model
)

// Conversion is the result of turning an upload into canonical Markdown.
type Conversion struct {
	Kind string
	// Markdown is the canonical document. It is empty for an image, which only a vision model can
	// read, and holds the text layer for a PDF until vision conversion replaces it.
	Markdown          string
	ImageMIME         string
	EmptyPagesSkipped int
	Warnings          []string
}

// ImageMIME returns the MIME type for an uploaded image filename, or "" if it is not an image.
func ImageMIME(filename string) string {
	return imageExtensions[strings.ToLower(filepath.Ext(filename))]
}

// IsPDFName reports whether filename has a .pdf extension.
func IsPDFName(filename string) bool {
	return strings.EqualFold(filepath.Ext(filename), ".pdf")
}

// Convert turns an upload into its canonical Markdown. clientPagesJSON is the browser's pdf.js
// text layer for a PDF. Images come back with Kind == KindImage and no Markdown.
func Convert(ctx context.Context, filename string, raw, clientPagesJSON []byte, cfg ExtractionConfig) (*Conversion, error) {
	if len(strings.TrimSpace(string(clientPagesJSON))) > 0 {
		res, err := ParseClientPagesResult(clientPagesJSON)
		if err != nil {
			return nil, err
		}
		return pdfConversion(res), nil
	}

	ext := strings.ToLower(filepath.Ext(filename))
	switch {
	case ext == ".md" || ext == ".mdx" || ext == ".txt":
		md, err := textToMarkdown(raw)
		if err != nil {
			return nil, err
		}
		return &Conversion{Kind: KindText, Markdown: md}, nil
	case textExtensions[ext]:
		md, err := codeToMarkdown(filename, raw)
		if err != nil {
			return nil, err
		}
		return &Conversion{Kind: KindText, Markdown: md}, nil
	case ext == ".docx":
		md, err := DOCXToMarkdown(raw)
		if err != nil {
			return nil, err
		}
		return &Conversion{Kind: KindText, Markdown: md}, nil
	case ext == ".pptx":
		md, err := PPTXToMarkdown(raw)
		if err != nil {
			return nil, err
		}
		return &Conversion{Kind: KindText, Markdown: md}, nil
	case imageExtensions[ext] != "":
		if len(raw) == 0 {
			return nil, errors.New("empty image file")
		}
		return &Conversion{Kind: KindImage, ImageMIME: imageExtensions[ext]}, nil
	case ext == ".pdf":
		if strings.TrimSpace(cfg.ExtractorCmd) == "" {
			return nil, errors.New("PDF uploaded without browser pdf.js extracted pages and no --extractor CLI hook configured; upload from the browser UI or configure ExtractionConfig.ExtractorCmd (e.g. pdftotext)")
		}
		res, err := extractPDFViaCmd(ctx, filename, raw, cfg.ExtractorCmd)
		if err != nil {
			return nil, err
		}
		return pdfConversion(res), nil
	default:
		return nil, fmt.Errorf("unsupported file type %q (supported: text/code, .docx, .pptx, .pdf, .png, .jpg, .jpeg, .webp)", ext)
	}
}

func pdfConversion(res *ExtractionResult) *Conversion {
	return &Conversion{
		Kind:              KindPDF,
		Markdown:          PDFTextMarkdown(res.Pages),
		EmptyPagesSkipped: res.EmptyPagesSkipped,
		Warnings:          res.Warnings,
	}
}

func textToMarkdown(data []byte) (string, error) {
	if len(data) == 0 {
		return "", errors.New("text file is empty")
	}
	if looksBinary(data) {
		return "", errors.New("file appears to be binary rather than UTF-8 text")
	}
	text := normalizeNewlines(string(data))
	text = strings.TrimPrefix(text, "\ufeff")
	text = strings.TrimSpace(text)
	if text == "" {
		return "", errors.New("text file contains no extractable content")
	}
	return text + "\n", nil
}

var codeLangs = map[string]string{
	".go": "go", ".py": "python", ".js": "javascript", ".jsx": "jsx", ".ts": "typescript",
	".tsx": "tsx", ".c": "c", ".h": "c", ".cpp": "cpp", ".hpp": "cpp", ".java": "java",
	".kt": "kotlin", ".rs": "rust", ".rb": "ruby", ".sh": "bash", ".sql": "sql",
	".json": "json", ".yml": "yaml", ".yaml": "yaml", ".toml": "toml", ".xml": "xml",
	".html": "html", ".css": "css", ".csv": "csv", ".tex": "latex",
}

// codeToMarkdown wraps a source/code/data file in a fenced block under a filename heading.
func codeToMarkdown(filename string, data []byte) (string, error) {
	body, err := textToMarkdown(data)
	if err != nil {
		return "", err
	}
	name := SanitizeFilename(filename)
	if name == "" {
		name = "file"
	}
	fence := fenceFor(body)
	lang := codeLangs[strings.ToLower(filepath.Ext(filename))]
	return "# " + name + "\n\n" + fence + lang + "\n" + strings.TrimRight(body, "\n") + "\n" + fence + "\n", nil
}

// fenceFor returns a backtick fence longer than any backtick run inside s.
func fenceFor(s string) string {
	longest, run := 0, 0
	for _, r := range s {
		if r == '`' {
			run++
			if run > longest {
				longest = run
			}
		} else {
			run = 0
		}
	}
	n := 3
	if longest >= n {
		n = longest + 1
	}
	return strings.Repeat("`", n)
}

func normalizeNewlines(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}

// PageMarker is the comment line that starts each PDF page in canonical Markdown; the chunker
// turns it into a "p.N" page reference.
func PageMarker(n int) string { return "<!-- page " + strconv.Itoa(n) + " -->" }

// SlideMarker starts each slide of a converted .pptx.
func SlideMarker(n int) string { return "<!-- slide " + strconv.Itoa(n) + " -->" }

// PDFTextMarkdown renders a PDF's browser/CLI text layer as Markdown, one marked block per page.
func PDFTextMarkdown(pages []ExtractedPage) string {
	var b strings.Builder
	for i, p := range pages {
		text := strings.TrimSpace(normalizeNewlines(p.Text))
		if text == "" {
			continue
		}
		n := i + 1
		if _, num, ok := splitPageRefNumber(strings.TrimSpace(p.PageRef)); ok {
			n = num
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(PageMarker(n))
		b.WriteString("\n\n")
		b.WriteString(text)
		b.WriteString("\n")
	}
	return b.String()
}

// VisionPagesMarkdown joins per-page vision output (index 0 = page 1) into one document with
// page markers, skipping blank pages.
func VisionPagesMarkdown(pages []string) string {
	var b strings.Builder
	for i, md := range pages {
		md = strings.TrimSpace(md)
		if md == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(PageMarker(i + 1))
		b.WriteString("\n\n")
		b.WriteString(md)
		b.WriteString("\n")
	}
	return b.String()
}

// ---------------------------------------------------------------------------------------------
// Markdown-aware chunker
// ---------------------------------------------------------------------------------------------

// hardMaxFactor bounds how far an unsplittable block (table, fenced code) may exceed the chunk
// target before it is split anyway so one giant block cannot become one giant chunk.
const hardMaxFactor = 8

var (
	atxHeadingRe = regexp.MustCompile(`^ {0,3}(#{1,6})[ \t]+(.*\S)[ \t]*$`)
	markerLineRe = regexp.MustCompile(`^<!--\s*(page|slide)\s+(\d+)\s*-->\s*$`)
	fenceOpenRe  = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})")
	tableSepRe   = regexp.MustCompile(`^\s*\|?\s*:?-{1,}:?\s*(\|\s*:?-{1,}:?\s*)*\|?\s*$`)
)

type mdUnit struct {
	text         string
	heading      string // nearest heading text at this point
	ref          string // page/slide reference in force, "" if none
	line         int
	startSection bool // begins with a heading: a preferred place to break
	atomic       bool
}

// ChunkMarkdown splits canonical Markdown into FTS chunks of about targetChars. Chunks break at
// heading boundaries when they can, and tables, fenced code blocks and $$ math are never split
// (unless one alone exceeds hardMaxFactor x the target). defaultHeading names text before the
// first heading. Page markers (<!-- page N -->) become page references; otherwise a chunk's
// reference is "line N".
func ChunkMarkdown(md string, targetChars int, defaultHeading string) []Chunk {
	if targetChars <= 0 {
		targetChars = DefaultChunkTargetChars
	}

	var chunks []Chunk
	var cur []mdUnit
	curLen := 0 // running length of cur joined with "\n\n"
	flush := func(us []mdUnit) {
		if len(us) == 0 {
			return
		}
		parts := make([]string, len(us))
		for i, u := range us {
			parts[i] = u.text
		}
		content := strings.TrimSpace(strings.Join(parts, "\n\n"))
		if content == "" {
			return
		}
		ref := us[0].ref
		if ref == "" {
			ref = fmt.Sprintf("line %d", us[0].line)
		} else if last := us[len(us)-1].ref; last != "" {
			ref = combinePageRefs(ref, last)
		}
		chunks = append(chunks, Chunk{PageRef: ref, Heading: us[0].heading, Content: content})
	}
	add := func(u mdUnit) {
		if len(cur) > 0 {
			curLen += 2
		}
		curLen += len(u.text)
		cur = append(cur, u)
	}

	walkMarkdownUnits(md, targetChars, defaultHeading, func(u mdUnit) {
		for {
			sep := 2
			if len(cur) == 0 {
				sep = 0
			}
			if len(cur) == 0 || curLen+sep+len(u.text) <= targetChars {
				add(u)
				return
			}
			// Overflow: break at the latest heading boundary inside the chunk if there is one.
			k := -1
			for i := len(cur) - 1; i > 0; i-- {
				if cur[i].startSection {
					k = i
					break
				}
			}
			if k > 0 {
				flush(cur[:k])
				rest := append([]mdUnit(nil), cur[k:]...)
				cur, curLen = cur[:0], 0
				for _, r := range rest {
					add(r)
				}
			} else {
				flush(cur)
				cur, curLen = nil, 0
			}
		}
	})
	flush(cur)
	return chunks
}

// maxPendingHeadings bounds how many consecutive heading lines are glued to the block after
// them; beyond that they become a unit of their own.
const maxPendingHeadings = 8

// walkMarkdownUnits tokenizes md into packable units and passes each to yield as it is
// produced: headings glued to the block that follows them, atomic blocks (tables, fences, math)
// whole, long paragraphs pre-split to fit, and anything past hardMaxFactor x target split no
// matter what it contains.
func walkMarkdownUnits(md string, target int, defaultHeading string, yield func(mdUnit)) {
	lines := strings.Split(normalizeNewlines(md), "\n")
	hardMax := target * hardMaxFactor
	heading := defaultHeading
	ref := ""
	var pending []string // heading lines waiting for the next block
	pendingLen := 0
	pendingLine := 0
	pendingRef := ""
	pendingHeading := ""

	emit := func(body string, line int, atomic bool) {
		u := mdUnit{heading: heading, ref: ref, line: line, atomic: atomic}
		prefix := ""
		if len(pending) > 0 {
			prefix = strings.Join(pending, "\n\n")
			u.heading, u.ref, u.line = pendingHeading, pendingRef, pendingLine
			u.startSection = true
			pending, pendingLen = nil, 0
		}
		// Split oversized content: atomic blocks only past the hard cap, prose past the target.
		pieces := []string{body}
		switch {
		case atomic && len(body) > hardMax:
			pieces = splitAtomic(body, target)
		case !atomic && len(body) > target:
			pieces = splitProse(body, target)
		}
		first := true
		for i, p := range pieces {
			text := p
			if i == 0 && prefix != "" {
				text = prefix
				if p != "" {
					text += "\n\n" + p
				}
			}
			// Nothing is ever kept whole past the hard cap (a giant $$ block, an unbroken
			// line, an endless heading): split it at line boundaries, then words.
			sub := []string{text}
			if len(text) > hardMax {
				sub = hardSplit(text, hardMax)
			}
			for _, t := range sub {
				pu := u
				pu.text = t
				if !first {
					pu.startSection = false
					pu.heading = heading
					pu.ref = ref
				}
				first = false
				yield(pu)
			}
		}
	}

	i := 0
	for i < len(lines) {
		line := lines[i]
		trim := strings.TrimSpace(line)
		switch {
		case trim == "":
			i++
		case markerLineRe.MatchString(trim):
			m := markerLineRe.FindStringSubmatch(trim)
			if m[1] == "page" {
				ref = "p." + m[2]
			} else {
				ref = "slide " + m[2]
			}
			i++
		case atxHeadingRe.MatchString(line):
			m := atxHeadingRe.FindStringSubmatch(line)
			text := strings.TrimSpace(strings.TrimRight(m[2], "# \t"))
			if text == "" {
				text = strings.TrimSpace(m[2])
			}
			if len(pending) >= maxPendingHeadings || pendingLen > target {
				emit("", pendingLine, false) // a heading-only unit rather than an endless prefix
			}
			heading = text
			if len(pending) == 0 {
				pendingLine, pendingRef, pendingHeading = i+1, ref, heading
			}
			pending = append(pending, strings.TrimSpace(line))
			pendingLen += len(line) + 2
			i++
		case fenceOpenRe.MatchString(line):
			end := fenceEnd(lines, i)
			emit(strings.Join(lines[i:end], "\n"), i+1, true)
			i = end
		case isMathStart(lines, i):
			end := mathEnd(lines, i)
			emit(strings.Join(lines[i:end], "\n"), i+1, true)
			i = end
		case isTableStart(lines, i):
			end := tableEnd(lines, i)
			emit(strings.Join(lines[i:end], "\n"), i+1, true)
			i = end
		default:
			start := i
			for i < len(lines) {
				l := lines[i]
				if strings.TrimSpace(l) == "" || (i > start && interruptsParagraph(lines, i)) {
					break
				}
				i++
			}
			emit(strings.TrimSpace(strings.Join(lines[start:i], "\n")), start+1, false)
		}
	}
	if len(pending) > 0 {
		emit("", pendingLine, false)
	}
}

// hardSplit cuts text into pieces of at most limit bytes at line boundaries, falling back to
// word and then rune boundaries for a single over-long line.
func hardSplit(text string, limit int) []string {
	var pieces []string
	var b strings.Builder
	flush := func() {
		if s := strings.TrimSpace(b.String()); s != "" {
			pieces = append(pieces, s)
		}
		b.Reset()
	}
	for _, ln := range strings.Split(text, "\n") {
		if len(ln) > limit {
			flush()
			pieces = append(pieces, splitLongLine(ln, limit)...)
			continue
		}
		if b.Len() > 0 && b.Len()+1+len(ln) > limit {
			flush()
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(ln)
	}
	flush()
	return pieces
}

func interruptsParagraph(lines []string, i int) bool {
	l := lines[i]
	trim := strings.TrimSpace(l)
	return markerLineRe.MatchString(trim) || atxHeadingRe.MatchString(l) || fenceOpenRe.MatchString(l) ||
		isMathStart(lines, i) || isTableStart(lines, i)
}

// fenceEnd returns the index just past the fenced block starting at lines[i].
func fenceEnd(lines []string, i int) int {
	m := fenceOpenRe.FindStringSubmatch(lines[i])
	fence := m[1]
	ch := fence[0]
	for j := i + 1; j < len(lines); j++ {
		t := strings.TrimSpace(lines[j])
		if len(t) >= len(fence) && strings.Trim(t, string(ch)) == "" {
			return j + 1
		}
	}
	return len(lines) // unterminated: the rest of the document is code
}

const maxMathLines = 400

func isMathStart(lines []string, i int) bool {
	t := strings.TrimSpace(lines[i])
	if !strings.HasPrefix(t, "$$") {
		return false
	}
	if strings.Contains(t[2:], "$$") {
		return true // one-line display equation
	}
	for j := i + 1; j < len(lines) && j <= i+maxMathLines; j++ {
		if strings.Contains(lines[j], "$$") {
			return true
		}
	}
	return false // stray "$$": plain text
}

func mathEnd(lines []string, i int) int {
	t := strings.TrimSpace(lines[i])
	if strings.Contains(t[2:], "$$") {
		return i + 1
	}
	for j := i + 1; j < len(lines); j++ {
		if strings.Contains(lines[j], "$$") {
			return j + 1
		}
	}
	return len(lines)
}

func isTableStart(lines []string, i int) bool {
	t := strings.TrimSpace(lines[i])
	if t == "" || !strings.Contains(t, "|") {
		return false
	}
	if i+1 < len(lines) {
		next := strings.TrimSpace(lines[i+1])
		if strings.Contains(next, "-") && strings.Contains(next, "|") && tableSepRe.MatchString(next) {
			return true
		}
	}
	return strings.HasPrefix(t, "|") && strings.HasSuffix(t, "|") && len(t) > 2
}

func tableEnd(lines []string, i int) int {
	j := i
	for j < len(lines) {
		t := strings.TrimSpace(lines[j])
		if t == "" || !strings.Contains(t, "|") {
			break
		}
		j++
	}
	if j == i {
		j = i + 1
	}
	return j
}

// splitProse splits an oversized paragraph/list into pieces of at most target bytes at line
// boundaries (never between the two halves of an open $$ span), falling back to words.
func splitProse(text string, target int) []string {
	var units []string // atomic line groups
	var cur []string
	open := false
	for _, ln := range strings.Split(text, "\n") {
		if strings.Count(ln, "$$")%2 == 1 {
			open = !open
		}
		cur = append(cur, ln)
		if !open {
			units = append(units, strings.Join(cur, "\n"))
			cur = nil
		}
	}
	if len(cur) > 0 {
		units = append(units, strings.Join(cur, "\n"))
	}

	var pieces []string
	var b strings.Builder
	flush := func() {
		if s := strings.TrimSpace(b.String()); s != "" {
			pieces = append(pieces, s)
		}
		b.Reset()
	}
	for _, u := range units {
		if len(u) > target {
			flush()
			if strings.Contains(u, "$$") {
				pieces = append(pieces, u) // keep display math whole
			} else {
				pieces = append(pieces, splitLongLine(u, target)...)
			}
			continue
		}
		if b.Len() > 0 && b.Len()+1+len(u) > target {
			flush()
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(u)
	}
	flush()
	return pieces
}

// splitAtomic splits a pathologically large fenced block or table at line boundaries, closing
// and reopening the fence (or repeating the table header) in every piece.
func splitAtomic(text string, target int) []string {
	lines := strings.Split(text, "\n")
	if len(lines) < 3 {
		return []string{text}
	}
	var head, tail []string
	var close string
	switch {
	case fenceOpenRe.MatchString(lines[0]):
		m := fenceOpenRe.FindStringSubmatch(lines[0])
		head = []string{lines[0]}
		close = m[1]
		body := lines[1:]
		if t := strings.TrimSpace(body[len(body)-1]); len(t) >= len(close) && strings.Trim(t, string(close[0])) == "" {
			body = body[:len(body)-1]
		}
		tail = body
	case isTableStart(lines, 0) && len(lines) > 2:
		head = lines[:2]
		tail = lines[2:]
	default:
		return []string{text}
	}

	var pieces []string
	var b strings.Builder
	start := func() {
		b.Reset()
		b.WriteString(strings.Join(head, "\n"))
	}
	end := func() {
		s := b.String()
		if close != "" {
			s += "\n" + close
		}
		pieces = append(pieces, s)
	}
	start()
	n := 0
	for _, ln := range tail {
		if n > 0 && b.Len()+1+len(ln) > target {
			end()
			start()
			n = 0
		}
		b.WriteByte('\n')
		b.WriteString(ln)
		n++
	}
	if n > 0 {
		end()
	}
	return pieces
}
