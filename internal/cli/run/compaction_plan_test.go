// This file tests the shared compaction resolver's trigger selection: a
// per-model compact_at replaces the [checkpoint] thresholds ladder (as the
// model declaration documentation promises), while the reserve line and the
// global [compaction] max_context still clamp it, and clearing a model
// declaration also clears its trigger.
package run

import (
	"testing"

	"github.com/roberChen/pigo/internal/cli/config"
	"github.com/roberChen/pigo/internal/provider"
)

// TestPlanCompactionPerModelCompactAtOverridesLadder pins the per-model trigger:
// declaring "compact at 90% of the input budget" must produce 90%, not the
// smaller of 90% and the default 80% ladder. The fixture mirrors deepseek-flash:
// 1,048,576 combined window with a 616,000 input ceiling, so 90% is 554,400.
func TestPlanCompactionPerModelCompactAtOverridesLadder(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	config.SetCurrentMemory(config.FileConfig{}.ResolveMemorySettings())

	provider.RegisterDeclaredModels("deepseek", []provider.DeclaredModel{{
		ID: "deepseek-flash",
		Limits: provider.ModelLimits{
			ContextWindow:  1_048_576,
			MaxInputTokens: 616_000,
		},
		Trigger: provider.ModelTrigger{Fraction: 0.90},
	}})
	t.Cleanup(func() { provider.RegisterDeclaredModels("deepseek", nil) })

	plan := PlanCompactionIn(t.TempDir(), "deepseek", "deepseek-flash")
	if plan.InputBudget != 616_000 {
		t.Fatalf("InputBudget = %d, want 616000", plan.InputBudget)
	}
	if plan.TriggerPoint != 554_400 {
		t.Errorf("TriggerPoint = %d, want 554400 (90%% of the input budget, not the 80%% ladder)",
			plan.TriggerPoint)
	}
	if plan.TriggerInfo.Source != "configured" {
		t.Errorf("TriggerInfo.Source = %q, want configured", plan.TriggerInfo.Source)
	}
	if plan.Settings.TriggerFraction != 0 {
		t.Errorf("TriggerFraction = %v, want 0 (the model trigger replaced the ladder)", plan.Settings.TriggerFraction)
	}
}

// TestPlanCompactionPerModelCompactAtStillClamped verifies the model trigger can
// only move within the safe bounds: the reserve line and an explicit global
// max_context still fire earlier when they are tighter.
func TestPlanCompactionPerModelCompactAtStillClamped(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	provider.RegisterDeclaredModels("deepseek", []provider.DeclaredModel{{
		ID:      "deepseek-flash",
		Limits:  provider.ModelLimits{ContextWindow: 1_048_576, MaxInputTokens: 616_000},
		Trigger: provider.ModelTrigger{Fraction: 0.90},
	}})
	t.Cleanup(func() { provider.RegisterDeclaredModels("deepseek", nil) })

	// A global cap below the model trigger wins.
	config.SetCurrentMemory(config.FileConfig{
		Compaction: config.CompactionConfig{MaxContext: "40%"},
	}.ResolveMemorySettings())
	t.Cleanup(func() { config.SetCurrentMemory(config.FileConfig{}.ResolveMemorySettings()) })
	if plan := PlanCompactionIn(t.TempDir(), "deepseek", "deepseek-flash"); plan.TriggerPoint != 246_400 {
		t.Errorf("with max_context 40%%: TriggerPoint = %d, want 246400", plan.TriggerPoint)
	}

	// A reserve larger than the gap left by the 90% trigger clamps it too.
	config.SetCurrentMemory(config.FileConfig{
		Checkpoint: config.CheckpointConfig{Reserved: config.IntOrString{Set: true, IsInt: true, Int: 100_000}},
	}.ResolveMemorySettings())
	if got, want := PlanCompactionIn(t.TempDir(), "deepseek", "deepseek-flash").TriggerPoint, 516_000; got != want {
		t.Errorf("with a 100000 reserve: TriggerPoint = %d, want %d (budget - reserve)", got, want)
	}
}

// TestRegisterDeclaredModelsClearsTrigger: dropping a model declaration must also
// drop its trigger, so a reloaded config cannot keep compacting on a rule the
// user removed.
func TestRegisterDeclaredModelsClearsTrigger(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	config.SetCurrentMemory(config.FileConfig{}.ResolveMemorySettings())
	provider.RegisterDeclaredModels("deepseek", []provider.DeclaredModel{{
		ID:      "deepseek-flash",
		Trigger: provider.ModelTrigger{Fraction: 0.90},
	}})
	provider.RegisterDeclaredModels("deepseek", nil)
	if mt := provider.ModelTriggerFor("deepseek", "deepseek-flash"); !mt.IsZero() {
		t.Errorf("trigger survived clearing the declaration: %+v", mt)
	}
}
