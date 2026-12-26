// This file implements the v2 schema table (spec-host-standard-interface §4.9.13):
// method → params/result type names, event → data DTO names, error codes,
// capabilities and limits, exposed read-only for GET /v2/schema and checked by
// the protocol guard tests.
package hostapi

// MethodSpec describes one wire method in the schema table.
type MethodSpec struct {
	Method     string `json:"method"`
	Params     string `json:"params,omitempty"`
	Result     string `json:"result,omitempty"`
	Reverse    bool   `json:"reverse,omitempty"`
	Permission string `json:"permission,omitempty"`
	Notes      string `json:"notes,omitempty"`
}

// MethodTable is the frozen list of every v2 method (client→server and the
// server→client reverse requests), with its params/result DTO names.
var MethodTable = []MethodSpec{
	{Method: MethodHello, Params: "WireHelloParams", Result: "WireHelloResult", Notes: "standalone first socket request; creates/renews lease"},

	{Method: MethodHostStatus, Result: "WireHostStatus", Notes: "read; no capabilities/token/lease details"},
	{Method: MethodHostShutdown, Result: "WireShutdownResult", Permission: "owner", Notes: "cancel all and exit"},
	{Method: MethodHostIssueEventTicket, Params: "WireEventTicketParams", Result: "WireEventTicket", Permission: "owner", Notes: "HTTP SSE ticket"},
	{Method: MethodHostIssueToken, Params: "WireIssueTokenParams", Result: "WireIssueTokenResult", Permission: "owner", Notes: "owner or local socket; mints a narrowed principal"},

	{Method: MethodClientDetach, Params: "WireClientDetachParams", Result: "WireDetachResult", Notes: "release this lease's sessions"},
	{Method: MethodSessionDetach, Params: "WireSessionDetachParams", Result: "WireSessionDetachResult", Notes: "owner or observer"},

	{Method: MethodSessionCreate, Params: "WireSessionCreateParams", Result: "WireCreateResult", Permission: "owner"},
	{Method: MethodSessionList, Params: "WireSessionListParams", Result: "WireListSessionsResult"},
	{Method: MethodSessionResume, Params: "WireSessionResumeParams", Result: "WireResumeResult"},
	{Method: MethodSessionClose, Params: "WireSessionIDParams", Result: "WireCloseResult", Permission: "owner"},
	{Method: MethodSessionState, Params: "WireSessionIDParams", Result: "WireState"},
	{Method: MethodSessionCommands, Params: "WireSessionIDParams", Result: "WireCommandsResult"},
	{Method: MethodSessionHistory, Params: "WireSessionHistoryParams", Result: "WireHistoryPage", Permission: "owner or history"},
	{Method: MethodSessionView, Params: "WireSessionIDParams", Result: "WireSessionView", Permission: "owner"},
	{Method: MethodSessionReport, Params: "WireSessionReportParams", Result: "WireReportResult", Permission: "owner"},
	{Method: MethodSessionPrompt, Params: "WirePromptParams", Result: "WireSubmitResult", Permission: "owner"},
	{Method: MethodSessionCancel, Params: "WireSessionIDParams", Result: "WireCancelResult", Permission: "owner"},
	{Method: MethodSessionCompact, Params: "WireSessionIDParams", Result: "WireCompactResult", Permission: "owner"},
	{Method: MethodSessionRebuild, Params: "WireSessionIDParams", Result: "WireRebuildResult", Permission: "owner"},
	{Method: MethodSessionReload, Params: "WireSessionIDParams", Result: "WireReloadResult", Permission: "owner"},
	{Method: MethodSessionSetModel, Params: "WireSessionSetModelParams", Result: "WireSetResult", Permission: "owner"},
	{Method: MethodSessionSetThinking, Params: "WireSessionSetThinkingParams", Result: "WireSetResult", Permission: "owner"},
	{Method: MethodSessionSetMCP, Params: "WireSessionSetMCPParams", Result: "WireSetResult", Permission: "owner"},
	{Method: MethodSessionFetchModels, Params: "WireSessionIDParams", Result: "WireFetchResult", Permission: "owner"},
	{Method: MethodSessionListModels, Params: "WireSessionIDParams", Result: "WireListModelsResult"},
	{Method: MethodSessionListSkills, Params: "WireSessionIDParams", Result: "WireListSkillsResult"},
	{Method: MethodSessionSkillDetail, Params: "WireSkillDetailParams", Result: "WireSkillDetailResult"},
	{Method: MethodSessionComposePrompt, Params: "WireComposePromptParams", Result: "WireComposedPrompt"},
	{Method: MethodSessionInvoke, Params: "WireSessionInvokeParams", Result: "WireOutcome", Permission: "owner+invoke+allowlist"},
	{Method: MethodSessionSubagentTranscript, Params: "WireSubAgentTranscriptParams", Result: "WireSubAgentTranscriptResult", Permission: "owner or history"},

	{Method: MethodToolAttach, Params: "WireToolAttachParams", Result: "WireToolAttachment", Permission: "owner+tools.attach"},
	{Method: MethodToolInput, Params: "WireToolInputParams", Result: "WireToolInputResult", Permission: "owner+tools.attach"},
	{Method: MethodToolDetach, Params: "WireToolDetachParams", Result: "WireToolInputResult", Permission: "owner+tools.attach"},

	{Method: MethodAskRequest, Params: "WireAskRequest", Result: "WireAskResponse", Reverse: true, Notes: "server→client reverse request; id srv-*"},
	{Method: MethodPermissionRequest, Params: "WirePermissionRequest", Result: "WirePermissionResponse", Reverse: true, Notes: "server→client reverse request; id srv-*"},
}

