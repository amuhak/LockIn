package question

import (
	"fmt"
	"strings"
)

// AllTypes lists every supported question type in canonical order.
var AllTypes = []string{"single", "multiple", "numeric", "short_answer", "ordering"}

// Difficulty settings a host can pick for a room. "adaptive" follows per-player mastery.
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

// ValidDifficultySetting reports whether d is easy, medium, hard, or adaptive.
func ValidDifficultySetting(d string) bool {
	switch d {
	case DifficultyAdaptive, DifficultyEasy, DifficultyMedium, DifficultyHard:
		return true
	}
	return false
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
	return 0, 0, false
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
	}
	timer := "AI decides (30-120s by complexity)"
	if timerSec > 0 {
		timer = fmt.Sprintf("%ds for every question", timerSec)
	}
	return fmt.Sprintf("allowed types: %s; difficulty: %s; time per question: %s",
		strings.Join(EffectiveTypes(types), ", "), diff, timer)
}
