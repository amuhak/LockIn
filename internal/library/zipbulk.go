package library

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Bulk .zip upload limits. A zip is untrusted input: every limit below is enforced against
// bytes actually produced by the decompressor, never against header-declared sizes alone.
const (
	// MaxBulkZipEntries caps the number of entries (files, directories, junk) in an uploaded zip.
	MaxBulkZipEntries = 500
	// MaxBulkZipBytes is the hard per-zip ceiling on total decompressed bytes (all entries read, kept or not).
	MaxBulkZipBytes = 100 << 20
	// MaxZipRatio is the maximum allowed decompressed:compressed ratio for one entry.
	MaxZipRatio = 100
	// ZipRatioMinBytes is the size below which the ratio check does not apply (tiny files compress wildly).
	ZipRatioMinBytes = 1 << 20
	// BulkZipTimeout bounds the wall-clock time spent unpacking and ingesting one zip.
	BulkZipTimeout = 2 * time.Minute
)

// ZipLimits parameterizes WalkZip. Zero fields fall back to the package defaults.
type ZipLimits struct {
	MaxEntries    int
	MaxTotalBytes int64
	MaxRatio      int64
	RatioMinBytes int64
}

func (l ZipLimits) withDefaults() ZipLimits {
	if l.MaxEntries <= 0 {
		l.MaxEntries = MaxBulkZipEntries
	}
	if l.MaxTotalBytes <= 0 {
		l.MaxTotalBytes = MaxBulkZipBytes
	}
	if l.MaxRatio <= 0 {
		l.MaxRatio = MaxZipRatio
	}
	if l.RatioMinBytes <= 0 {
		l.RatioMinBytes = ZipRatioMinBytes
	}
	return l
}

// Skip codes reported per entry.
const (
	SkipUnsupportedType = "unsupported_type"
	SkipDuplicate       = "duplicate"
	SkipOverQuota       = "over_quota"
	SkipTooLarge        = "too_large"
	SkipEmpty           = "empty"
	SkipUnsafePath      = "unsafe_path"
	SkipEncrypted       = "encrypted"
	SkipNested          = "nested_archive"
	SkipSymlink         = "symlink"
	SkipSystemFile      = "system_file"
	SkipCompression     = "unsupported_compression"
	SkipExtractFailed   = "extract_failed"
	SkipQueueFull       = "queue_full"
)

// Hard-failure kinds. A *ZipError aborts the whole zip; the caller must roll back anything ingested.
const (
	ZipTooManyEntries = "too_many_entries"
	ZipTooLarge       = "too_large"
	ZipRatioExceeded  = "ratio"
	ZipCorrupt        = "corrupt"
	ZipTimeout        = "timeout"
)

// ZipError is a hard, archive-level failure (zip bomb guard, corrupt data, timeout).
type ZipError struct {
	Kind string
	Msg  string
}

func (e *ZipError) Error() string { return e.Msg }

// ZipSkip describes one entry that was not ingested, and why.
type ZipSkip struct {
	Name   string `json:"name"`
	Code   string `json:"code"`
	Reason string `json:"reason"`
}

// SkipError is returned by a visit callback to skip the current entry without aborting the zip.
type SkipError struct {
	Code   string
	Reason string
}

func (e *SkipError) Error() string { return e.Reason }

// EntryCap tells WalkZip how many bytes the next entry may occupy. Code is the skip code
// reported when the entry exceeds Max (SkipTooLarge for the per-file cap, SkipOverQuota when
// the room's remaining quota is the binding limit).
type EntryCap struct {
	Max  int64
	Code string
}

var (
	nestedArchiveExts = map[string]bool{
		".zip": true, ".jar": true, ".war": true, ".7z": true, ".tar": true, ".gz": true,
		".tgz": true, ".bz2": true, ".xz": true, ".rar": true, ".zst": true,
	}
	driveLetterRe = regexp.MustCompile(`^[A-Za-z]:`)
)

// IsSupportedExt reports whether a filename has an extension the extractors can ingest.
func IsSupportedExt(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	switch {
	case textExtensions[ext], imageExtensions[ext] != "":
		return true
	}
	return ext == ".docx" || ext == ".pptx" || ext == ".pdf"
}

// IsZipName reports whether filename is a .zip archive.
func IsZipName(name string) bool {
	return strings.EqualFold(filepath.Ext(name), ".zip")
}

// hiddenZipPath reports whether any path segment starts with a dot (.git/, .obsidian/, dotfiles).
func hiddenZipPath(norm string) bool {
	for _, seg := range strings.Split(norm, "/") {
		if strings.HasPrefix(seg, ".") && seg != "." && seg != ".." {
			return true
		}
	}
	return false
}

