// This file binds the full-screen TUI to the real agent run seam and the local
// session store (US-009, FR-16/17). It is the TUI counterpart to the REPL's
// replDeps + streamRun + cli.PersistTurn plumbing (internal/cli/repl): it
// assembles an AgentContext + RunConfig from the model's Options, feeds them to
// the event bridge (bridge.go's startRun → runtime.StartRun/DrainStream), and
// persists the growing conversation to ~/.pigo/sessions after each turn.
//
// It deliberately imports the SHARED lower-level packages the REPL also uses
// (session, runtime, provider, cli, cli/run, cli/headless, cli/ui) rather than
// the repl package itself, so the two entry paths share one store and one
// run-config shape without an import cycle (repl and tui are siblings; prompts
// imports tui, so tui must not reach back into repl/prompts).
package tui

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/cli"
	"github.com/roberChen/pigo/internal/cli/headless"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/cli/ui"
	"github.com/roberChen/pigo/internal/compaction"
	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/hooks"
	"github.com/roberChen/pigo/internal/mcp"
	"github.com/roberChen/pigo/internal/memory"
	"github.com/roberChen/pigo/internal/plugin"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/session"
	"github.com/roberChen/pigo/internal/trust"
)

// runSession holds the assembled per-session state for a TUI run: the persisted
// store + header, the growing conversation context, the live (mutable) run
// config, and the tool/credential collaborators. It mirrors the subset of
// repl.replDeps the TUI needs, and owns the same session-tree cursor bookkeeping
// (curLeaf / persisted) so each turn is persisted as a branch rather than a
// flattening rewrite.
type runSession struct {
	store     *session.Store
	header    session.SessionHeader
	agentCtx  *agentcore.AgentContext
	live      *cli.LiveConfig
	reg       *agenttool.ToolRegistry
	reminders *runtime.ReminderRegistry
	schedule  *agenttool.Schedule
	// mcp is the connected MCP server manager (nil when none are configured), used
	// to re-advertise tools when a server announces a list change.
	mcp *mcp.Manager
	// jobs is the background sub-agent registry shared by the sub-agent tools. It is
	// wired onto the follow-up seam so a finished background child's report reaches
	// the model as a user turn. nil when no sub-agent tools are present.
	jobs  *runtime.SubAgentJobs
	creds *provider.CredentialStore

	// cwd is the directory pigo was launched in, captured once at session
	// assembly. It is the trust key and the /status environment display.
	cwd string
	// trust persists project-trust decisions (US-018, #134). It is nil when
	// trust is disabled (store could not be loaded / no cwd); when nil /status
	// reports "disabled" and the trust-gated hook layer is skipped.
	trust *trust.Manager
	// slash is the shared slash-command registry the TUI consults exactly as the
	// REPL does. It is assembled per-session against the live config (withSession
	// rebinds the model's registry to this one) so /model switches reach it.
	slash *runtime.SlashRegistry
	// telemetry holds the retained per-run telemetry events (US-001, #291) and
	// the cumulative accumulator that sums metrics across all runs in the
	// session. The run loop folds each run's TelemetryEvent into it; /status
	// reads it back through the Host contract.
	telemetry *cli.TelemetryHolder

	// memoryRoot is the persistent-memory Store root (empty when memory is
	// disabled). It routes auto-compaction checkpoints and /rebuild recovery to
	// <memoryRoot>/sessions/<id>/, the canonical checkpoint location.
	memoryRoot string
	// memstore is the live persistent-memory Store (nil when memory is disabled).
	// It lets /memory inspect entry counts without re-opening the database.
	memstore *memory.Store

	// dispatcher is the session's hook dispatcher, nil when no hooks are
	// configured (FR-18). hookDeps carries the session id / project dir stamped
	// onto every HookInput and hook process environment.
	dispatcher *hooks.Dispatcher
	hookDeps   run.HookDeps
	// onEvent is the observer chain delivered to every run: the plugin notifier
	// (US-017) with the SessionEnd/PreCompact hook notifier chained after it.
	onEvent func(agentcore.AgentEvent)

	// curLeaf is the id of the on-disk entry the next turn descends from; persisted
	// is the number of agentCtx.Messages already written. persist() appends only
	// Messages[persisted:] as a branch from curLeaf (see cli.PersistTurn).
	curLeaf   string
	persisted int

	// compacted is set when the run loop compacted the context (CompactionEvent):
	// compaction rewrites Messages into a summary + recent tail, which both shrinks
	// the slice below persisted (so an incremental Messages[persisted:] would panic)
	// and invalidates the branch prefix. persist() honors this by re-saving the
	// flattened context linearly and resetting the branch cursor, then clears it.
	compacted bool

	// cancelRun cancels the in-flight run's context; startRun sets it and the
	// two-stage interrupt (Model.interruptFn → interrupt) calls it. It is nil
	// before the first run and after a run is cancelled.
	cancelRun context.CancelFunc
	// cancelCompact cancels an in-flight manual compaction attempt. Compaction is
	// sticky in the TUI (the session stays in its compacting state until one
	// attempt succeeds), so an interrupt must abort the *attempt*, not the state:
	// the summarization request is dropped and the operator gets a retry. It is
	// nil when no attempt is running.
	cancelCompact context.CancelFunc

	// pendingNotice is a note startRun queues onto the run's event channel just
	// before the first event (currently: the prompt attached an image the model
	// cannot accept). It is set while assembling the turn and cleared once queued.
	pendingNotice string

	// lastBtw is the /btw side thread's context from this process and
	// lastBtwBase the background-message index it diverged from. Both are
	// carried on the Host contract for parity with the REPL; the TUI does not
	// run /btw today, so they stay nil/0.
	lastBtw     *agentcore.AgentContext
	lastBtwBase int

	// remote owns the running remote-control server+bridge (remotecontrol.go),
	// nil when /remote-control is off. buildConfig reads it to install the remote
	// confirm seam so risky tool calls route to the paired browser while connected.
	remote *remoteSession

	// queue holds user input submitted while a run is active. The UI goroutine
	// enqueues; buildConfig's runtime seams drain on the run goroutine, so the
	// AgentContext is never mutated concurrently by the UI.
	queue promptQueue

	// opts is the launch configuration, retained so a config reload can rebuild the
	// slash registry (skills, prompt templates, plugins) against the same sources.
	opts Options
	// reloader applies a live configuration reload. nil disables /reload and the
	// automatic pickup of changed config files.
	reloader *run.Reloader
	// skills and plugins are the ones the current slash registry was built from;
	// a reload replaces them before rebuilding it.
	skills  []*runtime.Skill
	plugins *plugin.Manager
}

