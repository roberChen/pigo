// This file holds the hostmanager contract tests: event sequencing and replay,
// the attach/history/partial atomic handoff, subscription overflow, ownership
// and policy transitions, the cwd/invoke allowlists, idempotency and close.
package hostmanager

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/trust"
)

// ---------- fake clock ----------

type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

type fakeTimer struct {
	clock    *fakeClock
	deadline time.Time
	fn       func()
	stopped  bool
	fired    bool
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Unix(1700000000, 0).UTC()}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) AfterFunc(d time.Duration, fn func()) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{clock: c, deadline: c.now.Add(d), fn: fn}
	c.timers = append(c.timers, t)
	return t
}

// Advance moves the clock and fires every timer whose deadline passed.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	due := make([]*fakeTimer, 0, len(c.timers))
	kept := c.timers[:0]
	for _, t := range c.timers {
		if t.stopped || t.fired {
			continue
		}
		if !t.deadline.After(c.now) {
			t.fired = true
			due = append(due, t)
			continue
		}
		kept = append(kept, t)
	}
	c.timers = kept
	c.mu.Unlock()
	for _, t := range due {
		t.fn()
	}
}

func (t *fakeTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	was := !t.stopped && !t.fired
	t.stopped = true
	return was
}

func (t *fakeTimer) Reset(d time.Duration) bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	was := !t.stopped && !t.fired
	t.deadline = t.clock.now.Add(d)
	t.stopped = false
	t.fired = false
	return was
}

// ---------- fake factory ----------

type fakeFactory struct {
	mu    sync.Mutex
	hosts []*fakeHost
	cfgs  []SessionConfig
	// next builds the host for one session; nil builds the default fake.
	next func(cfg SessionConfig) (*fakeHost, error)
}

func (f *fakeFactory) NewSession(ctx context.Context, cfg SessionConfig) (agenthost.Host, error) {
	f.mu.Lock()
	f.cfgs = append(f.cfgs, cfg)
	next := f.next
	f.mu.Unlock()
	var (
		h   *fakeHost
		err error
	)
	if next != nil {
		h, err = next(cfg)
	} else {
		h = newFakeHost(cfg.Cwd)
	}
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.hosts = append(f.hosts, h)
	f.mu.Unlock()
	return h, nil
}

func (f *fakeFactory) last() *fakeHost {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.hosts) == 0 {
		return nil
	}
	return f.hosts[len(f.hosts)-1]
}

func (f *fakeFactory) lastConfig() SessionConfig {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.cfgs) == 0 {
		return SessionConfig{}
	}
	return f.cfgs[len(f.cfgs)-1]
}

// setNext installs the per-session host builder (or failure) the factory runs
// for every subsequent NewSession.
func (f *fakeFactory) setNext(fn func(cfg SessionConfig) (*fakeHost, error)) {
	f.mu.Lock()
	f.next = fn
	f.mu.Unlock()
}

func (f *fakeFactory) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.hosts)
}

// configs returns every SessionConfig the factory has been handed, in order.
func (f *fakeFactory) configs() []SessionConfig {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]SessionConfig(nil), f.cfgs...)
}

// testTrust returns a private trust manager under a temporary directory, so no
// manager test ever reads or writes the developer's ~/.pigo/trust.json
// (AGENTS.md testing note). newFixture installs one in Config.Trust by default.
func testTrust(t *testing.T) *trust.Manager {
	t.Helper()
	mgr, err := trust.NewManager(filepath.Join(t.TempDir(), "trust.json"))
	if err != nil {
		t.Fatalf("trust.NewManager: %v", err)
	}
	return mgr
}

// ---------- harness ----------

type fixture struct {
	t       *testing.T
	m       *Manager
	factory *fakeFactory
	clock   *fakeClock
	cwd     string
}

func newFixture(t *testing.T, mutate ...func(*Config)) *fixture {
	t.Helper()
	clock := newFakeClock()
	cwd := t.TempDir()
	factory := &fakeFactory{}
	cfg := Config{
		SessionsDir:   t.TempDir(),
		Trust:         testTrust(t),
		Factory:       factory,
		Clock:         clock,
		StartupCwd:    cwd,
		Limits:        hostapi.DefaultLimits(),
		SweepInterval: time.Hour,
		StateDebounce: 10 * time.Millisecond,
		Diagf:         func(string, ...any) {},
	}
	for _, fn := range mutate {
		fn(&cfg)
	}
	m, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	f := &fixture{t: t, m: m, factory: factory, clock: clock, cwd: cwd}
	// Every session's pump goroutine ends with the host's event channel, so the
	// fixture shuts the manager down to keep the race detector's goroutine
	// accounting clean.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		f.m.Shutdown(ctx, hostapi.ShutdownReasonShutdown)
	})
	return f
}

// localLease runs hello for a local socket principal and returns its lease id.
func (f *fixture) localLease() string {
	f.t.Helper()
	return f.hello(f.m.NewLocalPrincipal("conn-" + newID(4)))
}

func (f *fixture) hello(p *Principal) string {
	f.t.Helper()
	res, err := f.m.Hello(p, hostapi.WireHelloParams{Version: hostapi.Version})
	if err != nil {
		f.t.Fatalf("Hello: %v", err)
	}
	return res.LeaseID
}

func (f *fixture) call(leaseID, method string, params any) (any, error) {
	f.t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		f.t.Fatalf("marshal params: %v", err)
	}
	return f.m.Call(context.Background(), leaseID, method, raw)
}

func (f *fixture) mustCall(leaseID, method string, params any) any {
	f.t.Helper()
	res, err := f.call(leaseID, method, params)
	if err != nil {
		f.t.Fatalf("%s: unexpected error: %v", method, err)
	}
	return res
}

