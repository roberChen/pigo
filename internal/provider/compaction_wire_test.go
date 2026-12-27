package provider

// This file implements the three-wire compaction fidelity regression tests:
// a CompactionMessage (summary + user-instruction ledger) must reach every
// supported wire in the right historical position with tool calls/results
// intact, and an explicit summarization output cap must be forwarded under the
// field name each wire expects.

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

// compactionWireHistory is a realistic post-compaction context: a checkpoint
// standing in for older history, a real user anchor, and a tool call/result pair.
func compactionWireHistory() agentcore.MessageList {
	return agentcore.MessageList{
		agentcore.CompactionMessage{
			RoleField: agentcore.RoleCompaction,
			Summary:   "## Goal\nSUMMARY_TOKEN_XYZ",
			UserInstructions: &agentcore.UserInstructionBlock{
				Summary:  "never touch deploy/",
				Verbatim: []string{"keep the status bar visible"},
			},
		},
		agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content:   agentcore.ContentList{agentcore.NewTextContent("VERBATIM_ANCHOR_TOKEN")},
		},
		agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content: agentcore.ContentList{
				agentcore.NewTextContent("checking"),
				agentcore.NewToolCallContent("call_1", "read", json.RawMessage(`{"path":"a.go"}`)),
			},
		},
		agentcore.ToolResultMessage{
			RoleField:  agentcore.RoleToolResult,
			ToolCallID: "call_1",
			ToolName:   "read",
			Content:    agentcore.ContentList{agentcore.NewTextContent("TOOL_RESULT_TOKEN")},
		},
	}
}

func TestCompactionMessageEncodedOnEveryWire(t *testing.T) {
	msgs := compactionWireHistory()

	t.Run("openai/chat", func(t *testing.T) {
		body, err := encodeOpenAIRequest(CompletionRequest{Model: "gpt-test", Context: LlmContext{Messages: msgs}})
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		raw := string(body)
		for _, want := range []string{"SUMMARY_TOKEN_XYZ", "VERBATIM_ANCHOR_TOKEN", "never touch deploy/", "keep the status bar visible"} {
			if !strings.Contains(raw, want) {
				t.Errorf("chat wire lost %q:\n%s", want, raw)
			}
		}
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		decodeBodyInto(t, body, &req)
		if len(req.Messages) < 4 {
			t.Fatalf("messages = %d, want >= 4", len(req.Messages))
		}
		if req.Messages[0].Role != "user" || !strings.Contains(raw, "SUMMARY_TOKEN_XYZ") {
			t.Errorf("checkpoint is not first user message: %+v", req.Messages[0])
		}
	})

	t.Run("openai/resp_api", func(t *testing.T) {
		body, err := encodeResponsesRequest(CompletionRequest{Model: "gpt-test", Context: LlmContext{Messages: msgs}})
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		raw := string(body)
		for _, want := range []string{"SUMMARY_TOKEN_XYZ", "VERBATIM_ANCHOR_TOKEN", "never touch deploy/", "keep the status bar visible", "TOOL_RESULT_TOKEN"} {
			if !strings.Contains(raw, want) {
				t.Errorf("responses wire lost %q:\n%s", want, raw)
			}
		}
		var req struct {
			Input []map[string]any `json:"input"`
		}
		decodeBodyInto(t, body, &req)
		if len(req.Input) < 4 {
			t.Fatalf("input items = %d, want >= 4 (checkpoint + anchor + function_call + output): %s", len(req.Input), raw)
		}
		first, _ := req.Input[0]["content"].(string)
		if req.Input[0]["role"] != "user" || !strings.Contains(first, "SUMMARY_TOKEN_XYZ") {
			t.Errorf("checkpoint is not first input item: %+v", req.Input[0])
		}
		// The tool pair must stay ordered: function_call before function_call_output.
		callIdx, outIdx := -1, -1
		for i, it := range req.Input {
			if it["type"] == "function_call" {
				callIdx = i
			}
			if it["type"] == "function_call_output" {
				outIdx = i
			}
		}
		if callIdx < 0 || outIdx < 0 || callIdx >= outIdx {
			t.Errorf("function_call/function_call_output order broken: call=%d out=%d", callIdx, outIdx)
		}
	})

	t.Run("anthropic", func(t *testing.T) {
		body, err := encodeAnthropicRequest(CompletionRequest{Model: "claude-test", Context: LlmContext{Messages: msgs}}, nil, ThinkingDialectBudget)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		raw := string(body)
		for _, want := range []string{"SUMMARY_TOKEN_XYZ", "VERBATIM_ANCHOR_TOKEN", "never touch deploy/", "TOOL_RESULT_TOKEN"} {
			if !strings.Contains(raw, want) {
				t.Errorf("anthropic wire lost %q:\n%s", want, raw)
			}
		}
		if !strings.Contains(raw, `"role":"user"`) {
			t.Errorf("anthropic wire has no user message for checkpoint:\n%s", raw)
		}
	})
}

