// This file implements regression tests for the second sub-agent dispatch
// review: durable failure fallback, commit rollback, lease conflict handling,
// path/read hardening, recovery retry/session_log, process merge precedence,
// ledger cleanup and immutable outcome rendering.
package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
)

func TestOutcomeStoreRejectsUnsafePathsAndBounds(t *testing.T) {
	root := t.TempDir()
	store := openOutcomeStore(root, "sess-safe")
	defer store.Close()

	bad := &SubAgentOutcome{OutcomeID: "../../escape", ParentSessionID: "sess-safe", Status: OutcomeStatusDone}
	if _, err := store.PutPending(bad); err == nil {
		t.Fatal("PutPending accepted a traversal outcome id")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(root), "escape.json")); !os.IsNotExist(err) {
		t.Fatalf("traversal file was created outside the store: %v", err)
	}

	// A symlink in pending is not a valid existing pending outcome.
	id := "out-" + strings.Repeat("a", 32)
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(store.pendingDir, id+".json")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PutPending(&SubAgentOutcome{OutcomeID: id, ParentSessionID: "sess-safe", Status: OutcomeStatusDone}); err == nil {
		t.Fatal("PutPending accepted a symlink pending target")
	}

	// Oversized records are refused by Get and tolerated/skipped by recovery.
	bigID := "out-" + strings.Repeat("b", 32)
	if err := os.WriteFile(filepath.Join(store.pendingDir, bigID+".json"), bytes.Repeat([]byte("x"), int(MaxOutcomeJSONBytes)+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.Get(bigID); ok {
		t.Fatal("Get accepted an oversized outcome file")
	}
	// Invalid pending entries are not silently ignored: recovery keeps an
	// explicit error so it retries/records instead of marking complete.
	if got, err := store.LoadPendingWithError(); err == nil {
		t.Fatalf("LoadPendingWithError = %v, want explicit error for invalid pending entry", got)
	} else {
		for _, o := range got {
			if o != nil && o.OutcomeID == bigID {
				t.Fatal("recovery loaded an oversized outcome file")
			}
		}
	}

	// Invalid IDs in Commit cannot touch files outside the store.
	victim := filepath.Join(t.TempDir(), "victim.json")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Commit([]string{"../../victim"}); err == nil {
		t.Fatal("Commit accepted a traversal id")
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("Commit removed outside file: %v", err)
	}

	// Quota: a single pending file at the byte cap rejects new writes.
	quotaFile := filepath.Join(store.pendingDir, "out-"+strings.Repeat("c", 32)+".json")
	f, err := os.Create(quotaFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(outcomeInboxMaxBytes); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PutPending(&SubAgentOutcome{OutcomeID: "out-" + strings.Repeat("d", 32), ParentSessionID: "sess-safe", Status: OutcomeStatusDone}); !errors.Is(err, ErrOutcomeInboxFull) {
		t.Fatalf("PutPending quota error = %v, want ErrOutcomeInboxFull", err)
	}
}

func TestOutcomeStoreRetentionAndTentativeCleanup(t *testing.T) {
	root := t.TempDir()
	store := openOutcomeStore(root, "sess-ret")
	id := newOutcomeID()
	o := &SubAgentOutcome{OutcomeID: id, ParentSessionID: "sess-ret", Status: OutcomeStatusDone, FinishedAt: time.Now()}
	if _, err := store.PutPending(o); err != nil {
		t.Fatalf("PutPending: %v", err)
	}
	if err := store.Commit([]string{id}); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	deliveredPath := filepath.Join(store.deliveredDir, id+".json")
	old := time.Now().Add(-outcomeDeliveredTTL - time.Hour)
	if err := os.Chtimes(deliveredPath, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LoadDeliveredWithError(); err != nil {
		t.Fatalf("LoadDeliveredWithError: %v", err)
	}
	if _, err := os.Stat(deliveredPath); !os.IsNotExist(err) {
		t.Fatalf("expired delivered file was not pruned: %v", err)
	}

	tentativeID := newOutcomeID()
	tentativePath := filepath.Join(store.tentativeDir, tentativeID+".json")
	if err := os.WriteFile(tentativePath, []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tentativePath, old, old); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store2 := openOutcomeStore(root, "sess-ret")
	defer store2.Close()
	if _, err := os.Stat(tentativePath); err != nil {
		t.Fatalf("tentative crash record was discarded before recovery promotion: %v", err)
	}
}

func TestTentativePromotedOnRecovery(t *testing.T) {
	root := t.TempDir()
	parent := "sess-tent-promote"
	jobs1 := NewSubAgentJobs()
	jobs1.SetSessionStoreDir(root)
	store := jobs1.storeForSession(parent)
	id := newOutcomeID()
	res := SubAgentRunResult{
		Text: "crash tentative report", SessionID: "child-tent", Status: OutcomeStatusDone,
		Command: "pigo", ChildPID: 42,
	}
	if err := WriteTentativeOutcome(store.tentativeDir, id, res); err != nil {
		t.Fatalf("WriteTentativeOutcome: %v", err)
	}
	jobs1.Close()

	jobs2 := NewSubAgentJobs()
	defer jobs2.Close()
	jobs2.SetSessionStoreDir(root)
	ctx := agentcore.WithSessionID(context.Background(), parent)
	jobs2.recoverForContext(ctx)
	pendingPath := filepath.Join(root, "state", parent, "pending", id+".json")
	if _, err := os.Stat(pendingPath); err != nil {
		t.Fatalf("tentative outcome was not promoted to pending: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "state", parent, "tentative", id+".json")); !os.IsNotExist(err) {
		t.Fatalf("tentative file remained after promotion: %v", err)
	}
}

func TestDurableFailureFallsBackToMemory(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	root := t.TempDir()
	jobs := NewSubAgentJobs()
	defer jobs.Close()
	jobs.SetSessionStoreDir(root)
	ctx := agentcore.WithSessionID(context.Background(), "sess-fb")
	store := jobs.storeForSession("sess-fb")

	bad := filepath.Join(t.TempDir(), "regular-file")
	if err := os.WriteFile(bad, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	store.pendingDir = bad
	store.mu.Unlock()

	started := make(chan struct{})
	job := jobs.Start("task", "fallback", "p", ctx, func(context.Context, string) (string, string, error) {
		close(started)
		return "fallback report", "child-fb", nil
	})
	<-started
	select {
	case <-job.done:
	case <-time.After(3 * time.Second):
		t.Fatal("job did not finish")
	}
	outcome := job.Outcome()
	if outcome == nil || outcome.Durable || outcome.PersistError == "" {
		t.Fatalf("outcome = %+v, want Durable=false with PersistError", outcome)
	}
	batch := jobs.ReserveFollowUpMessagesNow(ctx, nil)
	if batch == nil || len(batch.Messages) != 1 {
		t.Fatalf("memory fallback reserve = %+v, want one deliverable message", batch)
	}
	batch.Release()
}

func TestOnMessagesPersistedCommitFailureRevertsState(t *testing.T) {
	root := t.TempDir()
	jobs := NewSubAgentJobs()
	defer jobs.Close()
	jobs.SetSessionStoreDir(root)
	ctx := agentcore.WithSessionID(context.Background(), "sess-cf")
	id := newOutcomeID()
	o := &SubAgentOutcome{OutcomeID: id, ParentSessionID: "sess-cf", Status: OutcomeStatusDone, Report: "ok", FinishedAt: time.Now()}
	jobs.recordOutcome(ctx, o)
	if _, err := jobs.ReserveOutcomes([]string{id}, "run-cf", "call-cf"); err != nil {
		t.Fatalf("ReserveOutcomes: %v", err)
	}
	store := jobs.storeForSession("sess-cf")
	badDelivered := filepath.Join(t.TempDir(), "delivered-is-a-file")
	if err := os.WriteFile(badDelivered, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	store.deliveredDir = badDelivered
	store.mu.Unlock()

	msg := agentcore.UserMessage{
		RoleField:  agentcore.RoleUser,
		Content:    agentcore.ContentList{agentcore.NewTextContent("report")},
		Origin:     agentcore.UserMessageOriginSubAgentReport,
		OutcomeIDs: []string{id},
	}
	jobs.OnMessagesPersisted(ctx, []agentcore.AgentMessage{msg})
	st := jobs.outcomeState(id)
	if st == nil || st.State != "persist_failed" || !st.Suppressed {
		t.Fatalf("state after commit failure = %+v, want persist_failed/suppressed", st)
	}
	if _, err := os.Stat(filepath.Join(store.reservedDir, id+".lease")); !os.IsNotExist(err) {
		t.Fatalf("lease was not released after commit failure: %v", err)
	}
}

func TestReservationHeldFiltersFollowUpAndMarksToolResultError(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	jobs := NewSubAgentJobs()
	defer jobs.Close()
	ctx := agentcore.WithSessionID(context.Background(), "sess-held")
	started := make(chan struct{})
	job := jobs.Start("task", "held", "p", ctx, func(context.Context, string) (string, string, error) {
		close(started)
		return "held report", "child-held", nil
	})
	<-started
	<-job.done
	batch := jobs.ReserveFollowUpMessagesNow(ctx, nil)
	if batch == nil || len(batch.Messages) != 1 {
		t.Fatalf("first reserve = %+v, want one message", batch)
	}
	if second := jobs.ReserveFollowUpMessagesNow(ctx, nil); second != nil {
		t.Fatalf("second reserve while held = %+v, want nil", second)
	}
	if _, err := jobs.ReserveOutcomes([]string{job.Outcome().OutcomeID}, "run-2", "call-2"); !errors.Is(err, ErrOutcomeLeaseHeld) {
		t.Fatalf("ReserveOutcomes error = %v, want ErrOutcomeLeaseHeld", err)
	}
	out := &TaskOutputTool{Jobs: jobs}
	res, err := out.Execute(ctx, "call-read", json.RawMessage(`{"job_id":"`+job.ID()+`"}`), nil)
	if err != nil {
		t.Fatalf("task_output Execute: %v", err)
	}
	if !res.IsError || len(res.OutcomeIDs) != 0 {
		t.Fatalf("held lease result = IsError:%v OutcomeIDs:%v, want explicit error and no unleased IDs", res.IsError, res.OutcomeIDs)
	}
	batch.Release()
}

func TestToolResultLedgerCleanup(t *testing.T) {
	jobs := NewSubAgentJobs()
	defer jobs.Close()
	ctx := context.Background()
	id := newOutcomeID()
	jobs.recordOutcome(ctx, &SubAgentOutcome{OutcomeID: id, Status: OutcomeStatusDone, Report: "r", FinishedAt: time.Now()})
	if _, err := jobs.ReserveOutcomes([]string{id}, "run", "call-ledger"); err != nil {
		t.Fatalf("ReserveOutcomes: %v", err)
	}
	jobs.OnToolResultsAppended(ctx, []agentcore.ToolResultMessage{{ToolCallID: "call-ledger", OutcomeIDs: []string{id}}})
	jobs.mu.Lock()
	_, exists := jobs.toolLedger["call-ledger"]
	jobs.mu.Unlock()
	if exists {
		t.Fatal("toolLedger retained an appended result")
	}

	id2 := newOutcomeID()
	jobs.recordOutcome(ctx, &SubAgentOutcome{OutcomeID: id2, Status: OutcomeStatusDone, Report: "r2", FinishedAt: time.Now()})
	if _, err := jobs.ReserveOutcomes([]string{id2}, "run", "call-discard"); err != nil {
		t.Fatalf("ReserveOutcomes2: %v", err)
	}
	jobs.OnToolResultsDiscarded(ctx, []agentcore.ToolResultMessage{{ToolCallID: "call-discard", OutcomeIDs: []string{id2}}})
	if st := jobs.outcomeState(id2); st == nil || st.State != "pending" {
		t.Fatalf("discarded outcome state = %+v, want pending", st)
	}
}

func TestProcessTimeoutKeepsParentStatusAndChildCauses(t *testing.T) {
	call := func(ctx context.Context, _ SubAgentProcessConfig, p SubAgentRunParams) (SubAgentRunResult, error) {
		<-ctx.Done()
		return SubAgentRunResult{
			Text: "partial report", PartialText: "partial report", SessionID: "child-to",
			Status: OutcomeStatusFailed, ErrorClass: "provider", ErrorMessage: "child failed",
			ErrorCauses: []ErrorCause{{Class: "provider", Message: "inner cause"}},
			StderrTail:  "stderr tail",
		}, ctx.Err()
	}
	tool, jobs, ctx := newProcessV2Tool(t, call, 25*time.Millisecond)
	defer jobs.Close()
	_, err := tool.Execute(ctx, "call-to", json.RawMessage(`{"description":"timeout","prompt":"go","mode":"sync"}`), nil)
	if err == nil {
		t.Fatal("timeout Execute returned nil error")
	}
	var tf *subAgentToolFailure
	if !errors.As(err, &tf) {
		t.Fatalf("error %T is not *subAgentToolFailure", err)
	}
	outcome, ok := tf.result.Details.(*SubAgentOutcome)
	if !ok || outcome == nil {
		t.Fatalf("failure details = %T, want *SubAgentOutcome", tf.result.Details)
	}
	if outcome.Status != OutcomeStatusTimeout || outcome.ErrorClass != "timeout" {
		t.Fatalf("timeout outcome status/class = %q/%q, want timeout/timeout", outcome.Status, outcome.ErrorClass)
	}
	if len(outcome.ErrorCauses) == 0 || outcome.ErrorCauses[0].Message != "inner cause" {
		t.Fatalf("error causes = %+v, want child cause first", outcome.ErrorCauses)
	}
	if outcome.Report != "partial report" || outcome.ChildSessionID != "child-to" {
		t.Fatalf("partial/session lost: report=%q session=%q", outcome.Report, outcome.ChildSessionID)
	}
}

func TestRecoveryRetryAndSessionLogJobID(t *testing.T) {
	root := t.TempDir()
	ctx := agentcore.WithSessionID(context.Background(), "sess-rec")
	jobs1 := NewSubAgentJobs()
	jobs1.SetSessionStoreDir(root)
	job := jobs1.Start("task", "recover", "p", ctx, func(context.Context, string) (string, string, error) {
		return "recovered report", "child-rec", nil
	})
	<-job.done
	jobID := job.ID()
	jobs1.Close()

	jobs2 := NewSubAgentJobs()
	defer jobs2.Close()
	jobs2.SetSessionStoreDir(root)
	store := jobs2.storeForSession("sess-rec")
	bad := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(bad, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	original := store.pendingDir
	store.mu.Lock()
	store.pendingDir = bad
	store.mu.Unlock()
	jobs2.recoverForContext(ctx)
	jobs2.storeMu.Lock()
	recoveredTooEarly := jobs2.recovered["sess-rec"]
	jobs2.storeMu.Unlock()
	if recoveredTooEarly {
		t.Fatal("recovery marked complete after a transient read failure")
	}
	store.mu.Lock()
	store.pendingDir = original
	store.mu.Unlock()
	// Direct session_log(job_id) must trigger recovery itself (no prior
	// task_output/GetForContext preload).
	tool := &SessionLogTool{Jobs: jobs2, SessionDir: root}
	pend, perr := store.LoadPendingWithError()
	t.Logf("DEBUG load pending=%d err=%v jobs=%d recovered=%v", len(pend), perr, len(jobs2.jobs), jobs2.recovered)
	child, err := tool.resolveJobChildSession(ctx, jobID)
	jobs2.mu.Lock()
	t.Logf("DEBUG after resolve jobs=%d recovered=%v err=%v", len(jobs2.jobs), jobs2.recovered, err)
	for id := range jobs2.jobs {
		t.Logf("DEBUG job %q", id)
	}
	jobs2.mu.Unlock()
	if err != nil || child != "child-rec" {
		t.Fatalf("direct resolveJobChildSession = (%q, %v), want child-rec", child, err)
	}
}

func TestOutcomeFormattingDoesNotMutatePublishedOutcome(t *testing.T) {
	raw := strings.Repeat("x", MaxOutcomeReportBytes+100)
	o := &SubAgentOutcome{
		Agent: "task", Status: OutcomeStatusDone, Report: raw,
		ReportBytes: int64(len(raw)), ReportTruncated: true,
	}
	text := formatSubAgentOutcome(o)
	if len(o.Report) != len(raw) || o.ReportBytes != int64(len(raw)) || !o.ReportTruncated {
		t.Fatalf("formatting mutated outcome: len=%d bytes=%d truncated=%v", len(o.Report), o.ReportBytes, o.ReportTruncated)
	}
	if !strings.Contains(text, "report truncated at") || !strings.Contains(text, " of 262244 bytes") {
		t.Fatalf("format text missing original truncation bytes: %q", text[max(0, len(text)-120):])
	}
}

func TestSubAgentToolCopyAuthorizeFromSharesCell(t *testing.T) {
	src := NewSubAgentTool(SubAgentSpec{Name: "task"})
	dst := NewSubAgentTool(SubAgentSpec{Name: "task"})
	dst.CopyAuthorizeFrom(src)
	if src.authorize == nil || dst.authorize != src.authorize {
		t.Fatal("CopyAuthorizeFrom did not share the authorize cell")
	}
	called := false
	src.SetAuthorize(func(context.Context, agentcore.AgentToolCall, agentcore.AgentTool) *agentcore.BeforeToolCallDecision {
		called = true
		return nil
	})
	fn := dst.authorize.get()
	if fn == nil {
		t.Fatal("copied tool did not observe the installed authorize gate")
	}
	_ = fn(context.Background(), agentcore.AgentToolCall{}, nil)
	if !called {
		t.Fatal("shared authorize gate was not invoked")
	}
}
