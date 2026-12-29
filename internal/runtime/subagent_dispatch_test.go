// This file implements tests for subagent dispatch reliability: retry opt-out,
// live visibility while a foreground child is still blocked, and structured
// detailed terminal outcomes.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/provider"
)

func TestSubAgentToolsOptOutOfRetry(t *testing.T) {
	if (&SubAgentTool{}).Retryable() {
		t.Fatal("SubAgentTool must not be retried by the executor")
	}
	if (&TaskOutputTool{}).Retryable() {
		t.Fatal("TaskOutputTool must not be retried by the executor")
	}
}

func TestSubAgentFailureReturnsStructuredOutcome(t *testing.T) {
	partial := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}
	withText := partial
	withText.Content = agentcore.ContentList{agentcore.NewTextContent("child exploded")}
	final := withText
	final.StopReason = agentcore.StopReasonError
	child := &fauxProvider{
		name:   "faux-child",
		models: []provider.Model{{Provider: "faux-child", ID: "child"}},
		turns: []fauxTurn{{
			provider.StreamStartEvent{Partial: partial},
			provider.StreamTextEvent{Partial: withText},
			provider.StreamDoneEvent{Message: final},
		}},
	}
	tool := NewTaskTool(func() RunConfig {
		return newRunCfg(provider.StreamFnFromProvider(child))
	}, nil, nil)
	ctx := agentcore.WithSessionID(context.Background(), "parent-session")
	_, err := tool.Execute(ctx, "call-1", json.RawMessage(`{"description":"go","prompt":"go","mode":"sync"}`), nil)
	if err == nil {
		t.Fatal("expected a tool error for a failed child")
	}
	var tf agentcore.ToolFailure
	if !errors.As(err, &tf) {
		t.Fatalf("error %T must implement agentcore.ToolFailure", err)
	}
	res := tf.ToolResult()
	if !res.IsError {
		t.Fatal("structured failure result must set IsError")
	}
	outcome, ok := res.Details.(*SubAgentOutcome)
	if !ok || outcome == nil {
		t.Fatalf("Details = %T, want *SubAgentOutcome", res.Details)
	}
	if outcome.Status != OutcomeStatusFailed || outcome.ErrorClass == "" {
		t.Fatalf("outcome status/class = %q/%q, want failed/non-empty", outcome.Status, outcome.ErrorClass)
	}
	if !strings.HasPrefix(outcome.OutcomeID, "out-") {
		t.Fatalf("OutcomeID = %q, want out- prefix", outcome.OutcomeID)
	}
	if outcome.ChildSessionID == "" {
		t.Fatal("outcome must carry the child session id")
	}
	if len(res.OutcomeIDs) != 1 || res.OutcomeIDs[0] != outcome.OutcomeID {
		t.Fatalf("OutcomeIDs = %v, want [%s]", res.OutcomeIDs, outcome.OutcomeID)
	}
	text := agentcore.ContentToText(res.Content)
	for _, want := range []string{"sub-agent \"task\" failed", "child exploded", "outcome_id: " + outcome.OutcomeID, "child_session_id: " + outcome.ChildSessionID, "partial_report:"} {
		if !strings.Contains(text, want) {
			t.Errorf("failure text missing %q:\n%s", want, text)
		}
	}
	if !strings.Contains(err.Error(), "child exploded") {
		t.Errorf("returned error should keep the child diagnostic, got %v", err)
	}
}

func TestSubAgentForegroundRunVisibleWhileBlocked(t *testing.T) {
	jobs := NewSubAgentJobs()
	started := make(chan struct{})
	release := make(chan struct{})
	stream := func(ctx context.Context, _ string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		s := provider.NewAssistantMessageEventStream(0)
		go func() {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
			msg := agentcore.AssistantMessage{
				RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn,
				Content: agentcore.ContentList{agentcore.NewTextContent("done")},
			}
			_ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg})
			s.Close()
		}()
		return s, nil
	}
	tool := NewTaskTool(func() RunConfig {
		reg := agenttool.NewToolRegistry()
		return RunConfig{
			LoopConfig: LoopConfig{Model: "fake", Stream: stream},
			Batch:      agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: reg}},
		}
	}, nil, jobs)
	done := make(chan error, 1)
	go func() {
		_, err := tool.Execute(context.Background(), "call-visible", json.RawMessage(`{"description":"long work","prompt":"work","mode":"sync"}`), nil)
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("child stream did not start")
	}

	// The foreground child has a live row from dispatch: both /jobs' active-run
	// projection and the status-bar LiveSnapshot must show it while the parent
	// tool call is blocked.
	deadline := time.Now().Add(2 * time.Second)
	for {
		runs := jobs.ActiveRuns()
		found := false
		for _, r := range runs {
			if r.ID == "call-visible" && r.Agent == "task" && r.Mode == SubAgentModeSync {
				found = true
			}
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("active runs = %+v, want call-visible", runs)
		}
		time.Sleep(5 * time.Millisecond)
	}
	var snapshot []agentcore.SubAgentProgressEvent
	deadline = time.Now().Add(2 * time.Second)
	for {
		snapshot = jobs.LiveSnapshot()
		visible := false
		for _, ev := range snapshot {
			if ev.ToolCallID == "call-visible" {
				visible = true
			}
		}
		if visible {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("LiveSnapshot = %+v, want call-visible", snapshot)
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Execute did not return after release")
	}
	// Once the child settles, no stale foreground run remains.
	deadline = time.Now().Add(2 * time.Second)
	for {
		visible := false
		for _, r := range jobs.ActiveRuns() {
			if r.ID == "call-visible" {
				visible = true
			}
		}
		if !visible {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("active run leaked after settle: %+v", jobs.ActiveRuns())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSubAgentRetryPolicyStopsExecutorRetry(t *testing.T) {
	var attempts atomic.Int32
	tool := &countingTaskTool{SubAgentTool: NewTaskTool(func() RunConfig { return RunConfig{} }, nil, NewSubAgentJobs()), attempts: &attempts}
	reg := agenttool.NewToolRegistry()
	if err := reg.Register(tool); err != nil {
		t.Fatalf("register: %v", err)
	}
	cfg := agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: reg}}
	msgs, _ := agenttool.ExecuteToolCalls(context.Background(), cfg, []agentcore.AgentToolCall{{ID: "1", Name: "task", Arguments: json.RawMessage(`{"description":"go","prompt":"go","mode":"sync"}`)}}, nil)
	if len(msgs) != 1 || !msgs[0].IsError {
		t.Fatalf("expected one error result, got %+v", msgs)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1 (no executor retry)", got)
	}
}

type countingTaskTool struct {
	*SubAgentTool
	attempts *atomic.Int32
}

func (c *countingTaskTool) Name() string        { return "task" }
func (c *countingTaskTool) Description() string { return "task" }
func (c *countingTaskTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object"}`)
}
func (c *countingTaskTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}
func (c *countingTaskTool) Execute(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	c.attempts.Add(1)
	return agentcore.AgentToolResult{}, context.DeadlineExceeded
}

func (c *countingTaskTool) Retryable() bool { return c.SubAgentTool.Retryable() }
