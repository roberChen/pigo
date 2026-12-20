package agenthost

// This file implements the regression test for issue #15: Cancel must answer
// false as soon as the run's Done frame is visible, even though the deferred
// finish still holds the run slot open until the post-Done queue pop.

import (
	"context"
	"sync"
	"testing"
	"time"
)

// TestCancelAfterDoneReturnsFalse parks a run between its Done frame and the
// post-Done cleanup (BarrierBeforeDrainSnapshot), then asserts Cancel() reports
// that there is nothing left to cancel while the slot is still registered.
func TestCancelAfterDoneReturnsFalse(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())

	atBarrier := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()

	var hh *agentHost
	barrier := func(phase QueueBarrierPhase) {
		// The barrier must run outside stateMu: holding it would deadlock the
		// host and the test would hang instead of failing cleanly.
		if !hh.stateMu.TryLock() {
			t.Errorf("QueueBarrier(%v) was called with stateMu held", phase)
			return
		}
		hh.stateMu.Unlock()
		if phase != BarrierBeforeDrainSnapshot {
			return
		}
		once.Do(func() {
			close(atBarrier)
			<-release
		})
	}

	h, err := New(Spec{
		Model:        "cancel-after-done",
		ProviderName: "cancel-after-done",
		Provider:     &textReplyProvider{text: "answer"},
		Reloader:     newFakeReloader(),
		QueueBarrier: barrier,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	hh = h.(*agentHost)
	log := newEventLog(hh)
	t.Cleanup(func() {
		unblock()
		_ = h.Close(context.Background())
	})

	res, err := h.Submit(context.Background(), SubmitRequest{Raw: "finish me"})
	if err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(t, "the run to emit Done", func() bool { return log.count(isDoneFrame) == 1 })
	select {
	case <-atBarrier:
	case <-time.After(10 * time.Second):
		t.Fatal("the post-Done cleanup never reached BarrierBeforeDrainSnapshot")
	}

	// We are after Done and before the slot is cleared: the run is over, so
	// Cancel must not claim there is still work to cancel.
	hh.stateMu.Lock()
	slotHeld := hh.run != nil
	hh.stateMu.Unlock()
	if !slotHeld {
		t.Fatal("the run slot was already cleared before the barrier; the test did not exercise the post-Done window")
	}
	if h.Cancel() {
		t.Fatal("Cancel() = true after Done, want false")
	}

	unblock()
	waitFor(t, "the run slot to clear", func() bool { return hh.runIsNil() })
	soakAssertIdle(t, hh, "after cancel-after-done")
}
