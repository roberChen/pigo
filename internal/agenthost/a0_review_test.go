package agenthost

// Independent A0 review tests for the agenthost seams (spec-acp-osc §4.1,
// §7 A0 item 3). a0_seams_test.go covers the running-run and auto-reload
// refusals; the gaps closed here are:
//
//   - NoQueue is refused by *every* busy path, not just a foreground run and a
//     changed config: a report in flight, a manual compaction attempt, an
//     explicit /reload, a shell command, and the compaction gate. Each refusal
//     must leave the queue, the queue id counter, the published QueueUpdate
//     stream and (where present) a parked payload untouched;
//   - a NoQueue submit that does start a run allocates no queue id;
//   - the failed-reload requeue keeps the prompt's original id (no new one is
//     allocated) and the prompt later starts from the queue;
//   - WithdrawQueued stays an optional seam: Host still has exactly the 36
//     methods the spec freezes, without WithdrawQueued, while *agentHost carries
//     it.

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

// TestReviewNoQueueRefusesOnEveryBusyPath drives Submit(NoQueue) against each
// state that owns the session. Every case asserts the same contract: ErrBusy, a
// zero-valued SubmitRefused, no queue growth, no queue id allocated, no
// QueueUpdate frame, and no run started.
func TestReviewNoQueueRefusesOnEveryBusyPath(t *testing.T) {
	cases := []struct {
		name string
		// occupy puts the host into a busy state and returns a release func that
		// clears it (run even when the test fails, so Close cannot block on a
		// fixture channel nobody closes).
		occupy func(hh *agentHost) func()
		// check runs extra assertions for the state, with stateMu released.
		check func(t *testing.T, hh *agentHost)
	}{
		{
			name: "report in flight",
			occupy: func(hh *agentHost) func() {
				hh.stateMu.Lock()
				hh.reporting = 1
				hh.stateMu.Unlock()
				return func() {
					hh.stateMu.Lock()
					hh.reporting = 0
					hh.stateMu.Unlock()
				}
			},
		},
		{
			name: "manual compaction attempt",
			occupy: func(hh *agentHost) func() {
				hh.stateMu.Lock()
				hh.maint = &activeMaint{kind: maintCompactAttempt, done: make(chan struct{})}
				hh.stateMu.Unlock()
				return func() {
					hh.stateMu.Lock()
					hh.maint = nil
					hh.stateMu.Unlock()
				}
			},
		},
		{
			name: "explicit reload",
			occupy: func(hh *agentHost) func() {
				hh.stateMu.Lock()
				hh.maint = &activeMaint{kind: maintReload, done: make(chan struct{})}
				hh.stateMu.Unlock()
				return func() {
					hh.stateMu.Lock()
					hh.maint = nil
					hh.stateMu.Unlock()
				}
			},
		},
		{
			name: "auto-reload with a parked payload",
			occupy: func(hh *agentHost) func() {
				hh.stateMu.Lock()
				hh.maint = &activeMaint{
					kind:    maintAutoReload,
					done:    make(chan struct{}),
					payload: &QueuedPrompt{ID: 7, Text: "parked", Display: "parked"},
				}
				hh.stateMu.Unlock()
				return func() {
					hh.stateMu.Lock()
					hh.maint = nil
					hh.stateMu.Unlock()
				}
			},
			check: func(t *testing.T, hh *agentHost) {
				// A refused submit must not merge into the payload either.
				if got := hh.pendingReloadID(); got != 7 {
					t.Fatalf("parked payload id = %d after the refusal, want 7 unchanged", got)
				}
				if got := hh.pendingReloadText(); got != "parked" {
					t.Fatalf("parked payload text = %q after the refusal, want %q unchanged", got, "parked")
				}
			},
		},
		{
			name: "shell command",
			occupy: func(hh *agentHost) func() {
				hh.stateMu.Lock()
				hh.shell = &activeShell{done: make(chan struct{})}
				hh.stateMu.Unlock()
				return func() {
					hh.stateMu.Lock()
					hh.shell = nil
					hh.stateMu.Unlock()
				}
			},
		},
		{
			name: "compaction gate active",
			occupy: func(hh *agentHost) func() {
				hh.stateMu.Lock()
				hh.gate = GateSnapshot{Active: true, Attempt: 1, LastErr: "summarizer down"}
				hh.stateMu.Unlock()
				return func() {
					hh.stateMu.Lock()
					hh.gate = GateSnapshot{}
					hh.stateMu.Unlock()
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PIGO_HOME", t.TempDir())
			h, err := New(Spec{
				Model:        "test-model",
				ProviderName: "test-provider",
				Provider:     &textReplyProvider{text: "answer"},
			}, nil)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			t.Cleanup(func() { _ = h.Close(context.Background()) })
			hh := h.(*agentHost)
			log := newEventLog(hh)

			release := tc.occupy(hh)
			defer release()

			res, err := h.Submit(context.Background(), SubmitRequest{Raw: "acp prompt", NoQueue: true})
			if !errors.Is(err, ErrBusy) {
				t.Fatalf("Submit(NoQueue) while %s = (%+v, %v), want ErrBusy", tc.name, res, err)
			}
			if res.State != SubmitRefused || res.QueueID != 0 || res.RunID != "" {
				t.Fatalf("refused Submit(NoQueue) = %+v, want zero-valued SubmitRefused", res)
			}
			if got := hh.queueLen(); got != 0 {
				t.Fatalf("queue length = %d after the refusal, want 0", got)
			}
			hh.stateMu.Lock()
			next := hh.nextQueueID
			hh.stateMu.Unlock()
			if next != 0 {
				t.Fatalf("nextQueueID = %d after the refusal, want 0", next)
			}
			if got := log.count(func(ev Event) bool { _, ok := ev.(QueueUpdate); return ok }); got != 0 {
				t.Fatalf("QueueUpdate frames = %d after the refusal, want 0", got)
			}
			if tc.check != nil {
				tc.check(t, hh)
			}
			// Give a wrongly-started run a chance to announce itself before the
			// event log is inspected.
			time.Sleep(50 * time.Millisecond)
			if got := log.count(func(ev Event) bool { _, ok := ev.(RunStarted); return ok }); got != 0 {
				t.Fatalf("RunStarted frames = %d after a refused NoQueue submit, want 0", got)
			}
		})
	}
}

// TestReviewNoQueueSuccessfulStartAllocatesNoQueueID pins the other half of the
// lazy-allocation rule: a NoQueue submit that starts immediately is never "in the
// queue", so it consumes no id, and a normal idle submit behaves the same way.
func TestReviewNoQueueSuccessfulStartAllocatesNoQueueID(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     &textReplyProvider{text: "answer"},
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)

	res, err := h.Submit(context.Background(), SubmitRequest{Raw: "immediate", NoQueue: true})
	if err != nil {
		t.Fatalf("Submit(NoQueue, idle): %v", err)
	}
	if res.State != SubmitStarted || res.RunID == "" {
		t.Fatalf("Submit(NoQueue, idle) = %+v, want SubmitStarted with a RunID", res)
	}
	if res.QueueID != 0 {
		t.Fatalf("SubmitStarted reported QueueID %d, want 0", res.QueueID)
	}
	waitFor(t, "the immediate run to finish", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
	})
	hh.stateMu.Lock()
	next := hh.nextQueueID
	hh.stateMu.Unlock()
	if next != 0 {
		t.Fatalf("nextQueueID = %d after a started run, want 0 (a started run is never queued)", next)
	}
	if got := log.count(func(ev Event) bool { _, ok := ev.(QueueUpdate); return ok }); got != 0 {
		t.Fatalf("QueueUpdate frames = %d after a started run, want 0", got)
	}
	hh.stateMu.Lock()
	empty := len(hh.queue) == 0 && (hh.maint == nil || hh.maint.payload == nil)
	hh.stateMu.Unlock()
	if !empty {
		t.Fatal("queue or parked payload is non-empty after an immediate run")
	}
}

