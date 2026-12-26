// This file implements the event conversions (spec-host-standard-interface
// §4.4, §4.5, §4.9.3): every concrete agenthost.Event frame onto a
// hostapi.WireEvent, and back.
//
// Encoding is the total map the mapping guard requires: every sequenced frame
// has a wire type, and ViewChanged — the host-internal history frame — is the
// one type that produces no frame at all (hostapi.LocalEventTypes).
//
// Two facts drive the error mapping in `done`:
//
//   - agenthost reports a cancelled run with a nil Done.Err (the loop records a
//     terminal assistant turn and finishes cleanly), so the hub tells the
//     converter that the run was cancelled and the frame carries
//     ERR_CANCELLED (1015);
//   - a run failure is ERR_RUN_FAILED (1019) and a persistence warning is
//     ERR_PERSIST_FAILED (1020), never the generic internal error.
package hostconvert

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostwire"
)

// maxErrorMessageRunes bounds a user-facing failure message carried on the
// wire, so a provider body cannot ride a done frame verbatim (§4.9.14).
const maxErrorMessageRunes = 512

// EventInput is the per-session identity the hub stamps onto every frame.
// Seq is normally zero here: the hub assigns it in the same critical section
// that appends to the replay ring.
type EventInput struct {
	SessionID string
	Epoch     string
	Seq       uint64
	// MaxDetailsBytes bounds a tool.end details payload; <= 0 uses
	// hostapi.MaxDetailsBytes.
	MaxDetailsBytes int
	// Cancelled marks that the operator cancelled the run ending with this Done
	// frame (see the file comment). It has no effect on any other frame.
	Cancelled bool
}

// maxDetails resolves the details budget for one conversion.
func maxDetails(n int) int {
	if n <= 0 {
		return hostapi.MaxDetailsBytes
	}
	return n
}

