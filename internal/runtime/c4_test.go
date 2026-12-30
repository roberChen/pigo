package runtime

// This file implements the C4 runtime regression tests: partial text/thinking
// merging, explicit terminal/error precedence, and retention of a non-empty
// failed assistant turn across request repair.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/session"
)

func blockKindsAndText(list agentcore.ContentList) []string {
	out := make([]string, 0, len(list))
	for _, c := range list {
		switch b := c.(type) {
		case agentcore.TextContent:
			out = append(out, "text:"+b.Text)
		case agentcore.ThinkingContent:
			out = append(out, "thinking:"+b.Thinking)
		case agentcore.ToolCallContent:
			out = append(out, "tool:"+b.Name)
		}
	}
	return out
}

func TestMergePartialTextPreservesThinkingAndDedupes(t *testing.T) {
	final := agentcore.ContentList{agentcore.NewTextContent("final answer")}
	partial := agentcore.ContentList{agentcore.NewThinkingContent("reasoning")}
	got := mergePartialText(final, partial)
	if want := []string{"thinking:reasoning", "text:final answer"}; !equalStrings(blockKindsAndText(got), want) {
		t.Errorf("final text + partial thinking = %v, want %v", blockKindsAndText(got), want)
	}

	final = agentcore.ContentList{agentcore.NewThinkingContent("final thinking")}
	partial = agentcore.ContentList{agentcore.NewTextContent("partial text")}
	got = mergePartialText(final, partial)
	if want := []string{"text:partial text", "thinking:final thinking"}; !equalStrings(blockKindsAndText(got), want) {
		t.Errorf("final thinking + partial text = %v, want %v", blockKindsAndText(got), want)
	}

	// Containment/equality keeps the final metadata and drops the duplicate.
	ft := agentcore.NewTextContent("full final answer")
	ft.TextSignature = "final-meta"
	final = agentcore.ContentList{ft}
	partial = agentcore.ContentList{agentcore.NewTextContent("final")}
	got = mergePartialText(final, partial)
	if len(got) != 1 || got[0].(agentcore.TextContent).TextSignature != "final-meta" {
		t.Errorf("contained partial = %#v, want only final metadata", got)
	}

	// Partial tool calls are discarded; final tool calls remain in order.
	final = agentcore.ContentList{agentcore.NewToolCallContent("call-1", "read", []byte(`{}`))}
	partial = agentcore.ContentList{
		agentcore.NewThinkingContent("plan"),
		agentcore.NewToolCallContent("partial-call", "write", []byte(`{}`)),
	}
	got = mergePartialText(final, partial)
	if want := []string{"thinking:plan", "tool:read"}; !equalStrings(blockKindsAndText(got), want) {
		t.Errorf("partial tool handling = %v, want %v", blockKindsAndText(got), want)
	}
}

// TestMergePartialAssistantPrefersExplicitError pins the helper's defensive
// contract for callers that still carry a partial stop reason; production
// backfill clears partial stop reasons before this merge is reached.
func TestMergePartialAssistantPrefersExplicitError(t *testing.T) {
	final := agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonEndTurn,
		Content:    agentcore.ContentList{agentcore.NewTextContent("answer")},
	}
	partial := agentcore.AssistantMessage{
		RoleField:    agentcore.RoleAssistant,
		StopReason:   agentcore.StopReasonError,
		ErrorMessage: "upstream image rejection",
		Content:      agentcore.ContentList{agentcore.NewThinkingContent("why")},
	}
	got := mergePartialAssistant(final, partial)
	if got.StopReason != agentcore.StopReasonError || got.ErrorMessage != "upstream image rejection" {
		t.Fatalf("merged stop/error = %q/%q, want error/message", got.StopReason, got.ErrorMessage)
	}
	if want := []string{"thinking:why", "text:answer"}; !equalStrings(blockKindsAndText(got.Content), want) {
		t.Fatalf("merged content = %v, want %v", blockKindsAndText(got.Content), want)
	}
}

func errorPartialTurn() fauxTurn {
	start := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}
	thinking := start
	thinking.Content = agentcore.ContentList{agentcore.NewThinkingContent("partial reasoning")}
	both := thinking
	both.Content = agentcore.ContentList{
		agentcore.NewThinkingContent("partial reasoning"),
		agentcore.NewTextContent("partial answer"),
	}
	return fauxTurn{
		provider.StreamStartEvent{Partial: start},
		provider.StreamThinkingEvent{Partial: thinking},
		provider.StreamTextEvent{Partial: both},
		provider.StreamErrorEvent{Message: agentcore.AssistantMessage{
			RoleField:    agentcore.RoleAssistant,
			StopReason:   agentcore.StopReasonError,
			ErrorMessage: "invalid image: unsupported format",
		}, Err: errors.New("invalid image: unsupported format")},
	}
}

