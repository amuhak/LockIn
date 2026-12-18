package question

import (
	"slices"
	"testing"
)

func TestNormalizeTypes(t *testing.T) {
	got, err := NormalizeTypes([]string{"ordering", " single ", "ordering"})
	if err != nil || !slices.Equal(got, []string{"single", "ordering"}) {
		t.Fatalf("got %v, %v", got, err)
	}
	if _, err := NormalizeTypes(nil); err == nil {
		t.Error("empty list must be rejected")
	}
	if _, err := NormalizeTypes([]string{"essay"}); err == nil {
		t.Error("unknown type must be rejected")
	}
}

func TestSettingHelpers(t *testing.T) {
	if !TypeAllowed(nil, "numeric") || TypeAllowed([]string{"single"}, "numeric") {
		t.Error("TypeAllowed")
	}
	for _, n := range []int{0, 30, 60, 90, 120} {
		if !ValidTimerSetting(n) {
			t.Errorf("timer %d should be valid", n)
		}
	}
	if ValidTimerSetting(45) || ValidTimerSetting(-30) {
		t.Error("45/-30 must be invalid")
	}
	if ClampDifficulty("easy", 5) != 2 || ClampDifficulty("hard", 1) != 4 || ClampDifficulty("medium", 5) != 3 || ClampDifficulty("adaptive", 5) != 5 {
		t.Error("ClampDifficulty")
	}
	if ValidDifficultySetting("brutal") || !ValidDifficultySetting("adaptive") {
		t.Error("ValidDifficultySetting")
	}
}
