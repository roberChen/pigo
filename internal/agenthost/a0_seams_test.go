package agenthost

// Tests for the A0 host seams (spec-acp-osc §4.1, §7 A0 item 3):
//
//   - SubmitRequest.NoQueue refuses instead of queueing/merging, and a refusal
//     never advances the queue id counter;
//   - queue ids are allocated lazily at the first place a prompt becomes
//     visible (the queue, or the auto-reload's payload) and are then stable
//     across a merge and a failed-reload requeue;
//   - WithdrawQueued removes a queued prompt (or a parked reload payload) and
//     reports unknown ids;
//   - SetModel reports an unresolvable model as ErrModelUnresolvable while the
//     /model command keeps its sentence, and SetThinking rejects values outside
//     the seven-level enum;
//   - NewContext bounds the assembly with the caller's context, including the
//     SessionStart hook dispatch, and a cancelled context fails the build;
//   - a rename through the store survives the host's own persistence, and a
//     resumed old session adopts the requested cwd.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/session"
)

// TestA0_NoQueueRefusesWhileRunning pins the core NoQueue rule: a prompt
// submitted while a run owns the session is refused with ErrBusy, nothing is
// queued or published, and the queue id counter does not move — while a normal
// Submit in the same state still queues.
func TestA0_NoQueueRefusesWhileRunning(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	prov := &blockingProvider{started: make(chan struct{})}
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     prov,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)

	first, err := h.Submit(context.Background(), SubmitRequest{Raw: "first"})
	if err != nil || first.State != SubmitStarted {
		t.Fatalf("Submit(first) = (%+v, %v), want SubmitStarted", first, err)
	}
	select {
	case <-prov.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the first run never reached the provider")
	}

	hh.stateMu.Lock()
	idBefore := hh.nextQueueID
	hh.stateMu.Unlock()

	res, err := h.Submit(context.Background(), SubmitRequest{Raw: "acp prompt", NoQueue: true})
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("Submit(NoQueue) while running = (%+v, %v), want ErrBusy", res, err)
	}
	if res.State != SubmitRefused || res.QueueID != 0 || res.RunID != "" {
		t.Fatalf("refused Submit returned %+v, want zero-valued SubmitRefused", res)
	}
	if got := hh.queueLen(); got != 0 {
		t.Fatalf("queue length = %d after a refused NoQueue submit, want 0", got)
	}
	hh.stateMu.Lock()
	idAfter := hh.nextQueueID
	hh.stateMu.Unlock()
	if idAfter != idBefore {
		t.Fatalf("nextQueueID moved from %d to %d on a refused NoQueue submit", idBefore, idAfter)
	}
	if got := log.count(func(ev Event) bool { _, ok := ev.(QueueUpdate); return ok }); got != 0 {
		t.Fatalf("QueueUpdate frames after a refused submit = %d, want 0", got)
	}

	// The same state with a normal Submit still queues (the flag is the only
	// difference), and its id comes from the untouched counter.
	queued, err := h.Submit(context.Background(), SubmitRequest{Raw: "normal prompt"})
	if err != nil || queued.State != SubmitQueued || queued.QueueID == 0 {
		t.Fatalf("Submit(normal) = (%+v, %v), want SubmitQueued with an id", queued, err)
	}
	if queued.QueueID != idBefore+1 {
		t.Fatalf("queued prompt id = %d, want %d (the refused submit must not have burned an id)", queued.QueueID, idBefore+1)
	}
}

