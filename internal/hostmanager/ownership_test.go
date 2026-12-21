// This file holds the session, ownership and multi-client contract tests
// (spec-host-standard-interface §6.1, §6.4, §4.3, §4.6; TC-SESSION-001..026).
// They drive the manager through the wire entry points and assert on observable
// values: the session registry, the subscriptions' frames and the wire results.
package hostmanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

// createWith issues session.create with explicit params and returns the result
// and error unmodified, so a test can assert on both.
func createWith(f *fixture, lease string, p hostapi.WireSessionCreateParams) (hostapi.WireCreateResult, error) {
	res, err := f.call(lease, hostapi.MethodSessionCreate, p)
	if err != nil {
		return hostapi.WireCreateResult{}, err
	}
	out, ok := res.(hostapi.WireCreateResult)
	if !ok {
		f.t.Fatalf("create returned %T", res)
	}
	return out, nil
}

// resolvedCwd returns the symlink-resolved form of p, which is what the manager
// stores in SessionInfo.Cwd.
func resolvedCwd(t *testing.T, p string) string {
	t.Helper()
	out, err := filepath.EvalSymlinks(p)
	if err != nil {
		return filepath.Clean(p)
	}
	return filepath.Clean(out)
}

// TestCreateIdempotencyScopesAndKeyExpiry is TC-SESSION-002 plus the §4.6
// (principal, clientRequestID) scoping rules: the same id and payload reuse the
// one session, a different payload conflicts, another principal gets its own
// session, and the row expires with CreateIdempotencyTTL.
func TestCreateIdempotencyScopesAndKeyExpiry(t *testing.T) {
	limits := hostapi.DefaultLimits()
	limits.LeaseTTLMs = 24 * 3600 * 1000 // keep leases alive across the clock advance
	f := newFixture(t, func(c *Config) {
		c.Limits = limits
		c.CreateIdempotencyTTL = time.Minute
	})
	lease := f.localLease()

	first, err := createWith(f, lease, hostapi.WireSessionCreateParams{
		Model: "m1", Title: "first", ClientRequestID: "req-1",
	})
	if err != nil {
		t.Fatalf("first create: %v", err)
	}
	again, err := createWith(f, lease, hostapi.WireSessionCreateParams{
		Model: "m1", Title: "first", ClientRequestID: "req-1",
	})
	if err != nil {
		t.Fatalf("idempotent retry: %v", err)
	}
	if again.Session.ID != first.Session.ID {
		t.Fatalf("retry created a new session %q, want %q", again.Session.ID, first.Session.ID)
	}
	if again.Epoch != first.Epoch {
		t.Fatalf("retry epoch = %q, want the same epoch %q (no re-assembly)", again.Epoch, first.Epoch)
	}
	if got := f.factory.count(); got != 1 {
		t.Fatalf("factory assemblies = %d, want 1 (the retry must not re-assemble)", got)
	}
	if got := len(f.m.SessionIDs()); got != 1 {
		t.Fatalf("live sessions = %d, want 1", got)
	}

	// Same id, different payload: conflict.
	_, err = createWith(f, lease, hostapi.WireSessionCreateParams{
		Model: "m2", Title: "first", ClientRequestID: "req-1",
	})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeConflict {
		t.Fatalf("same clientRequestID with a different payload: code = %d, want %d", got, hostapi.ErrCodeConflict)
	}
	if got := f.factory.count(); got != 1 {
		t.Fatalf("a conflicted create assembled another session (assemblies=%d)", got)
	}

	// Another principal with the same clientRequestID gets its own session: the
	// table is scoped to (principal, clientRequestID).
	otherLease := f.localLease()
	other, err := createWith(f, otherLease, hostapi.WireSessionCreateParams{
		Model: "m1", Title: "first", ClientRequestID: "req-1",
	})
	if err != nil {
		t.Fatalf("other principal create: %v", err)
	}
	if other.Session.ID == first.Session.ID {
		t.Fatal("two principals shared one create idempotency row")
	}

	// After the key TTL the same id creates a fresh session.
	f.clock.Advance(2 * time.Minute)
	fresh, err := createWith(f, lease, hostapi.WireSessionCreateParams{
		Model: "m1", Title: "first", ClientRequestID: "req-1",
	})
	if err != nil {
		t.Fatalf("create after the key TTL: %v", err)
	}
	if fresh.Session.ID == first.Session.ID {
		t.Fatal("an expired clientRequestID row still resolved to the old session")
	}
}

// TestCreateConcurrentUniqueIDs is TC-SESSION-003: 50 concurrent creates get 50
// unique ids, every one is registered, and no reservation is left behind.
func TestCreateConcurrentUniqueIDs(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()

	const n = 50
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		ids  = make([]string, 0, n)
		errs = make(chan error, n)
	)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, err := f.call(lease, hostapi.MethodSessionCreate, hostapi.WireSessionCreateParams{
				Title: fmt.Sprintf("s-%d", i), ClientRequestID: fmt.Sprintf("req-%d", i),
			})
			if err != nil {
				errs <- err
				return
			}
			mu.Lock()
			ids = append(ids, res.(hostapi.WireCreateResult).Session.ID)
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent create: %v", err)
	}

	if len(ids) != n {
		t.Fatalf("created %d sessions, want %d", len(ids), n)
	}
	seen := make(map[string]bool, n)
	for _, id := range ids {
		if id == "" {
			t.Fatal("a concurrent create returned an empty id")
		}
		if seen[id] {
			t.Fatalf("duplicate session id %q", id)
		}
		seen[id] = true
	}
	if got := f.factory.count(); got != n {
		t.Fatalf("factory assemblies = %d, want %d", got, n)
	}
	if got := len(f.m.SessionIDs()); got != n {
		t.Fatalf("registered sessions = %d, want %d", got, n)
	}
	// Every id is registered: the reservation table is empty and no id dangles.
	f.m.mu.Lock()
	reserved := len(f.m.reserved)
	f.m.mu.Unlock()
	if reserved != 0 {
		t.Fatalf("reserved ids after all creates finished = %d, want 0", reserved)
	}
}

// TestCreateInvalidCwdAndResolution is TC-SESSION-004: an empty cwd is the
// host's startup directory, a relative one resolves against it, and a missing or
// non-directory cwd is ERR_INVALID_PARAMS with no half-initialized session left
// behind.
func TestCreateInvalidCwdAndResolution(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	sub := filepath.Join(f.cwd, "project")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	file := filepath.Join(f.cwd, "file.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	// Empty cwd → the host's startup directory.
	empty, err := createWith(f, lease, hostapi.WireSessionCreateParams{})
	if err != nil {
		t.Fatalf("create with empty cwd: %v", err)
	}
	if got, want := empty.Session.Cwd, resolvedCwd(t, f.cwd); got != want {
		t.Fatalf("empty cwd resolved to %q, want the startup dir %q", got, want)
	}
	before := len(f.m.SessionIDs())
	assemblies := f.factory.count()

	// Relative cwd → resolved against the startup directory.
	rel, err := createWith(f, lease, hostapi.WireSessionCreateParams{Cwd: "project"})
	if err != nil {
		t.Fatalf("create with relative cwd: %v", err)
	}
	if got, want := rel.Session.Cwd, resolvedCwd(t, sub); got != want {
		t.Fatalf("relative cwd resolved to %q, want %q", got, want)
	}

	// Missing directory → ERR_INVALID_PARAMS, no session left behind.
	_, err = createWith(f, lease, hostapi.WireSessionCreateParams{Cwd: filepath.Join(f.cwd, "nope")})
	if got := errCodeOf(t, err); got != hostapi.CodeInvalidParams {
		t.Fatalf("missing cwd: code = %d, want %d", got, hostapi.CodeInvalidParams)
	}
	// A file is not a directory → ERR_INVALID_PARAMS.
	_, err = createWith(f, lease, hostapi.WireSessionCreateParams{Cwd: file})
	if got := errCodeOf(t, err); got != hostapi.CodeInvalidParams {
		t.Fatalf("file cwd: code = %d, want %d", got, hostapi.CodeInvalidParams)
	}
	if got := len(f.m.SessionIDs()); got != before+1 {
		t.Fatalf("live sessions after the failed creates = %d, want %d (no half-initialized session)", got, before+1)
	}
	if got := f.factory.count(); got != assemblies+1 {
		t.Fatalf("factory assemblies after the failed creates = %d, want %d", got, assemblies+1)
	}
}

// TestForeignOwnedSessionIsHiddenAndForbidden is TC-SESSION-005: a session
// owned by another lease is ERR_FORBIDDEN on every resume mode, invisible to
// reads and unaffected by the other client.
func TestForeignOwnedSessionIsHiddenAndForbidden(t *testing.T) {
	f := newFixture(t)
	a := f.localLease()
	b := f.localLease()
	created := f.create(a)
	id := created.Session.ID
	host := f.factory.last()

	for _, mode := range []string{hostapi.ResumeModeAuto, hostapi.ResumeModeOwner} {
		_, err := f.call(b, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
			SessionID: id, Mode: mode, Subscribe: ptrBool(false),
		})
		if got := errCodeOf(t, err); got != hostapi.ErrCodeForbidden {
			t.Fatalf("resume{ %s } on a foreign-owned session: code = %d, want %d", mode, got, hostapi.ErrCodeForbidden)
		}
	}
	// Read paths answer ERR_NOT_FOUND so the session's existence does not leak.
	for _, method := range []string{hostapi.MethodSessionState, hostapi.MethodSessionHistory} {
		_, err := f.call(b, method, hostapi.WireSessionIDParams{SessionID: id})
		if got := errCodeOf(t, err); got != hostapi.ErrCodeNotFound {
			t.Fatalf("%s on a foreign-owned session: code = %d, want %d", method, got, hostapi.ErrCodeNotFound)
		}
	}

	// The owner is unaffected: it still owns, reads and drives its session.
	if s := f.m.session(id); s == nil || s.OwnerLease() != a {
		t.Fatalf("ownership changed by a foreign client: %+v", s)
	}
	if _, err := f.call(a, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: id}); err != nil {
		t.Fatalf("owner session.state after foreign attempts: %v", err)
	}
	host.setSubmit(agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r1"}, nil)
	if _, err := f.call(a, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: id, Text: "still mine", ClientPromptID: "p1",
	}); err != nil {
		t.Fatalf("owner session.prompt after foreign attempts: %v", err)
	}
}

