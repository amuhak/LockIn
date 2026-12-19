package db

import (
	"fmt"
	"log"
	"sort"
	"time"

	"github.com/amuhak/lockin/internal/usage"
)

// statsDays is the window of the per-day series.
const statsDays = 30

// maxAdminRows caps each admin table.
const maxAdminRows = 500

// RecordUsage stores one AI call (usage.Sink). It never fails the caller: errors are logged.
// An unknown room or user is stored as NULL, and the room's title is snapshotted.
func (d *DB) RecordUsage(r usage.Record) {
	ok := 0
	if r.OK {
		ok = 1
	}
	_, err := d.sql.Exec(`
		INSERT INTO llm_usage (created_at, room_id, room_title, user_id, purpose, model,
		                       prompt_tokens, completion_tokens, ok)
		VALUES (?, (SELECT id FROM rooms WHERE id = ?), COALESCE((SELECT title FROM rooms WHERE id = ?), ''),
		        (SELECT id FROM users WHERE id = ?), ?, ?, ?, ?, ?)`,
		time.Now().Unix(), r.RoomID, r.RoomID, r.UserID, r.Purpose, r.Model,
		r.PromptTokens, r.CompletionTokens, ok)
	if err != nil {
		log.Printf("lockin: record llm usage: %v", err)
	}
}

// TokenTotals is a sum over llm_usage rows.
type TokenTotals struct {
	Calls            int64 `json:"calls"`
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
}

// PurposeTokens is TokenTotals for one purpose.
type PurposeTokens struct {
	Purpose string `json:"purpose"`
	TokenTotals
}

// DayTokens is TokenTotals for one UTC day (YYYY-MM-DD).
type DayTokens struct {
	Day string `json:"day"`
	TokenTotals
}

// MyStats is one user's own activity. Correct counts scored submissions with score >= 1.0, the
// same rule as the room leaderboard.
type MyStats struct {
	Answered int64           `json:"answered"`
	Correct  int64           `json:"correct"`
	Tokens   []PurposeTokens `json:"tokens"` // tokens of AI calls this user triggered, by purpose
	Daily    []DayTokens     `json:"daily"`  // last 30 days, oldest first, gaps zero-filled
}

// AdminUserStats is one account's row on the admin page.
type AdminUserStats struct {
	UserID       string `json:"user_id"`
	Username     string `json:"username"`
	DisplayName  string `json:"display_name"`
	IsGuest      bool   `json:"is_guest"`
	Answered     int64  `json:"answered"`
	Correct      int64  `json:"correct"`
	LastActivity int64  `json:"last_activity"` // unix seconds; 0 = none
	TokenTotals
}

// AdminRoomStats is one room's row on the admin page. Deleted rooms keep their token rows (room
// deleted, title snapshotted) but lose questions and submissions.
type AdminRoomStats struct {
	RoomID    string          `json:"room_id"` // empty for deleted rooms
	Title     string          `json:"title"`
	Owner     string          `json:"owner"`
	Deleted   bool            `json:"deleted"`
	Generated int64           `json:"generated"` // revealed questions
	Answered  int64           `json:"answered"`
	Correct   int64           `json:"correct"`
	Tokens    []PurposeTokens `json:"tokens"`
	TokenTotals
}

// AdminStats is the data behind GET /api/admin/stats.
type AdminStats struct {
	Totals []PurposeTokens  `json:"totals"` // every call, by purpose
	Users  []AdminUserStats `json:"users"`
	Rooms  []AdminRoomStats `json:"rooms"`
	Daily  []DayTokens      `json:"daily"`
}

func sumPurposes(ps []PurposeTokens) TokenTotals {
	var t TokenTotals
	for _, p := range ps {
		t.Calls += p.Calls
		t.PromptTokens += p.PromptTokens
		t.CompletionTokens += p.CompletionTokens
	}
	return t
}

