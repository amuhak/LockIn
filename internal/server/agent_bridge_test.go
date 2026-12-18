package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/room"
)

// droppedConnWriter simulates a long-poll whose client went away: writes and flushes fail.
type droppedConnWriter struct{ h http.Header }

func (w *droppedConnWriter) Header() http.Header       { return w.h }
func (w *droppedConnWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }
func (w *droppedConnWriter) WriteHeader(int)           {}
func (w *droppedConnWriter) FlushError() error         { return errors.New("broken pipe") }

func TestAgentWaitRequeuesSourceAddedOnDroppedLongPoll(t *testing.T) {
	env := setupTestServer(t, false, room.Config{})
	env.hub.NotifySourceAdded(db.SourceRow{ID: "src_drop", RoomID: env.roomID, Filename: "a.pdf", Enabled: true, Approved: true})

	req := httptest.NewRequest(http.MethodGet, "/api/r/"+env.roomID+"/wait?timeout=1", nil)
	env.srv.handleAgentWait(&droppedConnWriter{h: http.Header{}}, req, env.roomID, env.hub)

	res, err := env.hub.Wait(context.Background(), 100*time.Millisecond)
	if err != nil || res.Event != "source_added" || res.SourceAdded == nil || res.SourceAdded.SourceID != "src_drop" {
		t.Fatalf("source_added lost after dropped long-poll: %+v (err=%v)", res, err)
	}
}
