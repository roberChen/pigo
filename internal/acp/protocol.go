// This file implements the ACP wire contract: the JSON-RPC envelope and error
// codes, the method names, the initialize capability structures and every
// request/response/notification DTO the server exchanges with a client
// (spec-acp-osc §3.1–§3.12, pinned to ACP v1).
//
// It is a pure DTO file on purpose: stdlib and this package's own types only — no
// agenthost, no agentcore, no jsonrpc. The harness's model must not leak into the
// wire, and the wire must not leak into the harness; translate.go is the one place
// that bridges the two (stage A1). protocol_test.go freezes the shape of
// everything declared here, so a schema drift shows up as a failing contract test
// rather than as a confused editor.
//
// Field names, omitempty choices and union discriminators mirror the pinned
// schema (agent-client-protocol-schema 1.26.1, commit e4c973c6). Where the schema
// is stricter than a client in the wild, pigo is a deliberate loose superset and
// the contract test says so: an omitted or null `args`/`env`/`headers`/`mcpServers`
// decodes to the zero value.
package acp

import (
	"bytes"
	"encoding/json"
)

// JSONRPCVersion is the envelope's jsonrpc field. ACP is JSON-RPC 2.0 with
// ndjson framing; the connection itself lives in internal/jsonrpc.
const JSONRPCVersion = "2.0"

// The ACP method names (spec-acp-osc §3.3). The adapter serves every name in
// this block that has a handler — initialize, authenticate, session/new,
// session/load, session/resume, session/list, session/set_title, session/delete,
// session/close, session/prompt, session/set_mode, session/set_config_option,
// session/cancel and $/cancel_request — while names absent from it
// (session/options, session/fork, session/set_model, fs/*, terminal/*) are not
// implemented and answer MethodNotFound (-32601).
const (
	MethodInitialize               = "initialize"
	MethodAuthenticate             = "authenticate"
	MethodSessionNew               = "session/new"
	MethodSessionLoad              = "session/load"
	MethodSessionResume            = "session/resume"
	MethodSessionList              = "session/list"
	MethodSessionDelete            = "session/delete"
	MethodSessionClose             = "session/close"
	MethodSessionSetTitle          = "session/set_title"
	MethodSessionSetMode           = "session/set_mode"
	MethodSessionSetConfigOption   = "session/set_config_option"
	MethodSessionPrompt            = "session/prompt"
	MethodSessionCancel            = "session/cancel"
	MethodSessionUpdate            = "session/update"
	MethodSessionRequestPermission = "session/request_permission"
	MethodElicitationCreate        = "elicitation/create"
	// MethodCancelRequest is the protocol-level request cancellation notification
	// (inbound and outbound), an ACP extension pigo supports for both directions.
	MethodCancelRequest = "$/cancel_request"
)

// JSON-RPC and ACP error codes (spec-acp-osc §3.1, D16). The mapping to names is
// ErrorCodeName; the contract test pins every value.
const (
	// CodeParseError is returned for a line that is not JSON, and for a line over
	// the connection's size limit — in which case the connection is closed after
	// the best-effort error frame.
	CodeParseError = -32700
	// CodeInvalidRequest covers a malformed request object, a batch array, a
	// request before initialize, and a repeated initialize.
	CodeInvalidRequest = -32600
	// CodeMethodNotFound answers a method pigo does not implement.
	CodeMethodNotFound = -32601
	// CodeInvalidParams covers missing or ill-typed fields, a bad session id, a
	// bad cursor, an unknown mode/configId/value, an empty title, a cwd mismatch,
	// a bad MCP server, a non-string config value, and a non-cancel request that
	// names a sub-agent session.
	CodeInvalidParams = -32602
	// CodeInternalError is a run, storage or shutdown failure.
	CodeInternalError = -32603
	// CodeRequestCancelled is the response to a session/load, session/resume or
	// session/new whose request was cancelled through $/cancel_request. A
	// cancelled session/prompt answers with stopReason "cancelled" instead.
	CodeRequestCancelled = -32800
	// CodeAuthRequired is unused: pigo has no authentication over ACP (provider
	// credentials come from the environment and config).
	CodeAuthRequired = -32000
	// CodeResourceNotFound answers an unknown or inactive session, with
	// data: {"sessionId": "<id>"}.
	CodeResourceNotFound = -32002
	// CodeSessionBusy is pigo's own code — deliberately outside ACP's reserved
	// ranges (-32768..-32000 and -32899..-32800) — for a session that is busy or
	// in a lifecycle state that admits no request.
	CodeSessionBusy = -32900
)

// errorCodeNames is the code→name table frozen by the contract test.
var errorCodeNames = []struct {
	code int
	name string
}{
	{CodeParseError, "ParseError"},
	{CodeInvalidRequest, "InvalidRequest"},
	{CodeMethodNotFound, "MethodNotFound"},
	{CodeInvalidParams, "InvalidParams"},
	{CodeInternalError, "InternalError"},
	{CodeRequestCancelled, "RequestCancelled"},
	{CodeAuthRequired, "AuthRequired"},
	{CodeResourceNotFound, "ResourceNotFound"},
	{CodeSessionBusy, "SessionBusy"},
}

