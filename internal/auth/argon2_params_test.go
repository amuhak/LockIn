package auth

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The production parameters (used outside test binaries) hash and verify.
func TestProductionArgon2Params(t *testing.T) {
	prod := argon2Params{memory: prodArgon2Memory, time: prodArgon2Time, threads: prodArgon2Threads}
	h, err := hashPasswordWith("correct horse battery", prod)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if want := "$argon2id$v=19$m=262144,t=2,p=4$"; !strings.HasPrefix(h, want) {
		t.Fatalf("hash %q lacks prefix %q", h, want)
	}
	if ok, err := VerifyPassword("correct horse battery", h); err != nil || !ok {
		t.Fatalf("verify = %v, %v", ok, err)
	}
	if ok, _ := VerifyPassword("wrong", h); ok {
		t.Fatal("wrong password verified")
	}
}

// A hash made with other parameters is replaced by a current one on the next login.
func TestLoginUpgradesOutdatedHash(t *testing.T) {
	mgr, d := setupAuthManager(t)
	old, err := hashPasswordWith("upgrade-password-1", argon2Params{memory: 8 * 1024, time: 1, threads: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateAccountUser("olduser", "Old", old); err != nil {
		t.Fatalf("CreateAccountUser: %v", err)
	}
	if !needsRehash(old) {
		t.Fatal("outdated hash not flagged")
	}

	if _, err := mgr.AuthenticatePassword("olduser", "wrong-password-1"); err == nil {
		t.Fatal("wrong password accepted")
	}
	if u, _ := d.GetUserByUsername("olduser"); *u.PasswordHash != old {
		t.Fatal("failed login must not touch the hash")
	}

	if _, err := mgr.AuthenticatePassword("olduser", "upgrade-password-1"); err != nil {
		t.Fatalf("login: %v", err)
	}
	u, _ := d.GetUserByUsername("olduser")
	if *u.PasswordHash == old || needsRehash(*u.PasswordHash) {
		t.Fatalf("hash not upgraded: %s", *u.PasswordHash)
	}
	if _, err := mgr.AuthenticatePassword("olduser", "upgrade-password-1"); err != nil {
		t.Fatalf("login after upgrade: %v", err)
	}
}

// Freed Argon2 memory is released once per idle period, never while hashing runs.
func TestHashLimiterReleasesMemoryWhenIdle(t *testing.T) {
	l := newHashLimiter(4, 8, time.Second)
	var releases atomic.Int32
	l.release = func() { releases.Add(1) }
	l.idleWait = 50 * time.Millisecond

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = l.do(func() { time.Sleep(20 * time.Millisecond) })
		}()
	}
	wg.Wait()
	if n := releases.Load(); n != 0 {
		t.Fatalf("released %d times before the idle wait elapsed", n)
	}
	time.Sleep(150 * time.Millisecond)
	if n := releases.Load(); n != 1 {
		t.Fatalf("want 1 release after a burst, got %d", n)
	}

	// New work cancels a pending release.
	_ = l.do(func() {})
	_ = l.do(func() {})
	time.Sleep(20 * time.Millisecond)
	_ = l.do(func() {})
	time.Sleep(150 * time.Millisecond)
	if n := releases.Load(); n != 2 {
		t.Fatalf("want 2 releases total, got %d", n)
	}
}
