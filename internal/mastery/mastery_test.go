package mastery

import (
	"math"
	"reflect"
	"testing"

	"github.com/amuhak/lockin/internal/db"
)

func strPtr(s string) *string { return &s }

func TestSelectTargetDefaultEmpty(t *testing.T) {
	got := SelectTarget("weakest_active", []string{"u1"}, nil, nil, 0)
	want := TargetRecommendation{
		SkillKey:   "general",
		Difficulty: 2,
		Reason:     "default",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SelectTarget(empty) = %+v, want %+v", got, want)
	}
}

func TestSelectTargetWeakestActive(t *testing.T) {
	skills := []db.RoomSkillRow{
		{RoomID: "r1", SkillKey: "dns", DisplayName: "DNS Resolution"},
		{RoomID: "r1", SkillKey: "tcp", DisplayName: "TCP Congestion"},
	}
	mastery := []db.MasteryRow{
		{UserID: "u1", RoomID: "r1", SkillKey: "dns", Mastery: 0.85, Difficulty: 4},
		{UserID: "u2", RoomID: "r1", SkillKey: "dns", Mastery: 0.90, Difficulty: 5},
		{UserID: "u1", RoomID: "r1", SkillKey: "tcp", Mastery: 0.80, Difficulty: 4},
		// u2 missing tcp -> defaults to Mastery=0.30, Difficulty=2
		// Inactive u3 has very low dns mastery, should be ignored when activeUserIDs is non-empty.
		{UserID: "u3", RoomID: "r1", SkillKey: "dns", Mastery: 0.05, Difficulty: 1},
		// Mastery-only skill "bgp" introduced by u1 at 0.70; u2 missing -> 0.30, diff=2
		{UserID: "u1", RoomID: "r1", SkillKey: "bgp", Mastery: 0.70, Difficulty: 3},
	}

	got := SelectTarget("", []string{"u1", "u2"}, skills, mastery, 0)
	// Both bgp and tcp have min mastery 0.30 (for u2).
	// bgp avg = (0.70+0.30)/2 = 0.50; tcp avg = (0.80+0.30)/2 = 0.55 -> bgp wins!
	if got.SkillKey != "bgp" || got.TargetUserID != "u2" || got.Difficulty != 2 || got.Reason != "weakest_active" {
		t.Fatalf("unexpected weakest_active recommendation: %+v", got)
	}
	if math.Abs(got.AvgMastery-0.50) > 1e-9 {
		t.Fatalf("AvgMastery = %v, want 0.50", got.AvgMastery)
	}

	// Now give u2 a strong bgp score and weak tcp score with out-of-range difficulty 9 (should clamp to 5) or 0 (clamp to 1).
	mastery = append(mastery,
		db.MasteryRow{UserID: "u2", RoomID: "r1", SkillKey: "bgp", Mastery: 0.80, Difficulty: 4},
		db.MasteryRow{UserID: "u2", RoomID: "r1", SkillKey: "tcp", Mastery: 0.22, Difficulty: 0},
	)
	got = SelectTarget("weakest_active", []string{"u1", "u2"}, skills, mastery, 0)
	if got.SkillKey != "tcp" || got.DisplayName != "TCP Congestion" || got.TargetUserID != "u2" || got.Difficulty != 1 {
		t.Fatalf("expected tcp targeting u2 at clamped difficulty 1, got %+v", got)
	}
}

func TestSelectTargetWeakestActiveEmptyActiveUsersFallback(t *testing.T) {
	skills := []db.RoomSkillRow{
		{RoomID: "r1", SkillKey: "tcp", DisplayName: "TCP"},
		{RoomID: "r1", SkillKey: "udp", DisplayName: "UDP"},
	}
	mastery := []db.MasteryRow{
		{UserID: "u1", RoomID: "r1", SkillKey: "tcp", Mastery: 0.90, Difficulty: 5},
		{UserID: "u1", RoomID: "r1", SkillKey: "udp", Mastery: 0.40, Difficulty: 1},
	}

	got := SelectTarget("weakest_active", nil, skills, mastery, 0)
	if got.SkillKey != "udp" || got.TargetUserID != "u1" || got.Difficulty != 1 {
		t.Fatalf("expected fallback to mastery rows (udp), got %+v", got)
	}

	// Empty active users AND empty mastery -> picks first sorted skill with default difficulty 2.
	gotNoMastery := SelectTarget("weakest_active", nil, skills, nil, 0)
	if gotNoMastery.SkillKey != "tcp" || gotNoMastery.Difficulty != 2 || gotNoMastery.AvgMastery != 0.30 {
		t.Fatalf("expected fallback to first sorted skill tcp, got %+v", gotNoMastery)
	}
}

