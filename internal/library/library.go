// Package library implements document ingestion, pure-Go extraction (TXT/MD/code,
// DOCX, PPTX) with zip-bomb protection, browser pdf.js page intake, chunking,
// Markdown formatting, and path-traversal-safe local file storage.
package library

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxUploadBytes caps an individual uploaded source file at 25 MiB.
	MaxUploadBytes = 25 << 20
	// MaxRoomQuotaBytes caps total stored source bytes per room at 100 MiB in hosted mode.
	MaxRoomQuotaBytes = 100 << 20
	// MaxZipEntries caps total entries allowed in an uploaded DOCX/PPTX archive.
	MaxZipEntries = 500
	// MaxDecompressedBytes caps total decompressed bytes read across zip entries (50 MiB).
	MaxDecompressedBytes = 50 << 20
	// DefaultChunkTargetChars is the default target size (~550 tokens) for FTS5 chunks.
	DefaultChunkTargetChars = 2200

	maxFilenameBytes   = 120
	chunkOverlapChars  = 150
	extractorTimeout   = 15 * time.Second
	maxExtractorOutput = MaxDecompressedBytes
)

// ExtractedPage represents a single logical page, slide, or heading section extracted from a document.
type ExtractedPage struct {
	PageRef string `json:"page_ref"`
	Heading string `json:"heading"`
	Text    string `json:"text"`
}

// Chunk represents a single retrievable document chunk ready for FTS5 indexing.
type Chunk struct {
	SkillKey string `json:"skill_key,omitempty"`
	PageRef  string `json:"page_ref"`
	Heading  string `json:"heading"`
	Content  string `json:"content"`
}

// ExtractionConfig configures optional host-side extraction hooks.
type ExtractionConfig struct {
	ExtractorCmd string
}

var textExtensions = map[string]bool{
	".txt":  true,
	".md":   true,
	".go":   true,
	".py":   true,
	".js":   true,
	".ts":   true,
	".c":    true,
	".cpp":  true,
	".java": true,
	".rs":   true,
	".json": true,
	".csv":  true,
	".tex":  true,
}

var slidePathRe = regexp.MustCompile(`(?i)^ppt/slides/slide(\d+)\.xml$`)

// SanitizeFilename strips directory components across both '/' and '\', rejects '.', '..',
// control characters, and unsafe filesystem characters, and bounds filename length.
// It returns an empty string if no safe filename remains.
func SanitizeFilename(name string) string {
	// Normalize both Windows and POSIX separators before extracting the basename
	// so path traversal is stripped identically regardless of host OS.
	normalized := strings.ReplaceAll(name, "\\", "/")
	normalized = strings.TrimRight(normalized, "/")
	if idx := strings.LastIndex(normalized, "/"); idx >= 0 {
		normalized = normalized[idx+1:]
	}
	normalized = strings.TrimSpace(normalized)
	if normalized == "" || normalized == "." || normalized == ".." {
		return ""
	}

	var b strings.Builder
	b.Grow(len(normalized))
	for _, r := range normalized {
		if r < 0x20 || r == 0x7f || !unicode.IsPrint(r) {
			continue
		}
		switch r {
		case '<', '>', ':', '"', '/', '\\', '|', '?', '*':
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}

	cleaned := strings.TrimSpace(b.String())
	cleaned = strings.Trim(cleaned, ".")
	cleaned = strings.TrimSpace(cleaned)
	for strings.Contains(cleaned, "..") {
		cleaned = strings.ReplaceAll(cleaned, "..", ".")
	}
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		return ""
	}

	if len(cleaned) <= maxFilenameBytes {
		return cleaned
	}

	ext := filepath.Ext(cleaned)
	if len(ext) > 20 || len(ext) >= maxFilenameBytes {
		ext = ""
	}
	stem := strings.TrimSuffix(cleaned, ext)
	maxStemBytes := maxFilenameBytes - len(ext)
	stem = truncateUTF8Bytes(stem, maxStemBytes)
	stem = strings.TrimRight(stem, ". ")
	if stem == "" {
		return ""
	}
	return stem + ext
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	n := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		n = i
	}
	return s[:n]
}

