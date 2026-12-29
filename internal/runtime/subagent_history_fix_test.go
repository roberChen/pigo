package runtime

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/roberChen/pigo/internal/agentcore"
)

// This file implements regressions for subagent history visibility: invalid
// UTF-8/GBK content, canonical target IDs, oversized multi-field blocks and
// exact page budgets.

func TestTranscriptNormalizesInvalidUTF8AndCanonicalizesIDs(t *testing.T) {
	rawGBK := string([]byte{0xC4, 0xE3, 0xBA, 0xC3})
	rawID := "call-" + string([]byte{0xff, 0xfe})
	canonicalID := agentcore.CanonicalSubAgentID(rawID)
	if canonicalID == rawID {
		t.Fatal("test ID unexpectedly valid UTF-8")
	}
	r, d := newTranscriptFixture(t, rawID, rawGBK)
	d.setIdentity("desc "+rawGBK, time.Unix(1, 2))
	d.noteActivity("activity " + rawGBK)
	bad := rawID + "-block"
	d.appendFullBlock(agentcore.SubAgentBlock{
		Kind: "kind-" + rawGBK, ToolCallID: bad, ToolName: "tool-" + rawGBK,
		Detail: "detail-" + rawGBK, Result: "result-" + rawGBK,
	}, agentcore.SubAgentTranscriptBlock{
		Kind: "kind-" + rawGBK, ToolCallID: bad, ToolName: "tool-" + rawGBK,
		Text: "text-" + rawGBK, Args: "args-" + rawGBK,
		Result: "result-" + rawGBK, Diff: "diff-" + rawGBK,
		ImageMime: "image/" + rawGBK, OmittedReason: "reason-" + rawGBK,
		Done: true, ResultDone: true,
	})

	snap, err := r.Transcript(context.Background(), rawID, agentcore.SubAgentTranscriptQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if snap.ID != canonicalID || !utf8.ValidString(snap.ID) {
		t.Fatalf("snapshot ID = %q, want canonical %q", snap.ID, canonicalID)
	}
	if !utf8.ValidString(snap.Description) || !utf8.ValidString(snap.Activity) {
		t.Fatalf("invalid snapshot metadata: %q / %q", snap.Description, snap.Activity)
	}
	if snap.Description != agentcore.NormalizeUTF8("desc "+rawGBK) ||
		snap.Activity != agentcore.NormalizeUTF8("activity "+rawGBK) {
		t.Fatalf("normalized metadata = %q / %q", snap.Description, snap.Activity)
	}
	for _, b := range snap.Blocks {
		stringsToCheck := []string{b.Kind, b.ToolCallID, b.ToolName, b.Text, b.Args, b.Result, b.Diff, b.ImageMime, b.OmittedReason}
		for _, s := range stringsToCheck {
			if !utf8.ValidString(s) {
				t.Fatalf("block %d has invalid UTF-8 field %q", b.Seq, s)
			}
		}
	}
	if got := snap.Blocks[len(snap.Blocks)-1].Text; got != agentcore.NormalizeUTF8("text-"+rawGBK) {
		t.Fatalf("normalized text = %q", got)
	}
}

func TestTranscriptInvalidUTF8KnownDeltaAndSpool(t *testing.T) {
	raw := strings.Repeat(string([]byte{0xC4, 0xE3, 0xBA, 0xC3}), 900)
	r, d := newTranscriptFixture(t, "child", "prompt")
	d.appendFullBlock(agentcore.SubAgentBlock{
		Kind: agentcore.SubAgentBlockToolCall, ToolCallID: "c1", ToolName: "read",
		Done: true,
	}, agentcore.SubAgentTranscriptBlock{
		Kind: agentcore.SubAgentBlockToolCall, ToolCallID: "c1", ToolName: "read",
		Args: raw, Result: raw, Done: true, ResultDone: true,
	})
	first, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{PageBytes: 700})
	if err != nil || !first.HasMore {
		t.Fatalf("first page = %+v, %v", first, err)
	}
	full := transcriptFullBody(t, r, "child", agentcore.SubAgentTranscriptQuery{PageBytes: 700})
	block := full.Blocks[len(full.Blocks)-1]
	want := agentcore.NormalizeUTF8(raw)
	if block.Args != want || block.Result != want {
		t.Fatalf("paged invalid body mismatch: args=%d result=%d want=%d", len(block.Args), len(block.Result), len(want))
	}
	if !utf8.ValidString(block.Args) || !utf8.ValidString(block.Result) {
		t.Fatal("paged body retained invalid UTF-8")
	}
	// Force the settled block through the spool path, then follow it with a
	// prefix-append Known delta. The normalized lengths must agree across both.
	d.fit(0)
	spilled := transcriptFullBody(t, r, "child", agentcore.SubAgentTranscriptQuery{PageBytes: 700})
	spilledBlock := spilled.Blocks[len(spilled.Blocks)-1]
	if spilledBlock.Args != want || spilledBlock.Result != want {
		t.Fatalf("rehydrated invalid body mismatch: args=%d result=%d", len(spilledBlock.Args), len(spilledBlock.Result))
	}
	oldRev := spilledBlock.Rev
	d.setField(len(d.fblocks)-1, transcriptFieldArgs, want+"tail", false)
	delta, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{
		Rev: oldRev, Instance: spilled.Instance,
		Known: []agentcore.SubAgentBlockVersion{{Seq: spilledBlock.Seq, Rev: spilledBlock.Rev, ArgsLen: len(want)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(delta.Blocks) != 1 || delta.Blocks[0].Args != "tail" || delta.Blocks[0].ArgsStart != len(want) {
		t.Fatalf("Known delta after normalization = %+v", delta.Blocks)
	}
}

func TestTranscriptMultiFieldOversizedPaging(t *testing.T) {
	r, d := newTranscriptFixture(t, "child", "prompt")
	args := strings.Repeat("a", 2200)
	result := strings.Repeat("界", 900)
	diff := strings.Repeat("diff\n", 700)
	d.appendFullBlock(agentcore.SubAgentBlock{
		Kind: agentcore.SubAgentBlockToolCall, ToolCallID: "big", ToolName: "write",
		Done: true,
	}, agentcore.SubAgentTranscriptBlock{
		Kind: agentcore.SubAgentBlockToolCall, ToolCallID: "big", ToolName: "write",
		Args: args, Result: result, Diff: diff, Done: true, ResultDone: true,
	})
	const budget = 700
	full := transcriptFullBody(t, r, "child", agentcore.SubAgentTranscriptQuery{PageBytes: budget})
	if len(full.Blocks) < 2 {
		t.Fatalf("blocks = %d, want prompt + oversized block", len(full.Blocks))
	}
	got := full.Blocks[len(full.Blocks)-1]
	if got.Args != args || got.Result != result || got.Diff != diff {
		t.Fatalf("multi-field page reconstruction mismatch: args=%d/%d result=%d/%d diff=%d/%d",
			len(got.Args), len(args), len(got.Result), len(result), len(got.Diff), len(diff))
	}
	if got.More || got.ArgsMore || got.ResultMore || got.DiffMore {
		t.Fatalf("final block retained fragment flags: %+v", got)
	}
}

func TestTranscriptFieldMoreExactBudget(t *testing.T) {
	fields := []struct {
		name  string
		field transcriptField
		value string
	}{
		{"text", transcriptFieldText, "xy"},
		{"args", transcriptFieldArgs, "xy"},
		{"result", transcriptFieldResult, "xy"},
		{"diff", transcriptFieldDiff, "xy"},
	}
	for _, tc := range fields {
		t.Run(tc.name, func(t *testing.T) {
			page := agentcore.SubAgentTranscriptSnapshot{ID: "child", Blocks: []agentcore.SubAgentTranscriptBlock{}}
			block := agentcore.SubAgentTranscriptBlock{Seq: 1, Kind: "text"}
			cur := transcriptCursor{V: agentcore.SubAgentCursorVersion, S: "s-1", B: 0}
			full := block
			setTranscriptField(&full, tc.field, tc.value, 0, true, false)
			full.More = true
			next := cur
			setCursorOffset(&next, tc.field, len(tc.value))
			next.M = fragmentMoreMask(full)
			fullPage := appendPageBlock(page, full)
			fullPage.HasMore = true
			fullPage.NextCursor = encodeCursor(next, true)
			raw, err := json.Marshal(fullPage)
			if err != nil {
				t.Fatal(err)
			}
			if got := longestFittingFieldPrefix(page, block, tc.field, tc.value, 0, len(raw), cur); got != len(tc.value) {
				t.Fatalf("exact full-field budget %d returned cut %d, want %d", len(raw), got, len(tc.value))
			}
		})
	}
}

func TestTranscriptFinalPageNotPricedAsContinuation(t *testing.T) {
	r, d := newTranscriptFixture(t, "child", "prompt")
	d.appendFullBlock(agentcore.SubAgentBlock{
		Kind: agentcore.SubAgentBlockText, Detail: "final",
		Done: true,
	}, agentcore.SubAgentTranscriptBlock{
		Kind: agentcore.SubAgentBlockText, Text: "final", Done: true,
	})
	large, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{PageBytes: 1 << 20})
	if err != nil || large.HasMore {
		t.Fatalf("large final page = %+v, %v", large, err)
	}
	raw, _ := json.Marshal(large)
	// The exact final response must fit without laying out a cursor/HasMore
	// continuation, even though the project's small-block trial used to price it.
	exact, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{PageBytes: len(raw)})
	if err != nil || exact.HasMore || exact.NextCursor != "" {
		t.Fatalf("exact final page = %+v, %v", exact, err)
	}
}
