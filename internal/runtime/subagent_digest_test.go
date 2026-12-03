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
	"testing"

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
		if got := metaTokens(c.c); got != c.want {
			t.Errorf("%s: metaTokens = %d, want %d", c.name, got, c.want)
		}
	}
}

// TestSubAgentDigestInitialChain verifies the starting context: prior transcript
// then the delegated prompt, one block per user text/image, per assistant content
// block, one per tool result and one per checkpoint, Seq globally increasing,
// every block landed, and the token total equal to the parent context estimate.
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
		agentcore.SubAgentBlockToolResult,
		agentcore.SubAgentBlockCompaction,
		agentcore.SubAgentBlockUser,
	})

	wantTokens := []int{3, 3, 2, 4, 3, 2, 3}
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
	if blocks[3].ToolCallID != "call-1" || blocks[3].ToolName != "read" {
		t.Errorf("tool call block = %+v, want call-1/read", blocks[3])
	}
	if blocks[4].ToolCallID != "call-1" || blocks[4].ToolName != "read" {
		t.Errorf("tool result block = %+v, want call-1/read", blocks[4])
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

// TestSubAgentDigestToolResult verifies a finished tool call adds exactly one
// tool_result metadata block carrying the call id, the tool name and the content
// cost, and that the cost joins the estimated context.
func TestSubAgentDigestToolResult(t *testing.T) {
	d := newSubAgentDigest(nil, "hi")
	before := mustTokens(t, d)
	d.observe(agentcore.ToolExecutionEndEvent{
		ToolCallID: "call-9",
		ToolName:   "bash",
		Result:     agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("total 0\n")}},
	})

	after, blocks := d.snapshot()
	last := blocks[len(blocks)-1]
	if last.Kind != agentcore.SubAgentBlockToolResult {
		t.Fatalf("last block kind = %q, want %q", last.Kind, agentcore.SubAgentBlockToolResult)
	}
	if last.ToolCallID != "call-9" || last.ToolName != "bash" {
		t.Errorf("tool result block = %+v, want call-9/bash", last)
	}
	if !last.Done {
		t.Error("tool result block not marked done")
	}
	if want := 2; last.Tokens != want { // "total 0\n" is 8 chars
		t.Errorf("tool result tokens = %d, want %d", last.Tokens, want)
	}
	if after != before+last.Tokens {
		t.Errorf("tokens = %d, want %d (previous + tool result)", after, before+last.Tokens)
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