// ToWireEvent converts one agenthost frame to its wire event. The second result
// is false for the host-internal ViewChanged frame, which never reaches the
// wire (§4.4, hostapi.LocalEventTypes).
func ToWireEvent(in EventInput, ev agenthost.Event) (hostapi.WireEvent, bool) {
	wire := hostapi.WireEvent{SessionID: in.SessionID, Epoch: in.Epoch, Seq: in.Seq}
	limit := maxDetails(in.MaxDetailsBytes)

	switch e := ev.(type) {
	case agenthost.RunStarted:
		wire.Type = hostapi.EventTypeRunStarted
		wire.RunID = e.RunID
		wire.Data = mustMarshal(hostapi.WireRunStartedData{
			Prompt:  e.Prompt,
			RunID:   e.RunID,
			Content: hostwire.ToWireContentList(e.Content),
		})
	case agenthost.TextDelta:
		wire.Type = hostapi.EventTypeTextDelta
		wire.RunID = e.RunID
		wire.Data = mustMarshal(hostapi.WireTextDeltaData{Delta: e.Delta})
	case agenthost.ThinkingDelta:
		wire.Type = hostapi.EventTypeThinkingDelta
		wire.RunID = e.RunID
		wire.Data = mustMarshal(hostapi.WireThinkingDeltaData{Text: e.Text})
	case agenthost.TurnEnd:
		wire.Type = hostapi.EventTypeTurnEnd
		wire.RunID = e.RunID
		wire.Data = mustMarshal(hostapi.WireTurnEndData{
			Message: hostwire.ToWireAssistantMessage(e.Message),
			Results: hostwire.ToWireToolResultsLimit(e.Results, limit),
		})
	case agenthost.ToolStart:
		wire.Type = hostapi.EventTypeToolStart
		wire.RunID = e.RunID
		wire.Data = mustMarshal(hostapi.WireToolStartData{
			ID:      e.ID,
			Name:    e.Name,
			Input:   toolInputJSON(e.Input),
			RawArgs: e.RawArgs,
		})
	case agenthost.ToolEnd:
		wire.Type = hostapi.EventTypeToolEnd
		wire.RunID = e.RunID
		details, omitted := hostwire.ToWireDetails(e.Details, limit)
		wire.Data = mustMarshal(hostapi.WireToolEndData{
			ID:             e.ID,
			OK:             e.OK,
			Result:         e.Result,
			Details:        details,
			DetailsOmitted: omitted,
		})
	case agenthost.SubAgentProgress:
		wire.Type = hostapi.EventTypeSubAgentProgress
		wire.RunID = e.RunID
		blocks := make([]hostapi.WireSubAgentBlock, 0, len(e.Blocks))
		for _, b := range e.Blocks {
			blocks = append(blocks, hostapi.WireSubAgentBlock{
				Seq:        b.Seq,
				Kind:       b.Kind,
				ToolCallID: b.ToolCallID,
				ToolName:   b.ToolName,
				Detail:     b.Detail,
				Result:     b.Result,
				Failed:     b.Failed,
				Tokens:     b.Tokens,
				Done:       b.Done,
			})
		}
		wire.Data = mustMarshal(hostapi.WireSubAgentProgressData{
			ID:        e.ID,
			Desc:      e.Desc,
			Activity:  e.Activity,
			Tokens:    e.Tokens,
			Blocks:    blocks,
			StartedAt: formatTime(e.StartedAt),
		})
	case agenthost.SubAgentEnd:
		wire.Type = hostapi.EventTypeSubAgentEnd
		wire.RunID = e.RunID
		wire.Data = mustMarshal(hostapi.WireSubAgentEndData{ID: e.ID})
	case agenthost.CompactionStart:
		wire.Type = hostapi.EventTypeCompactionStart
		wire.RunID = e.RunID
		wire.Data = mustMarshal(hostapi.WireCompactionStartData{
			Attempt:      e.Attempt,
			Reason:       e.Reason,
			TokensBefore: e.TokensBefore,
		})
	case agenthost.CompactionProgress:
		wire.Type = hostapi.EventTypeCompactionProgress
		wire.RunID = e.RunID
		wire.Data = mustMarshal(hostapi.WireCompactionProgressData{
			Attempt:  e.Attempt,
			Thinking: e.Thinking,
			Text:     e.Text,
			Content:  hostwire.ToWireContentList(e.Content),
		})
	case agenthost.Compaction:
		wire.Type = hostapi.EventTypeCompaction
		wire.RunID = e.RunID
		wire.Data = mustMarshal(ToWireCompactionEvent(e))
	case agenthost.Telemetry:
		wire.Type = hostapi.EventTypeTelemetry
		wire.RunID = e.RunID
		wire.Data = mustMarshal(ToWireTelemetryEvent(e))
	case agenthost.Done:
		wire.Type = hostapi.EventTypeDone
		wire.RunID = e.RunID
		wire.Data = mustMarshal(hostapi.WireDoneData{
			Error:       ToWireRunError(e.Err, in.Cancelled),
			SaveWarning: ToWireSaveWarning(e.SaveWarning),
		})
	case agenthost.Notice:
		wire.Type = hostapi.EventTypeNotice
		wire.Data = mustMarshal(hostapi.WireNoticeData{Rev: e.Rev, Text: e.Text})
	case agenthost.QueueUpdate:
		wire.Type = hostapi.EventTypeQueueUpdate
		items := make([]hostapi.WireQueuedPrompt, 0, len(e.Items))
		for _, it := range e.Items {
			items = append(items, ToWireQueuedPrompt(it))
		}
		wire.Data = mustMarshal(hostapi.WireQueueUpdateData{Rev: e.Rev, Items: items})
	case agenthost.ReloadNotice:
		wire.Type = hostapi.EventTypeReloadNotice
		wire.Data = mustMarshal(hostapi.WireReloadNoticeData{Rev: e.Rev, Text: e.Text})
	default:
		// ViewChanged is host-internal (§3.3 item 5): the hub consumes it and
		// keeps its immutable history shadow; it never becomes a wire frame.
		return hostapi.WireEvent{}, false
	}
	return wire, true
}

// toolInputJSON encodes a decoded arguments object as JSON. A nil or
// unencodable object becomes {} rather than null, so `input` is always an
// object on the wire.
func toolInputJSON(in map[string]any) json.RawMessage {
	if len(in) == 0 {
		return json.RawMessage("{}")
	}
	raw, err := json.Marshal(in)
	if err != nil || !json.Valid(raw) {
		return json.RawMessage("{}")
	}
	return raw
}

// formatTime renders a timestamp as RFC3339Nano UTC, or "" when it is zero so
// the field stays omitted (§4.9.2).
func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// mustMarshal encodes an event data DTO. The DTOs are value structs built from
// already-safe fields, so the only way marshaling can fail is an unencodable
// json.RawMessage; the fallback keeps the frame well-formed instead of dropping
// the event.
func mustMarshal(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil || !json.Valid(raw) {
		return json.RawMessage("{}")
	}
	return raw
}