// newRunSession assembles the run session from the resolved Options, opening the
// shared ~/.pigo/sessions store. When Options carries a ResumeID it loads that
// session's entries and rebuilds the context (the returned history seeds the
// replayed transcript); otherwise it starts a fresh session with a new header.
// It is the production entry; newRunSessionWithStore holds the store-agnostic
// core so tests can drive it against a temp-dir store.
func newRunSession(opts Options) (*runSession, []agentcore.Message, error) {
	store, err := headless.SessionStore()
	if err != nil {
		return nil, nil, err
	}
	return newRunSessionWithStore(store, opts)
}

// newRunSessionWithStore is the store-agnostic core of newRunSession: given an
// already-opened store it resolves resume-vs-fresh, builds the live config and
// collaborators, and returns the session plus the resumed history (nil for a
// fresh session).
func newRunSessionWithStore(store *session.Store, opts Options) (*runSession, []agentcore.Message, error) {
	creds := provider.NewCredentialStore(nil)
	creds.SetOverride(opts.ProviderName, opts.APIKey)

	// cwd is the launch directory, captured once: it stamps fresh sessions, is
	// the trust key, and feeds /status's environment section and the hook layer.
	cwd, _ := os.Getwd()

	now := time.Now().UTC()
	var (
		agentCtx *agentcore.AgentContext
		header   session.SessionHeader
		history  []agentcore.Message
		curLeaf  string
	)
	if opts.ResumeID != "" {
		// Resume the active branch (not every abandoned branch in the file) and
		// continue from the last compaction checkpoint: history replays the whole
		// conversation, the agent's context starts where the summary left off.
		h, path, err := store.LoadPath(opts.ResumeID)
		if err != nil {
			return nil, nil, err
		}
		if h.IsSubAgent() {
			return nil, nil, fmt.Errorf("session %s: %w", opts.ResumeID, session.ErrNotResumableSubAgent)
		}
		history = session.Messages(path)
		curLeaf = session.TipLeaf(path)
		header = h
		sysPrompt := h.SystemPrompt
		if sysPrompt == "" {
			sysPrompt = opts.SysPrompt
		}
		agentCtx = &agentcore.AgentContext{
			SystemPrompt: sysPrompt,
			Messages:     session.MessagesSinceLastCompaction(history),
			Tools:        opts.Tools,
		}
	} else {
		agentCtx = &agentcore.AgentContext{SystemPrompt: opts.SysPrompt, Tools: opts.Tools}
		// Stamp the launch directory onto a fresh session (#526/#524) so the
		// session is attributed to a project and a later /dream pass can distill it
		// under the right scope, mirroring headless/REPL. An unresolvable cwd
		// yields "" (session stays unattributed) rather than aborting.
		header = session.SessionHeader{
			ID:           session.NewID(now),
			CreatedAt:    now,
			UpdatedAt:    now,
			Model:        opts.Model,
			Provider:     opts.ProviderName,
			SystemPrompt: opts.SysPrompt,
			Cwd:          cwd,
		}
	}

	live := &cli.LiveConfig{
		Model:         opts.Model,
		ProviderName:  opts.ProviderName,
		Provider:      opts.Provider,
		BaseURL:       opts.BaseURL,
		Protocol:      opts.Protocol,
		ThinkingLevel: opts.ThinkingLevel,
	}
	// Resolve the compaction plan from the model registry plus config.toml, so a
	// resumed session picks up the current window, ladder, reserve and policy.
	live.RefreshCompaction()
	// Bind the tools' image gate to the live model rather than a snapshot, so a
	// /model switch to a text-only model stops read/view_image handing it a
	// picture (which the wire would reject) without rebuilding the tool set.
	run.AttachImageCapability(opts.Tools, func() bool {
		return provider.ModelSupportsImages(live.ProviderName, live.Model)
	})

	// Project trust (US-018, #134): load the persisted trust store for the
	// launch directory, mirroring the REPL. A load failure (or an unresolvable
	// cwd) is non-fatal: trust is disabled (mgr stays nil) and the TUI still
	// runs — the store is surfaced rather than silently overwritten.
	mgr, mgrErr := trust.NewManager(trust.DefaultPath())
	if mgrErr != nil {
		diag.Diagf("trust store unavailable, trust disabled: %v", mgrErr)
		mgr = nil
	}
	if cwd == "" && mgr != nil {
		diag.Diagf("cannot resolve working directory, trust disabled")
		mgr = nil
	}

	s := &runSession{
		store:     store,
		header:    header,
		agentCtx:  agentCtx,
		live:      live,
		reg:       run.ToolRegistry(opts.Tools),
		reminders: run.TodoReminders(opts.Tools),
		schedule:  agenttool.ScheduleFromTools(opts.Tools),
		jobs:      runtime.SubAgentJobsFromTools(opts.Tools),
		mcp:       opts.MCP,
		creds:     creds,
		cwd:       cwd,
		trust:     mgr,
		slash:     newSlashRegistry(opts, live),
		telemetry: cli.NewTelemetryHolder(),
		curLeaf:   curLeaf,
		// The persisted cursor indexes the agent's context, which after a resumed
		// compaction starts at the checkpoint (history is the full replay).
		persisted:  len(agentCtx.Messages),
		memoryRoot: run.MemoryRootFromTools(opts.Tools),
		memstore:   run.MemoryStoreFromTools(opts.Tools),
		opts:       opts,
		reloader:   opts.Reloader,
		skills:     opts.Skills,
		plugins:    opts.Plugins,
	}
	// /trust is a per-session command (its closure captures mgr + cwd), so it is
	// registered here rather than in newSlashRegistry. A nil mgr is a no-op.
	trust.RegisterCommand(s.slash, mgr, cwd)

	// Bind the tool registry to the MCP manager so /mcp can register a server's
	// tools the moment it connects (not just when a list_changed fires), and so
	// Disable can unregister them.
	if s.mcp != nil {
		s.mcp.BindRegistry(s.reg)
	}

	// Wire hooks uniformly with every other driver (#425): resolve the trust-gated
	// hook set, build the dispatcher, dispatch SessionStart once, and compose the
	// SessionEnd/PreCompact observer with the plugin notifier. Trust is granted by
	// --approve (Options.Approve) or the shared trust store; project-layer hooks
	// only apply when trusted (FR-14). A malformed hook layer disables hooks with a
	// warning rather than failing the TUI launch.
	s.hookDeps = run.HookDeps{SessionID: header.ID, ProjectDir: cwd, WarnLog: diag.Writer(), Shell: run.ShellFromTools(opts.Tools)}
	trusted := opts.Approve || (mgr != nil && mgr.IsTrusted(cwd))
	var baseOnEvent func(agentcore.AgentEvent)
	if n := plugin.NewEventNotifier(opts.Plugins, diag.Writer()); n != nil {
		baseOnEvent = n.Handle
	}
	if set, err := run.ResolveHookSet(cwd, trusted); err != nil {
		diag.Diagf("hooks disabled: %v", err)
		s.onEvent = baseOnEvent
	} else if d := run.BuildDispatcher(set, s.hookDeps); d != nil {
		s.dispatcher = d
		if s.reminders == nil {
			s.reminders = runtime.NewReminderRegistry()
		}
		ssCfg := runtime.RunConfig{Reminders: s.reminders}
		run.DispatchSessionStart(context.Background(), d, &ssCfg, s.hookDeps, sessionStartSource(opts))
		s.reminders = ssCfg.Reminders
		n := hooks.NewHookNotifier(d, s.hookDeps.SessionID, s.hookDeps.ProjectDir)
		s.onEvent = chainTUIEvent(baseOnEvent, n.Handle)
	} else {
		s.onEvent = baseOnEvent
	}
	return s, history, nil
}

