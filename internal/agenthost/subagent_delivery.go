// This file implements idle sub-agent outcome delivery: when the session is
// idle and the host policy is AutoIdle (plus owner attached), completed
// background sub-agent reports start a synthetic turn instead of waiting for
// the next human prompt.
package agenthost

import (
	"context"
	"strings"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/logging"
	"github.com/roberChen/pigo/internal/runtime"
)

func (h *agentHost) kickIdleSubAgentWatcher() {
	if h == nil || h.idleKick == nil {
		return
	}
	select {
	case h.idleKick <- struct{}{}:
	default:
	}
}

func (h *agentHost) ownerAttached() bool {
	if h == nil || h.spec.OwnerAttached == nil {
		return true
	}
	return h.spec.OwnerAttached()
}

func (h *agentHost) ownerWakeCh() <-chan struct{} {
	if h == nil || h.spec.OwnerWake == nil {
		return nil
	}
	return h.spec.OwnerWake()
}

// idleSubAgentWatcher delivers settled outcomes while the host is idle. It
// waits for a job completion (or a kick after a run settles), never blocks a
// foreground run, and stays silent when the owner is detached.
func (h *agentHost) idleSubAgentWatcher() {
	if h == nil || h.jobs == nil {
		return
	}
	for {
		if !h.ownerAttached() {
			select {
			case <-h.closeDone:
				return
			case <-h.idleKick:
			case <-h.ownerWakeCh():
			}
			continue
		}
		changed := h.jobs.Changed()
		started, busy := h.tryIdleSubAgentDelivery()
		if started {
			continue
		}
		if busy {
			// A foreground run owns delivery; wait until it settles or ownership
			// changes instead of spinning on a channel that is already closed.
			select {
			case <-h.closeDone:
				return
			case <-h.idleKick:
			case <-h.ownerWakeCh():
			}
			continue
		}
		select {
		case <-h.closeDone:
			return
		case <-changed:
		case <-h.idleKick:
		case <-h.ownerWakeCh():
		}
	}
}

// tryIdleSubAgentDelivery checks the complete idle predicate under stateMu,
// takes settled reports, and starts one synthetic run with them. It returns
// (started, busy): busy means some other operation owns the host, so the watcher
// must wait for a kick rather than a job change.
func (h *agentHost) tryIdleSubAgentDelivery() (started, busy bool) {
	if h == nil || h.jobs == nil {
		return false, false
	}
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	if h.closing || h.run != nil || h.maint != nil || h.reporting > 0 || h.gate.Active || h.shell != nil || len(h.queue) > 0 {
		return false, true
	}
	if h.spec.SubAgentDelivery != SubAgentDeliveryAutoIdle || !h.ownerAttached() {
		return false, false
	}
	maxRuns := h.spec.MaxIdleAutoRuns
	if maxRuns <= 0 {
		maxRuns = 3
	}
	if h.idleAutoRuns >= maxRuns {
		return false, true
	}
	ctx := runtime.WithSubAgentOwnerScope(context.Background(), h.jobScope)
	msgs := h.jobs.TakeDeliveries(ctx)
	if len(msgs) == 0 {
		return false, false
	}
	var text strings.Builder
	var outcomeIDs []string
	for i, msg := range msgs {
		um, ok := msg.(agentcore.UserMessage)
		if !ok {
			continue
		}
		if i > 0 && text.Len() > 0 {
			text.WriteString("\n\n")
		}
		text.WriteString(agentcore.ContentToText(um.Content))
		outcomeIDs = append(outcomeIDs, um.OutcomeIDs...)
	}
	p := QueuedPrompt{
		Text:       text.String(),
		Content:    agentcore.ContentList{agentcore.NewTextContent(text.String())},
		Display:    "sub-agent report",
		Origin:     agentcore.UserMessageOriginSubAgentReport,
		OutcomeIDs: outcomeIDs,
	}
	h.idleAutoRuns++
	state, _, _, err := h.startRunLocked(false, &p, false)
	if err != nil || state != SubmitStarted {
		logging.Logger("agenthost.subagent").Warn("idle subagent delivery did not start", "state", state, "error", err)
		return false, false
	}
	logging.Logger("agenthost.subagent").Info("idle subagent delivery started", "outcomes", len(msgs), "auto_run", h.idleAutoRuns)
	return true, false
}
