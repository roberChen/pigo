// This file tests live compaction progress (SummaryProgress / ProgressFunc):
// GenerateSummaryOutputWithProgress and CompactWithProgress must derive
// cumulative snapshots only from the provider's partial events, hand out
// deep-copied content, skip unchanged snapshots and stay silent for a provider
// that only emits a terminal done event.
package compaction

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/provider"
)

// progressEvents is one scripted provider exchange: the partial message each
// event carries, in emission order.
type progressEvents []provider.StreamEvent

// progressStreamFn returns a StreamFn that emits events then a terminal done
// event with final, populating the stream result so s.Result succeeds.
func progressStreamFn(events progressEvents, final agentcore.AssistantMessage) provider.StreamFn {
	return func(ctx context.Context, model string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		s := provider.NewAssistantMessageEventStream(len(events) + 2)
		go func() {
			for _, ev := range events {
				_ = s.Emit(ctx, ev)
			}
			_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
			s.SetResult(final)
			s.Close()
		}()
		return s, nil
	}
}

// partial builds an assistant partial carrying content.
func partial(content ...agentcore.Content) agentcore.AssistantMessage {
	return agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList(content)}
}

// TestGenerateSummaryOutputWithProgressStreamsThinkingAndText pins the snapshot
// contract: partial thinking/text events produce cumulative snapshots whose
// Content preserves the provider block order, an identical snapshot is skipped,
// and the final snapshot is a deep copy that outlives the provider's partial.
func TestGenerateSummaryOutputWithProgressStreamsThinkingAndText(t *testing.T) {
	plan := agentcore.NewThinkingContent("plan")
	draft := agentcore.NewTextContent("draft")
	// The partials are shared slices the test mutates after the call returns, to
	// prove the emitted snapshot does not alias them.
	thinkOnly := agentcore.ContentList{plan}
	both := agentcore.ContentList{plan, draft}
	events := progressEvents{
		provider.StreamStartEvent{Partial: partial()},
		provider.StreamThinkingEvent{Partial: partial(thinkOnly...)},
		provider.StreamThinkingEvent{Partial: partial(thinkOnly...)}, // unchanged: skipped
		provider.StreamTextEvent{Partial: partial(both...)},
		provider.StreamTextEvent{Partial: partial(both...)}, // unchanged: skipped
	}
	final := agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonEndTurn,
		Content:    agentcore.ContentList{agentcore.NewTextContent("## Goal\ndraft")},
	}
	var got []SummaryProgress
	out, err := GenerateSummaryOutputWithProgress(
		context.Background(), progressStreamFn(events, final),
		provider.Model{ID: "m"}, []agentcore.Message{userMsg("work")},
		16384, 0, "", nil, provider.StreamConfig{},
		func(p SummaryProgress) { got = append(got, p) },
	)
	if err != nil {
		t.Fatalf("GenerateSummaryOutputWithProgress: %v", err)
	}
	if !strings.Contains(out.Summary, "## Goal") {
		t.Fatalf("summary = %q, want the done message's text", out.Summary)
	}
	if len(got) != 2 {
		t.Fatalf("snapshots = %d, want 2 (thinking-only then thinking+text): %+v", len(got), got)
	}
	first, second := got[0], got[1]
	if first.Thinking != "plan" || first.Text != "" {
		t.Fatalf("snapshot 0 = (thinking %q, text %q), want (plan, \"\")", first.Thinking, first.Text)
	}
	if second.Thinking != "plan" || second.Text != "draft" {
		t.Fatalf("snapshot 1 = (thinking %q, text %q), want (plan, draft)", second.Thinking, second.Text)
	}
	if len(first.Content) != 1 || len(second.Content) != 2 {
		t.Fatalf("content lengths = %d/%d, want 1/2", len(first.Content), len(second.Content))
	}
	if _, ok := second.Content[0].(agentcore.ThinkingContent); !ok {
		t.Fatalf("content[0] = %T, want ThinkingContent (provider block order preserved)", second.Content[0])
	}
	if tc, ok := second.Content[1].(agentcore.TextContent); !ok || tc.Text != "draft" {
		t.Fatalf("content[1] = %#v, want TextContent{draft}", second.Content[1])
	}
	// Mutating the provider's partial slice must not reach the emitted snapshot.
	both[0] = agentcore.NewThinkingContent("mutated")
	if tc, ok := second.Content[0].(agentcore.ThinkingContent); !ok || tc.Thinking != "plan" {
		t.Fatalf("emitted Content aliases the provider partial: %#v", second.Content[0])
	}
}

