// This file tests the live progress wiring of compaction across the runtime
// layer: automatic compaction emits CompactionProgressEvent stamped with the
// loop's attempt number, the manual CompactContextWithProgress stamps Attempt 1,
// the /rebuild no-checkpoint fallback streams while the checkpoint path stays
// silent, and the headless stream-json envelope carries the snapshot fields.
package runtime

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/compaction"
	"github.com/roberChen/pigo/internal/provider"
)

// progressSummaryStream is summaryStream plus partial events: it streams a
// thinking partial and a thinking+text partial before the terminal done event,
// so the summarizer's progress seam has something to report.
func progressSummaryStream(thinking, summary string) provider.StreamFn {
	return func(ctx context.Context, model string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		final := agentcore.AssistantMessage{
			RoleField:  agentcore.RoleAssistant,
			StopReason: agentcore.StopReasonEndTurn,
			Content:    agentcore.ContentList{agentcore.NewTextContent(summary)},
		}
		thinkPartial := agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content:   agentcore.ContentList{agentcore.NewThinkingContent(thinking)},
		}
		bothPartial := agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content:   agentcore.ContentList{agentcore.NewThinkingContent(thinking), agentcore.NewTextContent(summary)},
		}
		s := provider.NewAssistantMessageEventStream(4)
		go func() {
			_ = s.Emit(ctx, provider.StreamStartEvent{Partial: agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}})
			_ = s.Emit(ctx, provider.StreamThinkingEvent{Partial: thinkPartial})
			_ = s.Emit(ctx, provider.StreamTextEvent{Partial: bothPartial})
			_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
			s.Close()
		}()
		return s, nil
	}
}

// findCompactionProgress returns every CompactionProgressEvent in order.
func findCompactionProgress(events []agentcore.AgentEvent) []agentcore.CompactionProgressEvent {
	var out []agentcore.CompactionProgressEvent
	for _, ev := range events {
		if p, ok := ev.(agentcore.CompactionProgressEvent); ok {
			out = append(out, p)
		}
	}
	return out
}

// TestAutoCompactionEmitsProgressStampedWithAttempt proves the loop forwards the
// summarizer's snapshots as CompactionProgressEvents between the start and the
// result, carrying the attempt number and both thinking and content blocks.
func TestAutoCompactionEmitsProgressStampedWithAttempt(t *testing.T) {
	main := scriptedStream([]agentcore.AssistantMessage{
		{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn, Content: agentcore.ContentList{agentcore.NewTextContent("ok")}},
	})
	cfg := newRunCfg(main)
	cfg.SummaryStream = progressSummaryStream("weighing the history", "## Goal\ncompacted")
	cfg.ContextWindow = 4096
	cfg.Compaction = compaction.CompactionSettings{Enabled: true, ReserveTokens: 500, KeepRecentTokens: 100}
	agentCtx := &agentcore.AgentContext{Messages: bigUserMessages(12, 3200)}

	events := collectEvents(t, agentLoop(context.Background(), agentCtx, cfg))
	progress := findCompactionProgress(events)
	if len(progress) != 2 {
		t.Fatalf("compaction progress events = %d, want 2 (thinking only, then thinking+text): %+v", len(progress), progress)
	}
	for i, p := range progress {
		if p.Attempt != 1 {
			t.Errorf("progress[%d].Attempt = %d, want 1", i, p.Attempt)
		}
		if p.Thinking != "weighing the history" {
			t.Errorf("progress[%d].Thinking = %q, want %q", i, p.Thinking, "weighing the history")
		}
	}
	if progress[0].Text != "" {
		t.Errorf("progress[0].Text = %q, want empty (the thinking-only snapshot)", progress[0].Text)
	}
	if !strings.Contains(progress[1].Text, "## Goal") {
		t.Errorf("progress[1].Text = %q, want the summary text", progress[1].Text)
	}
	if len(progress[1].Content) != 2 {
		t.Fatalf("progress[1].Content = %d blocks, want 2 (thinking + text)", len(progress[1].Content))
	}
	// Ordering: start -> progress -> result.
	var startAt, progressAt, endAt = -1, -1, -1
	for i, ev := range events {
		switch ev.(type) {
		case agentcore.CompactionStartEvent:
			if startAt < 0 {
				startAt = i
			}
		case agentcore.CompactionProgressEvent:
			if progressAt < 0 {
				progressAt = i
			}
		case agentcore.CompactionEvent:
			if endAt < 0 {
				endAt = i
			}
		}
	}
	if !(startAt >= 0 && startAt < progressAt && progressAt < endAt) {
		t.Errorf("event order = start@%d progress@%d compaction@%d, want start < progress < compaction",
			startAt, progressAt, endAt)
	}
}