func (f *fixture) create(leaseID string) hostapi.WireCreateResult {
	f.t.Helper()
	res := f.mustCall(leaseID, hostapi.MethodSessionCreate, hostapi.WireSessionCreateParams{})
	out, ok := res.(hostapi.WireCreateResult)
	if !ok {
		f.t.Fatalf("create returned %T", res)
	}
	return out
}

// drain reads n frames from a subscription with a short deadline.
func drain(t *testing.T, sub *Subscription, n int) []OutFrame {
	t.Helper()
	out := make([]OutFrame, 0, n)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for i := 0; i < n; i++ {
		f, err := sub.Next(ctx)
		if err != nil {
			t.Fatalf("Next(%d): %v", i, err)
		}
		out = append(out, f)
	}
	return out
}

// waitFor polls until cond holds or the deadline passes.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("condition not reached")
}

// errCodeOf returns the wire code of an error.
func errCodeOf(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error")
	}
	var we *hostapi.WireError
	if !errors.As(err, &we) {
		t.Fatalf("error is not a *WireError: %v", err)
	}
	return we.Code
}

// ---------- tests ----------

// TestCreateAttachReplayAndPartial walks the core contract: create attaches at
// seq 0 with an empty replay, every sequenced event gets 1..n, a resume replays
// the gap, and the partial tracks the unfinished turn.
func TestCreateAttachReplayAndPartial(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()

	created := f.create(lease)
	if created.Epoch == "" {
		t.Fatal("create returned no epoch")
	}
	if len(created.Replay) != 0 || created.ReplayFrom != 0 || created.ReplayTo != 0 {
		t.Fatalf("fresh create replay = %v from=%d to=%d, want empty 0/0",
			created.Replay, created.ReplayFrom, created.ReplayTo)
	}
	if created.Partial != nil {
		t.Fatalf("fresh create partial = %+v, want omitted", created.Partial)
	}
	if created.SubscriptionID == "" {
		t.Fatal("create returned no subscriptionId")
	}
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("subscription not found")
	}

	host := f.factory.last()
	host.emit(agenthost.ViewChanged{
		History:  agentcore.MessageList{agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("hi")}, Timestamp: 1}},
		Complete: true,
		ViewRev:  1,
	})
	host.emit(agenthost.RunStarted{RunID: "r1", Prompt: "hi", Content: agentcore.ContentList{agentcore.NewTextContent("hi")}})
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "hel"})
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "lo"})
	host.emit(agenthost.ToolStart{RunID: "r1", ID: "c1", Name: "bash", Input: map[string]any{"cmd": "ls"}, RawArgs: `{"cmd":"ls"}`})
	host.emit(agenthost.ToolEnd{RunID: "r1", ID: "c1", OK: true, Result: "ok"})
	host.emit(agenthost.Done{RunID: "r1"})

	frames := drain(t, sub, 6)
	// ViewChanged is internal: the 7 public frames are 1..7 with no gap.
	for i, fr := range frames {
		if fr.Event == nil {
			t.Fatalf("frame %d is not an event", i)
		}
		if fr.Event.Seq != uint64(i+1) {
			t.Fatalf("frame %d seq = %d, want %d", i, fr.Event.Seq, i+1)
		}
		if fr.Event.Epoch != created.Epoch {
			t.Fatalf("frame %d epoch = %q, want %q", i, fr.Event.Epoch, created.Epoch)
		}
		if fr.Event.SessionID != created.Session.ID {
			t.Fatalf("frame %d sessionId = %q", i, fr.Event.SessionID)
		}
	}
	if frames[0].Event.Type != hostapi.EventTypeRunStarted {
		t.Fatalf("first frame = %q, want run.started", frames[0].Event.Type)
	}
	if frames[5].Event.Type != hostapi.EventTypeDone {
		t.Fatalf("sixth frame = %q, want done", frames[5].Event.Type)
	}

	// A second lease takes over the ownerless session and resumes at afterSeq=2:
	// it gets exactly seq 3..6.
	f.m.ReleaseLease(lease)
	other := f.localLease()
	res := f.mustCall(other, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID:      created.Session.ID,
		Mode:           hostapi.ResumeModeAuto,
		AfterSeq:       ptrUint64(2),
		IncludeHistory: ptrBool(false),
		Subscribe:      ptrBool(false),
	})
	rr := res.(hostapi.WireResumeResult)
	if rr.Role != hostapi.RoleOwner {
		t.Fatalf("resume role = %q, want owner (ownerless idle takeover)", rr.Role)
	}
	if len(rr.Replay) != 4 || rr.Replay[0].Seq != 3 || rr.Replay[3].Seq != 6 {
		t.Fatalf("replay = %d frames starting %d, want 4 from 3", len(rr.Replay), firstSeq(rr.Replay))
	}
	if rr.ReplayFrom != 3 || rr.ReplayTo != 6 {
		t.Fatalf("replayFrom/To = %d/%d, want 3/6", rr.ReplayFrom, rr.ReplayTo)
	}
	if rr.EventsTruncated {
		t.Fatal("eventsTruncated should be false: the ring covers afterSeq=2")
	}
	if rr.History != nil || rr.HistoryNextOffset != nil || rr.HistoryComplete != nil {
		t.Fatal("includeHistory=false must omit every history field")
	}
	// The partial is cleared once the run is done.
	if rr.Partial != nil {
		t.Fatalf("partial after done = %+v, want omitted", rr.Partial)
	}
}

