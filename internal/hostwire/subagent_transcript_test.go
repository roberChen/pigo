package hostwire

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/hostapi"
)

func transcriptTestBlock() agentcore.SubAgentTranscriptBlock {
	return agentcore.SubAgentTranscriptBlock{
		Seq: 7, Rev: 91, Kind: "tool_call", ToolCallID: "call-7", ToolName: "edit",
		Text: "text\n<>&", TextStart: 3, TextPresent: true, TextMore: true,
		Args: `{"path":"a.go"}`, ArgsStart: 4, ArgsPresent: true, ArgsMore: true,
		Result: "result", ResultStart: 5, ResultPresent: true, ResultMore: true,
		Diff: "diff", DiffStart: 6, DiffPresent: true, DiffMore: true,
		ImageMime: "image/png", ImageBytes: 123,
		Failed: true, Done: true, ResultDone: true, Interrupted: true,
		Tokens: 321, More: true, Omitted: true, OmittedReason: "quota", LiveCapped: true,
	}
}

func transcriptTestSnapshot() agentcore.SubAgentTranscriptSnapshot {
	second := transcriptTestBlock()
	second.Seq, second.Rev, second.Kind = 8, 92, "text"
	second.Text, second.Omitted, second.LiveCapped = "第二块", false, false
	return agentcore.SubAgentTranscriptSnapshot{
		ID: "job-1", Instance: 42, Description: "inspect", Activity: "Editing",
		Tokens: 999, StartedAt: time.Date(2026, 2, 3, 4, 5, 6, 789012345, time.UTC),
		Rev: 100, Done: true, Unchanged: true, Resync: true,
		Blocks:  []agentcore.SubAgentTranscriptBlock{transcriptTestBlock(), second},
		HasMore: true, NextCursor: "cursor-123", Pinned: true,
	}
}

func TestSubAgentTranscriptFieldRoundTripAndJSONEquivalence(t *testing.T) {
	snap := transcriptTestSnapshot()
	wire := ToWireSubAgentTranscript(snap)
	back := FromWireSubAgentTranscript(wire)
	if !reflect.DeepEqual(back, snap) {
		t.Fatalf("snapshot round trip differs:\n got %#v\nwant %#v", back, snap)
	}
	blockBack := FromWireSubAgentTranscriptBlock(ToWireSubAgentTranscriptBlock(snap.Blocks[0]))
	if !reflect.DeepEqual(blockBack, snap.Blocks[0]) {
		t.Fatalf("block round trip differs:\n got %#v\nwant %#v", blockBack, snap.Blocks[0])
	}

	coreBlock, err := json.Marshal(snap.Blocks[0])
	if err != nil {
		t.Fatalf("marshal core block: %v", err)
	}
	wireBlock, err := json.Marshal(ToWireSubAgentTranscriptBlock(snap.Blocks[0]))
	if err != nil {
		t.Fatalf("marshal wire block: %v", err)
	}
	if !bytes.Equal(coreBlock, wireBlock) {
		t.Fatalf("block JSON differs:\ncore %s\nwire %s", coreBlock, wireBlock)
	}

	coreSnap, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal core snapshot: %v", err)
	}
	wireSnap, err := json.Marshal(wire)
	if err != nil {
		t.Fatalf("marshal wire snapshot: %v", err)
	}
	if !bytes.Equal(coreSnap, wireSnap) {
		t.Fatalf("snapshot JSON differs:\ncore %s\nwire %s", coreSnap, wireSnap)
	}
}

func TestSubAgentTranscriptEmptyBlocksAreArrays(t *testing.T) {
	for name, snap := range map[string]agentcore.SubAgentTranscriptSnapshot{
		"nil":   {ID: "nil", Blocks: nil},
		"empty": {ID: "empty", Blocks: []agentcore.SubAgentTranscriptBlock{}},
	} {
		wire := ToWireSubAgentTranscript(snap)
		if wire.Blocks == nil {
			t.Fatalf("%s: ToWire Blocks is nil", name)
		}
		raw, err := json.Marshal(wire)
		if err != nil {
			t.Fatalf("%s: marshal: %v", name, err)
		}
		if !bytes.Contains(raw, []byte(`"blocks":[]`)) {
			t.Fatalf("%s: blocks did not encode as []: %s", name, raw)
		}
		if back := FromWireSubAgentTranscript(wire); back.Blocks == nil || len(back.Blocks) != 0 {
			t.Fatalf("%s: FromWire Blocks = %#v, want non-nil empty", name, back.Blocks)
		}
	}
	if back := FromWireSubAgentTranscript(hostapi.WireSubAgentTranscriptResult{}); back.Blocks == nil {
		t.Fatal("null/omitted wire Blocks did not normalize to an array")
	}
}

