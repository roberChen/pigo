package runtime

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/compaction"
	"github.com/roberChen/pigo/internal/provider"
)

func bigToolResult(id, tool string, bytes int, isError bool) agentcore.ToolResultMessage {
	return agentcore.ToolResultMessage{
		RoleField:  agentcore.RoleToolResult,
		ToolCallID: id,
		ToolName:   tool,
		IsError:    isError,
		Content:    agentcore.ContentList{agentcore.NewTextContent(strings.Repeat("x", bytes))},
	}
}

// pruneFixture builds a user turn followed by n assistant/tool-result pairs so
// the age computation sees realistic turn boundaries.
func pruneFixture(n, bytes int) agentcore.MessageList {
	msgs := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("explore")}},
	}
	for i := 0; i < n; i++ {
		msgs = append(msgs,
			agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonToolUse},
			bigToolResult("c"+string(rune('a'+i)), "read", bytes, false),
		)
	}
	return msgs
}

func TestPruneToolResultsFoldsStaleLargeResultsOnly(t *testing.T) {
	msgs := pruneFixture(10, 10*1024)
	// An old error and an old protected question answer must not be folded even
	// though they are the right age/size.
	msgs[4] = bigToolResult("err", "bash", 10*1024, true)    // result #2
	msgs[6] = bigToolResult("q", "question", 10*1024, false) // result #3
	beforeTokens := compaction.EstimateContextTokens(msgs).Tokens

	res := pruneToolResults(msgs, 8000)
	if res.PrunedCount == 0 {
		t.Fatalf("expected stale results to be folded, got none (estimate=%d)", beforeTokens)
	}
	if res.SavedTokens <= 0 {
		t.Errorf("saved tokens = %d, want > 0", res.SavedTokens)
	}
	// Durable input untouched, including content bytes.
	if len(msgs) != 21 {
		t.Fatalf("input length changed: %d", len(msgs))
	}
	for i, m := range msgs {
		tr, ok := m.(agentcore.ToolResultMessage)
		if !ok {
			continue
		}
		if !strings.HasPrefix(strings.TrimSpace(toolResultText(tr)), prunePlaceholderPrefix) && len(toolResultText(tr)) < 8*1024 {
			t.Errorf("message %d was mutated in place", i)
		}
	}
	// The newest six results stay verbatim (the current working set).
	resultOrder := []int{}
	for i, m := range res.Messages {
		if _, ok := m.(agentcore.ToolResultMessage); ok {
			resultOrder = append(resultOrder, i)
		}
	}
	for _, idx := range resultOrder[len(resultOrder)-pruneKeepRecentResults:] {
		tr := res.Messages[idx].(agentcore.ToolResultMessage)
		if strings.HasPrefix(strings.TrimSpace(toolResultText(tr)), prunePlaceholderPrefix) {
			t.Errorf("recent result %q was folded", tr.ToolCallID)
		}
	}
	// Errors and protected tools are never folded anywhere in the view.
	sawFolded := false
	for _, m := range res.Messages {
		tr, ok := m.(agentcore.ToolResultMessage)
		if !ok {
			continue
		}
		folded := strings.HasPrefix(strings.TrimSpace(toolResultText(tr)), prunePlaceholderPrefix)
		if folded {
			sawFolded = true
			if tr.IsError || pruneProtectedTools[tr.ToolName] {
				t.Errorf("protected result %q folded", tr.ToolName)
			}
			if !strings.Contains(toolResultText(tr), "session_log") {
				t.Errorf("placeholder must point to session_log: %q", toolResultText(tr))
			}
			if strings.Contains(toolResultText(tr), strings.Repeat("x", 1024)) {
				t.Errorf("folded result still carries the body")
			}
		}
		if tr.ToolCallID == "err" || tr.ToolCallID == "q" {
			if folded {
				t.Errorf("protected result %q was folded", tr.ToolCallID)
			}
		}
	}
	if !sawFolded {
		t.Errorf("no folded placeholder found")
	}
	if after := compaction.EstimateContextTokens(res.Messages).Tokens; after >= beforeTokens {
		t.Errorf("estimate did not shrink: after=%d before=%d", after, beforeTokens)
	}
}

