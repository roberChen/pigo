// Tests for reasoning/thinking wiring across both wire protocols (issues
// #240-#244): request encoders forwarding ThinkingLevel, the Anthropic
// thinking-block echo on multi-turn tool-use messages, OpenAI reasoning_content
// stream decoding, the max_tokens fallback, and strict-gateway empty-content
// handling.
package provider

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

// decodeBody unmarshals an encoded request body into a generic map for asserts.
func decodeBody(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	return m
}

// TestOpenAIReasoningEffortEncoding verifies ThinkingLevel maps to
// reasoning_effort, and that off/unset omits the field entirely (#240).
func TestOpenAIReasoningEffortEncoding(t *testing.T) {
	base := CompletionRequest{Model: "o3-mini", Context: LlmContext{}}

	// off / unset → no reasoning_effort.
	for _, lvl := range []agentcore.ThinkingLevel{"", agentcore.ThinkingOff} {
		base.Config.ThinkingLevel = lvl
		b, err := encodeOpenAIRequest(base)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if _, ok := decodeBody(t, b)["reasoning_effort"]; ok {
			t.Errorf("level %q: reasoning_effort should be omitted", lvl)
		}
	}

	cases := map[agentcore.ThinkingLevel]string{
		agentcore.ThinkingMinimal: "minimal",
		agentcore.ThinkingLow:     "low",
		agentcore.ThinkingMedium:  "medium",
		agentcore.ThinkingHigh:    "high",
		agentcore.ThinkingXHigh:   "high",
	}
	for lvl, want := range cases {
		base.Config.ThinkingLevel = lvl
		b, err := encodeOpenAIRequest(base)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if got := decodeBody(t, b)["reasoning_effort"]; got != want {
			t.Errorf("level %q: reasoning_effort = %v, want %q", lvl, got, want)
		}
	}
}

// TestAnthropicThinkingEncoding verifies ThinkingLevel enables the thinking
// block with a budget, and off/unset omits it (#240).
func TestAnthropicThinkingEncoding(t *testing.T) {
	base := CompletionRequest{Model: "claude-x", Context: LlmContext{}}

	base.Config.ThinkingLevel = agentcore.ThinkingOff
	b, _ := encodeAnthropicRequest(base, nil, ThinkingDialectBudget)
	if _, ok := decodeBody(t, b)["thinking"]; ok {
		t.Error("off: thinking block should be omitted")
	}

	base.Config.ThinkingLevel = agentcore.ThinkingMedium
	b, _ = encodeAnthropicRequest(base, nil, ThinkingDialectBudget)
	th, ok := decodeBody(t, b)["thinking"].(map[string]any)
	if !ok {
		t.Fatal("medium: thinking block missing")
	}
	if th["type"] != "enabled" {
		t.Errorf("thinking.type = %v, want enabled", th["type"])
	}
	if bt, _ := th["budget_tokens"].(float64); bt <= 0 {
		t.Errorf("thinking.budget_tokens = %v, want > 0", th["budget_tokens"])
	}
}

// TestAnthropicMaxTokensFallback verifies the fallback prefers the model's
// MaxOutputTokens and otherwise uses the coding-friendly 8192 default (#243).
func TestAnthropicMaxTokensFallback(t *testing.T) {
	req := CompletionRequest{Model: "claude-x", Context: LlmContext{}}

	// No model metadata → 8192 default.
	b, _ := encodeAnthropicRequest(req, nil, ThinkingDialectBudget)
	if got := decodeBody(t, b)["max_tokens"].(float64); got != 8192 {
		t.Errorf("default max_tokens = %v, want 8192", got)
	}

	// Model with a declared cap → that cap.
	models := []Model{{ID: "claude-x", MaxOutputTokens: 12000}}
	b, _ = encodeAnthropicRequest(req, models, ThinkingDialectBudget)
	if got := decodeBody(t, b)["max_tokens"].(float64); got != 12000 {
		t.Errorf("model-cap max_tokens = %v, want 12000", got)
	}

	// Explicit Extra hint still wins.
	req.Config.Extra = map[string]any{"max_tokens": 2000}
	b, _ = encodeAnthropicRequest(req, models, ThinkingDialectBudget)
	if got := decodeBody(t, b)["max_tokens"].(float64); got != 2000 {
		t.Errorf("explicit max_tokens = %v, want 2000", got)
	}
}

