package agenthost

// TestG15_P4_OverridePending covers G15's P4 half (spec-tui-host-split §9): an
// automatic reload overrides a pending configuration switch.
//
// The operator's SetModel writes the *desired* generation; a reload then reads
// disk, which is the newer intent, so the run that follows the reload must use
// what the file says rather than the switch that was waiting. The failure path is
// the mirror image: a reload that failed changed nothing, so the pending switch
// is still the operator's latest word and the run uses it.
//
// Both cases assert on the model the provider was actually asked for, not on the
// configuration structs: that is the only place "最终请求为 B" is observable, and
// it is why the fixture needs a real (loopback) endpoint — /model resolves a
// provider from the registry, so the run after a switch talks to the gateway the
// switch resolved.

import (
	"context"
	"errors"
	"testing"

	"github.com/roberChen/pigo/internal/cli/run"
)

// TestG15_P4_OverridePending drives a pending model switch into an automatic
// reload and checks which model the next run asks for.
func TestG15_P4_OverridePending(t *testing.T) {
	const (
		providerName = "p4-gw"
		// modelX is what the session started on, so the switch to modelA is a real
		// pending change (Snapshot.Pending non-nil) rather than a no-op: an
		// override of "nothing pending" would pass without exercising the case.
		modelX = "p4-model-x"
		modelA = "p4-model-a"
		modelB = "p4-model-b"
	)

	// newHost assembles a host on the loopback gateway with a model switch already
	// pending, and a fake reloader primed to report a changed config file.
	newHost := func(t *testing.T, reloader *fakeReloader) (*agentHost, *p4Server) {
		t.Helper()
		t.Setenv("PIGO_HOME", t.TempDir())
		srv := newP4Server(t)
		p4Gateway(t, providerName, srv.baseURL(), []p4Model{{id: modelX}, {id: modelA}, {id: modelB}})
		h, err := New(Spec{
			Model:        modelX,
			ProviderName: providerName,
			APIKey:       "test-key",
			BaseURL:      srv.baseURL(),
			Provider:     p4Driver(srv.baseURL()),
			Reloader:     reloader,
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		// The pending switch: desired moves to A while applied stays behind on X.
		if _, err := h.SetModel(context.Background(), modelA); err != nil {
			t.Fatalf("SetModel(%q): %v", modelA, err)
		}
		if got := hh.desired.Load().Model; got != modelA {
			t.Fatalf("desired.Model = %q, want the pending %q", got, modelA)
		}
		snap := h.Snapshot()
		if snap.Pending == nil || snap.Pending.ID != modelA {
			t.Fatalf("Snapshot.Pending = %+v before the reload, want %q pending: the override case needs a real pending switch",
				snap.Pending, modelA)
		}
		if snap.Model.ID != modelX {
			t.Fatalf("Snapshot.Model.ID = %q before the reload, want the applied %q", snap.Model.ID, modelX)
		}
		return hh, srv
	}

	t.Run("a successful reload replaces the pending model", func(t *testing.T) {
		r := newFakeReloader()
		r.setChanged(true)
		// Disk says B. The reload carries no provider: the run keeps the one the
		// pending switch resolved, which is what makes this "the same request, a
		// different model".
		r.setOutcome(ReloadOutcome{
			Settings: run.ReloadSettings{Model: modelB},
			Summary:  []string{"model reloaded"},
		}, nil)
		hh, srv := newHost(t, r)
		log := newEventLog(hh)

		res, err := hh.Submit(context.Background(), SubmitRequest{Raw: "hello"})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		if res.State != SubmitAwaitingReload {
			t.Fatalf("Submit state = %v, want SubmitAwaitingReload (a changed config file)", res.State)
		}
		waitFor(t, "the run after the reload to end", func() bool {
			return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
		})
		for _, ev := range log.snapshot() {
			if d, ok := ev.(Done); ok && d.Err != nil {
				t.Fatalf("the run after the reload failed: %v", d.Err)
			}
		}

		// The reload won: the run asked the endpoint for B, not for the pending A.
		models := srv.requestModels()
		if len(models) == 0 {
			t.Fatal("no completion request reached the endpoint")
		}
		if models[len(models)-1] != modelB {
			t.Fatalf("the run asked for model %q, want the reloaded %q (pending was %q)",
				models[len(models)-1], modelB, modelA)
		}
		for _, m := range models {
			if m == modelA || m == modelX {
				t.Errorf("a request went out for %q, want only the reloaded %q: %v", m, modelB, models)
			}
		}
		// The published generations agree with what was used.
		snap := hh.Snapshot()
		if snap.Model.ID != modelB {
			t.Errorf("Snapshot.Model.ID = %q, want %q", snap.Model.ID, modelB)
		}
		if snap.Pending != nil {
			t.Errorf("Snapshot.Pending = %+v after the reload applied, want nil", snap.Pending)
		}
	})

	t.Run("a failed reload keeps the pending model", func(t *testing.T) {
		r := newFakeReloader()
		r.setChanged(true)
		r.setOutcome(ReloadOutcome{}, errors.New("config.toml: bad model"))
		hh, srv := newHost(t, r)
		log := newEventLog(hh)

		res, err := hh.Submit(context.Background(), SubmitRequest{Raw: "hello"})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		if res.State != SubmitAwaitingReload {
			t.Fatalf("Submit state = %v, want SubmitAwaitingReload", res.State)
		}
		waitFor(t, "the run after the failed reload to end", func() bool {
			return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
		})
		for _, ev := range log.snapshot() {
			if d, ok := ev.(Done); ok && d.Err != nil {
				t.Fatalf("the run after the failed reload failed: %v", d.Err)
			}
		}

		// Nothing was overridden: the run asked for the pending A.
		models := srv.requestModels()
		if len(models) == 0 {
			t.Fatal("no completion request reached the endpoint")
		}
		if models[len(models)-1] != modelA {
			t.Fatalf("the run asked for model %q, want the pending %q to survive a failed reload",
				models[len(models)-1], modelA)
		}
		for _, m := range models {
			if m == modelX {
				t.Errorf("a request went out for the superseded %q, want the pending %q: %v", modelX, modelA, models)
			}
		}
		if got := r.reloadCount(); got != 1 {
			t.Errorf("reload calls = %d, want 1", got)
		}
		if got := hh.Snapshot().Reload.LastErr; got == "" {
			t.Error("Reload.LastErr is empty after a failed reload")
		}
	})
}
