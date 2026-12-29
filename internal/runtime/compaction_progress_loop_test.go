// This file is the independent end-to-end test of compaction streaming at the
// runtime layer: the automatic loop path forwards the summarizer's cumulative
// snapshots as CompactionProgressEvent between CompactionStart and Compaction
// (stamping the attempt, including a retried attempt), a done-only summarizer
// emits none, CompactContextWithProgress stamps Attempt 1 while CompactContext
// stays silent, the /rebuild no-checkpoint fallback streams and the checkpoint
// path does not, and the stream-json headless mode emits compaction_progress
// lines carrying type/attempt/thinking/text.
package runtime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/compaction"
	"github.com/roberChen/pigo/internal/provider"
)

// cumulativeSummaryStream scripts a summarizer that streams its reasoning and
// answer in growing cumulative partials (thinking blocks concatenated, then a
// text block), so the progress seam has real cumulative snapshots to forward.
// The terminal message carries finalText so the compaction itself succeeds.
func cumulativeSummaryStream(thinkingChunks, textChunks []string, finalText string) provider.StreamFn {
	return func(ctx context.Context, _ string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		s := provider.NewAssistantMessageEventStream(len(thinkingChunks) + len(textChunks) + 3)
		go func() {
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
			final := agentcore.AssistantMessage{
				RoleField:  agentcore.RoleAssistant,
				StopReason: agentcore.StopReasonEndTurn,
				Content:    agentcore.ContentList{agentcore.NewTextContent(finalText)},
			}
			_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
			s.SetResult(final)
			s.Close()
		}()
		return s, nil
	}
}

// progressEventsOf returns every CompactionProgressEvent in order.
func progressEventsOf(events []agentcore.AgentEvent) []agentcore.CompactionProgressEvent {
	var out []agentcore.CompactionProgressEvent
	for _, ev := range events {
		if p, ok := ev.(agentcore.CompactionProgressEvent); ok {
			out = append(out, p)
		}
	}
	return out
}

// compactionEventKinds returns the indexes of the compaction lifecycle events
// (start / progress / result) in the order they were emitted.
func compactionEventKinds(events []agentcore.AgentEvent) []string {
	var out []string
	for _, ev := range events {
		switch ev.(type) {
		case agentcore.CompactionStartEvent:
			out = append(out, "start")
		case agentcore.CompactionProgressEvent:
			out = append(out, "progress")
		case agentcore.CompactionEvent:
			out = append(out, "compaction")
		}
	}
	return out
}

