// Tests for the list_models tool: its metadata, schema, filter argument and
// renderer wiring. The catalog itself is rendered by internal/cli/run and tested
// there.
package agenttool

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

// runListModelsTool executes the tool and returns its text result.
func runListModelsTool(t *testing.T, tool *ListModelsTool, args string) string {
	t.Helper()
	res, err := tool.Execute(context.Background(), "call-1", json.RawMessage(args), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(res.Content) != 1 {
		t.Fatalf("got %d content blocks, want 1", len(res.Content))
	}
	text, ok := res.Content[0].(agentcore.TextContent)
	if !ok {
		t.Fatalf("content block is %T, want TextContent", res.Content[0])
	}
	return text.Text
}

func TestListModelsToolMetadata(t *testing.T) {
	tool := &ListModelsTool{Report: func(string) (string, error) { return "catalog", nil }}
	if got := tool.Name(); got != ListModelsToolName {
		t.Errorf("Name() = %q, want %q", got, ListModelsToolName)
	}
	if tool.ExecutionMode() != agentcore.ToolExecutionParallel {
		t.Errorf("ExecutionMode() = %v, want parallel", tool.ExecutionMode())
	}
	if !strings.Contains(tool.Description(), "Read-only") {
		t.Errorf("Description() should say read-only, got %q", tool.Description())
	}
	if !strings.Contains(tool.Description(), "task") || !strings.Contains(tool.Description(), "provider") || !strings.Contains(tool.Description(), "model") {
		t.Errorf("Description() should explain the task provider/model contract: %q", tool.Description())
	}
	var schema struct {
		Type       string `json:"type"`
		Properties struct {
			Provider json.RawMessage `json:"provider"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(tool.Schema(), &schema); err != nil {
		t.Fatalf("schema is not valid JSON: %v", err)
	}
	if schema.Type != "object" || len(schema.Properties.Provider) == 0 {
		t.Errorf("schema = %+v, want object with provider property", schema)
	}
}

func TestListModelsToolPassesFilterAndErrors(t *testing.T) {
	var got string
	tool := &ListModelsTool{Report: func(provider string) (string, error) {
		got = provider
		if provider == "bad" {
			return "", &testCatalogError{msg: "unknown provider \"bad\""}
		}
		return "provider: " + provider, nil
	}}
	if text := runListModelsTool(t, tool, `{}`); text != "provider: " {
		t.Errorf("default result = %q, want all providers", text)
	}
	if text := runListModelsTool(t, tool, `{"provider":" DeepSeek "}`); text != "provider: DeepSeek" || got != "DeepSeek" {
		t.Errorf("filtered result = %q, got filter %q, want trimmed DeepSeek", text, got)
	}
	if text := runListModelsTool(t, tool, `{"provider":"bad"}`); !strings.Contains(text, "unknown provider") {
		t.Errorf("error result = %q, want the renderer error", text)
	}
}

func TestListModelsToolWithoutRenderer(t *testing.T) {
	tool := &ListModelsTool{}
	if text := runListModelsTool(t, tool, `{}`); !strings.Contains(text, "no provider/model catalog") {
		t.Errorf("want an explanatory result, got %q", text)
	}
}

type testCatalogError struct{ msg string }

func (e *testCatalogError) Error() string { return e.msg }
