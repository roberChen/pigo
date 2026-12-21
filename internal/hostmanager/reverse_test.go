// This file holds the reverse-request contract tests of the host manager
// (spec-host-standard-interface §4.7, TC-PERM-004..023, TC-ASK-001..009,
// TC-CONC-018, TC-PERM-034): the permission/ask round trip through the owner
// lease's control stream, the session-scoped "always" semantics, timeouts and
// cancellation, the control-queue bounds that reject new requests instead of
// evicting pending ones, the subscription lifecycle hooks that fail a request the
// moment its stream is gone, and the response binding (lease, epoch, id,
// duplicate/late/forged answers).
//
// The tests drive the real seams agenthost uses — the SessionConfig Approver and
// Prompter of a session — and read the frames off the subscription a transport
// would drain, so what is asserted is the wire shape, the pending table and the
// decision each seam returns.
package hostmanager

import (
	"context"
	"encoding/json"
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
	"github.com/roberChen/pigo/internal/trust"
	"github.com/roberChen/pigo/internal/trustdecision"
)

// ---------- helpers ----------

// permOutcome is one Approver call's result.
type permOutcome struct {
	dec agenthost.PermissionDecision
	err error
}

// askOutcome is one Prompter call's result.
type askOutcome struct {
	res agentcore.AskResponse
	err error
}

// reverseSeams returns the Approver and Prompter the factory handed to the i-th
// assembled session (0-based).
func reverseSeams(t *testing.T, f *fixture, i int) (agenthost.Approver, agenthost.Prompter) {
	t.Helper()
	cfgs := f.factory.configs()
	if i >= len(cfgs) {
		t.Fatalf("session config #%d is missing (the factory saw %d)", i, len(cfgs))
	}
	if cfgs[i].Approver == nil || cfgs[i].Prompter == nil {
		t.Fatal("the session config carries no approver/prompter")
	}
	return cfgs[i].Approver, cfgs[i].Prompter
}

// approveAsync starts one Approver call on its own goroutine, the way agenthost
// calls it from a tool batch.
func approveAsync(ctx context.Context, a agenthost.Approver, req agenthost.PermissionRequest) <-chan permOutcome {
	ch := make(chan permOutcome, 1)
	go func() {
		dec, err := a.ApproveTool(ctx, req)
		ch <- permOutcome{dec, err}
	}()
	return ch
}

// askAsync starts one Prompter call on its own goroutine.
func askAsync(ctx context.Context, p agenthost.Prompter, req agentcore.AskRequest) <-chan askOutcome {
	ch := make(chan askOutcome, 1)
	go func() {
		res, err := p.Ask(ctx, req)
		ch <- askOutcome{res, err}
	}()
	return ch
}

// awaitPerm waits for an Approver outcome with a bounded wait. The deadline is a
// liveness bound only: a passing test never reaches it.
func awaitPerm(t *testing.T, ch <-chan permOutcome) permOutcome {
	t.Helper()
	select {
	case got := <-ch:
		return got
	case <-time.After(frameTimeout):
		t.Fatal("the approver did not return")
		return permOutcome{}
	}
}

// awaitAsk waits for a Prompter outcome with a bounded wait.
func awaitAsk(t *testing.T, ch <-chan askOutcome) askOutcome {
	t.Helper()
	select {
	case got := <-ch:
		return got
	case <-time.After(frameTimeout):
		t.Fatal("the prompter did not return")
		return askOutcome{}
	}
}

// nextRequestFrame drains a subscription until a reverse request arrives,
// skipping the events and control notifications a live stream may carry.
func nextRequestFrame(t *testing.T, sub *Subscription) *hostapi.Request {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), frameTimeout)
	defer cancel()
	for {
		frame, err := sub.Next(ctx)
		if err != nil {
			t.Fatalf("waiting for a reverse request frame: %v", err)
		}
		if frame.Request != nil {
			return frame.Request
		}
	}
}

// requestIDOf recovers the pending-table key from a request frame's JSON id
// ("srv-"+requestId, §4.7).
func requestIDOf(t *testing.T, req *hostapi.Request) string {
	t.Helper()
	var id string
	if err := json.Unmarshal(req.ID, &id); err != nil {
		t.Fatalf("reverse request id %s is not a JSON string: %v", req.ID, err)
	}
	rid, ok := hostapi.ParseServerRequestID(id)
	if !ok {
		t.Fatalf("reverse request id %q does not carry the %q prefix", id, hostapi.ServerRequestIDPrefix)
	}
	return rid
}

// testPermissionRequest is the PermissionRequest agenthost builds for a
// side-effect tool call.
func testPermissionRequest(cwd string) agenthost.PermissionRequest {
	return agenthost.PermissionRequest{
		CallID:       "c7",
		ToolName:     "bash",
		InputPreview: "command: rm -rf /tmp/x",
		Cwd:          cwd,
	}
}

// testAskRequest is a two-question ask (one multi-select, one free text).
func testAskRequest() agentcore.AskRequest {
	return agentcore.AskRequest{Questions: []agentcore.AskQuestion{
		{Question: "which envs?", Options: []string{"prod", "staging"}, Multi: true},
		{Question: "why?", Multi: false},
	}}
}

// respondPermission answers one permission.request frame from lease.
func respondPermission(t *testing.T, f *fixture, lease string, req *hostapi.Request, allow, always bool) bool {
	t.Helper()
	result, err := json.Marshal(hostapi.WirePermissionResponse{Allow: allow, Always: always})
	if err != nil {
		t.Fatalf("marshal permission response: %v", err)
	}
	return f.m.ResolveResponse(lease, &hostapi.Response{ID: req.ID, Result: result})
}

// respondAsk answers one ask.request frame from lease with a raw result payload.
func respondAsk(t *testing.T, f *fixture, lease string, req *hostapi.Request, result json.RawMessage) bool {
	t.Helper()
	return f.m.ResolveResponse(lease, &hostapi.Response{ID: req.ID, Result: result})
}

// respondReverseError answers one request frame with a JSON-RPC error.
func respondReverseError(t *testing.T, f *fixture, lease string, req *hostapi.Request, code int, message string) bool {
	t.Helper()
	return f.m.ResolveResponse(lease, &hostapi.Response{
		ID:    req.ID,
		Error: &hostapi.WireError{Code: code, Message: message},
	})
}

// reverseResponse builds a client JSON-RPC response for a pending request id.
func reverseResponse(t *testing.T, requestID string, result json.RawMessage) *hostapi.Response {
	t.Helper()
	idJSON, err := json.Marshal(hostapi.ServerRequestID(requestID))
	if err != nil {
		t.Fatalf("marshal srv- id: %v", err)
	}
	return &hostapi.Response{ID: idJSON, Result: result}
}

// solePendingRequestID returns the requestId of the only pending row. The race
// tests keep exactly one request in flight, so the id is unambiguous without
// draining a stream (whose frame may already be stale).
func solePendingRequestID(t *testing.T, r *RequestRouter) string {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.pending) != 1 {
		t.Fatalf("pending rows = %d, want 1", len(r.pending))
	}
	for id := range r.pending {
		return id
	}
	return ""
}

// raceCancelAndResolve cancels ctx and runs resolve concurrently, alternating
// which side is launched first so both orderings are exercised.
func raceCancelAndResolve(cancel context.CancelFunc, resolve func() bool, i int) bool {
	if i%2 == 0 {
		cancelled := make(chan struct{})
		go func() {
			cancel()
			close(cancelled)
		}()
		ok := resolve()
		<-cancelled
		return ok
	}
	res := make(chan bool, 1)
	go func() { res <- resolve() }()
	cancel()
	return <-res
}

// hostAt returns the i-th fake host the factory built.
func hostAt(t *testing.T, f *fixture, i int) *fakeHost {
	t.Helper()
	f.factory.mu.Lock()
	defer f.factory.mu.Unlock()
	if i >= len(f.factory.hosts) {
		t.Fatalf("fake host #%d is missing (the factory built %d)", i, len(f.factory.hosts))
	}
	return f.factory.hosts[i]
}

// requestFrames filters the reverse request frames out of a frame list.
func requestFrames(frames []OutFrame) []*hostapi.Request {
	out := make([]*hostapi.Request, 0, len(frames))
	for _, fr := range frames {
		if fr.Request != nil {
			out = append(out, fr.Request)
		}
	}
	return out
}

// ---------- permission round trip ----------

// TestPermissionRoundTripToOwnerControlStream is TC-PERM-004: an Approver call
// becomes one permission.request frame on the owner lease's control stream with
// the §4.7 DTO fields, the operator's allow resolves the wait, and a second call
// is a fresh request with a fresh id (nothing is cached).
func TestPermissionRoundTripToOwnerControlStream(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("create returned no live subscription")
	}
	approver, _ := reverseSeams(t, f, 0)

	done := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	frame := nextRequestFrame(t, sub)
	if frame.Method != hostapi.MethodPermissionRequest {
		t.Fatalf("reverse request method = %q, want %q", frame.Method, hostapi.MethodPermissionRequest)
	}
	requestID := requestIDOf(t, frame)
	if len(requestID) < 32 {
		t.Fatalf("requestId = %q (%d chars), want at least 128 bits of entropy (32 hex chars)", requestID, len(requestID))
	}
	var params hostapi.WirePermissionRequest
	if err := json.Unmarshal(frame.Params, &params); err != nil {
		t.Fatalf("permission request params %s: %v", frame.Params, err)
	}
	if params.SessionID != id || params.RequestID != requestID {
		t.Fatalf("params session/request = %q/%q, want %q/%q", params.SessionID, params.RequestID, id, requestID)
	}
	if params.CallID != "c7" || params.ToolName != "bash" || params.Summary != "command: rm -rf /tmp/x" {
		t.Fatalf("params = %+v, want callId c7, toolName bash and the input preview as summary", params)
	}
	if want := liveSession(t, f, id).currentCwd(); params.Cwd != want {
		t.Fatalf("params cwd = %q, want the session's effective cwd %q", params.Cwd, want)
	}
	if params.TimeoutMs != hostapi.DefaultPermissionTimeoutMs {
		t.Fatalf("params timeoutMs = %d, want the default %d", params.TimeoutMs, hostapi.DefaultPermissionTimeoutMs)
	}
	// The DTO is fixed: no raw arguments and no extra path detail ride along.
	if raw := string(frame.Params); strings.Contains(raw, "arguments") || strings.Contains(raw, "InputPreview") {
		t.Fatalf("permission params leaked tool arguments: %s", raw)
	}
	if got := f.m.router.Pending(); got != 1 {
		t.Fatalf("pending = %d, want 1 while the request waits for its answer", got)
	}

	if !respondPermission(t, f, lease, frame, true, false) {
		t.Fatal("the owner lease's answer was not accepted")
	}
	got := awaitPerm(t, done)
	if got.err != nil {
		t.Fatalf("approver error = %v, want none", got.err)
	}
	if got.dec != (agenthost.PermissionDecision{Allow: true}) {
		t.Fatalf("decision = %+v, want allow-once", got.dec)
	}
	if n := f.m.router.Pending(); n != 0 {
		t.Fatalf("pending after the answer = %d, want 0", n)
	}

	// A second call asks again with a fresh server-generated id.
	second := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	frame2 := nextRequestFrame(t, sub)
	if again := requestIDOf(t, frame2); again == requestID {
		t.Fatal("the second permission request reused the first requestId")
	}
	if !respondPermission(t, f, lease, frame2, true, false) {
		t.Fatal("the owner lease's second answer was not accepted")
	}
	if got := awaitPerm(t, second); got.err != nil || !got.dec.Allow {
		t.Fatalf("second decision = %+v (err %v), want allow", got.dec, got.err)
	}
}