// TestA0_NoQueueRefusesInsteadOfParkingInReload covers the auto-reload branch:
// with a changed configuration a normal Submit is parked in the reload payload,
// but a NoQueue Submit must be refused and leave the payload and the reload
// alone.
func TestA0_NoQueueRefusesInsteadOfParkingInReload(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	r := newFakeReloader()
	r.setChanged(true)
	r.setOutcome(ReloadOutcome{Summary: []string{"reloaded"}}, nil)
	r.block()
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

	res, err := h.Submit(context.Background(), SubmitRequest{Raw: "acp prompt", NoQueue: true})
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("Submit(NoQueue) with a changed config = (%+v, %v), want ErrBusy", res, err)
	}
	if res.State != SubmitRefused {
		t.Fatalf("state = %v, want SubmitRefused", res.State)
	}
	if got := hh.pendingReloadID(); got != 0 {
		t.Fatalf("pending reload payload id = %d after a refused submit, want 0 (payload untouched)", got)
	}
	if got := hh.pendingReloadText(); got != "" {
		t.Fatalf("pending reload payload text = %q, want empty", got)
	}
	if got := r.reloadCount(); got != 0 {
		t.Fatalf("reload count = %d, want 0 (no reload started for a refused prompt)", got)
	}
	if got := hh.queueLen(); got != 0 {
		t.Fatalf("queue length = %d, want 0", got)
	}
	if got := log.count(func(ev Event) bool { _, ok := ev.(QueueUpdate); return ok }); got != 0 {
		t.Fatalf("QueueUpdate frames = %d, want 0", got)
	}
	hh.stateMu.Lock()
	next := hh.nextQueueID
	hh.stateMu.Unlock()
	if next != 0 {
		t.Fatalf("nextQueueID = %d after a refused NoQueue submit, want 0", next)
	}
	r.unblock()
}

// TestA0_QueueIDAllocatedOnReloadParking is the R3-05 regression: the first
// prompt parked in an auto-reload's payload has a real queue id (previously the
// earliest missed allocation point), a merge keeps it, and a requeue keeps it
// too.
func TestA0_QueueIDAllocatedOnReloadParking(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	r := newFakeReloader()
	r.setChanged(true)
	r.setOutcome(ReloadOutcome{Summary: []string{"reloaded"}}, nil)
	r.block()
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

	res, err := h.Submit(context.Background(), SubmitRequest{Raw: "parked"})
	if err != nil || res.State != SubmitAwaitingReload {
		t.Fatalf("Submit = (%+v, %v), want SubmitAwaitingReload", res, err)
	}
	select {
	case <-r.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the automatic reload never started")
	}
	parkedID := hh.pendingReloadID()
	if parkedID == 0 {
		t.Fatal("a prompt parked in the reload payload has queue id 0; the id must be allocated when it is parked")
	}
	if res.QueueID != 0 {
		t.Fatalf("SubmitAwaitingReload reported QueueID %d, want 0 (the payload is not in the queue)", res.QueueID)
	}

	// Merging a newer prompt keeps the first id.
	if merged, err := h.Submit(context.Background(), SubmitRequest{Raw: "newer"}); err != nil || merged.State != SubmitAwaitingReload {
		t.Fatalf("second Submit = (%+v, %v), want SubmitAwaitingReload", merged, err)
	}
	if got := hh.pendingReloadID(); got != parkedID {
		t.Fatalf("pending reload id after merge = %d, want the first id %d", got, parkedID)
	}

	// The merge still holds one id: nextQueueID advanced exactly once.
	hh.stateMu.Lock()
	next := hh.nextQueueID
	hh.stateMu.Unlock()
	if next != parkedID {
		t.Fatalf("nextQueueID = %d, want %d (one allocation for the whole parked lifetime)", next, parkedID)
	}
	r.unblock()
	waitFor(t, "the merged prompt to start after the reload", func() bool {
		return runStartedMatches(log.snapshot(), "newer") == 1
	})
}

// TestA0_EnqueuePreservesAnExistingID pins the requeue half of the invariant on
// the store-free seam: a prompt that already has an id is appended with that id
// and never allocates a second one, which is what makes a failed reload's
// "put the payload back at the tail" keep the front-end's correlation.
func TestA0_EnqueuePreservesAnExistingID(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	h, err := New(Spec{Model: "test-model", ProviderName: "test-provider"}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)

	hh.stateMu.Lock()
	id := hh.enqueueLocked(QueuedPrompt{Text: "requeued", ID: 42})
	afterRequeue := hh.nextQueueID
	nextID := hh.enqueueLocked(QueuedPrompt{Text: "fresh"})
	hh.stateMu.Unlock()

	if id != 42 {
		t.Fatalf("enqueueLocked returned id %d, want the prompt's own 42", id)
	}
	if afterRequeue != 0 {
		t.Fatalf("nextQueueID = %d after requeuing an identified prompt, want 0", afterRequeue)
	}
	if nextID != 1 {
		t.Fatalf("enqueueLocked(fresh) returned id %d, want 1", nextID)
	}
	hh.stateMu.Lock()
	items := append([]QueuedPrompt(nil), hh.queue...)
	hh.stateMu.Unlock()
	if len(items) != 2 || items[0].ID != 42 || items[1].ID != 1 {
		t.Fatalf("queue = %+v, want ids [42 1] preserved in order", items)
	}
}

