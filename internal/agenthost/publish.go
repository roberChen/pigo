package agenthost

import (
	"fmt"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli"
	"github.com/roberChen/pigo/internal/compaction"
	"github.com/roberChen/pigo/internal/provider"
)

// This file implements the snapshot publication (spec-tui-host-split §4.3, §4.7,
// §6): the one conversion point from the host's live fields into the immutable
// Snapshot a front-end reads.
//
// Two rules shape it. First, Snapshot is derived only from published sources —
// the binding, the host-held projection sources (toolsSnapshot, mcpStatus) and
// the in-flight slots already cleaned up by the caller. It never samples the job
// registry or the MCP manager, and never reads agentCtx.Tools (the run goroutine
// rewrites that slice). Second, the display Operation and the four predicates a
// front-end keys off are derived in the same call, so they can never disagree.
//
// The caller must hold stateMu. Nothing here does I/O, takes another lock or
// emits an event.

// publishSnapshotLocked rebuilds and publishes the snapshot. It is a no-op once
// finalize has frozen the snapshot: the frozen copy is what a closing front-end
// reads, and mutating the live one would race it.
func (h *agentHost) publishSnapshotLocked() {
	if h.frozen.Load() != nil {
		return
	}
	s := Snapshot{}
	if b := h.binding; b != nil {
		s.Session = SessionInfo{
			ID:         b.header.ID,
			Cwd:        b.header.Cwd,
			CreatedAt:  b.header.CreatedAt,
			UpdatedAt:  b.header.UpdatedAt,
			IsSubAgent: b.header.IsSubAgent(),
		}
		s.Skills = append([]SkillRef(nil), h.skillRefs...)
	}
	applied := h.applied.Load()
	desired := h.desired.Load()
	if applied != nil {
		s.Model = modelInfoOf(applied)
	}
	if desired != nil && (applied == nil || !sameModel(*desired, *applied)) {
		pending := modelInfoOf(desired)
		s.Pending = &pending
	}
	s.Usage = h.usageInfo
	s.Tools = toolInfosOf(h.toolsSnapshot)
	s.MCP = append([]ServerStatus(nil), h.mcpStatus...)
	s.Trust = h.trustInfo
	s.Operation = h.operationLocked()
	s.Gate = h.gate
	s.Reload = h.reloadState
	s.ShellBusy = h.shell != nil

	// The four predicates are derived from Operation here and nowhere else.
	switch s.Operation {
	case OpPrompt, OpAutoCompact:
		s.Busy, s.Running, s.InputQueueable = true, true, true
	case OpCompactAttempt:
		s.Busy, s.InputQueueable, s.CompactOwnsKeyboard = true, true, true
	case OpAttemptsBetween:
		// The sticky gate between two attempts: nothing runs (the spinner stops)
		// but input still belongs to the host, which queues it.
		s.InputQueueable, s.CompactOwnsKeyboard = true, true
	case OpAutoReload:
		// Input belongs to the host: a Submit merges into the pending reload.
		s.Busy, s.InputQueueable = true, true
	case OpReload, OpRebuild, OpMCP, OpFetch, OpNewResume:
		s.Busy = true
	default:
		// idle: nothing runs, and input still belongs to the host (Submit
		// decides what to do with it).
		s.InputQueueable = true
	}
	h.snapshot.Store(&s)
}

// operationLocked is the display projection of what the host is doing. It is
// never a control input.
func (h *agentHost) operationLocked() Operation {
	if h.run != nil {
		if h.run.phase == phaseAutoCompact {
			return OpAutoCompact
		}
		return OpPrompt
	}
	if h.maint != nil {
		switch h.maint.kind {
		case maintCompactAttempt:
			return OpCompactAttempt
		case maintAutoReload:
			return OpAutoReload
		case maintReload:
			return OpReload
		case maintRebuild:
			return OpRebuild
		case maintMCP:
			return OpMCP
		case maintFetch:
			return OpFetch
		case maintNewResume:
			return OpNewResume
		}
	}
	if h.gate.Active {
		return OpAttemptsBetween
	}
	return OpIdle
}

// modelInfoOf normalizes one configuration generation, including the budget the
// loop will actually compare against.
func modelInfoOf(tc *turnConfig) ModelInfo {
	if tc == nil {
		return ModelInfo{}
	}
	return ModelInfo{
		ID:       tc.Model,
		Provider: tc.ProviderName,
		Protocol: tc.Protocol,
		Thinking: tc.Thinking,
		Budget:   budgetInfoOf(tc),
	}
}

