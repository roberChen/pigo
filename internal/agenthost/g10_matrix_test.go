package agenthost

// Tests for G10's host half (spec-tui-host-split §4.3 "Host 与状态矩阵" and the
// slash four-state matrix, §9 G10): every method against every derived state, the
// four published predicates, Cancel's per-kind split, and the two invariants the
// matrix rests on.
//
// The derived states are eleven, not six: the five idle/prompt/auto-compact/
// compact-attempt/attempts-between states plus the six maintenance kinds. The six
// maintenance kinds are listed separately on purpose — Cancel, Rebuild and the
// resumption rules branch on the kind, so a table that collapsed them into one
// "maintenance" column could never tell a correct host from one that cancelled a
// reload.
//
// Every one of the six kinds is reached through its real entry point — Reload,
// Submit-with-a-changed-config (auto-reload), Rebuild, SetMCP (via "/mcp x on"),
// FetchModels and Resume — and each fixture holds the operation open inside its
// own wait (a gated reloader, a blocked provider, a held MCP handshake, a held
// models request, a blocking session store) so the cell is observed in the state
// rather than inferred from it. Nothing here pokes the maintenance slot directly:
// a kind reachable only through a test's own registration would be a kind the
// host never publishes, which is exactly the bug this file has to catch.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/mcp"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/session"
)

// g10ScriptProvider records every completion request and answers with a fixed
// text. "No new request" is then a count, and "the request carried the new tool"
// is the recorded tool list.
type g10ScriptProvider struct {
	mu       sync.Mutex
	requests []provider.CompletionRequest
	reply    string
	// hold, when non-nil, blocks the first request until it is closed or the run
	// is cancelled — which is what keeps a run in flight for the matrix.
	hold chan struct{}
}

func (p *g10ScriptProvider) Name() string             { return "g10-script" }
func (p *g10ScriptProvider) Models() []provider.Model { return nil }

func (p *g10ScriptProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.mu.Lock()
	p.requests = append(p.requests, req)
	n := len(p.requests)
	p.mu.Unlock()
	if n == 1 && p.hold != nil {
		select {
		case <-p.hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	reply := p.reply
	if reply == "" {
		reply = "answer"
	}
	return textStream(ctx, reply), nil
}

func (p *g10ScriptProvider) requestCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.requests)
}

// lastRequest returns the most recent request, or a zero value.
func (p *g10ScriptProvider) lastRequest() provider.CompletionRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.requests) == 0 {
		return provider.CompletionRequest{}
	}
	return p.requests[len(p.requests)-1]
}

// g10Fixture is one host brought into one derived state, plus the handles the
// matrix needs to read and to leave that state again.
type g10Fixture struct {
	h *agentHost
	// log records the frame stream, so a test can wait for a run to end.
	log *eventLog
	// release leaves the state (idempotent, safe from a cleanup).
	release func()
}

// g10BlockingStore is a SessionStore whose LoadPath blocks once, so a /resume
// can be observed in flight (maintNewResume).
type g10BlockingStore struct {
	SessionStore
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *g10BlockingStore) LoadPath(id string) (session.SessionHeader, []session.Entry, error) {
	s.once.Do(func() { close(s.entered) })
	<-s.release
	return s.SessionStore.LoadPath(id)
}

// g10StateNames is the eleven derived states in the order the matrix reads.
var g10StateNames = []string{
	"idle", "prompt", "auto-compact", "compact-attempt", "attempts-between",
	"maintenance:reload", "maintenance:auto-reload", "maintenance:rebuild",
	"maintenance:mcp", "maintenance:fetch", "maintenance:new-resume",
}

