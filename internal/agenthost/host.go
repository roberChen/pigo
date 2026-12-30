package agenthost

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/cli"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/hooks"
	"github.com/roberChen/pigo/internal/mcp"
	"github.com/roberChen/pigo/internal/memory"
	"github.com/roberChen/pigo/internal/plugin"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/session"
	"github.com/roberChen/pigo/internal/sessionshell"
	"github.com/roberChen/pigo/internal/trust"
)

// This file defines the command face (spec-tui-host-split §4.3): the Host
// interface a front-end drives, the host implementation's state, and the
// in-flight state types the state matrix is expressed in.
//
// A host owns one session. It holds at most one foreground run, at most one
// maintenance operation, and at most one /sh in flight; everything a front-end
// sees about those is published atomically into a Snapshot, so a front-end can
// read at any moment and never blocks the host. Control decisions are made from
// the derived states below, never from Snapshot.Operation (which is a display
// projection only).
//
// The migration is staged (P3 steps 1-8). Step 1 (3a) moved the session state,
// the assembly, the slash registry and the four reports here, so the host can
// assemble on its own and answer Commands() and the reports. Step 2 (3b-i)
// added the execution side: buildConfig, the pump, the translation table, the
// event channel and its sequencer. Step 3 (3a0) made the host the entry point:
// Submit/Cancel/the session switch/Close, the configuration setters and
// ComposePrompt. Step 7 (3d) added the queue and its gate (gate.go), the
// seven-step close finalizer (close.go) and the automatic-compaction phase.

// closedErr reports ErrClosed when the host has started closing, without
// taking any other admission decision. Entry points with cheap precondition
// errors (a missing reloader, an empty resume id) check it first so a closed
// host consistently answers ErrClosed rather than a precondition message.
func (h *agentHost) closedErr() error {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	if h.closing {
		return ErrClosed
	}
	return nil
}

// Host is the front-end's whole view of a session.
type Host interface {
	// Projections: atomically published, readable at any moment.
	Snapshot() Snapshot
	SubAgentsSnapshot() ([]SubAgentSnapshot, uint64)
	ResumeHint() string
	ResumeHintBeforeClose() string
	Commands() []CommandInfo

	// Reports and the replayed view: these need exclusive state, because they
	// read the registry, the telemetry holder and the store outside the lock.
	SessionView() (SessionView, error)
	StatusReport() (string, error)
	SessionReport() (string, error)
	MemoryReport() (string, error)
	PerfReport(reset bool) (string, error)

	// Session and execution.
	Submit(ctx context.Context, req SubmitRequest) (SubmitResult, error)
	Cancel() bool
	NewSession(ctx context.Context) (SessionResult, error)
	Resume(ctx context.Context, id string) (SessionResult, error)
	ListSessions(ctx context.Context, limit int) ([]SessionSummary, error)
	Close(ctx context.Context) error

	// Maintenance.
	Compact(ctx context.Context) (CompactResult, error)
	Rebuild(ctx context.Context) (RebuildResult, error)
	Reload(ctx context.Context) (ReloadResult, error)

	// Configuration.
	SetModel(ctx context.Context, id string) (SetResult, error)
	SetThinking(ctx context.Context, l agentcore.ThinkingLevel) (SetResult, error)
	SetMCP(ctx context.Context, name string, on bool) (SetResult, error)
	FetchModels(ctx context.Context) (FetchResult, error)
	ListModels(ctx context.Context) ([]ModelChoice, error)
	ListSkills() []SkillRef
	// Skills returns the raw skill slice, read-only. It survives the skill
	// projection because the front-end layer must keep compiling against the
	// runtime's own skill type.
	Skills() []*runtime.Skill
	// SkillDetail fetches a skill's body and argument slots on demand, for the
	// argument form.
	SkillDetail(name string) (SkillInfo, bool)
	ComposePrompt(prompt string, skills []SkillSelection) (ComposedPrompt, error)
	Invoke(ctx context.Context, line string) (Outcome, error)

	// Local policy seams (spec-host-standard-interface §3.3, §5.4): never
	// mapped to wire. ClearSessionGrants unconditionally clears the session
	// grants and rebuilds hooks and the command catalog; SetDenySideEffects
	// toggles the runtime readonly policy as the owner's transport changes.
	ClearSessionGrants()
	SetDenySideEffects(deny bool)

	// History and shutdown seams (spec-host-standard-interface §3.3 item 6,
	// §D14): HistorySnapshot is the initial-value seam for an idle session and
	// is local-only; CloseResult reports the finalizer's outcome (including a
	// save warning the Done frame may have missed during close); CancelDetailed
	// reports and cancels the active operation without relying on the display
	// projection Snapshot.Operation.
	HistorySnapshot() HistorySnapshot
	CloseResult() CloseResult
	CancelDetailed() CancelResult

	// Tool interaction. It is tool-agnostic: the host never interprets Kind or
	// Data. It takes no context because a front-end calls it locally with no
	// cancellation or timeout semantics; its only errors are ErrNoSuchCall,
	// ErrAttached and ErrClosed.
	AttachTool(callID string) (ToolAttachment, error)

	Events() <-chan Event
}

