package agenttool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

// execTool is a configurable AgentTool for executor tests.
type execTool struct {
	name   string
	schema string
	run    func(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error)
	mode   agentcore.ToolExecutionMode
}

func (t execTool) Name() string        { return t.name }
func (t execTool) Description() string { return "exec" }
func (t execTool) Schema() json.RawMessage {
	if t.schema == "" {
		return nil
	}
	return json.RawMessage(t.schema)
}
func (t execTool) ExecutionMode() agentcore.ToolExecutionMode {
	if t.mode == "" {
		return agentcore.ToolExecutionParallel
	}
	return t.mode
}
func (t execTool) Execute(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	return t.run(ctx, id, args, onUpdate)
}

func newExecCfg(t *testing.T, tool agentcore.AgentTool) ToolExecutorConfig {
	t.Helper()
	r := NewToolRegistry()
	if err := r.Register(tool); err != nil {
		t.Fatalf("register: %v", err)
	}
	return ToolExecutorConfig{Registry: r}
}

func textOf(msg agentcore.ToolResultMessage) string {
	if len(msg.Content) == 0 {
		return ""
	}
	if tc, ok := msg.Content[0].(agentcore.TextContent); ok {
		return tc.Text
	}
	return ""
}

func TestExecutorNormal(t *testing.T) {
	tool := execTool{name: "echo", run: func(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("done")}}, nil
	}}
	cfg := newExecCfg(t, tool)

	var events []agentcore.AgentEvent
	emit := func(ctx context.Context, ev agentcore.AgentEvent) error { events = append(events, ev); return nil }
	msg, term := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "echo"}, emit)

	if msg.IsError || textOf(msg) != "done" {
		t.Fatalf("normal result wrong: %+v", msg)
	}
	if term {
		t.Error("normal result should not terminate")
	}
	wantKinds := []string{agentcore.EventToolExecutionStart, agentcore.EventToolExecutionEnd}
	if len(events) != 2 || events[0].EventType() != wantKinds[0] || events[1].EventType() != wantKinds[1] {
		t.Errorf("events wrong: %+v", events)
	}
}

func TestExecutorUnknownTool(t *testing.T) {
	cfg := ToolExecutorConfig{Registry: NewToolRegistry()}
	msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "ghost"}, nil)
	if !msg.IsError {
		t.Fatalf("unknown tool should be error result: %+v", msg)
	}
}

func TestExecutorValidationFailure(t *testing.T) {
	schema := `{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"],"additionalProperties":false}`
	tool := execTool{name: "need", schema: schema, run: func(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		t.Fatal("execute must not run on validation failure")
		return agentcore.AgentToolResult{}, nil
	}}
	cfg := newExecCfg(t, tool)
	msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "need", Arguments: json.RawMessage(`{}`)}, nil)
	if !msg.IsError {
		t.Fatalf("validation failure should be error result: %+v", msg)
	}
}

func TestExecutorBlock(t *testing.T) {
	tool := execTool{name: "echo", run: func(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		t.Fatal("execute must not run when blocked")
		return agentcore.AgentToolResult{}, nil
	}}
	cfg := newExecCfg(t, tool)
	cfg.BeforeToolCall = func(ctx context.Context, call agentcore.AgentToolCall) *agentcore.BeforeToolCallDecision {
		return &agentcore.BeforeToolCallDecision{Block: true}
	}
	msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "echo"}, nil)
	if !msg.IsError {
		t.Fatalf("blocked call should be error result: %+v", msg)
	}
}

func TestExecutorToolError(t *testing.T) {
	tool := execTool{name: "boom", run: func(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		return agentcore.AgentToolResult{}, errors.New("kaboom")
	}}
	cfg := newExecCfg(t, tool)
	msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "boom"}, nil)
	if !msg.IsError {
		t.Fatalf("tool error should be error result: %+v", msg)
	}
}

func TestExecutorPanicRecovered(t *testing.T) {
	tool := execTool{name: "panic", run: func(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		panic("oops")
	}}
	cfg := newExecCfg(t, tool)
	msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "panic"}, nil)
	if !msg.IsError {
		t.Fatalf("panic should be recovered into error result: %+v", msg)
	}
}

func TestExecutorAfterToolCallOverride(t *testing.T) {
	tool := execTool{name: "echo", run: func(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("orig")}}, nil
	}}
	cfg := newExecCfg(t, tool)
	newContent := agentcore.ContentList{agentcore.NewTextContent("overridden")}
	isErr := true
	term := true
	cfg.AfterToolCall = func(ctx context.Context, call agentcore.AgentToolCall, result agentcore.AgentToolResult, isError bool) *agentcore.AfterToolCallResult {
		return &agentcore.AfterToolCallResult{Content: &newContent, IsError: &isErr, Terminate: &term}
	}
	msg, terminate := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "echo"}, nil)
	if textOf(msg) != "overridden" {
		t.Errorf("content override failed: %q", textOf(msg))
	}
	if !msg.IsError {
		t.Error("isError override failed")
	}
	if !terminate {
		t.Error("terminate override failed")
	}
}

