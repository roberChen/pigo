// This file tests the HTTP lease lifecycle against the SSE stream
// (spec-host-standard-interface §5.2 items 3 and 6, TC-HTTP-021, TC-HTTP-027):
// the sliding TTL is renewed by hello, by any legal RPC, by opening an SSE
// stream and by a successfully written heartbeat or event — and by NOTHING
// else: a failed or write-deadline-exceeded frame renews nothing, leaves its
// frame uncommitted, ends the stream and lets the lease lapse into an ownerless
// session another lease may take over.
//
// The clock is the fixture's fake clock, so "300ms of lease TTL" costs nothing
// and nothing waits for wall time except the two deliberately real heartbeats
// and the configured per-frame write deadline.
package hosthttp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostmanager"
)

// leaseEnv starts a test env whose HTTP lease TTL is ttl on the fake clock, with
// the sweep interval the caller asks for (zero keeps the fixture's one hour, so
// lease expiry is only observed lazily through the next call).
func leaseEnv(t *testing.T, ttl, sweep time.Duration) *testEnv {
	t.Helper()
	return newTestEnv(t, func(ec *envConfig) {
		ec.manager = func(c *hostmanager.Config) {
			lim := hostapi.DefaultLimits()
			lim.LeaseTTLMs = int(ttl / time.Millisecond)
			c.Limits = lim
			if sweep > 0 {
				c.SweepInterval = sweep
			}
		}
	})
}

// TestLeaseExpiryOverHTTP covers TC-HTTP-021 on the wire: a lease whose sliding
// TTL ran out answers ERR_LEASE_EXPIRED (1018) at HTTP 200 for every session.*
// method — never 401 — its session becomes ownerless so another lease can take
// it over, and a wrong token is still a 401 before any lease is considered.
func TestLeaseExpiryOverHTTP(t *testing.T) {
	const ttl = 300 * time.Millisecond
	// A short sweep interval so the manager's own housekeeping timer expires the
	// lease, not just the lazy check inside the next call.
	env := leaseEnv(t, ttl, 100*time.Millisecond)

	lease := env.ownerLease(t)
	created := env.createSession(t, env.ownerToken, lease)
	// A second lease that never gets touched is the control: nothing may renew it.
	idle := env.ownerLease(t)
	env.drainStreamExits()

	// A legal RPC slides the TTL: at t0+400 the lease is still alive because the
	// read at t0+250 renewed it.
	env.clock.Advance(250 * time.Millisecond)
	env.mustRPC(t, env.ownerToken, lease, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: created.Session.ID})
	env.clock.Advance(150 * time.Millisecond)
	env.mustRPC(t, env.ownerToken, lease, hostapi.MethodSessionList, hostapi.WireSessionListParams{})

	// The untouched lease lapsed even though the other one is still alive: the
	// TTL is per lease, not per principal.
	env.requireErrorCode(t, env.ownerToken, idle, hostapi.MethodSessionList,
		hostapi.WireSessionListParams{}, hostapi.ErrCodeLeaseExpired)

	// Now let the active lease lapse too. The manager's sweep (100ms on the fake
	// clock) releases it without any call, so the session is ownerless right away.
	env.clock.Advance(400 * time.Millisecond)
	waitFor(t, "the sweep to release the lapsed lease", func() bool {
		_, _, ok := env.m.LeaseIdentity(lease)
		return !ok
	})

	// Every session.* answer is HTTP 200 + 1018, never a 401 and never a result.
	env.requireErrorCode(t, env.ownerToken, lease, hostapi.MethodSessionState,
		hostapi.WireSessionIDParams{SessionID: created.Session.ID}, hostapi.ErrCodeLeaseExpired)
	env.requireErrorCode(t, env.ownerToken, lease, hostapi.MethodSessionList,
		hostapi.WireSessionListParams{}, hostapi.ErrCodeLeaseExpired)
	env.requireErrorCode(t, env.ownerToken, lease, hostapi.MethodSessionPrompt,
		hostapi.WirePromptParams{SessionID: created.Session.ID, Text: "hi", ClientPromptID: "p-lapsed"},
		hostapi.ErrCodeLeaseExpired)

	// The host itself is fine and needs no lease: host.status still answers.
	env.mustRPC(t, env.ownerToken, "", hostapi.MethodHostStatus, nil)

	// A wrong token is a 401 regardless of the lease: authentication runs first.
	resp, body := env.do(t, http.MethodPost, "/v2/rpc",
		[]byte(`{"jsonrpc":"2.0","id":"x","method":"session.list","params":{}}`),
		rpcHeaders("not-the-token", lease))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("POST /v2/rpc with a wrong token: HTTP %d, want 401 (%s)", resp.StatusCode, truncate(body, 120))
	}
	assertNoSecret(t, "the 401 answer", body, resp.Header, env.ownerToken, env.observerToken, lease)

	// The session survived the lease release: a fresh lease takes it over.
	fresh := env.ownerLease(t)
	var resumed hostapi.WireResumeResult
	raw := env.mustRPC(t, env.ownerToken, fresh, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: created.Session.ID,
		Mode:      hostapi.ResumeModeOwner,
		Subscribe: boolPtr(false),
	})
	if err := json.Unmarshal(raw, &resumed); err != nil {
		t.Fatalf("decode session.resume: %v", err)
	}
	if resumed.Role != hostapi.RoleOwner {
		t.Fatalf("takeover role %q, want owner", resumed.Role)
	}
	env.mustRPC(t, env.ownerToken, fresh, hostapi.MethodSessionState,
		hostapi.WireSessionIDParams{SessionID: created.Session.ID})
}

