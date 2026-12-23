package agenthost

// This file implements the regression test for queued human input while a
// foreground run is parked waiting on a background sub-agent job
// (spec-tui-host-split §4.4, §4.8). A message typed after the foreground turns
// settled must wake that wait and be delivered, not sit in the queue for the
// child's whole lifetime.

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/runtime"
)

// TestFollowUpWaitWakesForQueuedPrompt parks the foreground run at the head of
// the follow-up seam (the queue drained empty, before the background job wait),
// queues a prompt there, and verifies it is delivered while the child is still
// gated. Releasing the child afterwards must still deliver its report.
func TestFollowUpWaitWakesForQueuedPrompt(t *testing.T) {
	var (
		parkedOnce  sync.Once
		releaseOnce sync.Once
	)
	parked := make(chan struct{})
	release := make(chan struct{})
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	hh, fx := newBackgroundJobHostWithSpec(t, func(spec *Spec) {
		spec.QueueBarrier = func(phase QueueBarrierPhase) {
			if phase != BarrierBeforeFollowUpWait {
				return
			}
			first := false
			parkedOnce.Do(func() { first = true })
			if !first {
				return
			}
			// Park the run goroutine in the capture-then-check window: the queue
			// was just drained empty, and the background wait has not begun.
			close(parked)
			<-release
		}
	})
	log := newEventLog(hh)
	ctx := context.Background()

	if res, err := hh.Submit(ctx, SubmitRequest{Raw: "start a background job"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	select {
	case <-fx.child.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the background child never started")
	}
	select {
	case <-parked:
	case <-time.After(10 * time.Second):
		t.Fatal("the run never reached the follow-up wait")
	}

	// Queue a human prompt while the run is parked: the run still owns the slot,
	// so Submit queues it.
	res, err := hh.Submit(ctx, SubmitRequest{Raw: "human prompt while child runs"})
	if err != nil || res.State != SubmitQueued {
		t.Fatalf("Submit(human) = (%+v, %v), want SubmitQueued", res, err)
	}
	unblock()

	// Woken by the enqueue, the seam must deliver the prompt while the child is
	// still running (its gate is still closed).
	waitFor(t, "the queued human prompt to be sent while the child is still running", func() bool {
		return fx.parent.requestContaining("human prompt while child runs") >= 1
	})
	if n := log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }); n != 0 {
		t.Fatalf("Done frames before the child finished = %d, want 0: the prompt joins the waiting run", n)
	}
	waitFor(t, "the queue to drain", func() bool {
		ups := queueUpdates(log.snapshot())
		return len(ups) >= 2 && len(ups[0].Items) == 1 && len(ups[len(ups)-1].Items) == 0
	})

	// The wait was only interrupted, not abandoned: releasing the child still
	// delivers its report into the same run.
	close(fx.child.release)
	waitFor(t, "the background report after the queued prompt", func() bool {
		return fx.parent.requestContaining(runtime.SubAgentReportHeader) >= 1
	})
	if got := fx.parent.requestContaining("child report body"); got == 0 {
		t.Fatal("the background child's report never reached the run")
	}
	waitFor(t, "the run to end after the report", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1 && hh.runIsNil()
	})
}
