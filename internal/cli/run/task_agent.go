// This file implements the generic `task` tool's per-call configuration: the
// resolver that turns a call's arguments into the child agent it actually runs.
//
// Without it `task` could only run one fixed child (the parent's model, the
// default tool set, the generic prompt). With it, a call states what it needs —
// start from a configured agent, use a cheaper model, narrow the tools, raise the
// thinking level, bound the run, override the context window — and the resolver
// folds those onto the definition, through the same agentPlan the named-agent
// tools are built from, so an attribute cannot mean one thing here and another
// there.
package run

import (
	"fmt"
	"strings"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli/config"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/session"
)

// taskAgentName is the name a task child that starts from no definition is
// recorded under. It is also what a continuation falls back to when the child
// session does not name a configured agent, so an inline task can be continued.
const taskAgentName = "task"

// taskResolver resolves one task call into the child spec it runs.
type taskResolver struct {
	bc agentBuildContext
}

// newTaskResolver builds the resolver for a run's task tool.
func newTaskResolver(bc agentBuildContext) *taskResolver {
	return &taskResolver{bc: bc}
}

// resolve implements runtime.SubAgentSpec.Resolve for the task tool. The result is
// a complete spec: the base (a named agent, or the generic child) with every stated
// override applied, already validated — so a bad call fails before a provider
// request is spent.
func (r *taskResolver) resolve(o runtime.SubAgentOverrides) (runtime.SubAgentSpec, error) {
	if err := validateTaskTarget(o.Provider, o.Model); err != nil {
		return runtime.SubAgentSpec{}, err
	}
	plan, err := r.basePlan(o)
	if err != nil {
		return runtime.SubAgentSpec{}, err
	}
	if err := r.applyOverrides(&plan, o); err != nil {
		return runtime.SubAgentSpec{}, err
	}
	return plan.spec(r.bc), nil
}

// validateTaskTarget enforces the task dispatch contract: every call must name
// an exact registered provider and a full model id. A missing name, a bare
// provider shorthand, or an unknown provider is rejected before any work starts
// instead of letting the resolver guess a provider (which can make the child's
// context window fall back to the 128K default). The error points at list_models
// so the caller can discover an exact pair.
func validateTaskTarget(rawProvider, rawModel string) error {
	providerName := strings.TrimSpace(rawProvider)
	model := strings.TrimSpace(rawModel)
	switch {
	case providerName == "" && model == "":
		return fmt.Errorf("provider and model are required: call list_models to see available provider/model pairs")
	case providerName == "":
		return fmt.Errorf("provider is required with model %q: call list_models to see available provider/model pairs", model)
	case model == "":
		return fmt.Errorf("model is required with provider %q: call list_models to see available provider/model pairs", providerName)
	}
	if provider.IsProviderName(model) || provider.CanonicalizeModel(model) != model {
		return fmt.Errorf("model %q is a provider shorthand, not a full model ID; call list_models to see available provider/model pairs", model)
	}
	if _, ok := provider.LookupProviderSpec(providerName); !ok {
		return fmt.Errorf("provider %q is not a registered provider: call list_models to see available provider/model pairs", providerName)
	}
	return nil
}

// requireKnownWindow rejects a child whose explicit model/provider would still
// resolve to the conservative 128K fallback unless the call states the window.
// That is the failure mode explicit names are meant to prevent: the caller can
// either pick a catalog/declared pair from list_models, declare limits, or pass
// context_window when the model truly has no built-in table entry.
func requireKnownWindow(providerName, model string, contextWindow int) error {
	if contextWindow > 0 {
		return nil
	}
	limits, source := provider.ModelContextLimits(providerName, model)
	if source != provider.LimitsFallback || limits.ContextWindow != provider.DefaultContextWindow {
		return nil
	}
	return fmt.Errorf("model %q on provider %q has no known context window (would fall back to %d tokens); call list_models to see available provider/model pairs, declare its limits, or pass context_window",
		model, providerName, provider.DefaultContextWindow)
}

