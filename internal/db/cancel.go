package db

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// CancelQuestion marks a revealed question and every revealed replay of it as cancelled because
// its answer key is wrong or, when contested, because reviewers disagree about it: scores are cleared, mastery is rebuilt without them, notes diagnosed
// from it are withdrawn, and it is never reviewed again. The original payloads stay in
// question_revisions. It returns the users whose results changed, or nothing when the question was
// already cancelled.
func (d *DB) CancelQuestion(roomID string, questionID int64, contested bool, reason, approvedBy string) ([]string, error) {
	now := time.Now().Unix()
	var users []string
	err := d.withTx(func(tx *sql.Tx) error {
		var root int64
		if err := tx.QueryRow(`SELECT COALESCE(source_question_id, id) FROM questions WHERE id = ? AND room_id = ?`,
			questionID, roomID).Scan(&root); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE questions SET status = 'flushed' WHERE source_question_id = ? AND status = 'buffered'`, root); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM review_schedule WHERE room_id = ? AND question_id = ?`, roomID, root); err != nil {
			return err
		}

		type copyRow struct {
			id             int64
			skill, payload string
		}
		rows, err := tx.Query(`SELECT id, COALESCE(skill_key, ''), payload_json FROM questions
			WHERE (id = ?1 OR source_question_id = ?1) AND status = 'revealed'`, root)
		if err != nil {
			return err
		}
		var copies []copyRow
		for rows.Next() {
			var c copyRow
			if err := rows.Scan(&c.id, &c.skill, &c.payload); err != nil {
				rows.Close()
				return err
			}
			copies = append(copies, c)
		}
		if err := rows.Close(); err != nil {
			return err
		}

		seen := map[string]bool{}
		for _, c := range copies {
			var pay map[string]any
			if err := json.Unmarshal([]byte(c.payload), &pay); err != nil {
				return err
			}
			if pay["cancelled"] == true {
				continue
			}
			var patched string
			if err := tx.QueryRow(`SELECT CASE WHEN ?2 THEN json_set(?1, '$.cancelled', json('true'), '$.contested', json('true'))
				ELSE json_set(?1, '$.cancelled', json('true')) END`, c.payload, contested).Scan(&patched); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO question_revisions (question_id, original_payload_json, patched_payload_json, reason, approved_by, created_at)
				VALUES (?, ?, ?, ?, ?, ?)`, c.id, c.payload, patched, reason, approvedBy, now); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE questions SET payload_json = ? WHERE id = ?`, patched, c.id); err != nil {
				return err
			}
			ids, err := queryStrings(tx, `SELECT user_id FROM submissions WHERE question_id = ?`, c.id)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE submissions SET score = NULL, feedback = 'Cancelled: the answer key was wrong.' WHERE question_id = ?`, c.id); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE misconception_notes SET status = 'withdrawn', updated_at = ?
				WHERE room_id = ? AND source_question_id = ? AND status IN ('active', 'resolved')`, now, roomID, c.id); err != nil {
				return err
			}
			for _, uid := range ids {
				if err := rebuildUserSkillMasteryTx(tx, uid, roomID, c.skill); err != nil {
					return err
				}
				if !seen[uid] {
					seen[uid] = true
					users = append(users, uid)
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("db.CancelQuestion: %w", err)
	}
	return users, nil
}

func queryStrings(tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