// ComputeSHA256 returns the lowercase hex-encoded SHA-256 digest of data.
func ComputeSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// ExtractTXT splits UTF-8 text or Markdown by '#' / '##' headings when present,
// preserving Heading and PageRef ("line X"). It rejects binary data containing
// excessive NUL bytes or control characters.
func ExtractTXT(filename string, data []byte) ([]ExtractedPage, error) {
	if len(data) == 0 {
		return nil, errors.New("text file is empty")
	}
	if looksBinary(data) {
		return nil, errors.New("file appears to be binary rather than UTF-8 text")
	}

	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.TrimPrefix(text, "\ufeff")

	ext := strings.ToLower(filepath.Ext(filename))
	splitOnHeadings := ext == ".md" || ext == ".txt" || ext == ""

	lines := strings.Split(text, "\n")
	var pages []ExtractedPage
	curHeading := SanitizeFilename(filename)
	curStartLine := 1
	var curLines []string

	flush := func() {
		body := strings.TrimSpace(strings.Join(curLines, "\n"))
		if body == "" {
			return
		}
		pages = append(pages, ExtractedPage{
			PageRef: fmt.Sprintf("line %d", curStartLine),
			Heading: curHeading,
			Text:    body,
		})
	}

	for idx, line := range lines {
		lineNum := idx + 1
		if splitOnHeadings {
			if heading, ok := parseMarkdownHeading(line); ok {
				flush()
				curHeading = heading
				curStartLine = lineNum
				curLines = curLines[:0]
				continue
			}
		}
		curLines = append(curLines, line)
	}
	flush()

	if len(pages) == 0 {
		return nil, errors.New("text file contains no extractable content")
	}
	return pages, nil
}

func looksBinary(data []byte) bool {
	sample := data
	if len(sample) > 8192 {
		sample = sample[:8192]
	}
	nulCount := bytes.Count(sample, []byte{0})
	if nulCount > 2 || nulCount*100 > len(sample) {
		return true
	}

	ctrlCount := 0
	for _, b := range sample {
		if b < 0x20 && b != '\t' && b != '\n' && b != '\r' && b != '\f' {
			ctrlCount++
		}
	}
	if ctrlCount*10 > len(sample) {
		return true
	}

	if !utf8.Valid(sample) {
		// Allow a truncated UTF-8 rune at the 8192-byte sample boundary.
		validPrefix := sample
		for len(validPrefix) > 0 && len(sample)-len(validPrefix) < 4 && !utf8.Valid(validPrefix) {
			validPrefix = validPrefix[:len(validPrefix)-1]
		}
		if !utf8.Valid(validPrefix) {
			return true
		}
	}
	return false
}

func parseMarkdownHeading(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "## ") {
		h := strings.TrimSpace(strings.TrimPrefix(trimmed, "## "))
		if h != "" {
			return h, true
		}
	}
	if strings.HasPrefix(trimmed, "# ") {
		h := strings.TrimSpace(strings.TrimPrefix(trimmed, "# "))
		if h != "" {
			return h, true
		}
	}
	return "", false
}

// ExtractDOCX extracts paragraph text from a .docx archive's word/document.xml,
// grouping sections by heading styles when detectable and enforcing MaxZipEntries
// and MaxDecompressedBytes to defend against zip bombs.
func ExtractDOCX(data []byte) ([]ExtractedPage, error) {
	zr, err := openCheckedZip(data)
	if err != nil {
		return nil, err
	}

	var docFile *zip.File
	for _, f := range zr.File {
		if strings.EqualFold(filepath.ToSlash(f.Name), "word/document.xml") {
			docFile = f
			break
		}
	}
	if docFile == nil {
		return nil, errors.New("invalid docx: missing word/document.xml")
	}

	var totalRead int64
	rawXML, err := readZipEntryBounded(docFile, &totalRead)
	if err != nil {
		return nil, fmt.Errorf("docx %s: %w", docFile.Name, err)
	}

	return parseDOCXDocumentXML(rawXML)
}