// TestAutoCompactionStreamsProgressThroughTheLoop drives the real loop over the
// faux provider seam (the main turn) plus a cumulative summarizer, and asserts
// the ordering — CompactionStart, then every CompactionProgress, then the
// Compaction result — with the attempt stamped and the snapshots cumulative.
func TestAutoCompactionStreamsProgressThroughTheLoop(t *testing.T) {
	main := &fauxProvider{
		name:   "faux",
		models: []provider.Model{{Provider: "faux", ID: "faux"}},
		turns:  []fauxTurn{textTurn("ok")},
	}
	cfg := newFauxRunCfg(main)
	cfg.SummaryStream = cumulativeSummaryStream(
		[]string{"weigh", "ing"},
		[]string{"## Goal\n", "streamed summary"},
		"## Goal\nstreamed summary",
	)
	cfg.ContextWindow = 4096
	cfg.Compaction = compaction.CompactionSettings{Enabled: true, ReserveTokens: 500, KeepRecentTokens: 100}
	agentCtx := &agentcore.AgentContext{Messages: bigUserMessages(12, 3200)}

	events := collectEvents(t, agentLoop(context.Background(), agentCtx, cfg))

	progress := progressEventsOf(events)
	// thinking: "weigh", "weighing"; text: "## Goal\n", "## Goal\nstreamed summary"
	if len(progress) != 4 {
		t.Fatalf("progress events = %d, want 4: %+v", len(progress), progress)
	}
	want := []struct {
		thinking, text string
		blocks         int
	}{
		{"weigh", "", 1},
		{"weighing", "", 1},
		{"weighing", "## Goal\n", 2},
		{"weighing", "## Goal\nstreamed summary", 2},
	}
	for i, w := range want {
		p := progress[i]
		if p.Attempt != 1 {
			t.Errorf("progress[%d].Attempt = %d, want 1", i, p.Attempt)
		}
		if p.Thinking != w.thinking || p.Text != w.text {
			t.Errorf("progress[%d] = (thinking %q, text %q), want (%q, %q)",
				i, p.Thinking, p.Text, w.thinking, w.text)
		}
		if len(p.Content) != w.blocks {
			t.Errorf("progress[%d].Content = %d blocks, want %d: %#v", i, len(p.Content), w.blocks, p.Content)
		}
	}
	// The last snapshot's Content is the ordered provider blocks thinking→text.
	last := progress[len(progress)-1]
	if _, ok := last.Content[0].(agentcore.ThinkingContent); !ok {
		t.Errorf("last Content[0] = %T, want ThinkingContent", last.Content[0])
	}
	if tc, ok := last.Content[1].(agentcore.TextContent); !ok || tc.Text != "## Goal\nstreamed summary" {
		t.Errorf("last Content[1] = %#v, want the summary text block", last.Content[1])
	}

	// Ordering: a single start, then every progress, then the compaction result,
	// with no progress after the result.
	if got, wantKinds := strings.Join(compactionEventKinds(events), ","),
		"start,progress,progress,progress,progress,compaction"; got != wantKinds {
		t.Fatalf("compaction lifecycle order = %s, want %s", got, wantKinds)
	}

	// The result still lands, carrying the summary and attempt 1.
	var result *agentcore.CompactionEvent
	for i, ev := range events {
		if ce, ok := ev.(agentcore.CompactionEvent); ok {
			result = &ce
			// Every progress event precedes it.
			for _, later := range events[i+1:] {
				if _, isProgress := later.(agentcore.CompactionProgressEvent); isProgress {
					t.Error("a CompactionProgressEvent was emitted after the CompactionEvent")
				}
			}
		}
	}
	if result == nil {
		t.Fatal("no CompactionEvent emitted")
	}
	if result.Attempt != 1 || result.ErrorMessage != "" {
		t.Errorf("CompactionEvent = %+v, want a successful attempt 1", *result)
	}
	if !strings.Contains(result.Summary, "streamed summary") {
		t.Errorf("CompactionEvent.Summary = %q, want the summarizer's text", result.Summary)
	}
	// The main turn itself contributed nothing to the compaction progress stream:
	// the summary stream is a separate call.
	if main.callCount() != 1 {
		t.Errorf("main provider calls = %d, want 1 (the summary used SummaryStream)", main.callCount())
	}
}