// TestA0_MergeReloadPayloadAllocatesMissingID covers the defensive half of the
// merge: a payload without an id (an abnormal/legacy state) gets one instead of
// silently keeping 0.
func TestA0_MergeReloadPayloadAllocatesMissingID(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	h, err := New(Spec{Model: "test-model", ProviderName: "test-provider"}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)

	hh.stateMu.Lock()
	hh.maint = &activeMaint{kind: maintAutoReload, payload: &QueuedPrompt{Text: "old"}}
	hh.mergeReloadPayloadLocked(QueuedPrompt{Text: "new"})
	got := hh.maint.payload
	hh.maint = nil
	hh.stateMu.Unlock()

	if got == nil || got.Text != "new" {
		t.Fatalf("merged payload = %+v, want the newer prompt", got)
	}
	if got.ID == 0 {
		t.Fatal("merged payload kept id 0, want a freshly allocated id")
	}
}

// TestA0_WithdrawQueued covers the optional withdrawal seam: a queued prompt can
// be removed by id, the queue update is republished, the parked reload payload
// can be withdrawn too, and an unknown id reports false.
func TestA0_WithdrawQueued(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	prov := &blockingProvider{started: make(chan struct{})}
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     prov,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)

	if _, err := h.Submit(context.Background(), SubmitRequest{Raw: "run"}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	select {
	case <-prov.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the run never reached the provider")
	}
	q1, err := h.Submit(context.Background(), SubmitRequest{Raw: "one"})
	if err != nil || q1.State != SubmitQueued {
		t.Fatalf("Submit(one) = (%+v, %v)", q1, err)
	}
	q2, err := h.Submit(context.Background(), SubmitRequest{Raw: "two"})
	if err != nil || q2.State != SubmitQueued {
		t.Fatalf("Submit(two) = (%+v, %v)", q2, err)
	}
	if got := hh.queueLen(); got != 2 {
		t.Fatalf("queue length = %d, want 2", got)
	}

	if !hh.WithdrawQueued(q1.QueueID) {
		t.Fatalf("WithdrawQueued(%d) = false, want true", q1.QueueID)
	}
	hh.stateMu.Lock()
	items := append([]QueuedPrompt(nil), hh.queue...)
	hh.stateMu.Unlock()
	if len(items) != 1 || items[0].ID != q2.QueueID || items[0].Text != "two" {
		t.Fatalf("queue after withdraw = %+v, want only the second prompt", items)
	}
	waitFor(t, "the queue update reflecting the withdrawal", func() bool {
		ups := queueUpdates(log.snapshot())
		if len(ups) == 0 {
			return false
		}
		last := ups[len(ups)-1]
		return len(last.Items) == 1 && last.Items[0].ID == q2.QueueID
	})
	if hh.WithdrawQueued(q1.QueueID) {
		t.Fatal("withdrawing the same id twice = true, want false")
	}
	if hh.WithdrawQueued(999999) {
		t.Fatal("withdrawing an unknown id = true, want false")
	}
	if hh.WithdrawQueued(0) {
		t.Fatal("withdrawing id 0 = true, want false")
	}
	if !hh.WithdrawQueued(q2.QueueID) {
		t.Fatalf("WithdrawQueued(%d) = false, want true", q2.QueueID)
	}
	if got := hh.queueLen(); got != 0 {
		t.Fatalf("queue length = %d after withdrawing both prompts, want 0", got)
	}
	waitFor(t, "the emptied queue update", func() bool {
		ups := queueUpdates(log.snapshot())
		if len(ups) == 0 {
			return false
		}
		return len(ups[len(ups)-1].Items) == 0
	})

	// The parked reload payload is withdrawable by the same id.
	t.Run("pending reload payload", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		r := newFakeReloader()
		r.setChanged(true)
		r.setOutcome(ReloadOutcome{Summary: []string{"reloaded"}}, nil)
		r.block()
		h2, err := New(Spec{
			Model:        "test-model",
			ProviderName: "test-provider",
			Provider:     &textReplyProvider{text: "answer"},
			Reloader:     r,
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h2.Close(context.Background()) })
		hh2 := h2.(*agentHost)
		log2 := newEventLog(hh2)
		if _, err := h2.Submit(context.Background(), SubmitRequest{Raw: "parked"}); err != nil {
			t.Fatalf("Submit: %v", err)
		}
		select {
		case <-r.entered:
		case <-time.After(10 * time.Second):
			t.Fatal("the reload never started")
		}
		id := hh2.pendingReloadID()
		if id == 0 {
			t.Fatal("parked payload has no id")
		}
		if !hh2.WithdrawQueued(id) {
			t.Fatalf("WithdrawQueued(%d) = false for the parked payload", id)
		}
		hh2.stateMu.Lock()
		payload := hh2.maint.payload
		hh2.stateMu.Unlock()
		if payload != nil {
			t.Fatalf("payload after withdraw = %+v, want nil", payload)
		}
		// The reload finishes: a withdrawn prompt must not start a run nobody is
		// waiting for, and the host settles back to idle.
		r.unblock()
		waitFor(t, "the auto-reload to settle after the withdrawal", func() bool {
			return h2.Snapshot().Operation == OpIdle
		})
		if got := log2.count(func(ev Event) bool { _, ok := ev.(RunStarted); return ok }); got != 0 {
			t.Fatalf("RunStarted frames = %d after withdrawing the parked prompt, want 0", got)
		}
	})
}