// TestPartialTracksLiveTurn asserts the partial's text, thinking and tool state
// while a run is in flight, and that a TurnEnd commit clears it.
func TestPartialTracksLiveTurn(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	host := f.factory.last()

	host.emit(agenthost.RunStarted{RunID: "r1", Prompt: "do it"})
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "abc"})
	host.emit(agenthost.ThinkingDelta{RunID: "r1", Text: "why"})
	host.emit(agenthost.ToolStart{RunID: "r1", ID: "c1", Name: "bash", Input: map[string]any{"cmd": "ls"}, RawArgs: "{}"})

	// Wait for every emitted field, not just the text: the pump publishes the
	// frames one at a time, so a wait on text alone can be satisfied before the
	// ToolStart frame has been folded into the partial.
	waitFor(t, func() bool {
		state := resumeState(f, lease, created.Session.ID)
		return state.Partial != nil &&
			state.Partial.Text == "abc" &&
			state.Partial.Thinking == "why" &&
			len(state.Partial.Tools) == 1
	})

	res := resumeState(f, lease, created.Session.ID)
	p := res.Partial
	if p == nil {
		t.Fatal("partial missing during a live run")
	}
	if p.Text != "abc" || p.Thinking != "why" || p.UserPrompt != "do it" || p.RunID != "r1" {
		t.Fatalf("partial = %+v", p)
	}
	if len(p.Tools) != 1 || p.Tools[0].Status != "running" || p.Tools[0].Name != "bash" {
		t.Fatalf("partial tools = %+v", p.Tools)
	}

	host.emit(agenthost.ToolEnd{RunID: "r1", ID: "c1", OK: true, Result: "listing"})
	host.emit(agenthost.TurnEnd{RunID: "r1"})
	waitFor(t, func() bool {
		state := resumeState(f, lease, created.Session.ID)
		return state.Partial != nil && state.Partial.Text == "" && len(state.Partial.Tools) == 0
	})
}

// TestResumeValidationAndObservers checks afterSeq bounds, the observer role's
// limits and that an observer token can never become an owner.
func TestResumeValidationAndObservers(t *testing.T) {
	f := newFixture(t)
	owner := f.localLease()
	created := f.create(owner)
	host := f.factory.last()
	host.emit(agenthost.RunStarted{RunID: "r1", Prompt: "x"})
	waitFor(t, func() bool { return sessionSeq(f, created.Session.ID) >= 1 })

	// afterSeq ahead of the sequence is invalid.
	_, err := f.call(owner, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: created.Session.ID, AfterSeq: ptrUint64(99), Subscribe: ptrBool(false),
	})
	if got := errCodeOf(t, err); got != hostapi.CodeInvalidParams {
		t.Fatalf("afterSeq ahead: code = %d, want %d", got, hostapi.CodeInvalidParams)
	}

	// A second connection is an observer: it may attach, not own.
	observerP := f.m.NewHTTPPrincipal("conn-obs", hostapi.RoleObserver)
	observer := f.hello(observerP)

	res := f.mustCall(observer, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: created.Session.ID, Mode: hostapi.ResumeModeObserver,
		Subscribe: ptrBool(false), IncludeHistory: ptrBool(false),
	}).(hostapi.WireResumeResult)
	if res.Role != hostapi.RoleObserver {
		t.Fatalf("observer role = %q", res.Role)
	}

	// mode:owner from an observer token is forbidden.
	_, err = f.call(observer, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: created.Session.ID, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(false),
	})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeForbidden {
		t.Fatalf("observer owner upgrade: code = %d, want %d", got, hostapi.ErrCodeForbidden)
	}

	// Explicit includeHistory without the history capability is forbidden.
	_, err = f.call(observer, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: created.Session.ID, Mode: hostapi.ResumeModeObserver,
		IncludeHistory: ptrBool(true), Subscribe: ptrBool(false),
	})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeForbidden {
		t.Fatalf("observer includeHistory: code = %d, want %d", got, hostapi.ErrCodeForbidden)
	}

	// An observer token cannot write to the session.
	_, err = f.call(observer, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, Text: "nope", ClientPromptID: "p1",
	})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeForbidden {
		t.Fatalf("observer prompt: code = %d, want %d", got, hostapi.ErrCodeForbidden)
	}
}

// TestLeaseReleaseOwnerlessAndPolicy asserts the §3.4 order: a released owner
// becomes ownerless, the host's deny policy is set to the host flag (never
// false) and the session grants are cleared.
func TestLeaseReleaseOwnerlessAndPolicy(t *testing.T) {
	f := newFixture(t, func(c *Config) { c.DenySideEffects = true })
	lease := f.localLease()
	created := f.create(lease)
	host := f.factory.last()

	// A local owner gets the local policy: deny=false before the create returns.
	if trace := host.denyTrace(); len(trace) == 0 || trace[0] != false {
		t.Fatalf("create deny trace = %v, want first value false for a local owner", trace)
	}

	f.m.ReleaseLease(lease)
	trace := host.denyTrace()
	if len(trace) < 2 || trace[len(trace)-1] != true {
		t.Fatalf("deny trace after release = %v, want a trailing true (host flag, never false)", trace)
	}
	if host.grantsCleared() == 0 {
		t.Fatal("release did not clear the session grants")
	}
	s := f.m.session(created.Session.ID)
	if s == nil {
		t.Fatal("session disappeared on lease release")
	}
	if s.OwnerLease() != "" {
		t.Fatalf("owner after release = %q, want empty", s.OwnerLease())
	}

	// A new lease takes over the ownerless idle session.
	second := f.localLease()
	res := f.mustCall(second, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: created.Session.ID, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(false),
	}).(hostapi.WireResumeResult)
	if res.Role != hostapi.RoleOwner {
		t.Fatalf("takeover role = %q", res.Role)
	}
	if trace := host.denyTrace(); trace[len(trace)-1] != false {
		t.Fatalf("deny trace after local takeover = %v, want trailing false", trace)
	}
}

