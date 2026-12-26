// This file defines the v2 event model (spec-host-standard-interface §4.4):
// the WireEvent envelope delivered as a `method:"event"` notification, the
// sequenced vs control discriminators, and every named event data DTO.
//
// Sequenced events carry epoch + seq and enter the replay ring; control
// notifications carry neither and are idempotent/not replayed. A client must
// ignore an unknown `type` and unknown fields.
package hostapi

import "encoding/json"

// WireEvent is the params object of a `method:"event"` notification (§4.4).
type WireEvent struct {
	Type      string          `json:"type"`
	SessionID string          `json:"sessionId,omitempty"`
	Epoch     string          `json:"epoch,omitempty"`
	Seq       uint64          `json:"seq,omitempty"`
	RunID     string          `json:"runId,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
}

// IsSequenced reports whether the event carries a session sequence number.
// Seq values start at 1 within an epoch, so a zero seq means control.
func (e WireEvent) IsSequenced() bool { return e.Seq > 0 }

// IsControl reports whether the event is an unsequenced control notification.
func (e WireEvent) IsControl() bool { return e.Seq == 0 }

// ControlEventTypes is the frozen set of unsequenced control notifications
// (§4.4). Every other known type is sequenced except tool.view/tool.closed,
// which are listed here too.
var ControlEventTypes = map[string]bool{
	EventTypeStateChanged:   true,
	EventTypeResyncRequired: true,
	EventTypeStreamReady:    true,
	EventTypeToolView:       true,
	EventTypeToolClosed:     true,
	EventTypeServerShutdown: true,
}

// SequencedEventTypes is the frozen set of sequenced event types (§4.4).
var SequencedEventTypes = map[string]bool{
	EventTypeRunStarted:         true,
	EventTypeTextDelta:          true,
	EventTypeThinkingDelta:      true,
	EventTypeTurnEnd:            true,
	EventTypeToolStart:          true,
	EventTypeToolEnd:            true,
	EventTypeSubAgentProgress:   true,
	EventTypeSubAgentEnd:        true,
	EventTypeCompactionStart:    true,
	EventTypeCompactionProgress: true,
	EventTypeCompaction:         true,
	EventTypeTelemetry:          true,
	EventTypeDone:               true,
	EventTypeNotice:             true,
	EventTypeQueueUpdate:        true,
	EventTypeReloadNotice:       true,
	EventTypeSessionClosed:      true,
}

// EventDataTypes maps each sequenced event type to the DTO that populates
// WireEvent.Data (§4.4/§4.9). It is the schema table used by the guard tests.
var EventDataTypes = map[string]string{
	EventTypeRunStarted:         "WireRunStartedData",
	EventTypeTextDelta:          "WireTextDeltaData",
	EventTypeThinkingDelta:      "WireThinkingDeltaData",
	EventTypeTurnEnd:            "WireTurnEndData",
	EventTypeToolStart:          "WireToolStartData",
	EventTypeToolEnd:            "WireToolEndData",
	EventTypeSubAgentProgress:   "WireSubAgentProgressData",
	EventTypeSubAgentEnd:        "WireSubAgentEndData",
	EventTypeCompactionStart:    "WireCompactionStartData",
	EventTypeCompactionProgress: "WireCompactionProgressData",
	EventTypeCompaction:         "WireCompactionEvent",
	EventTypeTelemetry:          "WireTelemetryEvent",
	EventTypeDone:               "WireDoneData",
	EventTypeNotice:             "WireNoticeData",
	EventTypeQueueUpdate:        "WireQueueUpdateData",
	EventTypeReloadNotice:       "WireReloadNoticeData",
	EventTypeSessionClosed:      "WireSessionClosedData",
}

// ControlDataTypes maps each control notification type to its data DTO.
var ControlDataTypes = map[string]string{
	EventTypeStateChanged:   "WireStateChangedData",
	EventTypeResyncRequired: "WireResyncRequiredData",
	EventTypeStreamReady:    "WireStreamReadyData",
	EventTypeToolView:       "WireToolViewData",
	EventTypeToolClosed:     "WireToolClosedData",
	EventTypeServerShutdown: "WireServerShutdownData",
}

// WireRunStartedData is the run.started payload.
type WireRunStartedData struct {
	Prompt  string          `json:"prompt"`
	RunID   string          `json:"runId"`
	Content WireContentList `json:"content,omitempty"`
}

// WireTextDeltaData is the text.delta payload (an increment that must not be
// merged or dropped).
type WireTextDeltaData struct {
	Delta string `json:"delta"`
}

// WireThinkingDeltaData is the thinking.delta payload (cumulative, replace
// semantics).
type WireThinkingDeltaData struct {
	Text string `json:"text"`
}

// WireTurnEndData is the turn.end payload.
type WireTurnEndData struct {
	Message WireAssistantMessage `json:"message"`
	Results []WireToolResult     `json:"results"`
}

// WireToolStartData is the tool.start payload.
type WireToolStartData struct {
	ID      string          `json:"id"`
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"input"`
	RawArgs string          `json:"rawArgs"`
}

