// This file is the independent end-to-end test of the line REPL's compaction
// streaming: the automatic path (streamRun over the real loop) prints only the
// new suffix of each cumulative snapshot (no duplicated prefix), resets between
// attempts and before the final report, a done-only summarizer leaves the
// non-streaming output unchanged, and the manual /compact path prints the
// streamed reasoning/answer before its report.
package repl

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/compaction"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
)

// scriptedREPLProvider answers each StreamCompletion call with the next scripted
// turn (a done-only main reply, or a cumulative thinking/text summarization),
// so one streamRun drives the loop through a real auto-compaction.
type scriptedREPLProvider struct {
	turns []func(ctx context.Context, s *provider.AssistantMessageEventStream)
	calls int
}

func (p *scriptedREPLProvider) Name() string { return "faux" }
func (p *scriptedREPLProvider) Models() []provider.Model {
	return []provider.Model{{Provider: "faux", ID: "faux"}}
}

func (p *scriptedREPLProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	idx := p.calls
	p.calls++
	s := provider.NewAssistantMessageEventStream(8)
	go func() {
		if idx < len(p.turns) {
			p.turns[idx](ctx, s)
		} else {
			final := agentcore.AssistantMessage{
				RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn,
			}
			_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
		}
		s.Close()
	}()
	return s, nil
}

// doneOnlyTurn is a reply that only emits its terminal message (the shape every
// pre-existing fake uses, which must stream nothing).
func doneOnlyTurn(text string) func(context.Context, *provider.AssistantMessageEventStream) {
	return func(ctx context.Context, s *provider.AssistantMessageEventStream) {
		final := agentcore.AssistantMessage{
			RoleField:  agentcore.RoleAssistant,
			StopReason: agentcore.StopReasonEndTurn,
			Content:    agentcore.ContentList{agentcore.NewTextContent(text)},
		}
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
	}
}

// streamingTurn emits cumulative thinking and text partials before its terminal
// message, so the reparsing path sees every suffix.
func streamingTurn(thinkingChunks, textChunks []string) func(context.Context, *provider.AssistantMessageEventStream) {
	return func(ctx context.Context, s *provider.AssistantMessageEventStream) {
		final := agentcore.AssistantMessage{
			RoleField:  agentcore.RoleAssistant,
			StopReason: agentcore.StopReasonEndTurn,
			Content:    agentcore.ContentList{agentcore.NewTextContent(strings.Join(textChunks, ""))},
		}
		_ = s.Emit(ctx, provider.StreamStartEvent{Partial: agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}})
		var thinkSoFar strings.Builder
		for _, chunk := range thinkingChunks {
			thinkSoFar.WriteString(chunk)
			_ = s.Emit(ctx, provider.StreamThinkingEvent{Partial: agentcore.AssistantMessage{
				RoleField: agentcore.RoleAssistant,
				Content:   agentcore.ContentList{agentcore.NewThinkingContent(thinkSoFar.String())},
			}})
		}
		thinking := thinkSoFar.String()
		var textSoFar strings.Builder
		for _, chunk := range textChunks {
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
	}
}

// configureAutoCompaction points the live config at a small context window so
// the first turn end triggers an automatic compaction, and pins the config
// generation so the loop's SyncConfig cannot replace the plan.
func configureAutoCompaction(t *testing.T, deps replDeps) {
	t.Helper()
	deps.live.SyncConfig()
	deps.live.Compaction = run.CompactionPlan{
		ProviderName:  deps.live.ProviderName,
		Model:         deps.live.Model,
		ContextWindow: 4096,
		Settings:      compaction.CompactionSettings{Enabled: true, ReserveTokens: 500, KeepRecentTokens: 100},
	}
}

