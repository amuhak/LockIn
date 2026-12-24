package db

import (
	"database/sql"
	"fmt"
)

const usablePracticeExam = `s.tag = 'practice_exam' AND s.enabled = 1 AND s.approved = 1`

// ExamTopicsPending reports whether some topic of the room has not been compared with its practice
// exams and no source other than exceptSourceID is still waiting to be indexed: a bulk upload is
// compared once, after its last file.
func (d *DB) ExamTopicsPending(roomID, exceptSourceID string) (bool, error) {
	var pending bool
	err := d.sql.QueryRow(`
		SELECT EXISTS(SELECT 1 FROM room_skills WHERE room_id = ?1 AND on_exam IS NULL)
		   AND NOT EXISTS(SELECT 1 FROM sources WHERE room_id = ?1 AND id <> ?2 AND index_status = ?3)`,
		roomID, exceptSourceID, SourceIndexProcessing).Scan(&pending)
	if err != nil {
		return false, fmt.Errorf("db.ExamTopicsPending: %w", err)
	}
	return pending, nil
}

// PracticeExamChunks returns the text of the room's usable practice exams in reading order.
func (d *DB) PracticeExamChunks(roomID string) ([]SourceChunkRow, error) {
	rows, err := d.sql.Query(`
		SELECT sc.id, sc.source_id, sc.room_id, COALESCE(sc.skill_key, ''),
		       COALESCE(sc.page_ref, ''), COALESCE(sc.heading, ''), sc.content
		FROM source_chunks sc JOIN sources s ON s.id = sc.source_id
		WHERE sc.room_id = ? AND `+usablePracticeExam+`
		ORDER BY s.created_at, s.id, sc.id`, roomID)
	if err != nil {
		return nil, fmt.Errorf("db.PracticeExamChunks: %w", err)
	}
	defer rows.Close()
	return scanSourceChunkRows(rows, "db.PracticeExamChunks")
}

// SetExamTopics stores for each listed topic whether a practice exam tests it.
func (d *DB) SetExamTopics(roomID string, onExam map[string]bool) error {
	err := d.withTx(func(tx *sql.Tx) error {
		for key, on := range onExam {
			if _, err := tx.Exec(`UPDATE room_skills SET on_exam = ? WHERE room_id = ? AND skill_key = ?`, on, roomID, key); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("db.SetExamTopics: %w", err)
	}
	return nil
}

// ResetExamTopics makes every topic of the room pending again, for a new practice exam.
func (d *DB) ResetExamTopics(roomID string) error {
	if _, err := d.sql.Exec(`UPDATE room_skills SET on_exam = NULL WHERE room_id = ?`, roomID); err != nil {
		return fmt.Errorf("db.ResetExamTopics: %w", err)
	}
	return nil
}
