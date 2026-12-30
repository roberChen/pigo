// This file implements sub-agent orchestration (US-027, #45) with an optional
// process-isolation mode (US-019, #135).
//
// A sub-agent is a full agent loop with its own AgentContext (independent system
// prompt, message history and tool set), launched by the parent through a normal
// tool call. The child runs to completion and its final assistant text is fed
// back to the parent as the tool result - so from the parent loop's perspective
// a sub-agent is just another tool.
//
// Two isolation modes are supported, selected by SubAgentSpec.Isolation:
//
//   - Goroutine (default): the child loop runs in-process in a goroutine sharing
//     the parent process, matching the original "single-process goroutine" decision.
//   - Process: the parent spawns a fresh pigo subprocess (pigo --subagent-rpc)
//     and delegates the run over stdio JSON-RPC (reusing internal/jsonrpc). The
//     child runs in a separate process, so a crash or resource leak in the child
//     cannot affect the parent loop; a crash is surfaced as a tool error. The
//     subprocess resolves its own provider from the model/provider passed in the
//     request and inherits the parent environment for credentials.
//
// Because each Execute call spins up an independent run, multiple sub-agents can
// run concurrently (the batch executor already runs parallel tool calls in
// separate goroutines/processes).
package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/compaction"
	"github.com/roberChen/pigo/internal/jsonrpc"
	"github.com/roberChen/pigo/internal/logging"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/redact"
)

// SubAgentIsolation selects how a sub-agent runs relative to its parent.
type SubAgentIsolation int

const (
	// SubAgentIsolationGoroutine runs the child agent loop in-process in a
	// goroutine. This is the default and the original behavior; it changes
	// nothing about how sub-agents previously ran.
	SubAgentIsolationGoroutine SubAgentIsolation = iota
	// SubAgentIsolationProcess runs the child in a fresh pigo subprocess,
	// delegating the run over stdio JSON-RPC. A subprocess crash is surfaced to
	// the parent as a tool error and never affects the parent loop.
	SubAgentIsolationProcess
)

// String returns the wire/config spelling of the isolation mode.
func (i SubAgentIsolation) String() string {
	if i == SubAgentIsolationProcess {
		return "process"
	}
	return "goroutine"
}

// SubAgentProcessConfig configures process-isolated sub-agent execution. It
// carries the serializable provider config the subprocess needs to reconstruct
// the run: the in-process Stream/GetAPIKey functions a goroutine-mode
// NewRunConfig returns cannot cross a process boundary, so the parent forwards
// the model (and optional base URL/protocol) and the subprocess resolves the
// provider itself, inheriting the parent environment for API keys.
type SubAgentProcessConfig struct {
	// Command is the executable to spawn. When empty, os.Executable() (the pigo
	// binary itself) is used so a pigo process spawns another pigo.
	Command string
	// Args are appended to the command after the subagent-rpc flag. Rarely
	// needed; reserved for test doubles or non-standard layouts.
	Args []string
	// Model is the model id the subprocess runs against. Required. When Provider
	// is set, the child resolves that exact provider instead of inferring one
	// from the model id; a custom gateway needs BaseURL/Protocol.
	Model string
	// Provider is the exact registered provider name the child must use. The
	// generic task resolver requires an explicit provider, so forwarding it keeps
	// process isolation on the same gateway (and context budget) as the parent's
	// resolved plan.
	Provider string
	// BaseURL and Protocol override the provider endpoint and wire protocol for
	// custom gateways (Protocol "anthropic"/"openai" forces that wire format).
	// Empty falls back to the same resolution the CLI uses.
	BaseURL  string
	Protocol string
	// ToolNames restricts the subprocess's builtin tool set to the named tools
	// (e.g. a read-only researcher). Empty keeps all builtins. Non-builtin names
	// are ignored: custom/plugin tools cannot cross a process boundary, so a
	// process-isolated child runs with builtins only.
	ToolNames []string
	// ContextWindow, when > 0, overrides the window the subprocess compacts
	// against. It is forwarded to the child because the child resolves its own
	// compaction: a gateway whose real budget differs from the model id's table
	// entry would otherwise compact against the wrong number.
	ContextWindow int
	// Compaction, when non-nil, is the resolved auto-compaction policy the
	// parent would apply to this child. It is forwarded over the RPC so a
	// process child compacts on the same settings as an in-process child; nil
	// lets the subprocess resolve its own policy from its model and window.
	Compaction *compaction.CompactionSettings
	// Env is the child's environment (os/exec form). When nil the child inherits
	// the parent environment, which is how it picks up provider API keys.
	Env []string
	// Dir is the child's working directory; empty means the parent's.
	Dir string
	// Stderr optionally receives the child's stderr. When nil it is discarded.
	Stderr io.Writer
}

// SubAgentRunParams is the JSON-RPC request payload for a process-isolated
// sub-agent run (the "subagent/run" method). It is the wire contract between
// the parent (SubAgentTool in process mode) and the pigo subprocess
// (cmd/pigo --subagent-rpc).
type SubAgentRunParams struct {
	Prompt       string   `json:"prompt"`
	SystemPrompt string   `json:"systemPrompt,omitempty"`
	Model        string   `json:"model"`
	Provider     string   `json:"provider,omitempty"`
	BaseURL      string   `json:"baseUrl,omitempty"`
	Protocol     string   `json:"protocol,omitempty"`
	Tools        []string `json:"tools,omitempty"`
	// ContextWindow, when > 0, overrides the window the child compacts against.
	ContextWindow int `json:"contextWindow,omitempty"`
	// Compaction is the parent's resolved compaction policy. When absent the
	// child resolves its own plan from its model and window.
	Compaction *SubAgentCompactionSettings `json:"compaction,omitempty"`
	// ParentSession is the dispatching conversation's session id. When set, the
	// child persists its own session (parented to it) exactly like a goroutine
	// child does; empty means no backing session.
	ParentSession string `json:"parentSession,omitempty"`
	// SessionID, when set, continues an earlier child session instead of
	// starting a fresh one. It must be a sub-agent session parented to
	// ParentSession and started by Agent.
	SessionID string `json:"sessionId,omitempty"`
	// Agent is the sub-agent name recorded in the child header and checked on
	// continuation.
	Agent string `json:"agent,omitempty"`
	// SessionDir is the parent's session store directory. The child's env is
	// scrubbed of PIGO_HOME, so the parent resolves and forwards it explicitly;
	// empty falls back to the child's default store.
	SessionDir string `json:"sessionDir,omitempty"`

	// RPC v2 correlation/outcome/log fields (subagent dispatch reliability §3.7).
	RPCVersion      int    `json:"rpcVersion,omitempty"`
	OutcomeID       string `json:"outcomeId,omitempty"`
	ToolCallID      string `json:"toolCallId,omitempty"`
	JobID           string `json:"jobId,omitempty"`
	ParentSessionID string `json:"parentSessionId,omitempty"`
	ScopeKind       string `json:"scopeKind,omitempty"`
	ScopeToken      string `json:"scopeToken,omitempty"`
	TimeoutMS       int64  `json:"timeoutMs,omitempty"`
	LogDir          string `json:"logDir,omitempty"`
	LogLevel        string `json:"logLevel,omitempty"`
	TentativeDir    string `json:"tentativeDir,omitempty"`
	InboxDir        string `json:"inboxDir,omitempty"`
	Correlation     string `json:"correlation,omitempty"`
	// AllowedRoots is the parent's explicit whitelist of directories the child
	// may use for logs, tentative outcomes and its session store. The child
	// rejects any path outside these roots (subagent dispatch reliability §3.7).
	AllowedRoots []string `json:"allowedRoots,omitempty"`
}

// SubAgentCompactionSettings is the JSON-RPC form of a compaction policy. It
// mirrors compaction.CompactionSettings field-for-field so the process child can
// apply the exact policy the parent resolved, without depending on config layers
// that may be absent from the child's scrubbed environment.
type SubAgentCompactionSettings struct {
	Enabled          bool    `json:"enabled"`
	ReserveTokens    int     `json:"reserveTokens,omitempty"`
	KeepRecentTokens int     `json:"keepRecentTokens,omitempty"`
	MaxInputTokens   int     `json:"maxInputTokens,omitempty"`
	TriggerFraction  float64 `json:"triggerFraction,omitempty"`
	TriggerTokens    int     `json:"triggerTokens,omitempty"`
	DropsThinking    bool    `json:"dropsThinking,omitempty"`
}

// Settings converts the wire form back to the compaction package's settings.
func (s SubAgentCompactionSettings) Settings() compaction.CompactionSettings {
	return compaction.CompactionSettings{
		Enabled:          s.Enabled,
		ReserveTokens:    s.ReserveTokens,
		KeepRecentTokens: s.KeepRecentTokens,
		MaxInputTokens:   s.MaxInputTokens,
		TriggerFraction:  s.TriggerFraction,
		TriggerTokens:    s.TriggerTokens,
		DropsThinking:    s.DropsThinking,
	}
}

