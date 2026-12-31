package agenthost

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/builtinskills"
	"github.com/roberChen/pigo/internal/cli"
	"github.com/roberChen/pigo/internal/cli/headless"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/diag"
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

// This file implements the host's assembly (spec-tui-host-split §4.7, §4.8, §5):
// what New does to turn a Spec into a session, and the per-run buildConfig the
// pump calls.
//
// The split between the two is the ownership rule of §5. Shared collaborators
// (store, credentials, cwd, trust, reloader, plugins, MCP, memory, sub-agent
// jobs, schedule, reminders) survive a re-assembly; the binding — session header,
// agent context, tool registry, tool set, skills, memory root, hook deps and
// dispatcher, slash registry, telemetry holder, observer, persistence cursor — is
// replaced wholesale by /new, /resume and a reload. The host's own projection
// sources (toolsSnapshot, mcpStatus, shell, bashJobs) are re-derived from the new
// binding on every assembly.
//
// Everything that touches disk (the session store, the trust store, the slash
// registry's template directories) happens here, off stateMu: publishSnapshotLocked
// runs inside the lock and must never wait on I/O.

// assemble builds the first session from the Spec and publishes it. It is the
// only place New reads disk.
//
// ctx bounds the assembly (spec-acp-osc §4.1): it is checked at each stage
// boundary — the individual steps are short, non-blocking file/system work — and
// is handed to the SessionStart hook dispatch in wireHooks, which is the one
// step that can block on a child process. A cancelled context aborts the build
// with ctx.Err() instead of publishing a host nobody asked for any more.
func (h *agentHost) assemble(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	store := h.spec.SessionStore
	if store == nil {
		st, err := headless.SessionStore()
		if err != nil {
			return err
		}
		store = st
	}
	h.store = store

	h.creds = provider.NewCredentialStore(nil)
	h.creds.SetOverride(h.spec.ProviderName, h.spec.APIKey)

	cwd := h.spec.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	} else {
		info, err := os.Stat(cwd)
		if err != nil || !info.IsDir() {
			return fmt.Errorf("agenthost: working directory %q is not an existing directory", cwd)
		}
	}
	h.cwd = cwd

	// Project trust (US-018): a load failure or an unresolvable cwd is
	// non-fatal — trust is disabled (nil manager), /status reports it as
	// "disabled" and the trust-gated hook layer is skipped. A shared manager from
	// the Spec (hostmanager injects one) is reused as-is so concurrent sessions
	// share one underlying trust.json writer.
	mgr := h.spec.Trust
	if mgr == nil {
		var mgrErr error
		mgr, mgrErr = trust.NewManager(trust.DefaultPath())
		if mgrErr != nil {
			diag.Diagf("trust store unavailable, trust disabled: %v", mgrErr)
			mgr = nil
		}
	}
	if cwd == "" && mgr != nil {
		diag.Diagf("cannot resolve working directory, trust disabled")
		mgr = nil
	}
	h.trust = mgr

	// Shared collaborators: the ones a re-assembly carries over.
	h.plugins = h.spec.Plugins
	h.mcp = h.spec.MCP
	h.reloader = h.spec.Reloader
	// The reloader resolves project hooks itself; point it at the host's live
	// trust (sessionTrusted || persisted) so a reload keeps the same hook layer
	// the permission gate and command catalog use.
	if setter, ok := h.reloader.(interface{ SetHookTrusted(func() bool) }); ok {
		setter.SetHookTrusted(h.hooksTrusted)
	}
	h.jobs = runtime.SubAgentJobsFromTools(h.spec.Tools)
	// The production outcome store and the log tools must use the same session
	// store root the host persists to (a caller may inject a custom Store).
	if ds, ok := store.(interface{ Dir() string }); ok {
		if dir := ds.Dir(); dir != "" {
			if h.jobs != nil {
				h.jobs.SetSessionStoreDir(dir)
			}
			for _, tl := range h.spec.Tools {
				switch v := tl.(type) {
				case *runtime.SessionLogTool:
					v.SessionDir = dir
				case *runtime.LogReadTool:
					v.SessionDir = dir
				}
			}
		}
	}
	h.schedule = agenttool.ScheduleFromTools(h.spec.Tools)
	h.memstore = run.MemoryStoreFromTools(h.spec.Tools)
	h.shellInst = run.ShellFromTools(h.spec.Tools)
	h.bashJobs = run.BashJobStoreFromTools(h.spec.Tools)
	if h.reminders == nil {
		h.reminders = run.TodoReminders(h.spec.Tools)
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	b, replayPrefix, err := h.buildBinding(h.spec.ResumeID, h.spec.SessionID, h.spec.Tools, h.spec.SysPrompt, h.spec.Skills)
	if err != nil {
		return err
	}
	b.telemetry = cli.NewTelemetryHolder()

	// The first configuration generation is the Spec's: model, provider, wire
	// protocol, thinking level and the compaction plan resolved for that model.
	// The plan is resolved with the session shell and the declared context
	// window, so a policy command runs on the same shell as everything else and
	// Spec.ContextWindow actually reaches the loop.
	desired := &turnConfig{
		ProviderName: h.spec.ProviderName,
		Model:        h.spec.Model,
		BaseURL:      h.spec.BaseURL,
		Protocol:     h.spec.Protocol,
		Provider:     h.spec.Provider,
		Thinking:     h.spec.ThinkingLevel,
		Shell:        h.shellInst,
		Plan:         h.planCompactionForBinding(h.spec.ProviderName, h.spec.Model, b),
	}
	// A resumed session continues on its recorded model when that configuration
	// still resolves; otherwise it stays on the launch default above.
	if h.spec.ResumeID != "" {
		if changed, restored := adoptResumedModel(b.header, desired); restored {
			if changed {
				desired.Plan = h.planCompactionForBinding(desired.ProviderName, desired.Model, b)
				if h.spec.APIKey != "" {
					h.creds.SetOverride(desired.ProviderName, h.spec.APIKey)
				}
				b.header.Model, b.header.Provider = desired.Model, desired.ProviderName
			}
			if setter, ok := h.reloader.(interface{ SetResumedModel(string, string) }); ok {
				setter.SetResumedModel(desired.Model, desired.ProviderName)
			}
		}
	}
	h.desired.Store(desired)

	// wire hooks (spec §4.8): resolve the trust-gated hook set, build the
	// dispatcher, dispatch SessionStart once, and compose the plugin notifier
	// with the session-end/pre-compact hook notifier. A malformed hook layer
	// disables hooks with a warning rather than failing the launch.
	if err := ctx.Err(); err != nil {
		return err
	}
	h.wireHooks(ctx, b, h.spec.ResumeID != "")
	if err := ctx.Err(); err != nil {
		return err
	}

	// The image gate reads the applied configuration rather than a snapshot, so
	// a /model switch to a text-only model stops read/view_image handing it a
	// picture without rebuilding the tool set.
	run.AttachImageCapability(b.tools, h.imageCap)
	// Goroutine-mode sub-agent tools inherit the host's permission gate
	// (spec-host-standard-interface §3.3 item 3). The gate is created with the
	// host, after the tool set was assembled, so it is late-bound into each
	// sub-agent tool here; children then share the session grant and Approver.
	run.AttachAuthorizeToolCall(b.tools, h.authorizeToolCall)
	// Inherited project hooks in a child resolve with the host's live trust, so a
	// later /trust once, /trust off or ClearSessionGrants reaches the next spawn.
	run.AttachHooksTrusted(b.tools, h.hooksTrusted)

	// The plan is resolved once more through buildConfig so the applied
	// generation carries a fresh ResponseMeta and the seams the run needs; the
	// returned turnConfig is what `applied` holds.
	tc, _ := h.buildConfig(b)

	// Slash surface: off-lock (it walks template directories), then installed in
	// the same critical section as the binding swap.
	slashReg, catalog := h.buildCommandSurface(desired, b, h.sharedSnapshot())
	// The MCP statuses and the trust state each come from a collaborator that
	// keeps its own lock. They are sampled here, before stateMu is taken, so the
	// two locks never nest (spec §4.7) and the publish itself stays pure memory
	// work.
	mcpStatus := sampleMCPStatus(h.mcp)
	trustInfo := sampleTrustInfo(h.trust, h.cwd)
	// The resume hint checks the store (os.Stat), so it is computed before the
	// lock: a publish never waits on disk I/O.
	resumeHint := computeResumeHint(h.store, b.header)
	usage := usageForMessages(b.agentCtx.Messages, tc.Plan.Settings.ReplaysThinking())

	h.stateMu.Lock()
	h.binding = b
	h.replayPrefix = replayPrefix
	h.usageInfo = usage
	h.applied.Store(tc)
	h.commandCatalog = catalog
	h.skillRefs = projectSkills(b.skills)
	h.toolsSnapshot = append([]agentcore.AgentTool(nil), b.tools...)
	h.mcpStatus = mcpStatus
	h.trustInfo = trustInfo
	b.slashReg = slashReg
	h.resumeHint = resumeHint
	// Seed the baseline history WITHOUT emitting ViewChanged: New publishes no
	// frames at all, and HistorySnapshot is the initial-value seam for a fresh
	// host. The copy is taken under the lock like any other history projection.
	h.viewHistory = replayHistoryLocked(b, h.replayPrefix)
	h.viewRev = 0
	h.publishSnapshotLocked()
	h.stateMu.Unlock()
	return nil
}

