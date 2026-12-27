package acp

// Independent adversarial tests for the session/load history replay
// (spec-acp-osc §3.7), driven through replayHistory on a capturing connection so
// each assertion is about the wire updates, not about internals:
//
//   - the same history replayed twice produces byte-identical updates (stable
//     messageId, stable order, stable fields);
//   - a large history is written one update per notification, in order, with no
//     oversized frame;
//   - an empty history writes nothing at all;
//   - an orphan tool result completes its own card once, and a repeated result
//     for a closed card is ignored;
//   - a duplicate tool-call id is announced exactly once;
//   - a compaction checkpoint between a call and its result neither emits an
//     update nor breaks the pairing;
//   - replay truncation is exactly the live tool-result truncation (same cap,
//     same suffix, UTF-8 safe);
//   - image tool results survive as image blocks;
//   - redacted/empty thinking blocks produce no thought chunk;
//   - a card whose result never arrived is failed at the END of the history.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/roberChen/pigo/internal/agentcore"
)

// replayUpdates runs replayHistory on a fresh capturing session and returns the
// decoded update objects in wire order.
func replayUpdates(t *testing.T, hist agentcore.MessageList) []map[string]any {
	t.Helper()
	sess, buf := newReplaySession(t)
	if err := sess.replayHistory(context.Background(), hist); err != nil {
		t.Fatalf("replayHistory: %v", err)
	}
	var out []map[string]any
	for _, n := range notes(t, buf) {
		out = append(out, n.Params.Update)
	}
	return out
}

// updateKindOf reads the sessionUpdate discriminant of one decoded update.
func updateKindOf(u map[string]any) string {
	s, _ := u["sessionUpdate"].(string)
	return s
}

// updateTextOf reads update.content.text.
func updateTextOf(u map[string]any) string {
	content, _ := u["content"].(map[string]any)
	s, _ := content["text"].(string)
	return s
}

// contentTextOf reads the first tool-call content text of a tool_call/update.
func contentTextOf(t *testing.T, u map[string]any) string {
	t.Helper()
	items, ok := u["content"].([]any)
	if !ok || len(items) == 0 {
		t.Fatalf("update has no content: %v", u)
	}
	first, ok := items[0].(map[string]any)
	if !ok {
		t.Fatalf("content[0] is not an object: %v", items[0])
	}
	inner, ok := first["content"].(map[string]any)
	if !ok {
		t.Fatalf("content[0].content is not an object: %v", first)
	}
	text, _ := inner["text"].(string)
	return text
}

func richReplayHistory() agentcore.MessageList {
	long := strings.Repeat("é", maxToolResultBytes+100)
	return agentcore.MessageList{
		agentcore.UserMessage{Content: agentcore.ContentList{
			agentcore.TextContent{Text: "hello"},
			agentcore.ImageContent{Data: "aGVsbG8=", MimeType: "image/png"},
		}},
		agentcore.UserMessage{Origin: agentcore.UserMessageOriginSubAgentReport, Content: agentcore.ContentList{
			agentcore.TextContent{Text: "report"},
		}},
		agentcore.AssistantMessage{Content: agentcore.ContentList{
			agentcore.ThinkingContent{Thinking: "weigh it"},
			agentcore.ThinkingContent{Thinking: "secret", Redacted: true},
			agentcore.TextContent{Text: "answer"},
			agentcore.ToolCallContent{ID: "c1", Name: "bash", Arguments: json.RawMessage(`{"command":"ls"}`)},
		}},
		agentcore.ToolResultMessage{ToolCallID: "c1", ToolName: "bash", Content: agentcore.ContentList{
			agentcore.ImageContent{Data: "aW1n", MimeType: "image/jpeg"},
		}},
		agentcore.CompactionMessage{Summary: "everything before"},
		agentcore.AssistantMessage{Content: agentcore.ContentList{
			agentcore.ToolCallContent{ID: "c2", Name: "read", Arguments: json.RawMessage(`{"path":"x.go"}`)},
		}},
		agentcore.ToolResultMessage{ToolCallID: "c2", ToolName: "read", IsError: true, Content: agentcore.ContentList{
			agentcore.TextContent{Text: long},
		}},
		agentcore.ToolResultMessage{ToolCallID: "orphan", ToolName: "grep", IsError: true, Content: agentcore.ContentList{
			agentcore.TextContent{Text: "blocked"},
		}},
		agentcore.AssistantMessage{Content: agentcore.ContentList{
			agentcore.ToolCallContent{ID: "c3", Name: "write", Arguments: json.RawMessage(`{"path":"y.go"}`)},
		}},
	}
}

