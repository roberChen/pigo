package runtime

// Tests for the generic task tool (US-002/003/004, #454): its identity/schema
// contract, the shared concurrency semaphore (N > cap never exceeds cap), the
// nesting guard (child tool set excludes "task"), that a task returns the
// child's final text, and that a failed child surfaces as a tool error. The
// child loop is driven through the faux provider seam (mirrors orchestration_test.go);
// only the provider boundary is faked.

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/provider"
)

// TestTaskToolContract pins the tool identity, parallel execution mode, and the
// {description?, prompt, mode, provider, model} schema with prompt, mode,
// provider and model required: every dispatch states its target and whether it
// is synchronous or asynchronous.
func TestTaskToolContract(t *testing.T) {
	tool := NewTaskTool(func() RunConfig { return RunConfig{} }, nil, nil)
	if tool.Name() != "task" {
		t.Errorf("Name() = %q, want task", tool.Name())
	}
	if tool.ExecutionMode() != agentcore.ToolExecutionParallel {
		t.Errorf("ExecutionMode() = %v, want parallel", tool.ExecutionMode())
	}
	var schema struct {
		Properties struct {
			Description json.RawMessage `json:"description"`
			Prompt      json.RawMessage `json:"prompt"`
			Mode        struct {
				Type string   `json:"type"`
				Enum []string `json:"enum"`
			} `json:"mode"`
		} `json:"properties"`
		Required []string `json:"required"`
	}
	if err := json.Unmarshal(tool.Schema(), &schema); err != nil {
		t.Fatalf("schema is not valid JSON: %v", err)
	}
	if len(schema.Properties.Prompt) == 0 || len(schema.Properties.Description) == 0 {
		t.Errorf("schema must declare both prompt and description properties")
	}
	if schema.Properties.Mode.Type != "string" {
		t.Errorf("mode property type = %q, want string", schema.Properties.Mode.Type)
	}
	if got := strings.Join(schema.Properties.Mode.Enum, ","); got != "sync,async" {
		t.Errorf("mode enum = %v, want [sync async]", schema.Properties.Mode.Enum)
	}
	if got := strings.Join(schema.Required, ","); got != "prompt,mode,provider,model" {
		t.Errorf("required = %v, want [prompt mode provider model]", schema.Required)
	}
}

// TestTaskReturnsChildText verifies a dispatched task drives an independent child
// loop and returns the child's final assistant text as the tool result.
func TestTaskReturnsChildText(t *testing.T) {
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
	res, err := tool.Execute(context.Background(), "id", json.RawMessage(`{"description":"do x","prompt":"do the work","mode":"sync"}`), nil)
	if err != nil {
		t.Fatalf("Execute err = %v", err)
	}
	if got := agentcore.ContentToText(res.Content); got != "child final report" {
		t.Errorf("task result = %q, want 'child final report'", got)
	}
	if child.callCount() != 1 {
		t.Errorf("child provider calls = %d, want 1", child.callCount())
	}
}

// TestTaskFailedChildErrors verifies a child whose final turn stops on error is
// surfaced to the parent as a tool error (not a silent success).
func TestTaskFailedChildErrors(t *testing.T) {
	// A child turn ending on StopReason=error, carrying diagnostic text as content
	// (executeGoroutine surfaces the child's Content on failure).
	errTurn := func(text string) fauxTurn {
		partial := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}
		withText := partial
		withText.Content = agentcore.ContentList{agentcore.NewTextContent(text)}
		final := withText
		final.StopReason = agentcore.StopReasonError
		return fauxTurn{
			provider.StreamStartEvent{Partial: partial},
			provider.StreamTextEvent{Partial: withText},
			provider.StreamDoneEvent{Message: final},
		}
	}
	child := &fauxProvider{
		name:   "faux-child",
		models: []provider.Model{{Provider: "faux-child", ID: "child"}},
		turns:  []fauxTurn{errTurn("child exploded")},
	}
	factory := func() RunConfig {
		return RunConfig{
			LoopConfig: LoopConfig{Model: "child", Stream: provider.StreamFnFromProvider(child)},
			Batch:      agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: agenttool.NewToolRegistry()}},
		}
	}
	tool := NewTaskTool(factory, nil, nil)
	_, err := tool.Execute(context.Background(), "id", json.RawMessage(`{"description":"go","prompt":"go","mode":"sync"}`), nil)
	if err == nil {
		t.Fatal("a child that stopped on error must surface as a tool error")
	}
	if !strings.Contains(err.Error(), "child exploded") {
		t.Errorf("error should carry the child's diagnostic, got %v", err)
	}
}

