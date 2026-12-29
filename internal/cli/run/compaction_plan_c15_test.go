// This file covers C15's plan-level ResolvedBudget fields and clamp warnings.
package run

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli/config"
	"github.com/roberChen/pigo/internal/compaction"
	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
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
	t.Cleanup(func() { emittedPlanWarnings.Delete(warning) })
	emitPlanWarningOnce(warning)
	emitPlanWarningOnce(warning)
	if got := strings.Count(buf.String(), warning); got != 1 {
		t.Fatalf("warning emitted %d times, want 1: %q", got, buf.String())
	}
}

func TestPlanCompactionDeliversWarningsOnceToNoticeAndDiag(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	config.SetCurrentMemory(config.FileConfig{}.ResolveMemorySettings())
	provider.RegisterDeclaredModels("c15notice", []provider.DeclaredModel{{
		ID:     "m",
		Limits: provider.ModelLimits{ContextWindow: 8192},
	}})
	t.Cleanup(func() { provider.RegisterDeclaredModels("c15notice", nil) })

	var diagBuf bytes.Buffer
	diag.Install(&diagBuf)
	t.Cleanup(func() { diag.Install(nil) })

	plan := PlanCompactionIn(t.TempDir(), "c15notice", "m")
	t.Cleanup(func() {
		for _, warning := range plan.Warnings {
			emittedPlanWarnings.Delete(warning)
		}
	})
	if len(plan.Warnings) == 0 {
		t.Fatal("expected a clamp warning for the 8192 window")
	}
	stream := func(ctx context.Context, model string, llm provider.LlmContext, sc provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		s := provider.NewAssistantMessageEventStream(0)
		go func() {
			_ = s.Emit(ctx, provider.StreamDoneEvent{Message: agentcore.AssistantMessage{
				RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn,
				Content: agentcore.ContentList{agentcore.NewTextContent("ok")},
			}})
			s.Close()
		}()
		return s, nil
	}
	cfg := runtime.RunConfig{LoopConfig: runtime.LoopConfig{Model: "m", Provider: "c15notice", Stream: stream}}
	AttachCompaction(&cfg, plan)
	var notices []string
	cfg.Notice = func(text string) { notices = append(notices, text) }
	agentCtx := &agentcore.AgentContext{Messages: agentcore.MessageList{agentcore.UserMessage{
		RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("hi")},
	}}}
	streamEvents := runtime.StartRun(context.Background(), agentCtx, cfg)
	for range streamEvents.Events() {
	}
	if _, err := streamEvents.Result(context.Background()); err != nil {
		t.Fatalf("run result: %v", err)
	}
	if len(notices) != len(plan.Warnings) {
		t.Fatalf("visible notices = %q, want %d warning(s)", notices, len(plan.Warnings))
	}
	for i, warning := range plan.Warnings {
		if notices[i] != warning {
			t.Errorf("notice[%d] = %q, want %q", i, notices[i], warning)
		}
		if got := strings.Count(diagBuf.String(), warning); got != 1 {
			t.Errorf("diag count for %q = %d, want 1: %q", warning, got, diagBuf.String())
		}
	}
}

func TestPlanWarningKeyScopesSessionsAndPlans(t *testing.T) {
	plan := CompactionPlan{ProviderName: "p", Model: "m", ContextWindow: 8192, Settings: compaction.CompactionSettings{Enabled: true, ReserveTokens: 2048, KeepRecentTokens: 819}}
	a := PlanWarningKey("sess-a", plan, "w1")
	if a != PlanWarningKey("sess-a", plan, "w1") {
		t.Fatal("same session/plan/warning must produce the same key")
	}
	if a == PlanWarningKey("sess-b", plan, "w1") {
		t.Fatal("different session must produce a different key")
	}
	changed := plan
	changed.ContextWindow = 16384
	if a == PlanWarningKey("sess-a", changed, "w1") {
		t.Fatal("changed plan must produce a different key")
	}
	regenerated := plan
	regenerated.Generation = plan.Generation + 1
	if a == PlanWarningKey("sess-a", regenerated, "w1") {
		t.Fatal("new plan generation must produce a different key")
	}
}
