// This file holds the P3 acceptance-review regression tests
// (spec-host-standard-interface §3.4, §3.5, §4.2, §4.3, §4.6, §4.7, §5.4, §6.1,
// §6.4) plus the round-4 review fixes D1-D12: shutdown for HTTP owner tokens,
// single-flight idempotency under concurrency, session-id traversal validation,
// principal-scoped lease renewal, list visibility of live foreign sessions, the
// closing/resume matrix, session.detach's pending scope, persisted-resume
// policy seeds, pre-claim resume validation, atomic create retries, policy
// transition order, deterministic session.list ordering and limits, timeout
// propagation to hello.limits/Spec, UTC session DTO timestamps, the shared trust
// manager, the Subscription accessors and MarkOpened, epoch-checked reverse
// request resolution, the LRU snapshot cache and the reverse-request router
// seams. The round-2 findings add the ControlQueueBytes bound on control
// frames, the repeated-drop fix for control frames that overshot it and the
// wire-level negative afterSeq case of TC-SESSION-026.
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
	"github.com/roberChen/pigo/internal/session"
)

// TestHostShutdownAcceptsAnHttpOwnerToken pins §4.3 host.shutdown: an owner
// token — local socket control connection or HTTP owner token — may shut the
// host down and gets the WireShutdownResult; an observer token is refused and
// the host keeps serving.
func TestHostShutdownAcceptsAnHttpOwnerToken(t *testing.T) {
	f := newFixture(t)
	owner := f.hello(f.m.NewHTTPPrincipal("conn-owner-shutdown", hostapi.RoleOwner))

	res, err := f.call(owner, hostapi.MethodHostShutdown, struct{}{})
	if err != nil {
		t.Fatalf("HTTP owner token host.shutdown: %v", err)
	}
	shutdown, ok := res.(hostapi.WireShutdownResult)
	if !ok {
		t.Fatalf("host.shutdown returned %T, want hostapi.WireShutdownResult", res)
	}
	if !shutdown.OK || shutdown.TimedOut || shutdown.Error != nil {
		t.Fatalf("host.shutdown = %+v, want {ok:true,timedOut:false}", shutdown)
	}
}

// TestHostShutdownRefusesAnObserverToken is the negative half of the same rule:
// an observer token answers ERR_FORBIDDEN and the host is still alive.
func TestHostShutdownRefusesAnObserverToken(t *testing.T) {
	f := newFixture(t)
	observer := f.hello(f.m.NewHTTPPrincipal("conn-obs-shutdown", hostapi.RoleObserver))

	_, err := f.call(observer, hostapi.MethodHostShutdown, struct{}{})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeForbidden {
		t.Fatalf("observer host.shutdown: code = %d, want %d (forbidden)", got, hostapi.ErrCodeForbidden)
	}
	// The host did not shut down: an owner token still creates a session.
	owner := f.hello(f.m.NewHTTPPrincipal("conn-owner-still-alive", hostapi.RoleOwner))
	if created := f.create(owner); created.Session.ID == "" {
		t.Fatal("the host refused to create a session after a refused shutdown")
	}
}

// TestConcurrentCreateRetryAssemblesOneSession pins §4.6 session.create
// idempotency under concurrency: N goroutines that retry the same
// (principal, clientRequestID) while the first assembly is still in flight must
// produce exactly one factory assembly, one live session, and consistent
// results.
func TestConcurrentCreateRetryAssemblesOneSession(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	f.factory.setNext(func(cfg SessionConfig) (*fakeHost, error) {
		first := false
		once.Do(func() { first = true })
		if first {
			close(entered)
			<-release
		}
		return newFakeHost(cfg.Cwd), nil
	})

	const n = 8
	var wg sync.WaitGroup
	results := make([]hostapi.WireCreateResult, n)
	errs := make([]error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = createWith(f, lease, hostapi.WireSessionCreateParams{
				Title: "same request", ClientRequestID: "retry-create-key",
			})
		}(i)
	}
	close(start)
	select {
	case <-entered:
	case <-time.After(frameTimeout):
		t.Fatal("the first create never reached the factory")
	}
	// Give the other retries time to queue on the per-key gate, then let the
	// first assembly finish. (The assertion below holds either way: the gate
	// serializes them and the loser observes the finished idempotency row.)
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("retry #%d: %v", i, err)
		}
		if results[i].Session.ID != results[0].Session.ID {
			t.Fatalf("retry #%d returned session %q, want %q", i, results[i].Session.ID, results[0].Session.ID)
		}
		if results[i].Epoch != results[0].Epoch {
			t.Fatalf("retry #%d returned epoch %q, want %q", i, results[i].Epoch, results[0].Epoch)
		}
	}
	if got := f.factory.count(); got != 1 {
		t.Fatalf("factory assemblies = %d, want 1 (concurrent retries must not assemble twice)", got)
	}
	if got := len(f.m.SessionIDs()); got != 1 {
		t.Fatalf("live sessions = %d, want 1: %v", got, f.m.SessionIDs())
	}
}

// TestFailedCreateDoesNotPoisonIdempotency pins the failure half of §4.6: a
// create whose factory fails writes no idempotency row and leaves no
// reservation, so the same clientRequestID succeeds on the retry.
func TestFailedCreateDoesNotPoisonIdempotency(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()

	var (
		mu    sync.Mutex
		calls int
	)
	f.factory.setNext(func(cfg SessionConfig) (*fakeHost, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			return nil, errFakeFactory
		}
		return newFakeHost(cfg.Cwd), nil
	})

	if _, err := createWith(f, lease, hostapi.WireSessionCreateParams{ClientRequestID: "retry-after-fail"}); err == nil {
		t.Fatal("the first create was expected to fail")
	}
	res, err := createWith(f, lease, hostapi.WireSessionCreateParams{ClientRequestID: "retry-after-fail"})
	if err != nil {
		t.Fatalf("retry after a failed create: %v", err)
	}
	if res.Session.ID == "" {
		t.Fatal("the retry returned no session id")
	}
	mu.Lock()
	gotCalls := calls
	mu.Unlock()
	if gotCalls != 2 {
		t.Fatalf("factory calls = %d, want 2 (the failed attempt must not poison the table)", gotCalls)
	}
	if got := len(f.m.SessionIDs()); got != 1 {
		t.Fatalf("live sessions after the failed-then-retried create = %d, want 1", got)
	}
	f.m.mu.Lock()
	reserved := len(f.m.reserved)
	f.m.mu.Unlock()
	if reserved != 0 {
		t.Fatalf("reserved ids = %d, want 0", reserved)
	}
}

// TestCreateIdempotencyIsScopedToPrincipalIdentity pins the §4.6 scope: the row
// is keyed by the principal's stable identity, not by the lease. A second lease
// of the same token replays the row (and is refused because the first lease
// owns the session) instead of assembling a duplicate; a different token gets
// its own session.
func TestCreateIdempotencyIsScopedToPrincipalIdentity(t *testing.T) {
	f := newFixture(t)
	p := f.m.NewHTTPPrincipal("token-create-scope", hostapi.RoleOwner)
	first := f.hello(p)
	second := f.hello(p)
	if first == second {
		t.Fatal("two hellos minted the same lease")
	}

	created, err := createWith(f, first, hostapi.WireSessionCreateParams{ClientRequestID: "same-token-req"})
	if err != nil {
		t.Fatalf("create on the first lease: %v", err)
	}
	_, err = createWith(f, second, hostapi.WireSessionCreateParams{ClientRequestID: "same-token-req"})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeForbidden {
		t.Fatalf("same token, other lease, same clientRequestID: code = %d, want %d (the row is principal-scoped)", got, hostapi.ErrCodeForbidden)
	}
	if got := f.factory.count(); got != 1 {
		t.Fatalf("factory assemblies = %d, want 1", got)
	}

	otherToken := f.hello(f.m.NewHTTPPrincipal("token-other-scope", hostapi.RoleOwner))
	other, err := createWith(f, otherToken, hostapi.WireSessionCreateParams{ClientRequestID: "same-token-req"})
	if err != nil {
		t.Fatalf("create for another token with the same clientRequestID: %v", err)
	}
	if other.Session.ID == created.Session.ID {
		t.Fatal("two tokens shared one create idempotency row")
	}
}

// TestConcurrentPromptRetrySubmitsOnce pins §4.6 session.prompt idempotency
// under concurrency: N goroutines with the same clientPromptID must reach the
// host's Submit exactly once, and every caller gets the accepted result.
func TestConcurrentPromptRetrySubmitsOnce(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	host.script(func(h *fakeHost) {
		h.submitResult = agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "run-idem"}
		h.onSubmit = func() {
			first := false
			once.Do(func() { first = true })
			if first {
				close(entered)
				<-release
			}
		}
	})

	const n = 8
	var wg sync.WaitGroup
	results := make([]hostapi.WireSubmitResult, n)
	errs := make([]error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			raw, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
				SessionID: id, Text: "hello", ClientPromptID: "retry-prompt-key",
			})
			if err != nil {
				errs[i] = err
				return
			}
			out, ok := raw.(hostapi.WireSubmitResult)
			if !ok {
				errs[i] = &unexpectedResultError{got: raw}
				return
			}
			results[i] = out
		}(i)
	}
	close(start)
	select {
	case <-entered:
	case <-time.After(frameTimeout):
		t.Fatal("the first prompt never reached Submit")
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("prompt retry #%d: %v", i, err)
		}
		if results[i] != results[0] {
			t.Fatalf("prompt retry #%d = %+v, want %+v", i, results[i], results[0])
		}
	}
	if got := len(host.submitRequests()); got != 1 {
		t.Fatalf("host saw %d submits, want 1 (concurrent retries must not append the message twice)", got)
	}
}

// unexpectedResultError reports an unexpected rpc result type from a goroutine
// (t.Fatalf may not be called off the test goroutine).
type unexpectedResultError struct{ got any }

func (e *unexpectedResultError) Error() string { return "unexpected result type" }

