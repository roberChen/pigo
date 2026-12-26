// This file is the independent wire-conversion test for compaction streaming:
// encode/decode round trips a CompactionProgress frame with thinking, text and
// ordered content blocks, the encoded payload carries attempt/thinking/text and
// a non-null content array, and a minimal (attempt-only) payload decodes into a
// progress frame with no content blocks.
package hostconvert

import (
	"encoding/json"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

// TestCompactionProgressWireRoundTripIndependent round-trips a multi-block
// snapshot through ToWireEvent/FromWireEvent and checks every field plus the
// provider block order survives the wire.
func TestCompactionProgressWireRoundTripIndependent(t *testing.T) {
	src := agenthost.CompactionProgress{
		RunID:    "run-wire-1",
		Attempt:  4,
		Thinking: "plan then refine",
		Text:     "## Goal\ndraft",
		Content: agentcore.ContentList{
			agentcore.NewThinkingContent("plan"),
			agentcore.NewTextContent("## Goal\n"),
			agentcore.NewThinkingContent(" refine"),
			agentcore.NewTextContent("draft"),
		},
	}
	wire, ok := ToWireEvent(in, src)
	if !ok {
		t.Fatal("CompactionProgress produced no wire frame")
	}
	if wire.Type != hostapi.EventTypeCompactionProgress {
		t.Fatalf("wire type = %q, want %q", wire.Type, hostapi.EventTypeCompactionProgress)
	}
	if wire.RunID != "run-wire-1" {
		t.Fatalf("wire runId = %q, want run-wire-1", wire.RunID)
	}
	assertNoNull(t, "compaction.progress", wire.Data)

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(wire.Data, &obj); err != nil {
		t.Fatalf("wire data is not a JSON object: %v", err)
	}
	if got := rawOf(t, obj, "attempt"); got != "4" {
		t.Errorf("data.attempt = %s, want 4", got)
	}
	if got := rawOf(t, obj, "thinking"); got != `"plan then refine"` {
		t.Errorf("data.thinking = %s, want the cumulative thinking", got)
	}
	if got := rawOf(t, obj, "text"); got != `"## Goal\ndraft"` {
		t.Errorf("data.text = %s, want the cumulative text", got)
	}
	if got := rawOf(t, obj, "content"); len(got) == 0 || got[0] != '[' {
		t.Errorf("data.content = %s, want a JSON array", got)
	}

	back, ok, err := FromWireEvent(wire)
	if err != nil || !ok {
		t.Fatalf("FromWireEvent: ok=%v err=%v", ok, err)
	}
	got, ok := back.(agenthost.CompactionProgress)
	if !ok {
		t.Fatalf("decoded %T, want agenthost.CompactionProgress", back)
	}
	if got.RunID != "run-wire-1" || got.Attempt != 4 || got.Thinking != "plan then refine" || got.Text != "## Goal\ndraft" {
		t.Fatalf("decoded frame = %+v", got)
	}
	if len(got.Content) != 4 {
		t.Fatalf("decoded Content = %d blocks, want 4: %#v", len(got.Content), got.Content)
	}
	wantKinds := []string{"thinking", "text", "thinking", "text"}
	for i, c := range got.Content {
		kind := ""
		switch c.(type) {
		case agentcore.ThinkingContent:
			kind = "thinking"
		case agentcore.TextContent:
			kind = "text"
		}
		if kind != wantKinds[i] {
			t.Errorf("decoded Content[%d] = %T, want %s (order preserved)", i, c, wantKinds[i])
		}
	}
	if tc, ok := got.Content[3].(agentcore.TextContent); !ok || tc.Text != "draft" {
		t.Errorf("decoded Content[3] = %#v, want TextContent{draft}", got.Content[3])
	}
}

// TestCompactionProgressWireEmptyAndMinimalContent pins both ends of the
// content-list rule: an empty source list encodes as [] (never null), and a
// minimal payload without a content key decodes to an empty progress frame.
func TestCompactionProgressWireEmptyAndMinimalContent(t *testing.T) {
	wire, ok := ToWireEvent(in, agenthost.CompactionProgress{RunID: "r-empty", Attempt: 1, Thinking: "only reasoning"})
	if !ok {
		t.Fatal("CompactionProgress produced no wire frame")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(wire.Data, &obj); err != nil {
		t.Fatalf("wire data: %v", err)
	}
	if got := rawOf(t, obj, "content"); got != "[]" {
		t.Errorf("empty content encodes as %s, want []", got)
	}
	if _, present := obj["text"]; present {
		t.Errorf("empty text must be omitted, got %s", obj["text"])
	}
	assertNoNull(t, "compaction.progress empty", wire.Data)

	// The minimal payload contract: decode tolerates absent thinking/text/content.
	minimal := hostapi.WireEvent{
		Type:      hostapi.EventTypeCompactionProgress,
		SessionID: "s1",
		Epoch:     "e-1",
		Seq:       9,
		RunID:     "r-min",
		Data:      json.RawMessage(`{"attempt":1}`),
	}
	back, ok, err := FromWireEvent(minimal)
	if err != nil || !ok {
		t.Fatalf("FromWireEvent minimal: ok=%v err=%v", ok, err)
	}
	got, ok := back.(agenthost.CompactionProgress)
	if !ok {
		t.Fatalf("decoded %T, want agenthost.CompactionProgress", back)
	}
	if got.RunID != "r-min" || got.Attempt != 1 || got.Thinking != "" || got.Text != "" {
		t.Errorf("decoded minimal frame = %+v", got)
	}
	if len(got.Content) != 0 {
		t.Errorf("decoded minimal content = %#v, want empty", got.Content)
	}
}
