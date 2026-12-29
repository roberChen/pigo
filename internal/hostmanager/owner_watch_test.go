// This file implements tests for the remote owner-attachment contract
// (tasks/spec-subagent-dispatch-reliability.md §3.5): the broadcast wake
// channel, manager ownership transitions, and the production factory's
// default-Deferred / explicit-opt-in AutoIdle wiring.
package hostmanager

import (
	"testing"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

// CancelAutoRun makes fakeHost satisfy agenthost.AutoRunCanceller so the
// manager's owner-detach path can be observed without a real auto-idle host.
func (h *fakeHost) CancelAutoRun(cause error) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.autoCancelCalls++
	h.autoCancelCause = cause
	return h.autoCancelReturn
}

func TestOwnerWatchBroadcastsOnChange(t *testing.T) {
	w := newOwnerWatch(false)
	if w.Attached() {
		t.Fatal("new watch with initial=false reports attached")
	}
	wake1 := w.Wake()
	if w.Set(false) {
		t.Fatal("Set(false) on an already-false watch broadcast")
	}
	if w.Set(true) != true || !w.Attached() {
		t.Fatal("Set(true) did not flip and broadcast")
	}
	select {
	case <-wake1:
	default:
		t.Fatal("old wake channel was not closed on attach")
	}
	wake2 := w.Wake()
	if wake2 == wake1 {
		t.Fatal("wake channel was not replaced on attach")
	}
	select {
	case <-wake2:
		t.Fatal("new wake channel is already closed")
	default:
	}
	if !w.Set(false) || w.Attached() {
		t.Fatal("Set(false) did not flip to detached")
	}
	select {
	case <-wake2:
	default:
		t.Fatal("wake channel was not closed on detach")
	}
	if w.Wake() == wake2 {
		t.Fatal("wake channel was not replaced on detach")
	}
}

// TestManagerOwnerWatchTracksOwnership verifies the manager updates the session's
// owner broadcast on create/detach/resume and tells the host to cancel only its
// auto-run on owner detachment.
func TestManagerOwnerWatchTracksOwnership(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	cfg := f.factory.lastConfig()
	if cfg.ownerWatch == nil {
		t.Fatal("manager did not pass an owner watch to the factory")
	}
	if !cfg.ownerWatch.Attached() {
		t.Fatal("session created for an owner is not attached")
	}
	wakeAttached := cfg.ownerWatch.Wake()

	// Owner detach makes the session ownerless and broadcasts.
	host := f.factory.last()
	host.mu.Lock()
	host.autoCancelReturn = true
	host.mu.Unlock()
	f.mustCall(lease, hostapi.MethodClientDetach, hostapi.WireClientDetachParams{})
	if cfg.ownerWatch.Attached() {
		t.Fatal("owner detach left the owner watch attached")
	}
	select {
	case <-wakeAttached:
	default:
		t.Fatal("owner detach did not close the wake channel")
	}
	host.mu.Lock()
	calls := host.autoCancelCalls
	cause := host.autoCancelCause
	host.mu.Unlock()
	if calls != 1 {
		t.Fatalf("host CancelAutoRun calls after owner detach = %d, want 1", calls)
	}
	if cause != agenthost.ErrOwnerDetached {
		t.Fatalf("owner detach cancellation cause = %v, want ErrOwnerDetached", cause)
	}

	// Another lease takes ownership: attached again, with a fresh wake channel.
	other := f.localLease()
	f.mustCall(other, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: created.Session.ID,
		Mode:      hostapi.ResumeModeOwner,
	})
	if !cfg.ownerWatch.Attached() {
		t.Fatal("owner resume did not mark the owner attached")
	}
	freshWake := cfg.ownerWatch.Wake()
	select {
	case <-freshWake:
		t.Fatal("fresh wake channel is already closed after resume")
	default:
	}
}

// TestManagerOwnerWatchTracksLeaseRelease verifies releasing the owning lease
// (connection EOF / expiry path) also detaches and broadcasts.
func TestManagerOwnerWatchTracksLeaseRelease(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	f.create(lease)
	cfg := f.factory.lastConfig()
	wake := cfg.ownerWatch.Wake()
	f.m.ReleaseLease(lease)
	if cfg.ownerWatch.Attached() {
		t.Fatal("lease release left the owner watch attached")
	}
	select {
	case <-wake:
	default:
		t.Fatal("lease release did not close the wake channel")
	}
}