// TestFailedPromptDoesNotPoisonIdempotency pins the failure half of §4.6 for
// session.prompt: a Submit that errors (or is refused) writes no row, so the
// retry with the same clientPromptID reaches the host again and is remembered.
func TestFailedPromptDoesNotPoisonIdempotency(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()

	host.script(func(h *fakeHost) {
		h.submitResult = agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r-after-fail"}
		h.submitErr = errFakeFactory
	})
	if _, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: id, Text: "hello", ClientPromptID: "p-retry-after-fail",
	}); err == nil {
		t.Fatal("the first prompt was expected to fail")
	}

	host.script(func(h *fakeHost) { h.submitErr = nil })
	res, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: id, Text: "hello", ClientPromptID: "p-retry-after-fail",
	})
	if err != nil {
		t.Fatalf("retry after a failed prompt: %v", err)
	}
	first, ok := res.(hostapi.WireSubmitResult)
	if !ok || first.State != hostapi.SubmitStateStarted || first.RunID != "r-after-fail" {
		t.Fatalf("retry result = %+v", res)
	}
	if got := len(host.submitRequests()); got != 2 {
		t.Fatalf("host saw %d submits, want 2 (the failed attempt must not poison the table)", got)
	}

	// The successful retry is now the remembered row.
	again, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: id, Text: "hello", ClientPromptID: "p-retry-after-fail",
	})
	if err != nil {
		t.Fatalf("idempotent replay after the retry: %v", err)
	}
	if again != first {
		t.Fatalf("replay = %+v, want %+v", again, first)
	}
	if got := len(host.submitRequests()); got != 2 {
		t.Fatalf("host saw %d submits after the replay, want 2", got)
	}
}

// TestSessionIDValidationRejectsTraversal pins the §5.4 session-id hygiene: a
// client-supplied id that carries a path separator, a NUL or a traversal
// component is refused with ERR_INVALID_PARAMS before it can reach the session
// store or the factory — even when a file for the traversal target exists —
// while well-formed persisted ids (including the non-timestamp ids earlier
// builds wrote) still resume.
func TestSessionIDValidationRejectsTraversal(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()

	// A valid persisted id still resumes.
	valid := writePersistedSession(t, f, "stored-valid-1", "m", "kept prompt")
	if res, err := createWith(f, lease, hostapi.WireSessionCreateParams{}); err != nil {
		t.Fatalf("create: %v", err)
	} else if res.Session.ID == "" {
		t.Fatal("create returned no id")
	}
	// A second persisted session is resumed to prove the valid path works.
	resumed := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: valid, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(false),
	})
	if resumed.Epoch == "" {
		t.Fatal("a valid persisted session did not resume")
	}
	assembliesBefore := f.factory.count()

	// Plant a real transcript at the path a traversal would reach, so a missing
	// validation would actually load it (and leak its id/content into the reply).
	if f.m.store == nil {
		t.Fatal("the fixture has no session store")
	}
	escapeID := "../escape-persisted"
	escapePath := filepath.Join(filepath.Dir(f.m.store.Dir()), "escape-persisted.jsonl")
	// Store.Save refuses the traversal id now (session.ValidateID), so the file is
	// planted at the path a traversal would resolve to instead: the test's point is
	// that the manager refuses the id *before* reaching the store.
	plantSessionFile(t, escapePath, escapeID, "SECRET-ESCAPE")
	if _, err := os.Stat(escapePath); err != nil {
		t.Fatalf("the traversal target was not planted: %v", err)
	}

	badIDs := []string{
		"../../etc/passwd",
		escapeID,
		"/etc/passwd",
		"a/b",
		`a\b`,
		"..",
		".",
		"sess\x00x",
	}
	idParam := func(id string) any { return hostapi.WireSessionIDParams{SessionID: id} }
	methods := []struct {
		method string
		params func(id string) any
	}{
		{hostapi.MethodSessionResume, func(id string) any {
			return hostapi.WireSessionResumeParams{SessionID: id, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(false)}
		}},
		{hostapi.MethodSessionState, idParam},
		{hostapi.MethodSessionHistory, func(id string) any { return hostapi.WireSessionHistoryParams{SessionID: id} }},
		{hostapi.MethodSessionPrompt, func(id string) any {
			return hostapi.WirePromptParams{SessionID: id, Text: "x", ClientPromptID: "p1"}
		}},
		{hostapi.MethodSessionClose, idParam},
		{hostapi.MethodSessionCancel, idParam},
		{hostapi.MethodSessionView, idParam},
		{hostapi.MethodSessionCommands, idParam},
		{hostapi.MethodSessionCompact, idParam},
		{hostapi.MethodSessionRebuild, idParam},
		{hostapi.MethodSessionReload, idParam},
		{hostapi.MethodSessionFetchModels, idParam},
		{hostapi.MethodSessionListModels, idParam},
		{hostapi.MethodSessionListSkills, idParam},
		{hostapi.MethodSessionDetach, func(id string) any { return hostapi.WireSessionDetachParams{SessionID: id} }},
		{hostapi.MethodSessionReport, func(id string) any {
			return hostapi.WireSessionReportParams{SessionID: id, Kind: hostapi.ReportKindStatus}
		}},
		{hostapi.MethodSessionSetModel, func(id string) any {
			return hostapi.WireSessionSetModelParams{SessionID: id, Model: "m"}
		}},
		{hostapi.MethodSessionSetThinking, func(id string) any {
			return hostapi.WireSessionSetThinkingParams{SessionID: id, Thinking: hostapi.ThinkingHigh}
		}},
		{hostapi.MethodSessionSetMCP, func(id string) any {
			return hostapi.WireSessionSetMCPParams{SessionID: id, Name: "n", On: true}
		}},
		{hostapi.MethodSessionSkillDetail, func(id string) any {
			return hostapi.WireSkillDetailParams{SessionID: id, Name: "skill-a"}
		}},
		{hostapi.MethodSessionComposePrompt, func(id string) any {
			return hostapi.WireComposePromptParams{SessionID: id, Prompt: "p"}
		}},
		{hostapi.MethodSessionInvoke, func(id string) any {
			return hostapi.WireSessionInvokeParams{SessionID: id, Line: "/status"}
		}},
	}
	for _, id := range badIDs {
		for _, m := range methods {
			_, err := f.call(lease, m.method, m.params(id))
			if err == nil {
				t.Fatalf("%s accepted the malformed sessionId %q", m.method, id)
			}
			if got := errCodeOf(t, err); got != hostapi.CodeInvalidParams {
				t.Fatalf("%s with the malformed sessionId %q: code = %d, want %d",
					m.method, id, got, hostapi.CodeInvalidParams)
			}
			var we *hostapi.WireError
			if errors.As(err, &we) {
				if strings.Contains(we.Message, "escape-persisted") || strings.Contains(we.Message, "SECRET") {
					t.Fatalf("%s leaked the traversal target in its message: %q", m.method, we.Message)
				}
			}
		}
	}
	// Nothing was assembled or registered from the malformed ids.
	if got := f.factory.count(); got != assembliesBefore {
		t.Fatalf("factory assemblies after the malformed ids = %d, want %d", got, assembliesBefore)
	}
	for _, id := range f.m.SessionIDs() {
		for _, bad := range badIDs {
			if id == bad {
				t.Fatalf("a malformed id %q was registered as a session", id)
			}
		}
	}
}

// TestHelloRenewalIsScopedToThePrincipal pins §4.2/§6.3: a hello only renews a
// lease minted for the same principal identity, transport and role. Any other
// caller presenting the lease id gets a new lease and leaves the old one
// untouched.
func TestHelloRenewalIsScopedToThePrincipal(t *testing.T) {
	f := newFixture(t)
	ownerP := f.m.NewHTTPPrincipal("token-owner-renew", hostapi.RoleOwner)
	ownerLease := f.hello(ownerP)

	// Same identity, transport and role: the lease is renewed in place.
	renewed, err := f.m.Hello(f.m.NewHTTPPrincipal("token-owner-renew", hostapi.RoleOwner), hostapi.WireHelloParams{
		Version: hostapi.Version, LeaseID: ownerLease,
	})
	if err != nil {
		t.Fatalf("hello renewal: %v", err)
	}
	if renewed.LeaseID != ownerLease {
		t.Fatalf("same principal got lease %q, want the same %q", renewed.LeaseID, ownerLease)
	}

	// A session owned by the owner lease, so the identity confusion would be
	// observable.
	created := f.create(ownerLease)
	sessionID := created.Session.ID

	stored, ok := f.m.lease(ownerLease)
	if !ok {
		t.Fatal("the owner lease disappeared")
	}
	beforeActivity := stored.LastActivity()
	f.clock.Advance(100 * time.Millisecond)

	foreign := []struct {
		name string
		p    *Principal
	}{
		{"other token", f.m.NewHTTPPrincipal("token-observer-renew", hostapi.RoleObserver)},
		{"same token, other role", f.m.NewHTTPPrincipal("token-owner-renew", hostapi.RoleObserver)},
		{"same identity, other transport", f.m.NewLocalPrincipal("token-owner-renew")},
	}
	for _, c := range foreign {
		res, err := f.m.Hello(c.p, hostapi.WireHelloParams{Version: hostapi.Version, LeaseID: ownerLease})
		if err != nil {
			t.Fatalf("%s hello with the owner lease id: %v", c.name, err)
		}
		if res.LeaseID == ownerLease {
			t.Fatalf("%s renewed the owner's lease %q", c.name, ownerLease)
		}
		fresh, ok := f.m.lease(res.LeaseID)
		if !ok {
			t.Fatalf("%s got lease %q that is not registered", c.name, res.LeaseID)
		}
		if fresh.Principal().Role != c.p.Role || fresh.Principal().Transport != c.p.Transport {
			t.Fatalf("%s got a lease with role %q transport %q, want %q/%q",
				c.name, fresh.Principal().Role, fresh.Principal().Transport, c.p.Role, c.p.Transport)
		}
		// The fresh lease cannot read the owner's session.
		if _, err := f.call(res.LeaseID, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: sessionID}); err == nil {
			t.Fatalf("%s could read the owner's session through the presented lease id", c.name)
		} else if got := errCodeOf(t, err); got != hostapi.ErrCodeNotFound && got != hostapi.ErrCodeForbidden {
			t.Fatalf("%s session.state: code = %d, want not-found/forbidden", c.name, got)
		}
	}

	// The old lease is untouched: same principal, same role, same activity time
	// (the foreign hellos did not slide its TTL), and still the session's owner.
	after, ok := f.m.lease(ownerLease)
	if !ok {
		t.Fatal("the owner lease disappeared after foreign hellos")
	}
	if after.Principal().IdentityKey() != "token-owner-renew" || after.Principal().Role != hostapi.RoleOwner {
		t.Fatalf("owner lease principal = %q/%q, want token-owner-renew/owner",
			after.Principal().IdentityKey(), after.Principal().Role)
	}
	if !after.LastActivity().Equal(beforeActivity) {
		t.Fatalf("owner lease lastActivity moved %v → %v: a foreign hello touched it", beforeActivity, after.LastActivity())
	}
	if got := liveSession(t, f, sessionID).OwnerLease(); got != ownerLease {
		t.Fatalf("session owner = %q, want %q", got, ownerLease)
	}
}

