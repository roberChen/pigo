package runtime

// Tests for the sub-agent progress digest (subagent_digest.go): the metadata-only
// block chain and context-token accounting a child run reports to the parent. The
// cases cover the four inputs the digest has to get right - the starting context
// (continued transcript plus the delegated prompt), a streaming assistant partial
// (upsert in place, never duplicated), a turn's authoritative provider usage
// (replacing the estimates before it), tool results, and compaction (resetting the
// accounting to the size it left behind) - plus that a snapshot hands out a copy.

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/compaction"
)

// digestUserText builds a user message carrying one text block.
func digestUserText(text string) agentcore.UserMessage {
	return agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent(text)},
	}
}

// digestAssistant builds an assistant message from the given content blocks.
func digestAssistant(blocks ...agentcore.Content) agentcore.AssistantMessage {
	return agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList(blocks)}
}

// digestKinds returns the block kinds in chain order.
func digestKinds(blocks []agentcore.SubAgentBlock) []string {
	kinds := make([]string, len(blocks))
	for i, b := range blocks {
		kinds[i] = b.Kind
	}
	return kinds
}

// digestKindList compares two kind slices and reports the first difference in a
// readable form.
func digestKindList(t *testing.T, got []agentcore.SubAgentBlock, want []string) {
	t.Helper()
	kinds := digestKinds(got)
	if len(kinds) != len(want) {
		t.Fatalf("block kinds = %v (%d blocks), want %v (%d blocks)", kinds, len(kinds), want, len(want))
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("block kinds = %v, want %v", kinds, want)
		}
	}
}

// mustTokens returns the digest's current token total.
func mustTokens(t *testing.T, d *subAgentDigest) int {
	t.Helper()
	tokens, _ := d.snapshot()
	return tokens
}

// TestMetaTokens pins the per-block heuristic to compaction's character/4 rule:
// text and thinking by length, a tool call by name plus arguments (an empty
// payload still costs its "null"), an image as a fixed budget.
func TestMetaTokens(t *testing.T) {
	cases := []struct {
		name string
		c    agentcore.Content
		want int
	}{
		{"text 8 chars", agentcore.NewTextContent("abcdefgh"), 2},
		{"text 9 chars", agentcore.NewTextContent("abcdefghi"), 3},
		{"empty text", agentcore.NewTextContent(""), 0},
		{"thinking", agentcore.NewThinkingContent("abcdefghijkl"), 3},
		{"tool call name+args", agentcore.NewToolCallContent("c1", "read", json.RawMessage(`{"p":1}`)), 3},
		{"tool call empty args", agentcore.NewToolCallContent("c1", "read", nil), 2},
		{"image", agentcore.NewImageContent("data", "image/png"), 1200},
	}
	for _, c := range cases {
		if got := metaBlockForWire(c.c, true).Tokens; got != c.want {
			t.Errorf("%s: tokens = %d, want %d", c.name, got, c.want)
		}
	}
	// A reasoning block is always priced, even if a legacy caller passes the
	// old wire-capability flag as false.
	if got := metaBlockForWire(agentcore.NewThinkingContent("abcdefghijkl"), false).Tokens; got != 3 {
		t.Errorf("thinking with legacy drop flag = %d, want 3", got)
	}
}

