// This file implements the ACP permission adapter (spec-acp-osc §3.9, §4.3):
// the per-session interaction gate shared by session/request_permission and
// elicitation/create, and the agenthost.Approver that turns a host permission
// prompt into one request_permission round-trip. Both are fail-closed: a
// missing, malformed, cancelled or timed-out answer never authorizes a
// side-effecting tool call.
package acp

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/diag"
)

// interactionMaxWaiters caps how many permission/question requests may contend
// for a session's interaction slot at once (spec §4.3). The slot holder itself
// waits with no timeout; the cap only stops a pathological fan-out from piling
// up. Exceeding it fails closed.
const interactionMaxWaiters = 8

// errInteractionQueueFull is returned by interactionGate.Acquire when too many
// requests are already waiting for the slot.
var errInteractionQueueFull = errors.New("acp: too many pending interactive requests")

// interactionGate is the session's interactive slot (spec §4.3): permission and
// question requests share it, so the client is asked about one thing at a time.
// The holder waits with no timeout — a cancel, a close or the client's answer
// ends it — and the waiter cap bounds how many callers may contend, failing
// closed past it.
type interactionGate struct {
	slot chan struct{}

	maxWaiters int

	mu      sync.Mutex
	waiters int
}

// newInteractionGate builds a gate with a waiter cap of interactionMaxWaiters.
func newInteractionGate() *interactionGate {
	return &interactionGate{slot: make(chan struct{}, 1), maxWaiters: interactionMaxWaiters}
}

// Acquire takes the interaction slot, waiting until it is free, ctx is done, or
// the waiter cap is reached. On success the returned release function gives the
// slot back (idempotent). On failure it returns the context error or
// errInteractionQueueFull and nothing is held.
func (g *interactionGate) Acquire(ctx context.Context) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g.mu.Lock()
	if g.waiters >= g.maxWaiters {
		g.mu.Unlock()
		diag.Diagf("acp: interaction queue is full (%d waiters); refusing the request", g.maxWaiters)
		return nil, errInteractionQueueFull
	}
	g.waiters++
	g.mu.Unlock()

	leave := func() {
		g.mu.Lock()
		g.waiters--
		g.mu.Unlock()
	}
	// Prefer an already-cancelled context over taking the slot.
	if err := ctx.Err(); err != nil {
		leave()
		return nil, err
	}
	select {
	case g.slot <- struct{}{}:
		leave()
		var once sync.Once
		return func() {
			once.Do(func() { <-g.slot })
		}, nil
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	}
}

// acpApprover implements agenthost.Approver for one ACP session.
type acpApprover struct {
	sess *session
}

// ApproveTool asks the ACP client whether a side-effecting tool call may run
// (spec §3.9):
//
//  1. announce the pending tool_call card (before any request is sent, so the
//     editor shows what it is being asked about);
//  2. take the session's interaction slot (ctx-aware, fail-closed);
//  3. send session/request_permission with the fixed three options and wait for
//     the nested outcome;
//  4. map allow_once / allow_always / reject_once, refusing everything else.
//
// While the request is pending the interaction is registered with the session so
// a cancelled run can send a best-effort $/cancel_request naming the outbound id
// and cancel the wait context (spec §3.1). allow_always only returns
// Always=true: the host turns that into its session-wide approval and never
// writes trust.json.
func (a *acpApprover) ApproveTool(ctx context.Context, req agenthost.PermissionRequest) (agenthost.PermissionDecision, error) {
	s := a.sess
	if s == nil || s.conn == nil {
		return agenthost.PermissionDecision{}, errors.New("acp: permission request cannot be sent: session is not connected")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// No active run owns the request (the run already ended): refuse before
	// announcing a card or sending anything — nobody could answer it and no
	// cancellation would ever withdraw it.
	if err := s.requireActiveRun(); err != nil {
		return agenthost.PermissionDecision{}, err
	}

	title := permissionToolTitle(req.ToolName, req.InputPreview)
	kind := toolKind(req.ToolName)
	rawInput := permissionRawInput(req.InputPreview)
	// Step 1: the pending card (emitted before the permission request; an
	// existing card is patched instead of announced twice).
	s.emitToolCardPending(req.CallID, title, kind, rawInput)

	// Step 2: the interaction slot, shared with elicitation/create.
	release, err := s.interaction.Acquire(ctx)
	if err != nil {
		return agenthost.PermissionDecision{}, fmt.Errorf("acp: permission request cancelled before it was sent: %w", err)
	}
	defer release()

	// Step 3: the outbound request. pctx is cancelled when the run is cancelled
	// by our own cancel path (cancelInteractions) or when the host cancels ctx.
	params := RequestPermissionRequest{
		SessionID: s.id,
		ToolCall: ToolCallUpdate{
			ToolCallID: req.CallID,
			Title:      title,
			Kind:       kind,
			Status:     ToolStatusPending,
			RawInput:   rawInput,
		},
		Options: permissionOptions(),
	}
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()

	outID, wait, err := s.conn.BeginCall(MethodSessionRequestPermission, params)
	if err != nil {
		return agenthost.PermissionDecision{}, fmt.Errorf("acp: send session/request_permission: %w", err)
	}
	unregister := s.registerInteraction(outID, cancel)
	defer unregister()

	var resp RequestPermissionResponse
	if err := wait(pctx, &resp); err != nil {
		// Cancellation, close, a dropped connection or a malformed response
		// (a flat outcome string fails to decode into the nested union): all
		// fail closed.
		return agenthost.PermissionDecision{}, fmt.Errorf("acp: session/request_permission: %w", err)
	}

	// Step 4: the nested outcome.
	allow, always, err := parsePermissionOutcome(resp)
	if err != nil {
		diag.Diagf("acp: session %s: permission response rejected (fail-closed): %v", s.id, err)
		return agenthost.PermissionDecision{}, fmt.Errorf("acp: %w", err)
	}
	if allow && always {
		diag.Diagf("acp: session %s: client granted allow_always for side-effecting tools in this session", s.id)
	}
	return agenthost.PermissionDecision{Allow: allow, Always: always}, nil
}
