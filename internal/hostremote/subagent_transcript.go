package hostremote

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

// mapTranscriptError classifies the optional transcript protocol separately
// from mapError: in particular a transcript NOT_FOUND must never collapse into
// ErrNoSuchCall, and local frame preflight has no WireError to inspect.
func mapTranscriptError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, hostapi.ErrPayloadTooLarge) {
		return wrapSentinel(agenthost.ErrTranscriptTooLarge, err)
	}
	// Call cancellation is local: hostclient abandons this waiter and its id;
	// transport policy does not cancel work already dispatched on the server.
	// The wrapped error is returned as-is so its message and any WireError
	// context survive; errors.Is still classifies it for the caller.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var werr *hostapi.WireError
	if !errors.As(err, &werr) || werr == nil {
		return err
	}
	switch werr.Code {
	case hostapi.CodeMethodNotFound, hostapi.ErrCodeUnsupported, hostapi.ErrCodeUnavailable:
		return wrapSentinel(agenthost.ErrTranscriptUnsupported, err)
	case hostapi.ErrCodePayloadTooLarge:
		return wrapSentinel(agenthost.ErrTranscriptTooLarge, err)
	case hostapi.ErrCodeForbidden, hostapi.ErrCodeUnauthorized:
		return wrapSentinel(agenthost.ErrTranscriptForbidden, err)
	case hostapi.ErrCodeClosed, hostapi.ErrCodeDetached, hostapi.ErrCodeLeaseExpired:
		return wrapSentinel(agenthost.ErrClosed, err)
	case hostapi.ErrCodeNotFound:
		switch transcriptErrorReason(werr.Data) {
		case hostapi.SubAgentReasonCursorExpired:
			return wrapSentinel(agenthost.ErrTranscriptCursorExpired, err)
		case hostapi.SubAgentReasonNotFound, "":
			return wrapSentinel(agenthost.ErrNoSuchSubAgent, err)
		default:
			// Preserve forward compatibility for a future NOT_FOUND reason
			// rather than inventing a terminal classification the peer omitted.
			return err
		}
	default:
		// Invalid params, busy/conflict/timeouts/cancellation and unknown errors
		// retain their original WireError shape for the caller's retry/terminal
		// policy. No generic sentinel obscures the peer's message.
		return err
	}
}

func transcriptErrorReason(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var data struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return ""
	}
	return data.Reason
}