func parseDOCXDocumentXML(rawXML []byte) ([]ExtractedPage, error) {
	dec := xml.NewDecoder(bytes.NewReader(rawXML))

	type para struct {
		isHeading bool
		pageBreak bool
		text      string
	}

	var paras []para
	inPara := false
	inText := false
	isHeading := false
	hasPageBreak := false
	var paraBuf strings.Builder

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parse word/document.xml: %w", err)
		}

		switch el := tok.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "p":
				inPara = true
				isHeading = false
				hasPageBreak = false
				paraBuf.Reset()
			case "pStyle":
				if inPara {
					for _, attr := range el.Attr {
						if attr.Name.Local == "val" && isDOCXHeadingStyle(attr.Value) {
							isHeading = true
						}
					}
				}
			case "t":
				if inPara {
					inText = true
				}
			case "tab":
				if inPara {
					paraBuf.WriteByte('\t')
				}
			case "br":
				if inPara {
					isPage := false
					for _, attr := range el.Attr {
						if attr.Name.Local == "type" && strings.EqualFold(attr.Value, "page") {
							isPage = true
						}
					}
					if isPage {
						hasPageBreak = true
					} else {
						paraBuf.WriteByte('\n')
					}
				}
			}
		case xml.CharData:
			if inPara && inText {
				paraBuf.Write(el)
			}
		case xml.EndElement:
			switch el.Name.Local {
			case "t":
				inText = false
			case "p":
				if inPara {
					txt := strings.TrimSpace(paraBuf.String())
					if txt != "" || hasPageBreak {
						paras = append(paras, para{
							isHeading: isHeading,
							pageBreak: hasPageBreak,
							text:      txt,
						})
					}
					inPara = false
				}
			}
		}
	}

	var pages []ExtractedPage
	secNum := 1
	curHeading := ""
	var curBody []string

	flush := func() {
		body := strings.TrimSpace(strings.Join(curBody, "\n\n"))
		if body == "" && curHeading == "" {
			return
		}
		if body == "" {
			body = curHeading
		}
		pages = append(pages, ExtractedPage{
			PageRef: fmt.Sprintf("sec %d", secNum),
			Heading: curHeading,
			Text:    body,
		})
		secNum++
		curBody = curBody[:0]
	}

	for _, p := range paras {
		if p.pageBreak && len(curBody) > 0 {
			flush()
			curHeading = ""
		}
		if p.isHeading && p.text != "" {
			if len(curBody) > 0 || curHeading != "" {
				flush()
			}
			curHeading = p.text
			continue
		}
		if p.text != "" {
			curBody = append(curBody, p.text)
		}
	}
	flush()

	if len(pages) == 0 {
		return nil, errors.New("docx contains no extractable text")
	}
	return pages, nil
}

func isDOCXHeadingStyle(val string) bool {
	lower := strings.ToLower(strings.TrimSpace(val))
	return strings.HasPrefix(lower, "heading") || lower == "title" || lower == "subtitle"
}

