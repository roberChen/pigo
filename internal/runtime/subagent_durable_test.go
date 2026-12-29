// This file implements tests for durable outcome storage, leases, commit-after-
// persistence, persistence failure suppression and restart recovery/dedupe.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/session"
)

func TestDurableOutcomeDeliveryCommitAndFailure(t *testing.T) {
	root := t.TempDir()
	child := newGatedProvider("durable report")
	tool, jobs, ctx := backgroundTool(t, child)
	jobs.SetSessionStoreDir(root)
	res, err := tool.Execute(ctx, "call-1", json.RawMessage(`{"description":"durable","prompt":"work","mode":"async"}`), nil)
	if err != nil || res.Details == nil {
		t.Fatalf("Execute = (%+v, %v), want async launch", res, err)
	}
	<-child.started
	close(child.release)
	job := mustJob(t, jobs, "job-1")
	select {
	case <-job.done:
	case <-time.After(3 * time.Second):
		t.Fatal("job did not finish")
	}
	outcome := job.Outcome()
	if outcome == nil || !outcome.Durable || outcome.PersistError != "" {
		t.Fatalf("outcome = %+v, want durable terminal outcome", outcome)
	}
	pendingPath := filepath.Join(root, "state", "parent-session-bg", "pending", outcome.OutcomeID+".json")
	if _, err := os.Stat(pendingPath); err != nil {
		t.Fatalf("pending outcome file missing: %v", err)
	}
	batch := jobs.ReserveFollowUpMessagesNow(ctx, nil)
	if batch == nil || len(batch.Messages) != 1 || len(batch.Leases) != 1 {
		t.Fatalf("first reserve = %+v, want one message and lease", batch)
	}
	msg := batch.Messages[0].(agentcore.UserMessage)
	if len(msg.OutcomeIDs) != 1 || msg.OutcomeIDs[0] != outcome.OutcomeID {
		t.Fatalf("follow-up OutcomeIDs = %v, want [%s]", msg.OutcomeIDs, outcome.OutcomeID)
	}
	if second := jobs.ReserveFollowUpMessagesNow(ctx, nil); second != nil {
		t.Fatalf("second reserve while leased = %+v, want nil", second)
	}
	batch.Appended()
	jobs.OnMessagesPersistenceFailed(ctx, batch.Messages, errors.New("disk full"))
	if retry := jobs.ReserveFollowUpMessagesNow(ctx, nil); retry != nil {
		t.Fatalf("persist_failed outcome re-reserved in-process: %+v", retry)
	}
	if _, err := os.Stat(pendingPath); err != nil {
		t.Fatalf("durable pending must remain after persist failure: %v", err)
	}
	// A later successful persistence of the exact messages commits the outcome.
	jobs.OnMessagesPersisted(ctx, batch.Messages)
	if _, err := os.Stat(pendingPath); !os.IsNotExist(err) {
		t.Fatalf("pending still exists after commit: %v", err)
	}
	deliveredPath := filepath.Join(root, "state", "parent-session-bg", "delivered", outcome.OutcomeID+".json")
	if _, err := os.Stat(deliveredPath); err != nil {
		t.Fatalf("delivered outcome missing: %v", err)
	}
	if retry := jobs.ReserveFollowUpMessagesNow(ctx, nil); retry != nil {
		t.Fatalf("delivered outcome re-offered: %+v", retry)
	}
	out := &TaskOutputTool{Jobs: jobs}
	if _, err := out.Execute(ctx, "read-1", json.RawMessage(`{"job_id":"job-1"}`), nil); err != nil {
		t.Fatalf("task_output re-read delivered job: %v", err)
	}
}

