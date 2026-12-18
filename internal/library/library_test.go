package library

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSanitizeFilename(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"notes.pdf", "notes.pdf"},
		{"../../etc/passwd", "passwd"},
		{`..\..\Windows\System32\drivers\etc\hosts`, "hosts"},
		{`C:\Users\bob\slides (1).pptx`, "slides (1).pptx"},
		{"/var/tmp/dir/lecture.md", "lecture.md"},
		{".", ""},
		{"..", ""},
		{"...", ""},
		{"", ""},
		{"   ", ""},
		{"bad\x00\x07name.txt", "badname.txt"},
		{`my<file>:name|?.docx`, "my_file__name__.docx"},
		{"foo..bar.txt", "foo.bar.txt"},
		{".hidden", "hidden"},
	}

	for _, tc := range cases {
		got := SanitizeFilename(tc.in)
		if got != tc.want {
			t.Errorf("SanitizeFilename(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	longName := strings.Repeat("a", 200) + ".pdf"
	sanitizedLong := SanitizeFilename(longName)
	if len(sanitizedLong) > maxFilenameBytes {
		t.Fatalf("expected length <= %d, got %d", maxFilenameBytes, len(sanitizedLong))
	}
	if !strings.HasSuffix(sanitizedLong, ".pdf") {
		t.Fatalf("expected .pdf suffix preserved, got %q", sanitizedLong)
	}
}

func TestComputeSHA256(t *testing.T) {
	data := []byte("lockin-test-payload")
	sum := sha256.Sum256(data)
	want := hex.EncodeToString(sum[:])
	if got := ComputeSHA256(data); got != want {
		t.Fatalf("ComputeSHA256 = %q, want %q", got, want)
	}
}

func TestExtractTXT(t *testing.T) {
	md := "# Intro\nFirst paragraph.\n\n## TCP Tahoe\nAIMD details.\n"
	pages, err := ExtractTXT("lecture.md", []byte(md))
	if err != nil {
		t.Fatalf("ExtractTXT markdown error: %v", err)
	}
	if len(pages) != 2 {
		t.Fatalf("expected 2 sections, got %d: %+v", len(pages), pages)
	}
	if pages[0].Heading != "Intro" || pages[0].PageRef != "line 1" || pages[0].Text != "First paragraph." {
		t.Fatalf("unexpected page 0: %+v", pages[0])
	}
	if pages[1].Heading != "TCP Tahoe" || pages[1].PageRef != "line 4" || pages[1].Text != "AIMD details." {
		t.Fatalf("unexpected page 1: %+v", pages[1])
	}

	// Code files should not split on '# ' Python comments.
	py := "# comment header\ndef solve():\n    return 42\n"
	pyPages, err := ExtractTXT("solve.py", []byte(py))
	if err != nil {
		t.Fatalf("ExtractTXT .py error: %v", err)
	}
	if len(pyPages) != 1 || pyPages[0].Heading != "solve.py" {
		t.Fatalf("unexpected .py pages: %+v", pyPages)
	}

	// Binary garbage with NUL bytes must be rejected.
	bin := append([]byte("ELF"), bytes.Repeat([]byte{0x00, 0x01, 0xff}, 50)...)
	if _, err := ExtractTXT("garbage.txt", bin); err == nil {
		t.Fatal("expected error for binary NUL-byte payload")
	}

	if _, err := ExtractTXT("empty.txt", []byte("   \n\t ")); err == nil {
		t.Fatal("expected error for whitespace-only file")
	}
}

func buildSyntheticDOCX(t *testing.T, docXML string, extraFiles map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	w, err := zw.Create("word/document.xml")
	if err != nil {
		t.Fatalf("create document.xml: %v", err)
	}
	if _, err := w.Write([]byte(docXML)); err != nil {
		t.Fatalf("write document.xml: %v", err)
	}

	for name, content := range extraFiles {
		fw, err := zw.Create(name)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if _, err := fw.Write(content); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

func buildSyntheticPPTX(t *testing.T, slides map[string]string, extraFiles map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	for name, slideXML := range slides {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(slideXML)); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	for name, content := range extraFiles {
		fw, err := zw.Create(name)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if _, err := fw.Write(content); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

func TestExtractDOCX(t *testing.T) {
	docXML := `<?xml version="1.0" encoding="UTF-8"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body>
    <w:p>
      <w:pPr><w:pStyle w:val="Heading1"/></w:pPr>
      <w:r><w:t>Congestion Control</w:t></w:r>
    </w:p>
    <w:p>
      <w:r><w:t>Slow start doubles cwnd every RTT.</w:t></w:r>
    </w:p>
    <w:p>
      <w:pPr><w:pStyle w:val="Heading2"/></w:pPr>
      <w:r><w:t>Fast Recovery</w:t></w:r>
    </w:p>
    <w:p>
      <w:r><w:t>Triggered by 3 duplicate ACKs.</w:t></w:r>
    </w:p>
  </w:body>
</w:document>`

	raw := buildSyntheticDOCX(t, docXML, nil)
	pages, err := ExtractDOCX(raw)
	if err != nil {
		t.Fatalf("ExtractDOCX failed: %v", err)
	}
	if len(pages) != 2 {
		t.Fatalf("expected 2 sections, got %d: %+v", len(pages), pages)
	}
	if pages[0].Heading != "Congestion Control" || !strings.Contains(pages[0].Text, "Slow start") {
		t.Fatalf("unexpected section 0: %+v", pages[0])
	}
	if pages[1].Heading != "Fast Recovery" || !strings.Contains(pages[1].Text, "3 duplicate ACKs") {
		t.Fatalf("unexpected section 1: %+v", pages[1])
	}
}

func TestExtractPPTXNumericSlideSort(t *testing.T) {
	slides := map[string]string{
		"ppt/slides/slide10.xml": `<p:sld xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"><p:cSld><p:spTree><p:sp><p:txBody><a:p><a:r><a:t>Slide Ten Title</a:t></a:r></a:p><a:p><a:r><a:t>Tenth body</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld></p:sld>`,
		"ppt/slides/slide2.xml":  `<p:sld xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"><p:cSld><p:spTree><p:sp><p:txBody><a:p><a:r><a:t>Slide Two Title</a:t></a:r></a:p><a:p><a:r><a:t>Second body</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld></p:sld>`,
		"ppt/slides/slide1.xml":  `<p:sld xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"><p:cSld><p:spTree><p:sp><p:txBody><a:p><a:r><a:t>Slide One Title</a:t></a:r></a:p><a:p><a:r><a:t>First body</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld></p:sld>`,
	}

	raw := buildSyntheticPPTX(t, slides, nil)
	pages, err := ExtractPPTX(raw)
	if err != nil {
		t.Fatalf("ExtractPPTX failed: %v", err)
	}
	if len(pages) != 3 {
		t.Fatalf("expected 3 slides, got %d", len(pages))
	}
	wantRefs := []string{"slide 1", "slide 2", "slide 10"}
	wantHeads := []string{"Slide One Title", "Slide Two Title", "Slide Ten Title"}
	for i := range pages {
		if pages[i].PageRef != wantRefs[i] {
			t.Errorf("slide[%d].PageRef = %q, want %q", i, pages[i].PageRef, wantRefs[i])
		}
		if pages[i].Heading != wantHeads[i] {
			t.Errorf("slide[%d].Heading = %q, want %q", i, pages[i].Heading, wantHeads[i])
		}
	}
}

func TestZipBombGuards(t *testing.T) {
	// 1) Exceed MaxZipEntries (> 500 entries).
	var entriesBuf bytes.Buffer
	zw := zip.NewWriter(&entriesBuf)
	for i := 0; i <= MaxZipEntries; i++ {
		w, err := zw.Create(fmt.Sprintf("dummy/%d.txt", i))
		if err != nil {
			t.Fatalf("create entry %d: %v", i, err)
		}
		_, _ = w.Write([]byte("x"))
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close entries zip: %v", err)
	}
	if _, err := ExtractDOCX(entriesBuf.Bytes()); err == nil || !strings.Contains(err.Error(), "zip bomb") {
		t.Fatalf("expected zip bomb entry-count error for DOCX, got: %v", err)
	}
	if _, err := ExtractPPTX(entriesBuf.Bytes()); err == nil || !strings.Contains(err.Error(), "zip bomb") {
		t.Fatalf("expected zip bomb entry-count error for PPTX, got: %v", err)
	}

	// 2) Exceed MaxDecompressedBytes (50 MiB + 1 KiB of compressed zeros inside word/document.xml).
	hugePayload := bytes.Repeat([]byte("A"), MaxDecompressedBytes+1024)
	bombDOCX := buildSyntheticDOCX(t, string(hugePayload), nil)
	if _, err := ExtractDOCX(bombDOCX); err == nil || !strings.Contains(err.Error(), "zip bomb") {
		t.Fatalf("expected zip bomb size error for DOCX, got: %v", err)
	}

	bombPPTX := buildSyntheticPPTX(t, map[string]string{
		"ppt/slides/slide1.xml": string(hugePayload),
	}, nil)
	if _, err := ExtractPPTX(bombPPTX); err == nil || !strings.Contains(err.Error(), "zip bomb") {
		t.Fatalf("expected zip bomb size error for PPTX, got: %v", err)
	}
}

func TestParseClientPagesAndExtractAuto(t *testing.T) {
	rawJSON := []byte(`[
		{"page": 1, "heading": "Overview", "text": "Packet switching basics."},
		{"page_ref": "p.2", "heading": "Delay", "text": "Transmission + propagation."}
	]`)
	pages, err := ParseClientPages(rawJSON)
	if err != nil {
		t.Fatalf("ParseClientPages failed: %v", err)
	}
	if len(pages) != 2 || pages[0].PageRef != "p.1" || pages[1].PageRef != "p.2" {
		t.Fatalf("unexpected client pages: %+v", pages)
	}

	// ExtractAuto should prefer clientPagesJSON when provided even for .pdf.
	autoPages, err := ExtractAuto(context.Background(), "notes.pdf", "notes", []byte("%PDF-1.4"), rawJSON, ExtractionConfig{})
	if err != nil {
		t.Fatalf("ExtractAuto with clientPagesJSON failed: %v", err)
	}
	if len(autoPages) != 2 {
		t.Fatalf("expected 2 pages, got %d", len(autoPages))
	}

	// PDF without clientPagesJSON and without ExtractorCmd should give friendly error.
	if _, err := ExtractAuto(context.Background(), "notes.pdf", "notes", []byte("%PDF-1.4"), nil, ExtractionConfig{}); err == nil {
		t.Fatal("expected error for PDF without client pages or ExtractorCmd")
	} else if !strings.Contains(err.Error(), "pdf.js") {
		t.Fatalf("expected friendly pdf.js guidance error, got: %v", err)
	}

	// PDF with a real ExtractorCmd hook (cross-platform command printing extracted text).
	var cmdStr string
	if runtime.GOOS == "windows" {
		cmdStr = "cmd /c echo Page 1 extracted"
	} else {
		cmdStr = "echo Page 1 extracted"
	}
	hookPages, err := ExtractAuto(context.Background(), "notes.pdf", "notes", []byte("%PDF-1.4"), nil, ExtractionConfig{
		ExtractorCmd: cmdStr,
	})
	if err != nil {
		t.Fatalf("ExtractAuto with ExtractorCmd failed: %v", err)
	}
	if len(hookPages) == 0 || !strings.Contains(hookPages[0].Text, "Page 1 extracted") {
		t.Fatalf("unexpected hookPages: %+v", hookPages)
	}

	// Unsupported extension.
	if _, err := ExtractAuto(context.Background(), "image.bin", "notes", []byte{1, 2, 3}, nil, ExtractionConfig{}); err == nil {
		t.Fatal("expected unsupported file type error")
	}
}

func TestChunkPagesAndFormatMarkdown(t *testing.T) {
	para := strings.Repeat("word ", 60) // 300 chars
	longText := strings.Join([]string{para, para, para, para}, "\n\n")
	pages := []ExtractedPage{
		{PageRef: "p.4", Heading: "Routing", Text: longText},
	}

	chunks := ChunkPages(pages, 650)
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks for 1200-char text with target 650, got %d", len(chunks))
	}
	for i, c := range chunks {
		if c.PageRef != "p.4" || c.Heading != "Routing" {
			t.Errorf("chunk[%d] lost metadata: %+v", i, c)
		}
		if len(c.Content) > 650 {
			t.Errorf("chunk[%d] exceeded targetChars (len=%d)", i, len(c.Content))
		}
	}

	// Single uninterrupted long line without spaces must still split safely.
	unbroken := []ExtractedPage{{PageRef: "line 1", Heading: "Blob", Text: strings.Repeat("X", 5000)}}
	unbrokenChunks := ChunkPages(unbroken, 0)
	if len(unbrokenChunks) < 3 {
		t.Fatalf("expected >= 3 chunks for 5000-char line at default 2200, got %d", len(unbrokenChunks))
	}
	for i, c := range unbrokenChunks {
		if len(c.Content) > DefaultChunkTargetChars {
			t.Errorf("unbroken chunk[%d] len %d > %d", i, len(c.Content), DefaultChunkTargetChars)
		}
	}

	md := FormatExtractedMarkdown("Lecture01.pdf", "notes", chunks)
	if !strings.Contains(md, "# Lecture01.pdf (notes)") || !strings.Contains(md, "## Routing [p.4]") {
		t.Fatalf("unexpected formatted markdown:\n%s", md)
	}
}

func TestStoreSaveReadDeleteAndPathTraversal(t *testing.T) {
	root := t.TempDir()
	store := &Store{RootDir: root}

	payload := []byte("hello study group")
	relPath, err := store.SaveFile("room1", "src1", "../../evil/notes.txt", payload)
	if err != nil {
		t.Fatalf("SaveFile failed: %v", err)
	}
	if strings.Contains(relPath, "..") {
		t.Fatalf("stored path must not contain '..': %q", relPath)
	}

	got, err := store.ReadFile(relPath)
	if err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("ReadFile = %q, want %q", got, payload)
	}

	// Path traversal attempts must be rejected.
	outsideFile := filepath.Join(filepath.Dir(root), "outside-secret.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	defer os.Remove(outsideFile)

	traversalPaths := []string{
		"../outside-secret.txt",
		"room1/../../outside-secret.txt",
		`..\outside-secret.txt`,
		outsideFile,
		".",
		"",
		"bad\x00path.txt",
	}
	for _, p := range traversalPaths {
		if _, err := store.ReadFile(p); err == nil {
			t.Errorf("ReadFile(%q) should have been blocked", p)
		}
		if err := store.DeleteFile(p); err == nil {
			t.Errorf("DeleteFile(%q) should have been blocked", p)
		}
	}

	if _, err := store.SaveFile("../escape", "src1", "a.txt", payload); err == nil {
		t.Error("SaveFile with traversal roomID should fail")
	}
	if _, err := store.SaveFile("room1", "../escape", "a.txt", payload); err == nil {
		t.Error("SaveFile with traversal sourceID should fail")
	}
	if _, err := store.SaveFile("room1", "src1", "..", payload); err == nil {
		t.Error("SaveFile with '..' filename should fail")
	}

	if err := store.DeleteFile(relPath); err != nil {
		t.Fatalf("DeleteFile failed: %v", err)
	}
	if _, err := store.ReadFile(relPath); !os.IsNotExist(err) {
		t.Fatalf("expected file deleted, got err: %v", err)
	}
}

func TestSplitShellArgsAndBuildExtractorArgs(t *testing.T) {
	args, err := splitShellArgs(`"C:\Program Files\poppler\pdftotext.exe" -layout`)
	if err != nil {
		t.Fatalf("splitShellArgs double quotes failed: %v", err)
	}
	if len(args) != 2 || args[0] != `C:\Program Files\poppler\pdftotext.exe` || args[1] != "-layout" {
		t.Fatalf("unexpected splitShellArgs output: %#v", args)
	}

	sArgs, err := splitShellArgs(`'C:\My Tools\pdftotext.exe' -enc UTF-8 -layout`)
	if err != nil {
		t.Fatalf("splitShellArgs single quotes failed: %v", err)
	}
	if len(sArgs) != 4 || sArgs[0] != `C:\My Tools\pdftotext.exe` || sArgs[2] != "UTF-8" {
		t.Fatalf("unexpected single-quote args: %#v", sArgs)
	}

	if _, err := splitShellArgs(`"C:\Program Files\unterminated`); err == nil {
		t.Fatal("expected error for unterminated quote")
	}

	// pdftotext.exe with quoted path + flags should still append [tmpPDF, "-"] for stdout mode.
	bin, built, usesOut, err := buildExtractorArgs(`"C:\Program Files\poppler\pdftotext.exe" -layout`, `C:\tmp\in.pdf`, `C:\tmp\out.txt`)
	if err != nil {
		t.Fatalf("buildExtractorArgs failed: %v", err)
	}
	if usesOut || bin != `C:\Program Files\poppler\pdftotext.exe` {
		t.Fatalf("unexpected bin/usesOut: bin=%q usesOut=%v", bin, usesOut)
	}
	if len(built) != 3 || built[0] != "-layout" || built[1] != `C:\tmp\in.pdf` || built[2] != "-" {
		t.Fatalf("expected [-layout tmpPDF -], got %#v", built)
	}

	// {in} and {out} placeholders should set usesOut=true and omit trailing "-".
	_, builtOut, usesOut2, err := buildExtractorArgs(`pdftotext -layout {in} {out}`, `/tmp/in.pdf`, `/tmp/out.txt`)
	if err != nil {
		t.Fatalf("buildExtractorArgs {in}/{out} failed: %v", err)
	}
	if !usesOut2 || len(builtOut) != 3 || builtOut[0] != "-layout" || builtOut[1] != "/tmp/in.pdf" || builtOut[2] != "/tmp/out.txt" {
		t.Fatalf("unexpected {in}/{out} args: %#v (usesOut=%v)", builtOut, usesOut2)
	}

	// {in} without {out} or trailing "-" for pdftotext should append "-".
	_, builtInOnly, usesOut3, err := buildExtractorArgs(`pdftotext -layout {in}`, `/tmp/in.pdf`, `/tmp/out.txt`)
	if err != nil {
		t.Fatalf("buildExtractorArgs {in} only failed: %v", err)
	}
	if usesOut3 || len(builtInOnly) != 3 || builtInOnly[2] != "-" {
		t.Fatalf("expected trailing '-' appended for {in}-only pdftotext, got %#v", builtInOnly)
	}

	// End-to-end {out} execution via ExtractorCmd.
	var outCmd string
	if runtime.GOOS == "windows" {
		outCmd = `cmd /c "echo OutFile Page 1 > {out}"`
	} else {
		outCmd = `sh -c "echo OutFile Page 1 > {out}"`
	}
	res, err := ExtractAutoResult(context.Background(), "doc.pdf", "notes", []byte("%PDF-1.4"), nil, ExtractionConfig{
		ExtractorCmd: outCmd,
	})
	if err != nil {
		t.Fatalf("ExtractAutoResult with {out} failed: %v", err)
	}
	if len(res.Pages) != 1 || !strings.Contains(res.Pages[0].Text, "OutFile Page 1") {
		t.Fatalf("unexpected {out} extraction result: %+v", res)
	}
}

func TestScannedPDFEmptyPagesAndWarnings(t *testing.T) {
	// Empty page with a "Page 1" heading must NOT be turned into text "Page 1".
	allEmpty := []byte(`[
		{"page": 1, "heading": "Page 1", "text": "   "},
		{"page": 2, "heading": "Page 2", "text": ""}
	]`)
	if _, err := ParseClientPagesResult(allEmpty); err == nil {
		t.Fatal("expected actionable scanned-PDF error when all pages are empty")
	} else if !strings.Contains(strings.ToLower(err.Error()), "scanned") {
		t.Fatalf("expected scanned PDF error message, got: %v", err)
	}

	// >50% empty pages (2 of 3) should drop blank pages, track EmptyPagesSkipped, and warn.
	mostlyEmpty := []byte(`[
		{"page": 1, "heading": "Page 1", "text": ""},
		{"page": 2, "heading": "Page 2", "text": "Actual lecture content on page 2."},
		{"page": 3, "heading": "Page 3", "text": " \n\t "}
	]`)
	res, err := ExtractAutoResult(context.Background(), "scan.pdf", "notes", []byte("%PDF-1.4"), mostlyEmpty, ExtractionConfig{})
	if err != nil {
		t.Fatalf("ExtractAutoResult mostlyEmpty failed: %v", err)
	}
	if res.EmptyPagesSkipped != 2 {
		t.Fatalf("expected EmptyPagesSkipped=2, got %d", res.EmptyPagesSkipped)
	}
	if len(res.Pages) != 1 || res.Pages[0].PageRef != "p.2" {
		t.Fatalf("unexpected remaining pages: %+v", res.Pages)
	}
	if len(res.Warnings) == 0 {
		t.Fatal("expected warning when >50% of PDF pages were empty")
	}

	// <=50% empty pages (1 of 3) should skip without warning.
	oneEmpty := []byte(`[
		{"page": 1, "heading": "Intro", "text": "Page 1 text"},
		{"page": 2, "heading": "Page 2", "text": ""},
		{"page": 3, "heading": "Outro", "text": "Page 3 text"}
	]`)
	res2, err := ParseClientPagesResult(oneEmpty)
	if err != nil {
		t.Fatalf("ParseClientPagesResult oneEmpty failed: %v", err)
	}
	if res2.EmptyPagesSkipped != 1 || len(res2.Pages) != 2 || len(res2.Warnings) != 0 {
		t.Fatalf("unexpected oneEmpty result: %+v", res2)
	}
}

func TestImageUploadsAndVisionHook(t *testing.T) {
	for _, name := range []string{"board.png", "diagram.jpg", "photo.jpeg", "slide.webp"} {
		res, err := ExtractAutoResult(context.Background(), name, "notes", []byte("fake-image-bytes"), nil, ExtractionConfig{})
		if err != nil {
			t.Fatalf("ExtractAutoResult(%s) failed: %v", name, err)
		}
		if !res.IsImage {
			t.Fatalf("expected IsImage=true for %s", name)
		}
		if len(res.Pages) != 1 || !strings.Contains(res.Pages[0].Text, "[IMAGE SOURCE: "+name+" — visual/OCR pending]") {
			t.Fatalf("unexpected image page for %s: %+v", name, res.Pages)
		}
	}

	// VisionFunc hook should populate page text and receive detected MIME type.
	var gotMime string
	res, err := ExtractAutoResult(context.Background(), "whiteboard.png", "notes", []byte{0x89, 'P', 'N', 'G'}, nil, ExtractionConfig{
		VisionFunc: func(_ context.Context, filename, mime string, data []byte) (string, error) {
			gotMime = mime
			return "TCP Congestion Window Sawtooth", nil
		},
	})
	if err != nil {
		t.Fatalf("ExtractAutoResult with VisionFunc failed: %v", err)
	}
	if !res.IsImage || gotMime != "image/png" || len(res.Pages) != 1 || res.Pages[0].Text != "TCP Congestion Window Sawtooth" {
		t.Fatalf("unexpected VisionFunc result: mime=%q res=%+v", gotMime, res)
	}
}

func TestChunkPagesMergesAdjacentShortPages(t *testing.T) {
	slides := []ExtractedPage{
		{PageRef: "slide 1", Heading: "Intro", Text: "Intro\nWelcome to networking."},
		{PageRef: "slide 2", Heading: "Layering", Text: "OSI vs TCP/IP model."},
		{PageRef: "slide 3", Heading: "Delay", Text: "Delay\nPropagation and transmission delay."},
	}
	chunks := ChunkPages(slides, 500)
	if len(chunks) != 1 {
		t.Fatalf("expected 3 short slides to merge into 1 chunk, got %d: %+v", len(chunks), chunks)
	}
	if chunks[0].PageRef != "slide 1-3" {
		t.Fatalf("expected merged PageRef 'slide 1-3', got %q", chunks[0].PageRef)
	}
	if !strings.Contains(chunks[0].Content, "Welcome to networking") ||
		!strings.Contains(chunks[0].Content, "Layering\nOSI vs TCP/IP model.") ||
		!strings.Contains(chunks[0].Content, "Propagation and transmission delay.") {
		t.Fatalf("merged content missing slide bodies: %q", chunks[0].Content)
	}

	// Numeric p.1 + p.2 merging, followed by an oversized p.3 that splits independently.
	mixed := []ExtractedPage{
		{PageRef: "p.1", Heading: "Title", Text: "Short page one."},
		{PageRef: "p.2", Heading: "Summary", Text: "Short page two."},
		{PageRef: "p.3", Heading: "Deep Dive", Text: strings.Repeat("packet ", 150)},
		{PageRef: "p.4", Heading: "End", Text: "Closing note."},
	}
	mixedChunks := ChunkPages(mixed, 400)
	if len(mixedChunks) < 4 {
		t.Fatalf("expected >=4 chunks, got %d: %+v", len(mixedChunks), mixedChunks)
	}
	if mixedChunks[0].PageRef != "p.1-2" {
		t.Fatalf("expected first merged PageRef 'p.1-2', got %q", mixedChunks[0].PageRef)
	}
	if mixedChunks[len(mixedChunks)-1].PageRef != "p.4" {
		t.Fatalf("expected trailing PageRef 'p.4', got %q", mixedChunks[len(mixedChunks)-1].PageRef)
	}
}

func TestExpandedSourceCodeExtensions(t *testing.T) {
	exts := []string{
		".h", ".hpp", ".jsx", ".tsx", ".sql", ".sh", ".rb",
		".kt", ".yml", ".yaml", ".toml", ".xml", ".html", ".css", ".mdx",
	}
	for _, ext := range exts {
		name := "sample" + ext
		content := "# comment or heading\nbody line for " + ext + "\n"
		res, err := ExtractAutoResult(context.Background(), name, "reference", []byte(content), nil, ExtractionConfig{})
		if err != nil {
			t.Fatalf("ExtractAutoResult(%s) failed: %v", name, err)
		}
		if len(res.Pages) == 0 {
			t.Fatalf("expected extracted pages for %s", name)
		}
		// Non-markdown code/config files must not split '# ' comments into headings.
		if ext != ".mdx" && (len(res.Pages) != 1 || res.Pages[0].Heading != name) {
			t.Fatalf("expected single page with filename heading for %s, got %+v", name, res.Pages)
		}
	}
}