// syncMCPTools rewires the live tool set to exactly the tools of the currently
// active MCP servers. It is called after a /mcp toggle: inactive servers' tools
// are unregistered, newly connected servers' tools are registered, and
// agentCtx.Tools is rebuilt in manager order so the next turn advertises the
// change immediately (the manager's dirty flag also makes the loop re-advertise
// on its own). The synthetic system prompt and the non-MCP tools are untouched.
func (s *runSession) syncMCPTools() {
	// A session under construction (or a UI-only test model) may have no context
	// yet; there is nothing to rewire in that case.
	if s.agentCtx == nil {
		return
	}
	var mcpTools []agentcore.AgentTool
	if s.mcp != nil {
		mcpTools = s.mcp.Tools()
	}
	// keep tracks the tools still active; entries are consumed as they are carried
	// over, so a second pass adds only the ones not already in the list.
	keep := make(map[string]bool, len(mcpTools))
	for _, t := range mcpTools {
		keep[t.Name()] = true
	}
	kept := make([]agentcore.AgentTool, 0, len(s.agentCtx.Tools)+len(mcpTools))
	present := make(map[string]bool, cap(kept))
	for _, t := range s.agentCtx.Tools {
		present[t.Name()] = true
		if strings.HasPrefix(t.Name(), mcp.ToolNamePrefix) {
			if keep[t.Name()] {
				delete(keep, t.Name())
				kept = append(kept, t)
			} else {
				delete(present, t.Name())
				if s.reg != nil {
					s.reg.Unregister(t.Name())
				}
			}
			continue
		}
		kept = append(kept, t)
	}
	for _, t := range mcpTools {
		if !keep[t.Name()] {
			continue
		}
		delete(keep, t.Name())
		if present[t.Name()] {
			continue // a retained tool already claims this name
		}
		if s.reg != nil {
			if _, ok := s.reg.Get(t.Name()); !ok {
				_ = s.reg.Register(t)
			}
		}
		kept = append(kept, t)
		present[t.Name()] = true
	}
	s.agentCtx.Tools = kept
}

