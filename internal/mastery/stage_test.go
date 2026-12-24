package mastery

import (
	"fmt"
	"strings"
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
		var answers []db.AnswerRow // they put the learner at level (0: nothing answered)
		for range min(level, 1) * 8 {
			a := db.AnswerRow{UserID: "a", SkillKey: "done", Difficulty: level - 1, Score: 1}
			if level == 1 {
				a.Difficulty, a.Score = 2, 0
			}
			answers = append(answers, a)
		}
		for turn := 1; len(order) < 30; turn += 2 { // odd turns introduce topics
			got := SelectTargetWith(PolicySharedThenRotate, []string{"a"}, skills, rows, turn, Options{Answers: answers})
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

// "general" collects questions asked before a room had topics; missing one must not make it a weak spot.
func TestGeneralIsNotDrilledOnceTopicsExist(t *testing.T) {
	rows := []db.MasteryRow{{UserID: "a", SkillKey: GeneralSkill, Mastery: 0.1, Difficulty: 1, Attempts: 3}}
	skills := []db.RoomSkillRow{{SkillKey: "tcp"}, {SkillKey: "udp"}}
	for turn := range 4 {
		if got := SelectTargetWith(PolicySharedThenRotate, []string{"a"}, skills, rows, turn, Options{}).SkillKey; got == GeneralSkill {
			t.Errorf("turn %d drills %q", turn, got)
		}
	}
	if got := SelectTargetWith(PolicySharedThenRotate, []string{"a"}, nil, rows, 0, Options{}).SkillKey; got != GeneralSkill {
		t.Errorf("a room without topics got %q", got)
	}
}

// A learner's new topics come from all files in turn, however many topics each file has.
func TestNewTopicsAreSpreadOverFiles(t *testing.T) {
	var skills []db.RoomSkillRow
	file := map[string]string{}
	for i := range 40 {
		key, f := fmt.Sprintf("s%02d", i), "big"
		if i >= 30 {
			f = []string{"a", "b"}[i%2]
		}
		skills, file[key] = append(skills, db.RoomSkillRow{SkillKey: key}), f
	}
	perFile := map[string]int{}
	var rows []db.MasteryRow
	for turn := 1; turn < 24; turn += 2 {
		asked := map[string]int{}
		for k, f := range file {
			asked[k] = perFile[f]
		}
		got := SelectTargetWith(PolicySharedThenRotate, []string{"u"}, skills, rows, turn, Options{FileAskedCounts: asked}).SkillKey
		perFile[file[got]]++
		rows = append(rows, db.MasteryRow{UserID: "u", SkillKey: got, Mastery: 0.9, Attempts: 1})
	}
	if perFile["big"] != 4 || perFile["a"] != 4 || perFile["b"] != 4 {
		t.Errorf("12 new topics came from %v, want 4 of each file", perFile)
	}
}

// What a practice exam tests comes before the rest, foundations first, and a beginner still does not
// start on advanced topics.
func TestExamTopicsComeFirst(t *testing.T) {
	var skills []db.RoomSkillRow
	for i := range 30 {
		skills = append(skills, db.RoomSkillRow{SkillKey: fmt.Sprintf("s%02d", i), Stage: 1 + i%3, OnExam: i%5 == 0}) // 2 per stage
	}
	var rows []db.MasteryRow
	var got []string
	for turn := 1; turn < 60; turn += 2 {
		key := SelectTargetWith(PolicySharedThenRotate, []string{"a"}, skills, rows, turn, Options{}).SkillKey
		for _, s := range skills {
			if s.SkillKey == key {
				got = append(got, fmt.Sprintf("%d%v", s.Stage, s.OnExam))
			}
		}
		rows = append(rows, db.MasteryRow{UserID: "a", SkillKey: key, Mastery: 0.95, Difficulty: 2, Attempts: 1})
	}
	want := "1true 1true 2true 2true" + strings.Repeat(" 1false", 6) + " 3true 3true 2false 2false" // ten tried: core is in reach
	if first := strings.Join(got[:14], " "); first != want {
		t.Fatalf("new topics come as\n%s, want\n%s", first, want)
	}
}