// sharedSnapshot takes the shared collaborators a per-run or per-command path
// needs without holding stateMu while it uses them.
type sharedSnapshot struct {
	plugins   *plugin.Manager
	mcp       *mcp.Manager
	jobs      *runtime.SubAgentJobs
	schedule  *agenttool.Schedule
	shell     *sessionshell.Shell
	bashJobs  *agenttool.BashJobStore
	reminders *runtime.ReminderRegistry
	memstore  *memory.Store
}

// sharedSnapshot reads the shared, host-held collaborators once.
func (h *agentHost) sharedSnapshot() sharedSnapshot {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return sharedSnapshot{
		plugins:   h.plugins,
		mcp:       h.mcp,
		jobs:      h.jobs,
		schedule:  h.schedule,
		shell:     h.shellInst,
		bashJobs:  h.bashJobs,
		reminders: h.reminders,
		memstore:  h.memstore,
	}
}

// foldTelemetry folds one run's telemetry into the session's accumulator. It
// runs inside stateMu because TelemetryHolder.Fold writes its maps without a
// lock of its own (spec §4.8: "telemetry.Fold 只在 stateMu 内调用").
func (h *agentHost) foldTelemetry(ev agentcore.TelemetryEvent) {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	if b := h.binding; b != nil && b.telemetry != nil {
		b.telemetry.Fold(ev)
	}
}

