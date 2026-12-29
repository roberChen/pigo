// This file implements the options the run assembly takes: the seam through
// which a caller hands the session's shell to SetupEnv, NewConfig and the
// compaction resolver, so every bash-executing part of a run — the bash tool, the
// hooks, the compaction policy command — runs on one shell instead of each
// building its own.
package run

import (
	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/mcp"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/sessionshell"
)

// Option configures the run assembly. Options are additive and every entry point
// takes them variadically, so a caller that has nothing to configure keeps its
// existing call.
type Option func(*options)

type options struct {
	// shell is the session's shell. Nil means "no session shell was handed in":
	// the assembly creates one in the working directory.
	shell *sessionshell.Shell
	// overheadTokens is the estimated system prompt + tool schema footprint
	// subtracted by ResolveBudget (C16). Zero means unknown/not provided and
	// preserves the previous budget behavior.
	overheadTokens int
	// contextWindow, when > 0, overrides the window the plan compacts against
	// instead of the model's resolved one. An agent definition may state it for a
	// model whose real budget pigo cannot infer; everything derived from the window
	// (the input budget, the ladder, the trigger) follows the override.
	contextWindow int
	// authorize is the session's permission gate, handed to every sub-agent tool
	// the assembly builds so goroutine children inherit it (spec-host-standard-
	// interface §3.3 item 3). Nil leaves children ungated.
	authorize agentcore.AuthorizeToolCallFunc
	// hooksTrusted is the effective hook trust for sub-agents that inherit the
	// parent's hooks (spec-host-standard-interface §3.3 item 3). Nil falls back
	// to the legacy Trusted(cwd) lookup; a host supplies an explicit value so
	// session-level trust reaches inherited project hooks.
	hooksTrusted *bool
	// hooksTrust is the shared late-bound hook-trust cell a host installs after
	// assembly (AttachHooksTrusted). When set it wins over hooksTrusted and is
	// consulted on every sub-agent spawn.
	hooksTrust *runtime.HooksTrustCell
	// mcpServers are per-session MCP server definitions layered over the global
	// configuration (WithMCPServers): a definition whose Name matches a global one
	// replaces it, a new Name is appended. The global table itself is never
	// modified.
	mcpServers []mcp.ServerConfig
}

// WithOverheadTokens supplies the estimated fixed request overhead (system
// prompt + tool schemas) for C16's ResolvedBudget. Zero keeps the old budget.
func WithOverheadTokens(tokens int) Option {
	return func(o *options) {
		if tokens > 0 {
			o.overheadTokens = tokens
		}
	}
}

// WithContextWindow overrides the context window PlanCompaction resolves for a
// model. It exists for a child whose real budget differs from what the model id
// implies — the pigorc `agent add --context-window` and the per-call
// `context_window` argument — so the child compacts against the budget it actually
// has instead of a table entry that does not describe it.
func WithContextWindow(tokens int) Option {
	return func(o *options) { o.contextWindow = tokens }
}

// WithShell makes the assembly use sh as the session's shell. Pass the same shell
// to every call that belongs to one session — the pigorc evaluation, SetupEnv,
// NewConfig — so they are all the same environment.
func WithShell(sh *sessionshell.Shell) Option {
	return func(o *options) { o.shell = sh }
}

// WithAuthorizeToolCall installs fn as the permission gate inherited by every
// sub-agent tool the assembly builds (spec-host-standard-interface §3.3 item 3).
// It is for a caller that already has its gate at assembly time; a host that
// creates its gate later uses AttachAuthorizeToolCall on the assembled tools.
func WithAuthorizeToolCall(fn agentcore.AuthorizeToolCallFunc) Option {
	return func(o *options) { o.authorize = fn }
}

// WithHooksTrusted supplies the effective hook-trust value for sub-agents whose
// definitions inherit the parent's hooks. nil means "not specified" (fall back
// to Trusted(cwd)). It is the assembly-time counterpart of the host injection
// on Reloader.SetHookTrusted.
func WithHooksTrusted(trusted *bool) Option {
	return func(o *options) { o.hooksTrusted = trusted }
}

// WithHooksTrust installs a shared late-bound hook-trust cell. It is the
// assembly-time counterpart of AttachHooksTrusted: sub-agent tools built by the
// assembly share the cell, and the host fills it (or re-fills it) as session
// trust changes.
func WithHooksTrust(cell *runtime.HooksTrustCell) Option {
	return func(o *options) { o.hooksTrust = cell }
}

// WithMCPServers layers per-session MCP server definitions over the global
// configuration (spec-acp-osc §4.1 step 1, §4.4). A definition whose Name matches
// a globally configured server replaces it for this assembly only; a definition
// with a new Name is appended after the global ones. The global table
// (config.CurrentMCP) is neither read into the option nor modified — the merge
// happens at assembly time, so a config reload between building the option and
// running the assembly is honoured — and an empty list leaves the global
// configuration exactly as it was.
//
// This is how the ACP adapter injects the mcpServers a client sent with
// session/new|load|resume without writing them to any configuration store.
// Under --no-tools the servers are ignored (the assembly dials no MCP at all) and
// a diagnostic records it.
func WithMCPServers(servers []mcp.ServerConfig) Option {
	return func(o *options) {
		if len(servers) == 0 {
			return
		}
		o.mcpServers = append(o.mcpServers, servers...)
	}
}

// resolveOptions folds opts into one value.
func resolveOptions(opts []Option) options {
	var o options
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return o
}

// ShellFromTools returns the session shell the run's bash tool runs on, or nil
// when the tool is not wired in (--no-tools) or owns a private shell. It is how
// a front-end reaches the shell for /sh, and how a reload finds the shell it must
// keep.
func ShellFromTools(tools []agentcore.AgentTool) *sessionshell.Shell {
	for _, t := range tools {
		if bt, ok := t.(*agenttool.BashTool); ok && bt.Shell != nil {
			return bt.Shell
		}
	}
	return nil
}
