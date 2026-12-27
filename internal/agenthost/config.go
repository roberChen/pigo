package agenthost

import (
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/cli"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/hooks"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/session"
	"github.com/roberChen/pigo/internal/sessionshell"
)

// This file defines the two configuration groupings of the host
// (spec-tui-host-split §4.7): the immutable turnConfig, which one run's
// configuration is resolved into, and binding, which is everything that is
// replaced when the session is re-assembled (/new, /resume, /reload).
//
// The split matters because the two change at different times. A binding only
// changes while no run is in flight, so it can be swapped wholesale; a turn
// config is published from `desired` into `applied` by the run that is about to
// start, so a mid-run /model changes what the *next* run uses without disturbing
// the model call already streaming.
//
// Config applies at the next run, never mid-turn: runtime.StartRun takes
// RunConfig by value and PrepareNextTurn's TurnUpdate cannot carry a provider,
// a stream function, an API-key resolver, a batch config or a compaction plan.
// That is a deliberate limit of this phase, not an oversight.

// turnConfig is the immutable configuration one run executes under. It is
// published through two atomic pointers (`desired` is the target a setter writes,
// `applied` is what the running or next run uses), so a whole configuration
// swaps in one pointer store.
//
// ResponseMeta is not a field here: it lives inside Plan, is forced to nil on
// every copy, and is minted fresh per run when a policy command is configured.
// Keeping it out of the struct is what stops a transport from reusing one
// response-tracking accumulator across runs.
type turnConfig struct {
	// ProviderName is the provider's catalog name.
	ProviderName string
	// Model is the model id.
	Model string
	// BaseURL is the resolved endpoint.
	BaseURL string
	// Protocol is the pinned wire protocol, if any.
	Protocol string
	// Provider is the resolved provider client.
	Provider provider.Provider
	// Thinking is the reasoning-effort level.
	Thinking agentcore.ThinkingLevel
	// Shell is the session's shell. It is shared by pointer on purpose: a
	// compaction policy command has to run on that same shell.
	Shell *sessionshell.Shell
	// Plan is the resolved compaction plan. It is a value; its ContextWindow is
	// the one place the context budget lives (there is no second field to drift
	// from it), and its ResponseMeta is never shared.
	Plan run.CompactionPlan
	// Fetched is the fetched gateway model catalog. Provider and Label are
	// filled when the catalog is written, so a fetched-id check and the /models
	// label read the same truth. Catalog readers read `desired`, not `applied`.
	Fetched []ModelChoice
	// FetchedAt is when Fetched was last refreshed.
	FetchedAt time.Time
}

// binding is the session-scoped grouping: everything that a re-assembly
// replaces. Plugins, MCP, memory, sub-agent jobs, the schedule and the reminder
// registry are host-held shared fields and are deliberately not here; so are
// the host's own toolsSnapshot, mcpStatus and shell.
type binding struct {
	// header is the session header (id, cwd, timestamps, lineage).
	header session.SessionHeader
	// agentCtx is the source of the tool set and of the completion request. The
	// run goroutine rewrites it during a run; nothing else may read it as truth
	// (Snapshot.Tools comes from toolsSnapshot instead).
	agentCtx *agentcore.AgentContext
	// reg is the tool registry the MCP manager is bound to — a field of its own,
	// not something derived from agentCtx.Tools, because the manager mutates this
	// instance directly and agentCtx.Tools is only aligned afterwards.
	reg *agenttool.ToolRegistry
	// tools is this binding's tool set, the one ShellFromTools and
	// TodoReminders are derived from.
	tools []agentcore.AgentTool
	// skills is re-read from disk on every assembly, so the snapshot's skill list
	// comes from the binding rather than from a shared field.
	skills []*runtime.Skill
	// memoryRoot is the root run.MemoryRootFromTools reports for this binding's
	// tools, kept because /rebuild needs it to find checkpoints.
	memoryRoot string
	// hookDeps is the run-scoped context a hook dispatcher needs.
	hookDeps run.HookDeps
	// dispatcher is built from hookDeps (which carries the session id) and is
	// rebuilt on every assembly.
	dispatcher *hooks.Dispatcher
	// slashReg is the real slash registry, kept only for the front-end
	// compatibility surface; Invoke builds its own temporary registry per call.
	slashReg *runtime.SlashRegistry
	// telemetry accumulates this session's telemetry. Every Fold happens inside
	// stateMu; a new session builds a fresh holder instead of resetting one.
	telemetry *cli.TelemetryHolder
	// onEvent is the observer installed on the run's event stream (plugin
	// notifier plus the session-end / pre-compact hook chain). It runs before
	// translation, so an observed event is never a translated one.
	onEvent func(agentcore.AgentEvent)
	// curLeaf is the session tree leaf the persisted cursor sits on.
	curLeaf string
	// persisted is how many messages of the context have been written to disk.
	persisted int
	// compacted reports whether this binding's live context was rewritten by a
	// compaction and must be persisted through the checkpoint path even when the
	// carry-forward anchor keeps the message count unchanged. It is set on the
	// loop goroutine by OnHistoryCommit (under stateMu) and cleared by a
	// successful persist.
	compacted bool
}