// TestExecutorTypedNilAttachment checks the exported OnToolCall seam: a
// concrete pointer implementation that returns a nil pointer must be treated
// like a literal nil attachment, not as a non-nil interface that later panics.
func TestExecutorTypedNilAttachment(t *testing.T) {
	executed := 0
	tool := execTool{name: "echo", run: func(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		executed++
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("done")}}, nil
	}}
	cfg := newExecCfg(t, tool)
	cfg.OnToolCall = func(agentcore.AgentToolCall) agentcore.ToolCallAttachment {
		var nilAtt *countingAttachment
		return nilAtt
	}
	msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "echo"}, nil)
	if executed != 1 || msg.IsError || textOf(msg) != "done" {
		t.Fatalf("typed-nil attachment changed execution: executed=%d msg=%+v", executed, msg)
	}
}

// TestExecutorStartFailureRunsAfterToolCallWithoutEnd pins the hook balance:
// PreToolUse ran before the Start frame failed to publish, so AfterToolCall
// must still run and shape the aborted result. No End event is emitted because
// no Start reached the stream.
func TestExecutorStartFailureRunsAfterToolCallWithoutEnd(t *testing.T) {
	tool := execTool{name: "echo", run: func(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		t.Fatal("tool executed after Start publish failed")
		return agentcore.AgentToolResult{}, nil
	}}
	cfg := newExecCfg(t, tool)
	afterCalls := 0
	cfg.AfterToolCall = func(ctx context.Context, call agentcore.AgentToolCall, result agentcore.AgentToolResult, isError bool) *agentcore.AfterToolCallResult {
		afterCalls++
		if !isError {
			t.Errorf("AfterToolCall isError = false, want true for aborted call")
		}
		override := agentcore.ContentList{agentcore.NewTextContent("post-hook")}
		return &agentcore.AfterToolCallResult{Content: &override}
	}
	var ends int
	emit := func(ctx context.Context, ev agentcore.AgentEvent) error {
		if ev.EventType() == agentcore.EventToolExecutionEnd {
			ends++
		}
		if ev.EventType() == agentcore.EventToolExecutionStart {
			return errors.New("stream closed")
		}
		return nil
	}
	msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "echo"}, emit)
	if afterCalls != 1 {
		t.Fatalf("AfterToolCall calls = %d, want 1", afterCalls)
	}
	if ends != 0 {
		t.Fatalf("End events = %d, want 0 when Start never reached the stream", ends)
	}
	if textOf(msg) != "post-hook" || !msg.IsError {
		t.Fatalf("aborted result = %+v, want hook override text still error", msg)
	}
}

func TestExecutorUpdateCallback(t *testing.T) {
	tool := execTool{name: "stream", run: func(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		onUpdate(agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("partial")}})
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("final")}}, nil
	}}
	cfg := newExecCfg(t, tool)
	var updates int
	emit := func(ctx context.Context, ev agentcore.AgentEvent) error {
		if ev.EventType() == agentcore.EventToolExecutionUpdate {
			updates++
		}
		return nil
	}
	executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "stream"}, emit)
	if updates != 1 {
		t.Errorf("expected 1 update event, got %d", updates)
	}
}

func TestExecutorAbortedContext(t *testing.T) {
	tool := execTool{name: "echo", run: func(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		t.Fatal("execute must not run when context already cancelled")
		return agentcore.AgentToolResult{}, nil
	}}
	cfg := newExecCfg(t, tool)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	msg, _ := executeToolCall(ctx, cfg, agentcore.AgentToolCall{ID: "1", Name: "echo"}, nil)
	if !msg.IsError {
		t.Fatalf("aborted call should be error result: %+v", msg)
	}
}

