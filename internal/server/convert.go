package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/amuhak/grind/internal/db"
	"github.com/amuhak/grind/internal/library"
)

// Conversion job kinds.
const (
	jobImage = "image"
	jobPDF   = "pdf"
)

// maxPagesBatchBytes caps one POST /sources/{id}/pages request. Pages are streamed to disk, so
// this only bounds how long a request can run, not memory.
const maxPagesBatchBytes = 64 << 20

// visionDBCache adapts the DB's vision_cache table to vision.Cache.
type visionDBCache struct{ db *db.DB }

func (c visionDBCache) GetPage(sha256, scope string, page int) (string, bool) {
	md, ok, err := c.db.GetVisionPage(sha256, scope, page)
	if err != nil {
		return "", false
	}
	return md, ok
}

func (c visionDBCache) PutPage(sha256, scope string, page int, markdown string) {
	if err := c.db.PutVisionPage(sha256, scope, page, markdown); err != nil {
		log.Printf("grind: vision cache write: %v", err)
	}
}

type convertJob struct{ kind, roomID, sourceID string }

// convertQueue is a FIFO of conversion jobs run by up to `workers` goroutines that exist only
// while there is work. Jobs carry no state beyond the source ID: everything else lives in the DB
// and the uploads dir, so a restart can rebuild the queue.
type convertQueue struct {
	mu      sync.Mutex
	jobs    []convertJob
	active  map[string]bool // source IDs queued or running
	running int
	workers int
	run     func(convertJob)
	idle    sync.WaitGroup
}

func newConvertQueue(workers int, run func(convertJob)) *convertQueue {
	if workers < 1 {
		workers = 1
	}
	return &convertQueue{workers: workers, run: run, active: map[string]bool{}}
}

// enqueue adds a job unless one for the same source is already queued or running.
func (q *convertQueue) enqueue(j convertJob) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.active[j.sourceID] {
		return false
	}
	q.active[j.sourceID] = true
	q.jobs = append(q.jobs, j)
	q.idle.Add(1)
	if q.running < q.workers {
		q.running++
		go q.work()
	}
	return true
}

func (q *convertQueue) work() {
	for {
		q.mu.Lock()
		if len(q.jobs) == 0 {
			q.running--
			q.mu.Unlock()
			return
		}
		j := q.jobs[0]
		q.jobs = q.jobs[1:]
		q.mu.Unlock()

		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("grind: conversion of source %s panicked: %v", j.sourceID, r)
				}
				q.mu.Lock()
				delete(q.active, j.sourceID)
				q.mu.Unlock()
				q.idle.Done()
			}()
			q.run(j)
		}()
	}
}

func (q *convertQueue) isActive(sourceID string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.active[sourceID]
}

// wait blocks until every queued job has finished (tests).
func (q *convertQueue) wait() { q.idle.Wait() }

// VisionEnabled reports whether a vision model is configured.
func (s *Server) VisionEnabled() bool { return s.visionConv != nil }

func (s *Server) queueConversion(kind, roomID, sourceID string) {
	if s.visionConv == nil || s.convQ == nil {
		return
	}
	s.convQ.enqueue(convertJob{kind: kind, roomID: roomID, sourceID: sourceID})
}

func (s *Server) runConvertJob(j convertJob) {
	src, err := s.db.GetSource(j.roomID, j.sourceID)
	if err != nil {
		return // deleted while queued
	}
	switch j.kind {
	case jobImage:
		s.convertImage(context.Background(), src)
	case jobPDF:
		s.convertPDF(context.Background(), src)
	}
}

func (s *Server) convertImage(ctx context.Context, src *db.SourceRow) {
	if src.StoragePath == "" {
		return
	}
	raw, err := s.libStore.ReadFile(src.StoragePath)
	if err != nil {
		s.failConversion(src, fmt.Errorf("original image unavailable: %w", err))
		return
	}
	_ = s.db.SetSourceIndexStatus(src.ID, db.SourceIndexConverting, "")
	_ = s.db.SetSourceProgress(src.ID, 0, 1)
	md, err := s.visionConv.ConvertImage(ctx, src.SHA256, library.ImageMIME(src.Filename), raw)
	if err != nil {
		s.failConversion(src, err)
		return
	}
	if strings.TrimSpace(md) == "" {
		s.failConversion(src, errors.New("the vision model returned no text for this image"))
		return
	}
	s.completeConversion(src, md)
}

