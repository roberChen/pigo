package agentcore

// Tests for the shared call-description contract: every tool publishes a required
// `description` argument, and it reaches the model the same way for built-ins, MCP
// server tools and tools that do not exist yet.
//
// The point of testing the schema transform directly is that no tool here knows
// about it: the guarantee is "applied to whatever Schema() returns", so a synthetic
// schema is the honest test — a real tool would only prove one tool follows a rule
// it was written to follow.

import (
	"encoding/json"
	"testing"
)

// schemaDoc decodes a schema for assertions.
func schemaDoc(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("schema is not valid JSON: %v (%s)", err, raw)
	}
	return doc
}

// requiredSet returns a schema's required list as a set.
func requiredSet(t *testing.T, doc map[string]any) map[string]bool {
	t.Helper()
	list, _ := doc["required"].([]any)
	out := make(map[string]bool, len(list))
	for _, v := range list {
		s, _ := v.(string)
		out[s] = true
	}
	return out
}

// TestWithCallDescriptionAddsRequiredField verifies the basic contract: the
// property is declared with a description, and it becomes required.
func TestWithCallDescriptionAddsRequiredField(t *testing.T) {
	raw := json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)
	doc := schemaDoc(t, WithCallDescription("some_tool", raw))

	props, _ := doc["properties"].(map[string]any)
	if _, ok := props[CallDescriptionKey]; !ok {
		t.Fatalf("description property missing: %s", doc)
	}
	// The existing property and its requirement survive.
	if _, ok := props["path"]; !ok {
		t.Error("the tool's own property was dropped")
	}
	req := requiredSet(t, doc)
	if !req[CallDescriptionKey] {
		t.Error("description must be required")
	}
	if !req["path"] {
		t.Error("an existing required field was dropped")
	}
}

// TestWithCallDescriptionIdempotent verifies applying twice changes nothing: the
// registry and the provider encoders both apply it, and a call path may see the
// same schema more than once.
func TestWithCallDescriptionIdempotent(t *testing.T) {
	raw := json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}`)
	once := WithCallDescription("some_tool", raw)
	twice := WithCallDescription("some_tool", once)

	var a, b map[string]any
	if err := json.Unmarshal(once, &a); err != nil {
		t.Fatalf("once: %v", err)
	}
	if err := json.Unmarshal(twice, &b); err != nil {
		t.Fatalf("twice: %v", err)
	}
	// A duplicate required entry is what an unguarded append would produce.
	list, _ := b["required"].([]any)
	seen := map[string]int{}
	for _, v := range list {
		s, _ := v.(string)
		seen[s]++
	}
	if seen[CallDescriptionKey] != 1 {
		t.Errorf("description required %d times, want once: %v", seen[CallDescriptionKey], list)
	}
}

// TestWithCallDescriptionRespectsToolWording verifies a tool that describes the
// field itself keeps its text: the shared wording is a default, not a replacement.
func TestWithCallDescriptionRespectsToolWording(t *testing.T) {
	raw := json.RawMessage(`{"type":"object","properties":{"description":{"type":"string","description":"why this build matters"}}}`)
	doc := schemaDoc(t, WithCallDescription("some_tool", raw))
	props, _ := doc["properties"].(map[string]any)
	entry, _ := props[CallDescriptionKey].(map[string]any)
	if got := entry["description"]; got != "why this build matters" {
		t.Errorf("description text = %v, want the tool's own", got)
	}
	if !requiredSet(t, doc)[CallDescriptionKey] {
		t.Error("an existing property must still be required")
	}
}

// TestWithCallDescriptionLeavesBrokenSchemasAlone verifies the transform never
// repairs or invents a schema. Silently turning an invalid schema into a valid one
// would hide the author's mistake at exactly the place that should catch it.
func TestWithCallDescriptionLeavesBrokenSchemasAlone(t *testing.T) {
	cases := map[string]json.RawMessage{
		"nil":          nil,
		"null":         json.RawMessage(`null`),
		"malformed":    json.RawMessage(`{"type":`),
		"non-object":   json.RawMessage(`{"type":"string"}`),
		"invalid type": json.RawMessage(`{"type":123}`),
		"array schema": json.RawMessage(`[]`),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			got := WithCallDescription("some_tool", raw)
			if string(got) != string(raw) {
				t.Errorf("schema was rewritten: %s -> %s", raw, got)
			}
		})
	}
}

// TestCallDescriptionExtractsArgument verifies the reader a UI or inspector uses to
// lead with the intent, including the cases where there is nothing to lead with.
func TestCallDescriptionExtractsArgument(t *testing.T) {
	cases := []struct {
		name string
		args string
		want string
	}{
		{"present", `{"description":"check the retry tests","path":"a.go"}`, "check the retry tests"},
		{"absent", `{"path":"a.go"}`, ""},
		{"empty", `{}`, ""},
		{"non-object", `["a"]`, ""},
		{"malformed", `{"description":`, ""},
		{"non-string", `{"description":7}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CallDescription(json.RawMessage(tc.args)); got != tc.want {
				t.Errorf("CallDescription(%s) = %q, want %q", tc.args, got, tc.want)
			}
		})
	}
}

