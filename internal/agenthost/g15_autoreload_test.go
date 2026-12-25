package agenthost

// Tests for the automatic reload ahead of a run (spec §4.4 "maintAutoReload",
// §9 G15's P3 half). The P4 half — a reload overriding a pending SetModel — is
// deliberately absent: this stage only owns the trigger, the merge, the failure
// path and the resume.
//
// The invariant behind every case is that the operator's message is never lost
// to a configuration change: a successful reload applies the new assembly and
// starts the pending prompt, a failed one posts a notice, keeps the old
// configuration and *still* starts it — and neither loops.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestG15_P3_AutoReload covers the P3 half of G15: the success path, the
// failure path, the uncancellable maintenance state, and the merge of a second
// Submit into the pending reload's payload.
func TestG15_P3_AutoReload(t *testing.T) {
	t.Run("a successful reload applies and continues the pending prompt", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		r := newFakeReloader()
		r.setChanged(true)
		r.setOutcome(ReloadOutcome{Summary: []string{"model reloaded", "2 tools"}}, nil)
		h, err := New(Spec{
			Model:        "test-model",
			ProviderName: "test-provider",
			Provider:     &textReplyProvider{text: "answer"},
			Reloader:     r,
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		log := newEventLog(hh)
		bindingBefore := hh.currentBinding()

		res, err := h.Submit(context.Background(), SubmitRequest{Raw: "hello"})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		if res.State != SubmitAwaitingReload {
			t.Fatalf("Submit state = %v, want SubmitAwaitingReload", res.State)
		}
		if res.RunID != "" || res.QueueID != 0 {
			t.Fatalf("SubmitAwaitingReload returned (%q, %d), want both empty: the prompt lives in the reload's payload",
				res.RunID, res.QueueID)
		}

		waitFor(t, "the pending prompt and its reload notice", func() bool {
			return runStartedMatches(log.snapshot(), "hello") == 1 &&
				len(reloadNotices(log.snapshot())) == 1
		})
		// The reload happened exactly once and the assembly was replaced.
		if got := r.reloadCount(); got != 1 {
			t.Fatalf("reload calls = %d, want 1", got)
		}
		if hh.currentBinding() == bindingBefore {
			t.Fatal("the binding was not replaced by the reload")
		}
		if got := h.Snapshot().Reload.Summary; len(got) != 2 || got[0] != "model reloaded" {
			t.Fatalf("Reload.Summary = %v, want the reloader's summary", got)
		}
		noticesSeen := reloadNotices(log.snapshot())
		if len(noticesSeen) != 1 || !strings.Contains(noticesSeen[0], "model reloaded") {
			t.Fatalf("ReloadNotice frames = %v, want one carrying the summary", noticesSeen)
		}
		// Exactly one run: the pending prompt became that run. It also has to
		// come out clean, which is what proves the reloaded assembly is usable
		// (its provider, tool set and prompt all came from the new binding).
		if got := log.count(func(ev Event) bool { _, ok := ev.(RunStarted); return ok }); got != 1 {
			t.Fatalf("RunStarted frames = %d, want 1", got)
		}
		waitFor(t, "the run after the reload to end", func() bool {
			return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
		})
		for _, ev := range log.snapshot() {
			if d, ok := ev.(Done); ok && d.Err != nil {
				t.Fatalf("the run after the reload failed: %v", d.Err)
			}
		}
	})

	t.Run("a failed reload keeps the old configuration and still continues the prompt", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		r := newFakeReloader()
		r.setChanged(true)
		r.setOutcome(ReloadOutcome{}, errors.New("config.toml: bad model"))
		h, err := New(Spec{
			Model:        "test-model",
			ProviderName: "test-provider",
			Provider:     &textReplyProvider{text: "answer"},
			Reloader:     r,
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		log := newEventLog(hh)
		bindingBefore := hh.currentBinding()

		res, err := h.Submit(context.Background(), SubmitRequest{Raw: "hello"})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		if res.State != SubmitAwaitingReload {
			t.Fatalf("Submit state = %v, want SubmitAwaitingReload", res.State)
		}
		waitFor(t, "the pending prompt and its reload notice after the failed reload", func() bool {
			return runStartedMatches(log.snapshot(), "hello") == 1 &&
				len(reloadNotices(log.snapshot())) == 1
		})
		// The failure is reported, the assembly is untouched, and the failed
		// reload did not register another one: the file is still "changed" (the
		// driver records its stamps only on success) and re-checking it would
		// loop forever.
		noticesSeen := reloadNotices(log.snapshot())
		if len(noticesSeen) != 1 || !strings.Contains(noticesSeen[0], "config reload failed: config.toml: bad model") {
			t.Fatalf("ReloadNotice frames = %v, want one carrying the failure", noticesSeen)
		}
		if got := r.reloadCount(); got != 1 {
			t.Fatalf("reload calls = %d, want 1: a failed reload must not re-register itself", got)
		}
		if hh.currentBinding() != bindingBefore {
			t.Fatal("a failed reload replaced the assembly")
		}
		if got := h.Snapshot().Reload.LastErr; !strings.Contains(got, "bad model") {
			t.Fatalf("Reload.LastErr = %q, want the reloader's failure", got)
		}
		if got := log.count(func(ev Event) bool { _, ok := ev.(RunStarted); return ok }); got != 1 {
			t.Fatalf("RunStarted frames = %d, want 1", got)
		}
	})

	t.Run("Cancel cannot stop an auto-reload and leaves the pending prompt alone", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		r := newFakeReloader()
		r.setChanged(true)
		r.block()
		r.setOutcome(ReloadOutcome{Summary: []string{"reloaded"}}, nil)
		h, err := New(Spec{
			Model:        "test-model",
			ProviderName: "test-provider",
			Provider:     &textReplyProvider{text: "answer"},
			Reloader:     r,
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		log := newEventLog(hh)

		res, err := h.Submit(context.Background(), SubmitRequest{Raw: "first prompt"})
		if err != nil || res.State != SubmitAwaitingReload {
			t.Fatalf("Submit = (%+v, %v), want SubmitAwaitingReload", res, err)
		}
		select {
		case <-r.entered:
		case <-time.After(10 * time.Second):
			t.Fatal("the automatic reload never started")
		}
		if snap := h.Snapshot(); snap.Operation != OpAutoReload {
			t.Fatalf("Operation during the auto-reload = %q, want auto-reload", snap.Operation)
		}
		firstText := hh.pendingReloadText()
		firstID := hh.pendingReloadID()
		// A prompt parked in the reload payload must already carry a real queue id
		// (spec-acp-osc R3-05): the front-end correlates the prompt it submitted
		// with this id, and a 0 here would leave it uncorrelated for the whole
		// parked lifetime.
		if firstID == 0 {
			t.Fatal("the prompt parked in the auto-reload payload has queue id 0, want a real id")
		}

		// Cancel is a no-op for this kind of maintenance: the reload closes the
		// old MCP and memory resources before returning, so dropping it could not
		// undo it, and the pending prompt must neither start nor disappear.
		if h.Cancel() {
			t.Fatal("Cancel during an auto-reload = true, want false")
		}
		if got := hh.pendingReloadText(); got != firstText {
			t.Fatalf("pending prompt after Cancel = %q, want it untouched (%q)", got, firstText)
		}
		if got := hh.pendingReloadID(); got != firstID {
			t.Fatalf("pending prompt id after Cancel = %d, want %d", got, firstID)
		}
		if got := log.count(func(ev Event) bool { _, ok := ev.(RunStarted); return ok }); got != 0 {
			t.Fatalf("RunStarted frames during the auto-reload = %d, want 0", got)
		}

		// A second Submit merges into the same pending reload: the newer prompt
		// replaces the payload wholesale and keeps the first id, so the queue
		// does not grow and only one run follows.
		merged, err := h.Submit(context.Background(), SubmitRequest{Raw: "second prompt"})
		if err != nil {
			t.Fatalf("Submit during the auto-reload: %v", err)
		}
		if merged.State != SubmitAwaitingReload {
			t.Fatalf("second Submit state = %v, want SubmitAwaitingReload", merged.State)
		}
		if got := hh.queueLen(); got != 0 {
			t.Fatalf("queue length = %d after a merged Submit, want 0: the prompt replaces the payload, it does not queue", got)
		}
		if got := hh.pendingReloadText(); got != "second prompt" {
			t.Fatalf("pending prompt after the merge = %q, want the newer %q", got, "second prompt")
		}
		if got, want := hh.pendingReloadID(), firstID; got != want {
			t.Fatalf("pending prompt id after the merge = %d, want the first id %d", got, want)
		}
		if got := log.count(func(ev Event) bool { _, ok := ev.(QueueUpdate); return ok }); got != 0 {
			t.Fatalf("QueueUpdate frames during the auto-reload = %d, want 0", got)
		}

		r.unblock()
		waitFor(t, "the merged prompt to start", func() bool {
			return runStartedMatches(log.snapshot(), "second prompt") == 1
		})
		if got := runStartedMatches(log.snapshot(), "first prompt"); got != 0 {
			t.Fatalf("the replaced prompt started a run (%d RunStarted)", got)
		}
		if got := log.count(func(ev Event) bool { _, ok := ev.(RunStarted); return ok }); got != 1 {
			t.Fatalf("RunStarted frames = %d, want exactly 1", got)
		}
		if got := r.reloadCount(); got != 1 {
			t.Fatalf("reload calls = %d, want 1", got)
		}
	})
}

// currentBinding is the session binding the host is serving.
func (h *agentHost) currentBinding() *binding {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return h.binding
}

// pendingReloadText / pendingReloadID read the auto-reload's payload under
// stateMu. They are white-box on purpose: the payload is the one place a pending
// prompt lives during maintAutoReload, so its text and id are the cheapest way
// to prove a merge kept the identity and replaced the body.
func (h *agentHost) pendingReloadText() string {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	if h.maint == nil || h.maint.payload == nil {
		return ""
	}
	return h.maint.payload.Text
}

func (h *agentHost) pendingReloadID() uint64 {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	if h.maint == nil || h.maint.payload == nil {
		return 0
	}
	return h.maint.payload.ID
}