// sessionStartSource maps the resolved run options to the SessionStart source
// tag: "resume" when continuing an existing session, "startup" otherwise.
func sessionStartSource(opts Options) string {
	if opts.ResumeID != "" {
		return "resume"
	}
	return "startup"
}

// chainTUIEvent composes the plugin notifier with the hook notifier into one
// observer; a nil operand is identity.
func chainTUIEvent(prev, next func(agentcore.AgentEvent)) func(agentcore.AgentEvent) {
	if prev == nil {
		return next
	}
	if next == nil {
		return prev
	}
	return func(ev agentcore.AgentEvent) {
		prev(ev)
		next(ev)
	}
}

// buildConfig assembles the RunConfig for one turn from the live config and
// collaborators. It replicates repl.streamRun's assembly (same LoopConfig fields,
// tool registry and reminders) minus the interactive trust confirmation hook: the
// TUI has no stdin prompt to confirm side-effect tool calls on, so tools run
// under the trust granted up front by --approve (Options.Approve) rather than a
// per-call BeforeToolCall prompt. The stream fn is derived from the live provider
// and the API key resolved through the credential store, exactly as the REPL does.
func (s *runSession) buildConfig() runtime.RunConfig {
	// Configuration a command in the session changed is applied before the turn is
	// built, so the turn runs with what the session is configured for now.
	s.live.SyncConfig()
	cfg := runtime.RunConfig{
		LoopConfig: runtime.LoopConfig{
			Model:         s.live.Model,
			Provider:      s.live.ProviderName,
			ThinkingLevel: s.live.ThinkingLevel,
			Stream:        provider.StreamFnFromProvider(s.live.Provider),
			GetAPIKey:     s.creds.GetAPIKey,
		},
		Batch: agenttool.BatchConfig{
			ToolExecutorConfig: agenttool.ToolExecutorConfig{
				Registry: s.reg,
			},
		},
		Reminders:  s.reminders,
		SessionID:  s.header.ID,
		MemoryRoot: s.memoryRoot,
	}
	// Every TUI turn runs with the session's resolved compaction plan, so a model
	// switch that re-resolved it (see /model) lands on the very next turn instead
	// of leaving the previous model's window in place.
	run.AttachCompaction(&cfg, s.live.Compaction)
	// Per-turn wiring of the tool-execution + Stop seams; nil dispatcher is a
	// no-op so the hot path pays nothing when no hooks are configured (FR-18).
	if s.dispatcher != nil {
		run.InstallSeams(&cfg, s.dispatcher, s.hookDeps)
	}
	// Due session-local reminders ride the follow-up seam (issue #565); a nil
	// scheduler (no schedule_* tools) leaves the seam unwired.
	// Background sub-agent reports and due reminders ride the follow-up seam.
	cfg.GetFollowUpMessages = run.FollowUps(s.jobs, s.schedule)
	// Human input wins over background follow-ups at both boundaries: immediately
	// after a tool batch, and before the run would settle. Queue drains happen on
	// the run goroutine, keeping AgentContext ownership unchanged.
	cfg.GetSteeringMessages = func(context.Context) []agentcore.AgentMessage {
		return s.drainQueuedPrompts()
	}
	previousFollowUps := cfg.GetFollowUpMessages
	cfg.GetFollowUpMessages = func(ctx context.Context, agentCtx *agentcore.AgentContext) []agentcore.AgentMessage {
		if msgs := s.drainQueuedPrompts(); len(msgs) > 0 {
			return msgs
		}
		if previousFollowUps != nil {
			return previousFollowUps(ctx, agentCtx)
		}
		return nil
	}
	run.AttachMCP(&cfg, s.mcp)
	// When remote control is active, route side-effect tool-call confirmations to
	// the paired browser (no-op when no client is connected or the cwd is trusted,
	// so the non-remote path is unchanged). The trust manager is read from the
	// shared store; a nil manager disables the seam.
	if s.remote != nil {
		if mgr, err := trust.NewManager(trust.DefaultPath()); err == nil {
			cfg.Batch.ToolExecutorConfig.BeforeToolCall = remoteConfirmSeam(s.remote, mgr, s.hookDeps.ProjectDir)
		}
	}
	return cfg
}

