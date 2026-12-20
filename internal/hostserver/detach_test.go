// This file tests the client.detach handshake: the handshake advertises the
// capability, detaching releases owned and observed sessions synchronously so
// another connection can resume immediately (the #10/#7 race), and a detached
// connection refuses further work without disturbing sessions a new owner has
// already adopted.
package hostserver

import (
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi/legacy"
)

// TestHelloAdvertisesClientDetach pins the capability negotiation the client
// keys its Close handshake off: a host that implements client.detach says so in
// its hello reply.
func TestHelloAdvertisesClientDetach(t *testing.T) {
	fx := newFixture(t, newScriptFactory())
	lc := newLineConn(t, fx)
	resp := lc.handshake(fx.token)
	if resp.Error != nil {
		t.Fatalf("hello failed: %v", resp.Error)
	}
	var hello hostapi.HelloResult
	if err := resp.DecodeResult(&hello); err != nil {
		t.Fatalf("decode hello: %v", err)
	}
	if !hello.HasCapability(hostapi.CapabilityClientDetach) {
		t.Fatalf("hello capabilities = %v, want %q", hello.Capabilities, hostapi.CapabilityClientDetach)
	}
}

// TestClientDetachReleasesOwnershipForImmediateResume reproduces the #10/#7
// ownership race deterministically: a connection detaches explicitly (the
// client.detach handshake), and the very next resume from another connection
// must see the session as unowned instead of failing with CodeForbidden.
//
// The fixture's resume runs on the same goroutine as the detach reply, so there
// is no timing window: without the server releasing ownership before the detach
// reply, the immediate resume would always observe the old owner.
func TestClientDetachReleasesOwnershipForImmediateResume(t *testing.T) {
	f := newScriptFactory()
	f.echo = true
	fx := newFixture(t, f)

	c1 := fx.dial(t)
	sid := decodeResult[hostapi.SessionCreateResult](t,
		c1.mustCall(hostapi.MethodSessionCreate, hostapi.SessionCreateParams{Cwd: t.TempDir()})).Session.ID
	res := decodeResult[hostapi.PromptResult](t,
		c1.mustCall(hostapi.MethodPrompt, hostapi.PromptParams{SessionID: sid, Text: "hi"}))
	if res.Text != "echo:hi" {
		t.Fatalf("first turn = %q, want echo:hi", res.Text)
	}
	// Drain the first turn's legitimate session events; only events emitted by
	// the detach are under test below.
	c1.drainSessionEvents()

	detach := decodeResult[hostapi.ClientDetachResult](t,
		c1.mustCall(hostapi.MethodClientDetach, hostapi.ClientDetachParams{Reason: "closed by client"}))
	if !detach.OK || detach.Detached != 1 || detach.Watching != 0 {
		t.Fatalf("detach result = %+v, want OK with one owned session released", detach)
	}

	// No session_closed frame may reach the connection that just let the session
	// go: attach would render it as a confusing "session closed" line before its
	// own detach line. A round-trip on the same socket (the detached connection
	// answers with an error, which is still a reply) is the barrier: any event
	// emitted before the detach reply would already have been read and queued.
	expectError(t, c1.mustCall(hostapi.MethodServerStatus, nil), hostapi.CodeUnavailable)
	if envs := c1.allEvents(); len(envs) != 0 {
		t.Fatalf("detaching connection received events: %+v", envs)
	}

	// The detached connection refuses new session work.
	expectError(t, c1.mustCall(hostapi.MethodPrompt, hostapi.PromptParams{SessionID: sid, Text: "again"}), hostapi.CodeUnavailable)

	// The immediate resume from a fresh connection succeeds and replays history.
	c2 := fx.dial(t)
	rr := decodeResult[hostapi.SessionResumeResult](t,
		c2.mustCall(hostapi.MethodSessionResume, hostapi.SessionResumeParams{ID: sid}))
	if rr.Session.ID != sid {
		t.Fatalf("resumed %q, want %q", rr.Session.ID, sid)
	}
	if len(rr.Messages) != 2 {
		t.Fatalf("resume replayed %d messages, want 2", len(rr.Messages))
	}
}