// WireToolEndData is the tool.end payload.
type WireToolEndData struct {
	ID             string          `json:"id"`
	OK             bool            `json:"ok"`
	Result         string          `json:"result"`
	Details        json.RawMessage `json:"details,omitempty"`
	DetailsOmitted bool            `json:"detailsOmitted,omitempty"`
}

// WireSubAgentBlock is one live sub-agent block preview.
type WireSubAgentBlock struct {
	Seq        int    `json:"seq"`
	Kind       string `json:"kind"`
	ToolCallID string `json:"toolCallId,omitempty"`
	ToolName   string `json:"toolName,omitempty"`
	Detail     string `json:"detail,omitempty"`
	Result     string `json:"result,omitempty"`
	Failed     bool   `json:"failed,omitempty"`
	Tokens     int    `json:"tokens,omitempty"`
	Done       bool   `json:"done,omitempty"`
}

// WireSubAgentProgressData is the subagent.progress payload.
type WireSubAgentProgressData struct {
	ID        string              `json:"id"`
	Desc      string              `json:"desc"`
	Activity  string              `json:"activity"`
	Tokens    int                 `json:"tokens"`
	Blocks    []WireSubAgentBlock `json:"blocks"`
	StartedAt string              `json:"startedAt,omitempty"`
}

// WireSubAgentEndData is the subagent.end payload.
type WireSubAgentEndData struct {
	ID string `json:"id"`
}

// WireCompactionStartData is the compaction.start payload.
type WireCompactionStartData struct {
	Attempt      int    `json:"attempt"`
	Reason       string `json:"reason,omitempty"`
	TokensBefore int    `json:"tokensBefore,omitempty"`
}

// WireCompactionProgressData is the compaction.progress payload: a cumulative
// snapshot of the summarization stream a compaction is producing, so a wire
// client can render the summary's thinking and content blocks live. Content is
// the ordered provider blocks and is always an array, never null.
type WireCompactionProgressData struct {
	Attempt  int             `json:"attempt"`
	Thinking string          `json:"thinking,omitempty"`
	Text     string          `json:"text,omitempty"`
	Content  WireContentList `json:"content"`
}

// WireDoneData is the done payload. Error maps cancel→1015 / run failure→1019;
// SaveWarning is 1020 (§4.5).
type WireDoneData struct {
	Error       *WireError `json:"error,omitempty"`
	SaveWarning *WireError `json:"saveWarning,omitempty"`
}

// WireNoticeData is the notice payload.
type WireNoticeData struct {
	Rev  uint64 `json:"rev"`
	Text string `json:"text"`
}

// WireQueuedPrompt is one pending prompt in a queue.update event (§4.4).
type WireQueuedPrompt struct {
	ID      uint64          `json:"id"`
	Text    string          `json:"text"`
	Display string          `json:"display"`
	Content WireContentList `json:"content"`
}

// WireQueueUpdateData is the queue.update payload.
type WireQueueUpdateData struct {
	Rev   uint64             `json:"rev"`
	Items []WireQueuedPrompt `json:"items"`
}

// WireReloadNoticeData is the reload.notice payload.
type WireReloadNoticeData struct {
	Rev  uint64 `json:"rev"`
	Text string `json:"text"`
}

// WireSessionClosedData is the session.closed payload.
type WireSessionClosedData struct {
	Reason    string `json:"reason"`
	SessionID string `json:"sessionId"`
}

// WireStateChangedData is the state.changed control notification payload. State
// is inlined only when its serialized form fits InlineStateLimitBytes.
type WireStateChangedData struct {
	Rev   uint64     `json:"rev"`
	State *WireState `json:"state,omitempty"`
}