// drainQueuedPrompts converts accepted UI inputs into ordinary user messages.
// It runs on the loop goroutine; queuedPrompt strings are immutable values.
func (s *runSession) drainQueuedPrompts() []agentcore.AgentMessage {
	items := s.queue.drain()
	if len(items) == 0 {
		return nil
	}
	msgs := make([]agentcore.AgentMessage, 0, len(items))
	for _, item := range items {
		content, err := ui.BuildUserContent(item.prompt)
		if err != nil {
			content = agentcore.ContentList{agentcore.NewTextContent(item.prompt)}
		}
		msgs = append(msgs, agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: content})
	}
	return msgs
}

// rebuildDoneMsg reports the outcome of a manual /rebuild to the model: summary
// is the status line to show in the transcript, body is the checkpoint text the
// context now starts from (empty for a no-op or a failure), and err is set when
// the rebuild failed (the context is then left unchanged).
type rebuildDoneMsg struct {
	summary string
	body    string
	err     error
}

// rebuildCmd runs a context rebuild off the tea loop (the no-checkpoint fallback
// makes a summarization LLM call, so it must not block the UI goroutine) and
// yields a rebuildDoneMsg the model folds into the transcript. It mirrors the
// REPL's runManualRebuild.
func (s *runSession) rebuildCmd() tea.Cmd {
	return func() tea.Msg {
		res, err := s.rebuild()
		return rebuildDoneMsg{summary: res.summary, body: res.body, err: err}
	}
}

// rebuildResult is what rebuild reports back: the status line for the transcript
// and the checkpoint text the context now starts from, so /rebuild can show what
// it collapsed the history into the way a compaction does.
type rebuildResult struct {
	summary string
	body    string
}