// TestAnthropicThinkingBlockEcho verifies a multi-turn assistant message with a
// thinking block + tool call re-emits the thinking block (with signature) ahead
// of the tool_use block (#241).
func TestAnthropicThinkingBlockEcho(t *testing.T) {
	think := agentcore.NewThinkingContent("let me reason")
	think.ThinkingSignature = "sig-abc"
	think.Complete = true
	think.TerminalVerified = true
	think.SourceProvider = "test"
	msg := agentcore.AssistantMessage{
		Content: agentcore.ContentList{
			think,
			agentcore.NewToolCallContent("call_1", "read", json.RawMessage(`{"path":"x"}`)),
		},
	}
	entry := encodeAnthropicMessageFor(msg, "test")
	blocks, ok := entry["content"].([]map[string]any)
	if !ok || len(blocks) != 2 {
		t.Fatalf("want 2 content blocks, got %#v", entry["content"])
	}
	if blocks[0]["type"] != "thinking" {
		t.Errorf("first block type = %v, want thinking", blocks[0]["type"])
	}
	if blocks[0]["signature"] != "sig-abc" {
		t.Errorf("thinking signature = %v, want sig-abc", blocks[0]["signature"])
	}
	if blocks[1]["type"] != "tool_use" {
		t.Errorf("second block type = %v, want tool_use", blocks[1]["type"])
	}
}

// TestAnthropicRedactedThinkingEcho verifies redacted thinking round-trips as a
// redacted_thinking block carrying the signature as data (#241).
func TestAnthropicRedactedThinkingEcho(t *testing.T) {
	think := agentcore.ThinkingContent{Type: agentcore.ContentTypeThinking, Redacted: true, ThinkingSignature: "redacted-data", Complete: true, TerminalVerified: true, SourceProvider: "test"}
	msg := agentcore.AssistantMessage{Content: agentcore.ContentList{think}}
	entry := encodeAnthropicMessageFor(msg, "test")
	blocks := entry["content"].([]map[string]any)
	if blocks[0]["type"] != "redacted_thinking" || blocks[0]["data"] != "redacted-data" {
		t.Errorf("redacted block = %#v", blocks[0])
	}
}

// TestAnthropicInterleavedThinkingOrder verifies thinking/tool_use adjacency is
// preserved on replay. Extended thinking with interleaved reasoning requires each
// thinking block and its signature to stay immediately before the tool_use it
// explains; grouping all thinking first breaks MiniMax M4 / Anthropic echo rules.
func TestAnthropicInterleavedThinkingOrder(t *testing.T) {
	t1 := agentcore.NewThinkingContent("step one")
	t1.ThinkingSignature = "sig-1"
	t1.Complete, t1.TerminalVerified, t1.SourceProvider = true, true, "test"
	t2 := agentcore.NewThinkingContent("step two")
	t2.ThinkingSignature = "sig-2"
	t2.Complete, t2.TerminalVerified, t2.SourceProvider = true, true, "test"
	msg := agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant,
		Content: agentcore.ContentList{
			t1,
			agentcore.NewToolCallContent("call_1", "read", json.RawMessage(`{"path":"a.go"}`)),
			t2,
			agentcore.NewToolCallContent("call_2", "grep", json.RawMessage(`{"pattern":"x"}`)),
		},
	}
	blocks := encodeAnthropicMessageFor(msg, "test")["content"].([]map[string]any)
	want := []string{"thinking", "tool_use", "thinking", "tool_use"}
	if len(blocks) != len(want) {
		t.Fatalf("blocks = %d, want %d: %#v", len(blocks), len(want), blocks)
	}
	for i, w := range want {
		if blocks[i]["type"] != w {
			t.Errorf("block[%d].type = %v, want %s", i, blocks[i]["type"], w)
		}
	}
	if blocks[0]["signature"] != "sig-1" || blocks[2]["signature"] != "sig-2" {
		t.Errorf("signatures lost or reordered: %#v", blocks)
	}
}

// TestResponsesInterleavedThinkingOrder verifies Responses history replay keeps
// reasoning and function_call items in production order.
func TestResponsesInterleavedThinkingOrder(t *testing.T) {
	t1 := agentcore.NewThinkingContent("step one")
	t2 := agentcore.NewThinkingContent("step two")
	msg := agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant,
		Content: agentcore.ContentList{
			t1,
			agentcore.NewToolCallContent("call_1", "read", json.RawMessage(`{"path":"a.go"}`)),
			t2,
			agentcore.NewToolCallContent("call_2", "grep", json.RawMessage(`{"pattern":"x"}`)),
		},
	}
	items := encodeResponsesMessage(msg)
	want := []string{"reasoning", "function_call", "reasoning", "function_call"}
	if len(items) != len(want) {
		t.Fatalf("items = %d, want %d: %#v", len(items), len(want), items)
	}
	for i, w := range want {
		if items[i]["type"] != w {
			t.Errorf("item[%d].type = %v, want %s", i, items[i]["type"], w)
		}
	}
}

