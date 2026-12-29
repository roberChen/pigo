// This file implements regression tests for the third sub-agent dispatch
// review: lease rollback, oversized writes/quota, closed-store leases,
// suppression reset, recovery collisions/retries, process classification and
// malformed RPC results, success report bounds and partial ledger cleanup.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/session"
)

func TestReserveOutcomesUnknownIDReleasesPriorLease(t *testing.T) {
	jobs := NewSubAgentJobs()
	defer jobs.Close()
	ctx := context.Background()
	id := newOutcomeID()
	jobs.recordOutcome(ctx, &SubAgentOutcome{OutcomeID: id, Status: OutcomeStatusDone, Report: "r", FinishedAt: time.Now()})
	if _, err := jobs.ReserveOutcomes([]string{id, "missing-outcome"}, "run", "call"); err == nil {
		t.Fatal("ReserveOutcomes with unknown id returned nil error")
	}
	st := jobs.outcomeState(id)
	if st == nil || st.State != "pending" || st.LeaseToken != "" {
		t.Fatalf("prior lease not rolled back: %+v", st)
	}
	leases, err := jobs.ReserveOutcomes([]string{id}, "run2", "call2")
	if err != nil || len(leases) != 1 {
		t.Fatalf("second reserve after rollback = (%v, %v), want one lease", leases, err)
	}
	_ = jobs.ReserveOutcomes // keep import usage if edited
	jobs.releaseLeases(leases)
}

func TestOversizedOutcomeWriteFallsBackToMemory(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	root := t.TempDir()
	jobs := NewSubAgentJobs()
	defer jobs.Close()
	jobs.SetSessionStoreDir(root)
	ctx := agentcore.WithSessionID(context.Background(), "sess-big")
	big := strings.Repeat("x", MaxOutcomeErrorBytes)
	causes := make([]ErrorCause, MaxErrorCauses)
	for i := range causes {
		causes[i] = ErrorCause{Class: "runtime", Message: big + string(rune('a'+i)), Unwrap: big}
	}
	o := &SubAgentOutcome{
		OutcomeID: newOutcomeID(), ParentSessionID: "sess-big", Status: OutcomeStatusFailed,
		Error: big, ErrorMessage: big, ErrorCauses: causes,
		Report: strings.Repeat("r", MaxOutcomeReportBytes), FinishedAt: time.Now(),
	}
	jobs.recordOutcome(ctx, o)
	if o.Durable || o.PersistError == "" {
		t.Fatalf("oversized outcome = Durable:%v PersistError:%q, want memory fallback", o.Durable, o.PersistError)
	}
	if _, err := os.Stat(filepath.Join(root, "state", "sess-big", "pending", o.OutcomeID+".json")); !os.IsNotExist(err) {
		t.Fatalf("oversized pending file was written: %v", err)
	}
	if leases, err := jobs.ReserveOutcomes([]string{o.OutcomeID}, "run", "call"); err != nil || len(leases) != 1 {
		t.Fatalf("memory fallback reserve = (%v, %v), want one lease", leases, err)
	}
}