// TestOwnerlessTakeoverAndObserverEscalation is TC-SESSION-008/009/010/023: an
// ownerless idle session is taken over by an owner token without re-assembly,
// the default includeHistory returns the history page and snapshot id, a
// repeated resume is idempotent, an observer token can never escalate, and the
// other observers keep their read-only relation.
func TestOwnerlessTakeoverAndObserverEscalation(t *testing.T) {
	f := newFixture(t)
	owner := f.localLease()
	created := f.create(owner)
	id := created.Session.ID
	host := f.factory.last()

	// Two messages in the committed history shadow, and an idle run that has
	// already completed.
	emitView(host, agenthost.ViewChanged{
		History:  agentcore.MessageList{userMsg("m1", 1), userMsg("m2", 2)},
		Complete: true, ViewRev: 2,
	})
	hub := liveSession(t, f, id).hub
	waitFor(t, func() bool { return hubHistoryLen(hub) == 2 })
	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r1", Prompt: "done"})
	emitAndWait(t, f, id, host, agenthost.Done{RunID: "r1"})

	obs := f.hello(f.m.NewHTTPPrincipal("conn-obs", hostapi.RoleObserver))
	obsHistory := f.hello(f.m.NewHTTPPrincipal("conn-obsh", hostapi.RoleObserver, hostapi.CapHistory))
	for _, l := range []string{obs, obsHistory} {
		res := resumeResult(t, f, l, hostapi.WireSessionResumeParams{
			SessionID: id, Mode: hostapi.ResumeModeObserver, Subscribe: ptrBool(false),
		})
		if res.Role != hostapi.RoleObserver {
			t.Fatalf("observer resume role = %q", res.Role)
		}
	}

	// The owner detaches: the session becomes ownerless, the observers stay.
	f.mustCall(owner, hostapi.MethodClientDetach, hostapi.WireClientDetachParams{})
	s := liveSession(t, f, id)
	if s.OwnerLease() != "" {
		t.Fatalf("owner after detach = %q, want ownerless", s.OwnerLease())
	}
	if got := len(s.Observers()); got != 2 {
		t.Fatalf("observers after the owner left = %d, want 2", got)
	}

	assemblies := f.factory.count()

	// An observer token still cannot escalate.
	_, err := f.call(obs, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(false),
	})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeForbidden {
		t.Fatalf("observer mode:owner on an ownerless idle session: code = %d, want forbidden", got)
	}

	// An owner token's fresh lease takes over: new owner, same assembly, the
	// default includeHistory (afterSeq 0) returns the first page and snapshot.
	second := f.localLease()
	took := resumeResult(t, f, second, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(false),
	})
	if took.Role != hostapi.RoleOwner {
		t.Fatalf("takeover role = %q, want owner", took.Role)
	}
	if got := f.factory.count(); got != assemblies {
		t.Fatalf("takeover re-assembled the session (assemblies %d → %d)", assemblies, got)
	}
	if took.Epoch != created.Epoch {
		t.Fatalf("takeover epoch = %q, want the live epoch %q", took.Epoch, created.Epoch)
	}
	if took.History == nil || took.HistorySnapshotID == "" || took.HistoryNextOffset == nil || took.HistoryComplete == nil {
		t.Fatalf("ownerless idle takeover must return the history page and snapshot id: %+v", took)
	}
	if got := historyTexts(resumeHistory(t, f, second, id, took)); len(got) != 2 || got[0] != "m1" || got[1] != "m2" {
		t.Fatalf("history after takeover = %v, want [m1 m2]", got)
	}
	if s.OwnerLease() != second {
		t.Fatalf("owner after takeover = %q, want %q", s.OwnerLease(), second)
	}

	// A repeated resume by the same client is idempotent: same session, same
	// epoch, no re-assembly.
	again := resumeResult(t, f, second, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(false),
	})
	if again.Epoch != took.Epoch || again.Role != hostapi.RoleOwner {
		t.Fatalf("repeated resume = epoch %q role %q, want %q/owner", again.Epoch, again.Role, took.Epoch)
	}
	if got := f.factory.count(); got != assemblies {
		t.Fatalf("a repeated resume re-assembled the session (assemblies=%d)", got)
	}

	// The other observers keep a read-only relation: they still see the state
	// and are still refused writes.
	if len(s.Observers()) != 2 {
		t.Fatalf("observers after takeover = %v, want both kept", s.Observers())
	}
	if _, err := f.call(obs, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: id}); err != nil {
		t.Fatalf("observer state after takeover: %v", err)
	}
	_, err = f.call(obs, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: id, Text: "escalate", ClientPromptID: "p-obs",
	})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeForbidden {
		t.Fatalf("observer prompt after takeover: code = %d, want forbidden", got)
	}
	// The history-capable observer can read history, the other one cannot.
	if _, err := f.call(obs, hostapi.MethodSessionHistory, hostapi.WireSessionHistoryParams{SessionID: id}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
		t.Fatalf("plain observer history: code = %d, want forbidden", errCodeOf(t, err))
	}
	if _, err := f.call(obsHistory, hostapi.MethodSessionHistory, hostapi.WireSessionHistoryParams{SessionID: id}); err != nil {
		t.Fatalf("history-capable observer history: %v", err)
	}
}

