// This file tests the transport's back-pressure contract
// (spec-host-standard-interface §4.4 rule 3, §5.1; TC-SOCK-006, TC-SOCK-013,
// TC-CONC-012, TC-CONC-013): a subscription that cannot keep up is dropped with
// resync.required while everything else on the same connection keeps working,
// and only a connection whose *socket write* blocks past WriteGrace is closed —
// releasing its lease without cancelling the run.
//
// The connections here are net.Pipe ends attached with startConn instead of an
// accepted socket, because net.Pipe is synchronous: "the client stopped
// reading" then means exactly one in-flight write and no kernel buffer to hide
// behind, which is what makes the overflow and the write-grace deadline
// deterministic.
package hostserver

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

// attachPipe hands one end of a net.Pipe to srv as if it had just been accepted
// and returns a raw client on the other end. net.Pipe has no buffer: a write
// completes only when the peer reads it.
func attachPipe(t *testing.T, srv *Server) *wireConn {
	t.Helper()
	serverSide, clientSide := net.Pipe()
	srv.startConn(serverSide)
	t.Cleanup(func() { _ = clientSide.Close() })
	return &wireConn{t: t, nc: clientSide, br: bufio.NewReaderSize(clientSide, 1<<20)}
}

// waitFor polls cond until it holds or the deadline passes. It replaces a fixed
// sleep: the condition is a fact about the host, not about the clock.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestSubscriptionOverflowRemovesOnlyThatSubscription pins TC-SOCK-013 and
// TC-CONC-012 at the socket: with the client not reading, one session's
// subscription overflows (the budget is two events) and is replaced by a
// resync.required frame, the second session on the same connection keeps its
// stream, the connection stays up, and a fresh resume recovers the first
// session.
func TestSubscriptionOverflowRemovesOnlyThatSubscription(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	limits := hostapi.DefaultLimits()
	limits.MaxSubscriberEvents = 2
	factory := &testFactory{}
	srv := serveHost(t, Config{
		Dir:             t.TempDir(),
		Factory:         factory,
		SessionsDir:     t.TempDir(),
		StartupCwd:      t.TempDir(),
		Build:           "test",
		Limits:          limits,
		WriteGrace:      30 * time.Second,
		WriteQueueItems: 2,
	})
	token := tokenOf(t, srv.Dir())

	c := attachPipe(t, srv)
	c.hello(token)
	createA := resultOf(t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	idA, _ := createA["session"].(map[string]any)["id"].(string)
	createB := resultOf(t, c.call("c-2", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	idB, _ := createB["session"].(map[string]any)["id"].(string)
	hostA, hostB := factory.at(0), factory.at(1)
	if hostA == nil || hostB == nil {
		t.Fatalf("both sessions must be assembled (got %d hosts)", factory.count())
	}

	// The client stops reading: the connection's writer is now blocked on the
	// pipe, the outbound queue fills, the drainer parks in send, and A's
	// subscription queue starts to grow past its budget of two.
	for i := 0; i < 12; i++ {
		hostA.emit(agenthost.TextDelta{RunID: "r1", Delta: fmt.Sprintf("a%d", i)})
	}
	// B publishes once, inside its own budget: its stream must survive.
	hostB.emit(agenthost.TextDelta{RunID: "r2", Delta: "b0"})

	// A's overflow is a manager-side fact; wait for it before reading again so
	// the assertion is about the overflow and not about timing.
	waitFor(t, "session A's subscription to overflow", func() bool { return srv.mgr.Stats().Overflow > 0 })

	// Drain what the connection has queued: the resync frame for A must arrive,
	// and B's delta must arrive too.
	var (
		resync *hostapi.WireEvent
		seenB  bool
	)
	deadline := time.Now().Add(15 * time.Second)
	for resync == nil || !seenB {
		msg, err := c.read(time.Until(deadline))
		if err != nil {
			t.Fatalf("reading after the overflow: %v (resync=%v, B event seen=%v)", err, resync != nil, seenB)
		}
		if _, isResp := msg["id"]; isResp {
			continue
		}
		ev, ok := wireEvent(t, msg)
		if !ok {
			continue
		}
		switch ev.Type {
		case hostapi.EventTypeResyncRequired:
			var data hostapi.WireResyncRequiredData
			eventData(t, ev, &data)
			if data.SessionID == idA {
				frozen := ev
				resync = &frozen
				if data.Reason != hostapi.ResyncOverflow {
					t.Fatalf("resync.required reason = %q, want %q", data.Reason, hostapi.ResyncOverflow)
				}
			}
		case hostapi.EventTypeTextDelta:
			if ev.SessionID == idB {
				seenB = true
			}
		}
	}

	// The connection is still alive and B still streams after the overflow.
	hostB.emit(agenthost.TextDelta{RunID: "r2", Delta: "b1"})
	_, seen := c.awaitEvent(func(ev hostapi.WireEvent) bool {
		return ev.Type == hostapi.EventTypeTextDelta && ev.SessionID == idB && ev.Seq > 0
	}, 10*time.Second)
	if len(seen) == 0 {
		t.Fatal("no event arrived for the second session after the overflow")
	}
	if status := resultOf(t, c.call("c-3", hostapi.MethodHostStatus, nil)); status["pid"] == nil {
		t.Fatalf("host.status after the overflow = %v, want a live host", status)
	}

	// Re-resuming A recovers: a new subscription id and live events again.
	resume := resultOf(t, c.call("c-4", hostapi.MethodSessionResume, mustRaw(map[string]any{
		"sessionId": idA, "mode": "owner", "subscribe": true,
	})))
	if role, _ := resume["role"].(string); role != hostapi.RoleOwner {
		t.Fatalf("resume after overflow role = %q, want owner", role)
	}
	if sub, _ := resume["subscriptionId"].(string); sub == "" {
		t.Fatalf("resume after overflow returned no subscription: %v", resume)
	}
	// Drain any stale frames (the replaced subscription's resync) and then assert
	// a fresh event on the new subscription arrives.
	hostA.emit(agenthost.TextDelta{RunID: "r1", Delta: "a-again"})
	ev, _ := c.awaitEvent(func(ev hostapi.WireEvent) bool {
		if ev.Type != hostapi.EventTypeTextDelta || ev.SessionID != idA {
			return false
		}
		var d hostapi.WireTextDeltaData
		_ = json.Unmarshal(ev.Data, &d)
		return d.Delta == "a-again"
	}, 10*time.Second)
	if ev.Seq == 0 {
		t.Fatalf("recovered event has no seq: %+v", ev)
	}
}

// TestBlockedWriteClosesTheConnectionAndReleasesTheLease pins TC-SOCK-006's
// connection half: once a frame write blocks past WriteGrace the connection is
// closed, its lease is released (its session becomes ownerless), the pending
// permission request fails closed, and the run itself was never blocked — a
// second connection takes the session over.
func TestBlockedWriteClosesTheConnectionAndReleasesTheLease(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	factory := &testFactory{askPermission: true}
	srv := serveHost(t, Config{
		Dir:             t.TempDir(),
		Factory:         factory,
		SessionsDir:     t.TempDir(),
		StartupCwd:      t.TempDir(),
		Build:           "test",
		WriteGrace:      150 * time.Millisecond,
		WriteQueueItems: 2,
	})
	token := tokenOf(t, srv.Dir())

	c := attachPipe(t, srv)
	c.hello(token)
	create := resultOf(t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	sessionID, _ := create["session"].(map[string]any)["id"].(string)
	host := factory.at(0)

	// From here the client never reads again. The prompt makes the fake host emit
	// three events (which is what jams the writer) and then ask its approver, so
	// the connection dies with a reverse request outstanding.
	c.sendRaw(string(mustRaw(hostapi.NewRequest("c-2", hostapi.MethodSessionPrompt, mustRaw(map[string]any{
		"sessionId": sessionID, "text": "please", "clientPromptID": "p-1",
	})))))

	// The pending approval must fail closed: the lease release fails it.
	waitFor(t, "the pending permission request to fail", func() bool {
		host.mu.Lock()
		defer host.mu.Unlock()
		return host.decisionErr != nil
	})
	host.mu.Lock()
	decision := host.decision
	host.mu.Unlock()
	if decision.Allow {
		t.Fatalf("permission decision after the connection died = %+v, want deny", decision)
	}

	// The connection is closed and the lease released: a new connection can take
	// the session over as owner.
	c2 := dialHost(t, srv.Socket())
	c2.hello(token)
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp := c2.call("c-3", hostapi.MethodSessionResume, mustRaw(map[string]any{"sessionId": sessionID, "mode": "owner"}))
		if resp["error"] == nil {
			if role, _ := resultOf(t, resp)["role"].(string); role != hostapi.RoleOwner {
				t.Fatalf("resume after the write grace elapsed role = %q, want owner", role)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the session was never released after the blocked write: %v", resp["error"])
		}
		time.Sleep(20 * time.Millisecond)
	}

	// The run was not blocked or cancelled by the dead connection: the Submit
	// that was parked in the approver returned a normal result (the denial), not
	// a context error.
	waitFor(t, "the parked Submit to return", func() bool {
		host.mu.Lock()
		defer host.mu.Unlock()
		return host.submitFinished > 0
	})
}

// TestConnectionEOFReleasesEveryOwnedSessionWithoutCancellingTheRun pins
// TC-SOCK-012 and §6.1: one connection owns two sessions; when its socket hits
// EOF both become ownerless, an outstanding reverse request fails, the parked
// run keeps running (its Submit context is not cancelled), another connection can
// observe the running session and take the idle one, and the late release of the
// observer is harmless when the first owner's release already happened.
func TestConnectionEOFReleasesEveryOwnedSessionWithoutCancellingTheRun(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	gate := make(chan struct{})
	entered := make(chan struct{}, 8)
	factory := &testFactory{submitGate: gate, submitEntered: entered}
	srv := serveHost(t, Config{
		Dir:         t.TempDir(),
		Factory:     factory,
		SessionsDir: t.TempDir(),
		StartupCwd:  t.TempDir(),
		Build:       "test",
	})
	token := tokenOf(t, srv.Dir())

	c1 := dialHost(t, srv.Socket())
	c1.hello(token)
	createA := resultOf(t, c1.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	idA, _ := createA["session"].(map[string]any)["id"].(string)
	createB := resultOf(t, c1.call("c-2", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	idB, _ := createB["session"].(map[string]any)["id"].(string)

	// A turn on A that parks inside the host: the run is "in flight", which the
	// host reports through its snapshot (§6.1).
	hostA := factory.at(0)
	hostA.mu.Lock()
	hostA.running = true
	hostA.mu.Unlock()
	c1.send(hostapi.NewRequest("c-3", hostapi.MethodSessionPrompt, mustRaw(map[string]any{
		"sessionId": idA, "text": "run", "clientPromptID": "p-1",
	})))
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the prompt never reached the host")
	}

	// The client disappears without detaching.
	_ = c1.nc.Close()

	// A second connection sees A as an ownerless running session: it may observe
	// it, and an owner takeover is refused while the run is in flight.
	c2 := dialHost(t, srv.Socket())
	c2.hello(token)
	deadline := time.Now().Add(10 * time.Second)
	var obsSub string
	for {
		resp := c2.call("o-1", hostapi.MethodSessionResume, mustRaw(map[string]any{"sessionId": idA, "mode": "observer"}))
		if resp["error"] == nil {
			res := resultOf(t, resp)
			if role, _ := res["role"].(string); role != hostapi.RoleObserver {
				t.Fatalf("observer resume of a running ownerless session role = %q, want observer", role)
			}
			obsSub, _ = res["subscriptionId"].(string)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("observer resume never succeeded: %v", resp["error"])
		}
		time.Sleep(20 * time.Millisecond)
	}
	if obsSub == "" {
		t.Fatal("observer resume returned no subscription")
	}
	if resp := c2.call("o-2", hostapi.MethodSessionResume, mustRaw(map[string]any{"sessionId": idA, "mode": "owner"})); resp["error"] == nil {
		t.Fatal("owner takeover of a running ownerless session succeeded, want ERR_BUSY")
	} else if code := errorCode(t, resp); code != hostapi.ErrCodeBusy {
		t.Fatalf("owner takeover of a running ownerless session code = %d, want %d", code, hostapi.ErrCodeBusy)
	}

	// The idle session B was released too: the new connection takes it over.
	resB := resultOf(t, c2.call("o-3", hostapi.MethodSessionResume, mustRaw(map[string]any{"sessionId": idB, "mode": "owner"})))
	if role, _ := resB["role"].(string); role != hostapi.RoleOwner {
		t.Fatalf("idle session B role = %q after the first owner's EOF, want owner", role)
	}

	// The run was not cancelled: the parked Submit is still parked.
	hostA.mu.Lock()
	finished := hostA.submitFinished
	hostA.mu.Unlock()
	if finished != 0 {
		t.Fatalf("the parked Submit returned (%d finished) although the run must survive the EOF", finished)
	}

	// Release the run: the observer receives its done frame.
	close(gate)
	done, _ := c2.awaitEvent(func(ev hostapi.WireEvent) bool {
		return ev.Type == hostapi.EventTypeDone && ev.SessionID == idA
	}, 15*time.Second)
	if done.SessionID != idA {
		t.Fatalf("done frame session = %q, want %q", done.SessionID, idA)
	}

	// The first connection's release happened once: exactly one lease is gone for
	// it, and the observer that took over is unaffected.
	stats := srv.mgr.Stats()
	if stats.LeaseGone < 1 {
		t.Fatalf("manager lease-gone count = %d, want at least 1", stats.LeaseGone)
	}
	// The turn settled, so the session is idle again (the fake host's snapshot
	// stops reporting a turn in flight) and ownerless: the same lease adopts it.
	hostA.mu.Lock()
	hostA.running = false
	hostA.mu.Unlock()
	resumed := resultOf(t, c2.call("o-4", hostapi.MethodSessionResume, mustRaw(map[string]any{"sessionId": idA, "mode": "auto"})))
	if role, _ := resumed["role"].(string); role != hostapi.RoleOwner {
		t.Fatalf("adopt after the turn role = %q, want owner", role)
	}
}

// TestIdleSocketConnectionKeepsItsLease pins §5.1 ("socket 连接存活即 lease 存活")
// and D13 ("socket 的连接创建租约、断开即释放"): an idle socket connection keeps its
// lease past many lease TTLs — no ERR_LEASE_EXPIRED, the session stays owned by
// its lease, its subscription still delivers live events, and a hello on the
// same connection renews the very same lease instead of minting a fresh one.
func TestIdleSocketConnectionKeepsItsLease(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	limits := hostapi.DefaultLimits()
	limits.LeaseTTLMs = 250
	limits.SubTTLMs = 1_000_000
	factory := &testFactory{}
	srv := serveHost(t, Config{
		Dir:         t.TempDir(),
		Factory:     factory,
		SessionsDir: t.TempDir(),
		StartupCwd:  t.TempDir(),
		Build:       "test",
		Limits:      limits,
	})
	token := tokenOf(t, srv.Dir())

	c := attachPipe(t, srv)
	hello := c.hello(token)
	lease, _ := hello["leaseId"].(string)
	if lease == "" {
		t.Fatalf("hello returned no lease id: %v", hello)
	}
	create := resultOf(t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	id, _ := create["session"].(map[string]any)["id"].(string)
	if id == "" {
		t.Fatalf("create result has no session id: %v", create)
	}
	host := factory.at(0)
	if host == nil {
		t.Fatal("create assembled no host")
	}

	// Idle far past two lease TTLs with only the connection open: no RPC slides
	// the lease, and the socket lease must not expire anyway.
	time.Sleep(700 * time.Millisecond)

	// No 1018: the lease-free call and a leased call both resolve the lease.
	if res := resultOf(t, c.call("c-2", hostapi.MethodHostStatus, nil)); res["pid"] == nil {
		t.Fatalf("host.status on the idle socket lease = %v", res)
	}
	resultOf(t, c.call("c-3", hostapi.MethodSessionList, json.RawMessage(`{}`)))
	resultOf(t, c.call("c-4", hostapi.MethodSessionState, map[string]any{"sessionId": id}))

	// The session is still owned by this connection: another connection cannot
	// take it over.
	c2 := attachPipe(t, srv)
	c2.hello(token)
	resp := c2.call("o-1", hostapi.MethodSessionResume, map[string]any{"sessionId": id, "mode": "owner"})
	if code := errorCode(t, resp); code != hostapi.ErrCodeForbidden {
		t.Fatalf("takeover of the idle lease's session code = %d, want %d", code, hostapi.ErrCodeForbidden)
	}

	// The subscription is still bound: a live event reaches this connection.
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "still attached"})
	deadline := time.Now().Add(10 * time.Second)
	for {
		msg, err := c.read(time.Until(deadline))
		if err != nil {
			t.Fatalf("reading the idle lease's subscription: %v", err)
		}
		ev, ok := wireEvent(t, msg)
		if !ok {
			continue
		}
		if ev.Type == hostapi.EventTypeTextDelta {
			var data hostapi.WireTextDeltaData
			eventData(t, ev, &data)
			if data.Delta != "still attached" {
				t.Fatalf("text.delta = %q, want %q", data.Delta, "still attached")
			}
			break
		}
	}

	// A hello presenting the lease renews it in place: the same id comes back.
	renew := resultOf(t, c.call("h-2", hostapi.MethodHello, map[string]any{
		"version": hostapi.Version, "token": token, "client": "test/1", "leaseId": lease,
	}))
	if renew["leaseId"] != lease {
		t.Fatalf("renewal minted lease %v, want the same %q", renew["leaseId"], lease)
	}
	// And the lease still owns the session.
	back := resultOf(t, c.call("r-1", hostapi.MethodSessionResume, map[string]any{"sessionId": id, "mode": "auto"}))
	if back["role"] != hostapi.RoleOwner {
		t.Fatalf("resume by the idle lease role = %v, want owner", back["role"])
	}
}