// TestExecutorResultBudget proves the executor-layer byte budget applies to any
// tool: a stub tool emitting output larger than the budget gets its result text
// truncated with an accurate "[truncated N bytes]" marker, while a small output
// is left untouched.
func TestExecutorResultBudget(t *testing.T) {
	const budget = 1000
	big := strings.Repeat("A", budget) + strings.Repeat("B", budget) // 2*budget bytes
	tool := execTool{name: "flood", run: func(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(big)}}, nil
	}}
	cfg := newExecCfg(t, tool)
	cfg.MaxResultBytes = budget

	msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "flood"}, nil)
	got := textOf(msg)
	if len(got) >= len(big) {
		t.Fatalf("output not truncated: len=%d, original=%d", len(got), len(big))
	}
	half := budget / 2
	removed := len(big) - 2*half
	marker := fmt.Sprintf("\n[truncated %d bytes]\n", removed)
	if !strings.Contains(got, marker) {
		t.Fatalf("missing/incorrect truncation marker %q in output %q", marker, got)
	}
	want := big[:half] + marker + big[len(big)-half:]
	if got != want {
		t.Fatalf("truncated output mismatch:\n got=%q\nwant=%q", got, want)
	}
}

// TestExecutorResultBudgetSmallOutputUntouched proves outputs within budget are
// passed through verbatim.
func TestExecutorResultBudgetSmallOutputUntouched(t *testing.T) {
	small := "just a little output"
	tool := execTool{name: "tiny", run: func(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(small)}}, nil
	}}
	cfg := newExecCfg(t, tool)
	cfg.MaxResultBytes = 1000

	msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "tiny"}, nil)
	if got := textOf(msg); got != small {
		t.Fatalf("small output altered: got=%q want=%q", got, small)
	}
}

// TestExecutorResultBudgetDefault proves the default (zero MaxResultBytes) uses
// toolResultMaxBytes and truncates output beyond it.
func TestExecutorResultBudgetDefault(t *testing.T) {
	big := strings.Repeat("x", toolResultMaxBytes+5000)
	tool := execTool{name: "flood", run: func(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(big)}}, nil
	}}
	cfg := newExecCfg(t, tool) // MaxResultBytes == 0 -> default

	msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "flood"}, nil)
	got := textOf(msg)
	if !strings.Contains(got, "[truncated ") {
		t.Fatalf("default budget did not truncate: len=%d", len(got))
	}
	if len(got) > toolResultMaxBytes+64 {
		t.Fatalf("default-truncated output too large: %d", len(got))
	}
}

// TestExecutorResultBudgetDisabled proves a negative MaxResultBytes disables the
// budget entirely.
func TestExecutorResultBudgetDisabled(t *testing.T) {
	big := strings.Repeat("y", toolResultMaxBytes*2)
	tool := execTool{name: "flood", run: func(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(big)}}, nil
	}}
	cfg := newExecCfg(t, tool)
	cfg.MaxResultBytes = -1

	msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "flood"}, nil)
	if got := textOf(msg); got != big {
		t.Fatalf("disabled budget altered output: len=%d want=%d", len(got), len(big))
	}
}

// --- Tool-execution retry (node #252) ---------------------------------------

// countingTool returns a transient error for its first failN attempts, then
// succeeds; if failN < 0 it always fails. It records how many times Execute ran.
type retryStub struct {
	failN    int   // number of leading failures before success; <0 = always fail
	err      error // error to return on a failing attempt
	attempts int32
}

func (s *retryStub) run(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	n := atomic.AddInt32(&s.attempts, 1)
	if s.failN < 0 || int(n) <= s.failN {
		return agentcore.AgentToolResult{}, s.err
	}
	return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("ok")}}, nil
}

func newRetryCfg(t *testing.T, name string, s *retryStub) ToolExecutorConfig {
	t.Helper()
	return newExecCfg(t, execTool{name: name, run: s.run})
}

func TestExecutorRetryTransientThenSuccess(t *testing.T) {
	// Fails 2 times with a transient error, then succeeds. With the default cap
	// (2 retries = 3 attempts) this should ultimately succeed on attempt 3.
	s := &retryStub{failN: 2, err: syscall.ECONNRESET}
	cfg := newRetryCfg(t, "flaky", s)
	msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "flaky"}, nil)
	if msg.IsError {
		t.Fatalf("expected eventual success, got error: %q", textOf(msg))
	}
	if got := atomic.LoadInt32(&s.attempts); got != 3 {
		t.Fatalf("expected 3 attempts (2 retries), got %d", got)
	}
}

func TestExecutorRetryCapExhausted(t *testing.T) {
	// Always fails with a transient error: must stop after maxToolRetries+1
	// attempts (default cap) and give up with an error result.
	s := &retryStub{failN: -1, err: syscall.ETIMEDOUT}
	cfg := newRetryCfg(t, "always", s)
	msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "always"}, nil)
	if !msg.IsError {
		t.Fatalf("expected error result after exhausting retries: %+v", msg)
	}
	want := int32(maxToolRetries + 1)
	if got := atomic.LoadInt32(&s.attempts); got != want {
		t.Fatalf("expected %d attempts, got %d", want, got)
	}
}

