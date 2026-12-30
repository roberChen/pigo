// This file tests the summary over-limit recovery path: rewrite transcript
// trimming, rewrite prompt ordering, format-failure fallback and provider
// exception classification (tasks/spec-compaction-overlimit.md).
package compaction

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/provider"
)

func TestRewriteTranscriptTrimsOldestNonUserAndPreservesUsers(t *testing.T) {
	msgs := []agentcore.Message{
		userMsg("first user request"),
		assistantMsg("old assistant text "+strings.Repeat("a", 500), nil, ""),
		userMsg("second user request"),
		assistantMsg("newest assistant "+strings.Repeat("b", 500), nil, ""),
		userMsg("third user request"),
	}
	// Budget too small for the full transcript; oldest assistant must go first,
	// while all real user requests stay.
	transcript, removed, omitted := buildRewriteTranscript(msgs, 400)
	if len(removed) == 0 || omitted == 0 {
		t.Fatalf("removed=%v omitted=%d, want oldest non-user trimmed", removed, omitted)
	}
	for _, u := range []string{"first user request", "second user request", "third user request"} {
		if !strings.Contains(transcript, u) {
			t.Errorf("real user input %q was removed from transcript", u)
		}
	}
	if strings.Contains(transcript, "old assistant text") {
		t.Error("oldest non-user assistant message should have been trimmed first")
	}
}

func TestRewritePromptOrderAndFormatFailureFallback(t *testing.T) {
	bigFirst := "## Goal\n" + strings.Repeat("x", 60000)
	calls := 0
	var system, user string
	stream := func(ctx context.Context, model string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		calls++
		system = llm.SystemPrompt
		user = textOf(llm.Messages[0].(agentcore.UserMessage).Content)
		text := bigFirst
		if calls == 2 {
			// Non-empty malformed rewrite output (no template heading).
			text = "plain prose without a checkpoint heading"
		}
		msg := assistantMsg(text, nil, agentcore.StopReasonEndTurn)
		s := provider.NewAssistantMessageEventStream(1)
		go func() {
			_ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg})
			s.SetResult(msg)
			s.Close()
		}()
		return s, nil
	}
	msgs := []agentcore.Message{
		userMsg("keep this user request"),
		assistantMsg("assistant context "+strings.Repeat("y", 2000), nil, ""),
		userMsg("final task"),
	}
	settings := CompactionSettings{Enabled: true, ReserveTokens: 2000, KeepRecentTokens: 20}
	res, err := Compact(context.Background(), stream, provider.Model{ID: "m", ContextWindow: 50000}, msgs, settings, -1, nil, "", nil, provider.StreamConfig{})
	if err != nil {
		t.Fatalf("Format-failed rewrite should fall back to hard truncation: %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2 (first + one rewrite)", calls)
	}
	if !strings.Contains(system, "REWRITE PASS") {
		t.Error("rewrite system prompt missing fixed rewrite rules")
	}
	ti := strings.Index(user, "<transcript>")
	fi := strings.Index(user, "<first_summary>")
	if ti < 0 || fi < 0 || ti > fi {
		t.Fatalf("rewrite input order must be transcript before first summary (transcript=%d first=%d)", ti, fi)
	}
	if !strings.Contains(user, "keep this user request") || !strings.Contains(user, bigFirst) {
		t.Error("rewrite prompt missing user input or first-round raw result")
	}
	if res == nil || strings.Contains(res.Summary, "plain prose without a checkpoint heading") {
		t.Fatalf("malformed rewrite output was installed: %+v", res)
	}
	if res.Details.Degradation == nil || !res.Details.Degradation.HardTruncated {
		t.Fatalf("degradation = %+v, want hard truncation", res.Details.Degradation)
	}
}

func TestProviderExceptionIsClassifiedWithoutInstall(t *testing.T) {
	calls := 0
	stream := func(ctx context.Context, model string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		calls++
		return nil, errors.New("connection refused")
	}
	msgs := []agentcore.Message{bigUser(100), assistantMsg("answer "+strings.Repeat("z", 1000), nil, ""), bigUser(100)}
	settings := CompactionSettings{Enabled: true, ReserveTokens: 500, KeepRecentTokens: 10}
	_, err := Compact(context.Background(), stream, provider.Model{ID: "m", ContextWindow: 100000}, msgs, settings, -1, nil, "", nil, provider.StreamConfig{})
	if !errors.Is(err, ErrProviderException) {
		t.Fatalf("err = %v, want ErrProviderException", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 (provider exception must not rewrite/retry)", calls)
	}
}