// remindersSnapshot copies the reminder registry pointer under stateMu. The lock
// protects the field assignment only: ReminderRegistry has no lock of its own,
// and the safety argument is timing — providers register inside the pump before
// StartRun, never while a run reads the registry.
func (h *agentHost) remindersSnapshot() *runtime.ReminderRegistry {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return h.reminders
}

// planCompactionWithOverhead resolves the compaction plan for a model on the
// session shell, honouring a declared context window and the supplied fixed
// request overhead.
func (h *agentHost) planCompactionWithOverhead(providerName, model string, overhead int) run.CompactionPlan {
	opts := []run.Option{run.WithShell(h.shellInst), run.WithOverheadTokens(overhead)}
	if h.spec.ContextWindow > 0 {
		opts = append(opts, run.WithContextWindow(h.spec.ContextWindow))
	}
	return run.PlanCompaction(providerName, model, opts...)
}

// planCompactionForBinding estimates overhead from the actual binding prompt
// and tools (a resumed session can carry a different stored prompt than the
// host Spec, and a session switch can replace both).
func (h *agentHost) planCompactionForBinding(providerName, model string, b *binding) run.CompactionPlan {
	prompt, tools := h.spec.SysPrompt, h.spec.Tools
	if b != nil && b.agentCtx != nil {
		prompt = b.agentCtx.SystemPrompt
		if len(b.agentCtx.Tools) > 0 {
			tools = b.agentCtx.Tools
		}
	}
	return h.planCompactionWithOverhead(providerName, model, run.EstimateOverheadTokens(prompt, tools))
}

