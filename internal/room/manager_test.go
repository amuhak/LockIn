package room

import (
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/db"
)

func openTestManagerDB(t *testing.T) *db.DB {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "manager_test.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		_ = database.Close()
	})
	return database
}

func TestManagerConcurrentGetOrLoad(t *testing.T) {
	database := openTestManagerDB(t)
	if _, err := database.CreateRoom(&db.Room{
		ID:        "room-alpha",
		Title:     "Alpha Systems",
		BrainMode: "agent",
	}); err != nil {
		t.Fatalf("CreateRoom in DB: %v", err)
	}

	var openCalls atomic.Int32
	var closeCalls atomic.Int32
	mgr := NewManager(database, ManagerConfig{
		GradingTimeout: 10 * time.Second,
		OnHubOpen: func(h *Hub) {
			openCalls.Add(1)
		},
		OnHubClose: func(roomID string) {
			closeCalls.Add(1)
		},
	})
	defer mgr.CloseAll()

	// Missing room returns ErrNotFound.
	if _, err := mgr.GetOrLoad("missing-room"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing room, got %v", err)
	}

	const workers = 24
	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make([]*Hub, workers)
	errs := make([]error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			h, err := mgr.GetOrLoad("room-alpha")
			results[idx] = h
			errs[idx] = err
		}(i)
	}
	close(start)
	wg.Wait()

	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d GetOrLoad failed: %v", i, errs[i])
		}
		if results[i] == nil || results[i] != results[0] {
			t.Fatalf("worker %d received distinct Hub pointer %p vs %p", i, results[i], results[0])
		}
	}

	if got := openCalls.Load(); got != 1 {
		t.Fatalf("expected OnHubOpen to be called exactly once, got %d", got)
	}
	if ids := mgr.ListRoomIDs(); !slices.Equal(ids, []string{"room-alpha"}) {
		t.Fatalf("unexpected ListRoomIDs: %v", ids)
	}

	mgr.CloseAll()
	if got := closeCalls.Load(); got != 1 {
		t.Fatalf("expected OnHubClose=1 after CloseAll, got %d", got)
	}
}

func TestManagerCreateUpdateRegisterAndDeleteRoom(t *testing.T) {
	database := openTestManagerDB(t)

	var opened []string
	var closed []string
	var mu sync.Mutex

	mgr := NewManager(database, ManagerConfig{
		OnHubOpen: func(h *Hub) {
			mu.Lock()
			opened = append(opened, h.RoomMetaSnapshot().ID)
			mu.Unlock()
		},
		OnHubClose: func(roomID string) {
			mu.Lock()
			closed = append(closed, roomID)
			mu.Unlock()
		},
	})
	defer mgr.CloseAll()

	h1, err := mgr.CreateRoom(&db.Room{
		ID:           "nets-101",
		Title:        "Networking 101",
		BrainMode:    "agent",
		TargetPolicy: "weakest_active",
		AllowGuests:  true,
	})
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}

	p1, err := h1.Join("Amulya")
	if err != nil {
		t.Fatal(err)
	}
	c1, _ := h1.SubscribeSSE(p1.ID)
	defer h1.UnsubscribeSSE(c1)

	// UpdateRoomSettings updates DB and applies live to loaded Hub.
	newTitle := "Networking 101 (Live)"
	newPolicy := "group_average"
	allowGuests := false
	updated, err := mgr.UpdateRoomSettings("nets-101", &newTitle, nil, &newPolicy, &allowGuests, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("UpdateRoomSettings: %v", err)
	}
	if updated.Title != newTitle || updated.TargetPolicy != newPolicy || updated.AllowGuests {
		t.Fatalf("unexpected updated DB room: %+v", updated)
	}

	snap := h1.Snapshot(p1.ID)
	if snap.Title != newTitle || snap.TargetPolicy != newPolicy || snap.AllowGuests {
		t.Fatalf("Hub snapshot did not reflect UpdateRoomSettings: %+v", snap)
	}

	// RegisterExistingHub attaches a pre-built Hub cleanly.
	if _, err := database.EnsureDefaultRoom("pre-built", "Prebuilt", "api", ""); err != nil {
		t.Fatal(err)
	}
	preHub, err := NewHub(database, Config{RoomID: "pre-built"})
	if err != nil {
		t.Fatal(err)
	}
	mgr.RegisterExistingHub("pre-built", preHub)

	if ids := mgr.ListRoomIDs(); !slices.Equal(ids, []string{"nets-101", "pre-built"}) {
		t.Fatalf("unexpected ListRoomIDs: %v", ids)
	}

	// DeleteRoom closes Hub, fires OnHubClose, removes from map, and deletes from DB.
	if err := mgr.DeleteRoom("nets-101"); err != nil {
		t.Fatalf("DeleteRoom: %v", err)
	}
	if ids := mgr.ListRoomIDs(); !slices.Equal(ids, []string{"pre-built"}) {
		t.Fatalf("expected only pre-built remaining after DeleteRoom, got %v", ids)
	}
	if _, err := mgr.GetOrLoad("nets-101"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after DeleteRoom, got %v", err)
	}
	if err := mgr.DeleteRoom("nets-101"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound deleting already-deleted room, got %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(opened, []string{"nets-101"}) {
		t.Fatalf("unexpected OnHubOpen sequence: %v", opened)
	}
	if !slices.Equal(closed, []string{"nets-101"}) {
		t.Fatalf("unexpected OnHubClose sequence: %v", closed)
	}
}