// TestReviewFailedReloadRequeueKeepsQueueID forces the requeue branch of the
// auto-reload: the reload succeeds, but another operation took the wait slot
// while it ran, so the parked prompt goes back to the tail of the queue. The
// prompt must keep its original id (no second allocation), and once the slot is
// free it must start from the queue.
func TestReviewFailedReloadRequeueKeepsQueueID(t *testing.T) {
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

	res, err := h.Submit(context.Background(), SubmitRequest{Raw: "parked prompt"})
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
		t.Fatal("the parked payload has no queue id")
	}

	// Another operation (a /sh) takes the wait slot while the reload is running.
	hh.stateMu.Lock()
	hh.shell = &activeShell{done: make(chan struct{})}
	hh.stateMu.Unlock()
	resetShell := func() {
		hh.stateMu.Lock()
		hh.shell = nil
		hh.stateMu.Unlock()
	}
	defer resetShell()

	r.unblock()
	waitFor(t, "the parked prompt to be requeued", func() bool {
		return hh.queueLen() == 1
	})
	hh.stateMu.Lock()
	items := append([]QueuedPrompt(nil), hh.queue...)
	nextAfter := hh.nextQueueID
	payloadGone := hh.maint == nil || hh.maint.payload == nil
	hh.stateMu.Unlock()
	if len(items) != 1 {
		t.Fatalf("queue = %+v, want exactly one requeued prompt", items)
	}
	if items[0].ID != parkedID {
		t.Fatalf("requeued prompt id = %d, want the original %d (a requeue must not allocate a new id)", items[0].ID, parkedID)
	}
	if items[0].Text != "parked prompt" {
		t.Fatalf("requeued prompt text = %q, want %q", items[0].Text, "parked prompt")
	}
	if nextAfter != parkedID {
		t.Fatalf("nextQueueID = %d after the requeue, want %d (exactly one allocation overall)", nextAfter, parkedID)
	}
	if !payloadGone {
		t.Fatal("the reload payload survived the requeue")
	}
	// Nothing started while the shell held the slot.
	if got := log.count(func(ev Event) bool { _, ok := ev.(RunStarted); return ok }); got != 0 {
		t.Fatalf("RunStarted frames = %d while the shell holds the slot, want 0", got)
	}

	// Release the slot: the requeued prompt now starts with its text intact.
	resetShell()
	hh.stateMu.Lock()
	hh.maybeResumeLocked(false)
	hh.stateMu.Unlock()
	waitFor(t, "the requeued prompt to start", func() bool {
		return runStartedMatches(log.snapshot(), "parked prompt") == 1
	})
}