// buildBinding creates the session-scoped grouping: a fresh session, or the
// resumed one when resumeID is set. It also returns the resumed history (nil for
// a fresh session), which the caller uses for the replay view.
//
// tools, sysPrompt and skills are parameters rather than Spec fields because a
// session switch (/new, /resume) carries over the tool set, prompt and skill set
// of the session being left — which may have been reloaded since launch —
// instead of resurrecting the launch-time copy.
//
// freshID is the pre-allocated id for a *new* session (Spec.SessionID on the
// first bind, "" for a /new switch, which always mints one). It is ignored when
// resumeID is set: a resumed session keeps the id from its stored header. Using
// the caller's id here is what makes the id a client was handed at create time
// the id the runtime actually runs under (§4.3, §6.1).
func (h *agentHost) buildBinding(resumeID, freshID string, tools []agentcore.AgentTool, sysPrompt string, skills []*runtime.Skill) (*binding, []agentcore.Message, error) {
	now := time.Now().UTC()
	var (
		agentCtx     *agentcore.AgentContext
		header       session.SessionHeader
		history      []agentcore.Message
		replayPrefix []agentcore.Message
		curLeaf      string
	)
	if resumeID != "" {
		// Resume the active branch (not every abandoned branch in the file) and
		// continue from the last compaction checkpoint: history replays the whole
		// conversation, the agent's context starts where the summary left off.
		hh, path, err := h.store.LoadPath(resumeID)
		if err != nil {
			return nil, nil, err
		}
		if hh.IsSubAgent() {
			return nil, nil, fmt.Errorf("session %s: %w", resumeID, session.ErrNotResumableSubAgent)
		}
		history = session.Messages(path)
		resumed, rerr := session.ResumeContext(h.store, hh, session.TipLeaf(path), history)
		if rerr != nil {
			return nil, nil, rerr
		}
		curLeaf = resumed.Leaf
		// An old session that never recorded its working directory (schema v1/v2,
		// or a session created without one) adopts the directory the caller is
		// resuming it in (spec-acp-osc §4.1, §3.4): ResolveConfig/hooks already
		// ran against h.cwd, and the next persist writes the adopted cwd back so
		// the session is still attributable to its project after a close. A
		// recorded cwd is never overwritten — the persist merge keeps a non-empty
		// persisted Cwd over the incoming one.
		if hh.Cwd == "" && h.cwd != "" {
			hh.Cwd = h.cwd
		}
		header = hh
		resumedPrompt := hh.SystemPrompt
		if resumedPrompt == "" {
			resumedPrompt = sysPrompt
		}
		// ResumeContext slices from the last checkpoint and guarantees the
		// resumed context carries a durable task anchor; the messages before it
		// stay as a replay prefix so the front-end can still show the whole
		// conversation after new turns are appended to the live context.
		ctxMsgs := resumed.Messages
		replayPrefix = resumed.Prefix
		agentCtx = &agentcore.AgentContext{
			SystemPrompt: resumedPrompt,
			Messages:     ctxMsgs,
			Tools:        tools,
		}
	} else {
		agentCtx = &agentcore.AgentContext{SystemPrompt: sysPrompt, Tools: tools}
		// A fresh session adopts the caller's pre-allocated id when it gave one,
		// and otherwise mints its own.
		id := freshID
		if id == "" {
			id = session.NewID(now)
		}
		// Stamp the launch directory onto a fresh session so it is attributed to a
		// project (an unresolvable cwd yields "" rather than aborting).
		header = session.SessionHeader{
			ID:           id,
			CreatedAt:    now,
			UpdatedAt:    now,
			Model:        h.spec.Model,
			Provider:     h.spec.ProviderName,
			SystemPrompt: sysPrompt,
			Cwd:          h.cwd,
		}
	}

	reg := run.ToolRegistry(tools)
	// Bind the tool registry to the MCP manager so /mcp can register a server's
	// tools the moment it connects, and so Disable can unregister them.
	if h.mcp != nil {
		h.mcp.BindRegistry(reg)
	}
	b := &binding{
		header:     header,
		agentCtx:   agentCtx,
		reg:        reg,
		tools:      tools,
		skills:     skills,
		memoryRoot: run.MemoryRootFromTools(tools),
		curLeaf:    curLeaf,
		// The persisted cursor indexes the agent's context, which after a resumed
		// compaction starts at the checkpoint (the replay prefix holds the rest).
		persisted: len(agentCtx.Messages),
	}
	return b, replayPrefix, nil
}