// TestProdFactoryOwnerSubAgentDeliveryOptIn verifies the factory's owner wiring:
// OwnerAttached/OwnerWake are always wired for a managed session, AutoIdle
// requires the explicit server opt-in and an attached owner, and the default
// remains Deferred.
func TestProdFactoryOwnerSubAgentDeliveryOptIn(t *testing.T) {
	t.Run("default deferred", func(t *testing.T) {
		cfg := SessionConfig{ownerWatch: newOwnerWatch(true)}
		spec := agenthost.Spec{}
		applyOwnerSubAgentDelivery(&spec, false, cfg)
		if spec.SubAgentDelivery != agenthost.SubAgentDeliveryDeferred {
			t.Fatalf("delivery = %v, want Deferred by default", spec.SubAgentDelivery)
		}
		if spec.OwnerAttached == nil || spec.OwnerWake == nil {
			t.Fatal("OwnerAttached/OwnerWake were not wired")
		}
		if !spec.OwnerAttached() {
			t.Fatal("wired OwnerAttached reports false for an attached owner")
		}
		if wake := spec.OwnerWake(); wake == nil {
			t.Fatal("wired OwnerWake returned nil")
		}
	})

	t.Run("opt-in attached", func(t *testing.T) {
		cfg := SessionConfig{ownerWatch: newOwnerWatch(true)}
		spec := agenthost.Spec{}
		applyOwnerSubAgentDelivery(&spec, true, cfg)
		if spec.SubAgentDelivery != agenthost.SubAgentDeliveryAutoIdle {
			t.Fatalf("delivery = %v, want AutoIdle with opt-in and attached owner", spec.SubAgentDelivery)
		}
		wake := spec.OwnerWake()
		cfg.ownerWatch.Set(false)
		if spec.OwnerAttached() {
			t.Fatal("wired OwnerAttached did not follow detach")
		}
		select {
		case <-wake:
		default:
			t.Fatal("wired OwnerWake did not broadcast detach")
		}
	})

	t.Run("opt-in starts AutoIdle gated until owner attaches", func(t *testing.T) {
		cfg := SessionConfig{ownerWatch: newOwnerWatch(false)}
		spec := agenthost.Spec{}
		applyOwnerSubAgentDelivery(&spec, true, cfg)
		if spec.SubAgentDelivery != agenthost.SubAgentDeliveryAutoIdle {
			t.Fatalf("delivery = %v, want AutoIdle with server opt-in", spec.SubAgentDelivery)
		}
		if spec.OwnerAttached == nil || spec.OwnerAttached() {
			t.Fatal("detached-at-assembly owner must report OwnerAttached=false")
		}
		wake := spec.OwnerWake()
		cfg.ownerWatch.Set(true)
		if !spec.OwnerAttached() {
			t.Fatal("OwnerAttached did not follow later owner attach")
		}
		select {
		case <-wake:
		default:
			t.Fatal("OwnerWake did not broadcast later owner attach")
		}
	})
}

// Compile-time proof the manager's owner-detach path can call the optional
// host capability.
var _ agenthost.AutoRunCanceller = (*fakeHost)(nil)

// TestObserverResumeKeepsOwnerWatchDetached verifies an observer never appears
// owner-attached: API keys are trimmed, and the observer resume must not enable
// the remote AutoIdle path.
func TestObserverResumeKeepsOwnerWatchDetached(t *testing.T) {
	f := newFixture(t)
	owner := f.localLease()
	created := f.create(owner)
	f.mustCall(owner, hostapi.MethodClientDetach, hostapi.WireClientDetachParams{})

	observer := f.hello(f.m.NewHTTPPrincipal("conn-observer-watch", hostapi.RoleObserver))
	f.mustCall(observer, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: created.Session.ID,
		Mode:      hostapi.ResumeModeObserver,
		Subscribe: ptrBool(false),
	})
	cfg := f.factory.lastConfig()
	if cfg.ownerWatch == nil {
		t.Fatal("observer resume did not pass an owner watch")
	}
	if cfg.ownerWatch.Attached() {
		t.Fatal("observer resume left the owner watch attached")
	}
	spec := agenthost.Spec{}
	applyOwnerSubAgentDelivery(&spec, true, cfg)
	if spec.OwnerAttached == nil || spec.OwnerAttached() {
		t.Fatal("observer session must report OwnerAttached=false")
	}
}