// TestREPLAutoCompactionStreamsNewSuffixesEndToEnd drives streamRun through a
// real auto-compaction and asserts the summarized reasoning and text stream to
// the terminal cumulative-but-only-once, before the final report.
func TestREPLAutoCompactionStreamsNewSuffixesEndToEnd(t *testing.T) {
	p := &scriptedREPLProvider{turns: []func(context.Context, *provider.AssistantMessageEventStream){
		doneOnlyTurn("hello from the model"),
		streamingTurn([]string{"pon", "der"}, []string{"## Goal\nso", "## Goal\nsummary"}),
	}}
	deps, _ := newTestDeps(t, p)
	configureAutoCompaction(t, deps)
	deps.agentCtx.Messages = fatHistory(40, 4000)

	var out bytes.Buffer
	streamRun(context.Background(), &out, &deps, "please compact this")

	if p.calls != 2 {
		t.Fatalf("provider calls = %d, want 2 (main turn + summarization)", p.calls)
	}
	got := out.String()
	indicator := strings.Index(got, "Compacting conversation…")
	thinking := strings.Index(got, "ponder")
	text := strings.Index(got, "## Goal\nsummary")
	report := strings.Index(got, "compacted:")
	if !(indicator >= 0 && thinking >= 0 && text >= 0 && report >= 0) {
		t.Fatalf("missing output pieces (indicator %d, thinking %d, text %d, report %d):\n%s",
			indicator, thinking, text, report, got)
	}
	if !(indicator < thinking && thinking < text && text < report) {
		t.Fatalf("output order wrong (indicator %d, thinking %d, text %d, report %d):\n%s",
			indicator, thinking, text, report, got)
	}
	// Only the new suffixes were printed: the cumulative snapshots must not have
	// reprinted the earlier prefix.
	if n := strings.Count(got, "ponder"); n != 1 {
		t.Errorf("thinking printed %d times, want 1 (suffix-only):\n%s", n, got)
	}
	if n := strings.Count(got, "## Goal\nsummary"); n != 1 {
		t.Errorf("summary text streamed %d times, want 1 (suffix-only):\n%s", n, got)
	}
	if strings.Contains(got, "ponponder") {
		t.Errorf("thinking prefix duplicated in streamed output:\n%s", got)
	}
	// The model's ordinary reply is still printed.
	if !strings.Contains(got, "hello from the model") {
		t.Errorf("assistant reply missing from output:\n%s", got)
	}
}

// TestREPLAutoCompactionDoneOnlySummaryUnchanged proves the non-streaming path
// is unchanged: a summarizer with no partial events prints the indicator and
// then the report immediately, with no streamed snapshot text in between.
func TestREPLAutoCompactionDoneOnlySummaryUnchanged(t *testing.T) {
	p := &scriptedREPLProvider{turns: []func(context.Context, *provider.AssistantMessageEventStream){
		doneOnlyTurn("hello"),
		doneOnlyTurn("## Goal\ndone only"),
	}}
	deps, _ := newTestDeps(t, p)
	configureAutoCompaction(t, deps)
	deps.agentCtx.Messages = fatHistory(40, 4000)

	var out bytes.Buffer
	streamRun(context.Background(), &out, &deps, "go")

	got := out.String()
	if n := strings.Count(got, "Compacting conversation…"); n != 1 {
		t.Fatalf("indicator printed %d times, want 1:\n%s", n, got)
	}
	if !strings.Contains(got, "Compacting conversation…") || !strings.Contains(got, "compacted:") {
		t.Errorf("expected indicator and compaction report:\n%s", got)
	}
	if !strings.Contains(got, "  ## Goal\n  done only") {
		t.Errorf("report body missing the checkpoint preview:\n%s", got)
	}
	if !strings.Contains(got, "warning: compaction degraded") || !strings.Contains(got, "summary generated from a trimmed first-round transcript") {
		t.Errorf("trimmed first-round install must surface notice and marker:\n%s", got)
	}
}