func TestPruneToolResultsNoOpBelowThreshold(t *testing.T) {
	msgs := pruneFixture(10, 10*1024)
	res := pruneToolResults(msgs, 1_000_000)
	if res.PrunedCount != 0 {
		t.Errorf("pruned %d results below the threshold, want 0", res.PrunedCount)
	}
	if len(res.Messages) != len(msgs) {
		t.Errorf("message list changed on a no-op")
	}
}

func TestPruneToolResultsKeepsSmallAndImageResults(t *testing.T) {
	msgs := pruneFixture(8, 10*1024)
	msgs[2] = bigToolResult("small", "read", 100, false)
	msgs[4] = agentcore.ToolResultMessage{
		RoleField:  agentcore.RoleToolResult,
		ToolCallID: "img",
		ToolName:   "view_image",
		Content:    agentcore.ContentList{agentcore.ImageContent{Data: "abcd", MimeType: "image/png"}},
	}
	res := pruneToolResults(msgs, 4000)
	for _, m := range res.Messages {
		tr, ok := m.(agentcore.ToolResultMessage)
		if !ok {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(toolResultText(tr)), prunePlaceholderPrefix) {
			t.Errorf("protected small/image result %q was folded", tr.ToolCallID)
		}
	}
}

func TestWrapToolResultPruneComposesAndApplies(t *testing.T) {
	var innerRan bool
	inner := func(ctx context.Context, msgs agentcore.MessageList) agentcore.MessageList {
		innerRan = true
		return msgs
	}
	wrapped := wrapToolResultPrune(inner, func() int { return 8000 })
	msgs := pruneFixture(10, 10*1024)
	out := wrapped(context.Background(), msgs)
	if !innerRan {
		t.Fatal("inner TransformContext was not called")
	}
	if len(out) != len(msgs) {
		t.Fatalf("folded view changed message count: %d -> %d", len(msgs), len(out))
	}
}

// TestAutoCompactionDefersToToolResultFolding verifies the trigger measures the
// same request view the pruner produces: an over-budget tool-heavy context is
// folded instead of compacted, while disabling pruning restores compaction.
func TestAutoCompactionDefersToToolResultFolding(t *testing.T) {
	run := func(prune bool) (compactions int) {
		main := scriptedStream([]agentcore.AssistantMessage{
			{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn, Content: agentcore.ContentList{agentcore.NewTextContent("ack")}},
		})
		cfg := newRunCfg(main)
		cfg.SummaryStream = summaryStream("## Goal\ncompacted")
		cfg.ContextWindow = 30000
		cfg.Compaction = compaction.CompactionSettings{
			Enabled:          true,
			ReserveTokens:    500,
			KeepRecentTokens: 100,
			TriggerFraction:  0.8,
			PruneToolResults: prune,
		}
		agentCtx := &agentcore.AgentContext{Messages: pruneFixture(10, 10*1024)}
		events := collectEvents(t, agentLoop(context.Background(), agentCtx, cfg))
		for _, ev := range events {
			if ev.EventType() == agentcore.EventCompaction {
				compactions++
			}
		}
		return compactions
	}
	if got := run(true); got != 0 {
		t.Errorf("with tool-result pruning on, expected no full compaction, got %d", got)
	}
	if got := run(false); got == 0 {
		t.Errorf("with pruning off, expected the over-budget context to compact")
	}
}

// TestPruneToolResultsIgnoresProviderUsage pins the fix for the usage feedback
// loop: the decision must use the deterministic message estimate, not the last
// provider usage block (which, after a folded request, reports the folded size).
func TestPruneToolResultsIgnoresProviderUsage(t *testing.T) {
	msgs := pruneFixture(10, 10*1024)
	// Simulate a previous response that measured a folded request.
	msgs = append(msgs, agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonEndTurn,
		Usage:      &agentcore.Usage{InputTokens: 5000, OutputTokens: 10},
	})
	res := pruneToolResults(msgs, 8000)
	if res.PrunedCount == 0 {
		t.Fatalf("fold decision followed provider usage (small) and skipped pruning")
	}
}

