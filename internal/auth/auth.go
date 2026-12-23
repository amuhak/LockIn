package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/amuhak/lockin/internal/db"
	"golang.org/x/crypto/argon2"
)

const (
	// DeviceCookieName is the HttpOnly signed session cookie identifying a participant device.
	DeviceCookieName = "lockin_sid"

	// PairCodeTTL is the validity window for a 6-character device-handoff code.
	PairCodeTTL = 5 * time.Minute

	pairCodeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	pairCodeLen      = 6
	pairMaxFailures  = 5

	roomTokenPrefix = "gr_live_"

	argon2KeyLen  uint32 = 32
	argon2SaltLen        = 16
)

// Argon2id parameters for new hashes: 256 MiB, t=2, p=4 (~200 ms per hash; between
// RFC 9106's 64 MiB and 2 GiB recommendations). Memory is only held while hashing:
// the limiter returns it to the OS once hashing goes idle. Each hash stores its own
// parameters, so older hashes still verify and are upgraded on the next login.
const (
	prodArgon2Time    uint32 = 2
	prodArgon2Memory  uint32 = 256 * 1024
	prodArgon2Threads uint8  = 4
)

var (
	argon2Time    = prodArgon2Time
	argon2Memory  = prodArgon2Memory
	argon2Threads = prodArgon2Threads
)

func init() {
	// Test binaries register many users (often under -race); use OWASP's minimum there.
	if testing.Testing() {
		argon2Time, argon2Memory, argon2Threads = 2, 19*1024, 1
	}
}

var (
	// ErrInvalidCookie indicates a missing, malformed, or tampered device cookie.
	ErrInvalidCookie = errors.New("auth: invalid or missing device cookie")

	// ErrInvalidPairCode indicates an unknown, wrong-room, already-used, or expired pair code.
	ErrInvalidPairCode = errors.New("auth: invalid or expired pair code")

	// ErrInvalidCredentials indicates an unknown username, missing password hash, or wrong password.
	ErrInvalidCredentials = errors.New("auth: invalid username or password")

	// ErrInvalidInviteCode indicates a missing or mismatched registration invite code.
	ErrInvalidInviteCode = errors.New("auth: invalid invite code")

	// ErrUsernameTaken indicates an attempt to register a username that already exists.
	ErrUsernameTaken = errors.New("auth: username already exists")

	// ErrDisplayNameTaken indicates a display name someone else in one of the user's rooms has.
	ErrDisplayNameTaken = errors.New("auth: someone in a room you joined already uses that display name; choose a different one")

	// ErrNoGuest indicates an upgrade without guest progress to keep (or already upgraded).
	ErrNoGuest = errors.New("auth: there is no guest progress on this device to keep; sign up on the device you first joined with")

	// ErrWeakAuthInput indicates a username, display name, or password failed validation rules.
	ErrWeakAuthInput = errors.New("auth: username or password validation failed")

	// ErrRateLimited indicates too many authentication or pairing attempts in the current window.
	ErrRateLimited = errors.New("auth: rate limit exceeded; try again shortly")
)

type pairEntry struct {
	roomID    string
	userID    string
	expiresAt time.Time
}

type rateBucket struct {
	hits   []time.Time
	window time.Duration
}

// Manager handles signed device cookies, short-lived device pairing codes, and bearer tokens.
type Manager struct {
	db          *db.DB
	secret      []byte
	mu          sync.Mutex
	pairCodes   map[string]pairEntry
	pairFails   map[string]int
	rateBuckets map[string]rateBucket
	nowFunc     func() time.Time
	hashLimit   *hashLimiter
	verifyCalls atomic.Int64 // password verifications run (test hook)
}

// NewManager initializes an auth Manager using the persisted server HMAC secret from SQLite.
func NewManager(database *db.DB) (*Manager, error) {
	if database == nil {
		return nil, errors.New("auth.NewManager: database must not be nil")
	}
	secret, err := database.GetOrCreateServerSecret()
	if err != nil {
		return nil, fmt.Errorf("auth.NewManager: %w", err)
	}
	return NewManagerWithSecret(database, secret)
}