// ToWireCompactionEvent projects an agenthost Compaction frame onto the
// independent wire DTO (§4.4). agentcore.CompactionEvent is never reused as a
// wire type.
func ToWireCompactionEvent(ev agenthost.Compaction) hostapi.WireCompactionEvent {
	e := ev.Ev
	return hostapi.WireCompactionEvent{
		Reason:          e.Reason,
		TokensBefore:    e.TokensBefore,
		TokensAfter:     e.TokensAfter,
		SummarizedCount: e.SummarizedCount,
		KeptCount:       e.KeptCount,
		ErrorMessage:    e.ErrorMessage,
		Summary:         e.Summary,
		Attempt:         e.Attempt,
		Retrying:        e.Retrying,
	}
}

// ToWireCompactEventField projects the optional event a CompactResult carries.
func ToWireCompactEventField(res agenthost.CompactResult) *hostapi.WireCompactionEvent {
	if res.Event == nil {
		return nil
	}
	e := *res.Event
	out := hostapi.WireCompactionEvent{
		Reason:          e.Reason,
		TokensBefore:    e.TokensBefore,
		TokensAfter:     e.TokensAfter,
		SummarizedCount: e.SummarizedCount,
		KeptCount:       e.KeptCount,
		ErrorMessage:    e.ErrorMessage,
		Summary:         e.Summary,
		Attempt:         e.Attempt,
		Retrying:        e.Retrying,
	}
	return &out
}

// ToWireTelemetryEvent projects the end-of-run telemetry onto its independent
// wire DTO (§4.4). toolDurationsMs is always a non-nil map.
func ToWireTelemetryEvent(ev agenthost.Telemetry) hostapi.WireTelemetryEvent {
	e := ev.Ev
	out := hostapi.WireTelemetryEvent{
		Turns:              e.Turns,
		ToolDurationsMs:    make(map[string]hostapi.WireToolTiming, len(e.ToolDurationsMs)),
		TruncationCount:    e.TruncationCount,
		CompactionCount:    e.CompactionCount,
		ContextUtilization: e.ContextUtilization,
		ContextTokens:      e.ContextTokens,
		ContextWindow:      e.ContextWindow,
	}
	for name, t := range e.ToolDurationsMs {
		out.ToolDurationsMs[name] = hostapi.WireToolTiming{Count: t.Count, TotalMs: t.TotalMs}
	}
	return out
}

// ToWireRunError maps a run's terminal error onto the done frame's error
// (§4.5, §4.4): a cancelled run is ERR_CANCELLED (1015), any other failure is
// ERR_RUN_FAILED (1019). A nil error with cancelled=false means the run
// succeeded.
func ToWireRunError(err error, cancelled bool) *hostapi.WireError {
	if cancelled {
		return hostapi.NewError(hostapi.ErrCodeCancelled, "run cancelled")
	}
	if err == nil {
		return nil
	}
	var we *hostapi.WireError
	if errors.As(err, &we) && we.Code != 0 {
		cp := *we
		return &cp
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return hostapi.NewError(hostapi.ErrCodeCancelled, "run cancelled")
	}
	return hostapi.NewError(hostapi.ErrCodeRunFailed, sanitizeMessage(err.Error()))
}

// ToWireSaveWarning maps an end-of-run persistence failure onto the done
// frame's saveWarning: ERR_PERSIST_FAILED (1020) (§4.5). A nil error means the
// run saved cleanly.
func ToWireSaveWarning(err error) *hostapi.WireError {
	if err == nil {
		return nil
	}
	var we *hostapi.WireError
	if errors.As(err, &we) && we.Code != 0 {
		cp := *we
		return &cp
	}
	return hostapi.NewError(hostapi.ErrCodePersistFailed, sanitizeMessage("session save failed: "+err.Error()))
}

// sanitizeMessage trims a user-facing failure message to one bounded line. It
// never adds detail: the raw text is only shortened, so no new information can
// leak through it (§4.9.14).
func sanitizeMessage(s string) string {
	runes := []rune(s)
	for i, r := range runes {
		if r == '\n' || r == '\r' {
			runes[i] = ' '
		}
	}
	if len(runes) > maxErrorMessageRunes {
		runes = append(runes[:maxErrorMessageRunes], '…')
	}
	return string(runes)
}

// ---------- Decoding ----------

