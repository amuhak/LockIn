package auth

import (
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/db"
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
	if err := d.RebindSessionUser(tokHash, u2.ID, ""); err != nil {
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
	if len(code) != 6 {
		t.Fatalf("expected 6-char code, got %q", code)
	}
	for _, ch := range code {
		if !strings.ContainsRune(pairCodeAlphabet, ch) {
			t.Fatalf("expected unambiguous alphanumeric char in code %q, got %q", code, ch)
		}
	}
	if expUnix != base.Add(PairCodeTTL).Unix() {
		t.Fatalf("unexpected expiry %d", expUnix)
	}

	// Wrong room fails without consuming room-1's code
	if _, err := mgr.ClaimPairCode("room-2", code); !errors.Is(err, ErrInvalidPairCode) {
		t.Fatalf("expected ErrInvalidPairCode on wrong room, got %v", err)
	}

	// First claim succeeds (case-insensitive and whitespace-trimmed)
	uid, err := mgr.ClaimPairCode("room-1", "  "+strings.ToLower(code)+"\t")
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

func TestPairCodeBruteForceBurnAndRateLimit(t *testing.T) {
	mgr, _ := setupAuthManager(t)

	base := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	now := base
	mgr.nowFunc = func() time.Time { return now }

	// 1. Verify 6-char unambiguous alphanumeric code generation across many samples.
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	for i := 0; i < 30; i++ {
		c, _, err := mgr.CreatePairCode("room-gen", "usr_gen")
		if err != nil {
			t.Fatalf("CreatePairCode sample %d: %v", i, err)
		}
		if len(c) != 6 {
			t.Fatalf("sample %d: expected len 6, got %q", i, c)
		}
		for _, ch := range c {
			if !strings.ContainsRune(alphabet, ch) {
				t.Fatalf("sample %d: unexpected char %q in %q", i, ch, c)
			}
			if ch == '0' || ch == '1' || ch == 'I' || ch == 'O' {
				t.Fatalf("sample %d: ambiguous char %q in %q", i, ch, c)
			}
		}
	}

	// 2. Five wrong non-empty guesses burn all active codes for that room only.
	code1, _, err := mgr.CreatePairCode("room-burn", "usr_1")
	if err != nil {
		t.Fatalf("CreatePairCode code1: %v", err)
	}
	code2, _, err := mgr.CreatePairCode("room-burn", "usr_2")
	if err != nil {
		t.Fatalf("CreatePairCode code2: %v", err)
	}
	otherCode, _, err := mgr.CreatePairCode("room-safe", "usr_safe")
	if err != nil {
		t.Fatalf("CreatePairCode otherCode: %v", err)
	}

	for i := 0; i < 4; i++ {
		if _, err := mgr.ClaimPairCode("room-burn", "WRONG1"); !errors.Is(err, ErrInvalidPairCode) {
			t.Fatalf("miss %d: expected ErrInvalidPairCode, got %v", i+1, err)
		}
	}
	// Empty/whitespace code must not increment pairFails or burn active codes.
	if _, err := mgr.ClaimPairCode("room-burn", "   "); !errors.Is(err, ErrInvalidPairCode) {
		t.Fatalf("empty code: expected ErrInvalidPairCode, got %v", err)
	}
	if mgr.pairFails["room-burn"] != 4 {
		t.Fatalf("expected pairFails=4 before 5th miss, got %d", mgr.pairFails["room-burn"])
	}

	// 5th non-empty miss burns all active codes for room-burn and resets pairFails.
	if _, err := mgr.ClaimPairCode("room-burn", "WRONG5"); !errors.Is(err, ErrInvalidPairCode) {
		t.Fatalf("5th miss: expected ErrInvalidPairCode, got %v", err)
	}
	if mgr.pairFails["room-burn"] != 0 {
		t.Fatalf("expected pairFails reset to 0 after burn, got %d", mgr.pairFails["room-burn"])
	}
	for _, burned := range []string{code1, code2} {
		if _, err := mgr.ClaimPairCode("room-burn", burned); !errors.Is(err, ErrInvalidPairCode) {
			t.Fatalf("expected burned code %q to fail with ErrInvalidPairCode, got %v", burned, err)
		}
	}
	// Unrelated room's pair code remains intact.
	if uid, err := mgr.ClaimPairCode("room-safe", otherCode); err != nil || uid != "usr_safe" {
		t.Fatalf("expected room-safe claim to succeed, got (%q, %v)", uid, err)
	}

	// 3. Successful claim resets pairFails counter.
	resetCode1, _, err := mgr.CreatePairCode("room-reset", "usr_r1")
	if err != nil {
		t.Fatalf("CreatePairCode resetCode1: %v", err)
	}
	for i := 0; i < 4; i++ {
		_, _ = mgr.ClaimPairCode("room-reset", "BAD000")
	}
	if uid, err := mgr.ClaimPairCode("room-reset", resetCode1); err != nil || uid != "usr_r1" {
		t.Fatalf("expected resetCode1 to succeed after 4 misses, got (%q, %v)", uid, err)
	}
	if mgr.pairFails["room-reset"] != 0 {
		t.Fatalf("expected pairFails=0 after successful claim, got %d", mgr.pairFails["room-reset"])
	}
	resetCode2, _, err := mgr.CreatePairCode("room-reset", "usr_r2")
	if err != nil {
		t.Fatalf("CreatePairCode resetCode2: %v", err)
	}
	for i := 0; i < 4; i++ {
		_, _ = mgr.ClaimPairCode("room-reset", "BAD000")
	}
	if uid, err := mgr.ClaimPairCode("room-reset", resetCode2); err != nil || uid != "usr_r2" {
		t.Fatalf("expected resetCode2 to succeed (counter was reset), got (%q, %v)", uid, err)
	}

	// 4. AllowRate sliding window and stale-key pruning.
	for i := 0; i < 3; i++ {
		if !mgr.AllowRate("k1", 3, 10*time.Second) {
			t.Fatalf("AllowRate k1 hit %d unexpectedly rejected", i+1)
		}
	}
	if mgr.AllowRate("k1", 3, 10*time.Second) {
		t.Fatalf("AllowRate k1 4th hit unexpectedly allowed")
	}
	now = now.Add(9 * time.Second)
	if mgr.AllowRate("k1", 3, 10*time.Second) {
		t.Fatalf("AllowRate k1 at +9s unexpectedly allowed")
	}
	now = now.Add(2 * time.Second) // +11s total -> prior hits expired
	if !mgr.AllowRate("k1", 3, 10*time.Second) {
		t.Fatalf("AllowRate k1 after window elapsed unexpectedly rejected")
	}
	// Advance past window and call with a new key -> stale k1 must be pruned.
	now = now.Add(15 * time.Second)
	if !mgr.AllowRate("k2", 3, 10*time.Second) {
		t.Fatalf("AllowRate k2 unexpectedly rejected")
	}
	mgr.mu.Lock()
	_, k1Exists := mgr.rateBuckets["k1"]
	mgr.mu.Unlock()
	if k1Exists {
		t.Fatalf("expected stale rate key k1 to be pruned")
	}

	// 5. ClaimPairCodeWithLimit enforces 10/min per room+IP without blocking other IPs or empty clientIP.
	validCode, _, err := mgr.CreatePairCode("room-limit", "usr_lim")
	if err != nil {
		t.Fatalf("CreatePairCode validCode: %v", err)
	}
	for i := 0; i < 10; i++ {
		if _, err := mgr.ClaimPairCodeWithLimit("room-limit", "", "203.0.113.10"); !errors.Is(err, ErrInvalidPairCode) {
			t.Fatalf("attempt %d: expected ErrInvalidPairCode, got %v", i+1, err)
		}
	}
	// 11th attempt from same IP is rate limited even with the valid code.
	if _, err := mgr.ClaimPairCodeWithLimit("room-limit", validCode, "203.0.113.10"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("11th attempt: expected ErrRateLimited, got %v", err)
	}
	// Empty clientIP bypasses rate limiter; distinct IP has its own bucket.
	if _, err := mgr.ClaimPairCodeWithLimit("room-limit", "", ""); !errors.Is(err, ErrInvalidPairCode) {
		t.Fatalf("empty clientIP: expected ErrInvalidPairCode, got %v", err)
	}
	if uid, err := mgr.ClaimPairCodeWithLimit("room-limit", validCode, "203.0.113.11"); err != nil || uid != "usr_lim" {
		t.Fatalf("distinct IP claim: expected usr_lim, got (%q, %v)", uid, err)
	}
	// After 1 minute, original IP is allowed again.
	now = now.Add(time.Minute)
	if _, err := mgr.ClaimPairCodeWithLimit("room-limit", "NOPE00", "203.0.113.10"); !errors.Is(err, ErrInvalidPairCode) {
		t.Fatalf("after 1m cooldown: expected ErrInvalidPairCode, got %v", err)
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

func TestHashAndVerifyPassword(t *testing.T) {
	h1, err := HashPassword("correct-horse-battery-staple")
	if err != nil {
		t.Fatalf("HashPassword 1: %v", err)
	}
	h2, err := HashPassword("correct-horse-battery-staple")
	if err != nil {
		t.Fatalf("HashPassword 2: %v", err)
	}
	if h1 == h2 {
		t.Fatalf("expected distinct random salts to produce distinct hashes: %q", h1)
	}
	if !strings.HasPrefix(h1, "$argon2id$v=19$m=19456,t=2,p=1$") {
		t.Fatalf("unexpected PHC hash prefix: %q", h1)
	}

	ok, err := VerifyPassword("correct-horse-battery-staple", h1)
	if err != nil || !ok {
		t.Fatalf("VerifyPassword valid = (%v, %v), want (true, nil)", ok, err)
	}

	ok, err = VerifyPassword("wrong-password", h1)
	if err != nil || ok {
		t.Fatalf("VerifyPassword wrong = (%v, %v), want (false, nil)", ok, err)
	}

	malformed := []string{
		"",
		"not-a-hash",
		"$argon2i$v=19$m=65536,t=2,p=2$c2FsdA$aGFzaA",
		"$argon2id$v=18$m=65536,t=2,p=2$c2FsdA$aGFzaA",
		"$argon2id$v=19$m=0,t=2,p=2$c2FsdA$aGFzaA",
		"$argon2id$v=19$m=65536,t=2$c2FsdA$aGFzaA",
		"$argon2id$v=19$m=65536,t=2,p=2$!!!$aGFzaA",
		"$argon2id$v=19$m=65536,t=2,p=2$c2FsdA$!!!",
		"$argon2id$v=19$m=65536,t=2,p=2$$aGFzaA",
		"$argon2id$v=19$m=65536,t=2,p=2$c2FsdA$",
	}
	for _, mh := range malformed {
		ok, err := VerifyPassword("correct-horse-battery-staple", mh)
		if ok || err == nil {
			t.Fatalf("expected VerifyPassword(%q) to fail with error, got (%v, %v)", mh, ok, err)
		}
	}
}

func TestValidateCredentialsInput(t *testing.T) {
	u, d, err := ValidateCredentialsInput("  Alice_99  ", "", "supersecret1")
	if err != nil {
		t.Fatalf("ValidateCredentialsInput valid default display: %v", err)
	}
	if u != "alice_99" || d != "Alice_99" {
		t.Fatalf("got (%q, %q), want (%q, %q)", u, d, "alice_99", "Alice_99")
	}

	u, d, err = ValidateCredentialsInput("bob.dev-1", "  Bob <Dev>  ", "supersecret1")
	if !errors.Is(err, ErrWeakAuthInput) {
		t.Fatalf("expected ErrWeakAuthInput for '<'/'>' in display name, got (%q, %q, %v)", u, d, err)
	}

	invalidCases := []struct {
		name    string
		user    string
		display string
		pass    string
	}{
		{"short username", "ab", "Ab", "supersecret1"},
		{"long username", strings.Repeat("a", 33), "Alice", "supersecret1"},
		{"bad username chars", "alice@home", "Alice", "supersecret1"},
		{"control char display", "alice", "Al\x00ice", "supersecret1"},
		{"long display", "alice", strings.Repeat("x", 41), "supersecret1"},
		{"short password", "alice", "Alice", "short7"},
		{"long password", "alice", "Alice", strings.Repeat("p", 129)},
	}
	for _, tc := range invalidCases {
		if _, _, err := ValidateCredentialsInput(tc.user, tc.display, tc.pass); !errors.Is(err, ErrWeakAuthInput) {
			t.Fatalf("%s: expected ErrWeakAuthInput, got %v", tc.name, err)
		}
	}
}

func TestRegisterAccount(t *testing.T) {
	mgr, _ := setupAuthManager(t)

	// Invite code required and mismatched
	if _, err := mgr.RegisterAccount("alice", "Alice", "password123", "wrong", "INVITE-42"); !errors.Is(err, ErrInvalidInviteCode) {
		t.Fatalf("expected ErrInvalidInviteCode on mismatch, got %v", err)
	}
	if _, err := mgr.RegisterAccount("alice", "Alice", "password123", "", "INVITE-42"); !errors.Is(err, ErrInvalidInviteCode) {
		t.Fatalf("expected ErrInvalidInviteCode when missing, got %v", err)
	}

	// Weak password rejected even with valid invite code
	if _, err := mgr.RegisterAccount("alice", "Alice", "short", "INVITE-42", "INVITE-42"); !errors.Is(err, ErrWeakAuthInput) {
		t.Fatalf("expected ErrWeakAuthInput for weak password, got %v", err)
	}

	// Successful registration with invite code (trimmed)
	u, err := mgr.RegisterAccount("  Alice_1 ", "", "password123", "  INVITE-42  ", "INVITE-42")
	if err != nil {
		t.Fatalf("RegisterAccount success: %v", err)
	}
	if u.Username == nil || *u.Username != "alice_1" {
		t.Fatalf("unexpected username: %v", u.Username)
	}
	if u.DisplayName != "Alice_1" || u.IsGuest || u.PasswordHash == nil {
		t.Fatalf("unexpected registered user fields: %+v", u)
	}

	// Duplicate username (case-insensitive) -> ErrUsernameTaken
	if _, err := mgr.RegisterAccount("ALICE_1", "Alice Two", "password456", "INVITE-42", "INVITE-42"); !errors.Is(err, ErrUsernameTaken) {
		t.Fatalf("expected ErrUsernameTaken on duplicate username, got %v", err)
	}

	// Open registration when requiredInviteCode is empty
	u2, err := mgr.RegisterAccount("bob_2", "Bob", "password456", "", "")
	if err != nil {
		t.Fatalf("RegisterAccount open: %v", err)
	}
	if u2.Username == nil || *u2.Username != "bob_2" {
		t.Fatalf("unexpected second user: %+v", u2)
	}
}

func TestAuthenticatePassword(t *testing.T) {
	mgr, d := setupAuthManager(t)

	created, err := mgr.RegisterAccount("carol", "Carol", "correct-password-1", "", "")
	if err != nil {
		t.Fatalf("RegisterAccount: %v", err)
	}

	// Success with normalized username
	got, err := mgr.AuthenticatePassword("  CAROL  ", "correct-password-1")
	if err != nil {
		t.Fatalf("AuthenticatePassword valid: %v", err)
	}
	if got.ID != created.ID {
		t.Fatalf("got user ID %q, want %q", got.ID, created.ID)
	}

	// Wrong password
	if _, err := mgr.AuthenticatePassword("carol", "wrong-password-1"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("expected ErrInvalidCredentials on wrong password, got %v", err)
	}

	// Unknown user
	if _, err := mgr.AuthenticatePassword("nobody", "correct-password-1"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("expected ErrInvalidCredentials on unknown user, got %v", err)
	}

	// Account without password hash
	noPassUser, err := d.CreateAccountUser("nopass", "NoPass", "")
	if err != nil {
		t.Fatalf("CreateAccountUser nopass: %v", err)
	}
	if noPassUser.PasswordHash != nil {
		t.Fatalf("expected nil PasswordHash")
	}
	if _, err := mgr.AuthenticatePassword("nopass", "anything"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("expected ErrInvalidCredentials when PasswordHash is nil, got %v", err)
	}
}

// Unknown users and password-less accounts must cost one verification, like real users.
func TestAuthenticatePasswordVerifiesOnEveryPath(t *testing.T) {
	mgr, d := setupAuthManager(t)
	if _, err := mgr.RegisterAccount("erin", "Erin", "correct-password-1", "", ""); err != nil {
		t.Fatalf("RegisterAccount: %v", err)
	}
	if _, err := d.CreateAccountUser("nopass2", "NoPass", ""); err != nil {
		t.Fatalf("CreateAccountUser: %v", err)
	}
	cases := []struct {
		name, user, pass string
	}{
		{"known user, right password", "erin", "correct-password-1"},
		{"known user, wrong password", "erin", "wrong-password-1"},
		{"unknown user", "nobody-here", "correct-password-1"},
		{"user without password hash", "nopass2", "correct-password-1"},
	}
	for _, c := range cases {
		before := mgr.verifyCalls.Load()
		_, err := mgr.AuthenticatePassword(c.user, c.pass)
		if got := mgr.verifyCalls.Load() - before; got != 1 {
			t.Errorf("%s: %d verifications, want 1", c.name, got)
		}
		if c.name != "known user, right password" && !errors.Is(err, ErrInvalidCredentials) {
			t.Errorf("%s: err=%v, want ErrInvalidCredentials", c.name, err)
		}
	}
}

func TestDummyPasswordHashMatchesRealParams(t *testing.T) {
	params, _, _, err := parseArgon2idHash(dummyPasswordHash())
	if err != nil {
		t.Fatalf("dummy hash does not parse: %v", err)
	}
	if params.memory != argon2Memory || params.time != argon2Time || params.threads != argon2Threads {
		t.Fatalf("dummy params %+v differ from current hash params", params)
	}
	if dummyPasswordHash() != dummyPasswordHash() {
		t.Fatal("dummy hash must be generated once")
	}
}

func TestClearDeviceCookie(t *testing.T) {
	mgr, _ := setupAuthManager(t)

	u, err := mgr.RegisterAccount("dave", "Dave", "dave-password-123", "", "")
	if err != nil {
		t.Fatalf("RegisterAccount: %v", err)
	}

	issueRec := httptest.NewRecorder()
	issueReq := httptest.NewRequest(http.MethodPost, "https://example.com/auth/login", nil)
	issueReq.Header.Set("X-Forwarded-Proto", "https")
	if err := mgr.IssueDeviceCookie(issueRec, issueReq, u.ID, 24*time.Hour); err != nil {
		t.Fatalf("IssueDeviceCookie: %v", err)
	}
	issuedCookie := issueRec.Result().Cookies()[0]

	// Confirm session works before clearing
	authReq := httptest.NewRequest(http.MethodGet, "https://example.com/me", nil)
	authReq.AddCookie(issuedCookie)
	if got, _, err := mgr.AuthenticateRequest(authReq); err != nil || got.ID != u.ID {
		t.Fatalf("expected AuthenticateRequest to succeed before clear, got (%+v, %v)", got, err)
	}

	// Clear cookie and delete session
	clearRec := httptest.NewRecorder()
	clearReq := httptest.NewRequest(http.MethodPost, "https://example.com/auth/logout", nil)
	clearReq.Header.Set("X-Forwarded-Proto", "https")
	clearReq.AddCookie(issuedCookie)
	mgr.ClearDeviceCookie(clearRec, clearReq)

	clearedCookies := clearRec.Result().Cookies()
	if len(clearedCookies) != 1 {
		t.Fatalf("expected 1 cleared cookie, got %d", len(clearedCookies))
	}
	cc := clearedCookies[0]
	if cc.Name != DeviceCookieName || cc.Value != "" || cc.MaxAge != -1 || !cc.Expires.Equal(time.Unix(0, 0).UTC()) || !cc.HttpOnly || cc.SameSite != http.SameSiteLaxMode || cc.Path != "/" || !cc.Secure {
		t.Fatalf("unexpected cleared cookie attributes: %+v", cc)
	}

	// Subsequent AuthenticateRequest with the old cookie must fail because session row was deleted
	if _, _, err := mgr.AuthenticateRequest(authReq); err == nil {
		t.Fatalf("expected AuthenticateRequest to fail after ClearDeviceCookie deleted session")
	}

	// Calling ClearDeviceCookie without an existing cookie should still emit expired cookie without error
	emptyRec := httptest.NewRecorder()
	emptyReq := httptest.NewRequest(http.MethodPost, "http://localhost/auth/logout", nil)
	mgr.ClearDeviceCookie(emptyRec, emptyReq)
	if len(emptyRec.Result().Cookies()) != 1 || emptyRec.Result().Cookies()[0].MaxAge != -1 || emptyRec.Result().Cookies()[0].Secure {
		t.Fatalf("unexpected cookie when clearing without prior cookie: %+v", emptyRec.Result().Cookies())
	}
}
