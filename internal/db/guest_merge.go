package db

import (
	"database/sql"
	"fmt"
)

// MergeGuest moves everything recorded under a guest to an existing account and deletes the
// guest, in one transaction. Returns sql.ErrNoRows if guestID is not a guest or accountID is
// not an account.
//
//   - Same question answered as both: the account's answer stays, unless only the guest's was scored.
//   - Same skill practised as both: the level is replayed from the combined answers, or if those
//     are incomplete, the one with more answers behind it stays.
//   - Devices paired as the guest are signed out: the account never approved them.
func (d *DB) MergeGuest(guestID, accountID string) error {
	err := d.withTx(func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow(`
			SELECT COUNT(*) FROM users
			WHERE (id = ? AND is_guest = 1) OR (id = ? AND is_guest = 0)`, guestID, accountID).Scan(&n); err != nil {
			return err
		}
		if n != 2 {
			return sql.ErrNoRows
		}

		clashes, err := masteryClashesTx(tx, guestID, accountID)
		if err != nil {
			return err
		}

		// ?1 is the guest, ?2 the account.
		for _, stmt := range []string{
			`INSERT INTO room_members (room_id, user_id, role, joined_at)
			 SELECT room_id, ?2, CASE role WHEN 'guest' THEN 'player' ELSE role END, joined_at
			 FROM room_members WHERE user_id = ?1
			 ON CONFLICT(room_id, user_id) DO NOTHING`,

			`DELETE FROM submissions WHERE user_id = ?2 AND score IS NULL AND question_id IN (
				SELECT question_id FROM submissions WHERE user_id = ?1 AND score IS NOT NULL)`,
			`UPDATE OR IGNORE submissions SET user_id = ?2 WHERE user_id = ?1`,

			`DELETE FROM user_skill_mastery WHERE user_id = ?2 AND EXISTS (
				SELECT 1 FROM user_skill_mastery g
				WHERE g.user_id = ?1 AND g.room_id = user_skill_mastery.room_id
				  AND g.skill_key = user_skill_mastery.skill_key AND g.attempts > user_skill_mastery.attempts)`,
			`UPDATE OR IGNORE user_skill_mastery SET user_id = ?2 WHERE user_id = ?1`,

			// A note the account already has, or dismissed, is not added again.
			`DELETE FROM misconception_notes WHERE user_id = ?1 AND status = 'active' AND EXISTS (
				SELECT 1 FROM misconception_notes a
				WHERE a.user_id = ?2 AND a.room_id = misconception_notes.room_id
				  AND a.norm_text = misconception_notes.norm_text AND a.status IN ('active', 'dismissed'))`,
			`UPDATE misconception_notes SET user_id = ?2 WHERE user_id = ?1`,
			`UPDATE OR IGNORE diagnosis_log SET user_id = ?2 WHERE user_id = ?1`,

			`UPDATE clarify_messages SET user_id = ?2 WHERE user_id = ?1`,
			`UPDATE directives SET user_id = ?2 WHERE user_id = ?1`,
			`UPDATE sources SET uploaded_by = ?2 WHERE uploaded_by = ?1`,
			`UPDATE question_revisions SET approved_by = ?2 WHERE approved_by = ?1`,
			`UPDATE llm_usage SET user_id = ?2 WHERE user_id = ?1`,
		} {
			if _, err := tx.Exec(stmt, guestID, accountID); err != nil {
				return err
			}
		}

		if _, err := tx.Exec(`
			UPDATE misconception_notes SET status = 'evicted'
			WHERE id IN (
				SELECT id FROM (
					SELECT id, ROW_NUMBER() OVER (PARTITION BY room_id, skill_key ORDER BY updated_at DESC, id DESC) AS pos
					FROM misconception_notes WHERE user_id = ? AND status = 'active')
				WHERE pos > ?)`, accountID, MaxActiveNotesPerSkill); err != nil {
			return err
		}

		for _, c := range clashes {
			var scored int
			if err := tx.QueryRow(`
				SELECT COUNT(*) FROM submissions s JOIN questions q ON q.id = s.question_id
				WHERE s.user_id = ? AND q.room_id = ? AND q.skill_key = ? AND s.score IS NOT NULL`,
				accountID, c.room, c.skill).Scan(&scored); err != nil {
				return err
			}
			if scored < c.attempts { // some answers are gone: replaying would lose progress
				continue
			}
			if err := rebuildUserSkillMasteryTx(tx, accountID, c.room, c.skill); err != nil {
				return err
			}
		}

		// Cascades to the guest's sessions and the leftovers that lost a clash above.
		_, err = tx.Exec(`DELETE FROM users WHERE id = ? AND is_guest = 1`, guestID)
		return err
	})
	if err != nil {
		return fmt.Errorf("db.MergeGuest: %w", err)
	}
	return nil
}

type masteryClash struct {
	room, skill string
	attempts    int // the larger of the two
}

func masteryClashesTx(tx *sql.Tx, guestID, accountID string) ([]masteryClash, error) {
	rows, err := tx.Query(`
		SELECT g.room_id, g.skill_key, MAX(g.attempts, a.attempts)
		FROM user_skill_mastery g
		JOIN user_skill_mastery a ON a.room_id = g.room_id AND a.skill_key = g.skill_key AND a.user_id = ?
		WHERE g.user_id = ?`, accountID, guestID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []masteryClash
	for rows.Next() {
		var c masteryClash
		if err := rows.Scan(&c.room, &c.skill, &c.attempts); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
