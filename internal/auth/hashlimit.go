package auth

import (
	"errors"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

// Defaults for the global Argon2 work limiter. Each slot costs one Argon2id
// computation's memory (256 MiB for new hashes), held only while it runs.
const (
	DefaultHashSlots   = 4
	DefaultHashQueue   = 32
	DefaultHashMaxWait = 3 * time.Second

	// hashIdleRelease is how long hashing must stay idle before the freed Argon2
	// memory is handed back to the OS (Go otherwise keeps the peak resident).
	hashIdleRelease = 2 * time.Second
)

// ErrBusy indicates the password-hashing limiter is saturated; the caller should retry later.
var ErrBusy = errors.New("auth: server busy; try again shortly")

// hashLimiter bounds concurrent Argon2 work with a fixed number of slots and a
// bounded wait queue. Requests beyond slots+queue, or that wait longer than
// maxWait, fail fast with ErrBusy instead of piling up memory.
type hashLimiter struct {
	slots   chan struct{}
	queue   int64
	waiting atomic.Int64
	maxWait time.Duration

	mu       sync.Mutex
	inflight int
	idle     *time.Timer
	release  func() // returns freed memory to the OS; replaced in tests
	idleWait time.Duration
}

func newHashLimiter(slots, queue int, maxWait time.Duration) *hashLimiter {
	if slots < 1 {
		slots = 1
	}
	if queue < 0 {
		queue = 0
	}
	if maxWait <= 0 {
		maxWait = DefaultHashMaxWait
	}
	return &hashLimiter{slots: make(chan struct{}, slots), queue: int64(queue), maxWait: maxWait, release: debug.FreeOSMemory, idleWait: hashIdleRelease}
}

// do runs fn while holding a slot, or returns ErrBusy without running it.
func (l *hashLimiter) do(fn func()) error {
	select {
	case l.slots <- struct{}{}:
	default:
		if l.waiting.Add(1) > l.queue {
			l.waiting.Add(-1)
			return ErrBusy
		}
		t := time.NewTimer(l.maxWait)
		select {
		case l.slots <- struct{}{}:
			t.Stop()
			l.waiting.Add(-1)
		case <-t.C:
			l.waiting.Add(-1)
			return ErrBusy
		}
	}
	defer func() { <-l.slots }()
	l.begin()
	defer l.end()
	fn()
	return nil
}

func (l *hashLimiter) begin() {
	l.mu.Lock()
	l.inflight++
	if l.idle != nil {
		l.idle.Stop()
		l.idle = nil
	}
	l.mu.Unlock()
}

// end schedules a release once the last in-flight hash finishes and hashing then
// stays idle for hashIdleRelease, so a burst of logins triggers one release.
func (l *hashLimiter) end() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.inflight--
	if l.inflight > 0 || l.release == nil {
		return
	}
	var t *time.Timer
	t = time.AfterFunc(l.idleWait, func() {
		l.mu.Lock()
		fire := l.idle == t && l.inflight == 0
		if fire {
			l.idle = nil
		}
		release := l.release
		l.mu.Unlock()
		if fire {
			release()
		}
	})
	l.idle = t
}

// SetHashConcurrency replaces the Argon2 limiter: at most slots hashes run at once,
// at most queue callers wait (each up to maxWait), and the rest get ErrBusy.
// Call before serving requests.
func (m *Manager) SetHashConcurrency(slots, queue int, maxWait time.Duration) {
	m.hashLimit = newHashLimiter(slots, queue, maxWait)
}
