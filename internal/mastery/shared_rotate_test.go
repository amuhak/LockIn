package mastery

import (
	"reflect"
	"testing"

	"github.com/amuhak/lockin/internal/db"
)

func row(u, skill string, m float64, attempts int) db.MasteryRow {
	return db.MasteryRow{UserID: u, RoomID: "r", SkillKey: skill, Mastery: m, Difficulty: 3, Attempts: attempts}
}

var sharedSkills = []db.RoomSkillRow{
	{RoomID: "r", SkillKey: "det", DisplayName: "Determinants"},
	{RoomID: "r", SkillKey: "eig", DisplayName: "Eigenvalues"},
	{RoomID: "r", SkillKey: "lin", DisplayName: "Linear maps"},
}

func TestSharedThenRotatePicksSharedWeakSpot(t *testing.T) {
	rows := []db.MasteryRow{
		// eig: both weak and attempted (avg 0.30). det: both weak (avg 0.40) -> eig wins.
		row("a", "eig", 0.25, 4), row("b", "eig", 0.35, 2),
		row("a", "det", 0.40, 3), row("b", "det", 0.40, 3),
		// lin: only a is weak.
		row("a", "lin", 0.10, 5), row("b", "lin", 0.90, 5),
	}
	got := SelectTargetWith(PolicySharedThenRotate, []string{"a", "b"}, sharedSkills, rows, 0, Options{})
	if got.SkillKey != "eig" || got.Reason != "shared weak spot" {
		t.Fatalf("got %+v, want shared weak spot on eig", got)
	}
	if !reflect.DeepEqual(got.TargetUserIDs, []string{"a", "b"}) || got.TargetUserID != "" {
		t.Fatalf("TargetUserIDs = %v / %q", got.TargetUserIDs, got.TargetUserID)
	}
}

func TestSharedThenRotateNeedsAttemptsAndThreshold(t *testing.T) {
	// b never attempted eig (default mastery 0.30 but attempts 0) and a/b sit at exactly 0.5 on det:
	// neither counts as shared, so it rotates.
	rows := []db.MasteryRow{
		row("a", "eig", 0.20, 3),
		row("a", "det", 0.50, 3), row("b", "det", 0.50, 3),
	}
	got := SelectTargetWith(PolicySharedThenRotate, []string{"a", "b"}, sharedSkills, rows, 0, Options{Names: map[string]string{"a": "Ann"}})
	if got.TargetUserID != "a" || got.Reason != "drilling Ann" || len(got.TargetUserIDs) != 0 {
		t.Fatalf("got %+v, want drilling Ann", got)
	}
}

func TestSharedThenRotateRotationOrder(t *testing.T) {
	// No shared weak spot: a is weakest at lin, b at det, c at eig.
	rows := []db.MasteryRow{
		row("a", "lin", 0.10, 3), row("a", "det", 0.70, 3), row("a", "eig", 0.80, 3),
		row("b", "det", 0.15, 3), row("b", "lin", 0.60, 3), row("b", "eig", 0.90, 3),
		row("c", "eig", 0.20, 3), row("c", "det", 0.75, 3), row("c", "lin", 0.95, 3),
	}
	names := Options{Names: map[string]string{"a": "Ann", "b": "Bo", "c": "Cy"}}
	wantSkill := []string{"lin", "det", "eig", "lin", "det"}
	wantUser := []string{"a", "b", "c", "a", "b"}
	for turn := 0; turn < 5; turn++ {
		got := SelectTargetWith(PolicySharedThenRotate, []string{"c", "a", "b"}, sharedSkills, rows, turn, names)
		if got.SkillKey != wantSkill[turn] || got.TargetUserID != wantUser[turn] {
			t.Fatalf("turn %d: got %+v, want %s for %s", turn, got, wantSkill[turn], wantUser[turn])
		}
	}
}

func TestSharedThenRotatePrefersSkillWithActiveMisconception(t *testing.T) {
	rows := []db.MasteryRow{
		row("a", "lin", 0.10, 3), row("a", "det", 0.55, 3), row("a", "eig", 0.70, 3),
		row("b", "lin", 0.90, 3), row("b", "det", 0.90, 3), row("b", "eig", 0.90, 3),
	}
	// Without notes a's weakest skill is lin.
	got := SelectTargetWith(PolicySharedThenRotate, []string{"a", "b"}, sharedSkills, rows, 0, Options{})
	if got.SkillKey != "lin" {
		t.Fatalf("no notes: got %+v", got)
	}
	// An active misconception on det outranks the weaker lin; the weakest of two noted skills wins.
	opts := Options{ActiveNotes: map[string]map[string]int{"a": {"det": 1, "eig": 2}}}
	got = SelectTargetWith(PolicySharedThenRotate, []string{"a", "b"}, sharedSkills, rows, 0, opts)
	if got.SkillKey != "det" || got.TargetUserID != "a" {
		t.Fatalf("with notes: got %+v, want det for a", got)
	}
	// A noted skill the learner has nearly mastered does not jump the queue.
	rows[1] = row("a", "det", 0.95, 9)
	got = SelectTargetWith(PolicySharedThenRotate, []string{"a", "b"}, sharedSkills, rows, 0, opts)
	if got.SkillKey != "eig" {
		t.Fatalf("mastered noted skill: got %+v, want eig (the other noted skill)", got)
	}
}

func TestSharedThenRotateSolo(t *testing.T) {
	rows := []db.MasteryRow{row("a", "eig", 0.10, 4), row("a", "det", 0.60, 4), row("a", "lin", 0.40, 1)}
	for turn := 0; turn < 3; turn++ {
		got := SelectTargetWith(PolicySharedThenRotate, []string{"a"}, sharedSkills, rows, turn, Options{Names: map[string]string{"a": "Ann"}})
		if got.SkillKey != "eig" || got.TargetUserID != "a" || got.Reason != "drilling Ann" || len(got.TargetUserIDs) != 0 {
			t.Fatalf("solo turn %d: %+v", turn, got)
		}
	}
	// SelectTarget (no options) routes the new policy too.
	if got := SelectTarget(PolicySharedThenRotate, []string{"a"}, sharedSkills, rows, 0); got.SkillKey != "eig" {
		t.Fatalf("SelectTarget wrapper: %+v", got)
	}
}

func TestSharedThenRotateIdleUsersIgnored(t *testing.T) {
	// c is weak everywhere but idle (not in the active list): a and b share no weak spot.
	rows := []db.MasteryRow{row("a", "eig", 0.2, 3), row("b", "eig", 0.9, 3), row("c", "eig", 0.1, 3)}
	got := SelectTargetWith(PolicySharedThenRotate, []string{"a", "b"}, sharedSkills, rows, 1, Options{})
	if got.TargetUserID != "b" || got.Reason == "shared weak spot" {
		t.Fatalf("got %+v", got)
	}
}