// TestSessionListHidesForeignLiveSessionsFromTheStore pins §6.1 list visibility:
// a live session owned by another lease is hidden even when its transcript is
// already on disk, while a genuinely non-live persisted session is listed.
func TestSessionListHidesForeignLiveSessionsFromTheStore(t *testing.T) {
	f := newFixture(t)
	first := f.localLease()
	created := f.create(first)
	liveID := created.Session.ID

	// The live session has already persisted (as it would after a turn).
	writePersistedSession(t, f, liveID, "m", "live transcript")
	// A cold, non-live persisted session the store legitimately lists.
	coldID := writePersistedSession(t, f, "persisted-cold-1", "m", "cold transcript")

	second := f.localLease()
	listIDs := func(lease string) []string {
		t.Helper()
		res := f.mustCall(lease, hostapi.MethodSessionList, hostapi.WireSessionListParams{}).(hostapi.WireListSessionsResult)
		ids := make([]string, 0, len(res.Sessions))
		for _, s := range res.Sessions {
			ids = append(ids, s.ID)
		}
		return ids
	}

	got := listIDs(second)
	if containsStr(got, liveID) {
		t.Fatalf("list exposed a live session owned by another lease through the store: %v", got)
	}
	if !containsStr(got, coldID) {
		t.Fatalf("list hid a non-live persisted session %s: %v", coldID, got)
	}

	// The owner still lists its own live session exactly once.
	own := listIDs(first)
	count := 0
	for _, id := range own {
		if id == liveID {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("owner list contains its live session %d times, want 1: %v", count, own)
	}
}

// TestResumeClosingSessionAnswersClosedWithoutMutation pins §4.6/§6.4: while a
// session is closing, session.resume answers ERR_CLOSED for the owner and for
// any other lease alike, and it mutates nothing first (no deny switch, no grant
// clear, no observer registration).
func TestResumeClosingSessionAnswersClosedWithoutMutation(t *testing.T) {
	f := newFixture(t, func(c *Config) { c.SessionCloseGrace = 30 * time.Millisecond })
	owner := f.localLease()
	created := f.create(owner)
	id := created.Session.ID
	host := f.factory.last()
	release := host.blockClose()

	if _, err := f.call(owner, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id}); errCodeOf(t, err) != hostapi.ErrCodeDeadline {
		t.Fatalf("close past the grace: code = %d, want deadline", errCodeOf(t, err))
	}
	if !liveSession(t, f, id).isClosing() {
		t.Fatal("the session is not closing")
	}

	denyBefore := len(host.denyTrace())
	grantsBefore := host.grantsCleared()
	observersBefore := len(liveSession(t, f, id).Observers())

	other := f.localLease()
	observerToken := f.hello(f.m.NewHTTPPrincipal("conn-closing-obs", hostapi.RoleObserver))
	cases := []struct {
		name   string
		lease  string
		params hostapi.WireSessionResumeParams
	}{
		{"owner mode:owner", owner, hostapi.WireSessionResumeParams{SessionID: id, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(false)}},
		{"owner mode:auto", owner, hostapi.WireSessionResumeParams{SessionID: id, Mode: hostapi.ResumeModeAuto, Subscribe: ptrBool(false)}},
		{"owner mode:observer", owner, hostapi.WireSessionResumeParams{SessionID: id, Mode: hostapi.ResumeModeObserver, Subscribe: ptrBool(false)}},
		{"other lease mode:owner", other, hostapi.WireSessionResumeParams{SessionID: id, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(false)}},
		{"other lease mode:observer", other, hostapi.WireSessionResumeParams{SessionID: id, Mode: hostapi.ResumeModeObserver, Subscribe: ptrBool(false)}},
		{"observer token mode:observer", observerToken, hostapi.WireSessionResumeParams{SessionID: id, Mode: hostapi.ResumeModeObserver, Subscribe: ptrBool(false)}},
	}
	for _, c := range cases {
		_, err := f.call(c.lease, hostapi.MethodSessionResume, c.params)
		if got := errCodeOf(t, err); got != hostapi.ErrCodeClosed {
			t.Fatalf("%s while closing: code = %d, want %d (closed)", c.name, got, hostapi.ErrCodeClosed)
		}
	}

	if got := len(host.denyTrace()); got != denyBefore {
		t.Fatalf("resume of a closing session switched the deny policy (%d calls, want %d)", got, denyBefore)
	}
	if got := host.grantsCleared(); got != grantsBefore {
		t.Fatalf("resume of a closing session cleared the session grants (%d, want %d)", got, grantsBefore)
	}
	s := liveSession(t, f, id)
	if got := len(s.Observers()); got != observersBefore {
		t.Fatalf("resume of a closing session registered an observer: %v", s.Observers())
	}
	if got := s.OwnerLease(); got != owner {
		t.Fatalf("owner after the refused resumes = %q, want %q", got, owner)
	}

	release()
	waitFor(t, func() bool { return f.m.session(id) == nil })
}

// TestSessionDetachFailsOnlyThatSessionsPendingRequests pins §4.3: session.detach
// fails the detached session's pending reverse requests and leaves another
// session's pending request of the same lease intact.
func TestSessionDetachFailsOnlyThatSessionsPendingRequests(t *testing.T) {
	f := newFixture(t)
	installDelivery(f)
	owner := f.localLease()
	a := f.create(owner)
	b := f.create(owner)
	idA, idB := a.Session.ID, b.Session.ID

	var (
		mu       sync.Mutex
		resolved = make(map[string]error)
	)
	register := func(requestID, sessionID string) {
		f.m.router.register(&pendingRequest{
			RequestID: requestID,
			SessionID: sessionID,
			LeaseID:   owner,
			Kind:      reverseKindPermission,
			CreatedAt: f.clock.Now(),
			resolve: func(_ []byte, err error) {
				mu.Lock()
				resolved[requestID] = err
				mu.Unlock()
			},
		})
	}
	register("rq-session-a", idA)
	register("rq-session-b", idB)
	if got := f.m.router.Pending(); got != 2 {
		t.Fatalf("pending = %d, want 2", got)
	}

	f.mustCall(owner, hostapi.MethodSessionDetach, hostapi.WireSessionDetachParams{SessionID: idA})

	mu.Lock()
	errA, okA := resolved["rq-session-a"]
	_, okB := resolved["rq-session-b"]
	mu.Unlock()
	if !okA || errA == nil {
		t.Fatalf("the detached session's pending request = %v (resolved %v), want a failure", errA, okA)
	}
	if okB {
		t.Fatal("session.detach failed another session's pending request of the same lease")
	}
	if got := f.m.router.Pending(); got != 1 {
		t.Fatalf("pending after detaching one session = %d, want 1 (the other session's request)", got)
	}
	if liveSession(t, f, idA).OwnerLease() != "" {
		t.Fatal("the detached session is still owned")
	}
	if got := liveSession(t, f, idB).OwnerLease(); got != owner {
		t.Fatalf("the other session's owner = %q, want %q", got, owner)
	}
	// The surviving request is still answerable by its owner lease.
	if !f.m.router.Resolve("rq-session-b", owner, []byte(`{"allow":true}`), nil) {
		t.Fatal("the other session's pending request could not be answered")
	}
}

// TestShutdownSessionClosedReasonIsShutdown pins §4.4: session.closed.reason is
// always "shutdown" on host.shutdown whatever the server.shutdown frame says;
// ("signal") stays on the server.shutdown control frame only.
func TestShutdownSessionClosedReasonIsShutdown(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("create returned no subscription")
	}

	res := f.m.Shutdown(context.Background(), hostapi.ShutdownReasonSignal)
	if !res.OK || res.TimedOut {
		t.Fatalf("shutdown = %+v, want ok", res)
	}
	frames := drainUntilEnd(t, sub)

	var (
		shutdownReason string
		closedReason   string
		closedSeen     bool
	)
	for _, fr := range frames {
		switch fr.Event.Type {
		case hostapi.EventTypeServerShutdown:
			var data hostapi.WireServerShutdownData
			eventData(t, fr.Event, &data)
			shutdownReason = data.Reason
			if data.Reason != hostapi.ShutdownReasonSignal {
				t.Fatalf("server.shutdown reason = %q, want %q", data.Reason, hostapi.ShutdownReasonSignal)
			}
		case hostapi.EventTypeSessionClosed:
			var data hostapi.WireSessionClosedData
			eventData(t, fr.Event, &data)
			closedReason = data.Reason
			closedSeen = true
		}
	}
	if !closedSeen {
		t.Fatalf("no session.closed frame: %v", eventTypes(frames))
	}
	if closedReason != hostapi.CloseReasonShutdown {
		t.Fatalf("session.closed reason = %q, want %q (the signal reason belongs to server.shutdown)", closedReason, hostapi.CloseReasonShutdown)
	}
	if shutdownReason != hostapi.ShutdownReasonSignal {
		t.Fatalf("server.shutdown reason = %q, want signal", shutdownReason)
	}
}