// TestCompactContextWithProgressStampsAttemptOne proves the manual path streams
// the same snapshots with Attempt 1 and leaves the shared CompactContext
// signature silent.
func TestCompactContextWithProgressStampsAttemptOne(t *testing.T) {
	cfg := manualCompactCfg(progressSummaryStream("manual reasoning", "## Goal\nmanual summary"))
	msgs := bigUserMessages(12, 3200)
	var got []agentcore.CompactionProgressEvent
	res, err := CompactContextWithProgress(context.Background(), msgs, &cfg, "manual",
		func(ev agentcore.CompactionProgressEvent) { got = append(got, ev) })
	if err != nil {
		t.Fatalf("CompactContextWithProgress: %v", err)
	}
	if res.NoOp || !strings.Contains(res.Event.Summary, "manual summary") {
		t.Fatalf("result = %+v", res)
	}
	if len(got) != 2 {
		t.Fatalf("progress events = %d, want 2: %+v", len(got), got)
	}
	for i, ev := range got {
		if ev.Attempt != 1 {
			t.Errorf("event[%d].Attempt = %d, want 1", i, ev.Attempt)
		}
		if ev.Thinking != "manual reasoning" {
			t.Errorf("event[%d].Thinking = %q", i, ev.Thinking)
		}
	}
	if !strings.Contains(got[1].Text, "manual summary") {
		t.Errorf("event[1].Text = %q, want the summary text", got[1].Text)
	}
	if len(got[1].Content) != 2 {
		t.Errorf("event[1].Content = %d blocks, want 2", len(got[1].Content))
	}
}

// TestRebuildFallbackStreamsProgress proves /rebuild's no-checkpoint fallback
// streams the summarization snapshots (Attempt 1), while a checkpoint load is
// local and emits none.
func TestRebuildFallbackStreamsProgress(t *testing.T) {
	t.Run("no checkpoint fallback streams", func(t *testing.T) {
		cfg := manualCompactCfg(progressSummaryStream("fallback reasoning", "## Goal\nfallback summary"))
		msgs := bigUserMessages(12, 3200)
		var got []agentcore.CompactionProgressEvent
		res, err := RebuildFromCheckpointWithProgress(context.Background(), msgs, "sess-fallback", t.TempDir(), &cfg, nil,
			func(ev agentcore.CompactionProgressEvent) { got = append(got, ev) })
		if err != nil {
			t.Fatalf("RebuildFromCheckpointWithProgress: %v", err)
		}
		if res.FromCheckpoint {
			t.Fatal("expected the fallback path (FromCheckpoint=false)")
		}
		if len(got) != 2 {
			t.Fatalf("progress events = %d, want 2: %+v", len(got), got)
		}
		if got[0].Attempt != 1 || got[0].Thinking != "fallback reasoning" {
			t.Errorf("event[0] = %+v, want Attempt 1 and the thinking snapshot", got[0])
		}
		if !strings.Contains(got[1].Text, "fallback summary") {
			t.Errorf("event[1].Text = %q", got[1].Text)
		}
	})

	t.Run("checkpoint path emits nothing", func(t *testing.T) {
		root := t.TempDir()
		const sessionID = "sess-checkpoint"
		cp := Checkpoint{Watermark: 2, Summary: "## Goal\ndistilled", CreatedAt: time.Now().UTC(), CoveredMessages: 2}
		if err := WriteCheckpoint(sessionID, root, cp); err != nil {
			t.Fatalf("WriteCheckpoint: %v", err)
		}
		cfg := manualCompactCfg(summaryStream("unused"))
		msgs := agentcore.MessageList{textUser("a"), textUser("b"), textUser("c")}
		calls := 0
		res, err := RebuildFromCheckpointWithProgress(context.Background(), msgs, sessionID, root, &cfg, nil,
			func(agentcore.CompactionProgressEvent) { calls++ })
		if err != nil {
			t.Fatalf("RebuildFromCheckpointWithProgress: %v", err)
		}
		if !res.FromCheckpoint {
			t.Fatal("expected the checkpoint path")
		}
		if calls != 0 {
			t.Fatalf("progress calls = %d, want 0 for a checkpoint rebuild", calls)
		}
	})
}

// TestCompactionProgressEventEnvelope pins the stream-json envelope of the new
// event: the type discriminant plus attempt (when counted), thinking and text
// (when non-empty); a zero snapshot adds none of them.
func TestCompactionProgressEventEnvelope(t *testing.T) {
	env := eventEnvelope(agentcore.CompactionProgressEvent{
		Attempt:  2,
		Thinking: "plan",
		Text:     "draft",
		Content:  agentcore.ContentList{agentcore.NewThinkingContent("plan"), agentcore.NewTextContent("draft")},
	})
	if env["type"] != agentcore.EventCompactionProgress {
		t.Fatalf("type = %v, want %q", env["type"], agentcore.EventCompactionProgress)
	}
	if env["attempt"] != 2 {
		t.Errorf("attempt = %v, want 2", env["attempt"])
	}
	if env["thinking"] != "plan" {
		t.Errorf("thinking = %v, want plan", env["thinking"])
	}
	if env["text"] != "draft" {
		t.Errorf("text = %v, want draft", env["text"])
	}

	empty := eventEnvelope(agentcore.CompactionProgressEvent{})
	if empty["type"] != agentcore.EventCompactionProgress {
		t.Fatalf("type = %v", empty["type"])
	}
	for _, key := range []string{"attempt", "thinking", "text"} {
		if _, ok := empty[key]; ok {
			t.Errorf("empty snapshot must omit %q, got %v", key, empty[key])
		}
	}
}