// ErrorCodeName returns the protocol name of an error code, or "" for a code
// that is not part of the ACP contract.
func ErrorCodeName(code int) string {
	for _, entry := range errorCodeNames {
		if entry.code == code {
			return entry.name
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// initialize (spec-acp-osc §3.2)
// ---------------------------------------------------------------------------

// InitializeRequest is the client's opening request. protocolVersion is the
// client's version; pigo supports 1 and answers 1 whatever was asked, leaving
// the client to decide whether to continue.
type InitializeRequest struct {
	ProtocolVersion    int                `json:"protocolVersion"`
	ClientCapabilities ClientCapabilities `json:"clientCapabilities"`
	ClientInfo         *Implementation    `json:"clientInfo,omitempty"`
}

// ClientCapabilities records what the client offers. Only the capabilities pigo
// acts on are modelled: `elicitation` (form questions) and `session.notices`.
// `fs` and `terminal` are recorded for later stages and do not change how the
// local tools run (spec D10).
type ClientCapabilities struct {
	FS          *FileSystemCapabilities `json:"fs,omitempty"`
	Terminal    bool                    `json:"terminal,omitempty"`
	Elicitation *ElicitationCapability  `json:"elicitation,omitempty"`
	Session     *ClientSessionCaps      `json:"session,omitempty"`
}

// FileSystemCapabilities is the client's fs/read_text_file and
// fs/write_text_file support. pigo records it and never calls those methods in
// the baseline (spec D10).
type FileSystemCapabilities struct {
	ReadTextFile  bool `json:"readTextFile,omitempty"`
	WriteTextFile bool `json:"writeTextFile,omitempty"`
}

// ElicitationCapability is the client's elicitation support. The form mode is
// negotiated by key presence, not by a boolean: `form` must exist and be a
// non-null object (`{}` counts) — the same rule as the schema's
// ElicitationCapabilities::supports_form(). The raw JSON is kept so an absent
// key can be told from a null one.
type ElicitationCapability struct {
	// Form is the `form` member: absent → nil, null → "null", {} → "{}".
	Form json.RawMessage `json:"form,omitempty"`
	// URL is the url mode, which pigo records and does not use.
	URL json.RawMessage `json:"url,omitempty"`
}

// SupportsForm reports whether the client declared form elicitation, the only
// mode pigo uses (spec-acp-osc §3.2, D7). It requires the `form` member to be
// present, non-null and an object.
func (c *ElicitationCapability) SupportsForm() bool {
	if c == nil {
		return false
	}
	return isJSONObject(c.Form)
}

// ClientSessionCaps is the client's `session` capability block.
type ClientSessionCaps struct {
	// ConfigOptions records the client's configOptions capability; pigo never
	// emits boolean options, so this is informational only.
	ConfigOptions *ClientConfigOptionsCaps `json:"configOptions,omitempty"`
	// Notices is the `notices` member: pigo sends session/update `notice` frames
	// only when it is present and a non-null object (spec §3.2, §3.6).
	Notices json.RawMessage `json:"notices,omitempty"`
}

// ClientConfigOptionsCaps is the client's `session.configOptions` support.
// `boolean` is recorded but never used: pigo advertises no boolean option
// (spec §3.11).
type ClientConfigOptionsCaps struct {
	Boolean json.RawMessage `json:"boolean,omitempty"`
}

// SupportsNotices reports whether the client accepts ACP `notice` updates: the
// `session.notices` member must be present, non-null and an object.
func (c *ClientSessionCaps) SupportsNotices() bool {
	if c == nil {
		return false
	}
	return isJSONObject(c.Notices)
}

// isJSONObject reports whether a raw member is a JSON object (present, non-null,
// starting with '{').
func isJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	return trimmed[0] == '{'
}

// Implementation identifies a client or the agent. version is required by the
// schema; title is the human-readable name an editor shows.
type Implementation struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version"`
}

// InitializeResponse is pigo's answer: the negotiated protocol version, the
// capabilities pigo actually implements, pigo's own identity and the (empty) list
// of auth methods. AuthMethods must be a non-nil empty slice so it encodes as
// `[]`, never `null`.
type InitializeResponse struct {
	ProtocolVersion   int               `json:"protocolVersion"`
	AgentCapabilities AgentCapabilities `json:"agentCapabilities"`
	AgentInfo         Implementation    `json:"agentInfo"`
	AuthMethods       []AuthMethod      `json:"authMethods"`
}

// AuthMethod is one advertised authentication method. pigo advertises none (the
// array is always empty); the type exists so the field has the schema's shape.
type AuthMethod struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// AgentCapabilities is what pigo declares. Every member is optional in the
// schema; pigo sets the ones it implements and omits the rest. In particular
// there is no `options` member: pigo does not implement session/options and does
// not accept the initial configOptions of session/new (spec D4, §3.11).
type AgentCapabilities struct {
	LoadSession         bool                 `json:"loadSession,omitempty"`
	PromptCapabilities  *PromptCapabilities  `json:"promptCapabilities,omitempty"`
	MCPCapabilities     *MCPCapabilities     `json:"mcpCapabilities,omitempty"`
	SessionCapabilities *SessionCapabilities `json:"sessionCapabilities,omitempty"`
}

// PromptCapabilities declares which prompt content blocks the agent accepts.
// Text is always accepted and has no flag. The three booleans are always
// serialized (no omitempty) so the negotiated false for audio is explicit in the
// wire frame rather than merely absent.
type PromptCapabilities struct {
	Image           bool `json:"image"`
	Audio           bool `json:"audio"`
	EmbeddedContext bool `json:"embeddedContext"`
}

// MCPCapabilities declares which MCP transports the agent can dial on behalf of
// a session. Both are always serialized.
type MCPCapabilities struct {
	HTTP bool `json:"http"`
	SSE  bool `json:"sse"`
}

// SessionCapabilities declares the session methods pigo implements. Each present
// member is the schema's (empty) capability object, so it encodes as `{}`.
// There is deliberately no Options member (spec D4).
type SessionCapabilities struct {
	List   *SessionListCapabilities   `json:"list,omitempty"`
	Resume *SessionResumeCapabilities `json:"resume,omitempty"`
	Close  *SessionCloseCapabilities  `json:"close,omitempty"`
	Delete *SessionDeleteCapabilities `json:"delete,omitempty"`
	Title  *SessionTitleCapabilities  `json:"title,omitempty"`
}

// The per-method capability marker objects: all empty, all encoded as {}.
type (
	SessionListCapabilities   struct{}
	SessionResumeCapabilities struct{}
	SessionCloseCapabilities  struct{}
	SessionDeleteCapabilities struct{}
	SessionTitleCapabilities  struct{}
)

// SupportedProtocolVersion is the only ACP protocol version pigo speaks.
const SupportedProtocolVersion = 1

// BaselineAgentCapabilities returns the capability set pigo declares (spec §3.2,
// D4): loadSession; prompt image + embeddedContext but not audio; MCP http + sse;
// session list/resume/close/delete/title and no options.
//
// The block mirrors the dispatch table: loadSession and every
// sessionCapabilities member (list, resume, close, delete, title) have a served
// method, and `options` is absent because session/options is not implemented.
func BaselineAgentCapabilities() AgentCapabilities {
	return AgentCapabilities{
		LoadSession: true,
		PromptCapabilities: &PromptCapabilities{
			Image:           true,
			Audio:           false,
			EmbeddedContext: true,
		},
		MCPCapabilities: &MCPCapabilities{
			HTTP: true,
			SSE:  true,
		},
		SessionCapabilities: &SessionCapabilities{
			List:   &SessionListCapabilities{},
			Resume: &SessionResumeCapabilities{},
			Close:  &SessionCloseCapabilities{},
			Delete: &SessionDeleteCapabilities{},
			Title:  &SessionTitleCapabilities{},
		},
	}
}

// ---------------------------------------------------------------------------
// MCP servers (spec-acp-osc §3.4, §4.4)
// ---------------------------------------------------------------------------

// MCPServer is one client-supplied MCP server definition, a loose superset of
// the schema's three variants:
//
//	{"name": "...", "command": "...", "args": [...], "env": [{name, value}]}
//	{"name": "...", "url": "...", "headers": [{name, value}], "type": "http"}
//	{"name": "...", "url": "...", "headers": [{name, value}], "type": "sse"}
//
// A stdio server may carry `"type": "stdio"` or omit type, exactly as the pinned
// deserializer accepts. args/env/headers may be omitted or null for a stream the
// schema marks them required — pigo is deliberately lenient there (spec §4.4).
type MCPServer struct {
	Name    string       `json:"name"`
	Command string       `json:"command,omitempty"`
	Args    []string     `json:"args,omitempty"`
	Env     []EnvVar     `json:"env,omitempty"`
	URL     string       `json:"url,omitempty"`
	Headers []HTTPHeader `json:"headers,omitempty"`
	Type    string       `json:"type,omitempty"`
}

// EnvVar is one environment entry of a stdio MCP server.
type EnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// HTTPHeader is one header of an HTTP/SSE MCP server.
type HTTPHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// The MCP server transport tags. An empty tag means stdio for a command server
// and http for a url server (mcp.ServerConfig's own rule).
const (
	MCPTypeStdio = "stdio"
	MCPTypeHTTP  = "http"
	MCPTypeSSE   = "sse"
)

// SystemPromptConfig is the schema's optional session/new|load|resume systemPrompt
// seed. pigo does not declare the systemPrompt capability, so a non-empty object
// is rejected with InvalidParams; the type exists so the request decodes and the
// rejection is a rule rather than a JSON error.
type SystemPromptConfig struct {
	Mode    string `json:"mode"`
	Content string `json:"content,omitempty"`
}

// InitialSessionConfigOption is one entry of the optional configOptions array on
// session/new|load|resume. pigo does not declare sessionCapabilities.options, so
// a non-empty array is rejected with InvalidParams (spec §3.4, §3.11).
type InitialSessionConfigOption struct {
	ID    string          `json:"id"`
	Value json.RawMessage `json:"value,omitempty"`
}

// ---------------------------------------------------------------------------
// session/new | load | resume | close | delete | list | set_title (spec §3.4, §3.12)
// ---------------------------------------------------------------------------

// NewSessionRequest creates a session in cwd with the given client MCP servers.
type NewSessionRequest struct {
	Cwd        string      `json:"cwd"`
	MCPServers []MCPServer `json:"mcpServers,omitempty"`
	// The three capability-gated seeds below are accepted only empty: a non-empty
	// AdditionalDirectories, a non-nil SystemPrompt or a non-empty ConfigOptions is
	// InvalidParams (spec §3.4).
	AdditionalDirectories []string                     `json:"additionalDirectories,omitempty"`
	SystemPrompt          *SystemPromptConfig          `json:"systemPrompt,omitempty"`
	ConfigOptions         []InitialSessionConfigOption `json:"configOptions,omitempty"`
}

// NewSessionResponse returns the pre-allocated session id, the legacy modes state
// and the configOptions list (spec §3.4, §3.11).
type NewSessionResponse struct {
	SessionID     string                `json:"sessionId"`
	Modes         *SessionModeState     `json:"modes,omitempty"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitempty"`
}

// LoadSessionRequest resumes a persisted session and replays its history. Its
// fields are NewSessionRequest's plus the session to load.
type LoadSessionRequest struct {
	SessionID             string                       `json:"sessionId"`
	Cwd                   string                       `json:"cwd"`
	MCPServers            []MCPServer                  `json:"mcpServers,omitempty"`
	AdditionalDirectories []string                     `json:"additionalDirectories,omitempty"`
	SystemPrompt          *SystemPromptConfig          `json:"systemPrompt,omitempty"`
	ConfigOptions         []InitialSessionConfigOption `json:"configOptions,omitempty"`
}

// LoadSessionResponse carries the session's modes and configOptions after the
// history has been replayed. It has no sessionId — the schema's
// LoadSessionResponse does not (spec §3.4).
type LoadSessionResponse struct {
	Modes         *SessionModeState     `json:"modes,omitempty"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitempty"`
}

// ResumeSessionRequest resumes a persisted session without replaying history.
type ResumeSessionRequest struct {
	SessionID             string                       `json:"sessionId"`
	Cwd                   string                       `json:"cwd"`
	MCPServers            []MCPServer                  `json:"mcpServers,omitempty"`
	AdditionalDirectories []string                     `json:"additionalDirectories,omitempty"`
	SystemPrompt          *SystemPromptConfig          `json:"systemPrompt,omitempty"`
	ConfigOptions         []InitialSessionConfigOption `json:"configOptions,omitempty"`
}

// ResumeSessionResponse is LoadSessionResponse without the replay.
type ResumeSessionResponse struct {
	Modes         *SessionModeState     `json:"modes,omitempty"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitempty"`
}

// SessionIDParams is the request of session/close and session/delete.
type SessionIDParams struct {
	SessionID string `json:"sessionId"`
}

// CloseSessionResponse and DeleteSessionResponse are empty objects: both methods
// are idempotent successes for a session that does not exist (spec §3.4).
type (
	CloseSessionResponse  struct{}
	DeleteSessionResponse struct{}
)

// ListSessionsRequest lists resumable sessions, optionally filtered by cwd and
// starting after a cursor.
type ListSessionsRequest struct {
	Cwd    string `json:"cwd,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}

// SessionInfo is one row of session/list. Title is omitted when the session has
// neither a stored title nor a usable prompt preview (spec §3.12). UpdatedAt is
// an RFC 3339 nanosecond timestamp in UTC; for a fresh session that has not been
// persisted yet it is the immutable creation time, never the request time.
type SessionInfo struct {
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	Title     string `json:"title,omitempty"`
	UpdatedAt string `json:"updatedAt"`
}

// ListSessionsResponse is one page. Sessions is always an array (never null);
// NextCursor is present only when more rows exist.
type ListSessionsResponse struct {
	// Sessions must be non-nil even when empty: a nil slice would encode as null,
	// which ACP clients reject. Build it as []SessionInfo{}.
	Sessions   []SessionInfo `json:"sessions"`
	NextCursor string        `json:"nextCursor,omitempty"`
}

// ListCursor is the decoded payload of the opaque session/list cursor: base64url
// of this object, naming the last row of the previous page. Sorting is
// (UpdatedAt desc, SessionID desc), so the next page starts strictly below it.
type ListCursor struct {
	UpdatedAt string `json:"updatedAt"`
	SessionID string `json:"sessionId"`
}

// SessionListPageSize is the fixed page size of session/list.
const SessionListPageSize = 50

// SetSessionTitleRequest renames a session. Title may not be null; pigo
// normalizes it and rejects an empty result with InvalidParams (spec §3.12).
type SetSessionTitleRequest struct {
	SessionID string `json:"sessionId"`
	Title     string `json:"title"`
}

// SetSessionTitleResponse echoes the title as stored.
type SetSessionTitleResponse struct {
	Title string `json:"title"`
}

// ---------------------------------------------------------------------------
// modes and config options (spec-acp-osc §3.11)
// ---------------------------------------------------------------------------

// The session mode ids.
const (
	ModeDefault = "default"
	ModePlan    = "plan"
)

// The config option ids accepted by session/set_config_option.
const (
	ConfigIDMode     = "mode"
	ConfigIDModel    = "model"
	ConfigIDThinking = "thinking"
)

// The config option categories the schema defines for the three options pigo
// advertises.
const (
	ConfigCategoryMode         = "mode"
	ConfigCategoryModel        = "model"
	ConfigCategoryThoughtLevel = "thought_level"
)

// The only config option type pigo emits (no boolean options, spec §3.11).
const ConfigTypeSelect = "select"

// The seven reasoning-effort levels, in the order the thinking option lists them.
const (
	ThinkingOff     = "off"
	ThinkingMinimal = "minimal"
	ThinkingLow     = "low"
	ThinkingMedium  = "medium"
	ThinkingHigh    = "high"
	ThinkingXHigh   = "xhigh"
	ThinkingMax     = "max"
)

// SessionModeState is the legacy modes structure: the current mode and the modes
// available. It is kept in sync with the `mode` config option (spec §3.11).
type SessionModeState struct {
	CurrentModeID  string        `json:"currentModeId"`
	AvailableModes []SessionMode `json:"availableModes"`
}

// SessionMode is one selectable mode.
type SessionMode struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// SetSessionModeRequest switches the session mode.
type SetSessionModeRequest struct {
	SessionID string `json:"sessionId"`
	ModeID    string `json:"modeId"`
}

// SetSessionModeResponse is the empty object a successful switch returns; the
// mode change itself is announced with a current_mode_update session/update.
type SetSessionModeResponse struct{}

// SessionConfigOption is one config option: a select over a value set, with the
// current value always one of the options (spec §3.11). The shape is flat — the
// discriminator `type` sits beside `currentValue` and `options`, not inside a
// nested value object.
type SessionConfigOption struct {
	ID           string                     `json:"id"`
	Name         string                     `json:"name"`
	Description  string                     `json:"description,omitempty"`
	Category     string                     `json:"category,omitempty"`
	Type         string                     `json:"type"`
	CurrentValue string                     `json:"currentValue"`
	Options      []SessionConfigOptionValue `json:"options"`
}

// SessionConfigOptionValue is one choice of a select config option.
type SessionConfigOptionValue struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// SetSessionConfigOptionRequest changes one config option. `value` is a string on
// the wire (the schema's SessionConfigValueId); a boolean or object value is
// InvalidParams, because pigo emits no boolean option (spec §3.11).
type SetSessionConfigOptionRequest struct {
	SessionID string `json:"sessionId"`
	ConfigID  string `json:"configId"`
	Value     string `json:"value"`
}

// SetSessionConfigOptionResponse returns the complete, updated configOptions list.
type SetSessionConfigOptionResponse struct {
	ConfigOptions []SessionConfigOption `json:"configOptions"`
}

// ---------------------------------------------------------------------------
// session/prompt and session/cancel (spec §3.5, §3.8)
// ---------------------------------------------------------------------------

// The five ACP stop reasons. pigo never emits max_turn_requests or refusal in the
// baseline (the runtime does not produce them), but they are part of the union so
// a test can pin which ones the adapter may return.
const (
	StopReasonEndTurn         = "end_turn"
	StopReasonMaxTokens       = "max_tokens"
	StopReasonMaxTurnRequests = "max_turn_requests"
	StopReasonRefusal         = "refusal"
	StopReasonCancelled       = "cancelled"
)

// PromptRequest submits a user turn. Prompt must hold at least one block; an
// empty array is InvalidParams (spec §3.8).
type PromptRequest struct {
	SessionID string         `json:"sessionId"`
	Prompt    []ContentBlock `json:"prompt"`
}

// PromptResponse is the turn's outcome.
type PromptResponse struct {
	StopReason string `json:"stopReason"`
}

// CancelNotification is the session/cancel notification: it cancels the running
// turn and every queued prompt of the session. It carries no response.
type CancelNotification struct {
	SessionID string `json:"sessionId"`
}

// CancelRequestNotification is the $/cancel_request notification, in both
// directions. RequestID is echoed raw because a JSON-RPC id may be a number or a
// string; pigo never invents one.
type CancelRequestNotification struct {
	RequestID json.RawMessage `json:"requestId"`
}

// ---------------------------------------------------------------------------
// Content blocks (spec-acp-osc §3.8)
// ---------------------------------------------------------------------------

// The five content block discriminators.
const (
	ContentTypeText         = "text"
	ContentTypeImage        = "image"
	ContentTypeAudio        = "audio"
	ContentTypeResource     = "resource"
	ContentTypeResourceLink = "resource_link"
)

// ContentBlock is the content union, discriminated by `type`. pigo models it as
// one lenient struct rather than five Go types because the wire shape is the same
// object with different members present:
//
//	{"type":"text","text":"..."}
//	{"type":"image","data":"<base64>","mimeType":"image/png"}
//	{"type":"audio","data":"...","mimeType":"audio/wav"}
//	{"type":"resource","resource":{"uri":"...","mimeType":"text/plain","text":"..."}}
//	{"type":"resource_link","uri":"...","name":"..."}
//
// Audio is declared (schema completeness) but rejected on input: pigo advertises
// promptCapabilities.audio = false (spec §3.8).
type ContentBlock struct {
	Type        string            `json:"type"`
	Text        string            `json:"text,omitempty"`
	Data        string            `json:"data,omitempty"`
	MIMEType    string            `json:"mimeType,omitempty"`
	URI         string            `json:"uri,omitempty"`
	Name        string            `json:"name,omitempty"`
	Title       string            `json:"title,omitempty"`
	Description string            `json:"description,omitempty"`
	Size        *int64            `json:"size,omitempty"`
	Resource    *EmbeddedResource `json:"resource,omitempty"`
}

// EmbeddedResource is the resource carried inside a `resource` content block: an
// inline text or a base64 blob.
type EmbeddedResource struct {
	URI      string `json:"uri"`
	MIMEType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
	Blob     string `json:"blob,omitempty"`
}

// ---------------------------------------------------------------------------
// session/update (spec-acp-osc §3.6)
// ---------------------------------------------------------------------------

// The sessionUpdate discriminators.
const (
	UpdateUserMessageChunk  = "user_message_chunk"
	UpdateAgentMessageChunk = "agent_message_chunk"
	UpdateAgentThoughtChunk = "agent_thought_chunk"
	UpdateToolCall          = "tool_call"
	UpdateToolCallUpdate    = "tool_call_update"
	UpdateCurrentMode       = "current_mode_update"
	UpdateUsage             = "usage_update"
	UpdateNotice            = "notice"
)

// SessionUpdateNotification wraps one update: every session-scoped progress frame
// is this notification shape.
type SessionUpdateNotification struct {
	SessionID string        `json:"sessionId"`
	Update    SessionUpdate `json:"update"`
}

// SessionUpdate is the update union. Each variant is its own struct so one
// variant cannot carry another's fields; the discriminator is the sessionUpdate
// member, and the unexported method makes the union closed.
//
// The union is outbound-only: pigo sends session/update notifications and never
// receives them, so there is no UnmarshalJSON here. To decode a captured
// session/update in a test, decode into the concrete variant.
type SessionUpdate interface{ isSessionUpdate() }

// UserMessageChunkUpdate replays a user message (history only: pigo does not echo
// the live prompt back, the client already shows it). The optional messageId is
// set for replay with a stable ordinal id.
type UserMessageChunkUpdate struct {
	SessionUpdate string       `json:"sessionUpdate"`
	Content       ContentBlock `json:"content"`
	MessageID     string       `json:"messageId,omitempty"`
}

// AgentMessageChunkUpdate is one delta (or a TurnEnd catch-up suffix) of the
// assistant's visible text.
type AgentMessageChunkUpdate struct {
	SessionUpdate string       `json:"sessionUpdate"`
	Content       ContentBlock `json:"content"`
	MessageID     string       `json:"messageId,omitempty"`
}

// AgentThoughtChunkUpdate is one delta of the assistant's reasoning. The runtime
// reports the accumulated value, so the adapter sends only the new suffix.
type AgentThoughtChunkUpdate struct {
	SessionUpdate string       `json:"sessionUpdate"`
	Content       ContentBlock `json:"content"`
	MessageID     string       `json:"messageId,omitempty"`
}

// The tool call kinds (spec §3.6).
const (
	ToolKindRead    = "read"
	ToolKindEdit    = "edit"
	ToolKindDelete  = "delete"
	ToolKindMove    = "move"
	ToolKindSearch  = "search"
	ToolKindExecute = "execute"
	ToolKindThink   = "think"
	ToolKindFetch   = "fetch"
	ToolKindOther   = "other"
)

// The tool call statuses.
const (
	ToolStatusPending    = "pending"
	ToolStatusInProgress = "in_progress"
	ToolStatusCompleted  = "completed"
	ToolStatusFailed     = "failed"
)

// The tool call content discriminators.
const (
	ToolContentTypeContent  = "content"
	ToolContentTypeDiff     = "diff"
	ToolContentTypeTerminal = "terminal"
)

// ToolCallUpdate is the tool card shape shared by tool_call (a full card) and
// tool_call_update (a patch). All fields but toolCallId are optional on an
// update; on a tool_call the adapter fills title and kind.
type ToolCallUpdate struct {
	ToolCallID string             `json:"toolCallId"`
	Title      string             `json:"title,omitempty"`
	Kind       string             `json:"kind,omitempty"`
	Status     string             `json:"status,omitempty"`
	Content    []ToolCallContent  `json:"content,omitempty"`
	Locations  []ToolCallLocation `json:"locations,omitempty"`
	RawInput   json.RawMessage    `json:"rawInput,omitempty"`
	RawOutput  json.RawMessage    `json:"rawOutput,omitempty"`
}

// ToolCallLocation points at a file inside the session's cwd. Line is 1-based.
type ToolCallLocation struct {
	Path string `json:"path"`
	Line *int   `json:"line,omitempty"`
}

// ToolCallContent is the tool result content union, discriminated by `type`:
//
//	{"type":"content","content":{"type":"text","text":"..."}}
//	{"type":"diff","path":"...","oldText":"...","newText":"..."}
//	{"type":"terminal","terminalId":"..."}
//
// Baseline tool results use only the `content` variant (spec §3.6).
type ToolCallContent struct {
	Type       string        `json:"type"`
	Content    *ContentBlock `json:"content,omitempty"`
	Path       string        `json:"path,omitempty"`
	OldText    *string       `json:"oldText,omitempty"`
	NewText    *string       `json:"newText,omitempty"`
	TerminalID string        `json:"terminalId,omitempty"`
}

// ToolCallUpdateNotification is the `tool_call` session/update: it opens a card.
type ToolCallUpdateNotification struct {
	SessionUpdate string `json:"sessionUpdate"`
	ToolCallUpdate
}

// ToolCallPatchNotification is the `tool_call_update` session/update: it patches
// an existing card. Same members, different discriminator.
type ToolCallPatchNotification struct {
	SessionUpdate string `json:"sessionUpdate"`
	ToolCallUpdate
}

// CurrentModeUpdateNotification announces a mode switch (the only update
// session/set_mode and a mode config option produce; config option changes are
// returned in the response instead, spec §3.6).
type CurrentModeUpdateNotification struct {
	SessionUpdate string `json:"sessionUpdate"`
	CurrentModeID string `json:"currentModeId"`
}

// UsageUpdateNotification reports the context budget: used and size are
// non-negative with size > 0, and the adapter sends nothing when the window is
// unknown rather than faking a zero (spec §3.6). The schema's optional `cost` is
// deliberately not modelled — the baseline runtime does not report it.
type UsageUpdateNotification struct {
	SessionUpdate string `json:"sessionUpdate"`
	Used          int64  `json:"used"`
	Size          int64  `json:"size"`
}

// The notice severities the schema defines. pigo only ever sends "warning"
// (spec §3.6) — the constant set exists so a test can pin that the adapter does
// not invent other severities.
const (
	NoticeSeverityInfo    = "info"
	NoticeSeverityWarning = "warning"
	NoticeSeverityError   = "error"
)

// NoticeUpdateNotification carries a harness notice to a client that declared
// clientCapabilities.session.notices. Title must be non-empty (the schema's
// minLength is 1); pigo truncates the notice text and falls back to "Notice".
// There is no description: the adapter does not split the message.
type NoticeUpdateNotification struct {
	SessionUpdate string `json:"sessionUpdate"`
	Severity      string `json:"severity"`
	Title         string `json:"title"`
}

// DefaultNoticeTitle is the fallback title when a notice's text trims to empty
// (the schema requires minLength 1).
const DefaultNoticeTitle = "Notice"

func (UserMessageChunkUpdate) isSessionUpdate()        {}
func (AgentMessageChunkUpdate) isSessionUpdate()       {}
func (AgentThoughtChunkUpdate) isSessionUpdate()       {}
func (ToolCallUpdateNotification) isSessionUpdate()    {}
func (ToolCallPatchNotification) isSessionUpdate()     {}
func (CurrentModeUpdateNotification) isSessionUpdate() {}
func (UsageUpdateNotification) isSessionUpdate()       {}
func (NoticeUpdateNotification) isSessionUpdate()      {}

// ---------------------------------------------------------------------------
// session/request_permission (spec-acp-osc §3.9)
// ---------------------------------------------------------------------------

// The permission option kinds. pigo offers allow_once, allow_always and
// reject_once; reject_always exists in the schema but is never sent — pigo has no
// "never" decision to record (spec §3.9 item 5).
const (
	PermissionAllowOnce    = "allow_once"
	PermissionAllowAlways  = "allow_always"
	PermissionRejectOnce   = "reject_once"
	PermissionRejectAlways = "reject_always"
)

// The permission option ids pigo uses: the kind doubles as the id so a client
// round-trips them unchanged.
const (
	OptionIDAllowOnce   = "allow_once"
	OptionIDAllowAlways = "allow_always"
	OptionIDRejectOnce  = "reject_once"
)

// The outcome discriminators of the nested permission outcome.
const (
	OutcomeSelected  = "selected"
	OutcomeCancelled = "cancelled"
)

// RequestPermissionRequest asks the client to decide a side-effecting tool call.
// The toolCall is the pending card the adapter has already announced with a
// tool_call update; rawInput there is only {"preview": "..."} because
// PermissionRequest.InputPreview is a string, not structured arguments.
type RequestPermissionRequest struct {
	SessionID string             `json:"sessionId"`
	ToolCall  ToolCallUpdate     `json:"toolCall"`
	Options   []PermissionOption `json:"options"`
}

// PermissionOption is one button the client shows.
type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

// RequestPermissionResponse is the nested tagged outcome the schema requires:
//
//	{"outcome":{"outcome":"selected","optionId":"allow_once"}}
//	{"outcome":{"outcome":"cancelled"}}
//
// The flat form ({"outcome":"selected","optionId":"..."}) is not valid ACP and
// fails to decode into this type, which is the fail-closed behaviour the contract
// test pins (spec §3.9).
type RequestPermissionResponse struct {
	Outcome PermissionOutcome `json:"outcome"`
}

// PermissionOutcome is the inner tagged union. For OutcomeSelected, OptionID is
// the chosen option; an unknown or missing optionId is treated as a denial by the
// adapter, never matched loosely by name.
type PermissionOutcome struct {
	Outcome  string `json:"outcome"`
	OptionID string `json:"optionId,omitempty"`
}

// ---------------------------------------------------------------------------
// elicitation/create (spec-acp-osc §3.10)
// ---------------------------------------------------------------------------

// The elicitation modes. pigo only ever sends form.
const (
	ElicitationModeForm = "form"
	ElicitationModeURL  = "url"
)

// The elicitation actions a client may answer with.
const (
	ElicitationActionAccept  = "accept"
	ElicitationActionDecline = "decline"
	ElicitationActionCancel  = "cancel"
)

// The property types the flat form schema uses. pigo emits string (free text and
// single-select) and array (multi-select); the other primitives are declared for
// schema completeness.
const (
	SchemaTypeObject  = "object"
	SchemaTypeString  = "string"
	SchemaTypeNumber  = "number"
	SchemaTypeInteger = "integer"
	SchemaTypeBoolean = "boolean"
	SchemaTypeArray   = "array"
)

// CreateElicitationRequest asks the client to fill a form — pigo's rendering of
// the question tool's AskRequest. SessionID is the session scope, message is the
// visible text (all questions, numbered) and requestedSchema is a flat object of
// primitive properties: q<i> strings with an enum for single-select, q<i> arrays
// of enum strings for multi-select, and a q<i>_text free-text field for an "other"
// answer (spec §3.10).
type CreateElicitationRequest struct {
	SessionID       string            `json:"sessionId,omitempty"`
	Mode            string            `json:"mode"`
	Message         string            `json:"message"`
	RequestedSchema ElicitationSchema `json:"requestedSchema"`
}

// ElicitationSchema is the form's requested schema: an object whose properties are
// flat primitives. Required is omitted — an empty submission is a legal answer and
// the question tool decides what an empty answer means.
type ElicitationSchema struct {
	Type       string                         `json:"type"`
	Properties map[string]ElicitationProperty `json:"properties"`
	Required   []string                       `json:"required,omitempty"`
}

// ElicitationProperty is one form field. Enum is the string single-select list; an
// array property carries Items with its own Enum for multi-select.
type ElicitationProperty struct {
	Type        string               `json:"type"`
	Title       string               `json:"title,omitempty"`
	Description string               `json:"description,omitempty"`
	Enum        []string             `json:"enum,omitempty"`
	Items       *ElicitationProperty `json:"items,omitempty"`
	Default     json.RawMessage      `json:"default,omitempty"`
}

// CreateElicitationResponse is the client's answer. Content holds the form values
// keyed by property name; each value is a JSON string, number, boolean or array of
// strings, kept raw so the adapter can reject a value of the wrong type per field
// rather than losing the distinction here. Content is omitted when the action is
// decline or cancel.
type CreateElicitationResponse struct {
	Action  string                     `json:"action"`
	Content map[string]json.RawMessage `json:"content,omitempty"`
}
