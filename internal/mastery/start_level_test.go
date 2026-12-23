package mastery

import (
	"fmt"
	"testing"

	"github.com/amuhak/lockin/internal/db"
)

// A learner's untried topics start at the level they have shown so far, not always at 2.
func TestNewTopicsStartAtTheLearnersLevel(t *testing.T) {
	row := func(skill string, difficulty, consecHigh int, at int64) db.MasteryRow {
		return db.MasteryRow{UserID: "u", SkillKey: skill, Mastery: 0.5, Difficulty: difficulty, ConsecHigh: consecHigh, Attempts: 1, UpdatedAt: at}
	}
	for name, c := range map[string]struct {
		rows []db.MasteryRow
		want int
	}{
		"nothing answered yet":       {nil, 2},
		"one right at 2":             {[]db.MasteryRow{row("a", 2, 1, 1)}, 3},
		"one miss":                   {[]db.MasteryRow{row("a", 1, 0, 1)}, 1},
		"right at 4 all along":       {[]db.MasteryRow{row("a", 4, 1, 1), row("b", 4, 1, 2), row("c", 5, 1, 3)}, 5},
		"only the latest ones count": {[]db.MasteryRow{row("a", 1, 0, 1), row("b", 1, 0, 2), row("c", 4, 0, 6), row("d", 4, 0, 5), row("e", 4, 0, 4), row("f", 4, 0, 3)}, 4},
	} {
		_, states := indexMasteryStates(c.rows)
		if got := lookupState(states, "u", "new topic"); got.difficulty != c.want || got.attempts != 0 || got.mastery != defaultMastery {
			t.Errorf("%s: a new topic starts at %+v, want level %d", name, got, c.want)
		}
		if got := lookupState(states, "someone else", "new topic"); got.difficulty != defaultDifficulty {
			t.Errorf("%s: another learner starts at %d", name, got.difficulty)
		}
	}
}

// In a room with many topics a strong learner climbs and a struggling one goes down within a few
// questions, although hardly any topic comes up twice.
func TestLevelFollowsTheLearnerAcrossTopics(t *testing.T) {
	var skills []db.RoomSkillRow
	for i := range 100 {
		skills = append(skills, db.RoomSkillRow{SkillKey: fmt.Sprintf("skill_%02d", i), DisplayName: "x"})
	}
	play := func(knows int) int {
		var rows []db.MasteryRow
		level := 0
		for turn := range 12 {
			target := SelectTarget(PolicySharedThenRotate, []string{"u"}, skills, rows, turn)
			level = target.Difficulty
			row := db.MasteryRow{UserID: "u", SkillKey: target.SkillKey, Attempts: 1, UpdatedAt: int64(turn)}
			if level <= knows {
				row.Difficulty, row.ConsecHigh, row.Mastery = level, 1, 0.475
			} else {
				row.Difficulty, row.ConsecLow, row.Mastery = max(level-1, 1), 1, 0.225
			}
			kept := rows[:0:0]
			for _, r := range rows {
				if r.SkillKey != row.SkillKey {
					kept = append(kept, r)
				}
			}
			rows = append(kept, row)
		}
		return level
	}
	if got := play(5); got != 5 {
		t.Errorf("a learner who knows everything is at level %d after 12 questions", got)
	}
	if got := play(0); got != 1 {
		t.Errorf("a learner who misses everything is at level %d after 12 questions", got)
	}
}