// basePlan picks the starting configuration: the named agent when the call names
// one, otherwise the generic child. A continuation that does not repeat the name
// recovers it from the child session, because a sub-agent session is bound to the
// name it was started under and the loop rejects a mismatch.
func (r *taskResolver) basePlan(o runtime.SubAgentOverrides) (agentPlan, error) {
	name := o.Agent
	if name == "" {
		name = r.continuedAgentName(o.SessionID)
	}
	if name == "" {
		return r.inlinePlan(), nil
	}
	def, ok := findAgentDef(name)
	if !ok {
		if o.Agent != "" {
			return agentPlan{}, fmt.Errorf("unknown agent %q: no configured sub-agent has that name (check `agent list`)", o.Agent)
		}
		// An inferred name with no definition is a child that was started inline:
		// fall back to the generic configuration, under the name it already has.
		plan := r.inlinePlan()
		plan.Name = name
		return plan, nil
	}
	return planFromDef(def, strings.ToLower(def.Name), r.bc)
}

// inlinePlan is the generic child: the parent's model and thinking level, the
// default child tool set, and the task tool's own system prompt. It carries no
// hooks — a generic child is not a configured agent, so it has no hook set of its
// own (the same behavior the task tool had before per-call configuration).
func (r *taskResolver) inlinePlan() agentPlan {
	return agentPlan{
		Name:         taskAgentName,
		Model:        r.bc.model,
		Provider:     r.bc.provider,
		ProviderName: r.bc.providerName,
	}
}

// applyOverrides folds the call's stated fields onto the plan. Only the fields the
// call actually set are touched, so an omitted attribute keeps the base value.
func (r *taskResolver) applyOverrides(plan *agentPlan, o runtime.SubAgentOverrides) error {
	// resolve() already required both names, so a task call always replaces the
	// base model/provider with the explicit pair. Trim first so validation and
	// resolution see the same exact names (a direct caller may pass padding).
	explicitProvider := strings.TrimSpace(o.Provider)
	explicitModel := strings.TrimSpace(o.Model)
	model, prov, providerName, err := resolveChildModel(explicitModel, explicitProvider, r.bc)
	if err != nil {
		return fmt.Errorf("cannot resolve task provider/model (%s/%s): %w; call list_models to see available provider/model pairs", explicitProvider, explicitModel, err)
	}
	// A call-level window wins; otherwise a configured agent template's window
	// still protects an unlisted model from the conservative 128K fallback.
	effectiveWindow := o.ContextWindow
	if effectiveWindow <= 0 {
		effectiveWindow = plan.ContextWindow
	}
	if err := requireKnownWindow(providerName, model, effectiveWindow); err != nil {
		return err
	}
	plan.Model, plan.Provider, plan.ProviderName = model, prov, providerName
	if o.SystemPrompt != "" {
		plan.SystemPrompt = o.SystemPrompt
	}
	if len(o.Tools) > 0 {
		// Report an unknown name against the default child set, exactly as a
		// definition's allow list is reported, so a typo is visible instead of
		// silently narrowing the child to fewer tools than intended.
		_, _ = filterAgentTools(ChildToolSet(r.bc.cwd, r.bc.policy), o.Tools, plan.Name)
		plan.AllowTools = o.Tools
	}
	if t := strings.TrimSpace(o.ThinkingLevel); t != "" {
		thinking := agentcore.ThinkingLevel(t)
		if !validAgentThinking(thinking) {
			return fmt.Errorf("unknown thinking_level %q (want off|minimal|low|medium|high|xhigh|max)", t)
		}
		plan.Thinking = thinking
	}
	if o.ContextWindow > 0 {
		plan.ContextWindow = o.ContextWindow
	}
	if o.Timeout > 0 {
		plan.Timeout = o.Timeout
	}
	if o.Isolation != "" {
		iso, err := parseAgentIsolation(o.Isolation)
		if err != nil {
			return err
		}
		plan.Isolation = iso
	}
	return nil
}

// continuedAgentName reads the agent name a child session was started under. It is
// best-effort: a missing or unreadable session is left to the loop's own
// continuation check, which reports the real problem with the session id.
func (r *taskResolver) continuedAgentName(sessionID string) string {
	if strings.TrimSpace(sessionID) == "" {
		return ""
	}
	store, err := session.OpenDefaultStore()
	if err != nil {
		return ""
	}
	header, err := store.LoadHeader(sessionID)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(header.SubAgent))
}

// findAgentDef looks up a configured agent definition by name.
func findAgentDef(name string) (config.AgentConfig, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, def := range config.CurrentAgents() {
		if strings.ToLower(strings.TrimSpace(def.Name)) == name {
			return def, true
		}
	}
	return config.AgentConfig{}, false
}
