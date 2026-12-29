package agenthost

import (
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/compaction"
)

func TestBudgetInfoFallbackSmallWindowNamesRealReason(t *testing.T) {
	info := budgetInfoOf(&turnConfig{Plan: run.CompactionPlan{
		ContextWindow: 4095,
		Settings:      compaction.CompactionSettings{Enabled: true, ReserveTokens: 500, KeepRecentTokens: 100},
	}})
	if !strings.Contains(info.TriggerDetail, "below 4096") || strings.Contains(info.TriggerDetail, "enabled is off") {
		t.Fatalf("trigger detail = %q, want below-4096 reason", info.TriggerDetail)
	}
}

func TestBudgetInfoZeroEffectiveNamesBelowMinimum(t *testing.T) {
	info := budgetInfoOf(&turnConfig{Plan: run.CompactionPlan{
		ContextWindow: 1000,
		Settings:      compaction.CompactionSettings{Enabled: true},
		TriggerInfo:   compaction.TriggerDetail{Window: 1000, Budget: 0, Source: compaction.TriggerSourceOff},
		Budget:        compaction.ResolvedBudget{RawContextWindow: 1000, Disabled: true, EffectiveInputTokens: 0},
	}})
	if !strings.Contains(info.TriggerDetail, "below 4096") || strings.Contains(info.TriggerDetail, "enabled is off") {
		t.Fatalf("trigger detail = %q, want below-4096 reason for zero effective budget", info.TriggerDetail)
	}
}