// TestA2ReplayIsIdenticalAcrossTwoLoads pins spec §3.7: replaying the same
// history twice yields the same updates — same messageIds, same order, same
// fields. A client that loads a session again must not see the conversation
// reshuffled.
func TestA2ReplayIsIdenticalAcrossTwoLoads(t *testing.T) {
	hist := richReplayHistory()
	first := replayUpdates(t, hist)
	second := replayUpdates(t, hist)
	if len(first) == 0 {
		t.Fatalf("the history replayed nothing")
	}
	if len(first) != len(second) {
		t.Fatalf("replay lengths differ: %d vs %d", len(first), len(second))
	}
	for i := range first {
		a, _ := json.Marshal(first[i])
		b, _ := json.Marshal(second[i])
		if string(a) != string(b) {
			t.Fatalf("update %d differs between two loads:\n first: %s\nsecond: %s", i, a, b)
		}
	}
}

// TestA2ReplayLargeHistoryIsOrderedAndFramed pins spec §3.7's size rule: a long
// history is written one update per notification in conversation order, never
// batched into one huge frame.
func TestA2ReplayLargeHistoryIsOrderedAndFramed(t *testing.T) {
	const n = 400
	hist := make(agentcore.MessageList, 0, n)
	for i := 0; i < n; i++ {
		text := "chunk-" + pad3(i%1000)
		if i%2 == 0 {
			hist = append(hist, agentcore.UserMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: text}}})
		} else {
			hist = append(hist, agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: text}}})
		}
	}
	sess, buf := newReplaySession(t)
	if err := sess.replayHistory(context.Background(), hist); err != nil {
		t.Fatalf("replayHistory: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != n {
		t.Fatalf("wrote %d lines, want %d (one update per message)", len(lines), n)
	}
	for i, line := range lines {
		if len(line) > 2048 {
			t.Fatalf("line %d is %d bytes, want one small notification per update", i, len(line))
		}
		var note replayNote
		if err := json.Unmarshal([]byte(line), &note); err != nil {
			t.Fatalf("line %d is not JSON: %v", i, err)
		}
		wantKind := UpdateUserMessageChunk
		if i%2 == 1 {
			wantKind = UpdateAgentMessageChunk
		}
		if got := updateKindOf(note.Params.Update); got != wantKind {
			t.Fatalf("line %d kind = %q, want %q", i, got, wantKind)
		}
		if got, want := updateTextOf(note.Params.Update), "chunk-"+pad3(i%1000); got != want {
			t.Fatalf("line %d text = %q, want %q (conversation order)", i, got, want)
		}
		if got, want := note.Params.Update["messageId"], replayMessageID(i+1); got != want {
			t.Fatalf("line %d messageId = %v, want %q", i, got, want)
		}
	}
}

// TestA2ReplayEmptyHistoryWritesNothing pins spec §3.7: a session with no
// history produces no updates at all (and no spurious tool_call_update).
func TestA2ReplayEmptyHistoryWritesNothing(t *testing.T) {
	if got := replayUpdates(t, nil); len(got) != 0 {
		t.Fatalf("empty history replayed %d updates: %v", len(got), got)
	}
	// A history of only a compaction checkpoint is as empty as it gets.
	got := replayUpdates(t, agentcore.MessageList{agentcore.CompactionMessage{Summary: "s"}})
	if len(got) != 0 {
		t.Fatalf("compaction-only history replayed %d updates: %v", len(got), got)
	}
}