// ExtractPPTX extracts slide text from ppt/slides/slide*.xml sorted numerically
// by slide number, using the first line as Heading and enforcing MaxZipEntries
// and MaxDecompressedBytes to block zip bombs.
func ExtractPPTX(data []byte) ([]ExtractedPage, error) {
	zr, err := openCheckedZip(data)
	if err != nil {
		return nil, err
	}

	type slideEntry struct {
		num  int
		file *zip.File
	}
	var slides []slideEntry
	for _, f := range zr.File {
		name := filepath.ToSlash(f.Name)
		m := slidePathRe.FindStringSubmatch(name)
		if len(m) != 2 {
			continue
		}
		num, convErr := strconv.Atoi(m[1])
		if convErr != nil {
			continue
		}
		slides = append(slides, slideEntry{num: num, file: f})
	}
	if len(slides) == 0 {
		return nil, errors.New("invalid pptx: no slides found under ppt/slides/slide*.xml")
	}

	sort.Slice(slides, func(i, j int) bool {
		return slides[i].num < slides[j].num
	})

	var totalRead int64
	var pages []ExtractedPage
	for _, s := range slides {
		rawXML, err := readZipEntryBounded(s.file, &totalRead)
		if err != nil {
			return nil, fmt.Errorf("pptx %s: %w", s.file.Name, err)
		}
		txt, err := parsePPTXSlideXML(rawXML)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", s.file.Name, err)
		}
		if txt == "" {
			continue
		}
		heading := firstNonEmptyLine(txt)
		pages = append(pages, ExtractedPage{
			PageRef: fmt.Sprintf("slide %d", s.num),
			Heading: heading,
			Text:    txt,
		})
	}

	if len(pages) == 0 {
		return nil, errors.New("pptx contains no extractable text")
	}
	return pages, nil
}

func parsePPTXSlideXML(rawXML []byte) (string, error) {
	dec := xml.NewDecoder(bytes.NewReader(rawXML))
	inPara := false
	inText := false
	var paraBuf strings.Builder
	var paras []string

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		switch el := tok.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "p":
				inPara = true
				paraBuf.Reset()
			case "t":
				if inPara {
					inText = true
				}
			case "br":
				if inPara {
					paraBuf.WriteByte('\n')
				}
			}
		case xml.CharData:
			if inPara && inText {
				paraBuf.Write(el)
			}
		case xml.EndElement:
			switch el.Name.Local {
			case "t":
				inText = false
			case "p":
				if inPara {
					if line := strings.TrimSpace(paraBuf.String()); line != "" {
						paras = append(paras, line)
					}
					inPara = false
				}
			}
		}
	}

	return strings.TrimSpace(strings.Join(paras, "\n")), nil
}

func firstNonEmptyLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func openCheckedZip(data []byte) (*zip.Reader, error) {
	if len(data) == 0 {
		return nil, errors.New("empty zip archive")
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("open zip archive: %w", err)
	}
	if len(zr.File) > MaxZipEntries {
		return nil, fmt.Errorf("zip bomb guard: %d entries exceeds max %d", len(zr.File), MaxZipEntries)
	}

	var declaredTotal uint64
	for _, f := range zr.File {
		if f.UncompressedSize64 > MaxDecompressedBytes {
			return nil, fmt.Errorf("zip bomb guard: entry %q declared size %d exceeds %d bytes", f.Name, f.UncompressedSize64, MaxDecompressedBytes)
		}
		declaredTotal += f.UncompressedSize64
		if declaredTotal > MaxDecompressedBytes {
			return nil, fmt.Errorf("zip bomb guard: total declared uncompressed size exceeds %d bytes", MaxDecompressedBytes)
		}
	}
	return zr, nil
}

func readZipEntryBounded(f *zip.File, totalRead *int64) ([]byte, error) {
	remaining := int64(MaxDecompressedBytes) - *totalRead
	if remaining <= 0 {
		return nil, fmt.Errorf("zip bomb guard: decompressed size exceeds %d bytes", MaxDecompressedBytes)
	}

	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	lr := io.LimitReader(rc, remaining+1)
	buf, err := io.ReadAll(lr)
	if err != nil {
		return nil, err
	}
	*totalRead += int64(len(buf))
	if int64(len(buf)) > remaining {
		return nil, fmt.Errorf("zip bomb guard: decompressed size exceeds %d bytes", MaxDecompressedBytes)
	}
	return buf, nil
}

