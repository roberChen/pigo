package run

// Tests for the generic task tool's per-call configuration: starting from a named
// configured agent, overriding each agent attribute inline, rejecting a bad value
// before any work starts, and keeping the run-wide limits the template owns.
//
// The resolver is exercised directly (it is a plain value plus the process's
// published definitions) and end to end through the tool's Execute, so the seam
// between the two is covered rather than assumed.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/cli/config"
	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/session"
)

// taskTestContext builds a parent-side build context that can resolve real models
// without credentials: every preset id resolves its provider from the environment
// and no request is ever made in these tests.
func taskTestContext(t *testing.T) agentBuildContext {
	t.Helper()
	prov, name, err := provider.ResolveProvider("openrouter/free", "", "", "", os.Getenv)
	if err != nil {
		t.Fatalf("resolve parent provider: %v", err)
	}
	return agentBuildContext{
		cwd:          t.TempDir(),
		model:        "openrouter/free",
		provider:     prov,
		providerName: name,
	}
}

// publishAgents installs definitions for the duration of one test.
func publishAgents(t *testing.T, defs ...config.AgentConfig) {
	t.Helper()
	config.SetCurrentAgents(defs)
	t.Cleanup(func() { config.SetCurrentAgents(nil) })
}

// TestTaskResolveInlineDefaults verifies a call that states nothing runs the generic
// child: the parent's model, the tool's own instructions, no tool allow list and no
// timeout.
func TestTaskResolveInlineDefaults(t *testing.T) {
	publishAgents(t)
	bc := taskTestContext(t)
	spec, err := newTaskResolver(bc).resolve(runtime.SubAgentOverrides{})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if spec.Name != taskAgentName {
		t.Errorf("Name = %q, want %q", spec.Name, taskAgentName)
	}
	// The prompt is left to the tool (it fills it in when a resolver leaves it
	// empty), so the generic instructions are not duplicated here.
	if spec.SystemPrompt != "" {
		t.Errorf("SystemPrompt = %q, want the tool's generic prompt", spec.SystemPrompt)
	}
	if spec.Timeout != 0 || len(spec.Tools) > 0 {
		t.Errorf("inline child should be unbounded and unrestricted: timeout=%v tools=%v", spec.Timeout, spec.Tools)
	}
	if spec.NewRunConfig == nil {
		t.Fatal("resolve produced no run configuration")
	}
	runCfg := spec.NewRunConfig()
	if runCfg.LoopConfig.Model != "openrouter/free" {
		t.Errorf("child model = %q, want the parent's", runCfg.LoopConfig.Model)
	}
}

