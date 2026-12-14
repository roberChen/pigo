package agenthost

// Tests for the deep-copy helpers (clone.go): the content list, the message
// list, and a tool's structured Details. Each asserts that a front-end holding
// the copy cannot move the original, because that is what makes a published
// frame safe to keep.

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
)

// TestP1_CloneContentList proves a content list is copied element by element and
// that the one block owning bytes — a tool call's raw arguments — is cloned
// rather than aliased.
func TestP1_CloneContentList(t *testing.T) {
	args := json.RawMessage(`{"path":"a.go"}`)
	original := agentcore.ContentList{
		agentcore.NewTextContent("hello"),
		agentcore.NewThinkingContent("hmm"),
		agentcore.NewToolCallContent("call-1", "read", args),
		agentcore.NewImageContent("aGk=", "image/png"),
	}

	cloned := cloneContentList(original)
	if len(cloned) != len(original) {
		t.Fatalf("cloned list has %d entries, want %d", len(cloned), len(original))
	}
	for i := range original {
		if !reflect.DeepEqual(cloned[i], original[i]) {
			t.Fatalf("cloned[%d] = %#v, want %#v", i, cloned[i], original[i])
		}
	}

	// The slice itself is a copy: appending to or overwriting the clone leaves
	// the original alone.
	cloned[0] = agentcore.NewTextContent("changed")
	if got := original[0].(agentcore.TextContent).Text; got != "hello" {
		t.Fatalf("overwriting the clone changed the original to %q", got)
	}
	cloned = cloneContentList(original)
	_ = append(cloned, agentcore.NewTextContent("extra"))
	if len(original) != 4 {
		t.Fatalf("appending to the clone changed the original length to %d", len(original))
	}

	// The raw argument bytes are the dangerous part: mutating them through the
	// clone must not touch the original's bytes.
	clonedCall := cloned[2].(agentcore.ToolCallContent)
	if string(clonedCall.Arguments) != `{"path":"a.go"}` {
		t.Fatalf("cloned arguments = %q, want the original JSON", clonedCall.Arguments)
	}
	clonedCall.Arguments[0] = '!'
	origCall := original[2].(agentcore.ToolCallContent)
	if string(origCall.Arguments) != `{"path":"a.go"}` {
		t.Fatalf("mutating the clone's arguments changed the original to %q", origCall.Arguments)
	}
	if &clonedCall.Arguments[0] == &origCall.Arguments[0] {
		t.Fatal("the clone aliases the original's argument bytes")
	}

	// A nil list stays nil, and nil arguments stay nil, so "absent" and "empty"
	// remain distinguishable.
	if got := cloneContentList(nil); got != nil {
		t.Fatalf("cloneContentList(nil) = %#v, want nil", got)
	}
	emptyCall := agentcore.ContentList{agentcore.NewToolCallContent("c", "t", nil)}
	if got := cloneContentList(emptyCall)[0].(agentcore.ToolCallContent).Arguments; got != nil {
		t.Fatalf("cloning a nil argument slice produced %#v, want nil", got)
	}
}

