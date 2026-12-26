// This file tests the seam between the compaction policy and the per-model
// context sizes: the trigger must fire before the model's input ceiling, and the
// summarization request — whose payload is the very history it is replacing —
// must still fit the ceiling once the context has already run past it.
//
// The second property is the one that used to be missing. A context that has
// overrun the input budget (a resumed session whose model shrank, one oversized
// paste, a tool result larger than the window) built a summarization request of
// the same size, the provider rejected it, and every retry failed identically —
// so the session was permanently over budget and could never recover. The guard
// in boundConversation is what makes compaction a way out instead of a dead end.
package compaction

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/provider"
)

// vendorModels are the ids whose published windows the policy has to match. They
// mirror the built-in limit table; limits_test.go pins the table itself, this
// file pins what the compaction policy derives from it.
var vendorModels = []struct{ provider, model string }{
	{"deepseek", "deepseek-flash"},
	{"deepseek", "deepseek-v4-pro"},
	{"zai", "glm-5.4"},
	{"zai", "glm-5.3"},
	{"zai", "glm-5.1"},
	{"kimi-coding", "k3"},
	{"kimi-coding", "k3-256k"},
	{"moonshotai", "kimi-k3.1-pro"},
	{"moonshotai", "kimi-k2.6"},
}

// TestTriggerFiresBeforeTheInputCeiling is the "does the policy match the window"
// check: for every catalog model, auto-compaction lands strictly inside the input
// budget with at least the reserve still free for the summary reply. A trigger at
// or past the ceiling would mean the request that crosses it is already illegal.
func TestTriggerFiresBeforeTheInputCeiling(t *testing.T) {
	for _, m := range vendorModels {
		limits, _ := provider.ModelContextLimits(m.provider, m.model)
		if limits.ContextWindow <= 0 {
			t.Fatalf("%s/%s has no window in the limit table", m.provider, m.model)
		}
		settings := DefaultCompactionSettings
		settings.MaxInputTokens = limits.MaxInputTokens

		budget := InputBudget(limits.ContextWindow, settings)
		point := TriggerPoint(limits.ContextWindow, settings)
		if budget <= 0 || point <= 0 {
			t.Fatalf("%s/%s: budget=%d point=%d, want both positive", m.provider, m.model, budget, point)
		}
		if point >= budget {
			t.Errorf("%s/%s: trigger %d is not inside the input budget %d", m.provider, m.model, point, budget)
		}
		if headroom := budget - point; headroom < settings.ReserveTokens {
			t.Errorf("%s/%s: trigger %d leaves %d tokens, less than the %d reserve",
				m.provider, m.model, point, headroom, settings.ReserveTokens)
		}
	}
}

// TestSummarizationRequestFitsAnOverrunBudget is the exhaustion guard. It builds
// a history far larger than the model can accept, runs the real summary path, and
// asserts the request the provider would receive is inside the input budget while
// still carrying the newest turn.
func TestSummarizationRequestFitsAnOverrunBudget(t *testing.T) {
	const budget = 200_000
	// ~3x the budget in tokens, so a faithful transcript could never be sent.
	msgs := []agentcore.Message{
		bigUser(budget), // oldest: the part that must be dropped
		assistantMsg("old reply", nil, ""),
		bigUser(budget),
		assistantMsg("older reply", nil, ""),
		bigUser(budget),
		userMsg("the newest request: fix the failing test"),
	}

	var captured provider.LlmContext
	stream := fakeStreamFn(assistantText("## Goal\nx"), &captured)
	reserve := DefaultCompactionSettings.ReserveTokens

	out, err := GenerateSummaryOutput(context.Background(), stream,
		provider.Model{ID: "m", ContextWindow: budget}, msgs, reserve, budget, "", nil,
		provider.StreamConfig{})
	if err != nil {
		t.Fatalf("GenerateSummaryOutput: %v", err)
	}
	if out.Summary == "" {
		t.Fatal("expected a summary")
	}

	prompt := textOf(captured.Messages[0].(agentcore.UserMessage).Content)
	used := EstimateTokens(captured.Messages[0]) + EstimateTokens(agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent(captured.SystemPrompt)},
	})
	if used > budget {
		t.Fatalf("summarization request is %d tokens, over the %d input budget", used, budget)
	}
	if !strings.Contains(prompt, truncatedWindowMarker) {
		t.Errorf("an over-budget transcript must say it was trimmed:\n%.200s", prompt)
	}
	if !strings.Contains(prompt, "fix the failing test") {
		t.Errorf("the newest turn must survive the trim")
	}
}

