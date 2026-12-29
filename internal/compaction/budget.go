// This file implements C15's single budget model: ResolveBudget turns a model
// window, an input ceiling, fixed overhead and configured thresholds into the
// one set of numbers every compaction path uses (plan, loop, policy, UI).
package compaction

import (
	"errors"
	"fmt"
	"math"

	"github.com/roberChen/pigo/internal/agentcore"
)

// ErrCompactedContextStillTooLarge marks a compaction result whose rebuilt
// (checkpoint + retained tail) context still exceeds the resolved fit budget.
// It is permanent for the turn and must not be installed.
var ErrCompactedContextStillTooLarge = errors.New("compaction: rebuilt context exceeds fit budget")

// CheckPostCompactionFit enforces C15/C11's installation gate: the rebuilt
// checkpoint plus retained tail must fit ResolvedBudget.FitInputTokens.
func CheckPostCompactionFit(budget ResolvedBudget, rebuilt []agentcore.Message, replaysThinking bool) error {
	post := EstimatePostCompactionTokensForWire(rebuilt, replaysThinking)
	if budget.FitInputTokens > 0 && post > budget.FitInputTokens {
		return fmt.Errorf("%w: rebuilt context is %d tokens, fit budget is %d",
			ErrCompactedContextStillTooLarge, post, budget.FitInputTokens)
	}
	return nil
}

// Budget constants frozen by the C15 SPEC.
const (
	// MinSummaryInputTokens is the smallest effective input budget at which
	// automatic summarization is allowed to run.
	MinSummaryInputTokens = 4096
	// MinChunkTokens is the smallest per-chunk input allowance in C1.
	MinChunkTokens = 256
	// MinContentBudget is the smallest space left for conversation content.
	MinContentBudget = 512
	// MinReserveTokens is the lower clamp for the summary reserve.
	MinReserveTokens = 256
	// MinKeepRecentTokens is the lower clamp for retained recent context.
	MinKeepRecentTokens = 128
	// TriggerGapTokens is the gap kept between the reserve and the trigger.
	TriggerGapTokens = 256
	// DefaultUnknownSummaryInputBudgetTokens is the planning budget used when
	// the model window is genuinely unknown.
	DefaultUnknownSummaryInputBudgetTokens = 32768
	// responseReserveCeiling caps the fixed slice reserved for provider reply
	// variance in FitInputTokens.
	responseReserveCeiling = 4096
)

// ResolvedBudget is the single resolved budget shared by C1/C2 planning, C11
// fit checks, DecideCompact/custom policies, and the UI readouts.
type ResolvedBudget struct {
	RawContextWindow      int
	RawInputBudget        int
	OverheadTokens        int
	EffectiveInputTokens  int
	PlanningInputTokens   int
	ResponseReserveTokens int
	FitInputTokens        int
	ReserveTokens         int
	KeepRecentTokens      int
	TriggerTokens         int
	Disabled              bool
	Warnings              []string
}

// RawInputBudget applies the C15 input-budget rule before fixed overhead is
// subtracted. A zero rawWindow with a positive maxInputTokens is a known input
// ceiling; only both being non-positive means genuinely unknown.
func RawInputBudget(rawWindow, maxInputTokens int) int {
	switch {
	case rawWindow > 0:
		if maxInputTokens > 0 && maxInputTokens < rawWindow {
			return maxInputTokens
		}
		return rawWindow
	case maxInputTokens > 0:
		return maxInputTokens
	default:
		return 0
	}
}

