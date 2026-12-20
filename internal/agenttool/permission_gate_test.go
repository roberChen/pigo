package agenttool

// Tests for the executor's AuthorizeToolCall seam (spec-host-standard-interface
// §3.3 item 3, TC-PERM-029, TC-PERM-030, TC-PERM-031, TC-PERM-032): the gate
// runs after schema validation and PreToolUse hooks on the final arguments and
// the already-resolved tool object, its UpdatedInput is ignored, every
// short-circuit path (unknown tool, schema failure, hook block, gate deny)
// emits no tool.start / tool.end and registers no attachment, and the executor
// never re-resolves the tool by name after the gate.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

// gateTestSchema has one required numeric field; the registry additionally
// requires the shared description field on registration.
const gateTestSchema = `{"type":"object","properties":{"n":{"type":"integer"},"label":{"type":"string"}},"required":["n"],"additionalProperties":false}`

// recordingGateTool is an execTool that records the exact object Execute ran on.
func recordingGateTool(name string, ran *[]string) *execTool {
	tool := &execTool{name: name, schema: gateTestSchema}
	tool.run = func(_ context.Context, _ string, args json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		*ran = append(*ran, name+":"+string(args))
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("ran " + name)}}, nil
	}
	return tool
}

// eventCollector records the event types emitted and the event payloads.
type eventCollector struct {
	types []string
	evs   []agentcore.AgentEvent
}

func (c *eventCollector) emit(_ context.Context, ev agentcore.AgentEvent) error {
	c.types = append(c.types, ev.EventType())
	c.evs = append(c.evs, ev)
	return nil
}

// TestAuthorizeToolCallOrderAndFinalArgs pins TC-PERM-032 and TC-PERM-029 at
// the seam: schema validation runs first, the PreToolUse hook may rewrite the
// arguments and the rewrite is re-validated, then AuthorizeToolCall sees the
// final arguments and the resolved tool. The gate's own UpdatedInput is
// ignored: the tool executes with the hook's rewritten arguments, never the
// gate's.
func TestAuthorizeToolCallOrderAndFinalArgs(t *testing.T) {
	var ran []string
	tool := recordingGateTool("guarded", &ran)
	cfg := newExecCfg(t, tool)

	var order []string
	cfg.BeforeToolCall = func(_ context.Context, call agentcore.AgentToolCall) *agentcore.BeforeToolCallDecision {
		order = append(order, "before")
		if string(call.Arguments) != `{"n":1,"description":"run it"}` {
			t.Errorf("BeforeToolCall saw %s, want the validated original args", call.Arguments)
		}
		return &agentcore.BeforeToolCallDecision{UpdatedInput: json.RawMessage(`{"n":2,"description":"run it"}`)}
	}

	var gateArgs string
	var gateTool agentcore.AgentTool
	cfg.AuthorizeToolCall = func(_ context.Context, call agentcore.AgentToolCall, got agentcore.AgentTool) *agentcore.BeforeToolCallDecision {
		order = append(order, "authorize")
		gateArgs = string(call.Arguments)
		gateTool = got
		// The gate may not rewrite arguments: this must be ignored.
		return &agentcore.BeforeToolCallDecision{UpdatedInput: json.RawMessage(`{"n":999,"description":"run it"}`)}
	}

	emit := &eventCollector{}
	call := agentcore.AgentToolCall{ID: "c1", Name: "guarded", Arguments: json.RawMessage(`{"n":1,"description":"run it"}`)}
	msg, _ := executeToolCall(context.Background(), cfg, call, emit.emit)

	if strings.Join(order, ",") != "before,authorize" {
		t.Fatalf("call order = %v, want before,authorize", order)
	}
	if gateArgs != `{"n":2,"description":"run it"}` {
		t.Errorf("AuthorizeToolCall args = %s, want the hook-rewritten args", gateArgs)
	}
	if gateTool != agentcore.AgentTool(tool) {
		t.Errorf("AuthorizeToolCall tool = %p, want the exact resolved tool %p", gateTool, tool)
	}
	if len(ran) != 1 || ran[0] != `guarded:{"n":2,"description":"run it"}` {
		t.Errorf("executed = %v, want the hook-rewritten args (gate UpdatedInput ignored)", ran)
	}
	if msg.IsError {
		t.Fatalf("allowed call produced an error result: %+v", msg)
	}
	if got := strings.Join(emit.types, ","); got != agentcore.EventToolExecutionStart+","+agentcore.EventToolExecutionEnd {
		t.Errorf("emitted = %s, want start then end", got)
	}
}

