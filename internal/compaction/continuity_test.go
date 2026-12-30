package compaction

// This file implements regression tests for compaction continuity (P0-B/P0-C):
// the durable task anchor (B2-lite cut move + B4 carry-forward), summary output
// caps/truncation handling with the single strict retry, and prompt size and
// priority guards.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/provider"
)

func syntheticMsg(text, origin string) agentcore.UserMessage {
	return agentcore.UserMessage{RoleField: agentcore.RoleUser, Origin: origin,
		Content: agentcore.ContentList{agentcore.NewTextContent(text)}}
}

func TestAnchorableUserClassification(t *testing.T) {
	img := agentcore.UserMessage{RoleField: agentcore.RoleUser,
		Content: agentcore.ContentList{agentcore.NewImageContent("data", "image/png")}}
	blank := agentcore.UserMessage{RoleField: agentcore.RoleUser,
		Content: agentcore.ContentList{agentcore.NewTextContent("   ")}}
	cases := []struct {
		name string
		msg  agentcore.Message
		want bool
	}{
		{"real user", userMsg("hello"), true},
		{"carry-forward", syntheticMsg("carry", agentcore.UserMessageOriginCompactionCarryForward), true},
		{"image only", img, true},
		{"blank text", blank, false},
		{"subagent report", syntheticMsg("report", agentcore.UserMessageOriginSubAgentReport), false},
		{"hook guidance", syntheticMsg("guide", agentcore.UserMessageOriginHookGuidance), false},
		{"goal continuation", syntheticMsg("go", agentcore.UserMessageOriginGoalContinuation), false},
		{"assistant", assistantMsg("hi", nil, ""), false},
		{"tool result", toolResult("x"), false},
	}
	for _, tc := range cases {
		if _, ok := AnchorableUser(tc.msg); ok != tc.want {
			t.Errorf("%s: AnchorableUser = %v, want %v", tc.name, ok, tc.want)
		}
	}
}

func TestCarryForwardUserDeepCopiesAndRoundTrips(t *testing.T) {
	orig := agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Timestamp: 1234,
		Content: agentcore.ContentList{
			agentcore.NewTextContent("keep the public API stable"),
			agentcore.NewImageContent("QUJD", "image/png"),
		},
	}
	cp := CarryForwardUser(orig)
	if cp.Origin != agentcore.UserMessageOriginCompactionCarryForward || !cp.IsCompactionCarryForward() || !cp.IsSynthetic() {
		t.Fatalf("carry-forward origin = %q", cp.Origin)
	}
	if cp.Timestamp != orig.Timestamp {
		t.Errorf("timestamp = %d, want %d", cp.Timestamp, orig.Timestamp)
	}
	cp.Content[0] = agentcore.NewTextContent("mutated")
	if got := agentcore.ContentToText(orig.Content); got != "keep the public API stable" {
		t.Fatalf("carry-forward aliased the source content: %q", got)
	}
	raw, err := json.Marshal(agentcore.MessageList{cp})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back agentcore.MessageList
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	got, ok := back[0].(agentcore.UserMessage)
	if !ok || !got.IsCompactionCarryForward() || len(got.Content) != 2 {
		t.Fatalf("round-trip = %#v", back[0])
	}
	if back[0].(agentcore.UserMessage).Content[1].(agentcore.ImageContent).Data != "QUJD" {
		t.Errorf("image data lost in round-trip")
	}
}

func TestAdjustCutForAnchorMovesWhenBudgetAllows(t *testing.T) {
	// Tail has no user (assistant/tool only); the newest real user sits in the
	// summarized prefix and the retained tail fits the recent budget.
	msgs := []agentcore.Message{
		userMsg("first request"), assistantMsg(strings.Repeat("x", 400), nil, ""), assistantMsg("a", nil, ""), // 0..2
		userMsg("current request"), assistantMsg(strings.Repeat("y", 80), nil, ""), assistantMsg("answer", nil, ""), // 3..5
		toolResult("t1"), assistantMsg("more", nil, ""), // 6..7
	}
	cut := CutPointResult{FirstKeptIndex: 6, TurnStartIndex: -1}
	got, ok := adjustCutForAnchor(msgs, 0, cut, 40, true)
	if !ok || got.FirstKeptIndex != 3 {
		t.Fatalf("adjustCutForAnchor = (%+v, %v), want cut at 3", got, ok)
	}
	if got.TurnStartIndex != -1 || got.IsSplitTurn {
		t.Errorf("moved cut flags = %+v, want -1/false", got)
	}
}