// TestSubAgentDigestInitialChain verifies the starting context: prior transcript
// then the delegated prompt, one block per user text/image, per assistant content
// block and per checkpoint, with a tool result merged onto the call block that
// asked for it, Seq globally increasing, every block landed, and the token total
// equal to the parent context estimate.
func TestSubAgentDigestInitialChain(t *testing.T) {
	prior := agentcore.MessageList{
		digestUserText("first prompt"),
		digestAssistant(
			agentcore.NewThinkingContent("pondering"),
			agentcore.NewTextContent("looking"),
			agentcore.NewToolCallContent("call-1", "read", json.RawMessage(`{"path":"a"}`)),
		),
		agentcore.ToolResultMessage{
			RoleField:  agentcore.RoleToolResult,
			ToolCallID: "call-1",
			ToolName:   "read",
			Content:    agentcore.ContentList{agentcore.NewTextContent("file body")},
		},
		agentcore.CompactionMessage{RoleField: agentcore.RoleCompaction, Summary: "summary"},
	}
	d := newSubAgentDigest(prior, "next task")
	tokens, blocks := d.snapshot()

	digestKindList(t, blocks, []string{
		agentcore.SubAgentBlockUser,
		agentcore.SubAgentBlockThinking,
		agentcore.SubAgentBlockText,
		agentcore.SubAgentBlockToolCall,
		agentcore.SubAgentBlockCompaction,
		agentcore.SubAgentBlockUser,
	})

	// The tool call block carries its result's cost too: call(4) + result(3).
	wantTokens := []int{3, 3, 2, 7, 2, 3}
	for i, want := range wantTokens {
		if blocks[i].Tokens != want {
			t.Errorf("block[%d] (%s) tokens = %d, want %d", i, blocks[i].Kind, blocks[i].Tokens, want)
		}
		if !blocks[i].Done {
			t.Errorf("block[%d] (%s) not marked done", i, blocks[i].Kind)
		}
		if blocks[i].Seq != i+1 {
			t.Errorf("block[%d] Seq = %d, want %d (globally increasing)", i, blocks[i].Seq, i+1)
		}
	}
	call := blocks[3]
	if call.ToolCallID != "call-1" || call.ToolName != "read" {
		t.Errorf("tool call block = %+v, want call-1/read", call)
	}
	if call.Detail != "a" {
		t.Errorf("tool call Detail = %q, want the path argument", call.Detail)
	}
	if call.Result != "file body" {
		t.Errorf("tool call Result = %q, want the merged tool output", call.Result)
	}
	// Text and reasoning carry a bounded opening preview plus their cost. The
	// full transcript body is stored independently in the transcript store.
	if blocks[1].Detail != "pondering" || blocks[2].Detail != "looking" {
		t.Errorf("text/thinking Detail = %q/%q, want their first-line previews", blocks[1].Detail, blocks[2].Detail)
	}
	if blocks[1].Tokens <= 0 || blocks[2].Tokens <= 0 {
		t.Errorf("text/thinking Tokens = %d/%d, want their cost", blocks[1].Tokens, blocks[2].Tokens)
	}
	if blocks[0].Detail != "first prompt" {
		t.Errorf("user Detail = %q, want the prompt", blocks[0].Detail)
	}

	// The total must be the same context estimate the parent meter would produce
	// for the message list the child actually starts with.
	all := append(append(agentcore.MessageList{}, prior...), digestUserText("next task"))
	if want := compaction.EstimateContextTokens(all).Tokens; tokens != want {
		t.Errorf("initial tokens = %d, want %d (EstimateContextTokens)", tokens, want)
	}
}