// Compile-time proof that the implementation satisfies the contract. The host
// also satisfies cli.Host, which is what lets the four reports reuse the shared
// status/memstatus/perfcmd renderers without a second implementation; the
// adapter is reportHost (report.go), built from a report window rather than
// from live host state.
var _ Host = (*agentHost)(nil)

// eventChanCap is the buffer of the host event channel. It is bounded and
// blocking: a burst of tool events can queue without stalling the run, and past
// the cap the producer waits rather than losing a frame. Only Close, which
// closes drop, may abandon a blocked send.
const eventChanCap = 64

// txQueueSoftLimit is the size past which publishLocked folds adjacent
// QueueUpdates. A front-end only needs the newest queue, so the older snapshots
// are redundant.
const txQueueSoftLimit = 256

// jobScopeToken is this host's owner identity for background sub-agent jobs
// (runtime.WithSubAgentOwnerScope). It is non-zero-sized so two host instances
// never compare equal by accident.
type jobScopeToken struct{ _ byte }

// agentHost is the only Host implementation.
type agentHost struct {
	spec     Spec
	prompter Prompter

	// stateMu guards the run, maintenance and shell slots, the compaction gate,
	// the queue, the revision counter and transmit queue, the binding, the
	// command catalog and the reporting counters. The two configuration pointers
	// are atomics read and written with Load/Store; stateMu only makes a
	// read-modify-write of them pair up with a publish. It is never held across a
	// provider request, an MCP call, a disk read, or an event send.
	stateMu sync.Mutex

	// policyMu serialises policy transitions (SetDenySideEffects, ClearSessionGrants,
	// /trust on|off|once, switchSession grant clearing). Lock order is
	// policyMu → stateMu. The permission gate never takes policyMu (it reads the
	// policy fields under a short stateMu), so a rebuild running under policyMu
	// cannot block a tool call.
	policyMu sync.Mutex
	// denySideEffects, sessionTrusted and alwaysApproved are the permission
	// policy state (spec-host-standard-interface §3.3 item 3). They are read and
	// written only under stateMu; sessionTrusted is seeded from Spec.Approve at
	// construction and cleared by ClearSessionGrants.
	denySideEffects bool
	sessionTrusted  bool
	alwaysApproved  bool

	// rev is the monotonically increasing revision of session-scoped frames.
	rev uint64
	// warnedPlanWarnings deduplicates C15 plan clamp notices per host lifetime.
	warnedPlanWarnings map[string]bool
	// txq holds session-scoped frames waiting for the single dispatcher.
	txq []Event
	// nextQueueID allocates QueuedPrompt ids. It increments once per prompt that
	// actually becomes visible somewhere (queued, or parked in the pending
	// reload's payload — see ensureQueueIDLocked) and never again for that
	// prompt's later transitions.
	nextQueueID uint64
	// queue is the pending-input FIFO: prompts submitted while a run, the gate or
	// a report owns the session wait here until the runtime's steering or
	// follow-up seam drains them (or until the run before them ends).
	queue []QueuedPrompt
	// queueWake is closed and replaced on every enqueue (guarded by stateMu). A
	// run parked in the follow-up seam waiting for a background job selects on
	// it, so human input queued behind the wait wakes it at once instead of
	// sitting until the job finishes.
	queueWake chan struct{}
	// idleKick wakes the idle sub-agent delivery watcher after a run settles or
	// ownership changes. Capacity one; non-blocking send.
	idleKick chan struct{}
	// idleAutoRuns counts consecutive synthetic idle report runs since the last
	// human prompt (guarded by stateMu).
	idleAutoRuns int
	// idleGen increments on every idle-predicate change; the watcher rechecks it
	// after reserving delivery leases (phase-2).
	idleGen atomic.Uint64
	// runSeq names runs: each RunID is allocated in the critical section that
	// registers the run, so a front-end can correlate a Done with its RunStarted.
	runSeq uint64

	events    chan Event    // the one event channel a front-end reads
	txSignal  chan struct{} // dispatcher wake-up, capacity one
	stopDrain chan struct{} // closed to stop the dispatcher and drainer
	drained   chan struct{} // closed when the drainer has exited
	drop      chan struct{} // closed at close time to release blocked senders

	// emitMu guards closed and the send group's Add, so finalize can close drop
	// and start the drainer without racing a sender that is between the check and
	// the select. Lock order is stateMu → attachmentMu → emitMu; nothing that
	// holds emitMu ever takes stateMu or attachmentMu.
	emitMu sync.Mutex
	// closed is set by finalize (not by the 3a0 Close skeleton): once set, emit
	// returns immediately and no new sender joins sendWG.
	closed bool
	// sendWG tracks senders that passed the closed check and have not yet left
	// their select. finalize waits on it before close(events).
	sendWG sync.WaitGroup

	// attachmentMu guards attachments and every attachment's own slot, sequence
	// number, flags and channels. One lock for the table and the slots on purpose:
	// with one lock per attachment, "look the slot up" and "remove it on End()"
	// would race, which is exactly how an attachment ends up registered with
	// nobody left to close it. Lock order is stateMu → attachmentMu, and nothing
	// holding attachmentMu ever takes stateMu. It is never held across a blocking
	// channel operation.
	attachmentMu sync.Mutex
	// attachments is the live tool-call attachments, keyed by tool-call id. It is
	// a runtime resource of the host, not session state: it never enters the
	// snapshot and Close sweeps it.
	attachments map[string]*attachment

	// binding is the session-scoped grouping, swapped only while no run is in
	// flight.
	binding *binding
	// desired is the configuration target setters write; applied is what the
	// running or next run uses. Both are whole-pointer swaps.
	desired atomic.Pointer[turnConfig]
	applied atomic.Pointer[turnConfig]

	// The three in-flight slots (all guarded by stateMu):
	run   *activeRun
	shell *activeShell
	maint *activeMaint
	// gate is the compaction gate. It travels inside the snapshot, never as an
	// event of its own.
	gate GateSnapshot

	// snapshot is the last published Snapshot; frozen is the copy taken by
	// finalize, after which Snapshot() stops reading the live fields.
	snapshot atomic.Pointer[Snapshot]
	frozen   atomic.Pointer[Snapshot]

	// closed reports the finalizer has run to completion (closeDone) and carries
	// its error.
	closeOnce sync.Once
	closeDone chan struct{}
	closeErr  error

	// --- shared collaborators (spec §5): they survive a binding swap -------
	store     SessionStore
	creds     *provider.CredentialStore
	cwd       string
	trust     *trust.Manager
	reloader  Reloader
	mcp       *mcp.Manager
	plugins   *plugin.Manager
	memstore  *memory.Store
	jobs      *runtime.SubAgentJobs
	schedule  *agenttool.Schedule
	reminders *runtime.ReminderRegistry

	// --- host-held per-binding projections (spec §5) -----------------------
	// toolsSnapshot is the only truth for Snapshot.Tools; agentCtx.Tools is the
	// run goroutine's private execution copy and is rewritten mid-run.
	toolsSnapshot []agentcore.AgentTool
	mcpStatus     []ServerStatus
	// shellInst is the session shell (nil when tools are disabled); shell is the
	// in-flight /sh registration, a different thing (see the field above).
	shellInst *sessionshell.Shell
	bashJobs  *agenttool.BashJobStore
	// skillRefs is the frozen lightweight projection built at assembly, so a
	// snapshot publish never recomputes a skill's parameter hint.
	skillRefs []SkillRef

	// commandCatalog is the pure-value metadata of every slash command
	// (Commands() and completion read it; it holds no closure).
	commandCatalog []CommandInfo

	// --- guarded bookkeeping ----------------------------------------------
	closing      bool
	reporting    int
	reportIdle   chan struct{}
	usageInfo    UsageInfo
	trustInfo    TrustInfo
	reloadState  ReloadState
	resumeHint   string
	resumeFrozen string
	// replayPrefix holds the part of a resumed conversation that sits before the
	// agent context (it is non-empty only when the context starts at a compaction
	// checkpoint). The live context is appended to it when a front-end asks for
	// the replayed history, so turns produced after the resume are never lost.
	// nil for a fresh session, where the context itself is the history.
	replayPrefix agentcore.MessageList
	// lastBtw / lastBtwBase exist for the cli.Host surface only; the TUI does
	// not run /btw, so they stay zero.
	lastBtw     *agentcore.AgentContext
	lastBtwBase int

	// --- live history projection (view.go) ---------------------------------
	// viewRev is a separate revision counter for HistorySnapshot/ViewChanged. It
	// only advances when the committed history content actually changes, so a
	// reload that keeps the message list untouched leaves it (and any
	// historySnapshotId derived from it) stable.
	viewRev uint64
	// viewHistory is the last history published through ViewChanged (deep copy).
	viewHistory agentcore.MessageList
	// pendingViews holds snapshots staged by the loop's OnHistoryCommit callback,
	// in production order; the pump pops them when translating the matching event.
	pendingViews []pendingView

	// --- close/cancel results ----------------------------------------------
	// runSaveWarning is the last run's end-of-run persistence failure, kept so
	// CloseResult can report it even if the Done frame was dropped during close.
	runSaveWarning error
	// closeResult is the finalizer's recorded outcome; valid once closeDone is
	// closed.
	closeResult CloseResult

	// jobScope tags every run context this host starts, so background sub-agent
	// jobs remember which host launched them. One scope per host (not per
	// session): a /new or /resume on the same host still receives its surviving
	// background jobs' reports, while a second host sharing the same registry
	// never sees them.
	jobScope *jobScopeToken
}

