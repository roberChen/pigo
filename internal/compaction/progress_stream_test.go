// This file is the independent end-to-end test for the compaction streaming
// feature at the compaction layer: GenerateSummaryOutputWithProgress and
// CompactWithProgress must publish cumulative thinking/text/ordered Content
// snapshots derived only from partial provider events, skip unchanged
// snapshots, hand out deep copies, stay silent for a done-only provider, still
// return the terminal error when the stream fails, and leave the legacy
// Compact / GenerateSummary / GenerateSummaryOutput behavior untouched.
package compaction

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/provider"
)

// progressMsg builds an assistant partial message carrying content.
func progressMsg(content ...agentcore.Content) agentcore.AssistantMessage {
	return agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList(content)}
}

// progressStream replays a scripted provider exchange: the partial events in
// order, then a terminal done event with final. A non-nil err closes the stream
// through SetError instead of emitting done, which is the transport-failure
// shape a provider adapter produces.
func progressStream(events []provider.AssistantMessageEvent, final agentcore.AssistantMessage, err error) provider.StreamFn {
	return func(ctx context.Context, _ string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		s := provider.NewAssistantMessageEventStream(len(events) + 2)
		go func() {
			for _, ev := range events {
				_ = s.Emit(ctx, ev)
			}
			if err != nil {
				s.SetError(err)
				s.Close()
				return
			}
			_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
			s.SetResult(final)
			s.Close()
		}()
		return s, nil
	}
}

// progressSummaryFinal is the terminal assistant message a healthy summarizer
// returns.
func progressSummaryFinal(text string) agentcore.AssistantMessage {
	return agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonEndTurn,
		Content:    agentcore.ContentList{agentcore.NewTextContent(text)},
	}
}

// collectProgress runs GenerateSummaryOutputWithProgress with the given
// scripted stream and returns the emitted snapshots plus the call's error.
func collectProgress(t *testing.T, stream provider.StreamFn) ([]SummaryProgress, *SummaryOutput, error) {
	t.Helper()
	var got []SummaryProgress
	out, err := GenerateSummaryOutputWithProgress(
		context.Background(), stream, provider.Model{ID: "m"},
		[]agentcore.Message{userMsg("work")}, 16384, 0, "", nil, provider.StreamConfig{},
		func(p SummaryProgress) { got = append(got, p) },
	)
	return got, out, err
}

// TestProgressCumulativeThinkingAndTextAcrossDeltas pins the cumulative
// contract: each partial event reports the whole reasoning/answer produced so
// far, a re-sent identical partial is not re-emitted, and the snapshot's
// Content grows with the provider's blocks while keeping their order.
func TestProgressCumulativeThinkingAndTextAcrossDeltas(t *testing.T) {
	events := []provider.AssistantMessageEvent{
		provider.StreamStartEvent{Partial: progressMsg()}, // empty start: ignored
		provider.StreamThinkingEvent{Partial: progressMsg(agentcore.NewThinkingContent("pl"))},
		provider.StreamThinkingEvent{Partial: progressMsg(agentcore.NewThinkingContent("plan"))},
		provider.StreamTextEvent{Partial: progressMsg(agentcore.NewThinkingContent("plan"), agentcore.NewTextContent("dr"))},
		provider.StreamTextEvent{Partial: progressMsg(agentcore.NewThinkingContent("plan"), agentcore.NewTextContent("draft"))},
		provider.StreamTextEvent{Partial: progressMsg(agentcore.NewThinkingContent("plan"), agentcore.NewTextContent("draft"))}, // unchanged
	}
	got, out, err := collectProgress(t, progressStream(events, progressSummaryFinal("## Goal\ndraft"), nil))
	if err != nil {
		t.Fatalf("GenerateSummaryOutputWithProgress: %v", err)
	}
	if out == nil || !strings.Contains(out.Summary, "## Goal") {
		t.Fatalf("summary output = %+v, want the done message's summary", out)
	}
	want := []struct {
		thinking, text string
		blocks         int
	}{
		{"pl", "", 1},
		{"plan", "", 1},
		{"plan", "dr", 2},
		{"plan", "draft", 2},
	}
	if len(got) != len(want) {
		t.Fatalf("snapshots = %d, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i].Thinking != w.thinking || got[i].Text != w.text {
			t.Errorf("snapshot[%d] = (thinking %q, text %q), want (%q, %q)",
				i, got[i].Thinking, got[i].Text, w.thinking, w.text)
		}
		if len(got[i].Content) != w.blocks {
			t.Errorf("snapshot[%d].Content = %d blocks, want %d: %#v", i, len(got[i].Content), w.blocks, got[i].Content)
		}
	}
	// The last snapshot is thinking-then-text, in the provider's order.
	last := got[len(got)-1]
	if _, ok := last.Content[0].(agentcore.ThinkingContent); !ok {
		t.Errorf("last snapshot content[0] = %T, want ThinkingContent", last.Content[0])
	}
	if tc, ok := last.Content[1].(agentcore.TextContent); !ok || tc.Text != "draft" {
		t.Errorf("last snapshot content[1] = %#v, want TextContent{draft}", last.Content[1])
	}
}

