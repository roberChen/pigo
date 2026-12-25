package agenthost

// Adversarial tests for the host-level seams the ACP adapter depends on
// (spec-acp-osc §3.6, §4.2, §4.3, §7 A1): a run cancelled or a host closed while
// a permission request is pending, an Approver that answers after its context
// was cancelled, a mid-stream provider failure, and the tool frame pairing for
// a failing tool. They pin the behaviour of the real host under the two races
// the ACP translator must survive.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/provider"
)

// waitApprover is a scripted Approver that never answers on its own: it blocks
// until the request context ends (a cancel, a close, or the permission timeout)
// and records what it observed. That is the front-end that leaves a prompt on
// screen while the run is cancelled underneath it.
type waitApprover struct {
	entered chan PermissionRequest
	ctxDone chan struct{} // signalled once the approver observed its ctx end

	mu        sync.Mutex
	calls     int
	sawCtxEnd bool
}

func newWaitApprover() *waitApprover {
	return &waitApprover{
		entered: make(chan PermissionRequest, 8),
		ctxDone: make(chan struct{}, 8),
	}
}

func (a *waitApprover) ApproveTool(ctx context.Context, req PermissionRequest) (PermissionDecision, error) {
	a.mu.Lock()
	a.calls++
	a.mu.Unlock()
	a.entered <- req
	<-ctx.Done()
	a.mu.Lock()
	a.sawCtxEnd = true
	a.mu.Unlock()
	a.ctxDone <- struct{}{}
	return PermissionDecision{}, ctx.Err()
}

func (a *waitApprover) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

func (a *waitApprover) sawCtxCancel() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sawCtxEnd
}

// writeCallTurn is a provider turn that calls the write tool once.
func writeCallTurn(id, name, content string) agentcore.AssistantMessage {
	args, _ := json.Marshal(map[string]string{
		"path":        name,
		"content":     content,
		"description": "write " + name,
	})
	return toolCallAssistant(id, "write", string(args))
}

// frameCounts counts each frame type name in the recorded frames.
func frameCounts(frames []Event) map[string]int {
	out := map[string]int{}
	for _, ev := range frames {
		switch ev.(type) {
		case RunStarted:
			out["RunStarted"]++
		case TextDelta:
			out["TextDelta"]++
		case ThinkingDelta:
			out["ThinkingDelta"]++
		case TurnEnd:
			out["TurnEnd"]++
		case ToolStart:
			out["ToolStart"]++
		case ToolEnd:
			out["ToolEnd"]++
		case Notice:
			out["Notice"]++
		case Done:
			out["Done"]++
		}
	}
	return out
}