func TestDurableRecoveryAndSessionHistoryDedupe(t *testing.T) {
	root := t.TempDir()
	ctx := agentcore.WithSessionID(context.Background(), "sess-recover")
	jobs1 := NewSubAgentJobs()
	jobs1.SetSessionStoreDir(root)
	started := make(chan struct{})
	job := jobs1.Start("task", "recover", "prompt", ctx, func(context.Context, string) (string, string, error) {
		close(started)
		return "recovered report", "child-1", nil
	})
	<-started
	<-job.done
	outcome := job.Outcome()
	if outcome == nil || outcome.OutcomeID == "" {
		t.Fatal("missing terminal outcome")
	}

	// A fresh registry (a new process) recovers the pending outcome and offers
	// it to the origin session only.
	jobs2 := NewSubAgentJobs()
	jobs2.SetSessionStoreDir(root)
	batch := jobs2.ReserveFollowUpMessagesNow(ctx, nil)
	if batch == nil || len(batch.Messages) != 1 {
		t.Fatalf("recovered reserve = %+v, want one message", batch)
	}
	other := agentcore.WithSessionID(context.Background(), "other-session")
	if got := jobs2.ReserveFollowUpMessagesNow(other, nil); got != nil {
		t.Fatalf("other session received recovered outcome: %+v", got)
	}

	// Simulate a crash after the parent session file already contains the
	// OutcomeID: a third registry must commit it instead of delivering again.
	st, err := session.NewStore(root)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	now := time.Now().UTC()
	hdr := session.SessionHeader{Version: session.SchemaVersion, ID: "sess-recover", CreatedAt: now, UpdatedAt: now}
	msgs := agentcore.MessageList{agentcore.UserMessage{
		RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("history")},
		Origin: agentcore.UserMessageOriginSubAgentReport, OutcomeIDs: []string{outcome.OutcomeID},
	}}
	if err := st.Save(hdr, msgs); err != nil {
		t.Fatalf("Save session history: %v", err)
	}
	jobs3 := NewSubAgentJobs()
	jobs3.SetSessionStoreDir(root)
	if got := jobs3.ReserveFollowUpMessagesNow(ctx, nil); got != nil {
		t.Fatalf("history OutcomeID was re-delivered: %+v", got)
	}
	delivered := filepath.Join(root, "state", "sess-recover", "delivered", outcome.OutcomeID+".json")
	if _, err := os.Stat(delivered); err != nil {
		t.Fatalf("dedupe did not commit delivered outcome: %v", err)
	}
}

func TestDurableSyncOutcomeReserveAndAck(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	root := t.TempDir()
	child := &fauxProvider{name: "faux", models: []provider.Model{{Provider: "faux", ID: "m"}}, turns: []fauxTurn{textTurn("sync report")}}
	jobs := NewSubAgentJobs()
	jobs.SetSessionStoreDir(root)
	tool := NewTaskTool(func() RunConfig {
		return RunConfig{
			LoopConfig: LoopConfig{Model: "m", Stream: provider.StreamFnFromProvider(child)},
			Batch:      agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: agenttool.NewToolRegistry()}},
		}
	}, nil, jobs)
	ctx := agentcore.WithSessionID(context.Background(), "sess-sync")
	res, err := tool.Execute(ctx, "call-sync", json.RawMessage(`{"prompt":"work","mode":"sync"}`), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(res.OutcomeIDs) != 1 {
		t.Fatalf("OutcomeIDs = %v, want one", res.OutcomeIDs)
	}
	id := res.OutcomeIDs[0]
	if _, err := os.Stat(filepath.Join(root, "state", "sess-sync", "pending", id+".json")); err != nil {
		t.Fatalf("sync pending outcome missing: %v", err)
	}
	tr := agentcore.ToolResultMessage{ToolCallID: "call-sync", ToolName: "task", OutcomeIDs: []string{id}}
	jobs.OnToolResultsAppended(ctx, []agentcore.ToolResultMessage{tr})
	jobs.OnMessagesPersisted(ctx, []agentcore.AgentMessage{tr})
	if _, err := os.Stat(filepath.Join(root, "state", "sess-sync", "delivered", id+".json")); err != nil {
		t.Fatalf("sync outcome not committed after persistence: %v", err)
	}
}