// TestAutoCompactionRetryAttemptsStampProgress pins the attempt stamp across a
// retry: a failed attempt 1 (no partial output) emits no progress, and attempt
// 2 streams its snapshots stamped with 2 before succeeding.
func TestAutoCompactionRetryAttemptsStampProgress(t *testing.T) {
	main := scriptedStream([]agentcore.AssistantMessage{
		{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn, Content: agentcore.ContentList{agentcore.NewTextContent("ok")}},
	})
	cfg := newRunCfg(main)
	attempt := 0
	okStream := cumulativeSummaryStream([]string{"second try"}, []string{"## Goal\nrecovered"}, "## Goal\nrecovered")
	cfg.SummaryStream = func(ctx context.Context, model string, llm provider.LlmContext, sc provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		attempt++
		if attempt == 1 {
			return nil, errors.New("summarizer down")
		}
		return okStream(ctx, model, llm, sc)
	}
	cfg.ContextWindow = 4096
	cfg.Compaction = compaction.CompactionSettings{Enabled: true, ReserveTokens: 500, KeepRecentTokens: 100}
	agentCtx := &agentcore.AgentContext{Messages: bigUserMessages(12, 3200)}

	events := collectEvents(t, agentLoop(context.Background(), agentCtx, cfg))

	var starts []int
	var results []agentcore.CompactionEvent
	for _, ev := range events {
		switch e := ev.(type) {
		case agentcore.CompactionStartEvent:
			starts = append(starts, e.Attempt)
		case agentcore.CompactionEvent:
			results = append(results, e)
		}
	}
	if strings.Join(intsToStrings(starts), ",") != "1,2" {
		t.Fatalf("CompactionStart attempts = %v, want [1 2]", starts)
	}
	progress := progressEventsOf(events)
	if len(progress) != 2 {
		t.Fatalf("progress events = %d, want 2 (attempt 2's two snapshots): %+v", len(progress), progress)
	}
	for i, p := range progress {
		if p.Attempt != 2 {
			t.Errorf("progress[%d].Attempt = %d, want 2 (the retried attempt)", i, p.Attempt)
		}
		if p.Thinking != "second try" {
			t.Errorf("progress[%d].Thinking = %q, want %q", i, p.Thinking, "second try")
		}
	}
	if progress[len(progress)-1].Text != "## Goal\nrecovered" {
		t.Errorf("final progress text = %q, want the full summary", progress[len(progress)-1].Text)
	}
	if len(results) != 2 {
		t.Fatalf("CompactionEvents = %d, want 2 (one retried failure, one success): %+v", len(results), results)
	}
	if !results[0].Retrying || results[0].Attempt != 1 || results[0].ErrorMessage == "" {
		t.Errorf("results[0] = %+v, want a retrying failure for attempt 1", results[0])
	}
	if results[1].Retrying || results[1].Attempt != 2 || results[1].ErrorMessage != "" {
		t.Errorf("results[1] = %+v, want the successful attempt 2", results[1])
	}

	// Ordering on the wire: start(1), result(1), start(2), progress(2)...,
	// result(2). No progress may appear before start(2) or after result(2).
	var lifecycle []string
	for _, ev := range events {
		switch e := ev.(type) {
		case agentcore.CompactionStartEvent:
			lifecycle = append(lifecycle, "start"+intsToStrings([]int{e.Attempt})[0])
		case agentcore.CompactionProgressEvent:
			lifecycle = append(lifecycle, "progress"+intsToStrings([]int{e.Attempt})[0])
		case agentcore.CompactionEvent:
			lifecycle = append(lifecycle, "result"+intsToStrings([]int{e.Attempt})[0])
		}
	}
	wantLifecycle := "start1,result1,start2,progress2,progress2,result2"
	if got := strings.Join(lifecycle, ","); got != wantLifecycle {
		t.Errorf("lifecycle = %s, want %s", got, wantLifecycle)
	}
}

// intsToStrings renders an int slice for readable failure messages.
func intsToStrings(ns []int) []string {
	out := make([]string, len(ns))
	for i, n := range ns {
		out[i] = strconv.Itoa(n)
	}
	return out
}

// TestDoneOnlySummarizerEmitsNoProgress proves the compatibility rule at the
// loop level: a summarizer that only returns a finished message (the shape
// every pre-existing fake uses) produces zero CompactionProgressEvents and the
// compaction still succeeds.
func TestDoneOnlySummarizerEmitsNoProgress(t *testing.T) {
	main := scriptedStream([]agentcore.AssistantMessage{
		{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn, Content: agentcore.ContentList{agentcore.NewTextContent("ok")}},
	})
	cfg := newRunCfg(main)
	cfg.SummaryStream = summaryStream("## Goal\ndone-only summary")
	cfg.ContextWindow = 4096
	cfg.Compaction = compaction.CompactionSettings{Enabled: true, ReserveTokens: 500, KeepRecentTokens: 100}
	agentCtx := &agentcore.AgentContext{Messages: bigUserMessages(12, 3200)}

	events := collectEvents(t, agentLoop(context.Background(), agentCtx, cfg))

	if got := progressEventsOf(events); len(got) != 0 {
		t.Fatalf("progress events = %d, want 0 for a done-only summarizer: %+v", len(got), got)
	}
	var result *agentcore.CompactionEvent
	for _, ev := range events {
		if ce, ok := ev.(agentcore.CompactionEvent); ok {
			result = &ce
		}
	}
	if result == nil {
		t.Fatal("expected a CompactionEvent")
	}
	if result.ErrorMessage != "" || !strings.Contains(result.Summary, "done-only summary") {
		t.Errorf("CompactionEvent = %+v, want the successful done-only summary", *result)
	}
}

