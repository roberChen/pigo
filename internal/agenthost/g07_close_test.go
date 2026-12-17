package agenthost

// Tests for the close protocol (spec §4.6, §9 G07): the seven-step finalizer,
// its two bounded waits, the report window it has to wait out, the auto-compact
// phase it interrupts, the frozen hint and the frozen snapshot.
//
// The groups are separate tests because each one fixes a different invariant; a
// single mega-test would stop at the first failure and hide the rest.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/session"
	"github.com/roberChen/pigo/internal/sessionshell"
)

// TestG07_ChannelDrainAndBlockedSender covers group ①: a full event channel, a
// sender that has joined the send group but is parked before its select, and
// senders parked inside their select. Close must wait for all of them (it may
// not close the channel under a sender), the drop channel is what lets the
// parked ones leave, and close(events) must not panic.
func TestG07_ChannelDrainAndBlockedSender(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	var hh *agentHost
	var armed atomic.Bool
	atBarrier := make(chan struct{})
	releaseBarrier := make(chan struct{})
	var once sync.Once
	barrier := func() {
		if !armed.Load() {
			return
		}
		once.Do(func() {
			close(atBarrier)
			<-releaseBarrier
		})
	}
	h, err := New(Spec{Model: "test-model", ProviderName: "test-provider", EmitBarrier: barrier}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	hh = h.(*agentHost)

	// Nobody is reading: fill the buffer so the next sender blocks in its select.
	for i := 0; i < eventChanCap; i++ {
		hh.emit(Notice{Text: "fill"})
	}
	if got := len(hh.events); got != eventChanCap {
		t.Fatalf("buffered frames = %d, want the channel full at %d", got, eventChanCap)
	}

	// One sender parked between sendWG.Add and its select.
	armed.Store(true)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		hh.emit(TextDelta{RunID: "r", Delta: "parked before its select"})
	}()
	select {
	case <-atBarrier:
	case <-time.After(10 * time.Second):
		t.Fatal("no sender reached the emit barrier")
	}

	// More producers: they join the send group and block inside their select on
	// the full channel.
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hh.emit(TextDelta{RunID: "r", Delta: "blocked in select"})
		}()
	}
	// Let them reach their select. They are blocked either way (the buffer is
	// full and drop is not closed yet), so this only makes the interleaving the
	// one the group is about.
	time.Sleep(20 * time.Millisecond)

	closeDone := make(chan error, 1)
	go func() { closeDone <- h.Close(context.Background()) }()

	// The finalizer cannot reach close(events) while the parked sender is still
	// in the send group.
	select {
	case err := <-closeDone:
		t.Fatalf("Close returned (%v) while a sender was parked before its select", err)
	case <-time.After(50 * time.Millisecond):
	}
	// The channel is still open: the senders blocked in their select left through
	// drop, but the group has not converged.
	select {
	case _, ok := <-hh.events:
		if !ok {
			t.Fatal("events was closed while a sender was still in the send group")
		}
	default:
	}

	close(releaseBarrier)
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not finish after the parked sender was released")
	}
	wg.Wait()

	// The stream is over. Draining what is left yields the zero value with
	// ok=false: a frame the parked sender managed to slip in before close(events)
	// is still readable (closing a channel does not truncate it), but nothing new
	// ever arrives and the channel is closed.
	drainUntilClosed(t, hh.events)
}

// drainUntilClosed reads a closed host channel to its end: residual buffered
// frames are consumed, and the closed state (ok=false) must be reached within
// the generous deadline.
func drainUntilClosed(t *testing.T, ch <-chan Event) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		case <-deadline:
			t.Fatal("the events channel was never closed")
		}
	}
}

