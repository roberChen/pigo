package runtime

// Tests for sub-agent permission-gate inheritance (spec-host-standard-interface
// §3.3 item 3, TC-PERM-016): a goroutine-mode child's tool calls pass through the
// parent session's AuthorizeToolCall gate. Both inheritance paths are covered —
// the value captured by the run-config factory, and the late-bound gate installed
// with SetAuthorize after the tool set was assembled.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/provider"
)

// gateTool is a minimal AgentTool whose execution is observable and that carries
// no safety declaration of its own; the gate under test decides what to do with
// it. It is intentionally not a built-in type, so the test never depends on
// toolsafety classification.
type gateTool struct {
	name  string
	ran   *int
	extra *[]string
}

func (g gateTool) Name() string        { return g.name }
func (g gateTool) Description() string { return "gate fixture" }
func (g gateTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{}}`)
}
func (g gateTool) ExecutionMode() agentcore.ToolExecutionMode { return agentcore.ToolExecutionParallel }
func (g gateTool) Execute(_ context.Context, _ string, _ json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	*g.ran = *g.ran + 1
	if g.extra != nil {
		*g.extra = append(*g.extra, g.name)
	}
	return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("ran " + g.name)}}, nil
}

// blockingGate is an AuthorizeToolCallFunc that blocks every call whose name is
// in deny, recording what it saw.
func blockingGate(deny map[string]bool, seen *[]string) agentcore.AuthorizeToolCallFunc {
	return func(_ context.Context, call agentcore.AgentToolCall, tool agentcore.AgentTool) *agentcore.BeforeToolCallDecision {
		*seen = append(*seen, call.Name)
		if tool == nil || deny[call.Name] {
			content := agentcore.ContentList{agentcore.NewTextContent("denied: " + call.Name)}
			return &agentcore.BeforeToolCallDecision{Block: true, Content: &content}
		}
		return nil
	}
}

// childScript builds a child provider whose single turn calls toolName and whose
// second turn ends the run.
func childScript(toolName, args string) *fauxProvider {
	return &fauxProvider{
		name:   "faux-child",
		models: []provider.Model{{Provider: "faux-child", ID: "child"}},
		turns: []fauxTurn{
			toolCallTurn("c1", toolName, args),
			textTurn("child done"),
		},
	}
}

// TestSubAgentInheritsFactoryAuthorizer verifies a goroutine child's tool call
// goes through the AuthorizeToolCall gate its factory placed on the child
// RunConfig: an allowed call runs, a blocked call returns the gate's message and
// the tool never executes.
func TestSubAgentInheritsFactoryAuthorizer(t *testing.T) {
	for _, tc := range []struct {
		name    string
		deny    bool
		wantRun bool
	}{
		{name: "allowed", deny: false, wantRun: true},
		{name: "denied", deny: true, wantRun: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ran := 0
			tool := gateTool{name: "side_effect_tool", ran: &ran}
			child := childScript("side_effect_tool", `{"description":"run the side-effect tool"}`)
			var seen []string
			gate := blockingGate(map[string]bool{"side_effect_tool": tc.deny}, &seen)

			sub := NewSubAgentTool(SubAgentSpec{
				Name: "child",
				NewRunConfig: func() RunConfig {
					cfg := newFauxRunCfg(child, tool)
					cfg.Batch.ToolExecutorConfig.AuthorizeToolCall = gate
					return cfg
				},
			})
			_, err := sub.Execute(context.Background(), "call-1", json.RawMessage(`{"prompt":"go","mode":"sync"}`), nil)
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if len(seen) != 1 || seen[0] != "side_effect_tool" {
				t.Fatalf("gate saw %v, want exactly [side_effect_tool]", seen)
			}
			if got := ran > 0; got != tc.wantRun {
				t.Errorf("tool ran = %v, want %v", got, tc.wantRun)
			}
			if wt := child.writtenToolResultContaining("denied: side_effect_tool"); tc.deny && wt == "" {
				t.Errorf("child transcript does not carry the gate's denial message")
			}
		})
	}
}

// TestSubAgentLateBoundAuthorizer verifies SetAuthorize installs the parent gate
// after construction: the child's factory captured no gate, yet the late-bound
// value still governs the child's tool call. It also verifies a WithResolve copy
// shares the same cell, which is what lets the host attach the gate to the
// generic task tool.
func TestSubAgentLateBoundAuthorizer(t *testing.T) {
	ran := 0
	tool := gateTool{name: "side_effect_tool", ran: &ran}
	child := childScript("side_effect_tool", `{"description":"run the side-effect tool"}`)
	var seen []string
	gate := blockingGate(map[string]bool{"side_effect_tool": true}, &seen)

	sub := NewSubAgentTool(SubAgentSpec{
		Name: "child",
		NewRunConfig: func() RunConfig {
			return newFauxRunCfg(child, tool)
		},
	})
	// The copy is what a host's generic task tool looks like after WithResolve.
	copied := sub.WithResolve(func(SubAgentOverrides) (SubAgentSpec, error) {
		return SubAgentSpec{
			Name:         "resolved",
			NewRunConfig: sub.spec.NewRunConfig,
		}, nil
	})
	sub.SetAuthorize(gate)

	if _, err := copied.Execute(context.Background(), "call-1", json.RawMessage(`{"prompt":"go","mode":"sync"}`), nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(seen) != 1 || seen[0] != "side_effect_tool" {
		t.Fatalf("gate saw %v, want exactly [side_effect_tool]", seen)
	}
	if ran != 0 {
		t.Errorf("tool ran %d times under a denying late-bound gate, want 0", ran)
	}
}

// writtenToolResultContaining reports whether any message in the child's last
// request context carries text. The child provider records the shaped context of
// each turn, so the tool result fed back to the model is inspectable without
// touching loop internals.
func (p *fauxProvider) writtenToolResultContaining(text string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, req := range p.requests {
		for _, msg := range req.Context.Messages {
			var content agentcore.ContentList
			switch m := msg.(type) {
			case agentcore.UserMessage:
				content = m.Content
			case agentcore.AssistantMessage:
				content = m.Content
			case agentcore.ToolResultMessage:
				content = m.Content
			default:
				continue
			}
			s := agentcore.ContentToText(content)
			if strings.Contains(s, text) {
				return s
			}
		}
	}
	return ""
}
