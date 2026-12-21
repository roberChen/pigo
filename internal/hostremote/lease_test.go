package hostremote

// Tests for TC-TUI-016 (lease expiry) over the minired stack: a lost HTTP lease
// is recovered by re-helloing and re-resuming, the transcript the front-end
// already holds survives, the stream comes back, and the operator is told what
// happened instead of being silently recovered or silently refused.
//
// The lease rules under test are the real host's: manager.ReleaseLease makes the
// session ownerless and fails its subscription with resync.required
// (lease_released), which is exactly the state a lapsed HTTP lease leaves behind
// (§5.2, §6.1).

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

// eventSink drains h.Events() on its own goroutine so a test can wait for a
// notice or a frame while the adapter's pump keeps running. The goroutine ends
// when Close closes the channel.
type eventSink struct {
	mu     sync.Mutex
	events []agenthost.Event
}

func collectEvents(h *Host) *eventSink {
	s := &eventSink{}
	go func() {
		for ev := range h.Events() {
			s.mu.Lock()
			s.events = append(s.events, ev)
			s.mu.Unlock()
		}
	}()
	return s
}

// notices returns the text of every agenthost.Notice delivered so far.
func (s *eventSink) notices() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, ev := range s.events {
		if n, ok := ev.(agenthost.Notice); ok {
			out = append(out, n.Text)
		}
	}
	return out
}

// hasNoticeMatching reports whether some notice mentions every fragment.
func (s *eventSink) hasNoticeMatching(fragments ...string) bool {
	for _, text := range s.notices() {
		if containsAll(text, fragments) {
			return true
		}
	}
	return false
}

// waitNotice waits for a notice mentioning every fragment and returns its text.
func (s *eventSink) waitNotice(t *testing.T, what string, fragments ...string) string {
	t.Helper()
	var found string
	waitUntil(t, what, func() bool {
		for _, text := range s.notices() {
			if containsAll(text, fragments) {
				found = text
				return true
			}
		}
		return false
	})
	return found
}

// hasTextDelta reports whether a TextDelta carrying delta was delivered.
func (s *eventSink) hasTextDelta(delta string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ev := range s.events {
		if td, ok := ev.(agenthost.TextDelta); ok && td.Delta == delta {
			return true
		}
	}
	return false
}

func containsAll(text string, fragments []string) bool {
	for _, f := range fragments {
		if !strings.Contains(text, f) {
			return false
		}
	}
	return true
}

// emitCommittedTurn publishes one finished turn on the scripted host and waits
// until the front-end has seen its Done, so the host's history projection holds
// the committed message before a test drops the lease.
func emitCommittedTurn(t *testing.T, sink *eventSink, host *scriptHost, text string) {
	t.Helper()
	host.emit(agenthost.RunStarted{RunID: "r1", Prompt: "first"})
	host.emit(agenthost.ViewChanged{
		History:  agentcore.MessageList{assistantMsg(text)},
		Complete: true,
		ViewRev:  2,
	})
	host.emit(agenthost.TurnEnd{RunID: "r1", Message: assistantMsg(text)})
	host.emit(agenthost.Done{RunID: "r1"})
	waitUntil(t, "the committed turn reached the front-end", func() bool {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		for _, ev := range sink.events {
			if _, ok := ev.(agenthost.Done); ok {
				return true
			}
		}
		return false
	})
}

// historyText flattens the cached transcript into its text, so an assertion can
// talk about what the operator would still see.
func historyText(h *Host) string {
	snap := h.HistorySnapshot()
	var parts []string
	for _, m := range snap.History {
		switch msg := m.(type) {
		case agentcore.AssistantMessage:
			parts = append(parts, agentcore.ContentToText(msg.Content))
		case *agentcore.AssistantMessage:
			parts = append(parts, agentcore.ContentToText(msg.Content))
		}
	}
	return strings.Join(parts, "|")
}

