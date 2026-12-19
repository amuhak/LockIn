package server

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io/fs"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/library"
	"github.com/amuhak/lockin/internal/room"
)

type zEntry struct {
	name     string
	data     []byte
	flags    uint16
	declared uint64 // overrides the declared uncompressed size (lying header)
}

func makeZip(t *testing.T, entries ...zEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		var comp bytes.Buffer
		fw, _ := flate.NewWriter(&comp, flate.BestCompression)
		_, _ = fw.Write(e.data)
		_ = fw.Close()
		fh := &zip.FileHeader{
			Name: e.name, Method: zip.Deflate, Flags: e.flags,
			CRC32:              crc32.ChecksumIEEE(e.data),
			CompressedSize64:   uint64(comp.Len()),
			UncompressedSize64: uint64(len(e.data)),
		}
		if e.declared != 0 {
			fh.UncompressedSize64 = e.declared
		}
		w, err := zw.CreateRaw(fh)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(comp.Bytes())
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type zipEnv struct {
	db     *db.DB
	roomID string
	client *http.Client
	url    string
	root   string
}

func newZipEnv(t *testing.T, hosted bool) *zipEnv {
	t.Helper()
	root := t.TempDir()
	if hosted {
		srv, ts := newHostedTestServer(t)
		srv.libStore = &library.Store{RootDir: root}
		owner := registerAccount(t, ts, "zipowner")
		fx := newHostedRoom(t, srv, ts, owner, "Zip Room", false)
		return &zipEnv{db: srv.db, roomID: fx.roomID, client: owner, url: fx.roomBase + "/sources", root: root}
	}
	env := setupTestServer(t, false, room.Config{})
	env.srv.libStore = &library.Store{RootDir: root}
	base := env.ts.URL + "/api/r/" + env.roomID
	c := newClientWithJar(t)
	if r, _ := doReq(t, c, "POST", base+"/join", map[string]string{"display_name": "Zipper"}, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("join failed: %d", r.StatusCode)
	}
	return &zipEnv{db: env.db, roomID: env.roomID, client: c, url: base + "/sources", root: root}
}

type zipResp struct {
	Archive bool `json:"archive"`
	Added   []struct {
		Filename   string `json:"filename"`
		ChunkCount int    `json:"chunk_count"`
	} `json:"added"`
	Skipped []struct {
		Name   string `json:"name"`
		Code   string `json:"code"`
		Reason string `json:"reason"`
	} `json:"skipped"`
	AddedCount   int    `json:"added_count"`
	SkippedCount int    `json:"skipped_count"`
	Error        string `json:"error"`
}

func (e *zipEnv) upload(t *testing.T, z []byte) (int, zipResp, string) {
	t.Helper()
	resp, raw := doMultipartUpload(t, e.client, e.url, "file", "bundle.zip", z, map[string]string{"tag": "notes"})
	var out zipResp
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out, string(raw)
}

func (e *zipEnv) skipCodes(r zipResp) map[string]int {
	m := map[string]int{}
	for _, s := range r.Skipped {
		m[s.Code]++
	}
	return m
}

func (e *zipEnv) storedFiles(t *testing.T) int {
	t.Helper()
	n := 0
	_ = filepath.WalkDir(e.root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return nil
	})
	return n
}

// requireNothingKept asserts a hard-failed zip left no DB rows, no quota usage and no files.
func (e *zipEnv) requireNothingKept(t *testing.T) {
	t.Helper()
	srcs, err := e.db.ListRoomSources(e.roomID)
	if err != nil || len(srcs) != 0 {
		t.Fatalf("sources left behind: %v (err %v)", srcs, err)
	}
	if used, _ := e.db.RoomStorageBytes(e.roomID); used != 0 {
		t.Fatalf("quota accounting not restored: %d bytes", used)
	}
	if n := e.storedFiles(t); n != 0 {
		t.Fatalf("%d files left on disk", n)
	}
}

func TestZipUploadNormal(t *testing.T) {
	e := newZipEnv(t, false)
	status, out, raw := e.upload(t, makeZip(t,
		zEntry{name: "week1/notes.md", data: []byte("# Week 1\nRouting basics: distance vector and link state.")},
		zEntry{name: "week2/notes.md", data: []byte("# Week 2\nTransport layer: TCP congestion control and flow control.")},
		zEntry{name: "code/main.go", data: []byte("package main\nfunc main() {}")},
	))
	if status != http.StatusCreated || !out.Archive || out.AddedCount != 3 || out.SkippedCount != 0 {
		t.Fatalf("status %d: %s", status, raw)
	}
	for _, a := range out.Added {
		if a.ChunkCount == 0 || strings.Contains(a.Filename, "/") {
			t.Fatalf("bad added entry %+v", a)
		}
	}
	srcs, _ := e.db.ListRoomSources(e.roomID)
	if len(srcs) != 3 {
		t.Fatalf("want 3 sources, got %d", len(srcs))
	}
}

