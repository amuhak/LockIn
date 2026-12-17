package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amuhak/grind/internal/auth"
	"github.com/amuhak/grind/internal/db"
	"github.com/amuhak/grind/internal/room"
)

func BenchmarkHeavyLoadRoom(b *testing.B) {
	dbPath := filepath.Join(b.TempDir(), "bench.db")
	database, err := db.Open(dbPath)
	if err != nil {
		b.Fatalf("db.Open: %v", err)
	}
	defer database.Close()

	rawTok, tokHash, err := auth.GenerateRoomToken()
	if err != nil {
		b.Fatal(err)
	}
	const roomID = "default"
	if _, err := database.EnsureDefaultRoom(roomID, "Bench Room", "agent", tokHash); err != nil {
		b.Fatal(err)
	}
	authMgr, err := auth.NewManager(database)
	if err != nil {
		b.Fatal(err)
	}
	hub, err := room.NewHub(database, room.Config{
		RoomID:              roomID,
		DirectiveFlushDelay: 5 * time.Second,
		BrainOfflineAfter:   90 * time.Second,
		TickInterval:        1 * time.Second,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer hub.Close()

	srv, err := New(database, authMgr, hub, Options{
		RoomID:       roomID,
		RawRoomToken: rawTok,
		TokenHash:    tokHash,
		SSEKeepalive: 30 * time.Second,
	})
	if err != nil {
		b.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	roomBase := ts.URL + "/api/r/" + roomID

	sharedTransport := &http.Transport{
		MaxIdleConns:        128,
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     30 * time.Second,
	}
	defer sharedTransport.CloseIdleConnections()

	const numPlayers = 40
	clients := make([]*http.Client, numPlayers)
	for i := 0; i < numPlayers; i++ {
		jar, _ := cookiejar.New(nil)
		clients[i] = &http.Client{Jar: jar, Transport: sharedTransport, Timeout: 10 * time.Second}
		jb, _ := json.Marshal(map[string]string{"display_name": fmt.Sprintf("BenchP%02d", i)})
		r, err := clients[i].Post(roomBase+"/join", "application/json", bytes.NewReader(jb))
		if err != nil {
			b.Fatalf("join: %v", err)
		}
		r.Body.Close()
	}

	// Pre-seed 12 revealed history items with submissions so History/Scores DB queries reflect realistic load.
	for i := 0; i < 12; i++ {
		qPayload, _ := json.Marshal(map[string]any{
			"title":      fmt.Sprintf("Seed History Q%02d", i),
			"skill":      fmt.Sprintf("skill_%d", i%4),
			"difficulty": 2,
			"type":       "numeric",
			"timer_sec":  90,
			"prompt":     fmt.Sprintf("Unique historical benchmark seed question #%d calculating 10 + %d.", i, i*7),
			"answer":     map[string]any{"value": float64(10 + i*7), "expr": fmt.Sprintf("10 + %d", i*7), "tolerance": 0.1},
			"explanation": "Historical seed explanation.",
		})
		if _, err := hub.PushQuestion(qPayload); err != nil {
			b.Fatalf("seed push %d: %v", i, err)
		}
		for p := 0; p < 10; p++ {
			jb, _ := json.Marshal(map[string]any{"value": fmt.Sprintf("%d", 10+i*7)})
			r, err := clients[p].Post(roomBase+"/draft", "application/json", bytes.NewReader(jb))
			if err != nil {
				b.Fatal(err)
			}
			r.Body.Close()
		}
		rRev, err := clients[0].Post(roomBase+"/reveal", "application/json", bytes.NewReader([]byte(`{}`)))
		if err != nil {
			b.Fatal(err)
		}
		rRev.Body.Close()
		rNext, err := clients[0].Post(roomBase+"/force-next", "application/json", bytes.NewReader([]byte(`{}`)))
		if err != nil {
			b.Fatal(err)
		}
		rNext.Body.Close()
	}

	// Push an active question for the benchmark round.
	activePayload, _ := json.Marshal(map[string]any{
		"title":      "Active Heavy Bench Q",
		"skill":      "tcp_rtt",
		"difficulty": 3,
		"type":       "numeric",
		"timer_sec":  300,
		"prompt":     "Active heavy load benchmark question: compute 84 + 64.",
		"answer":     map[string]any{"value": 148, "expr": "84 + 64", "tolerance": 0.5, "unit": "ms"},
		"explanation": "Active bench explanation.",
	})
	if _, err := hub.PushQuestion(activePayload); err != nil {
		b.Fatal(err)
	}

	// Open 40 live SSE connections draining incoming frames.
	sseCtx, cancelSSE := context.WithCancel(context.Background())
	var sseWG sync.WaitGroup
	for i := 0; i < numPlayers; i++ {
		sseWG.Add(1)
		go func(c *http.Client) {
			defer sseWG.Done()
			req, _ := http.NewRequestWithContext(sseCtx, "GET", roomBase+"/events", nil)
			sseHTTP := &http.Client{Jar: c.Jar}
			resp, err := sseHTTP.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			_, _ = io.Copy(io.Discard, bufio.NewReaderSize(resp.Body, 8192))
		}(clients[i])
	}

	time.Sleep(150 * time.Millisecond)

	var seq atomic.Int64
	b.ReportAllocs()
	b.ResetTimer()

	b.RunParallel(func(pb *testing.PB) {
		id := int(seq.Add(1))
		c := clients[id%numPlayers]
		// Reuse transport-level gzip support; measure real JSON + Hub + SQLite path.
		draftBody := []byte(`{"value":"148"}`)
		presBody := []byte(`{"focused":true}`)
		step := 0
		for pb.Next() {
			step++
			var urlStr string
			var method string
			var body []byte
			switch step % 6 {
			case 0, 1:
				method, urlStr, body = "POST", roomBase+"/draft", draftBody
			case 2:
				method, urlStr, body = "POST", roomBase+"/presence", presBody
			case 3:
				method, urlStr = "GET", roomBase+"/snapshot"
			case 4:
				method, urlStr = "GET", roomBase+"/meta"
			case 5:
				method, urlStr = "GET", roomBase+"/history"
			}
			req, _ := http.NewRequest(method, urlStr, bytes.NewReader(body))
			if body != nil {
				req.Header.Set("Content-Type", "application/json")
			}
			req.Header.Set("Accept-Encoding", "gzip")
			resp, err := c.Do(req)
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}
	})

	b.StopTimer()
	cancelSSE()
	sseWG.Wait()
}
