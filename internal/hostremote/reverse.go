package hostremote

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
	"github.com/roberChen/pigo/internal/hostwire"
)

// This file owns the two reverse requests the host sends this client (§4.7) and
// the wire-error mapping the TUI dispatches on.
//
// Both handlers follow the same fail-closed rules as attach.go: an unreadable
// request, a request for a session this adapter is not attached to, a missing
// seam, or a front-end that gave up all answer without granting anything. A
// permission that cannot be asked is a denial; an ask that cannot be asked is an
// error the host turns into a failed question-tool result.

// installReverseHandlers registers the ask and permission handlers on the
// client. The unregister functions are collected with the other callbacks.
func (h *Host) installReverseHandlers() {
	h.unsub = append(h.unsub,
		h.client.OnRequest(hostapi.MethodAskRequest, h.handleAsk),
		h.client.OnRequest(hostapi.MethodPermissionRequest, h.handlePermission),
	)
}

// handleAsk answers one ask.request by handing the questions to the front-end's
// Prompter (§4.7). The reply must carry exactly one answer per question; a
// Prompter that returns a different count is answered with an error rather than
// a truncated or padded list, so the tool sees a failed question instead of an
// invented answer.
func (h *Host) handleAsk(ctx context.Context, params json.RawMessage) (any, *hostapi.WireError) {
	var req hostapi.WireAskRequest
	if err := json.Unmarshal(params, &req); err != nil {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "ask.request params are not readable")
	}
	if !h.ownsSession(req.SessionID) {
		return nil, hostapi.NewError(hostapi.ErrCodeForbidden, "ask.request is for another session")
	}
	if h.prompter == nil {
		return nil, hostapi.NewError(hostapi.ErrCodeUnsupported, "this front-end does not answer ask.request")
	}

	resp, err := h.prompter.Ask(ctx, hostwire.FromWireAskRequest(hostapi.WireAskRequest{
		SessionID: req.SessionID,
		RequestID: req.RequestID,
		Questions: req.Questions,
		TimeoutMs: req.TimeoutMs,
	}))
	if err != nil {
		return nil, askErrorCode(err)
	}
	if len(resp.Answers) != len(req.Questions) {
		return nil, hostapi.NewError(hostapi.ErrCodeUnavailable,
			"the operator answered "+itoa(len(resp.Answers))+" of "+itoa(len(req.Questions))+" questions")
	}
	return hostwire.ToWireAskResponse(resp), nil
}

// askErrorCode classifies a Prompter failure for the wire. A cancelled or
// expired wait is ERR_CANCELLED (the operator dismissed the question); anything
// else is ERR_UNAVAILABLE, because the host's only use for it is to fail the
// tool call.
func askErrorCode(err error) *hostapi.WireError {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return hostapi.NewError(hostapi.ErrCodeCancelled, "the ask request was cancelled")
	}
	return hostapi.NewError(hostapi.ErrCodeUnavailable, "the ask request could not be answered: "+err.Error())
}

// handlePermission answers one permission.request (§4.7). The answer is always
// a result, never a wire error: a request this adapter cannot put in front of
// the operator is a denial, because silence must never grant a side-effect tool.
func (h *Host) handlePermission(ctx context.Context, params json.RawMessage) (any, *hostapi.WireError) {
	deny := hostclient.PermissionResponse{Allow: false, Always: false}
	var req hostapi.WirePermissionRequest
	if err := json.Unmarshal(params, &req); err != nil {
		return deny, nil
	}
	if !h.ownsSession(req.SessionID) {
		return deny, nil
	}
	if h.approver == nil {
		return deny, nil
	}

	decision, err := h.approver.ApproveTool(ctx, agenthost.PermissionRequest{
		CallID:       req.CallID,
		ToolName:     req.ToolName,
		InputPreview: req.Summary,
		Cwd:          req.Cwd,
	})
	if err != nil || !decision.Allow {
		return deny, nil
	}
	return hostclient.PermissionResponse{Allow: true, Always: decision.Always}, nil
}

// ownsSession reports whether a reverse request belongs to the session this
// adapter is attached to. An empty session id on either side means "not
// attributable" and is accepted, exactly as attach.go does: the host addressed
// this lease, and refusing would starve the operator of their own prompts.
func (h *Host) ownsSession(sessionID string) bool {
	own := h.sessionIDValue()
	return own == "" || sessionID == "" || own == sessionID
}

// itoa avoids pulling strconv into the message formatting above.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// mapError maps a wire failure onto the sentinel errors a front-end dispatches
// on (§6). Every other error is returned as-is, wrapped so the caller's
// errors.As still sees the *hostapi.WireError with its code, message and data.
//
// The mapping is deliberately narrow: a front-end branches on these sentinels,
// and inventing one where the host said something specific would hide the very
// detail the operator needs.
func mapError(err error) error {
	if err == nil {
		return nil
	}
	var werr *hostapi.WireError
	if !errors.As(err, &werr) {
		return err
	}
	switch werr.Code {
	case hostapi.ErrCodeBusy, hostapi.ErrCodeConflict, hostapi.ErrCodeInternalTimeout:
		return wrapSentinel(agenthost.ErrBusy, err)
	case hostapi.ErrCodeClosed, hostapi.ErrCodeDetached, hostapi.ErrCodeLeaseExpired:
		return wrapSentinel(agenthost.ErrClosed, err)
	case hostapi.ErrCodeDeadline:
		return wrapSentinel(agenthost.ErrCloseTimeout, err)
	case hostapi.ErrCodeNotACommand:
		return wrapSentinel(agenthost.ErrNotACommand, err)
	case hostapi.ErrCodeUnsupported:
		return wrapSentinel(agenthost.ErrUnsupported, err)
	case hostapi.ErrCodeAttached:
		return wrapSentinel(agenthost.ErrAttached, err)
	case hostapi.ErrCodeNoSuchCall, hostapi.ErrCodeNotFound:
		return wrapSentinel(agenthost.ErrNoSuchCall, err)
	case hostapi.ErrCodeUnavailable:
		// A capability this principal was not granted: the operation exists but
		// this front-end cannot run it, which is what ErrUnsupported means to the
		// caller. The wire detail stays in the chain for the message.
		return wrapSentinel(agenthost.ErrUnsupported, err)
	case hostapi.ErrCodeForbidden, hostapi.ErrCodeUnauthorized:
		// "This principal may not do that" is a policy or credential answer the
		// operator has to read verbatim: the wire error already says which
		// (another client owns the session, the token is an observer, ...), and no
		// sentinel would add anything a front-end could branch on better.
		return err
	default:
		return err
	}
}

// wrapSentinel returns an error that matches sentinel with errors.Is and still
// carries the wire detail for errors.As and the rendered message.
func wrapSentinel(sentinel, wire error) error {
	return &sentinelError{sentinel: sentinel, wire: wire}
}

// sentinelError joins a front-end sentinel with the wire error that caused it.
type sentinelError struct {
	sentinel error
	wire     error
}

func (e *sentinelError) Error() string { return e.sentinel.Error() + ": " + e.wire.Error() }

// Unwrap returns the wire error, so errors.As finds the *hostapi.WireError.
func (e *sentinelError) Unwrap() error { return e.wire }

// Is reports whether target is the sentinel this error was built from.
func (e *sentinelError) Is(target error) bool { return target == e.sentinel }