func TestExecutorRetryTerminalNoRetry(t *testing.T) {
	// A terminal (non-transient) error must be tried exactly once.
	s := &retryStub{failN: -1, err: errors.New("invalid argument: bad")}
	cfg := newRetryCfg(t, "terminal", s)
	msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "terminal"}, nil)
	if !msg.IsError {
		t.Fatalf("expected error result: %+v", msg)
	}
	if got := atomic.LoadInt32(&s.attempts); got != 1 {
		t.Fatalf("terminal error must not retry: got %d attempts", got)
	}
}

func TestExecutorRetryDisabled(t *testing.T) {
	// MaxToolRetries < 0 disables retry even for a transient error.
	s := &retryStub{failN: -1, err: syscall.ECONNRESET}
	cfg := newRetryCfg(t, "notretry", s)
	cfg.MaxToolRetries = -1
	msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "notretry"}, nil)
	if !msg.IsError {
		t.Fatalf("expected error result: %+v", msg)
	}
	if got := atomic.LoadInt32(&s.attempts); got != 1 {
		t.Fatalf("disabled retry must try once: got %d attempts", got)
	}
}

func TestExecutorRetryCustomCap(t *testing.T) {
	// A custom positive cap is honored: always-failing transient error stops at
	// cap+1 attempts.
	s := &retryStub{failN: -1, err: syscall.EAGAIN}
	cfg := newRetryCfg(t, "custom", s)
	cfg.MaxToolRetries = 4
	msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "custom"}, nil)
	if !msg.IsError {
		t.Fatalf("expected error result: %+v", msg)
	}
	if got := atomic.LoadInt32(&s.attempts); got != 5 {
		t.Fatalf("expected 5 attempts (cap 4), got %d", got)
	}
}

func TestExecutorRetryCanceledContextNoRetry(t *testing.T) {
	// context.Canceled surfaced by the tool must never be retried.
	s := &retryStub{failN: -1, err: context.Canceled}
	cfg := newRetryCfg(t, "cancel", s)
	msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "cancel"}, nil)
	if !msg.IsError {
		t.Fatalf("expected error result: %+v", msg)
	}
	if got := atomic.LoadInt32(&s.attempts); got != 1 {
		t.Fatalf("context.Canceled must not retry: got %d attempts", got)
	}
}

func TestExecutorRetryStopsWhenOuterCtxCanceled(t *testing.T) {
	// If the outer ctx is cancelled during execution, retries stop even though
	// the returned error is transient.
	ctx, cancel := context.WithCancel(context.Background())
	s := &retryStub{failN: -1, err: syscall.ECONNRESET}
	tool := execTool{name: "abortmid", run: func(c context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		atomic.AddInt32(&s.attempts, 1)
		cancel() // outer ctx dies after the first attempt
		return agentcore.AgentToolResult{}, syscall.ECONNRESET
	}}
	cfg := newExecCfg(t, tool)
	msg, _ := executeToolCall(ctx, cfg, agentcore.AgentToolCall{ID: "1", Name: "abortmid"}, nil)
	if !msg.IsError {
		t.Fatalf("expected error result: %+v", msg)
	}
	if got := atomic.LoadInt32(&s.attempts); got != 1 {
		t.Fatalf("cancelled outer ctx must stop retry: got %d attempts", got)
	}
}

func TestIsRetryableToolError(t *testing.T) {
	transient := []error{
		syscall.ETIMEDOUT,
		syscall.ECONNRESET,
		syscall.EAGAIN,
		context.DeadlineExceeded,
		os.ErrDeadlineExceeded,
		fmt.Errorf("dial tcp: %w", syscall.ECONNRESET),
		errors.New("connection refused"),
		errors.New("resource temporarily unavailable"),
		errors.New("read: i/o timeout"),
		&net.DNSError{IsTimeout: true},
	}
	for _, err := range transient {
		if !isRetryableToolError(err) {
			t.Errorf("expected transient (retryable): %v", err)
		}
	}
	terminal := []error{
		nil,
		context.Canceled,
		fmt.Errorf("wrapped: %w", context.Canceled),
		errors.New("file not found"),
		errors.New("invalid argument"),
		os.ErrNotExist,
		toolPanic{value: "boom"},
	}
	for _, err := range terminal {
		if isRetryableToolError(err) {
			t.Errorf("expected terminal (not retryable): %v", err)
		}
	}
}

