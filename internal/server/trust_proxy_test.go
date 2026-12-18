package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/auth"
	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/room"
)

func newProxyServer(t *testing.T, noTrustProxy bool, joinRate int) *Server {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "proxy.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, tokHash, _ := auth.GenerateRoomToken()
	if _, err := database.EnsureDefaultRoom("default", "Proxy", "agent", tokHash); err != nil {
		t.Fatal(err)
	}
	authMgr, err := auth.NewManager(database)
	if err != nil {
		t.Fatal(err)
	}
	hub, err := room.NewHub(database, room.Config{RoomID: "default", MaxPlayers: -1})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(database, authMgr, hub, Options{RoomID: "default", TokenHash: tokHash, SSEKeepalive: time.Second, JoinRateLimit: joinRate, NoTrustProxy: noTrustProxy})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hub.Close(); _ = database.Close() })
	return srv
}

func joinVia(srv *Server, peer, xff, name string) int {
	h := map[string]string{"Content-Type": "application/json"}
	if xff != "" {
		h["X-Forwarded-For"] = xff
	}
	return serveFrom(srv, "POST", "/api/r/default/join", peer, fmt.Sprintf(`{"display_name":%q}`, name), h).Code
}

func TestClientIP(t *testing.T) {
	srv := newProxyServer(t, false, -1)
	off := newProxyServer(t, true, -1)
	cases := []struct {
		name, peer, xff string
		srv             *Server
		want            string
	}{
		{"loopback uses rightmost entry", "127.0.0.1:1", "6.6.6.6, 198.51.100.4", srv, "198.51.100.4"},
		{"loopback single entry", "[::1]:1", "198.51.100.4", srv, "198.51.100.4"},
		{"loopback ipv6 entry", "127.0.0.1:1", "2001:db8::1", srv, "2001:db8::1"},
		{"loopback entry with port", "127.0.0.1:1", "198.51.100.4:5555", srv, "198.51.100.4"},
		{"loopback missing header", "127.0.0.1:1", "", srv, "127.0.0.1"},
		{"loopback unparseable", "127.0.0.1:1", "1.2.3.4, not-an-ip", srv, "127.0.0.1"},
		{"non-loopback ignores header", "203.0.113.9:1", "198.51.100.4", srv, "203.0.113.9"},
		{"flag off ignores header", "127.0.0.1:1", "198.51.100.4", off, "127.0.0.1"},
	}
	for _, c := range cases {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = c.peer
		if c.xff != "" {
			req.Header.Set("X-Forwarded-For", c.xff)
		}
		if got := c.srv.clientIP(req); got != c.want {
			t.Errorf("%s: clientIP=%q want %q", c.name, got, c.want)
		}
	}
}

func TestJoinRateLimitXFFViaLoopbackProxy(t *testing.T) {
	srv := newProxyServer(t, false, 2)
	for i := 0; i < 2; i++ {
		if code := joinVia(srv, "127.0.0.1:1", "198.51.100.1", fmt.Sprintf("A%d", i)); code != http.StatusOK {
			t.Fatalf("client A join %d: %d", i, code)
		}
	}
	if code := joinVia(srv, "127.0.0.1:1", "198.51.100.1", "A2"); code != http.StatusTooManyRequests {
		t.Fatalf("client A over budget expected 429, got %d", code)
	}
	// A different client behind the same proxy has its own bucket.
	if code := joinVia(srv, "127.0.0.1:1", "198.51.100.2", "B0"); code != http.StatusOK {
		t.Fatalf("client B expected 200, got %d", code)
	}
	// A client-supplied leftmost entry cannot dodge the limit: the proxy-appended one counts.
	if code := joinVia(srv, "127.0.0.1:1", "9.9.9.9, 198.51.100.1", "A3"); code != http.StatusTooManyRequests {
		t.Fatalf("spoofed leftmost XFF expected 429, got %d", code)
	}
}

func TestJoinRateLimitXFFIgnoredFromNonLoopback(t *testing.T) {
	srv := newProxyServer(t, false, 2)
	const peer = "203.0.113.7:1"
	for i := 0; i < 2; i++ {
		if code := joinVia(srv, peer, fmt.Sprintf("198.51.100.%d", i+1), fmt.Sprintf("P%d", i)); code != http.StatusOK {
			t.Fatalf("join %d: %d", i, code)
		}
	}
	if code := joinVia(srv, peer, "198.51.100.77", "P2"); code != http.StatusTooManyRequests {
		t.Fatalf("rotating XFF from a non-loopback peer must not mint new buckets, got %d", code)
	}
}

func TestJoinRateLimitXFFIgnoredWhenProxyTrustOff(t *testing.T) {
	srv := newProxyServer(t, true, 2)
	for i := 0; i < 2; i++ {
		if code := joinVia(srv, "127.0.0.1:1", fmt.Sprintf("198.51.100.%d", i+1), fmt.Sprintf("P%d", i)); code != http.StatusOK {
			t.Fatalf("join %d: %d", i, code)
		}
	}
	if code := joinVia(srv, "127.0.0.1:1", "198.51.100.99", "P2"); code != http.StatusTooManyRequests {
		t.Fatalf("with --no-trust-proxy all loopback joins share one bucket, got %d", code)
	}
}

// Forwarded headers must never grant host/local-operator trust, regardless of proxy trust.
func TestLoopbackWithForwardingHeadersIsNeverTrustedHost(t *testing.T) {
	for _, noTrust := range []bool{false, true} {
		srv := newProxyServer(t, noTrust, -1)
		mk := func(hdr, val string) *http.Request {
			req := httptest.NewRequest("GET", "/api/r/default/meta", nil)
			req.RemoteAddr = "127.0.0.1:5000"
			if hdr != "" {
				req.Header.Set(hdr, val)
			}
			return req
		}
		if !srv.isTrustedLocalOperator(mk("", "")) {
			t.Fatalf("noTrust=%v: plain loopback must stay trusted", noTrust)
		}
		for _, h := range []string{"X-Forwarded-For", "Forwarded"} {
			if srv.isTrustedLocalOperator(mk(h, "127.0.0.1")) {
				t.Fatalf("noTrust=%v: loopback with %s must not be a trusted operator", noTrust, h)
			}
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, mk("X-Forwarded-For", "127.0.0.1"))
		var meta map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &meta); err != nil {
			t.Fatal(err)
		}
		if isHost, _ := meta["is_host"].(bool); isHost {
			t.Fatalf("noTrust=%v: /meta via loopback+XFF reported is_host", noTrust)
		}
	}
}

// A published Docker port arrives from the network gateway, not loopback: XFF is trusted only
// when that peer is in TrustedProxies, and never when proxy trust is off.
func TestClientIPTrustedProxyRanges(t *testing.T) {
	srv := newProxyServer(t, false, -1)
	srv.opts.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("172.16.0.0/12")}
	off := newProxyServer(t, true, -1)
	off.opts.TrustedProxies = srv.opts.TrustedProxies
	cases := []struct {
		name, peer string
		srv        *Server
		want       string
	}{
		{"docker gateway in range uses XFF", "172.18.0.1:40000", srv, "198.51.100.4"},
		{"peer outside range ignores XFF", "192.168.1.9:40000", srv, "192.168.1.9"},
		{"trust off ignores XFF even in range", "172.18.0.1:40000", off, "172.18.0.1"},
	}
	for _, c := range cases {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = c.peer
		req.Header.Set("X-Forwarded-For", "6.6.6.6, 198.51.100.4")
		if got := c.srv.clientIP(req); got != c.want {
			t.Errorf("%s: clientIP = %q, want %q", c.name, got, c.want)
		}
	}
}