// TestManualCompactionProgressAndLegacyCompact proves the manual seam:
// CompactContextWithProgress forwards snapshots stamped Attempt 1 and returns
// the same result CompactContext does, while CompactContext itself emits
// nothing (it has no callback).
func TestManualCompactionProgressAndLegacyCompact(t *testing.T) {
	streamFor := func() provider.StreamFn {
		return cumulativeSummaryStream(
			[]string{"manual ", "reasoning"},
			[]string{"## Goal\n", "manual summary"},
			"## Goal\nmanual summary",
		)
	}
	t.Run("with progress", func(t *testing.T) {
		cfg := manualCompactCfg(streamFor())
		msgs := bigUserMessages(12, 3200)
		var got []agentcore.CompactionProgressEvent
		res, err := CompactContextWithProgress(context.Background(), msgs, &cfg, "manual",
			func(ev agentcore.CompactionProgressEvent) { got = append(got, ev) })
		if err != nil {
			t.Fatalf("CompactContextWithProgress: %v", err)
		}
		if res == nil || res.NoOp {
			t.Fatalf("result = %+v, want a real compaction", res)
		}
		if !strings.Contains(res.Event.Summary, "manual summary") {
			t.Errorf("result summary = %q, want the summarizer text", res.Event.Summary)
		}
		if res.Event.Reason != "manual" {
			t.Errorf("result reason = %q, want manual", res.Event.Reason)
		}
		if len(got) != 4 {
			t.Fatalf("progress events = %d, want 4: %+v", len(got), got)
		}
		for i, ev := range got {
			if ev.Attempt != 1 {
				t.Errorf("event[%d].Attempt = %d, want 1", i, ev.Attempt)
			}
		}
		if got[0].Thinking != "manual " || got[0].Text != "" {
			t.Errorf("event[0] = (%q, %q), want (manual , \"\")", got[0].Thinking, got[0].Text)
		}
		last := got[len(got)-1]
		if last.Thinking != "manual reasoning" || last.Text != "## Goal\nmanual summary" {
			t.Errorf("last event = (%q, %q), want the full cumulative snapshot", last.Thinking, last.Text)
		}
		if len(last.Content) != 2 {
			t.Errorf("last event Content = %d blocks, want 2", len(last.Content))
		}
	})

	t.Run("legacy CompactContext still works and matches", func(t *testing.T) {
		cfgA := manualCompactCfg(streamFor())
		cfgB := manualCompactCfg(streamFor())
		msgsA := bigUserMessages(12, 3200)
		msgsB := bigUserMessages(12, 3200)

		legacy, err := CompactContext(context.Background(), msgsA, &cfgA, "manual")
		if err != nil {
			t.Fatalf("CompactContext: %v", err)
		}
		streamed, err := CompactContextWithProgress(context.Background(), msgsB, &cfgB, "manual", nil)
		if err != nil {
			t.Fatalf("CompactContextWithProgress(nil): %v", err)
		}
		if legacy.NoOp || streamed.NoOp {
			t.Fatalf("NoOp: legacy=%v streamed=%v", legacy.NoOp, streamed.NoOp)
		}
		if legacy.Event.Summary != streamed.Event.Summary {
			t.Errorf("Summary = %q, want %q", streamed.Event.Summary, legacy.Event.Summary)
		}
		if legacy.Event.TokensBefore != streamed.Event.TokensBefore || legacy.Event.TokensAfter != streamed.Event.TokensAfter {
			t.Errorf("tokens = %d→%d, want %d→%d",
				streamed.Event.TokensBefore, streamed.Event.TokensAfter, legacy.Event.TokensBefore, legacy.Event.TokensAfter)
		}
		if len(legacy.Messages) != len(streamed.Messages) {
			t.Errorf("messages = %d, want %d", len(streamed.Messages), len(legacy.Messages))
		}
	})
}