func TestCompactionMessageLegacyWithoutUserInstructionsEncodes(t *testing.T) {
	msgs := agentcore.MessageList{
		agentcore.CompactionMessage{RoleField: agentcore.RoleCompaction, Summary: "LEGACY_SUMMARY_TOKEN"},
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("next")}},
	}
	cases := []struct {
		name   string
		encode func() ([]byte, error)
	}{
		{"chat", func() ([]byte, error) {
			return encodeOpenAIRequest(CompletionRequest{Model: "m", Context: LlmContext{Messages: msgs}})
		}},
		{"responses", func() ([]byte, error) {
			return encodeResponsesRequest(CompletionRequest{Model: "m", Context: LlmContext{Messages: msgs}})
		}},
		{"anthropic", func() ([]byte, error) {
			return encodeAnthropicRequest(CompletionRequest{Model: "m", Context: LlmContext{Messages: msgs}}, nil, ThinkingDialectBudget)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, err := tc.encode()
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			if !strings.Contains(string(body), "LEGACY_SUMMARY_TOKEN") {
				t.Fatalf("%s lost legacy checkpoint:\n%s", tc.name, body)
			}
		})
	}
}

func TestExplicitOutputCapForwardedPerWire(t *testing.T) {
	cfg := StreamConfig{Extra: map[string]any{"max_tokens": 8192}}
	msgs := agentcore.MessageList{agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("summarize")}}}

	chatBody, err := encodeOpenAIRequest(CompletionRequest{Model: "m", Context: LlmContext{Messages: msgs}, Config: cfg})
	if err != nil {
		t.Fatalf("chat encode: %v", err)
	}
	var chat struct {
		MaxTokens int `json:"max_tokens"`
	}
	decodeBodyInto(t, chatBody, &chat)
	if chat.MaxTokens != 8192 {
		t.Errorf("chat max_tokens = %d, want 8192", chat.MaxTokens)
	}

	respBody, err := encodeResponsesRequest(CompletionRequest{Model: "m", Context: LlmContext{Messages: msgs}, Config: cfg})
	if err != nil {
		t.Fatalf("responses encode: %v", err)
	}
	var resp struct {
		MaxOutputTokens int `json:"max_output_tokens"`
	}
	decodeBodyInto(t, respBody, &resp)
	if resp.MaxOutputTokens != 8192 {
		t.Errorf("responses max_output_tokens = %d, want 8192", resp.MaxOutputTokens)
	}

	anthBody, err := encodeAnthropicRequest(CompletionRequest{Model: "m", Context: LlmContext{Messages: msgs}, Config: cfg}, nil, ThinkingDialectBudget)
	if err != nil {
		t.Fatalf("anthropic encode: %v", err)
	}
	var anth struct {
		MaxTokens int `json:"max_tokens"`
	}
	decodeBodyInto(t, anthBody, &anth)
	if anth.MaxTokens != 8192 {
		t.Errorf("anthropic max_tokens = %d, want 8192", anth.MaxTokens)
	}

	// Without an explicit cap, Chat/Responses must not invent one.
	bare, err := encodeResponsesRequest(CompletionRequest{Model: "m", Context: LlmContext{Messages: msgs}})
	if err != nil {
		t.Fatalf("bare responses encode: %v", err)
	}
	var raw map[string]any
	decodeBodyInto(t, bare, &raw)
	if _, ok := raw["max_output_tokens"]; ok {
		t.Errorf("responses request gained an implicit max_output_tokens: %v", raw["max_output_tokens"])
	}
	bareChat, err := encodeOpenAIRequest(CompletionRequest{Model: "m", Context: LlmContext{Messages: msgs}})
	if err != nil {
		t.Fatalf("bare chat encode: %v", err)
	}
	raw = nil
	decodeBodyInto(t, bareChat, &raw)
	if _, ok := raw["max_tokens"]; ok {
		t.Errorf("chat request gained an implicit max_tokens: %v", raw["max_tokens"])
	}
}

