// This file tests the host-side provider-held compaction mode: a provider
// exception during auto-compaction must abort the run, keep the automatic gate
// active with LastErr, and not install a checkpoint (tasks/spec-compaction-overlimit.md).
package agenthost

import (
	"context"
	"errors"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

func TestAutoCompactionProviderExceptionKeepsGate(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	prov := newAutoCompactProvider()
	prov.releaseSummary()
	prov.summaryErr = errors.New("summarizer 503")
	h, err := New(Spec{
		Model:         "compact-test",
		ProviderName:  "compact-test",
		Provider:      prov,
		ContextWindow: autoCompactWindow,
		SessionStore:  newFakeStore(),
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)

	if res, err := h.Submit(context.Background(), SubmitRequest{Raw: prov.prompt}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(t, "provider-held auto-compaction settle", func() bool {
		snap := h.Snapshot()
		return snap.Operation == OpAttemptsBetween && snap.Gate.Active && snap.Gate.Automatic && snap.Gate.LastErr != ""
	})
	snap := h.Snapshot()
	if !snap.Gate.Active || !snap.Gate.Automatic {
		t.Fatalf("gate = %+v, want active automatic provider-held gate", snap.Gate)
	}
	if len(hh.binding.agentCtx.Messages) == 0 || hh.binding.agentCtx.Messages[0].Role() == agentcore.RoleCompaction {
		t.Fatal("provider exception installed a compaction checkpoint")
	}
	var compactions []Compaction
	for _, ev := range log.snapshot() {
		if c, ok := ev.(Compaction); ok {
			compactions = append(compactions, c)
		}
	}
	if len(compactions) != 1 || !compactions[0].Ev.Retrying || compactions[0].Ev.ErrorMessage == "" {
		t.Fatalf("Compaction frames = %+v, want one Retrying=true provider exception", compactions)
	}
	if got := prov.requestCount(); got != 2 {
		t.Fatalf("provider calls = %d, want 2 (turn + one failed summary, no retry)", got)
	}
	// A queued prompt stays queued while the provider-held gate is active.
	queued, err := h.Submit(context.Background(), SubmitRequest{Raw: "after provider outage"})
	if err != nil || queued.State != SubmitQueued {
		t.Fatalf("Submit while provider-held = (%+v, %v), want SubmitQueued", queued, err)
	}
}
