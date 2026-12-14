package agenthost

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/runtime"
)

// This file defines the command face (spec-tui-host-split §4.3): the Host
// interface a front-end drives, the host implementation's skeleton, and the
// in-flight state types the state matrix is expressed in.
//
// A host owns one session. It holds at most one foreground run, at most one
// maintenance operation, and at most one /sh in flight; everything a front-end
// sees about those is published atomically into a Snapshot, so a front-end can
// read at any moment and never blocks the host. Control decisions are made from
// the derived states below, never from Snapshot.Operation (which is a display
// projection only).
//
// In this phase only the shape exists: New builds the skeleton and its
// channels, AttachTool reports "no such call" because nothing registers
// attachments yet, and every other method is a stub that panics. The behaviour
// lands with the migration.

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

	// Tool interaction. It is tool-agnostic: the host never interprets Kind or
	// Data. It takes no context because a front-end calls it locally with no
	// cancellation or timeout semantics; its only errors are ErrNoSuchCall,
	// ErrAttached and ErrClosed.
	AttachTool(callID string) (ToolAttachment, error)

	Events() <-chan Event
}

// Compile-time proof that the implementation satisfies the contract.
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

// agentHost is the only Host implementation.
type agentHost struct {
	spec     Spec
	prompter Prompter

	// stateMu guards the run, maintenance and shell slots, the compaction gate,
	// the queue, the revision counter and transmit queue, the binding, and the
	// reporting counters. The two configuration pointers are atomics read and
	// written with Load/Store; stateMu only makes a read-modify-write of them
	// pair up with a publish. It is never held across a provider request, an MCP
	// call, a disk read, or an event send.
	stateMu sync.Mutex

	// rev is the monotonically increasing revision of session-scoped frames.
	rev uint64
	// txq holds session-scoped frames waiting for the single dispatcher.
	txq []Event
	// nextQueueID allocates QueuedPrompt ids. It increments once per new pending
	// prompt and never again for that prompt's later transitions.
	nextQueueID uint64

	events    chan Event    // the one event channel a front-end reads
	txSignal  chan struct{} // dispatcher wake-up, capacity one
	stopDrain chan struct{} // closed to stop the dispatcher and drainer
	drained   chan struct{} // closed when the drainer has exited
	drop      chan struct{} // closed at close time to release blocked senders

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
}

// New builds a host from spec and prompter. In this phase it creates the
// skeleton and the five channels and nothing else: it starts no goroutine and
// reads nothing from disk, so a caller can construct a host without side
// effects.
//
// The five channels are all required. drop is closed by the finalizer, so a nil
// drop would make every Close panic and would leave a blocked sender with
// nothing to select on; events carries the frames; txSignal wakes the dispatcher
// and holds at most one pending signal because publishLocked only ever sends
// non-blockingly; stopDrain and drained stop and join the drain side.
func New(spec Spec, p Prompter) (Host, error) {
	h := &agentHost{
		spec:      spec,
		prompter:  p,
		events:    make(chan Event, eventChanCap),
		txSignal:  make(chan struct{}, 1),
		stopDrain: make(chan struct{}),
		drained:   make(chan struct{}),
		drop:      make(chan struct{}),
	}
	return h, nil
}

// AttachTool attaches a front-end to one live tool call. Nothing registers
// attachments in this phase, so every call reports "no such call" — which is the
// correct answer for an empty attachment table, not a placeholder.
func (h *agentHost) AttachTool(callID string) (ToolAttachment, error) {
	return ToolAttachment{}, ErrNoSuchCall
}

// Events returns the channel every frame is delivered on.
func (h *agentHost) Events() <-chan Event {
	return h.events
}

// The remaining Host methods are stubs for the current phase: their behaviour
// (the pump, the queue, the gate, the close protocol, the reports) arrives with
// the migration, and inventing a partial answer now would only hide which of
// them is real. Each panics with its own name so a front-end wired too early
// fails loudly and names the method.

func (h *agentHost) Snapshot() Snapshot {
	panic("agenthost: Snapshot not implemented before P3")
}

func (h *agentHost) SubAgentsSnapshot() ([]SubAgentSnapshot, uint64) {
	panic("agenthost: SubAgentsSnapshot not implemented before P3")
}

func (h *agentHost) ResumeHint() string {
	panic("agenthost: ResumeHint not implemented before P3")
}

func (h *agentHost) ResumeHintBeforeClose() string {
	panic("agenthost: ResumeHintBeforeClose not implemented before P3")
}

func (h *agentHost) Commands() []CommandInfo {
	panic("agenthost: Commands not implemented before P3")
}

func (h *agentHost) SessionView() (SessionView, error) {
	panic("agenthost: SessionView not implemented before P3")
}