// NewManagerWithSecret initializes an auth Manager with an explicit HMAC secret.
func NewManagerWithSecret(database *db.DB, secret []byte) (*Manager, error) {
	if database == nil {
		return nil, errors.New("auth.NewManagerWithSecret: database must not be nil")
	}
	if len(secret) < 16 {
		return nil, errors.New("auth.NewManagerWithSecret: secret must be at least 16 bytes")
	}
	secretCopy := make([]byte, len(secret))
	copy(secretCopy, secret)
	return &Manager{
		db:          database,
		secret:      secretCopy,
		pairCodes:   make(map[string]pairEntry),
		pairFails:   make(map[string]int),
		rateBuckets: make(map[string]rateBucket),
		nowFunc:     time.Now,
		hashLimit:   newHashLimiter(DefaultHashSlots, DefaultHashQueue, DefaultHashMaxWait),
	}, nil
}

// IssueDeviceCookie creates a 32-byte random device session, persists its SHA-256 hash
// in SQLite sessions, and writes an HMAC-signed HttpOnly lockin_sid cookie.
func (m *Manager) IssueDeviceCookie(w http.ResponseWriter, r *http.Request, userID string, ttl time.Duration) error {
	return m.IssueScopedDeviceCookie(w, r, userID, "", ttl)
}

// IssueScopedDeviceCookie is IssueDeviceCookie for a session valid only under
// /api/r/{roomScope}/ (a device paired into one room). Empty roomScope = full session.
func (m *Manager) IssueScopedDeviceCookie(w http.ResponseWriter, r *http.Request, userID, roomScope string, ttl time.Duration) error {
	if w == nil {
		return errors.New("auth.IssueDeviceCookie: ResponseWriter must not be nil")
	}
	if userID == "" {
		return errors.New("auth.IssueDeviceCookie: userID must not be empty")
	}
	if ttl <= 0 {
		return errors.New("auth.IssueDeviceCookie: ttl must be positive")
	}

	rawBytes := make([]byte, 32)
	if _, err := rand.Read(rawBytes); err != nil {
		return fmt.Errorf("auth.IssueDeviceCookie: rand: %w", err)
	}
	raw := base64.RawURLEncoding.EncodeToString(rawBytes)
	sig := m.sign(raw)
	tokenHash := HashToken(raw)

	expiresAt := m.nowFunc().Add(ttl)
	if err := m.db.CreateScopedSession(tokenHash, userID, roomScope, expiresAt.Unix()); err != nil {
		return fmt.Errorf("auth.IssueDeviceCookie: %w", err)
	}

	http.SetCookie(w, &http.Cookie{
		Name:     DeviceCookieName,
		Value:    raw + "." + sig,
		Path:     "/",
		Expires:  expiresAt,
		MaxAge:   int(ttl.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isSecureRequest(r),
	})
	return nil
}

// ClearDeviceCookie best-effort deletes the active session from SQLite and overwrites
// the lockin_sid cookie with an immediately expired cookie.
func (m *Manager) ClearDeviceCookie(w http.ResponseWriter, r *http.Request) {
	if r != nil {
		if c, err := r.Cookie(DeviceCookieName); err == nil {
			if raw, _, ok := strings.Cut(c.Value, "."); ok && raw != "" && m != nil && m.db != nil {
				_ = m.db.DeleteSession(HashToken(raw))
			}
		}
	}
	if w == nil {
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     DeviceCookieName,
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0),
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isSecureRequest(r),
	})
}

type argon2Params struct {
	memory  uint32
	time    uint32
	threads uint8
}

// HashPassword hashes password using Argon2id with the current parameters (16-byte salt,
// keyLen=32) and formats it as `$argon2id$v=19$m=<KiB>,t=<n>,p=<n>$<b64salt>$<b64hash>`.
func HashPassword(password string) (string, error) {
	return hashPasswordWith(password, argon2Params{memory: argon2Memory, time: argon2Time, threads: argon2Threads})
}

func hashPasswordWith(password string, p argon2Params) (string, error) {
	salt := make([]byte, argon2SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("auth.HashPassword: rand: %w", err)
	}
	hash := argon2.IDKey([]byte(password), salt, p.time, p.memory, p.threads, argon2KeyLen)
	b64Salt := base64.RawStdEncoding.EncodeToString(salt)
	b64Hash := base64.RawStdEncoding.EncodeToString(hash)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, p.memory, p.time, p.threads, b64Salt, b64Hash), nil
}

// needsRehash reports whether encodedHash was made with parameters other than the
// current ones (so the next successful login should re-hash it).
func needsRehash(encodedHash string) bool {
	p, _, _, err := parseArgon2idHash(encodedHash)
	return err == nil && (p.memory != argon2Memory || p.time != argon2Time || p.threads != argon2Threads)
}