// g10NewHost builds the plain host the simple states share: a recording provider
// and a reloader that reports no change (so a Submit starts a run directly).
func g10NewHost(t *testing.T, prov provider.Provider, extra func(*Spec)) *agentHost {
	t.Helper()
	spec := Spec{
		Model:        "g10-model",
		ProviderName: "test-provider",
		Provider:     prov,
		Reloader:     newFakeReloader(),
	}
	if extra != nil {
		extra(&spec)
	}
	h, err := New(spec, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	return h.(*agentHost)
}

// g10Build brings a fresh host into one of the eleven derived states.
func g10Build(t *testing.T, name string) *g10Fixture {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	ctx := context.Background()

	switch name {
	case "idle":
		// A configured-but-off MCP server, so the idle column's SetMCP cell takes the
		// real three-step path (dial → sample → realign) instead of the "no servers
		// configured" early return, and can prove the maintenance slot came back.
		url := g10MCPServerURL(t, nil, nil)
		mgr := mcp.Connect(ctx, []mcp.ServerConfig{{Name: "x", URL: url, Disabled: true}}, io.Discard)
		t.Cleanup(func() { _ = mgr.Close() })
		h := g10NewHost(t, &g10ScriptProvider{}, func(spec *Spec) { spec.MCP = mgr })
		return &g10Fixture{h: h, log: newEventLog(h), release: func() {}}

	case "prompt":
		prov := &g10ScriptProvider{hold: make(chan struct{})}
		h := g10NewHost(t, prov, nil)
		log := newEventLog(h)
		if res, err := h.Submit(ctx, SubmitRequest{Raw: "go"}); err != nil || res.State != SubmitStarted {
			t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
		}
		waitFor(t, "the run to reach the provider", func() bool { return prov.requestCount() == 1 })
		released := sync.OnceFunc(func() {
			close(prov.hold)
			waitFor(t, "the run to end", func() bool {
				return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) >= 1
			})
		})
		return &g10Fixture{h: h, log: log, release: released}

	case "auto-compact":
		prov := newAutoCompactProvider()
		h := g10NewHost(t, prov, func(spec *Spec) {
			spec.Model = "compact-test"
			spec.ProviderName = "compact-test"
			spec.ContextWindow = autoCompactWindow
		})
		log := newEventLog(h)
		requireAutoCompactPreconditions(t, h)
		if res, err := h.Submit(ctx, SubmitRequest{Raw: prov.prompt}); err != nil || res.State != SubmitStarted {
			t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
		}
		prov.waitSummarizing(t)
		waitAutoCompactPublished(t, h, log)
		released := sync.OnceFunc(func() {
			prov.releaseSummary()
			waitFor(t, "the run to end", func() bool {
				return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) >= 1
			})
		})
		return &g10Fixture{h: h, log: log, release: released}

	case "compact-attempt":
		prov := &blockingSummaryProvider{started: make(chan struct{}), release: make(chan struct{})}
		h := g10NewHost(t, prov, func(spec *Spec) { spec.SessionStore = newFakeStore() })
		log := newEventLog(h)
		h.stateMu.Lock()
		h.binding.agentCtx.Messages = fatMessages(40, 4000)
		h.stateMu.Unlock()
		done := make(chan error, 1)
		go func() {
			_, err := h.Compact(ctx)
			done <- err
		}()
		select {
		case <-prov.started:
		case <-time.After(10 * time.Second):
			t.Fatal("the compaction attempt never reached the provider")
		}
		if snap := h.Snapshot(); snap.Operation != OpCompactAttempt {
			t.Fatalf("Operation = %q, want compact-attempt", snap.Operation)
		}
		released := sync.OnceFunc(func() {
			close(prov.release)
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the compaction attempt never finished")
			}
		})
		return &g10Fixture{h: h, log: log, release: released}

	case "attempts-between":
		prov := &failThenReplyProvider{failures: 1, reply: "answer"}
		h := g10NewHost(t, prov, func(spec *Spec) { spec.SessionStore = newFakeStore() })
		log := newEventLog(h)
		h.stateMu.Lock()
		h.binding.agentCtx.Messages = fatMessages(40, 4000)
		h.stateMu.Unlock()
		if _, err := h.Compact(ctx); err == nil {
			t.Fatal("the first Compact succeeded, want the injected failure")
		}
		if snap := h.Snapshot(); snap.Operation != OpAttemptsBetween {
			t.Fatalf("Operation = %q, want attempts-between", snap.Operation)
		}
		return &g10Fixture{h: h, log: log, release: func() {}}

	case "maintenance:reload":
		r := newFakeReloader()
		r.block()
		h := g10NewHost(t, &g10ScriptProvider{}, func(spec *Spec) { spec.Reloader = r })
		log := newEventLog(h)
		done := make(chan error, 1)
		go func() {
			_, err := h.Reload(ctx)
			done <- err
		}()
		select {
		case <-r.entered:
		case <-time.After(10 * time.Second):
			t.Fatal("the reload never started")
		}
		released := sync.OnceFunc(func() {
			r.unblock()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the reload never finished")
			}
		})
		return &g10Fixture{h: h, log: log, release: released}

	case "maintenance:auto-reload":
		r := newFakeReloader()
		r.setChanged(true)
		r.block()
		r.setOutcome(ReloadOutcome{Summary: []string{"reloaded"}}, nil)
		h := g10NewHost(t, &g10ScriptProvider{}, func(spec *Spec) { spec.Reloader = r })
		log := newEventLog(h)
		res, err := h.Submit(ctx, SubmitRequest{Raw: "parked behind the reload"})
		if err != nil || res.State != SubmitAwaitingReload {
			t.Fatalf("Submit = (%+v, %v), want SubmitAwaitingReload", res, err)
		}
		select {
		case <-r.entered:
		case <-time.After(10 * time.Second):
			t.Fatal("the automatic reload never started")
		}
		released := sync.OnceFunc(func() {
			r.unblock()
			waitFor(t, "the parked prompt to run", func() bool {
				return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) >= 1
			})
		})
		return &g10Fixture{h: h, log: log, release: released}

	case "maintenance:rebuild":
		prov := &blockingSummaryProvider{started: make(chan struct{}), release: make(chan struct{})}
		h := g10NewHost(t, prov, func(spec *Spec) { spec.SessionStore = newFakeStore() })
		log := newEventLog(h)
		h.stateMu.Lock()
		h.binding.agentCtx.Messages = fatMessages(40, 4000)
		h.stateMu.Unlock()
		done := make(chan error, 1)
		go func() {
			_, err := h.Rebuild(ctx)
			done <- err
		}()
		select {
		case <-prov.started:
		case <-time.After(10 * time.Second):
			t.Fatal("the rebuild never reached the provider")
		}
		if snap := h.Snapshot(); snap.Operation != OpRebuild {
			t.Fatalf("Operation = %q, want rebuild", snap.Operation)
		}
		released := sync.OnceFunc(func() {
			close(prov.release)
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the rebuild never finished")
			}
		})
		return &g10Fixture{h: h, log: log, release: released}

	case "maintenance:mcp":
		// The real entry: an idle /mcp switch whose dial is held open, so the host
		// sits in maintMCP with Operation "mcp" published.
		entered := make(chan struct{})
		hold := make(chan struct{})
		url := g10MCPServerURL(t, entered, hold)
		mgr := mcp.Connect(ctx, []mcp.ServerConfig{{Name: "x", URL: url, Disabled: true}}, io.Discard)
		t.Cleanup(func() { _ = mgr.Close() })
		h := g10NewHost(t, &g10ScriptProvider{}, func(spec *Spec) { spec.MCP = mgr })
		log := newEventLog(h)
		done := make(chan error, 1)
		go func() {
			_, err := h.Invoke(ctx, "/mcp x on")
			done <- err
		}()
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("the /mcp switch never reached the server")
		}
		waitFor(t, "the mcp operation to be published", func() bool {
			return h.Snapshot().Operation == OpMCP
		})
		released := sync.OnceFunc(func() {
			close(hold)
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the /mcp switch never finished")
			}
		})
		return &g10Fixture{h: h, log: log, release: released}

	case "maintenance:fetch":
		// Same shape for /models fetch: the catalog request is held open, so the
		// host sits in maintFetch with Operation "fetch" published.
		srv := newP4Server(t)
		p4Gateway(t, "p4-gw", srv.baseURL(), []p4Model{{id: "p4-model-a"}})
		entered, releaseFetch := srv.blockFetch()
		h := g10NewHost(t, &g10ScriptProvider{}, func(spec *Spec) {
			spec.Model = "p4-model-a"
			spec.ProviderName = "p4-gw"
			spec.BaseURL = srv.baseURL()
			spec.Provider = p4Driver(srv.baseURL())
			spec.APIKey = "test-key"
		})
		log := newEventLog(h)
		done := make(chan error, 1)
		go func() {
			_, err := h.FetchModels(ctx)
			done <- err
		}()
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("the catalog fetch never reached the endpoint")
		}
		waitFor(t, "the fetch operation to be published", func() bool {
			return h.Snapshot().Operation == OpFetch
		})
		released := sync.OnceFunc(func() {
			releaseFetch()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the catalog fetch never finished")
			}
		})
		return &g10Fixture{h: h, log: log, release: released}

	case "maintenance:new-resume":
		bs := &g10BlockingStore{
			SessionStore: newFakeStore(),
			entered:      make(chan struct{}),
			release:      make(chan struct{}),
		}
		h := g10NewHost(t, &g10ScriptProvider{}, func(spec *Spec) { spec.SessionStore = bs })
		log := newEventLog(h)
		done := make(chan error, 1)
		go func() {
			_, err := h.Resume(ctx, "sess-parked")
			done <- err
		}()
		select {
		case <-bs.entered:
		case <-time.After(10 * time.Second):
			t.Fatal("the resume never reached the store")
		}
		if snap := h.Snapshot(); snap.Operation != OpNewResume {
			t.Fatalf("Operation = %q, want new-resume", snap.Operation)
		}
		released := sync.OnceFunc(func() {
			close(bs.release)
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the resume never returned")
			}
		})
		return &g10Fixture{h: h, log: log, release: released}
	}
	t.Fatalf("unknown G10 state %q", name)
	return nil
}

