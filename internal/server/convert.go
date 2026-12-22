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

	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/library"
	"github.com/amuhak/lockin/internal/usage"
)

// Conversion job kinds.
const (
	jobImage = "image"
	jobPDF   = "pdf"
)

const (
	// maxPagesBatchBytes caps one POST /sources/{id}/pages request. Pages are streamed to disk, so
	// this only bounds how long a request can run, not memory.
	maxPagesBatchBytes = 64 << 20
	// maxPDFPages is the most pages a PDF upload may announce.
	maxPDFPages = 2000
	// maxConvertingPerRoom bounds sources waiting for or in vision conversion in one room. It
	// matches the zip entry cap so a whole notes folder can be queued at once; the queue is
	// round-robin across rooms, so a big room delays but never starves another, and the storage
	// quota (raw bytes count until converted) bounds disk.
	maxConvertingPerRoom = 500
	// maxConvertAttempts caps automatic vision retries of one source (restarts included).
	maxConvertAttempts = 3
)

// Per-job deadline: a base plus time per page, so a 100-page PDF on a slow model can finish
// while a hung backend still frees the queue.
var (
	convertJobBase    = 30 * time.Minute
	convertJobPerPage = time.Minute
)

// visionDBCache adapts the DB's vision_cache table to vision.Cache. sourceID, when set, marks
// the rows as owned by that source so they are deleted with it.
type visionDBCache struct {
	db       *db.DB
	sourceID string
}

func (c visionDBCache) GetPage(sha256, scope string, page int) (string, bool) {
	md, ok, err := c.db.GetVisionPage(sha256, scope, page)
	if err != nil {
		return "", false
	}
	return md, ok
}

func (c visionDBCache) PutPage(sha256, scope string, page int, markdown string) {
	if err := c.db.PutVisionPage(sha256, scope, page, markdown, c.sourceID); err != nil {
		log.Printf("lockin: vision cache write: %v", err)
	}
}

type convertJob struct{ kind, roomID, sourceID string }

// convertQueue runs conversion jobs on up to `workers` goroutines that exist only while there is
// work. Jobs are FIFO within a room and round-robin between rooms: each pick takes the next
// room's oldest job, so one room's backlog cannot starve another. Jobs carry no state beyond the
// source ID: everything else lives in the DB and the uploads dir, so a restart can rebuild the queue.
type convertQueue struct {
	mu      sync.Mutex
	byRoom  map[string][]convertJob
	ring    []string        // rooms with queued jobs, in service order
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
	return &convertQueue{workers: workers, run: run, active: map[string]bool{}, byRoom: map[string][]convertJob{}}
}

// enqueue adds a job unless one for the same source is already queued or running.
func (q *convertQueue) enqueue(j convertJob) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.active[j.sourceID] {
		return false
	}
	q.active[j.sourceID] = true
	if len(q.byRoom[j.roomID]) == 0 {
		q.ring = append(q.ring, j.roomID)
	}
	q.byRoom[j.roomID] = append(q.byRoom[j.roomID], j)
	q.idle.Add(1)
	if q.running < q.workers {
		q.running++
		go q.work()
	}
	return true
}

// next pops the oldest job of the room at the head of the ring and rotates that room to the back
// (or drops it when it has nothing left). Caller holds q.mu.
func (q *convertQueue) next() (convertJob, bool) {
	if len(q.ring) == 0 {
		return convertJob{}, false
	}
	room := q.ring[0]
	q.ring = q.ring[1:]
	jobs := q.byRoom[room]
	j := jobs[0]
	if len(jobs) == 1 {
		delete(q.byRoom, room)
	} else {
		q.byRoom[room] = jobs[1:]
		q.ring = append(q.ring, room)
	}
	return j, true
}