// sameModel compares the fields Snapshot.Pending is about. The fetched catalog
// and its timestamp are deliberately not part of the comparison: /models fetch
// changes neither the model nor the budget, so it must not show up as a pending
// configuration switch.
func sameModel(a, b turnConfig) bool {
	return a.Model == b.Model &&
		a.ProviderName == b.ProviderName &&
		a.Protocol == b.Protocol &&
		a.Thinking == b.Thinking &&
		modelInfoOf(&a).Budget == modelInfoOf(&b).Budget
}

// budgetInfoOf projects the resolved plan's trigger figures. The UI renders the
// explanation instead of recomputing window-minus-reserve, which is wrong
// whenever the input ceiling or the ladder is the tighter rule.
func budgetInfoOf(tc *turnConfig) BudgetInfo {
	d := tc.Plan.TriggerInfo
	if d.Window == 0 && d.Budget == 0 && d.Reserve == 0 && d.Fraction == 0 && d.Point == 0 && d.Source == "" {
		// A plan that was never resolved (a hand-built host in a test): explain
		// against the plan's own numbers so the readout is still coherent.
		d = compaction.ExplainTrigger(tc.Plan.ContextWindow, tc.Plan.Settings)
	}
	return BudgetInfo{
		LoopWindow:    d.Window,
		LimitsSource:  string(tc.Plan.LimitsSource),
		FallbackInUse: tc.Plan.LimitsSource == provider.LimitsFallback,
		InputBudget:   d.Budget,
		TriggerPoint:  d.Point,
		Reserve:       d.Reserve,
		Fraction:      d.Fraction,
		TriggerSource: string(d.Source),
		TriggerDetail: renderTriggerDetail(d),
	}
}

// renderTriggerDetail renders the trigger explanation a UI shows beside the
// numbers, in the same words /status uses.
func renderTriggerDetail(d compaction.TriggerDetail) string {
	if d.Point <= 0 {
		if d.Window <= 0 {
			return "auto-compaction disabled (unknown window)"
		}
		return "auto-compaction disabled (compaction.enabled is off)"
	}
	source := "the reserve"
	switch d.Source {
	case compaction.TriggerSourceLadder:
		source = fmt.Sprintf("the %g%% threshold ladder", d.Fraction*100)
	case compaction.TriggerSourceConfigured:
		source = "your configured cap"
	}
	budget := ""
	if d.Budget > 0 && d.Budget != d.Window {
		budget = fmt.Sprintf(", input budget: %d", d.Budget)
	}
	return fmt.Sprintf("threshold: %d, reserve: %d%s; decided by %s", d.Point, d.Reserve, budget, source)
}

// toolInfosOf projects the host's own tool snapshot. Snapshot.Tools is derived
// from toolsSnapshot, never from agentCtx.Tools: the run goroutine rewrites the
// latter mid-run, without the host lock.
func toolInfosOf(tools []agentcore.AgentTool) []ToolInfo {
	if len(tools) == 0 {
		return nil
	}
	out := make([]ToolInfo, 0, len(tools))
	for _, t := range tools {
		if t == nil {
			continue
		}
		out = append(out, ToolInfo{Name: t.Name(), Description: t.Description()})
	}
	return out
}

// takeReportInputsLocked copies the pointers a report (or SessionView) reads
// outside the lock. Only SessionView deep-copies its history, because only it
// hands the message list to someone who keeps it while later runs append.
func (h *agentHost) takeReportInputsLocked(strict bool) reportInputs {
	in := reportInputs{
		store:     h.store,
		creds:     h.creds,
		memstore:  h.memstore,
		reminders: h.reminders,
		cwd:       h.cwd,
		desired:   h.desired.Load(),
		applied:   h.applied.Load(),
		trustInfo: h.trustInfo,
		trustMgr:  h.trust,
	}
	if b := h.binding; b != nil {
		in.agentCtx = b.agentCtx
		in.reg = b.reg
		in.telemetry = b.telemetry
		in.header = b.header
		in.memoryRoot = b.memoryRoot
		in.skills = b.skills
		in.slashReg = b.slashReg
		in.hookDeps = b.hookDeps
		in.dispatcher = b.dispatcher
		in.onEvent = b.onEvent
		in.curLeaf = b.curLeaf
		in.persisted = b.persisted
		if strict && b.agentCtx != nil {
			// The one O(n) copy allowed inside the lock: SessionView returns the
			// history to a front-end that keeps it. A resumed session replays the
			// whole conversation, not just the post-compaction context.
			msgs := b.agentCtx.Messages
			if len(h.replayHistory) > 0 {
				msgs = h.replayHistory
			}
			in.history = cloneMessageList(msgs)
		}
	}
	return in
}