// TestA2ReplayOrphanResultCompletesItsOwnCardOnce pins spec §3.7: a tool result
// whose call never appeared in the history gets a complete tool_call card
// (failed/completed) instead of an orphan update, and a repeated result for the
// same call does not reopen or duplicate it.
func TestA2ReplayOrphanResultCompletesItsOwnCardOnce(t *testing.T) {
	hist := agentcore.MessageList{
		agentcore.ToolResultMessage{ToolCallID: "ghost", ToolName: "bash", IsError: true, Content: agentcore.ContentList{
			agentcore.TextContent{Text: "blocked by policy"},
		}},
		agentcore.ToolResultMessage{ToolCallID: "ghost", ToolName: "bash", Content: agentcore.ContentList{
			agentcore.TextContent{Text: "second result"},
		}},
	}
	got := replayUpdates(t, hist)
	if len(got) != 1 {
		t.Fatalf("updates = %d (%v), want exactly one complete tool_call", len(got), got)
	}
	u := got[0]
	if k := updateKindOf(u); k != UpdateToolCall {
		t.Errorf("kind = %q, want %q", k, UpdateToolCall)
	}
	if u["toolCallId"] != "ghost" {
		t.Errorf("toolCallId = %v, want ghost", u["toolCallId"])
	}
	if u["status"] != ToolStatusFailed {
		t.Errorf("status = %v, want failed", u["status"])
	}
	if u["title"] != "bash" {
		t.Errorf("title = %v, want the tool name", u["title"])
	}
	if got := contentTextOf(t, u); got != "blocked by policy" {
		t.Errorf("content text = %q, want the first result", got)
	}
	if kind := u["kind"]; kind != "execute" {
		t.Errorf("kind = %v, want execute for bash", kind)
	}
}

// TestA2ReplayDuplicateToolCallIDIsAnnouncedOnce pins the idempotence rule of
// §3.6/§3.7: the same toolCallId appearing twice in the history is announced
// with one tool_call; the trailing unfinished-card pass closes it once.
func TestA2ReplayDuplicateToolCallIDIsAnnouncedOnce(t *testing.T) {
	hist := agentcore.MessageList{
		agentcore.AssistantMessage{Content: agentcore.ContentList{
			agentcore.ToolCallContent{ID: "dup", Name: "bash", Arguments: json.RawMessage(`{"command":"one"}`)},
		}},
		agentcore.AssistantMessage{Content: agentcore.ContentList{
			agentcore.ToolCallContent{ID: "dup", Name: "bash", Arguments: json.RawMessage(`{"command":"two"}`)},
		}},
	}
	got := replayUpdates(t, hist)
	if len(got) != 2 {
		t.Fatalf("updates = %d (%v), want the one tool_call plus one failed close", len(got), got)
	}
	if updateKindOf(got[0]) != UpdateToolCall || updateKindOf(got[1]) != UpdateToolCallUpdate {
		t.Fatalf("kinds = %q, %q, want tool_call then tool_call_update", updateKindOf(got[0]), updateKindOf(got[1]))
	}
	if got[1]["status"] != ToolStatusFailed {
		t.Errorf("closing status = %v, want failed", got[1]["status"])
	}
}

// TestA2ReplayCompactionDoesNotBreakCardPairing pins the deliberate deviation of
// §3.7 (a compaction checkpoint produces no update) in the case that matters:
// the checkpoint sits between a tool call and its result, so the open card must
// still pair with the following result.
func TestA2ReplayCompactionDoesNotBreakCardPairing(t *testing.T) {
	hist := agentcore.MessageList{
		agentcore.AssistantMessage{Content: agentcore.ContentList{
			agentcore.ToolCallContent{ID: "c1", Name: "bash", Arguments: json.RawMessage(`{"command":"ls"}`)},
		}},
		agentcore.CompactionMessage{Summary: "checkpoint"},
		agentcore.ToolResultMessage{ToolCallID: "c1", ToolName: "bash", Content: agentcore.ContentList{
			agentcore.TextContent{Text: "done"},
		}},
	}
	got := replayUpdates(t, hist)
	if len(got) != 2 {
		t.Fatalf("updates = %d (%v), want tool_call then tool_call_update", len(got), got)
	}
	if updateKindOf(got[0]) != UpdateToolCall || updateKindOf(got[1]) != UpdateToolCallUpdate {
		t.Fatalf("kinds = %q, %q", updateKindOf(got[0]), updateKindOf(got[1]))
	}
	if got[1]["status"] != ToolStatusCompleted {
		t.Errorf("status = %v, want completed", got[1]["status"])
	}
	if txt := contentTextOf(t, got[1]); txt != "done" {
		t.Errorf("content = %q, want the paired result", txt)
	}
}