// TestBoundConversationKeepsTheTailAndStatesTheLoss covers the trimming helper
// directly: it keeps the newest messages, drops the oldest, and records that it
// did so (a silent trim would let the summary claim the session began mid-task).
func TestBoundConversationKeepsTheTailAndStatesTheLoss(t *testing.T) {
	msgs := []agentcore.Message{
		userMsg("OLDEST " + strings.Repeat("a", 4000)),
		userMsg("MIDDLE " + strings.Repeat("b", 4000)),
		userMsg("NEWEST " + strings.Repeat("c", 4000)),
	}
	got := boundConversation(msgs, 4200) // room for roughly one message plus marker
	if strings.Contains(got, "OLDEST") {
		t.Error("the oldest message should have been dropped")
	}
	if !strings.Contains(got, "NEWEST") {
		t.Error("the newest message must be kept")
	}
	if !strings.Contains(got, truncatedWindowMarker) {
		t.Error("the trim must be stated in the transcript")
	}
	if len(got) > 4200+len(truncatedWindowMarker)+8 {
		t.Errorf("bounded transcript is %d chars, over the ~%d budget", len(got), 4200)
	}

	// A negative budget means no bound: the previous behavior must be preserved for
	// models whose limits are unknown.
	unbounded := boundConversation(msgs, -1)
	if !strings.Contains(unbounded, "OLDEST") || strings.Contains(unbounded, truncatedWindowMarker) {
		t.Error("a negative (unbounded) budget must not trim the transcript")
	}

	// Zero is "no room", not "unbounded": the summary request must not overflow
	// the model's ceiling just because the remaining budget rounded to zero.
	if got := boundConversation(msgs, 0); got != "" {
		t.Errorf("a zero budget must yield an empty transcript, got %q", got)
	}
}

// TestBoundConversationTruncatesOversizedNewest pins the case where a single
// message is larger than the whole transcript budget: the newest content must
// still reach the summarizer (truncated), instead of collapsing to only the
// truncation marker with the freshest turn dropped.
func TestBoundConversationTruncatesOversizedNewest(t *testing.T) {
	newest := "NEWEST " + strings.Repeat("c", 4000)
	msgs := []agentcore.Message{
		userMsg("OLDEST " + strings.Repeat("a", 2000)),
		userMsg(newest),
	}

	got := boundConversation(msgs, 1200)
	if !strings.Contains(got, truncatedWindowMarker) {
		t.Errorf("the trim must be stated in the transcript:\n%s", got)
	}
	if !strings.Contains(got, "NEWEST") {
		t.Error("the newest message's head must survive even when it alone exceeds the budget")
	}
	if strings.Contains(got, "OLDEST") {
		t.Error("an older message must not push out the newest content")
	}
	if len(got) > 1200 {
		t.Errorf("bounded transcript is %d chars, over the 1200 budget", len(got))
	}

	// A budget too small even for the marker still yields a bounded head rather
	// than an unbounded message or an empty transcript.
	tiny := boundConversation(msgs, 80)
	if len(tiny) > 80 {
		t.Errorf("tiny-budget transcript is %d chars, over 80", len(tiny))
	}
	if !strings.HasPrefix(tiny, "[User]: NEWEST") {
		t.Errorf("tiny-budget transcript should keep the newest head, got %q", tiny)
	}
}