// compactionSettingsFrom converts the compaction package's settings to the
// wire form for forwarding to a process child.
func compactionSettingsFrom(s compaction.CompactionSettings) *SubAgentCompactionSettings {
	return &SubAgentCompactionSettings{
		Enabled:          s.Enabled,
		ReserveTokens:    s.ReserveTokens,
		KeepRecentTokens: s.KeepRecentTokens,
		MaxInputTokens:   s.MaxInputTokens,
		TriggerFraction:  s.TriggerFraction,
		TriggerTokens:    s.TriggerTokens,
		DropsThinking:    s.DropsThinking,
	}
}

// SubAgentRunResult is the JSON-RPC response payload carrying the child's final
// assistant text and, when the child was persisted, its session id so the parent
// can continue that conversation.
type SubAgentRunResult struct {
	Text            string       `json:"text"`
	PartialText     string       `json:"partialText,omitempty"`
	SessionID       string       `json:"sessionId,omitempty"`
	Status          string       `json:"status,omitempty"`
	ErrorClass      string       `json:"errorClass,omitempty"`
	StopReason      string       `json:"stopReason,omitempty"`
	ErrorMessage    string       `json:"errorMessage,omitempty"`
	ErrorCauses     []ErrorCause `json:"errorCauses,omitempty"`
	ReportBytes     int64        `json:"reportBytes,omitempty"`
	ReportTruncated bool         `json:"reportTruncated,omitempty"`
	Durable         bool         `json:"durable,omitempty"`
	LogDir          string       `json:"logDir,omitempty"`
	LogPath         string       `json:"logPath,omitempty"`
	SessionPath     string       `json:"sessionPath,omitempty"`
	StderrTail      string       `json:"stderrTail,omitempty"`
	ChildPID        int          `json:"childPid,omitempty"`
	Command         string       `json:"command,omitempty"`
	ExitCode        *int         `json:"exitCode,omitempty"`
	Signal          string       `json:"signal,omitempty"`
	RPCErrorCode    int          `json:"rpcErrorCode,omitempty"`
}

// SubAgentRPCMethod is the JSON-RPC method name the parent calls on the
// subprocess: "subagent/run".
const SubAgentRPCMethod = "subagent/run"

// SubAgentRPCFlag is the command-line flag the parent launches the pigo
// subprocess with so it enters the sub-agent RPC server mode: "--subagent-rpc".
const SubAgentRPCFlag = "--subagent-rpc"

// SubAgentAllowedRootsEnv carries the parent's trusted path whitelist to a
// process child. It is supplied by the parent's environment, not by the RPC
// request, so a request cannot authorize its own arbitrary paths.
const SubAgentAllowedRootsEnv = "PIGO_SUBAGENT_ALLOWED_ROOTS"

// SubAgentSpec declares a spawnable sub-agent: its identity (surfaced to the
// model as a tool), the system prompt and tools its child context runs with,
// and a factory for the child's run configuration (provider stream, batch
// registry, hooks). The factory is called once per spawn so each child gets an
// independent RunConfig; NewRunConfig must wire a ToolRegistry consistent with
// Tools. It is used by goroutine mode; process mode uses Process instead (the
// subprocess builds its own RunConfig from the serializable provider config).
type SubAgentSpec struct {
	// Name is the tool name the parent invokes to spawn this sub-agent.
	Name string
	// Description is injected into the parent's tool list / capability list so
	// the model knows when to delegate.
	Description string
	// SystemPrompt seeds the child context's system prompt. When empty the child
	// runs with no system prompt.
	SystemPrompt string
	// Tools is the child's independent tool set. It may differ from the parent's
	// (e.g. a read-only researcher sub-agent) and may be empty. In goroutine
	// mode these exact tools run in-process; in process mode only the tools'
	// NAMES are forwarded (the subprocess rebuilds builtins by name).
	Tools []agentcore.AgentTool
	// NewRunConfig builds the loop configuration for one child run in goroutine
	// mode. It is called per spawn; the returned config's Batch registry should
	// contain Tools. Ignored in process mode (the subprocess resolves its own).
	NewRunConfig func() RunConfig
	// Isolation selects goroutine (default) vs process execution. Zero value is
	// goroutine, preserving the original behavior.
	Isolation SubAgentIsolation
	// Process configures process-isolated execution. Required when Isolation is
	// SubAgentIsolationProcess; ignored otherwise.
	Process SubAgentProcessConfig
	// Schema, when non-empty, overrides the default single-prompt argument schema
	// advertised to the model. The generic task tool uses this to also accept an
	// optional description; a nil/empty Schema keeps the original prompt-only
	// schema so existing specs are unaffected.
	Schema json.RawMessage
	// Sem, when non-nil, is a shared buffered channel used as a concurrency
	// semaphore for goroutine-mode runs: executeGoroutine acquires a slot before
	// spawning the child and releases it when the child settles. A full channel
	// blocks (queues) the acquire rather than erroring. nil disables limiting, so
	// existing sub-agent specs run unbounded exactly as before.
	Sem chan struct{}
	// ThinkingLevel, when non-empty, overrides the reasoning effort for this
	// agent's children (otherwise the run config's level applies).
	ThinkingLevel agentcore.ThinkingLevel
	// Timeout, when > 0, bounds one child run. A child that exceeds it is
	// cancelled and the call returns an error result, so a runaway sub-agent
	// cannot hold the parent turn forever.
	Timeout time.Duration
	// Jobs, when non-nil, enables async dispatch for this agent: a call with
	// `mode: "async"` starts the run as a job and returns at once, and the job's
	// report is delivered as a follow-up user turn. Nil means async calls are
	// rejected with an explanatory error.
	Jobs *SubAgentJobs
	// Resolve, when non-nil, turns a call's per-call overrides into the spec that
	// run actually uses, which is what lets one generic tool dispatch children
	// configured at call time (model, prompt, tools, context window, timeout,
	// isolation) or start from a named configured agent. It is called once per
	// dispatch, after argument validation and before any work starts, so a bad
	// override fails the call without spending a provider request. Nil means the
	// spec is fixed: a fixed sub-agent (one tool per configured agent) ignores the
	// override fields entirely.
	Resolve func(SubAgentOverrides) (SubAgentSpec, error)
	// HooksTrust, when non-nil, is the late-bound hook-trust cell a host fills
	// after tool assembly: a child whose definition inherits hooks consults it on
	// every spawn so session-level trust changes reach inherited project hooks
	// without rebuilding the tool set (nil falls back to the static value).
	HooksTrust *HooksTrustCell
}

// subAgentArgs is the JSON argument shape for a sub-agent tool call: a
// free-form prompt describing the delegated task, an explicit sync/async mode,
// plus an optional short description used for status display (accepted by the
// generic task tool; ignored by prompt-only specs).
type subAgentArgs struct {
	Prompt      string `json:"prompt"`
	Description string `json:"description,omitempty"`
	// SessionID continues an earlier run of the same sub-agent (the id its result
	// reported). It must belong to this conversation and this agent.
	SessionID string `json:"session_id,omitempty"`
	// Mode says how this dispatch relates to the parent turn: sync blocks for the
	// report, async returns a job handle. It is required - there is no default,
	// because "waited or not" changes how the model must collect the result.
	Mode string `json:"mode,omitempty"`

	// The fields below configure the child for this call. They are only honoured
	// by a spec that wires Resolve (the generic task tool); a fixed sub-agent
	// ignores them rather than silently changing the definition it was built from.
	// Agent names a configured sub-agent to start from, whose attributes the other
	// fields then override.
	Agent         string   `json:"agent,omitempty"`
	Model         string   `json:"model,omitempty"`
	Provider      string   `json:"provider,omitempty"`
	SystemPrompt  string   `json:"system_prompt,omitempty"`
	Tools         []string `json:"tools,omitempty"`
	ThinkingLevel string   `json:"thinking_level,omitempty"`
	ContextWindow int      `json:"context_window,omitempty"`
	Timeout       int      `json:"timeout,omitempty"`
	Isolation     string   `json:"isolation,omitempty"`
}