// TestA2ReplayTruncationMatchesTheLivePath pins spec §3.7's "the same cap as a
// live tool result": replaying an over-long result yields exactly what the live
// ToolEnd path sends for the same text — same UTF-8-safe cut, same suffix.
func TestA2ReplayTruncationMatchesTheLivePath(t *testing.T) {
	long := strings.Repeat("é", maxToolResultBytes+500)
	hist := agentcore.MessageList{
		agentcore.AssistantMessage{Content: agentcore.ContentList{
			agentcore.ToolCallContent{ID: "c1", Name: "bash", Arguments: json.RawMessage(`{"command":"x"}`)},
		}},
		agentcore.ToolResultMessage{ToolCallID: "c1", ToolName: "bash", Content: agentcore.ContentList{
			agentcore.TextContent{Text: long},
		}},
	}
	got := replayUpdates(t, hist)
	if len(got) != 2 {
		t.Fatalf("updates = %d, want 2", len(got))
	}
	replayed := contentTextOf(t, got[1])

	live := toolResultContent(long)
	if len(live) != 1 || live[0].Content == nil {
		t.Fatalf("live tool result content = %+v", live)
	}
	if replayed != live[0].Content.Text {
		t.Fatalf("replayed result differs from the live one (replayed %d bytes, live %d bytes)", len(replayed), len(live[0].Content.Text))
	}
	if !utf8.ValidString(replayed) {
		t.Errorf("replayed result is not valid UTF-8")
	}
	if !strings.HasSuffix(replayed, toolResultTruncatedSuffix) {
		t.Errorf("replayed result does not end with the truncation suffix")
	}
	if len(replayed) > maxToolResultBytes+len(toolResultTruncatedSuffix) {
		t.Errorf("replayed result is %d bytes, over the cap", len(replayed))
	}
}

// TestA2ReplayToolResultImageSurvives pins spec §3.7: image blocks of a
// persisted tool result are replayed as ACP image content blocks rather than
// being dropped or turned into text.
func TestA2ReplayToolResultImageSurvives(t *testing.T) {
	hist := agentcore.MessageList{
		agentcore.AssistantMessage{Content: agentcore.ContentList{
			agentcore.ToolCallContent{ID: "img", Name: "view_image", Arguments: json.RawMessage(`{"path":"a.png"}`)},
		}},
		agentcore.ToolResultMessage{ToolCallID: "img", ToolName: "view_image", Content: agentcore.ContentList{
			agentcore.ImageContent{Data: "aGVsbG8=", MimeType: "image/png"},
		}},
	}
	got := replayUpdates(t, hist)
	if len(got) != 2 {
		t.Fatalf("updates = %d, want 2", len(got))
	}
	items, ok := got[1]["content"].([]any)
	if !ok || len(items) != 1 {
		t.Fatalf("tool result content = %v, want one image block", got[1]["content"])
	}
	inner, _ := items[0].(map[string]any)["content"].(map[string]any)
	if inner["type"] != ContentTypeImage {
		t.Errorf("content type = %v, want image", inner["type"])
	}
	if inner["data"] != "aGVsbG8=" || inner["mimeType"] != "image/png" {
		t.Errorf("image block = %v, want the persisted data and mime type", inner)
	}
	if got[1]["status"] != ToolStatusCompleted {
		t.Errorf("status = %v, want completed", got[1]["status"])
	}
}

// TestA2ReplaySkipsRedactedAndEmptyThinking pins spec §3.7: a redacted or empty
// thinking block is skipped (no placeholder thought chunk), while the visible
// text of the same message still replays.
func TestA2ReplaySkipsRedactedAndEmptyThinking(t *testing.T) {
	hist := agentcore.MessageList{
		agentcore.AssistantMessage{Content: agentcore.ContentList{
			agentcore.ThinkingContent{Thinking: "hidden", Redacted: true},
			agentcore.ThinkingContent{Thinking: ""},
			agentcore.TextContent{Text: "visible"},
		}},
	}
	got := replayUpdates(t, hist)
	if len(got) != 1 {
		t.Fatalf("updates = %d (%v), want only the visible message chunk", len(got), got)
	}
	if k := updateKindOf(got[0]); k != UpdateAgentMessageChunk {
		t.Fatalf("kind = %q, want agent_message_chunk", k)
	}
	if txt := updateTextOf(got[0]); txt != "visible" {
		t.Errorf("text = %q, want visible", txt)
	}
}