// TestPruneToolResultsStableAcrossTurns verifies the placeholder text does not
// change as turns are appended, so already-folded results do not invalidate the
// prompt-cache prefix every turn.
func TestPruneToolResultsStableAcrossTurns(t *testing.T) {
	msgs1 := pruneFixture(10, 10*1024)
	v1 := pruneToolResults(msgs1, 8000)
	msgs2 := append(append(agentcore.MessageList(nil), msgs1...),
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn},
	)
	v2 := pruneToolResults(msgs2, 8000)
	if v1.PrunedCount == 0 || v2.PrunedCount == 0 {
		t.Fatalf("expected folded views, got %d and %d", v1.PrunedCount, v2.PrunedCount)
	}
	got1 := map[string]string{}
	for _, m := range v1.Messages {
		if tr, ok := m.(agentcore.ToolResultMessage); ok {
			got1[tr.ToolCallID] = toolResultText(tr)
		}
	}
	for _, m := range v2.Messages {
		tr, ok := m.(agentcore.ToolResultMessage)
		if !ok {
			continue
		}
		txt := toolResultText(tr)
		if strings.HasPrefix(strings.TrimSpace(txt), prunePlaceholderPrefix) {
			if prev, ok := got1[tr.ToolCallID]; ok && prev != txt {
				t.Errorf("placeholder for %s changed across turns:\nold=%q\nnew=%q", tr.ToolCallID, prev, txt)
			}
			if strings.Contains(txt, "turns ago") {
				t.Errorf("placeholder carries a dynamic age: %q", txt)
			}
			if tr.ToolCallID != "" && !strings.Contains(txt, tr.ToolCallID) {
				t.Errorf("placeholder omits the tool call id %q: %q", tr.ToolCallID, txt)
			}
		}
	}
}

// TestPruneToolResultsProtectsTaskAndSkillReads verifies a synchronous task
// report and a read that loaded a SKILL.md body are never folded.
func TestPruneToolResultsProtectsTaskAndSkillReads(t *testing.T) {
	msgs := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("go")}},
	}
	for i := 0; i < 10; i++ {
		id := "r" + string(rune('a'+i))
		assistant := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonToolUse}
		toolName := "read"
		switch i {
		case 0:
			id = "skill-call"
			assistant.Content = agentcore.ContentList{agentcore.ToolCallContent{
				Type: "toolCall", ID: id, Name: "read",
				Arguments: json.RawMessage(`{"path":"pigo://skills/graph/SKILL.md"}`),
			}}
		case 1:
			id = "task-call"
			toolName = "task"
			assistant.Content = agentcore.ContentList{agentcore.ToolCallContent{
				Type: "toolCall", ID: id, Name: "task",
				Arguments: json.RawMessage(`{"prompt":"x"}`),
			}}
		}
		msgs = append(msgs, assistant, bigToolResult(id, toolName, 10*1024, false))
	}
	res := pruneToolResults(msgs, 8000)
	if res.PrunedCount == 0 {
		t.Fatalf("expected some old results to fold")
	}
	for _, m := range res.Messages {
		tr, ok := m.(agentcore.ToolResultMessage)
		if !ok {
			continue
		}
		folded := strings.HasPrefix(strings.TrimSpace(toolResultText(tr)), prunePlaceholderPrefix)
		if folded && (tr.ToolCallID == "skill-call" || tr.ToolCallID == "task-call") {
			t.Errorf("protected result %q was folded", tr.ToolCallID)
		}
	}
}

