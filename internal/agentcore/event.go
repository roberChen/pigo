package agentcore

import "time"

// AgentEvent is the sealed interface implemented by every event the loop emits.
// Consumers dispatch with a type switch, consistent with Content. pigo covers
// all 10 of pi's event types (PRD FR-24).
type AgentEvent interface {
	isAgentEvent()
	// EventType returns the discriminant string, useful for logging and for
	// serialising events to the stream-json/stdio protocol (US-020).
	EventType() string
}

// Event type discriminants.
const (
	EventAgentStart          = "agent_start"
	EventAgentEnd            = "agent_end"
	EventTurnStart           = "turn_start"
	EventTurnEnd             = "turn_end"
	EventMessageStart        = "message_start"
	EventMessageUpdate       = "message_update"
	EventMessageEnd          = "message_end"
	EventToolExecutionStart  = "tool_execution_start"
	EventToolExecutionUpdate = "tool_execution_update"
	EventToolExecutionEnd    = "tool_execution_end"
	EventCompaction          = "compaction"
	EventCompactionStart     = "compaction_start"
	EventCompactionProgress  = "compaction_progress"
	EventTelemetry           = "telemetry"
	EventSubAgentProgress    = "subagent_progress"
	EventSubAgentEnd         = "subagent_end"
)

// AgentStartEvent is emitted once when a loop run begins. SessionID, when set,
// is the id of the session backing this run; it is carried in the first
// stream-json event so a caller can associate output with a session and resume
// it later (mirrors pi/Claude Code, which put a session id in the first event).
type AgentStartEvent struct {
	SessionID string
}

// AgentEndEvent is emitted once when a loop run ends, carrying the messages
// newly produced during this run (the EventStream result).
type AgentEndEvent struct {
	Messages []AgentMessage
}

// TurnStartEvent marks the start of a turn (a single assistant response cycle).
type TurnStartEvent struct{}

// TurnEndEvent marks the end of a turn, with the assistant message and any tool
// results produced during it.
type TurnEndEvent struct {
	Message     AssistantMessage
	ToolResults []ToolResultMessage
}

// MessageStartEvent is emitted when a message begins streaming.
type MessageStartEvent struct {
	Message AgentMessage
}

// MessageUpdateEvent is emitted for each streaming delta, carrying the current
// partial message and the raw provider-level event that produced it.
type MessageUpdateEvent struct {
	Message               AgentMessage
	AssistantMessageEvent any
}

// MessageEndEvent is emitted when a message finishes streaming.
type MessageEndEvent struct {
	Message AgentMessage
}

// ToolExecutionStartEvent is emitted before a tool runs.
type ToolExecutionStartEvent struct {
	ToolCallID string
	ToolName   string
	Args       any
}

// ToolExecutionUpdateEvent carries a partial result during tool execution.
// PartialResult is the tool's complete, renderable state so far, not a delta:
// consumers replace what they display with its content instead of appending.
type ToolExecutionUpdateEvent struct {
	ToolCallID    string
	ToolName      string
	PartialResult AgentToolResult
}

// ToolExecutionEndEvent is emitted when a tool finishes.
type ToolExecutionEndEvent struct {
	ToolCallID string
	ToolName   string
	Result     AgentToolResult
	IsError    bool
}

// CompactionEvent is emitted when the loop compacts the context window, either
// automatically (threshold/overflow) or on an explicit /compact request. It
// carries before/after token counts and how many messages were summarized vs.
// retained. When compaction fails it is still emitted with ErrorMessage set and
// the token/count fields describing the unchanged context, so consumers can
// surface the failure without the session aborting (US-004).
type CompactionEvent struct {
	// Reason is why compaction ran. Built-in values are "manual", "threshold",
	// "overflow", "checkpoint" and "rebuild"; a pluggable trigger adds
	// "policy: <why>" or "input budget guard" (see runtime.maybeAutoCompact).
	Reason string
	// TokensBefore is the estimated context tokens prior to compaction.
	TokensBefore int
	// TokensAfter is the estimated context tokens after compaction (equals
	// TokensBefore when compaction failed or was a no-op).
	TokensAfter int
	// SummarizedCount is the number of messages folded into the summary.
	SummarizedCount int
	// KeptCount is the number of recent messages retained verbatim.
	KeptCount int
	// ErrorMessage is non-empty when compaction failed; the original context is
	// preserved in that case.
	ErrorMessage string
	// Summary is the checkpoint text the compaction produced — the same body the
	// model sees on later turns, including the user-instruction section when the
	// checkpoint carries one. It is empty when compaction failed or was a no-op.
	// Front-ends show it so an operator can read what replaced their history
	// instead of only the before/after token counts.
	Summary string
	// Attempt is the 1-based number of the attempt this event reports. Compaction
	// is not allowed to give up on its first failure: the context has already been
	// declared over budget, so leaving it as it is would just cross the threshold
	// again on the next turn. Every failed attempt is therefore reported and then
	// retried, and this counter is how a front-end says "attempt 3" instead of
	// repeating one identical line. Zero means the producer did not count (older
	// producers, replayed events) and should be read as the first attempt.
	Attempt int
	// Retrying says the compaction state is not released: the failure is a
	// provider-held suspension that requires an explicit operator retry. In the
	// compaction over-limit recovery path no automatic retry occurs; true is
	// emitted only for a provider exception, while success/cancel/structural
	// failure/no-op carry false. A front-end keeps its waiting-for-retry state
	// on true and only ends compaction state on false.
	Retrying bool
	// ProviderError is an internal marker (never wire-mapped) distinguishing a
	// provider/transport exception from an ordinary final failure. It is set
	// together with Retrying=true for provider-held compaction mode.
	ProviderError bool
}

