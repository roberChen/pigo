// This file covers C15's single budget resolver: the RawInputBudget truth
// table, unknown/small-window planning, reserve/keepRecent/trigger clamps,
// fixed overhead, and the resolved TriggerDetail used by policy and UI.
package compaction

import (
	"errors"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

func TestResolveBudgetTruthTable(t *testing.T) {
	settings := DefaultCompactionSettings
	tests := []struct {
		name          string
		rawWindow     int
		maxInput      int
		overhead      int
		wantRaw       int
		wantEffective int
		wantDisabled  bool
		wantTrigger   int
		wantFit       int
		wantResp      int
	}{
		{"unknown", 0, 0, 0, 0, 32768, true, 0, 28672, 4096},
		{"unknown with overhead", 0, 0, 30000, 0, 4096, true, 0, 3584, 512},
		{"max input only 1024", 0, 1024, 0, 1024, 1024, true, 0, 768, 256},
		{"max input only 4096", 0, 4096, 0, 4096, 4096, false, 3072, 3584, 512},
		{"max input only 32768", 0, 32768, 0, 32768, 32768, false, 24576, 28672, 4096},
		{"window 128k", 128000, 0, 0, 128000, 128000, false, 102400, 123904, 4096},
		{"window and smaller max input", 128000, 32000, 0, 32000, 32000, false, 24000, 28000, 4000},
		{"overhead crosses threshold", 128000, 0, 124000, 128000, 4000, true, 0, 3500, 500},
		{"effective 8192", 8192, 0, 0, 8192, 8192, false, 6144, 7168, 1024},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := ResolveBudget(tt.rawWindow, tt.maxInput, tt.overhead, settings, 0)
			if r.RawInputBudget != tt.wantRaw || r.EffectiveInputTokens != tt.wantEffective ||
				r.Disabled != tt.wantDisabled || r.TriggerTokens != tt.wantTrigger ||
				r.FitInputTokens != tt.wantFit || r.ResponseReserveTokens != tt.wantResp {
				t.Fatalf("ResolveBudget = %+v, want raw=%d effective=%d disabled=%v trigger=%d fit=%d response=%d",
					r, tt.wantRaw, tt.wantEffective, tt.wantDisabled, tt.wantTrigger, tt.wantFit, tt.wantResp)
			}
		})
	}
}

func TestResolveBudgetClampsReserveKeepRecentAndTrigger(t *testing.T) {
	settings := CompactionSettings{
		Enabled: true, ReserveTokens: 16384, KeepRecentTokens: 20000, TriggerFraction: 0.8,
	}
	r := ResolveBudget(8192, 0, 0, settings, 0)
	if r.ReserveTokens != 2048 {
		t.Errorf("ReserveTokens = %d, want 2048 (effective/4)", r.ReserveTokens)
	}
	if r.KeepRecentTokens != 819 {
		t.Errorf("KeepRecentTokens = %d, want 819 (effective/10)", r.KeepRecentTokens)
	}
	if r.TriggerTokens != 6144 {
		t.Errorf("TriggerTokens = %d, want 6144 (effective-reserve)", r.TriggerTokens)
	}
	if len(r.Warnings) < 2 {
		t.Errorf("clamping should record reserve and keepRecent warnings: %v", r.Warnings)
	}
	foundKeep := false
	for _, w := range r.Warnings {
		if strings.Contains(w, "keepRecent 20000 tokens clamped to 819") {
			foundKeep = true
		}
	}
	if !foundKeep {
		t.Errorf("missing default keepRecent clamp warning: %v", r.Warnings)
	}
	if !(256 <= r.ReserveTokens && r.ReserveTokens < r.TriggerTokens && r.TriggerTokens < r.EffectiveInputTokens) {
		t.Errorf("boundary invariant violated: %+v", r)
	}

	// Explicit configured trigger is clamped into [reserve+256, effective-512].
	low := ResolveBudget(8192, 0, 0, settings, 1)
	if low.TriggerTokens != low.ReserveTokens+TriggerGapTokens {
		t.Errorf("low trigger = %d, want lower clamp %d", low.TriggerTokens, low.ReserveTokens+TriggerGapTokens)
	}
	high := ResolveBudget(8192, 0, 0, settings, 99999)
	if high.TriggerTokens != 8192-MinContentBudget {
		t.Errorf("high trigger = %d, want upper clamp %d", high.TriggerTokens, 8192-MinContentBudget)
	}
}