func TestAdjustCutForAnchorDoesNotMove(t *testing.T) {
	msgs := []agentcore.Message{
		userMsg("first"), userMsg("second"), bigUser(100), assistantMsg("a", nil, ""),
	}
	base := CutPointResult{FirstKeptIndex: 4}
	cases := []struct {
		name  string
		start int
		cut   CutPointResult
		keep  int
		want  bool
	}{
		{"zero keep budget", 0, base, 0, false},
		{"tail already has anchor", 0, CutPointResult{FirstKeptIndex: 1}, 1000, false},
		{"anchor is start", 2, base, 1000, false},
		{"tail exceeds budget", 0, base, 5, false},
	}
	for _, tc := range cases {
		got, moved := adjustCutForAnchor(msgs, tc.start, tc.cut, tc.keep, true)
		if moved || got != tc.cut {
			t.Errorf("%s: moved=%v cut=%+v, want untouched", tc.name, moved, got)
		}
	}
}

func TestSelectCarryForwardAndRebuild(t *testing.T) {
	msgs := []agentcore.Message{
		userMsg("old request"),
		assistantMsg("a", nil, ""),
		userMsg("current task"),
		assistantMsg("b", nil, ""),
		toolResult("t"),
	}
	carry := selectCarryForward(msgs, 0, 4, nil)
	if carry == nil || !carry.IsCompactionCarryForward() || agentcore.ContentToText(carry.Content) != "current task" {
		t.Fatalf("carry = %#v, want newest real user", carry)
	}
	res := &CompactionResult{Summary: "## Goal\nx", FirstKeptIndex: 4, CarryForward: carry}
	rebuilt := res.RebuildContext(msgs, 99)
	if len(rebuilt) != 3 {
		t.Fatalf("rebuilt len = %d, want checkpoint+anchor+tail", len(rebuilt))
	}
	if _, ok := rebuilt[0].(agentcore.CompactionMessage); !ok {
		t.Fatalf("rebuilt[0] = %T, want checkpoint", rebuilt[0])
	}
	anchor, ok := rebuilt[1].(agentcore.UserMessage)
	if !ok || !anchor.IsCompactionCarryForward() {
		t.Fatalf("rebuilt[1] = %#v, want carry-forward anchor", rebuilt[1])
	}
	// Defensive dedupe: a tail that already has a real user gets no second anchor.
	withTailUser := append(append(agentcore.MessageList{}, msgs[:4]...), userMsg("tail user"))
	res2 := &CompactionResult{Summary: "x", FirstKeptIndex: 4, CarryForward: carry}
	got2 := res2.RebuildContext(withTailUser, 100)
	if len(got2) != 2 {
		t.Errorf("tail-anchored rebuild got %d messages, want checkpoint+tail", len(got2))
	}
	if u, ok := got2[1].(agentcore.UserMessage); !ok || u.IsCompactionCarryForward() || agentcore.ContentToText(u.Content) != "tail user" {
		t.Errorf("tail-anchored rebuild inserted a duplicate anchor: %#v", got2)
	}
	// Repeated rebuilds do not alias their anchor content.
	again := res.RebuildContext(msgs, 100)
	again[1].(agentcore.UserMessage).Content[0] = agentcore.NewTextContent("mutated")
	if got := agentcore.ContentToText(rebuilt[1].(agentcore.UserMessage).Content); got != "current task" {
		t.Errorf("rebuilds share anchor content: %q", got)
	}
}