// CompactionStartEvent is emitted immediately before the loop runs compaction,
// so a front-end can show an in-progress "Compacting conversation…" indicator
// while the summarization request is in flight. The matching CompactionEvent is
// emitted when it completes (or fails). Reason mirrors CompactionEvent.Reason.
type CompactionStartEvent struct {
	// Reason is why compaction is running: the same label CompactionEvent.Reason
	// carries ("manual", "threshold", "policy: <why>", "input budget guard", ...).
	Reason string
	// TokensBefore is the estimated context tokens that triggered compaction.
	TokensBefore int
	// Attempt is the 1-based attempt number, matching CompactionEvent.Attempt.
	// An automatic compaction re-emits this event for each retry, so a front-end
	// can show that it is still on the same compaction rather than restarting one.
	Attempt int
}

// CompactionProgressEvent carries a cumulative snapshot of the summarization
// stream a compaction (automatic or manual) is producing, so a front-end can
// render the summary's thinking and content blocks live instead of waiting for
// the CompactionEvent. It is emitted only from provider partial events, never
// from a terminal done event.
//
// Every field is cumulative: Thinking and Text are the whole reasoning/answer
// text produced so far, and Content is the ordered provider block snapshot
// (deep-copied before the event is emitted).
type CompactionProgressEvent struct {
	// Attempt is the 1-based compaction attempt this snapshot belongs to,
	// matching CompactionStartEvent.Attempt and CompactionEvent.Attempt. Zero
	// means the producer did not count and should be read as the first attempt.
	Attempt int
	// Thinking is the concatenated reasoning text so far.
	Thinking string
	// Text is the concatenated answer text so far.
	Text string
	// Content is the ordered provider content blocks the snapshot was derived
	// from, deep-copied so a consumer cannot alias the provider's partial.
	Content ContentList
}

// SubAgentProgressEvent carries structured progress from a running sub-agent
// (dispatched by the task tool). Child message deltas refresh Tokens and Blocks;
// Activity retains the last meaningful phase between tool/turn boundaries.
// Elapsed time is intentionally omitted: consumers compute it from first sight.
type SubAgentProgressEvent struct {
	// ToolCallID is the parent task call's tool-call id, used as the key for
	// the status line.
	ToolCallID string
	// Description is the task call's description, for display (may be empty).
	Description string
	// Activity is the current activity: tool name / phase, e.g. "Editing",
	// "Running bash", "Thinking".
	Activity string
	// Tokens is the child session's current context size, using the same
	// provider-usage-plus-estimate accounting as the parent context meter.
	Tokens int
	// Blocks is a bounded snapshot of the child message/content chain: one block
	// per user/thinking/text/tool-call/compaction, each with a single-line Detail
	// preview and, for a tool call, its Result (see SubAgentBlock). Full message
	// bodies, reasoning and tool output stay in the child; only the bounded
	// previews cross this boundary.
	Blocks []SubAgentBlock
	// StartedAt is when the child run began (zero when unknown), so a UI that
	// first sees it late still reports the true elapsed time.
	StartedAt time.Time
}

// SubAgentBlock describes one user/assistant/tool content block for the live
// sub-agent inspector. Seq identifies a block across streaming updates.
//
// A tool call and its result share one block: the call opens it (ToolName,
// Detail), the result fills Result/Failed and marks it Done, so a renderer never
// shows a call and its output as two unrelated lines.
type SubAgentBlock struct {
	Seq        int
	Kind       string
	ToolCallID string
	ToolName   string
	// Detail is a bounded, single-line human summary of the block: the opening
	// text of a text/thinking block, the subject a tool call acts on
	// ("internal/parse.go", "go test ./..."). It is a preview, never the full
	// body — the child's complete message stays in the child.
	Detail string
	// Result is a bounded, single-line summary of a tool call's outcome, filled
	// when the result lands on the call's own block.
	Result string
	// Failed marks a tool call whose result was an error.
	Failed bool
	Tokens int
	Done   bool
}

// SubAgentDetailMaxRunes bounds SubAgentBlock.Detail and .Result. The block rides
// SubAgentProgressEvent onto the parent stream, headless stderr and the host
// protocol, so the preview has to stay small enough that a long file path or a
// pasted bash command cannot bloat a wire event.
const SubAgentDetailMaxRunes = 160

