package agenthost

// Tests for the configuration setters' success paths (spec-tui-host-split §4.3
// "配置", §4.7): SetModel and SetThinking write the *desired* generation, publish
// it as Snapshot.Pending, and re-resolve the compaction plan for the new model —
// while the *applied* generation a running or next turn uses stays behind until a
// run picks it up (the generation transition itself is G16, P4).
//
// What is pinned here is the write side: the setters go through the same
// commandLive → commitCommandDeltaFrom path /model and /think use, so a failure
// there would leave the operator's switch silently lost with the applied
// configuration unchanged.

import (
	"context"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

// TestP3_SettersPublishPending drives both desired-configuration setters and
// checks the whole publication: desired written, plan re-resolved, Pending
// published, applied untouched.
func TestP3_SettersPublishPending(t *testing.T) {
	ctx := context.Background()

	// Each subtest gets its own host: the setters move one shared desired
	// generation, and a pending model switch from one subtest would show up as a
	// Pending in the next one.
	newHost := func(t *testing.T) (*agentHost, *turnConfig) {
		t.Helper()
		t.Setenv("PIGO_HOME", t.TempDir())
		h, err := New(Spec{
			Model:         "test-model",
			ProviderName:  "test-provider",
			ThinkingLevel: agentcore.ThinkingMedium,
			Provider:      &textReplyProvider{text: "answer"},
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		applied0 := hh.applied.Load()
		if applied0 == nil {
			t.Fatal("no applied configuration generation after New")
		}
		if snap := h.Snapshot(); snap.Pending != nil {
			t.Fatalf("Snapshot.Pending = %+v on a fresh host, want nil (desired equals applied)", snap.Pending)
		}
		return hh, applied0
	}

	t.Run("SetModel re-resolves the plan and publishes Pending", func(t *testing.T) {
		hh, applied0 := newHost(t)
		h := Host(hh)
		const next = "openai/gpt-4o"
		res, err := h.SetModel(ctx, next)
		if err != nil {
			t.Fatalf("SetModel(%q): %v", next, err)
		}
		if !strings.Contains(res.Text, "model switched to") || !strings.Contains(res.Text, next) {
			t.Fatalf("SetModel text = %q, want the switch confirmation naming %q", res.Text, next)
		}
		// The desired generation carries the new model and a plan resolved for
		// it: a switch that left the previous model's window behind would compact
		// against the wrong budget.
		desired := hh.desired.Load()
		if desired.Model != next {
			t.Fatalf("desired.Model = %q, want %q", desired.Model, next)
		}
		if desired.Plan.Model != next {
			t.Fatalf("desired.Plan.Model = %q, want the plan re-resolved for %q", desired.Plan.Model, next)
		}
		if desired.Plan.ContextWindow <= 0 {
			t.Fatalf("desired.Plan.ContextWindow = %d, want a resolved window", desired.Plan.ContextWindow)
		}
		if desired.Plan.ResponseMeta != nil {
			t.Error("desired.Plan carries a ResponseMeta: only a run mints one")
		}

		// The published snapshot shows the switch as pending, and the applied
		// generation a running turn uses is untouched.
		if snap := res.Snapshot; snap.Pending == nil || snap.Pending.ID != next {
			t.Fatalf("SetResult.Snapshot.Pending = %+v, want the new model %q", snap.Pending, next)
		} else if snap.Pending.Budget.LoopWindow != desired.Plan.ContextWindow {
			t.Fatalf("Pending budget window = %d, want the re-resolved %d",
				snap.Pending.Budget.LoopWindow, desired.Plan.ContextWindow)
		}
		if got := h.Snapshot().Model.ID; got != "test-model" {
			t.Fatalf("Snapshot.Model.ID = %q, want the applied generation to stay at %q", got, "test-model")
		}
		if hh.applied.Load() != applied0 {
			t.Fatal("SetModel replaced the applied generation: a setter writes desired only")
		}
	})

	t.Run("SetThinking publishes Pending and clears it again", func(t *testing.T) {
		hh, applied0 := newHost(t)
		h := Host(hh)
		res, err := h.SetThinking(ctx, agentcore.ThinkingHigh)
		if err != nil {
			t.Fatalf("SetThinking(high): %v", err)
		}
		if !strings.Contains(res.Text, string(agentcore.ThinkingHigh)) {
			t.Fatalf("SetThinking text = %q, want it to name the new level", res.Text)
		}
		if got := hh.desired.Load().Thinking; got != agentcore.ThinkingHigh {
			t.Fatalf("desired.Thinking = %q, want %q", got, agentcore.ThinkingHigh)
		}
		if snap := res.Snapshot; snap.Pending == nil || snap.Pending.Thinking != agentcore.ThinkingHigh {
			t.Fatalf("SetResult.Snapshot.Pending = %+v, want thinking %q", snap.Pending, agentcore.ThinkingHigh)
		}
		if got := h.Snapshot().Model.Thinking; got != agentcore.ThinkingMedium {
			t.Fatalf("Snapshot.Model.Thinking = %q, want the applied %q", got, agentcore.ThinkingMedium)
		}

		// Setting it back to the applied value leaves nothing pending: Pending is
		// a difference, not a record of the last write.
		back, err := h.SetThinking(ctx, agentcore.ThinkingMedium)
		if err != nil {
			t.Fatalf("SetThinking(medium): %v", err)
		}
		if back.Snapshot.Pending != nil {
			t.Fatalf("Pending = %+v after restoring the applied thinking level, want nil", back.Snapshot.Pending)
		}

		// An empty level is refused and changes nothing.
		if _, err := h.SetThinking(ctx, ""); err == nil {
			t.Fatal("SetThinking(\"\") returned nil, want an error")
		}
		if got := hh.desired.Load().Thinking; got != agentcore.ThinkingMedium {
			t.Fatalf("desired.Thinking = %q after the refused call, want it unchanged", got)
		}
		// Nothing here may have touched the applied generation either.
		if hh.applied.Load() != applied0 {
			t.Fatal("SetThinking replaced the applied generation: a setter writes desired only")
		}
	})
}
