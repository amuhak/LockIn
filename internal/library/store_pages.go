package library

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// MaxPageImageBytes caps one rasterized PDF page image.
	MaxPageImageBytes = 8 << 20
	// DefaultMaxPageImagesBytes caps all stored page images of one PDF (they live on disk, not
	// in RAM).
	DefaultMaxPageImagesBytes = 1 << 30
)

// MaxPageImagesBytes is the per-PDF page-image cap (a variable so tests can shrink it).
var MaxPageImagesBytes int64 = DefaultMaxPageImagesBytes

// Page image sanity limits. Real rasterized pages are far from both ends.
const (
	minPageImageBytes  = 64
	minPageImageSide   = 8
	maxPageImageSide   = 16384
	maxPageImagePixels = 64 << 20
)

// PageImageMIME sniffs a page image's type from its leading bytes ("" if not PNG or JPEG).
func PageImageMIME(head []byte) string {
	switch {
	case bytes.HasPrefix(head, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(head, []byte("\xff\xd8\xff")):
		return "image/jpeg"
	}
	return ""
}

var pageExt = map[string]string{"image/png": ".png", "image/jpeg": ".jpg"}

func (s *Store) pagesDir(roomID, sourceID string) (string, error) {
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
	return s.resolveSafeTarget(absRoot, filepath.Join(safeRoom, safeSource+"_pages"))
}

func pageBase(idx int) string { return fmt.Sprintf("%05d", idx) }

// StagedPage is a validated page image written to a temp file, waiting to be committed.
type StagedPage struct {
	Path string
	Size int64
	MIME string
	dir  string
}

// ErrBadPageImage marks an upload that is not a plausible PNG/JPEG page.
var ErrBadPageImage = errors.New("invalid page image")

// StagePage streams one page image from r into a temp file next to the stored pages and checks
// it: PNG or JPEG magic, at least minPageImageBytes, at most MaxPageImageBytes, and a header
// that decodes to sane dimensions. Nothing is visible to PagesPresent until CommitPage.
func (s *Store) StagePage(roomID, sourceID string, r io.Reader) (*StagedPage, error) {
	dir, err := s.pagesDir(roomID, sourceID)
	if err != nil {
		return nil, err
	}
	var tmp *os.File
	err = retryENOENT(func() error {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		f, err := os.CreateTemp(dir, ".tmp-*")
		tmp = f
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("create pages dir: %w", err)
	}
	name := tmp.Name()
	fail := func(err error) (*StagedPage, error) {
		_ = tmp.Close()
		_ = os.Remove(name)
		return nil, err
	}
	size, err := io.Copy(tmp, io.LimitReader(r, MaxPageImageBytes+1))
	if err != nil {
		return fail(err)
	}
	if size > MaxPageImageBytes {
		return fail(fmt.Errorf("page image exceeds %d MiB", MaxPageImageBytes>>20))
	}
	if size < minPageImageBytes {
		return fail(fmt.Errorf("%w: only %d bytes", ErrBadPageImage, size))
	}
	head := make([]byte, 16)
	if _, err := tmp.ReadAt(head, 0); err != nil {
		return fail(fmt.Errorf("%w: %v", ErrBadPageImage, err))
	}
	mime := PageImageMIME(head)
	if mime == "" {
		return fail(fmt.Errorf("%w: must be PNG or JPEG", ErrBadPageImage))
	}
	cfg, _, err := image.DecodeConfig(io.NewSectionReader(tmp, 0, size))
	if err != nil {
		return fail(fmt.Errorf("%w: unreadable header: %v", ErrBadPageImage, err))
	}
	if cfg.Width < minPageImageSide || cfg.Height < minPageImageSide || cfg.Width > maxPageImageSide ||
		cfg.Height > maxPageImageSide || cfg.Width*cfg.Height > maxPageImagePixels {
		return fail(fmt.Errorf("%w: %dx%d pixels", ErrBadPageImage, cfg.Width, cfg.Height))
	}
	if err := tmp.Close(); err != nil {
		return fail(err)
	}
	return &StagedPage{Path: name, Size: size, MIME: mime, dir: dir}, nil
}

// Discard removes a staged page that will not be committed (and the pages dir if it is empty).
func (p *StagedPage) Discard() {
	_ = os.Remove(p.Path)
	_ = os.Remove(p.dir) // only succeeds when nothing else is stored
}

// PageSize returns the stored size of page idx (1-based), 0 if absent.
func (s *Store) PageSize(roomID, sourceID string, idx int) int64 {
	dir, err := s.pagesDir(roomID, sourceID)
	if err != nil {
		return 0
	}
	for _, ext := range pageExt {
		if info, err := os.Stat(filepath.Join(dir, pageBase(idx)+ext)); err == nil {
			return info.Size()
		}
	}
	return 0
}

// CommitPage moves a staged page into place as page idx (1-based), replacing any earlier copy.
func (s *Store) CommitPage(p *StagedPage, idx int) error {
	if idx < 1 {
		p.Discard()
		return errors.New("page index must be >= 1")
	}
	s.removePageFiles(p.dir, idx)
	if err := os.Rename(p.Path, filepath.Join(p.dir, pageBase(idx)+pageExt[p.MIME])); err != nil {
		_ = os.Remove(p.Path)
		return err
	}
	return nil
}

// SavePage stages and commits page idx in one step, returning the stored size and MIME type.
func (s *Store) SavePage(roomID, sourceID string, idx int, r io.Reader) (int64, string, error) {
	p, err := s.StagePage(roomID, sourceID, r)
	if err != nil {
		return 0, "", err
	}
	if err := s.CommitPage(p, idx); err != nil {
		return 0, "", err
	}
	return p.Size, p.MIME, nil
}

// PagesDirEntry names a stored page-image directory.
type PagesDirEntry struct{ RoomID, SourceID string }

// ListPagesDirs returns every page-image directory under the store root.
func (s *Store) ListPagesDirs() []PagesDirEntry {
	absRoot, err := s.resolvedRoot()
	if err != nil {
		return nil
	}
	var out []PagesDirEntry
	rooms, err := os.ReadDir(absRoot)
	if err != nil {
		return nil
	}
	for _, r := range rooms {
		if !r.IsDir() {
			continue
		}
		subs, err := os.ReadDir(filepath.Join(absRoot, r.Name()))
		if err != nil {
			continue
		}
		for _, d := range subs {
			if d.IsDir() && strings.HasSuffix(d.Name(), "_pages") {
				out = append(out, PagesDirEntry{RoomID: r.Name(), SourceID: strings.TrimSuffix(d.Name(), "_pages")})
			}
		}
	}
	return out
}

// ListRoomDirs returns the names of the room directories under the store root.
func (s *Store) ListRoomDirs() []string {
	absRoot, err := s.resolvedRoot()
	if err != nil {
		return nil
	}
	var out []string
	entries, err := os.ReadDir(absRoot)
	if err != nil {
		return nil
	}
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out
}

// retryENOENT runs fn, once more if it failed because a directory it relied on was pruned
// underneath it (PruneRoomDir removes empty room dirs).
func retryENOENT(fn func() error) error {
	err := fn()
	if err != nil && errors.Is(err, os.ErrNotExist) {
		err = fn()
	}
	return err
}

func (s *Store) removePageFiles(dir string, idx int) {
	for _, ext := range pageExt {
		_ = os.Remove(filepath.Join(dir, pageBase(idx)+ext))
	}
}

// ReadPage loads page idx (1-based) and its MIME type.
func (s *Store) ReadPage(roomID, sourceID string, idx int) ([]byte, string, error) {
	dir, err := s.pagesDir(roomID, sourceID)
	if err != nil {
		return nil, "", err
	}
	for mime, ext := range pageExt {
		data, err := os.ReadFile(filepath.Join(dir, pageBase(idx)+ext))
		if err == nil {
			return data, mime, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, "", err
		}
	}
	return nil, "", fmt.Errorf("page %d image missing: %w", idx, os.ErrNotExist)
}

// PagesPresent reports which page indices (1-based) are stored and their total size in bytes.
func (s *Store) PagesPresent(roomID, sourceID string) (map[int]bool, int64, error) {
	dir, err := s.pagesDir(roomID, sourceID)
	if err != nil {
		return nil, 0, err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return map[int]bool{}, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	have := map[int]bool{}
	var total int64
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		n, convErr := strconv.Atoi(strings.TrimSuffix(name, filepath.Ext(name)))
		if convErr != nil || n < 1 {
			continue
		}
		have[n] = true
		if info, err := e.Info(); err == nil {
			total += info.Size()
		}
	}
	return have, total, nil
}

// PagesActivity returns when page images were last added (zero if none are stored).
func (s *Store) PagesActivity(roomID, sourceID string) time.Time {
	dir, err := s.pagesDir(roomID, sourceID)
	if err != nil {
		return time.Time{}
	}
	info, err := os.Stat(dir)
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}

// PruneRoomDir removes a room's upload directory if nothing is left in it (originals are deleted
// after conversion, so most rooms end up empty).
func (s *Store) PruneRoomDir(roomID string) {
	absRoot, err := s.resolvedRoot()
	if err != nil {
		return
	}
	safeRoom, err := validateSafeSegment(roomID)
	if err != nil {
		return
	}
	if dir, err := s.resolveSafeTarget(absRoot, safeRoom); err == nil {
		_ = os.Remove(dir) // fails (harmlessly) while the directory still holds files
	}
}

// RemovePages deletes every stored page image of a source.
func (s *Store) RemovePages(roomID, sourceID string) error {
	dir, err := s.pagesDir(roomID, sourceID)
	if err != nil {
		return err
	}
	return os.RemoveAll(dir)
}