func TestResolveBudgetSmallEffectiveDisabled(t *testing.T) {
	for _, effective := range []int{2047, 4095} {
		r := ResolveBudget(effective, 0, 0, DefaultCompactionSettings, 0)
		if !r.Disabled || r.TriggerTokens != 0 {
			t.Errorf("effective %d: disabled=%v trigger=%d, want disabled/0", effective, r.Disabled, r.TriggerTokens)
		}
		if r.FitInputTokens <= 0 {
			t.Errorf("effective %d: FitInputTokens = %d, want > 0", effective, r.FitInputTokens)
		}
		if len(r.Warnings) == 0 {
			t.Errorf("effective %d: expected a visible warning", effective)
		}
	}
}

func TestExplainResolvedBudgetUsesEffectiveAndTrigger(t *testing.T) {
	settings := DefaultCompactionSettings
	r := ResolveBudget(32768, 0, 0, settings, 0)
	d := ExplainResolvedBudget(r, settings)
	if d.Window != 32768 || d.Budget != r.EffectiveInputTokens || d.Point != r.TriggerTokens {
		t.Fatalf("detail = %+v, want window/effective/trigger from resolved budget %+v", d, r)
	}
	if d.Reserve != r.ReserveTokens || d.Source == TriggerSourceOff {
		t.Errorf("detail = %+v, reserve/source wrong for %+v", d, r)
	}

	unknown := ResolveBudget(0, 0, 0, settings, 0)
	if d := ExplainResolvedBudget(unknown, settings); d.Source != TriggerSourceOff || d.Point != 0 {
		t.Errorf("unknown detail = %+v, want off/0", d)
	}
	disabled := settings
	disabled.Enabled = false
	if d := ExplainResolvedBudget(r, disabled); d.Source != TriggerSourceOff || d.Point != 0 {
		t.Errorf("disabled detail = %+v, want off/0", d)
	}
	if !strings.Contains(r.Warnings[0], "reserve") && len(r.Warnings) == 0 {
		t.Errorf("unexpected warnings: %v", r.Warnings)
	}
}

func TestCheckPostCompactionFitBounds(t *testing.T) {
	budget := ResolvedBudget{FitInputTokens: 100}
	exact := []agentcore.Message{agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent(strings.Repeat("a", 400))},
	}}
	if err := CheckPostCompactionFit(budget, exact, true); err != nil {
		t.Fatalf("post estimate == Fit must pass: %v", err)
	}
	over := []agentcore.Message{agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent(strings.Repeat("a", 404))},
	}}
	if err := CheckPostCompactionFit(budget, over, true); !errors.Is(err, ErrCompactedContextStillTooLarge) {
		t.Fatalf("Fit+1 err = %v, want ErrCompactedContextStillTooLarge", err)
	}
	unknown := ResolveBudget(0, 0, 30000, DefaultCompactionSettings, 0)
	if unknown.FitInputTokens != 3584 {
		t.Fatalf("unknown planning fit = %d, want 3584", unknown.FitInputTokens)
	}
}

func TestResolveBudgetEmitsDefaultKeepRecentWarnings(t *testing.T) {
	r := ResolveBudget(8192, 0, 0, DefaultCompactionSettings, 0)
	found := false
	for _, w := range r.Warnings {
		if strings.Contains(w, "keepRecent 20000 tokens clamped to 819") {
			found = true
		}
	}
	if !found {
		t.Fatalf("warnings = %v, want default keepRecent clamp warning", r.Warnings)
	}
	zero := ResolveBudget(8192, 0, 0, CompactionSettings{Enabled: true}, 0)
	found = false
	for _, w := range zero.Warnings {
		if strings.Contains(w, "keepRecent 20000 tokens clamped to 819") {
			found = true
		}
	}
	if !found {
		t.Fatalf("zero-value warnings = %v, want default-fallback keepRecent warning", zero.Warnings)
	}
}

func TestCheckPostCompactionFitRejectsPositivePostWithZeroFit(t *testing.T) {
	budget := ResolvedBudget{FitInputTokens: 0}
	rebuilt := []agentcore.Message{agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent("x")},
	}}
	if err := CheckPostCompactionFit(budget, rebuilt, true); !errors.Is(err, ErrCompactedContextStillTooLarge) {
		t.Fatalf("zero fit err = %v, want ErrCompactedContextStillTooLarge", err)
	}
}