// New builds a host from spec and prompter: it assembles the session (store,
// binding, tools, trust, hooks, telemetry, compaction plan, slash registry),
// publishes the first snapshot and starts the session-scoped dispatcher.
//
// The five channels are all required. drop is closed by the finalizer, so a nil
// drop would make every Close panic and would leave a blocked sender with
// nothing to select on; events carries the frames; txSignal wakes the dispatcher
// and holds at most one pending signal because publishLocked only ever sends
// non-blockingly; stopDrain and drained stop and join the drain side.
func New(spec Spec, p Prompter) (Host, error) {
	return NewContext(context.Background(), spec, p)
}

// NewContext is New with a caller context that bounds the assembly
// (spec-acp-osc §4.1). The context reaches every cancellable step — the
// SessionStart hook dispatch in wireHooks is the blocking one — and is checked
// at each boundary in between; a context cancelled before assembly finishes
// makes NewContext fail rather than returning a half-built host. The ACP host
// factory passes the session/new (or load/resume) request context here so a
// cancelled request aborts the build instead of leaking a host.
//
// New(spec, p) is NewContext(context.Background(), spec, p).
func NewContext(ctx context.Context, spec Spec, p Prompter) (Host, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	h := &agentHost{
		spec:        spec,
		prompter:    p,
		events:      make(chan Event, eventChanCap),
		txSignal:    make(chan struct{}, 1),
		stopDrain:   make(chan struct{}),
		drained:     make(chan struct{}),
		drop:        make(chan struct{}),
		closeDone:   make(chan struct{}),
		reportIdle:  make(chan struct{}),
		attachments: make(map[string]*attachment),
		jobScope:    &jobScopeToken{},
		queueWake:   make(chan struct{}),
		idleKick:    make(chan struct{}, 1),
		// Spec.Approve is only the construction-time seed for sessionTrusted; it
		// is never read again (a later ClearSessionGrants must not resurrect it).
		sessionTrusted:  spec.Approve,
		denySideEffects: spec.DenySideEffects,
	}
	close(h.reportIdle) // idle until the first report takes the window
	if err := h.assemble(ctx); err != nil {
		return nil, err
	}
	go h.dispatch()
	if spec.SubAgentDelivery == SubAgentDeliveryAutoIdle && h.jobs != nil {
		go h.idleSubAgentWatcher()
	}
	return h, nil
}