// TestSubAgentDigestStreamingUpserts verifies a growing assistant partial updates
// the blocks it already has instead of appending new ones: block count and Seq
// stay put while pending (and so the total) follows the partial's size.
func TestSubAgentDigestStreamingUpserts(t *testing.T) {
	d := newSubAgentDigest(nil, "do work") // the prompt costs 7 chars -> 2 tokens
	if tokens, _ := d.snapshot(); tokens != 2 {
		t.Fatalf("initial tokens = %d, want 2", tokens)
	}

	d.observe(agentcore.MessageStartEvent{Message: digestAssistant(agentcore.NewThinkingContent("aaa"))})
	tokens, blocks := d.snapshot()
	digestKindList(t, blocks, []string{agentcore.SubAgentBlockUser, agentcore.SubAgentBlockThinking})
	if tokens != 3 { // 2 + ceil(3/4)
		t.Errorf("after start tokens = %d, want 3", tokens)
	}
	thinkingSeq := blocks[1].Seq
	if blocks[1].Done {
		t.Error("streaming block marked done before the message ended")
	}

	d.observe(agentcore.MessageUpdateEvent{Message: digestAssistant(agentcore.NewThinkingContent("aaaaaa"))})
	tokens, blocks = d.snapshot()
	digestKindList(t, blocks, []string{agentcore.SubAgentBlockUser, agentcore.SubAgentBlockThinking})
	if tokens != 4 { // 2 + ceil(6/4)
		t.Errorf("after update tokens = %d, want 4", tokens)
	}
	if blocks[1].Seq != thinkingSeq {
		t.Errorf("upserted block Seq = %d, want unchanged %d", blocks[1].Seq, thinkingSeq)
	}
	if blocks[1].Tokens != 2 {
		t.Errorf("upserted thinking tokens = %d, want 2", blocks[1].Tokens)
	}

	// A new content block appears at the next index: it is appended once, while
	// the earlier block keeps its identity.
	partial := digestAssistant(
		agentcore.NewThinkingContent("aaaaaa"),
		agentcore.NewTextContent("bbb"),
	)
	d.observe(agentcore.MessageUpdateEvent{Message: partial})
	tokens, blocks = d.snapshot()
	digestKindList(t, blocks, []string{
		agentcore.SubAgentBlockUser,
		agentcore.SubAgentBlockThinking,
		agentcore.SubAgentBlockText,
	})
	if blocks[1].Seq != thinkingSeq {
		t.Errorf("thinking block Seq = %d, want unchanged %d", blocks[1].Seq, thinkingSeq)
	}
	if want := 2 + compaction.EstimateTokens(partial); tokens != want {
		t.Errorf("streaming tokens = %d, want %d (prompt + pending partial)", tokens, want)
	}
}

// TestSubAgentDigestUsageReplacesEstimates verifies a completed turn's provider
// usage is authoritative: the total becomes Input+Output and the estimates before
// it are dropped, while an error/aborted or zero usage falls back to estimating
// the final message.
func TestSubAgentDigestUsageReplacesEstimates(t *testing.T) {
	d := newSubAgentDigest(nil, "hi") // 2 chars -> 1 token
	final := digestAssistant(agentcore.NewTextContent("the answer is here"))
	final.StopReason = agentcore.StopReasonEndTurn
	final.Usage = &agentcore.Usage{InputTokens: 100, OutputTokens: 20}
	d.observe(agentcore.MessageEndEvent{Message: final})

	tokens, blocks := d.snapshot()
	if tokens != 120 {
		t.Errorf("tokens after usage turn = %d, want 120 (usage replaces the estimate)", tokens)
	}
	if !blocks[len(blocks)-1].Done {
		t.Error("landed assistant block not marked done")
	}

	// An error turn's usage measured a request that failed, so it is not usable:
	// the estimate of the message itself has to carry the size instead.
	d2 := newSubAgentDigest(nil, "hi")
	failed := digestAssistant(agentcore.NewTextContent("partial reply"))
	failed.StopReason = agentcore.StopReasonError
	failed.Usage = &agentcore.Usage{InputTokens: 900, OutputTokens: 0}
	d2.observe(agentcore.MessageEndEvent{Message: failed})
	if got, want := mustTokens(t, d2), 1+compaction.EstimateTokens(failed); got != want {
		t.Errorf("tokens after error turn = %d, want %d (estimate, not usage)", got, want)
	}

	// A zero usage block (a provider that reports nothing) behaves the same way.
	d3 := newSubAgentDigest(nil, "hi")
	noUsage := digestAssistant(agentcore.NewTextContent("reply"))
	noUsage.StopReason = agentcore.StopReasonEndTurn
	d3.observe(agentcore.MessageEndEvent{Message: noUsage})
	if got, want := mustTokens(t, d3), 1+compaction.EstimateTokens(noUsage); got != want {
		t.Errorf("tokens after no-usage turn = %d, want %d", got, want)
	}
}