// TestCwdAndInvokeAllowlists covers the remote security model of §5.4.
func TestCwdAndInvokeAllowlists(t *testing.T) {
	allowed := t.TempDir()
	other := t.TempDir()
	f := newFixture(t, func(c *Config) {
		c.AllowedCwds = []string{allowed}
		c.InvokeAllow = []string{"/status", "/sh"}
		c.DenySideEffects = true
		c.ModelFetch = true
	})
	p := f.m.NewHTTPPrincipal("conn-http", hostapi.RoleOwner, hostapi.CapInvoke)
	lease := f.hello(p)

	// An allowed cwd creates.
	res, err := f.call(lease, hostapi.MethodSessionCreate, hostapi.WireSessionCreateParams{Cwd: allowed})
	if err != nil {
		t.Fatalf("create in allowed cwd: %v", err)
	}
	created := res.(hostapi.WireCreateResult)
	cfg := f.factory.lastConfig()
	if cfg.DenySideEffects != true {
		t.Fatal("an HTTP session must start with the host deny flag")
	}
	if cfg.Approve {
		t.Fatal("an HTTP session must never inherit --approve")
	}

	// Anything outside the allowlist — including the host's own startup dir — is
	// refused.
	if _, err := f.call(lease, hostapi.MethodSessionCreate, hostapi.WireSessionCreateParams{Cwd: other}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
		t.Fatalf("create outside allowlist: code = %d", errCodeOf(t, err))
	}
	if _, err := f.call(lease, hostapi.MethodSessionCreate, hostapi.WireSessionCreateParams{}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
		t.Fatalf("create with empty cwd outside allowlist: code = %d", errCodeOf(t, err))
	}

	// Invoke: whitelisted token allowed, /sh denied by --http-deny-side-effects,
	// /trust never reachable remotely.
	host := f.factory.last()
	host.invokeOut = agenthost.Outcome{Text: "ok", Action: true}
	if _, err := f.call(lease, hostapi.MethodSessionInvoke, hostapi.WireSessionInvokeParams{
		SessionID: created.Session.ID, Line: "/status now",
	}); err != nil {
		t.Fatalf("invoke /status: %v", err)
	}
	if _, err := f.call(lease, hostapi.MethodSessionInvoke, hostapi.WireSessionInvokeParams{
		SessionID: created.Session.ID, Line: "/sh ls",
	}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
		t.Fatalf("invoke /sh with deny-side-effects: code = %d, want forbidden", errCodeOf(t, err))
	}
	if _, err := f.call(lease, hostapi.MethodSessionInvoke, hostapi.WireSessionInvokeParams{
		SessionID: created.Session.ID, Line: "/trust on",
	}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
		t.Fatalf("invoke /trust: code = %d, want forbidden", errCodeOf(t, err))
	}

	// A token without the invoke capability answers ERR_UNAVAILABLE.
	plain := f.m.NewHTTPPrincipal("conn-plain", hostapi.RoleOwner)
	plainLease := f.hello(plain)
	if _, err := f.call(plainLease, hostapi.MethodSessionInvoke, hostapi.WireSessionInvokeParams{
		SessionID: created.Session.ID, Line: "/status",
	}); errCodeOf(t, err) != hostapi.ErrCodeUnavailable {
		t.Fatalf("invoke without capability: code = %d, want unavailable", errCodeOf(t, err))
	}
}

// TestHistoryPagingAndSnapshot asserts the pinned snapshot: pages over one
// snapshotId are stable and an unknown id answers ERR_NOT_FOUND.
func TestHistoryPagingAndSnapshot(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	host := f.factory.last()

	var msgs agentcore.MessageList
	for i := 0; i < 5; i++ {
		msgs = append(msgs, agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content:   agentcore.ContentList{agentcore.NewTextContent(strings.Repeat("x", 10))},
			Timestamp: int64(i),
		})
	}
	host.emit(agenthost.ViewChanged{History: msgs, Complete: true, ViewRev: 3})
	waitFor(t, func() bool {
		page := f.mustCall(lease, hostapi.MethodSessionHistory, hostapi.WireSessionHistoryParams{
			SessionID: created.Session.ID, LimitMessages: 1,
		}).(hostapi.WireHistoryPage)
		return len(page.Messages) == 1 && !page.Complete
	})

	first := f.mustCall(lease, hostapi.MethodSessionHistory, hostapi.WireSessionHistoryParams{
		SessionID: created.Session.ID, LimitMessages: 2,
	}).(hostapi.WireHistoryPage)
	if first.SnapshotID == "" {
		t.Fatal("history page carries no snapshotId")
	}
	if len(first.Messages) != 2 || first.NextOffset != 2 || first.Complete {
		t.Fatalf("first page = %d messages, next=%d complete=%v", len(first.Messages), first.NextOffset, first.Complete)
	}

	// A new message lands in history; the pinned snapshot must not shift.
	msgs = append(msgs, agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("late")}, Timestamp: 99})
	host.emit(agenthost.ViewChanged{History: msgs, Complete: true, ViewRev: 4})
	waitFor(t, func() bool {
		page := f.mustCall(lease, hostapi.MethodSessionHistory, hostapi.WireSessionHistoryParams{
			SessionID: created.Session.ID, LimitMessages: 100,
		}).(hostapi.WireHistoryPage)
		return len(page.Messages) == 6
	})

	second := f.mustCall(lease, hostapi.MethodSessionHistory, hostapi.WireSessionHistoryParams{
		SessionID: created.Session.ID, SnapshotID: first.SnapshotID, Offset: first.NextOffset, LimitMessages: 10,
	}).(hostapi.WireHistoryPage)
	if !second.Complete {
		t.Fatalf("pinned snapshot page 2 = %+v, want complete over the 5-message snapshot", second)
	}
	if len(second.Messages) != 3 {
		t.Fatalf("pinned page 2 = %d messages, want 3 (5-message snapshot, offset 2)", len(second.Messages))
	}

	// An unknown snapshot id never falls back to the live history.
	_, err := f.call(lease, hostapi.MethodSessionHistory, hostapi.WireSessionHistoryParams{
		SessionID: created.Session.ID, SnapshotID: "hsnap-nope",
	})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeNotFound {
		t.Fatalf("unknown snapshotId: code = %d, want not found", got)
	}
}

