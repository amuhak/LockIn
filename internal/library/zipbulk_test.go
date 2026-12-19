package library

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"math/rand"
	"os"
	"strings"
	"testing"
	"time"
)

type testEntry struct {
	name  string
	data  []byte
	mode  os.FileMode
	flags uint16
	// declared, when non-zero, overrides the declared uncompressed size (a lying header).
	declared uint64
}

func deflateBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	fw, err := flate.NewWriter(&b, flate.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := fw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// buildZip writes every entry raw so tests control flags, modes and declared sizes exactly.
func buildZip(t *testing.T, entries ...testEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		comp := deflateBytes(t, e.data)
		if e.mode.IsDir() {
			comp = nil
		}
		fh := &zip.FileHeader{
			Name:               e.name,
			Method:             zip.Deflate,
			Flags:              e.flags,
			CRC32:              crc32.ChecksumIEEE(e.data),
			CompressedSize64:   uint64(len(comp)),
			UncompressedSize64: uint64(len(e.data)),
		}
		if e.declared != 0 {
			fh.UncompressedSize64 = e.declared
		}
		if e.mode != 0 {
			fh.SetMode(e.mode)
		}
		w, err := zw.CreateRaw(fh)
		if err != nil {
			t.Fatal(err)
		}
		if len(comp) > 0 {
			if _, err := w.Write(comp); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(1)).Read(b)
	return b
}

type walkOut struct {
	visited []string
	skipped []ZipSkip
	err     error
}

func walk(t *testing.T, z []byte, lim ZipLimits, cap EntryCap) walkOut {
	t.Helper()
	var out walkOut
	out.skipped, out.err = WalkZip(context.Background(), z, lim,
		func() EntryCap { return cap },
		func(display, base string, data []byte) error {
			out.visited = append(out.visited, base)
			return nil
		})
	return out
}

var defaultCap = EntryCap{Max: MaxUploadBytes, Code: SkipTooLarge}

func skipCodes(s []ZipSkip) []string {
	var c []string
	for _, k := range s {
		c = append(c, k.Code)
	}
	return c
}

func wantZipErr(t *testing.T, err error, kind string) {
	t.Helper()
	var ze *ZipError
	if !errors.As(err, &ze) || ze.Kind != kind {
		t.Fatalf("want ZipError kind %q, got %v", kind, err)
	}
}

func TestWalkZipNormal(t *testing.T) {
	z := buildZip(t,
		testEntry{name: "notes/", mode: os.ModeDir | 0o755},
		testEntry{name: "notes/week1.md", data: []byte("# Week 1\nhello")},
		testEntry{name: "src/main.go", data: []byte("package main")},
		testEntry{name: "a.txt", data: []byte("plain")},
	)
	out := walk(t, z, ZipLimits{}, defaultCap)
	if out.err != nil {
		t.Fatal(out.err)
	}
	if strings.Join(out.visited, ",") != "week1.md,main.go,a.txt" || len(out.skipped) != 0 {
		t.Fatalf("visited=%v skipped=%v", out.visited, out.skipped)
	}
}

func TestWalkZipUnsafePathsSkipped(t *testing.T) {
	z := buildZip(t,
		testEntry{name: "../x.md", data: []byte("x")},
		testEntry{name: "/abs.md", data: []byte("x")},
		testEntry{name: `C:\x.md`, data: []byte("x")},
		testEntry{name: "a/../../y.md", data: []byte("x")},
		testEntry{name: `..\z.md`, data: []byte("x")},
		testEntry{name: "ok.md", data: []byte("fine")},
	)
	out := walk(t, z, ZipLimits{}, defaultCap)
	if out.err != nil {
		t.Fatal(out.err)
	}
	if len(out.visited) != 1 || out.visited[0] != "ok.md" {
		t.Fatalf("visited=%v", out.visited)
	}
	if len(out.skipped) != 5 {
		t.Fatalf("skipped=%v", out.skipped)
	}
	for _, s := range out.skipped {
		if s.Code != SkipUnsafePath {
			t.Fatalf("want unsafe_path, got %+v", s)
		}
	}
}

func TestWalkZipRatioBomb(t *testing.T) {
	z := buildZip(t,
		testEntry{name: "first.md", data: []byte("fine")},
		testEntry{name: "bomb.txt", data: make([]byte, 20<<20)}, // zeros: ~1000:1
	)
	if len(z) > 64<<10 {
		t.Fatalf("bomb unexpectedly large: %d", len(z))
	}
	out := walk(t, z, ZipLimits{}, defaultCap)
	wantZipErr(t, out.err, ZipRatioExceeded)
	if len(out.visited) != 1 {
		t.Fatalf("only the entry before the bomb may be visited, got %v", out.visited)
	}
}

func TestWalkZipSmallHighRatioAllowed(t *testing.T) {
	z := buildZip(t, testEntry{name: "zeros.txt", data: bytes.Repeat([]byte("a"), 512<<10)})
	if out := walk(t, z, ZipLimits{}, defaultCap); out.err != nil || len(out.visited) != 1 {
		t.Fatalf("below ratio min size must pass: %+v", out)
	}
}

// A header that declares 100 bytes while the stream inflates to ~8 MiB. The declared size is never
// trusted: the entry is read through ctxReader+io.LimitReader (bounded by the smallest of entry cap,
// ratio cap and remaining total) and any mismatch is a hard ZipCorrupt abort. Go's own zip reader
// also rejects a stream longer than its declared size; the LimitReader is the backstop that holds
// even if it did not, so the bound below is asserted on every limit configuration.
func TestWalkZipLyingHeaderRejected(t *testing.T) {
	real := randBytes(8 << 20) // incompressible, so the ratio check is not what fires
	z := buildZip(t, testEntry{name: "liar.txt", data: real, declared: 100})

	for name, tc := range map[string]struct {
		lim ZipLimits
		cap EntryCap
	}{
		"default":     {ZipLimits{}, defaultCap},
		"small cap":   {ZipLimits{}, EntryCap{Max: 1 << 20, Code: SkipTooLarge}},
		"small total": {ZipLimits{MaxTotalBytes: 1 << 20}, defaultCap},
	} {
		out := walk(t, z, tc.lim, tc.cap)
		if len(out.visited) != 0 {
			t.Fatalf("%s: lying entry reached visit", name)
		}
		var ze *ZipError
		if !errors.As(out.err, &ze) || (ze.Kind != ZipCorrupt && ze.Kind != ZipTooLarge) {
			t.Fatalf("%s: want hard failure, got err=%v skipped=%v", name, out.err, out.skipped)
		}
	}
}

func TestWalkZipTotalCeiling(t *testing.T) {
	// Four 1 MiB incompressible entries, ceiling 2 MiB; declared sizes are honest (4 MiB) and
	// already exceed the ceiling, so it is rejected up front.
	var es []testEntry
	for i := 0; i < 4; i++ {
		es = append(es, testEntry{name: fmt.Sprintf("f%d.txt", i), data: randBytes(1 << 20)})
	}
	wantZipErr(t, walk(t, buildZip(t, es...), ZipLimits{MaxTotalBytes: 2 << 20}, defaultCap).err, ZipTooLarge)

	// Declared sizes lie small (each 10 bytes), the real total is 4 MiB: the running counter trips.
	for i := range es {
		es[i].declared = 10
	}
	out := walk(t, buildZip(t, es...), ZipLimits{MaxTotalBytes: 2 << 20}, defaultCap)
	if out.err == nil {
		t.Fatalf("lying sizes passed the ceiling, visited=%v", out.visited)
	}
}

func TestWalkZipTooManyEntries(t *testing.T) {
	var es []testEntry
	for i := 0; i < MaxBulkZipEntries+1; i++ {
		es = append(es, testEntry{name: fmt.Sprintf("f%d.txt", i), data: []byte("x")})
	}
	out := walk(t, buildZip(t, es...), ZipLimits{}, defaultCap)
	wantZipErr(t, out.err, ZipTooManyEntries)
	if len(out.visited) != 0 {
		t.Fatalf("nothing may be visited, got %d", len(out.visited))
	}
	// Exactly at the limit is fine.
	if out := walk(t, buildZip(t, es[:MaxBulkZipEntries]...), ZipLimits{}, defaultCap); out.err != nil || len(out.visited) != MaxBulkZipEntries {
		t.Fatalf("500 entries should pass: %v (%d)", out.err, len(out.visited))
	}
}

func TestWalkZipNestedArchives(t *testing.T) {
	inner := buildZip(t, testEntry{name: "in.md", data: []byte("x")})
	z := buildZip(t,
		testEntry{name: "inner.zip", data: inner},
		testEntry{name: "a.tar.gz", data: []byte("x")},
		testEntry{name: "b.7z", data: []byte("x")},
		testEntry{name: "c.jar", data: []byte("x")},
		testEntry{name: "disguised.txt", data: inner}, // zip magic in a .txt
		testEntry{name: "ok.md", data: []byte("fine")},
	)
	out := walk(t, z, ZipLimits{}, defaultCap)
	if out.err != nil {
		t.Fatal(out.err)
	}
	if len(out.visited) != 1 || out.visited[0] != "ok.md" {
		t.Fatalf("visited=%v", out.visited)
	}
	for _, c := range skipCodes(out.skipped) {
		if c != SkipNested {
			t.Fatalf("skipped=%v", out.skipped)
		}
	}
	if len(out.skipped) != 5 {
		t.Fatalf("skipped=%v", out.skipped)
	}
}

func TestWalkZipEncryptedSymlinkJunkUnsupported(t *testing.T) {
	z := buildZip(t,
		testEntry{name: "secret.md", data: []byte("x"), flags: 0x1},
		testEntry{name: "link.md", data: []byte("/etc/passwd"), mode: os.ModeSymlink | 0o777},
		testEntry{name: "__MACOSX/._a.md", data: []byte("x")},
		testEntry{name: ".DS_Store", data: []byte("x")},
		testEntry{name: "movie.mp4", data: []byte("x")},
		testEntry{name: "empty.md", data: nil},
		testEntry{name: "ok.md", data: []byte("fine")},
	)
	out := walk(t, z, ZipLimits{}, defaultCap)
	if out.err != nil {
		t.Fatal(out.err)
	}
	want := []string{SkipEncrypted, SkipSymlink, SkipSystemFile, SkipSystemFile, SkipUnsupportedType, SkipEmpty}
	if got := skipCodes(out.skipped); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v want %v", got, want)
	}
	if len(out.visited) != 1 {
		t.Fatalf("visited=%v", out.visited)
	}
}

