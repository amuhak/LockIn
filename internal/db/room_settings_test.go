package db

import (
	"path/filepath"
	"reflect"
	"testing"
)

func TestRoomSetupAndQuestionSettingsRoundTrip(t *testing.T) {
	d := openTestDB(t)
	created, err := d.CreateRoom(&Room{
		ID: "setup-rt", Title: "Setup", Setup: true,
		QuestionTypes: []string{"single", "numeric"}, Difficulty: "hard", TimerSec: 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.GetRoom(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Setup || got.Difficulty != "hard" || got.TimerSec != 60 || !reflect.DeepEqual(got.QuestionTypes, []string{"single", "numeric"}) {
		t.Fatalf("create round-trip mismatch: %+v", got)
	}

	types := []string{"ordering"}
	diff := "easy"
	secs := 0
	yes := true
	upd, err := d.UpdateRoomQuestionSettings("setup-rt", &types, &diff, &secs, &yes)
	if err != nil {
		t.Fatal(err)
	}
	if upd.Difficulty != "easy" || upd.TimerSec != 0 || got.Interview || !upd.Interview || !reflect.DeepEqual(upd.QuestionTypes, types) || !upd.Setup {
		t.Fatalf("update mismatch: %+v", upd)
	}

	if err := d.SetRoomSetup("setup-rt", false); err != nil {
		t.Fatal(err)
	}
	after, _ := d.GetRoom("setup-rt")
	if after.Setup {
		t.Fatal("SetRoomSetup(false) did not clear the flag")
	}
	if err := d.SetRoomSetup("nope", false); err == nil {
		t.Fatal("SetRoomSetup on a missing room must fail")
	}

	// Defaults: a room created without settings is started, all types, adaptive, AI timer.
	plain, err := d.CreateRoom(&Room{ID: "plain", Title: "Plain"})
	if err != nil {
		t.Fatal(err)
	}
	if plain.Setup || plain.Difficulty != "adaptive" || plain.TimerSec != 0 || len(plain.QuestionTypes) != 0 {
		t.Fatalf("unexpected defaults: %+v", plain)
	}
}

// A database created before the setup/settings columns existed must open, keep its rooms
// started, and gain the defaults.
func TestOpenMigratesRoomsWithoutSetupColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateRoom(&Room{ID: "legacy", Title: "Legacy", BrainMode: "agent"}); err != nil {
		t.Fatal(err)
	}
	for _, col := range []string{"setup_pending", "question_types", "difficulty", "timer_sec"} {
		if _, err := d.SQL().Exec(`ALTER TABLE rooms DROP COLUMN ` + col); err != nil {
			t.Fatalf("simulate old schema (drop %s): %v", col, err)
		}
	}
	// A database from before schema versioning has user_version 0.
	if _, err := d.SQL().Exec(`PRAGMA user_version = 0`); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	d2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen old DB: %v", err)
	}
	defer d2.Close()
	r, err := d2.GetRoom("legacy")
	if err != nil {
		t.Fatal(err)
	}
	if r.Setup || r.Difficulty != "adaptive" || r.TimerSec != 0 || len(r.QuestionTypes) != 0 {
		t.Fatalf("legacy room must be started with defaults, got %+v", r)
	}
	// Migration is idempotent.
	if err := d2.Close(); err != nil {
		t.Fatal(err)
	}
	d3, err := Open(path)
	if err != nil {
		t.Fatalf("second reopen: %v", err)
	}
	_ = d3.Close()
}
