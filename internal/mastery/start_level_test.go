package mastery

import (
	"fmt"
	"math"
	"math/rand/v2"
	"testing"

	"github.com/amuhak/lockin/internal/db"
)

func TestLearnerLevel(t *testing.T) {
	ans := func(skill string, difficulty int, score float64) db.AnswerRow {
		return db.AnswerRow{UserID: "u", SkillKey: skill, Difficulty: difficulty, Score: score}
	}
	strong := []db.AnswerRow{ans("old", 2, 0), ans("a", 1, 1), ans("b", 2, 1), ans("c", 3, 1), ans("d", 3, 1), ans("e", 4, 1), ans("f", 4, 1)}
	for name, c := range map[string]struct {
		answers []db.AnswerRow
		want    int
	}{
		"nothing answered yet":            {nil, 2},
		"one right at 2":                  {[]db.AnswerRow{ans("a", 2, 1)}, 3},
		"one miss":                        {[]db.AnswerRow{ans("a", 2, 0)}, 1},
		"easy ones right do not lower it": {append(strong[:len(strong):len(strong)], ans("g", 1, 1), ans("h", 1, 1), ans("i", 1, 1)), 5},
	} {
		_, states := indexMasteryStates(nil, c.answers)
		if got := lookupState(states, "u", "new topic"); got.difficulty != c.want || got.attempts != 0 || got.mastery != defaultMastery {
			t.Errorf("%s: a new topic starts at %+v, want level %d", name, got, c.want)
		}
		if got := lookupState(states, "someone else", "new topic"); got.difficulty != defaultDifficulty {
			t.Errorf("%s: another learner starts at %d", name, got.difficulty)
		}
	}

	// A returning topic answered right does not fall back to the level stored for it.
	_, states := indexMasteryStates([]db.MasteryRow{{UserID: "u", SkillKey: "old", Difficulty: 1, Attempts: 2}}, append(strong[:len(strong):len(strong)], ans("old", 4, 1)))
	if got := lookupState(states, "u", "old").difficulty; got < 4 {
		t.Errorf("a topic last answered right at 4 comes back at %d", got)
	}

	// A topic missed early comes back higher; one missed just now stays where the miss left it.
	rows := []db.MasteryRow{{UserID: "u", SkillKey: "old", Difficulty: 1, Attempts: 1}, {UserID: "u", SkillKey: "now", Difficulty: 2, Attempts: 1}}
	_, states = indexMasteryStates(rows, append(strong[:len(strong):len(strong)], ans("now", 3, 0)))
	if got := lookupState(states, "u", "old").difficulty; got < 3 {
		t.Errorf("a topic missed as a beginner comes back at level %d", got)
	}
	if got := lookupState(states, "u", "now").difficulty; got != 2 {
		t.Errorf("a topic missed just now comes back at level %d, want 2", got)
	}
}

// simulate plays a room of 100 topics and returns the level of every question. knows gives the
// learner's true level at a turn: they are right at or below it, and guess right one time in five above.
func simulate(turns int, knows func(turn int) int) []int {
	var skills []db.RoomSkillRow
	for i := range 100 {
		skills = append(skills, db.RoomSkillRow{SkillKey: fmt.Sprintf("skill_%02d", i), DisplayName: "x"})
	}
	rng := rand.New(rand.NewPCG(1, 2))
	rows := map[string]*db.MasteryRow{}
	var answers []db.AnswerRow
	var recent []string
	var levels []int
	for turn := range turns {
		var list []db.MasteryRow
		for _, s := range skills {
			if r := rows[s.SkillKey]; r != nil {
				list = append(list, *r)
			}
		}
		target := SelectTargetWith(PolicySharedThenRotate, []string{"u"}, skills, list, turn, Options{Answers: answers, RecentSkills: recent})
		levels = append(levels, target.Difficulty)
		score := 0.0
		if target.Difficulty <= knows(turn) || rng.IntN(5) == 0 {
			score = 1
		}
		r := rows[target.SkillKey]
		if r == nil {
			r = &db.MasteryRow{UserID: "u", SkillKey: target.SkillKey, Mastery: 0.3, Difficulty: 2}
			rows[target.SkillKey] = r
		}
		r.Attempts++
		r.Mastery = 0.75*r.Mastery + 0.25*score
		if score == 0 && r.Mastery <= 0.35 {
			r.Difficulty = max(1, r.Difficulty-1)
		} else if score == 1 {
			r.Difficulty = max(r.Difficulty, target.Difficulty)
		}
		answers = append(answers, db.AnswerRow{UserID: "u", SkillKey: target.SkillKey, Difficulty: target.Difficulty, Score: score})
		recent = append([]string{target.SkillKey}, recent...)
	}
	return levels
}

// The level follows the learner although most topics come up once, also when they get better.
func TestLevelFollowsTheLearnerAcrossTopics(t *testing.T) {
	mean := func(l []int) float64 {
		sum := 0
		for _, x := range l {
			sum += x
		}
		return float64(sum) / float64(len(l))
	}
	for know := 1; know <= 5; know++ {
		got := simulate(60, func(int) int { return know })
		t.Logf("level %d learner: %v", know, got)
		if m := mean(got[20:]); m < float64(know)-0.8 || m > float64(know)+1 {
			t.Errorf("a level %d learner is asked at %.1f on average: %v", know, m, got)
		}
	}
	got := simulate(50, func(turn int) int {
		if turn < 25 {
			return 1
		}
		return 5
	})
	if m := mean(got[40:]); m < 3.8 {
		t.Errorf("a learner who improves stays at %.1f: %v", m, got)
	}
	got = simulate(50, func(turn int) int {
		if turn < 25 {
			return 5
		}
		return 1
	})
	if m := mean(got[35:]); m > 2.6 { // lucky guesses keep it a little above 1
		t.Errorf("a learner who was rated too high is still asked at %.1f: %v", m, got)
	}
}

// The answers of a play-tester who was strong for 15 questions and then answered as a beginner,
// guessing half of them right. The level used to stay at 4 and 5.
func TestLuckyGuessesDoNotHoldTheLevelUp(t *testing.T) {
	level, right := 2.0, -1
	var levels []int
	for _, c := range "RRRRRRRRRRRRRRR" + "WWRRPWRWRWRRWRW" {
		levels = append(levels, int(math.Round(level)))
		score := map[rune]float64{'R': 1, 'P': 0.8, 'W': 0}[c]
		level = levelAfter(level, levels[len(levels)-1], score, right)
		if right = max(right, 0); c == 'R' {
			right++
		} else {
			right = 0
		}
	}
	if levels[4] != 5 || levels[14] != 5 {
		t.Errorf("a strong start does not reach level 5 in four answers and stay: %v", levels)
	}
	for i, l := range levels[18:] {
		if l > 4 || i >= 6 && l > 3 {
			t.Errorf("level %d on question %d of the weak half: %v", l, i+4, levels[15:])
		}
	}
}
