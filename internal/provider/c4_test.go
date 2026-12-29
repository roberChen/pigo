package provider

// This file implements the C4 regression tests: explicit terminal/block
// completion, provider-safe signed thinking replay, thinking-only wire fallback
// and the zero-value verification contract.

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

func decodeAnthropicPayloads(t *testing.T, d *AnthropicDecoder, payloads ...string) []StreamEvent {
	t.Helper()
	var out []StreamEvent
	for _, p := range payloads {
		evs, err := d.Decode([]byte(p))
		if err != nil {
			t.Fatalf("decode %s: %v", p, err)
		}
		out = append(out, evs...)
	}
	return out
}

func TestAnthropicEOFAfterSignatureBeforeBlockStop(t *testing.T) {
	dec := NewAnthropicDecoder()
	events := decodeAnthropicPayloads(t, dec,
		`{"type":"message_start","message":{"id":"m","model":"c","usage":{"input_tokens":1,"output_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"reason"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-part"}}`,
	)
	if len(events) == 0 {
		t.Fatal("no partial events emitted")
	}
	var part agentcore.AssistantMessage
	for _, ev := range events {
		if e, ok := ev.(StreamThinkingEvent); ok {
			part = e.Partial
		}
	}
	if len(part.Content) != 1 {
		t.Fatalf("partial content = %+v", part.Content)
	}
	th, ok := part.Content[0].(agentcore.ThinkingContent)
	if !ok || th.Thinking != "reason" || th.Complete || th.TerminalVerified || th.ThinkingSignature != "" {
		t.Fatalf("partial thinking = %+v, want text with no completion/signature", th)
	}
	if _, err := dec.Finish(); err == nil || !strings.Contains(err.Error(), "incomplete thinking block") {
		t.Fatalf("Finish error = %v, want incomplete thinking block", err)
	}

	// The same thinking block closed with content_block_stop but no message_stop
	// is a clean EOF: text kept, signature and verification cleared.
	closed := NewAnthropicDecoder()
	events = decodeAnthropicPayloads(t, closed,
		`{"type":"message_start","message":{"id":"m","model":"c","usage":{"input_tokens":1,"output_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"reason"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-clean"}}`,
		`{"type":"content_block_stop","index":0}`,
	)
	_ = events
	finalEvents, err := closed.Finish()
	if err != nil {
		t.Fatalf("closed EOF Finish: %v", err)
	}
	if len(finalEvents) != 1 {
		t.Fatalf("closed EOF events = %d, want 1", len(finalEvents))
	}
	final := finalEvents[0].(StreamDoneEvent).Message
	if final.TerminalVerified {
		t.Fatal("clean EOF marked TerminalVerified")
	}
	th, ok = final.Content[0].(agentcore.ThinkingContent)
	if !ok || th.Thinking != "reason" || !th.Complete || th.TerminalVerified || th.ThinkingSignature != "" {
		t.Fatalf("clean EOF thinking = %+v, want Complete but unverified with cleared signature", th)
	}
}

func verifiedThinking(provider string) agentcore.ThinkingContent {
	th := agentcore.NewThinkingContent("reason")
	th.ThinkingSignature = "sig"
	th.Complete = true
	th.TerminalVerified = true
	th.SourceProvider = provider
	return th
}

func anthropicFirstBlock(t *testing.T, req CompletionRequest, providerName string) map[string]any {
	t.Helper()
	body, err := encodeAnthropicRequestFor(req, nil, ThinkingDialectBudget, providerName)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	messages, ok := decodeBody(t, body)["messages"].([]any)
	if !ok || len(messages) == 0 {
		t.Fatalf("messages = %#v", decodeBody(t, body)["messages"])
	}
	content := messages[0].(map[string]any)["content"].([]any)
	if len(content) == 0 {
		t.Fatal("empty content")
	}
	return content[0].(map[string]any)
}

