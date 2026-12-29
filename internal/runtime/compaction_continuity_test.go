package runtime

// This file implements the runtime-level regression tests for the compaction
// continuity spec (P0-B/P0-C/P0-E): persist-before-compact ordering and failure
// aborts, cut-vs-persisted refusal, permanent truncated-summary handling, the
// durable task anchor end to end through the loop, manual/rebuild seam parity,
// and the anchor-aware SummarizedCount/KeptCount accounting.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/compaction"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/session"
)

// continuitySettings is the small-window compaction configuration shared by the
// continuity tests: a handful of fat messages crosses the trigger while a short
// tail stays verbatim.
func continuitySettings() compaction.CompactionSettings {
	return compaction.CompactionSettings{Enabled: true, ReserveTokens: 500, KeepRecentTokens: 100}
}

func hasCompactionCheckpoint(msgs []agentcore.Message) bool {
	for _, m := range msgs {
		if _, ok := m.(agentcore.CompactionMessage); ok {
			return true
		}
	}
	return false
}

func countCarryForwardAnchors(msgs []agentcore.Message) int {
	n := 0
	for _, m := range msgs {
		if u, ok := m.(agentcore.UserMessage); ok && u.IsCompactionCarryForward() {
			n++
		}
	}
	return n
}

func TestAutoCompactionBeforeCompactionHookOrderAndPersistence(t *testing.T) {
	t.Run("persists once before summarizing", func(t *testing.T) {
		var order []string
		var hookMsgsLen int
		main := scriptedStream([]agentcore.AssistantMessage{
			{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn, Content: agentcore.ContentList{agentcore.NewTextContent("ok")}},
		})
		cfg := newRunCfg(main)
		base := summaryStream("## Goal\ncompacted")
		cfg.SummaryStream = func(ctx context.Context, model string, llm provider.LlmContext, sc provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
			order = append(order, "summarize")
			return base(ctx, model, llm, sc)
		}
		cfg.ContextWindow = 4096
		cfg.Compaction = continuitySettings()
		cfg.BeforeCompaction = func(_ context.Context, msgs agentcore.MessageList) (int, error) {
			order = append(order, "before")
			hookMsgsLen = len(msgs)
			return len(msgs), nil
		}
		agentCtx := &agentcore.AgentContext{Messages: bigUserMessages(12, 3200)}
		beforeLen := len(agentCtx.Messages)

		events := collectEvents(t, agentLoop(context.Background(), agentCtx, cfg))
		ce := findCompaction(events)
		if ce == nil {
			t.Fatal("expected a successful CompactionEvent")
		}
		if ce.ErrorMessage != "" {
			t.Fatalf("compaction error = %q, want success", ce.ErrorMessage)
		}
		if len(order) != 2 || order[0] != "before" || order[1] != "summarize" {
			t.Fatalf("order = %v, want [before summarize]", order)
		}
		if hookMsgsLen != beforeLen+1 {
			t.Errorf("hook received %d messages, want %d (the original list plus the turn's assistant reply)", hookMsgsLen, beforeLen+1)
		}
	})

	t.Run("persistence error aborts permanently before summarizing", func(t *testing.T) {
		persistErr := errors.New("boom: disk full")
		summaryCalls := 0
		main := scriptedStream([]agentcore.AssistantMessage{
			{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn, Content: agentcore.ContentList{agentcore.NewTextContent("ok")}},
		})
		cfg := newRunCfg(main)
		cfg.SummaryStream = func(ctx context.Context, model string, llm provider.LlmContext, sc provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
			summaryCalls++
			return summaryStream("unused")(ctx, model, llm, sc)
		}
		cfg.ContextWindow = 4096
		cfg.Compaction = continuitySettings()
		cfg.SessionID = "sess-cont-hook-fail"
		cfg.MemoryRoot = t.TempDir()
		cfg.BeforeCompaction = func(context.Context, agentcore.MessageList) (int, error) {
			return 0, persistErr
		}
		agentCtx := &agentcore.AgentContext{Messages: bigUserMessages(12, 3200)}
		before := append(agentcore.MessageList(nil), agentCtx.Messages...)

		events := collectEvents(t, agentLoop(context.Background(), agentCtx, cfg))
		if summaryCalls != 0 {
			t.Fatalf("summarizer called %d times after a persistence failure, want 0", summaryCalls)
		}
		var starts []int
		var compactions []agentcore.CompactionEvent
		for _, ev := range events {
			switch e := ev.(type) {
			case agentcore.CompactionStartEvent:
				starts = append(starts, e.Attempt)
			case agentcore.CompactionEvent:
				compactions = append(compactions, e)
			}
		}
		if len(starts) != 1 || starts[0] != 1 {
			t.Errorf("CompactionStart attempts = %v, want [1]", starts)
		}
		if len(compactions) != 1 {
			t.Fatalf("compaction events = %d, want exactly one permanent failure: %+v", len(compactions), compactions)
		}
		ce := compactions[0]
		if ce.Retrying {
			t.Error("a persistence failure must be permanent (Retrying=false)")
		}
		if !strings.Contains(ce.ErrorMessage, "persist before compaction") || !strings.Contains(ce.ErrorMessage, persistErr.Error()) {
			t.Errorf("error = %q, want the wrapped persistence failure", ce.ErrorMessage)
		}
		if len(agentCtx.Messages) != len(before)+1 {
			t.Errorf("context length = %d, want %d (unchanged except the turn reply)", len(agentCtx.Messages), len(before)+1)
		}
		if hasCompactionCheckpoint(agentCtx.Messages) {
			t.Error("a failed pre-compaction persist installed a checkpoint")
		}
		if _, ok, err := LoadCheckpoint(cfg.SessionID, cfg.MemoryRoot); err != nil || ok {
			t.Errorf("checkpoint written after aborted compaction: ok=%v err=%v", ok, err)
		}
	})
}