// ParseClientPages parses browser pdf.js extraction JSON formatted as either
// [{page, heading, text}] or [{page_ref, heading, text}].
func ParseClientPages(rawJSON []byte) ([]ExtractedPage, error) {
	trimmed := bytes.TrimSpace(rawJSON)
	if len(trimmed) == 0 {
		return nil, errors.New("empty client pages JSON")
	}

	type rawClientPage struct {
		Page    json.RawMessage `json:"page"`
		PageRef string          `json:"page_ref"`
		Heading string          `json:"heading"`
		Text    string          `json:"text"`
	}

	var items []rawClientPage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, fmt.Errorf("parse client pages JSON: %w", err)
	}

	var pages []ExtractedPage
	for idx, it := range items {
		pageRef := strings.TrimSpace(it.PageRef)
		if pageRef == "" && len(it.Page) > 0 && string(it.Page) != "null" {
			var num int
			if err := json.Unmarshal(it.Page, &num); err == nil && num > 0 {
				pageRef = fmt.Sprintf("p.%d", num)
			} else {
				var s string
				if err := json.Unmarshal(it.Page, &s); err == nil {
					s = strings.TrimSpace(s)
					if s != "" {
						if _, err := strconv.Atoi(s); err == nil {
							pageRef = "p." + s
						} else {
							pageRef = s
						}
					}
				}
			}
		}
		if pageRef == "" {
			pageRef = fmt.Sprintf("p.%d", idx+1)
		}

		heading := strings.TrimSpace(it.Heading)
		text := strings.TrimSpace(it.Text)
		if heading == "" && text == "" {
			continue
		}
		if text == "" {
			text = heading
		}
		pages = append(pages, ExtractedPage{
			PageRef: pageRef,
			Heading: heading,
			Text:    text,
		})
	}

	if len(pages) == 0 {
		return nil, errors.New("client pages JSON contained no extractable text")
	}
	return pages, nil
}

// ExtractAuto selects the appropriate extraction strategy: browser-extracted
// clientPagesJSON when provided, pure-Go extractors for text/code/DOCX/PPTX,
// or the configured ExtractorCmd hook for PDFs.
func ExtractAuto(ctx context.Context, filename, tag string, raw []byte, clientPagesJSON []byte, cfg ExtractionConfig) ([]ExtractedPage, error) {
	if len(bytes.TrimSpace(clientPagesJSON)) > 0 {
		return ParseClientPages(clientPagesJSON)
	}

	ext := strings.ToLower(filepath.Ext(filename))
	switch {
	case textExtensions[ext]:
		return ExtractTXT(filename, raw)
	case ext == ".docx":
		return ExtractDOCX(raw)
	case ext == ".pptx":
		return ExtractPPTX(raw)
	case ext == ".pdf":
		if strings.TrimSpace(cfg.ExtractorCmd) == "" {
			return nil, errors.New("PDF uploaded without browser pdf.js extracted pages and no --extractor CLI hook configured; upload from the browser UI or configure ExtractionConfig.ExtractorCmd (e.g. pdftotext)")
		}
		return extractPDFViaCmd(ctx, filename, raw, cfg.ExtractorCmd)
	default:
		return nil, fmt.Errorf("unsupported file type %q (supported: text/code, .docx, .pptx, .pdf)", ext)
	}
}