// TestPermissionAllowAlwaysIsSessionScopedAndNeverTouchesTrust is TC-PERM-006 at
// the manager: allow+always resolves {Allow:true,Always:true} and the manager
// never persists anything — the shared trust store has no decision for the
// directory, trust.json is not written, and another session of the same lease
// and cwd is asked again (agenthost owns the session-level alwaysApproved flag,
// which it clears when the owner changes).
func TestPermissionAllowAlwaysIsSessionScopedAndNeverTouchesTrust(t *testing.T) {
	trustPath := filepath.Join(t.TempDir(), "trust.json")
	mgr, err := trust.NewManager(trustPath)
	if err != nil {
		t.Fatalf("trust.NewManager: %v", err)
	}
	f := newFixture(t, func(c *Config) { c.Trust = mgr })
	lease := f.localLease()
	first := f.create(lease)
	second := f.create(lease)
	firstSub, _ := f.m.Subscription(first.SubscriptionID)
	secondSub, _ := f.m.Subscription(second.SubscriptionID)
	aFirst, _ := reverseSeams(t, f, 0)
	aSecond, _ := reverseSeams(t, f, 1)

	done := approveAsync(context.Background(), aFirst, testPermissionRequest(f.cwd))
	frame := nextRequestFrame(t, firstSub)
	if !respondPermission(t, f, lease, frame, true, true) {
		t.Fatal("the allow-always answer was not accepted")
	}
	got := awaitPerm(t, done)
	if got.err != nil {
		t.Fatalf("approver error = %v, want none", got.err)
	}
	if got.dec != (agenthost.PermissionDecision{Allow: true, Always: true}) {
		t.Fatalf("decision = %+v, want allow always", got.dec)
	}

	// The manager forwards the decision only: the directory is still undecided
	// and the persistent store was never written.
	if d := mgr.NearestTrustDecision(f.cwd); d.Decision != trustdecision.Undecided {
		t.Fatalf("persistent trust decision after allow-always = %v, want undecided", d.Decision)
	}
	if _, statErr := os.Stat(trustPath); !os.IsNotExist(statErr) {
		t.Fatalf("allow-always touched trust.json (stat error: %v)", statErr)
	}

	// Another session of the same lease and cwd still asks.
	done2 := approveAsync(context.Background(), aSecond, testPermissionRequest(f.cwd))
	frame2 := nextRequestFrame(t, secondSub)
	if got := f.m.router.Pending(); got != 1 {
		t.Fatalf("pending for the second session = %d, want 1 (the grant is session-scoped)", got)
	}
	if !respondPermission(t, f, lease, frame2, false, false) {
		t.Fatal("the second session's answer was not accepted")
	}
	if got := awaitPerm(t, done2); got.err != nil || got.dec.Allow {
		t.Fatalf("second session decision = %+v (err %v), want deny", got.dec, got.err)
	}
}

// TestPermissionOperatorDenyEndsTheWaitWithoutError is the manager half of
// TC-PERM-005: an operator deny resolves {Allow:false} with no error (agenthost
// reports "permission denied by the operator"), and "always" alongside "allow":
// false is a plain deny — it never grants a session-wide approval.
func TestPermissionOperatorDenyEndsTheWaitWithoutError(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	sub, _ := f.m.Subscription(created.SubscriptionID)
	approver, _ := reverseSeams(t, f, 0)

	for _, always := range []bool{false, true} {
		done := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
		frame := nextRequestFrame(t, sub)
		if !respondPermission(t, f, lease, frame, false, always) {
			t.Fatalf("always=%v: the deny answer was not accepted", always)
		}
		got := awaitPerm(t, done)
		if got.err != nil {
			t.Fatalf("always=%v: approver error = %v, want a plain deny without an error", always, got.err)
		}
		if got.dec != (agenthost.PermissionDecision{Allow: false}) {
			t.Fatalf("always=%v: decision = %+v, want a plain deny", always, got.dec)
		}
		if n := f.m.router.Pending(); n != 0 {
			t.Fatalf("always=%v: pending after the deny = %d, want 0", always, n)
		}
	}
}

// ---------- timeouts, cancellation ----------

// TestPermissionTimeoutFailsClosedAndIgnoresLateAnswer is TC-PERM-007: the
// configured permission timeout is advertised on the wire and enforced locally
// through the manager's clock — the request fails as a timeout with the
// actionable guidance, the pending row is gone, and a late answer cannot change
// the decision.
func TestPermissionTimeoutFailsClosedAndIgnoresLateAnswer(t *testing.T) {
	f := newFixture(t, func(c *Config) { c.PermissionTimeout = 50 * time.Millisecond })
	lease := f.localLease()
	created := f.create(lease)
	sub, _ := f.m.Subscription(created.SubscriptionID)
	approver, _ := reverseSeams(t, f, 0)

	done := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	frame := nextRequestFrame(t, sub)
	var params hostapi.WirePermissionRequest
	if err := json.Unmarshal(frame.Params, &params); err != nil {
		t.Fatalf("permission params: %v", err)
	}
	if params.TimeoutMs != 50 {
		t.Fatalf("params timeoutMs = %d, want the configured 50ms", params.TimeoutMs)
	}

	// The manager's own clock drives the timeout: no wall-clock sleep.
	f.clock.Advance(60 * time.Millisecond)
	got := awaitPerm(t, done)
	if got.err == nil {
		t.Fatal("a timed-out permission request returned no error")
	}
	if got.dec.Allow {
		t.Fatalf("decision after the timeout = %+v, want deny", got.dec)
	}
	if !strings.Contains(got.err.Error(), "timed out") {
		t.Fatalf("timeout error = %q, want it to say the request timed out", got.err)
	}
	if !strings.Contains(got.err.Error(), "trust this project with /trust") {
		t.Fatalf("timeout error = %q, want the actionable guidance of TC-PERM-022", got.err)
	}
	if n := f.m.router.Pending(); n != 0 {
		t.Fatalf("pending after the timeout = %d, want 0", n)
	}
	if respondPermission(t, f, lease, frame, true, true) {
		t.Fatal("a late answer after the timeout was accepted")
	}
}

// TestAskTimeoutErrorsAndIgnoresLateAnswer is TC-ASK-003: the ask timeout is
// enforced by the manager (agenthost does not wrap Ask in a timeout), the ask
// returns an error so the tool ends with an error result, and a later answer is
// ignored.
func TestAskTimeoutErrorsAndIgnoresLateAnswer(t *testing.T) {
	f := newFixture(t, func(c *Config) { c.AskTimeout = 50 * time.Millisecond })
	lease := f.localLease()
	created := f.create(lease)
	sub, _ := f.m.Subscription(created.SubscriptionID)
	_, prompter := reverseSeams(t, f, 0)

	done := askAsync(context.Background(), prompter, testAskRequest())
	frame := nextRequestFrame(t, sub)
	var params hostapi.WireAskRequest
	if err := json.Unmarshal(frame.Params, &params); err != nil {
		t.Fatalf("ask params: %v", err)
	}
	if params.TimeoutMs != 50 {
		t.Fatalf("params timeoutMs = %d, want the configured 50ms", params.TimeoutMs)
	}

	f.clock.Advance(60 * time.Millisecond)
	got := awaitAsk(t, done)
	if got.err == nil {
		t.Fatal("a timed-out ask returned no error")
	}
	if !strings.Contains(got.err.Error(), "timed out") {
		t.Fatalf("ask timeout error = %q, want it to say the request timed out", got.err)
	}
	if len(got.res.Answers) != 0 {
		t.Fatalf("a timed-out ask returned %d answers, want none", len(got.res.Answers))
	}
	if n := f.m.router.Pending(); n != 0 {
		t.Fatalf("pending after the ask timeout = %d, want 0", n)
	}
	if respondAsk(t, f, lease, frame, json.RawMessage(`{"answers":[{"selected":[],"text":"late"},{"selected":[],"text":"late"}]}`)) {
		t.Fatal("a late ask answer was accepted")
	}
}

// TestNegativeTimeoutWaitsWithoutSpontaneousFailure pins the §4.7 timeoutMs
// rule: a negative configured timeout is advertised as 0 ("no timeout") and no
// local timer is armed, so the request waits for its answer however long the
// clock runs.
func TestNegativeTimeoutWaitsWithoutSpontaneousFailure(t *testing.T) {
	limits := hostapi.DefaultLimits()
	limits.LeaseTTLMs = 24 * 3600 * 1000
	f := newFixture(t, func(c *Config) {
		c.Limits = limits
		c.SweepInterval = 24 * time.Hour
		c.PermissionTimeout = -time.Second
		c.AskTimeout = -time.Second
	})
	lease := f.hello(f.m.NewHTTPPrincipal("conn-http-sweep", hostapi.RoleOwner))
	created := f.create(lease)
	sub, _ := f.m.Subscription(created.SubscriptionID)
	approver, prompter := reverseSeams(t, f, 0)

	perm := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	permFrame := nextRequestFrame(t, sub)
	var permParams hostapi.WirePermissionRequest
	if err := json.Unmarshal(permFrame.Params, &permParams); err != nil {
		t.Fatalf("permission params: %v", err)
	}
	if permParams.TimeoutMs != 0 {
		t.Fatalf("permission timeoutMs = %d, want 0 for a negative (no timeout) configuration", permParams.TimeoutMs)
	}
	ask := askAsync(context.Background(), prompter, testAskRequest())
	askFrame := nextRequestFrame(t, sub)
	var askParams hostapi.WireAskRequest
	if err := json.Unmarshal(askFrame.Params, &askParams); err != nil {
		t.Fatalf("ask params: %v", err)
	}
	if askParams.TimeoutMs != 0 {
		t.Fatalf("ask timeoutMs = %d, want 0 for a negative (no timeout) configuration", askParams.TimeoutMs)
	}

	f.clock.Advance(2 * time.Hour)
	select {
	case got := <-perm:
		t.Fatalf("a no-timeout permission request failed on its own: %+v", got)
	default:
	}
	select {
	case got := <-ask:
		t.Fatalf("a no-timeout ask failed on its own: %+v", got)
	default:
	}
	if n := f.m.router.Pending(); n != 2 {
		t.Fatalf("pending after two hours = %d, want 2", n)
	}

	if !respondPermission(t, f, lease, permFrame, true, false) {
		t.Fatal("the permission answer was not accepted")
	}
	if got := awaitPerm(t, perm); got.err != nil || !got.dec.Allow {
		t.Fatalf("decision = %+v (err %v), want allow", got.dec, got.err)
	}
	if !respondAsk(t, f, lease, askFrame, json.RawMessage(`{"answers":[{"selected":["prod"],"text":""},{"selected":[],"text":"now"}]}`)) {
		t.Fatal("the ask answer was not accepted")
	}
	if got := awaitAsk(t, ask); got.err != nil || len(got.res.Answers) != 2 {
		t.Fatalf("ask outcome = %+v (err %v), want two answers", got.res, got.err)
	}
}

