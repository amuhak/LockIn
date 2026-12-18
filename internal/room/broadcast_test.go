package room

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/question"
)

// collectMsgs drains c.Events() in the background and returns a stop func yielding every
// received message.
func collectMsgs(c *SSEClient) (stop func() []SSEMessage) {
	var (
		mu   sync.Mutex
		got  []SSEMessage
		quit = make(chan struct{})
		done = make(chan struct{})
	)
	go func() {
		defer close(done)
		for {
			select {
			case m := <-c.Events():
				mu.Lock()
				got = append(got, m)
				mu.Unlock()
			case <-quit:
				return
			}
		}
	}()
	return func() []SSEMessage {
		close(quit)
		<-done
		mu.Lock()
		defer mu.Unlock()
		return got
	}
}

func decodeState(t *testing.T, m SSEMessage) PublicRoomState {
	t.Helper()
	if m.Event != "state" {
		t.Fatalf("expected state event, got %q", m.Event)
	}
	var st PublicRoomState
	if err := json.Unmarshal(m.Data, &st); err != nil {
		t.Fatalf("state payload is not valid JSON: %v", err)
	}
	return st
}

// Issue #33: a burst of state changes must produce a bounded number of broadcasts, and the
// final one must reflect every change.
func TestBroadcastCoalescesBurst(t *testing.T) {
	_, hub := openTestHub(t, Config{BroadcastInterval: 100 * time.Millisecond})
	host, _ := hub.Join("Host")
	c, _ := hub.SubscribeSSE(host.ID)
	stop := collectMsgs(c)

	const joins = 60
	start := time.Now()
	for i := 0; i < joins; i++ {
		if _, err := hub.Join(fmt.Sprintf("P%02d", i)); err != nil {
			t.Fatalf("Join: %v", err)
		}
	}
	burst := time.Since(start)
	time.Sleep(350 * time.Millisecond)
	msgs := stop()

	// Without coalescing this would be ~joins+1 messages.
	max := int(burst/(100*time.Millisecond)) + 3
	if len(msgs) == 0 || len(msgs) > max {
		t.Fatalf("got %d state broadcasts for %d changes in %v (want 1..%d)", len(msgs), joins, burst, max)
	}
	last := decodeState(t, msgs[len(msgs)-1])
	if len(last.Players) != joins+1 {
		t.Fatalf("final broadcast has %d players, want %d", len(last.Players), joins+1)
	}
}

// Idle room: the first change after a quiet period is not delayed by the interval.
func TestBroadcastLeadingEdgeIsPrompt(t *testing.T) {
	_, hub := openTestHub(t, Config{BroadcastInterval: 400 * time.Millisecond})
	host, _ := hub.Join("Host")
	c, _ := hub.SubscribeSSE(host.ID)
	time.Sleep(20 * time.Millisecond)
	drain(c)
	time.Sleep(450 * time.Millisecond) // let the throttle window lapse

	if _, err := hub.Join("Late"); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-c.Events():
		if len(decodeState(t, m).Players) != 2 {
			t.Fatalf("unexpected players in leading-edge broadcast")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("first change after idle was not broadcast promptly")
	}
}

func drain(c *SSEClient) {
	for {
		select {
		case <-c.Events():
		case <-time.After(30 * time.Millisecond):
			return
		}
	}
}

// BroadcastInterval < 0 keeps the legacy immediate behaviour.
func TestBroadcastImmediateMode(t *testing.T) {
	_, hub := openTestHub(t, Config{BroadcastInterval: -1})
	host, _ := hub.Join("Host")
	c, _ := hub.SubscribeSSE(host.ID)
	if _, err := hub.Join("Ann"); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-c.Events():
		if len(decodeState(t, m).Players) != 2 {
			t.Fatal("wrong snapshot")
		}
	case <-time.After(time.Second):
		t.Fatal("no immediate broadcast")
	}
}

// Latest wins: a client that is not reading only ever holds the newest state.
func TestSSEClientStateLatestWins(t *testing.T) {
	c := newSSEClient("u")
	defer c.close()
	for i := 0; i < 1000; i++ {
		c.push(SSEMessage{Event: "state", Data: []byte(fmt.Sprintf(`{"n":%d}`, i))})
	}
	select {
	case m := <-c.Events():
		if string(m.Data) != `{"n":999}` {
			t.Fatalf("got stale state %s", m.Data)
		}
	case <-time.After(time.Second):
		t.Fatal("no state delivered")
	}
	select {
	case m := <-c.Events():
		t.Fatalf("unexpected extra message %s", m.Data)
	case <-time.After(50 * time.Millisecond):
	}
}