func TestZipUploadTraversalNamesSkippedAndNeverEscape(t *testing.T) {
	e := newZipEnv(t, false)
	status, out, raw := e.upload(t, makeZip(t,
		zEntry{name: "../x.md", data: []byte("x1")},
		zEntry{name: "/abs.md", data: []byte("x2")},
		zEntry{name: `C:\x.md`, data: []byte("x3")},
		zEntry{name: `..\..\win.md`, data: []byte("x4")},
		zEntry{name: "good.md", data: []byte("# Good\nThis file is perfectly fine and has content.")},
	))
	if status != http.StatusCreated || out.AddedCount != 1 || e.skipCodes(out)[library.SkipUnsafePath] != 4 {
		t.Fatalf("status %d: %s", status, raw)
	}
	if out.Added[0].Filename != "good.md" {
		t.Fatalf("unexpected stored name %q", out.Added[0].Filename)
	}
	// Nothing was written outside the library root next to it.
	parent, _ := os.ReadDir(filepath.Dir(e.root))
	for _, d := range parent {
		if d.Name() == "x.md" || d.Name() == "abs.md" {
			t.Fatalf("traversal wrote %s outside the root", d.Name())
		}
	}
}

func TestZipUploadRatioBombRollsBackEverything(t *testing.T) {
	e := newZipEnv(t, false)
	status, out, raw := e.upload(t, makeZip(t,
		zEntry{name: "a.md", data: []byte("# A\nAlpha notes with enough words to index.")},
		zEntry{name: "b.md", data: []byte("# B\nBeta notes with enough words to index.")},
		zEntry{name: "bomb.txt", data: make([]byte, 20<<20)},
	))
	if status != http.StatusRequestEntityTooLarge || !strings.Contains(out.Error, "ratio") || !strings.Contains(out.Error, "nothing from this zip") {
		t.Fatalf("status %d: %s", status, raw)
	}
	e.requireNothingKept(t)
}

func TestZipUploadLyingHeaderRollsBack(t *testing.T) {
	e := newZipEnv(t, false)
	rnd := make([]byte, 6<<20)
	rand.New(rand.NewSource(7)).Read(rnd)
	status, out, raw := e.upload(t, makeZip(t,
		zEntry{name: "a.md", data: []byte("# A\nAlpha notes with enough words to index.")},
		zEntry{name: "liar.txt", data: rnd, declared: 100},
	))
	if status != http.StatusBadRequest && status != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d: %s", status, raw)
	}
	if !strings.Contains(out.Error, "nothing from this zip") {
		t.Fatalf("%s", raw)
	}
	e.requireNothingKept(t)
}

func TestZipUploadTooManyEntries(t *testing.T) {
	e := newZipEnv(t, false)
	var es []zEntry
	for i := 0; i <= library.MaxBulkZipEntries; i++ {
		es = append(es, zEntry{name: fmt.Sprintf("f%d.md", i), data: []byte(fmt.Sprintf("# %d\nbody", i))})
	}
	status, _, raw := e.upload(t, makeZip(t, es...))
	if status != http.StatusRequestEntityTooLarge || !strings.Contains(raw, "entries") {
		t.Fatalf("status %d: %s", status, raw)
	}
	e.requireNothingKept(t)
}

func TestZipUploadNestedAndEncryptedAndUnsupported(t *testing.T) {
	e := newZipEnv(t, false)
	inner := makeZip(t, zEntry{name: "in.md", data: []byte("# inner")})
	status, out, raw := e.upload(t, makeZip(t,
		zEntry{name: "inner.zip", data: inner},
		zEntry{name: "pack.tar.gz", data: []byte("x")},
		zEntry{name: "secret.md", data: []byte("# s"), flags: 0x1},
		zEntry{name: "movie.mp4", data: []byte("x")},
		zEntry{name: "run.exe", data: []byte("MZ")},
		zEntry{name: "keep.md", data: []byte("# Keep\nThis one is kept because it is a normal note.")},
	))
	codes := e.skipCodes(out)
	if status != http.StatusCreated || out.AddedCount != 1 || codes[library.SkipNested] != 2 ||
		codes[library.SkipEncrypted] != 1 || codes[library.SkipUnsupportedType] != 2 {
		t.Fatalf("status %d codes %v: %s", status, codes, raw)
	}
}