// TestPruneRequestViewStaysFoldedAcrossTurnsWithUsage drives two real turns
// where each assistant response carries a small usage block (as a provider
// reports for the folded request) and asserts both requests stay folded.
func TestPruneRequestViewStaysFoldedAcrossTurnsWithUsage(t *testing.T) {
	var foldedPerRequest []bool
	calls := 0
	streamFn := func(ctx context.Context, _ string, llm provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		folded := false
		for _, m := range llm.Messages {
			if tr, ok := m.(agentcore.ToolResultMessage); ok {
				if strings.HasPrefix(strings.TrimSpace(toolResultText(tr)), prunePlaceholderPrefix) {
					folded = true
				}
			}
		}
		foldedPerRequest = append(foldedPerRequest, folded)
		var msg agentcore.AssistantMessage
		if calls == 0 {
			calls++
			msg = oneToolAssistant("call-echo", "echo")
		} else {
			msg = agentcore.AssistantMessage{
				RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn,
				Content: agentcore.ContentList{agentcore.NewTextContent("done")},
			}
		}
		if folded {
			msg.Usage = &agentcore.Usage{InputTokens: 5000, OutputTokens: 10}
		} else {
			msg.Usage = &agentcore.Usage{InputTokens: 26000, OutputTokens: 10}
		}
		s := provider.NewAssistantMessageEventStream(0)
		go func() {
			_ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg})
			s.Close()
		}()
		return s, nil
	}
	cfg := newRunCfg(streamFn, echoTool("echo", agentcore.ToolExecutionParallel, false))
	cfg.ContextWindow = 30000
	cfg.Compaction = compaction.CompactionSettings{
		Enabled: true, ReserveTokens: 500, KeepRecentTokens: 100, TriggerFraction: 0.8, PruneToolResults: true,
	}
	agentCtx := &agentcore.AgentContext{Messages: pruneFixture(10, 10*1024)}
	collectStream(t, agentLoop(context.Background(), agentCtx, cfg))
	if len(foldedPerRequest) < 2 {
		t.Fatalf("expected at least 2 requests, got %d", len(foldedPerRequest))
	}
	for i, folded := range foldedPerRequest {
		if !folded {
			t.Errorf("request %d was not folded (usage feedback loop)", i)
		}
	}
}

// TestEstimateRequestTokensPrefersMeasuredFoldedSize pins the fix for the
// undercount that let a session grow far past its trigger without compacting:
// once the provider has measured a folded request, its actual usage must win
// over the chars/4 folded estimate when that estimate is lower.
func TestEstimateRequestTokensPrefersMeasuredFoldedSize(t *testing.T) {
	msgs := pruneFixture(10, 10*1024)
	// Simulate the provider having measured the folded request at 40k tokens.
	msgs = append(msgs, agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonEndTurn,
		Content:    agentcore.ContentList{agentcore.NewTextContent("ack")},
		Usage:      &agentcore.Usage{InputTokens: 39990, OutputTokens: 10},
	})
	cfg := newRunCfg(scriptedStream(nil))
	cfg.Compaction = compaction.CompactionSettings{
		Enabled:          true,
		ReserveTokens:    500,
		KeepRecentTokens: 100,
		TriggerFraction:  0.8,
		PruneToolResults: true,
	}
	budget := compaction.ResolvedBudget{EffectiveInputTokens: 30000, TriggerTokens: 23600}
	pr := pruneToolResults(msgs, budget.TriggerTokens)
	if pr.PrunedCount == 0 || pr.FoldedTokens >= 23600 {
		t.Fatalf("fixture must fold below trigger: pruned=%d folded=%d", pr.PrunedCount, pr.FoldedTokens)
	}
	if got := estimateRequestTokens(msgs, &cfg, budget); got < 40000 {
		t.Fatalf("estimateRequestTokens = %d, want the provider-measured folded size (>=40000), not the pure estimate %d", got, pr.FoldedTokens)
	}
}