func TestClosedStoreRejectsLeaseCommitAndWrite(t *testing.T) {
	root := t.TempDir()
	store := openOutcomeStore(root, "sess-closed")
	id := newOutcomeID()
	o := &SubAgentOutcome{OutcomeID: id, ParentSessionID: "sess-closed", Status: OutcomeStatusDone, FinishedAt: time.Now()}
	if _, err := store.PutPending(o); err != nil {
		t.Fatalf("PutPending: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := store.Reserve(id, "run", "call"); err == nil {
		t.Fatal("closed store issued a lease")
	}
	if _, err := store.PutPending(&SubAgentOutcome{OutcomeID: newOutcomeID(), ParentSessionID: "sess-closed", Status: OutcomeStatusDone}); err == nil {
		t.Fatal("closed store accepted PutPending")
	}
	if err := store.Commit([]string{id}); err == nil {
		t.Fatal("closed store accepted Commit")
	}
}

func TestCloseIdleStoresExceptResetsSuppression(t *testing.T) {
	root := t.TempDir()
	jobs := NewSubAgentJobs()
	defer jobs.Close()
	jobs.SetSessionStoreDir(root)
	ctx := agentcore.WithSessionID(context.Background(), "sess-switch")
	job := jobs.Start("task", "switch", "p", ctx, func(context.Context, string) (string, string, error) {
		return "switch report", "child-switch", nil
	})
	<-job.done
	batch := jobs.ReserveFollowUpMessagesNow(ctx, nil)
	if batch == nil {
		t.Fatal("initial reserve was nil")
	}
	batch.Appended()
	jobs.OnMessagesPersistenceFailed(ctx, batch.Messages, errors.New("disk full"))
	if st := jobs.outcomeState(job.Outcome().OutcomeID); st == nil || st.State != "persist_failed" || !st.Suppressed {
		t.Fatalf("state before switch = %+v, want persist_failed/suppressed", st)
	}
	jobs.CloseIdleStoresExcept("another-session")
	st := jobs.outcomeState(job.Outcome().OutcomeID)
	if st == nil || st.State != "pending" || st.Suppressed {
		t.Fatalf("state after switch = %+v, want pending/unsuppressed", st)
	}
	if again := jobs.ReserveFollowUpMessagesNow(ctx, nil); again == nil {
		t.Fatal("suppression was not cleared for the resumed session")
	}
}

func TestRecoveryJobIDCollisionDoesNotOverwriteLiveJob(t *testing.T) {
	root := t.TempDir()
	ctx := agentcore.WithSessionID(context.Background(), "sess-collision")
	jobs1 := NewSubAgentJobs()
	jobs1.SetSessionStoreDir(root)
	oldJob := jobs1.Start("task", "old", "p", ctx, func(context.Context, string) (string, string, error) {
		return "old recovered report", "child-old", nil
	})
	<-oldJob.done
	oldOutcome := oldJob.Outcome()
	jobs1.Close()

	jobs2 := NewSubAgentJobs()
	defer jobs2.Close()
	jobs2.SetSessionStoreDir(root)
	started := make(chan struct{})
	release := make(chan struct{})
	live := jobs2.Start("task", "new", "p", ctx, func(context.Context, string) (string, string, error) {
		close(started)
		<-release
		return "new live report", "child-new", nil
	})
	<-started
	jobs2.recoverForContext(ctx)
	if got := live.Outcome(); got != nil && got.OutcomeID == oldOutcome.OutcomeID {
		t.Fatalf("recovery attached old outcome %s to live replacement job", got.OutcomeID)
	}
	batch := jobs2.ReserveFollowUpMessagesNow(ctx, nil)
	if batch == nil || len(batch.Messages) != 1 {
		t.Fatalf("old recovered outcome not deliverable: %+v", batch)
	}
	if !strings.Contains(agentcore.ContentToText(batch.Messages[0].(agentcore.UserMessage).Content), "old recovered report") {
		t.Fatal("recovered report content missing")
	}
	batch.Release()
	close(release)
	select {
	case <-live.done:
	case <-time.After(3 * time.Second):
		t.Fatal("live replacement job did not finish")
	}
}

func TestRecoveryRetriesAfterRootRepair(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "sessions")
	ctx := agentcore.WithSessionID(context.Background(), "sess-root-retry")
	jobs1 := NewSubAgentJobs()
	jobs1.SetSessionStoreDir(root)
	job := jobs1.Start("task", "root", "p", ctx, func(context.Context, string) (string, string, error) {
		return "root repaired report", "child-root", nil
	})
	<-job.done
	jobs1.Close()

	backup := filepath.Join(base, "sessions-backup")
	if err := os.Rename(root, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root, []byte("not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	jobs2 := NewSubAgentJobs()
	defer jobs2.Close()
	jobs2.SetSessionStoreDir(root)
	jobs2.recoverForContext(ctx)
	jobs2.storeMu.Lock()
	done := jobs2.recovered["sess-root-retry"]
	jobs2.storeMu.Unlock()
	if done {
		t.Fatal("recovery marked complete after initial store-root failure")
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(backup, root); err != nil {
		t.Fatal(err)
	}
	if batch := jobs2.ReserveFollowUpMessagesNow(ctx, nil); batch == nil {
		t.Fatal("recovery did not retry after the root was repaired")
	}
}

func TestProcessClassificationMalformedAndTransportPrecedence(t *testing.T) {
	if got := outcomeStatus(context.Background(), "", context.DeadlineExceeded); got != OutcomeStatusTimeout {
		t.Fatalf("DeadlineExceeded status = %q, want timeout", got)
	}
	if got := outcomeStatus(context.Background(), "", context.Canceled); got != OutcomeStatusCancelled {
		t.Fatalf("Canceled status = %q, want cancelled", got)
	}
	if got := errorClassOf(context.Background(), "", context.DeadlineExceeded); got != "timeout" {
		t.Fatalf("DeadlineExceeded class = %q, want timeout", got)
	}

	// A parent process/transport error must lock status/class even if a
	// tentative result says done.
	ctx := agentcore.WithSessionID(context.Background(), "sess-proc-status")
	o := newSubAgentOutcome(ctx, SubAgentSpec{Name: "proc"}, SubAgentRunInfo{ID: "call", Mode: SubAgentModeSync, Isolation: SubAgentIsolationProcess.String()}, "", "partial", "child", context.DeadlineExceeded)
	o = applyProcessResult(o, SubAgentRunResult{Status: OutcomeStatusDone, Text: "child done"}, "pigo", 7, nil, "", 0)
	if o.Status != OutcomeStatusTimeout || o.ErrorClass != "timeout" {
		t.Fatalf("transport timeout overwritten: status=%q class=%q", o.Status, o.ErrorClass)
	}

	bin := buildSubAgentHelper(t)
	cfg := SubAgentProcessConfig{Command: bin}
	for _, prompt := range []string{"MALFORMED", "NULL", "EMPTY"} {
		t.Run(prompt, func(t *testing.T) {
			_, err := defaultProcessCall(context.Background(), cfg, SubAgentRunParams{Prompt: prompt, Model: "faux"})
			if !errors.Is(err, ErrRPC) {
				t.Fatalf("defaultProcessCall(%s) error = %v, want ErrRPC", prompt, err)
			}
		})
	}
}

func TestSuccessReportsBoundedAndLedgerPartial(t *testing.T) {
	// Async follow-up must use the bounded outcome report, not the raw result.
	long := strings.Repeat("x", MaxOutcomeReportBytes+100)
	o := normalizeOutcome(&SubAgentOutcome{
		OutcomeID: newOutcomeID(), Status: OutcomeStatusDone, Report: long,
		ReportBytes: int64(len(long)), ReportTruncated: true,
	})
	job := &subAgentJob{
		id: "job-bound", agent: "task", startedAt: time.Now(), status: JobDone,
		result: long, outcome: o,
	}
	msg := job.describeMessageLocked()
	um, ok := msg.(agentcore.UserMessage)
	if !ok {
		t.Fatalf("follow-up message type = %T, want UserMessage", msg)
	}
	text := agentcore.ContentToText(um.Content)
	if !strings.Contains(text, "report truncated at") {
		t.Fatalf("follow-up missing truncation marker: suffix=%q", text[max(0, len(text)-120):])
	}
	if strings.Count(text, "x") > MaxOutcomeReportBytes+100 {
		t.Fatalf("follow-up included unbounded raw result (%d bytes)", len(text))
	}

	// Partial tool-result match releases unmatched reservations and cleans the ledger.
	jobs := NewSubAgentJobs()
	defer jobs.Close()
	jobs.SetSessionStoreDir(t.TempDir())
	ctx := agentcore.WithSessionID(context.Background(), "sess-ledger-partial")
	a, b := newOutcomeID(), newOutcomeID()
	jobs.recordOutcome(ctx, &SubAgentOutcome{OutcomeID: a, ParentSessionID: "sess-ledger-partial", Status: OutcomeStatusDone, Report: "a", FinishedAt: time.Now()})
	jobs.recordOutcome(ctx, &SubAgentOutcome{OutcomeID: b, ParentSessionID: "sess-ledger-partial", Status: OutcomeStatusDone, Report: "b", FinishedAt: time.Now()})
	if _, err := jobs.ReserveOutcomes([]string{a, b}, "run", "call-partial"); err != nil {
		t.Fatalf("ReserveOutcomes: %v", err)
	}
	jobs.OnToolResultsAppended(ctx, []agentcore.ToolResultMessage{{ToolCallID: "call-partial", OutcomeIDs: []string{a}}})
	if st := jobs.outcomeState(a); st == nil || st.State != "appended" {
		t.Fatalf("matched state = %+v, want appended", st)
	}
	if st := jobs.outcomeState(b); st == nil || st.State != "pending" || st.LeaseToken != "" {
		t.Fatalf("unmatched state = %+v, want released pending", st)
	}
	jobs.mu.Lock()
	_, ledger := jobs.toolLedger["call-partial"]
	jobs.mu.Unlock()
	if ledger {
		t.Fatal("partial ledger was not removed")
	}
}

func TestProcessUsesCustomSessionStoreRoot(t *testing.T) {
	custom := t.TempDir()
	jobs := NewSubAgentJobs()
	defer jobs.Close()
	jobs.SetSessionStoreDir(custom)
	var got SubAgentRunParams
	call := func(_ context.Context, _ SubAgentProcessConfig, p SubAgentRunParams) (SubAgentRunResult, error) {
		got = p
		return SubAgentRunResult{Text: "custom report", Status: OutcomeStatusDone, SessionID: "child-custom"}, nil
	}
	spec := SubAgentSpec{Name: "proc", Isolation: SubAgentIsolationProcess, Process: SubAgentProcessConfig{Model: "m"}, Jobs: jobs}
	tool := NewSubAgentTool(spec)
	tool.processCall = call
	ctx := agentcore.WithSessionID(context.Background(), "sess-custom")
	if _, err := tool.Execute(ctx, "call-custom", json.RawMessage(`{"prompt":"go","mode":"sync"}`), nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	expectedBase := session.SessionStateBase(custom, "sess-custom")
	if got.SessionDir != custom || got.InboxDir != expectedBase || got.TentativeDir != filepath.Join(expectedBase, "tentative") {
		t.Fatalf("process params did not use custom store: %+v", got)
	}
	found := false
	for _, r := range got.AllowedRoots {
		if r == custom {
			found = true
		}
	}
	if !found {
		t.Fatalf("AllowedRoots %v missing custom store root %q", got.AllowedRoots, custom)
	}
}

func TestCommitReturnsFsyncFailure(t *testing.T) {
	root := t.TempDir()
	store := openOutcomeStore(root, "sess-sync-fail")
	defer store.Close()
	id := newOutcomeID()
	if _, err := store.PutPending(&SubAgentOutcome{OutcomeID: id, ParentSessionID: "sess-sync-fail", Status: OutcomeStatusDone, FinishedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	old := outcomeSyncDir
	outcomeSyncDir = func(path string) error {
		if strings.HasSuffix(filepath.Clean(path), "delivered") {
			return errors.New("simulated fsync failure")
		}
		return syncDir(path)
	}
	defer func() { outcomeSyncDir = old }()
	if err := store.Commit([]string{id}); err == nil {
		t.Fatal("Commit ignored directory fsync failure")
	}
}

func TestEnvWithAllowedRootsOverridesInherited(t *testing.T) {
	env := envWithAllowedRoots([]string{"A=1", SubAgentAllowedRootsEnv + "=/old"}, []string{"/r1", "/r2"})
	count := 0
	for _, kv := range env {
		if strings.HasPrefix(kv, SubAgentAllowedRootsEnv+"=") {
			count++
			if kv != SubAgentAllowedRootsEnv+"=/r1"+string(os.PathListSeparator)+"/r2" {
				t.Fatalf("allowed roots env = %q", kv)
			}
		}
	}
	if count != 1 {
		t.Fatalf("allowed roots env count = %d, want 1", count)
	}
}

func TestProcessSuccessReportIsBounded(t *testing.T) {
	long := strings.Repeat("x", MaxOutcomeReportBytes+512)
	call := func(context.Context, SubAgentProcessConfig, SubAgentRunParams) (SubAgentRunResult, error) {
		return SubAgentRunResult{Text: long, Status: OutcomeStatusDone, SessionID: "child-long"}, nil
	}
	tool, jobs, ctx := newProcessV2Tool(t, call, time.Second)
	defer jobs.Close()
	res, err := tool.Execute(ctx, "call-long", json.RawMessage(`{"prompt":"go","mode":"sync"}`), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	text := agentcore.ContentToText(res.Content)
	if strings.Count(text, "x") > MaxOutcomeReportBytes {
		t.Fatalf("process success result used unbounded raw report (%d bytes)", len(text))
	}
}

func TestTentativePromotionFailureRetriesAndDoesNotBlockValid(t *testing.T) {
	root := t.TempDir()
	const sid = "sess-tentative-retry"
	ctx := agentcore.WithSessionID(context.Background(), sid)
	jobs := NewSubAgentJobs()
	defer jobs.Close()
	jobs.SetSessionStoreDir(root)
	store := jobs.storeForSession(sid)
	goodID := newOutcomeID()
	if err := WriteTentativeOutcome(store.tentativeDir, goodID, SubAgentRunResult{Text: "good crash report", Status: OutcomeStatusDone, SessionID: "child-good"}); err != nil {
		t.Fatal(err)
	}
	badID := "out-00000000000000000000000000000000"
	badPath := filepath.Join(store.tentativeDir, badID+".json")
	if err := os.WriteFile(badPath, []byte("not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	jobs.recoverForContext(ctx)
	jobs.storeMu.Lock()
	recovered := jobs.recovered[sid]
	jobs.storeMu.Unlock()
	if recovered {
		t.Fatal("recovery marked complete after tentative promotion failure")
	}
	// The bad tentative stays on disk, but the valid promoted pending outcome
	// must still become visible and deliverable to the parent.
	if batch := jobs.ReserveFollowUpMessagesNow(ctx, nil); batch == nil {
		t.Fatal("corrupt tentative blocked delivery of valid promoted pending outcome")
	} else {
		batch.Release()
	}
	jobs.storeMu.Lock()
	stillIncomplete := !jobs.recovered[sid]
	jobs.storeMu.Unlock()
	if !stillIncomplete {
		t.Fatal("recovery marked complete while corrupt tentative remains")
	}
	if err := os.Remove(badPath); err != nil {
		t.Fatal(err)
	}
	jobs.recoverForContext(ctx)
	if _, err := os.Stat(filepath.Join(store.pendingDir, goodID+".json")); err != nil {
		t.Fatalf("valid tentative was not promoted after removing bad record: %v", err)
	}
	jobs.storeMu.Lock()
	finalDone := jobs.recovered[sid]
	jobs.storeMu.Unlock()
	if !finalDone {
		t.Fatal("recovery did not complete after removing corrupt tentative")
	}
}

func TestDuplicateToolCallDoesNotDispatchSecondProcess(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls int32
	call := func(ctx context.Context, _ SubAgentProcessConfig, _ SubAgentRunParams) (SubAgentRunResult, error) {
		if atomic.AddInt32(&calls, 1) == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return SubAgentRunResult{}, ctx.Err()
			}
		}
		return SubAgentRunResult{Text: "first process", Status: OutcomeStatusDone}, nil
	}
	tool, jobs, ctx := newProcessV2Tool(t, call, 5*time.Second)
	defer jobs.Close()
	args := json.RawMessage(`{"prompt":"go","mode":"sync"}`)
	done := make(chan error, 1)
	go func() {
		_, err := tool.Execute(ctx, "same-call", args, nil)
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("first process dispatch did not start")
	}
	if _, err := tool.Execute(ctx, "same-call", args, nil); !errors.Is(err, ErrSubAgentRunConflict) {
		t.Fatalf("duplicate Execute error = %v, want ErrSubAgentRunConflict", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("process dispatch count during conflict = %d, want 1", got)
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("first Execute: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first process dispatch did not finish")
	}
}

func TestSetSessionStoreDirRebindsDurableStore(t *testing.T) {
	root1, root2 := t.TempDir(), t.TempDir()
	jobs := NewSubAgentJobs()
	defer jobs.Close()
	jobs.SetSessionStoreDir(root1)
	s1 := jobs.storeForSession("sess-rebind")
	if s1 == nil || s1.StateBase() != sessionStatePath(root1, "sess-rebind") {
		t.Fatalf("first store base = %v, want root1", s1)
	}
	jobs.SetSessionStoreDir(root2)
	s2 := jobs.storeForSession("sess-rebind")
	if s2 == nil || s2.StateBase() != sessionStatePath(root2, "sess-rebind") {
		t.Fatalf("store after root change = %v, want root2 base", s2)
	}
	jobs.CloseIdleStoresExcept("sess-rebind")
	if _, err := s1.PutPending(&SubAgentOutcome{OutcomeID: newOutcomeID(), ParentSessionID: "sess-rebind", Status: OutcomeStatusDone}); err == nil {
		t.Fatal("retired old store still accepted writes after cleanup")
	}
}

func TestRetiredStoreClosesAfterDelivered(t *testing.T) {
	root1, root2 := t.TempDir(), t.TempDir()
	jobs := NewSubAgentJobs()
	defer jobs.Close()
	jobs.SetSessionStoreDir(root1)
	const sid = "sess-retired-close"
	ctx := agentcore.WithSessionID(context.Background(), sid)
	job := jobs.Start("task", "retire", "p", ctx, func(context.Context, string) (string, string, error) {
		return "retired report", "child-retire", nil
	})
	<-job.done
	old := jobs.storeForSession(sid)
	jobs.SetSessionStoreDir(root2)
	batch := jobs.ReserveFollowUpMessagesNow(ctx, nil)
	if batch == nil {
		t.Fatal("pending outcome not deliverable after root change")
	}
	batch.Appended()
	jobs.OnMessagesPersisted(ctx, batch.Messages)
	batch.Release()
	jobs.CloseIdleStoresExcept(root2)
	if !old.isClosed() {
		t.Fatal("retired store remained open after outcome delivered and CloseIdleStoresExcept")
	}
}

func TestAsyncSequentialReuseAfterFinish(t *testing.T) {
	child := newGatedProvider("done")
	tool, jobs, ctx := backgroundTool(t, child)
	args := json.RawMessage(`{"prompt":"go","mode":"async"}`)
	if _, err := tool.Execute(ctx, "reuse-async-call", args, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-child.started:
	case <-time.After(3 * time.Second):
		t.Fatal("first child did not start")
	}
	if _, err := tool.Execute(ctx, "reuse-async-call", args, nil); err == nil {
		close(child.release)
		t.Fatal("duplicate active async call unexpectedly succeeded")
	}
	close(child.release)
	job := jobs.List()[0]
	<-job.done
	if _, err := tool.Execute(ctx, "reuse-async-call", args, nil); err != nil {
		t.Fatalf("same tool call ID was not reusable after finish: %v", err)
	}
}

func TestBeginRunRejectsDuplicateActiveID(t *testing.T) {
	jobs := NewSubAgentJobs()
	defer jobs.Close()
	first := jobs.BeginRun(SubAgentRunInfo{ID: "dup-run", Agent: "task"})
	if first.Err() != nil {
		t.Fatalf("first BeginRun err = %v", first.Err())
	}
	second := jobs.BeginRun(SubAgentRunInfo{ID: "dup-run", Agent: "task"})
	if !errors.Is(second.Err(), ErrSubAgentRunConflict) {
		t.Fatalf("duplicate BeginRun err = %v, want ErrSubAgentRunConflict", second.Err())
	}
	second.Finish("")
	if got := jobs.ActiveRuns(); len(got) != 1 || got[0].ID != "dup-run" {
		t.Fatalf("conflicting handle mutated active runs: %+v", got)
	}
	first.Finish("done")
	third := jobs.BeginRun(SubAgentRunInfo{ID: "dup-run", Agent: "task"})
	if third.Err() != nil {
		t.Fatalf("reuse after Finish err = %v", third.Err())
	}
	third.Finish("done")
}

func TestDurableAckReleasesDurableLease(t *testing.T) {
	jobs := NewSubAgentJobs()
	defer jobs.Close()
	jobs.SetSessionStoreDir(t.TempDir())
	ctx := agentcore.WithSessionID(context.Background(), "sess-ack")
	id := newOutcomeID()
	jobs.recordOutcome(ctx, &SubAgentOutcome{OutcomeID: id, ParentSessionID: "sess-ack", Status: OutcomeStatusDone, Report: "r", FinishedAt: time.Now()})
	leases, err := jobs.ReserveOutcomes([]string{id}, "run", "call")
	if err != nil || len(leases) != 1 {
		t.Fatalf("ReserveOutcomes = (%v, %v)", leases, err)
	}
	batch := &DeliveryBatch{Leases: leases, jobs: jobs}
	batch.DurableAck()
	if st := jobs.outcomeState(id); st == nil || st.State != "pending" || st.LeaseToken != "" {
		t.Fatalf("durable lease state after DurableAck = %+v, want pending/released", st)
	}
	if leases2, err := jobs.ReserveOutcomes([]string{id}, "run2", "call2"); err != nil || len(leases2) != 1 {
		t.Fatalf("reserve after DurableAck release = (%v, %v), want success", leases2, err)
	}
}

func TestRootChangeKeepsPendingOutcomeDeliverable(t *testing.T) {
	root1, root2 := t.TempDir(), t.TempDir()
	jobs := NewSubAgentJobs()
	defer jobs.Close()
	jobs.SetSessionStoreDir(root1)
	const sid = "sess-root-pending"
	ctx := agentcore.WithSessionID(context.Background(), sid)
	job := jobs.Start("task", "root pending", "p", ctx, func(context.Context, string) (string, string, error) {
		return "root pending report", "child-root-pending", nil
	})
	select {
	case <-job.done:
	case <-time.After(3 * time.Second):
		t.Fatal("job did not settle")
	}
	if batch := jobs.ReserveFollowUpMessagesNow(ctx, nil); batch == nil {
		t.Fatal("setup: pending outcome was not initially deliverable")
	} else {
		batch.Release()
	}
	jobs.SetSessionStoreDir(root2)
	batch := jobs.ReserveFollowUpMessagesNow(ctx, nil)
	if batch == nil {
		t.Fatal("pending outcome became undeliverable after SessionStoreDir root change")
	}
	batch.Release()
}

func TestDuplicateAsyncToolCallOnlyStartsOneChild(t *testing.T) {
	child := newGatedProvider("async done")
	tool, jobs, ctx := backgroundTool(t, child)
	args := json.RawMessage(`{"prompt":"go","mode":"async"}`)
	if _, err := tool.Execute(ctx, "same-async-call", args, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-child.started:
	case <-time.After(3 * time.Second):
		t.Fatal("first async child did not start")
	}
	_, err := tool.Execute(ctx, "same-async-call", args, nil)
	close(child.release)
	if err == nil || len(jobs.List()) > 1 {
		t.Fatalf("duplicate async call: err=%v jobs=%d, want conflict and one job", err, len(jobs.List()))
	}
}

func TestRootChangeFinishRacePreservesPending(t *testing.T) {
	root1, root2 := t.TempDir(), t.TempDir()
	jobs := NewSubAgentJobs()
	defer jobs.Close()
	jobs.SetSessionStoreDir(root1)
	const sid = "sess-root-finish-race"
	ctx := agentcore.WithSessionID(context.Background(), sid)
	store := jobs.storeForSession(sid)
	pendingStarted := make(chan struct{})
	releasePending := make(chan struct{})
	rootReady := make(chan struct{})
	outcomePendingWriteHook = func() {
		close(pendingStarted)
		<-releasePending
	}
	outcomeRootChangeHook = func() { close(rootReady) }
	defer func() {
		outcomePendingWriteHook = nil
		outcomeRootChangeHook = nil
	}()
	job := jobs.Start("task", "root race", "p", ctx, func(context.Context, string) (string, string, error) {
		return "root race report", "child-root-race", nil
	})
	select {
	case <-pendingStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("pending write did not start")
	}
	rootDone := make(chan struct{})
	go func() {
		jobs.SetSessionStoreDir(root2)
		close(rootDone)
	}()
	select {
	case <-rootReady:
	case <-time.After(3 * time.Second):
		t.Fatal("root change did not reach completion")
	}
	close(releasePending)
	select {
	case <-job.done:
	case <-time.After(3 * time.Second):
		t.Fatal("job did not finish")
	}
	<-rootDone
	batch := jobs.ReserveFollowUpMessagesNow(ctx, nil)
	if batch == nil {
		t.Fatalf("pending outcome was lost or closed during concurrent root change and finish (old.closed=%v)", store.isClosed())
	}
	batch.Release()
}

func TestAsyncReservationHeldUntilFinish(t *testing.T) {
	child := newGatedProvider("done")
	tool, jobs, ctx := backgroundTool(t, child)
	jobs.SetSessionStoreDir(t.TempDir())
	args := json.RawMessage(`{"prompt":"go","mode":"async"}`)
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	outcomePendingWriteHook = func() {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
	}
	defer func() { outcomePendingWriteHook = nil }()
	if _, err := tool.Execute(ctx, "async-active-until-finish", args, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-child.started:
	case <-time.After(3 * time.Second):
		t.Fatal("first child did not start")
	}
	close(child.release)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("first finish did not reach pending write barrier")
	}
	if _, err := tool.Execute(ctx, "async-active-until-finish", args, nil); !errors.Is(err, ErrSubAgentRunConflict) {
		close(release)
		t.Fatalf("second async call during finish error = %v, want ErrSubAgentRunConflict", err)
	}
	close(release)
}

func TestRecoveryGenerationRetriesCurrentRoot(t *testing.T) {
	root1, root2 := t.TempDir(), t.TempDir()
	const sid = "sess-root-gen-retry"
	ctx := agentcore.WithSessionID(context.Background(), sid)

	// Pre-seed root2 with a durable pending outcome.
	store2 := openOutcomeStore(root2, sid)
	out2 := &SubAgentOutcome{
		OutcomeID: newOutcomeID(), ParentSessionID: sid, Status: OutcomeStatusDone,
		Report: "root2 pending", FinishedAt: time.Now(),
	}
	if _, err := store2.PutPending(out2); err != nil {
		t.Fatalf("root2 PutPending: %v", err)
	}
	if err := store2.Close(); err != nil {
		t.Fatalf("root2 Close: %v", err)
	}

	jobs := NewSubAgentJobs()
	defer jobs.Close()
	jobs.SetSessionStoreDir(root1)
	store1 := jobs.storeForSession(sid)
	good1 := newOutcomeID()
	if err := WriteTentativeOutcome(store1.tentativeDir, good1, SubAgentRunResult{Text: "root1 pending", SessionID: "child-1", Status: OutcomeStatusDone}); err != nil {
		t.Fatal(err)
	}

	pendingStarted := make(chan struct{})
	releasePending := make(chan struct{})
	var once sync.Once
	outcomePendingWriteHook = func() {
		once.Do(func() {
			close(pendingStarted)
			<-releasePending
		})
	}
	defer func() { outcomePendingWriteHook = nil }()

	done := make(chan struct{})
	go func() {
		jobs.recoverForContext(ctx)
		close(done)
	}()
	select {
	case <-pendingStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("recovery did not reach root1 pending write barrier")
	}
	jobs.SetSessionStoreDir(root2)
	close(releasePending)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("recovery did not finish after root generation change")
	}
	jobs.mu.Lock()
	n := len(jobs.outcomes)
	_, has1 := jobs.outcomes[good1]
	_, has2 := jobs.outcomes[out2.OutcomeID]
	jobs.mu.Unlock()
	if !has1 || !has2 || n < 2 {
		t.Fatalf("recovery after root generation change returned with %d outcomes (root1=%v root2=%v), want both", n, has1, has2)
	}
}

func TestStoreForSessionRefCloseRace(t *testing.T) {
	for round := 0; round < 20; round++ {
		jobs := NewSubAgentJobs()
		jobs.SetSessionStoreDir(t.TempDir())
		const sid = "sess-close-race"
		// Prime the cached store so the ref path and Close contend directly.
		jobs.storeForSession(sid)
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s := jobs.storeForSessionRef(sid)
				if s != nil {
					jobs.releaseStoreRef(s)
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			jobs.Close()
		}()
		wg.Wait()
		if !jobs.isClosed() {
			t.Fatal("registry not closed")
		}
		if s := jobs.storeForSessionRef(sid); s == nil || s.Durable() {
			t.Fatalf("storeForSessionRef after Close = %+v, want memory closed fallback", s)
		}
	}
}
