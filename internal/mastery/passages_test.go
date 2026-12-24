package mastery

import (
	"fmt"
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

// A learner who misses nearly everything starts on the foundations and still gets to every stage.
func TestStrugglingLearnerSeesEveryStage(t *testing.T) {
	var skills []db.RoomSkillRow
	stage := map[string]int{}
	for i := range 120 {
		key := fmt.Sprintf("s%03d", i)
		stage[key] = 1 + i%3 // 40 per stage
		skills = append(skills, db.RoomSkillRow{SkillKey: key, Stage: stage[key]})
	}
	var rows []db.MasteryRow
	var answers []db.AnswerRow
	seen := map[string]bool{}
	var order []int
	for turn := range 60 {
		got := SelectTargetWith(PolicySharedThenRotate, []string{"u"}, skills, rows, turn, Options{Answers: answers})
		answers = append(answers, db.AnswerRow{UserID: "u", SkillKey: got.SkillKey, Difficulty: got.Difficulty})
		if !seen[got.SkillKey] {
			seen[got.SkillKey] = true
			order = append(order, stage[got.SkillKey])
			rows = append(rows, db.MasteryRow{UserID: "u", SkillKey: got.SkillKey, Mastery: 0.1, Difficulty: 1, Attempts: 1})
		}
	}
	if len(order) < 38 {
		t.Fatalf("60 questions covered %d topics, want about two thirds new", len(order))
	}
	first, later := map[int]int{}, map[int]int{}
	for i, s := range order {
		if i < triedForCore {
			first[s]++
		} else {
			later[s]++
		}
	}
	if first[1] != triedForCore || later[2] < 5 || later[3] == 0 {
		t.Fatalf("stages of the first topics %v and of the later ones %v", first, later)
	}
}