// TestSubscriptionOverflowRemovesOnlyThatSub asserts §4.4 rule 3: a slow
// subscriber is removed with resync.required while the other subscription keeps
// receiving every frame.
func TestSubscriptionOverflowRemovesOnlyThatSub(t *testing.T) {
	limits := hostapi.DefaultLimits()
	limits.MaxSubscriberEvents = 3
	f := newFixture(t, func(c *Config) { c.Limits = limits })
	lease := f.localLease()
	created := f.create(lease)
	slow, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("slow subscription missing")
	}
	// A second, fast subscription on the same session.
	other := f.localLease()
	res := f.mustCall(other, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: created.Session.ID, Mode: hostapi.ResumeModeObserver,
		Subscribe: ptrBool(true), IncludeHistory: ptrBool(false),
	}).(hostapi.WireResumeResult)
	fast, ok := f.m.Subscription(res.SubscriptionID)
	if !ok {
		t.Fatal("fast subscription missing")
	}

	host := f.factory.last()
	// The fast subscriber drains as events arrive, so it never overflows.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var fastSeen atomic.Int64
	go func() {
		for {
			if _, err := fast.Next(ctx); err != nil {
				return
			}
			fastSeen.Add(1)
		}
	}()
	for i := 0; i < 6; i++ {
		host.emit(agenthost.TextDelta{RunID: "r1", Delta: "x"})
		waitFor(t, func() bool { return fastSeen.Load() == int64(i+1) })
	}

	// The slow subscriber was removed and carries one resync.required frame.
	frame, err := slow.Next(ctx)
	if err != nil {
		t.Fatalf("slow Next: %v", err)
	}
	if frame.Event == nil || frame.Event.Type != hostapi.EventTypeResyncRequired {
		t.Fatalf("slow subscriber frame = %+v, want resync.required", frame.Event)
	}
	var data hostapi.WireResyncRequiredData
	if err := json.Unmarshal(frame.Event.Data, &data); err != nil {
		t.Fatalf("resync data: %v", err)
	}
	if data.Reason != hostapi.ResyncOverflow || data.SessionID != created.Session.ID {
		t.Fatalf("resync data = %+v", data)
	}
	if data.LastSeq == 0 {
		t.Fatal("resync.required must carry the session lastSeq")
	}
	// And the stream then ends.
	if _, err := slow.Next(ctx); !errors.Is(err, ErrSubscriptionEnded) {
		t.Fatalf("slow Next after resync = %v, want ErrSubscriptionEnded", err)
	}
}

// TestPromptIdempotency covers the (sessionId, clientPromptID) table of §4.6.
func TestPromptIdempotency(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	host := f.factory.last()
	host.submitResult = agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "run-1"}

	first := f.mustCall(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, Text: "hello", ClientPromptID: "p-1",
	}).(hostapi.WireSubmitResult)
	if first.State != hostapi.SubmitStateStarted || first.RunID != "run-1" {
		t.Fatalf("submit result = %+v", first)
	}

	// Same id, same payload: the same result and no second Submit.
	again := f.mustCall(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, Text: "hello", ClientPromptID: "p-1",
	}).(hostapi.WireSubmitResult)
	if again != first {
		t.Fatalf("idempotent replay = %+v, want %+v", again, first)
	}
	host.mu.Lock()
	submits := len(host.submits)
	host.mu.Unlock()
	if submits != 1 {
		t.Fatalf("host saw %d submits, want 1 (the replay must not re-submit)", submits)
	}

	// Same id, different payload: conflict.
	_, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, Text: "different", ClientPromptID: "p-1",
	})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeConflict {
		t.Fatalf("conflicting replay: code = %d, want %d", got, hostapi.ErrCodeConflict)
	}

	// A refused submit never reaches the wire as a state.
	host.mu.Lock()
	host.submitResult = agenthost.SubmitResult{State: agenthost.SubmitRefused}
	host.mu.Unlock()
	_, err = f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, Text: "x", ClientPromptID: "p-2",
	})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeBusy {
		t.Fatalf("refused submit: code = %d, want busy", got)
	}

	// clientPromptID is mandatory.
	_, err = f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, Text: "x",
	})
	if got := errCodeOf(t, err); got != hostapi.CodeInvalidParams {
		t.Fatalf("missing clientPromptID: code = %d, want invalid params", got)
	}
}

