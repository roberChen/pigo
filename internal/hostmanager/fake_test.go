// This file is the hostmanager test fixture: a scripted agenthost.Host that
// lets the manager tests drive the exact event sequence, close timing and policy
// switches they assert on, without a provider or a tool registry.
package hostmanager

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/runtime"
)

// fakeHost is a scriptable Host. It records the policy calls the manager makes
// and publishes whatever events the test sends.
type fakeHost struct {
	mu       sync.Mutex
	events   chan agenthost.Event
	snap     agenthost.Snapshot
	history  agentcore.MessageList
	viewRev  uint64
	closed   bool
	closeRes agenthost.CloseResult
	closeErr error

	// recorded policy calls
	denyCalls   []bool
	grantClears int
	closes      int

	// recorded owner-detach auto-run cancellations (agenthost.AutoRunCanceller).
	autoCancelCalls  int
	autoCancelCause  error
	autoCancelReturn bool

	// optional observers of the policy/close calls, used by the ordering tests.
	// They run after the fake's own mutex is released so a hook can call back
	// into the manager (an owner-lookup or a mid-shutdown Call) without
	// deadlocking.
	onDeny       func(deny bool)
	onClearGrant func()
	onClose      func()

	// scripted behaviour
	submitResult agenthost.SubmitResult
	submitErr    error
	submits      []agenthost.SubmitRequest
	cancelRes    agenthost.CancelResult
	invokeOut    agenthost.Outcome
	invokeErr    error
	binary       []string
	composeOut   agenthost.ComposedPrompt
	composes     int

	// sub-agents reported by SubAgentsSnapshot (the session's job projection).
	subAgents        []agenthost.SubAgentSnapshot
	subAgentsVersion uint64
	cwd              string
	onSubmit         func()
	closeGate        chan struct{}

	// scripted maintenance/configuration behaviour, used by the concurrency
	// tests: an operation that fails with a host sentinel (ErrBusy in
	// maintenance, ErrClosed while closing), or that blocks on a gate so a test
	// can observe a maintenance window.
	compactErr     error
	rebuildErr     error
	reloadErr      error
	setErr         error
	setMCPErr      error
	fetchErr       error
	compactGate    chan struct{}
	onCompactEnter func()
	// pendingSet makes SetModel/SetThinking write a pending generation instead
	// of applying it, which is what a running host does (§4.3).
	pendingSet bool

	// toolCall attachments (P7): keyed by call id, live while registered.
	toolCalls   map[string]*fakeToolCall
	toolAttachN int
}

// fakeToolCall is one live tool call the manager can attach to. Views is the
// channel the test publishes tool views on; Inputs records what tool.input
// delivered; detached is closed by AttachTool's Detach.
type fakeToolCall struct {
	views    chan agenthost.ToolViewFrame
	inputs   chan agentcore.ToolInput
	detached chan struct{}
	sendErr  error
	attached bool
	viewSeq  uint64
}

func newFakeHost(cwd string) *fakeHost {
	h := &fakeHost{
		events: make(chan agenthost.Event, 64),
		history: agentcore.MessageList{
			agentcore.UserMessage{
				RoleField: agentcore.RoleUser,
				Content:   agentcore.ContentList{agentcore.NewTextContent("hello")},
				Timestamp: 1700000000000,
			},
		},
		cwd: cwd,
	}
	h.snap = agenthost.Snapshot{
		Rev:            1,
		Session:        agenthost.SessionInfo{ID: "s", Cwd: cwd, CreatedAt: time.Unix(1700000000, 0).UTC(), UpdatedAt: time.Unix(1700000001, 0).UTC()},
		Model:          agenthost.ModelInfo{ID: "fake-model", Provider: "fake"},
		Operation:      agenthost.OpIdle,
		InputQueueable: true,
		Tools:          []agenthost.ToolInfo{},
		Skills:         []agenthost.SkillRef{},
		MCP:            []agenthost.ServerStatus{},
	}
	h.submitResult = agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r1"}
	h.closeRes = agenthost.CloseResult{Closed: true, ResumeHint: "pigo --resume s"}
	return h
}

// emit publishes one event to the manager's pump.
func (h *fakeHost) emit(ev agenthost.Event) {
	h.events <- ev
}

// publish bumps the snapshot rev and signals the snapshot-changed hook.
func (h *fakeHost) publish(rev uint64) {
	h.mu.Lock()
	h.snap.Rev = rev
	h.mu.Unlock()
}

func (h *fakeHost) Snapshot() agenthost.Snapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.snap
}

func (h *fakeHost) SubAgentsSnapshot() ([]agenthost.SubAgentSnapshot, uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]agenthost.SubAgentSnapshot(nil), h.subAgents...), h.subAgentsVersion
}