func (d *DB) purposeTokens(where string, args ...any) ([]PurposeTokens, error) {
	rows, err := d.sql.Query(`
		SELECT purpose, COUNT(*), COALESCE(SUM(prompt_tokens), 0), COALESCE(SUM(completion_tokens), 0)
		FROM llm_usage WHERE `+where+` GROUP BY purpose ORDER BY purpose`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PurposeTokens{}
	for rows.Next() {
		var p PurposeTokens
		if err := rows.Scan(&p.Purpose, &p.Calls, &p.PromptTokens, &p.CompletionTokens); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// dailyTokens returns the last statsDays UTC days (oldest first, gaps zero-filled).
func (d *DB) dailyTokens(now time.Time, where string, args ...any) ([]DayTokens, error) {
	today := now.UTC().Truncate(24 * time.Hour)
	since := today.AddDate(0, 0, -(statsDays - 1))
	rows, err := d.sql.Query(`
		SELECT strftime('%Y-%m-%d', created_at, 'unixepoch'), COUNT(*),
		       COALESCE(SUM(prompt_tokens), 0), COALESCE(SUM(completion_tokens), 0)
		FROM llm_usage WHERE created_at >= ? AND `+where+` GROUP BY 1`,
		append([]any{since.Unix()}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byDay := map[string]TokenTotals{}
	for rows.Next() {
		var day string
		var t TokenTotals
		if err := rows.Scan(&day, &t.Calls, &t.PromptTokens, &t.CompletionTokens); err != nil {
			return nil, err
		}
		byDay[day] = t
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]DayTokens, 0, statsDays)
	for i := 0; i < statsDays; i++ {
		day := since.AddDate(0, 0, i).Format("2006-01-02")
		out = append(out, DayTokens{Day: day, TokenTotals: byDay[day]})
	}
	return out, nil
}

// GetMyStats returns userID's questions answered/correct and the AI tokens they triggered.
func (d *DB) GetMyStats(userID string) (*MyStats, error) {
	return d.getMyStats(userID, time.Now())
}

func (d *DB) getMyStats(userID string, now time.Time) (*MyStats, error) {
	st := &MyStats{}
	err := d.sql.QueryRow(`
		SELECT COUNT(*), COALESCE(SUM(score >= 1.0), 0)
		FROM submissions WHERE user_id = ? AND score IS NOT NULL`, userID).Scan(&st.Answered, &st.Correct)
	if err != nil {
		return nil, fmt.Errorf("db.GetMyStats: %w", err)
	}
	if st.Tokens, err = d.purposeTokens("user_id = ?", userID); err != nil {
		return nil, fmt.Errorf("db.GetMyStats: tokens: %w", err)
	}
	if st.Daily, err = d.dailyTokens(now, "user_id = ?", userID); err != nil {
		return nil, fmt.Errorf("db.GetMyStats: daily: %w", err)
	}
	return st, nil
}

// GetAdminStats returns site-wide usage for the admin page.
func (d *DB) GetAdminStats() (*AdminStats, error) {
	return d.getAdminStats(time.Now())
}

func (d *DB) getAdminStats(now time.Time) (*AdminStats, error) {
	st := &AdminStats{}
	var err error
	if st.Totals, err = d.purposeTokens("1 = 1"); err != nil {
		return nil, fmt.Errorf("db.GetAdminStats: totals: %w", err)
	}
	if st.Daily, err = d.dailyTokens(now, "1 = 1"); err != nil {
		return nil, fmt.Errorf("db.GetAdminStats: daily: %w", err)
	}
	if st.Users, err = d.adminUsers(); err != nil {
		return nil, fmt.Errorf("db.GetAdminStats: users: %w", err)
	}
	if st.Rooms, err = d.adminRooms(); err != nil {
		return nil, fmt.Errorf("db.GetAdminStats: rooms: %w", err)
	}
	return st, nil
}

func (d *DB) adminUsers() ([]AdminUserStats, error) {
	rows, err := d.sql.Query(`
		SELECT u.id, COALESCE(u.username, ''), u.display_name, u.is_guest,
		       COALESCE(s.answered, 0), COALESCE(s.correct, 0),
		       COALESCE(t.calls, 0), COALESCE(t.pt, 0), COALESCE(t.ct, 0),
		       MAX(COALESCE(s.last, 0), COALESCE(t.last, 0))
		FROM users u
		LEFT JOIN (SELECT user_id, COUNT(*) AS answered, SUM(score >= 1.0) AS correct,
		                  MAX(submitted_at) AS last
		           FROM submissions WHERE score IS NOT NULL GROUP BY user_id) s ON s.user_id = u.id
		LEFT JOIN (SELECT user_id, COUNT(*) AS calls, SUM(prompt_tokens) AS pt,
		                  SUM(completion_tokens) AS ct, MAX(created_at) AS last
		           FROM llm_usage WHERE user_id IS NOT NULL GROUP BY user_id) t ON t.user_id = u.id
		WHERE u.is_guest = 0 OR s.answered > 0 OR t.calls > 0
		ORDER BY MAX(COALESCE(s.last, 0), COALESCE(t.last, 0)) DESC, u.created_at DESC
		LIMIT ?`, maxAdminRows)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AdminUserStats{}
	for rows.Next() {
		var u AdminUserStats
		var guest int
		if err := rows.Scan(&u.UserID, &u.Username, &u.DisplayName, &guest, &u.Answered, &u.Correct,
			&u.Calls, &u.PromptTokens, &u.CompletionTokens, &u.LastActivity); err != nil {
			return nil, err
		}
		u.IsGuest = guest != 0
		out = append(out, u)
	}
	return out, rows.Err()
}

func (d *DB) adminRooms() ([]AdminRoomStats, error) {
	rows, err := d.sql.Query(`
		SELECT r.id, r.title, COALESCE(o.username, o.display_name, ''),
		       COALESCE(g.n, 0), COALESCE(s.answered, 0), COALESCE(s.correct, 0)
		FROM rooms r
		LEFT JOIN users o ON o.id = r.owner_id
		LEFT JOIN (SELECT room_id, COUNT(*) AS n FROM questions WHERE status = 'revealed'
		           GROUP BY room_id) g ON g.room_id = r.id
		LEFT JOIN (SELECT q.room_id AS room_id, COUNT(*) AS answered, SUM(s.score >= 1.0) AS correct
		           FROM submissions s JOIN questions q ON q.id = s.question_id
		           WHERE s.score IS NOT NULL GROUP BY q.room_id) s ON s.room_id = r.id`)
	if err != nil {
		return nil, err
	}
	byID := map[string]*AdminRoomStats{}
	var out []*AdminRoomStats
	for rows.Next() {
		var r AdminRoomStats
		if err := rows.Scan(&r.RoomID, &r.Title, &r.Owner, &r.Generated, &r.Answered, &r.Correct); err != nil {
			rows.Close()
			return nil, err
		}
		r.Tokens = []PurposeTokens{}
		byID[r.RoomID] = &r
		out = append(out, &r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	// Tokens per live room, then per deleted room (room_id NULL, title snapshot).
	trows, err := d.sql.Query(`
		SELECT room_id, room_title, purpose, COUNT(*), COALESCE(SUM(prompt_tokens), 0),
		       COALESCE(SUM(completion_tokens), 0)
		FROM llm_usage WHERE room_id IS NOT NULL OR room_title <> ''
		GROUP BY room_id, room_title, purpose`)
	if err != nil {
		return nil, err
	}
	defer trows.Close()
	deleted := map[string]*AdminRoomStats{}
	for trows.Next() {
		var id *string
		var title string
		var p PurposeTokens
		if err := trows.Scan(&id, &title, &p.Purpose, &p.Calls, &p.PromptTokens, &p.CompletionTokens); err != nil {
			return nil, err
		}
		var r *AdminRoomStats
		if id != nil {
			r = byID[*id]
		} else if r = deleted[title]; r == nil {
			r = &AdminRoomStats{Title: title, Deleted: true, Tokens: []PurposeTokens{}}
			deleted[title] = r
			out = append(out, r)
		}
		if r != nil {
			r.Tokens = append(r.Tokens, p)
		}
	}
	if err := trows.Err(); err != nil {
		return nil, err
	}
	for _, r := range out {
		sort.Slice(r.Tokens, func(i, j int) bool { return r.Tokens[i].Purpose < r.Tokens[j].Purpose })
		r.TokenTotals = sumPurposes(r.Tokens)
	}
	sort.SliceStable(out, func(i, j int) bool {
		ti, tj := out[i].PromptTokens+out[i].CompletionTokens, out[j].PromptTokens+out[j].CompletionTokens
		if ti != tj {
			return ti > tj
		}
		return out[i].Answered > out[j].Answered
	})
	if len(out) > maxAdminRows {
		out = out[:maxAdminRows]
	}
	res := make([]AdminRoomStats, len(out))
	for i, r := range out {
		res[i] = *r
	}
	return res, nil
}
