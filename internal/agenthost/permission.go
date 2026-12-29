// This file implements the host's permission gate and session-level trust policy
// (spec-host-standard-interface §3.3 item 3, D7): the Approver seam, the
// fail-closed decision order keyed on built-in tool identity (toolsafety), and
// the state fields (sessionTrusted/alwaysApproved/denySideEffects) the gate reads
// live on every call.
package agenthost

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/toolsafety"
	"github.com/roberChen/pigo/internal/trust"
)

// Default timeout values for the two reverse-request seams. A zero Spec field
// selects these; a negative value means "wait with no timeout".
const (
	DefaultPermissionTimeout = 60 * time.Second
	DefaultAskTimeout        = 300 * time.Second
)

// PermissionGuidanceText is the actionable tail of the permission block messages
// the host itself authors (TC-PERM-022): when a derived timeout or cancellation
// ends the wait before the Approver answers, the model-visible text still names
// the ways out. It stays one bounded line and carries no token, no path and no
// stack. The manager appends the same text to its own permission failures so
// the two layers cannot drift.
const PermissionGuidanceText = "answer the permission prompt in the TUI, trust this project with /trust, or start pigo with --approve"

// PermissionRequest is what an Approver is asked about: one side-effect tool
// call in an untrusted session. InputPreview is the one-line summary of the
// final arguments (after hooks and schema re-validation), for display only.
type PermissionRequest struct {
	CallID       string
	ToolName     string
	InputPreview string
	Cwd          string
}

// PermissionDecision is the operator's answer to a PermissionRequest. Always
// (when Allow is true) grants session-level approval for the current session
// only; it is never persisted to trust.json.
type PermissionDecision struct {
	Allow  bool
	Always bool
}

// Approver is the human-in-the-loop seam the permission gate calls when a
// side_effect tool needs approval. Returning an error, or a context timeout or
// cancellation, is treated as a denial (fail-closed).
type Approver interface {
	ApproveTool(ctx context.Context, req PermissionRequest) (PermissionDecision, error)
}

// PermissionMsg is one permission request as it crosses to the front-end's
// message loop. Reply is buffered with capacity 1, so the responder never blocks
// on the send even if the Approver has already given up on the context. Settled
// is closed when ApproveTool returns (a reply arrived, or the context expired);
// a front-end can wait on it to dismiss a prompt whose request is no longer
// live. It is optional: a front-end that does not care may leave it nil.
type PermissionMsg struct {
	Req     PermissionRequest
	Reply   chan PermissionDecision
	Settled <-chan struct{}
}

// permissionTimeout resolves a Spec timeout field: zero adopts def, a negative
// value returns 0 (meaning no timeout), a positive value is used as-is.
func permissionTimeout(v, def time.Duration) time.Duration {
	switch {
	case v == 0:
		return def
	case v < 0:
		return 0
	default:
		return v
	}
}