// liveFromTurn synthesizes the read-only *cli.LiveConfig the shared renderers
// (cli/status.RunStatus) ask a cli.Host for. It is derived on the spot from the
// turn configuration: nothing may write to it — a write-back would bypass the
// desired/applied publication.
func liveFromTurn(tc *turnConfig) *cli.LiveConfig {
	if tc == nil {
		return &cli.LiveConfig{}
	}
	ids := make([]string, 0, len(tc.Fetched))
	for _, m := range tc.Fetched {
		ids = append(ids, m.ID)
	}
	return &cli.LiveConfig{
		Model:         tc.Model,
		ProviderName:  tc.ProviderName,
		Provider:      tc.Provider,
		BaseURL:       tc.BaseURL,
		Protocol:      tc.Protocol,
		ThinkingLevel: tc.Thinking,
		ContextWindow: tc.Plan.ContextWindow,
		Compaction:    tc.Plan,
		Shell:         tc.Shell,
		FetchedModels: ids,
		FetchedAt:     tc.FetchedAt,
	}
}

// commandLive returns the writable *cli.LiveConfig one Invoke hands to the
// temporary slash registry. It is created per call — never stored on the host —
// because the registry's closures mutate it directly (/model, /think,
// /models fetch); a shared instance would be a lockless mutable object racing
// buildConfig. The returned baseline is an independent copy of the same starting
// point, so the delta can be committed back to `desired` after the command.
func (h *agentHost) commandLive() (live, baseline *cli.LiveConfig) {
	tc := h.desired.Load()
	live = liveFromTurn(tc)
	baseline = liveFromTurn(tc)
	// The two must not share the fetched slice's backing array.
	live.FetchedModels = append([]string(nil), baseline.FetchedModels...)
	return live, baseline
}

// turnConfigFromLive converts a slash command's mutated live config back into a
// configuration generation. It reports whether anything the host tracks
// changed; a change with no net effect (nothing the plan or the model depends
// on moved) returns changed=false so no spurious publish happens.
func turnConfigFromLive(live, baseline *cli.LiveConfig, prev *turnConfig) (*turnConfig, bool) {
	if live == nil || prev == nil {
		return nil, false
	}
	changed := live.Model != baseline.Model ||
		live.ProviderName != baseline.ProviderName ||
		live.BaseURL != baseline.BaseURL ||
		live.Protocol != baseline.Protocol ||
		live.ThinkingLevel != baseline.ThinkingLevel ||
		live.Provider != baseline.Provider ||
		len(live.FetchedModels) != len(baseline.FetchedModels)
	if !changed {
		for i := range live.FetchedModels {
			if live.FetchedModels[i] != baseline.FetchedModels[i] {
				changed = true
				break
			}
		}
	}
	if !changed {
		return nil, false
	}
	next := *prev
	next.Model = live.Model
	next.ProviderName = live.ProviderName
	next.Provider = live.Provider
	next.BaseURL = live.BaseURL
	next.Protocol = live.Protocol
	next.Thinking = live.ThinkingLevel
	next.Shell = live.Shell
	next.Fetched = liveChoices(live)
	next.FetchedAt = live.FetchedAt
	// A model switch re-resolves the plan: the window, ladder and input ceiling
	// belong to the model. live.RefreshCompaction (called by the command) already
	// filled live.Compaction; a command that only touched the fetched catalog
	// leaves the previous plan untact.
	if live.Model != baseline.Model || live.ProviderName != baseline.ProviderName {
		next.Plan = live.Compaction
	}
	return &next, true
}

// liveChoices converts a live config's fetched ids into the host's catalog
// type, filling the provider and the display label at write time so a later
// /models read and the /model fetched-id check cannot disagree.
func liveChoices(live *cli.LiveConfig) []ModelChoice {
	if live == nil || len(live.FetchedModels) == 0 {
		return nil
	}
	out := make([]ModelChoice, 0, len(live.FetchedModels))
	for _, id := range live.FetchedModels {
		out = append(out, ModelChoice{Provider: live.ProviderName, ID: id, Label: id + "  (fetched)"})
	}
	return out
}