// TestRebuildProgressOnlyOnFallback proves RebuildFromCheckpointWithProgress
// streams only when it falls back to the model (no checkpoint) and stays silent
// when a persisted checkpoint is loaded; the legacy RebuildFromCheckpoint is
// unaffected.
func TestRebuildProgressOnlyOnFallback(t *testing.T) {
	t.Run("fallback streams attempt 1", func(t *testing.T) {
		cfg := manualCompactCfg(cumulativeSummaryStream(
			[]string{"rebuild ", "reasoning"},
			[]string{"## Goal\n", "fallback summary"},
			"## Goal\nfallback summary",
		))
		msgs := bigUserMessages(12, 3200)
		var got []agentcore.CompactionProgressEvent
		res, err := RebuildFromCheckpointWithProgress(context.Background(), msgs,
			"independent-fallback-session", t.TempDir(), &cfg, nil,
			func(ev agentcore.CompactionProgressEvent) { got = append(got, ev) })
		if err != nil {
			t.Fatalf("RebuildFromCheckpointWithProgress: %v", err)
		}
		if res.FromCheckpoint {
			t.Fatal("expected the no-checkpoint fallback")
		}
		if len(got) != 4 {
			t.Fatalf("progress events = %d, want 4: %+v", len(got), got)
		}
		for i, ev := range got {
			if ev.Attempt != 1 {
				t.Errorf("event[%d].Attempt = %d, want 1", i, ev.Attempt)
			}
		}
		if got[0].Thinking != "rebuild " || got[len(got)-1].Text != "## Goal\nfallback summary" {
			t.Errorf("snapshots = first %q … last %q", got[0].Thinking, got[len(got)-1].Text)
		}
		if len(res.Messages) == 0 {
			t.Fatal("rebuild produced no messages")
		}
		head, ok := res.Messages[0].(agentcore.CompactionMessage)
		if !ok || !strings.Contains(head.Summary, "fallback summary") {
			t.Errorf("rebuilt head = %#v, want the fallback summary", res.Messages[0])
		}
	})

	t.Run("checkpoint path emits nothing", func(t *testing.T) {
		root := t.TempDir()
		const sessionID = "independent-checkpoint-session"
		if err := WriteCheckpoint(sessionID, root, Checkpoint{
			Watermark: 2, Summary: "## Goal\nfrom checkpoint", CreatedAt: time.Now().UTC(), CoveredMessages: 2,
		}); err != nil {
			t.Fatalf("WriteCheckpoint: %v", err)
		}
		cfg := manualCompactCfg(cumulativeSummaryStream([]string{"unused"}, []string{"unused"}, "unused"))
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
			t.Fatalf("progress callbacks = %d, want 0 for a checkpoint rebuild", calls)
		}
		head, ok := res.Messages[0].(agentcore.CompactionMessage)
		if !ok || !strings.Contains(head.Summary, "from checkpoint") {
			t.Errorf("rebuilt head = %#v, want the checkpoint summary", res.Messages[0])
		}
		// The legacy wrapper still loads the same checkpoint with no progress seam.
		legacy, err := RebuildFromCheckpoint(context.Background(), msgs, sessionID, root, &cfg, nil)
		if err != nil {
			t.Fatalf("RebuildFromCheckpoint: %v", err)
		}
		if !legacy.FromCheckpoint || len(legacy.Messages) != len(res.Messages) {
			t.Errorf("legacy rebuild = %+v, want the same checkpoint result", legacy)
		}
	})
}