func TestAutoCompactionRefusesCutBeyondPersisted(t *testing.T) {
	summaryCalls := 0
	main := scriptedStream([]agentcore.AssistantMessage{
		{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn, Content: agentcore.ContentList{agentcore.NewTextContent("ok")}},
	})
	cfg := newRunCfg(main)
	cfg.SummaryStream = func(ctx context.Context, model string, llm provider.LlmContext, sc provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		summaryCalls++
		return summaryStream("## Goal\ncompacted")(ctx, model, llm, sc)
	}
	cfg.ContextWindow = 4096
	cfg.Compaction = continuitySettings()
	cfg.SessionID = "sess-cont-cut"
	cfg.MemoryRoot = t.TempDir()
	cfg.BeforeCompaction = func(context.Context, agentcore.MessageList) (int, error) {
		return 1, nil // claims only the first message is durable
	}
	agentCtx := &agentcore.AgentContext{Messages: bigUserMessages(12, 3200)}
	before := append(agentcore.MessageList(nil), agentCtx.Messages...)

	events := collectEvents(t, agentLoop(context.Background(), agentCtx, cfg))
	if summaryCalls != 1 {
		t.Fatalf("summarizer calls = %d, want 1 (summary computed, then cut refused)", summaryCalls)
	}
	ce := findCompaction(events)
	if ce == nil {
		t.Fatal("expected a CompactionEvent")
	}
	if ce.Retrying {
		t.Error("a cut past the persisted boundary must fail permanently")
	}
	if !strings.Contains(ce.ErrorMessage, session.ErrCompactionCutUnsaved.Error()) || !strings.Contains(ce.ErrorMessage, "exceeds persisted") {
		t.Errorf("error = %q, want the cut-unsaved diagnostic", ce.ErrorMessage)
	}
	if len(agentCtx.Messages) != len(before)+1 {
		t.Errorf("context length = %d, want %d (checkpoint not installed)", len(agentCtx.Messages), len(before)+1)
	}
	if hasCompactionCheckpoint(agentCtx.Messages) {
		t.Error("a refused cut installed a checkpoint")
	}
	if _, ok, err := LoadCheckpoint(cfg.SessionID, cfg.MemoryRoot); err != nil || ok {
		t.Errorf("checkpoint written after cut refusal: ok=%v err=%v", ok, err)
	}
}