// TestHistorySnapshotCacheIsLRU pins §3.4/§4.4: the pinned-snapshot cache is
// LRU, so a snapshot a client touched survives while a colder one is evicted.
func TestHistorySnapshotCacheIsLRU(t *testing.T) {
	limits := hostapi.DefaultLimits()
	limits.MaxHistorySnapshots = 2
	limits.LeaseTTLMs = 24 * 3600 * 1000
	f := newFixture(t, func(c *Config) {
		c.Limits = limits
		c.HistorySnapshotTTL = time.Minute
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

	pin := func() string {
		t.Helper()
		page := historyResult(t, f, lease, hostapi.WireSessionHistoryParams{SessionID: id, LimitMessages: 1})
		if page.SnapshotID == "" {
			t.Fatal("a pin returned no snapshotId")
		}
		return page.SnapshotID
	}
	read := func(snapshotID string) (hostapi.WireHistoryPage, error) {
		t.Helper()
		res, err := f.call(lease, hostapi.MethodSessionHistory, hostapi.WireSessionHistoryParams{
			SessionID: id, SnapshotID: snapshotID, LimitMessages: 1,
		})
		if err != nil {
			return hostapi.WireHistoryPage{}, err
		}
		return res.(hostapi.WireHistoryPage), nil
	}

	s1 := pin()
	s2 := pin()
	// Touch the oldest snapshot so it becomes the most recently used: with LRU
	// the untouched s2 is now the eviction victim, not s1.
	if _, err := read(s1); err != nil {
		t.Fatalf("touch the oldest snapshot: %v", err)
	}
	s3 := pin()
	if s3 == s1 || s3 == s2 {
		t.Fatalf("snapshot ids repeat: %q %q %q", s1, s2, s3)
	}
	if _, err := read(s2); errCodeOf(t, err) != hostapi.ErrCodeNotFound {
		t.Fatalf("the cold snapshot: code = %d, want not found", errCodeOf(t, err))
	}
	if _, err := read(s1); err != nil {
		t.Fatalf("the touched snapshot was evicted instead of the cold one: %v", err)
	}
}

// TestRouterRegisterDropsRowWhenDeliveryFails pins the P4 seam of the reverse
// request table: a request that could not be handed to a control stream never
// lingers as a pending row, and hasDelivery reports the hook's presence.
func TestRouterRegisterDropsRowWhenDeliveryFails(t *testing.T) {
	r := newRequestRouter()
	noop := func([]byte, error) {}

	// No delivery hook: nothing can answer the request, so no row is kept.
	if r.hasDelivery() {
		t.Fatal("hasDelivery = true with no hook installed")
	}
	if r.register(&pendingRequest{RequestID: "rq-1", LeaseID: "l1", SessionID: "s1", resolve: noop}) {
		t.Fatal("register reported delivery with no hook installed")
	}
	if got := r.Pending(); got != 0 {
		t.Fatalf("pending after an undeliverable register = %d, want 0", got)
	}

	// A hook that refuses delivery: still no lingering row.
	r.SetDelivery(func(*pendingRequest) bool { return false })
	if !r.hasDelivery() {
		t.Fatal("hasDelivery = false with a hook installed")
	}
	if r.register(&pendingRequest{RequestID: "rq-2", LeaseID: "l1", SessionID: "s1", resolve: noop}) {
		t.Fatal("register reported delivery when the hook refused")
	}
	if got := r.Pending(); got != 0 {
		t.Fatalf("pending after a refused delivery = %d, want 0", got)
	}

	// A hook that accepts: the row stays pending and gets a delivery stamp.
	r.SetDelivery(func(*pendingRequest) bool { return true })
	if !r.register(&pendingRequest{RequestID: "rq-3", LeaseID: "l1", SessionID: "s1", resolve: noop}) {
		t.Fatal("register failed with an accepting hook")
	}
	if got := r.Pending(); got != 1 {
		t.Fatalf("pending after a delivered register = %d, want 1", got)
	}
}

// TestRouterResolveRejectsEmptyLease pins §4.7: a response must come from the
// owner lease that received the request. An empty lease id is not a wildcard —
// it is ignored like a cross-lease answer, and the pending request stays put.
func TestRouterResolveRejectsEmptyLease(t *testing.T) {
	r := newRequestRouter()
	r.SetDelivery(func(*pendingRequest) bool { return true })
	resolved := 0
	if !r.register(&pendingRequest{
		RequestID: "rq-1", LeaseID: "lease-owner", SessionID: "s1",
		resolve: func([]byte, error) { resolved++ },
	}) {
		t.Fatal("register failed with an accepting hook")
	}
	if r.Resolve("rq-1", "", []byte(`{"allow":true}`), nil) {
		t.Fatal("Resolve accepted an empty lease id")
	}
	if r.Resolve("rq-1", "lease-other", []byte(`{"allow":true}`), nil) {
		t.Fatal("Resolve accepted a cross-lease answer")
	}
	if resolved != 0 {
		t.Fatalf("resolved = %d, want 0", resolved)
	}
	if got := r.Pending(); got != 1 {
		t.Fatalf("pending after the rejected answers = %d, want 1", got)
	}
	if !r.Resolve("rq-1", "lease-owner", []byte(`{"allow":true}`), nil) {
		t.Fatal("Resolve rejected the owner lease's answer")
	}
	if resolved != 1 {
		t.Fatalf("resolved = %d, want 1", resolved)
	}
}

// TestRouterHasDeliveryIsRaceFree drives hasDelivery against a concurrent
// SetDelivery so -race proves the accessor (used by the P3 approve/ask seams)
// never reads the hook field without the router's lock.
func TestRouterHasDeliveryIsRaceFree(t *testing.T) {
	r := newRequestRouter()
	accept := func(*pendingRequest) bool { return true }
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			r.SetDelivery(nil)
			r.SetDelivery(accept)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			_ = r.hasDelivery()
			_ = r.Resolve("missing", "lease", nil, nil)
		}
	}()
	wg.Wait()
}

// ---------- acceptance review round 4 (D1-D12) ----------

// TestPersistedResumeKeepsLocalApproveSeed pins D1 / §3.4: a local socket lease
// with Config.Approve resuming a persisted session keeps the Spec.Approve seed.
// The persisted load assembles a brand-new host for this lease, so it claims
// ownership fresh and never calls ClearSessionGrants (which would wipe the
// sessionTrusted seed agenthost.New just installed). An HTTP lease resuming from
// the store still gets Approve=false — --approve never reaches HTTP sessions.
func TestPersistedResumeKeepsLocalApproveSeed(t *testing.T) {
	f := newFixture(t, func(c *Config) {
		c.Approve = true
		c.DenySideEffects = true
	})
	local := f.localLease()
	localID := writePersistedSession(t, f, "approve-local-restore", "m", "hi")
	resumeResult(t, f, local, hostapi.WireSessionResumeParams{
		SessionID: localID, Mode: hostapi.ResumeModeOwner,
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
	})
	localCfg := f.factory.lastConfig()
	if !localCfg.Approve || localCfg.DenySideEffects {
		t.Fatalf("local persisted resume config = Approve %v DenySideEffects %v, want true/false",
			localCfg.Approve, localCfg.DenySideEffects)
	}
	localHost := f.factory.last()
	if got := localHost.grantsCleared(); got != 0 {
		t.Fatalf("local persisted resume cleared the session grants %d times, want 0 (the --approve seed must survive)", got)
	}
	if trace := localHost.denyTrace(); len(trace) == 0 || trace[len(trace)-1] != false {
		t.Fatalf("local persisted resume deny trace = %v, want trailing false (local policy applied)", trace)
	}
	if owner := liveSession(t, f, localID).OwnerLease(); owner != local {
		t.Fatalf("persisted local resume owner = %q, want %q", owner, local)
	}

	// The same store load through an HTTP owner token: --approve never applies.
	httpLease := f.hello(f.m.NewHTTPPrincipal("conn-http-approve", hostapi.RoleOwner))
	httpID := writePersistedSession(t, f, "approve-http-restore", "m", "hi")
	resumeResult(t, f, httpLease, hostapi.WireSessionResumeParams{
		SessionID: httpID, Mode: hostapi.ResumeModeOwner,
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
	})
	httpCfg := f.factory.lastConfig()
	if httpCfg.Approve {
		t.Fatal("an HTTP lease's store resume got Spec.Approve=true; --approve is local-only")
	}
	if !httpCfg.DenySideEffects {
		t.Fatal("an HTTP persisted resume did not get Spec.DenySideEffects=true (the host flag)")
	}
	httpHost := f.factory.last()
	if trace := httpHost.denyTrace(); len(trace) == 0 || trace[len(trace)-1] != true {
		t.Fatalf("HTTP persisted resume deny trace = %v, want trailing true", trace)
	}
}

// TestSessionDetachFailsOnlyTheCallingLeasesPendingRequests pins D2 / §4.3:
// session.detach is a needObserve call, so an observer detaching must fail only
// its own pending reverse requests for that session; the owner's pending
// request on the same session stays live and answerable.
func TestSessionDetachFailsOnlyTheCallingLeasesPendingRequests(t *testing.T) {
	f := newFixture(t)
	installDelivery(f)
	ownerLease := f.localLease()
	created := f.create(ownerLease)
	id := created.Session.ID

	observerLease := f.hello(f.m.NewHTTPPrincipal("conn-obs-detach-r4", hostapi.RoleObserver))
	resumeResult(t, f, observerLease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeObserver,
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
	})

	var (
		mu       sync.Mutex
		resolved = make(map[string]error)
	)
	register := func(requestID, leaseID string) {
		f.m.router.register(&pendingRequest{
			RequestID: requestID,
			SessionID: id,
			LeaseID:   leaseID,
			Kind:      reverseKindPermission,
			CreatedAt: f.clock.Now(),
			resolve: func(_ []byte, err error) {
				mu.Lock()
				resolved[requestID] = err
				mu.Unlock()
			},
		})
	}
	register("rq-owner-r4", ownerLease)
	register("rq-observer-r4", observerLease)
	if got := f.m.router.Pending(); got != 2 {
		t.Fatalf("pending = %d, want 2", got)
	}

	f.mustCall(observerLease, hostapi.MethodSessionDetach, hostapi.WireSessionDetachParams{SessionID: id})

	mu.Lock()
	errObs, okObs := resolved["rq-observer-r4"]
	_, okOwner := resolved["rq-owner-r4"]
	mu.Unlock()
	if !okObs || errObs == nil {
		t.Fatalf("the detaching observer's pending request = %v (resolved %v), want a failure", errObs, okObs)
	}
	if okOwner {
		t.Fatal("an observer's session.detach failed the owner's pending request")
	}
	if got := f.m.router.Pending(); got != 1 {
		t.Fatalf("pending after the observer detach = %d, want 1 (the owner's request)", got)
	}
	if owner := liveSession(t, f, id).OwnerLease(); owner != ownerLease {
		t.Fatalf("owner after the observer detach = %q, want %q", owner, ownerLease)
	}
	if !f.m.router.Resolve("rq-owner-r4", ownerLease, []byte(`{"allow":true}`), nil) {
		t.Fatal("the owner's pending request could not be answered after an observer detached")
	}
}

