package run

import (
	"testing"

	"github.com/roberChen/pigo/internal/cli/config"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
)

// TestC16ProcessSubagentResolvesWithChildToolOverhead compares the process
// subagent's forwarded compaction settings with the budget an RPC child builds
// from the same prompt and full filtered tool set. Percentage caps and reserves
// must be converted against that same effective base.
func TestC16ProcessSubagentResolvesWithChildToolOverhead(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	provider.RegisterDeclaredModels("deepseek", []provider.DeclaredModel{{
		ID:      "deepseek-chat",
		Limits:  provider.ModelLimits{ContextWindow: 32768},
		Trigger: provider.ModelTrigger{Fraction: 0.70},
	}})
	t.Cleanup(func() { provider.RegisterDeclaredModels("deepseek", nil) })
	config.SetCurrentMemory(config.FileConfig{
		Compaction: config.CompactionConfig{MaxContext: "40%"},
		Checkpoint: config.CheckpointConfig{Reserved: config.IntOrString{Set: true, Str: "15%"}},
	}.ResolveMemorySettings())
	t.Cleanup(func() { config.SetCurrentMemory(config.FileConfig{}.ResolveMemorySettings()) })
	publishAgents(t)

	spec, err := newTaskResolver(taskTestContext(t)).resolve(runtime.SubAgentOverrides{
		Model:         "deepseek/deepseek-chat",
		Provider:      "deepseek",
		ContextWindow: 32768,
		Isolation:     "process",
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(spec.Tools) == 0 {
		t.Fatal("process spec forwarded no child tools; overhead cannot match the RPC child")
	}
	wantOverhead := EstimateOverheadTokens(spec.SystemPrompt, spec.Tools)
	promptOnly := EstimateOverheadTokens(spec.SystemPrompt, nil)
	if wantOverhead <= promptOnly {
		t.Fatalf("child overhead = %d, want > prompt-only %d", wantOverhead, promptOnly)
	}
	want := PlanCompaction("deepseek", "deepseek/deepseek-chat",
		WithContextWindow(32768), WithOverheadTokens(wantOverhead))
	if spec.Process.Compaction == nil {
		t.Fatal("Process.Compaction = nil")
	}
	if *spec.Process.Compaction != want.Settings {
		t.Fatalf("forwarded compaction = %+v, want %+v resolved with full child-tool overhead", *spec.Process.Compaction, want.Settings)
	}
	// The converted cap must reflect the tool overhead, not the prompt-only base.
	promptOnlyPlan := PlanCompaction("deepseek", "deepseek/deepseek-chat",
		WithContextWindow(32768), WithOverheadTokens(promptOnly))
	if spec.Process.Compaction.TriggerTokens >= promptOnlyPlan.Settings.TriggerTokens {
		t.Fatalf("process trigger = %d, want earlier than prompt-only %d", spec.Process.Compaction.TriggerTokens, promptOnlyPlan.Settings.TriggerTokens)
	}
}