func TestAutoCompactionStopsOnSummaryTruncated(t *testing.T) {
	summaryCalls := 0
	main := scriptedStream([]agentcore.AssistantMessage{
		{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn, Content: agentcore.ContentList{agentcore.NewTextContent("ok")}},
	})
	cfg := newRunCfg(main)
	cfg.SummaryStream = func(ctx context.Context, _ string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		summaryCalls++
		msg := agentcore.AssistantMessage{
			RoleField:  agentcore.RoleAssistant,
			StopReason: agentcore.StopReasonLength,
			Content:    agentcore.ContentList{agentcore.NewTextContent("## Goal\npartial")},
		}
		s := provider.NewAssistantMessageEventStream(1)
		go func() { _ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg}); s.Close() }()
		return s, nil
	}
	// A comfortable window so the strict retry's larger fixed prompt still has
	// room for the transcript; the fat history is far past the trigger.
	cfg.ContextWindow = 8000
	cfg.Compaction = continuitySettings()
	cfg.SessionID = "sess-cont-trunc"
	cfg.MemoryRoot = t.TempDir()
	agentCtx := &agentcore.AgentContext{Messages: bigUserMessages(80, 3200)}
	before := append(agentcore.MessageList(nil), agentCtx.Messages...)

	events := collectEvents(t, agentLoop(context.Background(), agentCtx, cfg))
	// One initial attempt plus the single strict retry inside Compact.
	if summaryCalls != 2 {
		t.Fatalf("summarizer calls = %d, want 2 (initial + one strict retry)", summaryCalls)
	}
	var compactions []agentcore.CompactionEvent
	for _, ev := range events {
		if ce, ok := ev.(agentcore.CompactionEvent); ok {
			compactions = append(compactions, ce)
		}
	}
	if len(compactions) != 1 {
		t.Fatalf("compaction events = %d, want exactly one permanent failure: %+v", len(compactions), compactions)
	}
	ce := compactions[0]
	if ce.Retrying {
		t.Error("a truncated summary after the strict retry must be permanent")
	}
	if !strings.Contains(ce.ErrorMessage, "output limit") && !strings.Contains(ce.ErrorMessage, "exceeded budget") {
		t.Errorf("error = %q, want the truncation diagnostic", ce.ErrorMessage)
	}
	if len(agentCtx.Messages) != len(before)+1 || hasCompactionCheckpoint(agentCtx.Messages) {
		t.Errorf("truncated compaction installed a checkpoint: %d messages", len(agentCtx.Messages))
	}
	if _, ok, err := LoadCheckpoint(cfg.SessionID, cfg.MemoryRoot); err != nil || ok {
		t.Errorf("checkpoint written after truncated summary: ok=%v err=%v", ok, err)
	}
}

// TestAutoCompactionAnchorEndToEnd drives the real loop over the faux provider
// for 60 tool turns and asserts that once a compaction fires every later request
// carries both the checkpoint and the durable task anchor, with at most one
// carry-forward anchor after repeated re-compactions.
func TestAutoCompactionAnchorEndToEnd(t *testing.T) {
	const toolTurns = 60
	bigTool := execTool{
		name:   "bigecho",
		schema: `{"type":"object"}`,
		run: func(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
			return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(strings.Repeat("r", 220))}}, nil
		},
	}
	turns := make([]fauxTurn, 0, toolTurns+1)
	for i := 0; i < toolTurns; i++ {
		turns = append(turns, toolCallTurn(fmt.Sprintf("call-%d", i), "bigecho", `{}`))
	}
	turns = append(turns, textTurn("finished"))
	p := &fauxProvider{
		name:   "faux",
		models: []provider.Model{{Provider: "faux", ID: "faux"}},
		turns:  turns,
	}
	cfg := newFauxRunCfg(p, bigTool)
	cfg.SummaryStream = summaryStream("## Goal\nloop checkpoint")
	cfg.ContextWindow = 4096
	cfg.Compaction = continuitySettings()
	var preLenByAttempt []int
	cfg.BeforeCompaction = func(_ context.Context, msgs agentcore.MessageList) (int, error) {
		preLenByAttempt = append(preLenByAttempt, len(msgs))
		return len(msgs), nil
	}
	// A real user request at the start; the retained assistant-only tail has no
	// anchorable user, so compaction must carry this request forward.
	msgs := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("TASK_ANCHOR_KEEP")}},
	}
	for i := 0; i < 8; i++ {
		msgs = append(msgs, agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant,
			Content: agentcore.ContentList{agentcore.NewTextContent(strings.Repeat("a", 1600))}})
	}
	agentCtx := &agentcore.AgentContext{Messages: msgs}

	events := collectEvents(t, agentLoop(context.Background(), agentCtx, cfg))
	successes := 0
	for _, ev := range events {
		ce, ok := ev.(agentcore.CompactionEvent)
		if !ok || ce.ErrorMessage != "" || ce.Retrying {
			continue
		}
		if successes >= len(preLenByAttempt) {
			t.Fatalf("successful compaction %d has no matching BeforeCompaction record", successes+1)
		}
		preLen := preLenByAttempt[successes]
		successes++
		// The accounting counts the raw cut point and retained tail only; the
		// carry-forward anchor is not a retained original message. The two counts
		// must partition the exact pre-compaction context length.
		if ce.SummarizedCount <= 0 || ce.SummarizedCount > preLen {
			t.Errorf("successful auto-compaction summarized %d of %d messages, want 0 < summarized <= preLen", ce.SummarizedCount, preLen)
		}
		if want := preLen - ce.SummarizedCount; ce.KeptCount != want {
			t.Errorf("auto-compaction kept %d messages, want %d (preLen %d - summarized %d)", ce.KeptCount, want, preLen, ce.SummarizedCount)
		}
	}
	if successes == 0 {
		t.Fatal("expected at least one successful compaction during the 60-tool-turn run")
	}
	if successes != len(preLenByAttempt) {
		t.Errorf("successful compactions = %d, BeforeCompaction calls = %d, want one per attempt", successes, len(preLenByAttempt))
	}
	if p.callCount() != toolTurns+1 {
		t.Fatalf("provider calls = %d, want %d", p.callCount(), toolTurns+1)
	}
	postCompaction := 0
	for i := 0; i < p.callCount(); i++ {
		req := p.requestAt(i)
		msgs := req.Context.Messages
		if !hasCompactionCheckpoint(msgs) {
			if postCompaction > 0 {
				t.Errorf("request %d lost the compaction checkpoint", i)
			}
			continue
		}
		postCompaction++
		if !compaction.HasAnchorableUser(msgs) {
			t.Errorf("request %d has a checkpoint but no anchorable user", i)
		}
		if got := countCarryForwardAnchors(msgs); got > 1 {
			t.Errorf("request %d carries %d carry-forward anchors, want at most 1", i, got)
		}
		found := false
		for _, m := range msgs {
			if u, ok := m.(agentcore.UserMessage); ok && strings.Contains(agentcore.ContentToText(u.Content), "TASK_ANCHOR_KEEP") {
				found = true
			}
		}
		if !found {
			t.Errorf("request %d does not carry the original user request", i)
		}
	}
	if postCompaction == 0 {
		t.Fatal("no post-compaction request was observed")
	}
}

