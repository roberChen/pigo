// This file implements tests for the agenthost owner-detach contract and the
// non-interactive guards on synthetic sub-agent report runs.
package agenthost

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
)

type detachRecordingApprover struct {
	calls atomic.Int32
}

func (a *detachRecordingApprover) ApproveTool(context.Context, PermissionRequest) (PermissionDecision, error) {
	a.calls.Add(1)
	return PermissionDecision{Allow: false}, nil
}

func newOwnerDetachHost(t *testing.T, approver Approver) (*agentHost, *blockingProvider) {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	prov := &blockingProvider{started: make(chan struct{})}
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "blocking",
		Provider:     prov,
		Approver:     approver,
		SessionStore: newFakeStore(),
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	return h.(*agentHost), prov
}

func startSyntheticRun(t *testing.T, h *agentHost, text string) {
	t.Helper()
	p := QueuedPrompt{
		Text:    text,
		Content: agentcore.ContentList{agentcore.NewTextContent(text)},
		Origin:  agentcore.UserMessageOriginSubAgentReport,
	}
	h.stateMu.Lock()
	state, _, _, err := h.startRunLocked(false, &p, true)
	h.stateMu.Unlock()
	if err != nil || state != SubmitStarted {
		t.Fatalf("startRunLocked(synthetic) = (%v, %v), want SubmitStarted", state, err)
	}
}

func waitingDone(t *testing.T, log *eventLog) Done {
	t.Helper()
	waitFor(t, "a Done frame", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
	})
	for _, ev := range log.snapshot() {
		if d, ok := ev.(Done); ok {
			return d
		}
	}
	t.Fatal("no Done frame recorded")
	return Done{}
}

// TestOwnerDetachCancelsOnlySyntheticAutoRun verifies CancelAutoRun stops a
// synthetic sub-agent report run with the documented ErrOwnerDetached cause.
func TestOwnerDetachCancelsOnlySyntheticAutoRun(t *testing.T) {
	h, prov := newOwnerDetachHost(t, nil)
	log := newEventLog(h)
	startSyntheticRun(t, h, "background report")
	select {
	case <-prov.started:
	case <-time.After(10 * time.Second):
		t.Fatal("synthetic run never reached the provider")
	}
	if !h.CancelAutoRun(ErrOwnerDetached) {
		t.Fatal("CancelAutoRun() = false for an active synthetic run")
	}
	done := waitingDone(t, log)
	if !errors.Is(done.Err, ErrOwnerDetached) {
		t.Fatalf("Done.Err = %v, want errors.Is(_, ErrOwnerDetached)", done.Err)
	}
	waitFor(t, "the synthetic run slot to clear", func() bool { return h.runIsNil() })
}

// TestOwnerDetachLeavesHumanRunAlone verifies a human run is not cancelled by
// owner detach (only an idle synthetic auto-run is).
func TestOwnerDetachLeavesHumanRunAlone(t *testing.T) {
	h, prov := newOwnerDetachHost(t, nil)
	log := newEventLog(h)
	if res, err := h.Submit(context.Background(), SubmitRequest{Raw: "human prompt"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	select {
	case <-prov.started:
	case <-time.After(10 * time.Second):
		t.Fatal("human run never reached the provider")
	}
	if h.CancelAutoRun(ErrOwnerDetached) {
		t.Fatal("CancelAutoRun() = true for a human run")
	}
	if h.runIsNil() {
		t.Fatal("owner detach cancelled the human run")
	}
	if !h.Cancel() {
		t.Fatal("Cancel() = false for the still-active human run")
	}
	done := waitingDone(t, log)
	if errors.Is(done.Err, ErrOwnerDetached) {
		t.Fatalf("human run Done.Err = %v, must not carry ErrOwnerDetached", done.Err)
	}
	waitFor(t, "the human run slot to clear", func() bool { return h.runIsNil() })
}

// TestOwnerDetachDropsQueuedSyntheticPrompt verifies a synthetic report prompt
// parked in the queue is dropped rather than started after the owner leaves.
func TestOwnerDetachDropsQueuedSyntheticPrompt(t *testing.T) {
	h, prov := newOwnerDetachHost(t, nil)
	log := newEventLog(h)
	if res, err := h.Submit(context.Background(), SubmitRequest{Raw: "human prompt"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	select {
	case <-prov.started:
	case <-time.After(10 * time.Second):
		t.Fatal("human run never reached the provider")
	}
	h.stateMu.Lock()
	h.enqueueLocked(QueuedPrompt{
		Text:    "background report",
		Content: agentcore.ContentList{agentcore.NewTextContent("background report")},
		Origin:  agentcore.UserMessageOriginSubAgentReport,
	})
	queued := len(h.queue)
	h.stateMu.Unlock()
	if queued != 1 {
		t.Fatalf("queue length = %d, want 1 queued synthetic prompt", queued)
	}
	if !h.CancelAutoRun(ErrOwnerDetached) {
		t.Fatal("CancelAutoRun() = false with a queued synthetic prompt")
	}
	h.stateMu.Lock()
	remaining := len(h.queue)
	h.stateMu.Unlock()
	if remaining != 0 {
		t.Fatalf("queue length after owner detach = %d, want 0", remaining)
	}
	if !h.Cancel() {
		t.Fatal("Cancel() = false for the human run")
	}
	waitingDone(t, log)
	waitFor(t, "the human run slot to clear", func() bool { return h.runIsNil() })
	if got := prov.callCount(); got != 1 {
		t.Fatalf("provider calls = %d, want 1 (the dropped synthetic prompt must not run)", got)
	}
}

// TestNonInteractiveSyntheticRunDeniesApprover verifies the permission gate
// fails closed for an unattended synthetic run without invoking the Approver,
// while the same untrusted side-effect call still reaches the Approver for a
// normal interactive run.
func TestNonInteractiveSyntheticRunDeniesApprover(t *testing.T) {
	approver := &detachRecordingApprover{}
	h, _ := newOwnerDetachHost(t, approver)
	tool := &agenttool.WriteTool{Root: t.TempDir()}
	call := agentcore.AgentToolCall{ID: "call-1", Name: "write"}

	dec := h.authorizeToolCall(withNonInteractiveRun(context.Background()), call, tool)
	if dec == nil || !dec.Block {
		t.Fatalf("unattended synthetic authorization = %+v, want blocked", dec)
	}
	if approver.calls.Load() != 0 {
		t.Fatalf("Approver called %d times for an unattended synthetic run, want 0", approver.calls.Load())
	}
	if dec.Content == nil || !strings.Contains(agentcore.ContentToText(*dec.Content), "interactive approver") {
		t.Fatalf("block message = %+v, want an interactive-approver explanation", dec.Content)
	}

	// A normal run still consults the Approver and honors its denial.
	dec = h.authorizeToolCall(context.Background(), call, tool)
	if dec == nil || !dec.Block {
		t.Fatalf("interactive authorization = %+v, want the Approver's denial", dec)
	}
	if approver.calls.Load() != 1 {
		t.Fatalf("Approver calls = %d, want 1 for the interactive run", approver.calls.Load())
	}
}