// TestCompactRecoversAnOverrunContext drives the whole path the loop takes: a
// context larger than the window is compacted successfully, and the rebuilt
// context (checkpoint + retained tail) comes back inside the window. Before the
// guard this failed at the summarization request itself, so the session could
// never leave the over-budget state.
func TestCompactRecoversAnOverrunContext(t *testing.T) {
	const window = 20_000
	// Six large turns (~24k tokens) so the history overruns the window while each
	// individual turn still fits it — the shape a long session actually takes. A
	// single message bigger than the window could not be retained verbatim by any
	// cut-point choice, which is a different (and unfixable) case.
	msgs := []agentcore.Message{
		bigUser(4000), assistantMsg("a1", nil, ""),
		bigUser(4000), assistantMsg("a2", nil, ""),
		bigUser(4000), assistantMsg("a3", nil, ""),
		bigUser(4000), assistantMsg("a4", nil, ""),
		bigUser(4000), assistantMsg("a5", nil, ""),
		userMsg("current task"),
	}
	settings := DefaultCompactionSettings
	settings.KeepRecentTokens = 2000

	stream := fakeStreamFn(assistantText("## Goal\nrecovered"), nil)
	res, err := Compact(context.Background(), stream,
		provider.Model{ID: "m", ContextWindow: window}, msgs, settings, -1, nil, "", nil,
		provider.StreamConfig{})
	if err != nil {
		t.Fatalf("Compact on an over-budget context: %v", err)
	}
	if res == nil {
		t.Fatal("Compact returned nil: nothing was folded")
	}
	rebuilt := res.RebuildContext(msgs, 1)
	after := EstimatePostCompactionTokens(rebuilt)
	if after > window {
		t.Fatalf("rebuilt context is %d tokens, still over the %d window", after, window)
	}
	if after >= res.TokensBefore {
		t.Fatalf("compaction did not shrink the context: %d -> %d", res.TokensBefore, after)
	}
}

// TestCompactDropsThinkingOnOpenAIWire pins the wire-aware compaction path: on a
// wire that does not replay historical thinking (DropsThinking), a thinking-heavy
// history must not be counted as context, must not shrink the retained tail, and
// must not be serialized into the summarization transcript (the summary request
// would otherwise carry reasoning the main conversation never sends).
func TestCompactDropsThinkingOnOpenAIWire(t *testing.T) {
	thinkingHeavy := assistantMsg("answer", nil, "")
	thinkingHeavy.Content = agentcore.ContentList{
		agentcore.NewThinkingContent(strings.Repeat("t", 4000)), // 1000 tokens
		agentcore.NewTextContent("answer"),
	}
	bigText := strings.Repeat("u", 2000) // ~500 tokens, so a cut leaves a prefix
	msgs := []agentcore.Message{
		userMsg("first " + bigText),
		thinkingHeavy,
		userMsg("second " + bigText),
		thinkingHeavy,
	}

	// The wire-aware estimate omits thinking; the default keeps counting it.
	replaying := EstimateContextTokensForWire(msgs, true).Tokens
	dropping := EstimateContextTokensForWire(msgs, false).Tokens
	if dropping >= replaying {
		t.Fatalf("dropping-wire estimate %d should be below replaying estimate %d", dropping, replaying)
	}

	// Cut point: on the dropping wire the trailing reasoning block costs only its
	// visible text, so the walk lands on the second user message rather than on
	// an assistant message; the retained window is not shrunk by thinking that is
	// never sent.
	cut := FindCutPointForWire(msgs, 50, false)
	if cut.FirstKeptIndex != 2 {
		t.Fatalf("dropping-wire cut = %d, want 2 (the second user turn)", cut.FirstKeptIndex)
	}

	var captured provider.LlmContext
	stream := fakeStreamFn(assistantText("## Goal\nx"), &captured)
	settings := DefaultCompactionSettings
	settings.KeepRecentTokens = 50
	settings.DropsThinking = true
	res, err := Compact(context.Background(), stream, provider.Model{ID: "m", ContextWindow: 100000},
		msgs, settings, -1, nil, "", nil, provider.StreamConfig{})
	if err != nil {
		t.Fatalf("Compact(DropsThinking): %v", err)
	}
	if res == nil {
		t.Fatal("expected a compaction result")
	}
	if got := res.TokensBefore; got >= replaying {
		t.Errorf("TokensBefore = %d, want the dropping-wire estimate below %d", got, replaying)
	}
	prompt := textOf(captured.Messages[0].(agentcore.UserMessage).Content)
	if strings.Contains(prompt, "[Assistant thinking]") {
		t.Error("a dropping wire must not serialize historical thinking into the summary transcript")
	}
	if !strings.Contains(prompt, "[Assistant]: answer") {
		t.Errorf("assistant text was lost from the transcript:\n%s", prompt)
	}
}

