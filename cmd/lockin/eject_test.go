package main

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/amuhak/lockin/ui"
)

func TestEjectUIWritesCompleteTree(t *testing.T) {
	out := filepath.Join(t.TempDir(), "ui")
	if err := runEjectUI([]string{"--out", out}); err != nil {
		t.Fatalf("eject: %v", err)
	}

	want := map[string]struct {
		fsys fs.FS
		path string
	}{
		"index.html":                      {ui.SourceFS, "index.html"},
		"app.js":                          {ui.SourceFS, "app.js"},
		"style.css":                       {ui.SourceFS, "style.css"},
		"tokens.css":                      {ui.SourceFS, "tokens.css"},
		"vendor/katex/katex.min.js":       {ui.DistFS, "dist/vendor/katex/katex.min.js"},
		"vendor/katex/katex.min.css":      {ui.DistFS, "dist/vendor/katex/katex.min.css"},
		"vendor/mermaid/mermaid.min.js":   {ui.DistFS, "dist/vendor/mermaid/mermaid.min.js"},
		"vendor/pdfjs/pdf.min.mjs":        {ui.DistFS, "dist/vendor/pdfjs/pdf.min.mjs"},
		"vendor/pdfjs/pdf.worker.min.mjs": {ui.DistFS, "dist/vendor/pdfjs/pdf.worker.min.mjs"},
	}
	for rel, src := range want {
		exp, err := fs.ReadFile(src.fsys, src.path)
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("missing ejected %s: %v", rel, err)
		}
		if !bytes.Equal(got, exp) {
			t.Fatalf("%s content mismatch", rel)
		}
	}
	fonts, err := os.ReadDir(filepath.Join(out, "vendor", "katex", "fonts"))
	if err != nil || len(fonts) == 0 {
		t.Fatalf("katex fonts not ejected: %v", err)
	}
	// Minified dist shell is not ejected; the source index.html references the sources.
	if _, err := os.Stat(filepath.Join(out, "app.min.js")); err == nil {
		t.Fatal("app.min.js should not be ejected")
	}
}

func TestEjectUIRefusesOverwriteWithoutForce(t *testing.T) {
	out := t.TempDir()
	const mine = "my edits"
	stylePath := filepath.Join(out, "style.css")
	if err := os.WriteFile(stylePath, []byte(mine), 0o644); err != nil {
		t.Fatal(err)
	}

	err := runEjectUI([]string{"--out", out})
	if err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("want overwrite refusal, got %v", err)
	}
	// Nothing written: the pre-check aborts before any file lands.
	if got, _ := os.ReadFile(stylePath); string(got) != mine {
		t.Fatalf("style.css clobbered: %q", got)
	}
	if _, err := os.Stat(filepath.Join(out, "app.js")); err == nil {
		t.Fatal("eject wrote files despite refusing")
	}

	if err := runEjectUI([]string{"--out", out, "--force"}); err != nil {
		t.Fatalf("eject --force: %v", err)
	}
	exp, _ := fs.ReadFile(ui.SourceFS, "style.css")
	if got, _ := os.ReadFile(stylePath); !bytes.Equal(got, exp) {
		t.Fatal("--force did not overwrite style.css")
	}
}

func TestEjectUIRejectsNonLocalPaths(t *testing.T) {
	out := t.TempDir()
	for _, name := range []string{"../escape.txt", "/abs.txt", "a/../../escape.txt"} {
		if err := ejectUI(out, map[string][]byte{name: []byte("x")}, true); err == nil {
			t.Fatalf("%q: want error", name)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(out), "escape.txt")); err == nil {
		t.Fatal("file escaped output dir")
	}
}