// TestCloseSendsSessionClosedAndCachesResult walks §6.4: session.closed is the
// last sequenced frame, the stream ends after it, and the close result stays
// idempotent from the cache.
func TestCloseSendsSessionClosedAndCachesResult(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	sub, _ := f.m.Subscription(created.SubscriptionID)
	host := f.factory.last()
	host.closeRes = agenthost.CloseResult{Closed: true, ResumeHint: "pigo --resume s", PersistErr: errors.New("disk full")}

	res := f.mustCall(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: created.Session.ID})
	cr, ok := res.(hostapi.WireCloseResult)
	if !ok {
		t.Fatalf("close returned %T", res)
	}
	if !cr.OK || cr.ResumeHint != "pigo --resume s" {
		t.Fatalf("close result = %+v", cr)
	}
	if cr.SaveWarning == nil || cr.SaveWarning.Code != hostapi.ErrCodePersistFailed {
		t.Fatalf("close saveWarning = %+v, want 1020 from PersistErr", cr.SaveWarning)
	}

	// session.closed is the final sequenced frame and the stream ends after it.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var last *hostapi.WireEvent
	for {
		frame, err := sub.Next(ctx)
		if errors.Is(err, ErrSubscriptionEnded) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		last = frame.Event
	}
	if last == nil || last.Type != hostapi.EventTypeSessionClosed {
		t.Fatalf("last event = %+v, want session.closed", last)
	}
	var closedData hostapi.WireSessionClosedData
	if err := json.Unmarshal(last.Data, &closedData); err != nil {
		t.Fatalf("session.closed data: %v", err)
	}
	if closedData.Reason != hostapi.CloseReasonClosed || closedData.SessionID != created.Session.ID {
		t.Fatalf("session.closed data = %+v", closedData)
	}

	// A retry returns the same cached result; another session's close is not
	// affected.
	again := f.mustCall(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: created.Session.ID})
	if again.(hostapi.WireCloseResult) != cr {
		t.Fatalf("cached close result = %+v, want %+v", again, cr)
	}
	// After the cache entry expires the id answers not found (a fresh lease keeps
	// the lease TTL out of the picture).
	f.clock.Advance(2 * time.Hour)
	fresh := f.localLease()
	_, err := f.call(fresh, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: created.Session.ID})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeNotFound {
		t.Fatalf("expired close cache: code = %d, want not found", got)
	}
}

// TestStateChangedIsControlAndDebounced asserts that state.changed never takes a
// Seq and that the debounce window coalesces several publishes into one frame.
func TestStateChangedIsControlAndDebounced(t *testing.T) {
	var changes int
	f := newFixture(t, func(c *Config) {
		c.OnStateChanged = func(string, uint64, bool) { changes++ }
	})
	lease := f.localLease()
	created := f.create(lease)
	sub, _ := f.m.Subscription(created.SubscriptionID)
	host := f.factory.last()

	// Three publishes inside one debounce window produce one frame.
	onChange := f.factory.lastConfig().OnSnapshotChanged
	host.publish(5)
	onChange()
	host.publish(6)
	onChange()
	f.clock.Advance(20 * time.Millisecond)
	waitFor(t, func() bool { return changes == 1 })
	// The coalesced frame carries the rev current when the window closed.
	host.publish(7)
	onChange()
	f.clock.Advance(20 * time.Millisecond)
	waitFor(t, func() bool { return changes == 2 })

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	frame, err := sub.Next(ctx)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if frame.Event.Type != hostapi.EventTypeStateChanged {
		t.Fatalf("frame = %q, want state.changed", frame.Event.Type)
	}
	if frame.Event.Seq != 0 || frame.Event.IsSequenced() {
		t.Fatalf("state.changed took a seq: %+v", frame.Event)
	}
	var data hostapi.WireStateChangedData
	if err := json.Unmarshal(frame.Event.Data, &data); err != nil {
		t.Fatalf("state.changed data: %v", err)
	}
	if data.Rev != 6 {
		t.Fatalf("state.changed rev = %d, want 6 (the rev current when the window closed)", data.Rev)
	}
	if data.State == nil {
		t.Fatal("a small state must be inlined")
	}
	if data.State.Rev != data.Rev {
		t.Fatalf("inlined state rev = %d, want %d", data.State.Rev, data.Rev)
	}
	if !frame.Event.IsControl() {
		t.Fatal("state.changed must be an unsequenced control notification")
	}
}

// TestHostShutdownClosesEverySession asserts the shutdown path: every session
// closes, its subscriptions end, and new calls are refused.
func TestHostShutdownClosesEverySession(t *testing.T) {
	f := newFixture(t)
	a := f.localLease()
	b := f.localLease()
	first := f.create(a)
	second := f.create(b)

	res := f.m.Shutdown(context.Background(), hostapi.ShutdownReasonShutdown)
	if !res.OK || res.TimedOut {
		t.Fatalf("shutdown = %+v", res)
	}
	if len(f.m.SessionIDs()) != 0 {
		t.Fatalf("sessions after shutdown = %v", f.m.SessionIDs())
	}
	for _, id := range []string{first.Session.ID, second.Session.ID} {
		if _, ok := f.m.cachedClose(id); !ok {
			t.Fatalf("session %s has no cached close result after shutdown", id)
		}
	}
	if _, err := f.call(a, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: first.Session.ID}); err == nil {
		t.Fatal("a call after shutdown must be refused")
	}
}

// TestClientDetachKeepsLeaseAndSession asserts detach does not close or cancel.
func TestClientDetachKeepsLeaseAndSession(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)

	res := f.mustCall(lease, hostapi.MethodClientDetach, hostapi.WireClientDetachParams{})
	dr := res.(hostapi.WireDetachResult)
	if !dr.OK || dr.Detached != 1 || dr.Watching != 0 {
		t.Fatalf("detach result = %+v", dr)
	}
	s := f.m.session(created.Session.ID)
	if s == nil {
		t.Fatal("detach must not remove the session")
	}
	if s.OwnerLease() != "" {
		t.Fatalf("owner after detach = %q, want ownerless", s.OwnerLease())
	}
	// The lease is still valid: listing works.
	f.mustCall(lease, hostapi.MethodSessionList, hostapi.WireSessionListParams{})
	// A second detach is idempotent.
	again := f.mustCall(lease, hostapi.MethodClientDetach, hostapi.WireClientDetachParams{}).(hostapi.WireDetachResult)
	if !again.OK || again.Detached != 0 {
		t.Fatalf("second detach = %+v, want detached:0", again)
	}
}

