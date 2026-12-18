package library

import (
	"bytes"
	"errors"
	"fmt"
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
	// MaxPageImagesBytes caps all stored page images of one PDF (they live on disk, not in RAM).
	MaxPageImagesBytes = 1 << 30
)

// PageImageMIME sniffs a page image's type from its leading bytes ("" if not PNG/JPEG/WebP).
func PageImageMIME(head []byte) string {
	switch {
	case bytes.HasPrefix(head, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(head, []byte("\xff\xd8\xff")):
		return "image/jpeg"
	case len(head) >= 12 && bytes.Equal(head[:4], []byte("RIFF")) && bytes.Equal(head[8:12], []byte("WEBP")):
		return "image/webp"
	}
	return ""
}

var pageExt = map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/webp": ".webp"}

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

// SavePage streams page idx (1-based) of a PDF's rasterized pages to disk, replacing any earlier
// copy. The image type is sniffed from the content; at most MaxPageImageBytes are accepted.
// It returns the stored size and the MIME type.
func (s *Store) SavePage(roomID, sourceID string, idx int, r io.Reader) (int64, string, error) {
	if idx < 1 {
		return 0, "", errors.New("page index must be >= 1")
	}
	dir, err := s.pagesDir(roomID, sourceID)
	if err != nil {
		return 0, "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, "", fmt.Errorf("create pages dir: %w", err)
	}
	head := make([]byte, 16)
	n, err := io.ReadFull(r, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return 0, "", err
	}
	head = head[:n]
	mime := PageImageMIME(head)
	if mime == "" {
		return 0, "", errors.New("page image must be PNG, JPEG or WebP")
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return 0, "", err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	size, err := io.Copy(tmp, io.LimitReader(io.MultiReader(bytes.NewReader(head), r), MaxPageImageBytes+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return 0, "", err
	}
	if size > MaxPageImageBytes {
		return 0, "", fmt.Errorf("page image exceeds %d MiB", MaxPageImageBytes>>20)
	}
	s.removePageFiles(dir, idx)
	if err := os.Rename(tmpName, filepath.Join(dir, pageBase(idx)+pageExt[mime])); err != nil {
		return 0, "", err
	}
	return size, mime, nil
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
