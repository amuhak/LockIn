package room

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/db"
)

// openSetupHub opens a hub for a room that is still in setup.
func openSetupHub(t *testing.T, mutate func(*db.Room)) (*db.DB, *Hub) {
	t.Helper()
	database, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	r := &db.Room{ID: "setup", Title: "Setup Room", BrainMode: "agent", AllowGuests: true, Setup: true}
	if mutate != nil {
		mutate(r)
	}
	if _, err := database.CreateRoom(r); err != nil {
		t.Fatal(err)
	}
	h, err := NewHub(database, Config{RoomID: "setup", TickInterval: 40 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		h.Close()
		_ = database.Close()
	})
	return database, h
}

func TestSetupBlocksGenerationWaitAndServing(t *testing.T) {
	database, hub := openSetupHub(t, nil)
	u, _ := database.CreateAccountUser("host1", "Host", "hash")
	if _, err := hub.AddMemberAbsent(u, "host"); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.JoinAccount(u, "host"); err != nil {
		t.Fatal(err)
	}

	snap := hub.Snapshot(u.ID)
	if !snap.Setup || snap.Question != nil || snap.State != StateWaitingForQ {
		t.Fatalf("setup snapshot: setup=%v q=%v state=%s", snap.Setup, snap.Question, snap.State)
	}

	// Neither the external agent nor the built-in engine is handed need_question.
	for name, wait := range map[string]func() (*WaitResult, error){
		"agent": func() (*WaitResult, error) { return hub.Wait(context.Background(), 150*time.Millisecond) },
		"engine": func() (*WaitResult, error) {
			return hub.WaitForEngineWork(context.Background(), 150*time.Millisecond, true)
		},
	} {
		res, err := wait()
		if err != nil || res.Event != "noop" {
			t.Fatalf("%s wait in setup: res=%+v err=%v, want noop", name, res, err)
		}
	}
	hub.AddDirective(u.ID, "focus on TCP", nil)
	time.Sleep(20 * time.Millisecond)
	if res, _ := hub.Wait(context.Background(), 100*time.Millisecond); res.Event != "noop" {
		t.Fatalf("directives_changed leaked during setup: %+v", res)
	}

	// Pushes are refused (not queued): nothing is buffered or served.
	_, err := hub.PushQuestion(sampleMCQ("Early", "tcp", "Which property holds under steady state conditions in this model?"))
	if !errors.Is(err, ErrRoomInSetup) || !errors.Is(err, ErrInvalidState) {
		t.Fatalf("push in setup: want ErrRoomInSetup, got %v", err)
	}
	if st := hub.GetAgentState(); !st.Setup || st.BufferCount != 0 || st.Question != nil {
		t.Fatalf("agent state in setup: %+v", st)
	}
	if err := hub.EnqueueSpacedReplayFallback(); !errors.Is(err, ErrRoomInSetup) {
		t.Fatalf("replay fallback in setup: %v", err)
	}
}