func TestCompactContextBeforeCompactionAndCounting(t *testing.T) {
	t.Run("hook error aborts before summarizing and writes no checkpoint", func(t *testing.T) {
		summaryCalls := 0
		cfg := manualCompactCfg(func(ctx context.Context, model string, llm provider.LlmContext, sc provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
			summaryCalls++
			return summaryStream("unused")(ctx, model, llm, sc)
		})
		cfg.SessionID = "sess-manual-hook"
		cfg.MemoryRoot = t.TempDir()
		cfg.BeforeCompaction = func(context.Context, agentcore.MessageList) (int, error) {
			return 0, errors.New("persist boom")
		}
		msgs := bigUserMessages(12, 3200)
		res, err := CompactContext(context.Background(), msgs, &cfg, "manual")
		if err == nil || !strings.Contains(err.Error(), "persist boom") {
			t.Fatalf("error = %v, want the persistence failure", err)
		}
		if res != nil {
			t.Fatalf("result = %+v, want nil on failure", res)
		}
		if summaryCalls != 0 {
			t.Errorf("summarizer called %d times, want 0", summaryCalls)
		}
		if _, ok, _ := LoadCheckpoint(cfg.SessionID, cfg.MemoryRoot); ok {
			t.Error("checkpoint written despite the persistence failure")
		}
	})

	t.Run("cut beyond persisted is refused", func(t *testing.T) {
		cfg := manualCompactCfg(summaryStream("## Goal\nmanual"))
		cfg.SessionID = "sess-manual-cut"
		cfg.MemoryRoot = t.TempDir()
		cfg.BeforeCompaction = func(context.Context, agentcore.MessageList) (int, error) { return 1, nil }
		msgs := bigUserMessages(12, 3200)
		_, err := CompactContext(context.Background(), msgs, &cfg, "manual")
		if !errors.Is(err, session.ErrCompactionCutUnsaved) {
			t.Fatalf("error = %v, want ErrCompactionCutUnsaved", err)
		}
		if _, ok, _ := LoadCheckpoint(cfg.SessionID, cfg.MemoryRoot); ok {
			t.Error("checkpoint written despite the cut refusal")
		}
	})

	t.Run("carry-forward anchor is not counted as kept original messages", func(t *testing.T) {
		cfg := manualCompactCfg(summaryStream("## Goal\nshort"))
		cfg.SessionID = "sess-manual-anchor"
		cfg.MemoryRoot = t.TempDir()
		msgs := agentcore.MessageList{
			agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("current task")}},
		}
		for i := 0; i < 8; i++ {
			msgs = append(msgs, agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant,
				Content: agentcore.ContentList{agentcore.NewTextContent(strings.Repeat("a", 1600))}})
		}
		res, err := CompactContext(context.Background(), msgs, &cfg, "manual")
		if err != nil {
			t.Fatalf("CompactContext: %v", err)
		}
		if res.NoOp || res.Result == nil {
			t.Fatalf("result = %+v, want an applied compaction", res)
		}
		anchorAt := -1
		for i, m := range res.Messages {
			if u, ok := m.(agentcore.UserMessage); ok && u.IsCompactionCarryForward() {
				anchorAt = i
			}
		}
		if anchorAt != 1 {
			t.Fatalf("carry-forward anchor at index %d, want 1: %+v", anchorAt, res.Messages)
		}
		if res.Event.SummarizedCount != res.Result.FirstKeptIndex {
			t.Errorf("SummarizedCount = %d, want FirstKeptIndex %d", res.Event.SummarizedCount, res.Result.FirstKeptIndex)
		}
		wantKept := len(msgs) - res.Result.FirstKeptIndex
		if res.Event.KeptCount != wantKept {
			t.Errorf("KeptCount = %d, want %d (anchor excluded)", res.Event.KeptCount, wantKept)
		}
		if len(res.Messages) != 1+1+wantKept {
			t.Errorf("rebuilt length = %d, want 1 checkpoint + 1 anchor + %d kept", len(res.Messages), wantKept)
		}
	})
}

