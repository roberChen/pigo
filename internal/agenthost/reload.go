package agenthost

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/hooks"
	"github.com/roberChen/pigo/internal/plugin"
	"github.com/roberChen/pigo/internal/runtime"
)

// This file implements /reload and the apply half of the automatic reload
// (spec-tui-host-split §4.3, §4.4, §4.7): the host owns the blocking Reload(ctx)
// that returns a ReloadResult, and the front-end keeps only its tea side.
//
// Two rules carry over from the old front-end path. A reload is not a new
// session: SessionStart is not re-dispatched, the plugin manager and the
// background registries are reused, and the persisted cursor is untouched. And a
// reload replaces the MCP manager outright (the reloader closed the old one), so
// the new manager is rebound to the freshly built registry and the tool list is
// realigned — plus the image capability is re-attached, because the reload
// replaced the whole tool set and a fresh tool starts with "assume images work".
//
// The Reloader itself is not cancellable: it closes the old MCP and memory
// resources before it returns, so dropping the result could not undo it. That is
// why an in-flight reload is waited for by Close rather than abandoned.

// Reload runs one explicit reload and applies it. It fails without a reloader
// wired, leaving the session untouched.
func (h *agentHost) Reload(ctx context.Context) (res ReloadResult, err error) {
	if err := h.closedErr(); err != nil {
		return ReloadResult{}, err
	}
	if h.reloader == nil {
		return ReloadResult{}, errors.New("config reload is not available in this run")
	}
	_, fin, err := h.startMaint(maintReload)
	if err != nil {
		return ReloadResult{}, err
	}
	defer func() { fin(err == nil, err) }()
	return h.reload()
}

// reload calls the reloader and applies (or reports) its outcome.
func (h *agentHost) reload() (ReloadResult, error) {
	if h.spec.ReloadBarrier != nil {
		h.spec.ReloadBarrier("before")
	}
	out, err := h.reloader.Reload()
	if h.spec.ReloadBarrier != nil {
		h.spec.ReloadBarrier("after")
	}
	if err != nil {
		h.stateMu.Lock()
		h.reloadState.LastErr = err.Error()
		// A failed reload must not leave the previous success's summary beside the
		// new error: a UI keying on Summary would show a stale success line.
		h.reloadState.Summary = nil
		h.reloadState.At = time.Now()
		h.publishLocked(ReloadNotice{Text: fmt.Sprintf("reload failed: %v", err)})
		h.publishSnapshotLocked()
		h.stateMu.Unlock()
		return ReloadResult{}, err
	}
	res, err := h.applyReload(out)
	if err != nil {
		h.stateMu.Lock()
		h.reloadState.LastErr = err.Error()
		h.reloadState.Summary = nil
		h.reloadState.At = time.Now()
		h.publishLocked(ReloadNotice{Text: fmt.Sprintf("reload failed: %v", err)})
		h.publishSnapshotLocked()
		h.stateMu.Unlock()
		return ReloadResult{}, err
	}
	h.stateMu.Lock()
	h.reloadState.LastErr = ""
	h.reloadState.Summary = append([]string(nil), out.Summary...)
	h.reloadState.At = time.Now()
	h.publishLocked(ReloadNotice{Text: reloadNoticeText(out.Summary)})
	h.publishSnapshotLocked()
	h.stateMu.Unlock()
	return res, nil
}

// reloadNoticeText renders a reload summary as one session-scoped notice line.
func reloadNoticeText(summary []string) string {
	if len(summary) == 0 {
		return "configuration reloaded"
	}
	out := "configuration reloaded:"
	for _, line := range summary {
		out += "\n  " + line
	}
	return out
}