// AttachTool attaches a front-end to one live tool call.
//
// It holds stateMu and attachmentMu together, in that order, so "the call is
// still there" and "nobody attached yet" are decided in one critical section: a
// concurrent End() either removes the call before this runs (ErrNoSuchCall) or
// waits, and cannot slip between the lookup and the attach.
//
// The error priority is fixed: a closing host answers ErrClosed always, before
// ErrNoSuchCall, because the finalizer has already detached (or is about to
// detach) every attachment and a new one could never be served; a call that is
// unknown or already ended answers ErrNoSuchCall; a call somebody already
// attached to answers ErrAttached. `attached` is never cleared — a detach does
// not make the call attachable again, since the tool may already be winding
// down on Detached() and re-entering would give one call two lifetimes.
func (h *agentHost) AttachTool(callID string) (ToolAttachment, error) {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	if h.closing {
		return ToolAttachment{}, ErrClosed
	}
	h.attachmentMu.Lock()
	defer h.attachmentMu.Unlock()
	a := h.attachments[callID]
	if a == nil || a.ended {
		return ToolAttachment{}, ErrNoSuchCall
	}
	if a.attached {
		return ToolAttachment{}, ErrAttached
	}
	a.attached = true
	// Closed exactly once: only the false→true transition above reaches here.
	close(a.attachCh)
	return ToolAttachment{Views: a.views, Send: a.sendInput, Detach: a.shutdown}, nil
}