// TestG07_ConcurrentCloseSameError covers group ②: every concurrent or repeated
// Close returns the same error, and the finalizer runs once.
func TestG07_ConcurrentCloseSameError(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	jobs := runtime.NewSubAgentJobs()
	tool := runtime.NewSubAgentTool(runtime.SubAgentSpec{
		Name:        "task",
		Description: "gated background child",
		Jobs:        jobs,
	})
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Tools:        []agentcore.AgentTool{tool},
		Graces:       Graces{Job: 20 * time.Millisecond},
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// A job that ignores its context: the cancellation ShutdownAndWait performs
	// cannot settle it, so the job grace is the only way out and Close must
	// report a timeout.
	started := make(chan struct{})
	release := make(chan struct{})
	jobs.Start("task", "gated", "prompt", context.Background(), func(context.Context, string) (string, string, error) {
		close(started)
		<-release
		return "done", "", nil
	})
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the background job never started")
	}

	const callers = 5
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = h.Close(context.Background())
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if !isErr(err, ErrCloseTimeout) {
			t.Fatalf("Close #%d = %v, want an ErrCloseTimeout", i, err)
		}
		if err.Error() != errs[0].Error() {
			t.Fatalf("Close calls disagree: %q vs %q", err.Error(), errs[0].Error())
		}
	}
	// A later call sees the same error and does not run the finalizer again.
	again := h.Close(context.Background())
	if again == nil || again.Error() != errs[0].Error() {
		t.Fatalf("repeated Close = %v, want the same error as the first", again)
	}

	// Release the job so no goroutine outlives the test.
	close(release)
	waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := jobs.ShutdownAndWait(waitCtx); err != nil {
		t.Fatalf("the gated job did not settle after release: %v", err)
	}
}

