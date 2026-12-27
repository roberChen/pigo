package agenthost

import (
	"encoding/json"
	"strings"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/provider"
)

// This file implements the translation table from the loop's event stream to the
// host's event face (spec-tui-host-split §4.1 / §9).
//
// The translation runs once per run, inside the host; a front-end asserts on
// agenthost.Event directly instead of translating agentcore.AgentEvent. The
// switch that used to live in the TUI bridge lives here now, together with the
// two helpers it leaned on: argsToMap and rawToolArgs.
//
// The mapping is:
//
//	OnText(delta)                       -> TextDelta{Delta}
//	OnTurnEnd(msg, results)             -> TurnEnd{Message, Results}
//	MessageUpdateEvent                  -> ThinkingDelta{Text} when the partial
//	                                       assistant message carries a thinking
//	                                       block (text already streams through
//	                                       OnText; tool-call deltas are not
//	                                       frames and are shown by the tool card)
//	MessageStartEvent / MessageEndEvent -> no frame
//	ToolExecutionStartEvent             -> ToolStart{ID, Name, Input, RawArgs}
//	ToolExecutionUpdateEvent            -> no frame: live tool output travels on
//	                                       the attachment channel (§4.9), not on
//	                                       Events(), and the TUI that consumed
//	                                       it today discarded it anyway
//	ToolExecutionEndEvent               -> ToolEnd{ID, OK: !IsError, Result,
//	                                       Details, DetailsShared} where Details
//	                                       is deep-copied and DetailsShared
//	                                       reports an unrecognised type (§6)
//	SubAgentProgressEvent               -> SubAgentProgress
//	SubAgentEndEvent                    -> SubAgentEnd
//	CompactionStartEvent                -> CompactionStart{Attempt, Reason, TokensBefore}
//	CompactionProgressEvent             -> CompactionProgress{Attempt, Thinking,
//	                                       Text, Content} (content deep-copied)
//	CompactionEvent                     -> Compaction{Ev}
//	TelemetryEvent                      -> Telemetry{Ev}
//	AgentStartEvent / AgentEndEvent /
//	TurnStartEvent / TurnEndEvent       -> no frame (TurnEnd comes from OnTurnEnd,
//	                                       which fires once per completed turn)
//
// Frames the host adds itself, which have no agentcore source:
//
//	RunStarted   the pump's first action, before the user-prompt-submit hook
//	Done         the run's last run-scoped frame, carrying the run error and a
//	             separate SaveWarning (a failed session save is not a run error)
//	Notice       session-scoped, published through publishLocked
//	QueueUpdate  session-scoped, published whenever the queue changes
//	ReloadNotice session-scoped, published when a reload succeeds or fails
//
// Two rules the implementation keeps: an observer (the plugin event notifier and
// the session-end / pre-compact hook chain) sees each agentcore.AgentEvent
// *before* it is translated, so observing never depends on which frame it became;
// and no frame is emitted for a tool interaction, because attaching to a tool
// call is a local front-end decision.

// rawArgsLimit bounds the raw argument text a ToolStart carries. It mirrors the
// tool card's own limit, so the host never ships a payload a card would clip
// again.
const rawArgsLimit = 400

// translator turns one run's agentcore events into host frames. It carries the
// run's id (every run-scoped frame must name the run it belongs to) and the emit
// function it delivers through.
type translator struct {
	runID string
	emit  func(Event)
	// onCompacted, when set, is told about a successful compaction. Production
	// marks the session's compacted flag on the loop goroutine via
	// RunConfig.OnHistoryCommit, not in this translation path; the callback is
	// retained for translation-level observers and tests.
	onCompacted func()
	// onTelemetry, when set, folds one run's telemetry into the session's
	// accumulator. It is called here, in the translation path, because that is
	// the one place every telemetry event passes; the host's implementation
	// takes stateMu, as the holder has no lock of its own.
	onTelemetry func(agentcore.TelemetryEvent)
	// onCompactionStart, when set, is told about the loop's own compaction
	// attempt so the host can enter phaseAutoCompact and publish the gate before
	// the frame goes out. The attempt number is the loop's: the host records it
	// as given and never counts it again.
	onCompactionStart func(attempt int)
	// onCompaction, when set, is told about every compaction outcome so the host
	// can settle the gate: a retry keeps it active with the new attempt and the
	// error, the final event (success or last failure) clears it and returns the
	// run to an ordinary turn.
	onCompaction func(agentcore.CompactionEvent)
}