// TestA2ReplayUnfinishedCardIsFailedAtTheEnd pins spec §3.7: a card whose result
// never arrived is closed with a failed tool_call_update AFTER every replayed
// message — not before later conversation entries that came after the call.
func TestA2ReplayUnfinishedCardIsFailedAtTheEnd(t *testing.T) {
	hist := agentcore.MessageList{
		agentcore.AssistantMessage{Content: agentcore.ContentList{
			agentcore.ToolCallContent{ID: "open", Name: "bash", Arguments: json.RawMessage(`{"command":"sleep"}`)},
		}},
		agentcore.UserMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "later"}}},
		agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "much later"}}},
	}
	got := replayUpdates(t, hist)
	if len(got) != 4 {
		t.Fatalf("updates = %d (%v), want call, later user, later assistant, failed close", len(got), got)
	}
	want := []string{UpdateToolCall, UpdateUserMessageChunk, UpdateAgentMessageChunk, UpdateToolCallUpdate}
	for i, k := range want {
		if updateKindOf(got[i]) != k {
			t.Fatalf("update %d kind = %q, want %q", i, updateKindOf(got[i]), k)
		}
	}
	last := got[3]
	if last["toolCallId"] != "open" {
		t.Errorf("failed close names %v, want open", last["toolCallId"])
	}
	if last["status"] != ToolStatusFailed {
		t.Errorf("status = %v, want failed", last["status"])
	}
	if txt := contentTextOf(t, last); !strings.Contains(txt, "interrupted") {
		t.Errorf("close text = %q, want an interrupted/unknown-result explanation", txt)
	}
}

// TestA2ReplayUserImageAndOriginShareOneMessageID pins spec §3.7: a synthetic
// (Origin != "") user turn is replayed like a real one, every block of one
// message carries the same stable messageId, and an image block keeps its data.
func TestA2ReplayUserImageAndOriginShareOneMessageID(t *testing.T) {
	hist := agentcore.MessageList{
		agentcore.UserMessage{
			Origin: agentcore.UserMessageOriginHookGuidance,
			Content: agentcore.ContentList{
				agentcore.TextContent{Text: "guidance"},
				agentcore.ImageContent{Data: "aW1n", MimeType: "image/png"},
			},
		},
	}
	got := replayUpdates(t, hist)
	if len(got) != 2 {
		t.Fatalf("updates = %d, want one chunk per block", len(got))
	}
	for i, u := range got {
		if k := updateKindOf(u); k != UpdateUserMessageChunk {
			t.Fatalf("update %d kind = %q, want user_message_chunk", i, k)
		}
		if u["messageId"] != replayMessageID(1) {
			t.Errorf("update %d messageId = %v, want %q", i, u["messageId"], replayMessageID(1))
		}
	}
	if got[0]["content"].(map[string]any)["text"] != "guidance" {
		t.Errorf("first chunk = %v", got[0]["content"])
	}
	if got[1]["content"].(map[string]any)["type"] != ContentTypeImage {
		t.Errorf("second chunk = %v, want an image block", got[1]["content"])
	}
}

// TestA2ReplaySkipsCarryForwardAnchor pins the compaction-continuity replay
// deviation: a carry-forward anchor copies a request that is already present
// earlier in the history, so replaying it would duplicate the prompt as a
// second user_message_chunk.
func TestA2ReplaySkipsCarryForwardAnchor(t *testing.T) {
	hist := agentcore.MessageList{
		agentcore.UserMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "ORIGINAL_REQUEST"}}},
		agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "answer"}}},
		agentcore.CompactionMessage{Summary: "summary", CoveredMessages: 2},
		agentcore.UserMessage{Origin: agentcore.UserMessageOriginCompactionCarryForward,
			Content: agentcore.ContentList{agentcore.TextContent{Text: "ORIGINAL_REQUEST"}}},
		agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "after"}}},
	}
	got := replayUpdates(t, hist)
	userChunks := 0
	for _, u := range got {
		if updateKindOf(u) == UpdateUserMessageChunk && updateTextOf(u) == "ORIGINAL_REQUEST" {
			userChunks++
		}
	}
	if userChunks != 1 {
		t.Fatalf("ORIGINAL_REQUEST user chunks = %d, want 1 (anchor must be skipped): %v", userChunks, got)
	}
}