func TestAnthropicThinkingReplayGate(t *testing.T) {
	msg := agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant,
		Content: agentcore.ContentList{
			verifiedThinking("anthropic"),
			agentcore.NewTextContent("answer"),
		},
	}
	req := CompletionRequest{Model: "m", Context: LlmContext{Messages: agentcore.MessageList{msg}}}

	allowed := anthropicFirstBlock(t, req, "anthropic")
	if allowed["type"] != "thinking" || allowed["signature"] != "sig" {
		t.Fatalf("same-provider verified thinking = %#v, want thinking+sig", allowed)
	}

	cross := anthropicFirstBlock(t, req, "other-provider")
	if cross["type"] != "text" || cross["text"] != "[reasoning]\nreason" {
		t.Fatalf("cross-provider thinking = %#v, want text fallback", cross)
	}

	unverified := msg
	th := verifiedThinking("anthropic")
	th.TerminalVerified = false
	unverified.Content = agentcore.ContentList{th, agentcore.NewTextContent("answer")}
	reqUn := CompletionRequest{Model: "m", Context: LlmContext{Messages: agentcore.MessageList{unverified}}}
	if got := anthropicFirstBlock(t, reqUn, "anthropic"); got["type"] != "text" {
		t.Fatalf("unverified thinking = %#v, want text fallback", got)
	}

	aborted := msg
	aborted.StopReason = agentcore.StopReasonAborted
	reqAb := CompletionRequest{Model: "m", Context: LlmContext{Messages: agentcore.MessageList{aborted}}}
	if got := anthropicFirstBlock(t, reqAb, "anthropic"); got["type"] != "text" {
		t.Fatalf("aborted-turn thinking = %#v, want text fallback", got)
	}

	redacted := agentcore.ThinkingContent{
		Type: agentcore.ContentTypeThinking, Redacted: true, ThinkingSignature: "opaque",
		Complete: true, TerminalVerified: true, SourceProvider: "anthropic",
	}
	redMsg := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{redacted, agentcore.NewTextContent("answer")}}
	reqRed := CompletionRequest{Model: "m", Context: LlmContext{Messages: agentcore.MessageList{redMsg}}}
	if got := anthropicFirstBlock(t, reqRed, "anthropic"); got["type"] != "redacted_thinking" || got["data"] != "opaque" {
		t.Fatalf("verified redacted = %#v", got)
	}
	if got := anthropicFirstBlock(t, reqRed, "other"); got["type"] != "text" {
		t.Fatalf("cross-provider redacted = %#v, want text fallback", got)
	}
}

func TestThinkingOnlyFallbackAllWiresAndZeroValues(t *testing.T) {
	thinkingOnly := agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant,
		Content:   agentcore.ContentList{agentcore.NewThinkingContent("only thought")},
	}
	anth := encodeAnthropicMessageFor(thinkingOnly, "anthropic")["content"].([]map[string]any)
	if len(anth) != 1 || anth[0]["type"] != "text" || anth[0]["text"] != "[reasoning]\nonly thought" {
		t.Fatalf("Anthropic thinking-only = %#v", anth)
	}
	oai := encodeOpenAIMessage(thinkingOnly)
	if len(oai) != 1 || oai[0]["content"] != "[reasoning]\nonly thought" {
		t.Fatalf("OpenAI thinking-only = %#v", oai)
	}
	if _, ok := oai[0]["reasoning_content"]; ok {
		t.Fatalf("OpenAI thinking-only kept reasoning_content: %#v", oai[0])
	}
	resp := encodeResponsesMessage(thinkingOnly)
	if len(resp) != 1 || resp[0]["type"] != "message" || resp[0]["content"] != "[reasoning]\nonly thought" {
		t.Fatalf("Responses thinking-only = %#v", resp)
	}

	zero, err := json.Marshal(agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.NewThinkingContent("legacy")}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(zero), `"terminalVerified"`) {
		t.Fatalf("zero TerminalVerified serialized: %s", zero)
	}
	legacy := encodeAnthropicMessage(agentcore.AssistantMessage{Content: agentcore.ContentList{
		agentcore.NewThinkingContent("legacy"),
		agentcore.NewTextContent("answer"),
	}})
	blocks := legacy["content"].([]map[string]any)
	if len(blocks) != 2 || blocks[0]["type"] != "text" || blocks[0]["text"] != "[reasoning]\nlegacy" {
		t.Fatalf("legacy thinking echo = %#v, want text fallback", blocks)
	}
}