// rebuild reconstructs the shared context from the session's persisted checkpoint
// (collapsing the pre-watermark prefix to the checkpoint summary and preserving
// the recent tail verbatim), falling back to lossy compaction when no checkpoint
// exists. It replaces agentCtx.Messages in place on success and flags compacted
// so persist() re-saves the flattened context linearly (as after a /compact).
func (s *runSession) rebuild() (rebuildResult, error) {
	msgs := s.agentCtx.Messages
	before := compaction.EstimateContextTokens(msgs).Tokens
	// Checkpoints live under <memoryRoot>/sessions/<id>/; recover from the same
	// root the loop writes to. Empty when memory is disabled — RebuildFromCheckpoint
	// then falls back to lossy compaction.
	memoryRoot := s.memoryRoot
	cfg := s.buildConfig()
	res, err := runtime.RebuildFromCheckpoint(context.Background(), msgs, s.header.ID, memoryRoot, &cfg, nil)
	if err != nil {
		return rebuildResult{}, err
	}
	if res.NoOp {
		return rebuildResult{summary: fmt.Sprintf("nothing to rebuild (%d tokens, %d messages)", before, len(msgs))}, nil
	}
	s.agentCtx.Messages = res.Messages
	s.compacted = true
	source := "checkpoint"
	if !res.FromCheckpoint {
		source = "compaction (no checkpoint)"
	}
	return rebuildResult{
		summary: fmt.Sprintf("context rebuilt from %s: %d → %d tokens, collapsed %d messages, kept %d",
			source, res.TokensBefore, res.TokensAfter, res.SummarizedCount, res.KeptCount),
		body: res.Event().Summary,
	}, nil
}

// compactDoneMsg reports the outcome of one manual /compact attempt: summary is
// the status line for the transcript, ev is the compaction in the loop's event
// shape (for the card, the context meter and the PreCompact hook), applied says
// whether the context was actually replaced, noop says the cut point left nothing
// to summarize, and err is set when the attempt failed — in which case the
// context is unchanged and the attempt can simply be retried.
type compactDoneMsg struct {
	summary string
	ev      agentcore.CompactionEvent
	applied bool
	noop    bool
	err     error
}

// compactCmd runs one manual compaction attempt off the tea loop (it is a
// summarization LLM call, so it must not block the UI goroutine) and yields a
// compactDoneMsg the model folds into the transcript. It mirrors the REPL's
// /compact handling.
//
// The attempt runs under a cancellable context recorded on the session, so an
// interrupt drops the in-flight summarization request instead of leaving a
// request running that nobody waits for. Cancelling the attempt is not an exit
// from the compacting state — a failed or aborted attempt is retried.
func (s *runSession) compactCmd() tea.Cmd {
	ctx, cancel := context.WithCancel(context.Background())
	s.cancelCompact = cancel
	return func() tea.Msg {
		defer func() {
			s.cancelCompact = nil
			cancel()
		}()
		res, err := s.compact(ctx)
		if err != nil {
			return compactDoneMsg{err: err}
		}
		return compactDoneMsg{summary: res.summary, ev: res.ev, applied: res.applied, noop: res.noop}
	}
}

// compactResult is what compact reports back: the transcript line, the event,
// whether the context changed, and whether there was nothing to fold.
type compactResult struct {
	summary string
	ev      agentcore.CompactionEvent
	applied bool
	noop    bool
}

// compact performs one manual compaction of the live context, the same flow the
// loop runs when it crosses the threshold (runtime.CompactContext), and installs
// the rebuilt list in place. It must only run while no run is in flight: the pump
// goroutine owns agentCtx.Messages during a run.
//
// The compaction event goes through the session's observer chain, so a manual
// /compact reaches the PreCompact hook (with the manual trigger) and subscribed
// plugins exactly like an automatic one.
func (s *runSession) compact(ctx context.Context) (compactResult, error) {
	cfg := s.buildConfig()
	res, err := runtime.CompactContext(ctx, s.agentCtx.Messages, &cfg, "manual")
	if err != nil {
		return compactResult{}, err
	}
	if s.onEvent != nil {
		s.onEvent(res.Event)
	}
	if res.NoOp {
		return compactResult{
			summary: fmt.Sprintf("nothing to compact (%s tokens, %d messages)",
				humanizeInt(res.Event.TokensBefore), len(res.Messages)),
			ev:   res.Event,
			noop: true,
		}, nil
	}
	s.agentCtx.Messages = res.Messages
	s.compacted = true
	return compactResult{
		summary: fmt.Sprintf("context compacted: %s → %s tokens, summarized %d messages, kept %d",
			humanizeInt(res.Event.TokensBefore), humanizeInt(res.Event.TokensAfter),
			res.Event.SummarizedCount, res.Event.KeptCount),
		ev:      res.Event,
		applied: true,
	}, nil
}