// TestApproverAndAskHonourCallerContextCancel is TC-PERM-015: agenthost derives
// the Approver context from the run, so cancelling it must unblock the waiter at
// once and clear the pending row — the same holds for an Ask.
func TestApproverAndAskHonourCallerContextCancel(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	sub, _ := f.m.Subscription(created.SubscriptionID)
	approver, prompter := reverseSeams(t, f, 0)

	ctx, cancel := context.WithCancel(context.Background())
	perm := approveAsync(ctx, approver, testPermissionRequest(f.cwd))
	nextRequestFrame(t, sub)
	cancel()
	got := awaitPerm(t, perm)
	if got.err == nil || got.dec.Allow {
		t.Fatalf("permission outcome after the cancel = %+v (err %v), want a fail-closed error", got.dec, got.err)
	}
	if !strings.Contains(got.err.Error(), "cancelled") {
		t.Fatalf("cancel error = %q, want it to name the cancellation", got.err)
	}
	if n := f.m.router.Pending(); n != 0 {
		t.Fatalf("pending after the context cancel = %d, want 0", n)
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	ask := askAsync(ctx2, prompter, testAskRequest())
	nextRequestFrame(t, sub)
	cancel2()
	if got := awaitAsk(t, ask); got.err == nil {
		t.Fatal("an ask whose context was cancelled returned no error")
	}
	if n := f.m.router.Pending(); n != 0 {
		t.Fatalf("pending after the ask context cancel = %d, want 0", n)
	}

	// An already-cancelled context never registers a request at all.
	ctx3, cancel3 := context.WithCancel(context.Background())
	cancel3()
	before := f.m.router.Pending()
	if got := awaitPerm(t, approveAsync(ctx3, approver, testPermissionRequest(f.cwd))); got.err == nil || got.dec.Allow {
		t.Fatalf("an already-cancelled approver call = %+v (err %v), want fail-closed", got.dec, got.err)
	}
	if got := awaitAsk(t, askAsync(ctx3, prompter, testAskRequest())); got.err == nil {
		t.Fatal("an already-cancelled ask returned no error")
	}
	if n := f.m.router.Pending(); n != before {
		t.Fatalf("pending after two pre-cancelled calls = %d, want %d (they must not register)", n, before)
	}
}

// ---------- lease release / expiry, cancel, close ----------

// TestLeaseReleaseFailsPendingPermissionAndAsk is TC-PERM-020 and the socket-EOF
// half of TC-ASK-004: releasing the owner lease fails both pending requests at
// once, leaves the table empty, tells the subscription to resync with
// "lease-released" and ignores a late answer.
func TestLeaseReleaseFailsPendingPermissionAndAsk(t *testing.T) {
	f := newFixture(t)
	lease := f.hello(f.m.NewHTTPPrincipal("conn-http-sweep", hostapi.RoleOwner))
	created := f.create(lease)
	sub, _ := f.m.Subscription(created.SubscriptionID)
	approver, prompter := reverseSeams(t, f, 0)

	perm := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	permFrame := nextRequestFrame(t, sub)
	ask := askAsync(context.Background(), prompter, testAskRequest())
	askFrame := nextRequestFrame(t, sub)
	if n := f.m.router.Pending(); n != 2 {
		t.Fatalf("pending = %d, want 2", n)
	}

	f.m.ReleaseLease(lease)

	if got := awaitPerm(t, perm); got.err == nil || got.dec.Allow {
		t.Fatalf("permission outcome after the lease release = %+v (err %v), want a fail-closed error", got.dec, got.err)
	}
	if got := awaitAsk(t, ask); got.err == nil {
		t.Fatal("an ask survived the lease release")
	}
	if n := f.m.router.Pending(); n != 0 {
		t.Fatalf("pending after the lease release = %d, want 0", n)
	}
	// The released lease's stream is told to resync, and the session is ownerless.
	frame := nextFrame(t, sub)
	if frame.Event == nil || frame.Event.Type != hostapi.EventTypeResyncRequired {
		t.Fatalf("released subscription frame = %+v, want resync.required", frame)
	}
	var rd hostapi.WireResyncRequiredData
	eventData(t, frame.Event, &rd)
	if rd.Reason != hostapi.ResyncLeaseReleased {
		t.Fatalf("resync reason = %q, want %q", rd.Reason, hostapi.ResyncLeaseReleased)
	}
	if got := liveSession(t, f, created.Session.ID).OwnerLease(); got != "" {
		t.Fatalf("the session is still owned by %q after the release", got)
	}
	// Late answers for the failed requests are ignored.
	if respondPermission(t, f, lease, permFrame, true, true) {
		t.Fatal("a late permission answer after the lease release was accepted")
	}
	if respondAsk(t, f, lease, askFrame, json.RawMessage(`{"answers":[{"selected":[],"text":"late"},{"selected":[],"text":"late"}]}`)) {
		t.Fatal("a late ask answer after the lease release was accepted")
	}
}

// TestLeaseExpirySweepFailsPendingRequests is TC-PERM-020 for the HTTP lease
// case: the sweeper expires an idle owner lease and the pending requests fail
// without waiting for a timeout.
func TestLeaseExpirySweepFailsPendingRequests(t *testing.T) {
	limits := hostapi.DefaultLimits()
	limits.LeaseTTLMs = 100
	f := newFixture(t, func(c *Config) {
		c.Limits = limits
		c.SweepInterval = 10 * time.Millisecond
	})
	lease := f.hello(f.m.NewHTTPPrincipal("conn-http-sweep", hostapi.RoleOwner))
	created := f.create(lease)
	sub, _ := f.m.Subscription(created.SubscriptionID)
	approver, prompter := reverseSeams(t, f, 0)

	perm := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	nextRequestFrame(t, sub)
	ask := askAsync(context.Background(), prompter, testAskRequest())
	nextRequestFrame(t, sub)

	// The lease goes idle past its TTL; the sweeper releases it.
	f.clock.Advance(200 * time.Millisecond)
	waitFor(t, func() bool { return liveSession(t, f, created.Session.ID).OwnerLease() == "" })
	if got := awaitPerm(t, perm); got.err == nil || got.dec.Allow {
		t.Fatalf("permission outcome after the lease expiry = %+v (err %v), want fail-closed", got.dec, got.err)
	}
	if got := awaitAsk(t, ask); got.err == nil {
		t.Fatal("an ask survived the lease expiry")
	}
	if n := f.m.router.Pending(); n != 0 {
		t.Fatalf("pending after the lease expiry = %d, want 0", n)
	}
}

// TestSessionCancelFailsPendingRequests is TC-PERM-009: cancelling the session's
// operation fails every pending request of that session at once, so both the
// approver and the prompter return and the table is empty.
func TestSessionCancelFailsPendingRequests(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	sub, _ := f.m.Subscription(created.SubscriptionID)
	approver, prompter := reverseSeams(t, f, 0)
	host := f.factory.last()
	host.script(func(h *fakeHost) {
		h.cancelRes = agenthost.CancelResult{Stopped: true, Running: true, Operation: agenthost.CancelOpRun, RunID: "r1"}
	})

	perm := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	nextRequestFrame(t, sub)
	ask := askAsync(context.Background(), prompter, testAskRequest())
	nextRequestFrame(t, sub)

	res := f.mustCall(lease, hostapi.MethodSessionCancel, hostapi.WireSessionIDParams{SessionID: id}).(hostapi.WireCancelResult)
	if !res.Cancelled {
		t.Fatalf("cancel result = %+v, want cancelled", res)
	}
	if got := awaitPerm(t, perm); got.err == nil || got.dec.Allow {
		t.Fatalf("permission outcome after the cancel = %+v (err %v), want fail-closed", got.dec, got.err)
	}
	if got := awaitAsk(t, ask); got.err == nil {
		t.Fatal("an ask survived session.cancel")
	}
	if n := f.m.router.Pending(); n != 0 {
		t.Fatalf("pending after the cancel = %d, want 0", n)
	}
}

// TestPendingReverseRequestsConvergeOnCloseAndShutdown is TC-PERM-023: with an
// ask and a permission request pending, session.close and host.shutdown both
// converge every request to a failure and still return — nothing hangs behind a
// waiter that no client will answer.
func TestPendingReverseRequestsConvergeOnCloseAndShutdown(t *testing.T) {
	t.Run("session.close", func(t *testing.T) {
		f := newFixture(t)
		lease := f.localLease()
		created := f.create(lease)
		id := created.Session.ID
		sub, _ := f.m.Subscription(created.SubscriptionID)
		approver, prompter := reverseSeams(t, f, 0)

		perm := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
		nextRequestFrame(t, sub)
		ask := askAsync(context.Background(), prompter, testAskRequest())
		nextRequestFrame(t, sub)
		if n := f.m.router.Pending(); n != 2 {
			t.Fatalf("pending = %d, want 2", n)
		}

		type closeOut struct {
			res hostapi.WireCloseResult
			err error
		}
		closed := make(chan closeOut, 1)
		go func() {
			res, err := f.call(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id})
			out := closeOut{err: err}
			if r, ok := res.(hostapi.WireCloseResult); ok {
				out.res = r
			}
			closed <- out
		}()

		if got := awaitPerm(t, perm); got.err == nil || got.dec.Allow {
			t.Fatalf("permission outcome during close = %+v (err %v), want fail-closed", got.dec, got.err)
		}
		if got := awaitAsk(t, ask); got.err == nil {
			t.Fatal("an ask survived session.close")
		}
		select {
		case out := <-closed:
			if out.err != nil {
				t.Fatalf("session.close: %v", out.err)
			}
			if !out.res.OK {
				t.Fatalf("session.close = %+v, want ok", out.res)
			}
		case <-time.After(frameTimeout):
			t.Fatal("session.close hung behind a pending reverse request")
		}
		if n := f.m.router.Pending(); n != 0 {
			t.Fatalf("pending after the close = %d, want 0", n)
		}
	})

	t.Run("host.shutdown", func(t *testing.T) {
		f := newFixture(t)
		lease := f.localLease()
		created := f.create(lease)
		sub, _ := f.m.Subscription(created.SubscriptionID)
		approver, prompter := reverseSeams(t, f, 0)

		perm := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
		nextRequestFrame(t, sub)
		ask := askAsync(context.Background(), prompter, testAskRequest())
		nextRequestFrame(t, sub)

		done := make(chan hostapi.WireShutdownResult, 1)
		go func() { done <- f.m.Shutdown(context.Background(), hostapi.ShutdownReasonShutdown) }()
		if got := awaitPerm(t, perm); got.err == nil || got.dec.Allow {
			t.Fatalf("permission outcome during shutdown = %+v (err %v), want fail-closed", got.dec, got.err)
		}
		if got := awaitAsk(t, ask); got.err == nil {
			t.Fatal("an ask survived host.shutdown")
		}
		select {
		case res := <-done:
			if !res.OK {
				t.Fatalf("host.shutdown = %+v, want ok", res)
			}
		case <-time.After(frameTimeout):
			t.Fatal("host.shutdown hung behind a pending reverse request")
		}
		if n := f.m.router.Pending(); n != 0 {
			t.Fatalf("pending after the shutdown = %d, want 0", n)
		}
	})
}

// ---------- observer, forgery, failure modes ----------

// TestObserverNeverReceivesOrAnswersReverseRequests is TC-PERM-010, TC-PERM-012
// and TC-ASK-008: only the owner lease's control subscription receives a reverse
// request, an observer's stream never sees one, and an observer's answer is
// ignored without revealing whether a request is pending.
func TestObserverNeverReceivesOrAnswersReverseRequests(t *testing.T) {
	f := newFixture(t)
	owner := f.localLease()
	created := f.create(owner)
	id := created.Session.ID
	ownerSub, _ := f.m.Subscription(created.SubscriptionID)

	observer := f.hello(f.m.NewHTTPPrincipal("conn-obs-reverse", hostapi.RoleObserver))
	obsRes := resumeResult(t, f, observer, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeObserver,
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(true),
	})
	if obsRes.Role != hostapi.RoleObserver {
		t.Fatalf("observer resume role = %q, want observer", obsRes.Role)
	}
	obsSub, ok := f.m.Subscription(obsRes.SubscriptionID)
	if !ok {
		t.Fatal("the observer resume returned no subscription")
	}

	approver, _ := reverseSeams(t, f, 0)
	done := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	frame := nextRequestFrame(t, ownerSub)

	// The observer's control stream never receives the request.
	if got := requestFrames(drainAvailable(t, obsSub)); len(got) != 0 {
		t.Fatalf("the observer subscription received %d reverse request(s), want 0", len(got))
	}
	// An answer from another lease is ignored: the request stays pending.
	if respondPermission(t, f, observer, frame, true, true) {
		t.Fatal("an observer's permission answer was accepted")
	}
	if n := f.m.router.Pending(); n != 1 {
		t.Fatalf("pending after the observer's answer = %d, want 1", n)
	}
	// The owner's real answer wins.
	if !respondPermission(t, f, owner, frame, true, false) {
		t.Fatal("the owner's answer was not accepted")
	}
	got := awaitPerm(t, done)
	if got.err != nil || got.dec != (agenthost.PermissionDecision{Allow: true}) {
		t.Fatalf("decision = %+v (err %v), want allow-once", got.dec, got.err)
	}
	// A later observer answer for the settled request is ignored too.
	if respondPermission(t, f, observer, frame, false, false) {
		t.Fatal("an observer's late answer was accepted")
	}
	// The observer's view stays read-only.
	if st := stateOf(t, f, observer, id); st.Snapshot.Session.ID == "" {
		t.Fatal("the observer could not read session.state")
	}
}

