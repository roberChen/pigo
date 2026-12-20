// This file tests the two hostclient additions that close the attach races:
// the opt-in event-delivery barrier (FlushEvents) and the capability-gated
// client.detach handshake Close performs so ownership is released before the
// socket is torn down.
package hostclient

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi/legacy"
)

// TestFlushEventsDeliversQueuedEventsBeforeReturning pins the barrier itself:
// Prompt returning does not imply the turn's deltas and turn_end have been
// rendered (they travel through the dispatcher queue), while FlushEvents does.
func TestFlushEventsDeliversQueuedEventsBeforeReturning(t *testing.T) {
	dir := startHost(t, &scriptedFactory{reply: "abcdef"})
	c := connect(t, dir)

	var mu sync.Mutex
	var types []string
	c.OnEvent(hostapi.EventSession, func(env hostapi.Envelope) {
		var ev hostapi.SessionEvent
		if env.DecodeParams(&ev) != nil {
			return
		}
		mu.Lock()
		types = append(types, ev.Type)
		mu.Unlock()
	})

	sid, err := c.CreateSession(t.TempDir(), "", "")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := c.Prompt(context.Background(), sid.ID, "q"); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), edgeTimeout)
	defer cancel()
	if err := c.FlushEvents(ctx); err != nil {
		t.Fatalf("FlushEvents: %v", err)
	}
	// Immediately after the barrier returns, every event the turn produced must
	// already have run through its subscriber — no polling needed.
	mu.Lock()
	got := append([]string(nil), types...)
	mu.Unlock()
	if len(got) != 3 {
		t.Fatalf("events delivered at FlushEvents return = %q, want 3 (two deltas + turn_end)", got)
	}
	if got[len(got)-1] != hostapi.SessionEventTurnEnd {
		t.Fatalf("event order = %q, want turn_end last", got)
	}
}

// TestFlushEventsRespectsContextWhenCallbackBlocks proves the barrier is still
// opt-in and bounded: a wedged subscriber does not stall Prompt, and a caller
// that flushes with a deadline gets context.DeadlineExceeded instead of hanging.
func TestFlushEventsRespectsContextWhenCallbackBlocks(t *testing.T) {
	dir := startHost(t, &scriptedFactory{reply: "abcdef"})
	c := connect(t, dir)

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	c.OnEvent(hostapi.EventSession, func(hostapi.Envelope) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
	})

	sid, err := c.CreateSession(t.TempDir(), "", "")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// Prompt must return even though the dispatcher is (about to be) parked in
	// the subscriber: the barrier is opt-in, not a global response wait.
	if _, err := c.Prompt(context.Background(), sid.ID, "q"); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(edgeTimeout):
		t.Fatal("the blocking subscriber was never entered")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := c.FlushEvents(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("FlushEvents while a subscriber blocks = %v, want context.DeadlineExceeded", err)
	}
}

// rawDetachHost starts a hand-rolled host that answers hello (optionally
// advertising the detach capability), session.create and client.detach, and
// records every method it received.
func rawDetachHost(t *testing.T, advertise bool) (dir string, methods func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	dir, _ = startRawHost(t, func(rc *rawConn) {
		for {
			env, err := rc.read()
			if err != nil {
				return
			}
			mu.Lock()
			seen = append(seen, env.Method)
			mu.Unlock()
			switch env.Method {
			case hostapi.MethodHello:
				hello := hostapi.HelloResult{Version: hostapi.Version, PID: 1, Started: time.Now()}
				if advertise {
					hello.Capabilities = []string{hostapi.CapabilityClientDetach}
				}
				_ = rc.send(map[string]any{"id": env.ID, "result": hello})
			case hostapi.MethodSessionCreate:
				_ = rc.send(map[string]any{
					"id":     env.ID,
					"result": hostapi.SessionCreateResult{Session: hostapi.SessionInfo{ID: "s1"}},
				})
			case hostapi.MethodClientDetach:
				_ = rc.send(map[string]any{"id": env.ID, "result": hostapi.ClientDetachResult{OK: true, Detached: 1}})
			}
		}
	})
	return dir, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

func containsMethod(methods []string, want string) bool {
	for _, m := range methods {
		if m == want {
			return true
		}
	}
	return false
}

// TestCloseSendsClientDetachWhenCapabilityAdvertised proves the client half of
// the handshake: a host that advertised client.detach and a connection that
// claimed session state receive the detach request before Close tears the
// socket down.
func TestCloseSendsClientDetachWhenCapabilityAdvertised(t *testing.T) {
	dir, methods := rawDetachHost(t, true)
	c, err := dial(t, Options{Dir: dir, Token: "t", Client: "test", CallTimeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if _, err := c.CreateSession(t.TempDir(), "", ""); err != nil {
		t.Fatalf("create: %v", err)
	}
	start := time.Now()
	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Close took %v with an answering host", d)
	}
	if got := methods(); !containsMethod(got, hostapi.MethodClientDetach) {
		t.Fatalf("methods seen by host = %v, want a %s before Close returned", got, hostapi.MethodClientDetach)
	}
}

// TestCloseSkipsDetachWhenHostLacksCapability covers the rolling-upgrade side:
// an older host that omits the capability must not receive client.detach (it
// would answer CodeMethodNotFound), and Close still succeeds via the plain
// socket-close path.
func TestCloseSkipsDetachWhenHostLacksCapability(t *testing.T) {
	dir, methods := rawDetachHost(t, false)
	c, err := dial(t, Options{Dir: dir, Token: "t", Client: "test", CallTimeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if _, err := c.CreateSession(t.TempDir(), "", ""); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if got := methods(); containsMethod(got, hostapi.MethodClientDetach) {
		t.Fatalf("client sent %s to a host without the capability (methods=%v)", hostapi.MethodClientDetach, got)
	}
}

// TestCloseSynchronouslyReleasesOwnershipForResume is the #10 race at the
// client boundary: closing the owning connection and immediately resuming the
// session from a new connection must not fail with "session is attached to
// another client". Repeating it exercises the scheduling interleavings that
// used to make the old code flaky.
func TestCloseSynchronouslyReleasesOwnershipForResume(t *testing.T) {
	dir := startHost(t, &scriptedFactory{reply: "hello"})
	for i := 0; i < 10; i++ {
		c1, err := Connect(Options{Dir: dir, Client: "first"})
		if err != nil {
			t.Fatalf("iteration %d: connect: %v", i, err)
		}
		sid, err := c1.CreateSession(t.TempDir(), "", "")
		if err != nil {
			t.Fatalf("iteration %d: create: %v", i, err)
		}
		if _, err := c1.Prompt(context.Background(), sid.ID, "q"); err != nil {
			t.Fatalf("iteration %d: prompt: %v", i, err)
		}
		if err := c1.Close(); err != nil {
			t.Fatalf("iteration %d: close: %v", i, err)
		}

		c2, err := Connect(Options{Dir: dir, Client: "second"})
		if err != nil {
			t.Fatalf("iteration %d: reconnect: %v", i, err)
		}
		rr, err := c2.Resume(sid.ID)
		if err != nil {
			_ = c2.Close()
			t.Fatalf("iteration %d: immediate resume after Close failed: %v", i, err)
		}
		if rr.Session.ID != sid.ID || len(rr.Messages) != 2 {
			_ = c2.Close()
			t.Fatalf("iteration %d: resumed %q with %d messages, want %q with 2", i, rr.Session.ID, len(rr.Messages), sid.ID)
		}
		if err := c2.Close(); err != nil {
			t.Fatalf("iteration %d: close second: %v", i, err)
		}
	}
}
