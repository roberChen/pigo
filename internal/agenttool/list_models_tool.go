// This file implements the list_models built-in tool: a read-only listing of
// the provider names and model IDs a `task` dispatch can name. Every task call
// must state both explicitly, so the model needs a way to discover the exact
// pair instead of guessing a provider (which can also make the resolved context
// window fall back to the conservative 128K default).
//
// The tool is deliberately a thin shell: the renderer lives in the assembly
// layer (internal/cli/run), which can read the provider registry without making
// internal/agenttool import internal/provider (a cycle through cli/config).
package agenttool

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/roberChen/pigo/internal/agentcore"
)

// ListModelsToolName is the name of the provider/model catalog tool.
const ListModelsToolName = "list_models"

// ListModelsTool lists available providers and models. Report is required: it
// receives the optional provider filter (empty means all) and returns the
// rendered listing, or an error whose text becomes a tool error result.
type ListModelsTool struct {
	// Report renders the provider/model catalog for the optional filter.
	Report func(provider string) (string, error)
}

// listModelsArgs is the decoded argument shape.
type listModelsArgs struct {
	Provider string `json:"provider"`
}

// Name implements AgentTool.
func (t *ListModelsTool) Name() string { return ListModelsToolName }

// Description implements AgentTool.
func (t *ListModelsTool) Description() string {
	return "List available provider names and model IDs for `task` dispatch, with the " +
		"resolved context window and where that limit came from. Every `task` call must " +
		"state both `provider` and `model` with exact names from this list: the provider is " +
		"never inferred. Read-only. Optional `provider` filters the list to one provider. " +
		"Custom or unlisted models can be declared with `[[models]]` / `model add`; if a " +
		"model's window shows `conservative fallback`, pass an explicit `context_window` " +
		"or declare its limits."
}

// Schema implements AgentTool.
func (t *ListModelsTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "provider": {
      "type": "string",
      "description": "Optional: restrict the listing to one provider name."
    }
  },
  "additionalProperties": false
}`)
}

// ExecutionMode implements AgentTool. Listing is pure observation, so calls run
// in parallel with other read-only tools.
func (t *ListModelsTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}

// Execute implements AgentTool: decode the optional filter, delegate rendering
// and return the listing as text. An unconfigured renderer degrades to an
// explanatory tool error rather than a Go error.
func (t *ListModelsTool) Execute(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	a, bad := decodeArgs[listModelsArgs](args, ListModelsToolName)
	if bad != nil {
		return *bad, nil
	}
	if t.Report == nil {
		return errorResult(ListModelsToolName + ": no provider/model catalog is wired in this run"), nil
	}
	text, err := t.Report(strings.TrimSpace(a.Provider))
	if err != nil {
		return errorResult(ListModelsToolName + ": " + err.Error()), nil
	}
	if strings.TrimSpace(text) == "" {
		text = ListModelsToolName + ": no providers or models are available"
	}
	return agentcore.AgentToolResult{
		Content: agentcore.ContentList{agentcore.NewTextContent(text)},
		Details: map[string]any{"provider": strings.ToLower(strings.TrimSpace(a.Provider))},
	}, nil
}
