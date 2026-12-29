package tui

import (
	"context"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

// This file implements inspector regressions for paged multi-field fragments
// whose cursor must preserve sibling field offsets.

func TestInspectorMultiFieldFragmentsCommitCompleteView(t *testing.T) {
	argsHead := strings.Repeat("a", 200)
	result := strings.Repeat("界", 100)
	const tail = "tail"
	const diff = "patch"
	script := func(_ context.Context, _ int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		switch c.q.Cursor {
		case "":
			b := agentcore.SubAgentTranscriptBlock{
				Seq: 1, Rev: 5, Kind: agentcore.SubAgentBlockToolCall,
				Args: argsHead, ArgsStart: 0, ArgsPresent: true, ArgsMore: true,
				More: true,
			}
			s := fullSnap("call-1", 5, 2, b)
			s.HasMore, s.NextCursor = true, "cur-1"
			return s, nil
		case "cur-1":
			b := agentcore.SubAgentTranscriptBlock{
				Seq: 1, Rev: 5, Kind: agentcore.SubAgentBlockToolCall,
				Result: result, ResultStart: 0, ResultPresent: true, ResultMore: true,
				More: true,
			}
			s := deltaSnap("call-1", 5, 2, b)
			s.HasMore, s.NextCursor = true, "cur-2"
			return s, nil
		case "cur-2":
			b := agentcore.SubAgentTranscriptBlock{
				Seq: 1, Rev: 5, Kind: agentcore.SubAgentBlockToolCall,
				Args: tail, ArgsStart: len(argsHead), ArgsPresent: true,
				Diff: diff, DiffStart: 0, DiffPresent: true,
				Done: true,
			}
			s := deltaSnap("call-1", 5, 2, b)
			s.HasMore, s.NextCursor = false, ""
			return s, nil
		default:
			t.Fatalf("unexpected cursor %q", c.q.Cursor)
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
	}
	m, _, _ := inspectorModel(t, script, "call-1")
	cmd := m.openSubagentPreview("call-1")
	for page := 0; page < 3; page++ {
		if cmd == nil {
			t.Fatalf("page %d: missing follow-up command", page)
		}
		msg := transcriptMsgFromCmd(t, cmd)
		m, cmd = transcriptStep(t, m, msg)
	}
	if cmd != nil {
		t.Fatalf("last page scheduled follow-up %T", cmd)
	}
	v := m.targetView()
	if v == nil || !v.ready || v.pending != nil {
		t.Fatalf("view after paging = %+v", v)
	}
	blk, ok := v.store.Get(1)
	if !ok {
		t.Fatal("committed view has no block 1")
	}
	if blk.Args != argsHead+tail || blk.Result != result || blk.Diff != diff {
		t.Fatalf("merged fields = args %d/%q result %d diff %q", len(blk.Args), blk.Args[len(blk.Args)-4:], len(blk.Result), blk.Diff)
	}
	if blk.More || blk.ArgsMore || blk.ResultMore || blk.DiffMore {
		t.Fatalf("committed block retained More flags: %+v", blk)
	}
	known := v.knownVersions()
	if len(known) != 1 {
		t.Fatalf("known versions = %+v, want one block", known)
	}
	if known[0].ArgsLen != len(argsHead)+len(tail) || known[0].ResultLen != len(result) || known[0].DiffLen != len(diff) {
		t.Fatalf("known lengths = %+v", known[0])
	}
}
