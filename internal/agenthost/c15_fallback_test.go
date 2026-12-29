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
