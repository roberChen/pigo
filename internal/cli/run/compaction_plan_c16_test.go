// This file covers C16's fixed-overhead estimate: system prompt plus tool
// schemas are charged to ResolvedBudget before trigger/fit calculations.
package run

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli/config"
	"github.com/roberChen/pigo/internal/compaction"
	"github.com/roberChen/pigo/internal/provider"
)

type c16Tool struct {
	name   string
	desc   string
	schema json.RawMessage
}

func (t c16Tool) Name() string                               { return t.name }
func (t c16Tool) Description() string                        { return t.desc }
func (t c16Tool) Schema() json.RawMessage                    { return t.schema }
func (t c16Tool) ExecutionMode() agentcore.ToolExecutionMode { return agentcore.ToolExecutionParallel }
func (t c16Tool) Execute(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	return agentcore.AgentToolResult{}, nil
}

func TestEstimateOverheadTokensCountsPromptAndToolSchemas(t *testing.T) {
	promptOnly := EstimateOverheadTokens(strings.Repeat("p", 400), nil)
	if promptOnly != 100 {
		t.Fatalf("prompt overhead = %d, want 100", promptOnly)
	}
	huge := c16Tool{name: "big", desc: strings.Repeat("d", 400), schema: json.RawMessage(`{"type":"object","properties":{"x":{"type":"string","description":"` + strings.Repeat("s", 400) + `"}}}`)}
	withTool := EstimateOverheadTokens("", []agentcore.AgentTool{huge})
	if withTool <= promptOnly {
		t.Fatalf("tool overhead = %d, want more than prompt-only %d", withTool, promptOnly)
	}
	if got := (Env{SysPrompt: strings.Repeat("p", 400), Tools: []agentcore.AgentTool{huge}}).OverheadTokens(); got <= promptOnly {
		t.Fatalf("Env.OverheadTokens = %d, want prompt + tool overhead", got)
	}
}

func TestPlanCompactionOverheadLowersEffectiveAndTrigger(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	config.SetCurrentMemory(config.FileConfig{}.ResolveMemorySettings())
	provider.RegisterDeclaredModels("c16test", []provider.DeclaredModel{{
		ID:     "m",
		Limits: provider.ModelLimits{ContextWindow: 32768},
	}})
	t.Cleanup(func() { provider.RegisterDeclaredModels("c16test", nil) })

	base := PlanCompactionIn(t.TempDir(), "c16test", "m")
	over := PlanCompactionIn(t.TempDir(), "c16test", "m", WithOverheadTokens(8000))
	t.Cleanup(func() {
		for _, w := range append(append([]string(nil), base.Warnings...), over.Warnings...) {
			emittedPlanWarnings.Delete(w)
		}
	})
	if over.Budget.OverheadTokens != 8000 {
		t.Fatalf("OverheadTokens = %d, want 8000", over.Budget.OverheadTokens)
	}
	if got, want := over.Budget.EffectiveInputTokens, base.Budget.EffectiveInputTokens-8000; got != want {
		t.Fatalf("effective = %d, want %d", got, want)
	}
	if over.TriggerPoint >= base.TriggerPoint {
		t.Fatalf("trigger with overhead = %d, want earlier than no-overhead %d", over.TriggerPoint, base.TriggerPoint)
	}
	if over.TriggerInfo.Budget != over.Budget.EffectiveInputTokens {
		t.Errorf("TriggerInfo.Budget = %d, want effective %d", over.TriggerInfo.Budget, over.Budget.EffectiveInputTokens)
	}
	if over.FitInputTokens <= 0 {
		t.Errorf("FitInputTokens = %d, want > 0", over.FitInputTokens)
	}
}

func TestResolveBudgetOverheadKnownAndUnknown(t *testing.T) {
	known := compaction.ResolveBudget(0, 32768, 8000, compaction.DefaultCompactionSettings, 0)
	if known.RawInputBudget != 32768 || known.EffectiveInputTokens != 24768 || known.PlanningInputTokens != 0 || known.Disabled {
		t.Fatalf("known with max input + overhead = %+v", known)
	}
	if known.FitInputTokens <= 0 {
		t.Fatalf("known fit = %d, want > 0", known.FitInputTokens)
	}
	unknown := compaction.ResolveBudget(0, 0, 8000, compaction.DefaultCompactionSettings, 0)
	if unknown.RawInputBudget != 0 || !unknown.Disabled || unknown.TriggerTokens != 0 {
		t.Fatalf("unknown planning = %+v, want disabled/0 trigger", unknown)
	}
	if unknown.PlanningInputTokens != 24768 || unknown.EffectiveInputTokens != 24768 || unknown.FitInputTokens != 21672 {
		t.Fatalf("unknown planning = %+v, want planning/effective 24768 fit 21672", unknown)
	}
}
