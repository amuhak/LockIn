package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/auth"
	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/room"
)

// TestRace_FullLifecycleStorm drives 12 concurrent player goroutines and 3 concurrent
// mock-agent goroutines across all HTTP, SSE, and long-poll endpoints for 1.5s.
func TestRace_FullLifecycleStorm(t *testing.T) {
	env := setupTestServer(t, false, room.Config{
		DirectiveFlushDelay: 5 * time.Millisecond,
		TickInterval:        5 * time.Millisecond,
		BrainOfflineAfter:   25 * time.Millisecond,
	})
	base := env.ts.URL
	roomBase := base + "/api/r/" + env.roomID

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()

	var (
		wg       sync.WaitGroup
		qSeq     atomic.Int64
		errCh    = make(chan error, 128)
		pushDone atomic.Int64
	)

	reportErr := func(err error) {
		if err == nil {
			return
		}
		select {
		case errCh <- err:
		default:
		}
	}

	// 12 concurrent player goroutines hitting the full player API & real SSE streams.
	for pIdx := 0; pIdx < 12; pIdx++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()

			jar, _ := cookiejar.New(nil)
			tr := &http.Transport{MaxIdleConnsPerHost: 4}
			client := &http.Client{Jar: jar, Timeout: 3 * time.Second, Transport: tr}
			defer tr.CloseIdleConnections()

			pairJar, _ := cookiejar.New(nil)
			pairTr := &http.Transport{MaxIdleConnsPerHost: 2}
			pairClient := &http.Client{Jar: pairJar, Timeout: 3 * time.Second, Transport: pairTr}
			defer pairTr.CloseIdleConnections()

			joinBody := map[string]string{"display_name": fmt.Sprintf("StormPlayer%02d", idx)}
			if st, _, err := raceJSONReq(ctx, client, "POST", roomBase+"/join", joinBody, nil); err != nil {
				if ctx.Err() == nil {
					reportErr(fmt.Errorf("player %d initial join: %w", idx, err))
				}
				return
			} else if st >= 500 {
				reportErr(fmt.Errorf("player %d initial join status=%d", idx, st))
				return
			}

			var lastQID int64
			for step := 0; ctx.Err() == nil; step++ {
				// Periodically re-join to stress player upsert/cookie re-issue under concurrency.
				if step > 0 && step%15 == 0 {
					st, _, err := raceJSONReq(ctx, client, "POST", roomBase+"/join", map[string]string{
						"display_name": fmt.Sprintf("StormPlayer%02d_%d", idx, step),
					}, nil)
					if err != nil && ctx.Err() == nil {
						reportErr(fmt.Errorf("player %d rejoin: %w", idx, err))
					} else if st >= 500 {
						reportErr(fmt.Errorf("player %d rejoin status=%d", idx, st))
					}
				}

				// Open and close a real SSE /events stream every few steps.
				if step%2 == 0 {
					if err := probeShortSSE(ctx, client, roomBase+"/events", 45*time.Millisecond); err != nil && ctx.Err() == nil {
						reportErr(fmt.Errorf("player %d sse: %w", idx, err))
					}
				}

				// /presence
				if st, _, err := raceJSONReq(ctx, client, "POST", roomBase+"/presence", map[string]bool{
					"focused": step%2 == 0,
				}, nil); err != nil && ctx.Err() == nil {
					reportErr(fmt.Errorf("player %d presence: %w", idx, err))
				} else if st >= 500 {
					reportErr(fmt.Errorf("player %d presence status=%d", idx, st))
				}

				// /meta & /snapshot
				if st, _, err := raceJSONReq(ctx, client, "GET", roomBase+"/meta", nil, nil); err != nil && ctx.Err() == nil {
					reportErr(fmt.Errorf("player %d meta: %w", idx, err))
				} else if st >= 500 {
					reportErr(fmt.Errorf("player %d meta status=%d", idx, st))
				}

				if st, snapRaw, err := raceJSONReq(ctx, client, "GET", roomBase+"/snapshot", nil, nil); err != nil && ctx.Err() == nil {
					reportErr(fmt.Errorf("player %d snapshot: %w", idx, err))
				} else if st >= 500 {
					reportErr(fmt.Errorf("player %d snapshot status=%d", idx, st))
				} else if st == http.StatusOK {
					var snap struct {
						Question *struct {
							ID int64 `json:"id"`
						} `json:"question"`
					}
					if json.Unmarshal(snapRaw, &snap) == nil && snap.Question != nil && snap.Question.ID > 0 {
						lastQID = snap.Question.ID
					}
				}

				// /draft & /lockin (varying single, multiple, numeric answer shapes)
				var ans map[string]any
				switch step % 3 {
				case 0:
					ans = map[string]any{"question_id": lastQID, "choice": "A"}
				case 1:
					ans = map[string]any{"question_id": lastQID, "choices": []string{"A", "C"}}
				default:
					ans = map[string]any{"question_id": lastQID, "value": fmt.Sprintf("%d", 10+(step%5)*2)}
				}
				if st, _, err := raceJSONReq(ctx, client, "POST", roomBase+"/draft", ans, nil); err != nil && ctx.Err() == nil {
					reportErr(fmt.Errorf("player %d draft: %w", idx, err))
				} else if st >= 500 {
					reportErr(fmt.Errorf("player %d draft status=%d", idx, st))
				}

				if st, _, err := raceJSONReq(ctx, client, "POST", roomBase+"/lockin", ans, nil); err != nil && ctx.Err() == nil {
					reportErr(fmt.Errorf("player %d lockin: %w", idx, err))
				} else if st >= 500 {
					reportErr(fmt.Errorf("player %d lockin status=%d", idx, st))
				}

				// /reveal, /skip, /vote-next, /next
				switch step % 4 {
				case 0:
					st, _, err := raceJSONReq(ctx, client, "POST", roomBase+"/reveal", map[string]any{}, nil)
					if err != nil && ctx.Err() == nil {
						reportErr(fmt.Errorf("player %d reveal: %w", idx, err))
					} else if st >= 500 {
						reportErr(fmt.Errorf("player %d reveal status=%d", idx, st))
					}
				case 1:
					st, _, err := raceJSONReq(ctx, client, "POST", roomBase+"/skip", map[string]any{}, nil)
					if err != nil && ctx.Err() == nil {
						reportErr(fmt.Errorf("player %d skip: %w", idx, err))
					} else if st >= 500 {
						reportErr(fmt.Errorf("player %d skip status=%d", idx, st))
					}
				case 2:
					st, _, err := raceJSONReq(ctx, client, "POST", roomBase+"/vote-next", map[string]any{}, nil)
					if err != nil && ctx.Err() == nil {
						reportErr(fmt.Errorf("player %d vote-next: %w", idx, err))
					} else if st >= 500 {
						reportErr(fmt.Errorf("player %d vote-next status=%d", idx, st))
					}
				default:
					st, _, err := raceJSONReq(ctx, client, "POST", roomBase+"/next", map[string]any{
						"force":      step%8 == 3,
						"spaced_rep": step%8 == 7,
					}, nil)
					if err != nil && ctx.Err() == nil {
						reportErr(fmt.Errorf("player %d next: %w", idx, err))
					} else if st >= 500 {
						reportErr(fmt.Errorf("player %d next status=%d", idx, st))
					}
				}

				// /clarify
				if st, _, err := raceJSONReq(ctx, client, "POST", roomBase+"/clarify", map[string]any{
					"question_id": lastQID,
					"content":     fmt.Sprintf("Player %d clarify step %d: why?", idx, step),
					"is_dispute":  step%5 == 0,
				}, nil); err != nil && ctx.Err() == nil {
					reportErr(fmt.Errorf("player %d clarify: %w", idx, err))
				} else if st >= 500 {
					reportErr(fmt.Errorf("player %d clarify status=%d", idx, st))
				}

				// /directives POST & DELETE
				stDir, rawDir, err := raceJSONReq(ctx, client, "POST", roomBase+"/directives", map[string]any{
					"text": fmt.Sprintf("Storm directive p%d s%d", idx, step),
				}, nil)
				if err != nil && ctx.Err() == nil {
					reportErr(fmt.Errorf("player %d add directive: %w", idx, err))
				} else if stDir >= 500 {
					reportErr(fmt.Errorf("player %d add directive status=%d", idx, stDir))
				} else if stDir == http.StatusCreated {
					var dirResp struct {
						ID int64 `json:"id"`
					}
					if json.Unmarshal(rawDir, &dirResp) == nil && dirResp.ID > 0 {
						delURL := fmt.Sprintf("%s/directives/%d", roomBase, dirResp.ID)
						if stDel, _, err := raceJSONReq(ctx, client, "DELETE", delURL, nil, nil); err != nil && ctx.Err() == nil {
							reportErr(fmt.Errorf("player %d delete directive: %w", idx, err))
						} else if stDel >= 500 {
							reportErr(fmt.Errorf("player %d delete directive status=%d", idx, stDel))
						}
					}
				}

				// /pair/create + /pair/claim
				if step%4 == 0 {
					stPair, rawPair, err := raceJSONReq(ctx, client, "POST", roomBase+"/pair/create", map[string]any{}, nil)
					if err != nil && ctx.Err() == nil {
						reportErr(fmt.Errorf("player %d pair create: %w", idx, err))
					} else if stPair >= 500 {
						reportErr(fmt.Errorf("player %d pair create status=%d", idx, stPair))
					} else if stPair == http.StatusOK {
						var pairRes struct {
							Code string `json:"code"`
						}
						if json.Unmarshal(rawPair, &pairRes) == nil && pairRes.Code != "" {
							stClaim, _, err := raceJSONReq(ctx, pairClient, "POST", roomBase+"/pair/claim", map[string]string{
								"code": pairRes.Code,
							}, nil)
							if err != nil && ctx.Err() == nil {
								reportErr(fmt.Errorf("player %d pair claim: %w", idx, err))
							} else if stClaim >= 500 {
								reportErr(fmt.Errorf("player %d pair claim status=%d", idx, stClaim))
							}
						}
					}
				}

				// /history (and /history/{q_id} when items exist)
				if stHist, rawHist, err := raceJSONReq(ctx, client, "GET", roomBase+"/history", nil, nil); err != nil && ctx.Err() == nil {
					reportErr(fmt.Errorf("player %d history: %w", idx, err))
				} else if stHist >= 500 {
					reportErr(fmt.Errorf("player %d history status=%d", idx, stHist))
				} else if stHist == http.StatusOK {
					var histRes struct {
						Items []room.HistoryItem `json:"items"`
					}
					if json.Unmarshal(rawHist, &histRes) == nil && len(histRes.Items) > 0 {
						detailURL := fmt.Sprintf("%s/history/%d", roomBase, histRes.Items[0].ID)
						if stDet, _, err := raceJSONReq(ctx, client, "GET", detailURL, nil, nil); err != nil && ctx.Err() == nil {
							reportErr(fmt.Errorf("player %d history detail: %w", idx, err))
						} else if stDet >= 500 {
							reportErr(fmt.Errorf("player %d history detail status=%d", idx, stDet))
						}
					}
				}
			}
		}(pIdx)
	}

	// 3 concurrent mock-agent goroutines constantly calling /wait, /state, /push, /reply.
	authHdr := map[string]string{"Authorization": "Bearer " + env.token}
	for aIdx := 0; aIdx < 3; aIdx++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()

			tr := &http.Transport{MaxIdleConnsPerHost: 4}
			client := &http.Client{Timeout: 3 * time.Second, Transport: tr}
			defer tr.CloseIdleConnections()

			var lastQID int64
			for step := 0; ctx.Err() == nil; step++ {
				// GET /wait?timeout=1 with 100ms context cancels on alternating calls.
				waitCtx := ctx
				var waitCancel context.CancelFunc
				if step%2 == 0 {
					waitCtx, waitCancel = context.WithTimeout(ctx, 100*time.Millisecond)
				}
				stWait, _, errWait := raceJSONReq(waitCtx, client, "GET", roomBase+"/wait?timeout=1", nil, authHdr)
				if waitCancel != nil {
					waitCancel()
				}
				if errWait != nil && ctx.Err() == nil && !errors.Is(errWait, context.DeadlineExceeded) && !errors.Is(errWait, context.Canceled) {
					reportErr(fmt.Errorf("agent %d wait: %w", idx, errWait))
				} else if stWait >= 500 {
					reportErr(fmt.Errorf("agent %d wait status=%d", idx, stWait))
				}

				// GET /state
				if stState, rawState, err := raceJSONReq(ctx, client, "GET", roomBase+"/state", nil, authHdr); err != nil && ctx.Err() == nil {
					reportErr(fmt.Errorf("agent %d state: %w", idx, err))
				} else if stState >= 500 {
					reportErr(fmt.Errorf("agent %d state status=%d", idx, stState))
				} else if stState == http.StatusOK {
					var stSnap room.AgentStateSnapshot
					if json.Unmarshal(rawState, &stSnap) == nil && stSnap.Question != nil && stSnap.Question.ID > 0 {
						lastQID = stSnap.Question.ID
					}
				}

				// POST /push with unique single / multiple / numeric payloads.
				seq := qSeq.Add(1)
				qPayload := buildUniqueQuestionPayload(seq)
				if stPush, rawPush, err := raceJSONReq(ctx, client, "POST", roomBase+"/push", qPayload, authHdr); err != nil && ctx.Err() == nil {
					reportErr(fmt.Errorf("agent %d push: %w", idx, err))
				} else if stPush >= 500 {
					reportErr(fmt.Errorf("agent %d push status=%d body=%s", idx, stPush, string(rawPush)))
				} else if stPush == http.StatusCreated {
					pushDone.Add(1)
					var pr room.PushResult
					if json.Unmarshal(rawPush, &pr) == nil && pr.ID > 0 {
						lastQID = pr.ID
					}
				}

				// POST /reply
				if lastQID > 0 {
					if stRep, _, err := raceJSONReq(ctx, client, "POST", roomBase+"/reply", map[string]any{
						"question_id": lastQID,
						"sender_name": fmt.Sprintf("MockAgent%d", idx),
						"content":     fmt.Sprintf("Agent explanation %d for question %d.", seq, lastQID),
					}, authHdr); err != nil && ctx.Err() == nil {
						reportErr(fmt.Errorf("agent %d reply: %w", idx, err))
					} else if stRep >= 500 {
						reportErr(fmt.Errorf("agent %d reply status=%d", idx, stRep))
					}
				}
			}
		}(aIdx)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("lifecycle storm failure: %v", err)
	}
	if pushDone.Load() == 0 {
		t.Fatalf("expected at least 1 pushed question during lifecycle storm")
	}
}