// Non-state events are never displaced by a flood of state snapshots, and stay in order.
func TestSSEClientEventsSurviveStateFlood(t *testing.T) {
	c := newSSEClient("u")
	defer c.close()
	for i := 0; i < 10; i++ {
		c.push(SSEMessage{Event: "clarify", Data: []byte(fmt.Sprintf("c%d", i))})
		for j := 0; j < 100; j++ {
			c.push(SSEMessage{Event: "state", Data: []byte(fmt.Sprintf(`{"n":%d}`, i*100+j))})
		}
	}
	var events []string
	var states []string
	deadline := time.After(time.Second)
	for len(events) < 10 {
		select {
		case m := <-c.Events():
			if m.Event == "state" {
				states = append(states, string(m.Data))
			} else {
				events = append(events, string(m.Data))
			}
		case <-deadline:
			t.Fatalf("only %d/10 events delivered: %v", len(events), events)
		}
	}
	for i, e := range events {
		if e != fmt.Sprintf("c%d", i) {
			t.Fatalf("events out of order: %v", events)
		}
	}
	// Whatever states were seen, the final one delivered must be the newest.
	select {
	case m := <-c.Events():
		states = append(states, string(m.Data))
	case <-time.After(50 * time.Millisecond):
	}
	if len(states) != 1 || states[0] != `{"n":999}` {
		t.Fatalf("expected exactly the newest state, got %v", states)
	}
}

// A slow reader that is blocked mid-delivery still ends up with the newest state.
func TestSSEClientBlockedReaderGetsNewest(t *testing.T) {
	c := newSSEClient("u")
	defer c.close()
	c.push(SSEMessage{Event: "state", Data: []byte("old")})
	time.Sleep(30 * time.Millisecond) // pump is now blocked offering "old"
	c.push(SSEMessage{Event: "state", Data: []byte("new")})
	time.Sleep(30 * time.Millisecond)
	m := <-c.Events()
	if string(m.Data) != "new" {
		t.Fatalf("got %q, want newest", m.Data)
	}
}

// latestState returns the newest state message waiting on c.
func latestState(t *testing.T, c *SSEClient) SSEMessage {
	t.Helper()
	var last SSEMessage
	for {
		select {
		case m := <-c.Events():
			last = m
		case <-time.After(150 * time.Millisecond):
			if last.Event == "" {
				t.Fatal("no state broadcast received")
			}
			return last
		}
	}
}

func asMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	return m
}

// The spliced shared+personal payload must equal a directly marshaled personalized state,
// and must keep the anti-cheat split (other players' picks hidden while ACTIVE).
func TestBroadcastPayloadMatchesPersonalizedSnapshot(t *testing.T) {
	_, hub := openTestHub(t, Config{BroadcastInterval: 20 * time.Millisecond, TickInterval: time.Hour})
	a, _ := hub.Join("Ann")
	b, _ := hub.Join("Bob")
	ca, _ := hub.SubscribeSSE(a.ID)
	cb, _ := hub.SubscribeSSE(b.ID)
	cs, _ := hub.SubscribeSSE("") // spectator

	if _, err := hub.PushQuestion(sampleMCQ("Q", "skill_a", "Which property always holds here?")); err != nil {
		t.Fatal(err)
	}
	qid := hub.Snapshot(a.ID).Question.(question.PublicQuestionDTO).ID
	if err := hub.SaveDraft(a.ID, AnswerInput{QuestionID: qid, Choice: "B"}); err != nil {
		t.Fatal(err)
	}
	// SaveDraft is deliberately silent (no broadcast), so trigger one: another subscriber
	// joining marks the state dirty. Otherwise the draft only shows if PushQuestion's
	// trailing flush happens to run after SaveDraft (flaky under -race on CI).
	extra, _ := hub.SubscribeSSE("")
	defer hub.UnsubscribeSSE(extra)

	check := func(phase string) map[string][]byte {
		raws := map[string][]byte{}
		for _, tc := range []struct {
			name string
			c    *SSEClient
			uid  string
		}{{"ann", ca, a.ID}, {"bob", cb, b.ID}, {"spectator", cs, ""}} {
			// The newest state must eventually equal the personalized snapshot (and stay that
			// way); a stale state stuck in the latest-wins slot fails after the deadline.
			want, _ := json.Marshal(hub.Snapshot(tc.uid))
			var got SSEMessage
			deadline := time.After(2 * time.Second)
		wait:
			for {
				select {
				case got = <-tc.c.Events():
				case <-time.After(150 * time.Millisecond):
					if got.Event != "" && reflect.DeepEqual(asMap(t, got.Data), asMap(t, want)) {
						break wait
					}
				case <-deadline:
					t.Fatalf("%s/%s: broadcast differs from personalized snapshot\n got: %s\nwant: %s", phase, tc.name, got.Data, want)
				}
			}
			raws[tc.name] = got.Data
		}
		return raws
	}
	raws := check("active")

	// Active: only Ann sees her own draft; nobody sees the answer key.
	if asMap(t, raws["ann"])["my_submission"] == nil {
		t.Fatal("ann's own broadcast lacks my_submission")
	}
	if asMap(t, raws["bob"])["my_submission"] != nil || asMap(t, raws["spectator"])["my_submission"] != nil {
		t.Fatal("ann's submission leaked to another client")
	}
	for name, raw := range raws {
		if bytes.Contains(raw, []byte(`"correct"`)) {
			t.Fatalf("answer key leaked to %s while ACTIVE: %s", name, raw)
		}
	}

	for _, u := range []*UserView{a, b} {
		if err := hub.LockIn(u.ID, AnswerInput{QuestionID: qid, Choice: "A"}); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(60 * time.Millisecond)
	check("revealed")
}