// TestWithCallDescriptionExemptToolsAreOptional pins the judgment call behind the
// exemption list: a tool whose own arguments already state the intent declares the
// field as optional, so the model is never required to repeat itself — and a caller
// that sends it anyway is still accepted, because "redundant" is not "illegal".
func TestWithCallDescriptionExemptToolsAreOptional(t *testing.T) {
	// A shape close to the real ones: additionalProperties:false, no description.
	raw := json.RawMessage(`{"type":"object","properties":{"job_id":{"type":"string"}},"required":["job_id"],"additionalProperties":false}`)

	for _, name := range []string{"bash_output", "todo", "question", "schedule_list", "task_output"} {
		t.Run(name, func(t *testing.T) {
			doc := schemaDoc(t, WithCallDescription(name, raw))
			props, _ := doc["properties"].(map[string]any)
			if _, ok := props[CallDescriptionKey]; !ok {
				t.Fatalf("%s should still declare the property: %s", name, doc)
			}
			if requiredSet(t, doc)[CallDescriptionKey] {
				t.Errorf("%s must not require the description", name)
			}
			// The tool's own contract is untouched.
			if !requiredSet(t, doc)["job_id"] {
				t.Errorf("%s lost its own required field", name)
			}
		})
	}
}

// TestWithCallDescriptionDefaultIsRequired pins the other half: anything not named
// in the exemption list requires the field, which is what keeps a new tool — and
// every MCP server tool — inside the contract by default.
func TestWithCallDescriptionDefaultIsRequired(t *testing.T) {
	raw := json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)
	for _, name := range []string{"read", "bash", "task", "mcp__srv__query", "a_tool_added_next_year", ""} {
		t.Run(name, func(t *testing.T) {
			if !requiredSet(t, schemaDoc(t, WithCallDescription(name, raw)))[CallDescriptionKey] {
				t.Errorf("%q must require the description", name)
			}
		})
	}
	// An exempt tool is matched case-insensitively, like every other tool-name check.
	if requiredSet(t, schemaDoc(t, WithCallDescription("Todo", raw)))[CallDescriptionKey] {
		t.Error("the exemption lookup should be case-insensitive")
	}
}

// TestSchemaDeclaresCallDescription verifies the check an adapter uses to tell
// pigo's field apart from a property the backend genuinely takes.
func TestSchemaDeclaresCallDescription(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{"declared", `{"type":"object","properties":{"description":{"type":"string"}}}`, true},
		{"not declared", `{"type":"object","properties":{"q":{"type":"string"}}}`, false},
		{"no properties", `{"type":"object"}`, false},
		{"empty", ``, false},
		{"null", `null`, false},
		{"malformed", `{"props`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SchemaDeclaresCallDescription(json.RawMessage(tc.raw)); got != tc.want {
				t.Errorf("SchemaDeclaresCallDescription(%s) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

// TestWithoutCallDescription verifies the transform an adapter applies before
// forwarding to a backend that never asked for the field. The common path must be
// byte-identical: the payload is what the caller wrote.
func TestWithoutCallDescription(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string // "" means unchanged
	}{
		{"removes it", `{"description":"check retries","q":"go"}`, `{"q":"go"}`},
		{"only the description", `{"description":"x"}`, `{}`},
		{"absent is unchanged", `{"q":"go"}`, ""},
		{"not an object", `{"q":`, ""},
		{"array is unchanged", `["a"]`, ""},
		{"empty is unchanged", ``, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := WithoutCallDescription(json.RawMessage(tc.in))
			want := tc.want
			if want == "" {
				want = tc.in
			}
			if string(got) != want {
				t.Errorf("WithoutCallDescription(%s) = %s, want %s", tc.in, got, want)
			}
		})
	}
	// Non-string values survive, and the result stays valid JSON.
	got := WithoutCallDescription(json.RawMessage(`{"description":"x","n":1234567890123456789,"b":true}`))
	var m map[string]any
	if err := json.Unmarshal(got, &m); err != nil {
		t.Fatalf("result is not valid JSON: %v (%s)", err, got)
	}
	if len(m) != 2 || m["b"] != true {
		t.Errorf("payload lost values: %s", got)
	}
}

// TestSelfDescribingTool pins the exported predicate and, with it, the shape of
// the exemption list: it is an allow-list, so an unknown, empty or
// differently-cased-unrelated name is not self-describing. Both the schema
// contract (WithCallDescription) and the longstay harness ask this one function,
// which is what keeps their two answers from drifting apart.
func TestSelfDescribingTool(t *testing.T) {
	for _, name := range []string{"bash_output", "todo", "question", "schedule_list", "task_output", "memory_search"} {
		if !SelfDescribingTool(name) {
			t.Errorf("SelfDescribingTool(%q) = false, want true", name)
		}
	}
	// Matching is trimmed and case-insensitive, like every other tool-name check.
	for _, name := range []string{"  Todo ", "QUESTION", "Bash_Output"} {
		if !SelfDescribingTool(name) {
			t.Errorf("SelfDescribingTool(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"read", "bash", "task", "mcp__srv__query", "a_tool_added_next_year", ""} {
		if SelfDescribingTool(name) {
			t.Errorf("SelfDescribingTool(%q) = true, want false", name)
		}
	}
}

// TestWithCallDescriptionAgreesWithSelfDescribingTool ties the predicate to the
// schema behaviour it names: an exempt tool gets the field as optional, every
// other tool requires it. A future edit that changes one without the other fails
// here rather than as a rejected plan in a soak run.
func TestWithCallDescriptionAgreesWithSelfDescribingTool(t *testing.T) {
	raw := json.RawMessage(`{"type":"object","properties":{"x":{"type":"string"}}}`)
	for _, name := range []string{"bash_output", "todo", "read", "bash", "task", "mcp__srv__query"} {
		doc := schemaDoc(t, WithCallDescription(name, raw))
		if required := requiredSet(t, doc)[CallDescriptionKey]; required == SelfDescribingTool(name) {
			t.Errorf("%q: required=%v but SelfDescribingTool=%v", name, required, SelfDescribingTool(name))
		}
	}
}