// TestSubAgentDigestToolResultMergesIntoToolCall verifies a finished tool call
// does not add a second row: the result lands on the call's own block, filling
// Result/Failed and growing its token cost by the output's size. A call is
// streamed first, exactly as the loop emits it.
func TestSubAgentDigestToolResultMergesIntoToolCall(t *testing.T) {
	d := newSubAgentDigest(nil, "hi")
	d.observe(agentcore.MessageStartEvent{Message: digestAssistant(
		agentcore.NewToolCallContent("call-9", "bash", json.RawMessage(`{"command":"ls -la"}`)),
	)})
	d.observe(agentcore.MessageEndEvent{Message: digestAssistant(
		agentcore.NewToolCallContent("call-9", "bash", json.RawMessage(`{"command":"ls -la"}`)),
	)})
	_, before := d.snapshot()
	callTokens := before[len(before)-1].Tokens
	tokensBefore := mustTokens(t, d)

	d.observe(agentcore.ToolExecutionEndEvent{
		ToolCallID: "call-9",
		ToolName:   "bash",
		Result:     agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("total 0\n")}},
	})

	after, blocks := d.snapshot()
	if len(blocks) != len(before) {
		t.Fatalf("block count = %d, want %d (a result must not add a row)", len(blocks), len(before))
	}
	call := blocks[len(blocks)-1]
	if call.Kind != agentcore.SubAgentBlockToolCall {
		t.Fatalf("last block kind = %q, want the tool call", call.Kind)
	}
	if call.ToolCallID != "call-9" || call.ToolName != "bash" {
		t.Errorf("tool call block = %+v, want call-9/bash", call)
	}
	if call.Detail != "ls -la" {
		t.Errorf("Detail = %q, want the command", call.Detail)
	}
	if call.Result != "total 0" {
		t.Errorf("Result = %q, want the output's first line", call.Result)
	}
	if call.Failed {
		t.Error("a successful result marked the call failed")
	}
	if !call.Done {
		t.Error("tool call not marked done after its result")
	}
	if want := callTokens + 2; call.Tokens != want { // "total 0\n" is 8 chars
		t.Errorf("block tokens = %d, want %d (call + output)", call.Tokens, want)
	}
	if after != tokensBefore+2 {
		t.Errorf("tokens = %d, want %d (previous + tool output)", after, tokensBefore+2)
	}

	// A re-announced result replaces the outcome instead of appending or
	// double-counting.
	d.observe(agentcore.ToolExecutionEndEvent{
		ToolCallID: "call-9",
		ToolName:   "bash",
		Result:     agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("total 4\n")}},
		IsError:    true,
	})
	after2, blocks2 := d.snapshot()
	if len(blocks2) != len(blocks) {
		t.Fatalf("re-announced result added a row: %d -> %d", len(blocks), len(blocks2))
	}
	call = blocks2[len(blocks2)-1]
	if !call.Failed || call.Result != "error: total 4" {
		t.Errorf("replayed result = %+v, want the failed outcome to replace the first", call)
	}
	if after2 != after {
		t.Errorf("tokens = %d, want %d (same-size replay does not double-count)", after2, after)
	}
}

// TestSubAgentDigestToolResultWithoutCall verifies a result whose call never
// entered the chain (a transcript replayed mid-call) still shows up as its own
// block instead of being dropped.
func TestSubAgentDigestToolResultWithoutCall(t *testing.T) {
	d := newSubAgentDigest(nil, "hi")
	tokensBefore := mustTokens(t, d)
	d.observe(agentcore.ToolExecutionEndEvent{
		ToolCallID: "orphan",
		ToolName:   "read",
		Result:     agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("body")}},
	})
	tokens, blocks := d.snapshot()
	last := blocks[len(blocks)-1]
	if last.Kind != agentcore.SubAgentBlockToolResult || last.ToolName != "read" {
		t.Fatalf("orphan result block = %+v, want a tool_result for read", last)
	}
	if last.Result != "body" {
		t.Errorf("Result = %q, want the output", last.Result)
	}
	if tokens != tokensBefore+1 {
		t.Errorf("tokens = %d, want %d", tokens, tokensBefore+1)
	}
}

