// This file defines the v2 wire DTOs for every method's params and results and
// for the snapshot/state projections (spec-host-standard-interface §4.3, §4.9).
// Fields use explicit JSON tags and omitempty where the spec says "?" (omitted
// when absent, never null).
package hostapi

import (
	"encoding/json"
	"time"
)

// WireThinkingLevel is the wire form of agentcore.ThinkingLevel (§4.9).
type WireThinkingLevel string

const (
	ThinkingOff     WireThinkingLevel = "off"
	ThinkingMinimal WireThinkingLevel = "minimal"
	ThinkingLow     WireThinkingLevel = "low"
	ThinkingMedium  WireThinkingLevel = "medium"
	ThinkingHigh    WireThinkingLevel = "high"
	ThinkingXHigh   WireThinkingLevel = "xhigh"
	ThinkingMax     WireThinkingLevel = "max"
)

// WireTrustDecision is the wire enum for a directory trust decision
// (§4.9.6). There is no "disabled" value: enabled=false leaves decision
// "undecided".
type WireTrustDecision string

const (
	TrustDecisionUndecided WireTrustDecision = "undecided"
	TrustDecisionTrusted   WireTrustDecision = "trusted"
	TrustDecisionUntrusted WireTrustDecision = "untrusted"
)

// NormalizeTrustDecision maps an unknown or empty label to "undecided", the
// fail-closed wire rule (§4.9.6).
func NormalizeTrustDecision(raw WireTrustDecision) WireTrustDecision {
	switch raw {
	case TrustDecisionTrusted, TrustDecisionUntrusted, TrustDecisionUndecided:
		return raw
	default:
		return TrustDecisionUndecided
	}
}

// WireMessageList is a named slice so an empty-but-present history can be
// distinguished from an omitted one on the wire (nil pointer = omitted;
// pointer to empty slice = `[]`).
type WireMessageList []WireMessage

// ---------- Snapshot / state projections (§4.3, §4.9.11) ----------

