package room

import (
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/db"
)

// Regression: ManagerConfig timing fields must reach every Hub's room.Config.
func TestManagerPassesRoomTimingConfig(t *testing.T) {
	database := openTestManagerDB(t)
	if _, err := database.CreateRoom(&db.Room{ID: "timing-room", Title: "Timing", BrainMode: "agent"}); err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}

	mgr := NewManager(database, ManagerConfig{
		ClarifyTimeout:    90 * time.Second,
		DisconnectGrace:   5 * time.Second,
		LongQuestionGrace: -1,
	})
	defer mgr.CloseAll()

	hub, err := mgr.GetOrLoad("timing-room")
	if err != nil {
		t.Fatalf("GetOrLoad: %v", err)
	}
	if hub.cfg.ClarifyTimeout != 90*time.Second {
		t.Fatalf("ClarifyTimeout = %v, want 90s", hub.cfg.ClarifyTimeout)
	}
	if hub.cfg.DisconnectGrace != 5*time.Second {
		t.Fatalf("DisconnectGrace = %v, want 5s", hub.cfg.DisconnectGrace)
	}
	if hub.cfg.LongQuestionGrace != 0 {
		t.Fatalf("LongQuestionGrace = %v, want 0 (<0 disables)", hub.cfg.LongQuestionGrace)
	}
}

// Zero ManagerConfig timing fields keep the built-in defaults.
func TestManagerTimingDefaults(t *testing.T) {
	database := openTestManagerDB(t)
	if _, err := database.CreateRoom(&db.Room{ID: "default-room", Title: "Default", BrainMode: "agent"}); err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	mgr := NewManager(database, ManagerConfig{})
	defer mgr.CloseAll()

	hub, err := mgr.GetOrLoad("default-room")
	if err != nil {
		t.Fatalf("GetOrLoad: %v", err)
	}
	if hub.cfg.ClarifyTimeout != 60*time.Second || hub.cfg.DisconnectGrace != 15*time.Second || hub.cfg.LongQuestionGrace != 60*time.Second {
		t.Fatalf("defaults = %v/%v/%v, want 60s/15s/60s", hub.cfg.ClarifyTimeout, hub.cfg.DisconnectGrace, hub.cfg.LongQuestionGrace)
	}
}