func TestWalkZipEntryCapAndQuota(t *testing.T) {
	z := buildZip(t, testEntry{name: "a.txt", data: []byte(strings.Repeat("x", 100))})
	out := walk(t, z, ZipLimits{}, EntryCap{Max: 50, Code: SkipOverQuota})
	if out.err != nil || len(out.visited) != 0 || len(out.skipped) != 1 || out.skipped[0].Code != SkipOverQuota {
		t.Fatalf("%+v", out)
	}
	out = walk(t, z, ZipLimits{}, EntryCap{Max: 0, Code: SkipOverQuota})
	if len(out.skipped) != 1 || out.skipped[0].Code != SkipOverQuota {
		t.Fatalf("%+v", out)
	}
}

func TestWalkZipTimeoutAndGarbage(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(time.Millisecond)
	z := buildZip(t, testEntry{name: "a.txt", data: []byte("x")})
	_, err := WalkZip(ctx, z, ZipLimits{}, func() EntryCap { return defaultCap }, func(string, string, []byte) error { return nil })
	wantZipErr(t, err, ZipTimeout)

	_, err = WalkZip(context.Background(), []byte("not a zip at all"), ZipLimits{}, func() EntryCap { return defaultCap }, nil)
	wantZipErr(t, err, ZipCorrupt)
}