// TestG07_GatedReloadCloseStates covers group ③: a reload cannot be cancelled
// (it closes the old MCP and memory resources before it returns), so Close must
// wait for it. A caller's short budget returns ErrCloseTimeout without stopping
// the finalizer, which still completes once the reload is released.
func TestG07_GatedReloadCloseStates(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	r := newFakeReloader()
	r.block()
	r.setOutcome(ReloadOutcome{Summary: []string{"reloaded"}}, nil)
	h, err := New(Spec{Model: "test-model", ProviderName: "test-provider", Reloader: r}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	reloadDone := make(chan error, 1)
	go func() {
		_, err := h.Reload(context.Background())
		reloadDone <- err
	}()
	select {
	case <-r.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the reload never started")
	}

	// First state: a short caller budget returns ErrCloseTimeout while the
	// finalizer keeps waiting on the reload.
	short, cancelShort := context.WithTimeout(context.Background(), 20*time.Millisecond)
	err = h.Close(short)
	cancelShort()
	if !isErr(err, ErrCloseTimeout) {
		t.Fatalf("Close with a short budget = %v, want ErrCloseTimeout", err)
	}
	// Second state: another short call still times out, so the finalizer really
	// is still parked on the reload and not merely slow to report.
	short2, cancelShort2 := context.WithTimeout(context.Background(), 20*time.Millisecond)
	err = h.Close(short2)
	cancelShort2()
	if !isErr(err, ErrCloseTimeout) {
		t.Fatalf("second Close with a short budget = %v, want ErrCloseTimeout", err)
	}
	// The reload itself is unaffected: it is not cancellable and its result is
	// still applied when it returns.
	select {
	case e := <-reloadDone:
		t.Fatalf("Reload returned (%v) while the reloader was still gated", e)
	default:
	}

	// Release the reload: it returns, the maintenance slot clears, and the
	// finalizer walks on to close(closeDone).
	r.unblock()
	if err := <-reloadDone; err != nil {
		t.Fatalf("Reload: %v", err)
	}
	final, cancelFinal := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelFinal()
	if err := h.Close(final); err != nil {
		t.Fatalf("Close after the reload finished = %v, want nil", err)
	}
	// Third state observed: the stream is over.
	drainUntilClosed(t, h.Events())
}

// TestG07_ReportWindowBlocksWrites covers group ④: while a report is in flight
// every write is ErrBusy (Submit queues, read-only Invoke still works), and
// once Close starts the same batch flips to ErrClosed — closing wins over every
// other refusal. Close itself does not complete until the report window closes.
func TestG07_ReportWindowBlocksWrites(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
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
	hh := h.(*agentHost)
	log := newEventLog(hh)
	ctx := context.Background()

	reportErr := make(chan error, 1)
	go func() {
		_, err := hh.StatusReport()
		reportErr <- err
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the report never reached its barrier")
	}

	// Before Close: the report is in flight, so writes are ErrBusy — except
	// Submit (queues) and the read-only Invoke forms.
	type writeCase struct {
		name string
		call func() error
	}
	writes := func() []writeCase {
		return []writeCase{
			{"Compact", func() error { _, err := hh.Compact(ctx); return err }},
			{"Rebuild", func() error { _, err := hh.Rebuild(ctx); return err }},
			{"Reload", func() error { _, err := hh.Reload(ctx); return err }},
			{"SetMCP", func() error { _, err := hh.SetMCP(ctx, "srv", true); return err }},
			{"SetModel", func() error { _, err := hh.SetModel(ctx, "m"); return err }},
			{"SetThinking", func() error { _, err := hh.SetThinking(ctx, agentcore.ThinkingHigh); return err }},
			{"FetchModels", func() error { _, err := hh.FetchModels(ctx); return err }},
			{"NewSession", func() error { _, err := hh.NewSession(ctx); return err }},
			{"Resume", func() error { _, err := hh.Resume(ctx, "id"); return err }},
			{"Invoke(/compact)", func() error { _, err := hh.Invoke(ctx, "/compact"); return err }},
			{"Invoke(/models fetch)", func() error { _, err := hh.Invoke(ctx, "/models fetch"); return err }},
		}
	}
	for _, w := range writes() {
		if err := w.call(); !isErr(err, ErrBusy) {
			t.Errorf("%s during a report = %v, want ErrBusy", w.name, err)
		}
	}
	// The two exceptions: Submit queues, read-only Invoke works.
	if res, err := h.Submit(ctx, SubmitRequest{Raw: "queued during the report"}); err != nil || res.State != SubmitQueued {
		t.Fatalf("Submit during a report = (%+v, %v), want SubmitQueued", res, err)
	}
	if _, err := hh.Invoke(ctx, "/models"); err != nil {
		t.Errorf("Invoke(/models) during a report = %v, want nil", err)
	}
	if _, err := hh.Invoke(ctx, "/help"); err != nil {
		t.Errorf("Invoke(/help) during a report = %v, want nil", err)
	}
	// The attachment table is still live: not closing yet, so "no such call".
	if _, err := hh.AttachTool("call-1"); !isErr(err, ErrNoSuchCall) {
		t.Errorf("AttachTool during a report = %v, want ErrNoSuchCall", err)
	}

	// Start Close: it must wait for the report window.
	closeDone := make(chan error, 1)
	go func() { closeDone <- h.Close(context.Background()) }()
	waitFor(t, "the host to start closing", hh.isClosing)

	// During Close the same batch answers ErrClosed: closing wins over the
	// report window, over the read-only exemption and over the attachment table.
	for _, w := range writes() {
		if err := w.call(); !isErr(err, ErrClosed) {
			t.Errorf("%s while closing = %v, want ErrClosed", w.name, err)
		}
	}
	if _, err := h.Submit(ctx, SubmitRequest{Raw: "after close"}); !isErr(err, ErrClosed) {
		t.Errorf("Submit while closing = %v, want ErrClosed", err)
	}
	for _, line := range []string{"/models", "/help", "/status"} {
		if _, err := hh.Invoke(ctx, line); !isErr(err, ErrClosed) {
			t.Errorf("Invoke(%s) while closing = %v, want ErrClosed", line, err)
		}
	}
	if _, err := hh.AttachTool("call-1"); !isErr(err, ErrClosed) {
		t.Errorf("AttachTool while closing = %v, want ErrClosed", err)
	}
	if h.Cancel() {
		t.Error("Cancel while closing = true, want false")
	}
	if _, err := hh.StatusReport(); !isErr(err, ErrClosed) {
		t.Errorf("StatusReport while closing = %v, want ErrClosed", err)
	}
	if _, err := hh.SessionView(); !isErr(err, ErrClosed) {
		t.Errorf("SessionView while closing = %v, want ErrClosed", err)
	}

	// Close is still parked on the report window.
	select {
	case err := <-closeDone:
		t.Fatalf("Close returned (%v) while a report was in flight", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	if err := <-reportErr; err != nil {
		t.Fatalf("the report failed: %v", err)
	}
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not finish after the report window closed")
	}
	// The prompt accepted during the window is discarded: nothing may start on a
	// closing host.
	if got := hh.queueLen(); got != 0 {
		t.Fatalf("queue length = %d after Close, want the queue discarded", got)
	}
	if got := runStartedMatches(log.snapshot(), "queued during the report"); got != 0 {
		t.Fatalf("the queued prompt started on a closing host (%d RunStarted)", got)
	}
}

// TestG07_CloseDuringAutoCompact covers group ⑤: a Close that lands while the
// loop's own compaction is in flight cancels the same run (the summarizer's
// context is the run's), the finalizer completes, and no second run appears.
func TestG07_CloseDuringAutoCompact(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	prov := newAutoCompactProvider()
	h, err := New(Spec{
		Model:         "compact-test",
		ProviderName:  "compact-test",
		Provider:      prov,
		ContextWindow: autoCompactWindow,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// Close is idempotent, so a failure before the explicit Close below still
	// releases the blocked summarizer instead of leaving it on the run's context.
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)
	requireAutoCompactPreconditions(t, hh)

	if res, err := h.Submit(context.Background(), SubmitRequest{Raw: prov.prompt}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	// The summarizer signal is the producer goroutine's; the phase and gate are
	// published on the consumer one, so wait for the published snapshot rather
	// than assuming the consumer has already run.
	prov.waitSummarizing(t)
	snap := waitAutoCompactPublished(t, hh, log)
	if snap.Gate.Attempt != 1 {
		t.Fatalf("gate during the summarizer call = %+v, want (Active, Automatic, Attempt 1)", snap.Gate)
	}
	runBefore := hh.activeRunID()
	if runBefore == "" {
		t.Fatal("no run is registered during auto-compaction")
	}

	if err := h.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// The summarizer was cancelled through the run's own context: one run, one
	// cancel, whichever phase it was in.
	select {
	case cerr := <-prov.summaryCtxErr:
		if !errors.Is(cerr, context.Canceled) {
			t.Fatalf("the summarizer's ctx error = %v, want context.Canceled", cerr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the summarizer was never cancelled by Close")
	}
	if !hh.runIsNil() {
		t.Fatal("the run slot was not cleared after the finalizer finished")
	}
	frames := log.snapshot()
	if got := log.count(func(ev Event) bool { _, ok := ev.(RunStarted); return ok }); got != 1 {
		t.Fatalf("RunStarted frames = %d, want 1: a Close must not start a second run", got)
	}
	for _, ev := range frames {
		if rs, ok := ev.(RunStarted); ok && rs.RunID != runBefore {
			t.Fatalf("RunStarted carried RunID %q, want the interrupted run %q", rs.RunID, runBefore)
		}
	}
	waitFor(t, "the event stream to end after Close", log.streamsClosed)
	// Neither the final compaction event nor the Done fallback may leave the
	// automatic gate set on a closed host.
	if got := h.Snapshot().Gate; got.Active {
		t.Fatalf("frozen snapshot still reports the automatic gate: %+v", got)
	}
}

// TestG07_ResumeHintFrozen covers group ⑥: after Close the resume hint is the
// frozen value, and the host never reads the store again — removing or rewriting
// the session file changes nothing and cannot panic.
func TestG07_ResumeHintFrozen(t *testing.T) {
	store, dir := newStoreFixture(t)
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     &textReplyProvider{text: "answer"},
		SessionStore: store,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	hh := h.(*agentHost)
	log := newEventLog(hh)

	if _, err := h.Submit(context.Background(), SubmitRequest{Raw: "hello"}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitFor(t, "the run to end", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
	})
	waitFor(t, "a resume hint", func() bool { return h.ResumeHint() != "" })
	before := h.ResumeHint()

	if err := h.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := h.ResumeHint(); got != before {
		t.Fatalf("ResumeHint after Close = %q, want the frozen %q", got, before)
	}
	if got := h.ResumeHintBeforeClose(); got != before {
		t.Fatalf("ResumeHintBeforeClose = %q, want the frozen %q", got, before)
	}

	// Remove every stored session: a closed host must answer from the frozen
	// value, not by looking at the disk again.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read session dir: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("the session was never written to disk")
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			t.Fatalf("remove %s: %v", e.Name(), err)
		}
	}
	// Rewrite one of them with junk as well: neither a missing nor an unreadable
	// file may change the answer or panic.
	if err := os.WriteFile(filepath.Join(dir, entries[0].Name()), []byte("not json\n"), 0o600); err != nil {
		t.Fatalf("rewrite session file: %v", err)
	}
	if got := h.ResumeHint(); got != before {
		t.Fatalf("ResumeHint after touching the store = %q, want the frozen %q", got, before)
	}
	if got := h.ResumeHintBeforeClose(); got != before {
		t.Fatalf("ResumeHintBeforeClose after touching the store = %q, want the frozen %q", got, before)
	}
}

// newStoreFixture builds a real session store in its own temp directory, with
// PIGO_HOME pointing at another temp directory. Every case gets its own
// directories — nothing is shared across cases and none of them may run in
// parallel.
func newStoreFixture(t *testing.T) (*session.Store, string) {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	dir := t.TempDir()
	store, err := session.NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	return store, dir
}

// TestG07_SnapshotFrozenAcrossClose covers group ⑦'s first half: Close lands
// while a /sh command is in flight, cancels it, and the command's finish path
// parks at the finish barrier — which is where step 3 of the finalizer waits for
// sh.done. When Close returns, Snapshot and Commands are deep-equal to what they
// were just before the release and the Operation did not move.
func TestG07_SnapshotFrozenAcrossClose(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	sh, err := newTestShell(t)
	if err != nil {
		t.Fatalf("sessionshell.New: %v", err)
	}
	finishEntered := make(chan struct{})
	releaseFinish := make(chan struct{})
	var finishOnce sync.Once
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Tools:        []agentcore.AgentTool{&agenttool.BashTool{Shell: sh}},
		ShellFinishBarrier: func() {
			finishOnce.Do(func() {
				close(finishEntered)
				<-releaseFinish
			})
		},
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	hh := h.(*agentHost)

	// A command that blocks until its context is cancelled, so Close catches the
	// registration while it is still in flight.
	shDone := make(chan error, 1)
	shOut := make(chan Outcome, 1)
	go func() {
		out, err := hh.Invoke(context.Background(), "/sh sleep 30")
		shOut <- out
		shDone <- err
	}()
	waitFor(t, "the /sh registration", func() bool { return h.Snapshot().ShellBusy })

	closeDone := make(chan error, 1)
	go func() { closeDone <- h.Close(context.Background()) }()
	// Close cancels the shell command and then waits in step 3 for sh.done; the
	// command's finish parks at the barrier, so that wait is observable.
	select {
	case <-finishEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("the /sh finish never reached its barrier")
	}
	select {
	case err := <-closeDone:
		t.Fatalf("Close returned (%v) while /sh was parked before close(done)", err)
	case <-time.After(50 * time.Millisecond):
	}

	// The command's own publish already ran before the barrier: the registration
	// is cleared and the snapshot is settled.
	before := h.Snapshot()
	if before.ShellBusy {
		t.Fatalf("ShellBusy = true after the command cleared its registration: %+v", before)
	}
	cmdsBefore := h.Commands()

	close(releaseFinish)
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not finish after /sh was released")
	}
	if err := <-shDone; err != nil {
		t.Fatalf("/sh returned %v", err)
	}
	if out := <-shOut; strings.Contains(out.Text, "timed out") || !strings.Contains(out.Text, "cancelled") {
		t.Fatalf("/sh cancelled by Close = %q, want cancellation rather than a timeout", out.Text)
	}

	after := h.Snapshot()
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("snapshot changed across Close:\n before %+v\n after  %+v", before, after)
	}
	if after.Operation != before.Operation {
		t.Fatalf("Operation went from %q to %q across Close", before.Operation, after.Operation)
	}
	if !reflect.DeepEqual(h.Commands(), cmdsBefore) {
		t.Fatalf("Commands changed across Close:\n before %+v\n after  %+v", cmdsBefore, h.Commands())
	}
	// The frozen copy is stable across reads.
	if !reflect.DeepEqual(h.Snapshot(), before) {
		t.Fatal("the frozen snapshot is not stable across reads")
	}
}

// TestG07_GraceExpiry covers group ⑦'s second half: both bounded waits of the
// finalizer have a grace, and a wait that outlives its grace is reported as
// ErrCloseTimeout without hanging or panicking. The graces come from
// Spec.Graces, so neither case waits for real.
func TestG07_GraceExpiry(t *testing.T) {
	t.Run("the shell grace expires with /sh parked", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		sh, err := newTestShell(t)
		if err != nil {
			t.Fatalf("sessionshell.New: %v", err)
		}
		finishEntered := make(chan struct{})
		releaseFinish := make(chan struct{})
		var finishOnce sync.Once
		h, err := New(Spec{
			Model:        "test-model",
			ProviderName: "test-provider",
			Tools:        []agentcore.AgentTool{&agenttool.BashTool{Shell: sh}},
			Graces:       Graces{Shell: 20 * time.Millisecond},
			ShellFinishBarrier: func() {
				finishOnce.Do(func() {
					close(finishEntered)
					<-releaseFinish
				})
			},
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		hh := h.(*agentHost)
		shDone := make(chan error, 1)
		go func() {
			_, err := hh.Invoke(context.Background(), "/sh sleep 30")
			shDone <- err
		}()
		waitFor(t, "the /sh registration", func() bool { return h.Snapshot().ShellBusy })

		// Close is bounded by the caller's ctx, which is generous: it must return
		// as soon as the shell grace expires, not wait for /sh.
		err = h.Close(context.Background())
		if !isErr(err, ErrCloseTimeout) {
			t.Fatalf("Close = %v, want ErrCloseTimeout from the expired shell grace", err)
		}
		select {
		case <-finishEntered:
		default:
			t.Fatal("the /sh finish never reached its barrier, so step 3 never waited on it")
		}
		// The late /sh finish is harmless: the frozen snapshot swallows its
		// publish and the closing flag stops it from resuming the queue.
		close(releaseFinish)
		select {
		case err := <-shDone:
			if err != nil {
				t.Fatalf("/sh returned %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("/sh never returned after release")
		}
	})

	t.Run("the job grace expires with a job that ignores its context", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		jobs := runtime.NewSubAgentJobs()
		tool := runtime.NewSubAgentTool(runtime.SubAgentSpec{
			Name:        "task",
			Description: "oblivious background child",
			Jobs:        jobs,
		})
		before := make(chan struct{})
		after := make(chan struct{})
		var beforeOnce, afterOnce sync.Once
		h, err := New(Spec{
			Model:        "test-model",
			ProviderName: "test-provider",
			Tools:        []agentcore.AgentTool{tool},
			Graces:       Graces{Job: 20 * time.Millisecond},
			JobShutdownBarrier: func(phase string) {
				switch phase {
				case "before":
					beforeOnce.Do(func() { close(before) })
				case "after":
					afterOnce.Do(func() { close(after) })
				}
			},
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		started := make(chan struct{})
		release := make(chan struct{})
		jobs.Start("task", "oblivious", "prompt", context.Background(), func(context.Context, string) (string, string, error) {
			close(started)
			<-release
			return "done", "", nil
		})
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("the background job never started")
		}

		err = h.Close(context.Background())
		if !isErr(err, ErrCloseTimeout) {
			t.Fatalf("Close = %v, want ErrCloseTimeout from the expired job grace", err)
		}
		// Both phases of the barrier ran: the shutdown was attempted and the
		// finalizer carried on afterwards instead of hanging.
		select {
		case <-before:
		default:
			t.Fatal("JobShutdownBarrier was never called with \"before\"")
		}
		select {
		case <-after:
		default:
			t.Fatal("JobShutdownBarrier was never called with \"after\"")
		}
		// The residual job really is still running (that is why the grace
		// expired); release it now and let it settle.
		close(release)
		waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := jobs.ShutdownAndWait(waitCtx); err != nil {
			t.Fatalf("the job did not settle after release: %v", err)
		}
	})
}

// activeRunID is the RunID of the foreground run, or "" when none is registered.
func (h *agentHost) activeRunID() string {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	if h.run == nil {
		return ""
	}
	return h.run.runID
}

// isClosing reports whether the finalizer has closed the entrance.
func (h *agentHost) isClosing() bool {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return h.closing
}

// newTestShell builds a session shell rooted at its own temp directory, so a
// /sh command in a test never touches the process's working directory.
func newTestShell(t *testing.T) (*sessionshell.Shell, error) {
	t.Helper()
	return sessionshell.New(sessionshell.Options{Dir: t.TempDir()})
}

// TestG07_ClosedHostPreconditionsAnswerErrClosed pins the error priority for
// entry points with a cheap precondition: after Close, Reload (even with no
// reloader configured) and Resume (even with an empty id) answer ErrClosed
// rather than their precondition message.
func TestG07_ClosedHostPreconditionsAnswerErrClosed(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	h, err := New(Spec{Model: "test-model", ProviderName: "test-provider"}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := h.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := h.Reload(context.Background()); !errors.Is(err, ErrClosed) {
		t.Errorf("Reload on a closed host = %v, want ErrClosed", err)
	}
	if _, err := h.Resume(context.Background(), ""); !errors.Is(err, ErrClosed) {
		t.Errorf("Resume(\"\") on a closed host = %v, want ErrClosed", err)
	}
}
