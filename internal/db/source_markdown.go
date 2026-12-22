package db

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// GetSourceMarkdown returns a source's canonical Markdown ("" for sources that predate it).
func (d *DB) GetSourceMarkdown(roomID, sourceID string) (string, error) {
	var md string
	err := d.sql.QueryRow(`SELECT markdown FROM sources WHERE room_id = ? AND id = ?`, roomID, sourceID).Scan(&md)
	if err != nil {
		return "", fmt.Errorf("db.GetSourceMarkdown: %w", err)
	}
	return md, nil
}

// SourceContent replaces what a source stores once a conversion finishes.
type SourceContent struct {
	Markdown string
	Chunks   []SourceChunkInput
	// ClearOriginal blanks storage_path (the caller deletes the file) so the source no longer
	// claims an original, and byte_size becomes the Markdown size. Without it the original and
	// byte_size are left alone.
	ClearOriginal bool
	// Flag marks content that may be incomplete (shown in the UI); "" clears any earlier flag.
	Flag string
}

// ReplaceSourceContent atomically swaps a source's Markdown and chunks for new ones and marks
// its progress finished. With ClearOriginal, byte_size becomes len(Markdown) so quota counts
// only stored Markdown.
func (d *DB) ReplaceSourceContent(roomID, sourceID string, c SourceContent) error {
	err := d.withTx(func(tx *sql.Tx) error {
		// The status is cleared in the same transaction as the content swap so a crash cannot
		// leave finished content marked "converting".
		q := `UPDATE sources SET markdown = ?, progress_done = 0, progress_total = 0,
			pages_bytes = 0, index_status = '', index_error = '', convert_flag = ?`
		args := []any{c.Markdown, c.Flag}
		if c.ClearOriginal {
			q += `, byte_size = ?, storage_path = ''`
			args = append(args, len(c.Markdown))
		}
		res, err := tx.Exec(q+` WHERE room_id = ? AND id = ?`, append(args, roomID, sourceID)...)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return sql.ErrNoRows
		}
		if _, err := tx.Exec(`DELETE FROM source_chunks WHERE source_id = ?`, sourceID); err != nil {
			return err
		}
		stmt, err := tx.Prepare(`INSERT INTO source_chunks (source_id, room_id, skill_key, page_ref, heading, content)
			VALUES (?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, ch := range c.Chunks {
			if _, err := stmt.Exec(sourceID, roomID, nullStr(ch.SkillKey), nullStr(ch.PageRef), nullStr(ch.Heading), ch.Content); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("db.ReplaceSourceContent: %w", sql.ErrNoRows)
		}
		return fmt.Errorf("db.ReplaceSourceContent: %w", err)
	}
	return nil
}

// ClearSourceOriginal records that a source's original file was deleted.
func (d *DB) ClearSourceOriginal(sourceID string) error {
	if _, err := d.sql.Exec(`UPDATE sources SET storage_path = '' WHERE id = ?`, sourceID); err != nil {
		return fmt.Errorf("db.ClearSourceOriginal: %w", err)
	}
	return nil
}

// SetSourceProgress records how many pages of a converting source are done.
func (d *DB) SetSourceProgress(sourceID string, done, total int) error {
	if _, err := d.sql.Exec(`UPDATE sources SET progress_done = ?, progress_total = ? WHERE id = ?`, done, total, sourceID); err != nil {
		return fmt.Errorf("db.SetSourceProgress: %w", err)
	}
	return nil
}

// ConvertCandidate is a source that may still need vision conversion at startup.
type ConvertCandidate struct {
	RoomID, SourceID, Filename, StoragePath, SHA256 string
	Status                                          string
	Approved                                        bool
	BrainMode                                       string
	ProgressTotal                                   int
	HasMarkdown                                     bool
	Attempts                                        int
}

// ListConvertCandidates returns sources that are mid conversion (interrupted by a restart,
// whether or not their original is still stored) and sources whose original file still exists
// but were left unread/failed or await approval. The caller decides by file
// type which can be converted.
func (d *DB) ListConvertCandidates() ([]ConvertCandidate, error) {
	rows, err := d.sql.Query(`
		SELECT s.room_id, s.id, s.filename, s.storage_path, s.sha256, s.index_status, s.approved,
		       r.brain_mode, s.progress_total, s.markdown <> '', s.convert_attempts
		FROM sources s JOIN rooms r ON r.id = s.room_id
		WHERE s.index_status = ? OR (s.storage_path <> '' AND s.convert_flag = '' AND (s.index_status IN (?, ?) OR (s.index_status = '' AND s.approved = 0)))
		ORDER BY s.created_at`, SourceIndexConverting, SourceIndexUnread, SourceIndexFailed)
	if err != nil {
		return nil, fmt.Errorf("db.ListConvertCandidates: %w", err)
	}
	defer rows.Close()
	var out []ConvertCandidate
	for rows.Next() {
		var c ConvertCandidate
		var approved, hasMD int
		if err := rows.Scan(&c.RoomID, &c.SourceID, &c.Filename, &c.StoragePath, &c.SHA256, &c.Status, &approved,
			&c.BrainMode, &c.ProgressTotal, &hasMD, &c.Attempts); err != nil {
			return nil, fmt.Errorf("db.ListConvertCandidates: %w", err)
		}
		c.Approved, c.HasMarkdown = approved != 0, hasMD != 0
		out = append(out, c)
	}
	return out, rows.Err()
}

// SettleSourceOnMarkdown finalizes a source on the Markdown it already holds (a PDF's text
// layer after vision gave up): the original is forgotten, byte_size becomes the Markdown size
// and the converting state is cleared. flag tells the user why the text may be poor.
func (d *DB) SettleSourceOnMarkdown(roomID, sourceID, flag string) error {
	res, err := d.sql.Exec(`UPDATE sources SET storage_path = '', byte_size = length(CAST(markdown AS BLOB)),
		progress_done = 0, progress_total = 0, pages_bytes = 0, index_status = '', index_error = '', convert_flag = ?
		WHERE room_id = ? AND id = ?`, flag, roomID, sourceID)
	if err != nil {
		return fmt.Errorf("db.SettleSourceOnMarkdown: %w", err)
	}
	return checkRowsAffected(res, "db.SettleSourceOnMarkdown")
}

// BumpConvertAttempts records another vision conversion try for a source.
func (d *DB) BumpConvertAttempts(sourceID string) error {
	if _, err := d.sql.Exec(`UPDATE sources SET convert_attempts = convert_attempts + 1 WHERE id = ?`, sourceID); err != nil {
		return fmt.Errorf("db.BumpConvertAttempts: %w", err)
	}
	return nil
}

// SetSourcePagesBytes records the size of a source's rasterized page images on disk.
func (d *DB) SetSourcePagesBytes(sourceID string, n int64) error {
	if _, err := d.sql.Exec(`UPDATE sources SET pages_bytes = ? WHERE id = ?`, n, sourceID); err != nil {
		return fmt.Errorf("db.SetSourcePagesBytes: %w", err)
	}
	return nil
}

// CountConvertingSources returns how many of a room's sources are queued for or in conversion.
func (d *DB) CountConvertingSources(roomID string) (int, error) {
	var n int
	err := d.sql.QueryRow(`SELECT COUNT(*) FROM sources WHERE room_id = ? AND index_status = ?`, roomID, SourceIndexConverting).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("db.CountConvertingSources: %w", err)
	}
	return n, nil
}

// DeleteVisionCacheForSource drops the room-scoped cache rows a source created.
func (d *DB) DeleteVisionCacheForSource(sourceID string) {
	_, _ = d.sql.Exec(`DELETE FROM vision_cache WHERE source_id = ? AND source_id <> ''`, sourceID)
}

// DeleteVisionCacheForRoom drops every room-scoped cache row of a room.
func (d *DB) DeleteVisionCacheForRoom(roomID string) {
	_, _ = d.sql.Exec(`DELETE FROM vision_cache WHERE scope = ? AND scope <> ''`, roomID)
}

// GetVisionPage returns a cached vision conversion.
func (d *DB) GetVisionPage(sha256, scope string, page int) (string, bool, error) {
	var md string
	err := d.sql.QueryRow(`SELECT markdown FROM vision_cache WHERE sha256 = ? AND scope = ? AND page = ?`, sha256, scope, page).Scan(&md)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("db.GetVisionPage: %w", err)
	}
	return md, true, nil
}

// PutVisionPage stores a vision conversion in the cache.
func (d *DB) PutVisionPage(sha256, scope string, page int, markdown, sourceID string) error {
	_, err := d.sql.Exec(`INSERT OR REPLACE INTO vision_cache (sha256, scope, page, markdown, created_at, source_id) VALUES (?, ?, ?, ?, ?, ?)`,
		sha256, scope, page, markdown, time.Now().Unix(), sourceID)
	if err != nil {
		return fmt.Errorf("db.PutVisionPage: %w", err)
	}
	return nil
}

// GetSourceIndexState returns one source's processing status.
func (d *DB) GetSourceIndexState(sourceID string) (SourceIndexState, error) {
	var st SourceIndexState
	err := d.sql.QueryRow(`SELECT index_status, index_error, progress_done, progress_total, pages_bytes FROM sources WHERE id = ?`, sourceID).
		Scan(&st.Status, &st.Error, &st.ProgressDone, &st.ProgressTotal, &st.PagesBytes)
	if err != nil {
		return st, fmt.Errorf("db.GetSourceIndexState: %w", err)
	}
	return st, nil
}
