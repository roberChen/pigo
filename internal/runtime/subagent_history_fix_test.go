package runtime

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/provider"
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
	d.mu.Lock()
	ref := d.fblocks[len(d.fblocks)-1].spilled
	d.mu.Unlock()
	if ref == nil {
		t.Fatal("fit did not spill the settled invalid block")
	}
	if ref.rawTextLen != 0 || ref.rawArgsLen != len(want) || ref.rawResultLen != len(want) || ref.rawDiffLen != 0 {
		t.Fatalf("spool raw lengths = %d/%d/%d/%d, want 0/%d/%d/0",
			ref.rawTextLen, ref.rawArgsLen, ref.rawResultLen, ref.rawDiffLen, len(want), len(want))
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
			if got := longestFittingFieldPrefix(page, block, tc.field, tc.value, 0, len(raw)-1, cur); got >= len(tc.value) {
				t.Fatalf("budget L-1 returned full field cut %d, want partial or none", got)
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

func TestTranscriptStreamingMetadataNormalizesInvalidUTF8(t *testing.T) {
	raw := string([]byte{0xff, 0xfe})
	rawGBK := string([]byte{0xC4, 0xE3, 0xBA, 0xC3})
	rawName := "tool-" + raw
	r, d := newTranscriptFixture(t, "child", "prompt")
	args := json.RawMessage(`{"description":"detail-` + rawGBK + `"}`)
	call := agentcore.NewToolCallContent("call-1", rawName, args)
	msg := agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant,
		Content:   agentcore.ContentList{call},
	}
	wantName := agentcore.NormalizeUTF8(rawName)
	wantDetail := agentcore.NormalizeUTF8(toolSubject(rawName, args))
	d.observe(agentcore.MessageStartEvent{Message: msg})
	check := func(stage string, wantResult string) {
		t.Helper()
		live := r.LiveSnapshot()
		if len(live) != 1 {
			t.Fatalf("%s: live snapshots = %d, want 1", stage, len(live))
		}
		for _, b := range live[0].Blocks {
			for _, s := range []string{b.Kind, b.ToolCallID, b.ToolName, b.Detail, b.Result} {
				if !utf8.ValidString(s) {
					t.Fatalf("%s: public live block has invalid string %q", stage, s)
				}
			}
			if b.Kind == agentcore.SubAgentBlockToolCall {
				if b.ToolName != wantName {
					t.Fatalf("%s: live ToolName = %q, want %q", stage, b.ToolName, wantName)
				}
				if b.Detail != wantDetail {
					t.Fatalf("%s: live Detail = %q, want %q", stage, b.Detail, wantDetail)
				}
				if wantResult != "" && b.Result != wantResult {
					t.Fatalf("%s: live Result = %q, want %q", stage, b.Result, wantResult)
				}
			}
		}
		_, blocks := d.snapshot()
		for _, b := range blocks {
			for _, s := range []string{b.Kind, b.ToolCallID, b.ToolName, b.Detail, b.Result} {
				if !utf8.ValidString(s) {
					t.Fatalf("%s: progress block has invalid string %q", stage, s)
				}
			}
			if b.Kind == agentcore.SubAgentBlockToolCall && b.ToolName != wantName {
				t.Fatalf("%s: progress ToolName = %q, want %q", stage, b.ToolName, wantName)
			}
		}
	}
	check("start", "")
	// MessageUpdate takes the existing-block branch; it must not overwrite the
	// normalized metadata with raw invalid bytes.
	d.observe(agentcore.MessageUpdateEvent{Message: msg})
	check("update", "")
	d.observe(agentcore.MessageEndEvent{Message: msg})
	check("end", "")
	rawResult := "result-" + rawGBK
	wantResult := agentcore.NormalizeUTF8(toolResultDetail(agentcore.ContentList{agentcore.NewTextContent(rawResult)}, false))
	d.observe(agentcore.ToolExecutionEndEvent{
		ToolCallID: "call-1", ToolName: rawName,
		Result: agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(rawResult)}},
	})
	check("tool-end", wantResult)

	r2, d2 := newTranscriptFixture(t, "child-image", "prompt")
	img := agentcore.NewImageContent("aGVsbG8=", "image/"+rawGBK)
	imgMsg := agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant,
		Content:   agentcore.ContentList{img},
	}
	d2.observe(agentcore.MessageStartEvent{Message: imgMsg})
	d2.observe(agentcore.MessageUpdateEvent{Message: imgMsg})
	live := r2.LiveSnapshot()
	if len(live) != 1 || len(live[0].Blocks) != 2 {
		t.Fatalf("image live snapshot = %+v", live)
	}
	detail := live[0].Blocks[1].Detail
	if !utf8.ValidString(detail) || detail != agentcore.NormalizeUTF8("image/"+rawGBK) {
		t.Fatalf("image streaming Detail = %q", detail)
	}
	_, blocks := d2.snapshot()
	if got := blocks[1].Detail; !utf8.ValidString(got) || got != detail {
		t.Fatalf("image progress Detail = %q", got)
	}
}

