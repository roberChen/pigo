package agentcore

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestSubAgentTranscriptConstantAnchors(t *testing.T) {
	if SubAgentTranscriptPageBytes != 1<<20 || MinSubAgentTranscriptPageBytes != 64<<10 {
		t.Fatal("transcript page constants changed")
	}
	if SubAgentTranscriptKnownMax != 16 || SubAgentTranscriptFrameReserve != 512 {
		t.Fatal("transcript wire limits changed")
	}
	if SubAgentTranscriptMaxIDBytes != 256 || SubAgentTranscriptMaxWatchIDBytes != 64 || SubAgentTranscriptMaxCursorBytes != 512 {
		t.Fatal("transcript identifier limits changed")
	}
	if SubAgentTranscriptActiveBlockCap != 2<<20 || SubAgentTranscriptMaxMetaRunes != 512 {
		t.Fatal("transcript body limits changed")
	}
	if SubAgentTranscriptSpoolQuota != 256<<20 || SubAgentTranscriptSpoolReserve != 64<<20 || SubAgentTranscriptSlots != 2 {
		t.Fatal("transcript spool limits changed")
	}
	if SubAgentTranscriptChildBudget != 32<<20 || SubAgentTranscriptAggregateBudget != 128<<20 {
		t.Fatal("transcript memory budgets changed")
	}
	if SubAgentPinTTL != time.Minute || SubAgentPinMax != 8 || SubAgentReleasedWatchGrace != 5*time.Second {
		t.Fatal("transcript pin limits changed")
	}
	if SubAgentSpoolReapGrace != 10*time.Minute || SubAgentRetiredCap != 4 || SubAgentRetiredTTL != time.Minute || SubAgentRetiredBytes != 16<<20 {
		t.Fatal("transcript retirement limits changed")
	}
	if SubAgentSnapshotCap != 8 || SubAgentSnapshotTTL != time.Minute || SubAgentCursorVersion != 1 {
		t.Fatal("transcript snapshot limits changed")
	}
	if !errors.Is(ErrNoSuchSubAgent, ErrNoSuchSubAgent) || ErrTranscriptCursorExpired.Error() != "agentcore: transcript cursor expired" || ErrTranscriptTooLarge.Error() != "agentcore: transcript fragment exceeds frame limit" {
		t.Fatal("transcript sentinel values changed")
	}
}

func TestSubAgentTranscriptJSONTags(t *testing.T) {
	assertJSONTags(t, reflect.TypeOf(SubAgentBlockVersion{}), []string{"seq", "rev", "textLen,omitempty", "argsLen,omitempty", "resultLen,omitempty", "diffLen,omitempty"})
	assertJSONTags(t, reflect.TypeOf(SubAgentTranscriptBlock{}), []string{
		"seq", "rev", "kind", "toolCallId,omitempty", "toolName,omitempty",
		"text,omitempty", "textStart,omitempty", "textPresent,omitempty", "textMore,omitempty",
		"args,omitempty", "argsStart,omitempty", "argsPresent,omitempty", "argsMore,omitempty",
		"result,omitempty", "resultStart,omitempty", "resultPresent,omitempty", "resultMore,omitempty",
		"diff,omitempty", "diffStart,omitempty", "diffPresent,omitempty", "diffMore,omitempty",
		"imageMime,omitempty", "imageBytes,omitempty", "failed,omitempty", "done,omitempty", "resultDone,omitempty",
		"interrupted,omitempty", "tokens,omitempty", "more,omitempty", "omitted,omitempty", "omittedReason,omitempty", "liveCapped,omitempty",
	})
	assertJSONTags(t, reflect.TypeOf(SubAgentTranscriptSnapshot{}), []string{
		"id", "instance,omitempty", "description,omitempty", "activity,omitempty", "tokens", "startedAt", "rev", "done,omitempty",
		"unchanged,omitempty", "resync,omitempty", "blocks", "hasMore,omitempty", "nextCursor,omitempty", "pinned,omitempty",
	})
}

func assertJSONTags(t *testing.T, typ reflect.Type, want []string) {
	t.Helper()
	if typ.NumField() != len(want) {
		t.Fatalf("%s has %d fields, want %d", typ, typ.NumField(), len(want))
	}
	for i, tag := range want {
		if got := typ.Field(i).Tag.Get("json"); got != tag {
			t.Errorf("%s.%s json tag = %q, want %q", typ, typ.Field(i).Name, got, tag)
		}
	}
}

func TestSubAgentTranscriptBlocksMarshalAsArray(t *testing.T) {
	raw, err := json.Marshal(SubAgentTranscriptSnapshot{ID: "child", Blocks: []SubAgentTranscriptBlock{}})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if blocks, ok := got["blocks"].([]any); !ok || len(blocks) != 0 {
		t.Fatalf("blocks = %#v, want a non-null empty array", got["blocks"])
	}
}
