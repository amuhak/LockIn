package vision

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/usage"
)

type recSink struct {
	mu   sync.Mutex
	recs []usage.Record
}

func (s *recSink) RecordUsage(r usage.Record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recs = append(s.recs, r)
}

func (s *recSink) all() []usage.Record {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]usage.Record(nil), s.recs...)
}

func TestVisionRecordsUsagePerResponseWithTag(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch n.Add(1) {
		case 1:
			http.Error(w, "busy", http.StatusServiceUnavailable) // retried
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"# Hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":900,"completion_tokens":40}}`))
		}
	}))
	defer srv.Close()
	c := NewConverter(Config{BaseURL: srv.URL, Model: "vl", RetryBase: time.Millisecond}, nil)
	sink := &recSink{}
	c.SetUsageSink(sink)

	ctx := usage.With(context.Background(), usage.Tag{RoomID: "room-1", UserID: "user-1", Purpose: usage.PurposeVision})
	if _, err := c.ConvertImage(ctx, "sha", "image/png", []byte("img-1")); err != nil {
		t.Fatal(err)
	}
	recs := sink.all()
	if len(recs) != 2 {
		t.Fatalf("got %d records, want 2 (the 503 and the success): %+v", len(recs), recs)
	}
	if recs[0].OK || recs[0].PromptTokens != 0 {
		t.Errorf("503 attempt = %+v, want ok=false with 0 tokens", recs[0])
	}
	got := recs[1]
	want := usage.Record{Tag: usage.Tag{RoomID: "room-1", UserID: "user-1", Purpose: "vision"}, Model: "vl", PromptTokens: 900, CompletionTokens: 40, OK: true}
	if got != want {
		t.Errorf("record = %+v, want %+v", got, want)
	}
}

func TestVisionMissingUsageRecordsZeroTokens(t *testing.T) {
	f := &fakeVision{} // its replies carry no usage object
	c := newConv(t, f, 1, 1, nil)
	sink := &recSink{}
	c.SetUsageSink(sink)
	if _, err := c.ConvertImage(context.Background(), "sha", "image/png", []byte("img-1")); err != nil {
		t.Fatal(err)
	}
	recs := sink.all()
	if len(recs) != 1 || !recs[0].OK || recs[0].PromptTokens != 0 || recs[0].CompletionTokens != 0 {
		t.Fatalf("records = %+v, want one ok row with 0 tokens", recs)
	}
	if recs[0].Purpose != usage.PurposeVision {
		t.Errorf("untagged call purpose = %q, want %q", recs[0].Purpose, usage.PurposeVision)
	}
}

type panicSink struct{}

func (panicSink) RecordUsage(usage.Record) { panic("sink exploded") }

func TestVisionSinkPanicDoesNotFailCall(t *testing.T) {
	f := &fakeVision{}
	c := newConv(t, f, 1, 1, nil)
	c.SetUsageSink(panicSink{})
	if _, err := c.ConvertImage(context.Background(), "sha", "image/png", []byte("img-1")); err != nil {
		t.Fatalf("a failing sink must not fail the conversion: %v", err)
	}
}