// TestP1_CloneMessageList proves every concrete message kind is deep-copied:
// the nested content list, the usage pointer, and any structured or raw details.
func TestP1_CloneMessageList(t *testing.T) {
	original := agentcore.MessageList{
		agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content:   agentcore.ContentList{agentcore.NewTextContent("hi")},
			Timestamp: 1,
		},
		agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content: agentcore.ContentList{
				agentcore.NewTextContent("hello"),
				agentcore.NewToolCallContent("call-1", "read", json.RawMessage(`{"path":"b.go"}`)),
			},
			Usage:     &agentcore.Usage{InputTokens: 10, OutputTokens: 20},
			Timestamp: 2,
		},
		agentcore.ToolResultMessage{
			RoleField:  agentcore.RoleToolResult,
			ToolCallID: "call-1",
			ToolName:   "read",
			Content:    agentcore.ContentList{agentcore.NewTextContent("file body")},
			Details:    map[string]any{"path": "b.go"},
			Timestamp:  3,
		},
		agentcore.CompactionMessage{
			RoleField: agentcore.RoleCompaction,
			Summary:   "so far",
			Details:   json.RawMessage(`{"files":[]}`),
			UserInstructions: &agentcore.UserInstructionBlock{
				Summary:  "stay terse",
				Verbatim: []string{"keep it small"},
			},
			Timestamp: 4,
		},
	}

	cloned := cloneMessageList(original)
	if len(cloned) != len(original) {
		t.Fatalf("cloned list has %d entries, want %d", len(cloned), len(original))
	}
	for i := range original {
		if reflect.TypeOf(cloned[i]) != reflect.TypeOf(original[i]) {
			t.Fatalf("cloned[%d] is %T, want %T", i, cloned[i], original[i])
		}
	}

	// UserMessage: the content slice is a copy.
	cloneUser := cloned[0].(agentcore.UserMessage)
	origUser := original[0].(agentcore.UserMessage)
	cloneUser.Content[0] = agentcore.NewTextContent("changed")
	if got := original[0].(agentcore.UserMessage).Content[0].(agentcore.TextContent).Text; got != "hi" {
		t.Fatalf("overwriting the clone's user content changed the original to %q", got)
	}
	if &cloneUser.Content[0] == &origUser.Content[0] {
		t.Fatal("the cloned user message aliases the original's content slice")
	}

	// AssistantMessage: content, plus the usage pointer (a shared Usage would
	// let a front-end rewrite the transcript's token counts).
	cloneAssistant := cloned[1].(agentcore.AssistantMessage)
	origAssistant := original[1].(agentcore.AssistantMessage)
	if cloneAssistant.Usage == origAssistant.Usage {
		t.Fatal("the cloned assistant message shares the original's Usage pointer")
	}
	if *cloneAssistant.Usage != *origAssistant.Usage {
		t.Fatalf("cloned usage = %+v, want %+v", *cloneAssistant.Usage, *origAssistant.Usage)
	}
	cloneAssistant.Usage.InputTokens = 999
	if origAssistant.Usage.InputTokens != 10 {
		t.Fatalf("mutating the clone's usage changed the original to %d", origAssistant.Usage.InputTokens)
	}
	cloneAssistant.Content[1].(agentcore.ToolCallContent).Arguments[0] = '!'
	if string(origAssistant.Content[1].(agentcore.ToolCallContent).Arguments) != `{"path":"b.go"}` {
		t.Fatal("mutating the clone's tool-call arguments changed the original")
	}

	// ToolResultMessage: content and the structured details map.
	cloneResult := cloned[2].(agentcore.ToolResultMessage)
	cloneResult.Details.(map[string]any)["path"] = "changed.go"
	if got := original[2].(agentcore.ToolResultMessage).Details.(map[string]any)["path"]; got != "b.go" {
		t.Fatalf("mutating the clone's details changed the original to %v", got)
	}
	cloneResult.Content[0] = agentcore.NewTextContent("changed")
	if got := original[2].(agentcore.ToolResultMessage).Content[0].(agentcore.TextContent).Text; got != "file body" {
		t.Fatalf("mutating the clone's result content changed the original to %q", got)
	}

	// CompactionMessage: the raw details bytes and the instruction block (both
	// the pointer and its verbatim slice).
	cloneCompaction := cloned[3].(agentcore.CompactionMessage)
	origCompaction := original[3].(agentcore.CompactionMessage)
	if cloneCompaction.UserInstructions == origCompaction.UserInstructions {
		t.Fatal("the cloned compaction message shares the original's UserInstructions pointer")
	}
	cloneCompaction.UserInstructions.Verbatim[0] = "changed"
	if got := original[3].(agentcore.CompactionMessage).UserInstructions.Verbatim[0]; got != "keep it small" {
		t.Fatalf("mutating the clone's verbatim list changed the original to %q", got)
	}
	cloneCompaction.Details[0] = '!'
	if got := string(original[3].(agentcore.CompactionMessage).Details); got != `{"files":[]}` {
		t.Fatalf("mutating the clone's compaction details changed the original to %q", got)
	}

	// A nil list stays nil, and a nil instruction block stays nil.
	if got := cloneMessageList(nil); got != nil {
		t.Fatalf("cloneMessageList(nil) = %#v, want nil", got)
	}
	bare := agentcore.MessageList{agentcore.CompactionMessage{RoleField: agentcore.RoleCompaction, Summary: "s"}}
	if got := cloneMessageList(bare)[0].(agentcore.CompactionMessage).UserInstructions; got != nil {
		t.Fatalf("cloned a nil instruction block into %#v", got)
	}
}

