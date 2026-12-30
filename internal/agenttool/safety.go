// This file declares the side-effect safety class of every built-in tool in
// this package (spec-host-standard-interface §3.3 item 3). The classification
// lives on each concrete tool type itself — the single source of truth — so
// internal/toolsafety can trust the dynamic type's package path and Safety()
// without maintaining a name map that could drift from the tool set.
package agenttool

import "github.com/roberChen/pigo/internal/agentcore"

// Read-only tools: observe or ask, never mutate host or session state.
func (*ReadTool) Safety() agentcore.ToolSafetyClass       { return agentcore.ToolSafetyReadOnly }
func (*ViewImageTool) Safety() agentcore.ToolSafetyClass  { return agentcore.ToolSafetyReadOnly }
func (*GrepTool) Safety() agentcore.ToolSafetyClass       { return agentcore.ToolSafetyReadOnly }
func (*FindTool) Safety() agentcore.ToolSafetyClass       { return agentcore.ToolSafetyReadOnly }
func (*LsTool) Safety() agentcore.ToolSafetyClass         { return agentcore.ToolSafetyReadOnly }
func (*WebFetchTool) Safety() agentcore.ToolSafetyClass   { return agentcore.ToolSafetyReadOnly }
func (*WebSearchTool) Safety() agentcore.ToolSafetyClass  { return agentcore.ToolSafetyReadOnly }
func (*ConfigTool) Safety() agentcore.ToolSafetyClass     { return agentcore.ToolSafetyReadOnly }
func (*ListModelsTool) Safety() agentcore.ToolSafetyClass { return agentcore.ToolSafetyReadOnly }
func (*BashJobsTool) Safety() agentcore.ToolSafetyClass   { return agentcore.ToolSafetyReadOnly }
func (*QuestionTool) Safety() agentcore.ToolSafetyClass   { return agentcore.ToolSafetyReadOnly }

// Session tools: change only in-session orchestration state.
func (*TodoTool) Safety() agentcore.ToolSafetyClass           { return agentcore.ToolSafetySession }
func (*BashOutputTool) Safety() agentcore.ToolSafetyClass     { return agentcore.ToolSafetySession }
func (*scheduleCreateTool) Safety() agentcore.ToolSafetyClass { return agentcore.ToolSafetySession }
func (*scheduleListTool) Safety() agentcore.ToolSafetyClass   { return agentcore.ToolSafetySession }
func (*scheduleDeleteTool) Safety() agentcore.ToolSafetyClass { return agentcore.ToolSafetySession }
func (*GoalCompleteTool) Safety() agentcore.ToolSafetyClass   { return agentcore.ToolSafetySession }
func (*GoalBlockedTool) Safety() agentcore.ToolSafetyClass    { return agentcore.ToolSafetySession }

// Side-effect tools: write host files, spawn processes or touch external state.
func (*BashTool) Safety() agentcore.ToolSafetyClass         { return agentcore.ToolSafetySideEffect }
func (*BashKillTool) Safety() agentcore.ToolSafetyClass     { return agentcore.ToolSafetySideEffect }
func (*WriteTool) Safety() agentcore.ToolSafetyClass        { return agentcore.ToolSafetySideEffect }
func (*EditTool) Safety() agentcore.ToolSafetyClass         { return agentcore.ToolSafetySideEffect }
func (*MemorySearchTool) Safety() agentcore.ToolSafetyClass { return agentcore.ToolSafetySideEffect }