// TestTaskSemaphoreBoundsConcurrency dispatches N tasks concurrently through a
// shared semaphore of capacity cap (< N) and asserts the number of children
// running at once never exceeds cap. Each child calls a blocking fake tool that
// parks on a barrier, so all admitted children pile up simultaneously and the
// peak concurrency is observable.
func TestTaskSemaphoreBoundsConcurrency(t *testing.T) {
	const capN, n = 2, 6
	sem := make(chan struct{}, capN)

	var running, peak int64
	release := make(chan struct{})
	// blockTool parks until the test closes release, holding a semaphore slot for
	// the duration and recording the peak number of concurrent children.
	blockTool := execTool{
		name: "block",
		run: func(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
			cur := atomic.AddInt64(&running, 1)
			for {
				p := atomic.LoadInt64(&peak)
				if cur <= p || atomic.CompareAndSwapInt64(&peak, p, cur) {
					break
				}
			}
			defer atomic.AddInt64(&running, -1)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("blocked")}}, nil
		},
	}
	// Each child runs one turn that calls the blocking tool, then (after release)
	// a final text turn.
	factory := func() RunConfig {
		p := &fauxProvider{
			name:   "faux-child",
			models: []provider.Model{{Provider: "c", ID: "c"}},
			turns:  []fauxTurn{toolCallTurn("t", "block", `{}`), textTurn("done")},
		}
		reg := agenttool.NewToolRegistry()
		_ = reg.Register(blockTool)
		return RunConfig{
			LoopConfig: LoopConfig{Model: "c", Stream: provider.StreamFnFromProvider(p)},
			Batch:      agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: reg}},
		}
	}
	tool := NewTaskTool(factory, sem, nil)

	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = tool.Execute(context.Background(), "id", json.RawMessage(`{"description":"go","prompt":"go","mode":"sync"}`), nil)
		}()
	}
	// Give the admitted children time to reach the barrier, then let them go.
	deadline := time.After(2 * time.Second)
	for atomic.LoadInt64(&running) < int64(capN) {
		select {
		case <-deadline:
			t.Fatalf("only %d children started, expected the semaphore to admit %d", atomic.LoadInt64(&running), capN)
		default:
			time.Sleep(time.Millisecond)
		}
	}
	// Hold briefly so any over-admission (a semaphore bug) would push peak > cap.
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := atomic.LoadInt64(&peak); got > int64(capN) {
		t.Errorf("peak concurrent children = %d, must not exceed cap %d", got, capN)
	}
	if got := atomic.LoadInt64(&peak); got == 0 {
		t.Error("no child ever ran; the semaphore blocked everything")
	}
}

// TestTaskAdvertisesRegistryTools verifies the child sub-agent is told about the
// tools it can actually run: when the spec pins no explicit tool set, the child
// context's Tools are populated from the run config's registry. Without this the
// model receives an empty tool list and cannot do real work (the "non-functional
// sub-agent" bug), so this guards the wiring, not just the result.
func TestTaskAdvertisesRegistryTools(t *testing.T) {
	// Capture the tools the provider is handed for the child request.
	var gotTools []agentcore.AgentTool
	capturing := provider.StreamFn(func(ctx context.Context, model string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		gotTools = llm.Tools
		child := &fauxProvider{
			name:   "faux-child",
			models: []provider.Model{{Provider: "faux-child", ID: "child"}},
			turns:  []fauxTurn{textTurn("done")},
		}
		return provider.StreamFnFromProvider(child)(ctx, model, llm, cfg)
	})
	reg := agenttool.NewToolRegistry()
	_ = reg.Register(echoTool("read", agentcore.ToolExecutionParallel, false))
	_ = reg.Register(echoTool("bash", agentcore.ToolExecutionParallel, false))
	factory := func() RunConfig {
		return RunConfig{
			LoopConfig: LoopConfig{Model: "child", Stream: capturing},
			Batch:      agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: reg}},
		}
	}
	tool := NewTaskTool(factory, nil, nil)
	if _, err := tool.Execute(context.Background(), "id", json.RawMessage(`{"description":"go","prompt":"go","mode":"sync"}`), nil); err != nil {
		t.Fatalf("Execute err = %v", err)
	}
	if len(gotTools) != 2 {
		t.Fatalf("child was advertised %d tools, want 2 (from the registry)", len(gotTools))
	}
	names := map[string]bool{gotTools[0].Name(): true, gotTools[1].Name(): true}
	if !names["read"] || !names["bash"] {
		t.Errorf("child tools = %v, want read+bash from the registry", names)
	}
}