// compactionSequenceHistory places a checkpoint BETWEEN earlier and later tool
// activity (the full-history replay shape a resumed/exported session can hold),
// so an encoder that relocates or drops the checkpoint breaks the exact token
// order asserted below.
func compactionSequenceHistory() agentcore.MessageList {
	return agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("EARLY_USER")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{
			agentcore.NewTextContent("EARLY_TEXT"),
			agentcore.NewToolCallContent("call_early", "read", json.RawMessage(`{"path":"early.go"}`)),
		}},
		agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "call_early", ToolName: "read",
			Content: agentcore.ContentList{agentcore.NewTextContent("EARLY_RESULT")}},
		agentcore.CompactionMessage{
			RoleField: agentcore.RoleCompaction,
			Summary:   "## Goal\nSUMMARY_TOKEN_XYZ",
			UserInstructions: &agentcore.UserInstructionBlock{
				Summary:  "STANDING_TOKEN",
				Verbatim: []string{"VERBATIM_TOKEN"},
			},
		},
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Origin: agentcore.UserMessageOriginCompactionCarryForward,
			Content: agentcore.ContentList{agentcore.NewTextContent("ANCHOR_TOKEN")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{
			agentcore.NewTextContent("LATE_TEXT"),
			agentcore.NewToolCallContent("call_late", "edit", json.RawMessage(`{"path":"late.go"}`)),
		}},
		agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "call_late", ToolName: "edit",
			Content: agentcore.ContentList{agentcore.NewTextContent("LATE_RESULT")}},
	}
}

// orderedTokens returns the indexes of each marker inside one flattened wire
// rendering, in the order they appear; every marker must be present.
func orderedTokens(t *testing.T, wire, body string, markers []string) []int {
	t.Helper()
	idx := make([]int, len(markers))
	for i, m := range markers {
		j := strings.Index(body, m)
		if j < 0 {
			t.Fatalf("%s wire lost marker %q:\n%s", wire, m, body)
		}
		idx[i] = j
	}
	return idx
}

