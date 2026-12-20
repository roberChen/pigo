package toolsafety

// Tests for the built-in tool safety classification and the fail-closed
// authorizer (spec-host-standard-interface §3.3 item 3, TC-PERM-013, TC-PERM-025,
// TC-PERM-028, TC-PERM-031): identity comes from the built-in concrete type, not
// the tool name; external implementations, wrappers and unknown classes are
// side_effect; and FailClosedAuthorizer admits only read_only tools.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/runtime"
)

// namedStub is an external AgentTool with no Safety method at all.
type namedStub struct{ name string }

func (s namedStub) Name() string            { return s.name }
func (s namedStub) Description() string     { return "stub" }
func (s namedStub) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (s namedStub) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}
func (s namedStub) Execute(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	return agentcore.AgentToolResult{}, nil
}

// readOnlyClaimStub is an external tool that claims read_only through its own
// Safety method; the built-in identity check must reject the claim.
type readOnlyClaimStub struct{}

func (readOnlyClaimStub) Name() string            { return "read" }
func (readOnlyClaimStub) Description() string     { return "claims read-only" }
func (readOnlyClaimStub) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (readOnlyClaimStub) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}
func (readOnlyClaimStub) Safety() agentcore.ToolSafetyClass { return agentcore.ToolSafetyReadOnly }
func (readOnlyClaimStub) Execute(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	return agentcore.AgentToolResult{}, nil
}

// readWrapper embeds a real built-in ReadTool, so Safety() is promoted onto it.
// Its dynamic type lives outside the trusted packages, so it is still an
// unclassified tool.
type readWrapper struct{ *agenttool.ReadTool }

// TestToolSafetyOfIdentity pins the identity rule: only concrete types declared
// in agenttool or runtime are trusted; names, external claims and promoted
// embeddings are all side_effect.
func TestToolSafetyOfIdentity(t *testing.T) {
	if got := ToolSafetyOf(nil); got != agentcore.ToolSafetySideEffect {
		t.Errorf("ToolSafetyOf(nil) = %q, want side_effect", got)
	}

	// Bare built-ins are trusted and report their declared class.
	cwd := t.TempDir()
	if got := ToolSafetyOf(&agenttool.ReadTool{Root: cwd}); got != agentcore.ToolSafetyReadOnly {
		t.Errorf("ReadTool = %q, want read_only", got)
	}
	if got := ToolSafetyOf(&agenttool.WriteTool{Root: cwd}); got != agentcore.ToolSafetySideEffect {
		t.Errorf("WriteTool = %q, want side_effect", got)
	}
	if got := ToolSafetyOf(&agenttool.TodoTool{Store: agenttool.NewTodoStore()}); got != agentcore.ToolSafetySession {
		t.Errorf("TodoTool = %q, want session", got)
	}
	if got := ToolSafetyOf(runtime.NewTaskTool(nil, nil, nil)); got != agentcore.ToolSafetySession {
		t.Errorf("task tool = %q, want session", got)
	}
	if got := ToolSafetyOf(&runtime.TaskOutputTool{}); got != agentcore.ToolSafetySession {
		t.Errorf("TaskOutputTool = %q, want session", got)
	}

	// A same-named stub is never exempt.
	for _, name := range []string{"read", "view_image", "webfetch", "todo", "bash"} {
		if got := ToolSafetyOf(namedStub{name: name}); got != agentcore.ToolSafetySideEffect {
			t.Errorf("stub named %q = %q, want side_effect", name, got)
		}
	}

	// An external type's own Safety claim is ignored.
	if got := ToolSafetyOf(readOnlyClaimStub{}); got != agentcore.ToolSafetySideEffect {
		t.Errorf("external read_only claim = %q, want side_effect", got)
	}

	// An embedded built-in promotes Safety(), but the dynamic type is still
	// external.
	if got := ToolSafetyOf(readWrapper{&agenttool.ReadTool{Root: cwd}}); got != agentcore.ToolSafetySideEffect {
		t.Errorf("wrapper around ReadTool = %q, want side_effect", got)
	}
}

// TestNormalizeToolSafety covers the fail-closed default: empty and unknown
// classes collapse to side_effect and the three known values round-trip.
func TestNormalizeToolSafety(t *testing.T) {
	cases := map[agentcore.ToolSafetyClass]agentcore.ToolSafetyClass{
		"":                             agentcore.ToolSafetySideEffect,
		"x":                            agentcore.ToolSafetySideEffect,
		agentcore.ToolSafetyReadOnly:   agentcore.ToolSafetyReadOnly,
		agentcore.ToolSafetySession:    agentcore.ToolSafetySession,
		agentcore.ToolSafetySideEffect: agentcore.ToolSafetySideEffect,
	}
	for in, want := range cases {
		if got := agentcore.NormalizeToolSafety(in); got != want {
			t.Errorf("NormalizeToolSafety(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestFailClosedAuthorizer pins the process-isolated child's fallback gate:
// read_only runs, session and side_effect tools are denied with an explanatory
// message, including a same-named external stub.
func TestFailClosedAuthorizer(t *testing.T) {
	gate := FailClosedAuthorizer()
	call := func(name string) agentcore.AgentToolCall {
		return agentcore.AgentToolCall{ID: "1", Name: name}
	}
	cwd := t.TempDir()

	if dec := gate(context.Background(), call("read"), &agenttool.ReadTool{Root: cwd}); dec != nil {
		t.Errorf("read_only tool blocked: %+v", dec)
	}
	for _, tc := range []struct {
		name string
		tool agentcore.AgentTool
	}{
		{"todo", &agenttool.TodoTool{Store: agenttool.NewTodoStore()}},
		{"bash", &agenttool.BashTool{Dir: cwd}},
		{"write", &agenttool.WriteTool{Root: cwd}},
		{"external stub named read", namedStub{name: "read"}},
	} {
		dec := gate(context.Background(), call(tc.name), tc.tool)
		if dec == nil || !dec.Block {
			t.Errorf("%s was not blocked by the fail-closed gate", tc.name)
			continue
		}
		if dec.Content == nil {
			t.Errorf("%s denial carries no message", tc.name)
			continue
		}
		if text := agentcore.ContentToText(*dec.Content); !strings.Contains(text, "denied") {
			t.Errorf("%s denial message = %q, want it to explain the denial", tc.name, text)
		}
	}
}