// TestGenerateSummaryDeepCopiesToolArguments proves the one content block that
// owns bytes is copied before it is handed to a progress callback.
func TestGenerateSummaryDeepCopiesToolArguments(t *testing.T) {
	args := json.RawMessage(`{"path":"a.go"}`)
	tc := agentcore.NewToolCallContent("c1", "read", args)
	events := progressEvents{
		provider.StreamToolCallEvent{Partial: partial(tc)},
	}
	final := agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonEndTurn,
		Content:    agentcore.ContentList{agentcore.NewTextContent("## Goal\nx")},
	}
	var got []SummaryProgress
	if _, err := GenerateSummaryOutputWithProgress(
		context.Background(), progressStreamFn(events, final),
		provider.Model{ID: "m"}, []agentcore.Message{userMsg("work")},
		16384, 0, "", nil, provider.StreamConfig{},
		func(p SummaryProgress) { got = append(got, p) },
	); err != nil {
		t.Fatalf("GenerateSummaryOutputWithProgress: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("snapshots = %d, want 1 for the tool-call partial", len(got))
	}
	tool, ok := got[0].Content[0].(agentcore.ToolCallContent)
	if !ok || tool.Name != "read" {
		t.Fatalf("content[0] = %#v, want ToolCallContent{read}", got[0].Content[0])
	}
	args[0] = 'X'
	if string(tool.Arguments) != `{"path":"a.go"}` {
		t.Fatalf("Arguments aliases the provider's slice: %s", tool.Arguments)
	}
}

// TestGenerateSummaryDoneOnlyEmitsNoProgress pins the compatibility rule: a
// provider that only emits a terminal done event (the existing fakes) produces
// no progress callbacks at all.
func TestGenerateSummaryDoneOnlyEmitsNoProgress(t *testing.T) {
	stream := fakeStreamFn(assistantText("## Goal\ndone only"), nil)
	calls := 0
	out, err := GenerateSummaryOutputWithProgress(
		context.Background(), stream, provider.Model{ID: "m"},
		[]agentcore.Message{userMsg("x")}, 16384, 0, "", nil, provider.StreamConfig{},
		func(SummaryProgress) { calls++ },
	)
	if err != nil {
		t.Fatalf("GenerateSummaryOutputWithProgress: %v", err)
	}
	if calls != 0 {
		t.Fatalf("progress calls = %d, want 0 for a done-only stream", calls)
	}
	if !strings.Contains(out.Summary, "done only") {
		t.Fatalf("summary = %q", out.Summary)
	}
}

// TestCompactWithProgressForwardsSnapshots proves the Compact-level wrapper
// threads its callback through to the summarizer.
func TestCompactWithProgressForwardsSnapshots(t *testing.T) {
	think := agentcore.NewThinkingContent("weighing")
	text := agentcore.NewTextContent("## Goal\nfolded")
	events := progressEvents{
		provider.StreamThinkingEvent{Partial: partial(think)},
		provider.StreamTextEvent{Partial: partial(think, text)},
	}
	final := agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonEndTurn,
		Content:    agentcore.ContentList{agentcore.NewTextContent("## Goal\nfolded")},
	}
	msgs := []agentcore.Message{
		userMsg("turn one"),
		assistantMsg("old answer", nil, ""),
		bigUser(100),
		assistantMsg("recent", nil, ""),
	}
	settings := CompactionSettings{Enabled: true, ReserveTokens: 16384, KeepRecentTokens: 50}
	var got []SummaryProgress
	res, err := CompactWithProgress(
		context.Background(), progressStreamFn(events, final),
		provider.Model{ID: "m"}, msgs, settings, -1, nil, "", nil, provider.StreamConfig{},
		func(p SummaryProgress) { got = append(got, p) },
	)
	if err != nil {
		t.Fatalf("CompactWithProgress: %v", err)
	}
	if res == nil || !strings.Contains(res.Summary, "## Goal") {
		t.Fatalf("result = %+v", res)
	}
	if len(got) < 2 {
		t.Fatalf("snapshots = %d, want at least 2 (thinking then text)", len(got))
	}
	last := got[len(got)-1]
	if last.Thinking != "weighing" || !strings.Contains(last.Text, "## Goal") {
		t.Fatalf("last snapshot = (thinking %q, text %q)", last.Thinking, last.Text)
	}
}