// TestExecutorRetrySuccessResultWithIsErrorNotRetried proves that a
// (result, nil) whose own content signals an error is NOT retried: only a
// non-nil Go error triggers retry.
func TestExecutorRetrySuccessResultWithIsErrorNotRetried(t *testing.T) {
	var attempts int32
	term := false
	tool := execTool{name: "toolerr", run: func(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		atomic.AddInt32(&attempts, 1)
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("tool-level error")}, Terminate: &term}, nil
	}}
	cfg := newExecCfg(t, tool)
	// afterToolCall marks it as an error result; still must not be retried.
	isErr := true
	cfg.AfterToolCall = func(ctx context.Context, call agentcore.AgentToolCall, result agentcore.AgentToolResult, isError bool) *agentcore.AfterToolCallResult {
		return &agentcore.AfterToolCallResult{IsError: &isErr}
	}
	msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "toolerr"}, nil)
	if !msg.IsError {
		t.Fatalf("expected error result from afterToolCall override")
	}
	if got := atomic.LoadInt32(&attempts); got != 1 {
		t.Fatalf("(result,nil) must not be retried: got %d attempts", got)
	}
}

// TestExecuteToolCallMalformedJSON verifies a tool call whose arguments are not
// valid JSON becomes an error tool result the model can retry from: the tool
// never runs, the batch does not terminate, and the message explains both the
// parse failure and what to do next. A model emitting a truncated or duplicated
// key is routine; without this handling the turn either ran the tool on garbage
// or aborted the whole run.
func TestExecuteToolCallMalformedJSON(t *testing.T) {
	ran := false
	cfg := newExecCfg(t, execTool{
		name:   "read",
		schema: `{"type":"object","required":["path"],"properties":{"path":{"type":"string"}}}`,
		run: func(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
			ran = true
			return agentcore.AgentToolResult{}, nil
		},
	})

	calls := []agentcore.AgentToolCall{{
		ID:        "call-1",
		Name:      "read",
		Arguments: json.RawMessage(`{"path":`),
	}}
	results, terminate := ExecuteToolCalls(context.Background(), BatchConfig{ToolExecutorConfig: cfg}, calls, nil)

	if len(results) != 1 {
		t.Fatalf("got %d results, want 1 (every call must be answered)", len(results))
	}
	if !results[0].IsError {
		t.Error("malformed arguments should produce an error tool result")
	}
	if terminate {
		t.Error("a malformed call must not terminate the batch")
	}
	if ran {
		t.Error("the tool must not run with arguments that do not parse")
	}
	if results[0].ToolCallID != "call-1" || results[0].ToolName != "read" {
		t.Errorf("result identity = %q/%q, want call-1/read", results[0].ToolCallID, results[0].ToolName)
	}
	got := textOf(results[0])
	for _, want := range []string{"Invalid arguments", "not valid JSON", "re-issue the call with a single valid JSON object"} {
		if !strings.Contains(got, want) {
			t.Errorf("error result missing %q:\n%s", want, got)
		}
	}
}

// recordingAttachment is a ToolCallAttachment that records the executor's
// calls, so a test can assert the register → start → execute → end ordering
// and that a call which never executes never registers.
type recordingAttachment struct {
	order     *[]string
	updates   []string
	wrapCalls int
	endCalls  int
}

func (a *recordingAttachment) Wrap(ctx context.Context) context.Context {
	a.wrapCalls++
	*a.order = append(*a.order, "wrap")
	return ctx
}

func (a *recordingAttachment) OnUpdate(partial agentcore.AgentToolResult) {
	a.updates = append(a.updates, agentcore.ContentToText(partial.Content))
	*a.order = append(*a.order, "update")
}

func (a *recordingAttachment) End() {
	a.endCalls++
	*a.order = append(*a.order, "end")
}