// TestResumeAfterSeqAheadLeavesOwnershipPolicyAndGrantsUntouched pins D3 / §4.4:
// afterSeq ahead of the live sequence is rejected before claimOwner can flip the
// deny policy, clear grants or take ownership; a non-live (persisted) target
// with a non-zero afterSeq is rejected before any assembly or registration.
func TestResumeAfterSeqAheadLeavesOwnershipPolicyAndGrantsUntouched(t *testing.T) {
	f := newFixture(t, func(c *Config) { c.DenySideEffects = true })
	first := f.localLease()
	created := f.create(first)
	id := created.Session.ID
	host := f.factory.last()
	emitAndWait(t, f, id, host, agenthost.Notice{Rev: 1, Text: "n"})
	// Hand the session back ownerless.
	f.mustCall(first, hostapi.MethodSessionDetach, hostapi.WireSessionDetachParams{SessionID: id})
	if got := liveSession(t, f, id).OwnerLease(); got != "" {
		t.Fatalf("owner after detach = %q, want ownerless", got)
	}
	denyBefore := len(host.denyTrace())
	grantsBefore := host.grantsCleared()

	second := f.localLease()
	_, err := f.call(second, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(99),
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
	})
	if got := errCodeOf(t, err); got != hostapi.CodeInvalidParams {
		t.Fatalf("resume afterSeq ahead: code = %d, want %d", got, hostapi.CodeInvalidParams)
	}
	if got := liveSession(t, f, id).OwnerLease(); got != "" {
		t.Fatalf("an ahead afterSeq still claimed ownership: owner = %q", got)
	}
	if got := len(host.denyTrace()); got != denyBefore {
		t.Fatalf("an ahead afterSeq flipped the deny policy (%d → %d calls)", denyBefore, got)
	}
	if got := host.grantsCleared(); got != grantsBefore {
		t.Fatalf("an ahead afterSeq cleared the session grants (%d → %d)", grantsBefore, got)
	}

	// The persisted-load path: afterSeq > 0 on a non-live session is ahead of
	// the new epoch's sequence (0) and must not assemble or register anything.
	persistedID := writePersistedSession(t, f, "persisted-afterseq-ahead", "m", "hi")
	assembliesBefore := f.factory.count()
	_, err = f.call(second, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: persistedID, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(1),
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
	})
	if got := errCodeOf(t, err); got != hostapi.CodeInvalidParams {
		t.Fatalf("persisted resume afterSeq ahead: code = %d, want %d", got, hostapi.CodeInvalidParams)
	}
	if got := f.factory.count(); got != assembliesBefore {
		t.Fatalf("persisted resume with an ahead afterSeq assembled %d host(s), want 0", got-assembliesBefore)
	}
	if f.m.session(persistedID) != nil {
		t.Fatal("persisted resume with an ahead afterSeq registered a session")
	}
}

// TestResumeExplicitIncludeHistoryForbiddenDoesNotObserve pins D3 / §4.4: an
// explicit includeHistory:true from a principal without the history capability
// is refused before claimOwner adds the caller as an observer or creates its
// subscription.
func TestResumeExplicitIncludeHistoryForbiddenDoesNotObserve(t *testing.T) {
	f := newFixture(t)
	ownerLease := f.localLease()
	created := f.create(ownerLease)
	id := created.Session.ID
	s := liveSession(t, f, id)
	subsBefore := s.hub.SubCount()

	observerLease := f.hello(f.m.NewHTTPPrincipal("conn-obs-hist-r4", hostapi.RoleObserver))
	_, err := f.call(observerLease, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeObserver,
		IncludeHistory: ptrBool(true), Subscribe: ptrBool(true),
	})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeForbidden {
		t.Fatalf("observer includeHistory: code = %d, want %d", got, hostapi.ErrCodeForbidden)
	}
	if s.observedBy(observerLease) {
		t.Fatal("a refused includeHistory resume still registered the caller as an observer")
	}
	if got := s.hub.SubCount(); got != subsBefore {
		t.Fatalf("a refused includeHistory resume changed the subscription count (%d → %d)", subsBefore, got)
	}
}

