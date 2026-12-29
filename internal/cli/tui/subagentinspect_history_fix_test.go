package tui

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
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

type tuiHistoryFixBigTool struct{}

func (tuiHistoryFixBigTool) Name() string            { return "bigecho" }
func (tuiHistoryFixBigTool) Description() string     { return "large result" }
func (tuiHistoryFixBigTool) Schema() json.RawMessage { return nil }
func (tuiHistoryFixBigTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}
func (tuiHistoryFixBigTool) Execute(_ context.Context, _ string, _ json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	return agentcore.AgentToolResult{
		Content: agentcore.ContentList{agentcore.NewTextContent(string([]byte{0xC4, 0xE3}) + strings.Repeat("界", 20000))},
		Details: map[string]any{"diff": strings.Repeat("diff\n", 110000)},
	}, nil
}

func TestInspectorRealRuntimePagingNormalizesInvalidUTF8AndMultiField(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	rawArgs, err := json.Marshal(map[string]string{
		"description": "big multi-field transcript",
		"payload":     strings.Repeat("a", 500000),
	})
	if err != nil {
		t.Fatal(err)
	}
	reg := agenttool.NewToolRegistry()
	if err := reg.Register(tuiHistoryFixBigTool{}); err != nil {
		t.Fatal(err)
	}
	jobs := runtime.NewSubAgentJobs()
	t.Cleanup(jobs.ShutdownTranscript)
	tool := runtime.NewSubAgentTool(runtime.SubAgentSpec{
		Name: "task", Description: "real pager", Jobs: jobs,
		NewRunConfig: func() runtime.RunConfig {
			var calls int
			return runtime.RunConfig{
				LoopConfig: runtime.LoopConfig{
					Model: "tui-history-fix-test",
					Stream: provider.StreamFn(func(ctx context.Context, _ string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
						stream := provider.NewAssistantMessageEventStream(3)
						go func() {
							if calls == 0 {
								calls++
								call := agentcore.NewToolCallContent("call-child", "bigecho", json.RawMessage(rawArgs))
								partial := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}
								withCall := partial
								withCall.Content = agentcore.ContentList{call}
								final := withCall
								final.StopReason = agentcore.StopReasonToolUse
								_ = stream.Emit(ctx, provider.StreamStartEvent{Partial: partial})
								_ = stream.Emit(ctx, provider.StreamToolCallEvent{Partial: withCall})
								_ = stream.Emit(ctx, provider.StreamDoneEvent{Message: final})
								stream.Close()
								return
							}
							final := agentcore.AssistantMessage{
								RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn,
								Content: agentcore.ContentList{agentcore.NewTextContent("done")},
							}
							_ = stream.Emit(ctx, provider.StreamStartEvent{Partial: agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}})
							_ = stream.Emit(ctx, provider.StreamTextEvent{Partial: final})
							_ = stream.Emit(ctx, provider.StreamDoneEvent{Message: final})
							stream.Close()
						}()
						return stream, nil
					}),
				},
				Batch: agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: reg}},
			}
		},
	})
	if _, err := tool.Execute(context.Background(), "call-1", json.RawMessage(`{"mode":"sync","prompt":"go"}`), nil); err != nil {
		t.Fatalf("real sub-agent tool: %v", err)
	}
	script := func(ctx context.Context, _ int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		return jobs.Transcript(ctx, c.targetID, c.q)
	}
	m, _, _ := inspectorModel(t, script, "call-1")
	// The real child block is larger than one page but well within this test's
	// temporary store budgets.
	m.inspector.memoryBudget = 8 << 20
	m.inspector.spoolQuota = 32 << 20
	cmd := m.openSubagentPreview("call-1")
	pages := 0
	for {
		if cmd == nil {
			t.Fatal("real runtime paging stopped without a response")
		}
		msg := transcriptMsgFromCmd(t, cmd)
		m, cmd = transcriptStep(t, m, msg)
		pages++
		if m.inspector.terminalErr != "" {
			t.Fatalf("page %d terminal error: %q", pages, m.inspector.terminalErr)
		}
		if cmd == nil {
			break
		}
		if pages > 30 {
			t.Fatalf("real runtime paging did not finish after %d pages", pages)
		}
	}
	if pages < 2 {
		t.Fatalf("real runtime paging used %d page, want >= 2", pages)
	}
	v := m.targetView()
	if v == nil || !v.ready || v.pending != nil {
		t.Fatalf("committed view after real paging = %+v", v)
	}
	var big *agentcore.SubAgentTranscriptBlock
	for _, seq := range v.order {
		b, ok := v.store.Get(seq)
		if ok && b.Args != "" {
			cp := b
			big = &cp
			break
		}
	}
	if big == nil {
		t.Fatal("real pager did not commit the multi-field block")
	}
	wantResult := agentcore.NormalizeUTF8(string([]byte{0xC4, 0xE3}) + strings.Repeat("界", 20000))
	wantDiff := strings.Repeat("diff\n", 110000)
	if big.Args != string(rawArgs) || big.Result != wantResult || big.Diff != wantDiff {
		t.Fatalf("real pager content mismatch: args=%d/%d result=%d/%d diff=%d/%d",
			len(big.Args), len(rawArgs), len(big.Result), len(wantResult), len(big.Diff), len(wantDiff))
	}
	if !utf8.ValidString(big.Args) || !utf8.ValidString(big.Result) || !utf8.ValidString(big.Diff) {
		t.Fatal("real pager view retained invalid UTF-8")
	}
	known := v.knownVersions()
	var found bool
	for _, k := range known {
		if k.Seq != big.Seq {
			continue
		}
		found = true
		if k.ArgsLen != len(string(rawArgs)) || k.ResultLen != len(wantResult) || k.DiffLen != len(wantDiff) {
			t.Fatalf("known lengths = %+v", k)
		}
	}
	if !found {
		t.Fatalf("Known missing multi-field block %d: %+v", big.Seq, known)
	}
}