// OnText delivers one text increment. DrainStream computes the delta from its
// printed cursor and hands it over here, which is why the host never derives
// text from MessageUpdateEvent (that event only carries the cumulative message).
func (t *translator) OnText(delta string) {
	if delta == "" {
		return
	}
	t.emit(TextDelta{RunID: t.runID, Delta: delta})
}

// OnTurnEnd closes one assistant turn: the message it produced plus the tool
// results collected for it. Both are copied, so a front-end that keeps the frame
// cannot be dragged along by the loop's next append.
func (t *translator) OnTurnEnd(msg agentcore.AssistantMessage, results []agentcore.ToolResultMessage) {
	cloned := msg
	if out, ok := cloneMessage(msg).(agentcore.AssistantMessage); ok {
		cloned = out
	}
	var clonedResults []agentcore.ToolResultMessage
	if results != nil {
		clonedResults = make([]agentcore.ToolResultMessage, len(results))
		for i, r := range results {
			if out, ok := cloneMessage(r).(agentcore.ToolResultMessage); ok {
				clonedResults[i] = out
				continue
			}
			clonedResults[i] = r
		}
	}
	t.emit(TurnEnd{RunID: t.runID, Message: cloned, Results: clonedResults})
}

// OnEvent translates one observed agent event. Callers must run the observer
// chain first: an observer sees the raw event, never its translation.
func (t *translator) OnEvent(ev agentcore.AgentEvent) {
	switch e := ev.(type) {
	case agentcore.MessageUpdateEvent:
		// Only reasoning updates become a frame: answer text already streams
		// through OnText, and tool-call deltas are shown by the tool card.
		if _, ok := e.AssistantMessageEvent.(provider.StreamThinkingEvent); ok {
			if partial, ok := e.Message.(agentcore.AssistantMessage); ok {
				if text := agentcore.ThinkingText(partial.Content); text != "" {
					t.emit(ThinkingDelta{RunID: t.runID, Text: text})
				}
			}
		}
	case agentcore.ToolExecutionStartEvent:
		input := argsToMap(e.Args)
		t.emit(ToolStart{
			RunID:   t.runID,
			ID:      e.ToolCallID,
			Name:    e.ToolName,
			Input:   cloneArgsMap(input),
			RawArgs: rawToolArgs(e.Args, input),
		})
	case agentcore.ToolExecutionUpdateEvent:
		// Deliberately no frame: live tool output belongs to the attachment
		// channel (§4.9). The wire type stays for the onUpdate bridge.
	case agentcore.ToolExecutionEndEvent:
		details, shared := cloneDetails(e.Result.Details)
		t.emit(ToolEnd{
			RunID:         t.runID,
			ID:            e.ToolCallID,
			OK:            !e.IsError,
			Result:        agentcore.ContentToText(e.Result.Content),
			Details:       details,
			DetailsShared: shared,
		})
	case agentcore.SubAgentProgressEvent:
		t.emit(SubAgentProgress{
			RunID:     t.runID,
			ID:        e.ToolCallID,
			Desc:      e.Description,
			Activity:  e.Activity,
			Tokens:    e.Tokens,
			Blocks:    cloneSubAgentBlocks(e.Blocks),
			StartedAt: e.StartedAt,
		})
	case agentcore.SubAgentEndEvent:
		t.emit(SubAgentEnd{RunID: t.runID, ID: e.ToolCallID})
	case agentcore.CompactionStartEvent:
		// State first, frame second: a front-end that reads Snapshot when it sees
		// the frame must already see Operation=auto-compact and the gate.
		if t.onCompactionStart != nil {
			t.onCompactionStart(e.Attempt)
		}
		t.emit(CompactionStart{RunID: t.runID, Attempt: e.Attempt, Reason: e.Reason, TokensBefore: e.TokensBefore})
	case agentcore.CompactionProgressEvent:
		// A cumulative summarization snapshot: the content list is deep-copied at
		// the boundary like every other frame payload, so the front-end owns it.
		t.emit(CompactionProgress{
			RunID:    t.runID,
			Attempt:  e.Attempt,
			Thinking: e.Thinking,
			Text:     e.Text,
			Content:  cloneContentList(e.Content),
		})
	case agentcore.CompactionEvent:
		// A successful compaction (no error, not a retry, something folded) is
		// the only thing that rewrites the context into checkpoint + tail, so it
		// is the only thing that flags the persisted cursor.
		if e.ErrorMessage == "" && !e.Retrying && e.SummarizedCount > 0 && t.onCompacted != nil {
			t.onCompacted()
		}
		if t.onCompaction != nil {
			t.onCompaction(e)
		}
		t.emit(Compaction{RunID: t.runID, Ev: e})
	case agentcore.TelemetryEvent:
		if t.onTelemetry != nil {
			t.onTelemetry(e)
		}
		t.emit(Telemetry{RunID: t.runID, Ev: cloneTelemetryEvent(e)})
	}
}