// TestProgressConcatenatesMultipleBlocksInOrder proves Thinking and Text are
// the concatenation of every thinking/text block of the partial, in order, and
// that Content keeps every block (types and sequence) the provider sent.
func TestProgressConcatenatesMultipleBlocksInOrder(t *testing.T) {
	content := agentcore.ContentList{
		agentcore.NewThinkingContent("first "),
		agentcore.NewTextContent("alpha "),
		agentcore.NewThinkingContent("second"),
		agentcore.NewTextContent("beta"),
	}
	events := []provider.AssistantMessageEvent{
		provider.StreamTextEvent{Partial: progressMsg(content...)},
	}
	got, _, err := collectProgress(t, progressStream(events, progressSummaryFinal("## Goal\nx"), nil))
	if err != nil {
		t.Fatalf("GenerateSummaryOutputWithProgress: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("snapshots = %d, want 1: %+v", len(got), got)
	}
	if got[0].Thinking != "first second" {
		t.Errorf("Thinking = %q, want %q", got[0].Thinking, "first second")
	}
	if got[0].Text != "alpha beta" {
		t.Errorf("Text = %q, want %q", got[0].Text, "alpha beta")
	}
	if len(got[0].Content) != 4 {
		t.Fatalf("Content = %d blocks, want 4", len(got[0].Content))
	}
	kinds := make([]string, 4)
	for i, c := range got[0].Content {
		switch c.(type) {
		case agentcore.ThinkingContent:
			kinds[i] = "thinking"
		case agentcore.TextContent:
			kinds[i] = "text"
		default:
			kinds[i] = "other"
		}
	}
	if strings.Join(kinds, ",") != "thinking,text,thinking,text" {
		t.Errorf("Content block order = %v, want thinking,text,thinking,text", kinds)
	}
}

// TestProgressSnapshotsAreDeepCopies pins both halves of the ownership rule:
// a provider that reuses its partial buffers for the next event cannot rewrite
// an already-emitted snapshot, and a consumer that mutates the snapshot it was
// handed cannot corrupt the copy the producer keeps for change detection or the
// snapshots of later events.
func TestProgressSnapshotsAreDeepCopies(t *testing.T) {
	t.Run("provider buffer reuse", func(t *testing.T) {
		argsA := json.RawMessage(`{"path":"a.go"}`)
		argsB := json.RawMessage(`{"path":"b.go"}`)
		var handed []agentcore.ContentList
		providerStream := func(ctx context.Context, _ string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
			s := provider.NewAssistantMessageEventStream(4)
			go func() {
				first := agentcore.ContentList{
					agentcore.NewThinkingContent("plan"),
					agentcore.NewToolCallContent("c1", "read", argsA),
				}
				handed = append(handed, first)
				_ = s.Emit(ctx, provider.StreamThinkingEvent{Partial: progressMsg(first...)})
				second := agentcore.ContentList{
					agentcore.NewThinkingContent("plan and more"),
					agentcore.NewToolCallContent("c1", "read", argsB),
				}
				handed = append(handed, second)
				_ = s.Emit(ctx, provider.StreamTextEvent{Partial: progressMsg(second...)})
				final := progressSummaryFinal("## Goal\nlonger")
				_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
				s.SetResult(final)
				s.Close()
			}()
			return s, nil
		}
		var got []SummaryProgress
		if _, err := GenerateSummaryOutputWithProgress(
			context.Background(), providerStream, provider.Model{ID: "m"},
			[]agentcore.Message{userMsg("work")}, 16384, 0, "", nil, provider.StreamConfig{},
			func(p SummaryProgress) { got = append(got, p) },
		); err != nil {
			t.Fatalf("GenerateSummaryOutputWithProgress: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("snapshots = %d, want 2: %+v", len(got), got)
		}
		// The stream is over: now rewrite every slice the provider handed out and
		// the tool-call argument bytes it passed in. None of it may reach an
		// emitted snapshot.
		handed[0][0] = agentcore.NewThinkingContent("OVERWRITTEN")
		handed[1][0] = agentcore.NewThinkingContent("OVERWRITTEN TOO")
		argsA[0] = 'X'
		argsB[0] = 'X'

		if tc, ok := got[0].Content[0].(agentcore.ThinkingContent); !ok || tc.Thinking != "plan" {
			t.Errorf("snapshot[0] thinking = %#v, want plan (provider slice mutation leaked in)", got[0].Content[0])
		}
		if tool, ok := got[0].Content[1].(agentcore.ToolCallContent); !ok || string(tool.Arguments) != `{"path":"a.go"}` {
			t.Errorf("snapshot[0] tool block = %#v, want the original argument bytes", got[0].Content[1])
		}
		if tc, ok := got[1].Content[0].(agentcore.ThinkingContent); !ok || tc.Thinking != "plan and more" {
			t.Errorf("snapshot[1] thinking = %#v, want plan and more", got[1].Content[0])
		}
		if tool, ok := got[1].Content[1].(agentcore.ToolCallContent); !ok || string(tool.Arguments) != `{"path":"b.go"}` {
			t.Errorf("snapshot[1] tool block = %#v, want the original argument bytes", got[1].Content[1])
		}
	})

	t.Run("consumer mutation cannot corrupt change detection or later snapshots", func(t *testing.T) {
		plan := agentcore.NewThinkingContent("plan")
		events := []provider.AssistantMessageEvent{
			provider.StreamThinkingEvent{Partial: progressMsg(plan)},
			provider.StreamThinkingEvent{Partial: progressMsg(plan)}, // unchanged: must be skipped even after the consumer edited its copy
			provider.StreamTextEvent{Partial: progressMsg(plan, agentcore.NewTextContent("draft"))},
		}
		var got []SummaryProgress
		if _, err := GenerateSummaryOutputWithProgress(
			context.Background(), progressStream(events, progressSummaryFinal("## Goal\nx"), nil),
			provider.Model{ID: "m"}, []agentcore.Message{userMsg("work")}, 16384, 0, "", nil, provider.StreamConfig{},
			func(p SummaryProgress) {
				// The callback owns its copy: edit the thinking block of the first
				// snapshot only, so any aliasing with the producer's retained copy or
				// the next snapshot is visible.
				if len(got) == 0 && len(p.Content) > 0 {
					p.Content[0] = agentcore.NewThinkingContent("CONSUMER-EDIT")
				}
				got = append(got, p)
			},
		); err != nil {
			t.Fatalf("GenerateSummaryOutputWithProgress: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("snapshots = %d, want 2 (the duplicate partial must stay skipped): %+v", len(got), got)
		}
		if tc, ok := got[0].Content[0].(agentcore.ThinkingContent); !ok || tc.Thinking != "CONSUMER-EDIT" {
			t.Errorf("snapshot[0] = %#v, want the consumer's own edit to stick (it owns the copy)", got[0].Content[0])
		}
		if tc, ok := got[1].Content[0].(agentcore.ThinkingContent); !ok || tc.Thinking != "plan" {
			t.Errorf("snapshot[1] thinking = %#v, want plan (consumer edit must not leak)", got[1].Content[0])
		}
		if tc, ok := got[1].Content[1].(agentcore.TextContent); !ok || tc.Text != "draft" {
			t.Errorf("snapshot[1] text = %#v, want draft", got[1].Content[1])
		}
	})
}

// TestProgressDoneOnlyProviderEmitsNothingAndLegacyAPIsUnchanged covers the
// compatibility rule: a provider that only emits a terminal done event (every
// pre-existing fake) produces ZERO progress callbacks, while Compact /
// GenerateSummary / GenerateSummaryOutput keep returning exactly what they did.
func TestProgressDoneOnlyProviderEmitsNothingAndLegacyAPIsUnchanged(t *testing.T) {
	const summary = "## Goal\nlegacy summary"
	stream := fakeStreamFn(assistantText(summary), nil)

	calls := 0
	out, err := GenerateSummaryOutputWithProgress(
		context.Background(), stream, provider.Model{ID: "m"},
		[]agentcore.Message{userMsg("work")}, 16384, 0, "", nil, provider.StreamConfig{},
		func(SummaryProgress) { calls++ },
	)
	if err != nil {
		t.Fatalf("GenerateSummaryOutputWithProgress: %v", err)
	}
	if calls != 0 {
		t.Fatalf("progress callbacks = %d, want 0 for a done-only stream", calls)
	}
	if out == nil || !strings.Contains(out.Summary, "legacy summary") {
		t.Fatalf("output = %+v, want the done message's summary", out)
	}

	// The legacy entry points still work with no progress plumbing at all.
	legacy, err := GenerateSummaryOutput(context.Background(), stream, provider.Model{ID: "m"},
		[]agentcore.Message{userMsg("work")}, 16384, 0, "", nil, provider.StreamConfig{})
	if err != nil {
		t.Fatalf("GenerateSummaryOutput: %v", err)
	}
	if legacy.Summary != out.Summary {
		t.Errorf("GenerateSummaryOutput summary = %q, want %q (unchanged by streaming)", legacy.Summary, out.Summary)
	}
	text, err := GenerateSummary(context.Background(), stream, provider.Model{ID: "m"},
		[]agentcore.Message{userMsg("work")}, 16384, 0, "", provider.StreamConfig{})
	if err != nil {
		t.Fatalf("GenerateSummary: %v", err)
	}
	if text != legacy.Summary {
		t.Errorf("GenerateSummary = %q, want %q", text, legacy.Summary)
	}
}

// TestCompactWithProgressForwardsSnapshotsAndMatchesCompact proves the
// Compact-level seam: CompactWithProgress forwards the summarizer's snapshots
// and returns a result identical to the legacy Compact (same summary, same
// rebuilt message count, same accounting) for the same provider script.
func TestCompactWithProgressForwardsSnapshotsAndMatchesCompact(t *testing.T) {
	thinking := agentcore.NewThinkingContent("weighing the turns")
	partialText := agentcore.NewTextContent("## Goal\nfol")
	fullText := agentcore.NewTextContent("## Goal\nfolded")
	script := func() provider.StreamFn {
		return progressStream([]provider.AssistantMessageEvent{
			provider.StreamThinkingEvent{Partial: progressMsg(thinking)},
			provider.StreamTextEvent{Partial: progressMsg(thinking, partialText)},
			provider.StreamTextEvent{Partial: progressMsg(thinking, fullText)},
		}, progressSummaryFinal("## Goal\nfolded"), nil)
	}
	msgs := func() []agentcore.Message {
		return []agentcore.Message{
			userMsg("turn one"),
			assistantMsg("old answer", nil, ""),
			bigUser(100),
			assistantMsg("recent", nil, ""),
		}
	}
	settings := CompactionSettings{Enabled: true, ReserveTokens: 16384, KeepRecentTokens: 50}

	legacy, err := Compact(context.Background(), script(), provider.Model{ID: "m"}, msgs(), settings,
		-1, nil, "", nil, provider.StreamConfig{})
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}

	var got []SummaryProgress
	streamed, err := CompactWithProgress(context.Background(), script(), provider.Model{ID: "m"}, msgs(), settings,
		-1, nil, "", nil, provider.StreamConfig{}, func(p SummaryProgress) { got = append(got, p) })
	if err != nil {
		t.Fatalf("CompactWithProgress: %v", err)
	}

	if len(got) != 3 {
		t.Fatalf("snapshots = %d, want 3 (thinking, partial text, full text): %+v", len(got), got)
	}
	if got[0].Thinking != "weighing the turns" || got[0].Text != "" {
		t.Errorf("snapshot[0] = (%q, %q), want (weighing the turns, \"\")", got[0].Thinking, got[0].Text)
	}
	if got[2].Thinking != "weighing the turns" || got[2].Text != "## Goal\nfolded" {
		t.Errorf("snapshot[2] = (%q, %q), want the final cumulative text", got[2].Thinking, got[2].Text)
	}

	// Legacy behavior unchanged: both calls produce the same Summary, cut point,
	// token estimate and extracted file-operation details.
	if legacy.Summary != streamed.Summary {
		t.Errorf("Summary = %q, want %q", streamed.Summary, legacy.Summary)
	}
	if legacy.TokensBefore != streamed.TokensBefore {
		t.Errorf("TokensBefore = %d, want %d", streamed.TokensBefore, legacy.TokensBefore)
	}
	if legacy.FirstKeptIndex != streamed.FirstKeptIndex {
		t.Errorf("FirstKeptIndex = %d, want %d", streamed.FirstKeptIndex, legacy.FirstKeptIndex)
	}
	if strings.Join(legacy.Details.ModifiedFiles, ",") != strings.Join(streamed.Details.ModifiedFiles, ",") ||
		strings.Join(legacy.Details.ReadFiles, ",") != strings.Join(streamed.Details.ReadFiles, ",") {
		t.Errorf("Details = %+v, want %+v", streamed.Details, legacy.Details)
	}
}

// TestProgressStreamErrorStillReturnsErrorNoPanic proves a failing summarization
// stream neither loses its snapshots nor swallows the terminal error: the
// progress callback runs for the partials received before the failure, nothing
// panics, and the call still returns an error (both the transport error and the
// stopReason=error message shape).
func TestProgressStreamErrorStillReturnsErrorNoPanic(t *testing.T) {
	t.Run("transport error", func(t *testing.T) {
		boom := errors.New("connection reset")
		stream := progressStream([]provider.AssistantMessageEvent{
			provider.StreamThinkingEvent{Partial: progressMsg(agentcore.NewThinkingContent("partial reasoning"))},
		}, agentcore.AssistantMessage{}, boom)
		var got []SummaryProgress
		out, err := GenerateSummaryOutputWithProgress(
			context.Background(), stream, provider.Model{ID: "m"},
			[]agentcore.Message{userMsg("work")}, 16384, 0, "", nil, provider.StreamConfig{},
			func(p SummaryProgress) { got = append(got, p) },
		)
		if err == nil {
			t.Fatal("expected the stream error, got nil")
		}
		if !errors.Is(err, boom) {
			t.Errorf("error = %v, want it to wrap %v", err, boom)
		}
		if out != nil {
			t.Errorf("output = %+v, want nil on failure", out)
		}
		if len(got) != 1 || got[0].Thinking != "partial reasoning" {
			t.Errorf("snapshots before the failure = %+v, want the partial reasoning snapshot", got)
		}
	})

	t.Run("stopReason error message", func(t *testing.T) {
		failed := agentcore.AssistantMessage{
			RoleField:    agentcore.RoleAssistant,
			StopReason:   agentcore.StopReasonError,
			ErrorMessage: "upstream 500",
			Content:      agentcore.ContentList{agentcore.NewTextContent("## Goal\nbroken")},
		}
		stream := progressStream([]provider.AssistantMessageEvent{
			provider.StreamTextEvent{Partial: progressMsg(agentcore.NewTextContent("## Goal\nbro"))},
		}, failed, nil)
		calls := 0
		out, err := GenerateSummaryOutputWithProgress(
			context.Background(), stream, provider.Model{ID: "m"},
			[]agentcore.Message{userMsg("work")}, 16384, 0, "", nil, provider.StreamConfig{},
			func(SummaryProgress) { calls++ },
		)
		if err == nil {
			t.Fatal("expected an error for a stopReason=error summary, got nil")
		}
		if !strings.Contains(err.Error(), "upstream 500") {
			t.Errorf("error = %v, want it to carry the provider message", err)
		}
		if out != nil {
			t.Errorf("output = %+v, want nil on failure", out)
		}
		if calls != 1 {
			t.Errorf("progress callbacks = %d, want 1 (the partial before the error)", calls)
		}
	})

	t.Run("CompactWithProgress error propagates", func(t *testing.T) {
		stream := progressStream(nil, agentcore.AssistantMessage{
			RoleField:    agentcore.RoleAssistant,
			StopReason:   agentcore.StopReasonError,
			ErrorMessage: "summarizer exploded",
		}, nil)
		msgs := []agentcore.Message{userMsg("a"), assistantMsg("b", nil, ""), bigUser(100), assistantMsg("c", nil, "")}
		calls := 0
		res, err := CompactWithProgress(context.Background(), stream, provider.Model{ID: "m"}, msgs,
			CompactionSettings{Enabled: true, ReserveTokens: 16384, KeepRecentTokens: 50},
			-1, nil, "", nil, provider.StreamConfig{},
			func(SummaryProgress) { calls++ })
		if err == nil {
			t.Fatal("expected CompactWithProgress to return the summarizer failure")
		}
		if res != nil {
			t.Errorf("result = %+v, want nil on failure", res)
		}
		if calls != 0 {
			t.Errorf("progress callbacks = %d, want 0 (no partial events were emitted)", calls)
		}
	})
}
