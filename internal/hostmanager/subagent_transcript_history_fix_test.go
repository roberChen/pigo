package hostmanager

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
)

// This file implements hostmanager regressions for real runtime paging of
// oversized multi-field subagent transcript blocks.

type historyFixBigTool struct{}

func (historyFixBigTool) Name() string        { return "bigecho" }
func (historyFixBigTool) Description() string { return "return a large result" }
func (historyFixBigTool) Schema() json.RawMessage {
	return nil
}
func (historyFixBigTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}
func (historyFixBigTool) Execute(_ context.Context, _ string, _ json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	return agentcore.AgentToolResult{
		Content: agentcore.ContentList{agentcore.NewTextContent(strings.Repeat("界", 12000))},
		Details: map[string]any{"diff": strings.Repeat("diff\n", 9000)},
	}, nil
}

func historyFixArgs() string {
	return string(mustJSON(map[string]string{
		"description": "big multi-field transcript",
		"payload":     strings.Repeat("a", 30000),
	}))
}

func startManagerHistoryFixJob(t *testing.T, jobs *runtime.SubAgentJobs) string {
	t.Helper()
	args := historyFixArgs()
	reg := agenttool.NewToolRegistry()
	if err := reg.Register(historyFixBigTool{}); err != nil {
		t.Fatal(err)
	}
	tool := runtime.NewSubAgentTool(runtime.SubAgentSpec{
		Name: "task", Description: "large multi-field transcript", Jobs: jobs,
		NewRunConfig: func() runtime.RunConfig {
			var calls int
			return runtime.RunConfig{
				LoopConfig: runtime.LoopConfig{
					Model: "manager-history-fix-test",
					Stream: provider.StreamFn(func(ctx context.Context, _ string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
						stream := provider.NewAssistantMessageEventStream(3)
						go func() {
							if calls == 0 {
								calls++
								call := agentcore.NewToolCallContent("big-tool-call", "bigecho", json.RawMessage(args))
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
	result, err := tool.Execute(context.Background(), "manager-history-fix", json.RawMessage(`{"mode":"sync","prompt":"generate"}`), nil)
	if err != nil {
		t.Fatalf("real sub-agent tool: %v", err)
	}
	if !strings.Contains(agentcore.ContentToText(result.Content), "done") {
		t.Fatalf("real sub-agent result = %+v", result)
	}
	return "manager-history-fix"
}

type historyFixFields struct {
	text, args, result, diff string
}

func mergeHistoryFixBlock(dst map[int]*historyFixFields, b hostapi.WireSubAgentTranscriptBlock) error {
	f := dst[b.Seq]
	if f == nil {
		f = &historyFixFields{}
		dst[b.Seq] = f
	}
	merge := func(existing *string, value string, start int, present bool) error {
		if !present {
			return nil
		}
		if start == 0 {
			*existing = value
			return nil
		}
		if start != len(*existing) {
			t := len(*existing)
			return &historyFixStartError{seq: b.Seq, start: start, want: t}
		}
		*existing += value
		return nil
	}
	if err := merge(&f.text, b.Text, b.TextStart, b.TextPresent); err != nil {
		return err
	}
	if err := merge(&f.args, b.Args, b.ArgsStart, b.ArgsPresent); err != nil {
		return err
	}
	if err := merge(&f.result, b.Result, b.ResultStart, b.ResultPresent); err != nil {
		return err
	}
	return merge(&f.diff, b.Diff, b.DiffStart, b.DiffPresent)
}

type historyFixStartError struct {
	seq, start, want int
}

func (e *historyFixStartError) Error() string {
	return "bad fragment start"
}

func TestManagerSubAgentTranscriptRealRuntimeMultiFieldPaging(t *testing.T) {
	const frameLimit = 70000
	for _, tc := range []struct {
		name      string
		pageBytes int
	}{
		{"minimum-page", 1},
		{"manager-cap", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PIGO_HOME", t.TempDir())
			f, th := transcriptFixture(t, func(cfg *Config) {
				cfg.Limits.MaxFrameBytes = frameLimit
				cfg.Limits.MaxHistoryPageBytes = 1 << 20
			})
			lease := f.localLease()
			sid := f.create(lease).Session.ID
			jobs := runtime.NewSubAgentJobs()
			t.Cleanup(jobs.ShutdownTranscript)
			th.current().set(func(ctx context.Context, _, id string, q agentcore.SubAgentTranscriptQuery) (agentcore.SubAgentTranscriptSnapshot, error) {
				return jobs.Transcript(ctx, id, q)
			})
			jobID := startManagerHistoryFixJob(t, jobs)
			p := transcriptParams(sid)
			p.ID, p.PageBytes = jobID, tc.pageBytes
			p.WatchID, p.Pin, p.PinSeq = "watch-multifield", true, 1
			blocks := make(map[int]*historyFixFields)
			pages := 0
			for {
				page, err := transcriptCall(t, f, lease, p)
				if err != nil {
					t.Fatalf("page %d: %v", pages, err)
				}
				pages++
				raw, _ := json.Marshal(page)
				for _, idLen := range []int{24, 64} {
					id, _ := json.Marshal(strings.Repeat("i", idLen))
					frame, _ := json.Marshal(hostapi.SuccessResponse(id, raw))
					if len(frame)+1 > frameLimit {
						t.Fatalf("page %d id %d frame = %d, limit %d", pages, idLen, len(frame)+1, frameLimit)
					}
				}
				for _, b := range page.Blocks {
					if err := mergeHistoryFixBlock(blocks, b); err != nil {
						t.Fatalf("page %d merge: %v", pages, err)
					}
				}
				if !page.HasMore {
					if page.NextCursor != "" {
						t.Fatalf("last page cursor = %q", page.NextCursor)
					}
					break
				}
				if page.NextCursor == "" {
					t.Fatalf("page %d HasMore without cursor", pages)
				}
				p.Cursor = page.NextCursor
				p.PageBytes = 1 << 30 // cursor keeps the original snapshot budget
				if pages > 100 {
					t.Fatal("multi-field transcript did not finish within 100 pages")
				}
			}
			if pages < 2 {
				t.Fatalf("multi-field transcript used %d page, want at least 2", pages)
			}
			found := false
			for _, b := range blocks {
				if b.args != "" || b.result != "" || b.diff != "" {
					found = true
					if b.args != historyFixArgs() {
						t.Fatalf("args reconstruction differs: got %d bytes, want %d", len(b.args), len(historyFixArgs()))
					}
					if b.result != strings.Repeat("界", 12000) || b.diff != strings.Repeat("diff\n", 9000) {
						t.Fatalf("result/diff reconstruction = %d/%d bytes", len(b.result), len(b.diff))
					}
				}
			}
			if !found {
				t.Fatal("multi-field block was not present in any page")
			}
		})
	}
}

func startManagerHistoryFixTextJob(t *testing.T, jobs *runtime.SubAgentJobs, id string) string {
	t.Helper()
	tool := runtime.NewSubAgentTool(runtime.SubAgentSpec{
		Name: "task", Description: "canonical target id", Jobs: jobs,
		NewRunConfig: func() runtime.RunConfig {
			return runtime.RunConfig{LoopConfig: runtime.LoopConfig{
				Model: "manager-history-fix-id-test",
				Stream: provider.StreamFn(func(ctx context.Context, _ string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
					final := agentcore.AssistantMessage{
						RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn,
						Content: agentcore.ContentList{agentcore.NewTextContent("done")},
					}
					stream := provider.NewAssistantMessageEventStream(3)
					go func() {
						_ = stream.Emit(ctx, provider.StreamStartEvent{Partial: agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}})
						_ = stream.Emit(ctx, provider.StreamTextEvent{Partial: final})
						_ = stream.Emit(ctx, provider.StreamDoneEvent{Message: final})
						stream.Close()
					}()
					return stream, nil
				}),
			}, Batch: agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: agenttool.NewToolRegistry()}}}
		},
	})
	if _, err := tool.Execute(context.Background(), id, json.RawMessage(`{"mode":"sync","prompt":"generate"}`), nil); err != nil {
		t.Fatalf("real sub-agent tool: %v", err)
	}
	return id
}

func TestManagerSubAgentTranscriptCanonicalIDExpansionBoundary(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"raw-255-one-invalid", strings.Repeat("m", 254) + string([]byte{0xff})},
		{"raw-256-one-invalid", strings.Repeat("m", 255) + string([]byte{0xff})},
		{"raw-256-two-invalid", strings.Repeat("m", 254) + string([]byte{0xff, 0xfe})},
		{"raw-256-valid", strings.Repeat("m", 256)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PIGO_HOME", t.TempDir())
			f, th := transcriptFixture(t)
			lease := f.localLease()
			sid := f.create(lease).Session.ID
			jobs := runtime.NewSubAgentJobs()
			t.Cleanup(jobs.ShutdownTranscript)
			th.current().set(func(ctx context.Context, _, id string, q agentcore.SubAgentTranscriptQuery) (agentcore.SubAgentTranscriptSnapshot, error) {
				return jobs.Transcript(ctx, id, q)
			})
			canonical := agentcore.CanonicalSubAgentID(tc.raw)
			startManagerHistoryFixTextJob(t, jobs, tc.raw)
			p := transcriptParams(sid)
			// remote raw query goes through JSON; the client-side raw bytes become
			// the same canonical U+FFFD form before the manager validates them.
			p.ID = tc.raw
			page, err := transcriptCall(t, f, lease, p)
			if err != nil {
				t.Fatalf("transcript with raw target ID: %v", err)
			}
			if page.ID != canonical || !utf8.ValidString(page.ID) {
				t.Fatalf("snapshot ID = %q, want canonical %q", page.ID, canonical)
			}
			p.ID = canonical
			if page, err = transcriptCall(t, f, lease, p); err != nil {
				t.Fatalf("transcript with canonical target ID: %v", err)
			}
			if page.ID != canonical {
				t.Fatalf("canonical snapshot ID = %q, want %q", page.ID, canonical)
			}
		})
	}
}

func TestSubAgentRejectsUnreachableLongTargetID(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	jobs := runtime.NewSubAgentJobs()
	t.Cleanup(jobs.ShutdownTranscript)
	tool := runtime.NewSubAgentTool(runtime.SubAgentSpec{
		Name: "task", Description: "id reject", Jobs: jobs,
		NewRunConfig: func() runtime.RunConfig {
			return runtime.RunConfig{LoopConfig: runtime.LoopConfig{Model: "unused"}, Batch: agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: agenttool.NewToolRegistry()}}}
		},
	})
	// Plain >256 and expanded-canonical >256 IDs must fail before registration,
	// so no child exists under an ID hostmanager will reject.
	for _, raw := range []string{strings.Repeat("m", 257), strings.Repeat("m", 255) + string([]byte{0xff, 0xfe})} {
		if _, err := tool.Execute(context.Background(), raw, json.RawMessage(`{"mode":"sync","prompt":"go"}`), nil); err == nil {
			t.Fatalf("Execute accepted unreachable target ID len=%d", len(raw))
		}
		snap, err := jobs.Transcript(context.Background(), raw, agentcore.SubAgentTranscriptQuery{})
		if err == nil {
			t.Fatalf("unreachable target ID was registered: %+v", snap)
		}
	}
}