func (s *Server) convertPDF(ctx context.Context, src *db.SourceRow) {
	st, err := s.db.GetSourceIndexState(src.ID)
	if err != nil || st.ProgressTotal < 1 {
		return
	}
	total := st.ProgressTotal
	have, _, err := s.libStore.PagesPresent(src.RoomID, src.ID)
	if err != nil {
		s.fallbackToTextLayer(src, err)
		return
	}
	for i := 1; i <= total; i++ {
		if !have[i] {
			s.fallbackToTextLayer(src, fmt.Errorf("page image %d of %d was never uploaded", i, total))
			return
		}
	}
	_ = s.db.SetSourceIndexStatus(src.ID, db.SourceIndexConverting, "")
	pages, err := s.visionConv.ConvertPages(ctx, src.SHA256, src.RoomID, total,
		func(i int) ([]byte, string, error) { return s.libStore.ReadPage(src.RoomID, src.ID, i+1) },
		func(done, total int) { _ = s.db.SetSourceProgress(src.ID, done, total) })
	if err != nil {
		s.fallbackToTextLayer(src, err)
		return
	}
	md := library.VisionPagesMarkdown(pages)
	if strings.TrimSpace(md) == "" {
		s.fallbackToTextLayer(src, errors.New("the vision model returned no text for any page"))
		return
	}
	s.completeConversion(src, md)
}

// completeConversion stores the Markdown and its chunks, deletes the original (and page images)
// and hands the source on to skill indexing / agent notification.
func (s *Server) completeConversion(src *db.SourceRow, md string) {
	chunks := markdownChunks(md, src.Filename)
	err := s.db.ReplaceSourceContent(src.RoomID, src.ID, db.SourceContent{Markdown: md, Chunks: chunks, ClearOriginal: true})
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			s.failConversion(src, err)
		}
		return
	}
	s.deleteOriginals(src)
	s.afterConversion(src.RoomID, src.ID)
}

// deleteOriginals removes a source's original file and rasterized pages from storage.
func (s *Server) deleteOriginals(src *db.SourceRow) {
	if src.StoragePath != "" {
		if err := s.libStore.DeleteFile(src.StoragePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("grind: delete original of source %s: %v", src.ID, err)
		}
	}
	_ = s.libStore.RemovePages(src.RoomID, src.ID)
	s.libStore.PruneRoomDir(src.RoomID)
}

// failConversion records a conversion error; the original stays so a restart can retry.
func (s *Server) failConversion(src *db.SourceRow, cause error) {
	if _, err := s.db.GetSource(src.RoomID, src.ID); err != nil {
		return // deleted meanwhile
	}
	log.Printf("grind: vision conversion of %s (%s) in room %s failed: %v", src.ID, src.Filename, src.RoomID, cause)
	_ = s.db.SetSourceProgress(src.ID, 0, 0)
	_ = s.db.SetSourceIndexStatus(src.ID, db.SourceIndexFailed, "vision conversion failed: "+cause.Error())
}

// fallbackToTextLayer gives up on vision for a PDF and keeps its text layer, i.e. today's
// behaviour. A PDF without a text layer has nothing to fall back on and is marked failed.
func (s *Server) fallbackToTextLayer(src *db.SourceRow, cause error) {
	if _, err := s.db.GetSource(src.RoomID, src.ID); err != nil {
		return
	}
	chunks, _ := s.db.GetSourceChunks(src.ID)
	if len(chunks) == 0 {
		s.failConversion(src, cause)
		return
	}
	log.Printf("grind: vision conversion of PDF %s (%s) failed, keeping its text layer: %v", src.ID, src.Filename, cause)
	_ = s.libStore.RemovePages(src.RoomID, src.ID)
	_ = s.db.SetSourceProgress(src.ID, 0, 0)
	_ = s.db.SetSourceIndexStatus(src.ID, "", "")
	s.afterConversion(src.RoomID, src.ID)
}

// afterConversion runs once a source's content is final: approved sources are announced to an
// external agent and skill-indexed; unapproved ones wait for the host as before.
func (s *Server) afterConversion(roomID, sourceID string) {
	src, err := s.db.GetSource(roomID, sourceID)
	if err != nil {
		return
	}
	_ = s.db.SetSourceProgress(sourceID, 0, 0)
	_ = s.db.SetSourceIndexStatus(sourceID, "", "")
	if !src.Approved {
		return
	}
	hub, err := s.mgr.GetOrLoad(roomID)
	if err != nil {
		log.Printf("grind: after conversion of %s: load room %s: %v", sourceID, roomID, err)
		return
	}
	s.notifyAndIndexApprovedSource(hub, roomID, hub.RoomMetaSnapshot().BrainMode, *src)
}