// TestDetachSemantics is TC-SESSION-011: session.detach and client.detach
// release ownership, the observer relation, the lease's subscription and its
// pending reverse requests before the call returns, without closing or
// cancelling the session, and repeating either call is idempotent.
func TestDetachSemantics(t *testing.T) {
	f := newFixture(t)
	installDelivery(f)
	owner := f.localLease()
	created := f.create(owner)
	id := created.Session.ID
	host := f.factory.last()
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("create returned no subscription")
	}
	// A running turn: detach must not cancel it.
	host.mutateSnapshot(func(s *agenthost.Snapshot) { s.Busy = true; s.Running = true; s.Operation = agenthost.OpPrompt })
	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r1", Prompt: "long"})

	// A pending reverse request of this lease fails on detach.
	var (
		mu       sync.Mutex
		resolved []error
	)
	f.m.router.register(&pendingRequest{
		RequestID: "rq-detach", SessionID: id, LeaseID: owner,
		Kind: reverseKindPermission, CreatedAt: f.clock.Now(),
		resolve: func(_ []byte, err error) {
			mu.Lock()
			resolved = append(resolved, err)
			mu.Unlock()
		},
	})

	// An observer on the same session, kept across the owner's detach.
	observer := f.hello(f.m.NewHTTPPrincipal("conn-obs", hostapi.RoleObserver))
	observerSub := resumeResult(t, f, observer, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeObserver, Subscribe: ptrBool(true),
	})
	obsSub, ok := f.m.Subscription(observerSub.SubscriptionID)
	if !ok {
		t.Fatal("observer subscription missing")
	}

	res := f.mustCall(owner, hostapi.MethodSessionDetach, hostapi.WireSessionDetachParams{SessionID: id})
	if dr, ok := res.(hostapi.WireSessionDetachResult); !ok || !dr.OK {
		t.Fatalf("session.detach = %+v", res)
	}

	// Released before the call returned: ownerless, subscription ended with a
	// detached resync, pending resolved as a failure, the run still going.
	s := liveSession(t, f, id)
	if s.OwnerLease() != "" {
		t.Fatalf("owner after detach = %q, want empty", s.OwnerLease())
	}
	frames := drainUntilEnd(t, sub)
	if len(frames) != 1 || frames[0].Event.Type != hostapi.EventTypeResyncRequired {
		t.Fatalf("owner subscription after detach = %v, want one resync.required", eventTypes(frames))
	}
	var data hostapi.WireResyncRequiredData
	eventData(t, frames[0].Event, &data)
	if data.Reason != hostapi.ResyncDetached || data.SessionID != id {
		t.Fatalf("resync data = %+v, want detached", data)
	}
	mu.Lock()
	gotResolved := append([]error(nil), resolved...)
	mu.Unlock()
	if len(gotResolved) != 1 || gotResolved[0] == nil {
		t.Fatalf("pending requests after detach = %v, want one failed", gotResolved)
	}
	if got := f.m.router.Pending(); got != 0 {
		t.Fatalf("pending table after detach = %d, want 0", got)
	}
	if snap := host.Snapshot(); !snap.Running {
		t.Fatal("detach cancelled the running turn")
	}
	if got := s.Observers(); len(got) != 1 || got[0] != observer {
		t.Fatalf("observers after the owner detached = %v, want %q kept", got, observer)
	}
	// The observer's stream is unaffected.
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: "still streaming"})
	if fr := nextFrame(t, obsSub); fr.Event.Type != hostapi.EventTypeTextDelta {
		t.Fatalf("observer frame after the owner detached = %q, want text.delta", fr.Event.Type)
	}

	// Repeating session.detach while already ownerless is idempotent.
	again := f.mustCall(owner, hostapi.MethodSessionDetach, hostapi.WireSessionDetachParams{SessionID: id}).(hostapi.WireSessionDetachResult)
	if !again.OK {
		t.Fatalf("second session.detach = %+v", again)
	}

	// The lease is still valid and the session is immediately claimable.
	if _, err := f.call(owner, hostapi.MethodSessionList, hostapi.WireSessionListParams{}); err != nil {
		t.Fatalf("list after detach: %v", err)
	}
	mutateSnapshotFor(host, func(s *agenthost.Snapshot) { s.Busy = false; s.Running = false; s.Operation = agenthost.OpIdle })
	reclaim := resumeResult(t, f, owner, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(false),
	})
	if reclaim.Role != hostapi.RoleOwner {
		t.Fatalf("reclaim role = %q, want owner", reclaim.Role)
	}

	// client.detach by the observer: drops the observation and its subscription,
	// leaves the owner alone.
	clientRes := f.mustCall(observer, hostapi.MethodClientDetach, hostapi.WireClientDetachParams{}).(hostapi.WireDetachResult)
	if !clientRes.OK || clientRes.Watching != 1 || clientRes.Detached != 0 {
		t.Fatalf("observer client.detach = %+v, want watching:1 detached:0", clientRes)
	}
	if s.OwnerLease() != owner {
		t.Fatalf("an observer's detach changed the owner to %q", s.OwnerLease())
	}
	obsFrames := drainUntilEnd(t, obsSub)
	if len(obsFrames) == 0 || obsFrames[len(obsFrames)-1].Event.Type != hostapi.EventTypeResyncRequired {
		t.Fatalf("observer subscription after client.detach = %v, want resync.required", eventTypes(obsFrames))
	}
}

// mutateSnapshotFor runs fn against the fake host's snapshot.
func mutateSnapshotFor(host *fakeHost, fn func(*agenthost.Snapshot)) { host.mutateSnapshot(fn) }

// TestCloseGraceDeadlineKeepsClosing is TC-SESSION-013: when the close grace
// elapses, session.close answers ERR_DEADLINE, the session stays closing, the
// finalizer finishes in the background and a retry observes the real result.
func TestCloseGraceDeadlineKeepsClosing(t *testing.T) {
	f := newFixture(t, func(c *Config) { c.SessionCloseGrace = 30 * time.Millisecond })
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	host.closeRes = agenthost.CloseResult{Closed: true, ResumeHint: "pigo --resume s"}
	release := host.blockClose()

	_, err := f.call(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeDeadline {
		t.Fatalf("close past the grace: code = %d, want %d", got, hostapi.ErrCodeDeadline)
	}
	s := liveSession(t, f, id)
	if !s.isClosing() {
		t.Fatal("the session must stay closing after the grace deadline")
	}
	// A retry waits for the same finalization and is still bounded by the grace.
	_, err = f.call(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeDeadline {
		t.Fatalf("retry while still finalizing: code = %d, want deadline", got)
	}
	// Release the finalizer: the session leaves the registry, and the two calls
	// above plus this wait all joined one host.Close.
	release()
	waitFor(t, func() bool { return f.m.session(id) == nil })
	if host.closeCount() != 1 {
		t.Fatalf("host.Close calls = %d, want exactly 1 (the retries joined the same finalizer)", host.closeCount())
	}
	// Once finalized the retry returns the real, cached result.
	res := f.mustCall(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id}).(hostapi.WireCloseResult)
	if !res.OK || res.ResumeHint != "pigo --resume s" {
		t.Fatalf("close after finalization = %+v, want the real result", res)
	}
	if _, ok := f.m.cachedClose(id); !ok {
		t.Fatal("the finalized session has no cached close result")
	}
}

// TestClosingAndFinalizedAccessMatrix is TC-SESSION-025 and TC-LIFE-010: while
// closing, writes answer ERR_CLOSED while reads keep working; after
// finalization general methods answer ERR_NOT_FOUND, the close result stays
// cached and idempotent, and resume rebuilds from disk as a new epoch.
func TestClosingAndFinalizedAccessMatrix(t *testing.T) {
	f := newFixture(t, func(c *Config) { c.SessionCloseGrace = 30 * time.Millisecond })
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	host.setSubmit(agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r1"}, nil)

	emitView(host, agenthost.ViewChanged{
		History:  agentcore.MessageList{userMsg("m1", 1), userMsg("m2", 2)},
		Complete: true, ViewRev: 3,
	})
	hub := liveSession(t, f, id).hub
	waitFor(t, func() bool { return hubHistoryLen(hub) == 2 })
	pinned := historyResult(t, f, lease, hostapi.WireSessionHistoryParams{SessionID: id, LimitMessages: 10})

	release := host.blockClose()
	_, err := f.call(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeDeadline {
		t.Fatalf("close past the grace: code = %d, want deadline", got)
	}

	// While closing: writes and starters answer ERR_CLOSED.
	writes := []struct {
		method string
		params any
	}{
		{hostapi.MethodSessionPrompt, hostapi.WirePromptParams{SessionID: id, Text: "x", ClientPromptID: "p1"}},
		{hostapi.MethodSessionCompact, hostapi.WireSessionIDParams{SessionID: id}},
		{hostapi.MethodSessionRebuild, hostapi.WireSessionIDParams{SessionID: id}},
		{hostapi.MethodSessionReload, hostapi.WireSessionIDParams{SessionID: id}},
		{hostapi.MethodSessionSetModel, hostapi.WireSessionSetModelParams{SessionID: id, Model: "m2"}},
		{hostapi.MethodSessionSetThinking, hostapi.WireSessionSetThinkingParams{SessionID: id, Thinking: hostapi.ThinkingHigh}},
		{hostapi.MethodSessionCancel, hostapi.WireSessionIDParams{SessionID: id}},
		{hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{SessionID: id, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(false)}},
	}
	for _, w := range writes {
		_, err := f.call(lease, w.method, w.params)
		if got := errCodeOf(t, err); got != hostapi.ErrCodeClosed {
			t.Fatalf("%s while closing: code = %d, want %d", w.method, got, hostapi.ErrCodeClosed)
		}
	}
	// Compact's ctx-aware op checks closing through sessionForControl too; the
	// reads keep working, including the pinned history snapshot.
	if _, err := f.call(lease, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: id}); err != nil {
		t.Fatalf("session.state while closing: %v", err)
	}
	page := historyResult(t, f, lease, hostapi.WireSessionHistoryParams{
		SessionID: id, SnapshotID: pinned.SnapshotID, LimitMessages: 10,
	})
	if got := historyTexts(page.Messages); len(got) != 2 || got[0] != "m1" {
		t.Fatalf("pinned history page while closing = %v, want [m1 m2]", got)
	}

	release()
	waitFor(t, func() bool { return f.m.session(id) == nil })

	// After finalization: general methods answer ERR_NOT_FOUND.
	for _, method := range []string{hostapi.MethodSessionState, hostapi.MethodSessionHistory} {
		_, err := f.call(lease, method, hostapi.WireSessionIDParams{SessionID: id})
		if got := errCodeOf(t, err); got != hostapi.ErrCodeNotFound {
			t.Fatalf("%s after finalization: code = %d, want not found", method, got)
		}
	}
	_, err = f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: id, Text: "x", ClientPromptID: "p2",
	})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeNotFound {
		t.Fatalf("prompt after finalization: code = %d, want not found (the session is not reopened)", got)
	}
	// close stays idempotent from the cache; resume has no transcript to load.
	again := f.mustCall(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id}).(hostapi.WireCloseResult)
	if _, ok := f.m.cachedClose(id); !ok || !again.OK {
		t.Fatalf("cached close result = %+v ok=%v", again, ok)
	}
	_, err = f.call(lease, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(false),
	})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeClosed {
		t.Fatalf("resume of a closed session with no transcript: code = %d, want %d", got, hostapi.ErrCodeClosed)
	}

	// With a transcript on disk the same resume rebuilds a fresh epoch.
	writePersistedSession(t, f, id, "restored-model", "restored prompt")
	reborn := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(false),
	})
	if reborn.Epoch == created.Epoch {
		t.Fatalf("resumed epoch = %q, want a fresh epoch", reborn.Epoch)
	}
	if reborn.ReplayTo != 0 {
		t.Fatalf("fresh epoch replayTo = %d, want 0", reborn.ReplayTo)
	}
	cfg := f.factory.lastConfig()
	if !cfg.Resume || cfg.SessionID != id || cfg.Model != "restored-model" {
		t.Fatalf("reload config = %+v, want Resume with the stored id and model", cfg)
	}
}