// VerifyPassword verifies password against an encoded Argon2id PHC hash using constant-time comparison.
func VerifyPassword(password, encodedHash string) (bool, error) {
	params, salt, expectedHash, err := parseArgon2idHash(encodedHash)
	if err != nil {
		return false, err
	}
	computed := argon2.IDKey([]byte(password), salt, params.time, params.memory, params.threads, uint32(len(expectedHash)))
	if len(computed) != len(expectedHash) {
		return false, nil
	}
	return subtle.ConstantTimeCompare(computed, expectedHash) == 1, nil
}

func parseArgon2idHash(encodedHash string) (argon2Params, []byte, []byte, error) {
	parts := strings.Split(encodedHash, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return argon2Params{}, nil, nil, errors.New("auth.VerifyPassword: malformed argon2id hash")
	}

	verStr, ok := strings.CutPrefix(parts[2], "v=")
	if !ok {
		return argon2Params{}, nil, nil, errors.New("auth.VerifyPassword: missing version")
	}
	ver, err := strconv.Atoi(verStr)
	if err != nil || ver != argon2.Version {
		return argon2Params{}, nil, nil, errors.New("auth.VerifyPassword: unsupported argon2 version")
	}

	paramParts := strings.Split(parts[3], ",")
	if len(paramParts) != 3 {
		return argon2Params{}, nil, nil, errors.New("auth.VerifyPassword: malformed parameters")
	}
	memStr, okM := strings.CutPrefix(paramParts[0], "m=")
	timeStr, okT := strings.CutPrefix(paramParts[1], "t=")
	threadStr, okP := strings.CutPrefix(paramParts[2], "p=")
	if !okM || !okT || !okP {
		return argon2Params{}, nil, nil, errors.New("auth.VerifyPassword: malformed parameter keys")
	}

	mem64, errM := strconv.ParseUint(memStr, 10, 32)
	time64, errT := strconv.ParseUint(timeStr, 10, 32)
	thread64, errP := strconv.ParseUint(threadStr, 10, 8)
	if errM != nil || errT != nil || errP != nil || mem64 == 0 || time64 == 0 || thread64 == 0 {
		return argon2Params{}, nil, nil, errors.New("auth.VerifyPassword: invalid parameter values")
	}
	if mem64 > 1024*1024 || time64 > 64 {
		return argon2Params{}, nil, nil, errors.New("auth.VerifyPassword: parameter out of bounds")
	}

	salt, err := base64.RawStdEncoding.Strict().DecodeString(parts[4])
	if err != nil || len(salt) == 0 {
		return argon2Params{}, nil, nil, errors.New("auth.VerifyPassword: invalid salt encoding")
	}
	hash, err := base64.RawStdEncoding.Strict().DecodeString(parts[5])
	if err != nil || len(hash) == 0 || len(hash) > 1024 {
		return argon2Params{}, nil, nil, errors.New("auth.VerifyPassword: invalid hash encoding")
	}

	return argon2Params{
		memory:  uint32(mem64),
		time:    uint32(time64),
		threads: uint8(thread64),
	}, salt, hash, nil
}

// ValidateCredentialsInput normalizes and validates account registration fields.
func ValidateCredentialsInput(username, displayName, password string) (normUser, cleanDisplay string, err error) {
	trimmedUser := strings.TrimSpace(username)
	normUser = strings.ToLower(trimmedUser)
	if len(normUser) < 3 || len(normUser) > 32 {
		return "", "", fmt.Errorf("%w: username must be 3 to 32 characters", ErrWeakAuthInput)
	}
	for i := 0; i < len(normUser); i++ {
		c := normUser[i]
		isValid := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == '-'
		if !isValid {
			return "", "", fmt.Errorf("%w: username contains invalid characters", ErrWeakAuthInput)
		}
	}

	cleanDisplay = strings.TrimSpace(displayName)
	if cleanDisplay == "" {
		cleanDisplay = trimmedUser
	}
	if !utf8.ValidString(cleanDisplay) {
		return "", "", fmt.Errorf("%w: display name must be valid UTF-8", ErrWeakAuthInput)
	}
	runeCount := utf8.RuneCountInString(cleanDisplay)
	if runeCount < 1 || runeCount > 40 {
		return "", "", fmt.Errorf("%w: display name must be 1 to 40 characters", ErrWeakAuthInput)
	}
	for _, r := range cleanDisplay {
		if unicode.IsControl(r) || r == '<' || r == '>' {
			return "", "", fmt.Errorf("%w: display name contains disallowed characters", ErrWeakAuthInput)
		}
	}

	if len(password) < 8 || len(password) > 128 {
		return "", "", fmt.Errorf("%w: password must be 8 to 128 bytes", ErrWeakAuthInput)
	}

	return normUser, cleanDisplay, nil
}