func TestRebuildFromCheckpoint_AnchorRules(t *testing.T) {
	t.Run("leading checkpoint ignores stale watermark and keeps one anchor", func(t *testing.T) {
		root := t.TempDir()
		const sessionID = "sess-leading"
		cp := Checkpoint{Watermark: 99, Summary: "## Goal\nold checkpoint", CreatedAt: time.Now().UTC()}
		if err := WriteCheckpoint(sessionID, root, cp); err != nil {
			t.Fatalf("WriteCheckpoint: %v", err)
		}
		anchor := agentcore.UserMessage{RoleField: agentcore.RoleUser,
			Content: agentcore.ContentList{agentcore.NewTextContent("the task")},
			Origin:  agentcore.UserMessageOriginCompactionCarryForward}
		msgs := agentcore.MessageList{
			agentcore.CompactionMessage{RoleField: agentcore.RoleCompaction, Summary: "old checkpoint", CoveredMessages: 10},
			anchor,
			agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("tail reply")}},
		}
		cfg := newRunCfg(nil)
		res, err := RebuildFromCheckpoint(context.Background(), msgs, sessionID, root, &cfg, nil)
		if err != nil {
			t.Fatalf("RebuildFromCheckpoint: %v", err)
		}
		if res.Watermark != 1 || res.SummarizedCount != 1 || res.KeptCount != 2 {
			t.Fatalf("counts = watermark %d summarized %d kept %d, want 1/1/2", res.Watermark, res.SummarizedCount, res.KeptCount)
		}
		if len(res.Messages) != 3 {
			t.Fatalf("rebuilt length = %d, want 3 (checkpoint + anchor + tail)", len(res.Messages))
		}
		if got := countCarryForwardAnchors(res.Messages); got != 1 {
			t.Errorf("carry-forward anchors = %d, want 1", got)
		}
	})

	t.Run("legacy verbatim fallback supplies an anchor", func(t *testing.T) {
		root := t.TempDir()
		const sessionID = "sess-verbatim"
		cp := Checkpoint{
			Watermark:       2,
			Summary:         "## Goal\nold summary",
			CreatedAt:       time.Now().UTC(),
			CoveredMessages: 2,
			UserInstructions: &agentcore.UserInstructionBlock{
				Verbatim: []string{"first request", "last request"},
			},
		}
		if err := WriteCheckpoint(sessionID, root, cp); err != nil {
			t.Fatalf("WriteCheckpoint: %v", err)
		}
		msgs := agentcore.MessageList{
			agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("a")}},
			agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("b")}},
			agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("c")}},
		}
		cfg := newRunCfg(nil)
		res, err := RebuildFromCheckpoint(context.Background(), msgs, sessionID, root, &cfg, nil)
		if err != nil {
			t.Fatalf("RebuildFromCheckpoint: %v", err)
		}
		if res.SummarizedCount != 2 || res.KeptCount != 1 {
			t.Fatalf("summarized/kept = %d/%d, want 2/1", res.SummarizedCount, res.KeptCount)
		}
		if len(res.Messages) != 3 {
			t.Fatalf("rebuilt length = %d, want 3 (checkpoint + anchor + tail)", len(res.Messages))
		}
		u, ok := res.Messages[1].(agentcore.UserMessage)
		if !ok || !u.IsCompactionCarryForward() || agentcore.ContentToText(u.Content) != "last request" {
			t.Fatalf("anchor = %#v, want the last verbatim request", res.Messages[1])
		}
	})

	t.Run("tail user suppresses the anchor", func(t *testing.T) {
		root := t.TempDir()
		const sessionID = "sess-tail-user"
		cp := Checkpoint{Watermark: 2, Summary: "## Goal\ns", CreatedAt: time.Now().UTC(), CoveredMessages: 2}
		if err := WriteCheckpoint(sessionID, root, cp); err != nil {
			t.Fatalf("WriteCheckpoint: %v", err)
		}
		msgs := agentcore.MessageList{
			textUser("old"), agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("a")}},
			textUser("kept request"),
		}
		cfg := newRunCfg(nil)
		res, err := RebuildFromCheckpoint(context.Background(), msgs, sessionID, root, &cfg, nil)
		if err != nil {
			t.Fatalf("RebuildFromCheckpoint: %v", err)
		}
		if len(res.Messages) != 2 {
			t.Fatalf("rebuilt length = %d, want 2 (checkpoint + kept user)", len(res.Messages))
		}
		if got := countCarryForwardAnchors(res.Messages); got != 0 {
			t.Errorf("carry-forward anchors = %d, want 0 when the tail already has a user", got)
		}
	})
}