// TestIdleTTLRespectsObserversAndRuns is TC-SESSION-014: an ownerless idle
// session past the TTL is closed and removed from the registry, a persisted
// transcript can still be resumed, and an observer or a running turn keeps the
// session alive.
func TestIdleTTLRespectsObserversAndRuns(t *testing.T) {
	limits := hostapi.DefaultLimits()
	limits.SessionIdleTTLMs = 1000
	limits.LeaseTTLMs = 1_000_000
	f := newFixture(t, func(c *Config) {
		c.Limits = limits
		c.SweepInterval = 100 * time.Millisecond
	})

	sweep := func(rounds int) {
		for i := 0; i < rounds; i++ {
			f.clock.Advance(200 * time.Millisecond)
			time.Sleep(time.Millisecond)
		}
	}

	// 1. Ownerless with an observer: the observer keeps it alive.
	owner := f.localLease()
	observed := f.create(owner)
	observer := f.hello(f.m.NewHTTPPrincipal("conn-obs", hostapi.RoleObserver))
	resumeResult(t, f, observer, hostapi.WireSessionResumeParams{
		SessionID: observed.Session.ID, Mode: hostapi.ResumeModeObserver, Subscribe: ptrBool(false),
	})
	f.m.ReleaseLease(owner)
	sweep(8)
	if f.m.session(observed.Session.ID) == nil {
		t.Fatal("an ownerless session with an observer was idle-closed")
	}
	// Once the observer leaves, the same session expires.
	f.mustCall(observer, hostapi.MethodClientDetach, hostapi.WireClientDetachParams{})
	sweep(8)
	if f.m.session(observed.Session.ID) != nil {
		t.Fatal("an ownerless observer-less session past the TTL was not closed")
	}

	// 2. Ownerless with a running turn: kept alive regardless of the timer.
	owner2 := f.localLease()
	running := f.create(owner2)
	host := f.factory.last()
	host.mutateSnapshot(func(s *agenthost.Snapshot) { s.Busy = true; s.Running = true; s.Operation = agenthost.OpPrompt })
	f.m.ReleaseLease(owner2)
	sweep(8)
	if f.m.session(running.Session.ID) == nil {
		t.Fatal("an ownerless session with a running turn was idle-closed")
	}

	// 3. Ownerless idle with a persisted transcript: closed, but resumable.
	owner3 := f.localLease()
	idled := f.create(owner3)
	writePersistedSession(t, f, idled.Session.ID, "m-idle", "persisted before the idle close")
	f.m.ReleaseLease(owner3)
	sweep(8)
	if f.m.session(idled.Session.ID) != nil {
		t.Fatal("an ownerless idle session past the TTL was not closed")
	}
	if _, ok := f.m.cachedClose(idled.Session.ID); !ok {
		t.Fatal("the idle-closed session has no cached close result")
	}
	back := resumeResult(t, f, f.localLease(), hostapi.WireSessionResumeParams{
		SessionID: idled.Session.ID, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(false),
	})
	if back.Epoch == idled.Epoch {
		t.Fatalf("resumed epoch = %q, want a fresh epoch", back.Epoch)
	}
	if cfg := f.factory.lastConfig(); !cfg.Resume || cfg.Model != "m-idle" {
		t.Fatalf("idle resume config = %+v, want Resume with the stored model", cfg)
	}
}

// TestSessionListLimitAndOrder is TC-SESSION-017: limit defaults to 50, clamps
// at 200, refuses negatives, the order is stable, and a persisted row appears
// while a foreign lease's live session stays hidden.
func TestSessionListLimitAndOrder(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	other := f.localLease()

	// Three sessions with distinct UpdatedAt stamps so the order is determined.
	hosts := make([]*fakeHost, 0, 3)
	ids := make([]string, 0, 3)
	for i := 0; i < 3; i++ {
		created := f.create(lease)
		ids = append(ids, created.Session.ID)
		hosts = append(hosts, f.factory.last())
	}
	for i, h := range hosts {
		stamp := time.Unix(1700000000+int64(i+1)*10, 0).UTC()
		h.mutateSnapshot(func(s *agenthost.Snapshot) { s.Session.UpdatedAt = stamp })
	}
	// A live session owned by another lease stays hidden.
	foreign := f.create(other)

	// A persisted session the store knows about.
	persistedID := writePersistedSession(t, f, "persisted-list-row", "m", "hello")

	list := func(lease string, limit int) ([]hostapi.WireSessionSummary, error) {
		res, err := f.call(lease, hostapi.MethodSessionList, hostapi.WireSessionListParams{Limit: limit})
		if err != nil {
			return nil, err
		}
		return res.(hostapi.WireListSessionsResult).Sessions, nil
	}

	_, err := f.call(lease, hostapi.MethodSessionList, hostapi.WireSessionListParams{Limit: -1})
	if got := errCodeOf(t, err); got != hostapi.CodeInvalidParams {
		t.Fatalf("negative limit: code = %d, want invalid params", got)
	}

	all, err := list(lease, 0) // 0 → default 50
	if err != nil {
		t.Fatalf("list default: %v", err)
	}
	gotIDs := make([]string, 0, len(all))
	for _, s := range all {
		gotIDs = append(gotIDs, s.ID)
	}
	for _, id := range ids {
		if !containsStr(gotIDs, id) {
			t.Fatalf("list is missing own session %s: %v", id, gotIDs)
		}
	}
	if !containsStr(gotIDs, persistedID) {
		t.Fatalf("list is missing the persisted session %s: %v", persistedID, gotIDs)
	}
	if containsStr(gotIDs, foreign.Session.ID) {
		t.Fatalf("list leaked another lease's session %s", foreign.Session.ID)
	}
	// Order is stable across calls and newest-first by UpdatedAt.
	again, err := list(lease, 0)
	if err != nil {
		t.Fatalf("list default again: %v", err)
	}
	if len(again) != len(all) {
		t.Fatalf("list length changed between calls: %d vs %d", len(all), len(again))
	}
	for i := range all {
		if all[i].ID != again[i].ID {
			t.Fatalf("list order unstable at %d: %s vs %s", i, all[i].ID, again[i].ID)
		}
		if i > 0 && all[i-1].UpdatedAt.Before(all[i].UpdatedAt) {
			t.Fatalf("list not newest-first at %d: %v before %v", i, all[i-1].UpdatedAt, all[i].UpdatedAt)
		}
	}
	// A smaller limit truncates, keeping the newest rows.
	one, err := list(lease, 1)
	if err != nil {
		t.Fatalf("list limit=1: %v", err)
	}
	if len(one) != 1 || one[0].ID != all[0].ID {
		t.Fatalf("list limit=1 = %+v, want the newest row %s", one, all[0].ID)
	}
	// >200 is clamped to 200: the call succeeds (no error) and returns what exists.
	if _, err := list(lease, 201); err != nil {
		t.Fatalf("list limit=201: %v", err)
	}
}