// FromWireEvent rebuilds an agenthost frame from a wire event. The second
// result is false for a type with no agenthost counterpart: the wire-only
// `session.closed` frame and the unsequenced control notifications
// (state.changed, resync.required, stream.ready, tool.view, tool.closed,
// server.shutdown). A client adapter handles those itself, and an unknown type
// is ignored for forward compatibility (§4.4 rule 6).
//
// A known type whose data payload does not decode returns an error instead of a
// half-filled frame.
func FromWireEvent(w hostapi.WireEvent) (agenthost.Event, bool, error) {
	switch w.Type {
	case hostapi.EventTypeRunStarted:
		var d hostapi.WireRunStartedData
		if err := decodeData(w, &d); err != nil {
			return nil, false, err
		}
		content, err := hostwire.ToAgentContentList(d.Content)
		if err != nil {
			return nil, false, err
		}
		runID := d.RunID
		if runID == "" {
			runID = w.RunID
		}
		return agenthost.RunStarted{RunID: runID, Prompt: d.Prompt, Content: content}, true, nil

	case hostapi.EventTypeTextDelta:
		var d hostapi.WireTextDeltaData
		if err := decodeData(w, &d); err != nil {
			return nil, false, err
		}
		return agenthost.TextDelta{RunID: w.RunID, Delta: d.Delta}, true, nil

	case hostapi.EventTypeThinkingDelta:
		var d hostapi.WireThinkingDeltaData
		if err := decodeData(w, &d); err != nil {
			return nil, false, err
		}
		return agenthost.ThinkingDelta{RunID: w.RunID, Text: d.Text}, true, nil

	case hostapi.EventTypeTurnEnd:
		var d hostapi.WireTurnEndData
		if err := decodeData(w, &d); err != nil {
			return nil, false, err
		}
		out := agenthost.TurnEnd{RunID: w.RunID}
		wireMsgs := []hostapi.WireMessage{wireMessageFromAssistant(d.Message)}
		for _, r := range d.Results {
			wireMsgs = append(wireMsgs, wireMessageFromToolResult(r))
		}
		msgs, err := hostwire.ToAgentMessages(wireMsgs)
		if err != nil {
			return nil, false, err
		}
		if len(msgs) > 0 {
			setFromAny(&out.Message, any(msgs[0]))
		}
		if len(msgs) > 1 {
			rest := make([]any, 0, len(msgs)-1)
			for _, m := range msgs[1:] {
				rest = append(rest, any(m))
			}
			setSliceFromAny(&out.Results, rest)
		}
		return out, true, nil

	case hostapi.EventTypeToolStart:
		var d hostapi.WireToolStartData
		if err := decodeData(w, &d); err != nil {
			return nil, false, err
		}
		var input map[string]any
		if len(d.Input) > 0 {
			_ = json.Unmarshal(d.Input, &input)
		}
		return agenthost.ToolStart{RunID: w.RunID, ID: d.ID, Name: d.Name, Input: input, RawArgs: d.RawArgs}, true, nil

	case hostapi.EventTypeToolEnd:
		var d hostapi.WireToolEndData
		if err := decodeData(w, &d); err != nil {
			return nil, false, err
		}
		var details any
		if len(d.Details) > 0 && !d.DetailsOmitted {
			_ = json.Unmarshal(d.Details, &details)
		}
		return agenthost.ToolEnd{RunID: w.RunID, ID: d.ID, OK: d.OK, Result: d.Result, Details: details}, true, nil

	case hostapi.EventTypeSubAgentProgress:
		var d hostapi.WireSubAgentProgressData
		if err := decodeData(w, &d); err != nil {
			return nil, false, err
		}
		out := agenthost.SubAgentProgress{
			RunID:    w.RunID,
			ID:       d.ID,
			Desc:     d.Desc,
			Activity: d.Activity,
			Tokens:   d.Tokens,
		}
		decodeSubAgentBlocks(&out.Blocks, d.Blocks)
		if d.StartedAt != "" {
			if ts, err := time.Parse(time.RFC3339Nano, d.StartedAt); err == nil {
				out.StartedAt = ts
			}
		}
		return out, true, nil

	case hostapi.EventTypeSubAgentEnd:
		var d hostapi.WireSubAgentEndData
		if err := decodeData(w, &d); err != nil {
			return nil, false, err
		}
		return agenthost.SubAgentEnd{RunID: w.RunID, ID: d.ID}, true, nil

	case hostapi.EventTypeCompactionStart:
		var d hostapi.WireCompactionStartData
		if err := decodeData(w, &d); err != nil {
			return nil, false, err
		}
		return agenthost.CompactionStart{
			RunID:        w.RunID,
			Attempt:      d.Attempt,
			Reason:       d.Reason,
			TokensBefore: d.TokensBefore,
		}, true, nil

	case hostapi.EventTypeCompactionProgress:
		var d hostapi.WireCompactionProgressData
		if err := decodeData(w, &d); err != nil {
			return nil, false, err
		}
		content, err := hostwire.ToAgentContentList(d.Content)
		if err != nil {
			return nil, false, err
		}
		return agenthost.CompactionProgress{
			RunID:    w.RunID,
			Attempt:  d.Attempt,
			Thinking: d.Thinking,
			Text:     d.Text,
			Content:  content,
		}, true, nil

	case hostapi.EventTypeCompaction:
		var d hostapi.WireCompactionEvent
		if err := decodeData(w, &d); err != nil {
			return nil, false, err
		}
		out := agenthost.Compaction{RunID: w.RunID}
		decodeJSONInto(&out.Ev, d)
		return out, true, nil

	case hostapi.EventTypeTelemetry:
		var d hostapi.WireTelemetryEvent
		if err := decodeData(w, &d); err != nil {
			return nil, false, err
		}
		out := agenthost.Telemetry{RunID: w.RunID}
		decodeJSONInto(&out.Ev, d)
		return out, true, nil

	case hostapi.EventTypeDone:
		var d hostapi.WireDoneData
		if err := decodeData(w, &d); err != nil {
			return nil, false, err
		}
		out := agenthost.Done{RunID: w.RunID}
		if d.Error != nil {
			out.Err = d.Error
		}
		if d.SaveWarning != nil {
			out.SaveWarning = d.SaveWarning
		}
		return out, true, nil

	case hostapi.EventTypeNotice:
		var d hostapi.WireNoticeData
		if err := decodeData(w, &d); err != nil {
			return nil, false, err
		}
		return agenthost.Notice{Rev: d.Rev, Text: d.Text}, true, nil

	case hostapi.EventTypeQueueUpdate:
		var d hostapi.WireQueueUpdateData
		if err := decodeData(w, &d); err != nil {
			return nil, false, err
		}
		items := make([]agenthost.QueuedPrompt, 0, len(d.Items))
		for _, it := range d.Items {
			content, err := hostwire.ToAgentContentList(it.Content)
			if err != nil {
				return nil, false, err
			}
			items = append(items, agenthost.QueuedPrompt{
				ID:      it.ID,
				Text:    it.Text,
				Content: content,
				Display: it.Display,
			})
		}
		return agenthost.QueueUpdate{Rev: d.Rev, Items: items}, true, nil

	case hostapi.EventTypeReloadNotice:
		var d hostapi.WireReloadNoticeData
		if err := decodeData(w, &d); err != nil {
			return nil, false, err
		}
		return agenthost.ReloadNotice{Rev: d.Rev, Text: d.Text}, true, nil

	default:
		return nil, false, nil
	}
}