// prompt to the growing context as a user message, then hands the context and a
// freshly-built config to the event bridge (bridge.startRun → runtime.StartRun +
// DrainStream on a goroutine), returning the bridge channel and the first
// waitForEvent Cmd so Update can pump the run's events. The context grows in
// place (agentCtx is a pointer), so the next turn continues the conversation.
func (s *runSession) startRun(prompt string) (chan tea.Msg, tea.Cmd) {
	content, err := ui.BuildUserContent(prompt)
	if err != nil {
		// A malformed image reference must not swallow the turn: fall back to the
		// raw prompt as plain text so the run still starts.
		content = agentcore.ContentList{agentcore.NewTextContent(prompt)}
	}
	// Tell the user up front when their prompt attached an image the selected
	// model cannot accept: the request layer strips it, so without this notice a
	// normal answer would look like the picture had been read.
	if agentcore.ContentHasImage(content) &&
		!provider.ModelSupportsImages(s.live.ProviderName, s.live.Model) {
		s.pendingNotice = s.live.Model + " does not accept image input; the attached image was not sent"
	} else {
		s.pendingNotice = ""
	}
	// UserPromptSubmit runs before the prompt is committed to the context: a block
	// aborts the turn (emitting a runEndMsg carrying the reason) without leaving a
	// dangling user message; additionalContext is injected into this turn only.
	if s.dispatcher != nil {
		pc := runtime.RunConfig{Reminders: s.reminders}
		if block, reason := run.DispatchUserPromptSubmit(context.Background(), s.dispatcher, &pc, s.hookDeps, prompt); block {
			ch := newEventChan()
			go func() { ch <- runEndMsg{err: fmt.Errorf("prompt blocked by hook: %s", reason)} }()
			return ch, waitForEvent(ch)
		}
		s.reminders = pc.Reminders
	}
	s.agentCtx.Messages = append(s.agentCtx.Messages, agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   content,
	})
	// Use a cancellable context so the two-stage interrupt (FR-14) can stop this
	// run: cancelling propagates through StartRun/DrainStream, which then emits a
	// runEndMsg and the model returns to idle.
	ctx, cancel := context.WithCancel(context.Background())
	s.cancelRun = cancel
	ch, cmd := startRun(ctx, s.agentCtx, s.buildConfig(), s.onEvent)
	if s.pendingNotice != "" {
		// Queued before the pump's first event so the note precedes the answer in
		// the transcript; the channel is buffered, so this cannot block.
		ch <- noticeMsg{text: s.pendingNotice}
		s.pendingNotice = ""
	}
	return ch, cmd
}

// interrupt cancels the in-flight run, if any. It is bound to Model.interruptFn
// by withSession so pressing Esc / Ctrl+C while running stops the current run
// instead of quitting the program (FR-14). Safe to call when no run is active.
func (s *runSession) interrupt() {
	if s.cancelRun != nil {
		s.cancelRun()
	}
	if s.cancelCompact != nil {
		s.cancelCompact()
	}
}

// persist writes the messages produced since the last persist as a new branch
// descending from the active leaf, advancing the leaf and the persisted cursor.
// It mirrors cli.PersistTurn: growing the on-disk tree with AppendBranch (rather
// than a linear rewrite) keeps history intact. A no-op when nothing new was
// produced, so an idle turn-end never regenerates entry ids.
func (s *runSession) persist() error {
	// A compaction during the run rewrote Messages into a checkpoint + recent tail,
	// so the append-a-tail branch model no longer holds: the prefix changed and the
	// slice may be shorter than persisted. Persist the compacted context, which
	// keeps the summarized history on disk and points the branch cursor at the new
	// leaf (see cli.PersistCompactedContext), mirroring the REPL.
	if s.compacted || s.persisted > len(s.agentCtx.Messages) {
		s.header.UpdatedAt = time.Now().UTC()
		s.header.Model = s.live.Model
		s.header.Provider = s.live.ProviderName
		leaf, err := cli.PersistCompactedContext(s.store, s.header, s.curLeaf, s.agentCtx.Messages)
		if err != nil {
			return err
		}
		s.persisted = len(s.agentCtx.Messages)
		s.curLeaf = leaf
		s.compacted = false
		return nil
	}
	tail := s.agentCtx.Messages[s.persisted:]
	if len(tail) == 0 {
		return nil
	}
	s.header.UpdatedAt = time.Now().UTC()
	s.header.Model = s.live.Model
	s.header.Provider = s.live.ProviderName
	leaf, err := s.store.AppendBranch(s.header, s.curLeaf, tail)
	if err != nil {
		return err
	}
	s.curLeaf = leaf
	s.persisted = len(s.agentCtx.Messages)
	return nil
}