// cloneTelemetryEvent copies the event's map so a frame's ToolDurationsMs is the
// front-end's own and cannot alias the host's accumulator or the Fold holder.
func cloneTelemetryEvent(e agentcore.TelemetryEvent) agentcore.TelemetryEvent {
	if len(e.ToolDurationsMs) > 0 {
		m := make(map[string]agentcore.ToolTiming, len(e.ToolDurationsMs))
		for k, v := range e.ToolDurationsMs {
			m[k] = v
		}
		e.ToolDurationsMs = m
	}
	return e
}

// cloneSubAgentBlocks copies the block slice so a frame's Blocks are the
// front-end's own.
func cloneSubAgentBlocks(blocks []agentcore.SubAgentBlock) []agentcore.SubAgentBlock {
	if blocks == nil {
		return nil
	}
	return append([]agentcore.SubAgentBlock(nil), blocks...)
}

// DecodeToolArgs decodes one tool call's raw arguments into the pair a card
// renders: the decoded object (nil when the payload is not a JSON object) and
// the raw text to show in its place (empty when the input decoded, or when the
// payload has no textual form). It is the same pair a live ToolStart carries, so
// a replayed call and a live one render identically.
func DecodeToolArgs(args any) (input map[string]any, raw string) {
	input = argsToMap(args)
	return cloneArgsMap(input), rawToolArgs(args, input)
}

// argsToMap coerces a tool call's untyped Args into a map[string]any. The event
// layer carries Args as an untyped any: the tool executor emits it as a
// json.RawMessage (the raw decoded JSON arguments), but a caller may also hand
// an already-decoded map. Both are supported here so the tool card can show the
// call's arguments; anything that is not a JSON object yields nil.
func argsToMap(args any) map[string]any {
	switch v := args.(type) {
	case map[string]any:
		return v
	case json.RawMessage:
		return unmarshalArgsMap(v)
	case []byte:
		return unmarshalArgsMap(v)
	case string:
		return unmarshalArgsMap([]byte(v))
	}
	return nil
}

// unmarshalArgsMap parses JSON object bytes into a map, returning nil for empty
// input or anything that is not a JSON object.
func unmarshalArgsMap(b []byte) map[string]any {
	if len(b) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil
	}
	return m
}

// rawToolArgs returns the raw argument text to display when input did not decode
// (input == nil), clipped to rawArgsLimit. Payloads with no textual form, and the
// empty object a call may legitimately carry, yield "".
func rawToolArgs(args any, input map[string]any) string {
	if input != nil {
		return ""
	}
	var s string
	switch v := args.(type) {
	case json.RawMessage:
		s = string(v)
	case []byte:
		s = string(v)
	case string:
		s = v
	default:
		return ""
	}
	s = strings.TrimSpace(s)
	if s == "" || s == "{}" || s == "null" {
		return ""
	}
	if runes := []rune(s); len(runes) > rawArgsLimit {
		s = string(runes[:rawArgsLimit]) + "…"
	}
	return s
}