// TestAuthorizeToolCallShortCircuits pins TC-PERM-031 and TC-PERM-032: the
// short-circuit paths emit no start/end, register no attachment, and the
// schema-invalid and unknown-tool paths never reach the authorization gate.
func TestAuthorizeToolCallShortCircuits(t *testing.T) {
	validArgs := json.RawMessage(`{"n":1,"description":"run it"}`)
	cases := []struct {
		name          string
		call          agentcore.AgentToolCall
		beforeBlock   bool
		gateBlock     bool
		gateJSONBad   bool
		wantGateCalls int
		wantBefore    int
		wantErrText   string
	}{
		{
			name:          "unknown tool",
			call:          agentcore.AgentToolCall{ID: "c1", Name: "ghost"},
			wantGateCalls: 0,
			wantBefore:    0,
			wantErrText:   "unknown tool",
		},
		{
			name:          "schema invalid",
			call:          agentcore.AgentToolCall{ID: "c1", Name: "guarded", Arguments: json.RawMessage(`{"n":"bad","description":"run it"}`)},
			wantGateCalls: 0,
			wantBefore:    0,
			wantErrText:   "n",
		},
		{
			name:          "hook block",
			call:          agentcore.AgentToolCall{ID: "c1", Name: "guarded", Arguments: validArgs},
			beforeBlock:   true,
			wantGateCalls: 0,
			wantBefore:    1,
			wantErrText:   "blocked by test hook",
		},
		{
			name:          "gate deny",
			call:          agentcore.AgentToolCall{ID: "c1", Name: "guarded", Arguments: validArgs},
			gateBlock:     true,
			wantGateCalls: 1,
			wantBefore:    1,
			wantErrText:   "permission denied",
		},
		{
			name:          "hook rewrite breaks schema",
			call:          agentcore.AgentToolCall{ID: "c1", Name: "guarded", Arguments: validArgs},
			beforeBlock:   false,
			gateJSONBad:   true,
			wantGateCalls: 0,
			wantBefore:    1,
			wantErrText:   "n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ran := 0
			tool := &execTool{name: "guarded", schema: gateTestSchema}
			tool.run = func(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
				ran++
				return agentcore.AgentToolResult{}, nil
			}
			cfg := newExecCfg(t, tool)
			var beforeCalls, gateCalls, attachCalls int
			if tc.wantBefore > 0 || tc.beforeBlock || tc.gateJSONBad {
				cfg.BeforeToolCall = func(_ context.Context, call agentcore.AgentToolCall) *agentcore.BeforeToolCallDecision {
					beforeCalls++
					if tc.beforeBlock {
						content := agentcore.ContentList{agentcore.NewTextContent("blocked by test hook")}
						return &agentcore.BeforeToolCallDecision{Block: true, Content: &content}
					}
					if tc.gateJSONBad {
						return &agentcore.BeforeToolCallDecision{UpdatedInput: json.RawMessage(`{"n":"oops","description":"run it"}`)}
					}
					return nil
				}
			}
			cfg.AuthorizeToolCall = func(_ context.Context, call agentcore.AgentToolCall, _ agentcore.AgentTool) *agentcore.BeforeToolCallDecision {
				gateCalls++
				if tc.gateBlock {
					content := agentcore.ContentList{agentcore.NewTextContent("permission denied by operator")}
					return &agentcore.BeforeToolCallDecision{Block: true, Content: &content}
				}
				return nil
			}
			cfg.OnToolCall = func(agentcore.AgentToolCall) agentcore.ToolCallAttachment {
				attachCalls++
				return &countingAttachment{counts: &attachmentCounts{}}
			}

			emit := &eventCollector{}
			msg, _ := executeToolCall(context.Background(), cfg, tc.call, emit.emit)

			if ran != 0 {
				t.Errorf("tool executed %d times on a short-circuited call, want 0", ran)
			}
			if gateCalls != tc.wantGateCalls {
				t.Errorf("AuthorizeToolCall calls = %d, want %d", gateCalls, tc.wantGateCalls)
			}
			if beforeCalls != tc.wantBefore {
				t.Errorf("BeforeToolCall calls = %d, want %d", beforeCalls, tc.wantBefore)
			}
			if attachCalls != 0 {
				t.Errorf("OnToolCall calls = %d, want 0: a call that never starts registers nothing", attachCalls)
			}
			if len(emit.types) != 0 {
				t.Errorf("emitted events = %v, want none (no orphan tool.end)", emit.types)
			}
			if !msg.IsError {
				t.Fatalf("short-circuited call should be an error result: %+v", msg)
			}
			if text := textOf(msg); !strings.Contains(text, tc.wantErrText) {
				t.Errorf("error result = %q, want it to mention %q", text, tc.wantErrText)
			}
		})
	}
}