// TestReverseRequestsFailClosedWithoutAReachableControlStream covers TC-ASK-005
// and the P4 half of TC-PERM-013/015: with no owner, with an owner that has no
// control subscription, and with an expired subscription the approver denies and
// the ask errors immediately — nothing registers and nothing panics.
func TestReverseRequestsFailClosedWithoutAReachableControlStream(t *testing.T) {
	expectFailClosed := func(t *testing.T, f *fixture, approver agenthost.Approver, prompter agenthost.Prompter, wantText string) {
		t.Helper()
		done := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
		got := awaitPerm(t, done)
		if got.dec.Allow {
			t.Fatalf("approver decision = %+v, want deny", got.dec)
		}
		if got.err == nil {
			t.Fatal("the approver denied without explaining why")
		}
		if wantText != "" && !strings.Contains(got.err.Error(), wantText) {
			t.Fatalf("approver error = %q, want it to mention %q", got.err, wantText)
		}
		if !strings.Contains(got.err.Error(), "trust this project with /trust") {
			t.Fatalf("approver error = %q, want the actionable guidance of TC-PERM-022", got.err)
		}
		if got := awaitAsk(t, askAsync(context.Background(), prompter, testAskRequest())); got.err == nil {
			t.Fatal("the prompter answered without a control stream")
		}
		if n := f.m.router.Pending(); n != 0 {
			t.Fatalf("pending after two fail-closed calls = %d, want 0", n)
		}
	}

	t.Run("the owner has no control subscription", func(t *testing.T) {
		f := newFixture(t)
		lease := f.localLease()
		created, err := createWith(f, lease, hostapi.WireSessionCreateParams{Subscribe: ptrBool(false)})
		if err != nil {
			t.Fatalf("create with subscribe=false: %v", err)
		}
		if created.SubscriptionID != "" {
			t.Fatalf("subscribe=false returned subscription %q", created.SubscriptionID)
		}
		approver, prompter := reverseSeams(t, f, 0)
		expectFailClosed(t, f, approver, prompter, "no open control stream")
	})

	t.Run("the first-open window expired", func(t *testing.T) {
		f := newFixture(t)
		lease := f.localLease()
		created := f.create(lease)
		approver, prompter := reverseSeams(t, f, 0)
		// The stream was never opened: the subTtlMs window runs out and the
		// subscription is removed (§4.7).
		f.clock.Advance(31 * time.Second)
		if _, ok := f.m.Subscription(created.SubscriptionID); ok {
			t.Fatal("the subscription outlived the first-open window")
		}
		expectFailClosed(t, f, approver, prompter, "no open control stream")
	})

	t.Run("the session has no owner", func(t *testing.T) {
		f := newFixture(t)
		lease := f.localLease()
		f.create(lease)
		approver, prompter := reverseSeams(t, f, 0)
		f.m.ReleaseLease(lease)
		expectFailClosed(t, f, approver, prompter, "no client owns this session")
	})
}

// TestReverseResponseForgeryDuplicatesAndClientErrors covers TC-ASK-006 and the
// P4 half of TC-PERM-007: unknown, forged, malformed, cross-lease, wrong-epoch
// and duplicate answers are ignored without leaking pending state, and a
// JSON-RPC error response settles the request as a bounded failure that never
// echoes the client's message.
func TestReverseResponseForgeryDuplicatesAndClientErrors(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	other := f.localLease()
	created := f.create(lease)
	sub, _ := f.m.Subscription(created.SubscriptionID)
	approver, prompter := reverseSeams(t, f, 0)

	done := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	frame := nextRequestFrame(t, sub)
	requestID := requestIDOf(t, frame)
	allow := json.RawMessage(`{"allow":true,"always":true}`)

	ignored := []struct {
		name  string
		lease string
		resp  *hostapi.Response
	}{
		{"unknown id", lease, &hostapi.Response{ID: json.RawMessage(`"srv-rq-unknown"`), Result: allow}},
		{"id without the srv- prefix", lease, &hostapi.Response{ID: json.RawMessage(`"` + requestID + `"`), Result: allow}},
		{"non-string id", lease, &hostapi.Response{ID: json.RawMessage(`123`), Result: allow}},
		{"empty id", lease, &hostapi.Response{Result: allow}},
		{"nil response", lease, nil},
		{"empty lease", "", &hostapi.Response{ID: frame.ID, Result: allow}},
		{"cross-lease", other, &hostapi.Response{ID: frame.ID, Result: allow}},
	}
	for _, tc := range ignored {
		if f.m.ResolveResponse(tc.lease, tc.resp) {
			t.Fatalf("%s: the response was accepted", tc.name)
		}
	}
	// A response from another epoch is ignored like a cross-lease answer.
	if f.m.router.ResolveEpoch(requestID, lease, "e-not-this-epoch", allow, nil) {
		t.Fatal("a wrong-epoch response was accepted")
	}
	if n := f.m.router.Pending(); n != 1 {
		t.Fatalf("pending after the ignored responses = %d, want 1", n)
	}
	if got := f.m.router.FailRequest("rq-unknown", "timeout"); got {
		t.Fatal("FailRequest reported a row for an unknown requestId")
	}

	// The first valid answer wins; a duplicate cannot change it.
	if !respondPermission(t, f, lease, frame, true, false) {
		t.Fatal("the owner's answer was not accepted")
	}
	if respondPermission(t, f, lease, frame, false, true) {
		t.Fatal("a duplicate answer for a settled request was accepted")
	}
	if got := awaitPerm(t, done); got.err != nil || got.dec != (agenthost.PermissionDecision{Allow: true}) {
		t.Fatalf("decision = %+v (err %v), want allow-once", got.dec, got.err)
	}

	// A JSON-RPC error response settles the request as a bounded failure.
	cancelled := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	cancelFrame := nextRequestFrame(t, sub)
	if !respondReverseError(t, f, lease, cancelFrame, hostapi.ErrCodeCancelled, "operator cancelled") {
		t.Fatal("the ERR_CANCELLED response was not accepted")
	}
	if got := awaitPerm(t, cancelled); got.err == nil || !strings.Contains(got.err.Error(), "cancelled") {
		t.Fatalf("outcome of an ERR_CANCELLED response = %+v (err %v), want a cancellation failure", got.dec, got.err)
	}

	// A rejected ask never echoes the client's message text back to the model.
	ask := askAsync(context.Background(), prompter, testAskRequest())
	askFrame := nextRequestFrame(t, sub)
	const secret = "client-secret-token-abc123"
	if !respondReverseError(t, f, lease, askFrame, -32603, secret) {
		t.Fatal("the error response for the ask was not accepted")
	}
	got := awaitAsk(t, ask)
	if got.err == nil {
		t.Fatal("an ask answered with a JSON-RPC error returned no error")
	}
	if strings.Contains(got.err.Error(), secret) {
		t.Fatalf("the ask error echoed the client's message: %q", got.err)
	}
	if n := f.m.router.Pending(); n != 0 {
		t.Fatalf("pending after the error answers = %d, want 0", n)
	}
}

// TestFailSubscriptionFailsOnlyItsBoundRequests pins the FailSubscription scope:
// a subscription's removal fails the rows delivered to it and leaves another
// subscription's rows alone.
func TestFailSubscriptionFailsOnlyItsBoundRequests(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	first := f.create(lease)
	second := f.create(lease)
	firstSub, _ := f.m.Subscription(first.SubscriptionID)
	secondSub, _ := f.m.Subscription(second.SubscriptionID)
	aFirst, _ := reverseSeams(t, f, 0)
	aSecond, _ := reverseSeams(t, f, 1)

	permFirst := approveAsync(context.Background(), aFirst, testPermissionRequest(f.cwd))
	firstFrame := nextRequestFrame(t, firstSub)
	permSecond := approveAsync(context.Background(), aSecond, testPermissionRequest(f.cwd))
	secondFrame := nextRequestFrame(t, secondSub)

	if n := f.m.router.FailSubscription(first.SubscriptionID, "replaced"); n != 1 {
		t.Fatalf("FailSubscription removed %d rows, want 1", n)
	}
	if got := awaitPerm(t, permFirst); got.err == nil {
		t.Fatal("the failed subscription's request was not failed")
	}
	if respondPermission(t, f, lease, firstFrame, true, false) {
		t.Fatal("an answer for the failed subscription's request was accepted")
	}
	if n := f.m.router.Pending(); n != 1 {
		t.Fatalf("pending after failing one subscription = %d, want 1", n)
	}
	if !respondPermission(t, f, lease, secondFrame, true, false) {
		t.Fatal("the other subscription's request was not answerable")
	}
	if got := awaitPerm(t, permSecond); got.err != nil || !got.dec.Allow {
		t.Fatalf("the other subscription's request = %+v (err %v), want allow", got.dec, got.err)
	}
}

// ---------- ask round trip and validation ----------

// TestAskRoundTripPreservesQuestionsAndAnswers is TC-ASK-001 and TC-ASK-002: the
// ask.request carries every question (question text, options, multi), the answers
// come back aligned by index with both fields intact, and unknown extra fields
// in an answer are ignored.
func TestAskRoundTripPreservesQuestionsAndAnswers(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	sub, _ := f.m.Subscription(created.SubscriptionID)
	_, prompter := reverseSeams(t, f, 0)

	done := askAsync(context.Background(), prompter, testAskRequest())
	frame := nextRequestFrame(t, sub)
	if frame.Method != hostapi.MethodAskRequest {
		t.Fatalf("reverse request method = %q, want %q", frame.Method, hostapi.MethodAskRequest)
	}
	requestID := requestIDOf(t, frame)
	var params hostapi.WireAskRequest
	if err := json.Unmarshal(frame.Params, &params); err != nil {
		t.Fatalf("ask params %s: %v", frame.Params, err)
	}
	if params.SessionID != id || params.RequestID != requestID {
		t.Fatalf("params session/request = %q/%q, want %q/%q", params.SessionID, params.RequestID, id, requestID)
	}
	if params.TimeoutMs != hostapi.DefaultAskTimeoutMs {
		t.Fatalf("params timeoutMs = %d, want the default %d", params.TimeoutMs, hostapi.DefaultAskTimeoutMs)
	}
	if len(params.Questions) != 2 {
		t.Fatalf("params questions = %d, want 2", len(params.Questions))
	}
	if q := params.Questions[0]; q.Question != "which envs?" || !q.Multi || len(q.Options) != 2 || q.Options[0] != "prod" || q.Options[1] != "staging" {
		t.Fatalf("question 0 = %+v, want the multi-select question with its options", q)
	}
	if q := params.Questions[1]; q.Question != "why?" || q.Multi || len(q.Options) != 0 {
		t.Fatalf("question 1 = %+v, want the free-text question and an empty (non-nil) options list", q)
	}
	if raw := string(frame.Params); strings.Contains(raw, `"header"`) {
		t.Fatalf("ask params carried a header field, which the DTO does not have: %s", raw)
	}

	// Answers by index, both fields preserved, an unknown extra field ignored.
	result := json.RawMessage(`{"answers":[{"selected":["prod","staging"],"text":"both","custom":"ignored"},{"selected":[],"text":"because"}]}`)
	if !respondAsk(t, f, lease, frame, result) {
		t.Fatal("the ask answer was not accepted")
	}
	got := awaitAsk(t, done)
	if got.err != nil {
		t.Fatalf("ask error = %v, want none", got.err)
	}
	if len(got.res.Answers) != 2 {
		t.Fatalf("answers = %d, want 2", len(got.res.Answers))
	}
	if a := got.res.Answers[0]; len(a.Selected) != 2 || a.Selected[0] != "prod" || a.Selected[1] != "staging" || a.Text != "both" {
		t.Fatalf("answer 0 = %+v, want the multi-select answer", a)
	}
	if a := got.res.Answers[1]; a.Selected == nil || len(a.Selected) != 0 || a.Text != "because" {
		t.Fatalf("answer 1 = %+v, want an empty non-nil selection and the free text", a)
	}
	if n := f.m.router.Pending(); n != 0 {
		t.Fatalf("pending after the ask answer = %d, want 0", n)
	}
}

