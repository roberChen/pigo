package runtime

// Tests that compaction summarization never inherits the run's thinking level
// and that thinking blocks are always retained and counted in transcripts and
// token accounting, regardless of any legacy wire-capability flag. A high
// Anthropic thinking budget lifts max_tokens above what the compaction reserve
// planned for and can spend the whole reply allowance on reasoning, leaving the
// checkpoint empty; the summary call therefore runs with ThinkingOff.

import (
	"context"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/compaction"
	"github.com/roberChen/pigo/internal/provider"
)

// capturingSummaryStream records the StreamConfig handed to the summarizer.
func capturingSummaryStream(captured *provider.StreamConfig, llm *provider.LlmContext) provider.StreamFn {
	return func(ctx context.Context, model string, c provider.LlmContext, sc provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		if captured != nil {
			*captured = sc
		}
		if llm != nil {
			*llm = c
		}
		return summaryStream("## Goal\ncompacted")(ctx, model, c, sc)
	}
}

func TestSummarizationDoesNotInheritThinkingLevel(t *testing.T) {
	msgs := bigUserMessages(12, 3200)
	cfg := newRunCfg(nil)
	var got provider.StreamConfig
	var llm provider.LlmContext
	cfg.SummaryStream = capturingSummaryStream(&got, &llm)
	cfg.ThinkingLevel = agentcore.ThinkingMax
	cfg.ContextWindow = 128000
	cfg.Compaction = compaction.CompactionSettings{Enabled: true, ReserveTokens: 500, KeepRecentTokens: 100}

	res, err := CompactContext(context.Background(), msgs, &cfg, "manual")
	if err != nil {
		t.Fatalf("CompactContext: %v", err)
	}
	if res.NoOp {
		t.Fatal("expected a real compaction")
	}
	if got.ThinkingLevel != agentcore.ThinkingOff {
		t.Errorf("summarizer ThinkingLevel = %q, want %q (thinking must not inherit the run's level)", got.ThinkingLevel, agentcore.ThinkingOff)
	}
	prompt := agentcore.ContentToText(llm.Messages[0].(agentcore.UserMessage).Content)
	if !strings.Contains(prompt, "xxxxxxxx") {
		t.Error("summarization prompt carries no conversation transcript")
	}
}

func TestCompactionTranscriptAlwaysRetainsThinking(t *testing.T) {
	thinking := agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant,
		Content: agentcore.ContentList{
			agentcore.NewThinkingContent(strings.Repeat("t", 4000)),
			agentcore.NewTextContent("visible answer"),
		},
	}
	msgs := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("first " + strings.Repeat("u", 2000))}},
		thinking,
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("second " + strings.Repeat("u", 2000))}},
		thinking,
	}

	for _, tc := range []struct {
		name          string
		dropsThinking bool
	}{
		{"default", false},
		{"legacy drop flag", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newRunCfg(nil)
			var llm provider.LlmContext
			cfg.SummaryStream = capturingSummaryStream(nil, &llm)
			cfg.ContextWindow = 100000
			cfg.Compaction = compaction.CompactionSettings{
				Enabled: true, ReserveTokens: 500, KeepRecentTokens: 50, DropsThinking: tc.dropsThinking,
			}

			res, err := CompactContext(context.Background(), msgs, &cfg, "manual")
			if err != nil {
				t.Fatalf("CompactContext: %v", err)
			}
			if res.NoOp {
				t.Fatal("expected a real compaction")
			}
			prompt := agentcore.ContentToText(llm.Messages[0].(agentcore.UserMessage).Content)
			if !strings.Contains(prompt, "[Assistant thinking]") {
				t.Errorf("transcript lost historical thinking:\n%s", prompt)
			}
			if !strings.Contains(prompt, "visible answer") {
				t.Errorf("assistant text lost from transcript:\n%s", prompt)
			}

			// TokensBefore must count thinking on every wire/flag combination.
			wantBefore := compaction.EstimateContextTokens(msgs).Tokens
			if res.Event.TokensBefore != wantBefore {
				t.Errorf("TokensBefore = %d, want thinking-inclusive %d", res.Event.TokensBefore, wantBefore)
			}
		})
	}
}
