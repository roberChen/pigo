// This file defines the tool safety classification and the AuthorizeToolCall
// seam (spec-host-standard-interface §3.3 item 3): built-in tools declare their
// side-effect class on their own concrete type, and the executor calls the
// authorizer with the final arguments and the already-resolved tool object.
package agentcore

import "context"

// ToolSafetyClass classifies a tool by what it may change. It governs the
// permission gate: read_only tools always run, session tools only change
// in-session orchestration state, and side_effect tools (and everything
// unclassified) require trust or an explicit approval.
type ToolSafetyClass string

const (
	// ToolSafetyReadOnly tools only observe or ask the operator; they never
	// change host or session state.
	ToolSafetyReadOnly ToolSafetyClass = "read_only"
	// ToolSafetySession tools only change in-session orchestration state
	// (todo list, reminders, goal status, job read cursors, sub-agent dispatch).
	// They need no approval unless DenySideEffects is active.
	ToolSafetySession ToolSafetyClass = "session"
	// ToolSafetySideEffect tools write host files, spawn processes or perform
	// network writes; any unclassified tool defaults here.
	ToolSafetySideEffect ToolSafetyClass = "side_effect"
)

// ToolSafety is the optional interface a built-in tool implements to declare
// its class. Safety must be implemented on the concrete built-in type itself;
// external types that merely embed a built-in tool are rejected by
// toolsafety.ToolSafetyOf because their dynamic type is not a built-in package
// type.
type ToolSafety interface {
	Safety() ToolSafetyClass
}

// NormalizeToolSafety maps an unknown or empty class to side_effect, the
// fail-closed default. It never returns an unrecognized value.
func NormalizeToolSafety(class ToolSafetyClass) ToolSafetyClass {
	switch class {
	case ToolSafetyReadOnly, ToolSafetySession, ToolSafetySideEffect:
		return class
	}
	return ToolSafetySideEffect
}

// AuthorizeToolCallFunc is the permission gate seam. The executor calls it
// after BeforeToolCall has run and its UpdatedInput has been re-validated,
// with the final call arguments and the same resolved tool object that will be
// executed. Returning nil allows the call; returning a decision with Block=true
// denies it. UpdatedInput is ignored (argument rewriting belongs to
// BeforeToolCall only).
type AuthorizeToolCallFunc func(ctx context.Context, call AgentToolCall, tool AgentTool) *BeforeToolCallDecision
