package question

import (
	"fmt"
	"strings"
)

// AllTypes lists every supported question type in canonical order.
var AllTypes = []string{"single", "multiple", "numeric", "short_answer", "ordering"}

// Difficulty settings a host can pick for a room: a fixed level "1" to "5", or "adaptive", which
// follows per-player mastery. Easy, medium and hard are older names that cover one or two levels.
const (
	DifficultyAdaptive = "adaptive"
	DifficultyEasy     = "easy"
	DifficultyMedium   = "medium"
	DifficultyHard     = "hard"
)

// TimerChoices are the per-question time settings in seconds; 0 lets the AI decide.
var TimerChoices = []int{0, 30, 60, 90, 120}

// NormalizeTypes validates a host-chosen type list and returns it deduplicated in canonical
// order. An empty list is rejected: a room must allow at least one type.
func NormalizeTypes(in []string) ([]string, error) {
	want := make(map[string]bool, len(in))
	for _, t := range in {
		t = strings.TrimSpace(t)
		known := false
		for _, k := range AllTypes {
			if k == t {
				known = true
			}
		}
		if !known {
			return nil, fmt.Errorf("unknown question type %q; expected single, multiple, numeric, short_answer, or ordering", t)
		}
		want[t] = true
	}
	if len(want) == 0 {
		return nil, fmt.Errorf("select at least one question type")
	}
	out := make([]string, 0, len(want))
	for _, k := range AllTypes {
		if want[k] {
			out = append(out, k)
		}
	}
	return out, nil
}

// EffectiveTypes returns allowed, or every type when allowed is empty (legacy rooms).
func EffectiveTypes(allowed []string) []string {
	if len(allowed) == 0 {
		return append([]string(nil), AllTypes...)
	}
	return allowed
}

// TypeAllowed reports whether t may be served in a room with the given allow-list
// (empty means all types).
func TypeAllowed(allowed []string, t string) bool {
	if len(allowed) == 0 {
		return true
	}
	for _, a := range allowed {
		if a == t {
			return true
		}
	}
	return false
}

// Level describes one step of the 1-5 difficulty scale.
type Level struct {
	Name string
	Rule string // what a question at this level asks of a learner who knows the topic
}

var levels = [5]Level{
	{"warm-up", "recall one fact, definition or rule, answered within seconds. No calculation beyond mental arithmetic, no trick."},
	{"basic", "apply one idea or formula directly to the given data, or run one standard procedure on a small example. No trick."},
	{"exam", "a real exam problem: the learner first has to work out which method applies, or join two ideas from different parts of the topic, and then carry it through. One formula applied to given numbers is too easy, and so is tracing a given procedure. No trick is needed once the method is found."},
	{"interview", "the obvious first approach fails or gives a tempting wrong answer, and one real insight is needed."},
	{"expert", "two or more insights that depend on each other, so finding the first still leaves the learner stuck. Most strong candidates should not finish it, yet it has one provable answer and can be worked out by hand."},
}

// InterviewRule tells a brain what a question for spoken interview practice may ask.
const InterviewRule = "practice for a spoken job interview: the learner answers in their head, with no paper, in one to two minutes. Ask how something works, why, what it is confused with, what breaks or which option to choose. Nothing that needs written working."

var interviewLevels = [5]string{
	"a phone-screen fact: what something is or what it is for.",
	"explain the standard idea: what happens, in what order, and why.",
	"compare or choose: say which of two real options fits a situation, or which property separates two things people mix up.",
	"the follow-up: the memorised textbook answer is not enough or is wrong here, and only someone who knows the mechanism gets it.",
	"a senior follow-up: two mechanisms or trade-offs interact, and knowing only one of them leads to a convincing wrong answer. Still answerable by thinking, without written working.",
}

// LevelRule says what a question of level n asks for, in an interview room or any other.
func LevelRule(n int, interview bool) string {
	if interview {
		return interviewLevels[min(max(n, 1), len(interviewLevels))-1]
	}
	return LevelOf(n).Rule
}

// LevelOf returns the description of a 1-5 level; other values are pinned into the range.
func LevelOf(n int) Level { return levels[min(max(n, 1), len(levels))-1] }

// FixedLevel returns the level of a "1" to "5" setting, or 0 for any other setting.
func FixedLevel(setting string) int {
	if len(setting) == 1 && setting[0] >= '1' && setting[0] <= '5' {
		return int(setting[0] - '0')
	}
	return 0
}

// ValidDifficultySetting reports whether d is a level from 1 to 5, adaptive, easy, medium or hard.
func ValidDifficultySetting(d string) bool {
	switch d {
	case DifficultyAdaptive, DifficultyEasy, DifficultyMedium, DifficultyHard:
		return true
	}
	return FixedLevel(d) > 0
}

// ValidTimerSetting reports whether n is one of TimerChoices.
func ValidTimerSetting(n int) bool {
	for _, c := range TimerChoices {
		if c == n {
			return true
		}
	}
	return false
}

// DifficultyBand maps a non-adaptive difficulty setting to its 1-5 question difficulty range.
// ok is false for adaptive (and unknown) settings, which leave the difficulty unconstrained.
func DifficultyBand(setting string) (lo, hi int, ok bool) {
	switch setting {
	case DifficultyEasy:
		return 1, 2, true
	case DifficultyMedium:
		return 3, 3, true
	case DifficultyHard:
		return 4, 5, true
	}
	n := FixedLevel(setting)
	return n, n, n > 0
}

// ClampDifficulty pins d into the setting's band; adaptive returns d unchanged.
func ClampDifficulty(setting string, d int) int {
	lo, hi, ok := DifficultyBand(setting)
	if !ok {
		return d
	}
	return min(max(d, lo), hi)
}

// DescribeSettings renders a one-line human/agent summary of a room's question settings.
func DescribeSettings(types []string, difficulty string, timerSec int) string {
	diff := difficulty
	if diff == "" {
		diff = DifficultyAdaptive
	} else if n := FixedLevel(diff); n > 0 {
		diff = fmt.Sprintf("level %d of 5 (%s)", n, LevelOf(n).Name)
	}
	timer := "AI decides (by complexity)"
	if timerSec > 0 {
		timer = fmt.Sprintf("%ds for every question", timerSec)
	}
	return fmt.Sprintf("allowed types: %s; difficulty: %s; time per question: %s",
		strings.Join(EffectiveTypes(types), ", "), diff, timer)
}