// TestStreamLeaseRenewalAndHalfOpenWriteTimeout covers TC-HTTP-027: opening the
// stream and successfully writing a heartbeat renew the lease; a failed write or
// a write that hits the per-frame deadline does not, it leaves the frame
// uncommitted and ends the stream, and the write goroutine never hangs.
func TestStreamLeaseRenewalAndHalfOpenWriteTimeout(t *testing.T) {
	const ttl = 300 * time.Millisecond

	t.Run("opening the stream renews the lease", func(t *testing.T) {
		env := leaseEnv(t, ttl, 100*time.Millisecond)
		lease := env.ownerLease(t)
		created := env.createSession(t, env.ownerToken, lease)
		// The control lease is never touched by anything: it must lapse.
		untouched := env.ownerLease(t)
		env.drainStreamExits()

		env.clock.Advance(250 * time.Millisecond)
		f := openStreamFor(t, env, env.ownerToken, lease, created.Session.ID, created.SubscriptionID, created.Epoch, nil)
		// t0+450 is past the original TTL (t0+300) but inside the window the
		// stream open at t0+250 bought.
		env.clock.Advance(200 * time.Millisecond)
		env.mustRPC(t, env.ownerToken, lease, hostapi.MethodSessionState,
			hostapi.WireSessionIDParams{SessionID: created.Session.ID})

		// The control lease, opened at the same moment but never used, lapsed.
		env.requireErrorCode(t, env.ownerToken, untouched, hostapi.MethodSessionList,
			hostapi.WireSessionListParams{}, hostapi.ErrCodeLeaseExpired)

		f.stream.close()
		env.waitStreamExit(t, streamExitTimeout, "client-gone")
	})

	t.Run("a successfully written event frame renews the lease", func(t *testing.T) {
		// The client is half-open in the sense that matters here: it never
		// acknowledges a frame, so the only evidence of life is the transport
		// writing one. As long as the write succeeds, the lease is renewed.
		env := leaseEnv(t, ttl, 0)
		lease := env.ownerLease(t)
		created := env.createSession(t, env.ownerToken, lease)
		env.drainStreamExits()
		f := openStreamFor(t, env, env.ownerToken, lease, created.Session.ID, created.SubscriptionID, created.Epoch, nil)

		env.clock.Advance(250 * time.Millisecond)
		// Two events, not one: reading the second proves the first frame was
		// written (and therefore renewed the lease) before the clock moved on
		// again — both renewals land on the same fake-clock instant.
		for i := 1; i <= 2; i++ {
			env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: fmt.Sprintf("renew-%d", i)})
			frame, n := f.nextEvent()
			assertSequencedID(t, frame, n)
			if n.Params.Seq != uint64(i) {
				t.Fatalf("event seq %d, want %d", n.Params.Seq, i)
			}
		}

		// t0+450 is past the un-renewed TTL (t0+300) and inside the renewed one
		// (t0+250+300).
		env.clock.Advance(200 * time.Millisecond)
		env.mustRPC(t, env.ownerToken, lease, hostapi.MethodSessionState,
			hostapi.WireSessionIDParams{SessionID: created.Session.ID})
		f.stream.close()
		env.waitStreamExit(t, streamExitTimeout, "client-gone")
	})

	t.Run("a successfully written heartbeat renews the lease", func(t *testing.T) {
		env2 := newTestEnv(t, func(ec *envConfig) {
			ec.manager = func(c *hostmanager.Config) {
				lim := hostapi.DefaultLimits()
				lim.LeaseTTLMs = int(ttl / time.Millisecond)
				c.Limits = lim
			}
			ec.server = func(c *Config) { c.HeartbeatInterval = 100 * time.Millisecond }
		})
		lease := env2.ownerLease(t)
		created := env2.createSession(t, env2.ownerToken, lease)
		env2.drainStreamExits()
		f := openStreamFor(t, env2, env2.ownerToken, lease, created.Session.ID, created.SubscriptionID, created.Epoch, nil)

		// Move the clock forward, then let two heartbeats be written. The second
		// ping can only be written after the first ping's successful write already
		// renewed the lease (same goroutine), so the renewal is observed without a
		// race: the lease's last activity is t0+250 either way.
		env2.clock.Advance(250 * time.Millisecond)
		for i := 0; i < 2; i++ {
			frame, err := f.stream.next(streamExitTimeout)
			if err != nil {
				t.Fatalf("waiting for heartbeat %d: %v", i, err)
			}
			if frame.Comment != "ping" || frame.Data != "" {
				t.Fatalf("frame %+v, want the `: ping` keep-alive", frame)
			}
		}

		// t0+450 is past the un-renewed TTL (t0+300) and inside the renewed one
		// (t0+250+300). An RPC with the lease succeeds, so the ping really renewed.
		env2.clock.Advance(200 * time.Millisecond)
		env2.mustRPC(t, env2.ownerToken, lease, hostapi.MethodSessionState,
			hostapi.WireSessionIDParams{SessionID: created.Session.ID})

		f.stream.close()
		env2.waitStreamExit(t, streamExitTimeout, "client-gone")
	})

	t.Run("a failed write renews nothing and leaves the lease to lapse", func(t *testing.T) {
		env := leaseEnv(t, ttl, 100*time.Millisecond)
		lease := env.ownerLease(t)
		created := env.createSession(t, env.ownerToken, lease)
		env.drainStreamExits()

		// Quarter of the way into the TTL, an in-process stream fails its very
		// first write (the retry frame). The open renews the lease once; the failed
		// write must not renew it again.
		env.clock.Advance(250 * time.Millisecond)
		fw := &failAfterWriter{remaining: 0}
		req := httptest.NewRequest(http.MethodGet,
			"http://"+env.srv.Addr()+"/v2/events?subscription="+url.QueryEscape(created.SubscriptionID), nil)
		req.Header.Set("Authorization", "Bearer "+env.ownerToken)
		req.Header.Set("X-Pigo-Lease", lease)
		env.srv.Handler().ServeHTTP(fw, req)
		env.waitStreamExit(t, streamExitTimeout, "write-failed")

		// Past the TTL measured from the open: a failed write bought nothing.
		env.clock.Advance(350 * time.Millisecond)
		waitFor(t, "the sweep to release the lapsed lease", func() bool {
			_, _, ok := env.m.LeaseIdentity(lease)
			return !ok
		})
		env.requireErrorCode(t, env.ownerToken, lease, hostapi.MethodSessionState,
			hostapi.WireSessionIDParams{SessionID: created.Session.ID}, hostapi.ErrCodeLeaseExpired)

		// The session is ownerless and another lease takes it over (§5.2 item 4).
		fresh := env.ownerLease(t)
		var resumed hostapi.WireResumeResult
		raw := env.mustRPC(t, env.ownerToken, fresh, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
			SessionID: created.Session.ID, Mode: hostapi.ResumeModeOwner, Subscribe: boolPtr(false),
		})
		if err := json.Unmarshal(raw, &resumed); err != nil {
			t.Fatalf("decode session.resume: %v", err)
		}
		if resumed.Role != hostapi.RoleOwner {
			t.Fatalf("takeover role %q, want owner", resumed.Role)
		}
		// The manager's policy switch ran for the new owner: an ownerless→HTTP
		// owner transition ends on the host's deny flag (false here).
		trace := env.factory.hostAt(t, 0).denyTrace()
		if len(trace) == 0 || trace[len(trace)-1] != false {
			t.Fatalf("deny trace after the HTTP takeover = %v, want a trailing false", trace)
		}
	})

	t.Run("write deadline breaks the half-open stream and keeps the frame", func(t *testing.T) {
		const writeTimeout = 30 * time.Millisecond
		env := newTestEnv(t, func(ec *envConfig) {
			ec.manager = func(c *hostmanager.Config) {
				lim := hostapi.DefaultLimits()
				lim.LeaseTTLMs = int(ttl / time.Millisecond)
				c.Limits = lim
			}
			ec.server = func(c *Config) { c.SSEWriteTimeout = writeTimeout }
		})
		lease := env.ownerLease(t)
		created := env.createSession(t, env.ownerToken, lease)
		env.drainStreamExits()

		// One event is published before the stream opens: the subscription buffers
		// it, so the handler writes it right after the handshake.
		env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: "must survive the deadline"})

		dw := newDeadlineWriter("must survive the deadline")
		req := httptest.NewRequest(http.MethodGet,
			"http://"+env.srv.Addr()+"/v2/events?subscription="+url.QueryEscape(created.SubscriptionID), nil)
		req.Header.Set("Authorization", "Bearer "+env.ownerToken)
		req.Header.Set("X-Pigo-Lease", lease)
		served := make(chan struct{})
		start := time.Now()
		go func() {
			defer close(served)
			env.srv.Handler().ServeHTTP(dw, req)
		}()

		// The handler must give up on the blocked frame at its per-frame deadline
		// and exit; it must never hang.
		env.waitStreamExit(t, streamExitTimeout, "write-failed")
		select {
		case <-served:
		case <-time.After(streamExitTimeout):
			t.Fatal("the SSE handler did not return after its write deadline expired")
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("the write deadline took %s, want it bounded by the configured %s", elapsed, writeTimeout)
		}
		if !dw.armedDeadline() {
			t.Fatal("the SSE writer never armed its per-frame write deadline")
		}

		// The failed frame was not committed: the next connection delivers it.
		reconnected := openStreamFor(t, env, env.ownerToken, lease, created.Session.ID, created.SubscriptionID, created.Epoch, nil)
		frame, n := reconnected.expectEvent(hostapi.EventTypeTextDelta)
		assertSequencedID(t, frame, n)
		if !bytes.Contains([]byte(frame.Data), []byte("must survive the deadline")) {
			t.Fatalf("the frame lost by the write deadline was not redelivered: %s", frame.Data)
		}
		reconnected.stream.close()
		env.waitStreamExit(t, streamExitTimeout, "client-gone")
	})
}