// TestP1_CloneDetails proves the built-in container shapes are copied
// recursively and that an unrecognised value is handed back untouched with the
// shared flag set — the contract behind ToolEnd.DetailsShared.
func TestP1_CloneDetails(t *testing.T) {
	t.Run("nested built-in containers", func(t *testing.T) {
		todos := []agenttool.TodoItem{
			{Content: "one", Status: agenttool.TodoPending},
			{Content: "two", Status: agenttool.TodoCompleted},
		}
		original := map[string]any{
			"a":     "text",
			"n":     7,
			"ok":    true,
			"list":  []any{"x", map[string]any{"inner": "y"}},
			"todos": todos,
		}

		cloned, shared := cloneDetails(original)
		if shared {
			t.Fatal("built-in containers must not be reported as shared")
		}
		copied, ok := cloned.(map[string]any)
		if !ok {
			t.Fatalf("cloneDetails returned %T, want map[string]any", cloned)
		}

		// Scalars survive unchanged.
		if copied["a"] != "text" || copied["n"] != 7 || copied["ok"] != true {
			t.Fatalf("scalars were not preserved: %#v", copied)
		}

		// Writing through the copy must not reach the original at any depth.
		copied["a"] = "changed"
		if original["a"] != "text" {
			t.Fatalf("mutating the copy changed the original to %v", original["a"])
		}
		copiedList := copied["list"].([]any)
		if &copiedList[0] == &original["list"].([]any)[0] {
			t.Fatal("the copied []any aliases the original")
		}
		copiedList[1].(map[string]any)["inner"] = "changed"
		if got := original["list"].([]any)[1].(map[string]any)["inner"]; got != "y" {
			t.Fatalf("mutating the nested map changed the original to %v", got)
		}

		copiedTodos := copied["todos"].([]agenttool.TodoItem)
		if len(copiedTodos) != 2 || copiedTodos[0].Content != "one" {
			t.Fatalf("copied todos = %#v, want the original items", copiedTodos)
		}
		copiedTodos[0].Content = "changed"
		if got := original["todos"].([]agenttool.TodoItem)[0].Content; got != "one" {
			t.Fatalf("mutating the copied todo slice changed the original to %q", got)
		}
	})

	t.Run("nil stays nil", func(t *testing.T) {
		if got, shared := cloneDetails(nil); got != nil || shared {
			t.Fatalf("cloneDetails(nil) = (%#v, %v), want (nil, false)", got, shared)
		}
		var nilMap map[string]any
		got, shared := cloneDetails(nilMap)
		if shared {
			t.Fatal("a typed nil map must not be reported as shared")
		}
		m, ok := got.(map[string]any)
		if !ok || m != nil {
			t.Fatalf("cloneDetails(nil map) = %#v, want a nil map[string]any", got)
		}
		var nilSlice []any
		if got, shared := cloneDetails(nilSlice); shared || got.([]any) != nil {
			t.Fatalf("cloneDetails(nil slice) = (%#v, %v), want (nil slice, false)", got, shared)
		}
	})

	t.Run("unknown type is shared", func(t *testing.T) {
		// An opaque third-party value the host has no way to copy. It comes back
		// as the very same value and the shared flag is set, which is what a
		// ToolEnd frame reports as DetailsShared.
		type opaque struct{ handle uintptr }
		value := &opaque{handle: 42}
		got, shared := cloneDetails(value)
		if !shared {
			t.Fatal("an unrecognised type must be reported as shared")
		}
		if got != any(value) {
			t.Fatalf("cloneDetails returned %#v, want the original value unchanged", got)
		}

		// A nested unknown value poisons the whole result: a map whose inner
		// value could not be copied is not fully independent either.
		mixed := map[string]any{"fine": "text", "handle": value}
		cloned, shared := cloneDetails(mixed)
		if !shared {
			t.Fatal("a map holding an unrecognised value must be reported as shared")
		}
		copied := cloned.(map[string]any)
		if copied["handle"] != any(value) {
			t.Fatal("the unrecognised value was replaced instead of passed through")
		}
		if copied["fine"] != "text" {
			t.Fatalf("copied[\"fine\"] = %v, want %q", copied["fine"], "text")
		}

		// []any behaves the same way.
		listCloned, listShared := cloneDetails([]any{"ok", value})
		if !listShared {
			t.Fatal("a slice holding an unrecognised value must be reported as shared")
		}
		if listCloned.([]any)[1] != any(value) {
			t.Fatal("the unrecognised value inside a slice was replaced")
		}
	})
}

// TestP1_CloneArgsMap proves ToolStart.Input is copied too, so a front-end can
// keep the decoded arguments without aliasing the executor's map.
func TestP1_CloneArgsMap(t *testing.T) {
	original := map[string]any{"path": "a.go", "nested": map[string]any{"n": 1}}
	cloned := cloneArgsMap(original)
	if !reflect.DeepEqual(cloned, original) {
		t.Fatalf("cloneArgsMap = %#v, want %#v", cloned, original)
	}
	cloned["nested"].(map[string]any)["n"] = 2
	if got := original["nested"].(map[string]any)["n"]; got != 1 {
		t.Fatalf("mutating the clone changed the original's nested value to %v", got)
	}
	if got := cloneArgsMap(nil); got != nil {
		t.Fatalf("cloneArgsMap(nil) = %#v, want nil", got)
	}
}