func extractPDFViaCmd(ctx context.Context, filename string, raw []byte, extractorCmd string) ([]ExtractedPage, error) {
	if len(raw) == 0 {
		return nil, errors.New("empty PDF file")
	}
	fields := strings.Fields(extractorCmd)
	if len(fields) == 0 {
		return nil, errors.New("empty extractor command")
	}

	tmpFile, err := os.CreateTemp("", "grind-pdf-*.pdf")
	if err != nil {
		return nil, fmt.Errorf("create temp pdf: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	if _, err := tmpFile.Write(raw); err != nil {
		tmpFile.Close()
		return nil, fmt.Errorf("write temp pdf: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return nil, fmt.Errorf("close temp pdf: %w", err)
	}

	args := make([]string, 0, len(fields))
	hasPlaceholder := false
	for _, a := range fields[1:] {
		if strings.Contains(a, "{file}") {
			args = append(args, strings.ReplaceAll(a, "{file}", tmpPath))
			hasPlaceholder = true
		} else {
			args = append(args, a)
		}
	}
	if !hasPlaceholder {
		args = append(args, tmpPath)
		if strings.EqualFold(strings.TrimSuffix(filepath.Base(fields[0]), ".exe"), "pdftotext") && len(fields) == 1 {
			args = append(args, "-")
		}
	}

	runCtx, cancel := context.WithTimeout(ctx, extractorTimeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, fields[0], args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &limitedBuffer{buf: &stdout, limit: maxExtractorOutput}
	cmd.Stderr = &limitedBuffer{buf: &stderr, limit: 64 << 10}

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("extractor %q failed: %w (%s)", fields[0], err, msg)
		}
		return nil, fmt.Errorf("extractor %q failed: %w", fields[0], err)
	}

	out := stdout.Bytes()
	if bytes.Contains(out, []byte("\f")) {
		rawPages := bytes.Split(out, []byte("\f"))
		var pages []ExtractedPage
		for idx, p := range rawPages {
			txt := strings.TrimSpace(strings.ReplaceAll(string(p), "\r\n", "\n"))
			if txt == "" {
				continue
			}
			pages = append(pages, ExtractedPage{
				PageRef: fmt.Sprintf("p.%d", idx+1),
				Heading: firstNonEmptyLine(txt),
				Text:    txt,
			})
		}
		if len(pages) > 0 {
			return pages, nil
		}
	}
	return ExtractTXT(filename+".txt", out)
}

type limitedBuffer struct {
	buf   *bytes.Buffer
	limit int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	rem := l.limit - l.buf.Len()
	if rem <= 0 {
		return 0, fmt.Errorf("output exceeded %d byte cap", l.limit)
	}
	if len(p) > rem {
		l.buf.Write(p[:rem])
		return rem, fmt.Errorf("output exceeded %d byte cap", l.limit)
	}
	return l.buf.Write(p)
}

// ChunkPages splits extracted pages cleanly on paragraph and line boundaries up to
// targetChars (defaulting to DefaultChunkTargetChars) with small paragraph/char overlap,
// preserving each chunk's PageRef and Heading.
func ChunkPages(pages []ExtractedPage, targetChars int) []Chunk {
	if targetChars <= 0 {
		targetChars = DefaultChunkTargetChars
	}
	overlap := chunkOverlapChars
	if targetChars <= overlap*2 {
		overlap = 0
	}

	var chunks []Chunk
	for _, page := range pages {
		text := strings.TrimSpace(strings.ReplaceAll(page.Text, "\r\n", "\n"))
		if text == "" {
			if strings.TrimSpace(page.Heading) != "" {
				chunks = append(chunks, Chunk{
					PageRef: page.PageRef,
					Heading: page.Heading,
					Content: strings.TrimSpace(page.Heading),
				})
			}
			continue
		}

		if len(text) <= targetChars {
			chunks = append(chunks, Chunk{
				PageRef: page.PageRef,
				Heading: page.Heading,
				Content: text,
			})
			continue
		}

		units := splitTextIntoUnits(text, targetChars)
		var cur strings.Builder
		for _, unit := range units {
			sep := "\n\n"
			if cur.Len() == 0 {
				sep = ""
			}
			if cur.Len()+len(sep)+len(unit) > targetChars && cur.Len() > 0 {
				emitted := strings.TrimSpace(cur.String())
				chunks = append(chunks, Chunk{
					PageRef: page.PageRef,
					Heading: page.Heading,
					Content: emitted,
				})
				cur.Reset()
				if overlap > 0 {
					tail := trailingOverlap(emitted, overlap)
					if tail != "" && len(tail)+2+len(unit) <= targetChars {
						cur.WriteString(tail)
						cur.WriteString("\n\n")
					}
				}
			} else if sep != "" {
				cur.WriteString(sep)
			}
			cur.WriteString(unit)
		}
		if cur.Len() > 0 {
			chunks = append(chunks, Chunk{
				PageRef: page.PageRef,
				Heading: page.Heading,
				Content: strings.TrimSpace(cur.String()),
			})
		}
	}
	return chunks
}

func splitTextIntoUnits(text string, maxChars int) []string {
	paragraphs := strings.Split(text, "\n\n")
	var units []string
	for _, p := range paragraphs {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if len(p) <= maxChars {
			units = append(units, p)
			continue
		}
		// Paragraph exceeds maxChars: fall back to line splitting, then word splitting.
		for _, line := range strings.Split(p, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if len(line) <= maxChars {
				units = append(units, line)
				continue
			}
			units = append(units, splitLongLine(line, maxChars)...)
		}
	}
	return units
}

func splitLongLine(line string, maxChars int) []string {
	var parts []string
	remaining := line
	for len(remaining) > maxChars {
		cut := truncateUTF8Bytes(remaining, maxChars)
		if spaceIdx := strings.LastIndexAny(cut, " \t"); spaceIdx > maxChars/3 {
			cut = cut[:spaceIdx]
		}
		if cut == "" {
			// Ensure forward progress even for a single multi-byte rune.
			_, size := utf8.DecodeRuneInString(remaining)
			if size <= 0 {
				break
			}
			cut = remaining[:size]
		}
		parts = append(parts, strings.TrimSpace(cut))
		remaining = strings.TrimSpace(remaining[len(cut):])
	}
	if remaining != "" {
		parts = append(parts, remaining)
	}
	return parts
}

func trailingOverlap(s string, maxChars int) string {
	if maxChars <= 0 || s == "" {
		return ""
	}
	if len(s) <= maxChars {
		return s
	}
	tail := s[len(s)-maxChars:]
	// Advance to the start of the first complete UTF-8 rune, then prefer a word boundary.
	for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
		tail = tail[1:]
	}
	if idx := strings.IndexAny(tail, " \n\t"); idx >= 0 && idx < len(tail)-1 {
		tail = tail[idx+1:]
	}
	return strings.TrimSpace(tail)
}