// TestCreateRetryChecksCwdBeforeTakingOwnership pins D4 / §5.4: an idempotent
// session.create retry whose session's effective cwd is no longer allowed is
// refused before the ownerless session is taken over (no deny flip, no grant
// clear, owner unchanged).
func TestCreateRetryChecksCwdBeforeTakingOwnership(t *testing.T) {
	allowed := t.TempDir()
	forbidden := t.TempDir()
	f := newFixture(t, func(c *Config) { c.AllowedCwds = []string{allowed} })
	lease := f.hello(f.m.NewHTTPPrincipal("conn-idem-cwd-r4", hostapi.RoleOwner))
	created, err := createWith(f, lease, hostapi.WireSessionCreateParams{
		Cwd: allowed, ClientRequestID: "idem-cwd-r4",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	id := created.Session.ID
	host := f.factory.last()
	f.mustCall(lease, hostapi.MethodSessionDetach, hostapi.WireSessionDetachParams{SessionID: id})
	if got := liveSession(t, f, id).OwnerLease(); got != "" {
		t.Fatalf("owner after detach = %q, want ownerless", got)
	}
	// The session's effective cwd is now outside the allowlist, while the
	// retry's request cwd is still allowed (so the idempotency row is reached).
	host.mutateSnapshot(func(s *agenthost.Snapshot) { s.Session.Cwd = forbidden })
	denyBefore := len(host.denyTrace())
	grantsBefore := host.grantsCleared()

	_, err = createWith(f, lease, hostapi.WireSessionCreateParams{
		Cwd: allowed, ClientRequestID: "idem-cwd-r4",
	})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeForbidden {
		t.Fatalf("create retry with a disallowed session cwd: code = %d, want %d", got, hostapi.ErrCodeForbidden)
	}
	if got := liveSession(t, f, id).OwnerLease(); got != "" {
		t.Fatalf("the refused create retry took ownership: owner = %q", got)
	}
	if got := len(host.denyTrace()); got != denyBefore {
		t.Fatalf("the refused create retry flipped the deny policy (%d → %d calls)", denyBefore, got)
	}
	if got := host.grantsCleared(); got != grantsBefore {
		t.Fatalf("the refused create retry cleared the session grants (%d → %d)", grantsBefore, got)
	}
}

// TestPrincipalWithoutIdentityRenewsAndKeepsCreateIdempotency pins D5 / §4.2: a
// Principal literal that leaves Identity empty falls back to ID even after the
// lease copy takes the lease id, so hello renews its own lease, a different ID
// never renews it, and the create idempotency table stays scoped to that
// identity.
func TestPrincipalWithoutIdentityRenewsAndKeepsCreateIdempotency(t *testing.T) {
	f := newFixture(t)
	literal := &Principal{
		ID:           "conn-literal-r4",
		Role:         hostapi.RoleOwner,
		Transport:    transportSocket,
		Capabilities: AllLocalCapabilities(),
		Local:        true,
		InvokeAll:    true,
		AllowShell:   true,
	}
	first, err := f.m.Hello(literal, hostapi.WireHelloParams{Version: hostapi.Version})
	if err != nil {
		t.Fatalf("hello: %v", err)
	}
	if first.LeaseID == "" {
		t.Fatal("hello returned no lease id")
	}
	renewed, err := f.m.Hello(literal, hostapi.WireHelloParams{Version: hostapi.Version, LeaseID: first.LeaseID})
	if err != nil {
		t.Fatalf("hello renewal: %v", err)
	}
	if renewed.LeaseID != first.LeaseID {
		t.Fatalf("a Principal with an empty Identity minted a new lease %q instead of renewing %q", renewed.LeaseID, first.LeaseID)
	}
	lease, ok := f.m.lease(first.LeaseID)
	if !ok {
		t.Fatal("the lease disappeared after renewal")
	}
	if got := lease.Principal().IdentityKey(); got != "conn-literal-r4" {
		t.Fatalf("lease principal IdentityKey = %q, want the literal's ID", got)
	}

	other := &Principal{
		ID:           "conn-literal-other-r4",
		Role:         hostapi.RoleOwner,
		Transport:    transportSocket,
		Capabilities: AllLocalCapabilities(),
		Local:        true,
		InvokeAll:    true,
		AllowShell:   true,
	}
	foreign, err := f.m.Hello(other, hostapi.WireHelloParams{Version: hostapi.Version, LeaseID: first.LeaseID})
	if err != nil {
		t.Fatalf("foreign hello: %v", err)
	}
	if foreign.LeaseID == first.LeaseID {
		t.Fatal("a different ID without an Identity renewed the first lease")
	}

	// The same lease retries create with the same clientRequestID: the
	// idempotency key resolves through the literal's identity, not the lease id.
	created, err := createWith(f, first.LeaseID, hostapi.WireSessionCreateParams{ClientRequestID: "literal-idem-r4"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	replay, err := createWith(f, first.LeaseID, hostapi.WireSessionCreateParams{ClientRequestID: "literal-idem-r4"})
	if err != nil {
		t.Fatalf("create replay: %v", err)
	}
	if replay.Session.ID != created.Session.ID {
		t.Fatalf("create replay returned session %q, want %q", replay.Session.ID, created.Session.ID)
	}
	if got := f.factory.count(); got != 1 {
		t.Fatalf("factory assembled %d sessions for a replay, want 1", got)
	}
}

// TestPolicyTransitionOrderIsDenyThenClear pins D6 / §3.4/§5.4: the two local
// policy seams are called in the fixed order — SetDenySideEffects first, then
// ClearSessionGrants — never clear-then-set, so the permission gate is never
// briefly open during an ownership transition.
func TestPolicyTransitionOrderIsDenyThenClear(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()

	var (
		mu     sync.Mutex
		events []string
	)
	host.setOnDeny(func(bool) {
		mu.Lock()
		events = append(events, "deny")
		mu.Unlock()
	})
	host.setOnClearGrants(func() {
		mu.Lock()
		events = append(events, "clear")
		mu.Unlock()
	})
	f.mustCall(lease, hostapi.MethodSessionDetach, hostapi.WireSessionDetachParams{SessionID: id})

	mu.Lock()
	got := append([]string(nil), events...)
	mu.Unlock()
	if len(got) != 2 || got[0] != "deny" || got[1] != "clear" {
		t.Fatalf("owner release policy order = %v, want [deny clear] (deny must be set before grants are cleared)", got)
	}
}

// TestSessionListOrderIsDeterministicOnEqualTimestamps pins D7 / §4.3: equal
// updatedAt rows are ordered by id ascending, so map iteration order never
// leaks into the reply and repeated calls agree.
func TestSessionListOrderIsDeterministicOnEqualTimestamps(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := make([]string, 0, 4)
	for i := 0; i < 4; i++ {
		created = append(created, f.create(lease).Session.ID)
	}
	list := func() []hostapi.WireSessionSummary {
		t.Helper()
		res := f.mustCall(lease, hostapi.MethodSessionList, hostapi.WireSessionListParams{}).(hostapi.WireListSessionsResult)
		return res.Sessions
	}
	first := list()
	if len(first) != len(created) {
		t.Fatalf("list returned %d rows, want %d", len(first), len(created))
	}
	for i := 1; i < len(first); i++ {
		prev := first[i-1]
		row := first[i]
		if prev.UpdatedAt.Equal(row.UpdatedAt) && prev.ID > row.ID {
			t.Fatalf("equal updatedAt rows out of id order at %d: %s before %s", i, prev.ID, row.ID)
		}
	}
	for round := 0; round < 5; round++ {
		again := list()
		if len(again) != len(first) {
			t.Fatalf("list length changed between calls: %d vs %d", len(first), len(again))
		}
		for i := range first {
			if again[i].ID != first[i].ID {
				t.Fatalf("list order unstable at %d: %s vs %s", i, first[i].ID, again[i].ID)
			}
		}
	}
}

// TestSessionListLimitKeepsNewerPersistedSession pins D7 / §4.3: the live and
// persisted candidates are merged in full before the limit is applied, so a
// newer persisted session is not crowded out by an older live row.
func TestSessionListLimitKeepsNewerPersistedSession(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	live := f.create(lease)
	liveStamp := f.factory.last().Snapshot().Session.UpdatedAt
	f.clock.Advance(2 * time.Second) // past the live stamp, inside the lease TTL
	persistedID := writePersistedSession(t, f, "persisted-newer-r4", "m", "hi")
	if !f.clock.Now().After(liveStamp) {
		t.Fatalf("persisted stamp %v is not newer than the live stamp %v", f.clock.Now(), liveStamp)
	}

	rows := f.mustCall(lease, hostapi.MethodSessionList, hostapi.WireSessionListParams{Limit: 1}).(hostapi.WireListSessionsResult).Sessions
	if len(rows) != 1 || rows[0].ID != persistedID {
		t.Fatalf("session.list limit=1 = %+v, want the newer persisted session %s (not the older live %s)",
			rows, persistedID, live.Session.ID)
	}
}

// TestConfigTimeoutsReachHelloLimitsAndSessionSpec pins D8 / §4.7: hello.limits
// advertises the effective permission/ask timeouts and the same values reach
// each session's Spec; a negative Config value is "no timeout" (0 on the wire),
// defaults stay 60000/300000, and an explicit Limits value with no Config
// timeout becomes the Spec timeout.
func TestConfigTimeoutsReachHelloLimitsAndSessionSpec(t *testing.T) {
	cases := []struct {
		name       string
		mutate     func(*Config)
		wantPermMs int
		wantAskMs  int
		wantPerm   time.Duration
		wantAsk    time.Duration
	}{
		{
			name: "configured",
			mutate: func(c *Config) {
				c.PermissionTimeout = 5 * time.Second
				c.AskTimeout = 7 * time.Second
			},
			wantPermMs: 5000,
			wantAskMs:  7000,
			wantPerm:   5 * time.Second,
			wantAsk:    7 * time.Second,
		},
		{
			name: "no timeout",
			mutate: func(c *Config) {
				c.PermissionTimeout = -time.Second
				c.AskTimeout = -time.Second
			},
			wantPermMs: 0,
			wantAskMs:  0,
			wantPerm:   -time.Second,
			wantAsk:    -time.Second,
		},
		{
			name:       "zero config keeps defaults",
			mutate:     func(c *Config) { c.Limits = hostapi.Limits{} },
			wantPermMs: hostapi.DefaultPermissionTimeoutMs,
			wantAskMs:  hostapi.DefaultAskTimeoutMs,
			wantPerm:   0,
			wantAsk:    0,
		},
		{
			name:       "fixture default limits become the spec timeouts",
			mutate:     func(*Config) {},
			wantPermMs: hostapi.DefaultPermissionTimeoutMs,
			wantAskMs:  hostapi.DefaultAskTimeoutMs,
			wantPerm:   time.Duration(hostapi.DefaultPermissionTimeoutMs) * time.Millisecond,
			wantAsk:    time.Duration(hostapi.DefaultAskTimeoutMs) * time.Millisecond,
		},
		{
			name: "explicit limits only",
			mutate: func(c *Config) {
				c.Limits.PermissionTimeoutMs = 90000
				c.Limits.AskTimeoutMs = 45000
			},
			wantPermMs: 90000,
			wantAskMs:  45000,
			wantPerm:   90 * time.Second,
			wantAsk:    45 * time.Second,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.mutate)
			p := f.m.NewLocalPrincipal("conn-timeout-r4")
			res, err := f.m.Hello(p, hostapi.WireHelloParams{Version: hostapi.Version})
			if err != nil {
				t.Fatalf("hello: %v", err)
			}
			if res.Limits.PermissionTimeoutMs != tc.wantPermMs || res.Limits.AskTimeoutMs != tc.wantAskMs {
				t.Fatalf("hello.limits timeouts = %d/%d, want %d/%d",
					res.Limits.PermissionTimeoutMs, res.Limits.AskTimeoutMs, tc.wantPermMs, tc.wantAskMs)
			}
			if got := f.m.Limits(); got.PermissionTimeoutMs != tc.wantPermMs || got.AskTimeoutMs != tc.wantAskMs {
				t.Fatalf("Manager.Limits timeouts = %d/%d, want %d/%d",
					got.PermissionTimeoutMs, got.AskTimeoutMs, tc.wantPermMs, tc.wantAskMs)
			}
			f.create(res.LeaseID)
			cfg := f.factory.lastConfig()
			if cfg.PermissionTimeout != tc.wantPerm || cfg.AskTimeout != tc.wantAsk {
				t.Fatalf("SessionConfig timeouts = %v/%v, want %v/%v",
					cfg.PermissionTimeout, cfg.AskTimeout, tc.wantPerm, tc.wantAsk)
			}
		})
	}
}

// TestSessionDTOsNormalizeTimestampsToUTC pins D8 / §4.9.2: the session header
// and session.list rows (live and persisted) are encoded through hostconvert,
// so a host running in a non-UTC zone never puts an offset on the wire.
func TestSessionDTOsNormalizeTimestampsToUTC(t *testing.T) {
	loc := time.FixedZone("UTC+7", 7*3600)
	createdAt := time.Date(2025, 3, 4, 5, 6, 7, 123456789, loc)
	updatedAt := createdAt.Add(time.Hour)
	f := newFixture(t)
	f.factory.setNext(func(cfg SessionConfig) (*fakeHost, error) {
		h := newFakeHost(cfg.Cwd)
		h.snap.Session.CreatedAt = createdAt
		h.snap.Session.UpdatedAt = updatedAt
		return h, nil
	})
	lease := f.localLease()
	created := f.create(lease)
	if got := created.Session.CreatedAt; got.Location() != time.UTC || !got.Equal(createdAt) {
		t.Fatalf("session.create createdAt = %v, want the same instant in UTC", got)
	}
	if got := created.Session.UpdatedAt; got.Location() != time.UTC || !got.Equal(updatedAt) {
		t.Fatalf("session.create updatedAt = %v, want the same instant in UTC", got)
	}

	rows := f.mustCall(lease, hostapi.MethodSessionList, hostapi.WireSessionListParams{}).(hostapi.WireListSessionsResult).Sessions
	if len(rows) != 1 || rows[0].UpdatedAt.Location() != time.UTC || !rows[0].UpdatedAt.Equal(updatedAt) {
		t.Fatalf("session.list updatedAt = %+v, want the same instant in UTC", rows)
	}

	persistedID := "persisted-utc-r4"
	header := session.SessionHeader{
		ID: persistedID, CreatedAt: createdAt, UpdatedAt: updatedAt, Model: "m", Cwd: f.cwd,
	}
	if err := f.m.store.Save(header, agentcore.MessageList{userMsg("hi", 1)}); err != nil {
		t.Fatalf("save persisted session: %v", err)
	}
	rows = f.mustCall(lease, hostapi.MethodSessionList, hostapi.WireSessionListParams{}).(hostapi.WireListSessionsResult).Sessions
	found := false
	for _, row := range rows {
		if row.ID != persistedID {
			continue
		}
		found = true
		if row.UpdatedAt.Location() != time.UTC || !row.UpdatedAt.Equal(updatedAt) {
			t.Fatalf("persisted session.list updatedAt = %v, want the same instant in UTC", row.UpdatedAt)
		}
	}
	if !found {
		t.Fatalf("session.list did not include the persisted session %s", persistedID)
	}
}

// TestNewResolvesOneSharedTrustManager pins D9 / §3.4, §5.4: Manager.New with no
// Trust configured loads the default store once and injects that single manager
// into every session, instead of letting each agenthost.New build its own
// writer. A corrupt store disables trust with one shared in-memory manager and a
// diagnostic line.
func TestNewResolvesOneSharedTrustManager(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	factory := &fakeFactory{}
	cwd := t.TempDir()
	m, err := New(Config{
		SessionsDir:   t.TempDir(),
		Factory:       factory,
		Clock:         newFakeClock(),
		StartupCwd:    cwd,
		SweepInterval: time.Hour,
		StateDebounce: 10 * time.Millisecond,
		Diagf:         func(string, ...any) {},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		m.Shutdown(ctx, hostapi.ShutdownReasonShutdown)
	})
	shared := m.Config().Trust
	if shared == nil {
		t.Fatal("New left Config.Trust nil with no Trust passed: no host-wide trust manager was resolved")
	}
	lease, err := m.Hello(m.NewLocalPrincipal("conn-trust-r4"), hostapi.WireHelloParams{Version: hostapi.Version})
	if err != nil {
		t.Fatalf("hello: %v", err)
	}
	for i := 0; i < 2; i++ {
		if _, err := m.Call(context.Background(), lease.LeaseID, hostapi.MethodSessionCreate, []byte(`{}`)); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	cfgs := factory.configs()
	if len(cfgs) != 2 {
		t.Fatalf("factory assembled %d sessions, want 2", len(cfgs))
	}
	for i, cfg := range cfgs {
		if cfg.Trust != shared {
			t.Fatalf("session %d got its own trust manager (%p), want the shared one (%p)", i, cfg.Trust, shared)
		}
	}

	// A corrupt trust store: one shared in-memory manager, trust disabled, and a
	// host-scoped diagnostic instead of a startup failure.
	badHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(badHome, "trust.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write corrupt trust store: %v", err)
	}
	t.Setenv("PIGO_HOME", badHome)
	var (
		diagMu sync.Mutex
		diags  []string
	)
	m2, err := New(Config{
		SessionsDir:   t.TempDir(),
		Factory:       &fakeFactory{},
		Clock:         newFakeClock(),
		StartupCwd:    cwd,
		SweepInterval: time.Hour,
		StateDebounce: 10 * time.Millisecond,
		Diagf: func(format string, args ...any) {
			diagMu.Lock()
			diags = append(diags, fmt.Sprintf(format, args...))
			diagMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("New with a corrupt trust store: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		m2.Shutdown(ctx, hostapi.ShutdownReasonShutdown)
	})
	if m2.Config().Trust == nil {
		t.Fatal("a corrupt trust store left Config.Trust nil; want one shared in-memory manager")
	}
	diagMu.Lock()
	joined := strings.Join(diags, "\n")
	diagMu.Unlock()
	if !strings.Contains(joined, "trust") {
		t.Fatalf("a corrupt trust store produced no trust diagnostic: %q", joined)
	}
}

// TestSubscriptionAccessorsAndMarkOpenedStopsFirstOpenWindow pins D10: a
// Subscription exposes the (lease, role) binding for host.issueEventTicket, and
// MarkOpened ends the first-open window even when the stream has not dequeued a
// frame yet; a subscription that is never opened still expires.
func TestSubscriptionAccessorsAndMarkOpenedStopsFirstOpenWindow(t *testing.T) {
	limits := hostapi.DefaultLimits()
	limits.SubTTLMs = 500
	f := newFixture(t, func(c *Config) { c.Limits = limits })
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("create returned no subscription")
	}
	if sub.OwnerLease() != lease || sub.Role() != hostapi.RoleOwner || sub.SessionID() != id || sub.ID() != created.SubscriptionID {
		t.Fatalf("subscription accessors = owner %q role %q session %q id %q, want %q/owner/%q/%q",
			sub.OwnerLease(), sub.Role(), sub.SessionID(), sub.ID(), lease, id, created.SubscriptionID)
	}
	hub := liveSession(t, f, id).hub

	// Opening the stream before any frame is dequeued ends the first-open window.
	sub.MarkOpened()
	f.clock.Advance(600 * time.Millisecond)
	if _, ok := f.m.Subscription(created.SubscriptionID); !ok {
		t.Fatal("MarkOpened did not stop the first-open window: the subscription expired with no frame sent")
	}
	if sub.Closed() {
		t.Fatal("an opened subscription expired with the first-open window")
	}
	if got := hub.SubCount(); got != 1 {
		t.Fatalf("hub holds %d subscriptions after MarkOpened, want 1", got)
	}

	// A subscription that is never opened still expires after subTtlMs.
	observer := f.hello(f.m.NewHTTPPrincipal("conn-obs-sub-r4", hostapi.RoleObserver))
	res := resumeResult(t, f, observer, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeObserver,
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(true),
	})
	subObs, ok := f.m.Subscription(res.SubscriptionID)
	if !ok {
		t.Fatal("observer resume returned no subscription")
	}
	if subObs.OwnerLease() != observer || subObs.Role() != hostapi.RoleObserver {
		t.Fatalf("observer subscription accessors = owner %q role %q, want %q/observer",
			subObs.OwnerLease(), subObs.Role(), observer)
	}
	f.clock.Advance(600 * time.Millisecond)
	if _, ok := f.m.Subscription(res.SubscriptionID); ok {
		t.Fatal("an unopened subscription outlived the first-open window")
	}
	if !subObs.Closed() || subObs.CloseReason() != hostapi.ResyncDetached {
		t.Fatalf("expired subscription closed=%v reason=%q, want closed with reason %q",
			subObs.Closed(), subObs.CloseReason(), hostapi.ResyncDetached)
	}
	if got := hub.SubCount(); got != 1 {
		t.Fatalf("hub holds %d subscriptions after the observer expiry, want 1 (the opened one)", got)
	}
}

// TestRouterResolveEpochChecksEpoch pins D11 / §4.7: a reverse-request response
// must come from the owner lease and from the request's epoch. A mismatched
// epoch is ignored like a cross-lease answer, and the epoch-agnostic Resolve
// keeps working for P3 rows.
func TestRouterResolveEpochChecksEpoch(t *testing.T) {
	r := newRequestRouter()
	r.SetDelivery(func(*pendingRequest) bool { return true })
	resolved := 0
	if !r.register(&pendingRequest{
		RequestID: "rq-epoch-1",
		LeaseID:   "lease-owner",
		SessionID: "s1",
		Epoch:     "e-1",
		resolve:   func([]byte, error) { resolved++ },
	}) {
		t.Fatal("register failed with an accepting hook")
	}
	if r.ResolveEpoch("rq-epoch-1", "lease-owner", "e-2", []byte(`{"allow":true}`), nil) {
		t.Fatal("ResolveEpoch accepted a response from another epoch")
	}
	if resolved != 0 || r.Pending() != 1 {
		t.Fatalf("a mismatched epoch settled the request (resolved %d, pending %d)", resolved, r.Pending())
	}
	if r.ResolveEpoch("rq-epoch-1", "lease-other", "e-1", []byte(`{"allow":true}`), nil) {
		t.Fatal("ResolveEpoch accepted a response from another lease")
	}
	if !r.ResolveEpoch("rq-epoch-1", "lease-owner", "e-1", []byte(`{"allow":true}`), nil) {
		t.Fatal("ResolveEpoch rejected the matching lease and epoch")
	}
	if resolved != 1 || r.Pending() != 0 {
		t.Fatalf("matching response left resolved=%d pending=%d, want 1/0", resolved, r.Pending())
	}

	resolved = 0
	if !r.register(&pendingRequest{
		RequestID: "rq-epoch-2",
		LeaseID:   "lease-owner",
		SessionID: "s1",
		Epoch:     "e-1",
		resolve:   func([]byte, error) { resolved++ },
	}) {
		t.Fatal("register failed with an accepting hook")
	}
	if !r.Resolve("rq-epoch-2", "lease-owner", []byte(`{"allow":true}`), nil) {
		t.Fatal("Resolve rejected the owner lease's answer on an epoch-bound row")
	}
	if resolved != 1 {
		t.Fatalf("resolved = %d, want 1", resolved)
	}
}

// ---------- round-2 fixes: control-queue byte bound and TC-SESSION-026 ----------

// subQueueStats snapshots a subscription's queue accounting under its own lock.
func subQueueStats(sub *Subscription) (queued, control, controlBytes, totalBytes int) {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	return len(sub.queue), sub.control, sub.controlBytes, sub.bytes
}

// subRequestCount reports the subscription's pending reverse-request counter,
// the §4.7 item-cap accounting that subQueueStats does not expose.
func subRequestCount(sub *Subscription) int {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	return sub.requests
}

// controlFrameOfSize builds an unsequenced state.changed frame whose estimated
// OutFrame size is exactly size bytes (payload plus the envelope overhead), so
// the control byte budget can be exercised with exact arithmetic.
func controlFrameOfSize(t *testing.T, sessionID string, rev, size int) *hostapi.WireEvent {
	t.Helper()
	prefix := fmt.Sprintf(`{"rev":%d,"pad":"`, rev)
	suffix := `"}`
	pad := size - eventEnvelopeOverhead - len(prefix) - len(suffix)
	if pad < 0 {
		t.Fatalf("control frame size %d is smaller than its envelope (%d)", size, eventEnvelopeOverhead)
	}
	ev := &hostapi.WireEvent{
		Type:      hostapi.EventTypeStateChanged,
		SessionID: sessionID,
		Data:      json.RawMessage(prefix + strings.Repeat("x", pad) + suffix),
	}
	if got := (OutFrame{Event: ev}).size(); got != size {
		t.Fatalf("control frame size = %d, want %d", got, size)
	}
	return ev
}

// controlFrameRev decodes the rev field of a published control frame.
func controlFrameRev(t *testing.T, ev *hostapi.WireEvent) int {
	t.Helper()
	var data struct {
		Rev int `json:"rev"`
	}
	eventData(t, ev, &data)
	return data.Rev
}

// TestControlQueueBytesBoundDropsOldestControlFrame pins §4.7 / TC-PERM-034: the
// control queue is bounded by Config.ControlQueueBytes as well as by its item
// cap. Control notifications are idempotent and never replayed, so once the byte
// budget is reached the oldest queued control frame is dropped and the newest
// still fit — the subscription itself is not removed.
func TestControlQueueBytesBoundDropsOldestControlFrame(t *testing.T) {
	const budget = 1024
	f := newFixture(t, func(c *Config) { c.ControlQueueBytes = budget })
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("create returned no live subscription")
	}
	hub := liveSession(t, f, id).hub

	// 400-byte control frames: two fit the 1024-byte budget (800), three do not
	// (1200). Five publishes must keep only the two newest.
	for rev := 1; rev <= 5; rev++ {
		hub.publishControl(controlFrameOfSize(t, id, rev, 400))
	}
	queued, control, controlBytes, totalBytes := subQueueStats(sub)
	if queued != 2 || control != 2 {
		t.Fatalf("queued frames = %d (control %d), want 2 control frames", queued, control)
	}
	if controlBytes != 800 || totalBytes != 800 {
		t.Fatalf("queue holds %d bytes (%d control), want 800 within the %d-byte budget", totalBytes, controlBytes, budget)
	}
	if controlBytes > budget {
		t.Fatalf("control queue holds %d bytes, over the %d-byte ControlQueueBytes bound", controlBytes, budget)
	}
	if got := hub.SubCount(); got != 1 {
		t.Fatalf("hub holds %d subscriptions, want 1 (the byte cap drops control frames, not the subscriber)", got)
	}
	if got := f.m.Stats().Overflow; got != 0 {
		t.Fatalf("overflow counter = %d, want 0 (the queue stayed within budget)", got)
	}

	frames := drain(t, sub, 2)
	if got := controlFrameRev(t, frames[0].Event); got != 4 {
		t.Fatalf("oldest queued control frame rev = %d, want 4 (revs 1..3 were dropped)", got)
	}
	if got := controlFrameRev(t, frames[1].Event); got != 5 {
		t.Fatalf("newest queued control frame rev = %d, want 5", got)
	}
	if sub.Closed() {
		t.Fatalf("the subscription ended with %q, want it kept open", sub.CloseReason())
	}
	if _, _, controlBytes, totalBytes := subQueueStats(sub); controlBytes != 0 || totalBytes != 0 {
		t.Fatalf("drained queue still accounts %d bytes (%d control), want 0", totalBytes, controlBytes)
	}
}

// TestControlQueueItemsCapStillDropsOldestControlFrame is the item-cap
// counterpart of the byte test: with ControlQueueItems=2 and a generous byte
// budget, only the two newest control frames survive, so the rewritten control
// enqueue path keeps the item cap behaviour it had before.
func TestControlQueueItemsCapStillDropsOldestControlFrame(t *testing.T) {
	f := newFixture(t, func(c *Config) { c.ControlQueueItems = 2 })
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("create returned no live subscription")
	}
	hub := liveSession(t, f, id).hub

	for rev := 1; rev <= 5; rev++ {
		hub.publishControl(controlFrameOfSize(t, id, rev, 200))
	}
	queued, control, _, _ := subQueueStats(sub)
	if queued != 2 || control != 2 {
		t.Fatalf("queued frames = %d (control %d), want 2", queued, control)
	}
	frames := drain(t, sub, 2)
	if got := controlFrameRev(t, frames[0].Event); got != 4 {
		t.Fatalf("oldest queued control frame rev = %d, want 4", got)
	}
	if got := controlFrameRev(t, frames[1].Event); got != 5 {
		t.Fatalf("newest queued control frame rev = %d, want 5", got)
	}
	if sub.Closed() {
		t.Fatalf("the subscription ended with %q, want it kept open", sub.CloseReason())
	}
}