// TestCompactionWirePreservesExactSequence verifies every wire emits the
// checkpoint (summary + standing digest + verbatim ledger), the carry-forward
// anchor, and both tool call/result pairs in their original historical order —
// with the checkpoint staying between the earlier and later tool activity.
func TestCompactionWirePreservesExactSequence(t *testing.T) {
	msgs := compactionSequenceHistory()
	markers := []string{
		"EARLY_USER", "EARLY_TEXT", "call_early", "EARLY_RESULT",
		"SUMMARY_TOKEN_XYZ", "STANDING_TOKEN", "VERBATIM_TOKEN",
		"ANCHOR_TOKEN", "LATE_TEXT", "call_late", "LATE_RESULT",
	}

	// Chat Completions: flatten role/tool_call_id/tool_calls entries to strings.
	chatBody, err := encodeOpenAIRequest(CompletionRequest{Model: "gpt-test", Context: LlmContext{Messages: msgs}})
	if err != nil {
		t.Fatalf("chat encode: %v", err)
	}
	var chat struct {
		Messages []struct {
			Role       string `json:"role"`
			Content    any    `json:"content"`
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	decodeBodyInto(t, chatBody, &chat)
	var flat []string
	for _, m := range chat.Messages {
		if s, ok := m.Content.(string); ok {
			flat = append(flat, m.Role+":"+s)
		} else if arr, ok := m.Content.([]any); ok {
			for _, part := range arr {
				if pm, ok := part.(map[string]any); ok {
					if txt, ok := pm["text"].(string); ok {
						flat = append(flat, m.Role+":"+txt)
					}
				}
			}
		}
		for _, tc := range m.ToolCalls {
			flat = append(flat, "call:"+tc.ID+":"+tc.Function.Name)
		}
		if m.ToolCallID != "" {
			flat = append(flat, "result:"+m.ToolCallID)
		}
	}
	joined := strings.Join(flat, "\n")
	if got := orderedTokens(t, "chat", joined, markers); !isStrictlyIncreasing(got) {
		t.Errorf("chat wire order broken: %v\n%s", got, joined)
	}

	// Responses: function_call and function_call_output must bracket the checkpoint.
	respBody, err := encodeResponsesRequest(CompletionRequest{Model: "gpt-test", Context: LlmContext{Messages: msgs}})
	if err != nil {
		t.Fatalf("responses encode: %v", err)
	}
	var resp struct {
		Input []map[string]any `json:"input"`
	}
	decodeBodyInto(t, respBody, &resp)
	var rflat []string
	for _, it := range resp.Input {
		typ, _ := it["type"].(string)
		switch typ {
		case "function_call":
			rflat = append(rflat, "call:"+it["call_id"].(string))
		case "function_call_output":
			if out, ok := it["output"].(string); ok {
				rflat = append(rflat, "out:"+out)
			}
			rflat = append(rflat, "result:"+it["call_id"].(string))
		case "message", "":
			if c, ok := it["content"].(string); ok {
				rflat = append(rflat, c)
			} else if arr, ok := it["content"].([]any); ok {
				for _, part := range arr {
					if pm, ok := part.(map[string]any); ok {
						if txt, ok := pm["text"].(string); ok {
							rflat = append(rflat, txt)
						}
					}
				}
			}
		}
	}
	rjoined := strings.Join(rflat, "\n")
	if got := orderedTokens(t, "responses", rjoined, markers); !isStrictlyIncreasing(got) {
		t.Errorf("responses wire order broken: %v\n%s", got, rjoined)
	}

	// Anthropic: tool_use/tool_result blocks interleaved with text/checkpoint.
	anthBody, err := encodeAnthropicRequest(CompletionRequest{Model: "claude-test", Context: LlmContext{Messages: msgs}}, nil, ThinkingDialectBudget)
	if err != nil {
		t.Fatalf("anthropic encode: %v", err)
	}
	var anth struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	decodeBodyInto(t, anthBody, &anth)
	var aflat []string
	for _, m := range anth.Messages {
		switch c := m.Content.(type) {
		case string:
			aflat = append(aflat, c)
		case []any:
			for _, part := range c {
				pm, _ := part.(map[string]any)
				switch pm["type"] {
				case "text":
					if txt, ok := pm["text"].(string); ok {
						aflat = append(aflat, txt)
					}
				case "tool_use":
					aflat = append(aflat, "call:"+pm["id"].(string))
				case "tool_result":
					switch tc := pm["content"].(type) {
					case string:
						aflat = append(aflat, "out:"+tc)
					case []any:
						for _, sub := range tc {
							if sm, ok := sub.(map[string]any); ok {
								if txt, ok := sm["text"].(string); ok {
									aflat = append(aflat, "out:"+txt)
								}
							}
						}
					}
					aflat = append(aflat, "result:"+pm["tool_use_id"].(string))
				}
			}
		}
	}
	ajoined := strings.Join(aflat, "\n")
	if got := orderedTokens(t, "anthropic", ajoined, markers); !isStrictlyIncreasing(got) {
		t.Errorf("anthropic wire order broken: %v\n%s", got, ajoined)
	}
}

// isStrictlyIncreasing reports whether idx is strictly ascending.
func isStrictlyIncreasing(idx []int) bool {
	for i := 1; i < len(idx); i++ {
		if idx[i] <= idx[i-1] {
			return false
		}
	}
	return true
}

// TestCompactionMessageLegacyKeepsSequence verifies an old checkpoint without a
// user-instruction ledger still encodes its summary between the surrounding
// entries on every wire.
func TestCompactionMessageLegacyKeepsSequence(t *testing.T) {
	msgs := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("BEFORE_USER")}},
		agentcore.CompactionMessage{RoleField: agentcore.RoleCompaction, Summary: "LEGACY_SUMMARY_TOKEN"},
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("AFTER_USER")}},
	}
	markers := []string{"BEFORE_USER", "LEGACY_SUMMARY_TOKEN", "AFTER_USER"}
	cases := []struct {
		name   string
		encode func() ([]byte, error)
	}{
		{"chat", func() ([]byte, error) {
			return encodeOpenAIRequest(CompletionRequest{Model: "m", Context: LlmContext{Messages: msgs}})
		}},
		{"responses", func() ([]byte, error) {
			return encodeResponsesRequest(CompletionRequest{Model: "m", Context: LlmContext{Messages: msgs}})
		}},
		{"anthropic", func() ([]byte, error) {
			return encodeAnthropicRequest(CompletionRequest{Model: "m", Context: LlmContext{Messages: msgs}}, nil, ThinkingDialectBudget)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, err := tc.encode()
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			got := orderedTokens(t, tc.name, string(body), markers)
			if !isStrictlyIncreasing(got) {
				t.Errorf("%s order broken: %v\n%s", tc.name, got, body)
			}
		})
	}
}