func clampBudgetInt(v, lo, hi int) int {
	if hi < lo {
		return lo
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// ResolveBudget is the single budget resolver for C15. configuredTrigger, when
// positive, is the explicit absolute trigger configured by the caller; when
// zero the trigger is derived from settings (fraction and absolute cap, or the
// default effective-reserve line).
func ResolveBudget(rawWindow, maxInputTokens, overhead int, settings CompactionSettings, configuredTrigger int) ResolvedBudget {
	if overhead < 0 {
		overhead = 0
	}
	resolved := ResolvedBudget{
		RawContextWindow: rawWindow,
		RawInputBudget:   RawInputBudget(rawWindow, maxInputTokens),
		OverheadTokens:   overhead,
	}
	raw := resolved.RawInputBudget
	if raw <= 0 {
		planning := DefaultUnknownSummaryInputBudgetTokens - overhead
		if planning < MinSummaryInputTokens {
			planning = MinSummaryInputTokens
		}
		resolved.EffectiveInputTokens = planning
		resolved.PlanningInputTokens = planning
		resolved.ResponseReserveTokens = clampBudgetInt(planning/8, MinReserveTokens, responseReserveCeiling)
		resolved.FitInputTokens = planning - resolved.ResponseReserveTokens
		if resolved.FitInputTokens < 0 {
			resolved.FitInputTokens = 0
		}
		resolved.ReserveTokens = settings.ReserveTokens
		resolved.KeepRecentTokens = settings.KeepRecentTokens
		resolved.TriggerTokens = 0
		resolved.Disabled = true
		return resolved
	}

	effective := raw - overhead
	if effective < 0 {
		effective = 0
	}
	resolved.EffectiveInputTokens = effective
	resolved.ResponseReserveTokens = clampBudgetInt(effective/8, MinReserveTokens, responseReserveCeiling)
	resolved.FitInputTokens = effective - resolved.ResponseReserveTokens
	if resolved.FitInputTokens < 0 {
		resolved.FitInputTokens = 0
	}
	if effective < MinSummaryInputTokens {
		resolved.ReserveTokens = settings.ReserveTokens
		resolved.KeepRecentTokens = settings.KeepRecentTokens
		resolved.TriggerTokens = 0
		resolved.Disabled = true
		resolved.Warnings = append(resolved.Warnings, fmt.Sprintf(
			"effective input budget %d is below the %d-token minimum; automatic compaction is disabled",
			effective, MinSummaryInputTokens))
		return resolved
	}

	// Reserve: at least 256, never more than a quarter of the effective budget
	// and always leaving at least 1024 tokens of conversation/trigger room.
	reserveMax := effective / 4
	if cap := effective - 1024; cap < reserveMax {
		reserveMax = cap
	}
	if reserveMax < MinReserveTokens {
		reserveMax = MinReserveTokens
	}
	resolved.ReserveTokens = clampBudgetInt(settings.ReserveTokens, MinReserveTokens, reserveMax)
	if resolved.ReserveTokens != settings.ReserveTokens {
		resolved.Warnings = append(resolved.Warnings, fmt.Sprintf(
			"reserve %d tokens clamped to %d for effective input budget %d",
			settings.ReserveTokens, resolved.ReserveTokens, effective))
	}

	keepRequested := settings.KeepRecentTokens
	if keepRequested <= 0 {
		keepRequested = DefaultCompactionSettings.KeepRecentTokens
	}
	keepMax := effective / 10
	if keepMax < MinKeepRecentTokens {
		keepMax = MinKeepRecentTokens
	}
	resolved.KeepRecentTokens = clampBudgetInt(keepRequested, MinKeepRecentTokens, keepMax)
	if resolved.KeepRecentTokens != settings.KeepRecentTokens && settings.KeepRecentTokens != DefaultCompactionSettings.KeepRecentTokens {
		resolved.Warnings = append(resolved.Warnings, fmt.Sprintf(
			"keepRecent %d tokens clamped to %d for effective input budget %d",
			settings.KeepRecentTokens, resolved.KeepRecentTokens, effective))
	}

	lo := resolved.ReserveTokens + TriggerGapTokens
	hi := effective - MinContentBudget
	configured, _ := resolveConfiguredTrigger(effective, resolved.ReserveTokens, settings, configuredTrigger)
	trigger := clampBudgetInt(configured, lo, hi)
	if trigger != configured {
		resolved.Warnings = append(resolved.Warnings, fmt.Sprintf(
			"trigger %d clamped to %d (safe range %d..%d) for effective input budget %d",
			configured, trigger, lo, hi, effective))
	}
	resolved.TriggerTokens = trigger
	return resolved
}

// resolveConfiguredTrigger returns the pre-clamp trigger value and the source
// that produced it. The smallest of the default reserve line, the configured
// fraction ladder and an absolute cap wins, matching the established policy.
func resolveConfiguredTrigger(effective, reserve int, settings CompactionSettings, explicit int) (int, TriggerSource) {
	if explicit > 0 {
		return explicit, TriggerSourceConfigured
	}
	configured := effective - reserve
	source := TriggerSourceReserve
	if settings.TriggerFraction > 0 {
		line := int(math.Round(float64(effective) * settings.TriggerFraction))
		if line > 0 && line < configured {
			configured = line
			source = TriggerSourceLadder
		}
	}
	if settings.TriggerTokens > 0 && settings.TriggerTokens < configured {
		configured = settings.TriggerTokens
		source = TriggerSourceConfigured
	}
	return configured, source
}

// ExplainResolvedBudget renders the resolved numbers into the detail shape the
// UI and policy logs consume. Budget is EffectiveInputTokens and Point is the
// resolved TriggerTokens; neither is recomputed from the raw window.
func ExplainResolvedBudget(r ResolvedBudget, settings CompactionSettings) TriggerDetail {
	d := TriggerDetail{
		Window:   r.RawContextWindow,
		Budget:   r.EffectiveInputTokens,
		Reserve:  r.ReserveTokens,
		Fraction: settings.TriggerFraction,
		Source:   TriggerSourceOff,
	}
	if !settings.Enabled || r.Disabled || r.TriggerTokens <= 0 {
		return d
	}
	_, source := resolveConfiguredTrigger(r.EffectiveInputTokens, r.ReserveTokens, settings, 0)
	d.Point = r.TriggerTokens
	d.Source = source
	return d
}