// TestControlEnqueueDropsRepeatedlyUntilWithinControlByteBudget pins the
// round-2 finding: enqueue used to drop a single oldest control frame and then
// append unconditionally, overshooting the byte budget. A frame that needs two
// drops must drop two, and the queue must never exceed its budget afterwards.
func TestControlEnqueueDropsRepeatedlyUntilWithinControlByteBudget(t *testing.T) {
	const budget = 1000
	f := newFixture(t, func(c *Config) { c.ControlQueueBytes = budget })
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("create returned no live subscription")
	}
	hub := liveSession(t, f, id).hub

	// Three 328-byte frames fill 984 of the 1000 bytes.
	for rev := 1; rev <= 3; rev++ {
		hub.publishControl(controlFrameOfSize(t, id, rev, 328))
	}
	if _, _, controlBytes, _ := subQueueStats(sub); controlBytes != 984 {
		t.Fatalf("control bytes after three 328-byte frames = %d, want 984", controlBytes)
	}
	// A fourth frame of 628 bytes needs 984+628 = 1612 → still 1284 after one
	// drop → 956 after two. A single drop would have left 1284 > 1000.
	hub.publishControl(controlFrameOfSize(t, id, 4, 628))

	queued, control, controlBytes, totalBytes := subQueueStats(sub)
	if queued != 2 || control != 2 {
		t.Fatalf("queued frames = %d (control %d), want 2", queued, control)
	}
	if controlBytes != 956 || totalBytes != 956 {
		t.Fatalf("queue holds %d bytes (%d control), want 956 within the %d-byte budget", totalBytes, controlBytes, budget)
	}
	if controlBytes > budget {
		t.Fatalf("control queue holds %d bytes, over the %d-byte ControlQueueBytes bound", controlBytes, budget)
	}
	if got := f.m.Stats().Overflow; got != 0 {
		t.Fatalf("overflow counter = %d, want 0 (two drops were enough)", got)
	}

	frames := drain(t, sub, 2)
	if got := controlFrameRev(t, frames[0].Event); got != 3 {
		t.Fatalf("first queued control frame rev = %d, want 3 (revs 1 and 2 were dropped)", got)
	}
	if got := controlFrameRev(t, frames[1].Event); got != 4 {
		t.Fatalf("second queued control frame rev = %d, want 4", got)
	}
	if sub.Closed() {
		t.Fatalf("the subscription ended with %q, want it kept open", sub.CloseReason())
	}
}

