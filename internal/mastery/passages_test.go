package mastery

import (
	"testing"

	"github.com/amuhak/lockin/internal/db"
)

// Among untried topics the one the material spends most on goes first, but a topic already asked
// (and skipped) or a busier file still waits.
func TestMostTaughtTopicGoesFirst(t *testing.T) {
	var skills []db.RoomSkillRow
	for _, k := range []string{"a", "b", "c", "d"} {
		skills = append(skills, db.RoomSkillRow{SkillKey: k, DisplayName: k, Stage: 1})
	}
	pick := func(o Options) string {
		o.PassageCounts = map[string]int{"a": 1, "b": 5, "c": 3, "d": 1}
		return SelectTargetWith(PolicySharedThenRotate, []string{"u"}, skills, nil, 0, o).SkillKey
	}
	if got := pick(Options{}); got != "b" {
		t.Fatalf("picked %s, want b, the most taught", got)
	}
	if got := pick(Options{AskedCounts: map[string]int{"b": 1}}); got != "c" {
		t.Fatalf("picked %s, want c once b was asked", got)
	}
	if got := pick(Options{FileAskedCounts: map[string]int{"b": 2, "c": 2}}); got != "a" && got != "d" {
		t.Fatalf("picked %s, want a topic of the less asked file", got)
	}
}