// decodeData unmarshals a wire event's data payload into its DTO.
func decodeData(w hostapi.WireEvent, dst any) error {
	if len(w.Data) == 0 {
		return &hostapi.WireError{
			Code:    hostapi.CodeInvalidParams,
			Message: "event " + w.Type + " carries no data payload",
		}
	}
	if err := json.Unmarshal(w.Data, dst); err != nil {
		return &hostapi.WireError{
			Code:    hostapi.CodeInvalidParams,
			Message: "event " + w.Type + " has a malformed data payload: " + err.Error(),
		}
	}
	return nil
}

// wireMessageFromAssistant folds an assistant message into the WireMessage
// shape hostwire.ToAgentMessages consumes.
func wireMessageFromAssistant(m hostapi.WireAssistantMessage) hostapi.WireMessage {
	role := m.Role
	if role == "" {
		role = "assistant"
	}
	return hostapi.WireMessage{
		Role:          role,
		Content:       m.Content,
		Timestamp:     m.Timestamp,
		API:           m.API,
		Provider:      m.Provider,
		Model:         m.Model,
		Usage:         m.Usage,
		StopReason:    m.StopReason,
		ErrorMessage:  m.ErrorMessage,
		ResponseModel: m.ResponseModel,
		ResponseID:    m.ResponseID,
	}
}

// wireMessageFromToolResult folds a turn.end tool result into the WireMessage
// shape hostwire.ToAgentMessages consumes.
func wireMessageFromToolResult(r hostapi.WireToolResult) hostapi.WireMessage {
	role := r.Role
	if role == "" {
		role = "toolResult"
	}
	return hostapi.WireMessage{
		Role:           role,
		Content:        r.Content,
		Timestamp:      r.Timestamp,
		ToolCallID:     r.ToolCallID,
		ToolName:       r.ToolName,
		IsError:        r.IsError,
		Details:        r.Details,
		DetailsOmitted: r.DetailsOmitted,
		ContentOmitted: r.ContentOmitted,
	}
}