// TestControlFrameOverControlByteBudgetOverflowsSubscription pins the empty
// control queue case of the same rule: when no control frame is left to drop
// and the frame still does not fit, it is not appended out of budget. The
// subscription overflows the way a sequenced frame would — removed with a
// resync.required{overflow} left in its place (§4.4 rule 3).
func TestControlFrameOverControlByteBudgetOverflowsSubscription(t *testing.T) {
	f := newFixture(t, func(c *Config) { c.ControlQueueBytes = 256 })
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("create returned no live subscription")
	}
	hub := liveSession(t, f, id).hub

	// A single 400-byte control frame exceeds the whole 256-byte control budget.
	hub.publishControl(controlFrameOfSize(t, id, 1, 400))

	if got := hub.SubCount(); got != 0 {
		t.Fatalf("hub holds %d subscriptions, want 0 (the over-budget control frame must overflow)", got)
	}
	frames := drainUntilEnd(t, sub)
	if len(frames) != 1 {
		t.Fatalf("frames = %v, want only the terminal resync.required", eventTypes(frames))
	}
	if frames[0].Event == nil || frames[0].Event.Type != hostapi.EventTypeResyncRequired {
		t.Fatalf("stream tail = %v, want resync.required", eventTypes(frames))
	}
	var resync hostapi.WireResyncRequiredData
	eventData(t, frames[0].Event, &resync)
	if resync.Reason != hostapi.ResyncOverflow || resync.SessionID != id {
		t.Fatalf("resync data = %+v, want overflow for session %s", resync, id)
	}
	if got := f.m.Stats().Overflow; got != 1 {
		t.Fatalf("overflow counter = %d, want 1", got)
	}
}

// TestResumeNegativeAfterSeqOnTheWireIsInvalidParams is TC-SESSION-026 at the
// wire level: `afterSeq` is typed *uint64, so a negative value can only arrive
// as raw JSON (`{"afterSeq":-1}`) and a typed Go client cannot even marshal it.
// It must answer INVALID_PARAMS (-32602) — not ERR_CONFLICT — and leave
// ownership, the deny policy, session grants, observer relations and the
// subscription count untouched.
func TestResumeNegativeAfterSeqOnTheWireIsInvalidParams(t *testing.T) {
	f := newFixture(t, func(c *Config) { c.DenySideEffects = true })
	first := f.localLease()
	created := f.create(first)
	id := created.Session.ID
	host := f.factory.last()
	emitAndWait(t, f, id, host, agenthost.Notice{Rev: 1, Text: "n"})

	// Hand the session back ownerless so taking ownership would be observable.
	f.mustCall(first, hostapi.MethodSessionDetach, hostapi.WireSessionDetachParams{SessionID: id})
	s := liveSession(t, f, id)
	if got := s.OwnerLease(); got != "" {
		t.Fatalf("owner after detach = %q, want ownerless", got)
	}
	denyBefore := len(host.denyTrace())
	grantsBefore := host.grantsCleared()
	subsBefore := s.hub.SubCount()
	assembliesBefore := f.factory.count()

	second := f.localLease()
	raw := json.RawMessage(fmt.Sprintf(
		`{"sessionId":%q,"mode":"owner","afterSeq":-1,"includeHistory":false,"subscribe":true}`, id))
	_, err := f.m.Call(context.Background(), second, hostapi.MethodSessionResume, raw)
	if err == nil {
		t.Fatal("a negative afterSeq on the wire was accepted")
	}
	if got := errCodeOf(t, err); got != hostapi.CodeInvalidParams {
		t.Fatalf("negative afterSeq: code = %d, want %d (-32602, not ERR_CONFLICT)", got, hostapi.CodeInvalidParams)
	}

	if got := s.OwnerLease(); got != "" {
		t.Fatalf("a negative afterSeq still claimed ownership: owner = %q", got)
	}
	if got := len(host.denyTrace()); got != denyBefore {
		t.Fatalf("a negative afterSeq flipped the deny policy (%d → %d calls)", denyBefore, got)
	}
	if got := host.grantsCleared(); got != grantsBefore {
		t.Fatalf("a negative afterSeq cleared the session grants (%d → %d)", grantsBefore, got)
	}
	if s.observedBy(second) {
		t.Fatal("a negative afterSeq registered the caller as an observer")
	}
	if got := s.hub.SubCount(); got != subsBefore {
		t.Fatalf("a negative afterSeq changed the subscription count (%d → %d)", subsBefore, got)
	}
	if got := f.factory.count(); got != assembliesBefore {
		t.Fatalf("a negative afterSeq assembled %d host(s), want 0", got-assembliesBefore)
	}

	// The persisted (non-live) path rejects the same raw payload before any
	// assembly or registration: the store and the registry stay untouched.
	persistedID := writePersistedSession(t, f, "persisted-negative-afterseq", "m", "hi")
	rawPersisted := json.RawMessage(fmt.Sprintf(
		`{"sessionId":%q,"mode":"owner","afterSeq":-1,"includeHistory":false,"subscribe":false}`, persistedID))
	_, err = f.m.Call(context.Background(), second, hostapi.MethodSessionResume, rawPersisted)
	if err == nil {
		t.Fatal("a negative afterSeq on a persisted session was accepted")
	}
	if got := errCodeOf(t, err); got != hostapi.CodeInvalidParams {
		t.Fatalf("persisted negative afterSeq: code = %d, want %d", got, hostapi.CodeInvalidParams)
	}
	if got := f.factory.count(); got != assembliesBefore {
		t.Fatalf("persisted negative afterSeq assembled %d host(s), want 0", got-assembliesBefore)
	}
	if f.m.session(persistedID) != nil {
		t.Fatal("persisted negative afterSeq registered a session")
	}
}
