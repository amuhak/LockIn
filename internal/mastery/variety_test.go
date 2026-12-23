package mastery

import (
	"fmt"
	"testing"

	"github.com/amuhak/lockin/internal/db"
)

// A learner who misses everything must still see other skills, and must keep coming back to the
// weak ones.
func TestWeakSkillIsInterleavedNotRepeated(t *testing.T) {
	var skills []db.RoomSkillRow
	for i := 0; i < 12; i++ {
		skills = append(skills, db.RoomSkillRow{SkillKey: fmt.Sprintf("s%02d", i)})
	}
	attempts := map[string]int{}
	var recent, asked []string
	for turn := 0; turn < 24; turn++ {
		var rows []db.MasteryRow
		for k, n := range attempts {
			rows = append(rows, db.MasteryRow{UserID: "a", SkillKey: k, Mastery: 0.1, Difficulty: 2, Attempts: n})
		}
		got := SelectTargetWith(PolicySharedThenRotate, []string{"a"}, skills, rows, turn, Options{RecentSkills: recent}).SkillKey
		for i := 0; i < min(MaxSkillRest, (len(skills)-1)/2, len(recent)); i++ {
			if recent[i] == got {
				t.Fatalf("turn %d repeats %s after %d question(s): %v", turn, got, i+1, asked)
			}
		}
		attempts[got]++
		asked = append(asked, got)
		recent = append([]string{got}, recent...)
	}
	if len(attempts) < 10 {
		t.Errorf("only %d of 12 skills seen in 24 questions: %v", len(attempts), asked)
	}
	if attempts[asked[0]] < 2 {
		t.Errorf("weak skill %s was never drilled again: %v", asked[0], asked)
	}
}

// Questions nobody answers leave no attempts behind; they must not keep the same few skills cycling.
func TestUnansweredSkillsDoNotRecirculate(t *testing.T) {
	var skills []db.RoomSkillRow
	for i := 0; i < 12; i++ {
		skills = append(skills, db.RoomSkillRow{SkillKey: fmt.Sprintf("s%02d", i)})
	}
	asked := map[string]int{}
	var recent []string
	for turn := 0; turn < 12; turn++ {
		got := SelectTargetWith(PolicySharedThenRotate, []string{"a"}, skills, nil, turn, Options{RecentSkills: recent, AskedCounts: asked}).SkillKey
		asked[got]++
		recent = append([]string{got}, recent...)
	}
	if len(asked) != 12 {
		t.Errorf("12 unanswered questions covered %d of 12 skills: %v", len(asked), recent)
	}
}

func TestFewSkillsAreNotRested(t *testing.T) {
	skills := []db.RoomSkillRow{{SkillKey: "a1"}, {SkillKey: "b2"}}
	rows := []db.MasteryRow{{UserID: "u", SkillKey: "b2", Mastery: 0.1, Attempts: 3, Difficulty: 2}}
	got := SelectTargetWith(PolicySharedThenRotate, []string{"u"}, skills, rows, 0, Options{RecentSkills: []string{"b2"}})
	if got.SkillKey != "b2" {
		t.Errorf("two-skill room: got %s, want the weak skill b2", got.SkillKey)
	}
}