func TestCarryForwardLegacyVerbatimFallback(t *testing.T) {
	prev := &agentcore.UserInstructionBlock{Verbatim: []string{"old", "last request"}}
	a := LegacyAnchorFromVerbatim(prev)
	if a == nil || !a.IsCompactionCarryForward() || agentcore.ContentToText(a.Content) != "last request" {
		t.Fatalf("legacy anchor = %#v", a)
	}
	if LegacyAnchorFromVerbatim(nil) != nil || LegacyAnchorFromVerbatim(&agentcore.UserInstructionBlock{}) != nil {
		t.Error("empty verbatim must yield no anchor")
	}
}

func TestRepeatedCompactionKeepsSingleAnchor(t *testing.T) {
	settings := CompactionSettings{Enabled: true, ReserveTokens: 16384, KeepRecentTokens: 50}
	// Every retained tail is made of assistant turns only, so without the anchor
	// there would be no user request in the active context at all.
	bigA := func(label string) agentcore.AssistantMessage {
		return assistantMsg(strings.Repeat("x", 400)+label, nil, "")
	}
	msgs := agentcore.MessageList{
		userMsg("the original task"), bigA("a1"), bigA("a2"), assistantMsg("a3", nil, ""),
	}
	stream := fakeStreamFn(assistantText("## Goal\nshort"), nil)
	for i := 0; i < 3; i++ {
		prior := PriorCheckpoint(msgs)
		res, err := Compact(context.Background(), stream, provider.Model{ID: "m", ContextWindow: 100000}, msgs, settings,
			prior.Index, prior.Details, prior.Summary, prior.UserInstructions, provider.StreamConfig{})
		if err != nil {
			t.Fatalf("compaction %d: %v", i+1, err)
		}
		if res == nil {
			t.Fatalf("compaction %d returned nil", i+1)
		}
		msgs = res.RebuildContext(msgs, 100+int64(i))
		msgs = append(msgs, userMsg("next task"), bigA("b1"), bigA("b2"), assistantMsg("b3", nil, ""))
	}
	count := 0
	for _, m := range msgs {
		if u, ok := m.(agentcore.UserMessage); ok && u.IsCompactionCarryForward() {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("carry-forward anchors = %d, want exactly 1:\n%+v", count, msgs)
	}
	if !HasAnchorableUser(msgs) {
		t.Fatal("compacted context has no anchorable user")
	}
}

func TestStopReasonLengthIsTruncationError(t *testing.T) {
	lengthMsg := agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonLength,
		Content: agentcore.ContentList{agentcore.NewTextContent("## Goal\npartial")},
	}
	stream := fakeStreamFn(lengthMsg, nil)
	_, err := GenerateSummaryOutput(context.Background(), stream, provider.Model{ID: "m"},
		[]agentcore.Message{userMsg("x")}, 16384, 0, "", nil, provider.StreamConfig{})
	if !errors.Is(err, ErrSummaryTruncated) {
		t.Fatalf("err = %v, want ErrSummaryTruncated", err)
	}
}