// applyReload swaps the session onto the newly assembled environment: the tool
// set and registry, the system prompt, the MCP connections, the hook dispatcher,
// the configuration generation and the slash surface. Everything that is not the
// configuration's to own — the header identity, the message list, the persisted
// cursor, the plugin manager, the reminder registry (when it exists), the
// background jobs and their schedule, the telemetry holder — is carried over.
func (h *agentHost) applyReload(out ReloadOutcome) (ReloadResult, error) {
	env := out.Env
	settings := out.Settings

	// Snapshot the current binding: everything carried over comes from it.
	h.stateMu.Lock()
	old := h.binding
	h.stateMu.Unlock()
	if old == nil {
		return ReloadResult{}, ErrBusy
	}

	tools := env.Tools
	reg := run.ToolRegistry(tools)
	shell := run.ShellFromTools(tools)
	// A reload replaces the whole tool set: re-attach the image gate to the new
	// tools, or read/view_image would assume every model accepts pictures.
	run.AttachImageCapability(tools, h.imageCap)
	// The reload built fresh sub-agent tools; give them the host's gate too.
	run.AttachAuthorizeToolCall(tools, h.authorizeToolCall)
	run.AttachHooksTrusted(tools, h.hooksTrusted)

	b := &binding{
		header:     old.header,
		agentCtx:   old.agentCtx,
		reg:        reg,
		tools:      tools,
		skills:     env.Skills,
		memoryRoot: run.MemoryRootFromTools(tools),
		telemetry:  old.telemetry,
		curLeaf:    old.curLeaf,
		persisted:  old.persisted,
		compacted:  old.compacted,
	}
	// The advertised tool set is the reloaded one. agentCtx is the session's own
	// context (carried over above), so the list the next turn offers the model
	// has to be replaced here: the registry alone is not enough, since the model
	// is told about agentCtx.Tools and would otherwise keep calling tools the
	// reload removed. syncMCPToolsLocked then realigns this list against the MCP
	// manager's active tools.
	if b.agentCtx != nil {
		b.agentCtx.Tools = tools
	}
	if env.SysPrompt != "" && b.agentCtx != nil {
		b.agentCtx.SystemPrompt = env.SysPrompt
	}

	// The hook set itself may have changed; SessionStart is deliberately not
	// re-dispatched (this is the same session).
	b.hookDeps = run.HookDeps{
		SessionID:  old.header.ID,
		ProjectDir: h.cwd,
		WarnLog:    diag.Writer(),
		Shell:      shell,
	}
	var base func(agentcore.AgentEvent)
	if n := plugin.NewEventNotifier(env.Plugins, diag.Writer()); n != nil {
		base = n.Handle
	}
	if d := run.BuildDispatcher(out.Hooks, b.hookDeps); d != nil {
		b.dispatcher = d
		n := hooks.NewHookNotifier(d, b.hookDeps.SessionID, b.hookDeps.ProjectDir)
		b.onEvent = chainEvent(base, n.Handle)
	} else {
		b.onEvent = base
	}

	// A reload keeps an existing reminder registry (it also carries hook-injected
	// context) and creates one only when the session had none, so todo progress
	// reminders keep working after a reload that added the todo tool.
	reminders := h.remindersSnapshot()
	if reminders == nil {
		reminders = run.TodoReminders(tools)
	}

	// The new configuration generation. A reload reads disk and therefore
	// represents the newer user intent: it replaces the pending fields outright.
	model := oldModelOf(h.desired.Load())
	if settings.Model != "" {
		model = settings.Model
	}
	providerName := env.ProviderName
	if providerName == "" {
		providerName = oldProviderOf(h.desired.Load())
	}
	thinking := agentcore.ThinkingLevel(settings.Thinking)
	if thinking == "" && h.desired.Load() != nil {
		thinking = h.desired.Load().Thinking
	}
	prov := env.Provider
	if prov == nil && h.desired.Load() != nil {
		prov = h.desired.Load().Provider
	}
	promptForOverhead := env.SysPrompt
	if promptForOverhead == "" {
		promptForOverhead = b.agentCtx.SystemPrompt
	}
	planOpts := []run.Option{run.WithShell(shell), run.WithOverheadTokens(run.EstimateOverheadTokens(promptForOverhead, env.Tools))}
	if h.spec.ContextWindow > 0 {
		planOpts = append(planOpts, run.WithContextWindow(h.spec.ContextWindow))
	}
	tc := &turnConfig{
		ProviderName: providerName,
		Model:        model,
		BaseURL:      settings.BaseURL,
		Protocol:     settings.Protocol,
		Provider:     prov,
		Thinking:     thinking,
		Shell:        shell,
		Plan:         run.PlanCompaction(providerName, model, planOpts...),
	}
	b.header.Model = tc.Model
	b.header.Provider = tc.ProviderName

	// A reload replaces the MCP manager outright; rebind it to the registry that
	// was just built, and sample its statuses and tools off-lock.
	if env.MCP != nil {
		env.MCP.BindRegistry(reg)
	}
	mcpStatus := sampleMCPStatus(env.MCP)
	var mcpTools []agentcore.AgentTool
	if env.MCP != nil {
		mcpTools = env.MCP.Tools()
	}

	h.desired.Store(tc)
	tcApplied, _ := h.buildConfig(b)

	// The slash surface is rebuilt (skills may have changed on disk) off-lock.
	shared := sharedSnapshot{
		plugins:   env.Plugins,
		mcp:       env.MCP,
		jobs:      env.SubAgentJobs,
		schedule:  env.Schedule,
		shell:     shell,
		bashJobs:  run.BashJobStoreFromTools(tools),
		reminders: reminders,
		memstore:  env.Memory,
	}
	slashReg, catalog := h.buildCommandSurface(tc, b, shared)

	removed := removedSkills(old.skills, env.Skills)
	// The trust store has a lock of its own: sample it before stateMu is taken.
	trustInfo := sampleTrustInfo(h.trust, h.cwd)

	var view SessionView
	h.stateMu.Lock()
	h.binding = b
	h.applied.Store(tcApplied)
	h.plugins = env.Plugins
	h.mcp = env.MCP
	h.jobs = env.SubAgentJobs
	h.schedule = env.Schedule
	h.memstore = env.Memory
	h.shellInst = shell
	h.bashJobs = shared.bashJobs
	h.reminders = reminders
	h.commandCatalog = catalog
	h.skillRefs = projectSkills(env.Skills)
	h.toolsSnapshot = append([]agentcore.AgentTool(nil), tools...)
	h.syncMCPToolsLocked(b, mcpTools)
	h.mcpStatus = mcpStatus
	h.trustInfo = trustInfo
	b.slashReg = slashReg
	h.publishSnapshotLocked()
	// The view is taken in the same critical section: SessionView() would be
	// refused while this reload's maintenance slot is held. The history is the
	// replay prefix followed by the live context, exactly as SessionView builds it.
	view = SessionView{Snapshot: h.Snapshot(), History: replayHistoryLocked(b, h.replayPrefix)}
	h.stateMu.Unlock()

	res := ReloadResult{
		View:    view,
		Summary: append([]string(nil), out.Summary...),
		Removed: removed,
	}
	for _, s := range env.Skills {
		if s == nil {
			continue
		}
		// The same full value SkillDetail answers with: body and argument slots
		// included, so a front-end that reopens the argument form from a reload's
		// summary sees the slots it would see from a lookup.
		res.Skills = append(res.Skills, skillInfoOf(s))
	}
	return res, nil
}

// oldModelOf / oldProviderOf read the previous generation's identity, tolerating
// a host that never published one.
func oldModelOf(tc *turnConfig) string {
	if tc == nil {
		return ""
	}
	return tc.Model
}

func oldProviderOf(tc *turnConfig) string {
	if tc == nil {
		return ""
	}
	return tc.ProviderName
}

// removedSkills names the skills the previous binding had and the new one does
// not, so a reload can say what disappeared.
func removedSkills(before, after []*runtime.Skill) []string {
	if len(before) == 0 {
		return nil
	}
	have := make(map[string]bool, len(after))
	for _, s := range after {
		if s != nil {
			have[s.Frontmatter.Name] = true
		}
	}
	var out []string
	for _, s := range before {
		if s == nil || have[s.Frontmatter.Name] {
			continue
		}
		out = append(out, s.Frontmatter.Name)
	}
	return out
}