// TestIdleTTLClosesOwnerlessSession asserts §6.1's idle reclamation.
func TestIdleTTLClosesOwnerlessSession(t *testing.T) {
	limits := hostapi.DefaultLimits()
	limits.SessionIdleTTLMs = 1000
	f := newFixture(t, func(c *Config) {
		c.Limits = limits
		c.SweepInterval = 100 * time.Millisecond
	})
	lease := f.localLease()
	created := f.create(lease)
	f.m.ReleaseLease(lease)

	// The sweeper runs on the injected clock.
	for i := 0; i < 20 && f.m.session(created.Session.ID) != nil; i++ {
		f.clock.Advance(200 * time.Millisecond)
		time.Sleep(time.Millisecond)
	}
	if f.m.session(created.Session.ID) != nil {
		t.Fatal("an ownerless session past the idle TTL was not closed")
	}
	if _, ok := f.m.cachedClose(created.Session.ID); !ok {
		t.Fatal("the idle-closed session has no cached close result")
	}
}

// ---------- small helpers ----------

// resumeState reads the session's state and partial through a side-effect-free
// attach (subscribe=false, no history).
func resumeState(f *fixture, lease, sessionID string) hostapi.WireResumeResult {
	f.t.Helper()
	return f.mustCall(lease, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: sessionID, Mode: hostapi.ResumeModeAuto,
		Subscribe: ptrBool(false), IncludeHistory: ptrBool(false),
	}).(hostapi.WireResumeResult)
}

func ptrUint64(v uint64) *uint64 { return &v }
func ptrBool(v bool) *bool       { return &v }

func firstSeq(evs []hostapi.WireEvent) uint64 {
	if len(evs) == 0 {
		return 0
	}
	return evs[0].Seq
}

// sessionSeq returns the hub sequence of a live session (0 when gone).
func sessionSeq(f *fixture, id string) uint64 {
	s := f.m.session(id)
	if s == nil {
		return 0
	}
	return s.hub.Seq()
}

// TestCancelledRunReportsErrCancelled asserts that a cancelled run's done frame
// carries ERR_CANCELLED (1015), not a clean finish (§4.5).
func TestCancelledRunReportsErrCancelled(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	sub, _ := f.m.Subscription(created.SubscriptionID)
	host := f.factory.last()
	host.cancelRes = agenthost.CancelResult{Stopped: true, Running: true, Operation: hostapi.CancelOpRun, RunID: "r1"}

	host.emit(agenthost.RunStarted{RunID: "r1", Prompt: "long"})
	waitFor(t, func() bool { return sessionSeq(f, created.Session.ID) >= 1 })

	res := f.mustCall(lease, hostapi.MethodSessionCancel, hostapi.WireSessionIDParams{SessionID: created.Session.ID}).(hostapi.WireCancelResult)
	if !res.Cancelled || !res.Running || res.Operation != hostapi.CancelOpRun || res.RunID != "r1" {
		t.Fatalf("cancel result = %+v", res)
	}

	// The cancelled run finishes with a nil host error: the frame must still
	// report 1015.
	host.emit(agenthost.Done{RunID: "r1"})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for {
		frame, err := sub.Next(ctx)
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if frame.Event.Type != hostapi.EventTypeDone {
			continue
		}
		var data hostapi.WireDoneData
		if err := json.Unmarshal(frame.Event.Data, &data); err != nil {
			t.Fatalf("done data: %v", err)
		}
		if data.Error == nil || data.Error.Code != hostapi.ErrCodeCancelled {
			t.Fatalf("cancelled done error = %+v, want 1015", data.Error)
		}
		return
	}
}

// TestHostErrorsMapToProtocolCodes asserts that agenthost's own sentinels reach
// the client as protocol codes rather than a generic internal error.
func TestHostErrorsMapToProtocolCodes(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	host := f.factory.last()

	cases := []struct {
		name string
		call func() (any, error)
		want int
	}{
		{
			name: "invoke not a command",
			call: func() (any, error) {
				host.invokeErr = agenthost.ErrNotACommand
				return f.call(lease, hostapi.MethodSessionInvoke, hostapi.WireSessionInvokeParams{
					SessionID: created.Session.ID, Line: "/nope",
				})
			},
			want: hostapi.ErrCodeNotACommand,
		},
		{
			name: "view busy",
			call: func() (any, error) {
				host.mu.Lock()
				host.snap.Busy = true
				host.mu.Unlock()
				return f.call(lease, hostapi.MethodSessionView, hostapi.WireSessionIDParams{SessionID: created.Session.ID})
			},
			want: hostapi.ErrCodeBusy,
		},
		{
			name: "submit closed",
			call: func() (any, error) {
				host.mu.Lock()
				host.snap.Busy = false
				host.submitErr = agenthost.ErrClosed
				host.mu.Unlock()
				return f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
					SessionID: created.Session.ID, Text: "x", ClientPromptID: "err-1",
				})
			},
			want: hostapi.ErrCodeClosed,
		},
	}
	for _, tc := range cases {
		_, err := tc.call()
		if got := errCodeOf(t, err); got != tc.want {
			t.Fatalf("%s: code = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// TestPromptContentValidation covers the inline-image limits and the refusal of
// local path forms on the wire path (§4.9 item 5).
func TestPromptContentValidation(t *testing.T) {
	limits := hostapi.DefaultLimits()
	limits.MaxInlineImages = 1
	limits.MaxInlineImageBytes = 8
	f := newFixture(t, func(c *Config) { c.Limits = limits })
	lease := f.localLease()
	created := f.create(lease)

	// An image block without inline data is a local path form: rejected.
	_, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, ClientPromptID: "img-1",
		Content: hostapi.WireContentList{{Type: agentcore.ContentTypeText, Text: "look"}},
	})
	if err != nil {
		t.Fatalf("text-only content: %v", err)
	}

	_, err = f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, ClientPromptID: "img-2",
		Content: hostapi.WireContentList{
			{Type: agentcore.ContentTypeImage},
		},
	})
	if got := errCodeOf(t, err); got != hostapi.CodeInvalidParams {
		t.Fatalf("image without data: code = %d, want invalid params", got)
	}

	// Too many images.
	_, err = f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, ClientPromptID: "img-3",
		Content: hostapi.WireContentList{
			{Type: agentcore.ContentTypeImage, ImageData: "AAAA", MimeType: "image/png"},
			{Type: agentcore.ContentTypeImage, ImageData: "AAAA", MimeType: "image/png"},
		},
	})
	if got := errCodeOf(t, err); got != hostapi.ErrCodePayloadTooLarge {
		t.Fatalf("too many images: code = %d, want payload too large", got)
	}

	// One image that exceeds the byte budget.
	_, err = f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, ClientPromptID: "img-4",
		Content: hostapi.WireContentList{
			{Type: agentcore.ContentTypeImage, ImageData: strings.Repeat("A", 64), MimeType: "image/png"},
		},
	})
	if got := errCodeOf(t, err); got != hostapi.ErrCodePayloadTooLarge {
		t.Fatalf("oversize image: code = %d, want payload too large", got)
	}

	// A valid inline image is accepted and reaches the host as content.
	if _, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, ClientPromptID: "img-5",
		Content: hostapi.WireContentList{
			{Type: agentcore.ContentTypeImage, ImageData: "AAAA", MimeType: "image/png"},
		},
	}); err != nil {
		t.Fatalf("valid inline image: %v", err)
	}
}