// TestSubAgentDigestCompaction verifies a successful compaction adopts the size it
// left behind (dropping every estimate before it) and is shown as one checkpoint
// block, while a failed compaction records nothing at all.
func TestSubAgentDigestCompaction(t *testing.T) {
	d := newSubAgentDigest(nil, "hi")
	d.observe(agentcore.CompactionEvent{
		Reason:       "threshold",
		TokensBefore: 90_000,
		TokensAfter:  12_000,
		Summary:      "a summary of the earlier work",
	})

	tokens, blocks := d.snapshot()
	if tokens != 12_000 {
		t.Errorf("tokens after compaction = %d, want 12000 (TokensAfter is authoritative)", tokens)
	}
	last := blocks[len(blocks)-1]
	if last.Kind != agentcore.SubAgentBlockCompaction {
		t.Fatalf("last block kind = %q, want %q", last.Kind, agentcore.SubAgentBlockCompaction)
	}
	if !last.Done {
		t.Error("compaction block not marked done")
	}
	if want := compaction.EstimateTokens(agentcore.CompactionMessage{Summary: "a summary of the earlier work"}); last.Tokens != want {
		t.Errorf("compaction block tokens = %d, want %d", last.Tokens, want)
	}

	// A failed attempt reports the unchanged context: no block, no accounting.
	blocksBefore, tokensBefore := len(blocks), tokens
	d.observe(agentcore.CompactionEvent{Reason: "threshold", ErrorMessage: "provider said no", TokensBefore: 12_000, TokensAfter: 12_000})
	if gotTokens, got := d.snapshot(); gotTokens != tokensBefore || len(got) != blocksBefore {
		t.Errorf("failed compaction changed the digest: tokens %d -> %d, blocks %d -> %d",
			tokensBefore, gotTokens, blocksBefore, len(got))
	}
}

// TestSubAgentDigestSnapshotCopies verifies snapshot hands out a copy: mutating the
// returned blocks (or appending to the slice) cannot reach the digest's own chain.
func TestSubAgentDigestSnapshotCopies(t *testing.T) {
	d := newSubAgentDigest(nil, "hi")
	_, first := d.snapshot()
	if len(first) != 1 {
		t.Fatalf("initial block count = %d, want 1", len(first))
	}
	first[0].Kind = "tampered"
	first[0].Tokens = 9_999
	first = append(first, agentcore.SubAgentBlock{Kind: "tampered"})

	_, second := d.snapshot()
	if len(second) != 1 {
		t.Fatalf("block count after snapshot append = %d, want 1", len(second))
	}
	if second[0].Kind != agentcore.SubAgentBlockUser || second[0].Tokens != 1 {
		t.Errorf("digest block = %+v, want the original user block", second[0])
	}
}

// TestSubAgentDigestIgnoresActivity verifies events carrying no outline or token
// signal leave the digest untouched: activity is the parent's business.
func TestSubAgentDigestIgnoresActivity(t *testing.T) {
	d := newSubAgentDigest(nil, "hi")
	tokensBefore, blocksBefore := d.snapshot()
	for _, ev := range []agentcore.AgentEvent{
		agentcore.TurnStartEvent{},
		agentcore.ToolExecutionStartEvent{ToolCallID: "call-1", ToolName: "read"},
		agentcore.ToolExecutionUpdateEvent{ToolCallID: "call-1", ToolName: "read"},
		agentcore.TelemetryEvent{Turns: 3},
		agentcore.SubAgentEndEvent{ToolCallID: "call-1"},
	} {
		d.observe(ev)
	}
	tokensAfter, blocksAfter := d.snapshot()
	if tokensAfter != tokensBefore || len(blocksAfter) != len(blocksBefore) {
		t.Errorf("ignored events changed the digest: tokens %d -> %d, blocks %d -> %d",
			tokensBefore, tokensAfter, len(blocksBefore), len(blocksAfter))
	}
}