func (q *convertQueue) work() {
	for {
		q.mu.Lock()
		j, ok := q.next()
		if !ok {
			q.running--
			q.mu.Unlock()
			return
		}
		q.mu.Unlock()

		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("lockin: conversion of source %s panicked: %v", j.sourceID, r)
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

// convState is the server's per-source conversion bookkeeping: serialization locks and the
// cancel funcs of running jobs.
type convState struct {
	mu      sync.Mutex
	locks   map[string]*sync.Mutex
	cancels map[string]context.CancelFunc
}

// lockSource serializes everything that adds or removes a source's page images or changes
// its conversion state. The returned func unlocks.
func (s *Server) lockSource(id string) func() {
	s.conv.mu.Lock()
	if s.conv.locks == nil {
		s.conv.locks = map[string]*sync.Mutex{}
	}
	l, ok := s.conv.locks[id]
	if !ok {
		l = &sync.Mutex{}
		s.conv.locks[id] = l
	}
	s.conv.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// cancelConversion aborts a source's running or about-to-run conversion (source or room delete).
func (s *Server) cancelConversion(id string) {
	s.conv.mu.Lock()
	cancel := s.conv.cancels[id]
	s.conv.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Close stops background conversions (server shutdown).
func (s *Server) Close() {
	if s.baseCancel != nil {
		s.baseCancel()
	}
}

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
	deadline := convertJobBase
	if j.kind == jobPDF {
		if st, err := s.db.GetSourceIndexState(j.sourceID); err == nil {
			deadline += time.Duration(st.ProgressTotal) * convertJobPerPage
		}
	}
	ctx, cancel := context.WithTimeout(s.baseCtx, deadline)
	uploader := ""
	if src.UploadedBy != nil {
		uploader = *src.UploadedBy
	}
	ctx = usage.With(ctx, usage.Tag{RoomID: src.RoomID, UserID: uploader, Purpose: usage.PurposeVision})
	s.conv.mu.Lock()
	if s.conv.cancels == nil {
		s.conv.cancels = map[string]context.CancelFunc{}
	}
	s.conv.cancels[j.sourceID] = cancel
	s.conv.mu.Unlock()
	defer func() {
		cancel()
		s.conv.mu.Lock()
		delete(s.conv.cancels, j.sourceID)
		s.conv.mu.Unlock()
	}()

	switch j.kind {
	case jobImage:
		s.convertImage(ctx, src)
	case jobPDF:
		s.convertPDF(ctx, src)
	}
}

func (s *Server) convertImage(ctx context.Context, src *db.SourceRow) {
	if src.StoragePath == "" {
		return
	}
	_ = s.db.BumpConvertAttempts(src.ID)
	raw, err := s.libStore.ReadFile(src.StoragePath)
	if err != nil {
		s.failConversion(src, fmt.Errorf("original image unavailable: %w", err))
		return
	}
	_ = s.db.SetSourceIndexStatus(src.ID, db.SourceIndexConverting, "")
	_ = s.db.SetSourceProgress(src.ID, 0, 1)
	page, err := s.visionConv.ConvertImageDetailed(ctx, src.SHA256, library.ImageMIME(src.Filename), raw)
	if err != nil {
		s.failConversion(src, err)
		return
	}
	if strings.TrimSpace(page.Markdown) == "" {
		s.failConversion(src, errors.New("the vision model returned no text for this image"))
		return
	}
	flag := ""
	if page.Flag != "" {
		flag = "The vision model returned a placeholder (" + page.Flag + ") for this image, even after a retry. The text may be incomplete."
	}
	s.completeConversion(src, page.Markdown, flag)
}

func (s *Server) convertPDF(ctx context.Context, src *db.SourceRow) {
	st, err := s.db.GetSourceIndexState(src.ID)
	if err != nil || st.ProgressTotal < 1 {
		return
	}
	total := st.ProgressTotal
	if !s.pagesComplete(src.RoomID, src.ID, total) {
		s.fallbackToTextLayer(src, fmt.Errorf("not all %d page images were uploaded", total))
		return
	}
	_ = s.db.SetSourceIndexStatus(src.ID, db.SourceIndexConverting, "")
	// Page images come from the browser, so transcripts are cached under the hash of each
	// image (scoped to the room and owned by this source), never under the PDF's hash.
	conv := s.visionConv.WithCache(visionDBCache{db: s.db, sourceID: src.ID})
	pages, err := conv.ConvertPagesByContentDetailed(ctx, src.RoomID, total,
		func(i int) ([]byte, string, error) { return s.libStore.ReadPage(src.RoomID, src.ID, i+1) },
		func(done, total int) { _ = s.db.SetSourceProgress(src.ID, done, total) })
	if err != nil {
		s.fallbackToTextLayer(src, err)
		return
	}
	texts := make([]string, len(pages))
	var flagged []string
	for i, p := range pages {
		texts[i] = p.Markdown
		if p.Flag != "" {
			flagged = append(flagged, strconv.Itoa(i+1))
		}
	}
	md := library.VisionPagesMarkdown(texts)
	if strings.TrimSpace(md) == "" {
		s.fallbackToTextLayer(src, errors.New("the vision model returned no text for any page"))
		return
	}
	flag := ""
	if len(flagged) > 0 {
		shown := flagged
		if len(shown) > 12 {
			shown = append(shown[:12:12], "...")
		}
		flag = "Page(s) " + strings.Join(shown, ", ") + " still looked like a placeholder or were empty after a retry. The text may be incomplete."
	}
	s.completeConversion(src, md, flag)
}

// completeConversion stores the Markdown and its chunks (clearing the converting state in the
// same transaction), deletes the original and page images, and hands the source on to skill
// indexing / agent notification. A non-empty flag marks output that still looked like a
// placeholder: the Markdown is stored and flagged for the UI, and the original file is kept
// (page images are dropped either way).
func (s *Server) completeConversion(src *db.SourceRow, md, flag string) {
	chunks := markdownChunks(md, src.Filename)
	err := s.db.ReplaceSourceContent(src.RoomID, src.ID, db.SourceContent{Markdown: md, Chunks: chunks, ClearOriginal: flag == "", Flag: flag})
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			s.failConversion(src, err)
		}
		return
	}
	if flag != "" {
		log.Printf("lockin: source %s (%s) in room %s stored flagged: %s", src.ID, src.Filename, src.RoomID, flag)
		s.deletePageImages(src)
	} else {
		s.deleteOriginals(src)
	}
	s.afterConversion(src.RoomID, src.ID)
}

// deleteOriginals removes a source's original file and rasterized pages from storage.
func (s *Server) deleteOriginals(src *db.SourceRow) {
	if src.StoragePath != "" {
		if err := s.libStore.DeleteFile(src.StoragePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("lockin: delete original of source %s: %v", src.ID, err)
		}
	}
	s.deletePageImages(src)
}

// deletePageImages removes a source's rasterized pages from storage.
func (s *Server) deletePageImages(src *db.SourceRow) {
	unlock := s.lockSource(src.ID)
	_ = s.libStore.RemovePages(src.RoomID, src.ID)
	unlock()
	s.libStore.PruneRoomDir(src.RoomID)
}

// forgetSource drops everything a deleted source left behind: its files, its running job and
// its room-scoped vision cache rows.
func (s *Server) forgetSource(src *db.SourceRow) {
	s.cancelConversion(src.ID)
	s.deleteOriginals(src)
	s.db.DeleteVisionCacheForSource(src.ID)
}

// failConversion records a conversion error. The original stays (so a restart can retry an
// image); page images do not. The message shown to users is generic: details go to the log.
func (s *Server) failConversion(src *db.SourceRow, cause error) {
	if _, err := s.db.GetSource(src.RoomID, src.ID); err != nil {
		return // deleted meanwhile
	}
	log.Printf("lockin: vision conversion of %s (%s) in room %s failed: %v", src.ID, src.Filename, src.RoomID, cause)
	unlock := s.lockSource(src.ID)
	_ = s.libStore.RemovePages(src.RoomID, src.ID)
	_ = s.db.SetSourcePagesBytes(src.ID, 0)
	_ = s.db.SetSourceProgress(src.ID, 0, 0)
	_ = s.db.SetSourceIndexStatus(src.ID, db.SourceIndexFailed, "vision conversion failed; see the server log")
	unlock()
}

// textLayerFlag is shown on a PDF whose vision conversion failed; its original is gone, so only a
// new upload can fix it.
const textLayerFlag = "The page reader could not convert this PDF, so only its plain text was kept. Formulas, tables and figures may be garbled or missing. To try again, remove the file and upload it again."

// fallbackToTextLayer gives up on vision for a PDF and settles on its text-layer Markdown,
// which becomes the source's content: the original PDF and page images are deleted and
// byte_size becomes the Markdown size. A PDF without a text layer has nothing to fall back
// on and is marked failed (original kept).
func (s *Server) fallbackToTextLayer(src *db.SourceRow, cause error) {
	if _, err := s.db.GetSource(src.RoomID, src.ID); err != nil {
		return
	}
	chunks, _ := s.db.GetSourceChunks(src.ID)
	md, _ := s.db.GetSourceMarkdown(src.RoomID, src.ID)
	if len(chunks) == 0 || strings.TrimSpace(md) == "" {
		s.failConversion(src, cause)
		return
	}
	log.Printf("lockin: vision conversion of PDF %s (%s) failed, keeping its text layer: %v", src.ID, src.Filename, cause)
	unlock := s.lockSource(src.ID)
	err := s.db.SettleSourceOnMarkdown(src.RoomID, src.ID, textLayerFlag)
	_ = s.libStore.RemovePages(src.RoomID, src.ID)
	unlock()
	if err != nil {
		log.Printf("lockin: settle source %s on its text layer: %v", src.ID, err)
		return
	}
	s.deleteOriginals(src)
	s.afterConversion(src.RoomID, src.ID)
}

// afterConversion runs once a source's content is final and its converting state is cleared:
// approved sources are announced to an external agent and skill-indexed; unapproved ones wait
// for the host as before. Approval is read afresh here, after the status change, so a host
// approval that landed mid-conversion is not lost.
func (s *Server) afterConversion(roomID, sourceID string) {
	src, err := s.db.GetSource(roomID, sourceID)
	if err != nil {
		return
	}
	if !src.Approved {
		return
	}
	hub, err := s.mgr.GetOrLoad(roomID)
	if err != nil {
		log.Printf("lockin: after conversion of %s: load room %s: %v", sourceID, roomID, err)
		return
	}
	s.notifyAndIndexApprovedSource(hub, roomID, hub.RoomMetaSnapshot().BrainMode, *src)
}

// pageBadRequest reports whether err means the uploaded page image itself was unacceptable.
func pageBadRequest(err error) bool {
	return errors.Is(err, library.ErrBadPageImage)
}

// commitPage moves a staged page image into place if the source is still waiting for pages.
// It returns an HTTP status and message when the page was refused (and discards it).
func (s *Server) commitPage(roomID, sourceID string, staged *library.StagedPage, idx, total int) (int, string) {
	unlock := s.lockSource(sourceID)
	defer unlock()
	refuse := func(status int, msg string) (int, string) {
		staged.Discard()
		return status, msg
	}
	st, err := s.db.GetSourceIndexState(sourceID)
	if err != nil || st.Status != db.SourceIndexConverting || st.ProgressTotal != total {
		return refuse(http.StatusConflict, "this source is no longer waiting for page images")
	}
	if s.convQ.isActive(sourceID) {
		return refuse(http.StatusConflict, "this source is already being converted")
	}
	delta := staged.Size - s.libStore.PageSize(roomID, sourceID, idx)
	if st.PagesBytes+delta > library.MaxPageImagesBytes {
		return refuse(http.StatusRequestEntityTooLarge, "page images for this PDF exceed the storage limit")
	}
	if s.opts.Hosted {
		used, err := s.db.RoomStorageBytes(roomID)
		if err != nil {
			return refuse(http.StatusInternalServerError, "could not check the room quota")
		}
		if used+delta > library.MaxRoomQuotaBytes {
			return refuse(http.StatusRequestEntityTooLarge, "room storage quota (100 MiB) exceeded")
		}
	}
	if err := s.libStore.CommitPage(staged, idx); err != nil {
		return http.StatusInternalServerError, "could not store the page image"
	}
	_ = s.db.SetSourcePagesBytes(sourceID, st.PagesBytes+delta)
	return 0, ""
}

// handleUploadSourcePages receives the rasterized page images of a PDF whose upload announced
// page_count. Pages stream straight to disk (never held whole in memory); conversion starts when
// every page is present.
//
//	POST /api/r/{id}/sources/{source_id}/pages   multipart/form-data
//	  start  first page number in this request (1-based); must precede the files
//	  page   one file part per page, consecutive from start (PNG or JPEG)
//	  abort  1 to give up on the page images and keep the PDF's text layer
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
			staged, stageErr := s.libStore.StagePage(roomID, sourceID, part)
			if stageErr != nil {
				var maxErr *http.MaxBytesError
				status := http.StatusInternalServerError
				switch {
				case pageBadRequest(stageErr):
					status = http.StatusBadRequest
				case errors.As(stageErr, &maxErr) || strings.Contains(stageErr.Error(), "exceeds"):
					status = http.StatusRequestEntityTooLarge
				}
				msg := fmt.Sprintf("page %d: %v", next, stageErr)
				if status == http.StatusInternalServerError {
					log.Printf("lockin: stage page %d of %s: %v", next, sourceID, stageErr)
					msg = fmt.Sprintf("page %d could not be stored", next)
				}
				writeErrorJSON(w, r, status, msg)
				return
			}
			if status, msg := s.commitPage(roomID, sourceID, staged, next, total); status != 0 {
				writeErrorJSON(w, r, status, fmt.Sprintf("page %d: %s", next, msg))
				return
			}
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

	unlock := s.lockSource(sourceID)
	defer unlock()
	st, err = s.db.GetSourceIndexState(sourceID)
	if err != nil || st.Status != db.SourceIndexConverting {
		writeErrorJSON(w, r, http.StatusConflict, "this source is no longer waiting for page images")
		return
	}
	have, _, err := s.libStore.PagesPresent(roomID, sourceID)
	if err != nil {
		writeErrorJSON(w, r, http.StatusInternalServerError, "could not read the stored pages")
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
		log.Printf("lockin: resume conversions: %v", err)
		return
	}
	for _, c := range cands {
		src, err := s.db.GetSource(c.RoomID, c.SourceID)
		if err != nil {
			continue
		}
		if c.Status == db.SourceIndexConverting && c.StoragePath == "" {
			// A crash between finishing the content swap and clearing the status (or an older
			// build's non-atomic swap): the content is final, so settle it.
			if c.HasMarkdown {
				_ = s.db.SetSourceProgress(c.SourceID, 0, 0)
				_ = s.db.SetSourceIndexStatus(c.SourceID, "", "")
				s.afterConversion(c.RoomID, c.SourceID)
			} else {
				s.failConversion(src, errors.New("source has neither an original nor converted content"))
			}
			continue
		}
		switch {
		case library.ImageMIME(c.Filename) != "":
			if s.visionConv == nil {
				if c.Status == db.SourceIndexConverting {
					_ = s.db.SetSourceProgress(c.SourceID, 0, 0)
					_ = s.db.SetSourceIndexStatus(c.SourceID, db.SourceIndexUnread, "")
				}
				continue
			}
			if c.Attempts >= maxConvertAttempts {
				if c.Status == db.SourceIndexConverting {
					s.failConversion(src, fmt.Errorf("gave up after %d conversion attempts", c.Attempts))
				}
				continue
			}
			_ = s.db.SetSourceProgress(c.SourceID, 0, 1)
			_ = s.db.SetSourceIndexStatus(c.SourceID, db.SourceIndexConverting, "")
			s.queueConversion(jobImage, c.RoomID, c.SourceID)
		case library.IsPDFName(c.Filename) && c.Status == db.SourceIndexConverting:
			// Interrupted mid-conversion or mid page upload: convert if every page is on disk,
			// otherwise settle on the text layer.
			if s.visionConv != nil && s.pagesComplete(c.RoomID, c.SourceID, c.ProgressTotal) {
				s.queueConversion(jobPDF, c.RoomID, c.SourceID)
				continue
			}
			s.fallbackToTextLayer(src, errors.New("page upload or conversion was interrupted by a restart"))
		}
	}
	s.sweepOrphanPages()
}

// sweepOrphanPages deletes page-image directories whose source is gone or no longer waiting
// for (or running) a conversion.
func (s *Server) sweepOrphanPages() {
	for _, d := range s.libStore.ListPagesDirs() {
		st, err := s.db.GetSourceIndexState(d.SourceID)
		if err == nil && st.Status == db.SourceIndexConverting {
			continue
		}
		unlock := s.lockSource(d.SourceID)
		_ = s.libStore.RemovePages(d.RoomID, d.SourceID)
		unlock()
	}
	// Pruning every room dir: empty ones are removed, others are left alone.
	for _, d := range s.libStore.ListRoomDirs() {
		s.libStore.PruneRoomDir(d)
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
