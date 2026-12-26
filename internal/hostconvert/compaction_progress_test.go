// This file tests the compaction.progress wire conversion: the encode/decode
// round trip preserves the attempt, cumulative thinking/text and ordered content
// blocks, an empty content list stays an array (never null), and a malformed
// content payload is a decode error rather than a half-filled frame.
package hostconvert

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

// TestCompactionProgressRoundTrip encodes and decodes a progress frame and
// checks every field survives, including the provider block order.
func TestCompactionProgressRoundTrip(t *testing.T) {
	src := agenthost.CompactionProgress{
		RunID:    "r1",
		Attempt:  2,
		Thinking: "plan",
		Text:     "draft",
		Content: agentcore.ContentList{
			agentcore.NewThinkingContent("plan"),
			agentcore.NewTextContent("draft"),
		},
	}
	wire, ok := ToWireEvent(in, src)
	if !ok {
		t.Fatal("CompactionProgress produced no wire frame")
	}
	if wire.Type != hostapi.EventTypeCompactionProgress {
		t.Fatalf("type = %q, want %q", wire.Type, hostapi.EventTypeCompactionProgress)
	}
	if wire.RunID != "r1" {
		t.Fatalf("runId = %q, want r1", wire.RunID)
	}
	var data hostapi.WireCompactionProgressData
	mustUnmarshal(t, wire.Data, &data)
	if data.Attempt != 2 || data.Thinking != "plan" || data.Text != "draft" {
		t.Fatalf("data = %+v, want attempt 2 / plan / draft", data)
	}
	if len(data.Content) != 2 || data.Content[0].Type != "thinking" || data.Content[1].Type != "text" {
		t.Fatalf("content = %+v, want thinking then text", data.Content)
	}
	assertNoNull(t, "compaction.progress", wire.Data)

	back, ok, err := FromWireEvent(wire)
	if err != nil || !ok {
		t.Fatalf("decode: ok=%v err=%v", ok, err)
	}
	got, ok := back.(agenthost.CompactionProgress)
	if !ok {
		t.Fatalf("decoded %T, want CompactionProgress", back)
	}
	if got.RunID != "r1" || got.Attempt != 2 || got.Thinking != "plan" || got.Text != "draft" {
		t.Fatalf("decoded frame = %+v", got)
	}
	if len(got.Content) != 2 {
		t.Fatalf("decoded content = %d blocks, want 2", len(got.Content))
	}
	if tc, ok := got.Content[0].(agentcore.ThinkingContent); !ok || tc.Thinking != "plan" {
		t.Fatalf("decoded content[0] = %#v, want ThinkingContent{plan}", got.Content[0])
	}
	if tc, ok := got.Content[1].(agentcore.TextContent); !ok || tc.Text != "draft" {
		t.Fatalf("decoded content[1] = %#v, want TextContent{draft}", got.Content[1])
	}
}

// TestCompactionProgressEmptyContentIsArray pins the list rule for the new DTO:
// a snapshot with no content blocks still marshals content as [] and decodes
// back to an empty list.
func TestCompactionProgressEmptyContentIsArray(t *testing.T) {
	wire, ok := ToWireEvent(in, agenthost.CompactionProgress{RunID: "r1", Attempt: 1, Text: "draft"})
	if !ok {
		t.Fatal("CompactionProgress produced no wire frame")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(wire.Data, &obj); err != nil {
		t.Fatalf("data: %v", err)
	}
	if got := rawOf(t, obj, "content"); got != "[]" {
		t.Fatalf("content = %s, want []", got)
	}
	if _, present := obj["thinking"]; present {
		t.Fatalf("empty thinking must be omitted: %s", obj["thinking"])
	}
	back, ok, err := FromWireEvent(wire)
	if err != nil || !ok {
		t.Fatalf("decode: ok=%v err=%v", ok, err)
	}
	if got := back.(agenthost.CompactionProgress); got.Content == nil || len(got.Content) != 0 {
		t.Fatalf("decoded content = %#v, want an empty non-nil list", got.Content)
	}
}

// TestCompactionProgressMalformedContentErrors proves an unknown content block
// in the payload is an INVALID_PARAMS error, not a silently dropped block.
func TestCompactionProgressMalformedContentErrors(t *testing.T) {
	wire := hostapi.WireEvent{
		Type:      hostapi.EventTypeCompactionProgress,
		SessionID: "s1",
		Epoch:     "e-1",
		Seq:       1,
		RunID:     "r1",
		Data:      json.RawMessage(`{"attempt":1,"content":[{"type":"hologram"}]}`),
	}
	ev, ok, err := FromWireEvent(wire)
	if err == nil {
		t.Fatalf("expected a decode error, got ev=%v ok=%v", ev, ok)
	}
	var we *hostapi.WireError
	if !errors.As(err, &we) || we.Code != hostapi.CodeInvalidParams {
		t.Fatalf("error = %v, want a *WireError with INVALID_PARAMS", err)
	}
	if ok || ev != nil {
		t.Fatalf("an errored decode must not also return a frame: ev=%v ok=%v", ev, ok)
	}
}