func TestRewriteOnceAndHardTruncateOverLimit(t *testing.T) {
	big := "## Goal\n" + strings.Repeat("x", 159794)
	calls := 0
	var prompts []string
	stream := func(ctx context.Context, model string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		calls++
		prompts = append(prompts, llm.SystemPrompt+"\n"+textOf(llm.Messages[0].(agentcore.UserMessage).Content))
		text := big
		if calls == 2 {
			text = "## Goal\nshort rewrite"
		}
		msg := assistantMsg(text, nil, agentcore.StopReasonEndTurn)
		s := provider.NewAssistantMessageEventStream(2)
		go func() {
			_ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg})
			s.SetResult(msg)
			s.Close()
		}()
		return s, nil
	}
	msgs := []agentcore.Message{userMsg("task"), assistantMsg("a", nil, ""), bigUser(100), assistantMsg("b", nil, "")}
	settings := CompactionSettings{Enabled: true, ReserveTokens: 16384, KeepRecentTokens: 50}
	res, err := Compact(context.Background(), stream, provider.Model{ID: "m", ContextWindow: 100000}, msgs, settings, -1, nil, "", nil, provider.StreamConfig{})
	if err != nil {
		t.Fatalf("rewrite should succeed: %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2 (first + one rewrite)", calls)
	}
	if !strings.Contains(prompts[0], "<conversation>") {
		t.Fatal("first prompt missing transcript")
	}
	if !strings.Contains(prompts[1], "<transcript>") || !strings.Contains(prompts[1], "<first_summary>") {
		t.Fatal("rewrite prompt missing transcript/first summary")
	}
	if !strings.Contains(prompts[1], big) {
		t.Error("rewrite prompt did not retain the full first-round result")
	}
	if !strings.Contains(prompts[1], "Rewrite") && !strings.Contains(prompts[1], "REWRITE") {
		t.Error("rewrite system prompt missing rewrite instruction")
	}
	if res == nil || !strings.Contains(res.Summary, "short rewrite") {
		t.Fatalf("result = %+v, want the rewrite summary", res)
	}

	// Both attempts oversized: hard truncate + install instead of permanent failure.
	calls = 0
	streamBig := func(ctx context.Context, model string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		calls++
		msg := assistantMsg(big, nil, agentcore.StopReasonEndTurn)
		s := provider.NewAssistantMessageEventStream(2)
		go func() {
			_ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg})
			s.SetResult(msg)
			s.Close()
		}()
		return s, nil
	}
	res, err = Compact(context.Background(), streamBig, provider.Model{ID: "m", ContextWindow: 100000}, msgs, settings, -1, nil, "", nil, provider.StreamConfig{})
	if err != nil {
		t.Fatalf("oversized rewrite must hard-truncate and install, err = %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2 (first + one rewrite)", calls)
	}
	if res == nil || !strings.Contains(res.Summary, "hard-truncated") || res.Details.Degradation == nil || !res.Details.Degradation.HardTruncated {
		t.Fatalf("result = %+v degradation=%+v, want hard-truncated degradation", res, res.Details.Degradation)
	}
}
func TestCheckSummaryBudgetGuards(t *testing.T) {
	if err := checkSummaryBudget(strings.Repeat("a", 1000)); err != nil {
		t.Fatalf("small summary rejected: %v", err)
	}
	tooManyTokens := strings.Repeat("a", hardSummaryOutputTokens*charsPerToken+10)
	if !errors.Is(checkSummaryBudget(tooManyTokens), ErrSummaryTruncated) {
		t.Error("token guard did not reject an oversized summary")
	}
	// Multibyte bytes still trip the 64 KiB guard before the token guard.
	manyBytes := strings.Repeat("测", maxSummaryBytes/3+100)
	if !errors.Is(checkSummaryBudget(manyBytes), ErrSummaryTruncated) {
		t.Error("byte guard did not reject an oversized summary")
	}
}

func TestComputeSummaryMaxTokensCaps(t *testing.T) {
	if got := computeSummaryMaxTokens(16384, 0, 0, 5000); got != 5000 {
		t.Errorf("model cap: got %d, want 5000", got)
	}
	if got := computeSummaryMaxTokens(16384, 0, 0, 0); got != hardSummaryOutputTokens {
		t.Errorf("default cap: got %d, want hard cap %d", got, hardSummaryOutputTokens)
	}
	if got := computeSummaryMaxTokens(16384, 100000, 2000, 0); got != hardSummaryOutputTokens {
		t.Errorf("default reserve cap: got %d, want %d", got, hardSummaryOutputTokens)
	}
	// Small input budget must still leave room for the fixed prompt + transcript.
	fixed := 4000
	if got := computeSummaryMaxTokens(16384, 3000, fixed, 0); got > 3000/3 {
		t.Errorf("input budget cap: got %d, want <= %d", got, 3000/3)
	}
	if got := computeSummaryMaxTokens(-1, 0, 0, 0); got != 0 {
		t.Errorf("negative reserve: got %d, want 0", got)
	}
}