// TestToolSubjectPinsEachToolArgument covers the per-tool summary the inspector
// shows: the file a read/edit/write touches, the command a bash call runs, the
// pattern a grep searches for. A future tool keeps working through the generic
// string fallback.
func TestToolSubjectPinsEachToolArgument(t *testing.T) {
	cases := []struct {
		name string
		args string
		want string
	}{
		{"read", `{"path":"internal/parse.go"}`, "internal/parse.go"},
		{"edit", `{"path":"a.go","old_string":"x","new_string":"y"}`, "a.go"},
		{"write", `{"path":"new.md","content":"body"}`, "new.md"},
		{"view_image", `{"path":"shot.png"}`, "shot.png"},
		{"bash", `{"command":"go test ./..."}`, "go test ./..."},
		{"grep", `{"pattern":"TODO","path":"internal"}`, "TODO  in internal"},
		{"grep", `{"pattern":"TODO"}`, "TODO"},
		{"find", `{"glob":"*.go"}`, "*.go"},
		{"webfetch", `{"url":"https://pi.dev/docs"}`, "https://pi.dev/docs"},
		{"websearch", `{"query":"go context"}`, "go context"},
		{"task", `{"description":"audit deps"}`, "audit deps"},
		{"todo", `{"todos":[{"content":"write tests","status":"pending"},{"content":"ship","status":"pending"}]}`, "write tests (1 of 2)"},
		// An unknown/plugin tool still shows its first string argument, chosen in
		// sorted key order so the value is stable across frames.
		{"mcp_thing", `{"zzz":"second","aaa":"first"}`, "first"},
		// Malformed argument JSON (a truncated model stream) is shown verbatim.
		{"bash", `{"command":"go te`, `{"command":"go te`},
		{"read", ``, ""},
	}
	for _, tc := range cases {
		if got := toolSubject(tc.name, json.RawMessage(tc.args)); got != tc.want {
			t.Errorf("toolSubject(%q, %s) = %q, want %q", tc.name, tc.args, got, tc.want)
		}
	}
}

// TestClipDetailKeepsOneBoundedLine verifies the preview rule: first non-empty
// line, tabs flattened, control bytes dropped, and a hard rune cap with an
// ellipsis so a pasted command cannot bloat the wire event.
func TestClipDetailKeepsOneBoundedLine(t *testing.T) {
	if got := clipDetail("\n\n  first line  \nsecond line"); got != "first line" {
		t.Errorf("clipDetail multi-line = %q, want the first non-empty line", got)
	}
	if got := clipDetail("a\tb\x07c"); got != "a bc" {
		t.Errorf("clipDetail control bytes = %q, want them flattened/dropped", got)
	}
	if got := clipDetail(""); got != "" {
		t.Errorf("clipDetail empty = %q, want empty", got)
	}
	long := strings.Repeat("x", agentcore.SubAgentDetailMaxRunes*2)
	got := clipDetail(long)
	runes := []rune(got)
	if len(runes) != agentcore.SubAgentDetailMaxRunes {
		t.Errorf("clipDetail long length = %d runes, want %d", len(runes), agentcore.SubAgentDetailMaxRunes)
	}
	if !strings.HasSuffix(got, "…") {
		t.Errorf("clipDetail long = %q, want a trailing ellipsis", got)
	}
}

