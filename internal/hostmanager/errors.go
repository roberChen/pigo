// This file maps agenthost's sentinel errors onto the wire error codes of §4.5.
//
// agenthost deliberately keeps its own sentinels (it does not import hostapi),
// so the manager is the only place that knows both vocabularies. Every error an
// agenthost method returns goes through hostError before it reaches a client:
// an unmapped sentinel would otherwise collapse into -32603 and lose the
// actionable code (ERR_BUSY, ERR_CLOSED, ERR_NOT_A_COMMAND, ...).
package hostmanager

import (
	"context"
	"errors"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

// hostError maps one agenthost error onto a wire error. A *WireError that the
// host passed through keeps its code; a known sentinel gets its protocol code
// and a user-facing message; anything else becomes the generic internal error so
// no internals cross the wire (§4.5, §4.9.14).
func hostError(err error) error {
	if err == nil {
		return nil
	}
	var we *hostapi.WireError
	if errors.As(err, &we) && we.Code != 0 {
		cp := *we
		return &cp
	}
	switch {
	case errors.Is(err, agenthost.ErrBusy):
		return hostapi.NewError(hostapi.ErrCodeBusy,
			"the session is busy; retry once the current operation finishes")
	case errors.Is(err, agenthost.ErrClosed):
		return hostapi.NewError(hostapi.ErrCodeClosed, "the session is closing or closed")
	case errors.Is(err, agenthost.ErrCloseTimeout):
		return hostapi.NewError(hostapi.ErrCodeDeadline, "the operation did not finish in time")
	case errors.Is(err, agenthost.ErrNotACommand):
		return hostapi.NewError(hostapi.ErrCodeNotACommand, "not a slash command")
	case errors.Is(err, agenthost.ErrUnsupported):
		return hostapi.NewError(hostapi.ErrCodeUnsupported,
			"this command has no remote form; use the dedicated method")
	case errors.Is(err, agenthost.ErrAttached):
		return hostapi.NewError(hostapi.ErrCodeAttached, "the tool call is already attached")
	case errors.Is(err, agenthost.ErrNoSuchCall):
		return hostapi.NewError(hostapi.ErrCodeNoSuchCall, "no such tool call")
	case errors.Is(err, agenthost.ErrDetached):
		return hostapi.NewError(hostapi.ErrCodeDetached, "the attachment was detached")
	case errors.Is(err, context.Canceled):
		return hostapi.NewError(hostapi.ErrCodeCancelled, "the request was cancelled")
	case errors.Is(err, context.DeadlineExceeded):
		return hostapi.NewError(hostapi.ErrCodeDeadline, "the request deadline was exceeded")
	case errors.Is(err, agenthost.ErrNoSuchSubAgent):
		return hostapi.NewErrorData(hostapi.ErrCodeNotFound, "sub-agent not found",
			map[string]string{"reason": hostapi.SubAgentReasonNotFound})
	case errors.Is(err, agenthost.ErrTranscriptCursorExpired):
		return hostapi.NewErrorData(hostapi.ErrCodeNotFound, "transcript cursor expired",
			map[string]string{"reason": hostapi.SubAgentReasonCursorExpired})
	case errors.Is(err, agenthost.ErrTranscriptTooLarge):
		return hostapi.NewErrorData(hostapi.ErrCodePayloadTooLarge,
			"sub-agent transcript fragment exceeds frame limit",
			map[string]string{"reason": hostapi.SubAgentReasonPayloadTooLarge})
	case errors.Is(err, agenthost.ErrTranscriptUnsupported):
		return hostapi.NewError(hostapi.ErrCodeUnsupported,
			"sub-agent transcript is not supported by this host")
	case errors.Is(err, agenthost.ErrTranscriptForbidden):
		return hostapi.NewError(hostapi.ErrCodeForbidden, "sub-agent transcript is forbidden")
	// Configuration values the host cannot resolve are the caller's mistake, not
	// an internal failure: a model id with no provider (or an empty one) and a
	// thinking level outside the seven-value enum both answer invalid-params
	// (spec-acp-osc §3.11, §4.1). ErrBusy/ErrClosed above still win, so a busy or
	// closing session keeps its own code.
	case errors.Is(err, agenthost.ErrModelUnresolvable):
		return hostapi.NewError(hostapi.CodeInvalidParams, "the model cannot be resolved")
	case errors.Is(err, agenthost.ErrInvalidThinking):
		return hostapi.NewError(hostapi.CodeInvalidParams, "unknown thinking level")
	default:
		return hostapi.ToWireError(err)
	}
}