// TestRace_CloseDuringActiveTimers repeatedly boots a Hub with 2ms TickInterval and
// DirectiveFlushDelay, triggers directive flushes, question pushes, and SSE streams,
// and calls Close() mid-burst to expose races between flushTimer, runLoop, and Close.
func TestRace_CloseDuringActiveTimers(t *testing.T) {
	const iterations = 15

	for iter := 0; iter < iterations; iter++ {
		dbPath := filepath.Join(t.TempDir(), "close_race.db")
		database, err := db.Open(dbPath)
		if err != nil {
			t.Fatalf("iter %d db.Open: %v", iter, err)
		}

		_, tokHash, err := auth.GenerateRoomToken()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := database.EnsureDefaultRoom("default", "Race Close Room", "agent", tokHash); err != nil {
			t.Fatal(err)
		}

		hub, err := room.NewHub(database, room.Config{
			RoomID:              "default",
			DirectiveFlushDelay: 2 * time.Millisecond,
			TickInterval:        2 * time.Millisecond,
			BrainOfflineAfter:   10 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}

		u1, err := hub.Join(fmt.Sprintf("Alice_%d", iter))
		if err != nil {
			t.Fatal(err)
		}
		u2, err := hub.Join(fmt.Sprintf("Bob_%d", iter))
		if err != nil {
			t.Fatal(err)
		}

		var qCounter atomic.Int64
		var wg sync.WaitGroup
		stopBurst := make(chan struct{})

		// Goroutine 1: continuously adds directives (re-arming flushTimer every <2ms).
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 12; i++ {
				select {
				case <-stopBurst:
					return
				default:
				}
				_, _ = hub.AddDirective(u1.ID, fmt.Sprintf("Burst directive %d-%d", iter, i), nil)
				time.Sleep(500 * time.Microsecond)
			}
		}()

		// Goroutine 2: pushes questions and answers/reveals them while tick runs every 2ms.
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 8; i++ {
				select {
				case <-stopBurst:
					return
				default:
				}
				seq := qCounter.Add(1)
				raw, _ := json.Marshal(buildUniqueQuestionPayload(int64(iter*100) + seq))
				_, _ = hub.PushQuestion(raw)
				_ = hub.SaveDraft(u1.ID, room.AnswerInput{Choice: "A", Value: "12"})
				_ = hub.LockIn(u2.ID, room.AnswerInput{Choice: "A", Value: "12"})
				time.Sleep(time.Millisecond)
			}
		}()

		// Goroutine 3: rapidly subscribes, drains, and unsubscribes SSE streams.
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				select {
				case <-stopBurst:
					return
				default:
				}
				uid := u1.ID
				if i%2 == 1 {
					uid = u2.ID
				}
				c, _ := hub.SubscribeSSE(uid)
				select {
				case <-c.Events():
				case <-time.After(2 * time.Millisecond):
				}
				hub.UnsubscribeSSE(c)
			}
		}()

		// Goroutine 4: calls hub.Wait with short deadline so waiters race with Close().
		wg.Add(1)
		go func() {
			defer wg.Done()
			waitCtx, waitCancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
			defer waitCancel()
			_, _ = hub.Wait(waitCtx, 25*time.Millisecond)
		}()

		// Let timers and bursts overlap, then call Close() mid-burst!
		time.Sleep(4 * time.Millisecond)
		hub.Close()
		// Second Close() must also be idempotent and race-free.
		hub.Close()

		close(stopBurst)
		wg.Wait()
		_ = database.Close()
	}
}

