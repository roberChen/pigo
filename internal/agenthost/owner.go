// This file implements the host-side owner-detach contract for idle sub-agent
// auto-runs (tasks/spec-subagent-dispatch-reliability.md §3.5): the session
// owner detaches, the host cancels only the synthetic report run (never a
// human run or an async child), and a synthetic run that cannot prompt a human
// is marked non-interactive so the permission gate fails closed instead of
// waiting for an owner.
package agenthost

import (
	"context"

	"github.com/roberChen/pigo/internal/agentcore"
)

// AutoRunCanceller is the optional host capability the session manager uses
// when its owner detaches. It is deliberately not part of the Host interface:
// only the auto-idle host implements it, and every other Host (the remote
// adapter, test doubles) compiles unchanged.
type AutoRunCanceller interface {
	// CancelAutoRun stops the active synthetic sub-agent report run (if any)
	// with cause, drops any queued synthetic report prompt so an ownerless host
	// never starts one, and reports whether anything was stopped or dropped. It
	// never touches a human run or an async child job.
	CancelAutoRun(cause error) bool
}

// nonInteractiveRunKey marks a context whose run has no human at the keyboard
// (an idle sub-agent report). The permission gate reads it to fail closed
// rather than invoking an interactive Approver that could hang unattended.
type nonInteractiveRunKey struct{}

// withNonInteractiveRun tags ctx as an unattended synthetic run.
func withNonInteractiveRun(ctx context.Context) context.Context {
	return context.WithValue(ctx, nonInteractiveRunKey{}, true)
}

// isNonInteractiveRun reports whether ctx belongs to an unattended synthetic
// run.
func isNonInteractiveRun(ctx context.Context) bool {
	v, _ := ctx.Value(nonInteractiveRunKey{}).(bool)
	return v
}

// CancelAutoRun implements AutoRunCanceller. stateMu guards the active run's
// autoRun/cancelCause fields and the queue, so it checks the synthetic origin
// and records the cause in one critical section; the cancel func runs outside
// the lock (cancellation can wake the pump, which takes stateMu on exit).
func (h *agentHost) CancelAutoRun(cause error) bool {
	if h == nil {
		return false
	}
	if cause == nil {
		cause = ErrOwnerDetached
	}
	h.stateMu.Lock()
	if h.closing {
		h.stateMu.Unlock()
		return false
	}
	stopped := false
	// An idle auto-run is never queued in the normal path, but a race with a
	// pending reload can park one in the queue/payload. Drop it so an ownerless
	// host cannot start it after the current operation settles.
	if len(h.queue) > 0 {
		kept := make([]QueuedPrompt, 0, len(h.queue))
		for _, p := range h.queue {
			if p.Origin == agentcore.UserMessageOriginSubAgentReport {
				stopped = true
				continue
			}
			kept = append(kept, p)
		}
		if stopped {
			h.queue = kept
			h.publishQueueLocked()
		}
	}
	if h.maint != nil && h.maint.payload != nil && h.maint.payload.Origin == agentcore.UserMessageOriginSubAgentReport {
		h.maint.payload = nil
		stopped = true
	}
	var cancel context.CancelFunc
	if h.run != nil && !h.run.finished && h.run.autoRun {
		if h.run.cancelCause == nil {
			h.run.cancelCause = cause
		}
		cancel = h.run.cancel
		stopped = true
	}
	h.stateMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if stopped {
		h.kickIdleSubAgentWatcher()
	}
	return stopped
}

// runCancelCause reads the auto-run cancellation cause recorded under stateMu.
// The pump calls it before emitting Done so the owner-detach stop is visible to
// the front-end as errors.Is(err, ErrOwnerDetached), not as a clean finish.
func (h *agentHost) runCancelCause(run *activeRun) error {
	if h == nil || run == nil {
		return nil
	}
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return run.cancelCause
}
