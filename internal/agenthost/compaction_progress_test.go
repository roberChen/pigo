// This file tests the host's compaction progress frame: the translator turns an
// agentcore.CompactionProgressEvent into a CompactionProgress with deep-copied
// content, and a manual /compact streams those frames (RunID empty, Attempt 1)
// without emitting the CompactionStart frame an automatic compaction uses.
package agenthost

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/provider"
)

// thinkingReplyProvider streams a thinking block and a text answer as partial
// events (unlike textReplyProvider's done-only-shape streaming), so the
// summarizer's progress seam has snapshots to forward.
type thinkingReplyProvider struct {
	thinking string
	text     string
}

func (p *thinkingReplyProvider) Name() string             { return "thinking-reply" }
func (p *thinkingReplyProvider) Models() []provider.Model { return nil }

func (p *thinkingReplyProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	final := agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonEndTurn,
		Content:    agentcore.ContentList{agentcore.NewTextContent(p.text)},
	}
	thinkPartial := agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant,
		Content:   agentcore.ContentList{agentcore.NewThinkingContent(p.thinking)},
	}
	bothPartial := agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant,
		Content:   agentcore.ContentList{agentcore.NewThinkingContent(p.thinking), agentcore.NewTextContent(p.text)},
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

// TestTranslateCompactionProgressClonesContent walks the translation of a
// progress event: the frame carries the run id, attempt, cumulative thinking
// and text, and a content list independent of the source event's blocks and
// raw tool-call argument bytes.
func TestTranslateCompactionProgressClonesContent(t *testing.T) {
	tr, got := collect("run-progress")
	args := json.RawMessage(`{"path":"a.go"}`)
	content := agentcore.ContentList{
		agentcore.NewThinkingContent("plan"),
		agentcore.NewTextContent("draft"),
		agentcore.NewToolCallContent("c1", "read", args),
	}
	tr.OnEvent(agentcore.CompactionProgressEvent{
		Attempt:  2,
		Thinking: "plan",
		Text:     "draft",
		Content:  content,
	})
	if len(*got) != 1 {
		t.Fatalf("frames = %d, want 1: %#v", len(*got), *got)
	}
	cp, ok := (*got)[0].(CompactionProgress)
	if !ok {
		t.Fatalf("frame = %#v, want CompactionProgress", (*got)[0])
	}
	if cp.RunID != "run-progress" || cp.Attempt != 2 || cp.Thinking != "plan" || cp.Text != "draft" {
		t.Fatalf("CompactionProgress = %+v, want run-progress/attempt 2/plan/draft", cp)
	}
	if len(cp.Content) != 3 {
		t.Fatalf("Content = %d blocks, want 3", len(cp.Content))
	}
	if _, ok := cp.Content[0].(agentcore.ThinkingContent); !ok {
		t.Fatalf("Content[0] = %T, want ThinkingContent", cp.Content[0])
	}
	if _, ok := cp.Content[1].(agentcore.TextContent); !ok {
		t.Fatalf("Content[1] = %T, want TextContent", cp.Content[1])
	}
	tool, ok := cp.Content[2].(agentcore.ToolCallContent)
	if !ok || tool.Name != "read" {
		t.Fatalf("Content[2] = %#v, want ToolCallContent{read}", cp.Content[2])
	}
	// Mutating the source blocks (and the raw argument bytes they share) must not
	// reach the frame the front-end keeps.
	content[0] = agentcore.NewThinkingContent("mutated")
	args[0] = 'X'
	if tc, ok := cp.Content[0].(agentcore.ThinkingContent); !ok || tc.Thinking != "plan" {
		t.Fatalf("frame Content aliases the source slice: %#v", cp.Content[0])
	}
	if string(tool.Arguments) != `{"path":"a.go"}` {
		t.Fatalf("frame tool arguments alias the source bytes: %s", tool.Arguments)
	}
}

// TestManualCompactStreamsProgressWithoutCompactionStart proves the host's
// manual /compact path emits CompactionProgress frames (empty RunID, Attempt 1)
// carrying the summarizer's thinking and content, and deliberately emits no
// CompactionStart frame (the local TUI reads that frame as an automatic start).
func TestManualCompactStreamsProgressWithoutCompactionStart(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "fake",
		Provider:     &thinkingReplyProvider{thinking: "plan", text: "## Goal\nfolded into a checkpoint"},
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)

	hh.binding.agentCtx.Messages = fatMessages(40, 4000)
	res, err := hh.Compact(context.Background())
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if !res.Applied {
		t.Fatalf("Compact result = %+v, want an applied compaction", res)
	}

	waitFor(t, "compaction progress frame", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(CompactionProgress); return ok }) >= 1
	})
	frames := log.snapshot()
	var progress []CompactionProgress
	for _, ev := range frames {
		switch f := ev.(type) {
		case CompactionProgress:
			progress = append(progress, f)
		case CompactionStart:
			t.Errorf("manual /compact must not emit CompactionStart, got %+v", f)
		}
	}
	if len(progress) == 0 {
		t.Fatal("manual /compact emitted no CompactionProgress frames")
	}
	last := progress[len(progress)-1]
	if last.RunID != "" {
		t.Errorf("RunID = %q, want empty for a manual compaction", last.RunID)
	}
	if last.Attempt != 1 {
		t.Errorf("Attempt = %d, want 1", last.Attempt)
	}
	if last.Thinking != "plan" {
		t.Errorf("Thinking = %q, want plan", last.Thinking)
	}
	if !strings.Contains(last.Text, "## Goal") {
		t.Errorf("Text = %q, want the summary text", last.Text)
	}
	if len(last.Content) != 2 {
		t.Errorf("Content = %d blocks, want 2 (thinking + text)", len(last.Content))
	}
}