// containsStr reports whether list contains s.
func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// TestPersistenceRestoreAfterClose is TC-SESSION-018: after a close, resuming
// the same id from the store rebuilds the session with the stored cwd and
// model, a new epoch and a sequence that starts again at 1.
func TestPersistenceRestoreAfterClose(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID

	f.mustCall(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id})
	writePersistedSession(t, f, id, "restored-model", "kept prompt")

	res := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(true),
	})
	if res.Epoch == created.Epoch || res.Epoch == "" {
		t.Fatalf("restored epoch = %q, want a fresh epoch (old %q)", res.Epoch, created.Epoch)
	}
	cfg := f.factory.lastConfig()
	if !cfg.Resume || cfg.SessionID != id {
		t.Fatalf("restore config = %+v, want Resume for the same id", cfg)
	}
	if cfg.Model != "restored-model" {
		t.Fatalf("restore model = %q, want the stored header's model", cfg.Model)
	}
	if got, want := cfg.Cwd, resolvedCwd(t, f.cwd); got != want {
		t.Fatalf("restore cwd = %q, want the stored cwd %q", got, want)
	}
	host := f.factory.last()
	sub, ok := f.m.Subscription(res.SubscriptionID)
	if !ok {
		t.Fatal("restore returned no subscription")
	}
	// A fresh epoch numbers its frames from 1 again.
	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r1", Prompt: "again"})
	emitAndWait(t, f, id, host, agenthost.Done{RunID: "r1"})
	frames := drain(t, sub, 2)
	if frames[0].Event.Seq != 1 || frames[1].Event.Seq != 2 {
		t.Fatalf("restored epoch seqs = %d,%d, want 1,2", frames[0].Event.Seq, frames[1].Event.Seq)
	}
	if frames[0].Event.Epoch != res.Epoch {
		t.Fatalf("restored frame epoch = %q, want %q", frames[0].Event.Epoch, res.Epoch)
	}
}

// TestLeaseRenewAndExpiry is TC-SESSION-019 for the HTTP transport: an active
// lease is renewed by hello and by calls, an idle one expires, and expiry
// releases its ownership and subscriptions without cancelling the running turn.
func TestLeaseRenewAndExpiry(t *testing.T) {
	limits := hostapi.DefaultLimits()
	limits.LeaseTTLMs = 500
	limits.SubTTLMs = 1_000_000
	f := newFixture(t, func(c *Config) {
		c.Limits = limits
		c.SweepInterval = time.Hour // sweep the expiry path by hand instead
	})

	// 1. Renewal: activity at half the TTL keeps the lease alive indefinitely.
	p := f.m.NewHTTPPrincipal("conn-renew", hostapi.RoleOwner)
	lease := f.hello(p)
	for i := 0; i < 4; i++ {
		f.clock.Advance(250 * time.Millisecond)
		res, err := f.m.Hello(p, hostapi.WireHelloParams{Version: hostapi.Version, LeaseID: lease})
		if err != nil {
			t.Fatalf("hello renew #%d: %v", i, err)
		}
		if res.LeaseID != lease {
			t.Fatalf("renew #%d returned a new lease %q, want the same %q", i, res.LeaseID, lease)
		}
		if _, err := f.call(lease, hostapi.MethodSessionList, hostapi.WireSessionListParams{}); err != nil {
			t.Fatalf("call by the renewed lease #%d: %v", i, err)
		}
	}

	// 2. Expiry: an idle HTTP lease's next call answers ERR_LEASE_EXPIRED. A
	// local socket lease never expires from idleness: it lives as long as its
	// connection (§5.1, D13) — see TestSocketLeaseLivesUntilReleased.
	expiring := f.hello(f.m.NewHTTPPrincipal("conn-http-expire", hostapi.RoleOwner))
	created := f.create(expiring)
	id := created.Session.ID
	host := f.factory.last()
	sub, _ := f.m.Subscription(created.SubscriptionID)
	host.mutateSnapshot(func(s *agenthost.Snapshot) { s.Busy = true; s.Running = true; s.Operation = agenthost.OpPrompt })
	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r1", Prompt: "long"})

	f.clock.Advance(600 * time.Millisecond)
	_, err := f.call(expiring, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: id})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeLeaseExpired {
		t.Fatalf("call by an expired lease: code = %d, want %d", got, hostapi.ErrCodeLeaseExpired)
	}
	s := liveSession(t, f, id)
	if s.OwnerLease() != "" {
		t.Fatalf("owner after lease expiry = %q, want ownerless", s.OwnerLease())
	}
	if frames := drainUntilEnd(t, sub); len(frames) == 0 || frames[len(frames)-1].Event.Type != hostapi.EventTypeResyncRequired {
		t.Fatalf("expired lease's subscription = %v, want resync.required", eventTypes(frames))
	}
	if snap := host.Snapshot(); !snap.Running {
		t.Fatal("lease expiry cancelled the running turn")
	}
	if _, ok := f.m.lease(expiring); ok {
		t.Fatal("the expired lease is still resolvable")
	}
}

// TestSocketLeaseLivesUntilReleased pins §5.1 "socket 连接存活即 lease 存活" and
// D13 "socket 的连接创建租约、断开即释放": a connection-scoped lease survives
// any idle window past leaseTtlMs (ownership, subscription and lease-free calls
// all stay valid) and is released only by ReleaseLease (connection EOF/close)
// or shutdown — never by the idle sweeper.
func TestSocketLeaseLivesUntilReleased(t *testing.T) {
	limits := hostapi.DefaultLimits()
	limits.LeaseTTLMs = 500
	limits.SubTTLMs = 1_000_000
	f := newFixture(t, func(c *Config) {
		c.Limits = limits
		// Sweep by hand far past the TTL: the sweeper must not pick the lease.
		c.SweepInterval = time.Hour
	})

	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("create returned no subscription")
	}

	// Many times the idle TTL, with the sweeper run in between.
	for i := 0; i < 4; i++ {
		f.clock.Advance(2 * time.Second)
		f.m.sweep()
	}
	if s := liveSession(t, f, id); s.OwnerLease() != lease {
		t.Fatalf("owner after 16x leaseTtl = %q, want the socket lease %q", s.OwnerLease(), lease)
	}
	if _, ok := f.m.Subscription(created.SubscriptionID); !ok {
		t.Fatal("the idle socket lease's subscription disappeared")
	}
	// The lease still drives the session and the lease-free call still resolves.
	if _, err := f.call(lease, hostapi.MethodHostStatus, struct{}{}); err != nil {
		t.Fatalf("host.status on an idle socket lease: %v", err)
	}
	if _, err := f.call(lease, hostapi.MethodSessionList, hostapi.WireSessionListParams{}); err != nil {
		t.Fatalf("session.list on an idle socket lease: %v", err)
	}
	// A live event still reaches the subscription.
	emitAndWait(t, f, id, host, agenthost.Notice{Rev: 1, Text: "still here"})
	frame := nextFrame(t, sub)
	if frame.Event.Type != hostapi.EventTypeNotice {
		t.Fatalf("subscription frame = %q, want notice (the idle lease is still subscribed)", frame.Event.Type)
	}

	// ReleaseLease (the connection EOF path) is what ends it: the session goes
	// ownerless and the subscription is told to resync.
	f.m.ReleaseLease(lease)
	if s := liveSession(t, f, id); s.OwnerLease() != "" {
		t.Fatalf("owner after ReleaseLease = %q, want ownerless", s.OwnerLease())
	}
	frames := drainUntilEnd(t, sub)
	if len(frames) == 0 || frames[len(frames)-1].Event == nil ||
		frames[len(frames)-1].Event.Type != hostapi.EventTypeResyncRequired {
		t.Fatalf("released lease's subscription frames = %v, want trailing resync.required", eventTypes(frames))
	}
	var rd hostapi.WireResyncRequiredData
	eventData(t, frames[len(frames)-1].Event, &rd)
	if rd.Reason != hostapi.ResyncLeaseReleased {
		t.Fatalf("resync reason = %q, want %q", rd.Reason, hostapi.ResyncLeaseReleased)
	}
	if _, ok := f.m.lease(lease); ok {
		t.Fatal("the released lease is still resolvable")
	}
}