// wireHooks resolves the trust-gated hook set, builds the dispatcher, dispatches
// SessionStart once, and composes the plugin notifier with the hook notifier into
// the binding's observer.
func (h *agentHost) wireHooks(ctx context.Context, b *binding, resume bool) {
	b.hookDeps = run.HookDeps{
		SessionID:  b.header.ID,
		ProjectDir: h.cwd,
		WarnLog:    diag.Writer(),
		Shell:      h.shellInst,
	}
	trusted := h.hooksTrusted()
	var base func(agentcore.AgentEvent)
	if n := plugin.NewEventNotifier(h.plugins, diag.Writer()); n != nil {
		base = n.Handle
	}
	set, err := run.ResolveHookSet(h.cwd, trusted)
	if err != nil {
		diag.Diagf("hooks disabled: %v", err)
		b.onEvent = base
		return
	}
	d := run.BuildDispatcher(set, b.hookDeps)
	if d == nil {
		b.onEvent = base
		return
	}
	b.dispatcher = d
	// The reminder registry is a host field the pump reads under stateMu
	// (remindersSnapshot), so it is read and written under the lock here too.
	// An existing registry is reused — SessionStart may register context
	// providers into it — and one is created only when the session has none.
	h.stateMu.Lock()
	reminders := h.reminders
	if reminders == nil {
		reminders = runtime.NewReminderRegistry()
	}
	h.stateMu.Unlock()
	ssCfg := runtime.RunConfig{Reminders: reminders}
	// The caller's context reaches the SessionStart hooks so a cancelled
	// assembly terminates a hook command instead of waiting it out
	// (spec-acp-osc §4.1). A hook runner that fails is fail-open as before.
	run.DispatchSessionStart(ctx, d, &ssCfg, b.hookDeps, sessionStartSource(resume))
	h.stateMu.Lock()
	h.reminders = ssCfg.Reminders
	h.stateMu.Unlock()
	n := hooks.NewHookNotifier(d, b.hookDeps.SessionID, b.hookDeps.ProjectDir)
	b.onEvent = chainEvent(base, n.Handle)
}

// sessionStartSource maps resume-vs-fresh to the SessionStart source tag the hook
// contract uses.
func sessionStartSource(resume bool) string {
	if resume {
		return "resume"
	}
	return "startup"
}