// TestA0_SetModelUnresolvable pins the SetModel error contract: an id that
// cannot be resolved to a provider (and an empty or blank id) is an error
// wrapping ErrModelUnresolvable, the desired generation is untouched, a
// resolvable id still switches, and the /model command keeps printing its
// sentence for the same failure.
func TestA0_SetModelUnresolvable(t *testing.T) {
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

	// An empty (or blank) id is not a switch: reporting is not switching.
	for _, id := range []string{"", "   "} {
		before := hh.desired.Load()
		res, err := h.SetModel(context.Background(), id)
		if !errors.Is(err, ErrModelUnresolvable) {
			t.Fatalf("SetModel(%q) = %v, want ErrModelUnresolvable", id, err)
		}
		if hh.desired.Load() != before {
			t.Fatalf("SetModel(%q) changed the desired generation", id)
		}
		if res.Text == "" || !strings.Contains(res.Text, "model:") {
			t.Fatalf("SetModel(%q) failure text = %q, want the informational sentence", id, res.Text)
		}
		if res.Snapshot.Model.ID != "test-model" {
			t.Fatalf("SetModel(%q) snapshot model = %q, want the unchanged test-model", id, res.Snapshot.Model.ID)
		}
	}

	// A real id resolves through the heuristic chain and switches.
	res, err := h.SetModel(context.Background(), "gpt-4o-mini")
	if err != nil {
		t.Fatalf("SetModel(gpt-4o-mini): %v", err)
	}
	if !strings.Contains(res.Text, "model switched to gpt-4o-mini") {
		t.Fatalf("SetModel(gpt-4o-mini) text = %q, want the switch sentence", res.Text)
	}
	if got := hh.desired.Load().Model; got != "gpt-4o-mini" {
		t.Fatalf("desired.Model = %q, want gpt-4o-mini", got)
	}

	// The command surface keeps its sentences: a failing switch prints "cannot
	// switch", a bare /model reports the current model.
	out, err := h.Invoke(context.Background(), "/model gpt-4o-mini")
	if err != nil {
		t.Fatalf("Invoke(/model gpt-4o-mini): %v", err)
	}
	if !strings.Contains(out.Text, "model switched to gpt-4o-mini") {
		t.Fatalf("/model gpt-4o-mini text = %q, want the switch sentence", out.Text)
	}
	out, err = h.Invoke(context.Background(), "/model")
	if err != nil {
		t.Fatalf("Invoke(/model): %v", err)
	}
	if !strings.HasPrefix(out.Text, "model: gpt-4o-mini") {
		t.Fatalf("/model report = %q, want the current-model report", out.Text)
	}

	// The unresolvable-id path is the endpoint-pinned one: with --base-url the
	// session keeps its provider, and a provider name the registry does not know
	// cannot serve any id.
	t.Run("pinned provider that cannot serve the id", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		h2, err := New(Spec{
			Model:        "test-model",
			ProviderName: "test-provider",
			BaseURL:      "http://127.0.0.1:9/v1",
			Provider:     &textReplyProvider{text: "answer"},
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h2.Close(context.Background()) })
		hh2 := h2.(*agentHost)
		before := hh2.desired.Load()
		res, err := h2.SetModel(context.Background(), "gpt-4o-mini")
		if !errors.Is(err, ErrModelUnresolvable) {
			t.Fatalf("SetModel on a pinned unknown provider = (%+v, %v), want ErrModelUnresolvable", res, err)
		}
		if hh2.desired.Load() != before {
			t.Fatal("the failed switch changed the desired generation")
		}
		if res.Text == "" || !strings.Contains(res.Text, "cannot switch") {
			t.Fatalf("failure text = %q, want the cannot-switch sentence", res.Text)
		}
		// The command prints the same sentence and returns no error.
		out, err := h2.Invoke(context.Background(), "/model gpt-4o-mini")
		if err != nil {
			t.Fatalf("Invoke(/model gpt-4o-mini): %v", err)
		}
		if !strings.Contains(out.Text, "cannot switch") {
			t.Fatalf("/model gpt-4o-mini text = %q, want the cannot-switch sentence", out.Text)
		}
	})
}

