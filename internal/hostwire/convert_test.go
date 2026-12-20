// This file tests the agentcore ↔ wire converters (spec-host-standard-interface
// §4.9.3/§4.9.4, TC-PROTO-007/008/009/011/020): content round-trips including
// malformed tool arguments, message history independence, Details degradation,
// ask/trust conversions and the hostwire dependency closure.
package hostwire

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/trustdecision"
)

func TestToWireContentListRoundTrip(t *testing.T) {
	in := agentcore.ContentList{
		agentcore.NewTextContent("hello"),
		agentcore.NewThinkingContent("plan first"),
		agentcore.NewToolCallContent("c1", "bash", json.RawMessage(`{"command":"ls"}`)),
		agentcore.NewImageContent("aGVsbG8=", "image/png"),
	}
	wire := ToWireContentList(in)
	if len(wire) != 4 {
		t.Fatalf("wire blocks = %d, want 4", len(wire))
	}
	if wire[0].Type != "text" || wire[0].Text != "hello" {
		t.Fatalf("text block = %+v", wire[0])
	}
	if wire[1].Type != "thinking" || wire[1].Thinking != "plan first" {
		t.Fatalf("thinking block = %+v", wire[1])
	}
	if wire[2].Type != "toolCall" || wire[2].ToolCallID != "c1" || wire[2].Name != "bash" {
		t.Fatalf("toolCall block = %+v", wire[2])
	}
	if wire[3].Type != "image" || wire[3].ImageData != "aGVsbG8=" || wire[3].MimeType != "image/png" {
		t.Fatalf("image block = %+v", wire[3])
	}

	// The wire form serializes as plain JSON with no Go types.
	raw, err := json.Marshal(wire)
	if err != nil {
		t.Fatalf("marshal wire content: %v", err)
	}
	if strings.Contains(string(raw), "agentcore") {
		t.Fatalf("serialized content leaks Go package name: %s", raw)
	}
	var decoded hostapi.WireContentList
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode wire content: %v", err)
	}
	back, err := ToAgentContentList(decoded)
	if err != nil {
		t.Fatalf("ToAgentContentList: %v", err)
	}
	if len(back) != len(in) {
		t.Fatalf("round-trip length = %d, want %d", len(back), len(in))
	}
	for i := range in {
		if !reflect.DeepEqual(back[i], in[i]) {
			t.Errorf("block %d round-trip:\n got %#v\nwant %#v", i, back[i], in[i])
		}
	}
}

// TestToolCallInvalidArgumentsMatchesAgentcore proves a malformed tool-call
// argument payload survives JSON encoding and decoding byte-for-byte, the same
// way agentcore.ToolCallContent.MarshalJSON/UnmarshalJSON does it.
func TestToolCallInvalidArgumentsMatchesAgentcore(t *testing.T) {
	bad := json.RawMessage(`{"todos": []{}...`)
	in := agentcore.ContentList{
		agentcore.NewToolCallContent("c1", "todo_write", bad),
		agentcore.NewTextContent("after"),
	}
	// agentcore serializes the invalid bytes as a JSON string.
	acRaw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal agentcore content: %v", err)
	}
	if !strings.Contains(string(acRaw), `"arguments":"{\"todos\": []{}..."`) {
		t.Fatalf("agentcore did not quote invalid arguments: %s", acRaw)
	}

	wire := ToWireContentList(in)
	wRaw, err := json.Marshal(wire)
	if err != nil {
		t.Fatalf("marshal wire content: %v", err)
	}
	if !strings.Contains(string(wRaw), `"arguments":"{\"todos\": []{}..."`) {
		t.Fatalf("wire content did not quote invalid arguments the same way: %s", wRaw)
	}

	var decoded hostapi.WireContentList
	if err := json.Unmarshal(wRaw, &decoded); err != nil {
		t.Fatalf("decode wire content: %v", err)
	}
	back, err := ToAgentContentList(decoded)
	if err != nil {
		t.Fatalf("ToAgentContentList: %v", err)
	}
	tc, ok := back[0].(agentcore.ToolCallContent)
	if !ok {
		t.Fatalf("first block is %T, want ToolCallContent", back[0])
	}
	if string(tc.Arguments) != string(bad) {
		t.Fatalf("arguments = %q, want original %q", tc.Arguments, bad)
	}
}

