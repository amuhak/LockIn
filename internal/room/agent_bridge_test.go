package room

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/db"
)

func TestWaitDoesNotDequeueSourceForCanceledCaller(t *testing.T) {
	_, hub := openTestHub(t, Config{})
	hub.NotifySourceAdded(db.SourceRow{ID: "src_a", RoomID: "default", Filename: "a.pdf", Enabled: true, Approved: true})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := hub.Wait(ctx, 100*time.Millisecond); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for a gone caller, got %v", err)
	}

	res, err := hub.Wait(context.Background(), 100*time.Millisecond)
	if err != nil || res.Event != "source_added" || res.SourceAdded.SourceID != "src_a" {
		t.Fatalf("source_added lost after canceled wait: %+v (err=%v)", res, err)
	}
}

func TestRequeueUndeliveredSourceAdded(t *testing.T) {
	_, hub := openTestHub(t, Config{})
	hub.NotifySourceAdded(db.SourceRow{ID: "src_a", RoomID: "default", Filename: "a.pdf", Enabled: true, Approved: true})
	hub.NotifySourceAdded(db.SourceRow{ID: "src_b", RoomID: "default", Filename: "b.pdf", Enabled: true, Approved: true})
	ctx := context.Background()

	first, err := hub.Wait(ctx, 100*time.Millisecond)
	if err != nil || first.SourceAdded == nil || first.SourceAdded.SourceID != "src_a" {
		t.Fatalf("expected src_a, got %+v (err=%v)", first, err)
	}
	hub.RequeueUndelivered(first)
	hub.RequeueUndelivered(first) // idempotent

	for _, want := range []string{"src_a", "src_b"} {
		res, err := hub.Wait(ctx, 100*time.Millisecond)
		if err != nil || res.SourceAdded == nil || res.SourceAdded.SourceID != want {
			t.Fatalf("expected source_added %s, got %+v (err=%v)", want, res, err)
		}
	}
	if res, _ := hub.Wait(ctx, 50*time.Millisecond); res.Event == "source_added" {
		t.Fatalf("requeue duplicated a source: %+v", res.SourceAdded)
	}
}

func TestAgentStateListsApprovedSources(t *testing.T) {
	database, hub := openTestHub(t, Config{})
	for _, src := range []*db.SourceRow{
		{ID: "src_ok", RoomID: "default", Filename: "notes.pdf", Tag: "notes", SHA256: "h1", StoragePath: "x1", Enabled: true, Approved: true, CreatedAt: 1},
		{ID: "src_pending", RoomID: "default", Filename: "pending.pdf", SHA256: "h2", StoragePath: "x2", Enabled: true, Approved: false, CreatedAt: 2},
		{ID: "src_disabled", RoomID: "default", Filename: "off.pdf", SHA256: "h3", StoragePath: "x3", Enabled: false, Approved: true, CreatedAt: 3},
	} {
		if err := database.CreateSourceWithChunks(src, nil); err != nil {
			t.Fatalf("CreateSourceWithChunks(%s): %v", src.ID, err)
		}
	}

	st := hub.GetAgentState()
	if len(st.Sources) != 1 {
		t.Fatalf("expected only the approved+enabled source in approved_sources, got %+v", st.Sources)
	}
	got := st.Sources[0]
	if got.ID != "src_ok" || got.DownloadTextURL != "/api/r/default/sources/src_ok?format=text" || got.DownloadRawURL != "/api/r/default/sources/src_ok" {
		t.Fatalf("unexpected approved source brief: %+v", got)
	}
}
