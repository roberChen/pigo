package mcp

// Tests for how the shared call description crosses the MCP boundary: pigo
// requires it on every advertised tool schema, but the server never asked for it.
// Forwarding it verbatim would make a strict server reject the call as an unknown
// argument, so the adapter strips it — unless the server's own schema declares the
// property, in which case the value is the tool's argument and must arrive intact.

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

// capturingClient builds a wrapped tool set over a client whose tools/call records
// the arguments it received and answers with a plain text block.
func capturingClient(t *testing.T, schemas map[string]string) (map[string]agentcore.AgentTool, *map[string]json.RawMessage) {
	t.Helper()
	received := map[string]json.RawMessage{}
	fake := newFakeTransport()
	fake.handlers["initialize"] = func(json.RawMessage) (any, error) {
		return map[string]any{"protocolVersion": ProtocolVersion, "serverInfo": map[string]any{"name": "s", "version": "1"}}, nil
	}
	fake.handlers["tools/call"] = func(params json.RawMessage) (any, error) {
		var p callToolParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, err
		}
		received[p.Name] = p.Arguments
		return map[string]any{"content": []map[string]any{{"type": "text", "text": "ok"}}}, nil
	}
	client, err := NewClient(context.Background(), ServerConfig{Name: "srv"}, fake)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	tools := make([]Tool, 0, len(schemas))
	for name, schema := range schemas {
		tools = append(tools, Tool{Name: name, Description: name, InputSchema: json.RawMessage(schema)})
	}
	wrapped := wrapTools(client, tools)
	byName := make(map[string]agentcore.AgentTool, len(wrapped))
	for _, tl := range wrapped {
		byName[tl.Name()] = tl
	}
	return byName, &received
}

// TestMCPToolStripsCallDescription verifies pigo's field does not reach a server
// that never declared it: the server would see an unknown property.
func TestMCPToolStripsCallDescription(t *testing.T) {
	tools, received := capturingClient(t, map[string]string{
		"search": `{"type":"object","properties":{"q":{"type":"string"}},"additionalProperties":false}`,
	})
	tool := tools[ToolName("srv", "search")]
	if tool == nil {
		t.Fatal("search tool missing")
	}
	args := json.RawMessage(`{"description":"look up the docs","q":"go"}`)
	if _, err := tool.Execute(context.Background(), "c1", args, nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	got := (*received)["search"]
	var m map[string]any
	if err := json.Unmarshal(got, &m); err != nil {
		t.Fatalf("forwarded args are not JSON: %v (%s)", err, got)
	}
	if _, ok := m[agentcore.CallDescriptionKey]; ok {
		t.Errorf("the call description reached the server: %s", got)
	}
	// Everything else is forwarded untouched.
	if m["q"] != "go" {
		t.Errorf("the tool's own argument was lost: %s", got)
	}
}

// TestMCPToolKeepsServerOwnedDescription verifies a server that declares the
// property keeps it: the value is its argument, and stripping it would silently
// drop input the tool needs.
func TestMCPToolKeepsServerOwnedDescription(t *testing.T) {
	tools, received := capturingClient(t, map[string]string{
		"make_note": `{"type":"object","properties":{"description":{"type":"string"},"body":{"type":"string"}},"required":["description","body"]}`,
	})
	tool := tools[ToolName("srv", "make_note")]
	if tool == nil {
		t.Fatal("make_note tool missing")
	}
	args := json.RawMessage(`{"description":"weekly digest","body":"shipped the fix"}`)
	if _, err := tool.Execute(context.Background(), "c1", args, nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal((*received)["make_note"], &m); err != nil {
		t.Fatalf("forwarded args are not JSON: %v", err)
	}
	if m["description"] != "weekly digest" {
		t.Errorf("the server's own description argument was dropped: %v", m)
	}
	if m["body"] != "shipped the fix" {
		t.Errorf("body lost: %v", m)
	}
}

// TestMCPToolWithoutDescriptionArgsPassThrough verifies the common path is untouched:
// with no description to remove, the payload is forwarded byte-identically.
func TestMCPToolWithoutDescriptionArgsPassThrough(t *testing.T) {
	tools, received := capturingClient(t, map[string]string{
		"search": `{"type":"object","properties":{"q":{"type":"string"}}}`,
	})
	tool := tools[ToolName("srv", "search")]
	if _, err := tool.Execute(context.Background(), "c1", json.RawMessage(`{"q":"go"}`), nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got := string((*received)["search"]); got != `{"q":"go"}` {
		t.Errorf("args were rewritten: %s", got)
	}
}

// TestMCPToolAdvertisesRequiredDescription verifies the contract reaches MCP tools
// the same way it reaches built-ins: the schema the model is shown — and the
// registry validates against — declares the field as required, even though the
// server's own schema never mentioned it.
func TestMCPToolAdvertisesRequiredDescription(t *testing.T) {
	tools, _ := capturingClient(t, map[string]string{
		"search": `{"type":"object","properties":{"q":{"type":"string"}}}`,
	})
	tool := tools[ToolName("srv", "search")]
	if tool == nil {
		t.Fatal("search tool missing")
	}
	advertised := agentcore.WithCallDescription(tool.Name(), tool.Schema())
	var doc struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if err := json.Unmarshal(advertised, &doc); err != nil {
		t.Fatalf("decorated schema is not valid JSON: %v", err)
	}
	if _, ok := doc.Properties[agentcore.CallDescriptionKey]; !ok {
		t.Errorf("the description property is not advertised: %s", advertised)
	}
	found := false
	for _, r := range doc.Required {
		if r == agentcore.CallDescriptionKey {
			found = true
		}
	}
	if !found {
		t.Errorf("the description must be required for an MCP tool: %s", advertised)
	}
	// The server's own schema is untouched: the decoration is applied at the boundary.
	if agentcore.SchemaDeclaresCallDescription(tool.Schema()) {
		t.Error("the server's schema was mutated by the ad")
	}
}
