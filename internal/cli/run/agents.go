// This file builds custom sub-agent tools from their configuration (config.toml
// `[[agents]]` tables and pigorc `agent add ...`).
//
// A defined agent is a complete agent configuration, not a prompt fragment: it
// runs its own agent loop with its own tool set, model, reasoning effort, hooks
// and timeout, and persists its own session (parented to the calling
// conversation) exactly like a top-level run. It is registered as an ordinary
// tool, so the main agent dispatches it by name and reads the child's report from
// the tool result — and can continue the same child session by passing the
// session id that result reported.
//
// Hooks are the agent's own by default (defined independently of the parent);
// inherit_hooks additionally runs the resolved global/project hook set inside the
// child. Sub-agents deliberately never get the `question` tool: they cannot ask
// the user themselves. When a child needs a decision it says so in its report, and
// the main agent asks the user and continues that child session with the answer.
package run

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/cli/config"
	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/hooks"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/sessionshell"
)

// agentBuildContext is the parent-side state an agent definition needs to build
// its tool: the working directory and tool policy for the child set, the parent's
// provider as the inheritance default, and the names already taken in the parent's
// tool set (so a definition cannot shadow a builtin).
type agentBuildContext struct {
	cwd          string
	policy       ToolPolicy
	model        string
	baseURL      string
	protocol     string
	provider     provider.Provider
	providerName string
	apiKey       string
	takenNames   map[string]bool
	jobs         *runtime.SubAgentJobs
	// shell is the session's shell; every spawn forks its own from it.
	shell *sessionshell.Shell
	// authorize is the parent session's permission gate (spec-host-standard-
	// interface §3.3 item 3). It is handed to every goroutine-mode child RunConfig
	// so the child's side-effect tool calls pass through the same session grant
	// and Approver as the parent. Nil leaves the child ungated (legacy drivers).
	authorize agentcore.AuthorizeToolCallFunc
	// hooksTrusted is the effective hook trust for a child whose definition sets
	// inherit_hooks. Nil falls back to Trusted(cwd) (legacy drivers); a host
	// supplies an explicit value so session-level trust reaches inherited
	// project hooks.
	hooksTrusted *bool
	// hooksTrust is the shared late-bound cell a host fills after tool assembly.
	// When it has a provider, that provider wins over hooksTrusted at spawn time
	// so a mid-session trust change (/trust once, /trust off, ClearSessionGrants)
	// is observed by the next child without rebuilding the tool set.
	hooksTrust *runtime.HooksTrustCell
}

// hooksTrustInput resolves the hook-trust input for one spawn: the late-bound
// cell wins when installed, otherwise the static construction-time value.
func (bc agentBuildContext) hooksTrustInput() *bool {
	if bc.hooksTrust != nil {
		if fn := bc.hooksTrust.Fn(); fn != nil {
			v := fn()
			return &v
		}
	}
	return bc.hooksTrusted
}

// buildAgentTools turns the configured agent definitions into sub-agent tools.
// A definition that cannot be built (unknown tool, unknown isolation, duplicate
// name, provider resolution failure) is reported and skipped: one bad definition
// must not take the whole session down.
func buildAgentTools(defs []config.AgentConfig, bc agentBuildContext) []agentcore.AgentTool {
	if len(defs) == 0 {
		return nil
	}
	taken := make(map[string]bool, len(bc.takenNames)+len(defs))
	for name := range bc.takenNames {
		taken[name] = true
	}
	var out []agentcore.AgentTool
	for _, def := range defs {
		name := strings.ToLower(strings.TrimSpace(def.Name))
		if name == "" {
			diag.Diagf("agent definition skipped: name is required")
			continue
		}
		if taken[name] {
			diag.Diagf("agent %q skipped: the name is already used by another tool", name)
			continue
		}
		tool, err := buildAgentTool(def, name, bc)
		if err != nil {
			diag.Diagf("agent %q skipped: %v", name, err)
			continue
		}
		reportAgentResolution(def, name, bc)
		taken[name] = true
		out = append(out, tool)
	}
	return out
}