// TestReviewWithdrawQueuedStaysOptional pins the interface boundary the spec
// freezes: Host keeps exactly its 36 methods and does not grow WithdrawQueued;
// the capability lives on *agentHost (and so is reachable through an optional
// interface assertion, which is how a front-end asks for it).
func TestReviewWithdrawQueuedStaysOptional(t *testing.T) {
	hostType := reflect.TypeOf((*Host)(nil)).Elem()
	if got := hostType.NumMethod(); got != 36 {
		names := make([]string, 0, got)
		for i := 0; i < got; i++ {
			names = append(names, hostType.Method(i).Name)
		}
		t.Fatalf("Host has %d methods, want 36 (spec-host-standard-interface freezes the count; methods: %v)", got, names)
	}
	if _, ok := hostType.MethodByName("WithdrawQueued"); ok {
		t.Fatal("Host grew WithdrawQueued; it must stay an optional seam so existing Host implementations and mocks keep compiling")
	}

	withdrawer := reflect.TypeOf((*interface{ WithdrawQueued(uint64) bool })(nil)).Elem()
	implType := reflect.TypeOf(&agentHost{})
	m, ok := implType.MethodByName("WithdrawQueued")
	if !ok {
		t.Fatal("*agentHost no longer implements WithdrawQueued")
	}
	// The method value on the concrete type carries the receiver as In(0).
	if m.Type.NumIn() != 2 || m.Type.In(1).Kind() != reflect.Uint64 || m.Type.NumOut() != 1 || m.Type.Out(0).Kind() != reflect.Bool {
		t.Fatalf("WithdrawQueued signature = %v, want func(*agentHost, uint64) bool", m.Type)
	}
	if withdrawer.NumMethod() != 1 || withdrawer.Method(0).Type.NumIn() != 1 || withdrawer.Method(0).Type.In(0).Kind() != reflect.Uint64 {
		t.Fatalf("test's optional interface is mis-declared: %v", withdrawer.Method(0).Type)
	}

	// The dynamic assertion a front-end uses succeeds on a real host.
	t.Setenv("PIGO_HOME", t.TempDir())
	h, err := New(Spec{Model: "test-model", ProviderName: "test-provider"}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	w, ok := h.(interface{ WithdrawQueued(uint64) bool })
	if !ok {
		t.Fatal("a Host returned by New does not satisfy WithdrawQueued(uint64) bool")
	}
	if w.WithdrawQueued(12345) {
		t.Fatal("WithdrawQueued(unknown) = true, want false")
	}
}