// TestExecutorAttachmentOrdering pins the interaction-surface wiring (spec §4.9):
// the attachment is obtained before the start event, wrapped onto the context,
// bridged on updates, and ended before the end event; a call that never executes
// (unknown tool, validation failure, beforeToolCall block) reaches OnToolCall
// zero times.
func TestExecutorAttachmentOrdering(t *testing.T) {
	t.Run("register → wrap → execute → end → tool end", func(t *testing.T) {
		var order []string
		tool := execTool{name: "echo", run: func(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
			order = append(order, "execute")
			onUpdate(agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("partial")}})
			return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("done")}}, nil
		}}
		cfg := newExecCfg(t, tool)
		att := &recordingAttachment{order: &order}
		registered := 0
		cfg.OnToolCall = func(call agentcore.AgentToolCall) agentcore.ToolCallAttachment {
			registered++
			order = append(order, "register")
			return att
		}
		emit := func(ctx context.Context, ev agentcore.AgentEvent) error {
			order = append(order, ev.EventType())
			return nil
		}
		msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "echo"}, emit)
		if msg.IsError {
			t.Fatalf("result is an error: %+v", msg)
		}
		if registered != 1 {
			t.Fatalf("OnToolCall calls = %d, want 1", registered)
		}
		if att.wrapCalls != 1 || att.endCalls != 1 {
			t.Fatalf("wrap/end calls = %d/%d, want 1/1", att.wrapCalls, att.endCalls)
		}
		if len(att.updates) != 1 || att.updates[0] != "partial" {
			t.Fatalf("bridged updates = %v, want [partial]", att.updates)
		}
		want := []string{
			"register", "wrap", agentcore.EventToolExecutionStart, "execute",
			"update", agentcore.EventToolExecutionUpdate, "end", agentcore.EventToolExecutionEnd,
		}
		if strings.Join(order, ",") != strings.Join(want, ",") {
			t.Fatalf("call order = %v\nwant %v", order, want)
		}
	})

	t.Run("a call that never executes registers nothing", func(t *testing.T) {
		schema := `{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"],"additionalProperties":false}`
		blocked := execTool{name: "need", schema: schema, run: func(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
			t.Errorf("execute must not run")
			return agentcore.AgentToolResult{}, nil
		}}
		emit := func(context.Context, agentcore.AgentEvent) error { return nil }
		// Valid arguments include the shared `description` field the registry
		// requires; without it the block case would short-circuit at validation
		// and never reach beforeToolCall.
		validArgs := json.RawMessage(`{"n":1,"description":"run the guarded tool"}`)
		cases := []struct {
			name  string
			call  agentcore.AgentToolCall
			block bool
		}{
			{name: "unknown tool", call: agentcore.AgentToolCall{ID: "1", Name: "ghost"}},
			{name: "validation failure", call: agentcore.AgentToolCall{ID: "1", Name: "need", Arguments: json.RawMessage(`{}`)}},
			{name: "beforeToolCall block", call: agentcore.AgentToolCall{ID: "1", Name: "need", Arguments: validArgs}, block: true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cfg := newExecCfg(t, blocked)
				counts := &attachmentCounts{}
				att := &countingAttachment{counts: counts}
				cfg.OnToolCall = att.register
				if tc.block {
					cfg.BeforeToolCall = func(context.Context, agentcore.AgentToolCall) *agentcore.BeforeToolCallDecision {
						return &agentcore.BeforeToolCallDecision{Block: true}
					}
				}
				msg, _ := executeToolCall(context.Background(), cfg, tc.call, emit)
				if !msg.IsError {
					t.Fatalf("expected an error result, got %+v", msg)
				}
				if counts.registered != 0 || counts.ends != 0 {
					t.Fatalf("registered/ended = %d/%d, want 0/0 for a call that never executes", counts.registered, counts.ends)
				}
			})
		}
	})
}

// attachmentCounts tracks how often the executor asked for an attachment and
// how often it ended one, so a table can assert both sides of the lifecycle.
type attachmentCounts struct {
	registered int
	wraps      int
	ends       int
}

// countingAttachment is a ToolCallAttachment backed by shared counts (and an
// optional call log). Its register method is wired as OnToolCall, which is where
// a registration is counted.
type countingAttachment struct {
	counts   *attachmentCounts
	order    *[]string
	partials []string
}

func (a *countingAttachment) register(agentcore.AgentToolCall) agentcore.ToolCallAttachment {
	a.counts.registered++
	if a.order != nil {
		*a.order = append(*a.order, "register")
	}
	return a
}

func (a *countingAttachment) Wrap(ctx context.Context) context.Context {
	a.counts.wraps++
	return ctx
}

func (a *countingAttachment) OnUpdate(partial agentcore.AgentToolResult) {
	a.partials = append(a.partials, agentcore.ContentToText(partial.Content))
	if a.order != nil {
		*a.order = append(*a.order, "update")
	}
}

func (a *countingAttachment) End() {
	a.counts.ends++
	if a.order != nil {
		*a.order = append(*a.order, "end")
	}
}