func unsafeZipPath(name string) bool {
	if name == "" || strings.ContainsRune(name, 0) {
		return true
	}
	n := strings.ReplaceAll(name, "\\", "/")
	if strings.HasPrefix(n, "/") || driveLetterRe.MatchString(n) {
		return true
	}
	for _, seg := range strings.Split(n, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// looksLikeArchive sniffs magic bytes of common archive formats (zip, gzip, 7z, rar, bzip2, xz, zstd).
func looksLikeArchive(b []byte) bool {
	for _, m := range [][]byte{
		{'P', 'K', 3, 4}, {0x1f, 0x8b}, {'7', 'z', 0xbc, 0xaf, 0x27, 0x1c}, {'R', 'a', 'r', '!', 0x1a, 0x07},
		{'B', 'Z', 'h'}, {0xfd, '7', 'z', 'X', 'Z', 0}, {0x28, 0xb5, 0x2f, 0xfd},
	} {
		if bytes.HasPrefix(b, m) {
			return true
		}
	}
	return false
}

// displayZipName makes an entry name safe to echo back in JSON/UI: no control characters, bounded length.
func displayZipName(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	return truncateUTF8Bytes(b.String(), 200)
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

type zipCandidate struct {
	f    *zip.File
	name string // display name
	base string // SanitizeFilename of the base name; the only name ever used for storage
}

// WalkZip streams the entries of an untrusted zip to visit, one at a time, enforcing every
// archive-abuse limit:
//
//   - entry count (MaxEntries); declared sizes of readable entries are pre-checked against the
//     total ceiling but never trusted: all limits are re-enforced on actual decompressed bytes
//     via io.LimitReader, so memory is bounded by the largest single entry.
//   - per-entry byte cap (from entryCap, called before each entry so live quota can be used),
//     per-entry compression ratio, and the whole-zip decompressed ceiling.
//   - path traversal / absolute / drive-letter names, symlinks, directories, encrypted entries,
//     nested archives, OS metadata files, unsupported types: skipped, never read.
//   - ctx is checked between entries and on every read, so time is bounded by its deadline.
//
// Only the sanitized base name is passed to visit, so entry paths never reach the filesystem.
// Per-entry problems become ZipSkip results; hard failures return *ZipError (or ctx errors mapped
// to ZipTimeout) and the caller must undo whatever visit already ingested.
func WalkZip(
	ctx context.Context,
	zipData []byte,
	lim ZipLimits,
	entryCap func() EntryCap,
	visit func(displayName, baseName string, data []byte) error,
) ([]ZipSkip, error) {
	lim = lim.withDefaults()
	if len(zipData) == 0 {
		return nil, &ZipError{ZipCorrupt, "empty zip archive"}
	}
	// zip.NewReader materializes every central-directory record before we can count them, and the
	// EOCD entry count can lie. Every record starts with this signature, so counting it in the raw
	// bytes is a cheap upper bound that caps parse memory before NewReader runs.
	if n := bytes.Count(zipData, []byte("PK\x01\x02")); n > lim.MaxEntries+16 {
		return nil, &ZipError{ZipTooManyEntries, fmt.Sprintf("zip has about %d entries; the limit is %d", n, lim.MaxEntries)}
	}
	zr, err := zip.NewReader(bytes.NewReader(zipData), int64(len(zipData)))
	// ErrInsecurePath only flags names we handle ourselves (entries are skipped, never extracted).
	if err != nil && !(errors.Is(err, zip.ErrInsecurePath) && zr != nil) {
		return nil, &ZipError{ZipCorrupt, "not a valid zip archive: " + err.Error()}
	}
	if len(zr.File) > lim.MaxEntries {
		return nil, &ZipError{ZipTooManyEntries, fmt.Sprintf("zip has %d entries; the limit is %d", len(zr.File), lim.MaxEntries)}
	}

	var skipped []ZipSkip
	skip := func(name, code, reason string) {
		skipped = append(skipped, ZipSkip{Name: displayZipName(name), Code: code, Reason: reason})
	}

	// Pass 1: classify without reading any entry data.
	var todo []zipCandidate
	var declared uint64
	for _, f := range zr.File {
		name := f.Name
		if f.FileInfo().IsDir() || strings.HasSuffix(name, "/") || strings.HasSuffix(name, "\\") {
			continue
		}
		if f.Mode()&os.ModeSymlink != 0 {
			skip(name, SkipSymlink, "symlinks are not allowed")
			continue
		}
		if unsafeZipPath(name) {
			skip(name, SkipUnsafePath, "unsafe path (traversal or absolute)")
			continue
		}
		norm := strings.ReplaceAll(name, "\\", "/")
		base := norm[strings.LastIndex(norm, "/")+1:]
		if strings.HasPrefix(norm, "__MACOSX/") || strings.HasPrefix(base, "._") || base == ".DS_Store" || strings.EqualFold(base, "Thumbs.db") {
			skip(name, SkipSystemFile, "OS metadata file")
			continue
		}
		if hiddenZipPath(norm) {
			skip(name, SkipSystemFile, "hidden file or tool folder (.git, .obsidian, dotfiles)")
			continue
		}
		ext := strings.ToLower(filepath.Ext(base))
		if nestedArchiveExts[ext] {
			skip(name, SkipNested, "nested archives are not allowed")
			continue
		}
		if f.Flags&0x1 != 0 || f.Flags&0x40 != 0 {
			skip(name, SkipEncrypted, "encrypted entries are not supported")
			continue
		}
		if !IsSupportedExt(base) {
			skip(name, SkipUnsupportedType, "unsupported file type "+ext)
			continue
		}
		if f.Method != zip.Store && f.Method != zip.Deflate {
			skip(name, SkipCompression, "unsupported compression method")
			continue
		}
		clean := SanitizeFilename(base)
		if clean == "" {
			skip(name, SkipUnsafePath, "invalid or unsafe filename")
			continue
		}
		if f.UncompressedSize64 == 0 && f.CompressedSize64 == 0 {
			skip(name, SkipEmpty, "empty file")
			continue
		}
		declared += f.UncompressedSize64
		if declared < f.UncompressedSize64 || declared > uint64(lim.MaxTotalBytes) {
			return skipped, &ZipError{ZipTooLarge, fmt.Sprintf("zip declares more than %d MiB of content", lim.MaxTotalBytes>>20)}
		}
		todo = append(todo, zipCandidate{f: f, name: name, base: clean})
	}

	// Pass 2: read one entry at a time under hard byte limits.
	var totalRead int64
	for _, c := range todo {
		if err := ctx.Err(); err != nil {
			return skipped, &ZipError{ZipTimeout, "zip processing timed out"}
		}
		capInfo := entryCap()
		if capInfo.Max <= 0 {
			skip(c.name, capInfo.Code, skipReasonFor(capInfo.Code))
			continue
		}
		if c.f.UncompressedSize64 > uint64(capInfo.Max) {
			skip(c.name, capInfo.Code, skipReasonFor(capInfo.Code))
			continue
		}

		// Each cap carries a classification; the smallest one is the LimitReader bound. On a tie the
		// hard limits win, so an abusive archive is never merely "skipped".
		totalLeft := lim.MaxTotalBytes - totalRead
		compressed := c.f.CompressedSize64
		if compressed > uint64(len(zipData)) { // a lying header cannot claim more than the archive holds
			compressed = uint64(len(zipData))
		}
		ratioCap := lim.MaxRatio * int64(compressed)
		if ratioCap < lim.RatioMinBytes {
			ratioCap = lim.RatioMinBytes
		}
		limit, kind := totalLeft, "total"
		if ratioCap < limit {
			limit, kind = ratioCap, "ratio"
		}
		if capInfo.Max < limit {
			limit, kind = capInfo.Max, "entry"
		}

		rc, err := c.f.Open()
		if err != nil {
			skip(c.name, SkipExtractFailed, "could not open entry: "+err.Error())
			continue
		}
		var buf bytes.Buffer
		prealloc := int64(c.f.UncompressedSize64)
		if prealloc > limit {
			prealloc = limit
		}
		buf.Grow(int(prealloc))
		n, rerr := io.Copy(&buf, io.LimitReader(ctxReader{ctx, rc}, limit+1))
		_ = rc.Close()
		totalRead += n
		if ctx.Err() != nil {
			return skipped, &ZipError{ZipTimeout, "zip processing timed out"}
		}
		if n > limit {
			switch kind {
			case "total":
				return skipped, &ZipError{ZipTooLarge, fmt.Sprintf("zip expands beyond %d MiB; aborted", lim.MaxTotalBytes>>20)}
			case "ratio":
				return skipped, &ZipError{ZipRatioExceeded, fmt.Sprintf("entry %q exceeds the %d:1 compression-ratio limit (zip bomb guard)", displayZipName(c.name), lim.MaxRatio)}
			}
			skip(c.name, capInfo.Code, skipReasonFor(capInfo.Code))
			continue
		}
		if rerr != nil {
			return skipped, &ZipError{ZipCorrupt, fmt.Sprintf("entry %q is corrupt or its declared size is wrong: %v", displayZipName(c.name), rerr)}
		}

		data := buf.Bytes()
		if looksLikeArchive(data) {
			ext := strings.ToLower(filepath.Ext(c.base))
			if ext != ".docx" && ext != ".pptx" {
				skip(c.name, SkipNested, "nested archives are not allowed")
				continue
			}
		}
		if len(data) == 0 {
			skip(c.name, SkipEmpty, "empty file")
			continue
		}

		if err := visit(displayZipName(c.name), c.base, data); err != nil {
			var se *SkipError
			if errors.As(err, &se) {
				skip(c.name, se.Code, se.Reason)
				continue
			}
			return skipped, err
		}
	}
	return skipped, nil
}

func skipReasonFor(code string) string {
	switch code {
	case SkipOverQuota:
		return "room storage quota exceeded"
	case SkipTooLarge:
		return fmt.Sprintf("file exceeds the %d MiB limit", MaxUploadBytes>>20)
	}
	return code
}