// RegisterAccount verifies an optional invite code, validates inputs, hashes the password
// with Argon2id, and creates a durable non-guest user account.
func (m *Manager) RegisterAccount(username, displayName, password, inviteCode, requiredInviteCode string) (*db.User, error) {
	normUser, cleanDisplay, hash, err := m.prepareAccount(username, displayName, password, inviteCode, requiredInviteCode)
	if err != nil {
		return nil, err
	}
	user, err := m.db.CreateAccountUser(normUser, cleanDisplay, hash)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			return nil, ErrUsernameTaken
		}
		return nil, fmt.Errorf("auth.RegisterAccount: %w", err)
	}
	return user, nil
}

// UpgradeGuest is RegisterAccount for a guest who keeps their user ID and so their progress.
// An empty displayName keeps the guest's name.
func (m *Manager) UpgradeGuest(guest *db.User, username, displayName, password, inviteCode, requiredInviteCode string) (*db.User, error) {
	if guest == nil || !guest.IsGuest {
		return nil, ErrNoGuest
	}
	if strings.TrimSpace(displayName) == "" {
		displayName = guest.DisplayName
	}
	normUser, cleanDisplay, hash, err := m.prepareAccount(username, displayName, password, inviteCode, requiredInviteCode)
	if err != nil {
		return nil, err
	}
	user, err := m.db.UpgradeGuest(guest.ID, normUser, cleanDisplay, hash)
	switch {
	case err == nil:
		return user, nil
	case errors.Is(err, db.ErrConflict):
		return nil, ErrUsernameTaken
	case errors.Is(err, db.ErrDisplayNameTaken):
		return nil, ErrDisplayNameTaken
	case errors.Is(err, sql.ErrNoRows):
		return nil, ErrNoGuest
	default:
		return nil, fmt.Errorf("auth.UpgradeGuest: %w", err)
	}
}

// prepareAccount checks the invite code and credentials and hashes the password.
func (m *Manager) prepareAccount(username, displayName, password, inviteCode, requiredInviteCode string) (normUser, cleanDisplay, hash string, err error) {
	if requiredInviteCode != "" {
		gotSum := sha256.Sum256([]byte(strings.TrimSpace(inviteCode)))
		wantSum := sha256.Sum256([]byte(requiredInviteCode))
		if subtle.ConstantTimeCompare(gotSum[:], wantSum[:]) != 1 {
			return "", "", "", ErrInvalidInviteCode
		}
	}

	normUser, cleanDisplay, err = ValidateCredentialsInput(username, displayName, password)
	if err != nil {
		return "", "", "", err
	}
	if limErr := m.hashLimit.do(func() { hash, err = HashPassword(password) }); limErr != nil {
		return "", "", "", limErr
	}
	if err != nil {
		return "", "", "", err
	}
	return normUser, cleanDisplay, hash, nil
}

// AuthenticatePassword verifies a registered user's username and password.
func (m *Manager) AuthenticatePassword(username, password string) (*db.User, error) {
	normUser := strings.ToLower(strings.TrimSpace(username))
	if normUser == "" || password == "" {
		return nil, ErrInvalidCredentials
	}

	user, err := m.db.GetUserByUsername(normUser)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("auth.AuthenticatePassword: %w", err)
	}
	// Unknown users and users without a password hash still pay for one Argon2id
	// verification (against a dummy hash, through the same limiter) so response time
	// does not reveal which usernames exist.
	known := err == nil && user.PasswordHash != nil
	encoded := dummyPasswordHash()
	if known {
		encoded = *user.PasswordHash
	}

	var ok bool
	if limErr := m.hashLimit.do(func() {
		m.verifyCalls.Add(1)
		ok, err = VerifyPassword(password, encoded)
	}); limErr != nil {
		return nil, limErr
	}
	if !known || err != nil || !ok {
		return nil, ErrInvalidCredentials
	}
	if needsRehash(encoded) {
		// Best effort: a busy limiter or a failed write just retries on the next login.
		var fresh string
		var hErr error
		if m.hashLimit.do(func() { fresh, hErr = HashPassword(password) }) == nil && hErr == nil {
			if uErr := m.db.UpdatePasswordHash(user.ID, encoded, fresh); uErr == nil {
				user.PasswordHash = &fresh
			} else {
				log.Printf("lockin: upgrade password hash for %s: %v", user.ID, uErr)
			}
		}
	}
	return user, nil
}

