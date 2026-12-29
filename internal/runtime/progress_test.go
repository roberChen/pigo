package runtime

// Tests for sub-agent progress reporting (US-005, #455): a dispatched task's
// child tool-execution / turn boundaries are translated into
// SubAgentProgressEvent and surfaced through the run-level emitter the parent
// loop injects into ctx (WithProgressEmitter). The parent tool-call id must ride
// on the event, the activity must map from the child event, and a nil emitter
// (the tool called outside a loop, e.g. a direct unit test) must be a silent
// no-op rather than a panic. The child loop is driven through the faux provider
// seam; only the provider boundary is faked.

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/provider"
)

// TestActivityOf pins the child-event → activity mapping (D-8 / §5.3): tool
// starts map to their display verb, a turn start maps to "Thinking", and
// everything else maps to "" (no emission).
func TestActivityOf(t *testing.T) {
	cases := []struct {
		ev   agentcore.AgentEvent
		want string
	}{
		{agentcore.ToolExecutionStartEvent{ToolName: "read"}, "Reading"},
		{agentcore.ToolExecutionStartEvent{ToolName: "edit"}, "Editing"},
		{agentcore.ToolExecutionStartEvent{ToolName: "write"}, "Editing"},
		{agentcore.ToolExecutionStartEvent{ToolName: "bash"}, "Running bash"},
		{agentcore.ToolExecutionStartEvent{ToolName: "grep"}, "Searching"},
		{agentcore.ToolExecutionStartEvent{ToolName: "find"}, "Searching"},
		{agentcore.ToolExecutionStartEvent{ToolName: "ls"}, "Searching"},
		{agentcore.ToolExecutionStartEvent{ToolName: "webfetch"}, "Fetching"},
		{agentcore.ToolExecutionStartEvent{ToolName: "todo"}, ""},
		{agentcore.TurnStartEvent{}, "Thinking"},
		{agentcore.ToolExecutionEndEvent{ToolName: "read"}, ""},
		{agentcore.MessageStartEvent{}, ""},
	}
	for _, c := range cases {
		if got := activityOf(c.ev); got != c.want {
			t.Errorf("activityOf(%T{%v}) = %q, want %q", c.ev, c.ev, got, c.want)
		}
	}
}

// TestTaskEmitsSubAgentProgress verifies a child that executes a tool triggers a
// SubAgentProgressEvent carrying the parent task's tool-call id and the mapped
// activity ("Reading" for a child "read" tool), plus the "Thinking" boundary at
// each turn start.
func TestTaskEmitsSubAgentProgress(t *testing.T) {
	// A child tool named "read" so its ToolExecutionStart maps to "Reading".
	readTool := execTool{
		name: "read",
		run: func(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
			return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("file body")}}, nil
		},
	}
	child := &fauxProvider{
		name:   "faux-child",
		models: []provider.Model{{Provider: "faux-child", ID: "child"}},
		turns:  []fauxTurn{toolCallTurn("t1", "read", `{}`), textTurn("child final report")},
	}
	factory := func() RunConfig {
		reg := agenttool.NewToolRegistry()
		_ = reg.Register(readTool)
		return RunConfig{
			LoopConfig: LoopConfig{Model: "child", Stream: provider.StreamFnFromProvider(child)},
			Batch:      agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: reg}},
		}
	}
	tool := NewTaskTool(factory, nil, nil)

	var mu sync.Mutex
	var progress []agentcore.SubAgentProgressEvent
	emit := func(ctx context.Context, ev agentcore.AgentEvent) error {
		if p, ok := ev.(agentcore.SubAgentProgressEvent); ok {
			mu.Lock()
			progress = append(progress, p)
			mu.Unlock()
		}
		return nil
	}
	ctx := agentcore.WithProgressEmitter(context.Background(), emit)

	const parentID = "parent-call-id"
	res, err := tool.Execute(ctx, parentID, json.RawMessage(`{"description":"read the file","prompt":"do the work","mode":"sync"}`), nil)
	if err != nil {
		t.Fatalf("Execute err = %v", err)
	}
	if got := agentcore.ContentToText(res.Content); got != "child final report" {
		t.Errorf("task result = %q, want 'child final report'", got)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(progress) == 0 {
		t.Fatal("expected at least one SubAgentProgressEvent, got none")
	}
	var sawReading bool
	for _, p := range progress {
		if p.ToolCallID != parentID {
			t.Errorf("progress ToolCallID = %q, want %q", p.ToolCallID, parentID)
		}
		if p.Description != "read the file" {
			t.Errorf("progress Description = %q, want 'read the file'", p.Description)
		}
		if p.Activity == "" {
			t.Errorf("progress emitted with empty Activity (should be skipped)")
		}
		if p.Activity == "Reading" {
			sawReading = true
		}
	}
	if !sawReading {
		t.Errorf("expected a 'Reading' activity from the child read tool, got %+v", progress)
	}
	last := progress[len(progress)-1]
	if last.Tokens <= 0 {
		t.Errorf("final child context tokens = %d, want a live estimate", last.Tokens)
	}
	// The chain is user → tool call (with its result merged on) → final text.
	// A separate tool_result row would mean the inspector shows a call and its
	// output as two unrelated lines.
	var sawUser, sawTool, sawText bool
	for _, block := range last.Blocks {
		switch block.Kind {
		case agentcore.SubAgentBlockUser:
			sawUser = block.Detail == "do the work"
		case agentcore.SubAgentBlockToolCall:
			sawTool = block.ToolName == "read" && block.ToolCallID == "t1" &&
				block.Done && block.Result == "file body" && block.Tokens > 0
		case agentcore.SubAgentBlockToolResult:
			t.Errorf("unmerged tool result block in the chain: %+v", block)
		case agentcore.SubAgentBlockText:
			// A text block reports its bounded first-line preview and its cost;
			// the full answer stays in the child transcript.
			sawText = block.Done && block.Tokens > 0 && block.Detail == "child final report"
		}
	}
	if !sawUser || !sawTool || !sawText {
		t.Errorf("final metadata chain = %+v, want user/tool call+result/final text", last.Blocks)
	}
}