// TestREPLCompactionStreamSuffixAndResetEdges covers the rendering edges the
// suffix cursor must get right: a snapshot that is not a prefix extension is
// printed whole, a new attempt closes an open partial line and starts on a
// fresh one, text arriving before thinking still streams, and non-compaction
// events write nothing.
func TestREPLCompactionStreamSuffixAndResetEdges(t *testing.T) {
	t.Run("non-prefix replacement prints whole", func(t *testing.T) {
		var out bytes.Buffer
		s := compactionStream{out: &out}
		s.progress("abc", "")
		s.progress("ab", "") // provider replaced/shortened the snapshot
		if got, want := out.String(), "abcab"; got != want {
			t.Fatalf("output = %q, want %q (the replacement printed in full)", got, want)
		}
	})

	t.Run("text before thinking", func(t *testing.T) {
		var out bytes.Buffer
		s := compactionStream{out: &out}
		s.progress("", "answer")
		s.progress("why", "answer")
		if got, want := out.String(), "answerwhy"; got != want {
			t.Fatalf("output = %q, want %q", got, want)
		}
	})

	t.Run("new attempt closes an open partial line", func(t *testing.T) {
		var out bytes.Buffer
		s := compactionStream{out: &out}
		s.event(agentcore.CompactionStartEvent{Attempt: 1})
		s.event(agentcore.CompactionProgressEvent{Attempt: 1, Thinking: "partial without newline", Text: "more"})
		s.event(agentcore.CompactionStartEvent{Attempt: 2})
		s.event(agentcore.CompactionProgressEvent{Attempt: 2, Thinking: "second try"})
		got := out.String()
		// The first attempt's streamed text ends on its own line before the
		// second attempt's indicator.
		if !strings.Contains(got, "partial without newlinemore\n") {
			t.Errorf("first attempt's partial line was not closed before the retry:\n%s", got)
		}
		if n := strings.Count(got, "Compacting conversation…"); n != 2 {
			t.Errorf("indicators = %d, want 2 (one per attempt):\n%s", n, got)
		}
		if !strings.Contains(got, "Compacting conversation…\nsecond try") {
			t.Errorf("second attempt's snapshot missing after the new indicator:\n%s", got)
		}
	})

	t.Run("final compaction closes the open line before the report", func(t *testing.T) {
		var out bytes.Buffer
		s := compactionStream{out: &out}
		s.event(agentcore.CompactionStartEvent{Attempt: 1})
		s.event(agentcore.CompactionProgressEvent{Attempt: 1, Text: "streamed answer"})
		s.event(agentcore.CompactionEvent{Reason: "threshold", TokensBefore: 100, TokensAfter: 40,
			SummarizedCount: 4, KeptCount: 1, Summary: "## Goal\nx", Attempt: 1})
		got := out.String()
		if !strings.Contains(got, "streamed answer\ncompacted:") {
			t.Errorf("report does not start on a fresh line after the streamed text:\n%s", got)
		}
		// The cursors reset: a later attempt prints the same snapshot again.
		s.event(agentcore.CompactionStartEvent{Attempt: 2})
		s.event(agentcore.CompactionProgressEvent{Attempt: 2, Text: "streamed answer"})
		if n := strings.Count(out.String(), "streamed answer"); n != 2 {
			t.Errorf("streamed text printed %d times after a reset, want 2:\n%s", n, out.String())
		}
	})

	t.Run("non-compaction events write nothing", func(t *testing.T) {
		var out bytes.Buffer
		s := compactionStream{out: &out}
		for _, ev := range []agentcore.AgentEvent{
			agentcore.AgentStartEvent{}, agentcore.TurnStartEvent{}, agentcore.TurnEndEvent{},
			agentcore.TelemetryEvent{}, agentcore.MessageUpdateEvent{},
		} {
			if s.event(ev) {
				t.Errorf("%T reported itself as a compaction event", ev)
			}
		}
		if out.Len() != 0 {
			t.Fatalf("non-compaction events wrote %q", out.String())
		}
	})
}

// TestREPLManualCompactDoneOnlyUnchanged checks the manual /compact path with a
// summarizer that streams nothing: the indicator is followed directly by the
// report, exactly as before the streaming feature.
func TestREPLManualCompactDoneOnlyUnchanged(t *testing.T) {
	p := &doneOnlyProvider{text: "## Goal\nmanual done-only"}
	deps, _ := newTestDeps(t, p)
	deps.agentCtx.Messages = fatHistory(40, 4000)

	var out bytes.Buffer
	runManualCompact(&out, &deps)

	got := out.String()
	if p.calls != 1 {
		t.Fatalf("provider calls = %d, want 1", p.calls)
	}
	if !strings.Contains(got, "Compacting conversation…\ncompacted:") {
		t.Errorf("a done-only summarizer must go straight from the indicator to the report:\n%s", got)
	}
	if !strings.Contains(got, "  ## Goal\n  manual done-only") {
		t.Errorf("report body missing the checkpoint preview:\n%s", got)
	}
}

// doneOnlyProvider is a summarizer that only emits its terminal message.
type doneOnlyProvider struct {
	text  string
	calls int
}

func (p *doneOnlyProvider) Name() string             { return "done-only" }
func (p *doneOnlyProvider) Models() []provider.Model { return nil }

func (p *doneOnlyProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.calls++
	final := agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonEndTurn,
		Content:    agentcore.ContentList{agentcore.NewTextContent(p.text)},
	}
	s := provider.NewAssistantMessageEventStream(0)
	go func() {
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
		s.Close()
	}()
	return s, nil
}

// replChunkProvider streams cumulative thinking and text chunks for the manual
// /compact streaming tests.
type replChunkProvider struct {
	thinkingChunks []string
	textChunks     []string
	calls          int
}

func (p *replChunkProvider) Name() string             { return "chunked" }
func (p *replChunkProvider) Models() []provider.Model { return nil }

func (p *replChunkProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.calls++
	final := agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonEndTurn,
		Content:    agentcore.ContentList{agentcore.NewTextContent(strings.Join(p.textChunks, ""))},
	}
	s := provider.NewAssistantMessageEventStream(len(p.thinkingChunks) + len(p.textChunks) + 3)
	go func() {
		_ = s.Emit(ctx, provider.StreamStartEvent{Partial: agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}})
		var thinkSoFar strings.Builder
		for _, chunk := range p.thinkingChunks {
			thinkSoFar.WriteString(chunk)
			_ = s.Emit(ctx, provider.StreamThinkingEvent{Partial: agentcore.AssistantMessage{
				RoleField: agentcore.RoleAssistant,
				Content:   agentcore.ContentList{agentcore.NewThinkingContent(thinkSoFar.String())},
			}})
		}
		thinking := thinkSoFar.String()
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