// g10Row is one row of the state matrix: the published projection and what
// Cancel answers in that state.
type g10Row struct {
	op        Operation
	busy      bool
	running   bool
	queueable bool
	compact   bool
	cancel    bool
	// submitErr is the error Submit answers with (nil when it accepts); submitState
	// is the state it then reports.
	submitErr   error
	submitState SubmitState
}

// g10Rows is the eleven-cell truth table of spec §4.3 and §9 G10: five states
// plus the six maintenance kinds, one row each.
var g10Rows = map[string]g10Row{
	// idle: nothing runs, and only InputQueueable holds.
	"idle": {op: OpIdle, queueable: true, submitState: SubmitStarted},
	// prompt: a run owns the Cancel key and the keyboard's write guards.
	"prompt": {op: OpPrompt, busy: true, running: true, queueable: true, cancel: true, submitState: SubmitQueued},
	// auto-compact inherits prompt: same semantics, different label.
	"auto-compact": {op: OpAutoCompact, busy: true, running: true, queueable: true, cancel: true, submitState: SubmitQueued},
	// A manual /compact attempt: cancellable, owns the keyboard, not a run.
	"compact-attempt": {op: OpCompactAttempt, busy: true, queueable: true, compact: true, cancel: true, submitState: SubmitQueued},
	// Between two attempts: the spinner stops (Busy false) but the gate owns the
	// keyboard and Cancel has nothing to cancel.
	"attempts-between": {op: OpAttemptsBetween, queueable: true, compact: true, submitState: SubmitQueued},
	// The four maintenance kinds that are neither cancellable nor receiving input.
	"maintenance:reload":     {op: OpReload, busy: true, submitErr: ErrBusy},
	"maintenance:rebuild":    {op: OpRebuild, busy: true, cancel: true, submitErr: ErrBusy},
	"maintenance:mcp":        {op: OpMCP, busy: true, submitErr: ErrBusy},
	"maintenance:fetch":      {op: OpFetch, busy: true, submitErr: ErrBusy},
	"maintenance:new-resume": {op: OpNewResume, busy: true, submitErr: ErrBusy},
	// The auto-reload is the one maintenance kind that takes input: the prompt is
	// merged into its payload instead of refused.
	"maintenance:auto-reload": {op: OpAutoReload, busy: true, queueable: true, submitState: SubmitAwaitingReload},
}