const (
	SubAgentBlockUser       = "user"
	SubAgentBlockText       = "text"
	SubAgentBlockThinking   = "thinking"
	SubAgentBlockToolCall   = "tool_call"
	SubAgentBlockToolResult = "tool_result"
	SubAgentBlockImage      = "image"
	SubAgentBlockCompaction = "compaction"
)

// SubAgentEndEvent signals that a sub-agent settled (completed, failed, timed
// out or was cancelled). It is the terminal counterpart of
// SubAgentProgressEvent and exists because a background child outlives the tool
// call that launched it: its progress events are keyed by the background job id,
// while that call's tool_execution_end carries the tool-call id. Without a
// terminal event keyed by the same id as the progress stream, a status consumer
// has no way to retire the row for a background child.
type SubAgentEndEvent struct {
	// ToolCallID is the id the finished sub-agent's progress events were keyed
	// by: the parent task call's tool-call id for a synchronous child, or the
	// background job id for a background child.
	ToolCallID string
}

// ToolTiming records how long one tool invocation took, keyed by tool name in
// TelemetryEvent.ToolDurationsMs. It aggregates repeated calls of the same tool
// so a summary stays compact regardless of turn count.
type ToolTiming struct {
	// Count is how many times the tool was invoked over the run.
	Count int
	// TotalMs is the summed wall-clock duration of every invocation, in
	// milliseconds.
	TotalMs int64
}

// TelemetryEvent is a lightweight, additive observability summary emitted once
// at run end (just before agent_end) so scripts consuming the stream-json
// output can read structured metrics without a new dependency (no
// Prometheus/OTLP). It is purely observational: consumers that ignore it behave
// exactly as before. Metrics covered (observability — structured telemetry collection):
//   - per-tool wall-clock durations (ToolDurationsMs, aggregated by tool name),
//   - how many turns ran (Turns),
//   - how many assistant responses were truncated by the output cap
//     (TruncationCount),
//   - how many times the context was compacted (CompactionCount),
//   - the latest context-utilization ratio (ContextUtilization = used tokens /
//     ContextWindow) and the raw numbers behind it.
type TelemetryEvent struct {
	// Turns is the number of turns (turn_start events) the run executed.
	Turns int
	// ToolDurationsMs maps a tool name to its aggregated timing over the run.
	ToolDurationsMs map[string]ToolTiming
	// TruncationCount is how many assistant responses stopped with reason
	// "length" (truncated by the output token cap), each triggering a resend.
	TruncationCount int
	// CompactionCount is how many successful context compactions occurred.
	CompactionCount int
	// ContextUtilization is the latest used/window ratio in [0,1], or 0 when the
	// context window is unknown. Computed as ContextTokens / ContextWindow.
	ContextUtilization float64
	// ContextTokens is the most recently observed estimated context-token usage.
	ContextTokens int
	// ContextWindow is the model's total context-token budget (0 when unknown).
	ContextWindow int
}

func (AgentStartEvent) isAgentEvent()          {}
func (AgentEndEvent) isAgentEvent()            {}
func (TurnStartEvent) isAgentEvent()           {}
func (TurnEndEvent) isAgentEvent()             {}
func (MessageStartEvent) isAgentEvent()        {}
func (MessageUpdateEvent) isAgentEvent()       {}
func (MessageEndEvent) isAgentEvent()          {}
func (ToolExecutionStartEvent) isAgentEvent()  {}
func (ToolExecutionUpdateEvent) isAgentEvent() {}
func (ToolExecutionEndEvent) isAgentEvent()    {}
func (CompactionEvent) isAgentEvent()          {}
func (CompactionStartEvent) isAgentEvent()     {}
func (CompactionProgressEvent) isAgentEvent()  {}
func (TelemetryEvent) isAgentEvent()           {}
func (SubAgentProgressEvent) isAgentEvent()    {}
func (SubAgentEndEvent) isAgentEvent()         {}

func (AgentStartEvent) EventType() string          { return EventAgentStart }
func (AgentEndEvent) EventType() string            { return EventAgentEnd }
func (TurnStartEvent) EventType() string           { return EventTurnStart }
func (TurnEndEvent) EventType() string             { return EventTurnEnd }
func (MessageStartEvent) EventType() string        { return EventMessageStart }
func (MessageUpdateEvent) EventType() string       { return EventMessageUpdate }
func (MessageEndEvent) EventType() string          { return EventMessageEnd }
func (ToolExecutionStartEvent) EventType() string  { return EventToolExecutionStart }
func (ToolExecutionUpdateEvent) EventType() string { return EventToolExecutionUpdate }
func (ToolExecutionEndEvent) EventType() string    { return EventToolExecutionEnd }
func (CompactionEvent) EventType() string          { return EventCompaction }
func (CompactionStartEvent) EventType() string     { return EventCompactionStart }
func (CompactionProgressEvent) EventType() string  { return EventCompactionProgress }
func (TelemetryEvent) EventType() string           { return EventTelemetry }
func (SubAgentProgressEvent) EventType() string    { return EventSubAgentProgress }
func (SubAgentEndEvent) EventType() string         { return EventSubAgentEnd }