// TestREPLManualCompactStreamsTwiceWithoutStateLeak proves the streaming state
// is per-attempt: running /compact twice on the same deps prints the streamed
// summary both times (the second call does not think the text was already
// shown).
func TestREPLManualCompactStreamsTwiceWithoutStateLeak(t *testing.T) {
	p := &replChunkProvider{thinkingChunks: []string{"pon", "der"}, textChunks: []string{"## Goal\n", "twice"}}
	deps, _ := newTestDeps(t, p)

	var first, second bytes.Buffer
	deps.agentCtx.Messages = fatHistory(40, 4000)
	runManualCompact(&first, &deps)
	deps.agentCtx.Messages = fatHistory(40, 4000)
	runManualCompact(&second, &deps)

	for i, out := range []string{first.String(), second.String()} {
		if !strings.Contains(out, "ponder") {
			t.Errorf("run %d did not stream the thinking:\n%s", i+1, out)
		}
		if !strings.Contains(out, "twice") {
			t.Errorf("run %d did not stream the answer text:\n%s", i+1, out)
		}
		if n := strings.Count(out, "ponder"); n != 1 {
			t.Errorf("run %d printed the thinking prefix %d times, want 1:\n%s", i+1, n, out)
		}
	}
	if p.calls != 2 {
		t.Errorf("provider calls = %d, want 2", p.calls)
	}
}

// TestREPLManualRebuildFallbackStreamsChunks proves /rebuild's no-checkpoint
// fallback streams the summarization suffixes before its report, while a
// checkpoint load (which never calls the model) streams nothing.
func TestREPLManualRebuildFallbackStreamsChunks(t *testing.T) {
	t.Run("no checkpoint fallback streams", func(t *testing.T) {
		p := &replChunkProvider{thinkingChunks: []string{"re", "build"}, textChunks: []string{"## Goal\n", "rebuilt"}}
		deps, _ := newTestDeps(t, p)
		deps.memoryRoot = t.TempDir()
		deps.agentCtx.Messages = fatHistory(20, 4000)

		var out bytes.Buffer
		runManualRebuild(&out, &deps)

		if p.calls != 1 {
			t.Fatalf("provider calls = %d, want 1 (the fallback summarizes)", p.calls)
		}
		got := out.String()
		thinkAt := strings.Index(got, "rebuild")
		textAt := strings.Index(got, "## Goal\nrebuilt")
		reportAt := strings.Index(got, "no checkpoint")
		if !(thinkAt >= 0 && textAt >= 0 && reportAt >= 0) {
			t.Fatalf("missing streamed/report output:\n%s", got)
		}
		if !(thinkAt < textAt && textAt < reportAt) {
			t.Fatalf("output order wrong (thinking %d, text %d, report %d):\n%s", thinkAt, textAt, reportAt, got)
		}
		if n := strings.Count(got, "rebuild"); n != 2 {
			// "rebuild" appears once in the streamed reasoning and once in the
			// report/status wording if present; guard against a duplicated prefix.
			if n > 2 {
				t.Errorf("streamed thinking duplicated (%d occurrences):\n%s", n, got)
			}
		}
		if strings.Contains(got, "rerebuild") {
			t.Errorf("thinking prefix duplicated:\n%s", got)
		}
	})

	t.Run("checkpoint load streams nothing", func(t *testing.T) {
		p := &replChunkProvider{thinkingChunks: []string{"unused"}, textChunks: []string{"unused"}}
		deps, _ := newTestDeps(t, p)
		root := t.TempDir()
		deps.memoryRoot = root
		deps.agentCtx.Messages = fatHistory(20, 4000)
		if err := runtime.WriteCheckpoint(deps.header.ID, root, runtime.Checkpoint{
			Watermark: 4, Summary: "## Goal\nfrom checkpoint", CoveredMessages: 4,
		}); err != nil {
			t.Fatalf("WriteCheckpoint: %v", err)
		}

		var out bytes.Buffer
		runManualRebuild(&out, &deps)

		if p.calls != 0 {
			t.Fatalf("provider calls = %d, want 0 (the checkpoint is local)", p.calls)
		}
		got := out.String()
		if !strings.Contains(got, "from checkpoint") {
			t.Errorf("report missing the checkpoint body:\n%s", got)
		}
		if strings.Contains(got, "unused") {
			t.Errorf("checkpoint load must not stream a summary:\n%s", got)
		}
	})
}