// TestConversationPartsCapsThinking verifies that when thinking IS serialized
// (Anthropic wire) a single huge reasoning block is capped instead of being
// forwarded verbatim, so reasoning cannot blow the summary request budget.
func TestConversationPartsCapsThinking(t *testing.T) {
	msg := agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant,
		Content: agentcore.ContentList{
			agentcore.NewThinkingContent(strings.Repeat("t", thinkingMaxChars*3)),
			agentcore.NewTextContent("final"),
		},
	}
	got := serializeConversationForWire([]agentcore.Message{msg}, true)
	if !strings.Contains(got, "[Assistant thinking]: ") {
		t.Fatalf("thinking line missing:\n%.200s", got)
	}
	thinkingLine := got[strings.Index(got, "[Assistant thinking]: ")+len("[Assistant thinking]: "):]
	if i := strings.IndexByte(thinkingLine, '\n'); i > 0 {
		thinkingLine = thinkingLine[:i]
	}
	if len(thinkingLine) > thinkingMaxChars+200 {
		t.Errorf("thinking line is %d bytes, want it capped near %d", len(thinkingLine), thinkingMaxChars)
	}
}

// TestCompactSmallWindowKeepsTranscript pins the small-window regression: the
// default reserve (16 384 tokens) is larger than a local/declared model's whole
// window, so the reply allowance must be clamped to the input budget instead of
// leaving zero room for the transcript (which would ask the model to summarize
// an empty conversation and then install its reply as the checkpoint).
func TestCompactSmallWindowKeepsTranscript(t *testing.T) {
	msgs := []agentcore.Message{
		userMsg("please refactor the parser module and keep the public API stable"),
		assistantMsg("done", nil, ""),
		userMsg("now add a regression test"),
	}
	settings := DefaultCompactionSettings // ReserveTokens 16 384, larger than the window
	settings.KeepRecentTokens = 1
	var captured provider.LlmContext
	stream := fakeStreamFn(assistantText("## Goal\nx"), &captured)

	res, err := Compact(context.Background(), stream,
		provider.Model{ID: "local", ContextWindow: 8192}, msgs, settings, -1, nil, "", nil, provider.StreamConfig{})
	if err != nil {
		t.Fatalf("Compact on an 8k window with the default reserve: %v", err)
	}
	if res == nil {
		t.Fatal("expected a compaction result")
	}
	prompt := textOf(captured.Messages[0].(agentcore.UserMessage).Content)
	if !strings.Contains(prompt, "refactor the parser") {
		t.Errorf("transcript was dropped from the summarization request:\n%s", prompt)
	}
	used := EstimateTokens(captured.Messages[0]) + EstimateTokens(agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent(captured.SystemPrompt)},
	})
	if used > 8192 {
		t.Errorf("summarization request is %d tokens, over the 8192 input budget", used)
	}
}

// TestCompactFailsLoudlyWhenPromptCannotFit guards the fail-loudly rule: when
// the fixed system prompt and template alone exceed the input ceiling, the
// compaction returns an error rather than sending an empty transcript (a junk
// checkpoint that silently destroys the history).
func TestCompactFailsLoudlyWhenPromptCannotFit(t *testing.T) {
	msgs := []agentcore.Message{userMsg("a real request"), assistantMsg("answer", nil, ""), userMsg("follow-up")}
	settings := DefaultCompactionSettings
	settings.KeepRecentTokens = 1
	called := false
	stream := func(ctx context.Context, model string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		called = true
		return nil, nil
	}
	_, err := Compact(context.Background(), stream,
		provider.Model{ID: "tiny", ContextWindow: 1000}, msgs, settings, -1, nil, "", nil, provider.StreamConfig{})
	if err == nil {
		t.Fatal("expected an error when the conversation cannot fit the window")
	}
	if !errors.Is(err, ErrNoRoomForConversation) {
		t.Errorf("error = %v, want ErrNoRoomForConversation", err)
	}
	if called {
		t.Error("the summarizer must not be invoked without a transcript")
	}
}