func raceJSONReq(ctx context.Context, c *http.Client, method, urlStr string, body any, headers map[string]string) (int, []byte, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, urlStr, r)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, raw, nil
}

func probeShortSSE(parentCtx context.Context, c *http.Client, urlStr string, dur time.Duration) error {
	sseCtx, cancel := context.WithTimeout(parentCtx, dur)
	defer cancel()

	req, err := http.NewRequestWithContext(sseCtx, "GET", urlStr, nil)
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		return fmt.Errorf("SSE status %d", resp.StatusCode)
	}

	reader := bufio.NewReader(resp.Body)
	for i := 0; i < 4; i++ {
		if _, err := reader.ReadString('\n'); err != nil {
			return nil
		}
	}
	return nil
}

func buildUniqueQuestionPayload(seq int64) map[string]any {
	// Distinct lexical tokens avoid false-positive duplicate_question 422s under rapid pushes.
	uniqA := fmt.Sprintf("alpha%d", seq*17+3)
	uniqB := fmt.Sprintf("bravo%d", seq*31+7)
	uniqC := fmt.Sprintf("charlie%d", seq*43+11)
	skills := []string{"tcp_congestion", "bgp_routing", "dns_caching", "tls_handshake", "quic_streams"}
	skill := skills[int(seq)%len(skills)]

	switch seq % 3 {
	case 0:
		return map[string]any{
			"title":      fmt.Sprintf("Single %s %s", uniqA, uniqB),
			"skill":      skill,
			"difficulty": 2,
			"type":       "single",
			"timer_sec":  45,
			"prompt":     fmt.Sprintf("Scenario %s involving %s and %s behavior?", uniqA, uniqB, uniqC),
			"options": []map[string]string{
				{"id": "A", "text": fmt.Sprintf("Mechanism %s increases cwnd", uniqA)},
				{"id": "B", "text": fmt.Sprintf("Mechanism %s resets sequence", uniqB)},
				{"id": "C", "text": fmt.Sprintf("Mechanism %s drops ACK", uniqC)},
			},
			"correct":     []string{"A"},
			"explanation": fmt.Sprintf("Correct due to %s semantics.", uniqA),
		}
	case 1:
		return map[string]any{
			"title":      fmt.Sprintf("Multi %s %s", uniqB, uniqC),
			"skill":      skill,
			"difficulty": 3,
			"type":       "multiple",
			"timer_sec":  60,
			"exact_count": 2,
			"prompt":     fmt.Sprintf("Select two invariants valid for %s under %s and %s.", uniqC, uniqA, uniqB),
			"options": []map[string]string{
				{"id": "A", "text": fmt.Sprintf("Property %s preserves ordering", uniqA)},
				{"id": "B", "text": fmt.Sprintf("Property %s bypasses checksum", uniqB)},
				{"id": "C", "text": fmt.Sprintf("Property %s bounds latency", uniqC)},
			},
			"correct":     []string{"A", "C"},
			"explanation": fmt.Sprintf("Both %s and %s hold simultaneously.", uniqA, uniqC),
		}
	default:
		val := float64(10 + seq*2)
		return map[string]any{
			"title":      fmt.Sprintf("Numeric %s %s", uniqA, uniqC),
			"skill":      skill,
			"difficulty": 3,
			"type":       "numeric",
			"timer_sec":  60,
			"prompt":     fmt.Sprintf("Compute RTT metric for trace %s with %s and %s given base 10 plus %d.", uniqA, uniqB, uniqC, seq*2),
			"answer": map[string]any{
				"value":     val,
				"expr":      fmt.Sprintf("10 + %d", seq*2),
				"tolerance": 0.5,
				"unit":      "ms",
			},
			"explanation": fmt.Sprintf("Evaluates directly to %g ms for %s.", val, uniqA),
		}
	}
}
