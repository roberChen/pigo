// This file tests C14: real monotonic timestamps, stale-usage filtering, and
// ResponseMeta freshness/epoch handling.
package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/compaction"
)

func TestC14TerminalMessagesGetMonotonicTimestamps(t *testing.T) {
	future := time.Now().Add(time.Hour).UnixMilli()
	p := &fauxProvider{
		name: "faux",
		turns: []fauxTurn{
			toolCallTurn("c1", "echo", `{}`),
			textTurn("done"),
		},
	}
	cfg := newFauxRunCfg(p, echoTool("echo", agentcore.ToolExecutionParallel, false))
	agentCtx := &agentcore.AgentContext{Messages: agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Timestamp: future},
	}}
	_, msgs := collectStream(t, StartRun(context.Background(), agentCtx, cfg))
	if len(msgs) < 3 {
		t.Fatalf("produced %d messages, want assistant + tool result + assistant", len(msgs))
	}
	var last int64 = future
	for _, m := range msgs {
		var ts int64
		switch v := m.(type) {
		case agentcore.AssistantMessage:
			ts = v.Timestamp
		case agentcore.ToolResultMessage:
			ts = v.Timestamp
		}
		if ts == 0 {
			t.Fatalf("produced %T has zero timestamp", m)
		}
		if ts <= last {
			t.Fatalf("timestamp %d after %d is not strictly increasing", ts, last)
		}
		last = ts
	}
}

func TestC14StaleUsageAndResponseMetaHiddenFromPolicy(t *testing.T) {
	msgs := agentcore.MessageList{
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Usage: &agentcore.Usage{InputTokens: 500}, Timestamp: 100},
		agentcore.CompactionMessage{RoleField: agentcore.RoleCompaction, Summary: "cp", Timestamp: 200},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Usage: &agentcore.Usage{InputTokens: 900}, Timestamp: 150},
	}
	if got := lastAssistantUsage(msgs); got != nil {
		t.Fatalf("stale usage exposed to policy: %+v", got)
	}
	meta := agentcore.NewResponseMeta()
	meta.SetStatus(200)
	meta.MarkStale()
	if got := freshResponseMeta(meta); got != nil {
		t.Fatalf("stale ResponseMeta exposed to policy: %+v", got)
	}
	meta.Reset()
	if got := freshResponseMeta(meta); got == nil {
		t.Fatal("fresh ResponseMeta hidden from policy")
	}
}

func TestC14CompactionBlockedWithinSameEpoch(t *testing.T) {
	calls := 0
	cfg := &RunConfig{
		LoopConfig: LoopConfig{
			Compaction: compaction.DefaultCompactionSettings,
			Budget: compaction.ResolvedBudget{
				EffectiveInputTokens: 1000,
				FitInputTokens:       800,
				TriggerTokens:        100,
			},
			Trigger: func(context.Context, compaction.TriggerInput) compaction.TriggerDecision {
				calls++
				return compaction.TriggerDecision{Decided: true, Compact: false, Reason: "observe"}
			},
		},
	}
	cfg.Compaction.Enabled = true
	agentCtx := &agentcore.AgentContext{Messages: agentcore.MessageList{agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("hi")}}}}
	noEmit := func(agentcore.AgentEvent) error { return nil }
	noFinal := func(agentcore.AgentEvent) {}
	maybeAutoCompact(context.Background(), agentCtx, cfg, noEmit, noFinal, nil)
	if calls != 1 {
		t.Fatalf("policy calls = %d, want 1", calls)
	}
	cfg.compactionBlocked = true
	maybeAutoCompact(context.Background(), agentCtx, cfg, noEmit, noFinal, nil)
	if calls != 1 {
		t.Fatalf("blocked epoch called policy again: calls = %d", calls)
	}
}