func TestClipDetailBoundedSemantics(t *testing.T) {
	maxRunes := agentcore.SubAgentDetailMaxRunes
	if got := clipDetail("a\rb"); got != "ab" {
		t.Errorf("bare CR = %q, want deleted control byte", got)
	}
	if got := clipDetail("\r\n\n  first  \nsecond"); got != "first" {
		t.Errorf("leading blank lines = %q, want first non-empty line", got)
	}
	// Confirmed exactly 160 runes plus trimmable spaces inside the scan budget
	// must not get an ellipsis.
	exact := strings.Repeat("x", maxRunes)
	if got := clipDetail(exact + "   \nnext"); got != exact {
		t.Errorf("exact bound = %q, want no ellipsis (len=%d)", got, len([]rune(got)))
	}
	// Exhausting the fixed scan budget inside the first line cannot confirm that
	// the tail is only trimmable whitespace, so truncation gets an ellipsis even
	// when the collected prefix already reached the rune cap.
	budgetSpace := exact + strings.Repeat(" ", subAgentDetailMaxScanBytes)
	got := clipDetail(budgetSpace)
	if want := strings.Repeat("x", maxRunes-1) + "…"; got != want {
		t.Errorf("budget-exhausted 160x+spaces = %q, want %q", got, want)
	}
	// Non-space content past the rune cap must not trim spaces that are inside
	// the capped prefix.
	internal := strings.Repeat("x", maxRunes-2) + "  y"
	got = clipDetail(internal)
	if want := strings.Repeat("x", maxRunes-2) + " " + "…"; got != want {
		t.Errorf("overflow with internal space = %q, want %q", got, want)
	}
	// Invalid UTF-8 bytes each become one U+FFFD; valid U+FFFD is preserved.
	if got := clipDetail("ok\xffbad"); got != "ok\ufffdbad" {
		t.Errorf("invalid UTF-8 = %q, want per-byte U+FFFD", got)
	}
	if got := clipDetail("\ufffd"); got != "\ufffd" {
		t.Errorf("valid U+FFFD = %q, want preserved", got)
	}
	// A valid multi-byte rune straddling the scan budget is never split.
	cross := strings.Repeat("a", subAgentDetailMaxScanBytes-1) + "é"
	got = clipDetail(cross)
	if strings.ContainsRune(got, utf8.RuneError) {
		t.Errorf("boundary split produced RuneError: %q", got)
	}
	if !strings.HasSuffix(got, "…") {
		t.Errorf("boundary-crossing line = %q, want ellipsis", got)
	}
	// A line with no non-empty content inside the budget is empty.
	if got := clipDetail(strings.Repeat(" ", subAgentDetailMaxScanBytes+10)); got != "" {
		t.Errorf("whitespace-only = %q, want empty", got)
	}
}

func BenchmarkClipDetailLongSingleLine(b *testing.B) {
	input := strings.Repeat("x", 4<<20)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = clipDetail(input)
	}
}

func BenchmarkClipDetailManyLines(b *testing.B) {
	input := strings.Repeat("\n\n  short line\n", 200000)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = clipDetail(input)
	}
}

// TestToolResultDetailErrorPrefix verifies a failed result is recognizable as an
// error on the call's line, and an image-only result still names its type.
func TestToolResultDetailErrorPrefix(t *testing.T) {
	content := agentcore.ContentList{agentcore.NewTextContent("\n  boom: exit status 1\nmore")}
	if got := toolResultDetail(content, true); got != "error: boom: exit status 1" {
		t.Errorf("error detail = %q", got)
	}
	if got := toolResultDetail(content, false); got != "boom: exit status 1" {
		t.Errorf("success detail = %q", got)
	}
	img := agentcore.ContentList{agentcore.NewImageContent("data", "image/png")}
	if got := toolResultDetail(img, false); got != "image image/png" {
		t.Errorf("image detail = %q", got)
	}
}

// TestToolSubjectUsesCallDescription pins what the sub-agent inspector shows for a
// tool call: the call's own description, for every tool, with the per-tool argument
// summary only as the fallback when a call predates the contract.
func TestToolSubjectUsesCallDescription(t *testing.T) {
	withDesc := toolSubject("bash", json.RawMessage(`{"command":"npm run dev","description":"start the dev server"}`))
	if withDesc != "start the dev server" {
		t.Errorf("detail = %q, want just the description", withDesc)
	}
	if got := toolSubject("bash", json.RawMessage(`{"command":"npm run dev"}`)); got != "npm run dev" {
		t.Errorf("detail without a description = %q, want the command fallback", got)
	}
	// The rule is tool-agnostic: a tool the digest has no case for still leads with
	// its description rather than its first string argument.
	unknown := toolSubject("some_future_tool", json.RawMessage(`{"zeta":"z","alpha":"a","description":"check the thing"}`))
	if unknown != "check the thing" {
		t.Errorf("detail = %q, want the description for a tool with no case of its own", unknown)
	}
}