func TestSubAgentTranscriptParamsAndKnownRoundTrip(t *testing.T) {
	query := agentcore.SubAgentTranscriptQuery{
		Rev: 10, Instance: 11,
		Known: []agentcore.SubAgentBlockVersion{
			{Seq: 1, Rev: 2, TextLen: 3, ArgsLen: 4, ResultLen: 5, DiffLen: 6},
			{Seq: 2, Rev: 3, TextLen: -1, ResultLen: 999},
		},
		Cursor: "cursor", PageBytes: 65536, WatchID: "watch", Pin: true, Release: true, PinSeq: 12,
	}
	params := ToWireSubAgentTranscriptParams("session-1", "target-1", query)
	if params.SessionID != "session-1" || params.ID != "target-1" {
		t.Fatalf("params address = %+v", params)
	}
	back := FromWireSubAgentTranscriptParams(params)
	if !reflect.DeepEqual(back, query) {
		t.Fatalf("query round trip differs:\n got %#v\nwant %#v", back, query)
	}
	versions := ToWireSubAgentBlockVersions(query.Known)
	if !reflect.DeepEqual(FromWireSubAgentBlockVersions(versions), query.Known) {
		t.Fatalf("Known round trip = %#v, want %#v", versions, query.Known)
	}
	if ToWireSubAgentBlockVersions(nil) != nil || FromWireSubAgentBlockVersions(nil) != nil {
		t.Fatal("nil Known was not preserved")
	}
	emptyCore := []agentcore.SubAgentBlockVersion{}
	emptyWire := []hostapi.WireSubAgentBlockVersion{}
	if ToWireSubAgentBlockVersions(emptyCore) == nil || FromWireSubAgentBlockVersions(emptyWire) == nil {
		t.Fatal("non-nil empty Known was not preserved")
	}
}

func TestSubAgentTranscriptConstantsMatchAgentcore(t *testing.T) {
	ints := []struct {
		name       string
		wire, core int
	}{
		{"PageBytes", hostapi.SubAgentTranscriptPageBytes, agentcore.SubAgentTranscriptPageBytes},
		{"MinPageBytes", hostapi.MinSubAgentTranscriptPageBytes, agentcore.MinSubAgentTranscriptPageBytes},
		{"KnownMax", hostapi.SubAgentTranscriptKnownMax, agentcore.SubAgentTranscriptKnownMax},
		{"FrameReserve", hostapi.SubAgentTranscriptFrameReserve, agentcore.SubAgentTranscriptFrameReserve},
		{"MaxIDBytes", hostapi.SubAgentTranscriptMaxIDBytes, agentcore.SubAgentTranscriptMaxIDBytes},
		{"MaxWatchIDBytes", hostapi.SubAgentTranscriptMaxWatchIDBytes, agentcore.SubAgentTranscriptMaxWatchIDBytes},
		{"MaxCursorBytes", hostapi.SubAgentTranscriptMaxCursorBytes, agentcore.SubAgentTranscriptMaxCursorBytes},
		{"MaxMetaRunes", hostapi.SubAgentTranscriptMaxMetaRunes, agentcore.SubAgentTranscriptMaxMetaRunes},
		{"ActiveBlockCap", hostapi.SubAgentTranscriptActiveBlockCap, agentcore.SubAgentTranscriptActiveBlockCap},
		{"SpoolQuota", hostapi.SubAgentTranscriptSpoolQuota, agentcore.SubAgentTranscriptSpoolQuota},
		{"SpoolReserve", hostapi.SubAgentTranscriptSpoolReserve, agentcore.SubAgentTranscriptSpoolReserve},
		{"Slots", hostapi.SubAgentTranscriptSlots, agentcore.SubAgentTranscriptSlots},
		{"ChildBudget", hostapi.SubAgentTranscriptChildBudget, agentcore.SubAgentTranscriptChildBudget},
		{"AggregateBudget", hostapi.SubAgentTranscriptAggregateBudget, agentcore.SubAgentTranscriptAggregateBudget},
		{"PinMax", hostapi.SubAgentTranscriptPinMax, agentcore.SubAgentPinMax},
		{"RetiredCap", hostapi.SubAgentTranscriptRetiredCap, agentcore.SubAgentRetiredCap},
		{"RetiredBytes", hostapi.SubAgentTranscriptRetiredBytes, agentcore.SubAgentRetiredBytes},
		{"SnapshotCap", hostapi.SubAgentTranscriptSnapshotCap, agentcore.SubAgentSnapshotCap},
		{"CursorVersion", hostapi.SubAgentCursorVersion, agentcore.SubAgentCursorVersion},
	}
	for _, tc := range ints {
		if tc.wire != tc.core {
			t.Errorf("%s = %d, agentcore = %d", tc.name, tc.wire, tc.core)
		}
	}
	durations := []struct {
		name    string
		seconds int
		core    time.Duration
	}{
		{"PinTTL", hostapi.SubAgentTranscriptPinTTLSeconds, agentcore.SubAgentPinTTL},
		{"RetiredTTL", hostapi.SubAgentTranscriptRetiredTTLSeconds, agentcore.SubAgentRetiredTTL},
		{"SnapshotTTL", hostapi.SubAgentTranscriptSnapshotTTLSeconds, agentcore.SubAgentSnapshotTTL},
	}
	for _, tc := range durations {
		if time.Duration(tc.seconds)*time.Second != tc.core {
			t.Errorf("%s = %ds, agentcore = %s", tc.name, tc.seconds, tc.core)
		}
	}
	if hostapi.SubAgentReasonNotFound != "subagent_not_found" ||
		hostapi.SubAgentReasonCursorExpired != "transcript_cursor_expired" ||
		hostapi.SubAgentReasonPayloadTooLarge != "payload_too_large" {
		t.Fatal("transcript wire reason constants drifted")
	}
}