func TestSelectTargetRotatingFocus(t *testing.T) {
	skills := []db.RoomSkillRow{
		{RoomID: "r1", SkillKey: "arp", DisplayName: "ARP"},
		{RoomID: "r1", SkillKey: "dns", DisplayName: "DNS"},
		{RoomID: "r1", SkillKey: "tcp", DisplayName: "TCP"},
	}
	mastery := []db.MasteryRow{
		{UserID: "alice", RoomID: "r1", SkillKey: "arp", Mastery: 0.70, Difficulty: 3},
		{UserID: "alice", RoomID: "r1", SkillKey: "dns", Mastery: 0.40, Difficulty: 2},
		{UserID: "alice", RoomID: "r1", SkillKey: "tcp", Mastery: 0.40, Difficulty: 4},
		{UserID: "bob", RoomID: "r1", SkillKey: "arp", Mastery: 0.20, Difficulty: 1},
		{UserID: "bob", RoomID: "r1", SkillKey: "dns", Mastery: 0.85, Difficulty: 4},
		{UserID: "bob", RoomID: "r1", SkillKey: "tcp", Mastery: 0.90, Difficulty: 5},
	}

	// Pass unsorted activeUserIDs: sorting puts ["alice", "bob"].
	// turnIndex 0 -> alice, whose lowest skills tie at 0.40 (dns vs tcp) -> dns wins by SkillKey.
	t0 := SelectTarget("rotating_focus", []string{"bob", "alice"}, skills, mastery, 0)
	if t0.TargetUserID != "alice" || t0.SkillKey != "dns" || t0.Difficulty != 2 || t0.Reason != "rotating_focus" {
		t.Fatalf("turn 0 = %+v", t0)
	}

	// turnIndex 1 -> bob, whose lowest skill is arp (0.20, diff 1).
	t1 := SelectTarget("rotating_focus", []string{"bob", "alice"}, skills, mastery, 1)
	if t1.TargetUserID != "bob" || t1.SkillKey != "arp" || t1.Difficulty != 1 || t1.Reason != "rotating_focus" {
		t.Fatalf("turn 1 = %+v", t1)
	}

	// turnIndex 2 -> wraps back to alice.
	t2 := SelectTarget("rotating_focus", []string{"bob", "alice"}, skills, mastery, 2)
	if t2.TargetUserID != "alice" || t2.SkillKey != "dns" {
		t.Fatalf("turn 2 = %+v", t2)
	}
}

func TestSelectTargetGroupAverage(t *testing.T) {
	skills := []db.RoomSkillRow{
		{RoomID: "r1", SkillKey: "dns", DisplayName: "DNS"},
		{RoomID: "r1", SkillKey: "tcp", DisplayName: "TCP"},
	}
	mastery := []db.MasteryRow{
		{UserID: "u1", RoomID: "r1", SkillKey: "dns", Mastery: 0.90, Difficulty: 5},
		{UserID: "u2", RoomID: "r1", SkillKey: "dns", Mastery: 0.70, Difficulty: 4},
		{UserID: "u1", RoomID: "r1", SkillKey: "tcp", Mastery: 0.80, Difficulty: 4},
		{UserID: "u2", RoomID: "r1", SkillKey: "tcp", Mastery: 0.20, Difficulty: 1},
	}

	got := SelectTarget("group_average", []string{"u1", "u2"}, skills, mastery, 0)
	// dns avg = 0.80; tcp avg = 0.50, rounded mean diff = round((4+1)/2) = 3
	if got.SkillKey != "tcp" || got.Difficulty != 3 || got.Reason != "group_average" {
		t.Fatalf("group_average = %+v", got)
	}
	if math.Abs(got.AvgMastery-0.50) > 1e-9 {
		t.Fatalf("AvgMastery = %v, want 0.50", got.AvgMastery)
	}
}

func TestRollupUserMastery(t *testing.T) {
	rows := []db.MasteryRow{
		{
			UserID: "u1", RoomID: "r1", SkillKey: "tcp",
			Mastery: 0.80, Difficulty: 4, Attempts: 3,
			LastMissNote: strPtr("old note"), UpdatedAt: 100,
		},
		{
			UserID: "u1", RoomID: "r2", SkillKey: "tcp",
			Mastery: 0.40, Difficulty: 2, Attempts: 1,
			LastMissNote: strPtr("recent miss"), UpdatedAt: 200,
		},
		{
			UserID: "u1", RoomID: "r1", SkillKey: "dns",
			Mastery: 0.25, Difficulty: 1, Attempts: 4,
			LastMissNote: strPtr("ttl vs glue"), UpdatedAt: 150,
		},
		{
			UserID: "u1", RoomID: "r3", SkillKey: "bgp",
			Mastery: 0.90, Difficulty: 5, Attempts: 0,
			UpdatedAt: 300,
		},
	}

	rollups := RollupUserMastery(rows)
	if len(rollups) != 3 {
		t.Fatalf("expected 3 skill rollups, got %d: %+v", len(rollups), rollups)
	}

	// Sorted ascending by Mastery: dns (0.25), tcp (0.70 weighted), bgp (0.90).
	if rollups[0].SkillKey != "dns" || math.Abs(rollups[0].Mastery-0.25) > 1e-9 || rollups[0].RoomsCount != 1 || rollups[0].Attempts != 4 {
		t.Fatalf("rollup[0] unexpected: %+v", rollups[0])
	}

	// tcp: (0.80*3 + 0.40*1)/4 = 0.70; diff: round((4*3 + 2*1)/4) = round(3.5) = 4; rooms=2; attempts=4
	if rollups[1].SkillKey != "tcp" ||
		math.Abs(rollups[1].Mastery-0.70) > 1e-9 ||
		rollups[1].Difficulty != 4 ||
		rollups[1].Attempts != 4 ||
		rollups[1].RoomsCount != 2 ||
		rollups[1].LastMissNote != "recent miss" {
		t.Fatalf("rollup[1] unexpected: %+v", rollups[1])
	}

	if rollups[2].SkillKey != "bgp" || math.Abs(rollups[2].Mastery-0.90) > 1e-9 || rollups[2].Difficulty != 5 {
		t.Fatalf("rollup[2] unexpected: %+v", rollups[2])
	}
}