// Events returns the channel every frame is delivered on.
func (h *agentHost) Events() <-chan Event {
	return h.events
}

// Snapshot returns the last published snapshot: a value copy of everything a
// front-end renders. It never derives Operation from the live slots and never
// samples MCP or the job registry.
func (h *agentHost) Snapshot() Snapshot {
	if f := h.frozen.Load(); f != nil {
		return *f
	}
	if s := h.snapshot.Load(); s != nil {
		return *s
	}
	return Snapshot{Operation: OpIdle, InputQueueable: true}
}

// ResumeHint returns the command that reopens this session, or "" when there is
// nothing to reopen. After closing it returns the frozen value: a closed host
// does not look at the store again.
func (h *agentHost) ResumeHint() string {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	if h.frozen.Load() != nil || h.closing {
		return h.resumeFrozen
	}
	return h.resumeHint
}

// ResumeHintBeforeClose returns the hint captured when the host started closing
// — the value ResumeHint reports from then on. It is the empty string until
// Close runs (nothing is frozen yet), and it is what a caller compares against
// ResumeHint() after Close: the two agree, and neither re-reads the store.
func (h *agentHost) ResumeHintBeforeClose() string {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return h.resumeFrozen
}

// Commands returns the frozen slash-command catalog: every command a front-end
// lists and completes, including the four late-installed ones (/mcp /jobs /sh
// /trust). It holds no closure — Invoke rebuilds a registry per call.
func (h *agentHost) Commands() []CommandInfo {
	h.stateMu.Lock()
	cat := h.commandCatalog
	h.stateMu.Unlock()
	if cat == nil {
		return nil
	}
	out := make([]CommandInfo, len(cat))
	copy(out, cat)
	return out
}

// replOnly is the set of slash commands that exist in the shared registry only
// so /help can list them: their action is empty and only the line REPL can run
// them. Invoke maps a hit here to ErrUnsupported. It is read-only after
// initialisation, so a package-level map is enough.
var replOnly = map[string]bool{
	"fork":   true,
	"clone":  true,
	"tree":   true,
	"rewind": true,
	"export": true,
	"import": true,
	"copy":   true,
	"dream":  true,
	"goal":   true,
	"btw":    true,
}

// runPhase is what the foreground run is doing right now. It never changes the
// run's identity: an auto-compaction runs on the same context and the same
// cancellation as the turn around it, so no new RunID is allocated and no keys
// are taken away from the front-end.
type runPhase int

const (
	// phasePrompt is an ordinary turn.
	phasePrompt runPhase = iota
	// phaseAutoCompact is the compaction the loop runs mid-turn when the context
	// crosses its threshold. It inherits every prompt semantic and only changes
	// what Snapshot.Operation displays.
	phaseAutoCompact
)