// handleUploadSourcePages receives the rasterized page images of a PDF whose upload announced
// page_count. Pages stream straight to disk (never held whole in memory); conversion starts when
// every page is present.
//
//	POST /api/r/{id}/sources/{source_id}/pages   multipart/form-data
//	  start  first page number in this request (1-based); must precede the files
//	  page   one file part per page, consecutive from start (PNG, JPEG or WebP)
func (s *Server) handleUploadSourcePages(w http.ResponseWriter, r *http.Request) {
	roomID, hub, ok := s.resolveHub(w, r)
	if !ok {
		return
	}
	user, role, ok := s.requireRoomMemberOrOwner(w, r, hub)
	if !ok {
		return
	}
	sourceID := strings.TrimSpace(r.PathValue("source_id"))
	src, err := s.db.GetSource(roomID, sourceID)
	if err != nil {
		writeErrorJSON(w, r, http.StatusNotFound, "source not found")
		return
	}
	if !canManageSource(role, user, *src) {
		writeErrorJSON(w, r, http.StatusForbidden, "only the host or uploader may add pages to this source")
		return
	}
	st, err := s.db.GetSourceIndexState(sourceID)
	if err != nil || st.Status != db.SourceIndexConverting || st.ProgressTotal < 1 || s.visionConv == nil || !library.IsPDFName(src.Filename) {
		writeErrorJSON(w, r, http.StatusConflict, "this source is not waiting for page images")
		return
	}
	if s.convQ.isActive(sourceID) {
		writeErrorJSON(w, r, http.StatusConflict, "this source is already being converted")
		return
	}
	total := st.ProgressTotal

	r.Body = http.MaxBytesReader(w, r.Body, maxPagesBatchBytes)
	mr, err := r.MultipartReader()
	if err != nil {
		writeErrorJSON(w, r, http.StatusBadRequest, "expected multipart/form-data")
		return
	}
	_, storedBytes, err := s.libStore.PagesPresent(roomID, sourceID)
	if err != nil {
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	next := 0
	saved := 0
	aborted := false
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeErrorJSON(w, r, http.StatusRequestEntityTooLarge, "page batch too large; send fewer pages per request")
				return
			}
			writeErrorJSON(w, r, http.StatusBadRequest, "invalid multipart body: "+err.Error())
			return
		}
		switch part.FormName() {
		case "start":
			b, _ := io.ReadAll(io.LimitReader(part, 16))
			n, convErr := strconv.Atoi(strings.TrimSpace(string(b)))
			if convErr != nil || n < 1 {
				writeErrorJSON(w, r, http.StatusBadRequest, "start must be a page number >= 1")
				return
			}
			next = n
		case "page":
			if next < 1 {
				writeErrorJSON(w, r, http.StatusBadRequest, "start must come before the page files")
				return
			}
			if next > total {
				writeErrorJSON(w, r, http.StatusBadRequest, fmt.Sprintf("page %d is beyond the announced %d pages", next, total))
				return
			}
			if storedBytes >= library.MaxPageImagesBytes {
				writeErrorJSON(w, r, http.StatusRequestEntityTooLarge, "page images for this PDF exceed the storage limit")
				return
			}
			size, _, saveErr := s.libStore.SavePage(roomID, sourceID, next, part)
			if saveErr != nil {
				var maxErr *http.MaxBytesError
				status := http.StatusBadRequest
				if errors.As(saveErr, &maxErr) || strings.Contains(saveErr.Error(), "exceeds") {
					status = http.StatusRequestEntityTooLarge
				}
				writeErrorJSON(w, r, status, fmt.Sprintf("page %d: %v", next, saveErr))
				return
			}
			storedBytes += size
			saved++
			next++
		case "abort":
			aborted = true
		default:
			_, _ = io.Copy(io.Discard, io.LimitReader(part, 1<<10))
		}
	}
	if aborted {
		// The browser gave up rasterizing: settle on the text layer instead of waiting forever.
		s.fallbackToTextLayer(src, errors.New("the browser aborted the page upload"))
		writeJSON(w, r, http.StatusOK, map[string]any{"aborted": true})
		return
	}

	have, _, err := s.libStore.PagesPresent(roomID, sourceID)
	if err != nil {
		writeErrorJSON(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	complete := true
	for i := 1; i <= total; i++ {
		if !have[i] {
			complete = false
			break
		}
	}
	if complete {
		s.queueConversion(jobPDF, roomID, sourceID)
	}
	writeJSON(w, r, http.StatusOK, map[string]any{
		"saved":    saved,
		"received": len(have),
		"total":    total,
		"complete": complete,
	})
}

// resumeConversions re-queues vision work a restart interrupted and backfills images that were
// stored unread before a vision model was configured. Called from ResumeSourceIndexing.
func (s *Server) resumeConversions() {
	cands, err := s.db.ListConvertCandidates()
	if err != nil {
		log.Printf("grind: resume conversions: %v", err)
		return
	}
	for _, c := range cands {
		switch {
		case library.ImageMIME(c.Filename) != "":
			if s.visionConv == nil {
				if c.Status == db.SourceIndexConverting {
					_ = s.db.SetSourceProgress(c.SourceID, 0, 0)
					_ = s.db.SetSourceIndexStatus(c.SourceID, db.SourceIndexUnread, "")
				}
				continue
			}
			_ = s.db.SetSourceProgress(c.SourceID, 0, 1)
			_ = s.db.SetSourceIndexStatus(c.SourceID, db.SourceIndexConverting, "")
			s.queueConversion(jobImage, c.RoomID, c.SourceID)
		case library.IsPDFName(c.Filename) && c.Status == db.SourceIndexConverting:
			// Interrupted mid-conversion or mid page upload: convert if every page is on disk,
			// otherwise settle on the text layer.
			src, err := s.db.GetSource(c.RoomID, c.SourceID)
			if err != nil {
				continue
			}
			if s.visionConv != nil && s.pagesComplete(c.RoomID, c.SourceID, c.ProgressTotal) {
				s.queueConversion(jobPDF, c.RoomID, c.SourceID)
				continue
			}
			s.fallbackToTextLayer(src, errors.New("page upload or conversion was interrupted by a restart"))
		}
	}
}

// stalledUploadTimeout is how long a PDF may wait for its page images before it settles on its
// text layer (the browser closed or lost its connection mid-upload).
var stalledUploadTimeout = 10 * time.Minute

// settleStalledUploads gives up on PDFs whose page upload stopped; run when a room's sources
// are listed, so no background timer is needed.
func (s *Server) settleStalledUploads(roomID string, states map[string]db.SourceIndexState) {
	if s.visionConv == nil {
		return
	}
	for id, st := range states {
		if st.Status != db.SourceIndexConverting || st.ProgressTotal < 1 || s.convQ.isActive(id) {
			continue
		}
		src, err := s.db.GetSource(roomID, id)
		if err != nil || !library.IsPDFName(src.Filename) {
			continue
		}
		if s.pagesComplete(roomID, id, st.ProgressTotal) {
			s.queueConversion(jobPDF, roomID, id)
			continue
		}
		last := time.Unix(src.CreatedAt, 0)
		if t := s.libStore.PagesActivity(roomID, id); t.After(last) {
			last = t
		}
		if time.Since(last) > stalledUploadTimeout {
			s.fallbackToTextLayer(src, errors.New("page upload stalled"))
		}
	}
}

func (s *Server) pagesComplete(roomID, sourceID string, total int) bool {
	if total < 1 {
		return false
	}
	have, _, err := s.libStore.PagesPresent(roomID, sourceID)
	if err != nil {
		return false
	}
	for i := 1; i <= total; i++ {
		if !have[i] {
			return false
		}
	}
	return true
}

// markdownChunks chunks canonical Markdown into DB rows; text before the first heading is
// attributed to the file name.
func markdownChunks(md, filename string) []db.SourceChunkInput {
	chunks := library.ChunkMarkdown(md, library.DefaultChunkTargetChars, library.SanitizeFilename(filename))
	out := make([]db.SourceChunkInput, 0, len(chunks))
	for _, c := range chunks {
		out = append(out, db.SourceChunkInput{SkillKey: c.SkillKey, PageRef: c.PageRef, Heading: c.Heading, Content: c.Content})
	}
	return out
}

// sourceMarkdownName names a downloaded Markdown file after its source.
func sourceMarkdownName(filename string) string {
	name := library.SanitizeFilename(filename)
	if name == "" {
		name = "source"
	}
	return strings.TrimSuffix(name, filepath.Ext(name)) + ".md"
}

// contentDisposition builds a safe attachment header.
func contentDisposition(name string) string {
	return mime.FormatMediaType("attachment", map[string]string{"filename": name})
}
