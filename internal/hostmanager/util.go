// This file holds the small shared helpers of the host manager.
package hostmanager

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"

	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/hostapi"
)

// recoverGoroutine turns a panic in one of the manager's background goroutines
// into a diagnostic instead of a process exit (TC-LIFE-006). A front-end is
// calling us over a socket; a panic in a finalizer or a debounce timer must not
// take the host (and every other session) down with it.
//
// The recovered value is recorded as one bounded line on the host's diagnostic
// writer, which is where operator-facing detail belongs. Nothing about the
// panic — not its value, not the stack — is ever returned to a client: the wire
// only carries the sanitized errors the caller builds itself (§4.9.14).
//
// It must be deferred directly by the goroutine that should survive:
//
//	go func() { defer recoverGoroutine("event-pump", sessionID); ... }()
//
// A sequence of steps that must all run (rather than a whole goroutine) uses
// isolate instead.
func recoverGoroutine(scope, sessionID string) {
	if r := recover(); r != nil {
		logPanic(scope, sessionID, r)
	}
}

// logPanic records one recovered panic on the diagnostic sink. diag.Diagf is
// the process sink the manager already reports to; the session id (when known)
// attributes the line and scope names the goroutine.
func logPanic(scope, sessionID string, r any) {
	if sessionID != "" {
		diag.Diagf("hostmanager: %s goroutine panicked (session %s): %s\n%s",
			scope, sessionID, panicValue(r), shortStack())
		return
	}
	diag.Diagf("hostmanager: %s goroutine panicked: %s\n%s", scope, panicValue(r), shortStack())
}

// isolate runs fn, turning a panic into a diagnostic line. It is how a sequence
// of teardown steps guarantees that one failing step neither takes the process
// down nor skips the steps after it (TC-LIFE-006).
func isolate(scope, sessionID string, fn func()) {
	defer recoverGoroutine(scope, sessionID)
	fn()
}

// panicValue renders a recovered panic value without ever panicking again (a
// panicking String() on a recovered value would be unrecoverable).
func panicValue(r any) (s string) {
	defer func() {
		if recover() != nil {
			s = "unprintable panic value"
		}
	}()
	return fmt.Sprintf("%v", r)
}

// shortStack bounds the diagnostic stack trace so a deep panic cannot flood the
// host log.
func shortStack() string {
	const maxBytes = 4 << 10
	stack := debug.Stack()
	if len(stack) > maxBytes {
		return string(stack[:maxBytes]) + "\n…"
	}
	return string(stack)
}

// mustJSON encodes a value that is known to be encodable (the wire DTOs are
// value structs). An encoding failure degrades to an empty object rather than
// dropping a frame or panicking the pump.
func mustJSON(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil || !json.Valid(raw) {
		return json.RawMessage("{}")
	}
	return raw
}

// newID returns a random lowercase hex id of n random bytes (2n characters).
func newID(n int) string {
	if n <= 0 {
		n = 16
	}
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		// crypto/rand failing is unreachable on a healthy host; a
		// non-empty fallback keeps ids unique enough not to collide.
		return hex.EncodeToString([]byte("pigo-fallback-id"))
	}
	return hex.EncodeToString(buf)
}

// cloneStrings returns a copy of list, never nil (an empty DTO list serializes
// as [] rather than null, §4.9 item 10).
func cloneStrings(list []string) []string {
	out := make([]string, len(list))
	copy(out, list)
	return out
}

// idCounter is the monotonic part of the session-id guard: two creations in the
// same microsecond must not produce the same id (§6.1).
type idCounter struct {
	last atomic.Int64
}

// next returns a strictly increasing microsecond timestamp.
func (c *idCounter) next(nowMicro int64) int64 {
	for {
		last := c.last.Load()
		next := nowMicro
		if next <= last {
			next = last + 1
		}
		if c.last.CompareAndSwap(last, next) {
			return next
		}
	}
}

// keyedGate serializes work that shares a key, so a concurrent idempotent retry
// waits for the attempt in flight and then observes its idempotency row instead
// of racing it into a duplicate session.create assembly or a duplicate
// session.prompt submit (§4.6).
//
// It is a leaf lock: the caller must not hold Manager.mu or Session.idemMu
// while acquiring it, and must hold nothing while a host call runs under it.
type keyedGate struct {
	mu      sync.Mutex
	flights map[string]*keyedFlight
}

// keyedFlight is the per-key token plus a reference count so the entry is
// dropped once nobody holds or waits on it (the gate never grows unbounded).
type keyedFlight struct {
	token chan struct{} // buffered 1: send to acquire, receive to release
	refs  int           // holders + waiters
}

// acquire blocks until key is free or ctx is done, and returns the release func.
// The release func is idempotent.
func (g *keyedGate) acquire(ctx context.Context, key string) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	g.mu.Lock()
	if g.flights == nil {
		g.flights = make(map[string]*keyedFlight)
	}
	f, ok := g.flights[key]
	if !ok {
		f = &keyedFlight{token: make(chan struct{}, 1)}
		g.flights[key] = f
	}
	f.refs++
	g.mu.Unlock()

	select {
	case f.token <- struct{}{}:
	case <-ctx.Done():
		g.dropRef(key, f)
		return nil, hostapi.NewError(hostapi.ErrCodeCancelled,
			"the request was cancelled while waiting for an in-flight operation")
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			<-f.token
			g.dropRef(key, f)
		})
	}, nil
}

// dropRef releases one reference to the flight, deleting it once nobody holds
// or waits on it.
func (g *keyedGate) dropRef(key string, f *keyedFlight) {
	g.mu.Lock()
	f.refs--
	if f.refs == 0 && g.flights[key] == f {
		delete(g.flights, key)
	}
	g.mu.Unlock()
}