// TestSessionListVisibility asserts that sessions owned by another lease are
// hidden, and that ownerless ones stay visible (§4.3).
func TestSessionListVisibility(t *testing.T) {
	f := newFixture(t)
	first := f.localLease()
	created := f.create(first)
	second := f.localLease()

	list := func(lease string) []hostapi.WireSessionSummary {
		t.Helper()
		res := f.mustCall(lease, hostapi.MethodSessionList, hostapi.WireSessionListParams{}).(hostapi.WireListSessionsResult)
		return res.Sessions
	}

	if got := list(second); len(got) != 0 {
		t.Fatalf("a lease that owns nothing sees %d sessions, want 0 (owned by another client)", len(got))
	}
	if got := list(first); len(got) != 1 || got[0].ID != created.Session.ID {
		t.Fatalf("owner sees %+v, want its own session", got)
	}

	// A read of a session owned by another lease reports not found, so its
	// existence does not leak.
	_, err := f.call(second, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: created.Session.ID})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeNotFound {
		t.Fatalf("foreign session.state: code = %d, want not found", got)
	}

	// Once the owner detaches, the session is ownerless and visible again.
	f.mustCall(first, hostapi.MethodClientDetach, hostapi.WireClientDetachParams{})
	if got := list(second); len(got) != 1 {
		t.Fatalf("after detach a lease sees %d sessions, want the ownerless one", len(got))
	}
	// But it still cannot mutate it without taking ownership.
	_, err = f.call(second, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, Text: "x", ClientPromptID: "p",
	})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeForbidden {
		t.Fatalf("prompt on an ownerless session: code = %d, want forbidden", got)
	}
}

// TestResumeMatrixObserverToken pins the §6.1 resume matrix for an observer
// token: it can never become owner, auto only works on an ownerless *running*
// session (as an observer), and an explicit observer resume always succeeds.
func TestResumeMatrixObserverToken(t *testing.T) {
	f := newFixture(t)
	owner := f.localLease()
	created := f.create(owner)
	observer := f.hello(f.m.NewHTTPPrincipal("conn-obs", hostapi.RoleObserver))

	// Ownerless but idle: auto would take ownership, which an observer token may
	// not do.
	f.m.ReleaseLease(owner)
	_, err := f.call(observer, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: created.Session.ID, Mode: hostapi.ResumeModeAuto, Subscribe: ptrBool(false),
	})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeForbidden {
		t.Fatalf("observer auto on ownerless idle: code = %d, want forbidden", got)
	}

	// mode:owner is always refused for an observer token.
	_, err = f.call(observer, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: created.Session.ID, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(false),
	})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeForbidden {
		t.Fatalf("observer owner mode: code = %d, want forbidden", got)
	}

	// mode:observer works on the ownerless idle session and leaves it ownerless.
	res := f.mustCall(observer, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: created.Session.ID, Mode: hostapi.ResumeModeObserver, Subscribe: ptrBool(false),
	}).(hostapi.WireResumeResult)
	if res.Role != hostapi.RoleObserver {
		t.Fatalf("observer resume role = %q", res.Role)
	}
	s := f.m.session(created.Session.ID)
	if s.OwnerLease() != "" {
		t.Fatalf("observer resume changed the owner to %q", s.OwnerLease())
	}

	// While a run is in flight, auto yields the observer role.
	host := f.factory.last()
	host.mu.Lock()
	host.snap.Busy = true
	host.snap.Running = true
	host.mu.Unlock()
	res = f.mustCall(observer, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: created.Session.ID, Mode: hostapi.ResumeModeAuto, Subscribe: ptrBool(false),
	}).(hostapi.WireResumeResult)
	if res.Role != hostapi.RoleObserver {
		t.Fatalf("auto on an ownerless running session = %q, want observer", res.Role)
	}

	// The owner token, meanwhile, cannot take over a running ownerless session.
	second := f.localLease()
	_, err = f.call(second, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: created.Session.ID, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(false),
	})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeBusy {
		t.Fatalf("owner takeover of a running session: code = %d, want busy", got)
	}
}
