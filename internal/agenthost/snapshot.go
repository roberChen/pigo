package agenthost

import (
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/trust"
)

// This file defines the snapshot DTOs (spec-tui-host-split §6): the immutable
// value copies a front-end reads instead of touching host state. Nothing here
// holds a pointer into the host; a front-end can keep a Snapshot or a
// SessionView as long as it likes.
//
// The one exception to "pure values" is SkillInfo, which is fetched on demand so
// skill bodies never ride the per-frame snapshot; its Params carry a method that
// delegates to the runtime's own formatting so the two can never drift.

// SessionView is a consistent view of the current session: the snapshot beside
// its replayed history. History is for replay only, and exists for SessionView
// alone — the host deep-copies the message list inside the critical section
// because the run goroutine keeps appending to it.
type SessionView struct {
	Snapshot Snapshot
	History  agentcore.MessageList
}

// Snapshot is the host's published state at one instant: everything a front-end
// needs to render, and nothing it could use to reach back into the host.
type Snapshot struct {
	// Rev is the session-scoped revision at which this snapshot was published.
	// It comes from the same agentHost.rev counter that numbers the session-
	// scoped event frames; it is the sole source for wire State.Rev and
	// state.changed.rev. A frozen snapshot keeps the Rev it was frozen at.
	Rev     uint64
	Session SessionInfo
	// Model is the applied configuration (the one the running or next run uses).
	Model ModelInfo
	// Pending is the desired configuration, non-nil only while it differs from
	// the applied one. Each publish allocates a fresh value; it is never mutated
	// in place, because a published Snapshot is frozen.
	Pending *ModelInfo
	Usage   UsageInfo
	Tools   []ToolInfo
	// Skills is the lightweight projection. Bodies and parameters are reachable
	// only through Host.SkillDetail, so a gate or queue change does not have to
	// clone every skill body.
	Skills []SkillRef
	MCP    []ServerStatus
	Trust  TrustInfo

	// The four predicates a UI keys off, plus one independent flag. They are
	// derived from Operation and publish atomically with it:
	//
	//   Busy = {prompt, auto-compact, compact-attempt, maintenance}
	//          — the spinner turns and the write-suppression guards hold.
	//          — idle and attempts-between are excluded (the spinner stops).
	//   InputQueueable = {idle, prompt, auto-compact, compact-attempt,
	//                     attempts-between, auto-reload}
	//          — the set whose input belongs to the host. The other five
	//            maintenance kinds are excluded: a bare prompt is dropped
	//            locally there, while slash commands still reach Invoke. idle
	//            must be included or the very first input would be dropped; the
	//            final say is still Submit's.
	//   CompactOwnsKeyboard = {compact-attempt, attempts-between}
	//   Running = Operation ∈ {prompt, auto-compact}
	//          — an active run that owns the Cancel key. compact-attempt and
	//            rebuild have cancellation rights too but are not runs.
	Busy                bool
	Running             bool
	InputQueueable      bool
	CompactOwnsKeyboard bool
	// ShellBusy reports a /sh in flight. It is independent of Busy and is not
	// derived from InputQueueable; a UI predicate is InputQueueable && !ShellBusy
	// (both must be read).
	ShellBusy bool
	// Operation is the display projection only. Control decisions use the
	// derived states, never this string.
	Operation Operation
	// Gate travels with Operation, in the same atomic publish.
	Gate   GateSnapshot
	Reload ReloadState
}

// Operation is the display projection of what the host is doing. It is never a
// control input: auto-compact is a refinement of prompt (same input semantics),
// and reload/auto-reload/rebuild/mcp/fetch/new-resume are refinements of
// maintenance.
type Operation string

// The eleven operations a Snapshot can show.
const (
	OpIdle            Operation = "idle"
	OpPrompt          Operation = "prompt"
	OpAutoCompact     Operation = "auto-compact" // run.phase == phaseAutoCompact
	OpCompactAttempt  Operation = "compact-attempt"
	OpAttemptsBetween Operation = "attempts-between" // sticky gate, no attempt running
	OpReload          Operation = "reload"
	OpAutoReload      Operation = "auto-reload"
	OpRebuild         Operation = "rebuild"
	OpMCP             Operation = "mcp"
	OpFetch           Operation = "fetch"
	OpNewResume       Operation = "new-resume"
)

// SessionInfo is the read-only projection of the session header.
type SessionInfo struct {
	ID         string
	Cwd        string
	CreatedAt  time.Time
	UpdatedAt  time.Time
	IsSubAgent bool
}

// ModelInfo is the normalized projection of one configuration generation:
// provider, model, wire protocol, thinking level and the compaction budget the
// loop will actually compare against.
type ModelInfo struct {
	ID       string
	Provider string
	Protocol string
	Thinking agentcore.ThinkingLevel
	Budget   BudgetInfo
}

// ToolInfo is one tool in the snapshot. There is no Enabled flag: agenttool has
// no notion of an enabled/disabled tool — the set itself is the truth.
type ToolInfo struct {
	Name        string
	Description string
}

// ServerStatus is one MCP server's status. The name matches mcp.ServerStatus so
// a mechanical rename during migration cannot quietly change the meaning.
type ServerStatus struct {
	Name   string
	Active bool
	Tools  int
	Error  string
}