// MethodByName returns the MethodSpec for method.
func MethodByName(method string) (MethodSpec, bool) {
	for _, m := range MethodTable {
		if m.Method == method {
			return m, true
		}
	}
	return MethodSpec{}, false
}

// LocalOnlyHostMethods is the explicit local-only whitelist for the mapping
// guard (§3.5/TC-PROTO-006): agenthost.Host methods that must NOT be mapped to
// a remote wire method. It is exported so the guard test can compare it
// against the actual agenthost.Host surface.
var LocalOnlyHostMethods = []string{
	"Skills",
	"HistorySnapshot",
	"ClearSessionGrants",
	"SetDenySideEffects",
}

// Schema is the document served by GET /v2/schema.
type Schema struct {
	Version      int             `json:"version"`
	MinVersion   int             `json:"minVersion"`
	Methods      []MethodSpec    `json:"methods"`
	Events       []EventSpec     `json:"events"`
	ControlTypes []EventSpec     `json:"controlEvents"`
	ErrorCodes   []ErrorCodeSpec `json:"errorCodes"`
	Capabilities []string        `json:"capabilities"`
	Limits       Limits          `json:"limits"`
}

// EventSpec describes one event type and its data DTO.
type EventSpec struct {
	Type string `json:"type"`
	Data string `json:"data"`
}

// ErrorCodeSpec describes one error code.
type ErrorCodeSpec struct {
	Code int    `json:"code"`
	Name string `json:"name"`
}

// EventTable is the frozen list of sequenced events in deterministic order.
func EventTable() []EventSpec {
	order := []string{
		EventTypeRunStarted, EventTypeTextDelta, EventTypeThinkingDelta, EventTypeTurnEnd,
		EventTypeToolStart, EventTypeToolEnd, EventTypeSubAgentProgress, EventTypeSubAgentEnd,
		EventTypeCompactionStart, EventTypeCompactionProgress, EventTypeCompaction, EventTypeTelemetry, EventTypeDone,
		EventTypeNotice, EventTypeQueueUpdate, EventTypeReloadNotice, EventTypeSessionClosed,
	}
	out := make([]EventSpec, 0, len(order))
	for _, t := range order {
		out = append(out, EventSpec{Type: t, Data: EventDataTypes[t]})
	}
	return out
}

// ControlEventTable is the frozen list of unsequenced control events.
func ControlEventTable() []EventSpec {
	order := []string{
		EventTypeStateChanged, EventTypeResyncRequired, EventTypeStreamReady,
		EventTypeToolView, EventTypeToolClosed, EventTypeServerShutdown,
	}
	out := make([]EventSpec, 0, len(order))
	for _, t := range order {
		out = append(out, EventSpec{Type: t, Data: ControlDataTypes[t]})
	}
	return out
}

// ErrorCodeTable returns every defined error code in numeric order.
func ErrorCodeTable() []ErrorCodeSpec {
	codes := []int{
		CodeParse, CodeInvalidRequest, CodeMethodNotFound, CodeInvalidParams, CodeInternal,
		ErrCodeUnauthorized, ErrCodeNotFound, ErrCodeBusy, ErrCodeForbidden, ErrCodeUnavailable,
		ErrCodeConflict, ErrCodeClosed, ErrCodeDeadline, ErrCodeNotACommand, ErrCodeUnsupported,
		ErrCodeDetached, ErrCodeVersionUnsupported, ErrCodeAttached, ErrCodeNoSuchCall,
		ErrCodeCancelled, ErrCodePayloadTooLarge, ErrCodeInternalTimeout, ErrCodeLeaseExpired,
		ErrCodeRunFailed, ErrCodePersistFailed,
	}
	out := make([]ErrorCodeSpec, 0, len(codes))
	for _, c := range codes {
		out = append(out, ErrorCodeSpec{Code: c, Name: CodeName(c)})
	}
	return out
}