// buildAgentTool builds one sub-agent tool from its definition.
func buildAgentTool(def config.AgentConfig, name string, bc agentBuildContext) (*runtime.SubAgentTool, error) {
	plan, err := planFromDef(def, name, bc)
	if err != nil {
		return nil, err
	}
	return runtime.NewSubAgentTool(plan.spec(bc)), nil
}

// agentPlan is one child agent's resolved configuration: the attributes a
// definition states, resolved against the parent (model, provider, thinking,
// isolation) and validated. It is the single shape both the named-agent tools and
// the generic task tool's per-call configuration go through, so an attribute
// cannot mean one thing in a definition and another in a call.
type agentPlan struct {
	// Name is the tool name the parent dispatches and the name recorded on the
	// child's session. Continuation matches a child session back to it.
	Name string
	// Description tells the parent when to dispatch this agent.
	Description string
	// SystemPrompt is the child's instructions.
	SystemPrompt string
	// Model, Provider and ProviderName are the resolved model the child runs.
	Model        string
	Provider     provider.Provider
	ProviderName string
	// Thinking is the child's reasoning effort; empty inherits the run default.
	Thinking agentcore.ThinkingLevel
	// AllowTools restricts the child to these built-in tools; empty means the
	// default child set.
	AllowTools []string
	// ContextWindow overrides the window the child compacts against; 0 means the
	// model's resolved window.
	ContextWindow int
	// Timeout bounds one child run; 0 means no cap.
	Timeout time.Duration
	// Isolation is how the child runs.
	Isolation runtime.SubAgentIsolation
	// Hooks are the child's own hooks, resolved for the calling directory.
	Hooks hooks.HookSet
	// Def is the definition the plan was built from, kept so the spawn factory
	// can resolve hooks per spawn when a live hook-trust provider is installed.
	Def config.AgentConfig
}

// planFromDef resolves a configured agent definition into a plan. The parent's
// model is the inheritance default; everything the definition states wins over
// it. Validation happens here, where the definition was read, so a bad value is
// reported once instead of failing every spawn.
func planFromDef(def config.AgentConfig, name string, bc agentBuildContext) (agentPlan, error) {
	plan := agentPlan{
		Name:          name,
		Description:   strings.TrimSpace(def.Description),
		SystemPrompt:  def.SystemPrompt,
		Model:         bc.model,
		Provider:      bc.provider,
		ProviderName:  bc.providerName,
		Thinking:      agentcore.ThinkingLevel(strings.TrimSpace(def.ThinkingLevel)),
		AllowTools:    def.Tools,
		ContextWindow: def.ContextWindow,
		Timeout:       time.Duration(def.TimeoutSeconds) * time.Second,
		Hooks:         agentHookSetWithTrust(def, bc.cwd, bc.hooksTrustInput()),
		Def:           def,
	}
	if m := strings.TrimSpace(def.Model); m != "" {
		model, prov, providerName, err := resolveChildModel(m, def.Provider, bc)
		if err != nil {
			return agentPlan{}, err
		}
		plan.Model, plan.Provider, plan.ProviderName = model, prov, providerName
		warnAmbiguousChildModel(model, def.Provider, providerName)
	}
	if plan.Thinking != "" && !validAgentThinking(plan.Thinking) {
		return agentPlan{}, fmt.Errorf("unknown thinking_level %q (want off|minimal|low|medium|high|xhigh|max)", def.ThinkingLevel)
	}
	// The allow list is validated against the default child set, which reports a
	// typo where the definition is read; the set itself is built per spawn.
	if len(plan.AllowTools) > 0 {
		if _, err := filterAgentTools(ChildToolSet(bc.cwd, bc.policy), plan.AllowTools, name); err != nil {
			return agentPlan{}, err
		}
	}
	iso, err := parseAgentIsolation(def.Isolation)
	if err != nil {
		return agentPlan{}, err
	}
	plan.Isolation = iso
	return plan, nil
}