// TestAskAnswerValidationIsStrict is TC-ASK-009: a wrong answer count, a missing
// or null field, a wrong JSON type and a payload that is not the response object
// are all errors (never a truncation, a padding or a panic), and the correct
// shape still succeeds.
func TestAskAnswerValidationIsStrict(t *testing.T) {
	bad := []struct {
		name    string
		payload string
	}{
		{"too few answers", `{"answers":[{"selected":[],"text":""}]}`},
		{"too many answers", `{"answers":[{"selected":[],"text":""},{"selected":[],"text":""},{"selected":[],"text":""}]}`},
		{"missing answers", `{}`},
		{"null answers", `{"answers":null}`},
		{"answers is not an array", `{"answers":"one"}`},
		{"missing selected", `{"answers":[{"text":""},{"selected":[],"text":""}]}`},
		{"null selected", `{"answers":[{"selected":null,"text":""},{"selected":[],"text":""}]}`},
		{"missing text", `{"answers":[{"selected":[]},{"selected":[],"text":""}]}`},
		{"null text", `{"answers":[{"selected":[],"text":null},{"selected":[],"text":""}]}`},
		{"selected has the wrong type", `{"answers":[{"selected":"prod","text":""},{"selected":[],"text":""}]}`},
		{"text has the wrong type", `{"answers":[{"selected":[],"text":5},{"selected":[],"text":""}]}`},
		{"payload is an array", `[]`},
		{"payload is a string", `"answers"`},
		{"empty result", ``},
		{"null result", `null`},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			lease := f.localLease()
			created := f.create(lease)
			sub, _ := f.m.Subscription(created.SubscriptionID)
			_, prompter := reverseSeams(t, f, 0)

			done := askAsync(context.Background(), prompter, testAskRequest())
			frame := nextRequestFrame(t, sub)
			respondAsk(t, f, lease, frame, json.RawMessage(tc.payload))

			got := awaitAsk(t, done)
			if got.err == nil {
				t.Fatalf("payload %s was accepted, want an error", tc.payload)
			}
			if len(got.res.Answers) != 0 {
				t.Fatalf("a rejected payload still produced %d answers, want none (no truncation/pad)", len(got.res.Answers))
			}
			if n := f.m.router.Pending(); n != 0 {
				t.Fatalf("pending after the rejected answer = %d, want 0", n)
			}
		})
	}

	t.Run("the exact shape succeeds", func(t *testing.T) {
		f := newFixture(t)
		lease := f.localLease()
		created := f.create(lease)
		sub, _ := f.m.Subscription(created.SubscriptionID)
		_, prompter := reverseSeams(t, f, 0)

		done := askAsync(context.Background(), prompter, testAskRequest())
		frame := nextRequestFrame(t, sub)
		if !respondAsk(t, f, lease, frame, json.RawMessage(`{"answers":[{"selected":["prod"],"text":""},{"selected":[],"text":"because"}]}`)) {
			t.Fatal("the well-formed answer was not accepted")
		}
		if got := awaitAsk(t, done); got.err != nil || len(got.res.Answers) != 2 {
			t.Fatalf("outcome = %+v (err %v), want two answers", got.res, got.err)
		}
	})
}

// ---------- first-open window, reconnect grace ----------

// TestFirstOpenWindowQueuesAndDeliversExactlyOnce is TC-ASK-007's first half: a
// request produced before the transport drains the subscription is queued in the
// first-open window and delivered exactly once when the stream opens.
func TestFirstOpenWindowQueuesAndDeliversExactlyOnce(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	sub, _ := f.m.Subscription(created.SubscriptionID)
	approver, _ := reverseSeams(t, f, 0)

	done := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	waitFor(t, func() bool { return f.m.router.Pending() == 1 && sub.queueLen() == 1 })
	if sub.Closed() {
		t.Fatalf("the subscription ended inside the first-open window (%s)", sub.CloseReason())
	}
	if n := f.m.router.Pending(); n != 1 {
		t.Fatalf("pending inside the first-open window = %d, want 1", n)
	}

	frame := nextRequestFrame(t, sub)
	if sub.Closed() {
		t.Fatalf("the subscription closed when the stream opened (%s)", sub.CloseReason())
	}
	// Delivered exactly once: the queue holds nothing else for this request.
	if extra := requestFrames(drainAvailable(t, sub)); len(extra) != 0 {
		t.Fatalf("the queued request was delivered %d extra time(s)", len(extra))
	}
	if !respondPermission(t, f, lease, frame, true, false) {
		t.Fatal("the answer was not accepted")
	}
	if got := awaitPerm(t, done); got.err != nil || !got.dec.Allow {
		t.Fatalf("decision = %+v (err %v), want allow", got.dec, got.err)
	}
}

// TestReconnectGraceQueuesAndResumesExactlyOnce is TC-ASK-007 / TC-PERM-034: a
// stream that broke keeps its control queue during the reconnect grace, the
// request queued in that window survives, and it is delivered exactly once when
// the stream resumes.
func TestReconnectGraceQueuesAndResumesExactlyOnce(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	sub, _ := f.m.Subscription(created.SubscriptionID)
	approver, _ := reverseSeams(t, f, 0)

	sub.MarkOpened()
	sub.Pause()

	done := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	waitFor(t, func() bool { return f.m.router.Pending() == 1 && sub.queueLen() == 1 })

	// Inside the grace nothing fails: the timeout keeps running but has not fired.
	f.clock.Advance(10 * time.Second)
	select {
	case got := <-done:
		t.Fatalf("the request failed inside the reconnect grace: %+v", got)
	default:
	}
	if sub.Closed() {
		t.Fatalf("the subscription ended inside the grace (%s)", sub.CloseReason())
	}

	sub.Resume()
	frame := nextRequestFrame(t, sub)
	if extra := requestFrames(drainAvailable(t, sub)); len(extra) != 0 {
		t.Fatalf("the resumed stream delivered the request %d extra time(s)", len(extra))
	}
	if !respondPermission(t, f, lease, frame, true, false) {
		t.Fatal("the answer was not accepted")
	}
	if got := awaitPerm(t, done); got.err != nil || !got.dec.Allow {
		t.Fatalf("decision = %+v (err %v), want allow", got.dec, got.err)
	}
}

// TestReconnectGraceExhaustionFailsPendingRequests is the other half of
// TC-ASK-007: once the grace runs out the subscription is removed and the
// pending request fails immediately — it is not left queued on a dead stream.
func TestReconnectGraceExhaustionFailsPendingRequests(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	sub, _ := f.m.Subscription(created.SubscriptionID)
	approver, prompter := reverseSeams(t, f, 0)

	sub.MarkOpened()
	sub.Pause()
	perm := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	waitFor(t, func() bool { return f.m.router.Pending() == 1 && sub.queueLen() == 1 })

	f.clock.Advance(31 * time.Second) // past the default 30s grace
	got := awaitPerm(t, perm)
	if got.err == nil || got.dec.Allow {
		t.Fatalf("permission outcome after the grace ran out = %+v (err %v), want fail-closed", got.dec, got.err)
	}
	if !strings.Contains(got.err.Error(), "control stream") {
		t.Fatalf("error after the grace ran out = %q, want it to name the control stream", got.err)
	}
	if n := f.m.router.Pending(); n != 0 {
		t.Fatalf("pending after the grace ran out = %d, want 0", n)
	}

	// A fresh subscription (a re-resume) delivers a new request: the new stream
	// is asked, the request arrives on it, and it is answerable.
	res := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: created.Session.ID, Mode: hostapi.ResumeModeOwner,
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(true),
	})
	if res.SubscriptionID == "" {
		t.Fatal("the re-resume returned no subscription")
	}
	newSub, ok := f.m.Subscription(res.SubscriptionID)
	if !ok {
		t.Fatal("the re-resume returned no live subscription")
	}
	ask := askAsync(context.Background(), prompter, testAskRequest())
	frame := nextRequestFrame(t, newSub)
	if frame.Method != hostapi.MethodAskRequest {
		t.Fatalf("request after the re-resume = %q, want %q", frame.Method, hostapi.MethodAskRequest)
	}
	if n := f.m.router.Pending(); n != 1 {
		t.Fatalf("pending while the ask waits on the new subscription = %d, want 1", n)
	}
	if extra := requestFrames(drainAvailable(t, newSub)); len(extra) != 0 {
		t.Fatalf("the new subscription delivered the ask %d extra time(s)", len(extra))
	}
	if !respondAsk(t, f, lease, frame, json.RawMessage(`{"answers":[{"selected":["prod"],"text":""},{"selected":[],"text":"because"}]}`)) {
		t.Fatal("the answer on the new subscription was not accepted")
	}
	if got := awaitAsk(t, ask); got.err != nil || len(got.res.Answers) != 2 {
		t.Fatalf("ask outcome after the re-resume = %+v (err %v), want two answers", got.res, got.err)
	}
	if n := f.m.router.Pending(); n != 0 {
		t.Fatalf("pending after the re-resume ask = %d, want 0", n)
	}
}

// TestRequestTimeoutFiresBeforeTheGraceExpires pins the §4.7 ordering rule: the
// request timeout is not paused by a broken stream, so it can end the request
// while the subscription is still inside its grace — and the subscription
// survives for the reconnect.
func TestRequestTimeoutFiresBeforeTheGraceExpires(t *testing.T) {
	f := newFixture(t, func(c *Config) { c.PermissionTimeout = 5 * time.Second })
	lease := f.localLease()
	created := f.create(lease)
	sub, _ := f.m.Subscription(created.SubscriptionID)
	approver, _ := reverseSeams(t, f, 0)

	sub.MarkOpened()
	sub.Pause()
	done := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	waitFor(t, func() bool { return f.m.router.Pending() == 1 && sub.queueLen() == 1 })

	f.clock.Advance(6 * time.Second) // past the 5s timeout, inside the 30s grace
	got := awaitPerm(t, done)
	if got.err == nil || !strings.Contains(got.err.Error(), "timed out") {
		t.Fatalf("outcome = %+v (err %v), want a timeout failure", got.dec, got.err)
	}
	if sub.Closed() {
		t.Fatalf("the request timeout removed the subscription (%s)", sub.CloseReason())
	}
	if n := f.m.router.Pending(); n != 0 {
		t.Fatalf("pending after the timeout = %d, want 0", n)
	}
}