// TestHelloWithDeadLeaseIDMintsFresh pins §4.2: a hello that presents a lease id
// which no longer exists — unknown, released, or an HTTP lease whose idle TTL
// elapsed — creates a fresh lease instead of resurrecting the old one.
func TestHelloWithDeadLeaseIDMintsFresh(t *testing.T) {
	limits := hostapi.DefaultLimits()
	limits.LeaseTTLMs = 500
	f := newFixture(t, func(c *Config) {
		c.Limits = limits
		c.SweepInterval = time.Hour // expire by hand through Call/Hello
	})
	p := f.m.NewHTTPPrincipal("conn-http-dead", hostapi.RoleOwner)

	// An unknown id mints a fresh lease.
	unknown, err := f.m.Hello(p, hostapi.WireHelloParams{Version: hostapi.Version, LeaseID: "l-does-not-exist"})
	if err != nil {
		t.Fatalf("hello with an unknown lease id: %v", err)
	}
	if unknown.LeaseID == "" || unknown.LeaseID == "l-does-not-exist" {
		t.Fatalf("hello with an unknown lease id returned %q", unknown.LeaseID)
	}

	// A released id mints a fresh lease.
	released, err := f.m.Hello(p, hostapi.WireHelloParams{Version: hostapi.Version})
	if err != nil {
		t.Fatalf("hello: %v", err)
	}
	// Slide the lease before releasing it (hello itself does not count as a leak
	// of the TTL; a call does).
	if _, err := f.call(released.LeaseID, hostapi.MethodSessionList, hostapi.WireSessionListParams{}); err != nil {
		t.Fatalf("session.list: %v", err)
	}
	f.m.ReleaseLease(released.LeaseID)
	afterRelease, err := f.m.Hello(p, hostapi.WireHelloParams{Version: hostapi.Version, LeaseID: released.LeaseID})
	if err != nil {
		t.Fatalf("hello with a released lease id: %v", err)
	}
	if afterRelease.LeaseID == released.LeaseID {
		t.Fatalf("hello with the released lease id %q resurrected it", released.LeaseID)
	}

	// An HTTP lease whose idle TTL elapsed is gone too: hello with its id mints
	// a fresh lease rather than renewing an expired one.
	expired, err := f.m.Hello(p, hostapi.WireHelloParams{Version: hostapi.Version})
	if err != nil {
		t.Fatalf("hello: %v", err)
	}
	f.clock.Advance(600 * time.Millisecond)
	afterExpiry, err := f.m.Hello(p, hostapi.WireHelloParams{Version: hostapi.Version, LeaseID: expired.LeaseID})
	if err != nil {
		t.Fatalf("hello with an expired lease id: %v", err)
	}
	if afterExpiry.LeaseID == expired.LeaseID {
		t.Fatalf("hello with the expired lease id %q renewed it instead of minting a fresh lease", expired.LeaseID)
	}
}

// TestResumeIncludeHistoryDuringRunAndMaintenance is TC-SESSION-020/021 for the
// manager side: a resume during a live run returns the safe-point history page
// plus the partial, with no replay; without history the history fields are
// absent (never empty placeholders); after the run the partial is gone.
func TestResumeIncludeHistoryDuringRunAndMaintenance(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	hub := liveSession(t, f, id).hub

	emitView(host, agenthost.ViewChanged{
		History:  agentcore.MessageList{userMsg("committed", 1), userMsg("prompt", 2)},
		Complete: true, ViewRev: 2,
	})
	waitFor(t, func() bool { return hubHistoryLen(hub) == 2 })
	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r1", Prompt: "prompt"})
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: "partial so far"})
	last := sessionSeq(f, id)

	// includeHistory=true during the run: history page + partial, replay empty.
	withHistory := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(0),
		IncludeHistory: ptrBool(true), Subscribe: ptrBool(false),
	})
	if len(withHistory.Replay) != 0 {
		t.Fatalf("full rebuild replay = %d frames, want none", len(withHistory.Replay))
	}
	if withHistory.ReplayFrom != last || withHistory.ReplayTo != last {
		t.Fatalf("full rebuild replayFrom/To = %d/%d, want %d", withHistory.ReplayFrom, withHistory.ReplayTo, last)
	}
	if withHistory.History == nil || withHistory.HistorySnapshotID == "" {
		t.Fatalf("includeHistory=true returned no history page: %+v", withHistory)
	}
	if got := historyTexts(resumeHistory(t, f, lease, id, withHistory)); len(got) != 2 || got[0] != "committed" {
		t.Fatalf("history during the run = %v, want the committed messages", got)
	}
	if withHistory.Partial == nil || withHistory.Partial.RunID != "r1" || withHistory.Partial.Text != "partial so far" {
		t.Fatalf("partial during the run = %+v", withHistory.Partial)
	}

	// includeHistory=false: the history fields are omitted entirely.
	noHistory := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(0),
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
	})
	if noHistory.History != nil || noHistory.HistoryNextOffset != nil ||
		noHistory.HistoryComplete != nil || noHistory.HistorySnapshotID != "" {
		t.Fatalf("includeHistory=false must omit every history field: %+v", noHistory)
	}
	if len(noHistory.Replay) != int(last) {
		t.Fatalf("incremental replay = %d frames, want %d", len(noHistory.Replay), last)
	}
	if noHistory.Partial == nil || noHistory.Partial.Text != "partial so far" {
		t.Fatalf("incremental partial = %+v", noHistory.Partial)
	}
	// The partial carries no committed turns: only runId/userPrompt/content/text/
	// thinking/tools (no "turns" field on the wire type).
	if raw, err := json.Marshal(noHistory.Partial); err != nil {
		t.Fatalf("marshal partial: %v", err)
	} else if strings.Contains(string(raw), "turns") {
		t.Fatalf("partial carries committed turns: %s", raw)
	}

	// After Done the partial is omitted on both paths.
	emitAndWait(t, f, id, host, agenthost.Done{RunID: "r1"})
	done := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(0),
		IncludeHistory: ptrBool(true), Subscribe: ptrBool(false),
	})
	if done.Partial != nil {
		t.Fatalf("partial after done = %+v, want omitted", done.Partial)
	}
}