// spec renders the plan as the runtime spec that spawns it. The factory builds one
// spawn: a forked shell, the child's tool set on it, and a RunConfig whose
// compaction is resolved for the child's model and window.
func (p agentPlan) spec(bc agentBuildContext) runtime.SubAgentSpec {
	// The parent's explicit key only applies when the child runs against the
	// provider it was resolved for; otherwise the child resolves its own.
	creds := provider.NewCredentialStore(nil)
	if p.ProviderName == bc.providerName {
		creds.SetOverride(p.ProviderName, bc.apiKey)
	}
	hookSet := p.Hooks
	factory := func() runtime.RunConfig {
		// Every spawn gets its own shell, forked from the session's committed
		// state: a child sees what the session exported and defined, and cannot
		// change it.
		var sh *sessionshell.Shell
		if bc.shell != nil {
			sh = bc.shell.Fork()
		}
		// When the assembly carries a live hook-trust cell, resolve the child's
		// hooks now from the definition: a trust change since assembly
		// (ClearSessionGrants, /trust once) is then observed by the next spawn
		// instead of being frozen into the tool at build time.
		own := hookSet
		if bc.hooksTrust != nil && bc.hooksTrust.Fn() != nil {
			trusted := bc.hooksTrustInput()
			own = agentHookSetWithTrust(p.Def, bc.cwd, trusted)
		}
		tools := ChildToolSetIn(bc.cwd, bc.policy, sh)
		if len(p.AllowTools) > 0 {
			tools, _ = filterAgentTools(tools, p.AllowTools, p.Name)
		}
		cfg := runtime.RunConfig{
			LoopConfig: runtime.LoopConfig{
				Model:         p.Model,
				Provider:      p.ProviderName,
				ThinkingLevel: p.Thinking,
				Stream:        provider.StreamFnFromProvider(p.Provider),
				GetAPIKey:     creds.GetAPIKey,
			},
			Batch: agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{
				Registry: ToolRegistry(tools),
				// Inherit the parent session's permission gate (spec-host-standard-
				// interface §3.3 item 3): a goroutine child's side-effect tool calls
				// are authorized by the same closure, same session grant and same
				// Approver — a child cannot bypass the parent's gate.
				AuthorizeToolCall: bc.authorize,
			}},
		}
		// Children compact like a top-level run: the child model's own window and
		// input ceiling, the configured ladder/reserve, and the user's policy. A
		// delegation that outlives its budget must compact, not overflow — and it
		// must use the same numbers the parent would for that model, unless the
		// definition (or the call) stated the window.
		AttachCompaction(&cfg, PlanCompaction(p.ProviderName, p.Model, WithShell(sh), WithContextWindow(p.ContextWindow), WithOverheadTokens(EstimateOverheadTokens(p.SystemPrompt, tools))))
		if d := hooks.NewDispatcher(own, bc.cwd, diag.Writer(), hooks.WithShell(sh)); d != nil {
			deps := HookDeps{ProjectDir: bc.cwd, WarnLog: diag.Writer(), Shell: sh}
			InstallToolSeams(&cfg, d, deps)
			// A child ends on SubagentStop, not the parent's Stop event.
			InstallSubagentStop(&cfg, d, deps)
		}
		return cfg
	}

	spec := runtime.SubAgentSpec{
		Name:          p.Name,
		Description:   p.Description,
		SystemPrompt:  p.SystemPrompt,
		NewRunConfig:  factory,
		ThinkingLevel: p.Thinking,
		Timeout:       p.Timeout,
		Jobs:          bc.jobs,
		HooksTrust:    bc.hooksTrust,
	}
	if spec.Description == "" {
		spec.Description = "Delegate work to the " + p.Name + " sub-agent."
	}
	if p.Isolation == runtime.SubAgentIsolationProcess {
		spec.Isolation = runtime.SubAgentIsolationProcess
		// The RPC child rebuilds these builtins by name and resolves its budget
		// against their full schemas. Use the same filtered child tool set here so
		// percentage reserve/cap settings are converted against the same overhead
		// base the child will use.
		processTools := ChildToolSetIn(bc.cwd, bc.policy, nil)
		if len(p.AllowTools) > 0 {
			processTools, _ = filterAgentTools(processTools, p.AllowTools, p.Name)
		}
		spec.Tools = processTools
		processPlan := PlanCompaction(p.ProviderName, p.Model,
			WithContextWindow(p.ContextWindow),
			WithOverheadTokens(EstimateOverheadTokens(p.SystemPrompt, processTools)))
		spec.Process = runtime.SubAgentProcessConfig{
			Model:         p.Model,
			Provider:      p.ProviderName,
			BaseURL:       bc.baseURL,
			Protocol:      bc.protocol,
			ContextWindow: processPlan.ContextWindow,
			Compaction:    &processPlan.Settings,
		}
	}
	return spec
}