// TestTaskModeRequired verifies a dispatch without a mode is rejected rather than
// silently defaulting to one collection strategy, and that the error names both
// accepted values so the model can correct itself in one retry.
func TestTaskModeRequired(t *testing.T) {
	tool := NewTaskTool(func() RunConfig { return RunConfig{} }, nil, nil)

	_, err := tool.Execute(context.Background(), "id", json.RawMessage(`{"prompt":"go"}`), nil)
	if err == nil {
		t.Fatal("a task call without mode must error")
	}
	for _, want := range []string{"mode is required", `"sync"`, `"async"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should mention %q, got: %v", want, err)
		}
	}

	_, err = tool.Execute(context.Background(), "id", json.RawMessage(`{"prompt":"go","mode":"sometimes"}`), nil)
	if err == nil {
		t.Fatal("an unknown mode must error")
	}
	if !strings.Contains(err.Error(), `unknown mode "sometimes"`) {
		t.Errorf("error = %v, want an unknown-mode error", err)
	}
}

// TestTaskSchemaRequiresMode verifies the model-facing contract: the registry
// rejects a task call that omits mode, provider or model before Execute ever
// runs.
func TestTaskSchemaRequiresMode(t *testing.T) {
	reg := agenttool.NewToolRegistry()
	if err := reg.Register(NewTaskTool(func() RunConfig { return RunConfig{} }, nil, nil)); err != nil {
		t.Fatalf("register: %v", err)
	}
	errs := reg.Validate("task", json.RawMessage(`{"prompt":"go"}`))
	if len(errs) == 0 {
		t.Fatal("schema must reject a call without mode")
	}
	joined := ""
	for _, e := range errs {
		joined += e.Field + ": " + e.Message + "\n"
	}
	if !strings.Contains(joined, "mode") {
		t.Errorf("validation errors should name the missing mode, got:\n%s", joined)
	}
	if errs := reg.Validate("task", json.RawMessage(`{"description":"go","prompt":"go","mode":"sync","provider":"openrouter","model":"deepseek/deepseek-chat"}`)); len(errs) != 0 {
		t.Errorf("mode sync must validate, got %+v", errs)
	}
	if errs := reg.Validate("task", json.RawMessage(`{"description":"go","prompt":"go","mode":"async","provider":"openrouter","model":"deepseek/deepseek-chat"}`)); len(errs) != 0 {
		t.Errorf("mode async must validate, got %+v", errs)
	}
	if errs := reg.Validate("task", json.RawMessage(`{"description":"go","prompt":"go","mode":"sync"}`)); len(errs) == 0 {
		t.Error("a task call without provider/model must fail schema validation")
	}
}

// TestTaskOnUpdateResetsPerTurn proves the task tool's update contract: within
// a turn every onUpdate carries the complete turn text so far (not the newest
// delta), and the accumulator resets at the turn boundary so the live view ends
// on the same final answer ToolEnd reports instead of shrinking from all turns'
// narration to the last one.
func TestTaskOnUpdateResetsPerTurn(t *testing.T) {
	// Turn 1: stream "alpha" and call the noop tool, so the loop runs a second
	// turn. Turn 2: stream "beta" and finish.
	textThenTool := func(text, id, name, args string) fauxTurn {
		partial := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}
		withText := partial
		withText.Content = agentcore.ContentList{agentcore.NewTextContent(text)}
		withCall := withText
		withCall.Content = append(append(agentcore.ContentList(nil), withText.Content...),
			agentcore.NewToolCallContent(id, name, json.RawMessage(args)))
		final := withCall
		final.StopReason = agentcore.StopReasonToolUse
		return fauxTurn{
			provider.StreamStartEvent{Partial: partial},
			provider.StreamTextEvent{Partial: withText},
			provider.StreamToolCallEvent{Partial: withCall},
			provider.StreamDoneEvent{Message: final},
		}
	}
	child := &fauxProvider{
		name:   "faux-child",
		models: []provider.Model{{Provider: "faux-child", ID: "child"}},
		turns: []fauxTurn{
			textThenTool("alpha", "t", "noop", `{}`),
			textTurn("beta"),
		},
	}

	reg := agenttool.NewToolRegistry()
	if err := reg.Register(execTool{name: "noop", run: func(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("ok")}}, nil
	}}); err != nil {
		t.Fatalf("register noop: %v", err)
	}
	factory := func() RunConfig {
		return RunConfig{
			LoopConfig: LoopConfig{Model: "child", Stream: provider.StreamFnFromProvider(child)},
			Batch:      agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: reg}},
		}
	}
	tool := NewTaskTool(factory, nil, nil)

	var updates []string
	onUpdate := func(r agentcore.AgentToolResult) {
		updates = append(updates, agentcore.ContentToText(r.Content))
	}
	result, err := tool.Execute(context.Background(), "id", json.RawMessage(`{"description":"go","prompt":"go","mode":"sync"}`), onUpdate)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(updates) == 0 {
		t.Fatal("task produced no onUpdate calls: the bridge would never show progress")
	}
	last := updates[len(updates)-1]
	if last != "beta" {
		t.Fatalf("last onUpdate = %q, want the final turn only (beta)", last)
	}
	if strings.Contains(last, "alpha") {
		t.Fatalf("last onUpdate = %q still carries the earlier turn's narration", last)
	}
	if final := agentcore.ContentToText(result.Content); final != last {
		t.Fatalf("final result = %q, want the last onUpdate %q so the card does not shrink on completion", final, last)
	}
}

// TestTaskOnUpdateThrottle pins the O(N) bound: a long streamed answer must not
// re-copy the whole buffer on every delta. Emission uses a doubling byte
// threshold plus a turn-end flush, so the total delivered bytes stay linear in
// the answer size.
func TestTaskOnUpdateThrottle(t *testing.T) {
	const chunks, chunkLen = 100, 100
	chunk := strings.Repeat("x", chunkLen)
	partial := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}
	events := fauxTurn{provider.StreamStartEvent{Partial: partial}}
	var full string
	for i := 0; i < chunks; i++ {
		full += chunk
		withText := partial
		withText.Content = agentcore.ContentList{agentcore.NewTextContent(full)}
		events = append(events, provider.StreamTextEvent{Partial: withText})
	}
	final := partial
	final.Content = agentcore.ContentList{agentcore.NewTextContent(full)}
	final.StopReason = agentcore.StopReasonEndTurn
	events = append(events, provider.StreamDoneEvent{Message: final})

	child := &fauxProvider{
		name:   "faux-child",
		models: []provider.Model{{Provider: "faux-child", ID: "child"}},
		turns:  []fauxTurn{events},
	}
	tool := NewTaskTool(func() RunConfig {
		return RunConfig{LoopConfig: LoopConfig{Model: "child", Stream: provider.StreamFnFromProvider(child)}}
	}, nil, nil)

	var total, calls int
	var last string
	if _, err := tool.Execute(context.Background(), "id", json.RawMessage(`{"description":"go","prompt":"go","mode":"sync"}`), func(r agentcore.AgentToolResult) {
		calls++
		last = agentcore.ContentToText(r.Content)
		total += len(last)
	}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if last != full {
		t.Fatalf("last onUpdate length = %d, want the full answer %d", len(last), len(full))
	}
	if calls == 0 || calls >= chunks {
		t.Fatalf("onUpdate calls = %d for %d deltas, want a throttled subset", calls, chunks)
	}
	if limit := 3 * len(full); total > limit {
		t.Fatalf("total onUpdate bytes = %d for a %d-byte answer (limit %d): not throttled", total, len(full), limit)
	}
}