// syntheticTurnSummary condenses a replayed harness-injected user turn (a
// finished background sub-agent's report) into a short transcript note. The
// report is the child's transcript rather than this conversation's content, so
// the resumed view keeps the status header plus a bounded gist instead of
// dumping the child's whole answer into the parent transcript. The full text
// stays in history for the model and in the child's own session file.
func syntheticTurnSummary(text string) string {
	const maxLines = 5
	const maxLineWidth = 160
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) <= maxLines {
		return text
	}
	out := make([]string, 0, maxLines+1)
	for _, ln := range lines[:maxLines] {
		if len(ln) > maxLineWidth {
			ln = ln[:maxLineWidth] + "…"
		}
		out = append(out, ln)
	}
	out = append(out, fmt.Sprintf("… %d more lines (the full report is in the sub-agent's session)", len(lines)-maxLines))
	return strings.Join(out, "\n")
}

// seedTranscript replays a resumed session's prior messages into the transcript
// so the user sees the conversation so far before re-prompting (the TUI analogue
// of repl.replayTranscript). User and assistant text become their respective
// blocks, and every persisted tool call becomes the same rich card a live run
// shows: its decoded arguments, status, response tree and (when the result
// carried one) colored diff, rebuilt from the matching ToolResultMessage by
// tool-call id. A call whose result never reached the disk keeps its running
// look; a result whose call was compacted away still gets a card, so the work
// stays visible.
//
// The blocks are appended directly and the transcript re-flows once at the end:
// replaying through addUser/addToolCard would re-render the whole (growing) log
// per message, which is quadratic on a long session. It returns the last card so
// the caller can point Ctrl+O at it.
func seedTranscript(t *transcript, history []agentcore.Message) *toolCard {
	cards := make(map[string]*toolCard)
	var last *toolCard
	appendCard := func(card *toolCard) *toolCard {
		cards[card.id] = card
		t.blocks = append(t.blocks, transcriptBlock{role: roleTool, card: card})
		last = card
		return card
	}

	for _, m := range history {
		switch msg := m.(type) {
		case agentcore.UserMessage:
			if text := agentcore.ContentToText(msg.Content); text != "" {
				// A harness-injected turn (a finished background sub-agent's report)
				// is not something the human said: replay it as a dim note so a
				// resumed session does not present the child's content as a user
				// prompt. It stays in history for the model, but the view keeps only
				// a bounded summary — the report is the child's transcript, not this
				// conversation's content, and it is reachable in full via its session.
				if msg.IsSynthetic() {
					t.blocks = append(t.blocks, transcriptBlock{role: roleSystem, text: syntheticTurnSummary(text)})
				} else {
					t.blocks = append(t.blocks, transcriptBlock{role: roleUser, text: text})
				}
				t.activeAssistant = -1
			}
		case agentcore.AssistantMessage:
			// Reasoning replays as its own block, above the answer it produced, so a
			// resumed conversation shows what the model was thinking rather than
			// dropping that content. It is truncated to its newest rows like a live
			// block, and clickable to reveal the whole chain of thought.
			if thinking := agentcore.ThinkingText(msg.Content); thinking != "" {
				blk := t.newThinking()
				blk.text = thinking
				t.blocks = append(t.blocks, blk)
			}
			if text := agentcore.ContentToText(msg.Content); text != "" {
				t.blocks = append(t.blocks, transcriptBlock{role: roleAssistant, text: text})
			}
			t.activeAssistant = -1
			for _, c := range msg.ToolCalls() {
				appendCard(newToolCard(c.ID, c.Name, c.Arguments))
			}
		case agentcore.CompactionMessage:
			// The checkpoint stands in for the summarized prefix: show where the
			// conversation was compacted, so a replayed session explains why the
			// turns before it are only history. It renders as the same card a live
			// compaction produces, carrying the checkpoint text the model continues
			// from — so a resumed conversation shows what replaced its history
			// instead of only that something did.
			appendCard(replayedCompactionCard(replayedCompactionID(len(t.blocks)), msg))
			t.activeAssistant = -1
		case agentcore.ToolResultMessage:
			card, ok := cards[msg.ToolCallID]
			if !ok {
				card = appendCard(&toolCard{id: msg.ToolCallID, name: msg.ToolName, state: cardRunning})
			}
			state := cardSuccess
			if msg.IsError {
				state = cardWarn
			}
			// Mirror the live toolEndMsg path: a reported diff becomes its own
			// section and is stripped from the response text so it is not shown
			// twice (#560).
			result := agentcore.ContentToText(msg.Content)
			diff := ""
			if d, ok := ui.DiffFromDetails(msg.Details); ok {
				diff = d
				result = stripDiffTail(result)
			}
			if card.markdownBody() {
				card.completeText(state, result, diff)
			} else {
				card.complete(state, parseToolResult(result), diff)
			}
		}
	}
	t.activeAssistant = -1
	// A replayed turn always lands at the bottom, exactly as a live submit does.
	t.follow = true
	t.reflow()
	return last
}