// TestTaskNilEmitterNoPanic verifies that when no progress emitter is present in
// ctx (the tool called outside a loop, as in direct unit tests) the child still
// runs, returns its text, and emits no progress — without panicking.
func TestTaskNilEmitterNoPanic(t *testing.T) {
	child := &fauxProvider{
		name:   "faux-child",
		models: []provider.Model{{Provider: "faux-child", ID: "child"}},
		turns:  []fauxTurn{textTurn("child final report")},
	}
	factory := func() RunConfig {
		return RunConfig{
			LoopConfig: LoopConfig{Model: "child", Stream: provider.StreamFnFromProvider(child)},
			Batch:      agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: agenttool.NewToolRegistry()}},
		}
	}
	tool := NewTaskTool(factory, nil, nil)

	// Plain ctx: no WithProgressEmitter, so ProgressEmitterFromContext is nil.
	res, err := tool.Execute(context.Background(), "id", json.RawMessage(`{"description":"go","prompt":"go","mode":"sync"}`), nil)
	if err != nil {
		t.Fatalf("Execute err = %v", err)
	}
	if got := agentcore.ContentToText(res.Content); got != "child final report" {
		t.Errorf("task result = %q, want 'child final report'", got)
	}
}

// TestSubAgentEmitsEndEvent verifies every child run reports a terminal
// SubAgentEndEvent keyed by the same id its progress events used: the parent
// tool-call id for a synchronous child, or the background job id for a
// background child. Without it a status consumer cannot retire a background
// row, because the launching call's tool execution end carries the tool-call id
// and never the job id.
func TestSubAgentEmitsEndEvent(t *testing.T) {
	t.Run("sync", func(t *testing.T) {
		child := &fauxProvider{
			name:   "faux-child",
			models: []provider.Model{{Provider: "faux-child", ID: "child"}},
			turns:  []fauxTurn{textTurn("report")},
		}
		tool := NewTaskTool(func() RunConfig {
			return RunConfig{
				LoopConfig: LoopConfig{Model: "child", Stream: provider.StreamFnFromProvider(child)},
				Batch:      agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: agenttool.NewToolRegistry()}},
			}
		}, nil, nil)

		var mu sync.Mutex
		var ends []agentcore.SubAgentEndEvent
		emit := func(ctx context.Context, ev agentcore.AgentEvent) error {
			if e, ok := ev.(agentcore.SubAgentEndEvent); ok {
				mu.Lock()
				ends = append(ends, e)
				mu.Unlock()
			}
			return nil
		}
		ctx := agentcore.WithProgressEmitter(context.Background(), emit)

		const parentID = "parent-call"
		if _, err := tool.Execute(ctx, parentID, json.RawMessage(`{"description":"work","prompt":"work","mode":"sync"}`), nil); err != nil {
			t.Fatalf("Execute: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(ends) != 1 {
			t.Fatalf("got %d SubAgentEndEvents, want exactly one", len(ends))
		}
		if ends[0].ToolCallID != parentID {
			t.Errorf("end ToolCallID = %q, want the parent tool-call id %q", ends[0].ToolCallID, parentID)
		}
	})

	t.Run("background", func(t *testing.T) {
		child := newGatedProvider("background report")
		tool, jobs, ctx := backgroundTool(t, child)

		var mu sync.Mutex
		var ends, progress []string
		emit := func(ctx context.Context, ev agentcore.AgentEvent) error {
			mu.Lock()
			defer mu.Unlock()
			switch e := ev.(type) {
			case agentcore.SubAgentProgressEvent:
				progress = append(progress, e.ToolCallID)
			case agentcore.SubAgentEndEvent:
				ends = append(ends, e.ToolCallID)
			}
			return nil
		}
		ctx = agentcore.WithProgressEmitter(ctx, emit)

		if _, err := tool.Execute(ctx, "call-bg", json.RawMessage(`{"description":"work","prompt":"work","mode":"async"}`), nil); err != nil {
			t.Fatalf("Execute: %v", err)
		}
		select {
		case <-child.started:
		case <-time.After(2 * time.Second):
			t.Fatal("background child never started")
		}
		close(child.release)
		job := mustJob(t, jobs, "job-1")
		select {
		case <-job.done:
		case <-time.After(2 * time.Second):
			t.Fatal("child did not finish")
		}

		mu.Lock()
		defer mu.Unlock()
		if len(ends) != 1 {
			t.Fatalf("got %d SubAgentEndEvents, want exactly one", len(ends))
		}
		if ends[0] != "job-1" {
			t.Errorf("end ToolCallID = %q, want the job id job-1", ends[0])
		}
		// The whole sub-agent stream must be keyed consistently by the job id, since
		// that is what the panel row was created under.
		for _, id := range progress {
			if id != "job-1" {
				t.Errorf("progress ToolCallID = %q, want job-1", id)
			}
		}
	})
}