// TestG10_Matrix drives every method through every derived state.
func TestG10_Matrix(t *testing.T) {
	t.Run("the published predicates match the matrix", func(t *testing.T) {
		for _, name := range g10StateNames {
			row := g10Rows[name]
			t.Run(name, func(t *testing.T) {
				fx := g10Build(t, name)
				defer fx.release()
				snap := fx.h.Snapshot()
				if snap.Operation != row.op {
					t.Errorf("Operation = %q, want %q", snap.Operation, row.op)
				}
				if snap.Busy != row.busy {
					t.Errorf("Busy = %v, want %v", snap.Busy, row.busy)
				}
				if snap.Running != row.running {
					t.Errorf("Running = %v, want %v", snap.Running, row.running)
				}
				if snap.InputQueueable != row.queueable {
					t.Errorf("InputQueueable = %v, want %v", snap.InputQueueable, row.queueable)
				}
				if snap.CompactOwnsKeyboard != row.compact {
					t.Errorf("CompactOwnsKeyboard = %v, want %v", snap.CompactOwnsKeyboard, row.compact)
				}
				// The two invariants the matrix rests on.
				fx.h.stateMu.Lock()
				maint := fx.h.maint
				gate := fx.h.gate
				run := fx.h.run
				fx.h.stateMu.Unlock()
				if name == "compact-attempt" {
					if maint == nil || maint.kind != maintCompactAttempt {
						t.Fatalf("maint = %+v, want a compact attempt", maint)
					}
					if !gate.Active {
						t.Error("invariant broken: a compact attempt must imply an active gate")
					}
				}
				if name == "attempts-between" {
					if run != nil || maint != nil {
						t.Fatalf("attempts-between must be idle: run=%v maint=%v", run != nil, maint != nil)
					}
					if !gate.Active {
						t.Error("attempts-between must hold an active gate")
					}
				}
				// The always-readable projections answer in every state.
				_ = fx.h.Commands()
				_ = fx.h.ResumeHint()
				_ = fx.h.ResumeHintBeforeClose()
				_ = fx.h.ListSkills()
				if _, ok := fx.h.SkillDetail("nope"); ok {
					t.Error("SkillDetail(nope) = true in state " + name)
				}
				if _, err := fx.h.ComposePrompt("x", nil); err != nil {
					t.Errorf("ComposePrompt in state %s = %v, want nil", name, err)
				}
				if _, err := fx.h.ListModels(context.Background()); err != nil {
					t.Errorf("ListModels in state %s = %v, want nil", name, err)
				}
				if _, err := fx.h.ListSessions(context.Background(), 1); err != nil {
					t.Errorf("ListSessions in state %s = %v, want nil", name, err)
				}
				if got, _ := fx.h.SubAgentsSnapshot(); len(got) != 0 {
					t.Errorf("SubAgentsSnapshot in state %s = %+v, want empty", name, got)
				}
				// AttachTool answers "no such call" everywhere: the table is empty
				// until the tool-interaction surface lands, and a closing host is the
				// only other answer it has.
				if _, err := fx.h.AttachTool("call-nope"); !isErr(err, ErrNoSuchCall) {
					t.Errorf("AttachTool in state %s = %v, want ErrNoSuchCall", name, err)
				}
			})
		}
	})

	t.Run("Cancel splits by kind", func(t *testing.T) {
		for _, name := range g10StateNames {
			row := g10Rows[name]
			t.Run(name, func(t *testing.T) {
				fx := g10Build(t, name)
				defer fx.release()
				fx.h.stateMu.Lock()
				maint := fx.h.maint
				fx.h.stateMu.Unlock()
				// Only the two cancellable kinds carry a cancel func.
				switch name {
				case "compact-attempt", "maintenance:rebuild":
					if maint == nil || maint.cancel == nil {
						t.Fatalf("maint = %+v, want a canceller for %s", maint, name)
					}
				default:
					if maint != nil && maint.cancel != nil {
						t.Fatalf("maint = %+v, want no canceller for %s", maint, name)
					}
				}
				if got := fx.h.Cancel(); got != row.cancel {
					t.Fatalf("Cancel() = %v, want %v", got, row.cancel)
				}
			})
		}
	})

	t.Run("a cancelled rebuild ends on its own context", func(t *testing.T) {
		prov := &blockingSummaryProvider{started: make(chan struct{}), release: make(chan struct{})}
		h := g10NewHost(t, prov, func(spec *Spec) { spec.SessionStore = newFakeStore() })
		h.stateMu.Lock()
		h.binding.agentCtx.Messages = fatMessages(40, 4000)
		h.stateMu.Unlock()
		done := make(chan error, 1)
		go func() {
			_, err := h.Rebuild(context.Background())
			done <- err
		}()
		select {
		case <-prov.started:
		case <-time.After(10 * time.Second):
			t.Fatal("the rebuild never reached the provider")
		}
		if !h.Cancel() {
			t.Fatal("Cancel() = false during a rebuild, want true")
		}
		// The canceller is the operation's own context, so the provider call it
		// was holding returns: that is what proves maint.cancel was invoked.
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("the cancelled rebuild returned nil, want the cancellation")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("Cancel did not reach the rebuild's context")
		}
	})

	t.Run("every method against every state", func(t *testing.T) {
		// want says only whether the host admitted the call. "Admitted" is not
		// "succeeded": a Resume of an unknown session is admitted and then fails on
		// its own terms, which is why the check below is "not ErrBusy/ErrClosed".
		for _, name := range g10StateNames {
			t.Run(name, func(t *testing.T) {
				fx := g10Build(t, name)
				defer fx.release()
				h := fx.h
				ctx := context.Background()
				maint := strings.HasPrefix(name, "maintenance:")

				admit := func(what string, err error, wantAdmitted bool) {
					t.Helper()
					busy := isErr(err, ErrBusy) || isErr(err, ErrClosed)
					if wantAdmitted && busy {
						t.Errorf("%s in state %s = %v, want it admitted", what, name, err)
					}
					if !wantAdmitted && !busy {
						t.Errorf("%s in state %s = %v, want ErrBusy", what, name, err)
					}
				}

				// SessionView: idle only (it also refuses attempts-between).
				_, err := h.SessionView()
				admit("SessionView", err, name == "idle")

				// The four reports: idle and attempts-between only.
				reportsAdmitted := name == "idle" || name == "attempts-between"
				_, err = h.StatusReport()
				admit("StatusReport", err, reportsAdmitted)
				_, err = h.SessionReport()
				admit("SessionReport", err, reportsAdmitted)
				_, err = h.MemoryReport()
				admit("MemoryReport", err, reportsAdmitted)
				_, err = h.PerfReport(false)
				admit("PerfReport", err, reportsAdmitted)

				// FetchModels first: it is the only probe that could reach a real
				// endpoint, and the fixture's provider ("test-provider") is unknown, so
				// the catalog fetch answers "unavailable" without touching the network.
				// After a /model switch the live provider would be a resolved gateway.
				_, err = h.FetchModels(ctx)
				admit("FetchModels", err, name == "idle")
				if name == "idle" {
					// FetchModels holds the maintenance slot while it runs; the idle
					// column must see it released again, or the cells below would be
					// refused for the wrong reason.
					g10RequireSlotFree(t, h, "FetchModels")
				}

				// SetModel / SetThinking: allowed while a run is in flight or in the
				// attempts-between compaction wait (operator may explicitly fix the
				// model/config), refused while a manual compaction attempt is in flight
				// or in maintenance.
				configAdmitted := name == "idle" || name == "prompt" || name == "auto-compact" || name == "attempts-between"
				_, err = h.SetModel(ctx, "g10-other-model")
				admit("SetModel", err, configAdmitted)
				_, err = h.SetThinking(ctx, agentcore.ThinkingHigh)
				admit("SetThinking", err, configAdmitted)

				// SetMCP: idle only. Like FetchModels it holds the maintenance slot
				// (maintMCP), so the idle column runs the real switch (the fixture
				// configures server "x") and checks the slot came back.
				_, err = h.SetMCP(ctx, "x", true)
				admit("SetMCP", err, name == "idle")
				if name == "idle" {
					if err != nil {
						t.Fatalf("SetMCP in idle = %v, want nil", err)
					}
					g10RequireSlotFree(t, h, "SetMCP")
				}

				// Compact: idle, and attempts-between where it is the retry. It runs
				// last among the mutating calls because a successful retry clears the
				// gate this state is defined by.
				//
				// The order is load-bearing in the other direction too: a Compact that
				// FAILED would leave the sticky gate set, and every later cell of this
				// column would then be refused for the wrong reason (the gate, not the
				// method under test). The idle column therefore asserts the call really
				// succeeded — the fixture's context is empty, so it is a no-op — rather
				// than only "was not ErrBusy".
				if name != "attempts-between" {
					_, err = h.Compact(ctx)
					admit("Compact", err, name == "idle")
					if name == "idle" && err != nil {
						t.Fatalf("Compact in idle = %v, want nil: a failed attempt would set the sticky gate and poison the rest of this column", err)
					}
					if name == "idle" {
						g10RequireSlotFree(t, h, "Compact")
					}
				}

				// Rebuild / Reload / NewSession / Resume: idle only.
				_, err = h.Rebuild(ctx)
				admit("Rebuild", err, name == "idle")
				_, err = h.Reload(ctx)
				admit("Reload", err, name == "idle" || name == "attempts-between")
				_, err = h.NewSession(ctx)
				admit("NewSession", err, name == "idle")
				_, err = h.Resume(ctx, "sess-missing")
				admit("Resume", err, name == "idle")

				// The two command shapes: a read-only one and a writing one.
				_, err = h.Invoke(ctx, "/status")
				if name == "idle" || name == "attempts-between" {
					if err != nil {
						t.Errorf("Invoke(/status) in state %s = %v, want nil", name, err)
					}
				} else if !isErr(err, ErrBusy) {
					t.Errorf("Invoke(/status) in state %s = %v, want ErrBusy", name, err)
				}
				_, err = h.Invoke(ctx, "/model g10-via-invoke")
				switch {
				case name == "idle" || name == "prompt" || name == "auto-compact" || name == "attempts-between":
					if err != nil {
						t.Errorf("Invoke(/model) in state %s = %v, want nil", name, err)
					}
				default:
					if !isErr(err, ErrBusy) {
						t.Errorf("Invoke(/model) in state %s = %v, want ErrBusy", name, err)
					}
				}
				// A maintenance op refuses every command, /help included.
				if maint {
					if _, err := h.Invoke(ctx, "/help"); !isErr(err, ErrBusy) {
						t.Errorf("Invoke(/help) in state %s = %v, want ErrBusy", name, err)
					}
				}
			})
		}
	})

	t.Run("Close waits for the /mcp switch and the /models fetch", func(t *testing.T) {
		// Both operations now hold the maintenance slot, so the finalizer's step 2
		// (`<-maint.done`) is what makes Close wait for them. Before that they ran
		// outside the slot and Close could return while the manager was mid-dial.
		for _, kind := range []string{"maintenance:mcp", "maintenance:fetch"} {
			t.Run(kind, func(t *testing.T) {
				t.Setenv("PIGO_HOME", t.TempDir())
				fx := g10Build(t, kind)

				// A short caller budget must expire: the finalizer is parked on the
				// operation's done channel, not on anything the caller controls.
				short, cancelShort := context.WithTimeout(context.Background(), 20*time.Millisecond)
				err := fx.h.Close(short)
				cancelShort()
				if !isErr(err, ErrCloseTimeout) {
					t.Fatalf("Close with a short budget while %s is in flight = %v, want ErrCloseTimeout", kind, err)
				}

				// Neither kind has a canceller, so the operation is waited out rather
				// than dropped: releasing it lets the slot clear and the finalizer
				// walk on to close(closeDone).
				fx.release()
				final, cancelFinal := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancelFinal()
				if err := fx.h.Close(final); err != nil {
					t.Fatalf("Close after %s finished = %v, want nil", kind, err)
				}
			})
		}
	})

	t.Run("Submit against every state", func(t *testing.T) {
		for _, name := range g10StateNames {
			row := g10Rows[name]
			t.Run(name, func(t *testing.T) {
				fx := g10Build(t, name)
				defer fx.release()
				res, err := fx.h.Submit(context.Background(), SubmitRequest{Raw: "matrix submit"})
				if row.submitErr != nil {
					if !isErr(err, row.submitErr) {
						t.Fatalf("Submit in state %s = (%+v, %v), want %v", name, res, err, row.submitErr)
					}
					return
				}
				if err != nil {
					t.Fatalf("Submit in state %s = %v, want nil", name, err)
				}
				if res.State != row.submitState {
					t.Fatalf("Submit in state %s reported %v, want %v", name, res.State, row.submitState)
				}
			})
		}
	})

	// The state-specific cells the matrix's columns alone cannot express: what the
	// two writing commands do to `desired`, what an idle /mcp switch does to the
	// next request, both /models fetch cells, both /compact cells, and the fact
	// that the host never intercepts /skill.
	t.Run("invoke writes desired while a run is in flight", g10InvokeWritesDesired)
	t.Run("idle /mcp switch reaches the next request", g10MCPTakesEffectIdle)
	t.Run("/models fetch idle and busy", g10ModelsFetchIdleAndBusy)
	t.Run("/compact refusal and retry", g10CompactRefusalAndRetry)
	t.Run("/skill is not intercepted", g10SkillIsNotIntercepted)
}