// chainEvent composes two observers into one; a nil operand is identity.
func chainEvent(prev, next func(agentcore.AgentEvent)) func(agentcore.AgentEvent) {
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

// imageCap reports whether the applied model accepts images. It reads the applied
// generation, so a /model switch changes the answer on the next run without
// rebuilding the tool set (and a reload's new tools get the same closure).
func (h *agentHost) imageCap() bool {
	cfg := h.applied.Load()
	return cfg != nil && provider.ModelSupportsImages(cfg.ProviderName, cfg.Model)
}

// hookSurface is the binding's hook layer at one instant. A policy transition
// rebuilds the layer under stateMu, so every reader takes a snapshot instead of
// touching the binding fields directly; a run that started before a rebuild
// keeps the old dispatcher until it ends (spec §3.3 known window).
type hookSurface struct {
	deps       run.HookDeps
	dispatcher *hooks.Dispatcher
	onEvent    func(agentcore.AgentEvent)
}

// hookSurfaceSnapshot reads the binding's current hook layer under stateMu.
func (h *agentHost) hookSurfaceSnapshot(b *binding) hookSurface {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	if b == nil {
		return hookSurface{}
	}
	return hookSurface{deps: b.hookDeps, dispatcher: b.dispatcher, onEvent: b.onEvent}
}

// buildConfig resolves one run's configuration from the desired generation and
// the binding it will run under. It returns the applied turnConfig (for
// `applied` and the snapshot) and the runtime config handed to StartRun.
//
// It must be called with stateMu released: it reads the reminder registry
// through remindersSnapshot, which takes the lock.
func (h *agentHost) buildConfig(b *binding) (*turnConfig, runtime.RunConfig) {
	d := h.desired.Load()
	if d == nil {
		d = &turnConfig{}
	}
	// The response-tracking accumulator is minted per run and never shared:
	// PlanCompaction fills one at construction, and AttachCompaction installs
	// whatever the plan carries, so a copy still holding it would let the
	// transport reuse one accumulator across runs.
	plan := d.Plan
	plan.ResponseMeta = nil
	if plan.PolicyCommand != "" {
		plan.ResponseMeta = agentcore.NewResponseMeta()
	}
	tc := &turnConfig{
		ProviderName: d.ProviderName,
		Model:        d.Model,
		BaseURL:      d.BaseURL,
		Protocol:     d.Protocol,
		Provider:     d.Provider,
		Thinking:     d.Thinking,
		Shell:        d.Shell,
		Plan:         plan,
		Fetched:      d.Fetched,
		FetchedAt:    d.FetchedAt,
	}
	shared := h.sharedSnapshot()
	cfg := runtime.RunConfig{
		LoopConfig: runtime.LoopConfig{
			Model:         tc.Model,
			Provider:      tc.ProviderName,
			ThinkingLevel: tc.Thinking,
			Stream:        provider.StreamFnFromProvider(tc.Provider),
			GetAPIKey:     h.creds.GetAPIKey,
		},
		Batch: agenttool.BatchConfig{
			ToolExecutorConfig: agenttool.ToolExecutorConfig{
				Registry: b.reg,
				// The permission gate is installed unconditionally, outside the
				// dispatcher check below: hooks only exist when a dispatcher was
				// built, but the gate must run even with no hooks configured and
				// even when no BeforeToolCall seam is present. It reads the
				// policy live on every call.
				AuthorizeToolCall: h.authorizeToolCall,
				// The one and only place the tool-interaction surface is wired
				// (spec §4.9): the executor asks the host for one attachment per
				// call, and the host's implementation is tool-agnostic — it uses
				// the call only as a key. The executor's emit is the runtime's
				// stream emitter, not something the host owns, so a publish
				// failure is observed by the executor, never here.
				OnToolCall: h.newToolCallAttachment,
			},
		},
		Reminders:  shared.reminders,
		SessionID:  b.header.ID,
		MemoryRoot: b.memoryRoot,
	}
	run.AttachCompaction(&cfg, plan)
	cfg.Notice = func(text string) {
		key := run.PlanWarningKey(b.header.ID, plan, text)
		h.stateMu.Lock()
		defer h.stateMu.Unlock()
		if h.warnedPlanWarnings == nil {
			h.warnedPlanWarnings = make(map[string]bool)
		}
		if h.warnedPlanWarnings[key] {
			return
		}
		h.warnedPlanWarnings[key] = true
		h.publishLocked(Notice{Text: "warning: " + text})
	}
	// Persist the live context before an automatic compaction summarizes it so
	// queued/steering/follow-up user input is durable before it can be folded into
	// a checkpoint. A persistence failure aborts compaction without touching the
	// context; h.persist() takes stateMu itself, so it is called unlocked.
	if h.store != nil {
		cfg.BeforeCompaction = func(_ context.Context, _ agentcore.MessageList) (int, error) {
			if err := h.persist(); err != nil {
				return 0, err
			}
			h.stateMu.Lock()
			defer h.stateMu.Unlock()
			if h.binding != b {
				return -1, nil
			}
			return h.binding.persisted, nil
		}
	}
	// Live history projection: at every safe point where the loop changed the
	// committed messages (a turn end or a successful compaction), stage a copy of
	// the full replayed history; the pump flushes it as ViewChanged immediately
	// before the matching public frame.
	prefix := h.historyCommitPrefix()
	cfg.OnHistoryCommit = func(ev agentcore.AgentEvent, msgs agentcore.MessageList) {
		// Mark the persisted-cursor flag on the loop goroutine (the same goroutine
		// that runs BeforeCompaction), so a second compaction in one run sees the
		// first one's rewrite before it persists — no cross-goroutine race with
		// the event drain.
		if ce, ok := ev.(agentcore.CompactionEvent); ok && ce.ErrorMessage == "" && !ce.Retrying && ce.SummarizedCount > 0 {
			h.stateMu.Lock()
			if h.binding == b {
				b.compacted = true
			}
			h.stateMu.Unlock()
		}
		h.queueHistoryCommit(ev, prefix, msgs)
	}
	// Per-turn wiring of the tool-execution + Stop seams. Installed here, once
	// per run: InstallSeams chains, so installing it on a shared RunConfig twice
	// would dispatch every hook twice. PrepareNextTurn cannot carry it (its
	// signature never sees the RunConfig).
	hs := h.hookSurfaceSnapshot(b)
	if hs.dispatcher != nil {
		run.InstallSeams(&cfg, hs.dispatcher, hs.deps)
	}
	// Background sub-agent reports and due reminders ride the follow-up seam.
	// When a job registry is present, use the durable reserve seam (leases +
	// commit-after-persist); human input always drains first.
	if shared.jobs != nil {
		cfg.ReserveFollowUpMessages = run.ReserveFollowUps(shared.jobs, shared.schedule)
		run.AttachSubAgentOutcomes(&cfg, shared.jobs)
	} else {
		cfg.GetFollowUpMessages = run.FollowUps(shared.jobs, shared.schedule)
	}
	// Human input wins over background follow-ups at both boundaries: right after
	// a tool batch (steering) and before the run would settle (follow-up). The
	// drains run on the run goroutine, so the AgentContext still has one owner.
	cfg.GetSteeringMessages = func(context.Context) []agentcore.AgentMessage {
		return h.drainQueuedPrompts()
	}
	previousReserve := cfg.ReserveFollowUpMessages
	previousFollowUps := cfg.GetFollowUpMessages
	if previousReserve != nil {
		cfg.ReserveFollowUpMessages = func(ctx context.Context, agentCtx *agentcore.AgentContext) *runtime.DeliveryBatch {
			wake := h.queueWakeCh()
			if msgs := h.drainQueuedPrompts(); len(msgs) > 0 {
				return &runtime.DeliveryBatch{Messages: msgs}
			}
			if h.spec.QueueBarrier != nil {
				h.spec.QueueBarrier(BarrierBeforeFollowUpWait)
			}
			if batch := previousReserve(runtime.WithFollowUpWake(ctx, wake), agentCtx); batch != nil {
				return batch
			}
			if msgs := h.drainQueuedPrompts(); len(msgs) > 0 {
				return &runtime.DeliveryBatch{Messages: msgs}
			}
			return nil
		}
	} else {
		cfg.GetFollowUpMessages = func(ctx context.Context, agentCtx *agentcore.AgentContext) []agentcore.AgentMessage {
			wake := h.queueWakeCh()
			if msgs := h.drainQueuedPrompts(); len(msgs) > 0 {
				return msgs
			}
			if previousFollowUps != nil {
				if h.spec.QueueBarrier != nil {
					h.spec.QueueBarrier(BarrierBeforeFollowUpWait)
				}
				if msgs := previousFollowUps(runtime.WithFollowUpWake(ctx, wake), agentCtx); len(msgs) > 0 {
					return msgs
				}
			}
			return h.drainQueuedPrompts()
		}
	}
	run.AttachMCP(&cfg, shared.mcp)
	return tc, cfg
}

// syncMCPTools rewires the binding's live tool set to exactly the tools of the
// currently active MCP servers: inactive servers' tools are unregistered, newly
// connected servers' tools are registered, and agentCtx.Tools is rebuilt in
// manager order so the next turn advertises the change immediately.
//
// mcpTools is sampled by the caller before it takes stateMu, so the MCP
// manager's own lock is never nested inside the host's.
func (h *agentHost) syncMCPToolsLocked(b *binding, mcpTools []agentcore.AgentTool) {
	if b == nil || b.agentCtx == nil {
		return
	}
	keep := make(map[string]bool, len(mcpTools))
	for _, t := range mcpTools {
		keep[t.Name()] = true
	}
	kept := make([]agentcore.AgentTool, 0, len(b.agentCtx.Tools)+len(mcpTools))
	present := make(map[string]bool, cap(kept))
	for _, t := range b.agentCtx.Tools {
		present[t.Name()] = true
		if strings.HasPrefix(t.Name(), mcp.ToolNamePrefix) {
			if keep[t.Name()] {
				delete(keep, t.Name())
				kept = append(kept, t)
			} else {
				delete(present, t.Name())
				if b.reg != nil {
					b.reg.Unregister(t.Name())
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
		if b.reg != nil {
			if _, ok := b.reg.Get(t.Name()); !ok {
				_ = b.reg.Register(t)
			}
		}
		kept = append(kept, t)
		present[t.Name()] = true
	}
	b.agentCtx.Tools = kept
	h.toolsSnapshot = append([]agentcore.AgentTool(nil), kept...)
}

// sampleMCPStatus reads the MCP manager's statuses. It runs outside stateMu
// because Statuses takes the manager's own lock.
func sampleMCPStatus(mgr *mcp.Manager) []ServerStatus {
	if mgr == nil {
		return nil
	}
	raw := mgr.Statuses()
	if len(raw) == 0 {
		return nil
	}
	out := make([]ServerStatus, 0, len(raw))
	for _, st := range raw {
		out = append(out, ServerStatus{Name: st.Name, Active: st.Active, Tools: st.Tools, Error: st.Error})
	}
	return out
}

// sampleTrustInfo reads the directory trust state for cwd.
func sampleTrustInfo(mgr *trust.Manager, cwd string) TrustInfo {
	if mgr == nil {
		return TrustInfo{}
	}
	res := mgr.NearestTrustDecision(cwd)
	return TrustInfo{Enabled: true, Found: res.Found, Decision: res.Decision}
}

// projectSkills freezes the lightweight skill projection: its parameter hint is
// computed once, here, so a snapshot publish never re-parses a skill body.
func projectSkills(skills []*runtime.Skill) []SkillRef {
	if len(skills) == 0 {
		return nil
	}
	out := make([]SkillRef, 0, len(skills))
	for _, s := range skills {
		if s == nil {
			continue
		}
		out = append(out, projectSkillRef(s))
	}
	return out
}

// projectSkillRef freezes one skill into its lightweight projection. It is the
// single place the frozen fields are read — the snapshot, ListSkills,
// SkillDetail and a reload's result all go through it, so the picker row, the
// argument form and the reload summary cannot describe the same skill
// differently.
func projectSkillRef(s *runtime.Skill) SkillRef {
	return SkillRef{
		Name:                   s.Frontmatter.Name,
		Description:            s.Frontmatter.Description,
		Builtin:                builtinskills.IsVirtual(s.Path),
		DisableModelInvocation: s.Frontmatter.DisableModelInvocation,
		Hint:                   s.ParamHint(),
	}
}

// computeResumeHint renders the command that reopens the session, or "" when
// there is nothing to reopen (no session id, a sub-agent session, or a session
// that has not been persisted yet).
func computeResumeHint(store SessionStore, header session.SessionHeader) string {
	if store == nil || header.ID == "" || header.IsSubAgent() {
		return ""
	}
	if !store.Exists(header.ID) {
		return ""
	}
	return cli.ResumeCommand(header.ID)
}