// WireSessionInfo is the session header projection.
type WireSessionInfo struct {
	ID         string    `json:"id"`
	Cwd        string    `json:"cwd,omitempty"`
	Model      string    `json:"model,omitempty"`
	Provider   string    `json:"provider,omitempty"`
	Title      string    `json:"title,omitempty"`
	IsSubAgent bool      `json:"isSubAgent,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

// WireBudgetInfo is the compaction budget for a model (§4.9.11).
type WireBudgetInfo struct {
	LoopWindow    int     `json:"loopWindow"`
	LimitsSource  string  `json:"limitsSource,omitempty"`
	FallbackInUse bool    `json:"fallbackInUse,omitempty"`
	InputBudget   int     `json:"inputBudget"`
	TriggerPoint  int     `json:"triggerPoint"`
	Reserve       int     `json:"reserve"`
	Fraction      float64 `json:"fraction"`
	TriggerSource string  `json:"triggerSource,omitempty"`
	TriggerDetail string  `json:"triggerDetail,omitempty"`
}

// WireModelInfo is the applied/pending model configuration.
type WireModelInfo struct {
	ID       string            `json:"id"`
	Provider string            `json:"provider,omitempty"`
	Protocol string            `json:"protocol,omitempty"`
	Thinking WireThinkingLevel `json:"thinking"`
	Budget   WireBudgetInfo    `json:"budget"`
}

// WireToolInfo is one registered tool in the snapshot.
type WireToolInfo struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// WireCompactionInfo records one successful compaction.
type WireCompactionInfo struct {
	Reason string    `json:"reason,omitempty"`
	Before int       `json:"before"`
	After  int       `json:"after"`
	At     time.Time `json:"at"`
}

// WireUsageInfo is the settled context-usage projection.
type WireUsageInfo struct {
	Known          bool                `json:"known"`
	Measured       bool                `json:"measured"`
	Used           int                 `json:"used"`
	Provider       int                 `json:"provider"`
	Appended       int                 `json:"appended"`
	Compactions    int                 `json:"compactions"`
	LastCompaction *WireCompactionInfo `json:"lastCompaction,omitempty"`
}

// WireSkillRef is the lightweight skill projection (no body).
type WireSkillRef struct {
	Name                   string `json:"name"`
	Description            string `json:"description,omitempty"`
	Builtin                bool   `json:"builtin,omitempty"`
	DisableModelInvocation bool   `json:"disableModelInvocation,omitempty"`
	Hint                   string `json:"hint,omitempty"`
}

// WireSkillParam is one argument slot with its pre-rendered placeholder
// (§4.9.7). Unlike agenthost.SkillParam there is no method on the wire.
type WireSkillParam struct {
	Index       int    `json:"index"`
	Rest        bool   `json:"rest,omitempty"`
	Default     string `json:"default,omitempty"`
	Placeholder string `json:"placeholder"`
}

// WireSkillInfo is the full skill value returned only by session.skillDetail.
type WireSkillInfo struct {
	Name                   string           `json:"name"`
	Description            string           `json:"description,omitempty"`
	Builtin                bool             `json:"builtin,omitempty"`
	DisableModelInvocation bool             `json:"disableModelInvocation,omitempty"`
	Hint                   string           `json:"hint,omitempty"`
	Body                   string           `json:"body,omitempty"`
	Params                 []WireSkillParam `json:"params"`
}

// WireServerStatus is one MCP server's status.
type WireServerStatus struct {
	Name   string `json:"name"`
	Active bool   `json:"active"`
	Tools  int    `json:"tools"`
	Error  string `json:"error,omitempty"`
}

// WireGateSnapshot is the compaction gate projection.
type WireGateSnapshot struct {
	Active    bool   `json:"active"`
	Automatic bool   `json:"automatic,omitempty"`
	Attempt   int    `json:"attempt,omitempty"`
	LastErr   string `json:"lastErr,omitempty"`
}

// WireReloadState is the reload status projection.
type WireReloadState struct {
	InProgress bool      `json:"inProgress"`
	LastErr    string    `json:"lastErr,omitempty"`
	Summary    []string  `json:"summary"`
	At         time.Time `json:"at"`
}

// WireTrustInfo is the session trust projection (§4.9.6). enabled=false means
// the trust subsystem is unavailable; decision is still "undecided".
type WireTrustInfo struct {
	Enabled        bool              `json:"enabled"`
	Found          bool              `json:"found"`
	Decision       WireTrustDecision `json:"decision"`
	SessionTrusted bool              `json:"sessionTrusted"`
	AlwaysApproved bool              `json:"alwaysApproved"`
}

// WireSnapshot is the frozen wire projection of agenthost.Snapshot plus Rev.
// It never carries API keys, credentials or internal pointers.
type WireSnapshot struct {
	Rev                 uint64             `json:"rev"`
	Session             WireSessionInfo    `json:"session"`
	Model               WireModelInfo      `json:"model"`
	Pending             *WireModelInfo     `json:"pending,omitempty"`
	Usage               WireUsageInfo      `json:"usage"`
	Tools               []WireToolInfo     `json:"tools"`
	Skills              []WireSkillRef     `json:"skills"`
	MCP                 []WireServerStatus `json:"mcp"`
	Trust               WireTrustInfo      `json:"trust"`
	Busy                bool               `json:"busy"`
	Running             bool               `json:"running"`
	InputQueueable      bool               `json:"inputQueueable"`
	CompactOwnsKeyboard bool               `json:"compactOwnsKeyboard"`
	ShellBusy           bool               `json:"shellBusy"`
	Operation           string             `json:"operation"`
	Gate                WireGateSnapshot   `json:"gate"`
	Reload              WireReloadState    `json:"reload"`
}

// WireSubAgentSnapshot is one entry in the sub-agent job projection.
type WireSubAgentSnapshot struct {
	ID        string              `json:"id"`
	Desc      string              `json:"desc"`
	Activity  string              `json:"activity,omitempty"`
	Tokens    int                 `json:"tokens"`
	Blocks    []WireSubAgentBlock `json:"blocks"`
	StartedAt time.Time           `json:"startedAt"`
}

// WireState is the authoritative session state returned by session.state and
// embedded in create/resume results (§4.3). Rev equals Snapshot.Rev.
type WireState struct {
	Snapshot         WireSnapshot           `json:"snapshot"`
	SubAgents        []WireSubAgentSnapshot `json:"subAgents"`
	SubAgentsVersion uint64                 `json:"subAgentsVersion"`
	Rev              uint64                 `json:"rev"`
	ResumeHint       string                 `json:"resumeHint"`
}

// WireSessionView is the idle-only view returned by session.view and embedded
// in reload results.
type WireSessionView struct {
	Snapshot         WireSnapshot           `json:"snapshot"`
	History          []WireMessage          `json:"history"`
	HistoryComplete  bool                   `json:"historyComplete"`
	SubAgents        []WireSubAgentSnapshot `json:"subAgents"`
	SubAgentsVersion uint64                 `json:"subAgentsVersion"`
	ResumeHint       string                 `json:"resumeHint,omitempty"`
}

// WireCommandInfo is one slash command projection.
type WireCommandInfo struct {
	Name         string `json:"name"`
	ArgumentHint string `json:"argumentHint,omitempty"`
	Description  string `json:"description,omitempty"`
	TierLabel    string `json:"tierLabel,omitempty"`
	SourceLabel  string `json:"sourceLabel,omitempty"`
	TUIOnly      bool   `json:"tuiOnly,omitempty"`
}

// WireModelChoice is one selectable model.
type WireModelChoice struct {
	Provider string `json:"provider"`
	ID       string `json:"id"`
	Label    string `json:"label,omitempty"`
}

// WireSessionSummary is one row of session.list (§4.3).
type WireSessionSummary struct {
	ID        string    `json:"id"`
	Cwd       string    `json:"cwd,omitempty"`
	Model     string    `json:"model,omitempty"`
	Preview   string    `json:"preview,omitempty"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// WireComposedPrompt is the pure computation result of session.composePrompt.
type WireComposedPrompt struct {
	Prompt  string   `json:"prompt"`
	Used    []string `json:"used"`
	Missing []string `json:"missing"`
}

// ---------- Method params ----------

// WireHelloParams is the `hello` request. Token is required on a socket and
// optional when HTTP Bearer auth is present; LeaseID renews an HTTP lease.
type WireHelloParams struct {
	Version int    `json:"version"`
	Token   string `json:"token,omitempty"`
	Client  string `json:"client,omitempty"`
	LeaseID string `json:"leaseId,omitempty"`
}

// WireSessionIDParams is the shared single-session params shape.
type WireSessionIDParams struct {
	SessionID string `json:"sessionId"`
}

// WireSessionCreateParams is the `session.create` request.
type WireSessionCreateParams struct {
	Cwd             string `json:"cwd,omitempty"`
	Model           string `json:"model,omitempty"`
	Title           string `json:"title,omitempty"`
	ClientRequestID string `json:"clientRequestID,omitempty"`
	Subscribe       *bool  `json:"subscribe,omitempty"`
}

// WireSessionListParams is the `session.list` request.
type WireSessionListParams struct {
	Limit int `json:"limit,omitempty"`
}

// WireSessionResumeParams is the `session.resume` request (`sessionId` carries
// the target session id).
type WireSessionResumeParams struct {
	SessionID      string  `json:"sessionId"`
	Mode           string  `json:"mode,omitempty"`
	AfterSeq       *uint64 `json:"afterSeq,omitempty"`
	IncludeHistory *bool   `json:"includeHistory,omitempty"`
	MaxBytes       int     `json:"maxBytes,omitempty"`
	Subscribe      *bool   `json:"subscribe,omitempty"`
}

// WireSessionDetachParams is the `session.detach` request.
type WireSessionDetachParams struct {
	SessionID string `json:"sessionId"`
	Reason    string `json:"reason,omitempty"`
}

// WireClientDetachParams is the `client.detach` request.
type WireClientDetachParams struct {
	Reason string `json:"reason,omitempty"`
}

// WireSessionHistoryParams is the `session.history` request.
type WireSessionHistoryParams struct {
	SessionID     string `json:"sessionId"`
	Offset        int    `json:"offset,omitempty"`
	LimitMessages int    `json:"limitMessages,omitempty"`
	MaxBytes      int    `json:"maxBytes,omitempty"`
	SnapshotID    string `json:"snapshotId,omitempty"`
}

// WireSessionReportParams is the `session.report` request.
type WireSessionReportParams struct {
	SessionID string `json:"sessionId"`
	Kind      string `json:"kind"`
	Reset     bool   `json:"reset,omitempty"`
}

// WireSkillSelection is one skill chosen for a prompt.
type WireSkillSelection struct {
	Name string   `json:"name"`
	Args []string `json:"args"`
}

// WirePromptParams is the `session.prompt` request (§4.3/§4.9.5).
type WirePromptParams struct {
	SessionID      string               `json:"sessionId"`
	Text           string               `json:"text,omitempty"`
	Content        WireContentList      `json:"content,omitempty"`
	Display        string               `json:"display,omitempty"`
	Skills         []WireSkillSelection `json:"skills,omitempty"`
	ClientPromptID string               `json:"clientPromptID"`
}

// WireSessionSetModelParams is the `session.setModel` request.
type WireSessionSetModelParams struct {
	SessionID string `json:"sessionId"`
	Model     string `json:"model"`
}

// WireSessionSetThinkingParams is the `session.setThinking` request.
type WireSessionSetThinkingParams struct {
	SessionID string            `json:"sessionId"`
	Thinking  WireThinkingLevel `json:"thinking"`
}

// WireSessionSetMCPParams is the `session.setMCP` request.
type WireSessionSetMCPParams struct {
	SessionID string `json:"sessionId"`
	Name      string `json:"name"`
	On        bool   `json:"on"`
}

// WireSkillDetailParams is the `session.skillDetail` request.
type WireSkillDetailParams struct {
	SessionID string `json:"sessionId"`
	Name      string `json:"name"`
}

// WireComposePromptParams is the `session.composePrompt` request.
type WireComposePromptParams struct {
	SessionID string               `json:"sessionId"`
	Prompt    string               `json:"prompt"`
	Skills    []WireSkillSelection `json:"skills"`
}

// WireSessionInvokeParams is the `session.invoke` request.
type WireSessionInvokeParams struct {
	SessionID string `json:"sessionId"`
	Line      string `json:"line"`
}

// WireEventTicketParams is the `host.issueEventTicket` request.
type WireEventTicketParams struct {
	SessionID      string `json:"sessionId"`
	SubscriptionID string `json:"subscriptionId"`
	TTLMs          int    `json:"ttlMs,omitempty"`
}

// WireIssueTokenParams is the `host.issueToken` request (P7).
type WireIssueTokenParams struct {
	Role         string   `json:"role"`
	Capabilities []string `json:"capabilities"`
	SessionIDs   []string `json:"sessionIds,omitempty"`
	TTLMs        int      `json:"ttlMs,omitempty"`
}

// WireToolAttachParams is the `tool.attach` request.
type WireToolAttachParams struct {
	SessionID string `json:"sessionId"`
	CallID    string `json:"callId"`
}

// WireToolInputParams is the `tool.input` request. Input is opaque JSON.
type WireToolInputParams struct {
	SessionID    string          `json:"sessionId"`
	AttachmentID string          `json:"attachmentId"`
	InputSeq     uint64          `json:"inputSeq"`
	Input        json.RawMessage `json:"input"`
}

// WireToolDetachParams is the `tool.detach` request.
type WireToolDetachParams struct {
	SessionID    string `json:"sessionId"`
	AttachmentID string `json:"attachmentId"`
}

// ---------- Method results ----------

// WireHelloResult is the `hello` result (§4.2). transport is "socket" or
// "http".
type WireHelloResult struct {
	Version      int       `json:"version"`
	MinVersion   int       `json:"minVersion"`
	PID          int       `json:"pid"`
	Build        string    `json:"build,omitempty"`
	StartedAt    time.Time `json:"startedAt"`
	LeaseID      string    `json:"leaseId"`
	LeaseTTLMs   int       `json:"leaseTtlMs"`
	Capabilities []string  `json:"capabilities"`
	Limits       Limits    `json:"limits"`
	Transport    string    `json:"transport"`
}

// WireHTTPInfo is the `http` object in host status and state files.
type WireHTTPInfo struct {
	Addr   string `json:"addr"`
	Scheme string `json:"scheme"`
	TLS    bool   `json:"tls"`
}

// WireHostStatus is the `host.status` result (§4.3). It is frozen and never
// includes capabilities, token or lease details.
type WireHostStatus struct {
	PID       int           `json:"pid"`
	Build     string        `json:"build,omitempty"`
	StartedAt time.Time     `json:"startedAt"`
	Sessions  int           `json:"sessions"`
	Socket    string        `json:"socket,omitempty"`
	HTTP      *WireHTTPInfo `json:"http,omitempty"`
	Daemon    bool          `json:"daemon"`
}

// WireEventTicket is the `host.issueEventTicket` result.
type WireEventTicket struct {
	Ticket         string    `json:"ticket"`
	ExpiresAt      time.Time `json:"expiresAt"`
	SessionID      string    `json:"sessionId"`
	SubscriptionID string    `json:"subscriptionId"`
	Role           string    `json:"role"`
}

// WireIssueTokenResult is the `host.issueToken` result.
type WireIssueTokenResult struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// WireDetachResult is the `client.detach` result.
type WireDetachResult struct {
	OK       bool `json:"ok"`
	Detached int  `json:"detached"`
	Watching int  `json:"watching"`
}

// WireSessionDetachResult is the `session.detach` result.
type WireSessionDetachResult struct {
	OK bool `json:"ok"`
}

// WireShutdownResult is the `host.shutdown` result (§4.3).
type WireShutdownResult struct {
	OK       bool       `json:"ok"`
	TimedOut bool       `json:"timedOut"`
	Error    *WireError `json:"error,omitempty"`
}

// WireCreateResult is the `session.create` result (§4.3).
type WireCreateResult struct {
	Session        WireSessionInfo `json:"session"`
	State          WireState       `json:"state"`
	Epoch          string          `json:"epoch"`
	Replay         []WireEvent     `json:"replay"`
	ReplayFrom     uint64          `json:"replayFrom"`
	ReplayTo       uint64          `json:"replayTo"`
	SubscriptionID string          `json:"subscriptionId,omitempty"`
	SubTTLMs       int             `json:"subTtlMs,omitempty"`
	Partial        *WirePartial    `json:"partial,omitempty"`
}

// WireResumeResult is the `session.resume` result (§4.3). History fields are
// omitted when includeHistory=false; History is a pointer so an empty-but-
// requested history serializes as [] rather than being omitted.
type WireResumeResult struct {
	Role              string           `json:"role"`
	State             WireState        `json:"state"`
	Epoch             string           `json:"epoch"`
	SubscriptionID    string           `json:"subscriptionId,omitempty"`
	SubTTLMs          int              `json:"subTtlMs,omitempty"`
	History           *WireMessageList `json:"history,omitempty"`
	HistoryNextOffset *int             `json:"historyNextOffset,omitempty"`
	HistoryComplete   *bool            `json:"historyComplete,omitempty"`
	HistorySnapshotID string           `json:"historySnapshotId,omitempty"`
	Replay            []WireEvent      `json:"replay"`
	ReplayFrom        uint64           `json:"replayFrom"`
	ReplayTo          uint64           `json:"replayTo"`
	EventsTruncated   bool             `json:"eventsTruncated"`
	Partial           *WirePartial     `json:"partial,omitempty"`
}

// WireCommandsResult is the `session.commands` result.
type WireCommandsResult struct {
	Commands []WireCommandInfo `json:"commands"`
}

// WireListSessionsResult is the `session.list` result.
type WireListSessionsResult struct {
	Sessions []WireSessionSummary `json:"sessions"`
}

// WireListModelsResult is the `session.listModels` result.
type WireListModelsResult struct {
	Models []WireModelChoice `json:"models"`
}

// WireListSkillsResult is the `session.listSkills` result.
type WireListSkillsResult struct {
	Skills []WireSkillRef `json:"skills"`
}

// WireSkillDetailResult is the `session.skillDetail` result.
type WireSkillDetailResult struct {
	Skill WireSkillInfo `json:"skill"`
}

// WireReportResult is the `session.report` result.
type WireReportResult struct {
	Text string `json:"text"`
}

// WireSubmitResult is the `session.prompt` result (§4.3). State is one of
// started/queued/awaiting_reload.
type WireSubmitResult struct {
	State   string `json:"state"`
	RunID   string `json:"runId,omitempty"`
	QueueID uint64 `json:"queueId,omitempty"`
}

// WireSetResult is the result of setModel/setThinking/setMCP.
type WireSetResult struct {
	Snapshot WireSnapshot `json:"snapshot"`
	Text     string       `json:"text"`
}

// WireFetchResult is the `session.fetchModels` result.
type WireFetchResult struct {
	Models []WireModelChoice `json:"models"`
	Text   string            `json:"text"`
}

// WireCompactResult is the result of /compact and session.compact (§4.9.12).
type WireCompactResult struct {
	Applied     bool                 `json:"applied"`
	NoOp        bool                 `json:"noOp"`
	Summary     string               `json:"summary"`
	Event       *WireCompactionEvent `json:"event,omitempty"`
	SaveWarning *WireError           `json:"saveWarning,omitempty"`
}

// WireRebuildResult is the result of /rebuild and session.rebuild.
type WireRebuildResult struct {
	Summary string `json:"summary"`
	Body    string `json:"body"`
}

// WireReloadResult is the result of /reload and session.reload. When the view
// is too large it is omitted and ViewOmitted is true; the client then calls
// session.history/session.view (§4.9.9).
type WireReloadResult struct {
	View        *WireSessionView `json:"view,omitempty"`
	Summary     []string         `json:"summary"`
	Skills      []WireSkillInfo  `json:"skills"`
	Removed     []string         `json:"removed"`
	ViewOmitted bool             `json:"viewOmitted,omitempty"`
}

// WireOutcome is the `session.invoke` result (§4.9.12).
type WireOutcome struct {
	Text    string             `json:"text"`
	Prompt  string             `json:"prompt,omitempty"`
	Action  bool               `json:"action"`
	Compact *WireCompactResult `json:"compact,omitempty"`
	Rebuild *WireRebuildResult `json:"rebuild,omitempty"`
	Reload  *WireReloadResult  `json:"reload,omitempty"`
}

// WireCloseResult is the `session.close` result (§4.3). ok mirrors
// CloseResult.Closed; saveWarning prefers PersistErr over SaveWarning.
type WireCloseResult struct {
	OK          bool       `json:"ok"`
	ResumeHint  string     `json:"resumeHint"`
	SaveWarning *WireError `json:"saveWarning,omitempty"`
}

// WireCancelResult is the `session.cancel` result (§4.3).
type WireCancelResult struct {
	Cancelled bool   `json:"cancelled"`
	Running   bool   `json:"running"`
	Operation string `json:"operation,omitempty"`
	RunID     string `json:"runId,omitempty"`
}