func TestFormatFileOperationsCap(t *testing.T) {
	// Small input is byte-for-byte unchanged.
	if got := formatFileOperations([]string{"a.go"}, []string{"b.go"}); got != "\n\n<read-files>\na.go\n</read-files>\n\n<modified-files>\nb.go\n</modified-files>" {
		t.Fatalf("small format changed: %q", got)
	}
	files := make([]string, 2000)
	for i := range files {
		files[i] = "internal/pkg/path/file_with_a_long_name_" + strings.Repeat("x", 30) + string(rune('a'+i%26)) + ".go"
	}
	got := capFileListBlock("read-files", files)
	if utf8.RuneCountInString(got) > maxFileListChars {
		t.Fatalf("block has %d runes, want <= %d", utf8.RuneCountInString(got), maxFileListChars)
	}
	if !strings.Contains(got, "… (+") || !strings.HasSuffix(got, "</read-files>") {
		t.Errorf("capped block missing marker/tag: ...%s", got[len(got)-120:])
	}
	// Unicode paths are capped by runes, never split mid-character.
	uni := make([]string, 2000)
	for i := range uni {
		uni[i] = "目录/文件_" + strings.Repeat("测试", 10) + "_" + strings.Repeat("名", 5) + string(rune('a'+i%26)) + ".go"
	}
	gotU := capFileListBlock("modified-files", uni)
	if !utf8.ValidString(gotU) || utf8.RuneCountInString(gotU) > maxFileListChars {
		t.Fatalf("unicode cap invalid/oversized: valid=%v runes=%d", utf8.ValidString(gotU), utf8.RuneCountInString(gotU))
	}
}

func TestInstructionDigestCap(t *testing.T) {
	digest := strings.Repeat("要", maxInstructionDigestChars*2)
	block := buildUserInstructions(&SummaryOutput{Instructions: digest, InstructionsFound: true}, nil, nil)
	if block == nil {
		t.Fatal("expected block")
	}
	if !utf8.ValidString(block.Summary) {
		t.Fatal("digest cap broke UTF-8")
	}
	if got := utf8.RuneCountInString(block.Summary); got > maxInstructionDigestChars {
		t.Fatalf("digest has %d runes, want <= %d", got, maxInstructionDigestChars)
	}
}

func TestPromptSizesAndPriorities(t *testing.T) {
	firstFixed := len(SUMMARIZATION_SYSTEM_PROMPT) + len(summarizationPrompt) + len(PromptInstructionsAddendum) +
		len("<conversation>\n") + len("\n</conversation>\n\n")
	if firstFixed > 8800 {
		t.Errorf("first-time fixed prompt = %d, want <= 8800", firstFixed)
	}
	updateFixed := len(SUMMARIZATION_SYSTEM_PROMPT) + len(updateSummarizationPrompt) + len(PromptInstructionsAddendum) +
		len("<conversation>\n") + len("\n</conversation>\n\n") + len("<previous-summary>\n") + len("\n</previous-summary>\n\n")
	if updateFixed > 6000 {
		t.Errorf("update fixed prompt = %d, want <= 6000", updateFixed)
	}
	for name, p := range map[string]string{"first": summarizationPrompt, "update": updateSummarizationPrompt} {
		for _, want := range []string{
			"## Goal", "## Constraints & Preferences", "## Progress", "## Key Decisions",
			"## Files & Code Map", "## Errors & Failed Attempts", "## Next Steps", "## Critical Context",
			"<analysis>", "</analysis>", "--- most recent turn below", "rediscover",
			"bounded token and byte budget", "current request",
		} {
			if !strings.Contains(p, want) {
				t.Errorf("%s prompt missing %q", name, want)
			}
		}
		for _, old := range []string{"PRESERVE all existing information", "A discovery is never the line to cut", "never the discoveries", "Preserve every previous line"} {
			if strings.Contains(p, old) {
				t.Errorf("%s prompt still contains unbounded instruction %q", name, old)
			}
		}
	}
}

