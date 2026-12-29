// This file implements tests for AutoIdle sub-agent outcome delivery: a
// completed background child starts a synthetic report turn while the host is
// idle, and stays deferred when the owner is detached.
package agenthost

import (
	"context"
	"testing"
	"time"
)

func TestSubAgentIdleAutoDeliveryStartsSyntheticRun(t *testing.T) {
	hh, fx := newBackgroundJobHostWithSpec(t, func(s *Spec) {
		s.SubAgentDelivery = SubAgentDeliveryAutoIdle
	})
	log := newEventLog(hh)
	ctx := context.Background()
	if res, err := hh.Submit(ctx, SubmitRequest{Raw: "start a background job"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	select {
	case <-fx.child.started:
	case <-time.After(10 * time.Second):
		t.Fatal("background child never started")
	}
	// Interrupt the foreground run so the host becomes idle while the child is
	// still running; the job survives.
	if !hh.Cancel() {
		t.Fatal("Cancel() = false")
	}
	waitFor(t, "the foreground run to end", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1 && hh.runIsNil()
	})
	// Releasing the child must auto-start a synthetic report run on the idle
	// host without any human prompt.
	close(fx.child.release)
	waitFor(t, "the idle synthetic report run to consume the child report", func() bool {
		return fx.parent.requestContaining("child report body") >= 1
	})
	waitFor(t, "the synthetic run to settle", func() bool { return hh.runIsNil() })
}

func TestSubAgentIdleDeliveryWaitsForAttachedOwner(t *testing.T) {
	attached := make(chan struct{})
	hh, fx := newBackgroundJobHostWithSpec(t, func(s *Spec) {
		s.SubAgentDelivery = SubAgentDeliveryAutoIdle
		s.OwnerAttached = func() bool {
			select {
			case <-attached:
				return true
			default:
				return false
			}
		}
		s.OwnerWake = func() <-chan struct{} { return attached }
	})
	log := newEventLog(hh)
	ctx := context.Background()
	if res, err := hh.Submit(ctx, SubmitRequest{Raw: "start a background job"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	select {
	case <-fx.child.started:
	case <-time.After(10 * time.Second):
		t.Fatal("background child never started")
	}
	if !hh.Cancel() {
		t.Fatal("Cancel() = false")
	}
	waitFor(t, "the foreground run to end", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1 && hh.runIsNil()
	})
	before := fx.parent.requestCount()
	close(fx.child.release)
	waitFor(t, "the child's row to retire", func() bool {
		items, _ := hh.SubAgentsSnapshot()
		return len(items) == 0
	})
	time.Sleep(100 * time.Millisecond)
	if got := fx.parent.requestCount(); got != before {
		t.Fatalf("detached owner must not start an idle report run: requests %d -> %d", before, got)
	}
	close(attached)
	waitFor(t, "owner attach to trigger the deferred report", func() bool {
		return fx.parent.requestContaining("child report body") >= 1
	})
}
