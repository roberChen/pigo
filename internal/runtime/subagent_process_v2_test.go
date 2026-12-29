// This file implements tests for process isolation RPC v2 params/results,
// structured failures, timeout classification, redaction and process metadata.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/provider"
)

func newProcessV2Tool(t *testing.T, call func(context.Context, SubAgentProcessConfig, SubAgentRunParams) (SubAgentRunResult, error), timeout time.Duration) (*SubAgentTool, *SubAgentJobs, context.Context) {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	jobs := NewSubAgentJobs()
	jobs.SetSessionStoreDir(t.TempDir())
	spec := SubAgentSpec{
		Name: "proc", Description: "process child", Isolation: SubAgentIsolationProcess,
		Process: SubAgentProcessConfig{Model: "child-model"}, Timeout: timeout, Jobs: jobs,
	}
	tool := NewSubAgentTool(spec)
	tool.processCall = call
	ctx := agentcore.WithSessionID(context.Background(), "parent-process-v2")
	return tool, jobs, ctx
}

func TestProcessRPCv2ParamsAndOutcomeMerge(t *testing.T) {
	var got SubAgentRunParams
	exit := 0
	call := func(_ context.Context, _ SubAgentProcessConfig, p SubAgentRunParams) (SubAgentRunResult, error) {
		got = p
		return SubAgentRunResult{
			Text: "process report", SessionID: "child-proc-1", Status: OutcomeStatusDone,
			Command: "fake-pigo", ChildPID: 4242, ExitCode: &exit,
			StderrTail: "Authorization: Bearer SUPERSECRETTOKEN",
			LogDir:     "/tmp/child-logs", LogPath: "/tmp/child-logs/part-1.jsonl",
		}, nil
	}
	tool, _, ctx := newProcessV2Tool(t, call, 5*time.Second)
	res, err := tool.Execute(ctx, "call-proc", json.RawMessage(`{"description":"proc task","prompt":"go","mode":"sync"}`), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got.RPCVersion != 2 || got.OutcomeID == "" || got.ToolCallID != "call-proc" || got.ParentSessionID != "parent-process-v2" || got.ParentSession != "parent-process-v2" {
		t.Fatalf("v2 params = %+v", got)
	}
	if got.ScopeKind != SubAgentScopeSession || got.ScopeToken == "" || got.TimeoutMS != 5000 || got.Correlation != "call-proc" {
		t.Fatalf("scope/timeout/correlation params = %+v", got)
	}
	if got.TentativeDir == "" || got.InboxDir == "" || got.SessionDir == "" || len(got.AllowedRoots) == 0 {
		t.Fatalf("durable/process dirs or allowed roots missing: %+v", got)
	}
	if len(res.OutcomeIDs) != 1 {
		t.Fatalf("OutcomeIDs = %v, want one", res.OutcomeIDs)
	}
	outcome, ok := res.Details.(map[string]any)["outcome"].(*SubAgentOutcome)
	if !ok || outcome == nil {
		t.Fatalf("details outcome = %T, want *SubAgentOutcome", res.Details)
	}
	// Parent-resolved command metadata wins over any child-supplied field.
	wantCommand := resolveProcessCommand(SubAgentProcessConfig{Model: "child-model"})
	if outcome.ChildPID != 4242 || outcome.Command != wantCommand || outcome.ExitCode == nil || *outcome.ExitCode != 0 {
		t.Errorf("process metadata not merged (command=%q want %q): %+v", outcome.Command, wantCommand, outcome)
	}
	if outcome.ChildSessionID != "child-proc-1" || outcome.LogDir != "/tmp/child-logs" || outcome.LogPath != "/tmp/child-logs/part-1.jsonl" {
		t.Errorf("child/log metadata not merged: %+v", outcome)
	}
	if outcome.OutcomeID != got.OutcomeID {
		t.Errorf("outcome id = %q, want launch/request id %q", outcome.OutcomeID, got.OutcomeID)
	}
	if strings.Contains(outcome.StderrTail, "SUPERSECRETTOKEN") || !strings.Contains(outcome.StderrTail, "REDACTED") {
		t.Errorf("stderr tail was not redacted: %q", outcome.StderrTail)
	}
}

func TestProcessRPCv2StructuredFailureAndTimeout(t *testing.T) {
	t.Run("process failure keeps partial/session/stderr", func(t *testing.T) {
		call := func(context.Context, SubAgentProcessConfig, SubAgentRunParams) (SubAgentRunResult, error) {
			return SubAgentRunResult{
				Text: "partial report", PartialText: "partial report", SessionID: "child-proc-2",
				Status: OutcomeStatusFailed, ErrorClass: "process", StopReason: "error",
				ErrorMessage: "child failed", Command: "fake-pigo", ChildPID: 777,
				StderrTail: "sk-abcdefghijklmnopqrstuvwxyz",
			}, fmt.Errorf("%w: exit status 2", ErrProcessExited)
		}
		tool, _, ctx := newProcessV2Tool(t, call, 5*time.Second)
		_, err := tool.Execute(ctx, "call-fail", json.RawMessage(`{"prompt":"go","mode":"sync"}`), nil)
		if err == nil {
			t.Fatal("expected failure error")
		}
		var tf agentcore.ToolFailure
		if !errors.As(err, &tf) {
			t.Fatalf("error %T must implement ToolFailure", err)
		}
		res := tf.ToolResult()
		outcome, ok := res.Details.(*SubAgentOutcome)
		if !ok || outcome == nil {
			t.Fatalf("details = %T, want *SubAgentOutcome", res.Details)
		}
		if outcome.Status != OutcomeStatusFailed || outcome.ErrorClass != "process" || outcome.ErrorMessage != "child failed" {
			t.Errorf("outcome = %+v", outcome)
		}
		if outcome.Report != "partial report" || outcome.ChildSessionID != "child-proc-2" || outcome.ChildPID != 777 {
			t.Errorf("failure lost partial/session/process fields: %+v", outcome)
		}
		if strings.Contains(outcome.StderrTail, "sk-abcdefghijklmnopqrstuvwxyz") || !strings.Contains(outcome.StderrTail, "REDACTED") {
			t.Errorf("stderr tail not redacted: %q", outcome.StderrTail)
		}
		if len(res.OutcomeIDs) != 1 || res.OutcomeIDs[0] != outcome.OutcomeID {
			t.Errorf("OutcomeIDs = %v, want [%s]", res.OutcomeIDs, outcome.OutcomeID)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		call := func(ctx context.Context, _ SubAgentProcessConfig, _ SubAgentRunParams) (SubAgentRunResult, error) {
			<-ctx.Done()
			return SubAgentRunResult{Command: "fake-pigo", ChildPID: 99, Status: OutcomeStatusTimeout}, ctx.Err()
		}
		tool, _, ctx := newProcessV2Tool(t, call, 20*time.Millisecond)
		_, err := tool.Execute(ctx, "call-timeout", json.RawMessage(`{"prompt":"go","mode":"sync"}`), nil)
		if err == nil {
			t.Fatal("expected timeout error")
		}
		var tf agentcore.ToolFailure
		if !errors.As(err, &tf) {
			t.Fatalf("error %T must implement ToolFailure", err)
		}
		outcome := tf.ToolResult().Details.(*SubAgentOutcome)
		if outcome.Status != OutcomeStatusTimeout || outcome.ErrorClass != "timeout" {
			t.Errorf("timeout outcome = %+v", outcome)
		}
		if outcome.ChildPID != 99 {
			t.Errorf("child pid = %d, want 99", outcome.ChildPID)
		}
	})
}

func TestRunSubAgentOncePersistedFailureResult(t *testing.T) {
	bad := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonError,
		ErrorMessage: "provider exploded", Content: agentcore.ContentList{agentcore.NewTextContent("provider exploded")}}
	p := &fauxProvider{name: "faux", models: []provider.Model{{Provider: "faux", ID: "m"}}, turns: []fauxTurn{{
		provider.StreamStartEvent{Partial: agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}},
		provider.StreamTextEvent{Partial: bad},
		provider.StreamDoneEvent{Message: bad},
	}}}
	runCfg := RunConfig{
		LoopConfig: LoopConfig{Model: "m", Stream: provider.StreamFnFromProvider(p)},
		Batch:      agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: agenttool.NewToolRegistry()}},
	}
	res, err := RunSubAgentOncePersisted(context.Background(), "sys", "go", nil, runCfg, SubAgentSessionRun{AgentName: "proc"})
	if err == nil {
		t.Fatal("expected child failure error")
	}
	if res.Status != OutcomeStatusFailed || res.StopReason != agentcore.StopReasonError || !strings.Contains(res.Text, "provider exploded") {
		t.Fatalf("failure result = %+v", res)
	}
	if res.PartialText == "" || res.ReportBytes == 0 || res.ErrorMessage == "" {
		t.Fatalf("failure result missing partial/bytes/error: %+v", res)
	}
}
