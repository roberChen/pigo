// This file implements durable idle sub-agent outcome delivery: when the
// session is idle and the host policy is AutoIdle (plus owner attached), the
// watcher reserves outcome leases, rechecks the complete idle predicate and
// generation under stateMu, and starts one synthetic report run.
package agenthost

import (
	"context"
	"strings"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/logging"
	"github.com/roberChen/pigo/internal/runtime"
)

func (h *agentHost) kickIdleSubAgentWatcher() {
	if h == nil {
		return
	}
	h.idleGen.Add(1)
	if h.idleKick == nil {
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

func (h *agentHost) jobsSnapshot() *runtime.SubAgentJobs {
	if h == nil {
		return nil
	}
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return h.jobs
}

func (h *agentHost) sessionIDForDelivery() string {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	if h.binding != nil && h.binding.header.ID != "" {
		return h.binding.header.ID
	}
	return ""
}

// idleSubAgentWatcher delivers settled outcomes while the host is idle. It
// captures the owner-wake channel before checking attachment (so an attach or
// detach racing the check cannot be missed) and never reads h.jobs outside
// stateMu.
func (h *agentHost) idleSubAgentWatcher() {
	if h == nil {
		return
	}
	for {
		ownerWake := h.ownerWakeCh()
		if !h.ownerAttached() {
			select {
			case <-h.closeDone:
				return
			case <-h.idleKick:
			case <-ownerWake:
			}
			continue
		}
		jobs := h.jobsSnapshot()
		if jobs == nil {
			select {
			case <-h.closeDone:
				return
			case <-h.idleKick:
			case <-ownerWake:
			}
			continue
		}
		changed := jobs.Changed()
		started, busy := h.tryIdleSubAgentDelivery()
		if started {
			continue
		}
		if busy {
			select {
			case <-h.closeDone:
				return
			case <-h.idleKick:
			case <-ownerWake:
			}
			continue
		}
		select {
		case <-h.closeDone:
			return
		case <-changed:
		case <-h.idleKick:
		case <-ownerWake:
		}
	}
}

// tryIdleSubAgentDelivery is a two-phase reservation: phase 1 snapshots the
// idle predicate under stateMu, reserves outcome leases off-lock, and phase 2
// rechecks the complete predicate + generation under stateMu before starting a
// synthetic run. A failed/refused start always releases the batch back to
// pending.
func (h *agentHost) tryIdleSubAgentDelivery() (started, busy bool) {
	if h == nil {
		return false, false
	}
	h.stateMu.Lock()
	jobs := h.jobs
	if jobs == nil {
		h.stateMu.Unlock()
		return false, false
	}
	if h.closing || h.run != nil || h.maint != nil || h.reporting > 0 || h.gate.Active || h.shell != nil || len(h.queue) > 0 {
		h.stateMu.Unlock()
		return false, true
	}
	if h.spec.SubAgentDelivery != SubAgentDeliveryAutoIdle || !h.ownerAttached() {
		h.stateMu.Unlock()
		return false, false
	}
	maxRuns := h.spec.MaxIdleAutoRuns
	if maxRuns <= 0 {
		maxRuns = 3
	}
	if h.idleAutoRuns >= maxRuns {
		h.publishLocked(Notice{Text: "idle sub-agent auto-run limit reached; pending reports remain queued"})
		h.stateMu.Unlock()
		return false, true
	}
	sessionID := ""
	if h.binding != nil && h.binding.header.ID != "" {
		sessionID = h.binding.header.ID
	}
	gen := h.idleGen.Load()
	h.stateMu.Unlock()

	// Reserve leases outside stateMu/jobs.mu. The store I/O happens here.
	ctx := context.Background()
	if sessionID != "" {
		ctx = agentcore.WithSessionID(ctx, sessionID)
	}
	ctx = runtime.WithSubAgentOwnerScope(ctx, h.jobScope)
	batch := jobs.ReserveFollowUpMessagesNow(ctx, nil)
	if batch == nil {
		return false, false
	}
	text, outcomeIDs, ok := aggregateIdleMessages(batch.Messages)
	if !ok {
		batch.Release()
		return false, false
	}

	h.stateMu.Lock()
	if h.jobs != jobs || h.idleGen.Load() != gen || h.closing || h.run != nil || h.maint != nil || h.reporting > 0 || h.gate.Active || h.shell != nil || len(h.queue) > 0 || h.spec.SubAgentDelivery != SubAgentDeliveryAutoIdle || !h.ownerAttached() {
		h.stateMu.Unlock()
		batch.Release()
		return false, true
	}
	if h.idleAutoRuns >= maxRuns {
		h.publishLocked(Notice{Text: "idle sub-agent auto-run limit reached; pending reports remain queued"})
		h.stateMu.Unlock()
		batch.Release()
		return false, true
	}
	p := QueuedPrompt{
		Text:       text,
		Content:    agentcore.ContentList{agentcore.NewTextContent(text)},
		Display:    "sub-agent report",
		Origin:     agentcore.UserMessageOriginSubAgentReport,
		OutcomeIDs: outcomeIDs,
	}
	state, run, _, err := h.startRunLocked(false, &p, false)
	if err != nil || state != SubmitStarted || run == nil {
		h.stateMu.Unlock()
		batch.Release()
		logging.Logger("agenthost.subagent").Warn("idle subagent delivery did not start", "state", state, "error", err)
		return false, false
	}
	run.deliveryBatch = batch
	h.idleAutoRuns++
	autoRuns := h.idleAutoRuns
	h.stateMu.Unlock()
	logging.Logger("agenthost.subagent").Info("idle subagent delivery started", "outcomes", len(outcomeIDs), "auto_run", autoRuns)
	return true, false
}

func aggregateIdleMessages(msgs []agentcore.AgentMessage) (string, []string, bool) {
	var text strings.Builder
	var outcomeIDs []string
	seen := make(map[string]bool)
	for _, msg := range msgs {
		um, ok := msg.(agentcore.UserMessage)
		if !ok {
			continue
		}
		body := agentcore.ContentToText(um.Content)
		if strings.TrimSpace(body) == "" {
			continue
		}
		if text.Len() > 0 {
			text.WriteString("\n\n")
		}
		text.WriteString(body)
		for _, id := range um.OutcomeIDs {
			if id != "" && !seen[id] {
				seen[id] = true
				outcomeIDs = append(outcomeIDs, id)
			}
		}
	}
	if strings.TrimSpace(text.String()) == "" {
		return "", nil, false
	}
	return text.String(), outcomeIDs, true
}