func TestRecoveredErrorAssistantRetainedInHistory(t *testing.T) {
	p := &fauxProvider{name: "faux", models: []provider.Model{{ID: "fake"}}, turns: []fauxTurn{
		toolCallTurn("call-1", "snap", "{}"),
		errorPartialTurn(),
		textTurn("recovered after image repair"),
	}}
	cfg := newFauxRunCfg(p, imageTool("snap"))
	agentCtx := &agentcore.AgentContext{Messages: agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("inspect the screenshot")}},
	}}
	res := drainRun(t, agentCtx, cfg)
	if p.callCount() != 3 {
		t.Fatalf("provider calls = %d, want 3 (tool, failed, retry)", p.callCount())
	}
	var failed *agentcore.AssistantMessage
	for _, m := range res.msgs {
		if a, ok := m.(agentcore.AssistantMessage); ok && a.StopReason == agentcore.StopReasonError {
			copy := a
			failed = &copy
		}
	}
	if failed == nil {
		t.Fatalf("recovered run dropped the non-empty failed assistant: %+v", res.msgs)
	}
	if agentcore.ContentToText(failed.Content) != "partial answer" || agentcore.ThinkingText(failed.Content) != "partial reasoning" {
		t.Fatalf("failed assistant content = %+v, want partial text+thinking", failed.Content)
	}
	if final := res.lastTurnEnd(t); final.StopReason != agentcore.StopReasonEndTurn || agentcore.ContentToText(final.Content) != "recovered after image repair" {
		t.Fatalf("final turn = %+v", final)
	}
	// The retry request carries the retained failed assistant and no image.
	req := p.requestAt(2)
	sawFailed := false
	for _, m := range req.Context.Messages {
		if a, ok := m.(agentcore.AssistantMessage); ok && a.StopReason == agentcore.StopReasonError {
			sawFailed = true
		}
	}
	if !sawFailed {
		t.Fatalf("retry request lost the failed assistant: %+v", req.Context.Messages)
	}
	if agentcore.MessagesHaveImage(req.Context.Messages) {
		t.Fatal("retry request still carries the rejected image")
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRepairThenConnectErrorKeepsJournalTerminalError(t *testing.T) {
	p := &fauxProvider{name: "faux", models: []provider.Model{{ID: "fake"}}, turns: []fauxTurn{
		toolCallTurn("call-1", "snap", "{}"),
		errorPartialTurn(),
		textTurn("unused"),
	}}
	base := provider.StreamFnFromProvider(p)
	calls := 0
	stream := func(ctx context.Context, model string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		calls++
		if calls == 3 {
			return nil, errors.New("transport: upstream 400: still broken")
		}
		return base(ctx, model, llm, cfg)
	}
	cfg := newRunCfg(stream, imageTool("snap"))
	agentCtx := &agentcore.AgentContext{Messages: agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("inspect the screenshot")}},
	}}
	res := drainRun(t, agentCtx, cfg)
	failedCount := 0
	terminalCount := 0
	for _, m := range res.msgs {
		a, ok := m.(agentcore.AssistantMessage)
		if !ok || a.StopReason != agentcore.StopReasonError {
			continue
		}
		switch a.ErrorMessage {
		case "invalid image: unsupported format":
			failedCount++
		case "transport: upstream 400: still broken":
			terminalCount++
		}
	}
	if failedCount != 1 || terminalCount != 1 {
		t.Fatalf("journal error entries = failed %d terminal %d, want 1/1: %+v", failedCount, terminalCount, res.msgs)
	}
	if last := res.lastTurnEnd(t); last.ErrorMessage != "transport: upstream 400: still broken" {
		t.Fatalf("last TurnEnd error = %q, want terminal connect error", last.ErrorMessage)
	}
}

func TestAssistantHasContentIgnoresEmptyRedactedThinking(t *testing.T) {
	empty := agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonError,
		Content:    agentcore.ContentList{agentcore.ThinkingContent{Type: agentcore.ContentTypeThinking, Redacted: true}},
	}
	if assistantHasContent(empty) {
		t.Fatal("payload-less redacted thinking counted as content")
	}
	withData := agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonError,
		Content:    agentcore.ContentList{agentcore.ThinkingContent{Type: agentcore.ContentTypeThinking, Redacted: true, ThinkingSignature: "opaque"}},
	}
	if !assistantHasContent(withData) {
		t.Fatal("redacted thinking with data was treated as empty")
	}
}

func TestRecoveredErrorAssistantPersistsAndResumes(t *testing.T) {
	p := &fauxProvider{name: "faux", models: []provider.Model{{ID: "fake"}}, turns: []fauxTurn{
		toolCallTurn("call-1", "snap", "{}"),
		errorPartialTurn(),
		textTurn("recovered after image repair"),
	}}
	cfg := newFauxRunCfg(p, imageTool("snap"))
	agentCtx := &agentcore.AgentContext{Messages: agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("inspect the screenshot")}},
	}}
	_ = drainRun(t, agentCtx, cfg)

	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	now := time.Now().UTC()
	header := session.SessionHeader{ID: session.NewID(now), CreatedAt: now, UpdatedAt: now, Model: "fake", Provider: "faux"}
	if err := store.Save(header, agentCtx.Messages); err != nil {
		t.Fatalf("Save: %v", err)
	}
	_, loaded, err := store.Load(header.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	failed := 0
	for _, m := range loaded {
		a, ok := m.(agentcore.AssistantMessage)
		if !ok || a.StopReason != agentcore.StopReasonError {
			continue
		}
		failed++
		if agentcore.ContentToText(a.Content) != "partial answer" || agentcore.ThinkingText(a.Content) != "partial reasoning" {
			t.Fatalf("resumed failed assistant = %+v", a)
		}
	}
	if failed != 1 {
		t.Fatalf("resumed failed assistant count = %d, want 1", failed)
	}
}