func (h *fakeHost) ResumeHint() string { return "pigo --resume s" }

func (h *fakeHost) ResumeHintBeforeClose() string { return "pigo --resume s" }

func (h *fakeHost) Commands() []agenthost.CommandInfo {
	return []agenthost.CommandInfo{{Name: "/status", Description: "show status"}}
}

func (h *fakeHost) SessionView() (agenthost.SessionView, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.snap.Busy {
		return agenthost.SessionView{}, hostapi.ErrBusy
	}
	return agenthost.SessionView{Snapshot: h.snap, History: append(agentcore.MessageList(nil), h.history...)}, nil
}

func (h *fakeHost) StatusReport() (string, error)  { return "status", nil }
func (h *fakeHost) SessionReport() (string, error) { return "session", nil }
func (h *fakeHost) MemoryReport() (string, error)  { return "memory", nil }
func (h *fakeHost) PerfReport(reset bool) (string, error) {
	if reset {
		return "perf reset", nil
	}
	return "perf", nil
}

func (h *fakeHost) Submit(ctx context.Context, req agenthost.SubmitRequest) (agenthost.SubmitResult, error) {
	h.mu.Lock()
	h.submits = append(h.submits, req)
	res, err := h.submitResult, h.submitErr
	hook := h.onSubmit
	h.mu.Unlock()
	if hook != nil {
		hook()
	}
	return res, err
}

func (h *fakeHost) Cancel() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cancelRes.Stopped
}

func (h *fakeHost) NewSession(ctx context.Context) (agenthost.SessionResult, error) {
	return agenthost.SessionResult{}, nil
}

func (h *fakeHost) Resume(ctx context.Context, id string) (agenthost.SessionResult, error) {
	return agenthost.SessionResult{}, nil
}

func (h *fakeHost) ListSessions(ctx context.Context, limit int) ([]agenthost.SessionSummary, error) {
	return nil, nil
}

func (h *fakeHost) Close(ctx context.Context) error {
	h.mu.Lock()
	gate := h.closeGate
	h.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return agenthost.ErrCloseTimeout
		}
	}
	h.mu.Lock()
	h.closes++
	hook := h.onClose
	h.mu.Unlock()
	if hook != nil {
		hook()
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return h.closeErr
	}
	h.closed = true
	h.mu.Unlock()
	close(h.events)
	return h.closeErr
}

func (h *fakeHost) Compact(ctx context.Context) (agenthost.CompactResult, error) {
	h.mu.Lock()
	gate := h.compactGate
	hook := h.onCompactEnter
	err := h.compactErr
	h.mu.Unlock()
	if hook != nil {
		hook()
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return agenthost.CompactResult{}, ctx.Err()
		}
	}
	if err != nil {
		return agenthost.CompactResult{}, err
	}
	return agenthost.CompactResult{Applied: true, Summary: "compacted"}, nil
}

func (h *fakeHost) Rebuild(ctx context.Context) (agenthost.RebuildResult, error) {
	h.mu.Lock()
	err := h.rebuildErr
	h.mu.Unlock()
	if err != nil {
		return agenthost.RebuildResult{}, err
	}
	return agenthost.RebuildResult{Summary: "rebuilt", Body: "body"}, nil
}

func (h *fakeHost) Reload(ctx context.Context) (agenthost.ReloadResult, error) {
	h.mu.Lock()
	err := h.reloadErr
	h.mu.Unlock()
	if err != nil {
		return agenthost.ReloadResult{}, err
	}
	view, _ := h.SessionView()
	return agenthost.ReloadResult{View: view, Summary: []string{"reloaded"}}, nil
}

func (h *fakeHost) SetModel(ctx context.Context, id string) (agenthost.SetResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.setErr != nil {
		return agenthost.SetResult{}, h.setErr
	}
	h.snap.Rev++
	if h.pendingSet && h.snap.Running {
		h.snap.Pending = &agenthost.ModelInfo{ID: id, Provider: h.snap.Model.Provider}
		return agenthost.SetResult{Snapshot: h.snap, Text: "model pending"}, nil
	}
	h.snap.Model.ID = id
	return agenthost.SetResult{Snapshot: h.snap, Text: "model set"}, nil
}

func (h *fakeHost) SetThinking(ctx context.Context, l agentcore.ThinkingLevel) (agenthost.SetResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.setErr != nil {
		return agenthost.SetResult{}, h.setErr
	}
	h.snap.Rev++
	if h.pendingSet && h.snap.Running {
		next := agenthost.ModelInfo{ID: h.snap.Model.ID, Provider: h.snap.Model.Provider, Thinking: l}
		if h.snap.Pending != nil {
			next = *h.snap.Pending
			next.Thinking = l
		}
		h.snap.Pending = &next
		return agenthost.SetResult{Snapshot: h.snap, Text: "thinking pending"}, nil
	}
	h.snap.Model.Thinking = l
	return agenthost.SetResult{Snapshot: h.snap, Text: "thinking set"}, nil
}