func setTranscriptTestField(b *agentcore.SubAgentTranscriptBlock, field transcriptField, value string) {
	switch field {
	case transcriptFieldText:
		b.Text = value
	case transcriptFieldArgs:
		b.Args = value
	case transcriptFieldResult:
		b.Result = value
	case transcriptFieldDiff:
		b.Diff = value
	}
}

func transcriptTestFieldState(b agentcore.SubAgentTranscriptBlock, field transcriptField) (string, bool, bool) {
	switch field {
	case transcriptFieldText:
		return b.Text, b.TextPresent, b.TextMore
	case transcriptFieldArgs:
		return b.Args, b.ArgsPresent, b.ArgsMore
	case transcriptFieldResult:
		return b.Result, b.ResultPresent, b.ResultMore
	default:
		return b.Diff, b.DiffPresent, b.DiffMore
	}
}

func TestTranscriptEmittedFieldMoreFlags(t *testing.T) {
	fields := []struct {
		name  string
		field transcriptField
	}{
		{"text", transcriptFieldText},
		{"args", transcriptFieldArgs},
		{"result", transcriptFieldResult},
		{"diff", transcriptFieldDiff},
	}
	// A full field that fits as the first fragment must clear its own More flag
	// even though the block continues into a huge sibling field.
	for _, tc := range fields {
		t.Run("full-"+tc.name, func(t *testing.T) {
			r, d := newTranscriptFixture(t, "child", "prompt")
			full := agentcore.SubAgentTranscriptBlock{
				Kind: agentcore.SubAgentBlockToolCall, ToolCallID: "c", ToolName: "tool",
				Done: true, ResultDone: true,
			}
			setTranscriptTestField(&full, tc.field, "xy")
			switch tc.field {
			case transcriptFieldText:
				full.Args = strings.Repeat("q", 5000)
			case transcriptFieldArgs:
				full.Result = strings.Repeat("q", 5000)
			case transcriptFieldResult:
				full.Diff = strings.Repeat("q", 5000)
			case transcriptFieldDiff:
				// Diff has no later sibling field; put a huge block after it so the
				// page must continue, while the diff block itself is emitted whole.
				full.Diff = "xy"
			}
			d.appendFullBlock(agentcore.SubAgentBlock{
				Kind: agentcore.SubAgentBlockToolCall, ToolCallID: "c", ToolName: "tool", Done: true,
			}, full)
			if tc.field == transcriptFieldDiff {
				d.appendFullBlock(agentcore.SubAgentBlock{
					Kind: agentcore.SubAgentBlockText, Done: true,
				}, agentcore.SubAgentTranscriptBlock{
					Kind: agentcore.SubAgentBlockText, Text: strings.Repeat("q", 5000), Done: true,
				})
			}
			page, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{PageBytes: 1200})
			if err != nil {
				t.Fatal(err)
			}
			var got *agentcore.SubAgentTranscriptBlock
			for i := range page.Blocks {
				if page.Blocks[i].Seq == 2 {
					got = &page.Blocks[i]
					break
				}
			}
			if got == nil {
				t.Fatalf("first page blocks = %+v, want seq 2", page.Blocks)
			}
			value, present, more := transcriptTestFieldState(*got, tc.field)
			if !present || value != "xy" || more {
				t.Fatalf("full field %s = value %q present %v more %v, want xy/true/false", tc.name, value, present, more)
			}
		})
	}
	// A huge field is cut part-way and must keep its own More flag set.
	for _, tc := range fields {
		t.Run("partial-"+tc.name, func(t *testing.T) {
			r, d := newTranscriptFixture(t, "child", "prompt")
			full := agentcore.SubAgentTranscriptBlock{
				Kind: agentcore.SubAgentBlockText, ToolCallID: "c", ToolName: "tool",
				Done: true, ResultDone: true,
			}
			value := strings.Repeat("z", 5000)
			setTranscriptTestField(&full, tc.field, value)
			d.appendFullBlock(agentcore.SubAgentBlock{
				Kind: agentcore.SubAgentBlockText, ToolCallID: "c", ToolName: "tool", Done: true,
			}, full)
			page, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{PageBytes: 1200})
			if err != nil {
				t.Fatal(err)
			}
			var got *agentcore.SubAgentTranscriptBlock
			for i := range page.Blocks {
				if page.Blocks[i].Seq == 2 {
					got = &page.Blocks[i]
					break
				}
			}
			if got == nil {
				t.Fatalf("first page blocks = %+v, want seq 2", page.Blocks)
			}
			part, present, more := transcriptTestFieldState(*got, tc.field)
			if !present || part == "" || len(part) >= len(value) || !more {
				t.Fatalf("partial field %s = len %d present %v more %v", tc.name, len(part), present, more)
			}
		})
	}
}