// WireResyncRequiredData is the resync.required control payload (no seq).
type WireResyncRequiredData struct {
	SessionID string `json:"sessionId"`
	LastSeq   uint64 `json:"lastSeq"`
	Reason    string `json:"reason"`
}

// WireStreamReadyData is the stream.ready control payload (first SSE frame).
type WireStreamReadyData struct {
	Epoch           string `json:"epoch"`
	FromSeq         uint64 `json:"fromSeq"`
	LastSeq         uint64 `json:"lastSeq"`
	EventsTruncated bool   `json:"eventsTruncated"`
	SubscriptionID  string `json:"subscriptionId,omitempty"`
}

// WireToolViewData is the tool.view control notification payload (§4.8).
type WireToolViewData struct {
	AttachmentID string          `json:"attachmentId"`
	CallID       string          `json:"callId"`
	ViewSeq      uint64          `json:"viewSeq"`
	Kind         string          `json:"kind"`
	Text         string          `json:"text"`
	Data         json.RawMessage `json:"data,omitempty"`
	DataOmitted  bool            `json:"dataOmitted,omitempty"`
}

// WireToolClosedData is the tool.closed control notification payload (§4.8).
type WireToolClosedData struct {
	AttachmentID string `json:"attachmentId"`
	CallID       string `json:"callId"`
	Reason       string `json:"reason"`
}

// WireServerShutdownData is the server.shutdown control notification payload.
type WireServerShutdownData struct {
	Reason string `json:"reason"`
}

// WireCompactionEvent is the compaction event payload (§4.4). It is an
// independent value DTO, never agentcore.CompactionEvent directly.
type WireCompactionEvent struct {
	Reason          string `json:"reason"`
	TokensBefore    int    `json:"tokensBefore"`
	TokensAfter     int    `json:"tokensAfter"`
	SummarizedCount int    `json:"summarizedCount"`
	KeptCount       int    `json:"keptCount"`
	ErrorMessage    string `json:"errorMessage,omitempty"`
	Summary         string `json:"summary,omitempty"`
	Attempt         int    `json:"attempt"`
	Retrying        bool   `json:"retrying"`
}

// WireToolTiming is one tool's aggregated telemetry timing.
type WireToolTiming struct {
	Count   int   `json:"count"`
	TotalMs int64 `json:"totalMs"`
}

// WireTelemetryEvent is the end-of-run telemetry payload (§4.4).
type WireTelemetryEvent struct {
	Turns              int                       `json:"turns"`
	ToolDurationsMs    map[string]WireToolTiming `json:"toolDurationsMs"`
	TruncationCount    int                       `json:"truncationCount"`
	CompactionCount    int                       `json:"compactionCount"`
	ContextUtilization float64                   `json:"contextUtilization"`
	ContextTokens      int                       `json:"contextTokens"`
	ContextWindow      int                       `json:"contextWindow"`
}

// WirePartialTool is one live tool call in the partial state (§4.4).
type WirePartialTool struct {
	ID            string          `json:"id"`
	Name          string          `json:"name"`
	Status        string          `json:"status"`
	Input         json.RawMessage `json:"input,omitempty"`
	RawArgs       string          `json:"rawArgs,omitempty"`
	ResultPreview string          `json:"resultPreview,omitempty"`
}

// WirePartial describes the currently unfinished turn only; completed turns
// live in history. An empty partial is omitted from responses (§4.4).
type WirePartial struct {
	RunID      string            `json:"runId"`
	UserPrompt string            `json:"userPrompt"`
	Content    WireContentList   `json:"content,omitempty"`
	Text       string            `json:"text"`
	Thinking   string            `json:"thinking"`
	Tools      []WirePartialTool `json:"tools"`
}

// WireHistoryPage is the result of session.history (§4.3/§4.9.9).
type WireHistoryPage struct {
	Messages       []WireMessage `json:"messages"`
	NextOffset     int           `json:"nextOffset"`
	Complete       bool          `json:"complete"`
	SnapshotID     string        `json:"snapshotId"`
	PageOversize   bool          `json:"pageOversize,omitempty"`
	ContentOmitted bool          `json:"contentOmitted,omitempty"`
}

// WireEventNotification wraps an event as the params of a `method:"event"`
// notification: {"type":...,"sessionId":...,...,"data":...}. It is the same
// shape as WireEvent; the alias documents intent at the notification layer.
type WireEventNotification = WireEvent