// TestHistoryPagingBoundaries is TC-SESSION-022: the pagination contract of an
// immutable snapshot — negative arguments, out-of-range offset, the maxBytes
// clamps, one-oversize-message pages, per-page progress, the contentOmitted
// degradation, no gaps or duplicates across pages, and the bounded snapshot
// cache with its TTL.
func TestHistoryPagingBoundaries(t *testing.T) {
	limits := hostapi.DefaultLimits()
	limits.MaxHistoryPageBytes = 2048
	limits.MaxFrameBytes = 8192
	f := newFixture(t, func(c *Config) {
		c.Limits = limits
		c.HistorySnapshotTTL = time.Minute
	})
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	hub := liveSession(t, f, id).hub

	// 12 messages of ~200 bytes each: the 2048-byte page budget fits about 10.
	msgs := make(agentcore.MessageList, 0, 14)
	for i := 0; i < 12; i++ {
		msgs = append(msgs, userMsg(fmt.Sprintf("m%02d-%s", i, strings.Repeat("x", 180)), int64(i)))
	}
	// One message larger than the soft budget and one larger than the frame cap.
	msgs = append(msgs, userMsg("big-"+strings.Repeat("y", 3000), 100))
	msgs = append(msgs, userMsg("huge-"+strings.Repeat("z", 20000), 101))
	emitView(host, agenthost.ViewChanged{History: msgs, Complete: true, ViewRev: 4})
	waitFor(t, func() bool { return hubHistoryLen(hub) == len(msgs) })

	history := func(p hostapi.WireSessionHistoryParams) (hostapi.WireHistoryPage, error) {
		res, err := f.call(lease, hostapi.MethodSessionHistory, p)
		if err != nil {
			return hostapi.WireHistoryPage{}, err
		}
		return res.(hostapi.WireHistoryPage), nil
	}

	// Negative arguments are parameter errors.
	for _, p := range []hostapi.WireSessionHistoryParams{
		{SessionID: id, Offset: -1},
		{SessionID: id, LimitMessages: -1},
		{SessionID: id, MaxBytes: -1},
	} {
		_, err := f.call(lease, hostapi.MethodSessionHistory, p)
		if got := errCodeOf(t, err); got != hostapi.CodeInvalidParams {
			t.Fatalf("history %+v: code = %d, want invalid params", p, got)
		}
	}

	first := f.mustCall(lease, hostapi.MethodSessionHistory, hostapi.WireSessionHistoryParams{
		SessionID: id, LimitMessages: 100,
	}).(hostapi.WireHistoryPage)
	if first.SnapshotID == "" {
		t.Fatal("a history page must carry a snapshotId")
	}
	if len(first.Messages) == len(msgs) {
		t.Fatal("the page budget was not enforced: everything came back in one page")
	}

	// Offset past the end: empty page, complete=true, nextOffset at the end.
	tail, err := history(hostapi.WireSessionHistoryParams{SessionID: id, Offset: len(msgs) + 5, SnapshotID: first.SnapshotID})
	if err != nil {
		t.Fatalf("out-of-range offset: %v", err)
	}
	if len(tail.Messages) != 0 || !tail.Complete || tail.NextOffset != len(msgs) {
		t.Fatalf("out-of-range page = %d msgs next=%d complete=%v, want 0/%d/true",
			len(tail.Messages), tail.NextOffset, tail.Complete, len(msgs))
	}

	// A tiny maxBytes is clamped to the floor (1 KiB): the page still carries
	// more than one message rather than looping one at a time.
	tiny, err := history(hostapi.WireSessionHistoryParams{
		SessionID: id, LimitMessages: 100, MaxBytes: 1,
	})
	if err != nil {
		t.Fatalf("tiny maxBytes: %v", err)
	}
	if len(tiny.Messages) < 2 {
		t.Fatalf("maxBytes=1 returned %d message(s); the 1 KiB floor must allow several", len(tiny.Messages))
	}
	// A huge maxBytes is clamped to maxHistoryPageBytes (2048 here).
	huge, err := history(hostapi.WireSessionHistoryParams{
		SessionID: id, LimitMessages: 100, MaxBytes: 1 << 30,
	})
	if err != nil {
		t.Fatalf("huge maxBytes: %v", err)
	}
	if len(huge.Messages) >= len(msgs) {
		t.Fatalf("maxBytes=1GiB returned %d of %d messages; it must clamp to maxHistoryPageBytes", len(huge.Messages), len(msgs))
	}
	if huge.Complete {
		t.Fatal("a clamped page reported complete=true with messages left")
	}

	// Walk the whole snapshot with a 1-message page: no gaps, no duplicates,
	// every page advances, and the oversize messages get their own page.
	walked := make([]string, 0, len(msgs))
	snapshot := first.SnapshotID
	offset := 0
	oversizePages, omittedPages := 0, 0
	for pages := 0; ; pages++ {
		if pages > 200 {
			t.Fatal("pagination did not terminate")
		}
		page, err := history(hostapi.WireSessionHistoryParams{
			SessionID: id, SnapshotID: snapshot, Offset: offset, LimitMessages: 1, MaxBytes: 1 << 20,
		})
		if err != nil {
			t.Fatalf("walk page at offset %d: %v", offset, err)
		}
		if len(page.Messages) == 0 && !page.Complete {
			t.Fatalf("empty page at offset %d without complete=true", offset)
		}
		for _, m := range page.Messages {
			if len(m.Content) > 0 {
				walked = append(walked, m.Content[0].Text)
			}
		}
		if page.PageOversize {
			oversizePages++
		}
		if page.ContentOmitted {
			omittedPages++
		}
		if page.Complete {
			break
		}
		if page.NextOffset <= offset {
			t.Fatalf("page at offset %d did not advance (next=%d)", offset, page.NextOffset)
		}
		offset = page.NextOffset
	}
	if len(walked) != len(msgs) {
		t.Fatalf("paged walk returned %d messages, want %d (no gaps, no duplicates)", len(walked), len(msgs))
	}
	for i := range msgs {
		want := msgs[i].(agentcore.UserMessage).Content[0].(agentcore.TextContent).Text
		if i == len(msgs)-1 {
			// The message above the frame limit is degraded, not dropped.
			if !strings.HasPrefix(walked[i], "[content omitted") {
				t.Fatalf("walked message %d = %q…, want the content-omitted placeholder", i, walked[i][:min(len(walked[i]), 16)])
			}
			continue
		}
		if !strings.HasPrefix(walked[i], strings.SplitN(want, "-", 2)[0]) {
			t.Fatalf("walked message %d = %q…, want the message at that index", i, walked[i][:min(len(walked[i]), 16)])
		}
	}
	if oversizePages == 0 {
		t.Fatal("no page reported pageOversize for the oversize messages")
	}
	if omittedPages == 0 {
		t.Fatal("no page reported contentOmitted for the message above the frame limit")
	}

	// contentOmitted on the page is accompanied by a degraded message.
	page, err := history(hostapi.WireSessionHistoryParams{
		SessionID: id, SnapshotID: snapshot, Offset: len(msgs) - 1, LimitMessages: 1,
	})
	if err != nil {
		t.Fatalf("last page: %v", err)
	}
	if !page.ContentOmitted || len(page.Messages) != 1 || !page.Messages[0].ContentOmitted {
		t.Fatalf("the over-frame message page = %+v, want contentOmitted on page and message", page)
	}

	// A subscription replacement does not clear a pinned snapshot.
	snapshot = first.SnapshotID
	if _, err := history(hostapi.WireSessionHistoryParams{SessionID: id, SnapshotID: snapshot}); err != nil {
		t.Fatalf("snapshot before a resume: %v", err)
	}
	resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(sessionSeq(f, id)),
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(true),
	})
	if _, err := history(hostapi.WireSessionHistoryParams{SessionID: id, SnapshotID: snapshot}); err != nil {
		t.Fatalf("a resume cleared a pinned snapshot: %v", err)
	}
}

