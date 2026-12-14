package agenthost

// Tests for the per-run response accumulator (spec-tui-host-split §4.7, G01).
//
// The response record is the one piece of run configuration that must never be
// shared between runs: a transport resets and refills it on every request, so an
// accumulator carried across runs would let a policy command read one request's
// gateway headers while answering a different request. The spec therefore mints
// one per buildConfig call and forces the plan copy's pointer to nil first.
//
// The fixture needs a configured compaction policy command: without one the plan
// carries no ResponseMeta at all, both runs get nil, and "the two differ" would
// be false for reasons that have nothing to do with the invariant (P3-test §9).

import (
	"context"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/cli/config"
)

// withPolicyCommand makes the process's compaction plan resolve with a policy
// command, and restores the previous settings when the test ends. The command is
// a shell builtin that prints nothing, so evaluating it decides nothing and the
// fixed threshold policy stays in charge.
//
// It writes the process-wide config (config.SetCurrentMemory), so the package
// tests that read the resolved plan must stay sequential: no t.Parallel anywhere
// in internal/agenthost, or one test would resolve its plan under another's
// policy command and the guard below would fire on an unrelated run.
func withPolicyCommand(t *testing.T) {
	t.Helper()
	prev := config.CurrentMemory()
	mem := prev
	mem.CompactionTrigger = "true"
	config.SetCurrentMemory(mem)
	t.Cleanup(func() { config.SetCurrentMemory(prev) })
}

// TestG01_ResponseMetaPerRun proves that two consecutive runs never share a
// response accumulator: buildConfig mints a fresh one each time (the pump calls
// it once per run), resetting one leaves the other clean, and a real pair of
// runs ends up on two different records.
func TestG01_ResponseMetaPerRun(t *testing.T) {
	withPolicyCommand(t)

	t.Run("buildConfig mints one per call", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		h, err := New(Spec{
			Model:        "test-model",
			ProviderName: "test-provider",
			Provider:     &textReplyProvider{text: "ok"},
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)

		// The guard against a vacuous pass: without a policy command the plan
		// carries no accumulator and both runs would be nil, which is "equal".
		desired := hh.desired.Load()
		if desired.Plan.PolicyCommand == "" {
			t.Fatal("the fixture did not resolve a compaction policy command: " +
				"the plan has no ResponseMeta and this test would prove nothing")
		}

		tc1, cfg1 := hh.buildConfig(hh.binding)
		tc2, cfg2 := hh.buildConfig(hh.binding)
		if cfg1.ResponseMeta == nil || cfg2.ResponseMeta == nil {
			t.Fatalf("ResponseMeta = (%v, %v), want one per run", cfg1.ResponseMeta, cfg2.ResponseMeta)
		}
		if cfg1.ResponseMeta == cfg2.ResponseMeta {
			t.Fatal("two runs share one ResponseMeta: a transport's Reset would wipe " +
				"the other run's record")
		}
		// The applied generation's plan carries the same per-run pointer the run
		// config was given, and never the one the desired plan was built with.
		if tc1.Plan.ResponseMeta != cfg1.ResponseMeta || tc2.Plan.ResponseMeta != cfg2.ResponseMeta {
			t.Error("the applied plan and the run config disagree about the accumulator")
		}
		if desired.Plan.ResponseMeta != nil && cfg1.ResponseMeta == desired.Plan.ResponseMeta {
			t.Error("the run reused the accumulator the desired plan was built with")
		}

		// Resetting one run's record leaves the other clean, and filling one is
		// invisible to the other.
		cfg1.ResponseMeta.SetStatus(429)
		cfg1.ResponseMeta.AddPayload("data: first-run")
		if snap := cfg2.ResponseMeta.Snapshot(); snap.Status != 0 || len(snap.Payloads) != 0 {
			t.Errorf("the second run's record saw the first run's data: %+v", snap)
		}
		cfg2.ResponseMeta.SetStatus(200)
		cfg1.ResponseMeta.Reset()
		if snap := cfg1.ResponseMeta.Snapshot(); snap.Status != 0 || len(snap.Payloads) != 0 {
			t.Errorf("Reset left the first run's record dirty: %+v", snap)
		}
		if snap := cfg2.ResponseMeta.Snapshot(); snap.Status != 200 {
			t.Errorf("resetting the first run's record touched the second's: %+v", snap)
		}
	})

	t.Run("two consecutive runs end on two different records", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		h, err := New(Spec{
			Model:        "test-model",
			ProviderName: "test-provider",
			Provider:     &textReplyProvider{text: "the answer"},
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)

		done := make(chan Done, 2)
		go func() {
			for ev := range h.Events() {
				if d, ok := ev.(Done); ok {
					done <- d
				}
			}
		}()

		// runOnce submits one prompt and waits for its Done frame.
		runOnce := func(prompt string) {
			t.Helper()
			res, err := h.Submit(context.Background(), SubmitRequest{Raw: prompt})
			if err != nil {
				t.Fatalf("Submit(%q): %v", prompt, err)
			}
			if res.State != SubmitStarted {
				t.Fatalf("Submit(%q) state = %v, want SubmitStarted", prompt, res.State)
			}
			select {
			case d := <-done:
				if d.Err != nil {
					t.Fatalf("run %q failed: %v", prompt, d.Err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("run %q never finished", prompt)
			}
		}

		runOnce("first")
		first := hh.applied.Load().Plan.ResponseMeta
		runOnce("second")
		second := hh.applied.Load().Plan.ResponseMeta

		if first == nil || second == nil {
			t.Fatalf("applied ResponseMeta = (%v, %v), want one per run", first, second)
		}
		if first == second {
			t.Fatal("the second run reused the first run's ResponseMeta")
		}
		// The first run's record is reset and refilled with nothing: the second
		// run's is untouched by that.
		first.SetStatus(503)
		first.Reset()
		if snap := second.Snapshot(); snap.Status != 0 || len(snap.Payloads) != 0 {
			t.Errorf("the second run's record is not clean after the first was reset: %+v", snap)
		}
		// And the desired plan's own accumulator is still a third, distinct one:
		// nothing ever hands it to a run.
		if d := hh.desired.Load().Plan.ResponseMeta; d == first || d == second {
			t.Error("a run was handed the desired plan's accumulator")
		}
	})
}