// TestA0_SetThinkingValidation pins the enum check: the seven levels are
// accepted, everything else (including the empty value) is ErrInvalidThinking
// and leaves the desired generation alone.
func TestA0_SetThinkingValidation(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	h, err := New(Spec{
		Model:         "test-model",
		ProviderName:  "test-provider",
		ThinkingLevel: agentcore.ThinkingOff,
		Provider:      &textReplyProvider{text: "answer"},
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)

	for _, bad := range []agentcore.ThinkingLevel{"", "none", "MAX", "ultra", "medium "} {
		before := hh.desired.Load()
		res, err := h.SetThinking(context.Background(), bad)
		if !errors.Is(err, ErrInvalidThinking) {
			t.Fatalf("SetThinking(%q) = %v, want ErrInvalidThinking", bad, err)
		}
		if res.Snapshot.Model.ID != "" && res.Text != "" {
			t.Fatalf("SetThinking(%q) returned a success payload: %+v", bad, res)
		}
		if hh.desired.Load() != before {
			t.Fatalf("SetThinking(%q) changed the desired generation", bad)
		}
	}
	for _, ok := range []agentcore.ThinkingLevel{
		agentcore.ThinkingOff, agentcore.ThinkingMinimal, agentcore.ThinkingLow,
		agentcore.ThinkingMedium, agentcore.ThinkingHigh, agentcore.ThinkingXHigh,
		agentcore.ThinkingMax,
	} {
		res, err := h.SetThinking(context.Background(), ok)
		if err != nil {
			t.Fatalf("SetThinking(%q): %v", ok, err)
		}
		if !strings.Contains(res.Text, string(ok)) {
			t.Fatalf("SetThinking(%q) text = %q", ok, res.Text)
		}
		if got := hh.desired.Load().Thinking; got != ok {
			t.Fatalf("desired.Thinking = %q, want %q", got, ok)
		}
	}
}

// TestA0_NewContextCancelled pins that a context cancelled before assembly
// finishes fails the build instead of returning a host nobody is waiting for.
func TestA0_NewContextCancelled(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h, err := NewContext(ctx, Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     &textReplyProvider{text: "answer"},
	}, nil)
	if err == nil {
		_ = h.Close(context.Background())
		t.Fatal("NewContext with a cancelled context returned a host, want an error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("NewContext error = %v, want context.Canceled", err)
	}
}

// TestA0_NewContextReachesSessionStartHook proves the context is actually used,
// not just checked: a SessionStart hook that sleeps is cut short when the
// assembly's context is cancelled, so NewContext returns promptly with
// ctx.Err() instead of waiting the hook out.
func TestA0_NewContextReachesSessionStartHook(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	cfg := `{"hooks":{"SessionStart":[{"matcher":"*","hooks":[{"type":"command","command":"sleep 20"}]}]}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfg), 0o600); err != nil {
		t.Fatalf("write hook config: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		// Let the assembly reach the hook dispatch, then cancel.
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	h, err := NewContext(ctx, Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     &textReplyProvider{text: "answer"},
	}, nil)
	elapsed := time.Since(start)
	if err == nil {
		_ = h.Close(context.Background())
		t.Fatal("NewContext succeeded although the SessionStart hook was cancelled")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("NewContext error = %v, want context.Canceled", err)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("NewContext took %s; the hook was not cancelled with the context", elapsed)
	}
}

// TestA0_PersistedTitleSurvivesHostPersist is the host-level rendezvous of
// session/set_title with a run's persistence: a rename written while the host
// holds a stale header copy (no title) must survive the next persist.
func TestA0_PersistedTitleSurvivesHostPersist(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	id := session.NewID(time.Now())
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     &textReplyProvider{text: "answer"},
		SessionID:    id,
		SessionStore: store,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)

	if _, err := h.Submit(context.Background(), SubmitRequest{Raw: "first"}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitFor(t, "the first run to end and persist", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1 && store.Exists(id)
	})
	if err := store.SetTitle(id, "Renamed mid-session"); err != nil {
		t.Fatalf("SetTitle: %v", err)
	}

	// The host still holds the pre-rename header (no title). Its next persist must
	// not roll the rename back.
	if _, err := h.Submit(context.Background(), SubmitRequest{Raw: "second"}); err != nil {
		t.Fatalf("Submit(second): %v", err)
	}
	waitFor(t, "the second run to end and persist", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 2
	})
	header, _, err := store.Load(id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if header.Title != "Renamed mid-session" {
		t.Fatalf("Title after the host persisted = %q, want the rename preserved", header.Title)
	}
}

// TestA0_ResumeAdoptsEmptyCwd pins the old-session rule at the host level: a
// session file with no recorded cwd resumes in the requested directory, adopts
// it, and writes it back on the next persist so the session stays attributable.
func TestA0_ResumeAdoptsEmptyCwd(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	id := "20260101-000000-000000-oldcwd01"
	// A v3 file with entries but no cwd recorded.
	old := `{"version":3,"id":"` + id + `","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}` + "\n" +
		`{"id":"e1","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":[{"type":"text","text":"old prompt"}]}}` + "\n"
	if err := os.WriteFile(filepath.Join(store.Dir(), session.FileName(id)), []byte(old), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	cwd := t.TempDir()

	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     &textReplyProvider{text: "answer"},
		ResumeID:     id,
		Cwd:          cwd,
		SessionStore: store,
	}, nil)
	if err != nil {
		t.Fatalf("New(resume): %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)
	if got := string(hh.currentBinding().header.Cwd); got != cwd {
		t.Fatalf("binding header Cwd = %q, want the adopted %q", got, cwd)
	}

	// The adopted cwd reaches the file on the next persist.
	if _, err := h.Submit(context.Background(), SubmitRequest{Raw: "next"}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitFor(t, "the run to end and persist", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
	})
	header, _, err := store.Load(id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if header.Cwd != cwd {
		t.Fatalf("persisted Cwd = %q, want the adopted %q", header.Cwd, cwd)
	}

	// A recorded cwd is never overwritten by a different resume directory.
	other := t.TempDir()
	h2, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     &textReplyProvider{text: "answer"},
		ResumeID:     id,
		Cwd:          other,
		SessionStore: store,
	}, nil)
	if err != nil {
		t.Fatalf("New(resume with a different cwd): %v", err)
	}
	t.Cleanup(func() { _ = h2.Close(context.Background()) })
	if got := string(h2.(*agentHost).currentBinding().header.Cwd); got != cwd {
		t.Fatalf("resumed Cwd = %q, want the persisted %q", got, cwd)
	}
}