// g10InvokeWritesDesired drives the commandLive → desired write-back path while a
// run is in flight: /model and /think update the desired generation and publish
// it as Snapshot.Pending, the applied generation and the request already on the
// wire keep the old one, and the NEXT run switches. It also covers the two
// /models fetch cells (refused while a run is in flight, writing the desired
// catalog when idle).
func g10InvokeWritesDesired(t *testing.T) {
	const providerName = "p4-gw"
	t.Setenv("PIGO_HOME", t.TempDir())
	srv := newP4Server(t)
	p4Gateway(t, providerName, srv.baseURL(), []p4Model{{id: "p4-a"}, {id: "p4-b"}})
	hold := make(chan struct{})
	srv.setChat(func(n int, req p4ChatRequest) p4Reply {
		if n == 1 {
			<-hold
		}
		return p4Reply{Text: "answer"}
	})
	h, err := New(Spec{
		Model:        "p4-a",
		ProviderName: providerName,
		APIKey:       "test-key",
		BaseURL:      srv.baseURL(),
		Provider:     p4Driver(srv.baseURL()),
		Reloader:     newFakeReloader(),
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)
	ctx := context.Background()

	if res, err := h.Submit(ctx, SubmitRequest{Raw: "go"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(t, "the request to reach the endpoint", func() bool { return srv.chatCount() == 1 })
	appliedBefore := hh.applied.Load()

	// /model and /think while the run is in flight: both are admitted and both
	// write the desired generation only.
	if _, err := h.Invoke(ctx, "/model p4-b"); err != nil {
		t.Fatalf("Invoke(/model p4-b) during a run = %v, want nil", err)
	}
	if _, err := h.Invoke(ctx, "/think high"); err != nil {
		t.Fatalf("Invoke(/think high) during a run = %v, want nil", err)
	}
	snap := h.Snapshot()
	if snap.Pending == nil || snap.Pending.ID != "p4-b" || snap.Pending.Thinking != agentcore.ThinkingHigh {
		t.Fatalf("Snapshot.Pending = %+v, want the desired p4-b/high", snap.Pending)
	}
	if snap.Model.ID != "p4-a" || snap.Model.Thinking != "" {
		t.Fatalf("Snapshot.Model = %+v, want the applied p4-a with no thinking level", snap.Model)
	}
	if got := hh.applied.Load(); got != appliedBefore {
		t.Error("the commands replaced the applied generation: a write must only move desired")
	}
	if got := srv.requestModels(); len(got) != 1 || got[0] != "p4-a" {
		t.Fatalf("requests = %v, want the one already on the wire for p4-a", got)
	}

	// /models fetch is refused in prompt and leaves everything alone.
	before := len(srv.requestModels())
	if _, err := h.Invoke(ctx, "/models fetch"); !isErr(err, ErrBusy) {
		t.Fatalf("Invoke(/models fetch) during a run = %v, want ErrBusy", err)
	}
	if got := hh.desired.Load(); got.Model != "p4-b" || len(got.Fetched) != 0 {
		t.Errorf("desired = %+v after the refused fetch, want the pending switch and no catalog", got)
	}
	if got := hh.applied.Load(); got != appliedBefore {
		t.Error("the refused fetch moved the applied generation")
	}
	if got := len(srv.requestModels()); got != before {
		t.Errorf("requests after the refused fetch = %d, want %d (no new request)", got, before)
	}

	// The next run is where the switch lands.
	close(hold)
	waitFor(t, "the first run to end", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
	})
	if res, err := h.Submit(ctx, SubmitRequest{Raw: "second"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("second Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(t, "the second run to reach the endpoint", func() bool { return srv.chatCount() == 2 })
	waitFor(t, "the second run to end", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 2
	})
	if got := srv.requestModels(); got[1] != "p4-b" {
		t.Fatalf("the second run asked for %q, want the switched %q", got[1], "p4-b")
	}
}

// g10MCPTakesEffectIdle pins the /mcp cell: in idle a switch publishes the new
// tool set and the very next run's request carries it. (During a run SetMCP is
// ErrBusy, which the matrix above already asserts.)
func g10MCPTakesEffectIdle(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	url := g10MCPServerURL(t, nil, nil)
	mgr := mcp.Connect(context.Background(), []mcp.ServerConfig{{Name: "x", URL: url, Disabled: true}}, io.Discard)
	t.Cleanup(func() { _ = mgr.Close() })

	prov := &g10ScriptProvider{}
	h := g10NewHost(t, prov, func(spec *Spec) { spec.MCP = mgr })
	log := newEventLog(h)
	ctx := context.Background()

	// The server is configured but off, so its tool is not advertised yet.
	wantTool := mcp.ToolNamePrefix + "x__echo"
	if names := snapshotToolNames(h.Snapshot()); containsString(names, wantTool) {
		t.Fatalf("Snapshot.Tools already carries %q before the switch: %v", wantTool, names)
	}

	out, err := h.Invoke(ctx, "/mcp x on")
	if err != nil {
		t.Fatalf("Invoke(/mcp x on) in idle = %v, want nil", err)
	}
	if !strings.Contains(out.Text, "mcp: x on") {
		t.Errorf("Invoke(/mcp x on) text = %q, want the switch confirmation", out.Text)
	}
	// Both halves of the switch: statuses sampled and the tool list realigned.
	if names := snapshotToolNames(h.Snapshot()); !containsString(names, wantTool) {
		t.Fatalf("Snapshot.Tools = %v after the switch, want %q", names, wantTool)
	}
	snap := h.Snapshot()
	if len(snap.MCP) != 1 || snap.MCP[0].Name != "x" || !snap.MCP[0].Active {
		t.Fatalf("Snapshot.MCP = %+v, want server x active", snap.MCP)
	}

	// The next run's request carries the new tool: the model is told about it.
	if res, err := h.Submit(ctx, SubmitRequest{Raw: "hello"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(t, "the run to end", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
	})
	var tools []string
	for _, tool := range prov.lastRequest().Context.Tools {
		tools = append(tools, tool.Name())
	}
	if !containsString(tools, wantTool) {
		t.Fatalf("the run's CompletionRequest carried %v, want %q", tools, wantTool)
	}

	// The switch back off, driven through the setter directly: the SetResult it
	// returns must be the POST-operation snapshot. A snapshot taken while the slot
	// was still held would report Operation "mcp" for an operation that has
	// already finished, and the front-end would paint a maintenance state that
	// nothing is in.
	res, err := h.SetMCP(ctx, "x", false)
	if err != nil {
		t.Fatalf("SetMCP(x, false): %v", err)
	}
	if got := res.Snapshot.Operation; got != OpIdle {
		t.Errorf("SetResult.Snapshot.Operation = %q, want %q (the slot is settled before the result is taken)", got, OpIdle)
	}
	if names := snapshotToolNames(res.Snapshot); containsString(names, wantTool) {
		t.Errorf("SetResult.Snapshot.Tools still carries %q after switching the server off: %v", wantTool, names)
	}
	g10RequireSlotFree(t, h, "SetMCP(off)")
}

// g10ModelsFetchIdleAndBusy pins both /models fetch cells: a run refuses it and
// changes nothing, while idle writes the catalog into the desired generation (the
// one field G10 reads directly, because Fetched has no snapshot projection).
func g10ModelsFetchIdleAndBusy(t *testing.T) {
	const providerName = "p4-gw"
	t.Setenv("PIGO_HOME", t.TempDir())
	srv := newP4Server(t)
	srv.setFetched([]string{"p4-fetched-a", "p4-fetched-b"})
	p4Gateway(t, providerName, srv.baseURL(), []p4Model{{id: "p4-a"}})
	h, err := New(Spec{
		Model:        "p4-a",
		ProviderName: providerName,
		APIKey:       "test-key",
		BaseURL:      srv.baseURL(),
		Provider:     p4Driver(srv.baseURL()),
		Reloader:     newFakeReloader(),
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	ctx := context.Background()

	// Idle: the fetch succeeds and writes desired.Fetched.
	if _, err := h.Invoke(ctx, "/models fetch"); err != nil {
		t.Fatalf("Invoke(/models fetch) in idle = %v, want nil", err)
	}
	fetched := hh.desired.Load().Fetched
	if len(fetched) != 2 || fetched[0].ID != "p4-fetched-a" || fetched[1].ID != "p4-fetched-b" {
		t.Fatalf("desired.Fetched = %+v, want the endpoint's two ids", fetched)
	}
	for _, c := range fetched {
		if c.Provider != providerName || c.Label == "" {
			t.Errorf("desired.Fetched[%q] = %+v, want the provider and label filled", c.ID, c)
		}
	}

	// During a run it is refused: ErrBusy, and neither generation moves.
	prov := &blockingProvider{started: make(chan struct{})}
	h2, err := New(Spec{
		Model:        "p4-a",
		ProviderName: providerName,
		APIKey:       "test-key",
		BaseURL:      srv.baseURL(),
		Provider:     prov,
		Reloader:     newFakeReloader(),
	}, nil)
	if err != nil {
		t.Fatalf("New (second host): %v", err)
	}
	t.Cleanup(func() { _ = h2.Close(context.Background()) })
	hh2 := h2.(*agentHost)
	if res, err := h2.Submit(ctx, SubmitRequest{Raw: "go"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	select {
	case <-prov.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the run never reached the provider")
	}
	appliedBefore := hh2.applied.Load()
	desiredBefore := hh2.desired.Load()
	if _, err := h2.Invoke(ctx, "/models fetch"); !isErr(err, ErrBusy) {
		t.Fatalf("Invoke(/models fetch) during a run = %v, want ErrBusy", err)
	}
	if hh2.desired.Load() != desiredBefore {
		t.Error("the refused fetch replaced the desired generation")
	}
	if hh2.applied.Load() != appliedBefore {
		t.Error("the refused fetch replaced the applied generation")
	}
	if got := len(hh2.desired.Load().Fetched); got != 0 {
		t.Errorf("desired.Fetched has %d entries after a refused fetch, want none", got)
	}
}

// g10CompactRefusalAndRetry pins the two /compact cells: an attempt in flight
// refuses another one without spending a request, and between two attempts the
// retry runs exactly once.
func g10CompactRefusalAndRetry(t *testing.T) {
	t.Run("a compaction attempt in flight refuses another", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		prov := &blockingSummaryProvider{started: make(chan struct{}), release: make(chan struct{})}
		h := g10NewHost(t, prov, func(spec *Spec) { spec.SessionStore = newFakeStore() })
		h.stateMu.Lock()
		h.binding.agentCtx.Messages = fatMessages(40, 4000)
		h.stateMu.Unlock()
		done := make(chan error, 1)
		go func() {
			_, err := h.Compact(context.Background())
			done <- err
		}()
		select {
		case <-prov.started:
		case <-time.After(10 * time.Second):
			t.Fatal("the compaction attempt never reached the provider")
		}
		calls := prov.callCount()
		if _, err := h.Invoke(context.Background(), "/compact"); !isErr(err, ErrBusy) {
			t.Fatalf("Invoke(/compact) during an attempt = %v, want ErrBusy", err)
		}
		if _, err := h.Compact(context.Background()); !isErr(err, ErrBusy) {
			t.Fatalf("Compact during an attempt = %v, want ErrBusy", err)
		}
		if got := prov.callCount(); got != calls {
			t.Errorf("provider calls = %d, want %d: a refused attempt must not spend a request", got, calls)
		}
		close(prov.release)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the compaction attempt never finished")
		}
	})

	t.Run("between two attempts the retry runs exactly once", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		prov := &failThenReplyProvider{failures: 1, reply: "answer"}
		h := g10NewHost(t, prov, func(spec *Spec) { spec.SessionStore = newFakeStore() })
		h.stateMu.Lock()
		h.binding.agentCtx.Messages = fatMessages(40, 4000)
		h.stateMu.Unlock()
		ctx := context.Background()
		if _, err := h.Compact(ctx); err == nil {
			t.Fatal("the first Compact succeeded, want the injected failure")
		}
		if snap := h.Snapshot(); snap.Operation != OpAttemptsBetween || !snap.Gate.Active {
			t.Fatalf("after the failure: (%q, %+v), want attempts-between with the gate set", snap.Operation, snap.Gate)
		}
		before := prov.callCount()
		if _, err := h.Invoke(ctx, "/compact"); err != nil {
			t.Fatalf("Invoke(/compact) between attempts = %v, want the retry to run", err)
		}
		if got := prov.callCount() - before; got != 1 {
			t.Errorf("the retry spent %d requests, want exactly 1", got)
		}
		if snap := h.Snapshot(); snap.Gate.Active {
			t.Errorf("gate after a successful retry = %+v, want it cleared", snap.Gate)
		}
	})
}

// g10SkillIsNotIntercepted pins the /skill row of the slash matrix: the host
// never blocks it and never expands it itself — a known /skill line comes back as
// a prompt, because the UI is the only defence for the two compact states.
func g10SkillIsNotIntercepted(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	skills := []*runtime.Skill{
		{Frontmatter: runtime.SkillFrontmatter{Name: "review", Description: "review a change"}, Body: "Review $1."},
	}
	h := g10NewHost(t, &g10ScriptProvider{}, func(spec *Spec) { spec.Skills = skills })
	ctx := context.Background()

	out, err := h.Invoke(ctx, "/skill review draft")
	if err != nil {
		t.Fatalf("Invoke(/skill review draft) = %v, want nil", err)
	}
	if out.Prompt == "" {
		t.Fatalf("Invoke(/skill review draft) returned no prompt (text %q): the host does not expand /skill", out.Text)
	}
	if !strings.Contains(out.Prompt, "Review draft.") {
		t.Errorf("the returned prompt = %q, want the expanded skill body", out.Prompt)
	}
	// An unknown name answers with the catalog and no prompt, exactly like the
	// REPL — the host does not decide it is an error.
	unknown, err := h.Invoke(ctx, "/skill no-such-skill")
	if err != nil {
		t.Fatalf("Invoke(/skill no-such-skill) = %v, want nil", err)
	}
	if unknown.Prompt != "" {
		t.Errorf("an unknown skill returned a prompt: %q", unknown.Prompt)
	}
	if !strings.Contains(unknown.Text, "unknown skill") || !strings.Contains(unknown.Text, "skills:") {
		t.Errorf("unknown-skill text = %q, want the message and the skill listing", unknown.Text)
	}
}

// callCount reports how many stream calls the blocking summarizer served, so a
// refused attempt can prove it spent no request.
func (p *blockingSummaryProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// g10MCPServerURL starts a loopback MCP server that answers the handshake with
// one "echo" tool. When hold is non-nil the handshake waits for it to be closed
// (so a /mcp switch can be observed mid-dial) and entered, when non-nil, is
// closed once that handshake arrives. It is the one MCP fixture the G10 cells
// share, so "the switch is in flight" and "the switch finished" use the same
// server.
func g10MCPServerURL(t *testing.T, entered, hold chan struct{}) string {
	t.Helper()
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		_ = json.Unmarshal(body, &req)
		if hold != nil && req.Method == "initialize" {
			if entered != nil {
				once.Do(func() { close(entered) })
			}
			// The request's own context bounds the wait: a cancelled switch must not
			// leave the handler parked forever.
			select {
			case <-hold:
			case <-r.Context().Done():
			}
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"protocolVersion":%q,"serverInfo":{"name":"g10-demo"},"capabilities":{"tools":{}}}}`, req.ID, mcp.ProtocolVersion)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"tools":[{"name":"echo","description":"echo back","inputSchema":{"type":"object"}}]}}`, req.ID)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// g10RequireSlotFree asserts the host is back to a plain idle: no run slot, no
// maintenance slot, and Operation published as idle. It is the guard for the two
// operations that hold the maintenance slot (/mcp and /models fetch): a forgotten
// fin would leave the slot registered, and the next cell of the matrix would then
// be refused by the slot rather than by the method's own rule.
func g10RequireSlotFree(t *testing.T, h *agentHost, what string) {
	t.Helper()
	h.stateMu.Lock()
	run, maint := h.run, h.maint
	h.stateMu.Unlock()
	if run != nil || maint != nil {
		t.Fatalf("%s left a slot registered: run=%v maint=%v", what, run != nil, maint != nil)
	}
	if op := h.Snapshot().Operation; op != OpIdle {
		t.Fatalf("after %s Operation = %q, want idle", what, op)
	}
}

// snapshotToolNames lists the tool names a snapshot advertises.
func snapshotToolNames(s Snapshot) []string {
	out := make([]string, 0, len(s.Tools))
	for _, t := range s.Tools {
		out = append(out, t.Name)
	}
	return out
}

// containsString reports whether list holds want.
func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// g10SlashWant is what the host must answer for one slash line in one state.
type g10SlashWant int

const (
	// slashAdmitted: the gate lets the line through. It may still answer with a
	// message, a usage line, ErrNotACommand (for a command the host exposes only
	// as a Host method, like /memory and /rebuild) or an error of its own — those
	// are the command's answers, not the gate's.
	slashAdmitted g10SlashWant = iota
	// slashRefused: the gate answers ErrBusy.
	slashRefused
)

// g10SlashRow is one row of the slash four-state matrix (spec §4.3): the command
// and its answer in each state. idle is included because it is the state the
// matrix's columns are contrasted with; maintenance refuses every line.
type g10SlashRow struct {
	line           string
	idle           g10SlashWant
	prompt         g10SlashWant
	compactAttempt g10SlashWant
	between        g10SlashWant
}

// g10SlashMatrix is §4.3's two tables, row by row.
var g10SlashMatrix = []g10SlashRow{
	// /exit and /quit are the front-end's: it intercepts them before Invoke, so
	// the gate never refuses them outside maintenance.
	{"/exit", slashAdmitted, slashAdmitted, slashAdmitted, slashAdmitted},
	{"/quit", slashAdmitted, slashAdmitted, slashAdmitted, slashAdmitted},
	// /help is always admitted by the compaction allow-list.
	{"/help", slashAdmitted, slashAdmitted, slashAdmitted, slashAdmitted},
	// The read-only reports: refused while a run is in flight (idleOnly), admitted
	// between two attempts (the allow-list's !attemptInFlight branch).
	{"/status", slashAdmitted, slashRefused, slashRefused, slashAdmitted},
	{"/session", slashAdmitted, slashRefused, slashRefused, slashAdmitted},
	// (/memory is not in the shared registry, so the host answers ErrNotACommand
	// once the gate admits it: the TUI intercepts it and calls MemoryReport. What
	// the matrix pins is that the gate refuses it while a run is in flight.)
	{"/memory", slashAdmitted, slashRefused, slashRefused, slashAdmitted},
	{"/perf", slashAdmitted, slashRefused, slashRefused, slashAdmitted},
	// The desired-configuration writes: admitted while a run is in flight and
	// between compaction attempts (operator fix), refused while a manual attempt
	// is in flight or in maintenance.
	{"/model g10-other", slashAdmitted, slashAdmitted, slashRefused, slashAdmitted},
	{"/think high", slashAdmitted, slashAdmitted, slashRefused, slashAdmitted},
	{"/effect x", slashAdmitted, slashAdmitted, slashRefused, slashRefused},
	// The read-only catalog: admitted while a run is in flight, refused while
	// compacting.
	{"/models", slashAdmitted, slashAdmitted, slashRefused, slashRefused},
	// /models fetch writes the desired catalog, so it is refused in both compact
	// states AND while a run is in flight.
	{"/models fetch", slashAdmitted, slashRefused, slashRefused, slashRefused},
	// /compact is the retry between attempts and nothing else.
	{"/compact", slashAdmitted, slashRefused, slashRefused, slashAdmitted},
	// /mcp /rebuild /reload need an idle context. (/rebuild, like /memory, is a
	// Host method with no registry entry: admitted in idle, refused elsewhere.)
	{"/mcp srv on", slashAdmitted, slashRefused, slashRefused, slashRefused},
	{"/rebuild", slashAdmitted, slashRefused, slashRefused, slashRefused},
	{"/reload", slashAdmitted, slashRefused, slashRefused, slashAdmitted},
	// /resume and /new are called directly by the front-end; the gate refuses
	// them where the Host method would.
	{"/resume sess-x", slashAdmitted, slashRefused, slashRefused, slashRefused},
	{"/new", slashAdmitted, slashRefused, slashRefused, slashRefused},
	// /trust /sh /jobs: admitted while a run is in flight (not in idleOnly),
	// refused in both compaction states.
	{"/trust", slashAdmitted, slashAdmitted, slashRefused, slashRefused},
	{"/sh echo hi", slashAdmitted, slashAdmitted, slashRefused, slashRefused},
	{"/jobs", slashAdmitted, slashAdmitted, slashRefused, slashRefused},
	// /skill is the UI's (it never reaches Invoke from the TUI), so the host
	// neither intercepts it nor refuses it where a run is in flight.
	{"/skill review draft", slashAdmitted, slashAdmitted, slashRefused, slashRefused},
}

// TestG10_Slash drives every command of the slash matrix through the four states
// (plus maintenance) through Invoke.
func TestG10_Slash(t *testing.T) {
	states := []struct {
		name string
		want func(g10SlashRow) g10SlashWant
	}{
		{"idle", func(r g10SlashRow) g10SlashWant { return r.idle }},
		{"prompt", func(r g10SlashRow) g10SlashWant { return r.prompt }},
		{"compact-attempt", func(r g10SlashRow) g10SlashWant { return r.compactAttempt }},
		{"attempts-between", func(r g10SlashRow) g10SlashWant { return r.between }},
		// Maintenance refuses every command, whichever one it is.
		{"maintenance:reload", func(g10SlashRow) g10SlashWant { return slashRefused }},
	}
	for _, st := range states {
		t.Run(st.name, func(t *testing.T) {
			t.Setenv("PIGO_HOME", t.TempDir())
			fx := g10Build(t, st.name)
			defer fx.release()
			ctx := context.Background()
			// A known skill makes /skill <name> a real expansion rather than an
			// unknown-name message.
			fx.h.stateMu.Lock()
			skills := []*runtime.Skill{
				{Frontmatter: runtime.SkillFrontmatter{Name: "review", Description: "review a change"}, Body: "Review $1."},
			}
			fx.h.binding.skills = skills
			fx.h.skillRefs = projectSkills(skills)
			fx.h.publishSnapshotLocked()
			fx.h.stateMu.Unlock()

			// Execution order, not matrix order: two lines move state, so they are
			// pinned to the ends.
			//   - /models fetch runs FIRST: it is the only line that can reach a real
			//     endpoint, and the fixture's own provider ("test-provider") is
			//     unknown, so the fetch answers "unavailable" without any network.
			//     After a /model switch the live provider would be a real gateway.
			//   - /compact runs LAST: between two attempts it clears the gate that
			//     defines the state.
			rows := make([]g10SlashRow, 0, len(g10SlashMatrix))
			var compact g10SlashRow
			hasCompact := false
			for _, r := range g10SlashMatrix {
				switch r.line {
				case "/models fetch":
					rows = append([]g10SlashRow{r}, rows...)
				case "/compact":
					compact, hasCompact = r, true
				default:
					rows = append(rows, r)
				}
			}
			if hasCompact {
				rows = append(rows, compact)
			}

			for _, row := range rows {
				want := st.want(row)
				_, err := fx.h.Invoke(ctx, row.line)
				refused := isErr(err, ErrBusy)
				switch want {
				case slashRefused:
					if !refused {
						t.Errorf("Invoke(%q) = %v, want ErrBusy", row.line, err)
					}
				case slashAdmitted:
					if refused {
						t.Errorf("Invoke(%q) = %v, want it admitted", row.line, err)
					}
				}
			}
		})
	}
}