// TestHeadlessStreamJSONEmitsCompactionProgress drives a real headless
// stream-json run through RunHeadless and asserts the compaction_progress lines
// carry type/attempt/thinking/text, sit between compaction_start and
// compaction, and that a done-only summarizer emits no such line.
func TestHeadlessStreamJSONEmitsCompactionProgress(t *testing.T) {
	run := func(t *testing.T, summary provider.StreamFn) []map[string]any {
		t.Helper()
		main := scriptedStream([]agentcore.AssistantMessage{
			{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn, Content: agentcore.ContentList{agentcore.NewTextContent("reply")}},
		})
		cfg := newRunCfg(main)
		cfg.SummaryStream = summary
		cfg.ContextWindow = 4096
		cfg.Compaction = compaction.CompactionSettings{Enabled: true, ReserveTokens: 500, KeepRecentTokens: 100}
		agentCtx := &agentcore.AgentContext{Messages: bigUserMessages(12, 3200)}
		var out bytes.Buffer
		if err := RunHeadless(context.Background(), agentCtx, HeadlessConfig{Run: cfg, Mode: StreamJSONMode, Out: &out}); err != nil {
			t.Fatalf("RunHeadless stream-json: %v", err)
		}
		var envs []map[string]any
		sc := bufio.NewScanner(&out)
		for sc.Scan() {
			line := bytes.TrimSpace(sc.Bytes())
			if len(line) == 0 {
				continue
			}
			var env map[string]any
			if err := json.Unmarshal(line, &env); err != nil {
				t.Fatalf("stream-json line is not valid JSON: %q (%v)", line, err)
			}
			envs = append(envs, env)
		}
		if err := sc.Err(); err != nil {
			t.Fatalf("scan stream-json: %v", err)
		}
		return envs
	}

	t.Run("streaming summarizer", func(t *testing.T) {
		envs := run(t, cumulativeSummaryStream(
			[]string{"think", "ing"},
			[]string{"## Goal\n", "headless summary"},
			"## Goal\nheadless summary",
		))
		var types []string
		var progressEnvs []map[string]any
		startAt, progressAt, compactionAt := -1, -1, -1
		for i, env := range envs {
			typ, _ := env["type"].(string)
			types = append(types, typ)
			switch typ {
			case agentcore.EventCompactionStart:
				if startAt < 0 {
					startAt = i
				}
			case agentcore.EventCompactionProgress:
				progressEnvs = append(progressEnvs, env)
				if progressAt < 0 {
					progressAt = i
				}
			case agentcore.EventCompaction:
				if compactionAt < 0 {
					compactionAt = i
				}
			}
		}
		if len(progressEnvs) != 4 {
			t.Fatalf("compaction_progress lines = %d, want 4 (types=%v)", len(progressEnvs), types)
		}
		if !(startAt >= 0 && startAt < progressAt && progressAt < compactionAt) {
			t.Errorf("ordering start@%d progress@%d compaction@%d, want start < progress < compaction", startAt, progressAt, compactionAt)
		}
		first, last := progressEnvs[0], progressEnvs[len(progressEnvs)-1]
		if first["type"] != agentcore.EventCompactionProgress {
			t.Errorf("first line type = %v", first["type"])
		}
		if got, _ := first["attempt"].(float64); got != 1 {
			t.Errorf("first attempt = %v, want 1", first["attempt"])
		}
		if first["thinking"] != "think" {
			t.Errorf("first thinking = %v, want think", first["thinking"])
		}
		if _, hasText := first["text"]; hasText {
			t.Errorf("thinking-only line must omit text, got %v", first["text"])
		}
		if last["thinking"] != "thinking" {
			t.Errorf("last thinking = %v, want thinking", last["thinking"])
		}
		if last["text"] != "## Goal\nheadless summary" {
			t.Errorf("last text = %v, want the full cumulative summary", last["text"])
		}
	})

	t.Run("done-only summarizer emits no compaction_progress", func(t *testing.T) {
		envs := run(t, summaryStream("## Goal\ndone only"))
		for _, env := range envs {
			if env["type"] == agentcore.EventCompactionProgress {
				t.Fatalf("unexpected compaction_progress line for a done-only summarizer: %+v", env)
			}
		}
	})
}