func TestZipUploadDuplicates(t *testing.T) {
	e := newZipEnv(t, false)
	if r, raw := doMultipartUpload(t, e.client, e.url, "file", "pre.md", []byte("# Already here\nSeed document body text."), nil); r.StatusCode != http.StatusCreated {
		t.Fatalf("seed upload: %d %s", r.StatusCode, raw)
	}
	status, out, raw := e.upload(t, makeZip(t,
		zEntry{name: "one.md", data: []byte("# Same\nIdentical body text for duplicate detection.")},
		zEntry{name: "sub/two.md", data: []byte("# Same\nIdentical body text for duplicate detection.")}, // duplicate inside the zip
		zEntry{name: "pre-copy.md", data: []byte("# Already here\nSeed document body text.")},            // duplicate of an existing source
		zEntry{name: "three.md", data: []byte("# Different\nA genuinely different body of text.")},
	))
	if status != http.StatusCreated || out.AddedCount != 2 || e.skipCodes(out)[library.SkipDuplicate] != 2 {
		t.Fatalf("status %d: %s", status, raw)
	}
	srcs, _ := e.db.ListRoomSources(e.roomID)
	if len(srcs) != 3 {
		t.Fatalf("want 3 sources, got %d", len(srcs))
	}
}

func TestZipUploadOverQuotaSkipsEntriesAndKeepsAccountingExact(t *testing.T) {
	e := newZipEnv(t, true)
	// Pre-fill the room to leave exactly 100 bytes of quota.
	room0 := int64(library.MaxRoomQuotaBytes - 100)
	if err := e.db.CreateSourceWithChunks(&db.SourceRow{
		ID: "src_prefill", RoomID: e.roomID, Filename: "big.md", Tag: "notes", SHA256: "prefill",
		ByteSize: room0, StoragePath: "x", Enabled: true, Approved: true,
	}, nil); err != nil {
		t.Fatal(err)
	}
	status, out, raw := e.upload(t, makeZip(t,
		zEntry{name: "fits.md", data: []byte("# Fits\nfits in quota body")},
		zEntry{name: "big.md", data: bytes.Repeat([]byte("line of notes\n"), 200)}, // 2800 B: over quota
		zEntry{name: "also-fits.md", data: []byte("# Tiny\nsmall note")},
	))
	if status != http.StatusCreated || out.AddedCount != 2 || e.skipCodes(out)[library.SkipOverQuota] != 1 {
		t.Fatalf("status %d: %s", status, raw)
	}
	used, _ := e.db.RoomStorageBytes(e.roomID)
	if used > library.MaxRoomQuotaBytes {
		t.Fatalf("quota exceeded: %d", used)
	}
	// Quota exhausted entirely: every further entry is skipped, none ingested.
	status, out, raw = e.upload(t, makeZip(t, zEntry{name: "z.md", data: bytes.Repeat([]byte("q"), 500)}))
	if status != http.StatusCreated || out.AddedCount != 0 || e.skipCodes(out)[library.SkipOverQuota] != 1 {
		t.Fatalf("status %d: %s", status, raw)
	}
}

func TestZipUploadRejectsNonZipAndEmpty(t *testing.T) {
	e := newZipEnv(t, false)
	resp, raw := doMultipartUpload(t, e.client, e.url, "file", "fake.zip", []byte("this is not a zip"), nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status %d: %s", resp.StatusCode, raw)
	}
	e.requireNothingKept(t)
}

// With every unpack slot taken, a zip is refused (429) before its bytes are read, and
// nothing is ingested; the slot is free again afterwards.
func TestZipUploadBusyRefusedBeforeRead(t *testing.T) {
	e := newZipEnv(t, false)
	for i := 0; i < cap(zipSlots); i++ {
		zipSlots <- struct{}{}
	}
	status, _, raw := e.upload(t, makeZip(t, zEntry{name: "a.md", data: []byte("# A\nbusy check")}))
	for i := 0; i < cap(zipSlots); i++ {
		<-zipSlots
	}
	if status != http.StatusTooManyRequests {
		t.Fatalf("want 429 while all slots are busy, got %d: %s", status, raw)
	}
	if srcs, _ := e.db.ListRoomSources(e.roomID); len(srcs) != 0 {
		t.Fatalf("busy upload ingested %d sources", len(srcs))
	}
	if status, _, raw := e.upload(t, makeZip(t, zEntry{name: "a.md", data: []byte("# A\nbusy check")})); status != http.StatusCreated {
		t.Fatalf("want 201 once a slot is free, got %d: %s", status, raw)
	}
}