func TestSubAgentInvalidLongIDIdentityIsCanonicalEverywhere(t *testing.T) {
	rawID := strings.Repeat("m", 255) + string([]byte{0xff}) // 256 raw bytes, 258 after expansion
	canonical := agentcore.CanonicalSubAgentID(rawID)
	if len(rawID) != 256 || len(canonical) != 258 || !utf8.ValidString(canonical) {
		t.Fatalf("bad test boundary: raw=%d canonical=%d", len(rawID), len(canonical))
	}
	t.Setenv("PIGO_HOME", t.TempDir())
	jobs := NewSubAgentJobs()
	t.Cleanup(jobs.ShutdownTranscript)
	reg := agenttool.NewToolRegistry()
	tool := NewSubAgentTool(SubAgentSpec{
		Name: "task", Description: "id identity", Jobs: jobs,
		NewRunConfig: func() RunConfig {
			child := &fauxProvider{
				name:   "faux-id-child",
				models: []provider.Model{{Provider: "faux-id-child", ID: "child"}},
				turns:  []fauxTurn{textTurn("done")},
			}
			return RunConfig{
				LoopConfig: LoopConfig{Model: "child", Stream: provider.StreamFnFromProvider(child)},
				Batch:      agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: reg}},
			}
		},
	})
	var mu sync.Mutex
	var progressIDs, endIDs, liveIDs []string
	emit := func(_ context.Context, ev agentcore.AgentEvent) error {
		mu.Lock()
		defer mu.Unlock()
		switch e := ev.(type) {
		case agentcore.SubAgentProgressEvent:
			progressIDs = append(progressIDs, e.ToolCallID)
			for _, item := range jobs.LiveSnapshot() {
				liveIDs = append(liveIDs, item.ToolCallID)
			}
		case agentcore.SubAgentEndEvent:
			endIDs = append(endIDs, e.ToolCallID)
		}
		return nil
	}
	ctx := agentcore.WithProgressEmitter(context.Background(), emit)
	if _, err := tool.Execute(ctx, rawID, json.RawMessage(`{"description":"id test","prompt":"go","mode":"sync"}`), nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(progressIDs) == 0 || len(endIDs) != 1 || len(liveIDs) == 0 {
		t.Fatalf("identity events = progress %v end %v live %v", progressIDs, endIDs, liveIDs)
	}
	for _, id := range append(append(append([]string(nil), progressIDs...), endIDs...), liveIDs...) {
		if id != canonical {
			t.Fatalf("event/live identity = %q, want canonical %q", id, canonical)
		}
	}
	snap, err := jobs.Transcript(context.Background(), rawID, agentcore.SubAgentTranscriptQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if snap.ID != canonical {
		t.Fatalf("snapshot ID = %q, want %q", snap.ID, canonical)
	}
}