// TestSubscriptionReplacementFailsPendingRequestsImmediately is TC-PERM-034's
// "订阅被替换 → 立即拒绝" case: a session.resume that replaces this lease's
// subscription fails the old subscription's pending request at once, and a late
// answer is ignored.
func TestSubscriptionReplacementFailsPendingRequestsImmediately(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	oldSub, _ := f.m.Subscription(created.SubscriptionID)
	approver, _ := reverseSeams(t, f, 0)

	done := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	oldFrame := nextRequestFrame(t, oldSub)

	res := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(0),
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(true),
	})
	if res.SubscriptionID == "" || res.SubscriptionID == created.SubscriptionID {
		t.Fatalf("resume returned subscription %q, want a replacement of %q", res.SubscriptionID, created.SubscriptionID)
	}

	got := awaitPerm(t, done)
	if got.err == nil || got.dec.Allow {
		t.Fatalf("permission outcome after the replacement = %+v (err %v), want fail-closed", got.dec, got.err)
	}
	if n := f.m.router.Pending(); n != 0 {
		t.Fatalf("pending after the replacement = %d, want 0", n)
	}
	// The replaced stream is told to resync, with the "replaced" reason.
	frame := nextFrame(t, oldSub)
	if frame.Event == nil || frame.Event.Type != hostapi.EventTypeResyncRequired {
		t.Fatalf("the replaced stream got %+v, want resync.required", frame)
	}
	var rd hostapi.WireResyncRequiredData
	eventData(t, frame.Event, &rd)
	if rd.Reason != hostapi.ResyncReplaced {
		t.Fatalf("resync reason = %q, want %q", rd.Reason, hostapi.ResyncReplaced)
	}
	if respondPermission(t, f, lease, oldFrame, true, true) {
		t.Fatal("a late answer to the replaced stream was accepted")
	}
}

// ---------- control queue bounds ----------

// TestControlQueueItemsCapRejectsThe65thReverseRequest is TC-PERM-034: the
// control queue holds 64 pending reverse requests; the 65th is rejected at once
// (permission denied + diagnostic), the 64 queued requests stay pending, are
// drained in order and remain answerable.
func TestControlQueueItemsCapRejectsThe65thReverseRequest(t *testing.T) {
	var (
		mu    sync.Mutex
		diags []string
	)
	f := newFixture(t, func(c *Config) {
		c.Diagf = func(format string, args ...any) {
			line := fmt.Sprintf(format, args...)
			mu.Lock()
			diags = append(diags, line)
			mu.Unlock()
		}
	})
	lease := f.localLease()
	created := f.create(lease)
	sub, _ := f.m.Subscription(created.SubscriptionID)
	approver, _ := reverseSeams(t, f, 0)

	const capItems = hostapi.DefaultControlQueueItems
	waiting := make([]<-chan permOutcome, 0, capItems)
	for i := 0; i < capItems; i++ {
		req := testPermissionRequest(f.cwd)
		req.CallID = fmt.Sprintf("call-%02d", i)
		waiting = append(waiting, approveAsync(context.Background(), approver, req))
		waitFor(t, func() bool { return f.m.router.Pending() == i+1 })
	}
	if n := f.m.router.Pending(); n != capItems {
		t.Fatalf("pending = %d, want %d", n, capItems)
	}
	if q := sub.queueLen(); q != capItems {
		t.Fatalf("queued control frames = %d, want %d", q, capItems)
	}

	// The 65th request is refused immediately: it neither evicts nor replaces a
	// queued pending request (§4.7).
	over := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	got := awaitPerm(t, over)
	if got.dec.Allow || got.err == nil {
		t.Fatalf("the 65th permission request = %+v (err %v), want an immediate fail-closed rejection", got.dec, got.err)
	}
	if !strings.Contains(got.err.Error(), "control queue is full") {
		t.Fatalf("65th request error = %q, want it to name the full control queue", got.err)
	}
	if n := f.m.router.Pending(); n != capItems {
		t.Fatalf("pending after the 65th request = %d, want %d (nothing may be evicted)", n, capItems)
	}
	if q := sub.queueLen(); q != capItems {
		t.Fatalf("queued control frames after the 65th request = %d, want %d", q, capItems)
	}
	mu.Lock()
	diagSeen := false
	for _, line := range diags {
		if strings.Contains(line, "control queue full") {
			diagSeen = true
		}
	}
	mu.Unlock()
	if !diagSeen {
		t.Fatalf("the rejected request wrote no diagnostic (got %v)", diags)
	}

	// The 64 queued requests are delivered in order and are all answerable.
	for i, ch := range waiting {
		frame := nextRequestFrame(t, sub)
		var params hostapi.WirePermissionRequest
		if err := json.Unmarshal(frame.Params, &params); err != nil {
			t.Fatalf("request %d params: %v", i, err)
		}
		if want := fmt.Sprintf("call-%02d", i); params.CallID != want {
			t.Fatalf("request %d callId = %q, want %q (queue order)", i, params.CallID, want)
		}
		if !respondPermission(t, f, lease, frame, true, false) {
			t.Fatalf("request %d answer was not accepted", i)
		}
		if got := awaitPerm(t, ch); got.err != nil || !got.dec.Allow {
			t.Fatalf("request %d outcome = %+v (err %v), want allow", i, got.dec, got.err)
		}
	}
	if n := f.m.router.Pending(); n != 0 {
		t.Fatalf("pending after answering all 64 = %d, want 0", n)
	}
}

// TestControlQueueBytesCapRejectsNewRequestsAndKeepsPending is the byte-budget
// half of TC-PERM-034: an oversized request is rejected rather than evicting a
// queued one, and when a control notification cannot fit beside queued requests
// the notification is dropped instead of the subscription being removed or the
// requests evicted.
func TestControlQueueBytesCapRejectsNewRequestsAndKeepsPending(t *testing.T) {
	const budget = 1500
	f := newFixture(t, func(c *Config) { c.ControlQueueBytes = budget })
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	sub, _ := f.m.Subscription(created.SubscriptionID)
	approver, _ := reverseSeams(t, f, 0)

	// A long summary makes one frame roughly half the budget, so exactly one
	// permission request fits and a second cannot (the exact size still depends
	// on the session id and cwd, which the assertions below check).
	longReq := agenthost.PermissionRequest{
		CallID:       "call-long",
		ToolName:     "bash",
		InputPreview: "command: " + strings.Repeat("x", 400),
		Cwd:          f.cwd,
	}
	first := approveAsync(context.Background(), approver, longReq)
	frame := nextRequestFrame(t, sub)
	if got := f.m.router.Pending(); got != 1 {
		t.Fatalf("pending while the first request waits = %d, want 1", got)
	}
	if !respondPermission(t, f, lease, frame, true, false) {
		t.Fatal("the first answer was not accepted")
	}
	if got := awaitPerm(t, first); got.err != nil || !got.dec.Allow {
		t.Fatalf("first outcome = %+v (err %v), want allow", got.dec, got.err)
	}

	// One queued request fits; a second of the same shape does not.
	queued := approveAsync(context.Background(), approver, longReq)
	waitFor(t, func() bool { return f.m.router.Pending() == 1 && sub.queueLen() == 1 })
	_, _, queuedBytes, _ := subQueueStats(sub)
	if queuedBytes == 0 || queuedBytes > budget {
		t.Fatalf("the queued request frame accounts %d bytes, want 0 < n <= %d", queuedBytes, budget)
	}
	if 2*queuedBytes <= budget {
		t.Fatalf("two frames of %d bytes would fit the %d-byte budget: the test cannot exercise the rejection", queuedBytes, budget)
	}
	over := approveAsync(context.Background(), approver, longReq)
	got := awaitPerm(t, over)
	if got.err == nil || got.dec.Allow {
		t.Fatalf("the over-budget request = %+v (err %v), want an immediate rejection", got.dec, got.err)
	}
	if !strings.Contains(got.err.Error(), "control queue is full") {
		t.Fatalf("over-budget error = %q, want it to name the full control queue", got.err)
	}
	if n := f.m.router.Pending(); n != 1 {
		t.Fatalf("pending after the over-budget request = %d, want 1 (the queued request must survive)", n)
	}
	if _, _, after, _ := subQueueStats(sub); after > budget {
		t.Fatalf("control queue holds %d bytes, over the %d-byte bound", after, budget)
	}

	// A control notification that cannot fit beside the queued request is
	// dropped: it never evicts the request and never removes the subscription.
	hub := liveSession(t, f, id).hub
	for rev := 1; rev <= 8; rev++ {
		hub.publishControl(controlFrameOfSize(t, id, rev, 200))
	}
	if got := hub.SubCount(); got != 1 {
		t.Fatalf("hub holds %d subscriptions, want 1: a notification must never evict a pending request", got)
	}
	if sub.Closed() {
		t.Fatalf("the subscription ended (%s) when a notification did not fit", sub.CloseReason())
	}
	if _, _, after, _ := subQueueStats(sub); after > budget {
		t.Fatalf("control queue holds %d bytes after the notification burst, over the %d-byte bound", after, budget)
	}
	if n := f.m.router.Pending(); n != 1 {
		t.Fatalf("pending after the notification burst = %d, want 1", n)
	}
	held := nextRequestFrame(t, sub)
	if !respondPermission(t, f, lease, held, true, false) {
		t.Fatal("the request held through the notification burst was not answerable")
	}
	if got := awaitPerm(t, queued); got.err != nil || !got.dec.Allow {
		t.Fatalf("held outcome = %+v (err %v), want allow", got.dec, got.err)
	}
}

// TestControlItemCapCountsRequestsNotNotifications pins the §4.7 rule that the
// control queue item cap is counted in pending reverse requests ("条数按
// pending 反向量计"): a queue full of state.changed notifications cannot crowd
// out a permission request, and only the 65th pending reverse request is
// rejected — with the 64 queued requests kept alive.
func TestControlItemCapCountsRequestsNotNotifications(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	sub, _ := f.m.Subscription(created.SubscriptionID)
	hub := liveSession(t, f, id).hub
	approver, _ := reverseSeams(t, f, 0)

	const capItems = hostapi.DefaultControlQueueItems
	for rev := 1; rev <= capItems; rev++ {
		hub.publishControl(controlFrameOfSize(t, id, rev, 200))
	}
	if queued, control, _, _ := subQueueStats(sub); queued != capItems || control != capItems {
		t.Fatalf("queued notifications = %d (control %d), want %d", queued, control, capItems)
	}

	// The control queue is full of notifications, yet a permission request is
	// still admitted, delivered and answerable.
	perm := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	waitFor(t, func() bool { return f.m.router.Pending() == 1 })
	frame := nextRequestFrame(t, sub)
	if frame.Method != hostapi.MethodPermissionRequest {
		t.Fatalf("request method = %q, want %q", frame.Method, hostapi.MethodPermissionRequest)
	}
	if !respondPermission(t, f, lease, frame, true, false) {
		t.Fatal("the answer to the request amid notifications was not accepted")
	}
	if got := awaitPerm(t, perm); got.err != nil || !got.dec.Allow {
		t.Fatalf("outcome = %+v (err %v), want allow", got.dec, got.err)
	}
	if n := f.m.router.Pending(); n != 0 {
		t.Fatalf("pending after the answer = %d, want 0", n)
	}

	// 64 pending reverse requests fill the item cap; the 65th is still rejected
	// and none of the 64 is evicted.
	waiting := make([]<-chan permOutcome, 0, capItems)
	for i := 0; i < capItems; i++ {
		req := testPermissionRequest(f.cwd)
		req.CallID = fmt.Sprintf("item-cap-%02d", i)
		waiting = append(waiting, approveAsync(context.Background(), approver, req))
		waitFor(t, func() bool { return f.m.router.Pending() == i+1 })
	}
	over := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	got := awaitPerm(t, over)
	if got.err == nil || got.dec.Allow {
		t.Fatalf("the 65th reverse request = %+v (err %v), want an immediate rejection", got.dec, got.err)
	}
	if !strings.Contains(got.err.Error(), "control queue is full") {
		t.Fatalf("65th request error = %q, want it to name the full control queue", got.err)
	}
	if n := f.m.router.Pending(); n != capItems {
		t.Fatalf("pending after the 65th request = %d, want %d", n, capItems)
	}
	if n := subRequestCount(sub); n != capItems {
		t.Fatalf("queued reverse-request counter after the 65th request = %d, want %d", n, capItems)
	}
	for i, ch := range waiting {
		frame := nextRequestFrame(t, sub)
		if !respondPermission(t, f, lease, frame, true, false) {
			t.Fatalf("request %d answer was not accepted", i)
		}
		if got := awaitPerm(t, ch); got.err != nil || !got.dec.Allow {
			t.Fatalf("request %d outcome = %+v (err %v), want allow", i, got.dec, got.err)
		}
	}
	if n := f.m.router.Pending(); n != 0 {
		t.Fatalf("pending after answering all %d requests = %d, want 0", capItems, n)
	}
	if n := subRequestCount(sub); n != 0 {
		t.Fatalf("queued reverse-request counter after answering all %d requests = %d, want 0", capItems, n)
	}
}