// TestHistorySnapshotCacheBoundsAndTTL is TC-SESSION-022's cache half: the
// pinned-snapshot cache is bounded (oldest evicted first), entries expire with
// the TTL, and a closing session's snapshot stays readable.
func TestHistorySnapshotCacheBoundsAndTTL(t *testing.T) {
	limits := hostapi.DefaultLimits()
	limits.MaxHistorySnapshots = 2
	limits.LeaseTTLMs = 24 * 3600 * 1000 // the TTL advance below must not expire the lease
	f := newFixture(t, func(c *Config) {
		c.Limits = limits
		c.HistorySnapshotTTL = time.Minute
		c.SessionCloseGrace = 30 * time.Millisecond
	})
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()

	emitView(host, agenthost.ViewChanged{
		History:  agentcore.MessageList{userMsg("a", 1), userMsg("b", 2)},
		Complete: true, ViewRev: 2,
	})
	hub := liveSession(t, f, id).hub
	waitFor(t, func() bool { return hubHistoryLen(hub) == 2 })

	history := func(p hostapi.WireSessionHistoryParams) (hostapi.WireHistoryPage, error) {
		res, err := f.call(lease, hostapi.MethodSessionHistory, p)
		if err != nil {
			return hostapi.WireHistoryPage{}, err
		}
		return res.(hostapi.WireHistoryPage), nil
	}
	pin := func() hostapi.WireHistoryPage {
		t.Helper()
		page, err := history(hostapi.WireSessionHistoryParams{SessionID: id, LimitMessages: 1})
		if err != nil {
			t.Fatalf("pin snapshot: %v", err)
		}
		if page.SnapshotID == "" {
			t.Fatal("a pin returned no snapshotId")
		}
		return page
	}

	s1 := pin()
	s2 := pin()
	s3 := pin()
	if s2.SnapshotID == s1.SnapshotID || s3.SnapshotID == s2.SnapshotID {
		t.Fatalf("snapshot ids repeat: %q %q %q", s1.SnapshotID, s2.SnapshotID, s3.SnapshotID)
	}
	// Oldest evicted, the two newest still resolve.
	if _, err := history(hostapi.WireSessionHistoryParams{SessionID: id, SnapshotID: s1.SnapshotID}); errCodeOf(t, err) != hostapi.ErrCodeNotFound {
		t.Fatalf("the evicted snapshot: code = %d, want not found", errCodeOf(t, err))
	}
	if _, err := history(hostapi.WireSessionHistoryParams{SessionID: id, SnapshotID: s2.SnapshotID}); err != nil {
		t.Fatalf("second-newest snapshot: %v", err)
	}
	if _, err := history(hostapi.WireSessionHistoryParams{SessionID: id, SnapshotID: s3.SnapshotID}); err != nil {
		t.Fatalf("newest snapshot: %v", err)
	}

	// A closing session keeps its pinned snapshot readable.
	release := host.blockClose()
	if _, err := f.call(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id}); errCodeOf(t, err) != hostapi.ErrCodeDeadline {
		t.Fatalf("close past the grace: code = %d, want deadline", errCodeOf(t, err))
	}
	page, err := history(hostapi.WireSessionHistoryParams{SessionID: id, SnapshotID: s3.SnapshotID})
	if err != nil {
		t.Fatalf("pinned snapshot while closing: %v", err)
	}
	if got := historyTexts(page.Messages[1:]); len(got) != 1 || got[0] != "b" {
		t.Fatalf("closing snapshot page = %v, want [b]", got)
	}

	// The TTL expires the entry.
	f.clock.Advance(2 * time.Minute)
	if _, err := history(hostapi.WireSessionHistoryParams{SessionID: id, SnapshotID: s3.SnapshotID}); errCodeOf(t, err) != hostapi.ErrCodeNotFound {
		t.Fatalf("an expired snapshot: code = %d, want not found", errCodeOf(t, err))
	}
	release()
	waitFor(t, func() bool { return f.m.session(id) == nil })
}

// TestShutdownOrderAndGrace is TC-SESSION-016 / TC-LIFE-001: shutdown stops
// accepting work, publishes server.shutdown, calls OnServerShutdown before the
// hosts are closed, finalizes every session, releases every lease and reports
// {ok:true,timedOut:false}; a close grace that cannot finish answers
// {ok:false,timedOut:true} without a JSON-RPC error, and a second shutdown is
// idempotent.
func TestShutdownOrderAndGrace(t *testing.T) {
	t.Run("order", func(t *testing.T) {
		var (
			mu    sync.Mutex
			order []string
		)
		record := func(step string) {
			mu.Lock()
			order = append(order, step)
			mu.Unlock()
		}
		f := newFixture(t, func(c *Config) {
			c.OnServerShutdown = func(reason string) { record("server.shutdown:" + reason) }
			c.SessionCloseGrace = 2 * time.Second
		})
		lease := f.localLease()
		created := f.create(lease)
		host := f.factory.last()
		host.setOnClose(func() { record("host.close") })
		sub, _ := f.m.Subscription(created.SubscriptionID)
		release := host.blockClose()

		done := make(chan hostapi.WireShutdownResult, 1)
		go func() { done <- f.m.Shutdown(context.Background(), hostapi.ShutdownReasonSignal) }()

		// Wait until the shutdown callback ran: the control frame is already out
		// and the finalizer is blocked in host.Close.
		waitFor(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(order) == 1
		})
		// New requests are refused while shutdown is in flight.
		if _, err := f.call(lease, hostapi.MethodSessionList, hostapi.WireSessionListParams{}); errCodeOf(t, err) != hostapi.ErrCodeClosed {
			t.Fatalf("call during shutdown: code = %d, want closed", errCodeOf(t, err))
		}
		// The client sees server.shutdown before session.closed.
		frame := nextFrame(t, sub)
		if frame.Event.Type != hostapi.EventTypeServerShutdown {
			t.Fatalf("first frame during shutdown = %q, want server.shutdown", frame.Event.Type)
		}
		var data hostapi.WireServerShutdownData
		eventData(t, frame.Event, &data)
		if data.Reason != hostapi.ShutdownReasonSignal {
			t.Fatalf("server.shutdown reason = %q, want %q", data.Reason, hostapi.ShutdownReasonSignal)
		}

		release()
		res := <-done
		if !res.OK || res.TimedOut {
			t.Fatalf("shutdown = %+v, want ok", res)
		}
		mu.Lock()
		got := append([]string(nil), order...)
		mu.Unlock()
		if len(got) != 2 || got[0] != "server.shutdown:signal" || got[1] != "host.close" {
			t.Fatalf("shutdown order = %v, want server.shutdown before host.close", got)
		}
		// The terminal frame follows, the session is gone and its lease released.
		tail := drainUntilEnd(t, sub)
		if len(tail) == 0 || tail[len(tail)-1].Event.Type != hostapi.EventTypeSessionClosed {
			t.Fatalf("stream tail after shutdown = %v, want session.closed", eventTypes(tail))
		}
		if len(f.m.SessionIDs()) != 0 {
			t.Fatalf("sessions after shutdown = %v", f.m.SessionIDs())
		}
		f.m.mu.Lock()
		leases := len(f.m.leases)
		f.m.mu.Unlock()
		if leases != 0 {
			t.Fatalf("leases after shutdown = %d, want 0", leases)
		}
		if f.m.router.Pending() != 0 {
			t.Fatalf("pending reverse requests after shutdown = %d, want 0", f.m.router.Pending())
		}
		// A second shutdown is idempotent.
		again := f.m.Shutdown(context.Background(), hostapi.ShutdownReasonShutdown)
		if !again.OK {
			t.Fatalf("second shutdown = %+v, want ok", again)
		}
	})

	t.Run("grace timeout", func(t *testing.T) {
		f := newFixture(t, func(c *Config) { c.SessionCloseGrace = 30 * time.Millisecond })
		lease := f.localLease()
		created := f.create(lease)
		host := f.factory.last()
		release := host.blockClose()
		defer release()

		start := time.Now()
		res := f.m.Shutdown(context.Background(), hostapi.ShutdownReasonShutdown)
		if res.OK || !res.TimedOut {
			t.Fatalf("shutdown past the grace = %+v, want {ok:false,timedOut:true}", res)
		}
		if res.Error != nil {
			t.Fatalf("a timed-out shutdown carries no JSON-RPC error: %+v", res.Error)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatal("shutdown did not respect the close grace")
		}
		// The finalizer is still running in the background; once it finishes the
		// session leaves the registry.
		release()
		waitFor(t, func() bool { return f.m.session(created.Session.ID) == nil })
	})
}

// TestGraceTimeoutRetryObservesTheFinalizer is TC-SESSION-013's "retry waits for
// the real result" half: the background finalizer's outcome is what the retry
// returns, including a persist warning.
func TestGraceTimeoutRetryObservesTheFinalizer(t *testing.T) {
	f := newFixture(t, func(c *Config) { c.SessionCloseGrace = 20 * time.Millisecond })
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	host.closeRes = agenthost.CloseResult{Closed: true, ResumeHint: "hint", PersistErr: errors.New("disk full")}
	release := host.blockClose()

	_, err := f.call(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeDeadline {
		t.Fatalf("first close: code = %d, want deadline", got)
	}
	// While the finalizer is still blocked, a write keeps answering ERR_CLOSED.
	if _, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: id, Text: "x", ClientPromptID: "p1",
	}); errCodeOf(t, err) != hostapi.ErrCodeClosed {
		t.Fatalf("prompt while the finalizer runs: code = %d, want closed", errCodeOf(t, err))
	}

	release()
	waitFor(t, func() bool { return f.m.session(id) == nil })
	res, err := f.call(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id})
	if err != nil {
		t.Fatalf("close retry after the finalizer finished: %v", err)
	}
	cr := res.(hostapi.WireCloseResult)
	if !cr.OK || cr.ResumeHint != "hint" || cr.SaveWarning == nil || cr.SaveWarning.Code != hostapi.ErrCodePersistFailed {
		t.Fatalf("close retry = %+v, want the finalizer's result with a persist warning", cr)
	}
}