var (
	dummyHashOnce sync.Once
	dummyHash     string
)

// dummyPasswordHash returns a fixed Argon2id hash (current params) of a random secret,
// generated once per process. It never matches any password a client can submit.
func dummyPasswordHash() string {
	dummyHashOnce.Do(func() {
		secret := make([]byte, 32)
		_, _ = rand.Read(secret)
		dummyHash, _ = HashPassword(hex.EncodeToString(secret))
	})
	return dummyHash
}

// AuthenticateRequest validates the lockin_sid cookie HMAC in constant time and resolves
// the active session user from SQLite, returning the user and session token hash.
// Room-scoped (pair-claimed) sessions authenticate only for /api/r/{their room}/ requests.
func (m *Manager) AuthenticateRequest(r *http.Request) (*db.User, string, error) {
	if r == nil {
		return nil, "", ErrInvalidCookie
	}
	c, err := r.Cookie(DeviceCookieName)
	if err != nil {
		return nil, "", ErrInvalidCookie
	}

	raw, sig, ok := strings.Cut(c.Value, ".")
	if !ok || raw == "" || sig == "" {
		return nil, "", ErrInvalidCookie
	}

	expectedSig := m.sign(raw)
	if len(sig) != len(expectedSig) || subtle.ConstantTimeCompare([]byte(sig), []byte(expectedSig)) != 1 {
		return nil, "", ErrInvalidCookie
	}

	tokenHash := HashToken(raw)
	user, scope, err := m.db.GetUserAndScopeBySessionHash(tokenHash, m.nowFunc().Unix())
	if err != nil {
		return nil, "", fmt.Errorf("auth.AuthenticateRequest: %w", err)
	}
	// A pair-claimed session acts only inside its room. Enforced here so every handler
	// (including /api/me, /api/rooms*, mastery) sees it as signed out elsewhere.
	if scope != "" && !(strings.HasPrefix(r.URL.Path, "/api/r/") && r.PathValue("id") == scope) {
		return nil, "", ErrInvalidCookie
	}
	return user, tokenHash, nil
}

// CreatePairCode issues a single-use 6-character unambiguous alphanumeric code valid for 5 minutes for roomID/userID.
func (m *Manager) CreatePairCode(roomID, userID string) (string, int64, error) {
	if roomID == "" || userID == "" {
		return "", 0, errors.New("auth.CreatePairCode: roomID and userID are required")
	}

	now := m.now()
	expiresAt := now.Add(PairCodeTTL)

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.pairCodes == nil {
		m.pairCodes = make(map[string]pairEntry)
	}
	m.pruneExpiredLocked(now)

	var code string
	var key string
	found := false
	for i := 0; i < 32; i++ {
		candidate, err := generatePairCode()
		if err != nil {
			return "", 0, fmt.Errorf("auth.CreatePairCode: rand: %w", err)
		}
		candidateKey := pairKey(roomID, candidate)
		if _, exists := m.pairCodes[candidateKey]; !exists {
			code = candidate
			key = candidateKey
			found = true
			break
		}
	}
	if !found {
		return "", 0, errors.New("auth.CreatePairCode: unable to allocate unique pair code")
	}

	m.pairCodes[key] = pairEntry{
		roomID:    roomID,
		userID:    userID,
		expiresAt: expiresAt,
	}
	return code, expiresAt.Unix(), nil
}

func generatePairCode() (string, error) {
	alphabetMax := big.NewInt(int64(len(pairCodeAlphabet)))
	var buf [pairCodeLen]byte
	for i := 0; i < pairCodeLen; i++ {
		n, err := rand.Int(rand.Reader, alphabetMax)
		if err != nil {
			return "", err
		}
		buf[i] = pairCodeAlphabet[n.Int64()]
	}
	return string(buf[:]), nil
}