// TestAutoCompactionUsesMeasuredFoldedSize verifies the loop actually compacts
// when provider usage says the folded request is over the trigger even though
// the pure folded estimate is below it (the real DeepSeek session regression).
func TestAutoCompactionUsesMeasuredFoldedSize(t *testing.T) {
	main := scriptedStream([]agentcore.AssistantMessage{{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonEndTurn,
		Content:    agentcore.ContentList{agentcore.NewTextContent("ack")},
		Usage:      &agentcore.Usage{InputTokens: 29000, OutputTokens: 10},
	}})
	cfg := newRunCfg(main)
	cfg.SummaryStream = summaryStream("## Goal\ncompacted")
	cfg.ContextWindow = 30000
	cfg.Compaction = compaction.CompactionSettings{
		Enabled:          true,
		ReserveTokens:    500,
		KeepRecentTokens: 100,
		TriggerFraction:  0.8,
		PruneToolResults: true,
	}
	agentCtx := &agentcore.AgentContext{Messages: pruneFixture(10, 10*1024)}
	events := collectEvents(t, agentLoop(context.Background(), agentCtx, cfg))
	compactions := 0
	for _, ev := range events {
		if ev.EventType() == agentcore.EventCompaction {
			compactions++
		}
	}
	if compactions == 0 {
		t.Fatal("pure folded estimate was below trigger, but provider measured the folded request above it; auto-compaction did not fire")
	}
}

// TestEstimateRequestTokensStaleUsageBeforeFoldDoesNotForceCompaction pins the
// other side of the heuristic: usage from a request that was NOT folded must
// not be treated as the folded view's measured size on the turn folding first
// activates. The pure folded estimate stays authoritative until a folded
// request has actually been answered.
func TestEstimateRequestTokensStaleUsageBeforeFoldDoesNotForceCompaction(t *testing.T) {
	msgs := pruneFixture(10, 10*1024)
	lastAssistant := len(msgs) - 2
	msgs[lastAssistant] = agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonToolUse,
		Usage:      &agentcore.Usage{InputTokens: 39000, OutputTokens: 10},
	}
	// Trailing output pushes the current full view over the folding threshold,
	// while the previous request (msgs[:lastAssistant]) stayed below it.
	msgs = append(msgs, bigToolResult("late", "bash", 30*1024, false))
	cfg := newRunCfg(scriptedStream(nil))
	cfg.Compaction = compaction.CompactionSettings{
		Enabled:          true,
		ReserveTokens:    500,
		KeepRecentTokens: 100,
		TriggerFraction:  0.8,
		PruneToolResults: true,
	}
	budget := compaction.ResolvedBudget{EffectiveInputTokens: 50000, TriggerTokens: 40000}
	if previousRequestWasFolded(msgs, budget.TriggerTokens) {
		t.Fatal("fixture: previous request should not have been folded")
	}
	pr := pruneToolResults(msgs, budget.TriggerTokens)
	if pr.PrunedCount == 0 {
		t.Fatal("fixture: current view should activate folding")
	}
	if got := estimateRequestTokens(msgs, &cfg, budget); got >= 39000 {
		t.Fatalf("estimateRequestTokens = %d, stale unfolded usage forced the compaction decision (folded=%d)", got, pr.FoldedTokens)
	}
}

// TestEstimateRequestTokensUsesLargerOfMeasuredAndFolded pins the max guard:
// when the measured usage is lower than the pure folded estimate, the estimate
// must not shrink below the conservative pure reading.
func TestEstimateRequestTokensUsesLargerOfMeasuredAndFolded(t *testing.T) {
	msgs := pruneFixture(10, 10*1024)
	msgs = append(msgs, agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonEndTurn,
		Content:    agentcore.ContentList{agentcore.NewTextContent("ack")},
		Usage:      &agentcore.Usage{InputTokens: 1000, OutputTokens: 10},
	})
	cfg := newRunCfg(scriptedStream(nil))
	cfg.Compaction = compaction.CompactionSettings{
		Enabled:          true,
		ReserveTokens:    500,
		KeepRecentTokens: 100,
		TriggerFraction:  0.8,
		PruneToolResults: true,
	}
	budget := compaction.ResolvedBudget{EffectiveInputTokens: 30000, TriggerTokens: 23600}
	pr := pruneToolResults(msgs, budget.TriggerTokens)
	if pr.PrunedCount == 0 {
		t.Fatal("fixture should fold")
	}
	if got := estimateRequestTokens(msgs, &cfg, budget); got != pr.FoldedTokens {
		t.Fatalf("estimateRequestTokens = %d, want pure folded estimate %d when measured usage is lower", got, pr.FoldedTokens)
	}
}