// TestExecutorAttachmentBridgeForwardsCumulativeState pins the bridge side of
// D-1: the executor's onUpdate bridge publishes each partial verbatim as the
// front-end's plain-text fallback. A producer that follows ToolUpdateFunc's
// contract sends its complete state so far ("a", then "ab"), so the bridged
// views must show "a" then "ab" — never only the newest delta "b".
func TestExecutorAttachmentBridgeForwardsCumulativeState(t *testing.T) {
	states := []string{"a", "ab"}
	var order []string
	tool := execTool{name: "stream", run: func(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		for _, state := range states {
			onUpdate(agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(state)}})
		}
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("done")}}, nil
	}}
	cfg := newExecCfg(t, tool)
	att := &recordingAttachment{order: &order}
	cfg.OnToolCall = func(agentcore.AgentToolCall) agentcore.ToolCallAttachment { return att }

	var emitted []string
	emit := func(ctx context.Context, ev agentcore.AgentEvent) error {
		if u, ok := ev.(agentcore.ToolExecutionUpdateEvent); ok {
			emitted = append(emitted, agentcore.ContentToText(u.PartialResult.Content))
		}
		return nil
	}
	msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "stream"}, emit)
	if msg.IsError {
		t.Fatalf("result is an error: %+v", msg)
	}
	want := strings.Join(states, ",")
	if got := strings.Join(att.updates, ","); got != want {
		t.Fatalf("bridged view text = %q, want %q (each producer state, complete)", got, want)
	}
	if got := strings.Join(emitted, ","); got != want {
		t.Fatalf("emitted update partials = %q, want %q", got, want)
	}
}

// TestExecutorAttachmentCallOrder pins the spec §4.9 call order for an
// executing call: register the attachment, start (ToolExecutionStart), execute
// the tool, end the attachment, then publish ToolExecutionEnd.
func TestExecutorAttachmentCallOrder(t *testing.T) {
	var order []string
	tool := execTool{name: "echo", run: func(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		order = append(order, "execute")
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("done")}}, nil
	}}
	cfg := newExecCfg(t, tool)
	counts := &attachmentCounts{}
	att := &countingAttachment{counts: counts, order: &order}
	cfg.OnToolCall = att.register
	emit := func(ctx context.Context, ev agentcore.AgentEvent) error {
		order = append(order, ev.EventType())
		return nil
	}
	msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "echo"}, emit)
	if msg.IsError {
		t.Fatalf("result is an error: %+v", msg)
	}
	if counts.registered != 1 || counts.wraps != 1 || counts.ends != 1 {
		t.Fatalf("registered/wrapped/ended = %d/%d/%d, want 1/1/1", counts.registered, counts.wraps, counts.ends)
	}
	want := []string{
		"register", agentcore.EventToolExecutionStart, "execute",
		"end", agentcore.EventToolExecutionEnd,
	}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("call order = %v\nwant %v (register, start, execute, end, toolend)", order, want)
	}
}

// TestExecutorAttachmentCounts is the attachment table: it asserts how many
// registrations and ends each path produces — prepare short-circuits and a nil
// emitter register nothing, a nil OnToolCall executes with no attachment, and a
// start-frame publish failure withdraws the registration it already made.
func TestExecutorAttachmentCounts(t *testing.T) {
	schema := `{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"],"additionalProperties":false}`
	validArgs := json.RawMessage(`{"n":1,"description":"check attachment counts"}`)
	validCall := agentcore.AgentToolCall{ID: "1", Name: "need", Arguments: validArgs}
	cases := []struct {
		name          string
		call          agentcore.AgentToolCall
		emitMode      string // "normal", "nil", "fail-start"
		block         bool
		nilOnToolCall bool
		wantErr       bool
		wantExecuted  bool
		wantCounts    attachmentCounts
	}{
		{
			name:       "prepare short-circuit: unknown tool",
			call:       agentcore.AgentToolCall{ID: "1", Name: "ghost"},
			emitMode:   "normal",
			wantErr:    true,
			wantCounts: attachmentCounts{},
		},
		{
			name:       "prepare short-circuit: validation failure",
			call:       agentcore.AgentToolCall{ID: "1", Name: "need", Arguments: json.RawMessage(`{}`)},
			emitMode:   "normal",
			wantErr:    true,
			wantCounts: attachmentCounts{},
		},
		{
			name:       "prepare short-circuit: beforeToolCall block",
			call:       validCall,
			emitMode:   "normal",
			block:      true,
			wantErr:    true,
			wantCounts: attachmentCounts{},
		},
		{
			name:         "nil emitter registers nothing but executes",
			call:         validCall,
			emitMode:     "nil",
			wantExecuted: true,
			wantCounts:   attachmentCounts{},
		},
		{
			name:          "nil OnToolCall executes without an attachment",
			call:          validCall,
			emitMode:      "normal",
			nilOnToolCall: true,
			wantExecuted:  true,
			wantCounts:    attachmentCounts{},
		},
		{
			name:       "start-frame publish failure withdraws the registration",
			call:       validCall,
			emitMode:   "fail-start",
			wantErr:    true,
			wantCounts: attachmentCounts{registered: 1, wraps: 1, ends: 1},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			executed := 0
			tool := execTool{name: "need", schema: schema, run: func(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
				executed++
				return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("done")}}, nil
			}}
			cfg := newExecCfg(t, tool)
			counts := &attachmentCounts{}
			att := &countingAttachment{counts: counts}
			if !tc.nilOnToolCall {
				cfg.OnToolCall = att.register
			}
			if tc.block {
				cfg.BeforeToolCall = func(context.Context, agentcore.AgentToolCall) *agentcore.BeforeToolCallDecision {
					return &agentcore.BeforeToolCallDecision{Block: true}
				}
			}

			attempts := 0
			var emit agentcore.EmitFunc
			switch tc.emitMode {
			case "normal":
				emit = func(context.Context, agentcore.AgentEvent) error {
					attempts++
					return nil
				}
			case "nil":
				emit = nil
			case "fail-start":
				emit = func(context.Context, agentcore.AgentEvent) error {
					attempts++
					return errors.New("stream closed")
				}
			default:
				t.Fatalf("unknown emit mode %q", tc.emitMode)
			}

			msg, _ := executeToolCall(context.Background(), cfg, tc.call, emit)
			if msg.IsError != tc.wantErr {
				t.Fatalf("result IsError = %t, want %t (%+v)", msg.IsError, tc.wantErr, msg)
			}
			if (executed > 0) != tc.wantExecuted {
				t.Fatalf("executed = %d times, want executed=%t", executed, tc.wantExecuted)
			}
			if *counts != tc.wantCounts {
				t.Fatalf("registered/wrapped/ended = %d/%d/%d, want %d/%d/%d",
					counts.registered, counts.wraps, counts.ends,
					tc.wantCounts.registered, tc.wantCounts.wraps, tc.wantCounts.ends)
			}
			if tc.emitMode == "fail-start" && attempts != 1 {
				t.Fatalf("publish attempts = %d, want 1 (the start frame that failed)", attempts)
			}
		})
	}
}