func TestStartBeginsRoomAndIsIdempotent(t *testing.T) {
	database, hub := openSetupHub(t, nil)
	u, _ := database.CreateAccountUser("host2", "Host", "hash")
	_, _ = hub.JoinAccount(u, "host")

	got := make(chan *WaitResult, 1)
	go func() {
		res, _ := hub.Wait(context.Background(), 5*time.Second)
		got <- res
	}()
	time.Sleep(50 * time.Millisecond)
	if err := hub.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-got:
		if res.Event != "need_question" {
			t.Fatalf("after START want need_question, got %+v", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocked /wait was not woken by START")
	}
	if hub.IsSetup() {
		t.Fatal("still in setup after START")
	}
	if r, _ := database.GetRoom("setup"); r.Setup {
		t.Fatal("START not persisted")
	}
	if err := hub.Start(); err != nil {
		t.Fatalf("second START must be a no-op, got %v", err)
	}
	res, err := hub.PushQuestion(sampleMCQ("Live", "tcp", "Which property holds under steady state conditions in this model?"))
	if err != nil || res.Status != "active" {
		t.Fatalf("push after START: %+v err=%v", res, err)
	}
	if snap := hub.Snapshot(u.ID); snap.Setup || snap.Question == nil {
		t.Fatalf("question not served after START: %+v", snap)
	}
}

func TestImportPackInSetupBuffersUntilStart(t *testing.T) {
	database, hub := openSetupHub(t, nil)
	u, _ := database.CreateAccountUser("host3", "Host", "hash")
	_, _ = hub.JoinAccount(u, "host")
	n, errs, err := hub.ImportPack([]json.RawMessage{sampleMCQ("Packed", "tcp", "Which property holds under steady state conditions in this model?")})
	if err != nil || n != 1 || len(errs) != 0 {
		t.Fatalf("import: n=%d errs=%v err=%v", n, errs, err)
	}
	if snap := hub.Snapshot(u.ID); snap.Question != nil || snap.BufferCount != 1 {
		t.Fatalf("pack must stay buffered during setup: q=%v buf=%d", snap.Question, snap.BufferCount)
	}
	if err := hub.Start(); err != nil {
		t.Fatal(err)
	}
	if snap := hub.Snapshot(u.ID); snap.Question == nil {
		t.Fatal("buffered question not served at START")
	}
}

func TestDisallowedTypeAndTimerOverride(t *testing.T) {
	database, hub := openSetupHub(t, func(r *db.Room) {
		r.Setup = false
		r.QuestionTypes = []string{"single", "numeric"}
		r.TimerSec = 30
		r.Difficulty = "hard"
	})
	u, _ := database.CreateAccountUser("host4", "Host", "hash")
	_, _ = hub.JoinAccount(u, "host")

	short := []byte(`{"title":"Explain TCP","skill":"tcp","difficulty":4,"type":"short_answer","timer_sec":90,"prompt":"Explain slow start in two sentences.","rubric":["doubles per RTT"],"sample_answer":"cwnd doubles each RTT.","grading_mode":"ai","explanation":"Exponential growth."}`)
	_, err := hub.PushQuestion(short)
	var rej *ValidationRejectedError
	if !errors.As(err, &rej) || len(rej.Errors) != 1 || rej.Errors[0].Code != "type_not_allowed" || rej.Errors[0].Field != "type" {
		t.Fatalf("disallowed type: want type_not_allowed rejection, got %v", err)
	}
	if want := "single, numeric"; !strings.Contains(rej.Error(), want) {
		t.Fatalf("error should list allowed types %q: %s", want, rej.Error())
	}
	// Case and whitespace variants normalize to the same type and are rejected too.
	for _, variant := range []string{`"Short_Answer"`, `" short_answer "`, `"SHORT_ANSWER"`} {
		_, err := hub.PushQuestion([]byte(strings.Replace(string(short), `"short_answer"`, variant, 1)))
		if !errors.As(err, &rej) || rej.Errors[0].Code != "type_not_allowed" {
			t.Fatalf("type %s: want type_not_allowed, got %v", variant, err)
		}
	}

	// Allowed type is accepted and its timer is forced to the room setting.
	if _, err := hub.PushQuestion(sampleMCQ("Timer", "tcp", "Which property holds under steady state conditions in this model?")); err != nil {
		t.Fatal(err)
	}
	snap := hub.Snapshot(u.ID)
	if snap.TimerRemaining == nil || *snap.TimerRemaining != 30 {
		t.Fatalf("timer override: got %v, want 30", snap.TimerRemaining)
	}

	// Settings ride on /wait need_question; suggested difficulty is clamped into the hard band.
	res, err := hub.Wait(context.Background(), 200*time.Millisecond)
	if err != nil || res.Event != "need_question" || res.QuestionSettings == nil {
		t.Fatalf("wait: %+v err=%v", res, err)
	}
	if !slices.Equal(res.QuestionTypes, []string{"single", "numeric"}) || res.Difficulty != "hard" || res.TimerSec != 30 {
		t.Fatalf("wait settings: %+v", res.QuestionSettings)
	}
	if res.SuggestedDiff < 4 || res.SuggestedDiff > 5 {
		t.Fatalf("suggested difficulty %d outside hard band", res.SuggestedDiff)
	}
}

func TestSettingsApplyLiveAndPersistAcrossReload(t *testing.T) {
	database, hub := openSetupHub(t, func(r *db.Room) { r.Setup = false })
	mgr := NewManager(database, ManagerConfig{})
	mgr.RegisterExistingHub("setup", hub)

	types, diff, secs := []string{"ordering", "single"}, "medium", 90
	if _, err := mgr.UpdateQuestionSettings("setup", &types, &diff, &secs, nil); err != nil {
		t.Fatal(err)
	}
	snap := hub.Snapshot("")
	if !slices.Equal(snap.QuestionTypes, types) || snap.Difficulty != "medium" || snap.TimerSec != 90 {
		t.Fatalf("live snapshot: %+v", snap.QuestionSettings)
	}
	// Editable after START: the very next push is checked against the new list.
	if _, err := hub.PushQuestion(tcpNumericQuestion("Num", 60)); err == nil {
		t.Fatal("numeric must be rejected after it was switched off")
	}

	h2, err := NewHub(database, Config{RoomID: "setup"})
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	s2 := h2.Snapshot("")
	if !slices.Equal(s2.QuestionTypes, types) || s2.Difficulty != "medium" || s2.TimerSec != 90 {
		t.Fatalf("reloaded settings: %+v", s2.QuestionSettings)
	}
}
