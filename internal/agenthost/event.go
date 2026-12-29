package agenthost

import (
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
)

// This file defines the host's event face (spec-tui-host-split §4.1): the
// frames a front-end consumes from Host.Events().
//
// agentcore.AgentEvent cannot be used directly. Text deltas are computed by
// runtime.DrainStream's printed cursor and delivered through the independent
// OnText callback, while MessageUpdateEvent only carries the cumulative
// message; and several host-level facts (a run starting, a run finishing, a
// session-scoped notice) have no agentcore equivalent at all. So the host owns
// its own frame set and translates once, in one place.
//
// The Event interface is sealed with an unexported marker method, so no package
// outside this one can add a frame. Consumers dispatch with a type switch.

// Event is one frame on the host event channel. Every frame is a value type, so
// a consumer that receives one holds no pointer into host state.
type Event interface {
	isHostEvent()
}

// RunStarted is the first run-scoped frame of a run. RunID is allocated only in
// the critical section that registers the run, so SubmitQueued and
// SubmitAwaitingReload results carry no RunID: nothing has started yet.
// Content is the deep-copied structured user message the run was started with;
// it is what a hub derives its partial's userPrompt/content from.
type RunStarted struct {
	RunID   string
	Prompt  string
	Content agentcore.ContentList
}

// TextDelta is one increment of assistant text. It is a delta, not a cumulative
// value: text streams through the run's OnText seam rather than through the
// cumulative MessageUpdateEvent.
type TextDelta struct {
	RunID string
	Delta string
}

// ThinkingDelta carries the cumulative reasoning text so far.
type ThinkingDelta struct {
	RunID string
	Text  string
}

// TurnEnd closes one assistant turn: the message it produced plus the tool
// results collected for it.
type TurnEnd struct {
	RunID   string
	Message agentcore.AssistantMessage
	Results []agentcore.ToolResultMessage
}

// ToolStart announces one tool call. Input is the decoded arguments object when
// there is one (nil otherwise); RawArgs is the bounded, rune-truncated argument
// text a card can show verbatim.
type ToolStart struct {
	RunID   string
	ID      string
	Name    string
	Input   map[string]any
	RawArgs string
}

// ToolEnd closes one tool call.
type ToolEnd struct {
	RunID   string
	ID      string
	OK      bool
	Result  string
	Details any
	// DetailsShared is true when Details held a value of a type the host cannot
	// deep-copy (a third-party struct, an opaque handle); such a value is passed
	// through as-is. The built-in container shapes are always copied, and then
	// this is false.
	DetailsShared bool
}

// Tool interaction produces no event frames: a tool's live views and lifecycle
// travel on the separate attachment channel (ToolAttachment), because attaching
// is a purely local front-end decision the host has nothing to broadcast, and
// the closing of Views is already the end signal. There is therefore no
// ToolUpdate frame — agentcore.ToolExecutionUpdateEvent stays as the wire type
// the onUpdate bridge consumes, but it never reaches Events().

// SubAgentProgress reports one background sub-agent's live state.
type SubAgentProgress struct {
	RunID     string
	ID        string
	Desc      string
	Activity  string
	Tokens    int
	Blocks    []agentcore.SubAgentBlock
	StartedAt time.Time
}

// SubAgentEnd retires one background sub-agent from the live projection.
type SubAgentEnd struct {
	RunID string
	ID    string
}

// CompactionStart announces one compaction attempt, retries included. Attempt
// is the loop's own 1-based counter; the host must not increment it again.
// Reason and TokensBefore mirror agentcore.CompactionStartEvent so a front-end
// can explain what triggered the attempt.
type CompactionStart struct {
	RunID        string
	Attempt      int
	Reason       string
	TokensBefore int
}

// CompactionProgress carries a cumulative snapshot of a compaction's
// summarization stream so a front-end can render the summary's thinking and
// content blocks live, before the matching Compaction frame lands.
//
// Attempt is the loop's 1-based counter for an automatic attempt, or 1 for a
// manual /compact or /rebuild fallback. RunID is empty for a manual operation
// (it belongs to no run), and the frame is still routed to the transcript so a
// manual compaction streams exactly like an automatic one.
type CompactionProgress struct {
	RunID    string
	Attempt  int
	Thinking string
	Text     string
	Content  agentcore.ContentList
}

// Compaction reports a compaction result or retry.
type Compaction struct {
	RunID string
	Ev    agentcore.CompactionEvent
}

// Telemetry carries the run's end-of-run telemetry.
type Telemetry struct {
	RunID string
	Ev    agentcore.TelemetryEvent
}

// Done closes one RunID. It is the last run-scoped frame for that RunID, not the
// last frame on the channel: QueueUpdate, ReloadNotice and the next RunStarted
// may all legally follow it, so a front-end clears that run's state and keeps
// waiting.
//
// Err reports why the run ended. SaveWarning is kept separate: a failed
// end-of-run session persist is not a reason the run failed, so the front-end
// reports it as "Session save failed: …" alongside a successful run.
type Done struct {
	RunID       string
	Err         error
	SaveWarning error
}

// Notice is a session-scoped line (a hook blocked a prompt, for example). It has
// no RunID because it belongs to no run.
type Notice struct {
	Rev  uint64
	Text string
}

// QueueUpdate republishes the whole pending-input queue. There is no GateUpdate
// frame: the gate travels atomically inside Snapshot.
type QueueUpdate struct {
	Rev   uint64
	Items []QueuedPrompt
}

// ReloadNotice reports the outcome of a reload attempt.
type ReloadNotice struct {
	Rev  uint64
	Text string
}

// ViewChanged reports that the committed conversation changed, with a deep copy
// of the full replayed history and the new ViewRev. It is internal to the
// process: the host emits it on the same channel, immediately before the public
// frame describing the same change (TurnEnd, Compaction, RunStarted), but it is
// never mapped to a wire event — the hub consumes it and keeps its immutable
// history shadow. Complete is always true: the frame carries the whole history.
type ViewChanged struct {
	History  agentcore.MessageList
	Complete bool
	ViewRev  uint64
}

// QueuedPrompt is one prompt waiting for its run. Content travels with the
// queue item: keeping only the text would silently drop local image references
// the moment a prompt is queued or resumed from the queue. Its ID is allocated
// once, by the host, and reused through every later transition (merge, pop into
// a pending reload payload, back into the queue) — never reallocated.
type QueuedPrompt struct {
	ID      uint64
	Text    string
	Content agentcore.ContentList
	Display string
	// Origin marks a harness-injected synthetic prompt (for example an idle
	// sub-agent report) so it bypasses UserPromptSubmit and persists its
	// provenance. Empty means human input.
	Origin string
	// OutcomeIDs carries sub-agent outcome ids for delivery deduplication.
	OutcomeIDs []string
}

func (RunStarted) isHostEvent()         {}
func (TextDelta) isHostEvent()          {}
func (ThinkingDelta) isHostEvent()      {}
func (TurnEnd) isHostEvent()            {}
func (ToolStart) isHostEvent()          {}
func (ToolEnd) isHostEvent()            {}
func (SubAgentProgress) isHostEvent()   {}
func (SubAgentEnd) isHostEvent()        {}
func (CompactionStart) isHostEvent()    {}
func (CompactionProgress) isHostEvent() {}
func (Compaction) isHostEvent()         {}
func (Telemetry) isHostEvent()          {}
func (Done) isHostEvent()               {}
func (Notice) isHostEvent()             {}
func (QueueUpdate) isHostEvent()        {}
func (ReloadNotice) isHostEvent()       {}
func (ViewChanged) isHostEvent()        {}
