// This file implements C16's approximate fixed request overhead estimator:
// the system prompt plus every advertised tool's name, description and schema.
// It is an estimate (0 when there is nothing to measure), not a provider-exact
// tokenizer; ResolvedBudget subtracts it before trigger/fit calculations.
package run

import (
	"github.com/roberChen/pigo/internal/agentcore"
)

// OverheadTokens estimates the fixed request overhead for this environment's
// actual system prompt and tools.
func (e Env) OverheadTokens() int {
	return EstimateOverheadTokens(e.SysPrompt, e.Tools)
}

// EstimateOverheadTokens returns an approximate token count for the system
// prompt and tool schemas that accompany every request. The heuristic matches
// the compaction package's conservative 4-bytes-per-token rule.
func EstimateOverheadTokens(systemPrompt string, tools []agentcore.AgentTool) int {
	chars := len(systemPrompt)
	for _, tool := range tools {
		if tool == nil {
			continue
		}
		chars += len(tool.Name()) + len(tool.Description())
		schema := tool.Schema()
		// The provider advertises the call-description contract on the schema;
		// account for that transformed form when it is valid JSON.
		if len(schema) > 0 {
			chars += len(agentcore.WithCallDescription(tool.Name(), schema))
		}
	}
	if chars <= 0 {
		return 0
	}
	return (chars + 3) / 4
}
