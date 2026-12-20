// This file implements the host's session-level trust lifecycle
// (spec-host-standard-interface §3.3 item 3, §5.4): the local policy seams
// ClearSessionGrants and SetDenySideEffects, the /trust once transition, and the
// off-lock rebuild of the hook dispatcher and command catalog that every policy
// change performs.
//
// Lock order is policyMu → stateMu. The permission gate never takes policyMu, so
// an owner transition running a rebuild cannot block a tool call; the policy
// state itself is updated in a short stateMu critical section and observed by the
// very next tool call. Hooks and the command catalog are rebuilt with stateMu
// released (both walk the disk), then installed in another short critical
// section. The binding is not replaced and SessionStart is not re-dispatched:
// only the hook layer, its pending one-shot reminders and the slash catalog move.

package agenthost

import (
	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/hooks"
	"github.com/roberChen/pigo/internal/plugin"
)

// ClearSessionGrants implements the local policy seam: it unconditionally clears
// the session-scoped grants (sessionTrusted and alwaysApproved), then rebuilds
// the hook set and the command catalog from the remaining persistent trust. A
// pending SessionStart/UserPromptSubmit one-shot registered by the old hooks is
// dropped with them. The binding, history, epoch, Seq and ViewRev are untouched
// and SessionStart is not re-dispatched.
func (h *agentHost) ClearSessionGrants() {
	h.policyMu.Lock()
	defer h.policyMu.Unlock()
	h.stateMu.Lock()
	h.sessionTrusted = false
	h.alwaysApproved = false
	h.stateMu.Unlock()
	h.rebuildPolicyLocked()
}

// SetDenySideEffects implements the local policy seam: it flips the runtime
// deny-side-effects flag as the owner's transport changes. The permission gate
// reads the flag live, so the next tool call observes it immediately; no rebuild
// is needed.
func (h *agentHost) SetDenySideEffects(deny bool) {
	h.policyMu.Lock()
	defer h.policyMu.Unlock()
	h.stateMu.Lock()
	h.denySideEffects = deny
	h.publishSnapshotLocked()
	h.stateMu.Unlock()
}

// trustOnce is the /trust once transition: in one policy transition and one
// stateMu critical section it clears the previous session grants (discarding an
// old one-shot) and then sets sessionTrusted, then rebuilds hooks and catalog
// off-lock. The set follows the clear; it never calls ClearSessionGrants and
// then sets the flag separately.
func (h *agentHost) trustOnce() {
	h.policyMu.Lock()
	defer h.policyMu.Unlock()
	h.stateMu.Lock()
	h.sessionTrusted = false
	h.alwaysApproved = false
	h.sessionTrusted = true
	h.stateMu.Unlock()
	h.rebuildPolicyLocked()
}

// rebuildPolicyLocked rebuilds the hook dispatcher and the slash command catalog
// from the current trust state and installs them. The caller holds policyMu and
// must hold no other lock: the rebuild does disk I/O and takes stateMu only in
// short critical sections, so a gate call is never blocked behind it.
func (h *agentHost) rebuildPolicyLocked() {
	if h.spec.PolicyRebuildBarrier != nil {
		h.spec.PolicyRebuildBarrier("start")
	}
	// Capture the immutable inputs under stateMu: the binding, the desired
	// generation, the plugin manager and the shell.
	h.stateMu.Lock()
	b := h.binding
	plugins := h.plugins
	shell := h.shellInst
	desired := h.desired.Load()
	reminders := h.reminders
	h.stateMu.Unlock()
	if b == nil {
		if h.spec.PolicyRebuildBarrier != nil {
			h.spec.PolicyRebuildBarrier("end")
		}
		return
	}

	// Resolve the hook set with the trust the gate now sees, and build the
	// dispatcher without dispatching SessionStart (this is the same session).
	trusted := h.hooksTrusted()
	deps := run.HookDeps{
		SessionID:  b.header.ID,
		ProjectDir: h.cwd,
		WarnLog:    diag.Writer(),
		Shell:      shell,
	}
	var base func(agentcore.AgentEvent)
	if n := plugin.NewEventNotifier(plugins, diag.Writer()); n != nil {
		base = n.Handle
	}
	var (
		dispatcher *hooks.Dispatcher
		onEvent    = base
	)
	if set, err := run.ResolveHookSet(h.cwd, trusted); err != nil {
		diag.Diagf("hooks disabled: %v", err)
	} else if d := run.BuildDispatcher(set, deps); d != nil {
		dispatcher = d
		n := hooks.NewHookNotifier(d, deps.SessionID, deps.ProjectDir)
		onEvent = chainEvent(base, n.Handle)
	}

	// Drop the old hooks' pending one-shot reminders so their additionalContext
	// cannot leak into the next turn; todo/goal/schedule providers stay put.
	if reminders != nil {
		reminders.Unregister(run.SessionStartReminderName)
		reminders.Unregister(run.UserPromptSubmitReminderName)
	}

	// Rebuild the slash surface off-lock; the project tier is trusted only when
	// the cleared state says so.
	slashReg, catalog := h.buildCommandSurface(desired, b, h.sharedSnapshot())
	trustInfo := sampleTrustInfo(h.trust, h.cwd)

	h.stateMu.Lock()
	// The binding is not replaced, only its hook layer and slash registry.
	b.hookDeps = deps
	b.dispatcher = dispatcher
	b.onEvent = onEvent
	b.slashReg = slashReg
	h.commandCatalog = catalog
	h.trustInfo = trustInfo
	h.publishSnapshotLocked()
	h.stateMu.Unlock()

	if h.spec.PolicyRebuildBarrier != nil {
		h.spec.PolicyRebuildBarrier("end")
	}
}

// dropSessionGrantsForSwitch clears the session grants before switchSession
// wires the new session's hooks. Unlike ClearSessionGrants it does not rebuild:
// switchSession's normal path builds the new binding, reminder registry, hook
// set and command catalog immediately afterwards. The caller holds policyMu.
func (h *agentHost) dropSessionGrantsForSwitch() {
	h.stateMu.Lock()
	h.sessionTrusted = false
	h.alwaysApproved = false
	h.stateMu.Unlock()
}