func (h *fakeHost) SetMCP(ctx context.Context, name string, on bool) (agenthost.SetResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.setMCPErr != nil {
		return agenthost.SetResult{}, h.setMCPErr
	}
	h.snap.Rev++
	return agenthost.SetResult{Snapshot: h.snap, Text: "mcp set"}, nil
}

func (h *fakeHost) FetchModels(ctx context.Context) (agenthost.FetchResult, error) {
	h.mu.Lock()
	err := h.fetchErr
	h.mu.Unlock()
	if err != nil {
		return agenthost.FetchResult{}, err
	}
	return agenthost.FetchResult{Models: []agenthost.ModelChoice{{Provider: "fake", ID: "m2"}}, Text: "fetched"}, nil
}

func (h *fakeHost) ListModels(ctx context.Context) ([]agenthost.ModelChoice, error) {
	return []agenthost.ModelChoice{{Provider: "fake", ID: "m1", Label: "M1"}}, nil
}

func (h *fakeHost) ListSkills() []agenthost.SkillRef {
	return []agenthost.SkillRef{{Name: "skill-a", Description: "a"}}
}

func (h *fakeHost) Skills() []*runtime.Skill { return nil }

func (h *fakeHost) SkillDetail(name string) (agenthost.SkillInfo, bool) {
	if name != "skill-a" {
		return agenthost.SkillInfo{}, false
	}
	return agenthost.SkillInfo{
		SkillRef: agenthost.SkillRef{Name: "skill-a", Description: "a"},
		Body:     "body",
		Params:   []agenthost.SkillParam{{Index: 1}},
	}, true
}

func (h *fakeHost) ComposePrompt(prompt string, skills []agenthost.SkillSelection) (agenthost.ComposedPrompt, error) {
	h.mu.Lock()
	h.composes++
	out := h.composeOut
	h.mu.Unlock()
	if out.Prompt != "" || len(out.Used) > 0 || len(out.Missing) > 0 {
		return out, nil
	}
	return agenthost.ComposedPrompt{Prompt: prompt, Used: []string{}, Missing: []string{}}, nil
}

// composeCount returns how many times ComposePrompt was called. The wire prompt
// path must never call it: skills travel in SubmitRequest.Skills and are
// rendered by the host's structured branch (D15, §4.9 item 5).
func (h *fakeHost) composeCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.composes
}

func (h *fakeHost) Invoke(ctx context.Context, line string) (agenthost.Outcome, error) {
	h.mu.Lock()
	err := h.invokeErr
	out := h.invokeOut
	h.mu.Unlock()
	if err != nil {
		return agenthost.Outcome{}, err
	}
	return out, nil
}

func (h *fakeHost) ClearSessionGrants() {
	h.mu.Lock()
	h.grantClears++
	hook := h.onClearGrant
	h.mu.Unlock()
	if hook != nil {
		hook()
	}
}

func (h *fakeHost) SetDenySideEffects(deny bool) {
	h.mu.Lock()
	h.denyCalls = append(h.denyCalls, deny)
	h.snap.Rev++
	hook := h.onDeny
	h.mu.Unlock()
	if hook != nil {
		hook(deny)
	}
}

func (h *fakeHost) HistorySnapshot() agenthost.HistorySnapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	return agenthost.HistorySnapshot{History: append(agentcore.MessageList(nil), h.history...), Complete: true, ViewRev: h.viewRev}
}

func (h *fakeHost) CloseResult() agenthost.CloseResult {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closeRes
}

func (h *fakeHost) CancelDetailed() agenthost.CancelResult {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cancelRes
}

func (h *fakeHost) AttachTool(callID string) (agenthost.ToolAttachment, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	call := h.toolCalls[callID]
	if call == nil {
		return agenthost.ToolAttachment{}, agenthost.ErrNoSuchCall
	}
	if call.attached {
		return agenthost.ToolAttachment{}, agenthost.ErrAttached
	}
	call.attached = true
	h.toolAttachN++
	det := call.detached
	return agenthost.ToolAttachment{
		Views: call.views,
		Send: func(in agentcore.ToolInput) error {
			if call.sendErr != nil {
				return call.sendErr
			}
			select {
			case <-det:
				return agentcore.ErrDetached
			default:
			}
			call.inputs <- in
			return nil
		},
		Detach: func() {
			select {
			case <-det:
			default:
				close(det)
			}
		},
	}, nil
}