func TestRebuildFallbackBeforeCompactionSeam(t *testing.T) {
	root := t.TempDir()
	msgs := bigUserMessages(12, 3200)
	cfg := newRunCfg(scriptedStream(nil))
	summaryCalls := 0
	cfg.SummaryStream = func(ctx context.Context, model string, llm provider.LlmContext, sc provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		summaryCalls++
		return summaryStream("## Goal\nx")(ctx, model, llm, sc)
	}
	cfg.ContextWindow = 4096
	cfg.Compaction = continuitySettings()
	cfg.BeforeCompaction = func(context.Context, agentcore.MessageList) (int, error) {
		return 0, errors.New("fallback persist boom")
	}
	if _, err := RebuildFromCheckpoint(context.Background(), msgs, "sess-rebuild-hook", root, &cfg, nil); err == nil || !strings.Contains(err.Error(), "fallback persist boom") {
		t.Fatalf("error = %v, want the persistence failure", err)
	}
	if summaryCalls != 0 {
		t.Errorf("summarizer calls = %d, want 0", summaryCalls)
	}

	cfg.BeforeCompaction = func(context.Context, agentcore.MessageList) (int, error) { return 1, nil }
	if _, err := RebuildFromCheckpoint(context.Background(), msgs, "sess-rebuild-cut", root, &cfg, nil); !errors.Is(err, session.ErrCompactionCutUnsaved) {
		t.Fatalf("error = %v, want ErrCompactionCutUnsaved", err)
	}
}

