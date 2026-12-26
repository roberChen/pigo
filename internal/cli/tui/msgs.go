package tui

import (
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
)

// This file defines the tea.Msg types the event bridge (bridge.go) produces from
// a run's AgentEvents (US-004, SPEC 5.1). Each raw runtime signal is converted to
// exactly one of these value types so the Bubble Tea Update loop can dispatch on
// them with a plain type switch, keeping all run-time state changes on the tea
// goroutine (node #388 wires them into Model.Update). Every type is a value (not
// a pointer) so it flows through the tea.Msg (any) channel without aliasing the
// producer goroutine's state.

// textDeltaMsg carries the newest suffix of streaming assistant text — the bytes
// produced since the previous delta for the current turn (see DrainStream's
// OnText contract).
type textDeltaMsg struct{ delta string }

// thinkingDeltaMsg carries the accumulated reasoning text of the current turn (the
// provider sends the whole partial each time, not a delta), so the transcript can
// replace the streaming thinking block instead of appending to it.
type thinkingDeltaMsg struct{ text string }

// turnEndMsg fires once per completed turn with the final assistant message and
// the tool results produced during it.
type turnEndMsg struct {
	msg     agentcore.AssistantMessage
	results []agentcore.ToolResultMessage
}

// toolStartMsg is emitted before a tool runs. input holds the decoded call
// arguments when they are a JSON object; it is nil otherwise (the raw Args are
// an untyped any at the event layer), in which case rawArgs carries the argument
// text verbatim so the card can show the malformed payload.
type toolStartMsg struct {
	id      string
	name    string
	input   map[string]any
	rawArgs string
}

// toolEndMsg is emitted when a tool finishes. ok is false when the tool reported
// an error; result is the tool's textual output; details carries the tool's
// result metadata (Details) when it reported any, e.g. edit's diff.
type toolEndMsg struct {
	id      string
	ok      bool
	result  string
	details any
}

// subagentProgressMsg carries a running sub-agent's structured progress
// (translated from agentcore.SubAgentProgressEvent). id is the parent task
// tool-call id (the row key, matching the task's toolStartMsg/toolEndMsg id);
// desc is the task description (may be empty); activity is the current phase
// ("Reading"/"Editing"/…, never empty); tokens is the child context size and
// blocks is its bounded message-chain snapshot (one-line Detail previews, with
// each tool result merged onto its call's block). Elapsed is NOT carried — the
// model computes it from the row's start time on its existing frame clock.
type subagentProgressMsg struct {
	id        string
	desc      string
	activity  string
	tokens    int
	blocks    []agentcore.SubAgentBlock
	startedAt time.Time
}

// subagentDoneMsg retires a sub-agent's status-panel row (translated from
// agentcore.SubAgentEndEvent). id is the key the settled child's progress events
// used: the parent task call's id for a synchronous child, or the background job
// id for a background child. A background row is keyed by the job id and the
// launching call's toolEndMsg carries the tool-call id, so this event is the only
// signal that retires it.
type subagentDoneMsg struct{ id string }

// subagentTranscriptMsg is the D2 response envelope. req is the immutable
// identity captured when the request was issued, allowing late responses to be
// discarded by session/target generation and request id. D1 defines the shape so
// lifecycle and Release commands already share the same request type.
type subagentTranscriptMsg struct {
	req  transcriptRequest
	snap agentcore.SubAgentTranscriptSnapshot
	err  error
}

// subagentIndexMsg carries one asynchronously counted block-row batch. The
// indexing command receives immutable string headers and returns counts only;
// applying seq/target identity to a view is Stage D2's responsibility.
//
// Stage D2b adds the per-block identity of one batch: seqs[i] carries blockRevs[i]
// (the block rev the count was computed for) and chunkRows[i] (its rendered row
// count). A block whose identity, call-site generation or rev no longer matches
// is discarded and re-dispatched by the next render (spec §8.8, K7-3).
type subagentIndexMsg struct {
	req        transcriptRequest
	targetID   string
	sessionGen uint64
	targetGen  uint64
	seq        int
	rev        uint64
	width      int
	chunkRows  []int
	totalRows  int
	done       bool
	err        error
	seqs       []int
	blockRevs  []uint64
}

// telemetryMsg carries the run's end-of-run telemetry summary.
type telemetryMsg struct{ ev agentcore.TelemetryEvent }

// compactionStartMsg signals that the loop is about to compact the context
// window. It pins the spinner to a "Compacting conversation…" label while the
// summarization request is in flight; compactionMsg clears it.
//
// attempt is the loop's 1-based attempt number. The loop retries a failed
// compaction in place, re-emitting this event each time, so a front-end that
// only saw attempt 3 would look like it restarted: the model keeps one
// indicator and reads the counter instead.
type compactionStartMsg struct{ attempt int }

// compactionProgressMsg carries one cumulative snapshot of a compaction's
// summarization stream (translated from agenthost.CompactionProgress): the
// reasoning and answer text produced so far plus the ordered provider content
// blocks. attempt is the loop's 1-based counter for an automatic compaction and
// 1 for a manual one. It feeds the transcript's dedicated live compaction area;
// the final display remains the compaction card.
type compactionProgressMsg struct {
	attempt  int
	thinking string
	text     string
	content  agentcore.ContentList
}

// compactionMsg signals that the loop compacted the context window. It carries
// the CompactionEvent as-is (like telemetryMsg) so the model can both shrink the
// context readout immediately — TokensAfter, instead of waiting for the run-end
// telemetry — and show the checkpoint the model now carries. TokensAfter is 0
// when the loop did not report a usable figure.
//
// A failed attempt whose Retrying is true is an intermediate report, not a
// result: the loop will try again on its own, so the model keeps the indicator
// up instead of filing a card for a compaction that has not happened.
type compactionMsg struct{ ev agentcore.CompactionEvent }

// runEndMsg is the final message: the run has fully drained. err is non-nil when
// the run ended in error (or was interrupted). saveWarning carries the host's
// end-of-run persist failure, which is reported beside a successful answer
// rather than as a run error.
type runEndMsg struct {
	err         error
	saveWarning error
}

// compactDoneMsg reports the outcome of one manual /compact attempt through the
// host: summary is the status line for the transcript, ev is the compaction in
// the loop's event shape (for the card, the context meter and the PreCompact
// hook), applied says whether the context was actually replaced, noop says the
// cut point left nothing to summarize, saveWarning is the host's persist failure
// (reported beside a successful attempt), and err is set when the attempt failed
// — in which case the context is unchanged and the attempt can be retried.
type compactDoneMsg struct {
	summary     string
	ev          agentcore.CompactionEvent
	applied     bool
	noop        bool
	saveWarning error
	err         error
}

// rebuildDoneMsg reports the outcome of a manual /rebuild: summary is the status
// line to show in the transcript, body is the checkpoint text the context now
// starts from (empty for a no-op or a failure), and err is set when the rebuild
// failed (the context is then left unchanged).
type rebuildDoneMsg struct {
	summary string
	body    string
	err     error
}
