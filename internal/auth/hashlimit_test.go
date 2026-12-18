package auth

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/argon2"
)

// Regression for #34: new hashes use OWASP Argon2id parameters (19 MiB, t=2, p=1).
func TestHashPasswordUsesOWASPParams(t *testing.T) {
	h, err := HashPassword("correct-horse-battery-staple")
	if err != nil {
		t.Fatal(err)
	}
	if want := "$argon2id$v=19$m=19456,t=2,p=1$"; !strings.HasPrefix(h, want) {
		t.Fatalf("hash %q does not start with %q", h, want)
	}
}

// Regression for #34: hashes stored with the previous parameters (64 MiB, p=2) still verify.
func TestLegacyParamHashStillVerifies(t *testing.T) {
	salt := []byte("0123456789abcdef")
	key := argon2.IDKey([]byte("legacy-password-1"), salt, 2, 64*1024, 2, 32)
	legacy := fmt.Sprintf("$argon2id$v=%d$m=65536,t=2,p=2$%s$%s", argon2.Version,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key))

	if ok, err := VerifyPassword("legacy-password-1", legacy); err != nil || !ok {
		t.Fatalf("VerifyPassword(legacy) = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := VerifyPassword("wrong-password-1", legacy); err != nil || ok {
		t.Fatalf("VerifyPassword(legacy, wrong) = (%v, %v), want (false, nil)", ok, err)
	}

	mgr, d := setupAuthManager(t)
	if _, err := d.CreateAccountUser("olduser", "Old User", legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.AuthenticatePassword("olduser", "legacy-password-1"); err != nil {
		t.Fatalf("AuthenticatePassword(legacy) = %v", err)
	}
}

// Regression for #34: the limiter never runs more than `slots` fns at once.
func TestHashLimiterCapsConcurrency(t *testing.T) {
	l := newHashLimiter(2, 100, 10*time.Second)
	var cur, peak atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := l.do(func() {
				n := cur.Add(1)
				for {
					p := peak.Load()
					if n <= p || peak.CompareAndSwap(p, n) {
						break
					}
				}
				time.Sleep(5 * time.Millisecond)
				cur.Add(-1)
			})
			if err != nil {
				t.Errorf("do: %v", err)
			}
		}()
	}
	wg.Wait()
	if p := peak.Load(); p > 2 {
		t.Fatalf("peak concurrency %d, want <= 2", p)
	}
}

// Regression for #34: with every slot busy, callers beyond the queue (or past maxWait) get ErrBusy.
func TestHashLimiterSaturationReturnsBusy(t *testing.T) {
	l := newHashLimiter(1, 1, 500*time.Millisecond)
	hold, release := make(chan struct{}), make(chan struct{})
	go func() { _ = l.do(func() { close(hold); <-release }) }()
	<-hold

	// One caller may queue; it times out after maxWait.
	queued := make(chan error, 1)
	go func() { queued <- l.do(func() {}) }()
	for l.waiting.Load() != 1 {
		time.Sleep(time.Millisecond)
	}
	// Queue is full: the next caller is rejected immediately.
	if err := l.do(func() { t.Error("ran while saturated") }); !errors.Is(err, ErrBusy) {
		t.Fatalf("over-queue caller: got %v, want ErrBusy", err)
	}
	if err := <-queued; !errors.Is(err, ErrBusy) {
		t.Fatalf("queued caller past maxWait: got %v, want ErrBusy", err)
	}

	close(release)
	ran := false
	if err := l.do(func() { ran = true }); err != nil || !ran {
		t.Fatalf("after release: err=%v ran=%v", err, ran)
	}
}

// Regression for #34: RegisterAccount and AuthenticatePassword surface ErrBusy when saturated.
func TestManagerHashWorkReturnsBusyWhenSaturated(t *testing.T) {
	mgr, _ := setupAuthManager(t)
	if _, err := mgr.RegisterAccount("dave", "Dave", "password123", "", ""); err != nil {
		t.Fatal(err)
	}
	mgr.SetHashConcurrency(1, 0, time.Second)
	hold, release := make(chan struct{}), make(chan struct{})
	go func() { _ = mgr.hashLimit.do(func() { close(hold); <-release }) }()
	<-hold
	defer close(release)

	if _, err := mgr.RegisterAccount("erin", "Erin", "password123", "", ""); !errors.Is(err, ErrBusy) {
		t.Fatalf("RegisterAccount saturated: got %v, want ErrBusy", err)
	}
	if _, err := mgr.AuthenticatePassword("dave", "password123"); !errors.Is(err, ErrBusy) {
		t.Fatalf("AuthenticatePassword saturated: got %v, want ErrBusy", err)
	}
}