// addToolCall registers a live tool call the manager can attach to. The test
// publishes views through the returned call's views channel.
func (h *fakeHost) addToolCall(callID string) *fakeToolCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.toolCalls == nil {
		h.toolCalls = make(map[string]*fakeToolCall)
	}
	call := &fakeToolCall{
		views:    make(chan agenthost.ToolViewFrame, 4),
		inputs:   make(chan agentcore.ToolInput, 16),
		detached: make(chan struct{}),
	}
	h.toolCalls[callID] = call
	return call
}

// endToolCall retires a call as ToolEnd would: it removes it from the fake's
// table and closes the views stream (the host treats Views-close as end of
// life). A subsequent AttachTool answers ErrNoSuchCall.
func (h *fakeHost) endToolCall(callID string) {
	h.mu.Lock()
	call := h.toolCalls[callID]
	delete(h.toolCalls, callID)
	h.mu.Unlock()
	if call != nil {
		close(call.views)
	}
}

func (h *fakeHost) Events() <-chan agenthost.Event { return h.events }

// denyTrace returns every SetDenySideEffects value in order.
func (h *fakeHost) denyTrace() []bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]bool(nil), h.denyCalls...)
}

// grantsCleared returns how many times the manager cleared the session grants.
func (h *fakeHost) grantsCleared() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.grantClears
}

// errFakeFactory is the factory error a test can force.
var errFakeFactory = errors.New("fake factory failure")

// ---------- scriptable setters and readers ----------

// setSubmit scripts the next Submit result and error.
func (h *fakeHost) setSubmit(res agenthost.SubmitResult, err error) {
	h.mu.Lock()
	h.submitResult, h.submitErr = res, err
	h.mu.Unlock()
}

// setCancel scripts the CancelDetailed result.
func (h *fakeHost) setCancel(res agenthost.CancelResult) {
	h.mu.Lock()
	h.cancelRes = res
	h.mu.Unlock()
}

// mutateSnapshot edits the published snapshot under the fake's lock.
func (h *fakeHost) mutateSnapshot(fn func(*agenthost.Snapshot)) {
	h.mu.Lock()
	fn(&h.snap)
	h.mu.Unlock()
}

// setCloseResult scripts CloseResult and the Close error.
func (h *fakeHost) setCloseResult(res agenthost.CloseResult, err error) {
	h.mu.Lock()
	h.closeRes, h.closeErr = res, err
	h.mu.Unlock()
}

// blockClose makes Close wait for the returned release func.
func (h *fakeHost) blockClose() (release func()) {
	gate := make(chan struct{})
	h.mu.Lock()
	h.closeGate = gate
	h.mu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { close(gate) }) }
}

// closeCount returns how many times Close was invoked.
func (h *fakeHost) closeCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closes
}

// submitRequests returns a copy of every Submit request the host saw.
func (h *fakeHost) submitRequests() []agenthost.SubmitRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]agenthost.SubmitRequest(nil), h.submits...)
}

// setOnDeny installs the SetDenySideEffects observer.
func (h *fakeHost) setOnDeny(fn func(deny bool)) {
	h.mu.Lock()
	h.onDeny = fn
	h.mu.Unlock()
}

// setOnClearGrants installs the ClearSessionGrants observer.
func (h *fakeHost) setOnClearGrants(fn func()) {
	h.mu.Lock()
	h.onClearGrant = fn
	h.mu.Unlock()
}

// setSubAgents scripts the sub-agent projection the host reports.
func (h *fakeHost) setSubAgents(list []agenthost.SubAgentSnapshot, version uint64) {
	h.mu.Lock()
	h.subAgents = append([]agenthost.SubAgentSnapshot(nil), list...)
	h.subAgentsVersion = version
	h.mu.Unlock()
}

// setOnClose installs the Close observer.
func (h *fakeHost) setOnClose(fn func()) {
	h.mu.Lock()
	h.onClose = fn
	h.mu.Unlock()
}

// script runs fn under the fake's lock, so a test can set any scripted field
// without touching the mutex directly.
func (h *fakeHost) script(fn func(*fakeHost)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	fn(h)
}

// blockCompact makes Compact wait until the returned release func runs, which
// opens a maintenance window a test can observe and cancel.
func (h *fakeHost) blockCompact() (release func()) {
	gate := make(chan struct{})
	h.script(func(h *fakeHost) { h.compactGate = gate })
	var once sync.Once
	return func() { once.Do(func() { close(gate) }) }
}

// setInvokeOut scripts the next Invoke result.
func (h *fakeHost) setInvokeOut(out agenthost.Outcome) {
	h.script(func(h *fakeHost) { h.invokeOut = out })
}

// setInvokeErr scripts an Invoke error (a host sentinel such as
// ErrUnsupported or ErrNotACommand).
func (h *fakeHost) setInvokeErr(err error) {
	h.script(func(h *fakeHost) { h.invokeErr = err })
}