// ClaimPairCode atomically consumes a single-use 6-character code for roomID and returns its userID.
func (m *Manager) ClaimPairCode(roomID, code string) (string, error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	if roomID == "" || code == "" {
		return "", ErrInvalidPairCode
	}

	key := pairKey(roomID, code)
	now := m.now()

	m.mu.Lock()
	defer m.mu.Unlock()

	entry, ok := m.pairCodes[key]
	if !ok {
		m.recordPairFailureLocked(roomID)
		return "", ErrInvalidPairCode
	}
	// Delete immediately so each code is strictly single-use even if expired.
	delete(m.pairCodes, key)

	if entry.roomID != roomID || now.After(entry.expiresAt) {
		m.recordPairFailureLocked(roomID)
		return "", ErrInvalidPairCode
	}
	if m.pairFails != nil {
		delete(m.pairFails, roomID)
	}
	return entry.userID, nil
}

// ClaimPairCodeWithLimit enforces a per-IP sliding-window rate limit before claiming a pair code.
func (m *Manager) ClaimPairCodeWithLimit(roomID, code, clientIP string) (string, error) {
	if clientIP != "" && !m.AllowRate("pair:"+roomID+":"+clientIP, 10, time.Minute) {
		return "", ErrRateLimited
	}
	return m.ClaimPairCode(roomID, code)
}

// AllowRate enforces a thread-safe sliding-window rate limit for key.
func (m *Manager) AllowRate(key string, limit int, window time.Duration) bool {
	if key == "" || limit <= 0 || window <= 0 {
		return false
	}
	now := m.now()
	cutoff := now.Add(-window)

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.rateBuckets == nil {
		m.rateBuckets = make(map[string]rateBucket)
	}
	m.pruneStaleRatesLocked(now, key)

	bucket := m.rateBuckets[key]
	kept := bucket.hits[:0]
	for _, ts := range bucket.hits {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= limit {
		if len(kept) == 0 {
			delete(m.rateBuckets, key)
		} else {
			m.rateBuckets[key] = rateBucket{hits: kept, window: window}
		}
		return false
	}
	kept = append(kept, now)
	m.rateBuckets[key] = rateBucket{hits: kept, window: window}
	return true
}

func (m *Manager) recordPairFailureLocked(roomID string) {
	if m.pairFails == nil {
		m.pairFails = make(map[string]int)
	}
	m.pairFails[roomID]++
	if m.pairFails[roomID] >= pairMaxFailures {
		for k, e := range m.pairCodes {
			if e.roomID == roomID {
				delete(m.pairCodes, k)
			}
		}
		delete(m.pairFails, roomID)
	}
}

func (m *Manager) pruneStaleRatesLocked(now time.Time, skipKey string) {
	for k, b := range m.rateBuckets {
		if k == skipKey {
			continue
		}
		if len(b.hits) == 0 {
			delete(m.rateBuckets, k)
			continue
		}
		cutoff := now.Add(-b.window)
		anyActive := false
		for _, ts := range b.hits {
			if ts.After(cutoff) {
				anyActive = true
				break
			}
		}
		if !anyActive {
			delete(m.rateBuckets, k)
		}
	}
}

func (m *Manager) now() time.Time {
	if m != nil && m.nowFunc != nil {
		return m.nowFunc()
	}
	return time.Now()
}

func (m *Manager) pruneExpiredLocked(now time.Time) {
	for k, entry := range m.pairCodes {
		if now.After(entry.expiresAt) {
			delete(m.pairCodes, k)
		}
	}
}

func (m *Manager) sign(raw string) string {
	mac := hmac.New(sha256.New, m.secret)
	mac.Write([]byte(raw))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func pairKey(roomID, code string) string {
	return roomID + ":" + code
}

func isSecureRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// GenerateRoomToken generates a scoped agent bearer token ("gr_live_" + 32 hex chars)
// along with its SHA-256 hex digest for storage in rooms.agent_token_hash.
func GenerateRoomToken() (raw string, hash string, err error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", "", fmt.Errorf("auth.GenerateRoomToken: rand: %w", err)
	}
	raw = roomTokenPrefix + hex.EncodeToString(b)
	return raw, HashToken(raw), nil
}

// HashToken returns the lowercase hexadecimal SHA-256 digest of raw.
func HashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// VerifyBearer extracts an Authorization: Bearer token and compares its SHA-256 digest
// against expectedHash in constant time.
func VerifyBearer(r *http.Request, expectedHash string) bool {
	if r == nil || expectedHash == "" {
		return false
	}
	header := r.Header.Get("Authorization")
	scheme, rest, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	tok := strings.TrimSpace(rest)
	if tok == "" {
		return false
	}
	actualHash := HashToken(tok)
	return len(actualHash) == len(expectedHash) &&
		subtle.ConstantTimeCompare([]byte(actualHash), []byte(expectedHash)) == 1
}