func TestWalkZipSkipErrorFromVisit(t *testing.T) {
	z := buildZip(t, testEntry{name: "a.txt", data: []byte("x")}, testEntry{name: "b.txt", data: []byte("y")})
	n := 0
	skipped, err := WalkZip(context.Background(), z, ZipLimits{}, func() EntryCap { return defaultCap },
		func(string, string, []byte) error {
			n++
			return &SkipError{Code: SkipDuplicate, Reason: "dup"}
		})
	if err != nil || n != 2 || len(skipped) != 2 || skipped[0].Code != SkipDuplicate {
		t.Fatalf("n=%d skipped=%v err=%v", n, skipped, err)
	}
}

// Far over the limit is refused by the raw signature count, before zip.NewReader parses the
// central directory (whose EOCD count could lie).
func TestWalkZipEntryFloodRejectedBeforeParse(t *testing.T) {
	var es []testEntry
	for i := 0; i < 2000; i++ {
		es = append(es, testEntry{name: fmt.Sprintf("f%d.txt", i), data: []byte("x")})
	}
	z := buildZip(t, es...)
	// Forge the EOCD entry counts down to 1: the pre-check must not rely on them.
	if eocd := bytes.LastIndex(z, []byte("PK\x05\x06")); eocd >= 0 {
		z[eocd+8], z[eocd+9], z[eocd+10], z[eocd+11] = 1, 0, 1, 0
	}
	out := walk(t, z, ZipLimits{}, defaultCap)
	wantZipErr(t, out.err, ZipTooManyEntries)
}

func TestWalkZipSkipsHiddenPaths(t *testing.T) {
	z := buildZip(t,
		testEntry{name: "notes/a.md", data: []byte("# a")},
		testEntry{name: ".git/config.txt", data: []byte("x")},
		testEntry{name: "vault/.obsidian/workspace.json", data: []byte("{}")},
		testEntry{name: ".hidden.md", data: []byte("# h")},
	)
	out := walk(t, z, ZipLimits{}, defaultCap)
	if out.err != nil {
		t.Fatal(out.err)
	}
	if len(out.visited) != 1 || out.visited[0] != "a.md" {
		t.Errorf("ingested %v, want only a.md", out.visited)
	}
	if len(out.skipped) != 3 {
		t.Fatalf("skipped = %+v", out.skipped)
	}
	for _, sk := range out.skipped {
		if sk.Code != SkipSystemFile {
			t.Errorf("%s skipped as %s", sk.Name, sk.Code)
		}
	}
}