// FormatExtractedMarkdown renders extracted chunks into a clean Markdown document
// for agent/user download via GET /sources/{id}?format=text.
func FormatExtractedMarkdown(filename, tag string, chunks []Chunk) string {
	var b strings.Builder
	title := SanitizeFilename(filename)
	if title == "" {
		title = "source"
	}
	b.WriteString("# ")
	b.WriteString(title)
	if strings.TrimSpace(tag) != "" {
		b.WriteString(" (")
		b.WriteString(strings.TrimSpace(tag))
		b.WriteByte(')')
	}
	b.WriteString("\n\n")

	for i, c := range chunks {
		if i > 0 {
			b.WriteString("\n---\n\n")
		}
		b.WriteString("## ")
		switch {
		case c.Heading != "" && c.PageRef != "":
			b.WriteString(c.Heading)
			b.WriteString(" [")
			b.WriteString(c.PageRef)
			b.WriteByte(']')
		case c.Heading != "":
			b.WriteString(c.Heading)
		case c.PageRef != "":
			b.WriteString(c.PageRef)
		default:
			fmt.Fprintf(&b, "Section %d", i+1)
		}
		b.WriteString("\n\n")
		b.WriteString(strings.TrimSpace(c.Content))
		b.WriteByte('\n')
	}
	return b.String()
}

// Store manages local uploaded source files safely confined inside RootDir.
type Store struct {
	RootDir string
}