// TestOpenAIAssistantContentNullWithToolCalls verifies a tool-call-only
// assistant turn sends content:null (not ""), while a text-only turn keeps its
// text (#244).
func TestOpenAIAssistantContentNullWithToolCalls(t *testing.T) {
	toolOnly := agentcore.AssistantMessage{
		Content: agentcore.ContentList{
			agentcore.NewToolCallContent("call_1", "read", json.RawMessage(`{}`)),
		},
	}
	entry := encodeOpenAIMessage(toolOnly)[0]
	if entry["content"] != nil {
		t.Errorf("tool-only content = %#v, want nil", entry["content"])
	}
	if _, ok := entry["tool_calls"]; !ok {
		t.Error("tool_calls missing")
	}

	textOnly := agentcore.AssistantMessage{
		Content: agentcore.ContentList{agentcore.NewTextContent("hi")},
	}
	if got := encodeOpenAIMessage(textOnly)[0]["content"]; got != "hi" {
		t.Errorf("text content = %#v, want hi", got)
	}
}

// TestAnthropicEmptyAssistantNoEmptyText verifies an assistant message with no
// usable content does not emit an empty-string text block (#244).
func TestAnthropicEmptyAssistantNoEmptyText(t *testing.T) {
	msg := agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.NewTextContent("")}}
	entry := encodeAnthropicMessage(msg)
	blocks := entry["content"].([]map[string]any)
	if len(blocks) != 1 {
		t.Fatalf("want 1 fallback block, got %d", len(blocks))
	}
	if txt, _ := blocks[0]["text"].(string); strings.TrimSpace(txt) == "" && txt == "" {
		t.Errorf("fallback text block is empty string, want non-empty placeholder")
	}
}

// TestAnthropicThinkingRaisesMaxTokens verifies max_tokens is lifted above the
// thinking budget: Anthropic requires budget_tokens < max_tokens, so a low cap
// must be raised to leave headroom for the visible reply (#243).
func TestAnthropicThinkingRaisesMaxTokens(t *testing.T) {
	req := CompletionRequest{Model: "claude-x", Context: LlmContext{}}
	req.Config.ThinkingLevel = agentcore.ThinkingXHigh // budget 32768

	// Default cap (8192) is below the budget → must be raised above it.
	b, _ := encodeAnthropicRequest(req, nil, ThinkingDialectBudget)
	body := decodeBody(t, b)
	budget := body["thinking"].(map[string]any)["budget_tokens"].(float64)
	maxTok := body["max_tokens"].(float64)
	if maxTok <= budget {
		t.Errorf("max_tokens = %v, want > budget_tokens %v", maxTok, budget)
	}

	// A caller cap already above budget+headroom is left untouched.
	req.Config.Extra = map[string]any{"max_tokens": 100000}
	b, _ = encodeAnthropicRequest(req, nil, ThinkingDialectBudget)
	if got := decodeBody(t, b)["max_tokens"].(float64); got != 100000 {
		t.Errorf("max_tokens = %v, want caller value 100000", got)
	}
}

// TestOpenAIReasoningContentDecoding verifies the decoder accumulates
// reasoning_content into a ThinkingContent block ahead of text (#242).
func TestOpenAIReasoningContentDecoding(t *testing.T) {
	d := NewOpenAIDecoder()
	chunks := []string{
		`{"id":"c1","choices":[{"delta":{"reasoning_content":"think "}}]}`,
		`{"choices":[{"delta":{"reasoning_content":"harder"}}]}`,
		`{"choices":[{"delta":{"content":"answer"}}]}`,
		`{"choices":[{"finish_reason":"stop"}]}`,
	}
	var events []StreamEvent
	for _, c := range chunks {
		evs, err := d.Decode([]byte(c))
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		events = append(events, evs...)
	}
	done, _ := d.Finish()
	events = append(events, done...)

	var final agentcore.AssistantMessage
	for _, e := range events {
		if de, ok := e.(StreamDoneEvent); ok {
			final = de.Message
		}
	}
	if len(final.Content) != 2 {
		t.Fatalf("want thinking+text, got %d blocks: %#v", len(final.Content), final.Content)
	}
	th, ok := final.Content[0].(agentcore.ThinkingContent)
	if !ok || th.Thinking != "think harder" {
		t.Errorf("block[0] = %#v, want thinking 'think harder'", final.Content[0])
	}
	txt, ok := final.Content[1].(agentcore.TextContent)
	if !ok || txt.Text != "answer" {
		t.Errorf("block[1] = %#v, want text 'answer'", final.Content[1])
	}

	sawThinking := false
	for _, e := range events {
		if _, ok := e.(StreamThinkingEvent); ok {
			sawThinking = true
		}
	}
	if !sawThinking {
		t.Error("expected at least one StreamThinkingEvent")
	}
}

