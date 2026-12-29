// This file covers C8 replay repair for orphaned tool results and empty-message
// diagnostics: preserved untrusted output, safe insertion after pending results,
// provenance origin, and wire-legal ordering on every provider protocol.
package provider

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/diag"
)

func orphanTextResult(callID, tool, text string) agentcore.ToolResultMessage {
	return agentcore.ToolResultMessage{
		RoleField:  agentcore.RoleToolResult,
		ToolCallID: callID,
		ToolName:   tool,
		Content:    agentcore.ContentList{agentcore.NewTextContent(text)},
	}
}

func TestReplayRepairOrphanToolResultPreservedAndOrdered(t *testing.T) {
	msgs := agentcore.MessageList{
		userText("start"),
		assistantCalls(
			call("call_1", "read", `{"path":"a.go"}`),
			call("call_2", "read", `{"path":"b.go"}`),
		),
		toolResultFor("call_1", "first"),
		orphanTextResult("ghost", "grep", "stale output"),
		toolResultFor("call_2", "second"),
		assistantText("done"),
	}

	repaired := repairToolCallHistory(msgs)
	if len(repaired) != 6 {
		t.Fatalf("repaired length = %d, want 6", len(repaired))
	}
	first, ok := repaired[2].(agentcore.ToolResultMessage)
	if !ok || first.ToolCallID != "call_1" {
		t.Fatalf("repaired[2] = %#v, want result call_1", repaired[2])
	}
	second, ok := repaired[3].(agentcore.ToolResultMessage)
	if !ok || second.ToolCallID != "call_2" {
		t.Fatalf("repaired[3] = %#v, want result call_2 before retained orphan output", repaired[3])
	}
	syn, ok := repaired[4].(agentcore.UserMessage)
	if !ok {
		t.Fatalf("repaired[4] = %T, want synthetic user message", repaired[4])
	}
	if syn.Origin != agentcore.OriginOrphanToolResult || !syn.IsSynthetic() {
		t.Fatalf("origin = %q, want %q synthetic", syn.Origin, agentcore.OriginOrphanToolResult)
	}
	wantText := orphanToolResultHeader + "\nTool: grep Call: ghost\nstale output"
	if got := agentcore.ContentToText(syn.Content); got != wantText {
		t.Fatalf("synthetic text = %q, want %q", got, wantText)
	}

	// The live history is not repaired in place.
	if len(msgs) != 6 {
		t.Fatalf("input length = %d, want 6", len(msgs))
	}
	original, ok := msgs[3].(agentcore.ToolResultMessage)
	if !ok || original.ToolCallID != "ghost" || original.Content[0].(agentcore.TextContent).Text != "stale output" {
		t.Fatalf("original orphan was mutated: %#v", msgs[3])
	}

	for _, wire := range wireCases {
		t.Run(wire.name, func(t *testing.T) {
			body, err := wire.encode(msgs)
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			assertBodyValid(t, body)
			calls, results := wire.extract(t, body)
			if got := callIDs(calls); !equalStrings(got, []string{"call_1", "call_2"}) {
				t.Fatalf("call ids = %v, want [call_1 call_2]", got)
			}
			if got := resultIDs(results); !equalStrings(got, []string{"call_1", "call_2"}) {
				t.Fatalf("result ids = %v, want [call_1 call_2]", got)
			}
			assertReplayable(t, callIDs(calls), calls, results)
			if !strings.Contains(string(body), orphanToolResultHeader) ||
				!strings.Contains(string(body), "Tool: grep Call: ghost") ||
				!strings.Contains(string(body), "stale output") {
				t.Fatalf("wire body lost orphan provenance/content:\n%s", body)
			}
			assertOrphanWireOrder(t, wire.name, body)
		})
	}
}