// SaveFile persists an uploaded source file under RootDir/<roomID>/<sourceID>_<sanitizedName>,
// preventing path traversal and enforcing MaxUploadBytes. It returns the relative storage path.
func (s *Store) SaveFile(roomID, sourceID, filename string, data []byte) (string, error) {
	if int64(len(data)) > MaxUploadBytes {
		return "", fmt.Errorf("file size %d exceeds MaxUploadBytes (%d)", len(data), MaxUploadBytes)
	}
	absRoot, err := s.resolvedRoot()
	if err != nil {
		return "", err
	}

	safeRoom, err := validateSafeSegment(roomID)
	if err != nil {
		return "", fmt.Errorf("invalid roomID: %w", err)
	}
	safeSource, err := validateSafeSegment(sourceID)
	if err != nil {
		return "", fmt.Errorf("invalid sourceID: %w", err)
	}
	safeName := SanitizeFilename(filename)
	if safeName == "" {
		return "", errors.New("invalid filename")
	}

	relPath := filepath.Join(safeRoom, safeSource+"_"+safeName)
	absTarget, err := s.resolveSafeTarget(absRoot, relPath)
	if err != nil {
		return "", err
	}

	if err := os.MkdirAll(filepath.Dir(absTarget), 0o755); err != nil {
		return "", fmt.Errorf("create storage dir: %w", err)
	}
	if err := os.WriteFile(absTarget, data, 0o644); err != nil {
		return "", fmt.Errorf("write stored file: %w", err)
	}
	return filepath.ToSlash(relPath), nil
}

// ReadFile reads a stored file strictly within RootDir, rejecting any path traversal.
func (s *Store) ReadFile(storagePath string) ([]byte, error) {
	absRoot, err := s.resolvedRoot()
	if err != nil {
		return nil, err
	}
	absTarget, err := s.resolveSafeTarget(absRoot, storagePath)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(absTarget)
}

// DeleteFile removes a stored file strictly within RootDir, rejecting any path traversal.
func (s *Store) DeleteFile(storagePath string) error {
	absRoot, err := s.resolvedRoot()
	if err != nil {
		return err
	}
	absTarget, err := s.resolveSafeTarget(absRoot, storagePath)
	if err != nil {
		return err
	}
	return os.Remove(absTarget)
}

func (s *Store) resolvedRoot() (string, error) {
	if strings.TrimSpace(s.RootDir) == "" {
		return "", errors.New("store RootDir is empty")
	}
	absRoot, err := filepath.Abs(s.RootDir)
	if err != nil {
		return "", fmt.Errorf("resolve RootDir: %w", err)
	}
	if realRoot, err := filepath.EvalSymlinks(absRoot); err == nil {
		return realRoot, nil
	}
	return absRoot, nil
}

func (s *Store) resolveSafeTarget(absRoot, storagePath string) (string, error) {
	if strings.TrimSpace(storagePath) == "" || strings.ContainsRune(storagePath, 0) {
		return "", errors.New("invalid storage path")
	}
	native := filepath.FromSlash(storagePath)
	var candidate string
	if filepath.IsAbs(native) {
		candidate = filepath.Clean(native)
	} else {
		candidate = filepath.Clean(filepath.Join(absRoot, native))
	}

	rel, err := filepath.Rel(absRoot, candidate)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", errors.New("path traversal blocked: path escapes RootDir")
	}

	if realTarget, err := filepath.EvalSymlinks(candidate); err == nil {
		realRel, relErr := filepath.Rel(absRoot, realTarget)
		if relErr != nil || realRel == "." || realRel == ".." || strings.HasPrefix(realRel, ".."+string(filepath.Separator)) {
			return "", errors.New("symlink escape blocked: path escapes RootDir")
		}
	}
	return candidate, nil
}

func validateSafeSegment(seg string) (string, error) {
	seg = strings.TrimSpace(seg)
	if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, `/\`) || strings.Contains(seg, "..") || strings.ContainsRune(seg, 0) {
		return "", errors.New("unsafe path segment")
	}
	return seg, nil
}
