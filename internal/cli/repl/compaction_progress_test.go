// This file tests the line REPL's live compaction streaming: only the new
// suffix of each cumulative snapshot is printed (reasoning dim, answer text
// plain), the cursors reset on a new attempt and on the final report, the auto
// path's event sequence is wired through compactionStream.event, and manual
// /compact and /rebuild print the streamed output before their reports.
package repl

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/provider"
)

// TestCompactionStreamPrintsOnlyNewSuffixes pins the suffix cursor: cumulative
// snapshots never reprint what was already written, and finish closes any open
// partial line.
func TestCompactionStreamPrintsOnlyNewSuffixes(t *testing.T) {
	var out bytes.Buffer
	s := compactionStream{out: &out}
	s.progress("pl", "")
	s.progress("plan", "")
	s.progress("plan", "dr")
	s.progress("plan", "draft")
	if got, want := out.String(), "plandraft"; got != want {
		t.Fatalf("streamed output = %q, want %q", got, want)
	}
	s.finish()
	if got, want := out.String(), "plandraft\n"; got != want {
		t.Fatalf("output after finish = %q, want %q", got, want)
	}
	// A second finish after the line is closed must not add another newline.
	s.finish()
	if got, want := out.String(), "plandraft\n"; got != want {
		t.Fatalf("output after second finish = %q, want %q", got, want)
	}
}

// TestCompactionStreamResetsOnReplacement proves a snapshot that no longer
// extends the previous one (a new attempt, or a shortened partial) is printed
// from scratch at its own offset rather than swallowed.
func TestCompactionStreamResetsOnReplacement(t *testing.T) {
	var out bytes.Buffer
	s := compactionStream{out: &out}
	s.progress("old reasoning", "")
	s.finish()
	s.progress("new", "")
	if got, want := out.String(), "old reasoning\nnew"; got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

// TestCompactionStreamEventSequence drives the event helper the automatic path
// uses: start prints the indicator, progress prints suffixes, the result report
// starts on a fresh line, and non-compaction events are ignored.
func TestCompactionStreamEventSequence(t *testing.T) {
	var out bytes.Buffer
	s := compactionStream{out: &out}

	if s.event(agentcore.TurnStartEvent{}) {
		t.Fatal("a non-compaction event must report false")
	}
	if out.Len() != 0 {
		t.Fatalf("a non-compaction event wrote output: %q", out.String())
	}
	if !s.event(agentcore.CompactionStartEvent{Reason: "threshold", Attempt: 1}) {
		t.Fatal("CompactionStartEvent must report true")
	}
	if !s.event(agentcore.CompactionProgressEvent{Attempt: 1, Thinking: "plan"}) {
		t.Fatal("CompactionProgressEvent must report true")
	}
	if !s.event(agentcore.CompactionProgressEvent{Attempt: 1, Thinking: "plan", Text: "draft"}) {
		t.Fatal("CompactionProgressEvent must report true")
	}
	if !s.event(agentcore.CompactionEvent{Reason: "threshold", TokensBefore: 100, TokensAfter: 40, SummarizedCount: 5, KeptCount: 2, Summary: "## Goal\nx", Attempt: 1}) {
		t.Fatal("CompactionEvent must report true")
	}

	got := out.String()
	indicator := strings.Index(got, "Compacting conversation…")
	think := strings.Index(got, "plan")
	text := strings.Index(got, "draft")
	report := strings.Index(got, "compacted:")
	if !(indicator >= 0 && indicator < think && think < text && text < report) {
		t.Fatalf("output order wrong (indicator %d, thinking %d, text %d, report %d):\n%s",
			indicator, think, text, report, got)
	}
	if strings.Count(got, "plan") != 1 || strings.Count(got, "draft") != 1 {
		t.Fatalf("streamed suffixes were reprinted:\n%s", got)
	}
	// The report must not share a line with the streamed summary text.
	if !strings.Contains(got, "draft\ncompacted:") {
		t.Fatalf("report does not start on a fresh line:\n%s", got)
	}

	// A second attempt resets the cursors: the same text is printed again after a
	// new indicator, rather than being treated as already shown.
	var second bytes.Buffer
	s2 := compactionStream{out: &second}
	s2.event(agentcore.CompactionStartEvent{Attempt: 1})
	s2.event(agentcore.CompactionProgressEvent{Attempt: 1, Thinking: "plan", Text: "draft"})
	s2.event(agentcore.CompactionEvent{Retrying: true, ErrorMessage: "boom", Attempt: 1})
	s2.event(agentcore.CompactionStartEvent{Attempt: 2})
	s2.event(agentcore.CompactionProgressEvent{Attempt: 2, Thinking: "plan", Text: "draft"})
	out2 := second.String()
	if strings.Count(out2, "plan") != 2 {
		t.Fatalf("a retried attempt should print its snapshot again:\n%s", out2)
	}
}

// chunkedSummaryProvider streams cumulative thinking and text partials, so a
// manual /compact or /rebuild has real snapshots to render.
type chunkedSummaryProvider struct {
	calls          int
	thinkingChunks []string
	textChunks     []string
}

func (p *chunkedSummaryProvider) Name() string             { return "chunked" }
func (p *chunkedSummaryProvider) Models() []provider.Model { return nil }

func (p *chunkedSummaryProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.calls++
	thinking := strings.Join(p.thinkingChunks, "")
	text := strings.Join(p.textChunks, "")
	final := agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonEndTurn,
		Content:    agentcore.ContentList{agentcore.NewTextContent(text)},
	}
	s := provider.NewAssistantMessageEventStream(len(p.thinkingChunks) + len(p.textChunks) + 2)
	go func() {
		_ = s.Emit(ctx, provider.StreamStartEvent{Partial: agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}})
		var soFar strings.Builder
		for _, chunk := range p.thinkingChunks {
			soFar.WriteString(chunk)
			_ = s.Emit(ctx, provider.StreamThinkingEvent{Partial: agentcore.AssistantMessage{
				RoleField: agentcore.RoleAssistant,
				Content:   agentcore.ContentList{agentcore.NewThinkingContent(soFar.String())},
			}})
		}
		var textSoFar strings.Builder
		for _, chunk := range p.textChunks {
			textSoFar.WriteString(chunk)
			_ = s.Emit(ctx, provider.StreamTextEvent{Partial: agentcore.AssistantMessage{
				RoleField: agentcore.RoleAssistant,
				Content: agentcore.ContentList{
					agentcore.NewThinkingContent(thinking),
					agentcore.NewTextContent(textSoFar.String()),
				},
			}})
		}
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
		s.Close()
	}()
	return s, nil
}

