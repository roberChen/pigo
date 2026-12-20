// Package toolsafety classifies built-in tools by side-effect class
// (spec-host-standard-interface §3.3 item 3).
//
// It is a leaf adapter: only agentcore and the standard library are imported.
// The classification trusts Safety() only on concrete built-in tool types
// (agenttool.* and runtime.*), checked by package path string comparison so this
// package does not import the tool packages themselves. Any other type — an
// MCP tool, a plugin tool, an SDK adapter, a wrapper embedding a built-in, or a
// same-named stub — is side_effect, fail-closed.
package toolsafety

import (
	"context"
	"reflect"

	"github.com/roberChen/pigo/internal/agentcore"
)

// Built-in tool package paths whose concrete types are trusted to declare
// Safety(). The strings are compared, never imported, so toolsafety stays a
// leaf that satisfies the §3.5 dependency rule.
const (
	agenttoolPkg = "github.com/roberChen/pigo/internal/agenttool"
	runtimePkg   = "github.com/roberChen/pigo/internal/runtime"
)

// ToolSafetyOf returns tool's safety class. The dynamic concrete type must be
// declared in agenttool or runtime and implement agentcore.ToolSafety;
// everything else (including nil, wrappers and external implementations) is
// side_effect.
func ToolSafetyOf(tool agentcore.AgentTool) agentcore.ToolSafetyClass {
	if tool == nil {
		return agentcore.ToolSafetySideEffect
	}
	t := reflect.TypeOf(tool)
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.PkgPath() != agenttoolPkg && t.PkgPath() != runtimePkg {
		return agentcore.ToolSafetySideEffect
	}
	s, ok := tool.(agentcore.ToolSafety)
	if !ok {
		return agentcore.ToolSafetySideEffect
	}
	return agentcore.NormalizeToolSafety(s.Safety())
}

// FailClosedAuthorizer builds an AuthorizeToolCallFunc that only admits
// read_only tools. It is the fallback for a context that cannot forward a
// permission request back to the owner (process-isolated sub-agents before the
// RPC seam exists): session and side_effect calls are denied with an
// explanatory result.
func FailClosedAuthorizer() agentcore.AuthorizeToolCallFunc {
	return func(_ context.Context, call agentcore.AgentToolCall, tool agentcore.AgentTool) *agentcore.BeforeToolCallDecision {
		if ToolSafetyOf(tool) == agentcore.ToolSafetyReadOnly {
			return nil
		}
		msg := "tool \"" + call.Name + "\" denied: this sub-agent cannot forward permission requests to the parent"
		content := agentcore.ContentList{agentcore.NewTextContent(msg)}
		return &agentcore.BeforeToolCallDecision{Block: true, Content: &content}
	}
}