// TestStrictRetryCapIsMinOfSoftTargetAndFirstCap verifies the strict retry
// never widens the reply allowance: when the first attempt was capped above the
// soft target, the retry uses maxSummaryOutputTokens; when the first cap was
// already lower (model output limit), the retry reuses that lower cap.
func TestStrictRetryCapIsMinOfSoftTargetAndFirstCap(t *testing.T) {
	big := "## Goal\n" + strings.Repeat("x", 159794)
	var caps []int
	stream := func(ctx context.Context, model string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		v, _ := cfg.Extra["max_tokens"].(int)
		caps = append(caps, v)
		text := big
		if len(caps) == 2 {
			text = "## Goal\nshort retry"
		}
		msg := assistantMsg(text, nil, agentcore.StopReasonEndTurn)
		s := provider.NewAssistantMessageEventStream(2)
		go func() {
			_ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg})
			s.SetResult(msg)
			s.Close()
		}()
		return s, nil
	}
	msgs := []agentcore.Message{userMsg("task"), assistantMsg("a", nil, ""), bigUser(100), assistantMsg("b", nil, "")}
	settings := CompactionSettings{Enabled: true, ReserveTokens: 16384, KeepRecentTokens: 50}

	// Model output limit 10000: first attempt gets 10000 (> soft target 8192), the
	// retry must be clamped to the soft target 8192.
	if _, err := Compact(context.Background(), stream, provider.Model{ID: "m", ContextWindow: 100000, MaxOutputTokens: 10000},
		msgs, settings, -1, nil, "", nil, provider.StreamConfig{}); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if len(caps) != 2 {
		t.Fatalf("calls = %d, want 2", len(caps))
	}
	if caps[0] != 10000 {
		t.Errorf("first max_tokens = %d, want 10000 (model cap)", caps[0])
	}
	if caps[1] != maxSummaryOutputTokens {
		t.Errorf("retry max_tokens = %d, want %d (min of soft target and first cap)", caps[1], maxSummaryOutputTokens)
	}

	// Model output limit 5000: the retry keeps the lower 5000, not 8192.
	caps = nil
	if _, err := Compact(context.Background(), stream, provider.Model{ID: "m", ContextWindow: 100000, MaxOutputTokens: 5000},
		msgs, settings, -1, nil, "", nil, provider.StreamConfig{}); err != nil {
		t.Fatalf("Compact (5000): %v", err)
	}
	if len(caps) != 2 || caps[0] != 5000 || caps[1] != 5000 {
		t.Fatalf("max_tokens per attempt = %v, want [5000 5000]", caps)
	}
}

// TestStrictRetryOnSmallWindowStillHasRoom verifies the strict retry works on a
// window where the full strict addendum would crowd out the transcript: it falls
// back to the compact addendum instead of failing with ErrNoRoomForConversation.
func TestRewriteOnSmallWindowFallsBackToHardTruncateWhenNoRoom(t *testing.T) {
	const window = 3450
	calls := 0
	stream := func(ctx context.Context, model string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		calls++
		msg := assistantMsg("## Goal\n"+strings.Repeat("x", 40000), nil, agentcore.StopReasonLength)
		if calls == 2 {
			msg = assistantMsg("## Goal\nshort rewrite", nil, agentcore.StopReasonEndTurn)
		}
		s := provider.NewAssistantMessageEventStream(2)
		go func() {
			_ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg})
			s.SetResult(msg)
			s.Close()
		}()
		return s, nil
	}
	msgs := []agentcore.Message{userMsg("task"), assistantMsg("a", nil, ""), bigUser(100), assistantMsg("b", nil, "")}
	settings := CompactionSettings{Enabled: true, ReserveTokens: 16384, KeepRecentTokens: 50}
	res, err := Compact(context.Background(), stream, provider.Model{ID: "m", ContextWindow: window},
		msgs, settings, -1, nil, "", nil, provider.StreamConfig{})
	if err != nil {
		t.Fatalf("small-window over-limit fallback failed: %v (calls=%d)", err, calls)
	}
	if calls > 2 {
		t.Fatalf("calls = %d, want <= 2", calls)
	}
	if res == nil || !strings.Contains(res.Summary, "hard-truncated") {
		t.Fatalf("result = %+v, want hard-truncated fallback", res)
	}
}
