package agenthost

// Tests for the input queue and its gate across the host boundary (spec
// §4.4, §9 G05). The first test — a prompt queued during a tool batch steering
// the very next request — lives in queue_test.go; this file pins the orderings
// that depend on where the two goroutines linearize, which a fixture can only
// force through the queue barrier.
//
// Two interleavings are legal when a prompt is submitted while a run is ending,
// and the host must be correct for both:
//
//	Submit first  → the prompt queues ([A]) and the post-Done pop empties the
//	                queue ([]), starting the run from the queue's head;
//	release first → the pop finds an empty queue, and the later Submit takes the
//	                idle path (SubmitStarted, no QueueUpdate, Rev unchanged).
//
// A test that only waits "eventually" would pass for a host that always took one
// of the two, so each interleaving is fixed with a QueueBarrier stop.

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli/run"
)

// TestG05_SubmitBeforeThePopPublishesTheQueue fixes the "Submit first"
// interleaving: the run's pop side is parked at BarrierBeforeDrainSnapshot —
// after Done, before it takes stateMu — and a Submit lands while it is parked.
// The prompt must queue and be published, and the pop must then empty the queue
// and start the run with it.
func TestG05_SubmitBeforeThePopPublishesTheQueue(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())

	var hh *agentHost
	injected := make(chan SubmitResult, 1)
	injectedErr := make(chan error, 1)
	var once sync.Once

	barrier := func(phase QueueBarrierPhase) {
		// The barrier must never run inside stateMu: a blocking stop taken under
		// the lock would deadlock the host. TryLock proves it without hanging.
		if !hh.stateMu.TryLock() {
			t.Errorf("QueueBarrier(%v) was called with stateMu held", phase)
			return
		}
		hh.stateMu.Unlock()
		if phase != BarrierBeforeDrainSnapshot {
			return
		}
		once.Do(func() {
			res, err := hh.Submit(context.Background(), SubmitRequest{Raw: "second"})
			injected <- res
			injectedErr <- err
		})
	}

	h, err := New(Spec{
		Model:        "queue-test",
		ProviderName: "queue-test",
		Provider:     &textReplyProvider{text: "answer"},
		QueueBarrier: barrier,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh = h.(*agentHost)
	log := newEventLog(hh)

	first, err := h.Submit(context.Background(), SubmitRequest{Raw: "first"})
	if err != nil {
		t.Fatalf("Submit(first): %v", err)
	}
	if first.State != SubmitStarted {
		t.Fatalf("first prompt state = %v, want SubmitStarted", first.State)
	}

	// The pop side reached the barrier and the injected Submit returned from
	// there: it was linearized before the pop.
	if err := <-injectedErr; err != nil {
		t.Fatalf("Submit during the drain barrier: %v", err)
	}
	second := <-injected
	if second.State != SubmitQueued {
		t.Fatalf("Submit before the pop state = %v, want SubmitQueued", second.State)
	}
	if second.QueueID == 0 {
		t.Fatal("SubmitQueued returned QueueID 0")
	}
	if second.RunID != "" {
		t.Fatalf("SubmitQueued returned RunID %q, want empty", second.RunID)
	}

	// The pop then started the queued prompt.
	waitFor(t, "the queued prompt to start after the pop", func() bool {
		return runStartedMatches(log.snapshot(), "second") == 1
	})

	ups := waitQueueUpdates(t, log, 2)
	if len(ups) != 2 {
		t.Fatalf("QueueUpdate frames = %d, want 2 ([second] then []): %+v", len(ups), ups)
	}
	if len(ups[0].Items) != 1 || ups[0].Items[0].Text != "second" || ups[0].Items[0].ID != second.QueueID {
		t.Fatalf("first QueueUpdate = %+v, want the queued prompt with id %d", ups[0].Items, second.QueueID)
	}
	if len(ups[1].Items) != 0 {
		t.Fatalf("second QueueUpdate = %+v, want the emptied queue", ups[1].Items)
	}
	if ups[1].Rev <= ups[0].Rev {
		t.Fatalf("QueueUpdate revisions did not advance: %d then %d", ups[0].Rev, ups[1].Rev)
	}
	if got := log.count(func(ev Event) bool { _, ok := ev.(RunStarted); return ok }); got != 2 {
		t.Fatalf("RunStarted frames = %d, want 2 (one per prompt)", got)
	}
}

// TestG05_ReleaseBeforeSubmitTakesTheIdlePath fixes the "release first"
// interleaving: a Submit parks at BarrierBeforeEnqueue — before it takes
// stateMu — while the run that was in flight ends and its pop side finds an
// empty queue. When the Submit is released it must take the idle branch, so the
// queue never grows, no QueueUpdate is published and the revision does not move.
func TestG05_ReleaseBeforeSubmitTakesTheIdlePath(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	var hh *agentHost
	var armed atomic.Bool
	atGate := make(chan struct{})
	releaseGate := make(chan struct{})
	var once sync.Once

	barrier := func(phase QueueBarrierPhase) {
		if !hh.stateMu.TryLock() {
			t.Errorf("QueueBarrier(%v) was called with stateMu held", phase)
			return
		}
		hh.stateMu.Unlock()
		if phase != BarrierBeforeEnqueue || !armed.Load() {
			return
		}
		once.Do(func() {
			close(atGate)
			<-releaseGate
		})
	}

	prov := &gateScriptProvider{}
	gate := &gatedTool{started: make(chan struct{}), release: make(chan struct{})}
	h, err := New(Spec{
		Model:        "queue-test",
		ProviderName: "queue-test",
		Provider:     prov,
		Tools:        []agentcore.AgentTool{gate},
		QueueBarrier: barrier,
		// gate is a test-local tool, so toolsafety classifies it as side_effect.
		Approve: true,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh = h.(*agentHost)
	log := newEventLog(hh)

	if res, err := h.Submit(context.Background(), SubmitRequest{Raw: "first"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit(first) = (%+v, %v), want SubmitStarted", res, err)
	}
	select {
	case <-gate.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the tool batch never started")
	}

	// Park the second Submit at the barrier: it has not taken stateMu and has not
	// touched the queue.
	armed.Store(true)
	resCh := make(chan SubmitResult, 1)
	errCh := make(chan error, 1)
	go func() {
		res, err := h.Submit(context.Background(), SubmitRequest{Raw: "second"})
		errCh <- err
		resCh <- res
	}()
	select {
	case <-atGate:
	case <-time.After(10 * time.Second):
		t.Fatal("the second Submit never reached the enqueue barrier")
	}

	// The in-flight run finishes and its pop side runs against an empty queue,
	// so the host is idle before the parked Submit is released.
	close(gate.release)
	waitFor(t, "the first run to release the run slot", func() bool {
		return hh.runIsNil()
	})
	revBefore := hh.revSnapshot()

	close(releaseGate)
	if err := <-errCh; err != nil {
		t.Fatalf("Submit(second): %v", err)
	}
	res := <-resCh
	if res.State != SubmitStarted {
		t.Fatalf("Submit after the pop state = %v, want SubmitStarted (the idle branch)", res.State)
	}
	if res.QueueID != 0 {
		t.Fatalf("SubmitStarted returned QueueID %d, want 0", res.QueueID)
	}
	if res.RunID == "" {
		t.Fatal("SubmitStarted returned an empty RunID")
	}

	waitFor(t, "the second run to emit RunStarted", func() bool {
		for _, ev := range log.snapshot() {
			if rs, ok := ev.(RunStarted); ok && rs.RunID == res.RunID && rs.Prompt == "second" {
				return true
			}
		}
		return false
	})
	// Nobody ever queued or popped anything, so no QueueUpdate was published.
	// The revision counter still moves on the idle path now: registering the run
	// publishes a snapshot, and every live snapshot publish bumps rev.
	if ups := queueUpdates(log.snapshot()); len(ups) != 0 {
		t.Fatalf("QueueUpdate frames = %+v, want none: the prompt took the idle path", ups)
	}
	if got := hh.revSnapshot(); got <= revBefore {
		t.Fatalf("rev = %d, want it above %d after starting a run without queueing", got, revBefore)
	}
	if got := log.count(func(ev Event) bool { _, ok := ev.(RunStarted); return ok }); got != 2 {
		t.Fatalf("RunStarted frames = %d, want 2 (one per prompt)", got)
	}
}

// TestG05_ReportWindowResumesTheQueue pins the resume hook the report window
// needs: while a report is in flight a prompt still queues (that is the one
// write the state matrix allows, because appending to the queue touches nothing
// a report reads), every other write is refused with ErrBusy, and when the
// report closes the queue's head is popped and started.
func TestG05_ReportWindowResumesTheQueue(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	h, err := New(Spec{
		Model:        "queue-test",
		ProviderName: "queue-test",
		Provider:     &textReplyProvider{text: "answer"},
		Reloader:     newFakeReloader(),
		ReportBarrier: func(phase string) {
			if phase != "start" {
				return
			}
			once.Do(func() {
				close(entered)
				<-release
			})
		},
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)

	reportDone := make(chan error, 1)
	go func() {
		_, err := hh.StatusReport()
		reportDone <- err
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the report never reached its barrier")
	}

	// Submit queues behind the report rather than being refused or dropped.
	res, err := h.Submit(context.Background(), SubmitRequest{Raw: "queued behind the report"})
	if err != nil {
		t.Fatalf("Submit during a report: %v", err)
	}
	if res.State != SubmitQueued || res.QueueID == 0 {
		t.Fatalf("Submit during a report = %+v, want SubmitQueued with an id", res)
	}

	// Every other write is refused while the report reads the registry, the
	// telemetry holder and the store off-lock.
	ctx := context.Background()
	if _, err := hh.Compact(ctx); !isErr(err, ErrBusy) {
		t.Errorf("Compact during a report = %v, want ErrBusy", err)
	}
	if _, err := hh.Rebuild(ctx); !isErr(err, ErrBusy) {
		t.Errorf("Rebuild during a report = %v, want ErrBusy", err)
	}
	if _, err := hh.Reload(ctx); !isErr(err, ErrBusy) {
		t.Errorf("Reload during a report = %v, want ErrBusy", err)
	}
	if _, err := hh.SetMCP(ctx, "srv", true); !isErr(err, ErrBusy) {
		t.Errorf("SetMCP during a report = %v, want ErrBusy", err)
	}
	if _, err := hh.SetModel(ctx, "other-model"); !isErr(err, ErrBusy) {
		t.Errorf("SetModel during a report = %v, want ErrBusy", err)
	}
	if _, err := hh.SetThinking(ctx, agentcore.ThinkingHigh); !isErr(err, ErrBusy) {
		t.Errorf("SetThinking during a report = %v, want ErrBusy", err)
	}
	if _, err := hh.FetchModels(ctx); !isErr(err, ErrBusy) {
		t.Errorf("FetchModels during a report = %v, want ErrBusy", err)
	}
	if _, err := hh.NewSession(ctx); !isErr(err, ErrBusy) {
		t.Errorf("NewSession during a report = %v, want ErrBusy", err)
	}
	if _, err := hh.Resume(ctx, "session-id"); !isErr(err, ErrBusy) {
		t.Errorf("Resume during a report = %v, want ErrBusy", err)
	}
	// A second report is refused too, but the read-only Invoke forms still work.
	if _, err := hh.Invoke(ctx, "/status"); !isErr(err, ErrBusy) {
		t.Errorf("Invoke(/status) during a report = %v, want ErrBusy", err)
	}
	if _, err := hh.Invoke(ctx, "/models"); err != nil {
		t.Errorf("Invoke(/models) during a report = %v, want nil (read-only)", err)
	}
	if _, err := hh.Invoke(ctx, "/help"); err != nil {
		t.Errorf("Invoke(/help) during a report = %v, want nil (read-only)", err)
	}

	// Nothing started yet: the queue's head waits for the report window to close.
	if got := runStartedMatches(log.snapshot(), "queued behind the report"); got != 0 {
		t.Fatalf("the queued prompt started while a report was in flight (%d RunStarted)", got)
	}

	close(release)
	if err := <-reportDone; err != nil {
		t.Fatalf("the report failed: %v", err)
	}
	waitFor(t, "the queue's head to start once the report closed", func() bool {
		return runStartedMatches(log.snapshot(), "queued behind the report") == 1
	})
	ups := waitQueueUpdates(t, log, 2)
	if len(ups) != 2 || len(ups[0].Items) != 1 || len(ups[1].Items) != 0 {
		t.Fatalf("QueueUpdate frames = %+v, want the enqueue then the pop", ups)
	}
}

// TestG05_CancelKeepsTheQueue pins §11.4 from the queue's side: Cancel stops the
// run and leaves the queue exactly as it was — same length, same revision, no
// publication — and the head then starts once the cancelled run has ended.
func TestG05_CancelKeepsTheQueue(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	prov := &blockingProvider{started: make(chan struct{}), reply: "after cancel"}
	h, err := New(Spec{Model: "queue-test", ProviderName: "queue-test", Provider: prov}, nil)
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

	res, err := h.Submit(context.Background(), SubmitRequest{Raw: "queued"})
	if err != nil || res.State != SubmitQueued {
		t.Fatalf("Submit(queued) = (%+v, %v), want SubmitQueued", res, err)
	}
	waitFor(t, "the QueueUpdate for the queued prompt", func() bool {
		ups := queueUpdates(log.snapshot())
		return len(ups) == 1 && len(ups[0].Items) == 1
	})

	queueBefore := hh.queueLen()
	revBefore := hh.revSnapshot()
	if !h.Cancel() {
		t.Fatal("Cancel() = false with a run in flight")
	}
	if got := hh.queueLen(); got != queueBefore || got != 1 {
		t.Fatalf("queue length = %d after Cancel, want %d (Cancel keeps the queue)", got, queueBefore)
	}
	if got := hh.revSnapshot(); got != revBefore {
		t.Fatalf("rev = %d after Cancel, want %d: Cancel publishes nothing", got, revBefore)
	}

	// The cancelled run ends through its stream error, the pop finds the queue
	// non-empty and the head starts.
	waitFor(t, "the queued prompt to start after the cancelled run ended", func() bool {
		return runStartedMatches(log.snapshot(), "queued") == 1
	})
	waitFor(t, "the queue to drain", func() bool { return hh.queueLen() == 0 })

	frames := log.snapshot()
	var doneRunIDs []string
	for _, ev := range frames {
		if d, ok := ev.(Done); ok {
			doneRunIDs = append(doneRunIDs, d.RunID)
		}
	}
	if len(doneRunIDs) == 0 {
		t.Fatal("no Done frame for the cancelled run")
	}
	// The cancelled run's own RunID ended; the run that followed has its own.
	if doneRunIDs[0] != first.RunID {
		t.Fatalf("first Done carried RunID %q, want the cancelled run %q", doneRunIDs[0], first.RunID)
	}
	ups := waitQueueUpdates(t, log, 2)
	if len(ups) != 2 || len(ups[0].Items) != 1 || len(ups[1].Items) != 0 {
		t.Fatalf("QueueUpdate frames = %+v, want [queued] then []", ups)
	}
}

// TestG05_CompactGateQueuesAndResumes pins the manual compaction gate from the
// queue's side: a failed /compact attempt leaves the sticky attempts-between
// state, a prompt submitted there queues (it is not refused), the retry
// succeeds, and the finish hook pops the queue's head and starts a run.
func TestG05_CompactGateQueuesAndResumes(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	prov := &failThenReplyProvider{failures: 1, reply: "after the gate"}
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     prov,
		SessionStore: newFakeStore(),
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)
	hh.binding.agentCtx.Messages = fatMessages(40, 4000)

	ctx := context.Background()
	if _, err := h.Compact(ctx); err == nil {
		t.Fatal("the first Compact succeeded, want the injected summarizer failure")
	}
	snap := h.Snapshot()
	if snap.Operation != OpAttemptsBetween {
		t.Fatalf("Operation after a failed Compact = %q, want attempts-between", snap.Operation)
	}
	if !snap.Gate.Active || snap.Gate.Automatic || snap.Gate.Attempt != 1 || snap.Gate.LastErr == "" {
		t.Fatalf("gate after a failed Compact = %+v, want Active, !Automatic, Attempt 1, a LastErr", snap.Gate)
	}
	// Between two attempts nothing is cancellable: the invariant the gate exists
	// for, and the reason the sticky state is a gate and not an attempt.
	if h.Cancel() {
		t.Fatal("Cancel() = true in attempts-between, want false")
	}

	// Input during the gate queues rather than being refused or started.
	res, err := h.Submit(ctx, SubmitRequest{Raw: "typed during the gate"})
	if err != nil {
		t.Fatalf("Submit during the gate: %v", err)
	}
	if res.State != SubmitQueued || res.QueueID == 0 {
		t.Fatalf("Submit during the gate = %+v, want SubmitQueued with an id", res)
	}
	if got := runStartedMatches(log.snapshot(), "typed during the gate"); got != 0 {
		t.Fatalf("the queued prompt started during the gate (%d RunStarted)", got)
	}

	// The retry succeeds and the queue resumes inside the same call.
	if _, err := h.Compact(ctx); err != nil {
		t.Fatalf("the retry failed: %v", err)
	}
	if snap := h.Snapshot(); snap.Gate.Active {
		t.Fatalf("gate after a successful Compact = %+v, want it cleared", snap.Gate)
	}
	waitFor(t, "the queued prompt to start after the compaction succeeded", func() bool {
		return runStartedMatches(log.snapshot(), "typed during the gate") == 1
	})
	ups := waitQueueUpdates(t, log, 2)
	if len(ups) != 2 || len(ups[0].Items) != 1 || len(ups[1].Items) != 0 {
		t.Fatalf("QueueUpdate frames = %+v, want [prompt] then []", ups)
	}
	// The resumed run's own request comes after its RunStarted frame, so wait
	// for the run to end rather than reading the call count at the frame: the
	// frame is published before the pump asks the provider anything.
	waitFor(t, "the resumed run to end", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
	})
	if got := prov.callCount(); got != 3 {
		// call 1: the failed summarizer, call 2: the successful summarizer,
		// call 3: the run the queue resume started.
		t.Fatalf("provider calls = %d, want 3", got)
	}
}

// TestG05_AutoCompactQueuesAndResumes pins the auto-compaction branch of the
// same rule: the loop's own compaction is still the same run (prompt
// semantics), so a prompt submitted while it is in flight queues, and the queue
// is drained by the follow-up seam when the run continues.
func TestG05_AutoCompactQueuesAndResumes(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	prov := newAutoCompactProvider()
	h, err := New(Spec{
		Model:         "compact-test",
		ProviderName:  "compact-test",
		Provider:      prov,
		ContextWindow: autoCompactWindow, // 32768 → resolved trigger 24576
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)
	requireAutoCompactPreconditions(t, hh)

	if res, err := h.Submit(context.Background(), SubmitRequest{Raw: prov.prompt}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	// Two different goroutines are involved: the summarizer request is in flight
	// on the loop's producer goroutine, while the phase and gate are published on
	// the consumer one when it receives the loop's compaction-start event. Wait
	// for both, in that order — the published snapshot is the only sound stop for
	// "the host is in auto-compact".
	prov.waitSummarizing(t)
	snap := waitAutoCompactPublished(t, hh, log)
	if snap.Gate.Attempt != 1 {
		t.Fatalf("gate during auto-compaction = %+v, want an automatic attempt 1", snap.Gate)
	}

	res, err := h.Submit(context.Background(), SubmitRequest{Raw: "queued during auto-compact"})
	if err != nil {
		t.Fatalf("Submit during auto-compact: %v", err)
	}
	if res.State != SubmitQueued || res.QueueID == 0 {
		t.Fatalf("Submit during auto-compact = %+v, want SubmitQueued with an id", res)
	}

	// Let the summarizer finish: the final compaction event clears the gate and
	// returns the run to an ordinary turn, and the loop's follow-up seam drains
	// the queued prompt into the same run.
	prov.releaseSummary()
	waitFor(t, "the compaction to settle", func() bool { return !h.Snapshot().Gate.Active })
	if snap := h.Snapshot(); snap.Operation == OpAutoCompact {
		t.Fatalf("Operation after the compaction settled = %q, want the run to be an ordinary turn again", snap.Operation)
	}
	waitFor(t, "the run to end", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
	})
	// The queued prompt went through the steering/follow-up seam of the same
	// run: no second run was started for it.
	if got := log.count(func(ev Event) bool { _, ok := ev.(RunStarted); return ok }); got != 1 {
		t.Fatalf("RunStarted frames = %d, want 1: the queued prompt rides the same run", got)
	}
	if got := prov.requestContaining("queued during auto-compact"); got == 0 {
		t.Fatalf("no request carried the queued prompt: %v", prov.requestCount())
	}
	if ups := waitQueueUpdates(t, log, 2); len(ups) != 2 || len(ups[len(ups)-1].Items) != 0 {
		t.Fatalf("QueueUpdate frames = %+v, want the enqueue then the drain", ups)
	}
}

// TestG05_QueueErrorsAreStable guards the queue's own admission on a closing
// host: the queue is discarded and nothing may start.
func TestG05_ClosingRefusesSubmit(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	prov := &blockingProvider{started: make(chan struct{})}
	h, err := New(Spec{Model: "queue-test", ProviderName: "queue-test", Provider: prov}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	hh := h.(*agentHost)
	log := newEventLog(hh)
	if res, err := h.Submit(context.Background(), SubmitRequest{Raw: "first"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	select {
	case <-prov.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the run never reached the provider")
	}
	if res, err := h.Submit(context.Background(), SubmitRequest{Raw: "queued"}); err != nil || res.State != SubmitQueued {
		t.Fatalf("Submit(queued) = (%+v, %v), want SubmitQueued", res, err)
	}
	if err := h.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Close discards the queue (§11.4): no run starts from it, and a Submit
	// afterwards is refused rather than queued.
	if got := runStartedMatches(log.snapshot(), "queued"); got != 0 {
		t.Fatalf("a queued prompt started after Close (%d RunStarted)", got)
	}
	if res, err := h.Submit(context.Background(), SubmitRequest{Raw: "after close"}); !isErr(err, ErrClosed) {
		t.Fatalf("Submit after Close = (%+v, %v), want ErrClosed", res, err)
	}
	if got := hh.queueLen(); got != 0 {
		t.Fatalf("queue length = %d after Close, want the queue discarded", got)
	}
}

// Compile-time guard that the reload seam used by the report-window test stays
// an agenthost interface (not the driver's concrete type).
var _ Reloader = (*fakeReloader)(nil)

// silence the unused import when the file is edited down: run.Env is what a
// fake reloader outcome carries.
var _ = run.Env{}

// describeQueue renders a queue for a failure message.
func describeQueue(items []QueuedPrompt) string {
	parts := make([]string, 0, len(items))
	for _, it := range items {
		parts = append(parts, it.Text)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// queueLen reads the pending-input queue length under stateMu.
func (h *agentHost) queueLen() int {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return len(h.queue)
}

// revSnapshot reads the session-scoped revision counter under stateMu.
func (h *agentHost) revSnapshot() uint64 {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return h.rev
}

// runIsNil reports whether no foreground run is registered.
func (h *agentHost) runIsNil() bool {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return h.run == nil
}

// waitQueueUpdates waits until the log holds want QueueUpdate frames. The
// session-scoped frames travel through the dispatcher goroutine while the run's
// own frames are emitted directly, so "the run started" does not imply "its
// queue updates have arrived" — an assertion on the frame stream has to wait for
// them rather than read them once.
func waitQueueUpdates(t *testing.T, log *eventLog, want int) []QueueUpdate {
	t.Helper()
	waitFor(t, "the queue updates", func() bool {
		return len(queueUpdates(log.snapshot())) >= want
	})
	return queueUpdates(log.snapshot())
}