// SubAgentOverrides is the per-call configuration of a sub-agent, decoded from
// the arguments by a spec that wires Resolve. Empty fields keep the base spec's
// values at the runtime seam; the generic task resolver additionally requires
// Provider and Model on every call so no target is guessed or silently inherited.
type SubAgentOverrides struct {
	// Agent names a configured sub-agent to start from. Its attributes become the
	// base the remaining fields override. Resolution of the name is the caller's
	// (the run assembly knows the configured agents); an unknown name is an error
	// so a typo cannot silently fall back to a generic child.
	Agent string
	// Model runs the child against this model instead of the spec's (and, when
	// Agent is set, instead of that agent's). The generic task resolver requires
	// a full model id here; named agent definitions may still resolve their own.
	Model string
	// Provider names the exact registered provider that serves Model. The
	// generic task resolver requires it; a named agent definition may omit it and
	// let its model id infer the provider.
	Provider string
	// SystemPrompt replaces the child's instructions. It is the agent's prompt,
	// not the task: the task still arrives in Prompt.
	SystemPrompt string
	// Tools is the child's built-in tool allow list. It replaces the spec's set.
	Tools []string
	// ThinkingLevel overrides the child's reasoning effort.
	ThinkingLevel string
	// ContextWindow overrides the window the child's auto-compaction measures
	// against, in tokens. 0 means the model's resolved window. It is a plain
	// number here because compaction is resolved by the caller, not the loop.
	ContextWindow int
	// Timeout bounds one child run. 0 means the spec's timeout.
	Timeout time.Duration
	// Isolation selects goroutine or process execution for this call.
	Isolation string
	// SessionID is the child session this call continues, if any. Resolvers that
	// carry per-call configuration read it to keep a continuation on the same
	// agent: a child session is bound to the name it was started under, so the
	// name has to be recovered when the call does not repeat it.
	SessionID string
}

// overrides projects the argument struct onto SubAgentOverrides.
func (a subAgentArgs) overrides() SubAgentOverrides {
	return SubAgentOverrides{
		Agent:         strings.TrimSpace(a.Agent),
		Model:         strings.TrimSpace(a.Model),
		Provider:      strings.TrimSpace(a.Provider),
		SystemPrompt:  a.SystemPrompt,
		Tools:         a.Tools,
		ThinkingLevel: strings.TrimSpace(a.ThinkingLevel),
		ContextWindow: a.ContextWindow,
		Timeout:       time.Duration(a.Timeout) * time.Second,
		Isolation:     strings.TrimSpace(a.Isolation),
		SessionID:     strings.TrimSpace(a.SessionID),
	}
}

// Dispatch modes for a sub-agent call. The model must name one explicitly: a
// default would silently pick a collection strategy (block, or poll a job id the
// model was never told to expect) on the model's behalf.
const (
	// SubAgentModeSync runs the child inside the tool call and returns its report
	// when the call settles. Several sync calls in one assistant message still run
	// in parallel and are awaited together by the batch executor.
	SubAgentModeSync = "sync"
	// SubAgentModeAsync starts the child on its own goroutine and returns a job id
	// at once; the report arrives as a follow-up turn and can be collected with
	// task_output (job_id/job_ids + wait, or wait_all).
	SubAgentModeAsync = "async"
)

// parseSubAgentMode validates the required `mode` argument. An omitted mode is an
// error rather than a default; the message names both accepted values so the model
// can correct itself in one retry.
func parseSubAgentMode(toolName, raw string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(raw))
	switch mode {
	case SubAgentModeSync, SubAgentModeAsync:
		return mode, nil
	case "":
		return "", fmt.Errorf("sub-agent %q: mode is required: pass %q to block until the sub-agent's report is returned, "+
			"or %q to get a job id immediately and collect it later with task_output", toolName, SubAgentModeSync, SubAgentModeAsync)
	default:
		return "", fmt.Errorf("sub-agent %q: unknown mode %q (use %q or %q)", toolName, raw, SubAgentModeSync, SubAgentModeAsync)
	}
}