// AllCapabilityNames returns every defined capability string in a stable order.
func AllCapabilityNames() []string {
	return []string{
		CapEventsSeq, CapEventsReplay, CapEventsSSE, CapLease, CapSubscription,
		CapPermission, CapAsk, CapQueue, CapObserver, CapHTTP, CapStatePush,
		CapHistoryPage, CapReports, CapSkills, CapModelsFetch, CapInvoke, CapShell,
		CapTLS, CapBatch, CapToolsAttach, CapHistory, CapClientDetach,
	}
}

// BuildSchema assembles the schema document served by GET /v2/schema.
func BuildSchema() Schema {
	return Schema{
		Version:      Version,
		MinVersion:   MinVersion,
		Methods:      MethodTable,
		Events:       EventTable(),
		ControlTypes: ControlEventTable(),
		ErrorCodes:   ErrorCodeTable(),
		Capabilities: AllCapabilityNames(),
		Limits:       DefaultLimits(),
	}
}

// HostMethodWireMap maps every agenthost.Host method name to the v2 wire
// method that exposes it (spec §3.5/§4.3/TC-PROTO-006). Several local
// projections share one wire method (Snapshot/SubAgentsSnapshot/ResumeHint all
// feed session.state). Methods in LocalOnlyHostMethods have no entry here.
var HostMethodWireMap = map[string]string{
	"Snapshot":              MethodSessionState,
	"SubAgentsSnapshot":     MethodSessionState,
	"ResumeHint":            MethodSessionState,
	"ResumeHintBeforeClose": MethodSessionClose,
	"CloseResult":           MethodSessionClose,
	"CancelDetailed":        MethodSessionCancel,
	"Commands":              MethodSessionCommands,
	"SessionView":           MethodSessionView,
	"StatusReport":          MethodSessionReport,
	"SessionReport":         MethodSessionReport,
	"MemoryReport":          MethodSessionReport,
	"PerfReport":            MethodSessionReport,
	"Submit":                MethodSessionPrompt,
	"Cancel":                MethodSessionCancel,
	"NewSession":            MethodSessionCreate,
	"Resume":                MethodSessionResume,
	"ListSessions":          MethodSessionList,
	"Close":                 MethodSessionClose,
	"Compact":               MethodSessionCompact,
	"Rebuild":               MethodSessionRebuild,
	"Reload":                MethodSessionReload,
	"SetModel":              MethodSessionSetModel,
	"SetThinking":           MethodSessionSetThinking,
	"SetMCP":                MethodSessionSetMCP,
	"FetchModels":           MethodSessionFetchModels,
	"ListModels":            MethodSessionListModels,
	"ListSkills":            MethodSessionListSkills,
	"SkillDetail":           MethodSessionSkillDetail,
	"ComposePrompt":         MethodSessionComposePrompt,
	"Invoke":                MethodSessionInvoke,
	"AttachTool":            MethodToolAttach,
	"Events":                MethodEvent,
}

// HostEventTypeMap maps every concrete agenthost.Event type name to its wire
// event type. ViewChanged is internal-only (LocalEventTypes) and produced no
// wire frame.
var HostEventTypeMap = map[string]string{
	"RunStarted":         EventTypeRunStarted,
	"TextDelta":          EventTypeTextDelta,
	"ThinkingDelta":      EventTypeThinkingDelta,
	"TurnEnd":            EventTypeTurnEnd,
	"ToolStart":          EventTypeToolStart,
	"ToolEnd":            EventTypeToolEnd,
	"SubAgentProgress":   EventTypeSubAgentProgress,
	"SubAgentEnd":        EventTypeSubAgentEnd,
	"CompactionStart":    EventTypeCompactionStart,
	"CompactionProgress": EventTypeCompactionProgress,
	"Compaction":         EventTypeCompaction,
	"Telemetry":          EventTypeTelemetry,
	"Done":               EventTypeDone,
	"Notice":             EventTypeNotice,
	"QueueUpdate":        EventTypeQueueUpdate,
	"ReloadNotice":       EventTypeReloadNotice,
}

// LocalEventTypes are agenthost.Event types that never produce a wire frame:
// ViewChanged feeds only the Hub's immutable history shadow, and RebuildReady
// is produced inside a remote front-end's adapter to place its rebuild snapshot
// in the ordered event stream (it has no wire representation).
var LocalEventTypes = map[string]bool{
	"ViewChanged":  true,
	"RebuildReady": true,
}

// LegacyHostHint is the actionable message a v2 client shows when a v1 host
// answers hello with -32602/-32601 or a result missing version/leaseId
// (§4.2/§5.5/TC-COMPAT-002).
const LegacyHostHint = "host speaks protocol v1; restart pigo serve or upgrade pigo"