// TestManualCompactStreamsThinkingAndText proves /compact prints the streamed
// reasoning and summary text before its final accounting report.
func TestManualCompactStreamsThinkingAndText(t *testing.T) {
	p := &chunkedSummaryProvider{
		thinkingChunks: []string{"plan", "ning"},
		textChunks:     []string{"draft ", "summary"},
	}
	deps, _ := newTestDeps(t, p)
	deps.agentCtx.Messages = fatHistory(40, 4000)

	var out bytes.Buffer
	runManualCompact(&out, &deps)

	if p.calls != 1 {
		t.Fatalf("provider calls = %d, want 1", p.calls)
	}
	got := out.String()
	thinkAt := strings.Index(got, "planning")
	textAt := strings.Index(got, "draft summary")
	reportAt := strings.Index(got, "compacted:")
	if !(thinkAt >= 0 && textAt >= 0 && reportAt >= 0) {
		t.Fatalf("missing streamed/report output:\n%s", got)
	}
	if !(thinkAt < textAt && textAt < reportAt) {
		t.Fatalf("output order wrong (thinking %d, text %d, report %d):\n%s", thinkAt, textAt, reportAt, got)
	}
	if strings.Count(got, "planning") != 1 {
		t.Fatalf("thinking was reprinted:\n%s", got)
	}
}

// TestManualRebuildFallbackStreamsThinkingAndText proves /rebuild prints the
// same live output when no checkpoint exists (the lossy compaction fallback).
func TestManualRebuildFallbackStreamsThinkingAndText(t *testing.T) {
	p := &chunkedSummaryProvider{
		thinkingChunks: []string{"consider", "ing"},
		textChunks:     []string{"fallback ", "summary"},
	}
	deps, _ := newTestDeps(t, p)
	deps.memoryRoot = t.TempDir()
	deps.agentCtx.Messages = fatHistory(40, 4000)

	var out bytes.Buffer
	runManualRebuild(&out, &deps)

	if p.calls != 1 {
		t.Fatalf("provider calls = %d, want 1 (the no-checkpoint fallback summarizes)", p.calls)
	}
	got := out.String()
	thinkAt := strings.Index(got, "considering")
	textAt := strings.Index(got, "fallback summary")
	reportAt := strings.Index(got, "compaction (no checkpoint)")
	if !(thinkAt >= 0 && textAt >= 0 && reportAt >= 0) {
		t.Fatalf("missing streamed/report output:\n%s", got)
	}
	if !(thinkAt < textAt && textAt < reportAt) {
		t.Fatalf("output order wrong (thinking %d, text %d, report %d):\n%s", thinkAt, textAt, reportAt, got)
	}
}

func TestCompactionStreamNoopTerminalEvent(t *testing.T) {
	var out bytes.Buffer
	s := compactionStream{out: &out}
	if !s.event(agentcore.CompactionStartEvent{Reason: "threshold", Attempt: 1}) {
		t.Fatal("start event was not consumed")
	}
	if !s.event(agentcore.CompactionEvent{Reason: "threshold", TokensBefore: 120, TokensAfter: 120, KeptCount: 3, Attempt: 1}) {
		t.Fatal("no-op terminal event was not consumed")
	}
	if !strings.Contains(out.String(), "nothing to compact (120 tokens, 3 messages)") {
		t.Fatalf("no-op event output = %q", out.String())
	}
}