// TestCompactionContinuityAcrossProviderSwitch compacts on an Anthropic wire
// (with cache usage) and then continues on a Responses wire: the second wire's
// request must carry the checkpoint and the durable anchor, the Anthropic usage
// must include cache tokens, and the tool result ordering must stay intact.
func TestCompactionContinuityAcrossProviderSwitch(t *testing.T) {
	anthropicSSE := "event: message_start\n" +
		"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"claude-test\",\"usage\":{\"input_tokens\":5000,\"cache_creation_input_tokens\":2000,\"cache_read_input_tokens\":1000,\"output_tokens\":1}}}\n\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n" +
		"event: message_stop\n" +
		"data: {\"type\":\"message_stop\"}\n\n"

	anthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, anthropicSSE)
	}))
	defer anthSrv.Close()

	var respBody string
	var respMu sync.Mutex
	respSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		respMu.Lock()
		respBody = string(raw)
		respMu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w,
			"data: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"sequence_number\":1,\"delta\":\"continued\"}\n\n"+
				"data: {\"type\":\"response.completed\",\"sequence_number\":99,\"response\":{\"id\":\"resp_1\",\"model\":\"resp-model\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":\"continued\"}]}],\"usage\":{\"input_tokens\":10,\"output_tokens\":2}}}\n\n")
	}))
	defer respSrv.Close()

	anth := provider.NewAnthropicProvider(anthSrv.URL, []provider.Model{{Provider: "anthropic", ID: "claude-test"}})
	main := provider.StreamFnFromProvider(anth)
	cfg := newRunCfg(main)
	cfg.Stream = main
	cfg.APIKey = "sk-test"
	cfg.Provider = "anthropic"
	cfg.Model = "claude-test"
	cfg.SummaryStream = summaryStream("## Goal\nSUMMARY_TOKEN_ANTHROPIC")
	cfg.ContextWindow = 4096
	cfg.Compaction = continuitySettings()
	cfg.BeforeCompaction = func(_ context.Context, msgs agentcore.MessageList) (int, error) {
		return len(msgs), nil
	}

	// The tail has no user once compaction cuts, so CURRENT_TASK_REQUEST must be
	// carried forward as the durable anchor.
	msgs := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("CURRENT_TASK_REQUEST")}},
	}
	for i := 0; i < 8; i++ {
		msgs = append(msgs, agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant,
			Content: agentcore.ContentList{agentcore.NewTextContent(strings.Repeat("a", 1600))}})
	}
	agentCtx := &agentcore.AgentContext{Messages: msgs}
	events := collectEvents(t, agentLoop(context.Background(), agentCtx, cfg))
	if ce := findCompaction(events); ce == nil || ce.ErrorMessage != "" {
		t.Fatalf("anthropic-wire compaction = %+v, want success", ce)
	}
	if !hasCompactionCheckpoint(agentCtx.Messages) || !compaction.HasAnchorableUser(agentCtx.Messages) {
		t.Fatalf("compacted context missing checkpoint or anchor: %+v", agentCtx.Messages)
	}
	// P1-D: the Anthropic usage must include cache creation + cache read tokens.
	foundUsage := false
	for _, m := range agentCtx.Messages {
		if a, ok := m.(agentcore.AssistantMessage); ok && a.Usage != nil {
			if a.Usage.InputTokens != 8000 {
				t.Errorf("assistant usage input = %d, want 8000 (5000 uncached + 2000 cache create + 1000 cache read)", a.Usage.InputTokens)
			}
			foundUsage = true
		}
	}
	if !foundUsage {
		t.Error("no assistant usage found in the compacted context")
	}

	// Switch wires: continue the same context on Responses.
	resp := provider.NewOpenAIResponsesProvider("openai", respSrv.URL, nil)
	cfg2 := newRunCfg(provider.StreamFnFromProvider(resp))
	cfg2.APIKey = "sk-test"
	cfg2.Provider = "openai"
	cfg2.Model = "resp-model"
	cfg2.ContextWindow = 100000
	cfg2.Compaction = compaction.CompactionSettings{Enabled: false}
	agentCtx.Messages = append(agentCtx.Messages, agentcore.UserMessage{RoleField: agentcore.RoleUser,
		Content: agentcore.ContentList{agentcore.NewTextContent("continue after switch")}})
	collectEvents(t, agentLoop(context.Background(), agentCtx, cfg2))

	respMu.Lock()
	body := respBody
	respMu.Unlock()
	for _, want := range []string{"SUMMARY_TOKEN_ANTHROPIC", "CURRENT_TASK_REQUEST", "continue after switch"} {
		if !strings.Contains(body, want) {
			t.Errorf("responses request after the wire switch lost %q:\n%s", want, body)
		}
	}
}

// TestSubAgentCompactionAnchorsDelegatedPrompt verifies a child run applies its
// own compaction rules: the delegated prompt is the task anchor, and the
// parent's context is never copied into the child.
func TestSubAgentCompactionAnchorsDelegatedPrompt(t *testing.T) {
	const delegated = "DELEGATED_TASK_PROMPT"
	var mu sync.Mutex
	var prompts []string
	mainCalls := 0
	summaryCalls := 0
	main := func(ctx context.Context, _ string, llm provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		mu.Lock()
		prompts = append(prompts, flattenPrompt(llm))
		call := mainCalls
		mainCalls++
		mu.Unlock()
		msg := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn,
			Content: agentcore.ContentList{agentcore.NewTextContent("child done")}}
		if call < 12 {
			msg = agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonToolUse,
				Content: agentcore.ContentList{
					agentcore.NewTextContent(strings.Repeat("a", 1600)),
					agentcore.NewToolCallContent(fmt.Sprintf("c%d", call), "bigecho", json.RawMessage(`{"description":"work"}`)),
				}}
		}
		s := provider.NewAssistantMessageEventStream(1)
		go func() { _ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg}); s.Close() }()
		return s, nil
	}
	bigEcho := execTool{
		name:   "bigecho",
		schema: `{"type":"object"}`,
		run: func(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
			return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("tool output")}}, nil
		},
	}
	reg := agenttool.NewToolRegistry()
	_ = reg.Register(bigEcho)
	cfg := RunConfig{
		LoopConfig: LoopConfig{Model: "child", Stream: main},
		Batch:      agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: reg}},
	}
	baseSummary := summaryStream("## Goal\nchild checkpoint")
	cfg.SummaryStream = func(ctx context.Context, model string, llm provider.LlmContext, sc provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		summaryCalls++
		return baseSummary(ctx, model, llm, sc)
	}
	cfg.Compaction = continuitySettings()
	cfg.ContextWindow = 4096
	cfg.BeforeCompaction = func(_ context.Context, msgs agentcore.MessageList) (int, error) { return len(msgs), nil }

	text, err := RunSubAgentOnce(context.Background(), "child system prompt", delegated, []agentcore.AgentTool{bigEcho}, cfg)
	if err != nil {
		t.Fatalf("RunSubAgentOnce: %v", err)
	}
	if text != "child done" {
		t.Fatalf("child text = %q, want child done", text)
	}
	if summaryCalls == 0 {
		t.Fatal("the child run never compacted; the anchor scenario is not exercised")
	}
	mu.Lock()
	got := append([]string(nil), prompts...)
	mu.Unlock()
	if len(got) < 2 {
		t.Fatalf("child requests = %d, want at least 2", len(got))
	}
	last := got[len(got)-1]
	if !strings.Contains(last, "child checkpoint") || !strings.Contains(last, delegated) {
		t.Errorf("post-compaction child request lost checkpoint or delegated prompt")
	}
	for i, p := range got {
		if strings.Contains(p, "PARENT_ONLY_ANCHOR") {
			t.Errorf("child request %d copied the parent anchor:\n%s", i, p)
		}
	}
}

