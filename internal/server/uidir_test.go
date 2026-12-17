package server

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/amuhak/grind/internal/auth"
	"github.com/amuhak/grind/internal/db"
	"github.com/amuhak/grind/internal/room"
	"github.com/amuhak/grind/ui"
)

func newUIDirServer(t *testing.T, uiDir string) *Server {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "uidir.db"))
	if err != nil {
		t.Fatal(err)
	}
	rawTok, tokHash, err := auth.GenerateRoomToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.EnsureDefaultRoom("default", "UI Dir Room", "agent", tokHash); err != nil {
		t.Fatal(err)
	}
	authMgr, err := auth.NewManager(database)
	if err != nil {
		t.Fatal(err)
	}
	hub, err := room.NewHub(database, room.Config{RoomID: "default"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		hub.Close()
		_ = database.Close()
	})
	srv, err := New(database, authMgr, hub, Options{
		RoomID:       "default",
		UIDir:        uiDir,
		RawRoomToken: rawTok,
		TokenHash:    tokHash,
	})
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

func getStatic(srv *Server, p string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "http://grind.local"+p, nil))
	return rec
}

func TestUIDirLayersOverEmbedded(t *testing.T) {
	uiDir := t.TempDir()
	const override = "/* disk override */"
	if err := os.WriteFile(filepath.Join(uiDir, "style.min.css"), []byte(override), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(uiDir, "vendor"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := newUIDirServer(t, uiDir)

	// Disk file overrides the embedded copy.
	if rec := getStatic(srv, "/style.min.css"); rec.Code != http.StatusOK || rec.Body.String() != override {
		t.Fatalf("disk override: got %d %q", rec.Code, rec.Body.String())
	}

	// Files absent on disk fall back to the embedded dist (incl. lazy vendors).
	for _, p := range []string{"/", "/index.html", "/app.min.js", "/vendor/katex/katex.min.js", "/vendor/mermaid/mermaid.min.js", "/vendor/pdfjs/pdf.min.mjs", "/vendor/pdfjs/pdf.worker.min.mjs"} {
		rel := strings.TrimPrefix(p, "/")
		if rel == "" {
			rel = "index.html"
		}
		want, err := fs.ReadFile(ui.DistFS, "dist/"+rel)
		if err != nil {
			t.Fatal(err)
		}
		rec := getStatic(srv, p)
		if rec.Code != http.StatusOK || rec.Body.String() != string(want) {
			t.Fatalf("fallback %s: got %d (len %d, want %d)", p, rec.Code, rec.Body.Len(), len(want))
		}
	}

	// Unminified sources referenced by an ejected index.html fall back to SourceFS.
	for _, name := range []string{"app.js", "style.css", "tokens.css"} {
		want, err := fs.ReadFile(ui.SourceFS, name)
		if err != nil {
			t.Fatal(err)
		}
		if rec := getStatic(srv, "/"+name); rec.Code != http.StatusOK || rec.Body.String() != string(want) {
			t.Fatalf("source fallback /%s: got %d", name, rec.Code)
		}
	}

	// A directory on disk is not served; the missing file still 404s.
	if rec := getStatic(srv, "/vendor"); rec.Code != http.StatusNotFound {
		t.Fatalf("directory /vendor: want 404, got %d", rec.Code)
	}
	if rec := getStatic(srv, "/nope.js"); rec.Code != http.StatusNotFound {
		t.Fatalf("missing /nope.js: want 404, got %d", rec.Code)
	}

	// Room page falls back to the embedded index.html when the disk has none...
	embeddedIndex, _ := fs.ReadFile(ui.DistFS, "dist/index.html")
	if rec := getStatic(srv, "/r/default"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "app.min.js") {
		t.Fatalf("/r/default fallback: got %d (embedded len %d)", rec.Code, len(embeddedIndex))
	}
	// ...and uses the disk copy once present.
	if err := os.WriteFile(filepath.Join(uiDir, "index.html"), []byte("<html><body>DISK INDEX</body></html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rec := getStatic(srv, "/r/default"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "DISK INDEX") {
		t.Fatalf("/r/default disk index: got %d %q", rec.Code, rec.Body.String())
	}
	if rec := getStatic(srv, "/"); !strings.Contains(rec.Body.String(), "DISK INDEX") {
		t.Fatalf("/ disk index: got %q", rec.Body.String())
	}
}

func TestUIDirBlocksTraversalAndSymlinkEscape(t *testing.T) {
	parent := t.TempDir()
	uiDir := filepath.Join(parent, "ui")
	if err := os.MkdirAll(uiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const canary = "GRIND_UIDIR_CANARY_31c7"
	secret := filepath.Join(parent, "secret.txt")
	if err := os.WriteFile(secret, []byte(canary), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinked := os.Symlink(secret, filepath.Join(uiDir, "leak.txt")) == nil
	srv := newUIDirServer(t, uiDir)

	paths := []string{"/../secret.txt", "/..%2fsecret.txt", "/..%5csecret.txt", "/vendor/../../secret.txt"}
	if symlinked {
		paths = append(paths, "/leak.txt")
	}
	for _, p := range paths {
		rec := getStatic(srv, p)
		if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), canary) {
			t.Fatalf("%s escaped ui-dir: %d %q", p, rec.Code, rec.Body.String())
		}
	}
	if !symlinked {
		t.Log("symlink creation unavailable; symlink escape case skipped")
	}
}
