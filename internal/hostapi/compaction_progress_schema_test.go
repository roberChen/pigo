// This file is the independent schema/table guard for the compaction.progress
// wire event: the constant, the sequenced/data-type tables, the host-event
// mapping, the frozen EventTable position (between compaction.start and
// compaction), the on-disk golden file, and the DTO's list/marshal rules.
package hostapi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCompactionProgressSchemaTables pins every table the wire contract reads
// for compaction.progress and its position in the frozen event order.
func TestCompactionProgressSchemaTables(t *testing.T) {
	if EventTypeCompactionProgress != "compaction.progress" {
		t.Fatalf("EventTypeCompactionProgress = %q, want %q", EventTypeCompactionProgress, "compaction.progress")
	}
	if !SequencedEventTypes[EventTypeCompactionProgress] {
		t.Error("compaction.progress is missing from SequencedEventTypes")
	}
	if ControlEventTypes[EventTypeCompactionProgress] {
		t.Error("compaction.progress must not be a control event")
	}
	if got := EventDataTypes[EventTypeCompactionProgress]; got != "WireCompactionProgressData" {
		t.Errorf("EventDataTypes[compaction.progress] = %q, want WireCompactionProgressData", got)
	}
	if got := HostEventTypeMap["CompactionProgress"]; got != EventTypeCompactionProgress {
		t.Errorf("HostEventTypeMap[CompactionProgress] = %q, want %q", got, EventTypeCompactionProgress)
	}

	table := EventTable()
	index := map[string]int{}
	for i, spec := range table {
		index[spec.Type] = i
	}
	start, hasStart := index[EventTypeCompactionStart]
	progress, hasProgress := index[EventTypeCompactionProgress]
	done, hasDone := index[EventTypeCompaction]
	if !hasStart || !hasProgress || !hasDone {
		t.Fatalf("EventTable missing one of compaction.start/progress/compaction: %+v", table)
	}
	if !(start < progress && progress < done) {
		t.Errorf("EventTable order: compaction.start@%d compaction.progress@%d compaction@%d, want start < progress < compaction",
			start, progress, done)
	}
	if got := table[progress].Data; got != "WireCompactionProgressData" {
		t.Errorf("EventTable entry data = %q, want WireCompactionProgressData", got)
	}
}

// TestCompactionProgressGoldenFileOnDisk proves the checked-in golden exists,
// is valid JSON, and decodes into the DTO with every documented field.
func TestCompactionProgressGoldenFileOnDisk(t *testing.T) {
	path := filepath.Join("testdata", "golden", "WireCompactionProgressData.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("golden file %s: %v (run `go test ./internal/hostapi -run TestGoldenFilesOnDisk -update` to create it)", path, err)
	}
	var golden struct {
		Type string          `json:"type"`
		Body json.RawMessage `json:"body"`
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatalf("golden file is not valid JSON: %v", err)
	}
	if golden.Type != "WireCompactionProgressData" {
		t.Errorf("golden type = %q, want WireCompactionProgressData", golden.Type)
	}
	var dto WireCompactionProgressData
	if err := json.Unmarshal(golden.Body, &dto); err != nil {
		t.Fatalf("golden body does not decode into WireCompactionProgressData: %v", err)
	}
	if dto.Attempt != 1 || dto.Thinking == "" || dto.Text == "" {
		t.Errorf("golden body = %+v, want attempt 1 with thinking and text", dto)
	}
	if len(dto.Content) != 2 || dto.Content[0].Type != "thinking" || dto.Content[1].Type != "text" {
		t.Errorf("golden content = %+v, want thinking then text", dto.Content)
	}
	// A golden example for the DTO must exist in the source list too, so -update
	// cannot silently drop it.
	found := false
	for _, ex := range goldenExamples() {
		if ex.Type == "WireCompactionProgressData" {
			found = true
			if err := decodeByName(t, ex.Type, []byte(ex.JSON)); err != nil {
				t.Errorf("goldenExamples entry does not decode into the DTO: %v", err)
			}
		}
	}
	if !found {
		t.Error("goldenExamples() has no WireCompactionProgressData entry")
	}
}

// TestCompactionProgressDTOJSONShape pins the DTO's wire shape: attempt is
// always present, thinking/text are omitted when empty, and content is a JSON
// array (never null) even when there are no content blocks.
func TestCompactionProgressDTOJSONShape(t *testing.T) {
	full, err := json.Marshal(WireCompactionProgressData{
		Attempt:  2,
		Thinking: "plan",
		Text:     "draft",
		Content:  WireContentList{{Type: "thinking", Thinking: "plan"}, {Type: "text", Text: "draft"}},
	})
	if err != nil {
		t.Fatalf("marshal full: %v", err)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(full, &obj); err != nil {
		t.Fatalf("unmarshal full: %v", err)
	}
	for _, key := range []string{"attempt", "thinking", "text", "content"} {
		if _, ok := obj[key]; !ok {
			t.Errorf("full DTO JSON is missing %q: %s", key, full)
		}
	}
	if string(obj["attempt"]) != "2" {
		t.Errorf("attempt = %s, want 2", obj["attempt"])
	}
	if string(obj["thinking"]) != `"plan"` || string(obj["text"]) != `"draft"` {
		t.Errorf("thinking/text = %s/%s, want plan/draft", obj["thinking"], obj["text"])
	}
	if !strings.HasPrefix(string(obj["content"]), "[") {
		t.Errorf("content = %s, want a JSON array", obj["content"])
	}

	// Minimal snapshot: attempt stays, thinking/text disappear, and an empty
	// (non-nil) content list marshals as [] — the shape the encoder produces
	// (hostwire.ToWireContentList returns a non-nil list, pinned in hostconvert's
	// contract tests; the DTO itself has no custom marshaler).
	minimal, err := json.Marshal(WireCompactionProgressData{Attempt: 1, Content: WireContentList{}})
	if err != nil {
		t.Fatalf("marshal minimal: %v", err)
	}
	var minObj map[string]json.RawMessage
	if err := json.Unmarshal(minimal, &minObj); err != nil {
		t.Fatalf("unmarshal minimal: %v", err)
	}
	if _, ok := minObj["attempt"]; !ok {
		t.Errorf("minimal DTO JSON is missing attempt: %s", minimal)
	}
	for _, key := range []string{"thinking", "text"} {
		if _, ok := minObj[key]; ok {
			t.Errorf("empty %s must be omitted: %s", key, minimal)
		}
	}
	if got := string(minObj["content"]); got != "[]" {
		t.Errorf("content = %s, want [] (never null)", got)
	}
}