// TestSummaryRequestFitsWholePromptBudget verifies the whole-request budgeting:
// a huge prior checkpoint and instruction ledger must be trimmed to their shares
// so the system prompt + template + prior sections + transcript stay within the
// model's input ceiling, while the newest conversation turn still reaches the
// summarizer.
func TestSummaryRequestFitsWholePromptBudget(t *testing.T) {
	const budget = 20_000
	msgs := []agentcore.Message{
		bigUser(2000),
		userMsg("newest distinctive request " + strings.Repeat("z", 40_000)),
	}
	prev := &agentcore.UserInstructionBlock{Summary: strings.Repeat("i", 100_000)}
	var captured provider.LlmContext
	stream := fakeStreamFn(assistantText("## Goal\nx"), &captured)

	_, err := GenerateSummaryOutput(context.Background(), stream,
		provider.Model{ID: "m", ContextWindow: budget}, msgs, 4096, budget,
		strings.Repeat("s", 100_000), prev, provider.StreamConfig{})
	if err != nil {
		t.Fatalf("GenerateSummaryOutput: %v", err)
	}
	prompt := textOf(captured.Messages[0].(agentcore.UserMessage).Content)
	if !strings.Contains(prompt, "newest distinctive request") {
		t.Errorf("newest turn lost from the budgeted prompt")
	}
	if !strings.Contains(prompt, truncatedWindowMarker) {
		t.Errorf("an over-budget transcript must be marked as trimmed")
	}
	used := EstimateTokens(captured.Messages[0]) + EstimateTokens(agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent(captured.SystemPrompt)},
	})
	if used > budget {
		t.Errorf("whole summarization request is %d tokens, over the %d input budget", used, budget)
	}
}

// TestSummaryRequestBudgetClampsNegativeReserve guards the defensive clamp in
// summaryRequestBudgetChars: a negative reply allowance must not inflate the
// prompt budget above the model's input ceiling.
func TestSummaryRequestBudgetClampsNegativeReserve(t *testing.T) {
	if got, want := summaryRequestBudgetChars(1000, -5000), 3996; got != want {
		t.Errorf("summaryRequestBudgetChars(1000, -5000) = %d, want %d", got, want)
	}
}

// TestTruncateToFitKeepsBothEnds verifies the keep-both-ends form is actually
// used when the budget allows it (the marker reserve is accounted for) and the
// result never exceeds the requested size.
func TestTruncateToFitKeepsBothEnds(t *testing.T) {
	text := "HEAD " + strings.Repeat("m", 1000) + " TAIL"
	got := truncateToFit(text, 300)
	if len(got) > 300 {
		t.Errorf("truncateToFit length = %d, want <= 300", len(got))
	}
	if !strings.Contains(got, "HEAD") || !strings.Contains(got, "TAIL") {
		t.Errorf("both ends should survive:\n%s", got)
	}
	if !strings.Contains(got, "characters truncated") {
		t.Errorf("missing truncation marker:\n%s", got)
	}
}

// TestBoundConversationNeverExceedsBudget sweeps every budget across a message
// list: the bounded transcript must fit and must never panic.
func TestBoundConversationNeverExceedsBudget(t *testing.T) {
	msgs := []agentcore.Message{bigUser(50), bigUser(80)}
	total := len(boundConversation(msgs, -1))
	for budget := 1; budget <= total+10; budget += 37 {
		got := boundConversation(msgs, budget)
		if len(got) > budget {
			t.Errorf("budget %d: transcript is %d chars, over budget", budget, len(got))
		}
	}
}