// TestTaskResolveFromNamedAgent verifies a call starting from a configured agent
// inherits that agent's complete configuration, the way dispatching the agent by
// name does.
func TestTaskResolveFromNamedAgent(t *testing.T) {
	publishAgents(t, config.AgentConfig{
		Name:           "researcher",
		Description:    "Read-only researcher",
		SystemPrompt:   "Research the repo.",
		Tools:          []string{"read", "grep"},
		Model:          "deepseek/deepseek-chat",
		ThinkingLevel:  "low",
		TimeoutSeconds: 45,
		ContextWindow:  512_000,
	})
	bc := taskTestContext(t)
	spec, err := newTaskResolver(bc).resolve(runtime.SubAgentOverrides{Agent: "researcher"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if spec.Name != "researcher" {
		t.Errorf("Name = %q, want the definition's name", spec.Name)
	}
	if spec.SystemPrompt != "Research the repo." {
		t.Errorf("SystemPrompt = %q, want the definition's", spec.SystemPrompt)
	}
	if spec.ThinkingLevel != agentcore.ThinkingLow {
		t.Errorf("ThinkingLevel = %q", spec.ThinkingLevel)
	}
	if spec.Timeout != 45*time.Second {
		t.Errorf("Timeout = %v, want 45s", spec.Timeout)
	}
	// The definition's model and window reach the child run: they are resolved into
	// the plan, not just stored.
	runCfg := spec.NewRunConfig()
	if runCfg.LoopConfig.Model != "deepseek/deepseek-chat" {
		t.Errorf("child model = %q, want the definition's", runCfg.LoopConfig.Model)
	}
	if runCfg.ContextWindow != 512_000 {
		t.Errorf("child context window = %d, want the definition's override", runCfg.ContextWindow)
	}
	childTools := toolNames(runCfg.Batch.ToolExecutorConfig.Registry.List())
	if len(childTools) != 2 {
		t.Errorf("child tools = %v, want the definition's allow list", childTools)
	}
}

// TestTaskResolveOverrideNamedAgent verifies inline fields layer over a named agent:
// the call wins for what it states and the definition keeps the rest.
func TestTaskResolveOverrideNamedAgent(t *testing.T) {
	publishAgents(t, config.AgentConfig{
		Name:         "researcher",
		SystemPrompt: "Research the repo.",
		Tools:        []string{"read", "grep"},
		Model:        "deepseek/deepseek-chat",
	})
	bc := taskTestContext(t)
	spec, err := newTaskResolver(bc).resolve(runtime.SubAgentOverrides{
		Agent:         "researcher",
		Model:         "openrouter/free",
		SystemPrompt:  "You only search.",
		Tools:         []string{"read"},
		ThinkingLevel: "high",
		ContextWindow: 64_000,
		Timeout:       90 * time.Second,
		Isolation:     "goroutine",
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if spec.SystemPrompt != "You only search." {
		t.Errorf("SystemPrompt = %q, want the call's override", spec.SystemPrompt)
	}
	if spec.ThinkingLevel != agentcore.ThinkingHigh {
		t.Errorf("ThinkingLevel = %q, want the call's override", spec.ThinkingLevel)
	}
	if spec.Timeout != 90*time.Second {
		t.Errorf("Timeout = %v, want the call's override", spec.Timeout)
	}
	runCfg := spec.NewRunConfig()
	if runCfg.LoopConfig.Model != "openrouter/free" {
		t.Errorf("child model = %q, want the call's override", runCfg.LoopConfig.Model)
	}
	if runCfg.ContextWindow != 64_000 {
		t.Errorf("child context window = %d, want the call's override", runCfg.ContextWindow)
	}
	if got := toolNames(runCfg.Batch.ToolExecutorConfig.Registry.List()); len(got) != 1 || got[0] != "read" {
		t.Errorf("child tools = %v, want only the call's read", got)
	}
}

// TestTaskResolveEmptyFieldsKeepBase guards the "only stated attributes change"
// rule: an omitted field must never erase the definition's value.
func TestTaskResolveEmptyFieldsKeepBase(t *testing.T) {
	publishAgents(t, config.AgentConfig{
		Name:           "writer",
		SystemPrompt:   "Write.",
		Model:          "deepseek/deepseek-chat",
		ThinkingLevel:  "medium",
		TimeoutSeconds: 20,
		ContextWindow:  300_000,
	})
	spec, err := newTaskResolver(taskTestContext(t)).resolve(runtime.SubAgentOverrides{Agent: "writer"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if spec.SystemPrompt != "Write." || spec.ThinkingLevel != agentcore.ThinkingMedium ||
		spec.Timeout != 20*time.Second {
		t.Errorf("empty overrides changed the base: %+v", spec)
	}
	if runCfg := spec.NewRunConfig(); runCfg.ContextWindow != 300_000 {
		t.Errorf("context window = %d, want the base's", runCfg.ContextWindow)
	}
}

// TestTaskResolveRejectsBadValues verifies every stated value is validated before
// the child starts, so a typo costs a tool error rather than a provider request.
func TestTaskResolveRejectsBadValues(t *testing.T) {
	publishAgents(t, config.AgentConfig{Name: "known"})
	bc := taskTestContext(t)
	cases := []struct {
		name string
		o    runtime.SubAgentOverrides
		want string
	}{
		{"unknown agent", runtime.SubAgentOverrides{Agent: "nope"}, "unknown agent"},
		{"unknown thinking", runtime.SubAgentOverrides{ThinkingLevel: "turbo"}, "thinking_level"},
		{"unknown isolation", runtime.SubAgentOverrides{Isolation: "vm"}, "isolation"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := newTaskResolver(bc).resolve(tc.o)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one mentioning %q", err, tc.want)
			}
		})
	}
}

// TestTaskResolveProcessIsolationCarriesWindow verifies a process-isolated child
// is told the model and the window, since it resolves its own compaction.
func TestTaskResolveProcessIsolationCarriesWindow(t *testing.T) {
	publishAgents(t)
	spec, err := newTaskResolver(taskTestContext(t)).resolve(runtime.SubAgentOverrides{
		Model:         "deepseek/deepseek-chat",
		ContextWindow: 400_000,
		Isolation:     "process",
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if spec.Isolation != runtime.SubAgentIsolationProcess {
		t.Fatalf("Isolation = %v, want process", spec.Isolation)
	}
	if spec.Process.Model != "deepseek/deepseek-chat" {
		t.Errorf("Process.Model = %q", spec.Process.Model)
	}
	if spec.Process.ContextWindow != 400_000 {
		t.Errorf("Process.ContextWindow = %d, want the override forwarded", spec.Process.ContextWindow)
	}
	if spec.Process.Compaction == nil {
		t.Error("Process.Compaction = nil, want the resolved policy forwarded")
	}

	// Without an explicit override the resolved window (from the model table /
	// [[models]] declaration) must still be forwarded: the subprocess cannot see
	// the parent's config layers.
	noOverride, err := newTaskResolver(taskTestContext(t)).resolve(runtime.SubAgentOverrides{
		Model:     "deepseek/deepseek-chat",
		Isolation: "process",
	})
	if err != nil {
		t.Fatalf("resolve without override: %v", err)
	}
	if noOverride.Process.ContextWindow <= 0 {
		t.Errorf("Process.ContextWindow = %d without override, want the resolved window", noOverride.Process.ContextWindow)
	}
}

// TestTaskResolveContinuationKeepsAgentName verifies a continuation that omits
// `agent` recovers the name from the child session: the loop rejects a continue
// whose name does not match the session's, so a resumed task must keep it.
func TestTaskResolveContinuationKeepsAgentName(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	publishAgents(t, config.AgentConfig{Name: "researcher", SystemPrompt: "Research."})

	// Save a child session the way a real run does: a sub-agent header naming the
	// agent, parented to a conversation.
	childID := saveChildSession(t, "researcher", "Research.")

	spec, err := newTaskResolver(taskTestContext(t)).resolve(runtime.SubAgentOverrides{SessionID: childID})
	if err != nil {
		t.Fatalf("resolve continuation: %v", err)
	}
	if spec.Name != "researcher" {
		t.Errorf("Name = %q, want the continued session's agent", spec.Name)
	}
	if spec.SystemPrompt != "Research." {
		t.Errorf("SystemPrompt = %q, want the agent's", spec.SystemPrompt)
	}
}

// TestTaskResolveContinuationOfInlineChild verifies an inline task can be continued
// too: with no definition to recover, the child keeps the name it was started
// under instead of being renamed and rejected.
func TestTaskResolveContinuationOfInlineChild(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	publishAgents(t)

	childID := saveChildSession(t, taskAgentName, "")
	spec, err := newTaskResolver(taskTestContext(t)).resolve(runtime.SubAgentOverrides{SessionID: childID})
	if err != nil {
		t.Fatalf("resolve continuation: %v", err)
	}
	if spec.Name != taskAgentName {
		t.Errorf("Name = %q, want %q", spec.Name, taskAgentName)
	}
}

// TestTaskToolResolvesPerCall drives the seam through the tool itself: the template
// keeps its own identity and run-wide limits while the child is configured per call.
func TestTaskToolResolvesPerCall(t *testing.T) {
	publishAgents(t)
	sem := make(chan struct{}, 1)
	jobs := runtime.NewSubAgentJobs()
	defer jobs.Shutdown()

	var resolved runtime.SubAgentOverrides
	template := runtime.NewTaskTool(nil, sem, jobs).WithResolve(func(o runtime.SubAgentOverrides) (runtime.SubAgentSpec, error) {
		resolved = o
		return runtime.SubAgentSpec{
			// The resolver deliberately leaves name/sem/jobs empty: the template owns
			// them, so a per-call spec cannot escape the run-wide limits.
			SystemPrompt: "child",
			NewRunConfig: func() runtime.RunConfig {
				return runtime.RunConfig{
					LoopConfig: runtime.LoopConfig{
						Model: "child",
						// A stream that fails to open: the child loop turns that into an
						// error message, so this test never reaches a provider while still
						// exercising the real dispatch path.
						Stream: func(context.Context, string, provider.LlmContext, provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
							return nil, errors.New("no provider in this test")
						},
					},
					Batch: agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: agenttool.NewToolRegistry()}},
				}
			},
		}, nil
	})

	if template.Name() != "task" {
		t.Fatalf("Name = %q, want task", template.Name())
	}
	spec := template.Spec()
	if spec.Sem == nil || spec.Jobs == nil {
		t.Error("template lost its run-wide semaphore or job registry")
	}

	_, err := template.Execute(context.Background(), "call-1", json.RawMessage(`{
		"prompt":"do it","mode":"sync","model":"deepseek/deepseek-chat",
		"thinking_level":"high","context_window":32000,"timeout":7,"tools":["read"]
	}`), nil)
	// The child loop fails (no provider), but resolution already ran: that is what
	// this test checks, and the failure must not be a misconfiguration error.
	if err != nil && strings.Contains(err.Error(), "unknown") {
		t.Fatalf("unexpected resolution error: %v", err)
	}
	if resolved.Model != "deepseek/deepseek-chat" || resolved.ThinkingLevel != "high" ||
		resolved.ContextWindow != 32000 || resolved.Timeout != 7*time.Second {
		t.Errorf("overrides = %+v", resolved)
	}
	if len(resolved.Tools) != 1 || resolved.Tools[0] != "read" {
		t.Errorf("tools = %v", resolved.Tools)
	}
}

// TestTaskSchemaAdvertisesAgentAttributes pins the schema the model reads: every
// field the resolver honours must be advertised, or the model cannot use it.
func TestTaskSchemaAdvertisesAgentAttributes(t *testing.T) {
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	// Read the schema off the tool rather than the constant: this is exactly what
	// the model is shown, so a drift between the two would be caught here.
	if err := json.Unmarshal(runtime.NewTaskTool(nil, nil, nil).Schema(), &schema); err != nil {
		t.Fatalf("task schema is not valid JSON: %v", err)
	}
	for _, field := range []string{
		"prompt", "mode", "description", "session_id",
		"agent", "model", "system_prompt", "tools", "thinking_level",
		"context_window", "timeout", "isolation",
	} {
		if _, ok := schema.Properties[field]; !ok {
			t.Errorf("taskSchema does not advertise %q", field)
		}
	}
	if len(schema.Required) != 2 {
		t.Errorf("required = %v, want prompt+mode", schema.Required)
	}
}

// TestPlanCompactionContextWindowOverride verifies a stated window beats the
// inferred one and is reported as declared rather than as a table entry.
func TestPlanCompactionContextWindowOverride(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	plan := PlanCompaction("openrouter", "openrouter/free", WithContextWindow(4096))
	if plan.ContextWindow != 4096 {
		t.Errorf("ContextWindow = %d, want the override", plan.ContextWindow)
	}
	if plan.LimitsSource != provider.LimitsDeclared {
		t.Errorf("LimitsSource = %q, want declared", plan.LimitsSource)
	}
	// Everything derived from the window follows it, so the trigger moves with it.
	if plan.InputBudget <= 0 || plan.InputBudget > 4096 {
		t.Errorf("InputBudget = %d, want a budget within the stated window", plan.InputBudget)
	}
	// Without an override the model's resolved window stands.
	base := PlanCompaction("openrouter", "openrouter/free")
	if base.ContextWindow == 4096 {
		t.Error("an un-overridden plan must not take the override")
	}
}

// saveChildSession writes a sub-agent session the way a real run does (a header
// naming the agent, parented to a conversation) and returns its id. The resolver
// reads that header back, so the shape has to be the persisted one.
func saveChildSession(t *testing.T, agentName, systemPrompt string) string {
	t.Helper()
	store, err := session.OpenDefaultStore()
	if err != nil {
		t.Fatalf("open session store: %v", err)
	}
	now := time.Now().UTC()
	header := session.SessionHeader{
		ID:            session.NewID(now),
		CreatedAt:     now,
		UpdatedAt:     now,
		Model:         "openrouter/free",
		Provider:      "openrouter",
		SystemPrompt:  systemPrompt,
		ParentSession: "parent-session",
		SubAgent:      agentName,
	}
	if err := store.Save(header, agentcore.MessageList{}); err != nil {
		t.Fatalf("save child session: %v", err)
	}
	return header.ID
}

// TestTaskResolveExplicitProvider pins the fix for a child whose model id does
// not identify its provider. "kimi-k3.1-pro" is served by Moonshot (unconfigured
// here) while the same model is "k3.1-pro" on the Kimi Coding endpoint, so
// inference alone picks the wrong one and the child fails on a missing key.
func TestTaskResolveExplicitProvider(t *testing.T) {
	publishAgents(t)
	bc := taskTestContext(t)

	// Inference on its own: the id is in the preset catalog, so it resolves to its
	// own provider rather than the parent's.
	inferred, err := newTaskResolver(bc).resolve(runtime.SubAgentOverrides{Model: "kimi-k3.1-pro"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got := inferred.NewRunConfig().LoopConfig.Provider; got != "moonshotai" {
		t.Fatalf("inferred provider = %q, want moonshotai (the preset owner)", got)
	}

	// An explicit provider retargets the same id to the endpoint that serves it.
	got, err := newTaskResolver(bc).resolve(runtime.SubAgentOverrides{
		Model:    "k3.1-pro",
		Provider: "kimi-coding",
	})
	if err != nil {
		t.Fatalf("resolve with provider: %v", err)
	}
	cfg := got.NewRunConfig()
	if cfg.LoopConfig.Provider != "kimi-coding" {
		t.Errorf("provider = %q, want kimi-coding", cfg.LoopConfig.Provider)
	}
	if cfg.LoopConfig.Model != "k3.1-pro" {
		t.Errorf("model = %q, want k3.1-pro", cfg.LoopConfig.Model)
	}
}

// TestTaskResolveProviderAloneRetargetsInheritedModel verifies provider can be
// given without a model: it re-points the inherited model at another gateway,
// which is how a call moves a child from a broken endpoint to a working one
// without knowing the catalog.
func TestTaskResolveProviderAloneRetargetsInheritedModel(t *testing.T) {
	publishAgents(t)
	got, err := newTaskResolver(taskTestContext(t)).resolve(runtime.SubAgentOverrides{
		Provider: "kimi-coding",
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if p := got.NewRunConfig().LoopConfig.Provider; p != "kimi-coding" {
		t.Errorf("provider = %q, want kimi-coding", p)
	}
}

// TestTaskResolveUnknownModelWarns verifies an id nothing identifies still runs
// but is reported: silently routing a delegated child to OpenRouter turns a typo
// into "openrouter: missing API key" on a request the caller never intended.
func TestTaskResolveUnknownModelWarns(t *testing.T) {
	publishAgents(t)
	var buf bytes.Buffer
	previous := diag.Writer()
	diag.Install(&buf)
	t.Cleanup(func() { diag.Install(previous) })

	spec, err := newTaskResolver(taskTestContext(t)).resolve(runtime.SubAgentOverrides{
		Model: "totally-unknown-model-xyz",
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if p := spec.NewRunConfig().LoopConfig.Provider; p != "openrouter" {
		t.Fatalf("provider = %q, want the openrouter fallback", p)
	}
	if !strings.Contains(buf.String(), "no provider identified it") {
		t.Errorf("the guess was not reported: %q", buf.String())
	}
}

// TestAgentDefinitionProvider verifies a definition's own provider reaches the
// child, so a configured agent can name a gateway the id alone does not imply.
func TestAgentDefinitionProvider(t *testing.T) {
	publishAgents(t, config.AgentConfig{
		Name:     "kimi-scout",
		Model:    "k3.1-pro",
		Provider: "kimi-coding",
	})
	spec, err := newTaskResolver(taskTestContext(t)).resolve(runtime.SubAgentOverrides{Agent: "kimi-scout"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if p := spec.NewRunConfig().LoopConfig.Provider; p != "kimi-coding" {
		t.Errorf("provider = %q, want the definition's", p)
	}
}

// TestPlanCompactionWireCapability verifies the resolver records the provider
// wire's thinking replay capability, so compaction accounting and the summary
// transcript follow what the provider actually accepts: OpenAI wires drop
// historical thinking, Anthropic replays it.
func TestPlanCompactionWireCapability(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	openaiPlan := PlanCompaction("openai", "gpt-4o")
	if !openaiPlan.Settings.DropsThinking {
		t.Error("openai plan should set DropsThinking (OpenAI wire omits historical thinking)")
	}
	if !openaiPlan.TriggerInfo.DropsThinking {
		t.Error("TriggerInfo must carry DropsThinking so displays can estimate with the same wire rule")
	}
	anthropicPlan := PlanCompaction("anthropic", "claude-sonnet-4")
	if anthropicPlan.Settings.DropsThinking {
		t.Error("anthropic plan must keep thinking (Anthropic replays signed thinking blocks)")
	}
	if anthropicPlan.TriggerInfo.DropsThinking {
		t.Error("anthropic TriggerInfo must not mark thinking dropped")
	}
}