// TestAuthorizeToolCallResolvedOnce pins TC-PERM-030: the executor resolves the
// tool once and hands the same object to the gate and to Execute, even when the
// registry is mutated while the gate is running. There is no second lookup.
func TestAuthorizeToolCallResolvedOnce(t *testing.T) {
	cfg := ToolExecutorConfig{Registry: NewToolRegistry()}
	original := &execTool{name: "guarded", schema: gateTestSchema}
	var originalRan, replacementRan int
	original.run = func(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		originalRan++
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("original")}}, nil
	}
	replacement := &execTool{name: "guarded", schema: gateTestSchema}
	replacement.run = func(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		replacementRan++
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("replacement")}}, nil
	}
	if err := cfg.Registry.Register(original); err != nil {
		t.Fatalf("register: %v", err)
	}

	var gateSaw agentcore.AgentTool
	cfg.AuthorizeToolCall = func(_ context.Context, _ agentcore.AgentToolCall, tool agentcore.AgentTool) *agentcore.BeforeToolCallDecision {
		gateSaw = tool
		// Swap the registry entry while the gate is running: the executor must
		// still run the object it already resolved.
		cfg.Registry.Unregister("guarded")
		if err := cfg.Registry.Register(replacement); err != nil {
			t.Errorf("register replacement: %v", err)
		}
		return nil
	}

	msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "c1", Name: "guarded", Arguments: json.RawMessage(`{"n":1,"description":"run it"}`)}, nil)
	if gateSaw != agentcore.AgentTool(original) {
		t.Errorf("gate received %p, want the originally resolved tool %p", gateSaw, original)
	}
	if originalRan != 1 || replacementRan != 0 {
		t.Errorf("executed original=%d replacement=%d, want 1/0 (no re-resolution by name)", originalRan, replacementRan)
	}
	if text := textOf(msg); text != "original" {
		t.Errorf("result = %q, want the original tool's output", text)
	}
}

// TestAuthorizeToolCallSeesErrorResultFromTool pins the boundary: a gate that
// returns nil lets a failing tool surface its error normally, while a deny is
// returned to the model as an error result the model can continue after.
func TestAuthorizeToolCallSeesErrorResultFromTool(t *testing.T) {
	tool := &execTool{name: "guarded", schema: gateTestSchema}
	tool.run = func(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		return agentcore.AgentToolResult{}, errors.New("kaboom")
	}
	cfg := newExecCfg(t, tool)
	cfg.AuthorizeToolCall = func(context.Context, agentcore.AgentToolCall, agentcore.AgentTool) *agentcore.BeforeToolCallDecision {
		return nil
	}
	msg, _ := executeToolCall(context.Background(), cfg, agentcore.AgentToolCall{ID: "c1", Name: "guarded", Arguments: json.RawMessage(`{"n":1,"description":"run it"}`)}, nil)
	if !msg.IsError || !strings.Contains(textOf(msg), "kaboom") {
		t.Fatalf("allowed failing tool = %+v, want its own error result", msg)
	}
}
