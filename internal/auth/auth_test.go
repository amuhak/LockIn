package auth

import (
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/amuhak/grind/internal/db"
)

func setupAuthManager(t *testing.T) (*Manager, *db.DB) {
	t.Helper()
	d, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	mgr, err := NewManager(d)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	return mgr, d
}

func TestDeviceCookieRoundTripAndTamper(t *testing.T) {
	mgr, d := setupAuthManager(t)

	u1, err := d.CreateUser("Alice", false)
	if err != nil {
		t.Fatalf("CreateUser u1: %v", err)
	}
	u2, err := d.CreateUser("AlicePhone", true)
	if err != nil {
		t.Fatalf("CreateUser u2: %v", err)
	}

	// Issue over plain HTTP
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://localhost/", nil)
	if err := mgr.IssueDeviceCookie(rec, req, u1.ID, 24*time.Hour); err != nil {
		t.Fatalf("IssueDeviceCookie: %v", err)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected 1 cookie, got %d", len(cookies))
	}
	c := cookies[0]
	if c.Name != DeviceCookieName || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Secure {
		t.Fatalf("unexpected cookie attributes: %+v", c)
	}

	// Issue over HTTPS via X-Forwarded-Proto
	recTLS := httptest.NewRecorder()
	reqTLS := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	reqTLS.Header.Set("X-Forwarded-Proto", "https")
	if err := mgr.IssueDeviceCookie(recTLS, reqTLS, u1.ID, time.Hour); err != nil {
		t.Fatalf("IssueDeviceCookie X-Forwarded-Proto: %v", err)
	}
	if !recTLS.Result().Cookies()[0].Secure {
		t.Fatalf("expected Secure=true when X-Forwarded-Proto=https")
	}

	// Issue over direct TLS
	recDirectTLS := httptest.NewRecorder()
	reqDirectTLS := httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
	reqDirectTLS.TLS = &tls.ConnectionState{}
	if err := mgr.IssueDeviceCookie(recDirectTLS, reqDirectTLS, u1.ID, time.Hour); err != nil {
		t.Fatalf("IssueDeviceCookie direct TLS: %v", err)
	}
	if !recDirectTLS.Result().Cookies()[0].Secure {
		t.Fatalf("expected Secure=true when r.TLS != nil")
	}

	// Valid authenticate
	authReq := httptest.NewRequest(http.MethodGet, "/", nil)
	authReq.AddCookie(c)
	gotUser, tokHash, err := mgr.AuthenticateRequest(authReq)
	if err != nil {
		t.Fatalf("AuthenticateRequest valid: %v", err)
	}
	if gotUser.ID != u1.ID || tokHash == "" {
		t.Fatalf("AuthenticateRequest got user=%+v hash=%q", gotUser, tokHash)
	}

	// Rebind session to u2 (device pairing flow)
	if err := d.RebindSessionUser(tokHash, u2.ID); err != nil {
		t.Fatalf("RebindSessionUser: %v", err)
	}
	reboundUser, _, err := mgr.AuthenticateRequest(authReq)
	if err != nil || reboundUser.ID != u2.ID {
		t.Fatalf("expected rebound user %s, got (%+v, %v)", u2.ID, reboundUser, err)
	}

	flipFirst := func(s string) string {
		if s[0] == 'X' {
			return "Y" + s[1:]
		}
		return "X" + s[1:]
	}
	// Tamper checks
	raw, sig, _ := strings.Cut(c.Value, ".")
	tamperedValues := []string{
		"",
		raw,
		"." + sig,
		raw + ".",
		flipFirst(raw) + "." + sig,
		raw + "." + flipFirst(sig),
	}
	for _, tv := range tamperedValues {
		badReq := httptest.NewRequest(http.MethodGet, "/", nil)
		badReq.AddCookie(&http.Cookie{Name: DeviceCookieName, Value: tv})
		if _, _, err := mgr.AuthenticateRequest(badReq); !errors.Is(err, ErrInvalidCookie) {
			t.Fatalf("expected ErrInvalidCookie for tampered %q, got %v", tv, err)
		}
	}

	// Missing cookie
	if _, _, err := mgr.AuthenticateRequest(httptest.NewRequest(http.MethodGet, "/", nil)); !errors.Is(err, ErrInvalidCookie) {
		t.Fatalf("expected ErrInvalidCookie when missing cookie, got %v", err)
	}

	// Expired session check
	now := time.Now()
	mgr.nowFunc = func() time.Time { return now.Add(48 * time.Hour) }
	if _, _, err := mgr.AuthenticateRequest(authReq); err == nil {
		t.Fatalf("expected error for expired session")
	}
}