// assertOrphanWireOrder checks that the synthetic user content appears only
// after every tool result, never between a tool call and its result.
func assertOrphanWireOrder(t *testing.T, wire string, body []byte) {
	t.Helper()
	var events []string
	switch wire {
	case "openai/chat":
		var req struct {
			Messages []struct {
				Role       string            `json:"role"`
				ToolCalls  []json.RawMessage `json:"tool_calls"`
				ToolCallID string            `json:"tool_call_id"`
				Content    json.RawMessage   `json:"content"`
			} `json:"messages"`
		}
		decodeBodyInto(t, body, &req)
		for _, m := range req.Messages {
			switch {
			case m.Role == "assistant" && len(m.ToolCalls) > 0:
				events = append(events, "calls")
			case m.Role == "tool":
				events = append(events, "result:"+m.ToolCallID)
			case m.Role == "user" && strings.Contains(string(m.Content), orphanToolResultHeader):
				events = append(events, "orphan")
			}
		}
	case "anthropic":
		var req struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		decodeBodyInto(t, body, &req)
		for _, m := range req.Messages {
			if string(m.Content) == "" {
				continue
			}
			var blocks []struct {
				Type      string `json:"type"`
				ID        string `json:"id"`
				ToolUseID string `json:"tool_use_id"`
				Text      string `json:"text"`
			}
			if err := json.Unmarshal(m.Content, &blocks); err != nil {
				if strings.Contains(string(m.Content), orphanToolResultHeader) {
					events = append(events, "orphan")
				}
				continue
			}
			for _, b := range blocks {
				switch b.Type {
				case "tool_use":
					events = append(events, "call:"+b.ID)
				case "tool_result":
					events = append(events, "result:"+b.ToolUseID)
				case "text":
					if strings.Contains(b.Text, orphanToolResultHeader) {
						events = append(events, "orphan")
					}
				}
			}
		}
	case "openai/resp_api":
		var req struct {
			Input []struct {
				Type    string          `json:"type"`
				Role    string          `json:"role"`
				CallID  string          `json:"call_id"`
				Content json.RawMessage `json:"content"`
			} `json:"input"`
		}
		decodeBodyInto(t, body, &req)
		for _, it := range req.Input {
			switch it.Type {
			case "function_call":
				events = append(events, "call:"+it.CallID)
			case "function_call_output":
				events = append(events, "result:"+it.CallID)
			case "message":
				if strings.Contains(string(it.Content), orphanToolResultHeader) {
					events = append(events, "orphan")
				}
			}
		}
	default:
		t.Fatalf("unknown wire %q", wire)
	}
	// Every result must precede the orphan event; the orphan must precede the
	// final assistant turn ("done") by construction of the input history.
	orphanAt := -1
	for i, ev := range events {
		if ev == "orphan" {
			orphanAt = i
			break
		}
	}
	if orphanAt < 0 {
		t.Fatalf("events = %v, missing orphan synthetic user", events)
	}
	for _, want := range []string{"result:call_1", "result:call_2"} {
		idx := -1
		for i, ev := range events {
			if ev == want {
				idx = i
				break
			}
		}
		if idx < 0 || idx > orphanAt {
			t.Fatalf("events = %v, %s must precede orphan", events, want)
		}
	}
}

func TestReplayRepairOrphanImagePreservedAndMarked(t *testing.T) {
	img := agentcore.NewImageContent("aGVsbG8=", "image/png")
	msgs := agentcore.MessageList{
		userText("start"),
		agentcore.ToolResultMessage{
			RoleField:  agentcore.RoleToolResult,
			ToolCallID: "ghost-img",
			ToolName:   "view_image",
			Content:    agentcore.ContentList{agentcore.NewTextContent("caption"), img},
		},
	}

	repaired := repairToolCallHistory(msgs)
	if len(repaired) != 2 {
		t.Fatalf("repaired length = %d, want 2", len(repaired))
	}
	syn, ok := repaired[1].(agentcore.UserMessage)
	if !ok {
		t.Fatalf("repaired[1] = %T, want synthetic user", repaired[1])
	}
	if syn.Origin != agentcore.OriginOrphanToolResult {
		t.Fatalf("origin = %q, want %q", syn.Origin, agentcore.OriginOrphanToolResult)
	}
	text := agentcore.ContentToText(syn.Content)
	for _, want := range []string{orphanToolResultHeader, "Tool: view_image Call: ghost-img", "caption", orphanToolImageNote} {
		if !strings.Contains(text, want) {
			t.Errorf("synthetic text %q missing %q", text, want)
		}
	}
	foundImage := false
	for _, block := range syn.Content {
		if got, ok := block.(agentcore.ImageContent); ok {
			foundImage = true
			if got.Data != img.Data || got.MimeType != img.MimeType {
				t.Errorf("image = %+v, want data=%q mime=%q", got, img.Data, img.MimeType)
			}
		}
	}
	if !foundImage {
		t.Fatalf("synthetic user lost preserved image: %#v", syn.Content)
	}
	if original, ok := msgs[1].(agentcore.ToolResultMessage); !ok || len(original.Content) != 2 {
		t.Fatalf("original orphan image was mutated: %#v", msgs[1])
	}

	for _, wire := range wireCases {
		t.Run(wire.name, func(t *testing.T) {
			body, err := wire.encode(msgs)
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			assertBodyValid(t, body)
			if !strings.Contains(string(body), orphanToolResultHeader) ||
				!strings.Contains(string(body), "aGVsbG8=") {
				t.Fatalf("wire body lost orphan image/provenance:\n%s", body)
			}
		})
	}
}

func TestReplayRepairEmptyMessagesAreDiagnosed(t *testing.T) {
	var buf bytes.Buffer
	diag.Install(&buf)
	t.Cleanup(func() { diag.Install(nil) })

	msgs := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser},
		agentcore.AssistantMessage{
			RoleField:  agentcore.RoleAssistant,
			Content:    agentcore.ContentList{agentcore.NewTextContent("  ")},
			StopReason: agentcore.StopReasonAborted,
		},
		userText("start"),
		assistantText("done"),
	}
	repaired := repairToolCallHistory(msgs)
	if len(repaired) != 2 {
		t.Fatalf("repaired length = %d, want 2", len(repaired))
	}
	out := buf.String()
	for _, want := range []string{
		"provider: replay repair dropped empty user message",
		"provider: replay repair dropped empty assistant message",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("diagnostics = %q, missing %q", out, want)
		}
	}
	if got := strings.Count(out, "provider: replay repair dropped empty"); got != 2 {
		t.Errorf("empty-message diagnostics = %d, want 2 in %q", got, out)
	}
}