// TestStaleQueuedRequestFrameIsNotDelivered pins the dequeue filter: a reverse
// request whose pending row failed while its frame was still queued (here a
// timeout before the transport drained) is skipped instead of being shown to the
// client as a dead prompt, while a live queued request is still delivered once.
func TestStaleQueuedRequestFrameIsNotDelivered(t *testing.T) {
	f := newFixture(t, func(c *Config) { c.PermissionTimeout = 2 * time.Second })
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	sub, _ := f.m.Subscription(created.SubscriptionID)
	hub := liveSession(t, f, id).hub
	approver, _ := reverseSeams(t, f, 0)

	// Queue one request and fail it via timeout before the stream is drained.
	first := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	waitFor(t, func() bool { return f.m.router.Pending() == 1 && sub.queueLen() == 1 })
	f.clock.Advance(3 * time.Second)
	if got := awaitPerm(t, first); got.err == nil || got.dec.Allow {
		t.Fatalf("outcome after the timeout = %+v (err %v), want fail-closed", got.dec, got.err)
	}
	if n := f.m.router.Pending(); n != 0 {
		t.Fatalf("pending after the timeout = %d, want 0", n)
	}

	// The dead request frame is skipped: the only frame the client sees is the
	// control notification queued after it.
	hub.publishControl(controlFrameOfSize(t, id, 1, 200))
	frames := drainAvailable(t, sub)
	if dead := requestFrames(frames); len(dead) != 0 {
		t.Fatalf("the client was offered %d dead request frame(s), want none", len(dead))
	}
	if len(frames) != 1 || frames[0].Event == nil || frames[0].Event.Type != hostapi.EventTypeStateChanged {
		t.Fatalf("frames after the dead request = %v, want only the control notification", eventTypes(frames))
	}
	if queued, control, controlBytes, totalBytes := subQueueStats(sub); queued != 0 || control != 0 || controlBytes != 0 || totalBytes != 0 {
		t.Fatalf("drained queue still accounts queued=%d control=%d controlBytes=%d bytes=%d, want all 0",
			queued, control, controlBytes, totalBytes)
	}
	if n := subRequestCount(sub); n != 0 {
		t.Fatalf("queued reverse-request counter after skipping the stale frame = %d, want 0", n)
	}

	// A live queued request is still delivered exactly once and answered.
	live := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	waitFor(t, func() bool { return f.m.router.Pending() == 1 && sub.queueLen() == 1 })
	frame := nextRequestFrame(t, sub)
	if !respondPermission(t, f, lease, frame, true, false) {
		t.Fatal("the live queued request's answer was not accepted")
	}
	if got := awaitPerm(t, live); got.err != nil || !got.dec.Allow {
		t.Fatalf("live queued request outcome = %+v (err %v), want allow", got.dec, got.err)
	}
}

// TestRequestLiveTreatsMalformedIDsAsStale pins the id parsing of the dequeue
// filter: a frame whose id is not a JSON string, is not valid JSON, lacks the
// server "srv-" prefix, or names no pending row is stale, while a live pending
// request id is live.
func TestRequestLiveTreatsMalformedIDsAsStale(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	sub, _ := f.m.Subscription(created.SubscriptionID)
	approver, _ := reverseSeams(t, f, 0)

	for _, tc := range []struct {
		name string
		id   string
	}{
		{"not valid JSON", `{`},
		{"non-string id", `123`},
		{"null id", `null`},
		{"empty string", `""`},
		{"bare prefix", `"srv-"`},
		{"client-style id without prefix", `"req-1"`},
		{"unknown server id", `"srv-unknown"`},
	} {
		req := &hostapi.Request{JSONRPC: "2.0", ID: json.RawMessage(tc.id), Method: hostapi.MethodPermissionRequest}
		if sub.requestLive(req) {
			t.Errorf("%s: requestLive = true, want false (treated as stale)", tc.name)
		}
	}

	// A pending request's own id is live.
	live := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	waitFor(t, func() bool { return f.m.router.Pending() == 1 && sub.queueLen() == 1 })
	rid := solePendingRequestID(t, f.m.router)
	liveID, err := json.Marshal(hostapi.ServerRequestID(rid))
	if err != nil {
		t.Fatalf("marshal live srv- id: %v", err)
	}
	if req := (&hostapi.Request{JSONRPC: "2.0", ID: liveID, Method: hostapi.MethodPermissionRequest}); !sub.requestLive(req) {
		t.Fatal("requestLive = false for the pending request's own id, want true")
	}

	frame := nextRequestFrame(t, sub)
	if !respondPermission(t, f, lease, frame, true, false) {
		t.Fatal("the pending request's answer was not accepted")
	}
	if got := awaitPerm(t, live); got.err != nil || !got.dec.Allow {
		t.Fatalf("pending outcome = %+v (err %v), want allow", got.dec, got.err)
	}
	// Once answered, the same id is stale.
	if req := (&hostapi.Request{JSONRPC: "2.0", ID: liveID, Method: hostapi.MethodPermissionRequest}); sub.requestLive(req) {
		t.Fatal("requestLive = true for an answered request id, want false")
	}
}

// TestStaleFirstFrameEndsFirstOpenWindow pins N1: dequeuing a stale request
// frame is still a dequeue, so the stream counts as opened and is not expired
// by the subTTL first-open window afterwards.
func TestStaleFirstFrameEndsFirstOpenWindow(t *testing.T) {
	limits := hostapi.DefaultLimits()
	limits.SubTTLMs = 10_000
	f := newFixture(t, func(c *Config) {
		c.Limits = limits
		c.PermissionTimeout = time.Second
	})
	lease := f.localLease()
	created := f.create(lease)
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("create returned no live subscription")
	}
	approver, _ := reverseSeams(t, f, 0)

	// Queue one request, fail it by timeout while its frame stays queued, so the
	// very first frame the transport dequeues is stale.
	first := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	waitFor(t, func() bool { return f.m.router.Pending() == 1 && sub.queueLen() == 1 })
	f.clock.Advance(2 * time.Second)
	if got := awaitPerm(t, first); got.err == nil || got.dec.Allow {
		t.Fatalf("outcome after the timeout = %+v (err %v), want fail-closed", got.dec, got.err)
	}
	if frames := drainAvailable(t, sub); len(frames) != 0 {
		t.Fatalf("frames after skipping the stale request = %v, want none", eventTypes(frames))
	}

	// Past the original first-open window the subscription must still be live.
	f.clock.Advance(9 * time.Second)
	if sub.Closed() {
		t.Fatalf("the subscription closed with %q after the stale first frame, want it opened and kept", sub.CloseReason())
	}
	if _, ok := f.m.Subscription(created.SubscriptionID); !ok {
		t.Fatal("the subscription expired with the first-open window after a stale first frame")
	}
}

// ---------- concurrency ----------

// TestPendingReverseRequestsDoNotBlockOtherCallsOrEvents is TC-CONC-018 with the
// real routing live: while a permission request and an ask wait on the owner's
// control stream, session.state, session.history, another session's prompt and
// the event stream are all served promptly, and the pending requests are still
// answerable afterwards.
func TestPendingReverseRequestsDoNotBlockOtherCallsOrEvents(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	sub, _ := f.m.Subscription(created.SubscriptionID)
	host := hostAt(t, f, 0)
	other := f.localLease()
	otherSession := f.create(other)
	approver, prompter := reverseSeams(t, f, 0)

	perm := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	permFrame := nextRequestFrame(t, sub)
	ask := askAsync(context.Background(), prompter, testAskRequest())
	askFrame := nextRequestFrame(t, sub)
	if n := f.m.router.Pending(); n != 2 {
		t.Fatalf("pending = %d, want 2", n)
	}

	done := make(chan error, 1)
	go func() {
		for _, c := range []struct {
			lease  string
			method string
			params any
		}{
			{lease, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: id}},
			{lease, hostapi.MethodSessionHistory, hostapi.WireSessionHistoryParams{SessionID: id, LimitMessages: 5}},
			{other, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
				SessionID: otherSession.Session.ID, Text: "other session", ClientPromptID: "p-other",
			}},
		} {
			if _, err := f.call(c.lease, c.method, c.params); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("an RPC failed while two reverse requests were pending: %v", err)
		}
	case <-time.After(frameTimeout):
		t.Fatal("two pending reverse requests blocked another RPC")
	}
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: "still flowing"})
	if sessionSeq(f, id) != 1 {
		t.Fatalf("events did not flow while reverse requests were pending (seq=%d)", sessionSeq(f, id))
	}

	if !respondPermission(t, f, lease, permFrame, true, false) {
		t.Fatal("the permission answer was not accepted")
	}
	if got := awaitPerm(t, perm); got.err != nil || !got.dec.Allow {
		t.Fatalf("permission outcome = %+v (err %v), want allow", got.dec, got.err)
	}
	if !respondAsk(t, f, lease, askFrame, json.RawMessage(`{"answers":[{"selected":["prod"],"text":""},{"selected":[],"text":"now"}]}`)) {
		t.Fatal("the ask answer was not accepted")
	}
	if got := awaitAsk(t, ask); got.err != nil || len(got.res.Answers) != 2 {
		t.Fatalf("ask outcome = %+v (err %v), want two answers", got.res, got.err)
	}
	if n := f.m.router.Pending(); n != 0 {
		t.Fatalf("pending after the answers = %d, want 0", n)
	}
}

// TestFirstDecisionWinsOnAnswerCancelRace pins the §4.7 "first decision wins"
// rule under -race: when the owner's answer races the caller's cancellation, the
// waiter must return the answer whenever the resolver reported true, and the
// failure whenever it reported false. Before the fix a cancellation that lost
// the pending-row race could return "cancelled" after ResolveResponse already
// reported true, discarding the accepted answer.
func TestFirstDecisionWinsOnAnswerCancelRace(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	sub, _ := f.m.Subscription(created.SubscriptionID)
	approver, prompter := reverseSeams(t, f, 0)

	const iterations = 100
	allow := json.RawMessage(`{"allow":true}`)
	answer := json.RawMessage(`{"answers":[{"selected":["prod"],"text":""},{"selected":[],"text":"now"}]}`)

	t.Run("permission", func(t *testing.T) {
		for i := 0; i < iterations; i++ {
			ctx, cancel := context.WithCancel(context.Background())
			done := approveAsync(ctx, approver, testPermissionRequest(f.cwd))
			waitFor(t, func() bool { return f.m.router.Pending() == 1 })
			resp := reverseResponse(t, solePendingRequestID(t, f.m.router), allow)
			resolved := raceCancelAndResolve(cancel, func() bool {
				return f.m.ResolveResponse(lease, resp)
			}, i)
			got := awaitPerm(t, done)
			cancel()
			// The frame queued for this request is now stale either way; drain
			// it the way a transport would so the control queue is released.
			drainAvailable(t, sub)
			if resolved {
				if got.err != nil || !got.dec.Allow {
					t.Fatalf("iteration %d: ResolveResponse reported true but the waiter returned %+v (err %v)", i, got.dec, got.err)
				}
			} else if got.err == nil || got.dec.Allow {
				t.Fatalf("iteration %d: ResolveResponse reported false but the waiter returned %+v (err %v)", i, got.dec, got.err)
			}
			if n := f.m.router.Pending(); n != 0 {
				t.Fatalf("iteration %d: pending after the race = %d, want 0", i, n)
			}
		}
	})

	t.Run("ask", func(t *testing.T) {
		for i := 0; i < iterations; i++ {
			ctx, cancel := context.WithCancel(context.Background())
			done := askAsync(ctx, prompter, testAskRequest())
			waitFor(t, func() bool { return f.m.router.Pending() == 1 })
			resp := reverseResponse(t, solePendingRequestID(t, f.m.router), answer)
			resolved := raceCancelAndResolve(cancel, func() bool {
				return f.m.ResolveResponse(lease, resp)
			}, i)
			got := awaitAsk(t, done)
			cancel()
			drainAvailable(t, sub)
			if resolved {
				if got.err != nil || len(got.res.Answers) != 2 {
					t.Fatalf("iteration %d: ResolveResponse reported true but the waiter returned %+v (err %v)", i, got.res, got.err)
				}
			} else if got.err == nil || len(got.res.Answers) != 0 {
				t.Fatalf("iteration %d: ResolveResponse reported false but the waiter returned %+v (err %v)", i, got.res, got.err)
			}
			if n := f.m.router.Pending(); n != 0 {
				t.Fatalf("iteration %d: pending after the race = %d, want 0", i, n)
			}
		}
	})
}