// TrustInfo is the directory-trust state for the session's working directory.
// Enabled is false when the trust manager is disabled; Found is false when no
// decision exists above the directory, in which case Decision is Undecided.
// SessionTrusted and AlwaysApproved are the host-owned session-level grants
// (Spec.Approve or /trust once, and a permission Always) that never persist.
type TrustInfo struct {
	Enabled        bool
	Found          bool
	Decision       trust.Decision
	SessionTrusted bool
	AlwaysApproved bool
}

// CompactionInfo describes one successful compaction. At is the host's local
// observation time: agentcore.CompactionEvent carries no timestamp, so a
// compaction replayed from history has the zero value.
type CompactionInfo struct {
	Reason string
	Before int
	After  int
	At     time.Time
}

// BudgetInfo is the compaction budget a model runs under, straight from the
// resolved plan so a UI can explain a number instead of recomputing it.
type BudgetInfo struct {
	LoopWindow    int    // plan.TriggerInfo.Window
	LimitsSource  string // provider.LimitsSource verbatim; the UI does not rewrite it
	FallbackInUse bool   // LimitsSource == provider.LimitsFallback
	InputBudget   int    // plan.TriggerInfo.Budget
	TriggerPoint  int    // plan.TriggerInfo.Point
	Reserve       int    // plan.TriggerInfo.Reserve
	Fraction      float64
	TriggerSource string // string(plan.TriggerInfo.Source)
	TriggerDetail string // rendered, human-readable text
}

// UsageInfo is the context-usage settled once at run end and published with the
// run's Done frame. There is no streaming field on purpose: per-token deltas
// would force a publish per TextDelta, so a UI layers its own local meter on top
// and never writes back.
type UsageInfo struct {
	Known          bool
	Measured       bool
	Used           int
	Provider       int
	Appended       int
	Compactions    int
	LastCompaction *CompactionInfo
}

// SkillRef is the lightweight skill projection the snapshot and ListSkills share.
// It carries no body: bodies and parameters are fetched on demand through
// SkillDetail, so a snapshot publish never clones every skill body.
type SkillRef struct {
	Name                   string
	Description            string
	Builtin                bool
	DisableModelInvocation bool
	// Hint is computed once, when the host builds the binding, from
	// (*runtime.Skill).ParamHint; the snapshot publish reuses that string so a
	// UI neither recomputes nor re-concatenates it.
	Hint string
}

// SkillInfo is the on-demand full skill value, enough to render an argument form.
type SkillInfo struct {
	SkillRef
	// Body is the skill's markdown; its argument slots are parsed into Params.
	Body   string
	Params []SkillParam
}

// SkillParam is one argument slot a skill body declares. It carries a method
// rather than a stored rendered string, so the formatting has a single
// implementation.
type SkillParam struct {
	Index   int
	Rest    bool
	Default string
}

// Syntax renders the slot's canonical placeholder ("$1", "$@"). It delegates to
// the runtime's own implementation so the form and the expansion can never
// disagree about the grammar.
func (p SkillParam) Syntax() string {
	return runtime.SkillParam{Index: p.Index, Rest: p.Rest, Default: p.Default}.Syntax()
}

// SkillSelection is one skill chosen for a prompt, with the arguments the user
// filled in.
type SkillSelection struct {
	Name string
	Args []string
}

// ComposedPrompt is the result of composing a prompt with skill selections. Used
// lists the skills that expanded; Missing lists the names that matched nothing.
type ComposedPrompt struct {
	Prompt  string
	Used    []string
	Missing []string
}

// SubAgentSnapshot is one entry in the read-only projection of the sub-agent job
// registry. Desc is written once when the child is watched and never changes
// while it runs.
type SubAgentSnapshot struct {
	ID        string
	Desc      string
	Activity  string
	Tokens    int
	Blocks    []agentcore.SubAgentBlock
	StartedAt time.Time
}

// GateSnapshot is the compaction gate: whether compaction owns the keyboard, and
// how the last attempt went. Attempt and LastErr survive a failure (the sticky
// attempts-between state) and are cleared when a new attempt begins.
type GateSnapshot struct {
	Active    bool
	Automatic bool
	Attempt   int
	LastErr   string
}

// ReloadState is the reload status shown beside the snapshot.
type ReloadState struct {
	InProgress bool
	LastErr    string
	Summary    []string
	At         time.Time
}

// CommandInfo is one slash command with its labels pre-rendered, so a front-end
// never touches a runtime enum. Alias lists do not exist because
// runtime.SlashCommand has none (/effect is its own entry).
type CommandInfo struct {
	Name         string
	ArgumentHint string
	Description  string
	// TierLabel comes from runtime.Tier.String(): builtin/project/global/
	// package/settings/cli.
	TierLabel string
	// SourceLabel comes from runtime.SlashCommandSource.String(): builtin/
	// plugin/user. Empty when the command has no source; a UI then renders
	// nothing for it.
	SourceLabel string
	TUIOnly     bool
}

// ModelChoice is one selectable model, with the label a picker shows. Both
// Provider and Label are filled when the catalog is written, so fetched-id
// checks and the /models list cannot disagree.
type ModelChoice struct {
	Provider string
	ID       string
	Label    string
}

// SessionSummary is one row of the /resume list, copied out of the session
// store's own summary type.
type SessionSummary struct {
	ID        string
	Cwd       string
	Model     string
	Preview   string
	UpdatedAt time.Time
}