// TestClientDetachIdempotentAndReleasesWatchers covers the other half of the
// release: an owned session is released without interrupting its running turn,
// a read-only observer can then attach and detach independently, and a repeated
// detach is a harmless no-op.
func TestClientDetachIdempotentAndReleasesWatchers(t *testing.T) {
	f := newScriptFactory()
	f.hold = make(chan struct{})
	f.echo = true
	fx := newFixture(t, f)

	owner := fx.dial(t)
	sid := decodeResult[hostapi.SessionCreateResult](t,
		owner.mustCall(hostapi.MethodSessionCreate, hostapi.SessionCreateParams{Cwd: t.TempDir()})).Session.ID
	go func() {
		_, _ = owner.call(hostapi.MethodPrompt, hostapi.PromptParams{SessionID: sid, Text: "long"})
	}()
	waitFor(t, 10*time.Second, "the turn to start", func() bool { return isRunning(fx, sid) })

	// Detach the owner while its turn runs: the turn keeps going (the host owns
	// it) and the session becomes ownerless rather than closed.
	own := decodeResult[hostapi.ClientDetachResult](t,
		owner.mustCall(hostapi.MethodClientDetach, nil))
	if !own.OK || own.Detached != 1 || own.Watching != 0 {
		t.Fatalf("owner detach = %+v, want OK with the owned session released", own)
	}
	if fx.srv.ownerOf(sid) != nil {
		t.Fatal("owner detach left the session attached")
	}
	if !isRunning(fx, sid) {
		t.Fatal("owner detach interrupted the running turn")
	}
	// A repeated detach from the owner reports nothing left to release.
	again := decodeResult[hostapi.ClientDetachResult](t,
		owner.mustCall(hostapi.MethodClientDetach, hostapi.ClientDetachParams{Reason: "again"}))
	if !again.OK || again.Watching != 0 || again.Detached != 0 {
		t.Fatalf("repeated detach = %+v, want an idempotent empty release", again)
	}

	// A second connection can now observe the ownerless running turn.
	observer := fx.dial(t)
	obs := decodeResult[hostapi.SessionResumeResult](t,
		observer.mustCall(hostapi.MethodSessionResume, hostapi.SessionResumeParams{ID: sid}))
	if !obs.Session.Running {
		t.Fatal("observer did not attach to the running turn")
	}
	det := decodeResult[hostapi.ClientDetachResult](t,
		observer.mustCall(hostapi.MethodClientDetach, nil))
	if !det.OK || det.Watching != 1 || det.Detached != 0 {
		t.Fatalf("observer detach = %+v, want OK with one watch released", det)
	}
	if !isRunning(fx, sid) {
		t.Fatal("detaching the observer interrupted the running turn")
	}

	close(f.hold)
	waitFor(t, 10*time.Second, "the orphaned turn to finish and close its idle session", func() bool {
		return !isRunning(fx, sid) && fx.srv.liveSession(sid) == nil
	})
	waitFor(t, 10*time.Second, "the agent to be released", func() bool { return f.closeCount() == 1 })
}

// TestClientDetachIdleSessionIsReaped covers the synchronous idle path: an
// idle owned session is closed before the detach reply, so a client that closes
// its connection and immediately inspects or resumes the session sees a settled
// state instead of racing the server's EOF handler.
func TestClientDetachIdleSessionIsReaped(t *testing.T) {
	fx := newFixture(t, newScriptFactory())
	c := fx.dial(t)
	sid := decodeResult[hostapi.SessionCreateResult](t,
		c.mustCall(hostapi.MethodSessionCreate, hostapi.SessionCreateParams{Cwd: t.TempDir()})).Session.ID
	if fx.srv.liveSessionCount() != 1 {
		t.Fatalf("live sessions = %d, want 1", fx.srv.liveSessionCount())
	}

	det := decodeResult[hostapi.ClientDetachResult](t,
		c.mustCall(hostapi.MethodClientDetach, nil))
	if !det.OK || det.Detached != 1 {
		t.Fatalf("detach = %+v", det)
	}
	if fx.srv.liveSessionCount() != 0 {
		t.Fatalf("live sessions after detach = %d, want 0 (the detach release must complete before the reply)", fx.srv.liveSessionCount())
	}
	if fx.srv.ownerOf(sid) != nil {
		t.Fatal("session still has an owner after detach")
	}
}

// TestDetachedConnDoesNotDetachNewOwnersSession covers the double-release race:
// after connection A detaches explicitly, connection B adopts the idle session,
// and A's socket then closes. A's close handler must not tear the session away
// from B because its owned set was already drained by the detach.
func TestDetachedConnDoesNotDetachNewOwnersSession(t *testing.T) {
	f := newScriptFactory()
	f.hold = make(chan struct{})
	fx := newFixture(t, f)

	a := fx.dial(t)
	sid := decodeResult[hostapi.SessionCreateResult](t,
		a.mustCall(hostapi.MethodSessionCreate, hostapi.SessionCreateParams{Cwd: t.TempDir()})).Session.ID
	go func() {
		_, _ = a.call(hostapi.MethodPrompt, hostapi.PromptParams{SessionID: sid, Text: "long"})
	}()
	waitFor(t, 10*time.Second, "the turn to start", func() bool { return isRunning(fx, sid) })

	// A detaches while its turn runs; the session stays live and ownerless.
	decodeResult[hostapi.ClientDetachResult](t, a.mustCall(hostapi.MethodClientDetach, nil))
	waitFor(t, 10*time.Second, "the session to become ownerless", func() bool { return fx.srv.ownerOf(sid) == nil })

	// The turn finishes (no observer, so the orphaned idle session would be
	// reaped) — keep it alive by letting a new connection observe/adopt. To do
	// so deterministically, hold the turn until B has observed it.
	b := fx.dial(t)
	decodeResult[hostapi.SessionResumeResult](t, b.mustCall(hostapi.MethodSessionResume, hostapi.SessionResumeParams{ID: sid}))

	// Now close A's socket: its close handler must be a no-op for the session B
	// watches.
	a.close()
	time.Sleep(50 * time.Millisecond)
	if fx.srv.liveSession(sid) == nil {
		t.Fatal("A's late socket close reaped the session B is observing")
	}
	if fx.srv.ownerOf(sid) != nil {
		t.Fatal("A's late socket close claimed ownership of B's watch")
	}

	close(f.hold)
	waitFor(t, 10*time.Second, "the observed turn to finish", func() bool { return !isRunning(fx, sid) })
	rr := decodeResult[hostapi.SessionResumeResult](t, b.mustCall(hostapi.MethodSessionResume, hostapi.SessionResumeParams{ID: sid}))
	if rr.Session.ID != sid {
		t.Fatalf("adopted session = %q, want %q", rr.Session.ID, sid)
	}
}
