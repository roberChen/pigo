// This file implements the call-description contract every tool shares: one
// required `description` argument, naming what the call is for in the caller's own
// words.
//
// It lives here, in the type layer, rather than in each tool's schema, for one
// reason: the set of tools is not closed. Built-ins, MCP server tools, plugin tools
// and whatever is added next all publish their arguments through
// agentcore.AgentTool.Schema, so the contract is applied centrally — at the two
// places a schema is consumed (the provider encoders that advertise tools to the
// model, and the registry that validates the model's calls). A tool cannot opt out
// by forgetting to declare the field, which is what a per-tool convention would
// have relied on.
//
// The description is not decoration. A transcript that shows only `read({"path":
// "internal/loop.go"})` says what was touched but never why, and a sub-agent
// inspector reduced to the same fragment cannot be skimmed at all; with it, the UI
// can lead with the intent and keep the arguments as detail.
package agentcore

import (
	"bytes"
	"encoding/json"
	"strings"
)

// CallDescriptionKey is the argument every tool call carries: a short phrase in
// the caller's words describing the purpose of this specific call.
const CallDescriptionKey = "description"

// callDescriptionDoc is the model-facing explanation of the argument. It says how
// the text is used (the UI leads with it) because that is what makes a model write
// a useful phrase instead of restating the tool name.
const callDescriptionDoc = "What this call is for, in one short phrase, in your own words. " +
	"The UI leads with it and the arguments follow, so state the intent (\"check the retry tests after the timeout change\"), " +
	"not a restatement of the tool name. Required on every tool call."

// selfDescribingTools are the tools whose arguments already state the intent in the
// caller's own words, so a separate description would only repeat them. They are
// mechanical handles on existing state (`bash_output` on a background job), or
// tools whose primary argument *is* prose in the caller's voice: a question, a todo
// list, the text of a reminder, the summary that completes a goal. Their cards
// already lead with that argument, so the shared field would add a row of
// duplication rather than an answer.
//
// The list is an allow-list of exemptions, not a list of participants: everything
// else requires the field, including MCP tools and tools added later. A new tool
// that forgets the contract is corrected by the schema; one that would be noisy
// here has to be named deliberately.
var selfDescribingTools = map[string]bool{
	// Mechanical handles on state that already exists.
	"bash_output":     true,
	"kill_bash":       true,
	"bash_jobs":       true,
	"task_output":     true,
	"schedule_list":   true,
	"schedule_delete": true,
	"pigo_config":     true,
	// The primary argument is the caller's own prose.
	"question":        true,
	"todo":            true,
	"schedule_create": true,
	"goal_complete":   true,
	"goal_blocked":    true,
	"memory_search":   true,
}

// SelfDescribingTool reports whether name is on the exemption list above: the
// tool's own arguments already state the caller's intent, so
// WithCallDescription declares the shared field optional there.
//
// It is exported because the contract is consumed outside the type layer too.
// The longstay harness injects the field into its planned calls and needs the
// same answer this package gives — a private copy of the list in the harness
// silently drifts the day a tool is added or exempted here, and the host then
// rejects the whole plan for a property its own schema never required. Tool
// names are matched the way every other tool-name check in the codebase matches
// them: trimmed and case-insensitive.
func SelfDescribingTool(name string) bool {
	return selfDescribingTools[normalizeToolName(name)]
}

// WithCallDescription declares the shared call-description argument on a tool's
// schema. For a tool that is not self-describing it is required; for one whose
// arguments already carry the intent (see selfDescribingTools) it is declared
// optional, so a caller that sends it anyway is not rejected by the tool's
// `additionalProperties: false` — the field is redundant there, not illegal.
//
// It is idempotent: a schema that already declares the property keeps its own
// wording, and one that already requires it is unchanged. A schema that is not a
// JSON object (empty, null, or malformed) is returned as-is — there is nothing to
// add to, and inventing a schema here would silently replace a tool's validation
// with a permissive one.
func WithCallDescription(name string, raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return raw
	}
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil || doc == nil {
		return raw
	}
	// Only an object schema can take a property, and a schema that states some
	// other type — or states an invalid one — is left exactly as it is. Overwriting
	// it would repair a broken schema silently and hide the author's mistake, which
	// is the opposite of what validation is for.
	if t, exists := doc["type"]; exists {
		if name, ok := t.(string); !ok || name != "object" {
			return raw
		}
	}

	props, _ := doc["properties"].(map[string]any)
	if props == nil {
		props = make(map[string]any)
	}
	// An existing property is respected: a tool may describe the field better than
	// the generic wording, and that is the one the model should read.
	if _, exists := props[CallDescriptionKey]; !exists {
		props[CallDescriptionKey] = map[string]any{
			"type":        "string",
			"description": callDescriptionDoc,
		}
	}
	doc["properties"] = props
	doc["type"] = "object"
	if !SelfDescribingTool(name) {
		doc["required"] = appendRequired(doc["required"], CallDescriptionKey)
	}

	out, err := json.Marshal(doc)
	if err != nil {
		return raw
	}
	return out
}

// normalizeToolName folds a tool name for the exemption lookup. Tool names are
// lowercase by convention, but matching is case-insensitive across the codebase so
// a Claude Code spelling ("Read") keeps working; this follows the same rule.
func normalizeToolName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// appendRequired adds key to a schema's `required` list if it is not already
// there, preserving any entries a malformed list would otherwise lose.
func appendRequired(existing any, key string) []any {
	list, _ := existing.([]any)
	out := make([]any, 0, len(list)+1)
	found := false
	for _, v := range list {
		out = append(out, v)
		if s, ok := v.(string); ok && s == key {
			found = true
		}
	}
	if found {
		return out
	}
	return append(out, key)
}

// CallDescription extracts the call description from a tool call's arguments. It
// returns "" when the arguments are not a JSON object or carry no description, so
// a UI or inspector can fall back to the tool's salient argument instead of
// rendering an empty lead.
func CallDescription(args json.RawMessage) string {
	if len(bytes.TrimSpace(args)) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(args, &m); err != nil {
		return ""
	}
	s, _ := m[CallDescriptionKey].(string)
	return s
}

// SchemaDeclaresCallDescription reports whether a tool's own schema already
// declares a `description` argument. It is how an adapter tells pigo's shared field
// apart from a property the tool genuinely takes: when the schema declares it, the
// value belongs to the tool and must be forwarded; when it does not, the value is
// pigo's UI contract and the backend never asked for it.
func SchemaDeclaresCallDescription(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	var doc map[string]any
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return false
	}
	props, _ := doc["properties"].(map[string]any)
	_, ok := props[CallDescriptionKey]
	return ok
}

// WithoutCallDescription returns args with the call description removed, for a
// backend that never asked for it.
//
// It is used by an adapter that forwards arguments verbatim (an MCP server tool): a
// server validating against its own inputSchema rejects unknown properties, so
// pigo's field would turn every call into a protocol error. The transform is
// conservative — args that are not a JSON object, or that carry no description, are
// returned byte-identical, so the common path pays nothing and a malformed payload
// is forwarded as the caller wrote it.
func WithoutCallDescription(args json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(args)) == 0 {
		return args
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(args, &m); err != nil || m == nil {
		return args
	}
	if _, ok := m[CallDescriptionKey]; !ok {
		return args
	}
	delete(m, CallDescriptionKey)
	out, err := json.Marshal(m)
	if err != nil {
		return args
	}
	return out
}
