package agenthost

import (
	"encoding/json"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
)

// This file implements the deep-copy helpers the host uses before it hands a
// value to a front-end (spec-tui-host-split §6, "deep copy rules").
//
// Everything a front-end receives must be a value it can keep: the run goroutine
// keeps appending to the context's message list and the tool executor keeps
// reusing its details maps, so a shared slice or map would be a data race and a
// moving target at the same time. The copies therefore happen once, at the
// translation boundary, and never in the front-end.

// cloneContentList returns a copy of list whose elements are independent of the
// original's. Content blocks are value types, so the copy is per element, except
// for the one block that owns bytes: ToolCallContent.Arguments is a
// json.RawMessage slice and is cloned.
func cloneContentList(list agentcore.ContentList) agentcore.ContentList {
	if list == nil {
		return nil
	}
	out := make(agentcore.ContentList, len(list))
	for i, c := range list {
		out[i] = cloneContent(c)
	}
	return out
}

// cloneContent copies one content block, cloning the raw argument bytes a tool
// call carries. A content kind this build does not know is kept as-is: the
// interface holds a value, so the copy is still independent for every kind the
// package defines.
func cloneContent(c agentcore.Content) agentcore.Content {
	switch v := c.(type) {
	case agentcore.ToolCallContent:
		v.Arguments = cloneRawMessage(v.Arguments)
		return v
	case agentcore.ThinkingContent:
		if v.Parts != nil {
			v.Parts = append([]agentcore.ReasoningPart(nil), v.Parts...)
		}
		if v.SourceReplayScope != nil {
			scope := *v.SourceReplayScope
			v.SourceReplayScope = &scope
		}
		return v
	default:
		return c
	}
}

// cloneRawMessage copies raw JSON bytes. A nil slice stays nil, so "no arguments
// at all" and "an empty argument object" remain distinguishable.
func cloneRawMessage(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return nil
	}
	return append(json.RawMessage(nil), raw...)
}

// cloneMessageList returns a copy of list whose messages share nothing with the
// original. Each concrete message is handled by its own case: the nested content
// list, the usage pointer, and any raw or structured details are all copied.
func cloneMessageList(list agentcore.MessageList) agentcore.MessageList {
	if list == nil {
		return nil
	}
	out := make(agentcore.MessageList, len(list))
	for i, m := range list {
		out[i] = cloneMessage(m)
	}
	return out
}

// cloneMessage copies one message. A message kind this build does not know is
// passed through unchanged.
func cloneMessage(m agentcore.Message) agentcore.Message {
	switch v := m.(type) {
	case agentcore.UserMessage:
		v.Content = cloneContentList(v.Content)
		return v
	case agentcore.AssistantMessage:
		v.Content = cloneContentList(v.Content)
		if v.Usage != nil {
			usage := *v.Usage
			v.Usage = &usage
		}
		return v
	case agentcore.ToolResultMessage:
		v.Content = cloneContentList(v.Content)
		if v.Details != nil {
			details, _ := cloneDetails(v.Details)
			v.Details = details
		}
		return v
	case agentcore.CompactionMessage:
		v.Details = cloneRawMessage(v.Details)
		if v.UserInstructions != nil {
			block := *v.UserInstructions
			if v.UserInstructions.Verbatim != nil {
				block.Verbatim = append([]string(nil), v.UserInstructions.Verbatim...)
			}
			v.UserInstructions = &block
		}
		return v
	default:
		return m
	}
}

// cloneDetails deep-copies the container shapes a tool's Details may carry. The
// built-in tools that fill Details use map[string]any (edit), []any and
// []agenttool.TodoItem (todo), and those are exactly the shapes a front-end
// renders, so they are copied recursively down to their immutable scalars.
//
// The second result reports whether anything had to be shared: an unrecognised
// third-party type is returned unchanged rather than guessed at, and shared is
// true so the frame can carry ToolEnd.DetailsShared and a consumer knows not to
// treat the value as its own. Immutable scalars are never "shared" — copying an
// int is meaningless, and flagging them would poison every map that holds one.
func cloneDetails(v any) (copy any, shared bool) {
	switch val := v.(type) {
	case nil:
		return nil, false
	case map[string]any:
		if val == nil {
			return map[string]any(nil), false
		}
		out := make(map[string]any, len(val))
		for k, item := range val {
			cloned, itemShared := cloneDetails(item)
			shared = shared || itemShared
			out[k] = cloned
		}
		return out, shared
	case []any:
		if val == nil {
			return []any(nil), false
		}
		out := make([]any, len(val))
		for i, item := range val {
			cloned, itemShared := cloneDetails(item)
			shared = shared || itemShared
			out[i] = cloned
		}
		return out, shared
	case []agenttool.TodoItem:
		if val == nil {
			return []agenttool.TodoItem(nil), false
		}
		return append([]agenttool.TodoItem(nil), val...), false
	case []string:
		if val == nil {
			return []string(nil), false
		}
		return append([]string(nil), val...), false
	case string, bool, int, int32, int64, uint, uint32, uint64, float32, float64, json.Number:
		return v, false
	default:
		// An unrecognised type: hand it back untouched and say so.
		return v, true
	}
}

// cloneArgsMap copies a tool call's decoded arguments object, so a front-end
// holding ToolStart.Input cannot mutate the executor's map.
func cloneArgsMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out, _ := cloneDetails(in)
	m, _ := out.(map[string]any)
	return m
}