// TestFirstDecisionWinsOnTimeoutRace pins the other two races of §4.7: the
// clock-driven timeout competing with an accepted answer, and with the caller's
// cancellation. Whichever path removes the row first decides, and the other
// reports that outcome.
func TestFirstDecisionWinsOnTimeoutRace(t *testing.T) {
	const (
		iterations = 30
		wait       = 100 * time.Millisecond
		advance    = 200 * time.Millisecond
	)
	f := newFixture(t, func(c *Config) {
		c.PermissionTimeout = wait
		c.AskTimeout = wait
	})
	lease := f.localLease()
	created := f.create(lease)
	sub, _ := f.m.Subscription(created.SubscriptionID)
	approver, _ := reverseSeams(t, f, 0)
	allow := json.RawMessage(`{"allow":true}`)

	t.Run("answer vs timeout", func(t *testing.T) {
		for i := 0; i < iterations; i++ {
			done := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
			waitFor(t, func() bool { return f.m.router.Pending() == 1 })
			// Give waitReverse a moment to arm its clock timer before the clock
			// moves; the assertions hold either way, this only makes the race
			// meaningful.
			time.Sleep(time.Millisecond)
			resp := reverseResponse(t, solePendingRequestID(t, f.m.router), allow)
			var resolved bool
			if i%2 == 0 {
				advanced := make(chan struct{})
				go func() {
					f.clock.Advance(advance)
					close(advanced)
				}()
				resolved = f.m.ResolveResponse(lease, resp)
				<-advanced
			} else {
				res := make(chan bool, 1)
				go func() { res <- f.m.ResolveResponse(lease, resp) }()
				f.clock.Advance(advance)
				resolved = <-res
			}
			got := awaitPerm(t, done)
			drainAvailable(t, sub)
			if resolved {
				if got.err != nil || !got.dec.Allow {
					t.Fatalf("iteration %d: ResolveResponse reported true but the waiter returned %+v (err %v)", i, got.dec, got.err)
				}
			} else {
				if got.err == nil || got.dec.Allow {
					t.Fatalf("iteration %d: ResolveResponse reported false but the waiter returned %+v (err %v)", i, got.dec, got.err)
				}
				if !strings.Contains(got.err.Error(), "timed out") {
					t.Fatalf("iteration %d: losing the timeout race reported %q, want the timeout failure", i, got.err)
				}
			}
			if n := f.m.router.Pending(); n != 0 {
				t.Fatalf("iteration %d: pending after the race = %d, want 0", i, n)
			}
		}
	})

	t.Run("cancel vs timeout", func(t *testing.T) {
		for i := 0; i < iterations; i++ {
			ctx, cancel := context.WithCancel(context.Background())
			done := approveAsync(ctx, approver, testPermissionRequest(f.cwd))
			waitFor(t, func() bool { return f.m.router.Pending() == 1 })
			time.Sleep(time.Millisecond)
			if i%2 == 0 {
				advanced := make(chan struct{})
				go func() {
					f.clock.Advance(advance)
					close(advanced)
				}()
				cancel()
				<-advanced
			} else {
				go cancel()
				f.clock.Advance(advance)
			}
			got := awaitPerm(t, done)
			cancel()
			drainAvailable(t, sub)
			if got.err == nil || got.dec.Allow {
				t.Fatalf("iteration %d: the waiter returned %+v, want a fail-closed failure", i, got.dec)
			}
			if msg := got.err.Error(); !strings.Contains(msg, "timed out") && !strings.Contains(msg, "cancelled") {
				t.Fatalf("iteration %d: error %q, want the timeout or cancellation failure", i, msg)
			}
			if n := f.m.router.Pending(); n != 0 {
				t.Fatalf("iteration %d: pending after the race = %d, want 0", i, n)
			}
		}
	})
}

// ---------- text safety ----------

// TestPermissionFailureTextIsActionableAndSecretFree is TC-PERM-022 at the
// manager: every failure reason the approver can report is readable, names the
// actionable ways out (TUI / /trust / --approve), stays short and never carries a
// token, a stack trace or a path outside the session cwd.
func TestPermissionFailureTextIsActionableAndSecretFree(t *testing.T) {
	reasons := []string{
		"no-owner", "no-control-stream", "queue-full", "timeout", "cancelled",
		"invalid-response", "rejected", "detached", "replaced", "overflow",
		"lease-released", "released", "expired", "closed", "shutdown", "idle-expired",
		"unreachable", "some-future-reason",
	}
	forbidden := []string{"goroutine", "stack", ".go:", "Bearer", "token=", "/etc/passwd", "/root/", "secret"}
	for _, reason := range reasons {
		msg := permissionFailureError(reason).Error()
		for _, want := range []string{"TUI", "/trust", "--approve"} {
			if !strings.Contains(msg, want) {
				t.Errorf("reason %q: message %q is missing the actionable %q", reason, msg, want)
			}
		}
		if len(msg) > 300 {
			t.Errorf("reason %q: message is %d bytes, want a bounded line", reason, len(msg))
		}
		for _, bad := range forbidden {
			if strings.Contains(msg, bad) {
				t.Errorf("reason %q: message %q leaks %q", reason, msg, bad)
			}
		}
	}

	// The bounded ask/response texts stay single-line and leak-free too.
	for _, reason := range []string{"invalid-response", "rejected", "cancelled", "timeout"} {
		err := &reverseFailure{reason: reason, detail: "expected 2 answers, got 1"}
		if msg := err.Error(); len(msg) > 200 || strings.Contains(msg, "\n") {
			t.Errorf("ask failure %q: message %q, want one bounded line", reason, msg)
		}
	}
}

// ---------- acceptance review fixes ----------

// TestPrompterWithoutOwnerFailsClosed pins the nil-owner guard: a prompter built
// without an owner lookup fails closed instead of panicking, exactly like the
// approver's ownerOrNil guard.
func TestPrompterWithoutOwnerFailsClosed(t *testing.T) {
	f := newFixture(t)
	p := &prompter{m: f.m, sessionID: "s-no-owner"}
	res, err := p.Ask(context.Background(), testAskRequest())
	if err == nil {
		t.Fatalf("a prompter without an owner returned %+v, want a fail-closed error", res)
	}
	if !strings.Contains(err.Error(), "no client owns this session") {
		t.Fatalf("prompter error = %q, want the bounded no-owner text", err)
	}
	if len(res.Answers) != 0 {
		t.Fatalf("a failed ask returned %d answers, want none", len(res.Answers))
	}
}

// TestPermissionMalformedResponseCarriesGuidance pins the TC-PERM-022 half the
// approval seam used to miss: a malformed operator response is decoded through
// approveViaRouter and keeps the actionable guidance in the model-visible error,
// bounded and secret-free like every other non-operator-deny permission failure.
func TestPermissionMalformedResponseCarriesGuidance(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	sub, _ := f.m.Subscription(created.SubscriptionID)
	approver, _ := reverseSeams(t, f, 0)

	done := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	frame := nextRequestFrame(t, sub)
	if !f.m.ResolveResponse(lease, &hostapi.Response{ID: frame.ID, Result: json.RawMessage(`{"not":"an allow"}`)}) {
		t.Fatal("the malformed response was not accepted as the first answer")
	}
	got := awaitPerm(t, done)
	if got.err == nil || got.dec.Allow {
		t.Fatalf("malformed response outcome = %+v (err %v), want fail-closed with an error", got.dec, got.err)
	}
	msg := got.err.Error()
	if !strings.Contains(msg, "malformed") {
		t.Fatalf("malformed response error = %q, want it to name the malformed response", msg)
	}
	for _, want := range []string{"TUI", "/trust", "--approve"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("malformed response error = %q, missing the actionable guidance %q", msg, want)
		}
	}
	if len(msg) > 300 || strings.Contains(msg, "\n") {
		t.Fatalf("malformed response error = %q, want one bounded line", msg)
	}
	for _, bad := range []string{"goroutine", ".go:", "Bearer", "token="} {
		if strings.Contains(msg, bad) {
			t.Fatalf("malformed response error = %q leaks %q", msg, bad)
		}
	}
}

// TestResolveResponseEpochSeam pins the transport-facing epoch form (§4.7): a
// response with the wrong epoch is ignored and the row stays pending, the
// matching epoch settles it, and the epoch-less ResolveResponse keeps working
// for a transport that carries no epoch.
func TestResolveResponseEpochSeam(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	sub, _ := f.m.Subscription(created.SubscriptionID)
	approver, _ := reverseSeams(t, f, 0)
	allow := json.RawMessage(`{"allow":true}`)

	done := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	frame := nextRequestFrame(t, sub)
	if f.m.ResolveResponseEpoch(lease, "e-not-this-epoch", &hostapi.Response{ID: frame.ID, Result: allow}) {
		t.Fatal("ResolveResponseEpoch accepted a response from another epoch")
	}
	if n := f.m.router.Pending(); n != 1 {
		t.Fatalf("pending after the wrong-epoch response = %d, want 1", n)
	}
	// The request's own epoch settles it through the transport seam.
	epoch := liveSession(t, f, created.Session.ID).Epoch()
	if epoch == "" {
		t.Fatal("the live session carries no epoch")
	}
	if !f.m.ResolveResponseEpoch(lease, epoch, &hostapi.Response{ID: frame.ID, Result: allow}) {
		t.Fatal("ResolveResponseEpoch rejected the matching epoch")
	}
	if got := awaitPerm(t, done); got.err != nil || !got.dec.Allow {
		t.Fatalf("epoch-bound answer outcome = %+v (err %v), want allow", got.dec, got.err)
	}

	// The epoch-less form still settles a fresh request.
	second := approveAsync(context.Background(), approver, testPermissionRequest(f.cwd))
	frame = nextRequestFrame(t, sub)
	if !f.m.ResolveResponse(lease, &hostapi.Response{ID: frame.ID, Result: allow}) {
		t.Fatal("ResolveResponse rejected the owner's answer")
	}
	if got := awaitPerm(t, second); got.err != nil || !got.dec.Allow {
		t.Fatalf("epoch-less answer outcome = %+v (err %v), want allow", got.dec, got.err)
	}
	if n := f.m.router.Pending(); n != 0 {
		t.Fatalf("pending after both answers = %d, want 0", n)
	}
}
