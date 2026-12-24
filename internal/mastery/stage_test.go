package mastery

import (
	"fmt"
	"testing"

	"github.com/amuhak/lockin/internal/db"
)

// New topics come foundations first; a learner who does well reaches the advanced ones early, one
// who struggles only after the easier ones are used up.
func TestFoundationsComeFirst(t *testing.T) {
	var skills []db.RoomSkillRow
	for i := range 30 {
		skills = append(skills, db.RoomSkillRow{SkillKey: fmt.Sprintf("s%02d", i), Stage: 3 - i%3}) // 10 per stage
	}
	introduced := func(level int) (order []int) {
		var rows []db.MasteryRow
		if level > 0 {
			for i := range startLevelRows {
				rows = append(rows, db.MasteryRow{UserID: "a", SkillKey: fmt.Sprintf("done%d", i), Mastery: 0.95, Difficulty: level, Attempts: 1})
			}
		}
		for turn := 1; len(order) < 30; turn += 2 { // odd turns introduce topics
			got := SelectTargetWith(PolicySharedThenRotate, []string{"a"}, skills, rows, turn, Options{})
			for _, s := range skills {
				if s.SkillKey == got.SkillKey {
					order = append(order, s.Stage)
				}
			}
			d := max(level, 2)
			rows = append(rows, db.MasteryRow{UserID: "a", SkillKey: got.SkillKey, Mastery: 0.95, Difficulty: d, Attempts: 1})
		}
		return order
	}
	upTo := func(order []int, n int) int {
		top := 0
		for _, s := range order[:n] {
			top = max(top, s)
		}
		return top
	}
	for _, c := range []struct{ level, first10, first20 int }{{0, 1, 2}, {1, 1, 2}, {2, 1, 2}, {3, 2, 2}, {4, 3, 3}} {
		order := introduced(c.level)
		if a, b := upTo(order, 10), upTo(order, 20); a != c.first10 || b != c.first20 {
			t.Errorf("level %d: highest stage in the first 10 and 20 new topics is %d and %d, want %d and %d: %v", c.level, a, b, c.first10, c.first20, order)
		}
	}
}