// TestOpenAIChatThinkingBlockEcho verifies historical assistant thinking reaches
// the Chat Completions wire as reasoning_content so the model sees its prior
// reasoning on every completion instead of re-thinking from scratch.
func TestOpenAIChatThinkingBlockEcho(t *testing.T) {
	think := agentcore.NewThinkingContent("prior chain of thought")
	msg := agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant,
		Content: agentcore.ContentList{
			think,
			agentcore.NewTextContent("answer"),
			agentcore.NewToolCallContent("call_1", "read", json.RawMessage(`{"path":"x"}`)),
		},
	}
	entry := encodeOpenAIMessage(msg)[0]
	if got := entry["reasoning_content"]; got != "prior chain of thought" {
		t.Errorf("reasoning_content = %v, want prior chain of thought", got)
	}
	if got := entry["content"]; got != "answer" {
		t.Errorf("content = %v, want answer", got)
	}
	if _, ok := entry["tool_calls"]; !ok {
		t.Error("tool_calls missing")
	}

	thinkingOnly := encodeOpenAIMessage(agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant,
		Content:   agentcore.ContentList{agentcore.NewThinkingContent("only thought")},
	})
	if len(thinkingOnly) != 1 {
		t.Fatalf("thinking-only message encoded to %d entries, want 1", len(thinkingOnly))
	}
	if got := thinkingOnly[0]["content"]; got != "[reasoning]\nonly thought" {
		t.Errorf("thinking-only content = %#v, want text fallback", got)
	}
	if _, ok := thinkingOnly[0]["reasoning_content"]; ok {
		t.Errorf("thinking-only entry kept reasoning_content: %#v", thinkingOnly[0])
	}
}

// TestResponsesThinkingBlockEcho verifies historical reasoning is replayed as a
// reasoning input item on the Responses wire ahead of the answer and tool calls.
func TestResponsesThinkingBlockEcho(t *testing.T) {
	think := agentcore.NewThinkingContent("deep prior reasoning")
	msg := agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant,
		Content: agentcore.ContentList{
			think,
			agentcore.NewTextContent("answer"),
			agentcore.NewToolCallContent("call_1", "read", json.RawMessage(`{"path":"x"}`)),
		},
	}
	items := encodeResponsesMessage(msg)
	if len(items) < 3 {
		t.Fatalf("encoded %d items, want reasoning + message + function_call", len(items))
	}
	if items[0]["type"] != "reasoning" {
		t.Fatalf("first item type = %v, want reasoning", items[0]["type"])
	}
	raw, _ := json.Marshal(items[0])
	if !strings.Contains(string(raw), "deep prior reasoning") {
		t.Errorf("reasoning item lost the thinking text: %s", raw)
	}
	if items[1]["type"] != "message" || items[2]["type"] != "function_call" {
		t.Errorf("order wrong: %v then %v", items[1]["type"], items[2]["type"])
	}

	thinkingOnly := encodeResponsesMessage(agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant,
		Content:   agentcore.ContentList{agentcore.NewThinkingContent("only thought")},
	})
	if len(thinkingOnly) != 1 || thinkingOnly[0]["type"] != "message" || thinkingOnly[0]["content"] != "[reasoning]\nonly thought" {
		t.Fatalf("thinking-only encoded to %#v, want one fallback message item", thinkingOnly)
	}
}

func TestAnthropicEncodeSkipsEmptyRedactedThinking(t *testing.T) {
	empty := agentcore.ThinkingContent{Type: agentcore.ContentTypeThinking, Redacted: true}
	msg := agentcore.AssistantMessage{Content: agentcore.ContentList{empty, agentcore.NewTextContent("answer")}}
	blocks := encodeAnthropicMessage(msg)["content"].([]map[string]any)
	if len(blocks) != 1 || blocks[0]["type"] != "text" || blocks[0]["text"] != "answer" {
		t.Fatalf("encoded blocks = %#v, want only the answer text", blocks)
	}
}
