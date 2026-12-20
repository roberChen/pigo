// This file declares the safety class of the built-in tools owned by the runtime
// package (spec-host-standard-interface §3.3 item 3): task_output and the
// sub-agent tool are session-scoped orchestration tools.
package runtime

import "github.com/roberChen/pigo/internal/agentcore"

// Safety marks task_output as session-scoped: reading a job advances only the
// in-session job registry cursor.
func (*TaskOutputTool) Safety() agentcore.ToolSafetyClass {
	return agentcore.ToolSafetySession
}

// Safety marks every sub-agent tool (the generic task tool and every configured
// agent tool) as session-scoped: spawning a child touches only in-session state;
// the child's own tool calls each pass through the same permission gate.
func (*SubAgentTool) Safety() agentcore.ToolSafetyClass {
	return agentcore.ToolSafetySession
}