// flattenPrompt renders the user-visible text of one LlmContext for substring
// assertions over what the model actually received.
func flattenPrompt(llm provider.LlmContext) string {
	var b strings.Builder
	for _, m := range llm.Messages {
		switch msg := m.(type) {
		case agentcore.UserMessage:
			b.WriteString(agentcore.ContentToText(msg.Content))
		case agentcore.CompactionMessage:
			b.WriteString(msg.Text())
		case agentcore.ToolResultMessage:
			b.WriteString(agentcore.ContentToText(msg.Content))
		}
		b.WriteString("\n")
	}
	return b.String()
}

// TestRebuildPrefersLeadingCheckpointOverStaleFile verifies that when the live
// context already starts with a checkpoint, /rebuild keeps that checkpoint's
// summary and instruction ledger instead of overwriting it with a possibly stale
// checkpoint.md (written best-effort and able to lag behind).
func TestRebuildPrefersLeadingCheckpointOverStaleFile(t *testing.T) {
	root := t.TempDir()
	const sessionID = "sess-stale-summary"
	stale := Checkpoint{
		Watermark: 99,
		Summary:   "## Goal\nSTALE_FILE_SUMMARY",
		CreatedAt: time.Now().UTC(),
		UserInstructions: &agentcore.UserInstructionBlock{
			Verbatim: []string{"STALE_VERBATIM"},
		},
	}
	if err := WriteCheckpoint(sessionID, root, stale); err != nil {
		t.Fatalf("WriteCheckpoint: %v", err)
	}
	msgs := agentcore.MessageList{
		agentcore.CompactionMessage{
			RoleField: agentcore.RoleCompaction,
			Summary:   "## Goal\nLIVE_CONTEXT_SUMMARY",
			UserInstructions: &agentcore.UserInstructionBlock{
				Verbatim: []string{"LIVE_VERBATIM"},
			},
			CoveredMessages: 5,
		},
		agentcore.UserMessage{RoleField: agentcore.RoleUser,
			Content: agentcore.ContentList{agentcore.NewTextContent("in-context request")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant,
			Content: agentcore.ContentList{agentcore.NewTextContent("tail")}},
	}
	cfg := newRunCfg(nil)
	res, err := RebuildFromCheckpoint(context.Background(), msgs, sessionID, root, &cfg, nil)
	if err != nil {
		t.Fatalf("RebuildFromCheckpoint: %v", err)
	}
	if res.Watermark != 1 || res.SummarizedCount != 1 || res.KeptCount != 2 {
		t.Fatalf("counts = watermark %d summarized %d kept %d, want 1/1/2", res.Watermark, res.SummarizedCount, res.KeptCount)
	}
	cp, ok := res.Messages[0].(agentcore.CompactionMessage)
	if !ok {
		t.Fatalf("rebuilt[0] = %T, want checkpoint", res.Messages[0])
	}
	if !strings.Contains(cp.Summary, "LIVE_CONTEXT_SUMMARY") || strings.Contains(cp.Summary, "STALE_FILE_SUMMARY") {
		t.Errorf("rebuilt checkpoint summary = %q, want the in-context summary, not the stale file", cp.Summary)
	}
	if cp.UserInstructions == nil || len(cp.UserInstructions.Verbatim) != 1 || cp.UserInstructions.Verbatim[0] != "LIVE_VERBATIM" {
		t.Errorf("rebuilt checkpoint instructions = %+v, want the in-context ledger", cp.UserInstructions)
	}
}