// authorizeToolCall is the host's AuthorizeToolCallFunc, installed on every
// RunConfig (including sub-agent child configs). It reads the policy state live
// from stateMu on every call — never a per-run snapshot and never policyMu — so a
// change made after the run started (owner release, /trust off, deny flip) is
// observed by the very next tool call.
//
// Order of decision (spec §3.3 item 3, mutually exclusive, first match wins):
//  1. read_only → allow;
//  2. denySideEffects → deny (read_only already passed above);
//  3. session → allow;
//  4. sessionTrusted || alwaysApproved || persistent Trusted → allow;
//  5. Approver → allow/deny (Always sets alwaysApproved); nil/timeout/error denies.
func (h *agentHost) authorizeToolCall(ctx context.Context, call agentcore.AgentToolCall, tool agentcore.AgentTool) *agentcore.BeforeToolCallDecision {
	class := toolsafety.ToolSafetyOf(tool)
	if class == agentcore.ToolSafetyReadOnly {
		return nil
	}

	h.stateMu.Lock()
	deny := h.denySideEffects
	sessionTrusted := h.sessionTrusted
	alwaysApproved := h.alwaysApproved
	h.stateMu.Unlock()

	if deny {
		return blockDecision(fmt.Sprintf("tool %q blocked: side-effect tools are disabled in this session (read-only mode)", call.Name))
	}
	if class == agentcore.ToolSafetySession {
		return nil
	}
	if sessionTrusted || alwaysApproved || h.persistentTrusted() {
		return nil
	}

	// An unattended synthetic run (an idle sub-agent report) has no human to
	// answer an Approver prompt: reject instead of hanging the auto-run on an
	// owner that may never come back.
	if isNonInteractiveRun(ctx) {
		return blockDecision(fmt.Sprintf("tool %q blocked: this unattended sub-agent report run has no interactive approver (%s)", call.Name, PermissionGuidanceText))
	}

	if h.spec.Approver == nil {
		return blockDecision(fmt.Sprintf("tool %q blocked: %s is not trusted (use /trust to trust this project, or start pigo with --approve)", call.Name, h.cwd))
	}

	req := PermissionRequest{
		CallID:       call.ID,
		ToolName:     call.Name,
		InputPreview: trust.ToolCallSummary(call),
		Cwd:          h.cwd,
	}
	base := ctx
	if base == nil {
		base = context.Background()
	}
	reqCtx := base
	var cancel context.CancelFunc
	if timeout := permissionTimeout(h.spec.PermissionTimeout, DefaultPermissionTimeout); timeout > 0 {
		reqCtx, cancel = context.WithTimeout(base, timeout)
	} else {
		reqCtx, cancel = context.WithCancel(base)
	}
	defer cancel()

	dec, err := h.spec.Approver.ApproveTool(reqCtx, req)
	// The gate's context is re-checked unconditionally, before the decision is
	// read: a late allow is still a refusal once the wait was cancelled or
	// timed out. Without this an Approver that answers {Allow:true} after its
	// context was cancelled (a user pressing "allow" as the run is cancelled, a
	// response already buffered) would let the side-effect tool run on a run
	// that is already over, and would stamp alwaysApproved from a cancelled
	// request. Fail closed instead (spec-host-standard-interface §3.3).
	if reqCtxErr := reqCtx.Err(); reqCtxErr != nil {
		if errors.Is(reqCtxErr, context.DeadlineExceeded) {
			return blockDecision(fmt.Sprintf("tool %q blocked: permission request timed out (%s)", call.Name, PermissionGuidanceText))
		}
		return blockDecision(fmt.Sprintf("tool %q blocked: permission request was cancelled (%s)", call.Name, PermissionGuidanceText))
	}
	if err != nil {
		// An Approver error is carried as-is: the manager's error already ends
		// with the same actionable guidance, so appending it again would repeat
		// it.
		return blockDecision(fmt.Sprintf("tool %q blocked: permission request failed: %v", call.Name, err))
	}
	if !dec.Allow {
		return blockDecision(fmt.Sprintf("tool %q blocked: permission denied by the operator", call.Name))
	}
	if dec.Always {
		h.stateMu.Lock()
		h.alwaysApproved = true
		h.publishSnapshotLocked()
		h.stateMu.Unlock()
	}
	return nil
}

// blockDecision builds a blocking BeforeToolCallDecision with an explanatory
// text result the model can read.
func blockDecision(msg string) *agentcore.BeforeToolCallDecision {
	content := agentcore.ContentList{agentcore.NewTextContent(msg)}
	return &agentcore.BeforeToolCallDecision{Block: true, Content: &content}
}

// persistentTrusted reads the persistent trust decision for the session's cwd.
// It never consults the manager's session map (that map is shared per directory
// and would leak one session's grant into another).
func (h *agentHost) persistentTrusted() bool {
	if h.trust == nil {
		return false
	}
	return h.trust.NearestTrustDecision(h.cwd).Decision == trust.Trusted
}

// hooksTrusted reports the effective trust value the host injects into hook
// resolution and the project-tier command catalog: the session grant
// (Spec.Approve seed, /trust once) or the persistent decision. It always
// returns an explicit boolean so callers never fall back to the shared session
// map.
func (h *agentHost) hooksTrusted() bool {
	h.stateMu.Lock()
	session := h.sessionTrusted
	h.stateMu.Unlock()
	return session || h.persistentTrusted()
}