// activeRun is the single foreground run. done is closed once the pump goroutine
// has fully exited, including its Done frame.
type activeRun struct {
	runID  string
	prompt QueuedPrompt
	cancel context.CancelFunc
	phase  runPhase
	// finished is set under stateMu before the pump emits its Done frame. It
	// separates "the run is over" (Cancel answers false from the moment Done is
	// visible) from "the run slot is cleared" (the deferred finish still needs
	// the slot to hold any prompt submitted between Done and the post-Done pop,
	// so that prompt queues instead of racing into an idle start).
	finished bool
	done     chan struct{}
	// ctx is the run's own context, the one cancel cancels. The pump hands it to
	// the loop, so one cancellation reaches the provider request, the compaction
	// it triggers and the question tool alike.
	ctx context.Context
	// autoRun marks a synthetic idle sub-agent report run (Origin=subagent_report).
	// Owner detach cancels only such runs, never a human run or an async child.
	autoRun bool
	// cancelCause records why an auto-run was cancelled (ErrOwnerDetached when
	// the owner detached). Guarded by stateMu.
	cancelCause error
	// deliveryBatch carries the durable reservations for a synthetic idle report
	// run until the pump appends the messages and the driver persists them.
	deliveryBatch *runtime.DeliveryBatch
	// compactionProviderHeld records that this run ended inside a provider-held
	// auto compaction: the auto gate must survive fin so the session stays in
	// compaction mode until the operator explicitly retries.
	compactionProviderHeld bool
}

// maintKind names the single maintenance operation that may be in flight. There
// is deliberately no zero "none" kind: idle is `maint == nil`, so the two
// representations cannot disagree.
type maintKind int

const (
	// maintCompactAttempt is one attempt of a manual /compact, including the
	// sticky gate between two attempts.
	maintCompactAttempt maintKind = iota
	// maintAutoReload is the automatic reload before a run starts.
	maintAutoReload
	// maintReload is an explicit /reload.
	maintReload
	// maintRebuild is /rebuild.
	maintRebuild
	// maintMCP is a /mcp state change (SetMCP, including the /mcp <server> on|off
	// command): the manager dials off-lock and the tool set is realigned under
	// stateMu, so the whole switch must own the session.
	maintMCP
	// maintFetch is a /models fetch (FetchModels): the endpoint request is a
	// network wait that rewrites the desired catalog a run's model resolution
	// reads, so it owns the session too.
	maintFetch
	// maintNewResume is /new or /resume re-assembly.
	maintNewResume
)

// activeMaint is the single maintenance operation. cancel is non-nil only for
// maintCompactAttempt and maintRebuild; every other kind is not cancellable and
// is waited out instead (a reload and a /mcp switch close connections before
// they return, and a fetch bounds its own request). payload carries the pending
// prompt of a maintAutoReload — a later Submit replaces its text/content/display
// wholesale and keeps the first id.
type activeMaint struct {
	kind    maintKind
	cancel  context.CancelFunc
	done    chan struct{}
	payload *QueuedPrompt
}

// activeShell is the third wait slot: the /sh command running outside both run
// and maintenance (it may coexist with a run, and only one may be in flight).
// The shell instance it runs on is a binding-derived field; this is only the
// registration.
type activeShell struct {
	done   chan struct{}
	cancel context.CancelFunc
}

// reportInputs is what withReport takes out under stateMu and a report reads
// outside it. It is deliberately not the publish input set: these are the
// objects the four reports and SessionView actually touch off-lock, so the host
// can hand them over without also handing over its own state.
//
// agentCtx is shared rather than copied because a report only runs while no run
// and no maintenance op is in flight (withReport refuses otherwise), so the
// message list has no concurrent writer. history is the one exception: it is
// deep-copied inside the lock because SessionView hands it to a front-end that
// keeps it while later runs append to the live list.
type reportInputs struct {
	store      SessionStore
	creds      *provider.CredentialStore
	agentCtx   *agentcore.AgentContext
	reg        *agenttool.ToolRegistry
	telemetry  *cli.TelemetryHolder
	memstore   *memory.Store
	header     session.SessionHeader
	reminders  *runtime.ReminderRegistry
	cwd        string
	desired    *turnConfig
	applied    *turnConfig
	trustInfo  TrustInfo
	trustMgr   *trust.Manager
	memoryRoot string
	skills     []*runtime.Skill
	slashReg   *runtime.SlashRegistry
	hookDeps   run.HookDeps
	dispatcher *hooks.Dispatcher
	onEvent    func(agentcore.AgentEvent)
	curLeaf    string
	persisted  int
	compacted  bool
	history    agentcore.MessageList
}