// resolveChildModel resolves a model id for a child: the parent's endpoint
// defaults are the fallback, and the id picks its own provider exactly as it would
// on the command line.
func resolveChildModel(model, explicitProvider string, bc agentBuildContext) (string, provider.Provider, string, error) {
	model = provider.CanonicalizeModel(model)
	prov, providerName, err := provider.ResolveProvider(model, bc.baseURL, bc.protocol, explicitProvider, os.Getenv)
	if err != nil {
		return "", nil, "", fmt.Errorf("model %q: %w", model, err)
	}
	return model, prov, providerName, nil
}

// reportAgentResolution states, at definition time, which provider an agent's
// model resolved to.
//
// Without it the answer only appears when the agent is first dispatched — and the
// worst case (an id nothing identifies, routed to OpenRouter) appears as a failed
// request rather than a configuration mistake. `agent list` cannot do this itself:
// it lives in the config package, which provider imports, so the resolution has to
// be reported from the layer that owns it.
func reportAgentResolution(def config.AgentConfig, name string, bc agentBuildContext) {
	if strings.TrimSpace(def.Model) == "" {
		if p := strings.TrimSpace(def.Provider); p != "" {
			diag.Diagf("agent %q: provider %s, inherited model", name, p)
		}
		return
	}
	model, _, providerName, err := resolveChildModel(def.Model, def.Provider, bc)
	if err != nil {
		return // buildAgentTool already reported it
	}
	source := "inferred"
	if def.Provider != "" {
		source = "explicit"
	}
	diag.Diagf("agent %q: model %s → provider %s (%s)", name, model, providerName, source)
}

// warnAmbiguousChildModel reports a child model whose provider had to be guessed.
//
// provider.ResolveProvider falls back to OpenRouter for an id nothing identifies,
// which is the right default for the CLI (an explicit -m may well be an OpenRouter
// id) but a poor one for a delegated child: the mistake surfaces later as
// "openrouter: missing API key" on a request the caller never meant to send there.
// The child still runs — refusing would be worse — but the guess is reported so the
// caller can add `provider` to the call or to the agent definition.
func warnAmbiguousChildModel(model, explicitProvider, resolvedProvider string) {
	if explicitProvider != "" || resolvedProvider != "openrouter" {
		return
	}
	if _, known := provider.LookupPreset(model); known {
		return
	}
	if inferred, ok := provider.InferProviderFromModel(model); ok && inferred != "" {
		return
	}
	diag.Diagf("sub-agent model %q: no provider identified it, so it was routed to OpenRouter; "+
		"set provider explicitly if that is wrong", model)
}

// parseAgentIsolation validates an isolation setting.
func parseAgentIsolation(raw string) (runtime.SubAgentIsolation, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "goroutine":
		return runtime.SubAgentIsolationGoroutine, nil
	case "process":
		return runtime.SubAgentIsolationProcess, nil
	default:
		return runtime.SubAgentIsolationGoroutine, fmt.Errorf("unknown isolation %q (want goroutine or process)", raw)
	}
}