func (h *agentHost) StatusReport() (string, error) {
	panic("agenthost: StatusReport not implemented before P3")
}

func (h *agentHost) SessionReport() (string, error) {
	panic("agenthost: SessionReport not implemented before P3")
}

func (h *agentHost) MemoryReport() (string, error) {
	panic("agenthost: MemoryReport not implemented before P3")
}

func (h *agentHost) PerfReport(reset bool) (string, error) {
	panic("agenthost: PerfReport not implemented before P3")
}

func (h *agentHost) Submit(ctx context.Context, req SubmitRequest) (SubmitResult, error) {
	panic("agenthost: Submit not implemented before P3")
}

func (h *agentHost) Cancel() bool {
	panic("agenthost: Cancel not implemented before P3")
}

func (h *agentHost) NewSession(ctx context.Context) (SessionResult, error) {
	panic("agenthost: NewSession not implemented before P3")
}

func (h *agentHost) Resume(ctx context.Context, id string) (SessionResult, error) {
	panic("agenthost: Resume not implemented before P3")
}

func (h *agentHost) ListSessions(ctx context.Context, limit int) ([]SessionSummary, error) {
	panic("agenthost: ListSessions not implemented before P3")
}

func (h *agentHost) Close(ctx context.Context) error {
	panic("agenthost: Close not implemented before P3")
}

func (h *agentHost) Compact(ctx context.Context) (CompactResult, error) {
	panic("agenthost: Compact not implemented before P3")
}

func (h *agentHost) Rebuild(ctx context.Context) (RebuildResult, error) {
	panic("agenthost: Rebuild not implemented before P3")
}

func (h *agentHost) Reload(ctx context.Context) (ReloadResult, error) {
	panic("agenthost: Reload not implemented before P3")
}

func (h *agentHost) SetModel(ctx context.Context, id string) (SetResult, error) {
	panic("agenthost: SetModel not implemented before P3")
}

func (h *agentHost) SetThinking(ctx context.Context, l agentcore.ThinkingLevel) (SetResult, error) {
	panic("agenthost: SetThinking not implemented before P3")
}

func (h *agentHost) SetMCP(ctx context.Context, name string, on bool) (SetResult, error) {
	panic("agenthost: SetMCP not implemented before P3")
}

func (h *agentHost) FetchModels(ctx context.Context) (FetchResult, error) {
	panic("agenthost: FetchModels not implemented before P3")
}

func (h *agentHost) ListModels(ctx context.Context) ([]ModelChoice, error) {
	panic("agenthost: ListModels not implemented before P3")
}

func (h *agentHost) ListSkills() []SkillRef {
	panic("agenthost: ListSkills not implemented before P3")
}

func (h *agentHost) Skills() []*runtime.Skill {
	panic("agenthost: Skills not implemented before P3")
}

func (h *agentHost) SkillDetail(name string) (SkillInfo, bool) {
	panic("agenthost: SkillDetail not implemented before P3")
}

func (h *agentHost) ComposePrompt(prompt string, skills []SkillSelection) (ComposedPrompt, error) {
	panic("agenthost: ComposePrompt not implemented before P3")
}

func (h *agentHost) Invoke(ctx context.Context, line string) (Outcome, error) {
	panic("agenthost: Invoke not implemented before P3")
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
	done   chan struct{}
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
	// maintMCP is a /mcp state change.
	maintMCP
	// maintFetch is a /models fetch.
	maintFetch
	// maintNewResume is /new or /resume re-assembly.
	maintNewResume
)

// activeMaint is the single maintenance operation. cancel is non-nil only for
// maintCompactAttempt and maintRebuild; every other kind is not cancellable
// (the underlying work closes connections before it returns). payload carries
// the pending prompt of a maintAutoReload — a later Submit replaces its
// text/content/display wholesale and keeps the first id.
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
// The fields arrive with the migration:
//
//	store     SessionStore          — session reads and the resume hint
//	reg       *agenttool.ToolRegistry — the tool list in /status
//	telemetry *cli.TelemetryHolder   — the /status and /perf counters
//	memstore  *memory.Store          — the /memory report
//	header    session.SessionHeader  — the session identity in /session
//	reminders *runtime.ReminderRegistry — the reminder list in /session
//	cwd       string                 — the working directory every report names
//	desired   *turnConfig            — the target configuration
//	applied   *turnConfig            — the running configuration
//	trustInfo TrustInfo              — the directory trust state
//	history   agentcore.MessageList  — SessionView only, deep-copied under the
//	                                    lock because the run goroutine keeps
//	                                    appending to the live list
//
// The struct is empty in this phase; the fields land with withReport.
type reportInputs struct{}