// subAgentSchema is the JSON Schema validating a sub-agent invocation. `mode` is
// required so every dispatch states whether it is synchronous or asynchronous.
var subAgentSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "prompt": {
      "type": "string",
      "description": "The task for the sub-agent to perform, described in full since the sub-agent runs with a fresh context."
    },
    "mode": {
      "type": "string",
      "enum": ["sync", "async"],
      "description": "Required. \"sync\" runs the sub-agent inside this tool call and returns its report when it finishes; several sync calls in one message run in parallel and are awaited together. \"async\" starts it in the background and returns a job id immediately - collect the result with task_output (job_id or job_ids with wait, or wait_all)."
    },
    "session_id": {
      "type": "string",
      "description": "Optional: continue an earlier run of this sub-agent by passing the session id its result reported, instead of starting from a fresh context."
    }
  },
  "required": ["prompt", "mode"],
  "additionalProperties": false
}`)

// HooksTrustCell is a late-bound hook-trust provider shared by a sub-agent tool
// and the run factory its spec builds. The host that owns the session decides
// hook trust (sessionTrusted || persisted Trusted) and installs it after the
// tool set was assembled, so a child whose definition inherits hooks resolves
// project hooks with the same trust the parent session uses. A nil or unset
// cell falls back to the static construction-time value.
type HooksTrustCell struct {
	mu sync.RWMutex
	fn func() bool
}

// NewHooksTrustCell returns an unset cell.
func NewHooksTrustCell() *HooksTrustCell { return &HooksTrustCell{} }

// Fn returns the installed provider, or nil when unset.
func (c *HooksTrustCell) Fn() func() bool {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.fn
}

// Set installs fn as the hook-trust provider. A nil provider clears it.
func (c *HooksTrustCell) Set(fn func() bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.fn = fn
	c.mu.Unlock()
}

// authorizeCell is a late-bound permission gate shared by a sub-agent tool and
// any copy made by WithResolve. The host that owns the session creates the gate
// only after the tool set has been assembled, so the tool holds a cell the
// driver can fill in later (spec-host-standard-interface §3.3 item 3) instead of
// a value captured at construction.
type authorizeCell struct {
	mu sync.RWMutex
	fn agentcore.AuthorizeToolCallFunc
}

func (c *authorizeCell) get() agentcore.AuthorizeToolCallFunc {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.fn
}

func (c *authorizeCell) set(fn agentcore.AuthorizeToolCallFunc) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.fn = fn
	c.mu.Unlock()
}

// SubAgentTool adapts a SubAgentSpec into an AgentTool. Executing it spawns a
// child agent run (in a goroutine or a subprocess, per Isolation) and returns
// the child's final text.
type SubAgentTool struct {
	spec SubAgentSpec
	// processCall, when non-nil, overrides the default subprocess transport for
	// process-isolated mode. Tests inject a fake to exercise the process-mode
	// logic (params shaping, crash-as-error, result forwarding) without building
	// a real binary; production leaves it nil so Execute uses defaultProcessCall.
	processCall func(ctx context.Context, cfg SubAgentProcessConfig, params SubAgentRunParams) (SubAgentRunResult, error)
	// authorize is the late-bound parent permission gate; see authorizeCell.
	authorize *authorizeCell
}

// SetAuthorize installs fn as this sub-agent tool's permission gate. Every
// goroutine-mode child run built afterwards applies it to the child RunConfig
// (over its factory's own value), so the child's side-effect tool calls pass
// through the same session grant and Approver as the parent. It is the
// late-binding counterpart to the agentBuildContext.authorize field: a host that
// creates its gate after tool assembly calls this to inherit it.
//
// The cell is allocated at construction, so installing a gate swaps only the
// function inside it and never mutates the tool's pointer field; a child goroutine
// reading the cell concurrently is safe, and a WithResolve copy shares the cell.
func (t *SubAgentTool) SetAuthorize(fn agentcore.AuthorizeToolCallFunc) {
	t.authorize.set(fn)
}

// CopyAuthorizeFrom shares src's late-bound permission gate cell with t. It is
// used by private tool-view clones (for example /btw) so a cloned sub-agent tool
// keeps the same session authorization checks as the original.
func (t *SubAgentTool) CopyAuthorizeFrom(src *SubAgentTool) {
	if t == nil || src == nil {
		return
	}
	if src.authorize != nil {
		t.authorize = src.authorize
	}
}

// SetHooksTrusted installs fn as this sub-agent tool's late-bound hook-trust
// provider. The factory the spec builds asks the cell for the current trust on
// every spawn, so a host that changes session trust (/trust once, /trust off,
// ClearSessionGrants) is observed by the next child hook resolution without
// rebuilding the tool set.
func (t *SubAgentTool) SetHooksTrusted(fn func() bool) {
	if t.spec.HooksTrust != nil {
		t.spec.HooksTrust.Set(fn)
	}
}

// HooksTrustCell returns the tool's late-bound hook-trust cell so a resolver
// that builds per-call specs can share it with the closure it creates.
func (t *SubAgentTool) HooksTrustCell() *HooksTrustCell { return t.spec.HooksTrust }

// SetHooksTrustCell replaces the tool's hook-trust cell with cell. It is for the
// assembly that owns the cell (and shares it with its spawn factories) so every
// sub-agent tool, the generic task tool included, consults the same live
// provider.
func (t *SubAgentTool) SetHooksTrustCell(cell *HooksTrustCell) {
	if cell != nil {
		t.spec.HooksTrust = cell
	}
}

// NewSubAgentTool builds a sub-agent tool from a spec. In goroutine mode
// NewRunConfig is required (it supplies the provider stream that drives the
// child); in process mode Process.Model is required instead.
func NewSubAgentTool(spec SubAgentSpec) *SubAgentTool {
	if spec.HooksTrust == nil {
		spec.HooksTrust = NewHooksTrustCell()
	}
	return &SubAgentTool{spec: spec, authorize: &authorizeCell{}}
}

// WithResolve returns a copy of the tool whose per-call overrides are resolved by
// fn. It is how a generic tool (the task tool) gains call-time configuration
// without changing the fixed sub-agent constructor: the receiver keeps its name,
// description, schema, concurrency slot and job registry, and only the child
// configuration becomes per-call. The receiver is not modified, so a template tool
// can be shared and specialized.
func (t *SubAgentTool) WithResolve(fn func(SubAgentOverrides) (SubAgentSpec, error)) *SubAgentTool {
	clone := *t
	clone.spec.Resolve = fn
	return &clone
}

func (t *SubAgentTool) Name() string { return t.spec.Name }

// Spec returns the spec the tool was built from. It is read-only metadata for
// callers that need to reason about a registered sub-agent (tool wiring, listings,
// and tests); mutating the returned value does not affect the tool.
func (t *SubAgentTool) Spec() SubAgentSpec { return t.spec }

func (t *SubAgentTool) Description() string { return t.spec.Description }

func (t *SubAgentTool) Schema() json.RawMessage {
	if len(t.spec.Schema) > 0 {
		return t.spec.Schema
	}
	return subAgentSchema
}

// ExecutionMode is parallel: independent sub-agents may run concurrently, since
// each spawns its own context and run (goroutine or process) with no shared
// mutable state.
func (t *SubAgentTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}

// Retryable implements agentcore.ToolRetryPolicy. A task dispatch must never be
// retried by the agenttool executor: a retry would start a second child and leave
// the first one invisible to the parent that is waiting on this call.
func (t *SubAgentTool) Retryable() bool { return false }

// Execute spawns the child agent run and waits for it (sync mode) or starts it as
// a background job (async mode). The required `mode` argument makes that choice
// explicit on every call. In sync mode it blocks until the child settles and
// returns its final assistant text as the tool result. The parent's ctx governs
// synchronous children. Async goroutine children are detached from the answer's
// cancellation and remain owned by their session job registry.
func (t *SubAgentTool) Execute(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	id = agentcore.CanonicalSubAgentID(id)
	if !agentcore.ValidSubAgentTranscriptID(id) {
		return agentcore.AgentToolResult{}, fmt.Errorf("sub-agent %q: target id is too long", t.spec.Name)
	}
	// Goroutine mode requires NewRunConfig (it supplies the in-process provider
	// stream). Process mode does not - the subprocess resolves its own provider
	// from Process.Model - so the check is guarded to goroutine mode. This
	// preserves the original precedence (nil NewRunConfig reported before an
	// empty prompt) for the unchanged goroutine path. A spec with Resolve is
	// exempt: its real configuration is only known once the call is decoded.
	if t.spec.Resolve == nil && t.spec.Isolation != SubAgentIsolationProcess && t.spec.NewRunConfig == nil {
		return agentcore.AgentToolResult{}, fmt.Errorf("sub-agent %q: no run configuration", t.spec.Name)
	}
	var a subAgentArgs
	if len(args) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return agentcore.AgentToolResult{}, fmt.Errorf("sub-agent %q: decode args: %w", t.spec.Name, err)
		}
	}
	if a.Prompt == "" {
		return agentcore.AgentToolResult{}, fmt.Errorf("sub-agent %q: empty prompt", t.spec.Name)
	}
	// The dispatch mode is never inferred. A call without one is rejected here as
	// well as by the schema, because Execute is also reachable without registry
	// validation (direct callers, tests).
	mode, err := parseSubAgentMode(t.spec.Name, a.Mode)
	if err != nil {
		return agentcore.AgentToolResult{}, err
	}
	// Resolve the spec this call runs with. A fixed sub-agent returns its own; a
	// generic one folds the call's overrides (and the named agent it starts from)
	// into a complete configuration. Doing it here, before any work starts, means
	// a bad override fails the call without spending a provider request.
	spec, err := t.specFor(a)
	if err != nil {
		return agentcore.AgentToolResult{}, err
	}
	if spec.Isolation != SubAgentIsolationProcess && spec.NewRunConfig == nil {
		return agentcore.AgentToolResult{}, fmt.Errorf("sub-agent %q: no run configuration", spec.Name)
	}
	log := logging.Resolve(ctx).With("component", "subagent.dispatch")
	log.Info("subagent dispatch", "agent", spec.Name, "tool_call_id", id, "mode", string(mode), "isolation", spec.Isolation.String(), "parent_session_id", agentcore.SessionIDFromContext(ctx), "prompt_bytes", len(a.Prompt))

	if spec.Isolation == SubAgentIsolationProcess {
		if mode == SubAgentModeAsync {
			return agentcore.AgentToolResult{}, fmt.Errorf("sub-agent %q: async mode is not supported in process isolation; use mode %q", spec.Name, SubAgentModeSync)
		}
		runHandle := t.beginRun(spec, id, a.Description, mode, SubAgentIsolationProcess)
		if runHandle != nil {
			if rerr := runHandle.Err(); rerr != nil {
				return agentcore.AgentToolResult{}, rerr
			}
		}
		defer runHandle.Finish("")
		// Process mode returns only the child's final text (the JSON-RPC protocol
		// does not stream partial updates), so onUpdate is intentionally not
		// forwarded here; a caller supplying a sink gets no deltas in this mode.
		// Continuation works the same way as goroutine mode: the child opens its
		// own session from the id and stays on the same parent/agent.
		return t.executeProcess(ctx, spec, id, a.Prompt, a.SessionID)
	}
	if mode == SubAgentModeAsync {
		return t.startBackground(ctx, spec, id, a.Prompt, a.Description, a.SessionID)
	}
	runHandle := t.beginRun(spec, id, a.Description, mode, SubAgentIsolationGoroutine)
	if runHandle != nil {
		if rerr := runHandle.Err(); rerr != nil {
			return agentcore.AgentToolResult{}, rerr
		}
	}
	defer runHandle.Finish("")
	return t.executeGoroutine(ctx, spec, id, a.Prompt, a.Description, a.SessionID, onUpdate)
}

// specFor resolves the spec one call runs with. Without a Resolve seam the tool's
// own spec is used as-is, which is the fixed sub-agent path (one tool per
// configured agent). With a seam, the resolver supplies the configuration and the
// tool fills in what belongs to the tool rather than to the child: its name, its
// concurrency slot and the shared job registry — so a per-call spec cannot opt out
// of the run-wide limits.
func (t *SubAgentTool) specFor(a subAgentArgs) (SubAgentSpec, error) {
	if t.spec.Resolve == nil {
		return t.spec, nil
	}
	spec, err := t.spec.Resolve(a.overrides())
	if err != nil {
		return SubAgentSpec{}, fmt.Errorf("sub-agent %q: %w", t.spec.Name, err)
	}
	if spec.Name == "" {
		spec.Name = t.spec.Name
	}
	if spec.Sem == nil {
		spec.Sem = t.spec.Sem
	}
	if spec.Jobs == nil {
		spec.Jobs = t.spec.Jobs
	}
	// The hook-trust cell belongs to the tool: a resolved spec inherits the
	// tool's cell (and thus a host-installed live trust provider) unless the
	// resolver supplied its own.
	if spec.HooksTrust == nil {
		spec.HooksTrust = t.spec.HooksTrust
	}
	// A resolver configures the child; the generic instructions are the tool's.
	// Leaving them to the tool means a resolver that starts from an inline
	// configuration does not have to know the generic sub-agent prompt.
	if spec.SystemPrompt == "" {
		spec.SystemPrompt = t.spec.SystemPrompt
	}
	return spec, nil
}

// beginRun publishes the foreground child in the live registry before the run
// can block on a semaphore or open its child session. A nil registry returns a
// harmless handle.
func (t *SubAgentTool) beginRun(spec SubAgentSpec, id, description, mode string, isolation SubAgentIsolation) *SubAgentRunHandle {
	if spec.Jobs == nil {
		return nil
	}
	return spec.Jobs.BeginRun(SubAgentRunInfo{
		ID: id, Agent: spec.Name, Description: description,
		Mode: mode, Isolation: isolation.String(), State: "running", StartedAt: time.Now(),
	})
}

// executeGoroutine runs the child agent loop in-process and returns its final
// text. This is the default mode and the original sub-agent behavior.
//
// id is the parent tool call's id and description is the (optional) task
// description; both are threaded onto any SubAgentProgressEvent emitted for this
// run so a consumer can key status by the parent task call. When the parent loop
// injected a run-level progress emitter into ctx (WithProgressEmitter), the
// child's tool-execution / turn boundaries are translated into
// SubAgentProgressEvent and surfaced up the parent stream; when no emitter is
// present (e.g. the tool is called directly in a unit test) progress reporting is
// silently skipped.
func (t *SubAgentTool) executeGoroutine(ctx context.Context, spec SubAgentSpec, id, prompt, description, continueID string, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	started := time.Now()
	text, sessionID, err := t.runChild(ctx, spec, id, prompt, description, continueID, onUpdate, nil)
	if err != nil {
		outcome := newSubAgentOutcome(ctx, spec, SubAgentRunInfo{
			ID: id, Description: description, Agent: spec.Name, Mode: SubAgentModeSync, Isolation: SubAgentIsolationGoroutine.String(),
			StartedAt: started,
		}, "", text, sessionID, err)
		rerr := t.recordForegroundOutcome(ctx, spec, outcome, id)
		logging.Resolve(ctx).With("component", "subagent.dispatch").Error("subagent outcome", "agent", spec.Name, "tool_call_id", id, "outcome_id", outcome.OutcomeID, "status", outcome.Status, "error_class", outcome.ErrorClass, "child_session_id", sessionID, "error", err)
		return agentcore.AgentToolResult{}, markFailureReservation(outcomeFailureResult(outcome, err), rerr)
	}
	outcome := newSubAgentOutcome(ctx, spec, SubAgentRunInfo{
		ID: id, Description: description, Agent: spec.Name, Mode: SubAgentModeSync, Isolation: SubAgentIsolationGoroutine.String(),
		StartedAt: started,
	}, "", text, sessionID, nil)
	rerr := t.recordForegroundOutcome(ctx, spec, outcome, id)
	logging.Resolve(ctx).With("component", "subagent.dispatch").Info("subagent outcome", "agent", spec.Name, "tool_call_id", id, "outcome_id", outcome.OutcomeID, "status", outcome.Status, "child_session_id", sessionID, "duration_ms", outcome.DurationMS)
	m := outcomeDetails(outcome)
	if sessionID != "" {
		m["sessionId"] = sessionID
	}
	m["agent"] = spec.Name
	report := text
	if outcome.Report != "" {
		report = outcome.Report
	}
	if spec.Jobs != nil && outcome.PersistError != "" &&
		!strings.Contains(outcome.PersistError, "no sub-agent job registry") &&
		!strings.Contains(outcome.PersistError, "no parent session") {
		report += "\n\n[warning: sub-agent outcome was kept in memory only (not crash-durable): " + redact.Redact(outcome.PersistError) + "]"
	}
	res := agentcore.AgentToolResult{
		Content: agentcore.ContentList{agentcore.NewTextContent(redact.Redact(report))},
		Details: m, OutcomeIDs: []string{outcome.OutcomeID},
	}
	if rerr != nil {
		res = markReservationFailure(res, rerr)
	}
	return res, nil
}

// recordForegroundOutcome persists a terminal foreground outcome (when a job
// registry exists) and reserves its delivery lease for the returning tool
// result. The lease is acknowledged by OnToolResultsAppended and committed once
// the parent session persists the ToolResultMessage.
func (t *SubAgentTool) recordForegroundOutcome(ctx context.Context, spec SubAgentSpec, outcome *SubAgentOutcome, callID string) error {
	if spec.Jobs == nil {
		outcome.Durable = false
		outcome.PersistError = "no sub-agent job registry"
		return nil
	}
	outcome = normalizeOutcome(outcome)
	spec.Jobs.recordOutcome(ctx, outcome)
	leases, err := spec.Jobs.ReserveOutcomes([]string{outcome.OutcomeID}, callID, callID)
	if err != nil {
		logging.Resolve(ctx).With("component", "subagent.dispatch").Warn("reserve sync outcome failed", "outcome_id", outcome.OutcomeID, "tool_call_id", callID, "error", err)
		return err
	}
	if len(leases) == 0 || leases[0].LeaseToken == "" {
		return fmt.Errorf("outcome %s already delivered or not reservable", outcome.OutcomeID)
	}
	return nil
}

// reservationWarningResult makes a tool result explicit when its outcome lease
// could not be reserved: the content is preserved, but OutcomeIDs are cleared so
// the parent will not commit an unleased outcome and IsError is set.
func markReservationFailure(res agentcore.AgentToolResult, err error) agentcore.AgentToolResult {
	if err == nil {
		return res
	}
	res.OutcomeIDs = nil
	res.IsError = true
	warn := "\n\n[warning: outcome delivery reservation failed: " + redact.Redact(err.Error()) + "]"
	res.Content = append(res.Content, agentcore.NewTextContent(warn))
	if res.Details == nil {
		res.Details = map[string]any{}
	}
	if m, ok := res.Details.(map[string]any); ok {
		m["deliveryError"] = redact.Redact(err.Error())
	}
	return res
}

func markFailureReservation(res error, rerr error) error {
	if rerr == nil {
		return res
	}
	f, ok := res.(*subAgentToolFailure)
	if !ok || f == nil {
		return res
	}
	f.result = markReservationFailure(f.result, rerr)
	f.err = fmt.Errorf("%w (outcome reservation failed: %v)", f.err, rerr)
	return f
}

// startBackground launches the child run as a background job and returns at once
// with the job id. The report is delivered later as a follow-up user turn (see
// SubAgentJobs.FollowUpMessages) and can be collected explicitly with task_output.
// The job belongs to the session registry: interrupting the foreground answer
// does not cancel it; session shutdown still does.
func (t *SubAgentTool) startBackground(ctx context.Context, spec SubAgentSpec, parentCallID, prompt, description, continueID string) (agentcore.AgentToolResult, error) {
	if spec.Jobs == nil {
		return agentcore.AgentToolResult{}, fmt.Errorf("sub-agent %q: mode %q is not configured for this run (no job registry wired)", spec.Name, SubAgentModeAsync)
	}
	releaseCall, err := spec.Jobs.reserveToolCall(parentCallID)
	if err != nil {
		return agentcore.AgentToolResult{}, err
	}
	jobCtx, cleanup := spec.Jobs.detach(ctx)
	job := spec.Jobs.Start(spec.Name, description, prompt, jobCtx, func(jctx context.Context, jobID string) (string, string, error) {
		defer cleanup()
		runHandle := spec.Jobs.BeginRun(SubAgentRunInfo{
			ID: jobID, Agent: spec.Name, Description: description, Mode: SubAgentModeAsync,
			Isolation: SubAgentIsolationGoroutine.String(), State: "running", StartedAt: time.Now(),
		})
		defer runHandle.Finish("")
		if rerr := runHandle.Err(); rerr != nil {
			return "", "", rerr
		}
		job, _ := spec.Jobs.Get(jobID)
		// Progress events carry the JOB id (not the finished tool call) so the
		// status panel can show a background child after its launch returned.
		return t.runChild(jctx, spec, jobID, prompt, description, continueID, nil, job)
	}, releaseCall)
	text := fmt.Sprintf("Started sub-agent %q in the background (mode: async) as %s.\n"+
		"It keeps running while you continue; its report is also delivered as a follow-up message when it finishes.\n"+
		"Collect it with task_output: job_id %q (wait true to block), or job_ids with wait to await a batch, or wait_all for every running job.", t.spec.Name, job.ID(), job.ID())
	return agentcore.AgentToolResult{
		Content: agentcore.ContentList{agentcore.NewTextContent(text)},
		Details: map[string]any{"jobId": job.ID(), "agent": t.spec.Name, "mode": SubAgentModeAsync},
	}, nil
}

// runChild executes one child agent run to completion and returns its report, its
// persisted session id ("" when the run has no backing session) and any error. It
// is shared by the synchronous path and background jobs; emitID keys the progress
// events (the parent tool call id, or the job id for a background child) and
// job, when non-nil, receives the same immutable digest for session-lifetime
// observation after the foreground event stream has closed.
func (t *SubAgentTool) runChild(ctx context.Context, spec SubAgentSpec, emitID, prompt, description, continueID string, onUpdate agentcore.ToolUpdateFunc, job *subAgentJob) (text string, sessionID string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%w: %v\n%s", ErrSubAgentPanic, r, trimUTF8(string(debug.Stack()), MaxOutcomeStackBytes))
			logging.Resolve(ctx).With("component", "subagent.run", "agent", spec.Name, "run_id", emitID).Error("subagent panic", "panic", fmt.Sprint(r))
		}
	}()
	// Capture the caller's ctx and the run-level progress emitter BEFORE the
	// per-agent timeout narrows ctx: the terminal SubAgentEndEvent must reach the
	// parent stream even when the child was cut short by its own timeout (a
	// timeout-cancelled ctx would drop the emit and strand the status row).
	startedRun := time.Now()
	log := logging.Resolve(ctx).With("component", "subagent.run", "agent", spec.Name, "run_id", emitID)
	log.Info("subagent run start", "parent_session_id", agentcore.SessionIDFromContext(ctx), "prompt_bytes", len(prompt))
	defer func() {
		attrs := []any{"duration_ms", time.Since(startedRun).Milliseconds()}
		if err != nil {
			attrs = append(attrs, "status", "failed", "error", err)
		} else if ctx.Err() != nil {
			attrs = append(attrs, "status", "cancelled", "error", context.Cause(ctx))
		} else {
			attrs = append(attrs, "status", "done")
		}
		log.Info("subagent run end", attrs...)
	}()
	emitCtx := ctx
	parentEmit := agentcore.ProgressEmitterFromContext(ctx)
	if parentEmit != nil {
		defer func() {
			_ = parentEmit(emitCtx, agentcore.SubAgentEndEvent{ToolCallID: emitID})
		}()
	}
	// Concurrency guard: when a shared semaphore is configured, acquire a slot
	// before spawning the child and release it via defer so a panic or error
	// still frees the slot. A full channel blocks (queues) the acquire; a
	// cancelled parent ctx abandons the wait instead of blocking forever.
	if spec.Sem != nil {
		logging.Resolve(ctx).With("component", "subagent.run", "agent", spec.Name, "run_id", emitID).Debug("subagent waiting for concurrency slot")
		select {
		case spec.Sem <- struct{}{}:
			defer func() { <-spec.Sem }()
			logging.Resolve(ctx).With("component", "subagent.run", "agent", spec.Name, "run_id", emitID).Debug("subagent acquired concurrency slot")
		case <-ctx.Done():
			logging.Resolve(ctx).With("component", "subagent.run", "agent", spec.Name, "run_id", emitID).Info("subagent cancelled while queued", "error", ctx.Err())
			return "", "", ctx.Err()
		}
	}
	runCfg := spec.NewRunConfig()
	// Inherit the parent session's permission gate (spec-host-standard-interface
	// §3.3 item 3). A cell set by the host after tool assembly wins over whatever
	// the factory captured, so a goroutine child's side-effect tool calls go
	// through the same session grant and Approver as the parent.
	if auth := t.authorize.get(); auth != nil {
		runCfg.Batch.ToolExecutorConfig.AuthorizeToolCall = auth
	}
	if spec.ThinkingLevel != "" {
		runCfg.ThinkingLevel = spec.ThinkingLevel
	}
	// A per-agent timeout bounds one run: the child is cancelled when it trips, so
	// a runaway delegation cannot hold the parent turn forever.
	if spec.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, spec.Timeout, ErrSubAgentTimeout)
		defer cancel()
	}
	// Advertise the child's tools to the model. A spec may pin an explicit set
	// (spec.Tools); otherwise fall back to the run config's registry — the tools
	// the executor can actually run — so a factory that wires only the registry
	// (like the generic task tool) still tells the child what it can call.
	// Without this the model is handed an empty tool list, can only reply with
	// text, and a delegated task that needs tools comes back empty.
	tools := spec.Tools
	if len(tools) == 0 && runCfg.Batch.ToolExecutorConfig.Registry != nil {
		tools = runCfg.Batch.ToolExecutorConfig.Registry.List()
	}
	// Persist the child run as a session of its own, parented to the conversation
	// that dispatched it. Continuing an earlier run seeds its transcript first, so
	// the agent picks up where it left off (the fallback for a sub-agent that needs
	// a decision: the parent asks the user, then continues this session with the
	// answer). Nothing is written when the run has no backing session.
	sess, prior, err := openSubAgentSession(
		agentcore.SessionIDFromContext(ctx), continueID, spec.Name,
		runCfg.LoopConfig.Model, runCfg.LoopConfig.Provider, spec.SystemPrompt,
	)
	if err != nil {
		return "", "", fmt.Errorf("sub-agent %q: %w: %w", spec.Name, ErrSubAgentSetup, err)
	}
	// Persist the child's live context before an automatic compaction folds it
	// into a checkpoint, and mark a successful rewrite so the closing save uses
	// the checkpoint path even when the carry-forward anchor keeps the length
	// unchanged. store-less children (no parent session) keep a nil hook.
	if sess != nil {
		// Nested sub-agents dispatched by this child parent their sessions to it.
		runCfg.SessionID = sess.header.ID
		runCfg.BeforeCompaction = func(_ context.Context, msgs agentcore.MessageList) (int, error) {
			if err := sess.save(msgs); err != nil {
				return 0, err
			}
			return sess.persisted, nil
		}
		prevCommit := runCfg.OnHistoryCommit
		runCfg.OnHistoryCommit = func(ev agentcore.AgentEvent, msgs agentcore.MessageList) {
			if prevCommit != nil {
				prevCommit(ev, msgs)
			}
			if ce, ok := ev.(agentcore.CompactionEvent); ok && ce.ErrorMessage == "" && !ce.Retrying && ce.SummarizedCount > 0 {
				sess.compacted = true
			}
		}
	}
	msgs := make(agentcore.MessageList, 0, len(prior)+1)
	msgs = append(msgs, prior...)
	msgs = append(msgs, agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(prompt)}})
	childCtx := &agentcore.AgentContext{
		SystemPrompt: spec.SystemPrompt,
		Messages:     msgs,
		Tools:        tools,
	}

	// The digest is updated on the child's event path but copied only when a
	// consumer asks (the TUI frame clock), so per-delta work stays O(1)-ish and
	// the wire never sees a line per token.
	digest := newSubAgentDigest(prior, prompt, runCfg.Compaction.ReplaysThinking())
	started := time.Now()
	if spec.Jobs != nil {
		spec.Jobs.watchChild(emitID, description, started, digest)
		// Async children retire their live row in jobs.finish after the outcome and
		// settled status are published, so the status panel cannot go empty before
		// the report is deliverable (G13 resume race).
		if job == nil {
			defer spec.Jobs.unwatchChild(emitID)
		}
	}
	stream := StartRun(ctx, childCtx, runCfg)
	// Drain events (DrainStream never returns early, so the producer goroutine is
	// never blocked on back-pressure); forward streamed child text as
	// tool-execution updates when a sink is set.
	//
	// The update contract is cumulative within the child turn: onUpdate carries the
	// complete text of the turn in flight, not the newest delta. The accumulator
	// resets at each turn boundary so the live view the operator watches ends on
	// the same final answer ToolEnd reports (the child's final turn, plus its
	// session footer) instead of shrinking from every turn's narration to the last
	// one. Emission is throttled by a doubling byte threshold — first delta, then
	// whenever the buffer has at least doubled since the last send — plus one
	// force-flush at turn end; a long answer therefore sends O(N) bytes in total
	// rather than re-copying the whole buffer on every delta.
	var h StreamHandler
	if onUpdate != nil {
		var childText strings.Builder
		lastEmit := 0
		emit := func(force bool) {
			n := childText.Len()
			if n == 0 || n == lastEmit {
				return
			}
			if !force && lastEmit > 0 && n-lastEmit < lastEmit {
				return
			}
			lastEmit = n
			onUpdate(agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(childText.String())}})
		}
		h.OnText = func(delta string) {
			childText.WriteString(delta)
			emit(false)
		}
		h.OnTurnEnd = func(agentcore.AssistantMessage, []agentcore.ToolResultMessage) {
			emit(true)
			childText.Reset()
			lastEmit = 0
		}
	}
	// Every child event updates the digest. Only activity boundaries are
	// emitted on the parent stream: a per-delta event would flood the wire,
	// headless stderr and the host protocol, while carrying data only a live
	// inspector can use (it reads the registry snapshot instead).
	lastActivity := "Starting"
	emitProgress := func(activity string) {
		if activity != "" {
			lastActivity = activity
		} else {
			activity = lastActivity
		}
		if parentEmit == nil {
			return
		}
		tokens, blocks := digest.snapshot()
		_ = parentEmit(emitCtx, agentcore.SubAgentProgressEvent{
			ToolCallID: emitID, Description: description, Activity: activity,
			Tokens: tokens, Blocks: blocks, StartedAt: started,
		})
	}
	if parentEmit != nil || job != nil || spec.Jobs != nil {
		h.OnEvent = func(ev agentcore.AgentEvent) {
			digest.observe(ev)
			if spec.Jobs != nil {
				spec.Jobs.fitLiveDigest(emitID, digest)
			}
			act := activityOf(ev)
			if act == "" {
				return
			}
			if spec.Jobs != nil {
				spec.Jobs.setChildActivity(emitID, act)
			}
			if job != nil {
				job.setActivity(act)
			}
			emitProgress(act)
		}
	}
	final, err := DrainStream(ctx, stream, h)
	// One closing snapshot lands the final blocks and token count, replacing the
	// last activity boundary's snapshot on the same row.
	emitProgress("")
	if err == nil && ctx.Err() != nil {
		// A provider may acknowledge cancellation by closing its stream without an
		// error event. The child is still cancelled, not a successful empty report.
		err = ctx.Err()
	}
	if err != nil {
		sessionID = ""
		if sess != nil {
			sessionID = sess.header.ID
			// Persist whatever the child produced before failing, so the transcript on
			// disk matches what the parent was told.
			_ = sess.save(childCtx.Messages)
		}
		return lastAssistantText(childCtx.Messages), sessionID, fmt.Errorf("sub-agent %q: %w", spec.Name, err)
	}
	text = ""
	if final != nil {
		text = agentcore.ContentToText(final.Content)
	}
	if text == "" {
		text = fmt.Sprintf("(sub-agent %q produced no text output)", spec.Name)
	}
	sessionID = ""
	if sess != nil {
		sessionID = sess.header.ID
		if saveErr := sess.save(childCtx.Messages); saveErr != nil {
			text += fmt.Sprintf("\n\nwarning: could not save the sub-agent transcript: %v", saveErr)
		}
		// Report the child session id so the parent can continue this same
		// conversation (e.g. after asking the user a question) instead of starting over.
		text += fmt.Sprintf("\n\n[sub-agent session: %s]", sessionID)
	}
	// Surface a failed child run as a tool error so the parent model gets a
	// signal the delegation failed (the tool executor marks the result
	// IsError). A child whose final turn stopped on error/aborted otherwise
	// looks like a successful delegation carrying error text.
	if final != nil && (final.StopReason == agentcore.StopReasonError || final.StopReason == agentcore.StopReasonAborted) {
		mode := SubAgentModeSync
		jobID := ""
		if job != nil {
			mode = SubAgentModeAsync
			jobID = job.id
		}
		scopeKind, scopeToken := subAgentScopeFromContext(ctx)
		msg := final.ErrorMessage
		if msg == "" {
			msg = text
		}
		errMsg := fmt.Sprintf("sub-agent %q failed (%s): %s", spec.Name, final.StopReason, msg)
		o := normalizeOutcome(&SubAgentOutcome{
			OutcomeID: newOutcomeID(), RunID: emitID, ToolCallID: emitID, JobID: jobID,
			Agent: spec.Name, Description: description, Mode: mode, Isolation: spec.Isolation.String(),
			Status: outcomeStatus(ctx, final.StopReason, nil), StopReason: final.StopReason,
			ErrorMessage: final.ErrorMessage, ChildSessionID: sessionID, Report: text,
			ParentSessionID: agentcore.SessionIDFromContext(ctx), ScopeKind: scopeKind, ScopeToken: scopeToken,
			StartedAt: started, FinishedAt: time.Now(), ErrorClass: errorClassOf(ctx, final.StopReason, nil),
			LogDir: loggingDir(), LogPath: loggingPath(), Error: errMsg,
			ErrorCauses: errorChainToCauses(errors.New(errMsg), MaxErrorCauses),
		})
		return text, sessionID, &subAgentToolFailure{err: errors.New(o.Error), result: agentcore.AgentToolResult{IsError: true, OutcomeIDs: []string{o.OutcomeID}, Details: o}}
	}
	return text, sessionID, nil
}

// executeProcess runs the child agent loop in a fresh pigo subprocess over stdio
// JSON-RPC and returns its final text. A subprocess crash, transport error, or
// failed child run is surfaced as a tool error; the parent loop is unaffected.
// Streamed child text is not forwarded (the process protocol returns only the
// final result); the parent sees the complete result when the child settles.
func (t *SubAgentTool) executeProcess(ctx context.Context, spec SubAgentSpec, id, prompt, continueID string) (agentcore.AgentToolResult, error) {
	cfg := spec.Process
	started := time.Now()
	if spec.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, spec.Timeout, ErrSubAgentTimeout)
		defer cancel()
	}
	if cfg.Model == "" {
		return agentcore.AgentToolResult{}, fmt.Errorf("sub-agent %q: process mode requires Process.Model", spec.Name)
	}
	plog := logging.Resolve(ctx).With("component", "subagent.process", "agent", spec.Name, "run_id", id)
	plog.Info("subagent process start", "parent_session_id", agentcore.SessionIDFromContext(ctx), "prompt_bytes", len(prompt), "timeout_ms", spec.Timeout.Milliseconds())
	toolNames := cfg.ToolNames
	if len(toolNames) == 0 {
		for _, tl := range spec.Tools {
			toolNames = append(toolNames, tl.Name())
		}
	}
	parentSession := agentcore.SessionIDFromContext(ctx)
	scopeKind, scopeToken := subAgentScopeFromContext(ctx)
	outcomeID := newOutcomeID()
	storeDir := ""
	if spec.Jobs != nil {
		storeDir = spec.Jobs.SessionStoreDir()
	}
	if storeDir == "" {
		storeDir = subAgentSessionDir()
	}
	tentativeDir, inboxDir := subAgentProcessDirsIn(storeDir, parentSession)
	allowedRoots := subAgentAllowedRootsFor(storeDir)
	params := SubAgentRunParams{
		Prompt:          prompt,
		SystemPrompt:    spec.SystemPrompt,
		Model:           cfg.Model,
		Provider:        cfg.Provider,
		BaseURL:         cfg.BaseURL,
		Protocol:        cfg.Protocol,
		Tools:           toolNames,
		ContextWindow:   cfg.ContextWindow,
		ParentSession:   parentSession,
		ParentSessionID: parentSession,
		SessionID:       continueID,
		Agent:           spec.Name,
		RPCVersion:      2,
		OutcomeID:       outcomeID,
		ToolCallID:      id,
		ScopeKind:       scopeKind,
		ScopeToken:      scopeToken,
		TimeoutMS:       spec.Timeout.Milliseconds(),
		LogDir:          logging.RootDir(),
		LogLevel:        os.Getenv("PIGO_LOG_LEVEL"),
		TentativeDir:    tentativeDir,
		InboxDir:        inboxDir,
		Correlation:     id,
		AllowedRoots:    allowedRoots,
	}
	if parentSession != "" {
		// The subprocess environment is scrubbed of PIGO_HOME, so the parent
		// resolves the store directory explicitly and forwards it.
		params.SessionDir = storeDir
	}
	if cfg.Compaction != nil {
		params.Compaction = compactionSettingsFrom(*cfg.Compaction)
	}
	call := t.processCall
	if call == nil {
		call = defaultProcessCall
	}
	res, err := call(ctx, cfg, params)
	if err != nil || (res.Status != "" && res.Status != OutcomeStatusDone) {
		if tent, ok := ReadTentativeOutcome(tentativeDir, outcomeID); ok {
			mergeTentativeResult(&res, tent)
		}
		if err != nil {
			// A crash tentative may carry done; a parent transport failure still
			// owns the terminal status and error class.
			res.Status = ""
			res.ErrorClass = ""
		}
	}
	command := resolveProcessCommand(cfg)
	rpcCode := 0
	var je *jsonrpc.Error
	if errors.As(err, &je) {
		rpcCode = je.Code
	}
	failed := err != nil || (res.Status != "" && res.Status != OutcomeStatusDone)
	run := SubAgentRunInfo{
		ID: id, Description: descriptionForProcess(spec, prompt), Agent: spec.Name,
		Mode: SubAgentModeSync, Isolation: SubAgentIsolationProcess.String(), StartedAt: started,
	}
	if failed {
		runErr := err
		if runErr == nil {
			runErr = errors.New(firstNonEmpty(res.ErrorMessage, res.ErrorClass, "sub-agent process failed"))
		}
		if errors.Is(context.Cause(ctx), ErrSubAgentTimeout) {
			runErr = fmt.Errorf("%w: %v", ErrSubAgentTimeout, runErr)
		}
		if rpcCode != 0 || errors.Is(err, ErrRPC) {
			runErr = fmt.Errorf("%w: %v", ErrRPC, runErr)
		}
		outcome := newSubAgentOutcome(ctx, spec, run, "", firstNonEmpty(res.PartialText, res.Text), res.SessionID, runErr)
		outcome.OutcomeID = outcomeID
		outcome = applyProcessResult(outcome, res, command, res.ChildPID, nil, "", rpcCode)
		plog.Error("subagent process failed", "error", runErr, "duration_ms", time.Since(started).Milliseconds(), "outcome_id", outcomeID,
			"command", outcome.Command, "child_pid", outcome.ChildPID, "exit_code", outcome.ExitCode, "signal", outcome.Signal,
			"rpc_error_code", outcome.RPCErrorCode, "stderr_tail", outcome.StderrTail)
		rerr := t.recordForegroundOutcome(ctx, spec, outcome, id)
		if outcome.Durable {
			RemoveTentativeOutcome(tentativeDir, outcomeID)
		}
		return agentcore.AgentToolResult{}, markFailureReservation(outcomeFailureResult(outcome, runErr), rerr)
	}
	text := res.Text
	if text == "" {
		text = fmt.Sprintf("(sub-agent %q produced no text output)", spec.Name)
	}
	if res.SessionID != "" && !strings.Contains(text, "[sub-agent session: "+res.SessionID+"]") {
		text += fmt.Sprintf("\n\n[sub-agent session: %s]", res.SessionID)
	}
	res.Text = text
	outcome := newSubAgentOutcome(ctx, spec, run, "", text, res.SessionID, nil)
	outcome.OutcomeID = outcomeID
	outcome = applyProcessResult(outcome, res, command, res.ChildPID, nil, "", rpcCode)
	plog.Info("subagent process end", "status", "done", "duration_ms", time.Since(started).Milliseconds(), "child_session_id", res.SessionID, "outcome_id", outcomeID,
		"command", outcome.Command, "child_pid", outcome.ChildPID, "exit_code", outcome.ExitCode, "signal", outcome.Signal, "stderr_tail", outcome.StderrTail)
	if outcome.Status == "" {
		outcome.Status = OutcomeStatusDone
	}
	rerr := t.recordForegroundOutcome(ctx, spec, outcome, id)
	if outcome.Durable {
		RemoveTentativeOutcome(tentativeDir, outcomeID)
	}
	details := outcomeDetails(outcome)
	if res.SessionID != "" {
		details["sessionId"] = res.SessionID
	}
	details["agent"] = spec.Name
	report := text
	if outcome.Report != "" {
		report = outcome.Report
	}
	if spec.Jobs != nil && outcome.PersistError != "" &&
		!strings.Contains(outcome.PersistError, "no sub-agent job registry") &&
		!strings.Contains(outcome.PersistError, "no parent session") {
		report += "\n\n[warning: sub-agent outcome was kept in memory only (not crash-durable): " + redact.Redact(outcome.PersistError) + "]"
	}
	if outcome.ReportTruncated {
		details["reportTruncated"] = true
		details["reportBytes"] = outcome.ReportBytes
	}
	result := agentcore.AgentToolResult{
		Content: agentcore.ContentList{agentcore.NewTextContent(redact.Redact(report))},
		Details: details, OutcomeIDs: []string{outcome.OutcomeID},
	}
	if rerr != nil {
		result = markReservationFailure(result, rerr)
	}
	return result, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func envWithAllowedRoots(env, roots []string) []string {
	out := make([]string, 0, len(env)+1)
	prefix := SubAgentAllowedRootsEnv + "="
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			continue
		}
		out = append(out, kv)
	}
	if len(roots) > 0 {
		out = append(out, prefix+strings.Join(roots, string(os.PathListSeparator)))
	}
	return out
}

// defaultProcessCall is the production subprocess transport: it launches the
// pigo binary (or cfg.Command) with the subagent-rpc flag, sends a single
// "subagent/run" JSON-RPC request over the child's stdin, and returns the
// child's final text from the response. The child is closed (killed if it does
// not exit on its own) before returning. A crash, transport error, or RPC error
// is returned as a Go error so executeProcess surfaces it as a tool error.
func defaultProcessCall(ctx context.Context, cfg SubAgentProcessConfig, params SubAgentRunParams) (SubAgentRunResult, error) {
	command := resolveProcessCommand(cfg)
	res := SubAgentRunResult{Command: command, LogDir: params.LogDir}
	if command == "" {
		return res, fmt.Errorf("resolve pigo executable: %w", ErrProcessExited)
	}
	args := append([]string{SubAgentRPCFlag}, cfg.Args...)
	env := cfg.Env
	if env == nil {
		env = provider.ScrubEnv(os.Environ(), nil)
	}
	env = envWithAllowedRoots(env, params.AllowedRoots)
	ring := newStderrRing(MaxOutcomeStderrBytes)
	stderr := io.Writer(ring)
	if cfg.Stderr != nil {
		stderr = io.MultiWriter(cfg.Stderr, ring)
	}
	client, err := jsonrpc.NewClient(jsonrpc.Config{
		Command: command,
		Args:    args,
		Env:     env,
		Dir:     cfg.Dir,
		Stderr:  stderr,
	})
	if err != nil {
		res.StderrTail = ring.String()
		return res, fmt.Errorf("%w: start process: %v", ErrProcessExited, err)
	}
	res.ChildPID = client.PID()
	raw, callErr := client.Call(ctx, SubAgentRPCMethod, params)
	_ = client.Close()
	exitErr := client.ExitErr()
	res.StderrTail = ring.String()
	if code, sig := processExitInfo(exitErr); code != nil {
		res.ExitCode = code
	} else if sig != "" {
		res.Signal = sig
	}
	trimmed := bytes.TrimSpace(raw)
	decoded := false
	processCauseAdded := false
	addProcessCause := func() {
		if exitErr == nil || processCauseAdded {
			return
		}
		processCauseAdded = true
		cause := ErrorCause{Class: "process", Message: trimUTF8(redact.Redact(exitErr.Error()), MaxOutcomeErrorBytes)}
		res.ErrorCauses = mergeErrorCauses(res.ErrorCauses, []ErrorCause{cause})
	}
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		captured := res // parent-owned metadata captured before decoding child JSON
		var childRes SubAgentRunResult
		if uerr := json.Unmarshal(trimmed, &childRes); uerr != nil {
			if callErr == nil {
				addProcessCause()
				return res, fmt.Errorf("%w: decode child result: %v", ErrRPC, uerr)
			}
		} else {
			// Parent owns command/pid/exit/signal/stderr/log-dir/rpc error: a
			// child cannot forge process metadata by writing these JSON fields.
			childRes.Command = captured.Command
			childRes.ChildPID = captured.ChildPID
			childRes.ExitCode = captured.ExitCode
			childRes.Signal = captured.Signal
			childRes.StderrTail = captured.StderrTail
			childRes.LogDir = captured.LogDir
			childRes.LogPath = captured.LogPath
			childRes.RPCErrorCode = captured.RPCErrorCode
			if childRes.Status == "" && childRes.Text == "" && childRes.PartialText == "" && childRes.ErrorMessage == "" && childRes.SessionID == "" {
				if callErr == nil {
					addProcessCause()
					return res, fmt.Errorf("%w: empty child result", ErrRPC)
				}
			} else {
				res = childRes
				decoded = true
			}
		}
	}
	if callErr == nil && !decoded {
		addProcessCause()
		return res, fmt.Errorf("%w: empty or null child result", ErrRPC)
	}
	addProcessCause()
	if callErr == nil {
		return res, nil
	}
	var je *jsonrpc.Error
	if errors.As(callErr, &je) {
		res.RPCErrorCode = je.Code
		return res, fmt.Errorf("%w: %v", ErrRPC, callErr)
	}
	if cause := context.Cause(ctx); cause != nil {
		if errors.Is(cause, ErrSubAgentTimeout) {
			return res, fmt.Errorf("%w: %v", ErrSubAgentTimeout, callErr)
		}
		if errors.Is(cause, ErrSubAgentCancelled) || errors.Is(ctx.Err(), context.Canceled) {
			return res, fmt.Errorf("%w: %v", ErrSubAgentCancelled, callErr)
		}
	}
	if exitErr != nil || ctx.Err() != nil {
		return res, fmt.Errorf("%w: %v", ErrProcessExited, callErr)
	}
	return res, fmt.Errorf("%w: %v", ErrRPC, callErr)
}

// RunSubAgentOnce runs one sub-agent loop to completion and returns the child's
// final assistant text. It is the execution core shared by the process-isolated
// subprocess (cmd/pigo --subagent-rpc): given a resolved RunConfig (provider
// stream, tool registry) and the prompt/system prompt, it builds a fresh child
// context and drains the run. A run whose final turn stopped on error/aborted
// is reported as an error so the subprocess surfaces failure (as an RPC error)
// rather than returning empty text. It does not stream partial updates: the
// process protocol returns only the final result. It persists nothing; the RPC
// server uses RunSubAgentOncePersisted when the parent supplied a session.
func RunSubAgentOnce(ctx context.Context, systemPrompt, prompt string, tools []agentcore.AgentTool, runCfg RunConfig) (string, error) {
	res, err := RunSubAgentOncePersisted(ctx, systemPrompt, prompt, tools, runCfg, SubAgentSessionRun{})
	return res.Text, err
}

func descriptionForProcess(spec SubAgentSpec, prompt string) string {
	if spec.Name != "" {
		return spec.Name + ": process task"
	}
	return prompt
}