func TestPairCodeLifecycle(t *testing.T) {
	mgr, _ := setupAuthManager(t)

	base := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
	mgr.nowFunc = func() time.Time { return base }

	code, expUnix, err := mgr.CreatePairCode("room-1", "usr_abc")
	if err != nil {
		t.Fatalf("CreatePairCode: %v", err)
	}
	if len(code) != 4 {
		t.Fatalf("expected 4-digit code, got %q", code)
	}
	for _, ch := range code {
		if ch < '0' || ch > '9' {
			t.Fatalf("expected decimal digit in code %q", code)
		}
	}
	if expUnix != base.Add(PairCodeTTL).Unix() {
		t.Fatalf("unexpected expiry %d", expUnix)
	}

	// Wrong room fails without consuming room-1's code
	if _, err := mgr.ClaimPairCode("room-2", code); !errors.Is(err, ErrInvalidPairCode) {
		t.Fatalf("expected ErrInvalidPairCode on wrong room, got %v", err)
	}

	// First claim succeeds
	uid, err := mgr.ClaimPairCode("room-1", code)
	if err != nil || uid != "usr_abc" {
		t.Fatalf("ClaimPairCode = (%q, %v), want usr_abc", uid, err)
	}

	// Second claim fails (single-use)
	if _, err := mgr.ClaimPairCode("room-1", code); !errors.Is(err, ErrInvalidPairCode) {
		t.Fatalf("expected ErrInvalidPairCode on second claim, got %v", err)
	}

	// Expiry test
	code2, _, err := mgr.CreatePairCode("room-1", "usr_xyz")
	if err != nil {
		t.Fatalf("CreatePairCode 2: %v", err)
	}
	mgr.nowFunc = func() time.Time { return base.Add(PairCodeTTL + time.Second) }
	if _, err := mgr.ClaimPairCode("room-1", code2); !errors.Is(err, ErrInvalidPairCode) {
		t.Fatalf("expected ErrInvalidPairCode after expiry, got %v", err)
	}
}

func TestBearerTokenAndConstantTimeVerify(t *testing.T) {
	raw, hash, err := GenerateRoomToken()
	if err != nil {
		t.Fatalf("GenerateRoomToken: %v", err)
	}
	if !strings.HasPrefix(raw, "gr_live_") || len(raw) != len("gr_live_")+32 {
		t.Fatalf("unexpected raw token format: %q", raw)
	}
	if len(hash) != 64 || hash != HashToken(raw) {
		t.Fatalf("unexpected hash: %q", hash)
	}

	reqValid := httptest.NewRequest(http.MethodGet, "/wait", nil)
	reqValid.Header.Set("Authorization", "Bearer "+raw)
	if !VerifyBearer(reqValid, hash) {
		t.Fatalf("expected VerifyBearer=true for valid token")
	}

	reqLower := httptest.NewRequest(http.MethodGet, "/wait", nil)
	reqLower.Header.Set("Authorization", "bearer "+raw)
	if !VerifyBearer(reqLower, hash) {
		t.Fatalf("expected VerifyBearer=true for case-insensitive Bearer scheme")
	}

	invalidHeaders := []string{
		"",
		"Basic " + raw,
		"Bearer ",
		"Bearer " + raw + "x",
		"Bearer wrong_token",
	}
	for _, h := range invalidHeaders {
		r := httptest.NewRequest(http.MethodGet, "/wait", nil)
		if h != "" {
			r.Header.Set("Authorization", h)
		}
		if VerifyBearer(r, hash) {
			t.Fatalf("expected VerifyBearer=false for header %q", h)
		}
	}

	if VerifyBearer(reqValid, "") {
		t.Fatalf("expected VerifyBearer=false for empty expectedHash")
	}
}
