// This file covers C15's plan-level ResolvedBudget fields and clamp warnings.
package run

import (
	"bytes"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/cli/config"
	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/provider"
)

func TestPlanCompactionExposesResolvedBudget(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	config.SetCurrentMemory(config.FileConfig{}.ResolveMemorySettings())
	provider.RegisterDeclaredModels("c15test", []provider.DeclaredModel{{
		ID:     "m",
		Limits: provider.ModelLimits{ContextWindow: 32768},
	}})
	t.Cleanup(func() { provider.RegisterDeclaredModels("c15test", nil) })

	plan := PlanCompactionIn(t.TempDir(), "c15test", "m")
	if plan.Budget.EffectiveInputTokens != 32768 || plan.EffectiveInputTokens != 32768 || plan.InputBudget != 32768 {
		t.Fatalf("budget fields = %+v / input=%d, want effective 32768", plan.Budget, plan.InputBudget)
	}
	if plan.Budget.ReserveTokens != 8192 || plan.Settings.ReserveTokens != 8192 {
		t.Errorf("reserve = %d / settings %d, want 8192 (effective/4 clamp)", plan.Budget.ReserveTokens, plan.Settings.ReserveTokens)
	}
	if plan.TriggerPoint != 24576 || plan.TriggerInfo.Point != 24576 || plan.TriggerInfo.Budget != 32768 {
		t.Errorf("trigger = %d / info %+v, want 24576 against effective 32768", plan.TriggerPoint, plan.TriggerInfo)
	}
	if len(plan.Warnings) == 0 || len(plan.Budget.Warnings) == 0 {
		t.Error("clamping the default reserve/keepRecent must surface a warning")
	}
}

func TestPlanWarningsEmittedOnce(t *testing.T) {
	var buf bytes.Buffer
	diag.Install(&buf)
	t.Cleanup(func() { diag.Install(nil) })
	warning := "c15 unique warning emit-once check"
	emitPlanWarningOnce(warning)
	emitPlanWarningOnce(warning)
	if got := strings.Count(buf.String(), warning); got != 1 {
		t.Fatalf("warning emitted %d times, want 1: %q", got, buf.String())
	}
}
