package agenthost

// Tests for the P2c shutdown and cancellation seams
// (spec-host-standard-interface §3.3 item 6, §4.4, TC-SESSION-024, TC-LIFE-002):
// CloseResult() reports the finalizer's outcome (including a save warning the
// Done frame may have missed) and CancelDetailed() reports and cancels the real
// active operation without consulting the display projection Snapshot.Operation.

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
)

// TestP2c_CloseResultSuccess covers the clean shutdown shape: Closed is true,
// no warnings, the frozen resume hint is reported, and the result is identical
// across repeated calls once Close has returned.
func TestP2c_CloseResultSuccess(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	store := newFakeStore()
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     &textReplyProvider{text: "the answer"},
		SessionStore: store,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	hh := h.(*agentHost)
	// Before Close the result is the zero value (spec: valid once Close returns).
	if got := h.CloseResult(); !reflect.DeepEqual(got, CloseResult{}) {
		t.Fatalf("CloseResult before Close = %+v, want the zero value", got)
	}
	log := newEventLog(hh)
	if res, err := h.Submit(context.Background(), SubmitRequest{Raw: "hello"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(t, "the run to end", func() bool { return log.count(isDoneFrame) == 1 })

	if err := h.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	res := h.CloseResult()
	if !res.Closed {
		t.Errorf("CloseResult.Closed = false, want true on a clean close")
	}
	if res.SaveWarning != nil {
		t.Errorf("CloseResult.SaveWarning = %v, want nil", res.SaveWarning)
	}
	if res.PersistErr != nil {
		t.Errorf("CloseResult.PersistErr = %v, want nil", res.PersistErr)
	}
	if res.ResumeHint == "" {
		t.Error("CloseResult.ResumeHint is empty after a persisted run")
	}
	if got := h.ResumeHint(); got != res.ResumeHint {
		t.Errorf("ResumeHint() = %q, want the frozen CloseResult.ResumeHint %q", got, res.ResumeHint)
	}
	// Repeated calls return the same value.
	if again := h.CloseResult(); !reflect.DeepEqual(again, res) {
		t.Errorf("CloseResult changed across calls: %+v then %+v", res, again)
	}
}

// TestP2c_CloseResultReportsSaveWarning covers TC-SESSION-024: a store failure
// during the run and during close must surface through CloseResult even when
// the Done frame was dropped by the drainer. PersistErr is the final persist's
// error, and SaveWarning keeps the last run's warning.
func TestP2c_CloseResultReportsSaveWarning(t *testing.T) {
	t.Run("the run-end save warning is kept in SaveWarning", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		store := newFakeStore()
		store.failBranch = fmt.Errorf("boom: run save failed")
		h, err := New(Spec{
			Model:        "test-model",
			ProviderName: "test-provider",
			Provider:     &textReplyProvider{text: "the answer"},
			SessionStore: store,
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		hh := h.(*agentHost)
		log := newEventLog(hh)
		if res, err := h.Submit(context.Background(), SubmitRequest{Raw: "hello"}); err != nil || res.State != SubmitStarted {
			t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
		}
		waitFor(t, "the run to end", func() bool { return log.count(isDoneFrame) == 1 })

		if err := h.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		res := h.CloseResult()
		if res.SaveWarning == nil {
			t.Fatal("CloseResult.SaveWarning = nil although the run's persist failed")
		}
		if !strings.Contains(res.SaveWarning.Error(), "boom") {
			t.Errorf("CloseResult.SaveWarning = %v, want the injected failure", res.SaveWarning)
		}
		if res.PersistErr == nil {
			t.Fatal("CloseResult.PersistErr = nil although the final persist failed")
		}
		if !strings.Contains(res.PersistErr.Error(), "boom") {
			t.Errorf("CloseResult.PersistErr = %v, want the injected failure", res.PersistErr)
		}
		// A persist failure is a warning, not a close error (the finalizer's close
		// error only carries timeouts and resource-close failures).
		if !res.Closed {
			t.Error("CloseResult.Closed = false, want true: a persist failure is a warning")
		}
	})

	t.Run("Done dropped during close does not lose the save warning", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		store := newFakeStore()
		store.failBranch = fmt.Errorf("boom: disk full")
		// Fill the event channel so the drainer drops Done during shutdown, the exact
		// TC-SESSION-024 race. Nobody reads h.Events(); finalize sets closed and
		// closes drop before the drainer begins, so any sender leaves through drop.
		h, err := New(Spec{
			Model:        "test-model",
			ProviderName: "test-provider",
			Provider:     &textReplyProvider{text: "the answer"},
			SessionStore: store,
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		hh := h.(*agentHost)
		if res, err := h.Submit(context.Background(), SubmitRequest{Raw: "hello"}); err != nil || res.State != SubmitStarted {
			t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
		}
		// Let the run finish its frames with nobody reading them: the channel fills
		// and Done is among the buffered frames when Close starts.
		waitFor(t, "the run to clear its slot", func() bool { return hh.activeRunID() == "" })

		// Close without ever draining: the drainer discards Done, and the warning
		// must still be in CloseResult.
		if err := h.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		res := h.CloseResult()
		if res.SaveWarning == nil || !strings.Contains(res.SaveWarning.Error(), "boom") {
			t.Fatalf("CloseResult.SaveWarning = %v, want the dropped Done's warning", res.SaveWarning)
		}
		if res.PersistErr == nil || !strings.Contains(res.PersistErr.Error(), "boom") {
			t.Fatalf("CloseResult.PersistErr = %v, want the final persist failure", res.PersistErr)
		}
	})
}

// TestP2c_CloseResultResumeHintFrozenAcrossClose proves CloseResult.ResumeHint
// is the hint frozen at the start of finalize, matching ResumeHint after Close.
func TestP2c_CloseResultResumeHintFrozenAcrossClose(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	store, _ := newStoreFixture(t)
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     &textReplyProvider{text: "answer"},
		SessionStore: store,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	hh := h.(*agentHost)
	log := newEventLog(hh)
	if res, err := h.Submit(context.Background(), SubmitRequest{Raw: "hello"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(t, "the run to end", func() bool { return log.count(isDoneFrame) == 1 })
	waitFor(t, "a resume hint", func() bool { return h.ResumeHint() != "" })
	before := h.ResumeHint()
	if err := h.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := h.CloseResult().ResumeHint; got != before {
		t.Errorf("CloseResult.ResumeHint = %q, want the frozen %q", got, before)
	}
}

// TestP2c_CancelDetailedIdle proves the idle answer is all zeroes: no operation,
// not running, not stopped.
func TestP2c_CancelDetailedIdle(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	h, err := New(Spec{Model: "test-model", ProviderName: "test-provider"}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	if got := h.CancelDetailed(); got != (CancelResult{}) {
		t.Fatalf("CancelDetailed on an idle host = %+v, want the zero value", got)
	}
}

// TestP2c_CancelDetailedRun proves a foreground run reports Operation="run"
// with its RunID, Stopped/Running true, and actually stops the provider call.
func TestP2c_CancelDetailedRun(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	prov := &blockingProvider{started: make(chan struct{})}
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     prov,
		SessionStore: newFakeStore(),
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)

	res, err := h.Submit(context.Background(), SubmitRequest{Raw: "streaming"})
	if err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	select {
	case <-prov.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the run never reached the provider")
	}
	got := h.CancelDetailed()
	if got.Operation != CancelOpRun {
		t.Errorf("CancelDetailed.Operation = %q, want %q", got.Operation, CancelOpRun)
	}
	if got.RunID != res.RunID {
		t.Errorf("CancelDetailed.RunID = %q, want %q", got.RunID, res.RunID)
	}
	if !got.Stopped || !got.Running {
		t.Errorf("CancelDetailed = (stopped %v, running %v), want both true", got.Stopped, got.Running)
	}
	waitFor(t, "the run to end", func() bool { return log.count(isDoneFrame) == 1 })
	// After the run ends, there is nothing left to cancel.
	if again := h.CancelDetailed(); again != (CancelResult{}) {
		t.Errorf("CancelDetailed after Done = %+v, want the zero value", again)
	}
}

// TestP2c_CancelDetailedShellBusy proves the /sh row of the operation mapping:
// Snapshot has no "shell" Operation value, so CancelDetailed is the only seam
// that can report and cancel a /sh command in flight.
func TestP2c_CancelDetailedShellBusy(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	sh, err := newTestShell(t)
	if err != nil {
		t.Fatalf("sessionshell.New: %v", err)
	}
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Tools:        []agentcore.AgentTool{&agenttool.BashTool{Shell: sh}},
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)

	shDone := make(chan error, 1)
	go func() {
		_, err := hh.Invoke(context.Background(), "/sh sleep 30")
		shDone <- err
	}()
	waitFor(t, "the /sh registration", func() bool { return h.Snapshot().ShellBusy })
	if snap := h.Snapshot(); snap.Operation == "shell" {
		t.Fatalf("Snapshot.Operation = %q: the display projection has no shell value; the test fixture is wrong", snap.Operation)
	}

	got := h.CancelDetailed()
	if got.Operation != CancelOpShell {
		t.Fatalf("CancelDetailed.Operation = %q, want %q", got.Operation, CancelOpShell)
	}
	if !got.Stopped || !got.Running {
		t.Errorf("CancelDetailed = (stopped %v, running %v), want both true", got.Stopped, got.Running)
	}
	if got.RunID != "" {
		t.Errorf("CancelDetailed.RunID = %q, want empty for /sh", got.RunID)
	}
	select {
	case err := <-shDone:
		if err != nil {
			t.Fatalf("/sh returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("/sh never returned after CancelDetailed")
	}
}

// TestP2c_CancelDetailedNonCancellable proves a reload reports Running=true
// with Operation="reload" and Stopped=false, cancels nothing, and the reload
// still completes.
func TestP2c_CancelDetailedNonCancellable(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	r := newFakeReloader()
	r.block()
	r.setOutcome(ReloadOutcome{Summary: []string{"reloaded"}}, nil)
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Reloader:     r,
		SessionStore: newFakeStore(),
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })

	done := make(chan error, 1)
	go func() {
		_, err := h.Reload(context.Background())
		done <- err
	}()
	select {
	case <-r.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the reload never started")
	}
	got := h.CancelDetailed()
	if got.Operation != CancelOpReload {
		t.Errorf("CancelDetailed.Operation = %q, want %q", got.Operation, CancelOpReload)
	}
	if got.Stopped {
		t.Errorf("CancelDetailed.Stopped = true for an uncancellable reload")
	}
	if !got.Running {
		t.Errorf("CancelDetailed.Running = false for a reload in flight")
	}
	if got.RunID != "" {
		t.Errorf("CancelDetailed.RunID = %q, want empty for a reload", got.RunID)
	}
	r.unblock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Reload returned %v after CancelDetailed", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the reload never finished")
	}
}

// TestP2c_CancelDetailedCompactingGate proves the attempts-between state is
// "no active operation" (CancelDetailed zero value), not a collapsed
// Operation value; and that a compact attempt in flight reports its own row.
func TestP2c_CancelDetailedCompactingGate(t *testing.T) {
	t.Run("attempts-between reports no operation", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		prov := &failThenReplyProvider{failures: 1, reply: "answer"}
		h, err := New(Spec{
			Model:        "test-model",
			ProviderName: "test-provider",
			Provider:     prov,
			SessionStore: newFakeStore(),
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		hh.binding.agentCtx.Messages = fatMessages(40, 4000)
		if _, err := hh.Compact(context.Background()); err == nil {
			t.Fatal("the first Compact succeeded, want the injected failure")
		}
		if snap := h.Snapshot(); snap.Operation != OpAttemptsBetween {
			t.Fatalf("Operation = %q, want attempts-between", snap.Operation)
		}
		if got := h.CancelDetailed(); got != (CancelResult{}) {
			t.Fatalf("CancelDetailed in attempts-between = %+v, want the zero value", got)
		}
	})

	t.Run("a compaction attempt in flight reports compact-attempt", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		prov := &blockingSummaryProvider{started: make(chan struct{}), release: make(chan struct{})}
		h, err := New(Spec{
			Model:        "test-model",
			ProviderName: "test-provider",
			Provider:     prov,
			SessionStore: newFakeStore(),
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		hh.binding.agentCtx.Messages = fatMessages(40, 4000)
		done := make(chan error, 1)
		go func() {
			_, err := hh.Compact(context.Background())
			done <- err
		}()
		select {
		case <-prov.started:
		case <-time.After(10 * time.Second):
			t.Fatal("the compaction attempt never reached the provider")
		}
		got := h.CancelDetailed()
		if got.Operation != CancelOpCompactAttempt {
			t.Errorf("CancelDetailed.Operation = %q, want %q", got.Operation, CancelOpCompactAttempt)
		}
		if !got.Stopped || !got.Running {
			t.Errorf("CancelDetailed = (stopped %v, running %v), want both true", got.Stopped, got.Running)
		}
		if got.RunID != "" {
			t.Errorf("CancelDetailed.RunID = %q, want empty for a compaction attempt", got.RunID)
		}
		close(prov.release)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the compaction attempt never finished")
		}
	})
}

// TestP2c_CancelDetailedDuringClose proves nothing is cancelled while the host
// is closing: CancelDetailed returns the zero value (the finalizer owns it).
func TestP2c_CancelDetailedDuringClose(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	sh, err := newTestShell(t)
	if err != nil {
		t.Fatalf("sessionshell.New: %v", err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	var once bool
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Tools:        []agentcore.AgentTool{&agenttool.BashTool{Shell: sh}},
		ShellFinishBarrier: func() {
			if !once {
				once = true
				close(entered)
				<-release
			}
		},
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	hh := h.(*agentHost)
	shDone := make(chan error, 1)
	go func() {
		_, err := hh.Invoke(context.Background(), "/sh sleep 30")
		shDone <- err
	}()
	waitFor(t, "the /sh registration", func() bool { return h.Snapshot().ShellBusy })

	closeDone := make(chan error, 1)
	go func() { closeDone <- h.Close(context.Background()) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the /sh finish never reached its barrier")
	}
	if got := h.CancelDetailed(); got != (CancelResult{}) {
		t.Errorf("CancelDetailed during Close = %+v, want the zero value", got)
	}
	close(release)
	if err := <-closeDone; err != nil {
		t.Fatalf("Close: %v", err)
	}
	<-shDone
}

// TestP2c_CancelDetailedMappingConstants pins the fixed operation name set from
// the spec and proves no name collides with a Snapshot.Operation value.
func TestP2c_CancelDetailedMappingConstants(t *testing.T) {
	ops := []string{
		CancelOpRun,
		CancelOpCompactAttempt,
		CancelOpRebuild,
		CancelOpShell,
		CancelOpReload,
		CancelOpMCP,
		CancelOpFetch,
		CancelOpNewResume,
	}
	if len(ops) != 8 {
		t.Fatalf("CancelOps = %d, want 8", len(ops))
	}
	seen := map[string]bool{}
	for _, op := range ops {
		if op == "" {
			t.Error("empty CancelOp constant")
		}
		if seen[op] {
			t.Errorf("duplicate CancelOp %q", op)
		}
		seen[op] = true
		if op == string(OpIdle) || op == string(OpAttemptsBetween) || op == string(OpPrompt) || op == string(OpAutoCompact) {
			t.Errorf("CancelOp %q collides with a Snapshot.Operation value", op)
		}
	}
	want := map[string]string{
		CancelOpRun:            "run",
		CancelOpCompactAttempt: "compact-attempt",
		CancelOpRebuild:        "rebuild",
		CancelOpShell:          "shell",
		CancelOpReload:         "reload",
		CancelOpMCP:            "mcp",
		CancelOpFetch:          "fetch",
		CancelOpNewResume:      "new-resume",
	}
	for k, v := range want {
		if k != v {
			t.Errorf("CancelOp constant = %q, want %q", k, v)
		}
	}
}