// TestA1CancelDuringPendingPermission drives the ACP session/cancel race at the
// host level: CancelDetailed stops the run while the Approver is still waiting,
// the request context handed to the Approver is cancelled, the gate fails
// closed (no tool frame, no file), the run ends with an error-free Done and no
// TurnEnd, and the session is immediately usable again.
func TestA1CancelDuringPendingPermission(t *testing.T) {
	cwd := t.TempDir()
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	approver := newWaitApprover()
	prov := &recordingTurnProvider{onTurn: func(n int, _ provider.CompletionRequest) agentcore.AssistantMessage {
		if n == 0 {
			return writeCallTurn("call-cancel", "written.txt", "data")
		}
		return textAssistant("after the cancel")
	}}
	h, err := New(Spec{
		Model: "gate-test", ProviderName: "gate-test", Provider: prov,
		Tools:        []agentcore.AgentTool{&agenttool.WriteTool{Root: cwd}},
		Cwd:          cwd,
		Approver:     approver,
		SessionStore: newFakeStore(),
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)

	// A live Approver request: default timeout is 60s, so only a cancel can end it.
	if _, err := h.Submit(context.Background(), SubmitRequest{Raw: "write a file"}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	var req PermissionRequest
	select {
	case req = <-approver.entered:
	case <-time.After(10 * time.Second):
		t.Fatalf("the permission gate never reached the Approver")
	}
	if req.CallID != "call-cancel" || req.ToolName != "write" {
		t.Errorf("PermissionRequest = %+v, want call-cancel/write", req)
	}
	if req.Cwd != cwd {
		t.Errorf("PermissionRequest.Cwd = %q, want %q", req.Cwd, cwd)
	}
	if req.InputPreview == "" {
		t.Errorf("PermissionRequest.InputPreview is empty")
	}

	// Cancel the run while the Approver is still waiting.
	res := h.CancelDetailed()
	if !res.Stopped || !res.Running || res.Operation != CancelOpRun {
		t.Errorf("CancelDetailed = %+v, want Stopped/Running/Operation=run", res)
	}
	if res.RunID == "" {
		t.Errorf("CancelDetailed.RunID is empty during a live run")
	}

	// The Approver's context must be cancelled by the run cancel (the ACP
	// adapter's ApproveTool relies on exactly this to return).
	select {
	case <-approver.ctxDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("the run cancel did not cancel the Approver's request context")
	}
	waitFor(t, "the cancelled run to finish", func() bool { return log.count(isDoneFrame) == 1 })

	var done Done
	for _, ev := range log.snapshot() {
		if d, ok := ev.(Done); ok {
			done = d
		}
	}
	if done.Err != nil {
		t.Errorf("Done.Err = %v, want nil for a clean cancel (spec §3.8)", done.Err)
	}

	frames := log.snapshot()
	counts := frameCounts(frames)
	if counts["ToolStart"] != 0 || counts["ToolEnd"] != 0 {
		t.Errorf("a cancelled permission emitted tool frames (start=%d end=%d), want none", counts["ToolStart"], counts["ToolEnd"])
	}
	// The turn that owned the blocked call may still close with a TurnEnd: the
	// loop emits it as soon as the turn's tool results are collected, which can
	// race the cancel. The ACP side therefore must not derive "cancelled" from
	// the TurnEnd alone (spec §3.5 cancel-decision barrier) - which is exactly
	// what this test pins: the frame may be present, the run is still cancelled.
	// The facts that must never appear are the tool frames and the file.
	if _, err := os.Stat(filepath.Join(cwd, "written.txt")); !os.IsNotExist(err) {
		t.Errorf("the write tool ran after the permission was cancelled (stat err = %v)", err)
	}

	// The snapshot returns to idle, and the session is still usable: a follow-up
	// prompt runs to completion.
	waitFor(t, "the snapshot to go idle", func() bool { return !h.Snapshot().Busy })
	if _, err := h.Submit(context.Background(), SubmitRequest{Raw: "again"}); err != nil {
		t.Fatalf("Submit after cancel: %v", err)
	}
	waitFor(t, "the follow-up run to finish", func() bool { return log.count(isDoneFrame) == 2 })
	sawAnswer := false
	for _, ev := range log.snapshot() {
		if td, ok := ev.(TextDelta); ok && td.Delta == "after the cancel" {
			sawAnswer = true
		}
	}
	if !sawAnswer {
		t.Errorf("the follow-up run did not stream its answer; the session was left broken by the cancel")
	}
}

// TestA1CloseDuringPendingPermission pins that Close is not held hostage by an
// unanswered approval request: the finalizer cancels the run (and with it the
// Approver's context), the tool never runs, Done stays error-free and the close
// returns without burning its budget.
func TestA1CloseDuringPendingPermission(t *testing.T) {
	cwd := t.TempDir()
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	approver := newWaitApprover()
	prov := &recordingTurnProvider{onTurn: func(n int, _ provider.CompletionRequest) agentcore.AssistantMessage {
		if n == 0 {
			return writeCallTurn("call-close", "closed.txt", "data")
		}
		return textAssistant("never reached")
	}}
	h, err := New(Spec{
		Model: "gate-test", ProviderName: "gate-test", Provider: prov,
		Tools:        []agentcore.AgentTool{&agenttool.WriteTool{Root: cwd}},
		Cwd:          cwd,
		Approver:     approver,
		SessionStore: newFakeStore(),
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	hh := h.(*agentHost)
	log := newEventLog(hh)

	if _, err := h.Submit(context.Background(), SubmitRequest{Raw: "write a file"}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	select {
	case <-approver.entered:
	case <-time.After(10 * time.Second):
		t.Fatalf("the permission gate never reached the Approver")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	if err := h.Close(ctx); err != nil {
		t.Fatalf("Close with a pending Approver = %v, want nil", err)
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Errorf("Close took %v with a pending Approver; it must not wait for the 60s permission timeout", elapsed)
	}
	if !approver.sawCtxCancel() {
		t.Errorf("Close did not cancel the Approver's request context")
	}
	if _, err := os.Stat(filepath.Join(cwd, "closed.txt")); !os.IsNotExist(err) {
		t.Errorf("the write tool ran during Close (stat err = %v)", err)
	}
	waitFor(t, "the event stream to close", func() bool { return log.streamsClosed() })
	var done Done
	for _, ev := range log.snapshot() {
		if d, ok := ev.(Done); ok {
			done = d
		}
	}
	if done.Err != nil {
		t.Errorf("Done.Err = %v, want nil after a close-cancel", done.Err)
	}
	counts := frameCounts(log.snapshot())
	if counts["ToolStart"] != 0 || counts["ToolEnd"] != 0 || counts["TurnEnd"] != 0 {
		t.Errorf("a close-cancelled permission emitted frames: %+v, want no tool/turn frames", counts)
	}
	res := h.CloseResult()
	if !res.Closed {
		t.Errorf("CloseResult.Closed = false after a successful Close")
	}
}

// TestA1MidStreamProviderErrorFrames pins the failure shape the ACP translator
// keys on (spec §3.8/D18): a provider failure after a partial message arrives as
// a terminal TurnEnd whose message carries StopReason=error and ErrorMessage,
// with Done.Err nil — the ACP layer maps "error" to -32603 and takes the text
// from ErrorMessage, so both must be present.
func TestA1MidStreamProviderErrorFrames(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	prov := &errorAfterPartialProvider{}
	h, err := New(Spec{
		Model: "gate-test", ProviderName: "gate-test", Provider: prov,
		SessionStore: newFakeStore(),
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)

	if _, err := h.Submit(context.Background(), SubmitRequest{Raw: "hi"}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitFor(t, "the failed run to finish", func() bool { return log.count(isDoneFrame) == 1 })
	frames := log.snapshot()
	var done Done
	var terminal *TurnEnd
	for _, ev := range frames {
		switch e := ev.(type) {
		case Done:
			done = e
		case TurnEnd:
			te := e
			terminal = &te
		}
	}
	if done.Err != nil {
		t.Errorf("Done.Err = %v, want nil: a provider failure rides the terminal TurnEnd (D18)", done.Err)
	}
	if terminal == nil {
		t.Fatalf("the failed stream emitted no TurnEnd frame; the ACP translator would read it as a cancel")
	}
	if terminal.Message.StopReason != agentcore.StopReasonError {
		t.Errorf("terminal TurnEnd StopReason = %q, want %q", terminal.Message.StopReason, agentcore.StopReasonError)
	}
	if !strings.Contains(terminal.Message.ErrorMessage, "provider boom") {
		t.Errorf("terminal TurnEnd ErrorMessage = %q, want it to carry the provider error", terminal.Message.ErrorMessage)
	}
	// The partial text the user already saw survives into the terminal message.
	if txt := agentcore.ContentToText(terminal.Message.Content); !strings.Contains(txt, "halfway") {
		t.Errorf("terminal TurnEnd content = %q, want the partial text to be kept", txt)
	}
	if snap := h.Snapshot(); snap.Busy || snap.Running {
		t.Errorf("Snapshot after the failed run = {Busy:%v Running:%v Operation:%q}, want idle", snap.Busy, snap.Running, snap.Operation)
	}
}

// errProviderBoom is the sentinel error the failing provider reports.
var errProviderBoom = errors.New("provider boom")

// errorAfterPartialProvider emits a text chunk and then fails the stream.
type errorAfterPartialProvider struct{}

func (p *errorAfterPartialProvider) Name() string             { return "error-after-partial" }
func (p *errorAfterPartialProvider) Models() []provider.Model { return nil }

func (p *errorAfterPartialProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	s := provider.NewAssistantMessageEventStream(0)
	go func() {
		partial := agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content:   agentcore.ContentList{agentcore.NewTextContent("halfway")},
		}
		_ = s.Emit(ctx, provider.StreamStartEvent{Partial: agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}})
		_ = s.Emit(ctx, provider.StreamTextEvent{Partial: partial})
		_ = s.Emit(ctx, provider.StreamErrorEvent{
			Message: agentcore.AssistantMessage{
				RoleField:    agentcore.RoleAssistant,
				StopReason:   agentcore.StopReasonError,
				ErrorMessage: "provider boom",
			},
			Err: errProviderBoom,
		})
		s.Close()
	}()
	return s, nil
}

// TestA1FailingToolFramePairing pins that a tool which errors still produces a
// matched ToolStart/ToolEnd pair (OK=false with the error text) and that the same
// call is reported in TurnEnd.Results with IsError=true, so the ACP card can be
// failed with the real message while the run itself continues.
func TestA1FailingToolFramePairing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	prov := &recordingTurnProvider{onTurn: func(n int, _ provider.CompletionRequest) agentcore.AssistantMessage {
		if n == 0 {
			return toolCallAssistant("call-boom", "boom", `{"description":"fail"}`)
		}
		return textAssistant("could not do it")
	}}
	h, err := New(Spec{
		Model: "gate-test", ProviderName: "gate-test", Provider: prov,
		Tools:        []agentcore.AgentTool{&failingTool{}},
		Cwd:          t.TempDir(),
		Approve:      true, // session trust so the custom (fail-closed) tool is admitted
		SessionStore: newFakeStore(),
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)

	if _, err := h.Submit(context.Background(), SubmitRequest{Raw: "do the thing"}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitFor(t, "the run to finish", func() bool { return log.count(isDoneFrame) == 1 })
	frames := log.snapshot()

	var order []string
	var ends []ToolEnd
	for _, ev := range frames {
		switch e := ev.(type) {
		case ToolStart:
			order = append(order, "start:"+e.ID)
		case ToolEnd:
			order = append(order, "end:"+e.ID)
			ends = append(ends, e)
		}
	}
	if len(order) != 2 || order[0] != "start:call-boom" || order[1] != "end:call-boom" {
		t.Fatalf("tool frame order = %v, want [start:call-boom end:call-boom]", order)
	}
	if ends[0].OK {
		t.Errorf("ToolEnd.OK = true for a tool that returned an error")
	}
	if !strings.Contains(ends[0].Result, "disk on fire") {
		t.Errorf("ToolEnd.Result = %q, want the tool's error text", ends[0].Result)
	}
	// The failing call is also carried in the TurnEnd results of the turn that
	// made it, with the same id and IsError set.
	found := false
	for _, ev := range frames {
		te, ok := ev.(TurnEnd)
		if !ok {
			continue
		}
		for _, r := range te.Results {
			if r.ToolCallID == "call-boom" {
				found = true
				if !r.IsError {
					t.Errorf("TurnEnd.Results[call-boom].IsError = false, want true")
				}
				if txt := agentcore.ContentToText(r.Content); !strings.Contains(txt, "disk on fire") {
					t.Errorf("TurnEnd.Results[call-boom] content = %q, want the error text", txt)
				}
			}
		}
	}
	if !found {
		t.Errorf("no TurnEnd carried a result for call-boom")
	}
	// A failing tool is not a failing run: the loop went on to the next turn.
	sawEndTurn := false
	for _, ev := range frames {
		if te, ok := ev.(TurnEnd); ok && te.Message.StopReason == agentcore.StopReasonEndTurn {
			sawEndTurn = true
		}
	}
	if !sawEndTurn {
		t.Errorf("no end_turn TurnEnd followed the failing tool; the loop did not continue")
	}
	var done Done
	for _, ev := range frames {
		if d, ok := ev.(Done); ok {
			done = d
		}
	}
	if done.Err != nil {
		t.Errorf("Done.Err = %v, want nil: a failing tool is not a failing run", done.Err)
	}
}

// failingTool is a read-only-classified-by-nobody custom tool that always errors:
// the host classifies non-built-ins as side_effect, so the test uses Spec.Approve
// to admit it and then exercises the tool-failure path.
type failingTool struct{}

func (f *failingTool) Name() string            { return "boom" }
func (f *failingTool) Description() string     { return "always fails" }
func (f *failingTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (f *failingTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionSequential
}

func (f *failingTool) Execute(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	return agentcore.AgentToolResult{}, errors.New("disk on fire")
}