// deadlineWriter is a ResponseWriter that honours SetWriteDeadline: a Write
// whose payload contains blockOn waits until the armed deadline passes and then
// fails with a timeout error, which is exactly what a half-open SSE connection
// does to the transport's per-frame write (§5.2). Every other write is recorded
// in body.
type deadlineWriter struct {
	mu       sync.Mutex
	header   http.Header
	status   int
	body     bytes.Buffer
	blockOn  string
	deadline time.Time
	armed    bool
}

// newDeadlineWriter builds a writer that fails on any write carrying blockOn.
func newDeadlineWriter(blockOn string) *deadlineWriter {
	return &deadlineWriter{blockOn: blockOn}
}

func (w *deadlineWriter) Header() http.Header {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *deadlineWriter) WriteHeader(status int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.status = status
}

func (w *deadlineWriter) Flush() {}

// SetWriteDeadline arms the per-frame deadline the handler asked for.
func (w *deadlineWriter) SetWriteDeadline(t time.Time) error {
	w.mu.Lock()
	w.deadline = t
	w.armed = true
	w.mu.Unlock()
	return nil
}

// armedDeadline reports whether a write deadline was ever set.
func (w *deadlineWriter) armedDeadline() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.armed
}

func (w *deadlineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	block := w.blockOn != "" && bytes.Contains(p, []byte(w.blockOn))
	deadline := w.deadline
	w.mu.Unlock()
	if block {
		if wait := time.Until(deadline); wait > 0 {
			timer := time.NewTimer(wait)
			<-timer.C
		}
		return 0, os.ErrDeadlineExceeded
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.Write(p)
}