// TestLeaseExpiryRecoveryKeepsTranscriptAndResumes is TC-TUI-016's happy path: a
// released lease is recovered, the prompt the front-end was sending still goes
// through exactly once, the session is owned again under a different lease, the
// transcript the front-end already held is intact, a fresh subscription delivers
// the frames that follow, and the operator is told the lease was renewed.
func TestLeaseExpiryRecoveryKeepsTranscriptAndResumes(t *testing.T) {
	m := newMinired(t)
	c := m.connect(m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	sink := collectEvents(h)
	host := m.factory.last(t)
	sid := h.sessionIDValue()

	// One committed turn, then a resume, so the adapter's transcript cache holds
	// something a lease loss could lose.
	emitCommittedTurn(t, sink, host, "the answer")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := h.Resume(ctx, sid); err != nil {
		t.Fatalf("Resume to seed the transcript cache: %v", err)
	}
	if got := historyText(h); !strings.Contains(got, "the answer") {
		t.Fatalf("cached transcript = %q, want the committed turn", got)
	}

	oldLease := c.LeaseID()
	m.mgr.ReleaseLease(oldLease)

	res, err := h.Submit(ctx, agenthost.SubmitRequest{Raw: "after the lapse"})
	if err != nil {
		t.Fatalf("Submit after the lease was released: %v", err)
	}
	if res.State != agenthost.SubmitStarted {
		t.Fatalf("Submit state = %v, want started", res.State)
	}
	if n := host.submits.Load(); n != 1 {
		t.Fatalf("host submits = %d, want exactly 1: a refused prompt must not be dispatched twice", n)
	}
	if got := host.lastPrompt(); got != "after the lapse" {
		t.Fatalf("host received prompt %q, want the prompt that was retried", got)
	}
	if now := c.LeaseID(); now == oldLease || now == "" {
		t.Fatalf("lease after recovery = %q, want a different lease than %q", now, oldLease)
	}
	if h.Role() != hostapi.RoleOwner || h.ReadOnly() {
		t.Fatalf("role after recovery = %q (readonly=%v), want owner", h.Role(), h.ReadOnly())
	}

	// The transcript is the one the front-end already had: neither dropped nor
	// replaced by a full history rebuild.
	if got := historyText(h); !strings.Contains(got, "the answer") {
		t.Fatalf("cached transcript after recovery = %q, want the committed turn intact", got)
	}
	select {
	case hist := <-h.Rebuilds():
		t.Fatalf("an incremental lease recovery delivered authoritative history: %v", hist)
	default:
	}

	// The operator is told, by name, that the lease was renewed.
	text := sink.waitNotice(t, "a notice explaining the lease renewal", "lease expired", sid)
	if !strings.Contains(text, "resumed session") {
		t.Fatalf("lease notice = %q, want it to say the session was resumed", text)
	}

	// A fresh subscription is open: the scripted host's next frames arrive.
	host.emit(agenthost.RunStarted{RunID: "r2", Prompt: "after the lapse"})
	host.emit(agenthost.TextDelta{RunID: "r2", Delta: "still streaming"})
	waitUntil(t, "the frame after the recovery was delivered", func() bool {
		return sink.hasTextDelta("still streaming")
	})
}

// TestLeaseSwapByRenewerRecoversFromTheOwnerlessForbidden pins the second shape
// of the same loss: the client's HTTP renewer has already minted a fresh lease,
// so the next call is not refused with 1018 but with ERR_FORBIDDEN ("session has
// no owner; resume it to take ownership"). The adapter must read that as a lost
// lease too, re-resume and send the prompt once.
func TestLeaseSwapByRenewerRecoversFromTheOwnerlessForbidden(t *testing.T) {
	m := newMinired(t)
	c := m.connect(m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	sink := collectEvents(h)
	host := m.factory.last(t)
	sid := h.sessionIDValue()
	oldLease := c.LeaseID()

	// Take this adapter's event stream away first so the automatic resync the
	// host's lease_released notice would trigger cannot run: this test is about
	// the foreground call that meets the ownerless session.
	h.closeSubscription()

	m.mgr.ReleaseLease(oldLease)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// The background renewer mints a fresh lease on its own (§4.6).
	if _, err := c.Rehello(ctx); err != nil {
		t.Fatalf("Rehello: %v", err)
	}
	swapped := c.LeaseID()
	if swapped == oldLease {
		t.Fatalf("Rehello left the lease at %q, want a fresh one", swapped)
	}

	// Probe the host directly: the prompt under the swapped lease is refused
	// with ERR_FORBIDDEN, not 1018 — the case the adapter has to recognise.
	if _, perr := c.SubmitPrompt(ctx, sid, "probe"); !hasWireCode(perr, hostapi.ErrCodeForbidden) {
		t.Fatalf("prompt under the swapped lease = %v, want ERR_FORBIDDEN on the ownerless session", perr)
	}
	if n := host.submits.Load(); n != 0 {
		t.Fatalf("host submits = %d after a refused probe, want 0", n)
	}

	res, err := h.Submit(ctx, agenthost.SubmitRequest{Raw: "ownerless"})
	if err != nil {
		t.Fatalf("Submit through the ownerless-session Forbidden: %v", err)
	}
	if res.State != agenthost.SubmitStarted {
		t.Fatalf("Submit state = %v, want started", res.State)
	}
	if n := host.submits.Load(); n != 1 {
		t.Fatalf("host submits = %d, want exactly 1", n)
	}
	if h.Role() != hostapi.RoleOwner {
		t.Fatalf("role after recovery = %q, want owner", h.Role())
	}
	// Rehello renewed the lease the renewer had minted; it did not mint a third.
	if got := c.LeaseID(); got != swapped {
		t.Fatalf("lease after recovery = %q, want the renewed %q", got, swapped)
	}
	sink.waitNotice(t, "a notice explaining the lease renewal", "lease expired", sid)
}

// TestLeaseExpiryRecoversAutomatically is the unattended path (TC-TUI-016 "自动
// 重新 hello/resume"): nobody calls the adapter. The host's
// resync.required(lease_released) fails the subscription, the §6.3 rebuild
// answers 1018, re-hellos and re-resumes, and the adapter is an owner again with
// a working stream.
func TestLeaseExpiryRecoversAutomatically(t *testing.T) {
	m := newMinired(t)
	c := m.connect(m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	sink := collectEvents(h)
	host := m.factory.last(t)
	sid := h.sessionIDValue()
	oldLease := c.LeaseID()

	m.mgr.ReleaseLease(oldLease)

	// Nothing in this test calls an RPC until the lease has already moved: the
	// only thing that re-hellos here is the background rebuild.
	waitUntil(t, "the adapter re-hellod on its own after the lease was released", func() bool {
		cur := c.LeaseID()
		return cur != "" && cur != oldLease
	})
	sink.waitNotice(t, "the notice the automatic recovery emits", "lease expired", sid)
	waitUntil(t, "the session is owned again", func() bool {
		return !h.ReadOnly() && h.Role() == hostapi.RoleOwner
	})

	// The recovery is complete: a prompt needs no further recovery, so no second
	// notice appears, and it reaches the host exactly once.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := h.Submit(ctx, agenthost.SubmitRequest{Raw: "after the lapse"}); err != nil {
		t.Fatalf("Submit after the automatic recovery: %v", err)
	}
	if n := host.submits.Load(); n != 1 {
		t.Fatalf("host submits = %d, want 1", n)
	}
	if n := len(sink.notices()); n != 1 {
		t.Fatalf("notices = %v, want exactly one for the single lease loss", sink.notices())
	}

	// The reopened subscription carries the live stream again.
	host.emit(agenthost.RunStarted{RunID: "r2", Prompt: "after the lapse"})
	host.emit(agenthost.TextDelta{RunID: "r2", Delta: "alive again"})
	waitUntil(t, "the reopened stream delivers frames", func() bool {
		return sink.hasTextDelta("alive again")
	})
}

// TestLeaseRecoveryFailureIsActionableAndKeepsTheCache pins the refusal path
// TC-TUI-016 demands ("不静默错误"): when the session has been taken over by
// another client the recovery cannot succeed, so the adapter says so — on the
// event stream and in the call's error — the prompt is not sent, and everything
// it already knew (snapshot, command catalog, transcript) is still there.
func TestLeaseRecoveryFailureIsActionableAndKeepsTheCache(t *testing.T) {
	m := newMinired(t)
	c1 := m.connect(m.ownerTok)
	h := mustOpenHost(t, c1, Options{Cwd: m.cwd})
	sink := collectEvents(h)
	host := m.factory.last(t)
	sid := h.sessionIDValue()

	emitCommittedTurn(t, sink, host, "the answer")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := h.Resume(ctx, sid); err != nil {
		t.Fatalf("Resume to seed the transcript cache: %v", err)
	}

	// Take this adapter's stream away before the lease goes, so the automatic
	// resync cannot race the second client back into ownership: the point of
	// this test is a recovery the host refuses.
	h.closeSubscription()
	oldLease := c1.LeaseID()
	m.mgr.ReleaseLease(oldLease)

	// A second owner-token connection takes the ownerless session over.
	c2 := m.connect(m.ownerTok)
	t.Cleanup(func() { _ = c2.Close() })
	includeHistory := false
	subscribe := false
	takeover, err := c2.Resume(ctx, sid, hostapi.WireSessionResumeParams{
		Mode:           hostapi.ResumeModeAuto,
		IncludeHistory: &includeHistory,
		Subscribe:      &subscribe,
	})
	if err != nil {
		t.Fatalf("second client Resume: %v", err)
	}
	if takeover.Role != hostapi.RoleOwner {
		t.Fatalf("second client role = %q, want owner", takeover.Role)
	}

	before := h.Snapshot()
	_, err = h.Submit(ctx, agenthost.SubmitRequest{Raw: "should not be sent"})
	if err == nil {
		t.Fatal("Submit succeeded although another client owns the session")
	}
	if n := host.submits.Load(); n != 0 {
		t.Fatalf("host submits = %d, want 0: the refused prompt must not be sent", n)
	}
	// The error the front-end sees carries the reason, and it is still the wire
	// error underneath so the existing mapping keeps working.
	we := mustWireError(t, err)
	if we.Code != hostapi.ErrCodeForbidden {
		t.Fatalf("Submit error code = %d (%v), want ERR_FORBIDDEN from the refused resume", we.Code, err)
	}
	if !strings.Contains(err.Error(), sid) {
		t.Fatalf("Submit error = %v, want it to name the session", err)
	}

	// The notice is actionable: it names the session, says what failed and what
	// the operator can do.
	text := sink.waitNotice(t, "an actionable recovery-failure notice", "lease expired", sid, "could not be resumed")
	for _, want := range []string{"the transcript is kept", "pigo attach"} {
		if !strings.Contains(text, want) {
			t.Fatalf("recovery-failure notice = %q, want it to contain %q", text, want)
		}
	}

	// Nothing the adapter already knew was thrown away by the failed recovery.
	if got := historyText(h); !strings.Contains(got, "the answer") {
		t.Fatalf("cached transcript after the failed recovery = %q, want the committed turn", got)
	}
	if snap := h.Snapshot(); snap.Model.ID != before.Model.ID || snap.Session.ID != before.Session.ID {
		t.Fatalf("cached snapshot after the failed recovery = %+v, want %+v", snap, before)
	}
	if len(h.Commands()) == 0 {
		t.Fatal("the cached command catalog was dropped by the failed recovery")
	}
	if h.ResumeHintBeforeClose() == "" {
		t.Fatal("the resume hint was dropped by the failed recovery")
	}

	// The adapter stays usable for reads the host still answers: session.list is
	// visible-scoped, so it succeeds and simply hides the session another client
	// owns.
	if _, err := h.ListSessions(ctx, 10); err != nil {
		t.Fatalf("ListSessions after the failed recovery: %v", err)
	}

	// A second attempt fails the same way instead of hanging or pretending to
	// have recovered.
	if _, err := h.Submit(ctx, agenthost.SubmitRequest{Raw: "still not sent"}); err == nil {
		t.Fatal("a second Submit succeeded while another client owns the session")
	}
	if n := host.submits.Load(); n != 0 {
		t.Fatalf("host submits = %d, want 0 after the second refusal", n)
	}
}

// TestConcurrentLeaseLostCallsShareOneRecovery pins the de-duplication rule: two
// calls that meet the same lapsed lease produce one hello, one resume and one
// notice, while each caller's own call is still retried once and reaches the
// host exactly once.
func TestConcurrentLeaseLostCallsShareOneRecovery(t *testing.T) {
	m := newMinired(t)
	c := m.connect(m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	sink := collectEvents(h)
	host := m.factory.last(t)
	sid := h.sessionIDValue()
	oldLease := c.LeaseID()

	// Keep the automatic background resync out of the way: the two callers are
	// the only recovery path in this test.
	h.closeSubscription()
	m.mgr.ReleaseLease(oldLease)

	const callers = 2
	var wg sync.WaitGroup
	errs := make([]error, callers)
	start := make(chan struct{})
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_, errs[i] = h.Submit(ctx, agenthost.SubmitRequest{Raw: "concurrent"})
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent Submit %d: %v", i, err)
		}
	}
	if n := host.submits.Load(); n != callers {
		t.Fatalf("host submits = %d, want %d: one per caller, none duplicated", n, callers)
	}
	if c.LeaseID() == oldLease {
		t.Fatal("the lease was not renewed")
	}
	if h.Role() != hostapi.RoleOwner {
		t.Fatalf("role after the shared recovery = %q, want owner", h.Role())
	}
	sink.waitNotice(t, "the shared recovery notice", "lease expired", sid)
	// No second notice may follow: give one a chance to appear.
	time.Sleep(200 * time.Millisecond)
	if n := len(sink.notices()); n != 1 {
		t.Fatalf("notices = %v, want exactly one for the single lease loss", sink.notices())
	}
}

// TestLeaseRecoveryThatLandsOnAnObserverDoesNotRetryWrites pins the read-only
// outcome of a recovery: when the session is running without an owner the host
// only grants observer, so the adapter becomes a watcher — it says so, and it
// does not send the write the caller asked for (§6.1: an ownerless running
// session is observable, not claimable).
func TestLeaseRecoveryThatLandsOnAnObserverDoesNotRetryWrites(t *testing.T) {
	m := newMinired(t)
	c := m.connect(m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	sink := collectEvents(h)
	host := m.factory.last(t)
	sid := h.sessionIDValue()
	oldLease := c.LeaseID()

	// The turn is in flight, so the session cannot be claimed back.
	host.setBusy(true)
	h.closeSubscription()
	m.mgr.ReleaseLease(oldLease)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := h.Submit(ctx, agenthost.SubmitRequest{Raw: "not while it runs"}); err == nil {
		t.Fatal("Submit succeeded although the recovery only regained the observer role")
	} else if !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("Submit error = %v, want it to say the session is read-only now", err)
	}
	if n := host.submits.Load(); n != 0 {
		t.Fatalf("host submits = %d, want 0: the write must not be retried against an observer role", n)
	}

	// The role moved to observer, under a renewed lease, and the operator was
	// told why writes stop working.
	if h.Role() != hostapi.RoleObserver || !h.ReadOnly() {
		t.Fatalf("role after the observer recovery = %q (readonly=%v), want observer", h.Role(), h.ReadOnly())
	}
	if got := c.LeaseID(); got == "" || got == oldLease {
		t.Fatalf("lease after the observer recovery = %q, want a renewed lease", got)
	}
	text := sink.waitNotice(t, "the read-only recovery notice", "lease expired", sid, "observer")
	if !strings.Contains(text, "writes are refused") {
		t.Fatalf("observer recovery notice = %q, want it to say writes are refused", text)
	}

	// Further writes are refused by the host itself and are no longer mistaken
	// for another lease loss, so no second hello or notice appears.
	if _, err := h.Submit(ctx, agenthost.SubmitRequest{Raw: "still not while it runs"}); err == nil {
		t.Fatal("a second Submit succeeded in the observer role")
	}
	if n := host.submits.Load(); n != 0 {
		t.Fatalf("host submits = %d, want 0", n)
	}
	if n := len(sink.notices()); n != 1 {
		t.Fatalf("notices = %v, want exactly one for the single lease loss", sink.notices())
	}
	// Reads the observer is allowed to make still work.
	if _, err := h.ListSessions(ctx, 10); err != nil {
		t.Fatalf("ListSessions in the observer role: %v", err)
	}
}

// TestCloseAfterLeaseLossDoesNotResurrect pins that Close is never a recoverable
// call: once the lease is gone the session is not ours to finalize, so Close
// reports the refusal (mapped to agenthost.ErrClosed) and does not re-hello to
// claim the session back.
func TestCloseAfterLeaseLossDoesNotResurrect(t *testing.T) {
	m := newMinired(t)
	c := m.connect(m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	oldLease := c.LeaseID()
	// No live stream: nothing may reclaim the session in the background either.
	h.closeSubscription()
	m.mgr.ReleaseLease(oldLease)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := h.Close(ctx)
	if err == nil {
		t.Fatal("Close after the lease was released returned nil")
	}
	if !errors.Is(err, agenthost.ErrClosed) {
		t.Fatalf("Close error = %v, want agenthost.ErrClosed", err)
	}
	if got := c.LeaseID(); got != oldLease {
		t.Fatalf("Close renewed the lease to %q, want it left at %q", got, oldLease)
	}
	if h.ResumeHintBeforeClose() == "" {
		t.Fatal("Close lost the resume hint")
	}
}

// TestRenewalFailureIsReportedAndReturnsAnError covers the branch where the
// lease cannot even be renewed: the adapter enqueues an actionable notice naming
// the session and returns an error instead of hanging or claiming success. A
// closed client is the deterministic way to make hello itself fail while the
// lease is lost — on a live host the manager answers ERR_CLOSED before the lease
// check (see TestHostShutdownIsNotMistakenForALeaseLoss), so no call can reach
// the recovery path at all.
func TestRenewalFailureIsReportedAndReturnsAnError(t *testing.T) {
	m := newMinired(t)
	c := m.connect(m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	sink := collectEvents(h)
	sid := h.sessionIDValue()

	// The transport dies; hello can no longer reach any host.
	if err := c.Close(); err != nil {
		t.Fatalf("client Close: %v", err)
	}
	cause := hostapi.NewError(hostapi.ErrCodeLeaseExpired, "lease is missing or expired; call hello again")
	h.leaseStateMu.Lock()
	gen := h.leaseGen
	h.leaseStateMu.Unlock()
	mark := leaseMark{id: h.leaseIDValue(), gen: gen}

	done := make(chan error, 1)
	go func() { done <- h.recoverLease(context.Background(), cause, mark, false) }()
	var err error
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("recoverLease hung with an unreachable host")
	}
	if err == nil {
		t.Fatal("recoverLease succeeded although hello cannot reach any host")
	}
	if !strings.Contains(err.Error(), "could not be renewed") {
		t.Fatalf("recoverLease error = %v, want it to say the lease could not be renewed", err)
	}
	text := sink.waitNotice(t, "the renewal-failure notice", "could not be renewed", sid)
	if !strings.Contains(text, "pigo attach") {
		t.Fatalf("renewal-failure notice = %q, want it to say how to get the session back", text)
	}
}

// TestHostShutdownIsNotMistakenForALeaseLoss pins the other half of that rule: a
// host that is gone answers ERR_CLOSED, which is not a lease loss. The adapter
// must fail the call, keep its cache and not send a pointless hello.
func TestHostShutdownIsNotMistakenForALeaseLoss(t *testing.T) {
	m := newMinired(t)
	c := m.connect(m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	oldLease := c.LeaseID()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	m.mgr.Shutdown(ctx, hostapi.ShutdownReasonShutdown)

	if _, err := h.Submit(ctx, agenthost.SubmitRequest{Raw: "host is gone"}); err == nil {
		t.Fatal("Submit against a shut-down host succeeded")
	}
	if got := c.LeaseID(); got != oldLease {
		t.Fatalf("lease after the host shut down = %q, want it left at %q (no recovery attempt)", got, oldLease)
	}
	if snap := h.Snapshot(); snap.Model.ID != "script-model" {
		t.Fatalf("cached snapshot after the host shut down = %+v, want the last projection", snap)
	}
}
