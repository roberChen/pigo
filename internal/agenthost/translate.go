package agenthost

// This file documents the translation table from the loop's event stream to the
// host's event face (spec-tui-host-split §4.1 / §9). It intentionally defines
// no function: the implementation lands with the migration, and fixing a
// signature here would freeze a public API the spec never asked for.
//
// The translation runs once per run, inside the host, and a front-end asserts on
// agenthost.Event directly. What moved here is the switch that used to live in
// the TUI bridge, plus the two helpers it leaned on:
//
//	argsToMap(args any) map[string]any   — decoded tool arguments, tolerating a
//	                                       map, json.RawMessage, []byte or a
//	                                       JSON string; anything else is nil.
//	rawToolArgs(args any, input map[string]any) string
//	                                     — the argument text a tool card shows
//	                                     verbatim: pretty-printed or raw, with an
//	                                     empty object dropped, truncated on a
//	                                     rune boundary.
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
//	CompactionStartEvent                -> CompactionStart{Attempt}
//	CompactionEvent                     -> Compaction{Ev}
//	TelemetryEvent                      -> Telemetry{Ev}
//	AgentStartEvent / AgentEndEvent /
//	TurnStartEvent                      -> no frame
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
// Two rules the implementation must keep: an observer (the plugin event
// notifier and the session-end / pre-compact hook chain) sees each
// agentcore.AgentEvent *before* it is translated, so observing never depends on
// which frame it became; and no frame is emitted for a tool interaction, because
// attaching to a tool call is a local front-end decision.