// filterAgentTools narrows the child tool set to the definition's allow list.
// An unknown name is reported and dropped: a typo should not silently widen or
// empty the agent's tool set without saying so.
func filterAgentTools(tools []agentcore.AgentTool, allow []string, agentName string) ([]agentcore.AgentTool, error) {
	want := make(map[string]bool, len(allow))
	for _, name := range allow {
		if n := strings.ToLower(strings.TrimSpace(name)); n != "" {
			want[n] = true
		}
	}
	out := make([]agentcore.AgentTool, 0, len(tools))
	for _, tool := range tools {
		if want[strings.ToLower(tool.Name())] {
			out = append(out, tool)
			delete(want, strings.ToLower(tool.Name()))
		}
	}
	for name := range want {
		diag.Diagf("agent %q: tool %q is not available to sub-agents and was ignored", agentName, name)
	}
	return out, nil
}

// agentHookSet resolves an agent's hooks with the legacy trust lookup (nil
// explicit value). It is kept for callers that have no session-level trust
// context; assembly paths go through agentHookSetWithTrust.
func agentHookSet(def config.AgentConfig, cwd string) hooks.HookSet {
	return agentHookSetWithTrust(def, cwd, nil)
}

// agentHookSetWithTrust resolves an agent's hooks: its own definitions plus,
// when inherit_hooks is set, the resolved global/project hook set (which already
// includes any pigorc hooks). hooksTrusted, when non-nil, is the host-injected
// effective trust (sessionTrusted || persisted); nil falls back to Trusted(cwd)
// so REPL/headless keep their behavior. The agent's own hooks come first so they
// run before inherited ones, matching the usual precedence.
func agentHookSetWithTrust(def config.AgentConfig, cwd string, hooksTrusted *bool) hooks.HookSet {
	var set hooks.HookSet
	for _, h := range def.Hooks {
		canonical, ok := hooks.CanonicalEvent(h.Event)
		if !ok {
			diag.Diagf("agent %q: unknown hook event %q ignored", def.Name, h.Event)
			continue
		}
		if strings.TrimSpace(h.Command) == "" {
			diag.Diagf("agent %q: hook %s has no command, ignored", def.Name, canonical)
			continue
		}
		var timeout *int
		if h.Timeout > 0 {
			n := h.Timeout
			timeout = &n
		}
		if set == nil {
			set = make(hooks.HookSet)
		}
		set[canonical] = append(set[canonical], hooks.HookMatcherConfig{
			Matcher: h.Matcher,
			Hooks:   []hooks.HookConfig{{Type: hooks.CommandType, Command: h.Command, Timeout: timeout}},
		})
	}
	if !def.InheritHooks {
		return set
	}
	trusted := Trusted(cwd)
	if hooksTrusted != nil {
		trusted = *hooksTrusted
	}
	inherited, err := ResolveHookSet(cwd, trusted)
	if err != nil {
		diag.Diagf("agent %q: inherited hooks disabled: %v", def.Name, err)
		return set
	}
	for event, matchers := range inherited {
		if len(matchers) == 0 {
			continue
		}
		if set == nil {
			set = make(hooks.HookSet)
		}
		set[event] = append(set[event], matchers...)
	}
	return set
}

// validAgentThinking reports whether level is one of the reasoning-effort values
// the loop accepts. It mirrors the enum in agentcore without importing the prompts
// package (which sits above this one).
func validAgentThinking(level agentcore.ThinkingLevel) bool {
	switch level {
	case agentcore.ThinkingOff, agentcore.ThinkingMinimal, agentcore.ThinkingLow,
		agentcore.ThinkingMedium, agentcore.ThinkingHigh, agentcore.ThinkingXHigh,
		agentcore.ThinkingMax:
		return true
	}
	return false
}