// nonRetryTool opts out of the executor retry loop even for transient errors.
type nonRetryTool struct{ execTool }

func (nonRetryTool) Retryable() bool { return false }

// failingResultTool returns a ToolFailure carrying structured details so the
// executor preserves the result's content, details and OutcomeIDs.
type failingResultTool struct {
	execTool
	attempts *int32
}

func (f failingResultTool) Execute(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	atomic.AddInt32(f.attempts, 1)
	res := agentcore.AgentToolResult{
		Content:    agentcore.ContentList{agentcore.NewTextContent("detailed failure")},
		Details:    map[string]any{"outcomeId": "out-1"},
		IsError:    true,
		OutcomeIDs: []string{"out-1"},
	}
	return agentcore.AgentToolResult{}, &testToolFailure{msg: "transient upstream reset", result: res}
}

type testToolFailure struct {
	msg    string
	result agentcore.AgentToolResult
}

func (e *testToolFailure) Error() string                         { return e.msg }
func (e *testToolFailure) ToolResult() agentcore.AgentToolResult { return e.result }

func TestExecutorRetryPolicyOptOut(t *testing.T) {
	var attempts int32
	base := execTool{name: "task", run: func(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		atomic.AddInt32(&attempts, 1)
		return agentcore.AgentToolResult{}, syscall.ECONNRESET
	}}
	cfg := newExecCfg(t, nonRetryTool{base})
	msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "task"}, nil)
	if !msg.IsError {
		t.Fatal("expected error result")
	}
	if got := atomic.LoadInt32(&attempts); got != 1 {
		t.Fatalf("Retryable()==false tool must run once, got %d attempts", got)
	}
}

func TestExecutorToolFailurePreservesStructuredResult(t *testing.T) {
	var attempts int32
	tool := failingResultTool{
		execTool: execTool{name: "task"},
		attempts: &attempts,
	}
	cfg := newExecCfg(t, tool)
	// AfterToolCall may override fields, but must not be able to erase OutcomeIDs.
	cfg.AfterToolCall = func(ctx context.Context, call agentcore.AgentToolCall, result agentcore.AgentToolResult, isError bool) *agentcore.AfterToolCallResult {
		d := any(map[string]any{"hooked": true})
		return &agentcore.AfterToolCallResult{Details: &d}
	}
	msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "1", Name: "task"}, nil)
	if !msg.IsError {
		t.Fatal("ToolFailure must produce an error tool result")
	}
	if got := textOf(msg); got != "detailed failure" {
		t.Fatalf("content = %q, want structured failure content", got)
	}
	if len(msg.OutcomeIDs) != 1 || msg.OutcomeIDs[0] != "out-1" {
		t.Fatalf("OutcomeIDs = %v, want [out-1] (hook must not clear it)", msg.OutcomeIDs)
	}
	if got := atomic.LoadInt32(&attempts); got != 1 {
		t.Fatalf("ToolFailure must not be retried: got %d attempts", got)
	}
}