func TestToolCallEmptyArguments(t *testing.T) {
	in := agentcore.ContentList{agentcore.NewToolCallContent("c1", "noop", nil)}
	wire := ToWireContentList(in)
	raw, err := json.Marshal(wire)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"arguments":{}`) {
		t.Fatalf("empty arguments not normalized to {}: %s", raw)
	}
	// A hand-built WireContent with empty arguments also restores as {}.
	back, err := ToAgentContentList(hostapi.WireContentList{{Type: "toolCall", ToolCallID: "c1", Name: "noop"}})
	if err != nil {
		t.Fatalf("ToAgentContentList: %v", err)
	}
	tc := back[0].(agentcore.ToolCallContent)
	if string(tc.Arguments) != "{}" {
		t.Fatalf("empty arguments restored as %q, want {}", tc.Arguments)
	}
}

func TestToAgentContentListRejectsUnknown(t *testing.T) {
	_, err := ToAgentContentList(hostapi.WireContentList{{Type: "audio"}})
	if err == nil {
		t.Fatal("unknown content type accepted")
	}
	var we *hostapi.WireError
	if !errors.As(err, &we) || we.Code != hostapi.CodeInvalidParams {
		t.Fatalf("error = %v, want INVALID_PARAMS WireError", err)
	}
}

func TestToWireMessagesRoundTrip(t *testing.T) {
	in := agentcore.MessageList{
		agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content:   agentcore.ContentList{agentcore.NewTextContent("hi"), agentcore.NewImageContent("aGk=", "image/png")},
			Timestamp: 1700000000000,
			Origin:    agentcore.UserMessageOriginSubAgentReport,
		},
		agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content: agentcore.ContentList{
				agentcore.NewThinkingContent("thinking..."),
				agentcore.NewTextContent("answer"),
				agentcore.NewToolCallContent("c1", "bash", json.RawMessage(`{"command":"pwd"}`)),
			},
			API:           "openai",
			Provider:      "openai",
			Model:         "gpt-4o",
			Usage:         &agentcore.Usage{InputTokens: 10, OutputTokens: 20},
			StopReason:    "tool_use",
			Timestamp:     1700000001000,
			ResponseModel: "gpt-4o-2024",
			ResponseID:    "resp-1",
		},
		agentcore.ToolResultMessage{
			RoleField:  agentcore.RoleToolResult,
			ToolCallID: "c1",
			ToolName:   "bash",
			Content:    agentcore.ContentList{agentcore.NewTextContent("/root/projects/pigo")},
			Details:    map[string]any{"exitCode": 0, "lines": []any{"a", "b"}},
			IsError:    false,
			Timestamp:  1700000002000,
		},
		agentcore.CompactionMessage{
			RoleField:        agentcore.RoleCompaction,
			Summary:          "checkpoint summary",
			TokensBefore:     5000,
			CoveredMessages:  12,
			Timestamp:        1700000003000,
			Details:          json.RawMessage(`{"files":["a.go"]}`),
			UserInstructions: &agentcore.UserInstructionBlock{Summary: "asked for tests", Verbatim: []string{"run the tests"}},
		},
	}

	wire := ToWireMessages(in)
	if len(wire) != 4 {
		t.Fatalf("wire messages = %d, want 4", len(wire))
	}
	raw, err := json.Marshal(wire)
	if err != nil {
		t.Fatalf("marshal wire messages: %v", err)
	}
	if strings.Contains(string(raw), "agentcore") {
		t.Fatalf("serialized history leaks Go types: %s", raw)
	}

	var decoded []hostapi.WireMessage
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode wire messages: %v", err)
	}
	back, err := ToAgentMessages(decoded)
	if err != nil {
		t.Fatalf("ToAgentMessages: %v", err)
	}
	if len(back) != len(in) {
		t.Fatalf("round-trip length = %d, want %d", len(back), len(in))
	}

	// Verify meaningful fields per role after the JSON round trip.
	um := back[0].(agentcore.UserMessage)
	if um.Timestamp != 1700000000000 || um.Origin != agentcore.UserMessageOriginSubAgentReport {
		t.Errorf("user header wrong: %+v", um)
	}
	if len(um.Content) != 2 {
		t.Errorf("user content blocks = %d, want 2", len(um.Content))
	}
	am := back[1].(agentcore.AssistantMessage)
	if am.API != "openai" || am.Model != "gpt-4o" || am.ResponseID != "resp-1" || am.StopReason != "tool_use" {
		t.Errorf("assistant fields wrong: %+v", am)
	}
	if am.Usage == nil || am.Usage.InputTokens != 10 || am.Usage.OutputTokens != 20 {
		t.Errorf("assistant usage wrong: %+v", am.Usage)
	}
	if len(am.Content) != 3 {
		t.Errorf("assistant content blocks = %d, want 3", len(am.Content))
	}
	tr := back[2].(agentcore.ToolResultMessage)
	if tr.ToolCallID != "c1" || tr.ToolName != "bash" || tr.IsError {
		t.Errorf("tool result header wrong: %+v", tr)
	}
	details, ok := tr.Details.(map[string]any)
	if !ok || details["exitCode"] != float64(0) {
		t.Errorf("tool result details not decoded as generic JSON: %#v", tr.Details)
	}
	cm := back[3].(agentcore.CompactionMessage)
	if cm.Summary != "checkpoint summary" || cm.TokensBefore != 5000 || cm.CoveredMessages != 12 {
		t.Errorf("compaction fields wrong: %+v", cm)
	}
	if string(cm.Details) != `{"files":["a.go"]}` {
		t.Errorf("compaction details = %s", cm.Details)
	}
	if cm.UserInstructions == nil || cm.UserInstructions.Summary != "asked for tests" || len(cm.UserInstructions.Verbatim) != 1 {
		t.Errorf("compaction user instructions wrong: %+v", cm.UserInstructions)
	}
}

func TestToWireMessagesIndependentFromSource(t *testing.T) {
	args := json.RawMessage(`{"a":1}`)
	details := map[string]any{"k": "v"}
	src := agentcore.MessageList{
		agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content:   agentcore.ContentList{agentcore.NewToolCallContent("c1", "x", args)},
		},
		agentcore.ToolResultMessage{
			RoleField:  agentcore.RoleToolResult,
			ToolCallID: "c1",
			ToolName:   "x",
			Details:    details,
		},
	}
	wire := ToWireMessages(src)
	// Mutating the source must not change the wire snapshot.
	args[4] = '9'
	details["k"] = "changed"
	if strings.Contains(string(wire[0].Content[0].Arguments), "9") {
		t.Fatalf("wire arguments aliased the source: %s", wire[0].Content[0].Arguments)
	}
	if strings.Contains(string(wire[1].Details), "changed") {
		t.Fatalf("wire details aliased the source: %s", wire[1].Details)
	}
}

func TestToWireMessagesEmptyIsArray(t *testing.T) {
	raw, err := json.Marshal(ToWireMessages(nil))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(raw) != "[]" {
		t.Fatalf("empty history = %s, want []", raw)
	}
	raw, err = json.Marshal(ToWireContentList(nil))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(raw) != "[]" {
		t.Fatalf("empty content = %s, want []", raw)
	}
}

// unmarshalableDetails is a custom struct containing a channel so json.Marshal
// fails on it. It must never panic or leak the type name.
type unmarshalableDetails struct {
	Name string
	Ch   chan int
}

func TestDetailsDegradation(t *testing.T) {
	t.Run("nil details stays absent", func(t *testing.T) {
		msg := agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "c1", ToolName: "x"}
		wire := ToWireMessages(agentcore.MessageList{msg})[0]
		if wire.Details != nil || wire.DetailsOmitted {
			t.Fatalf("nil details produced details=%s omitted=%v", wire.Details, wire.DetailsOmitted)
		}
	})

	t.Run("normal json details pass through", func(t *testing.T) {
		for _, details := range []any{
			map[string]any{"a": 1, "b": []any{"x", "y"}},
			[]any{1, 2, 3},
			"plain string",
			float64(1.5),
		} {
			msg := agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "c1", ToolName: "x", Details: details}
			wire := ToWireMessages(agentcore.MessageList{msg})[0]
			if wire.DetailsOmitted {
				t.Errorf("normal details %#v marked omitted", details)
			}
			var a, b any
			rawIn, _ := json.Marshal(details)
			_ = json.Unmarshal(rawIn, &a)
			_ = json.Unmarshal(wire.Details, &b)
			if !reflect.DeepEqual(a, b) {
				t.Errorf("details round-trip mismatch: got %s want %s", wire.Details, rawIn)
			}
		}
	})

	t.Run("unmarshalable details degrade without panic", func(t *testing.T) {
		msg := agentcore.ToolResultMessage{
			RoleField:  agentcore.RoleToolResult,
			ToolCallID: "c1",
			ToolName:   "x",
			Content:    agentcore.ContentList{agentcore.NewTextContent("readable result")},
			Details:    unmarshalableDetails{Name: "secretStructName", Ch: make(chan int)},
		}
		wire := ToWireMessages(agentcore.MessageList{msg})[0]
		if !wire.DetailsOmitted {
			t.Fatal("unmarshalable details not marked omitted")
		}
		if wire.Details == nil {
			t.Fatal("omitted details should carry the short generic note")
		}
		note := string(wire.Details)
		if !json.Valid(wire.Details) {
			t.Fatalf("omitted note is not valid JSON: %s", note)
		}
		if strings.Contains(note, "secretStructName") || strings.Contains(note, "hostwire") {
			t.Fatalf("omitted note leaks internal type details: %s", note)
		}
		if got := toolResultText(wire); got != "readable result" {
			t.Fatalf("result content lost after degradation: %q", got)
		}
	})

	t.Run("oversize details degrade", func(t *testing.T) {
		big := strings.Repeat("x", 4096)
		msg := agentcore.ToolResultMessage{
			RoleField:  agentcore.RoleToolResult,
			ToolCallID: "c1",
			ToolName:   "x",
			Content:    agentcore.ContentList{agentcore.NewTextContent("ok")},
			Details:    map[string]string{"blob": big},
		}
		wire := ToWireMessagesLimit(agentcore.MessageList{msg}, 512)[0]
		if !wire.DetailsOmitted {
			t.Fatal("oversize details not marked omitted at 512-byte budget")
		}
		if len(wire.Details) > 512 {
			t.Fatalf("omitted note exceeds budget: %d bytes", len(wire.Details))
		}
		if strings.Contains(string(wire.Details), big) {
			t.Fatal("oversize details payload leaked despite omission")
		}
	})

	t.Run("default budget keeps 256 KiB and drops larger", func(t *testing.T) {
		under := strings.Repeat("a", DefaultMaxDetailsBytes-1024)
		over := strings.Repeat("b", DefaultMaxDetailsBytes+1024)
		msgUnder := agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "c1", ToolName: "x", Details: map[string]string{"v": under}}
		msgOver := agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "c2", ToolName: "x", Details: map[string]string{"v": over}}
		wire := ToWireMessages(agentcore.MessageList{msgUnder, msgOver})
		if wire[0].DetailsOmitted {
			t.Error("details under default budget flagged omitted")
		}
		if !wire[1].DetailsOmitted {
			t.Error("details over default budget not flagged omitted")
		}
	})
}

func TestToolResultDetailsFields(t *testing.T) {
	details := map[string]any{"ok": true}
	results := []agentcore.ToolResultMessage{{
		RoleField:  agentcore.RoleToolResult,
		ToolCallID: "c1",
		ToolName:   "bash",
		Content:    agentcore.ContentList{agentcore.NewTextContent("done")},
		Details:    details,
		Timestamp:  123,
	}}
	wire := ToWireToolResults(results)
	if len(wire) != 1 {
		t.Fatalf("wire results = %d, want 1", len(wire))
	}
	r := wire[0]
	if r.ToolCallID != "c1" || r.ToolName != "bash" || r.Timestamp != 123 || r.IsError || r.DetailsOmitted {
		t.Fatalf("wire tool result = %+v", r)
	}
	var got map[string]any
	if err := json.Unmarshal(r.Details, &got); err != nil || got["ok"] != true {
		t.Fatalf("details = %s (%v)", r.Details, err)
	}
}

func TestToWireAssistantMessage(t *testing.T) {
	msg := agentcore.AssistantMessage{
		RoleField:     agentcore.RoleAssistant,
		Content:       agentcore.ContentList{agentcore.NewTextContent("hi")},
		API:           "anthropic",
		Provider:      "anthropic",
		Model:         "claude",
		Usage:         &agentcore.Usage{InputTokens: 1, OutputTokens: 2},
		StopReason:    "end_turn",
		Timestamp:     42,
		ResponseModel: "claude-x",
		ResponseID:    "msg_1",
	}
	wire := ToWireAssistantMessage(msg)
	if wire.Role != agentcore.RoleAssistant || wire.Timestamp != 42 || wire.Usage == nil || wire.Usage.OutputTokens != 2 {
		t.Fatalf("assistant wire = %+v", wire)
	}
	if len(wire.Content) != 1 || wire.Content[0].Text != "hi" {
		t.Fatalf("assistant wire content = %+v", wire.Content)
	}
}

func TestAskRequestRoundTrip(t *testing.T) {
	req := agentcore.AskRequest{Questions: []agentcore.AskQuestion{
		{Question: "Which?", Options: []string{"a", "b"}, Multi: true},
		{Question: "Why?", Options: nil, Multi: false},
	}}
	wire := ToWireAskRequest(req)
	if len(wire.Questions) != 2 {
		t.Fatalf("wire questions = %d, want 2", len(wire.Questions))
	}
	if !wire.Questions[0].Multi || len(wire.Questions[0].Options) != 2 {
		t.Fatalf("question 0 = %+v", wire.Questions[0])
	}
	if wire.Questions[1].Options == nil {
		t.Fatal("nil options should become an empty non-nil slice for [] serialization")
	}
	raw, err := json.Marshal(wire)
	if err != nil {
		t.Fatalf("marshal ask request: %v", err)
	}
	if !strings.Contains(string(raw), `"options":[]`) {
		t.Fatalf("empty options serialized as null: %s", raw)
	}
	var decoded hostapi.WireAskRequest
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode ask request: %v", err)
	}
	if decoded.Questions[1].Question != "Why?" {
		t.Fatalf("decoded ask request = %+v", decoded)
	}

	resp := hostapi.WireAskResponse{Answers: []hostapi.WireAskAnswer{
		{Selected: []string{"a", "b"}, Text: "note"},
		{Selected: nil, Text: "free text"},
	}}
	agentResp := FromWireAskResponse(resp)
	if len(agentResp.Answers) != 2 {
		t.Fatalf("agent answers = %d, want 2", len(agentResp.Answers))
	}
	if !reflect.DeepEqual(agentResp.Answers[0].Selected, []string{"a", "b"}) || agentResp.Answers[0].Text != "note" {
		t.Fatalf("answer 0 = %+v", agentResp.Answers[0])
	}
	if agentResp.Answers[1].Selected == nil {
		t.Fatal("nil selected should become an empty non-nil slice")
	}
	if agentResp.Answers[1].Text != "free text" {
		t.Fatalf("answer 1 = %+v", agentResp.Answers[1])
	}
}

func TestTrustDecisionMappingAllEnums(t *testing.T) {
	cases := []struct {
		in   trustdecision.Decision
		wire hostapi.WireTrustDecision
	}{
		{trustdecision.Undecided, hostapi.TrustDecisionUndecided},
		{trustdecision.Trusted, hostapi.TrustDecisionTrusted},
		{trustdecision.Untrusted, hostapi.TrustDecisionUntrusted},
	}
	for _, tc := range cases {
		got := ToWireTrustDecision(tc.in)
		if got != tc.wire {
			t.Errorf("ToWireTrustDecision(%v) = %q, want %q", tc.in, got, tc.wire)
		}
		if back := FromWireTrustDecision(got); back != tc.in {
			t.Errorf("FromWireTrustDecision(%q) = %v, want %v", got, back, tc.in)
		}
	}
	// Unknown wire strings normalize to undecided (never grant trust).
	for _, raw := range []hostapi.WireTrustDecision{"", "disabled", "TRUSTED", "yes"} {
		if got := FromWireTrustDecision(raw); got != trustdecision.Undecided {
			t.Errorf("FromWireTrustDecision(%q) = %v, want Undecided", raw, got)
		}
	}
	// An out-of-range Decision also normalizes to undecided on the wire.
	if got := ToWireTrustDecision(trustdecision.Decision(99)); got != hostapi.TrustDecisionUndecided {
		t.Errorf("out-of-range decision mapped to %q, want undecided", got)
	}
}

func TestToWireMessagesLimitZeroUsesDefault(t *testing.T) {
	msg := agentcore.ToolResultMessage{
		RoleField: agentcore.RoleToolResult, ToolCallID: "c1", ToolName: "x",
		Details: map[string]string{"v": strings.Repeat("a", 100)},
	}
	wire := ToWireMessagesLimit(agentcore.MessageList{msg}, 0)[0]
	if wire.DetailsOmitted {
		t.Fatal("limit 0 should use the default budget, not omit small details")
	}
}

func TestHostwireDependenciesAllowed(t *testing.T) {
	// Enforced by the go list dependency guard in hostapi's package tests when
	// those run; this in-package check keeps the import contract close to the
	// code by asserting the package compiles against the allowed types only.
	allowed := map[string]bool{
		"encoding/json": true,
		"fmt":           true,
		"github.com/roberChen/pigo/internal/agentcore":     true,
		"github.com/roberChen/pigo/internal/hostapi":       true,
		"github.com/roberChen/pigo/internal/trustdecision": true,
	}
	imports := hostwireProductionImports(t)
	for _, path := range imports {
		if !allowed[path] {
			t.Errorf("hostwire production import %q is not on the §3.5 allow-list", path)
		}
	}
	_ = allowed
}

func toolResultText(wm hostapi.WireMessage) string {
	var b strings.Builder
	for _, c := range wm.Content {
		if c.Type == ContentTypeText {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}
