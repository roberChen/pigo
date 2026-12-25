package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/jsonrpc"
)

// This file unit-tests the session/load history replay (spec-acp-osc §3.7) and
// the emit gate the active-session replay is built on (§4.2, R3-02).

// syncBuffer is a byte buffer safe for concurrent Notify calls (the emit gate
// test runs emitters on their own goroutines).
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// replayNote is one captured session/update notification.
type replayNote struct {
	Method string `json:"method"`
	Params struct {
		SessionID string         `json:"sessionId"`
		Update    map[string]any `json:"update"`
	} `json:"params"`
}

// newReplaySession builds a bare session wired to a connection that captures
// every notification it writes.
func newReplaySession(t *testing.T) (*session, *syncBuffer) {
	t.Helper()
	buf := &syncBuffer{}
	srv := newBareServer()
	sess := newSession(srv, "sess-replay", t.TempDir())
	sess.conn = jsonrpc.NewConn(jsonrpc.ConnConfig{Reader: strings.NewReader(""), Writer: buf})
	sess.state = stateIdle
	return sess, buf
}

// notes decodes the notification lines written so far.
func notes(t *testing.T, buf *syncBuffer) []replayNote {
	t.Helper()
	raw := strings.TrimSpace(buf.String())
	if raw == "" {
		return nil
	}
	lines := strings.Split(raw, "\n")
	out := make([]replayNote, 0, len(lines))
	for i, line := range lines {
		var n replayNote
		if err := json.Unmarshal([]byte(line), &n); err != nil {
			t.Fatalf("notification %d is not JSON: %v (%q)", i, err, line)
		}
		if n.Method != MethodSessionUpdate {
			t.Fatalf("notification %d method = %q, want %q", i, n.Method, MethodSessionUpdate)
		}
		if n.Params.SessionID != "sess-replay" {
			t.Fatalf("notification %d sessionId = %q", i, n.Params.SessionID)
		}
		out = append(out, n)
	}
	return out
}

// stepCancelContext reports nil from Err for the first limit calls and
// context.Canceled afterwards, so a replay can be stopped after a chosen number
// of messages (replayHistory checks once before the loop and once per message).
type stepCancelContext struct {
	context.Context
	mu    sync.Mutex
	calls int
	limit int
}

func (c *stepCancelContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.calls > c.limit {
		return context.Canceled
	}
	return nil
}

func TestReplayHistoryTranslatesEveryMessageKind(t *testing.T) {
	sess, buf := newReplaySession(t)

	hist := agentcore.MessageList{
		// 1: user turn — text + image, with an empty block that must not emit.
		agentcore.UserMessage{Content: agentcore.ContentList{
			agentcore.TextContent{Text: "hello"},
			agentcore.TextContent{Text: ""},
			agentcore.ImageContent{Data: "aGk=", MimeType: "image/png"},
		}},
		// 2: synthetic (harness-injected) user turn — replayed as user_message_chunk.
		agentcore.UserMessage{Origin: agentcore.UserMessageOriginSubAgentReport, Content: agentcore.ContentList{
			agentcore.TextContent{Text: "sub-agent report"},
		}},
		// 3: assistant: empty + redacted thinking skipped, one thought, one text,
		//    one tool call.
		agentcore.AssistantMessage{Content: agentcore.ContentList{
			agentcore.ThinkingContent{Thinking: ""},
			agentcore.ThinkingContent{Thinking: "secret", Redacted: true},
			agentcore.ThinkingContent{Thinking: "let me look"},
			agentcore.TextContent{Text: "reading the file"},
			agentcore.ToolCallContent{ID: "call-1", Name: "read", Arguments: json.RawMessage(`{"path":"a.go"}`)},
		}},
		// 4: the result that closes call-1.
		agentcore.ToolResultMessage{ToolCallID: "call-1", ToolName: "read", Content: agentcore.ContentList{
			agentcore.TextContent{Text: "package a"},
			agentcore.ImageContent{Data: "aW1n", MimeType: "image/png"},
		}},
		// 5: compaction checkpoint — skipped on purpose (spec §3.7).
		agentcore.CompactionMessage{Summary: "summary of earlier turns"},
		// 6: a tool result whose call never appeared in the history.
		agentcore.ToolResultMessage{ToolCallID: "call-orphan", ToolName: "bash", IsError: true, Content: agentcore.ContentList{
			agentcore.TextContent{Text: "exit status 1"},
		}},
		// 7: an assistant tool call with no result at all — failed at the end.
		agentcore.AssistantMessage{Content: agentcore.ContentList{
			agentcore.ToolCallContent{ID: "call-2", Name: "bash", Arguments: json.RawMessage(`{"command":"go test ./..."}`)},
		}},
	}

	if err := sess.replayHistory(context.Background(), hist); err != nil {
		t.Fatalf("replayHistory: %v", err)
	}
	got := notes(t, buf)

	type want struct {
		kind    string
		msgID   string
		text    string
		toolID  string
		toolSt  string
		content string // first text block of content, when checked
	}
	wants := []want{
		{kind: UpdateUserMessageChunk, msgID: "msg-1", text: "hello"},
		{kind: UpdateUserMessageChunk, msgID: "msg-1"}, // image block; text checked below
		{kind: UpdateUserMessageChunk, msgID: "msg-2", text: "sub-agent report"},
		{kind: UpdateAgentThoughtChunk, msgID: "msg-3", text: "let me look"},
		{kind: UpdateAgentMessageChunk, msgID: "msg-3", text: "reading the file"},
		{kind: UpdateToolCall, toolID: "call-1", toolSt: ToolStatusInProgress},
		{kind: UpdateToolCallUpdate, toolID: "call-1", toolSt: ToolStatusCompleted},
		{kind: UpdateToolCall, toolID: "call-orphan", toolSt: ToolStatusFailed},
		{kind: UpdateToolCall, toolID: "call-2", toolSt: ToolStatusInProgress},
		{kind: UpdateToolCallUpdate, toolID: "call-2", toolSt: ToolStatusFailed},
	}
	if len(got) != len(wants) {
		for i, n := range got {
			t.Logf("note %d: %v", i, n.Params.Update)
		}
		t.Fatalf("replayed %d updates, want %d", len(got), len(wants))
	}
	for i, w := range wants {
		u := got[i].Params.Update
		if u["sessionUpdate"] != w.kind {
			t.Errorf("note %d: sessionUpdate = %v, want %q", i, u["sessionUpdate"], w.kind)
		}
		if w.msgID != "" && u["messageId"] != w.msgID {
			t.Errorf("note %d: messageId = %v, want %q", i, u["messageId"], w.msgID)
		}
		if w.text != "" {
			content, _ := u["content"].(map[string]any)
			if content["text"] != w.text {
				t.Errorf("note %d: content.text = %v, want %q", i, content["text"], w.text)
			}
		}
		if w.toolID != "" {
			if u["toolCallId"] != w.toolID {
				t.Errorf("note %d: toolCallId = %v, want %q", i, u["toolCallId"], w.toolID)
			}
			if u["status"] != w.toolSt {
				t.Errorf("note %d: status = %v, want %q", i, u["status"], w.toolSt)
			}
		}
	}

	// The image chunk keeps its data and mime type.
	img := got[1].Params.Update["content"].(map[string]any)
	if img["type"] != ContentTypeImage || img["data"] != "aGk=" || img["mimeType"] != "image/png" {
		t.Errorf("image chunk = %v", img)
	}
	// The replayed tool_call carries title, kind and rawInput derived from the
	// persisted arguments (spec §3.6).
	call := got[5].Params.Update
	if title, _ := call["title"].(string); !strings.Contains(title, "a.go") {
		t.Errorf("call-1 title = %q, want it to summarise the path", title)
	}
	if call["kind"] != ToolKindRead {
		t.Errorf("call-1 kind = %v, want %q", call["kind"], ToolKindRead)
	}
	if raw, _ := call["rawInput"].(map[string]any); raw["path"] != "a.go" {
		t.Errorf("call-1 rawInput = %v, want the persisted arguments", call["rawInput"])
	}
	// The result content maps both blocks onto tool-call content.
	res := got[6].Params.Update
	items, _ := res["content"].([]any)
	if len(items) != 2 {
		t.Fatalf("call-1 result content = %v, want two blocks", res["content"])
	}
	first := items[0].(map[string]any)
	if first["type"] != ToolContentTypeContent {
		t.Errorf("result block type = %v", first["type"])
	}
	inner := first["content"].(map[string]any)
	if inner["type"] != ContentTypeText || inner["text"] != "package a" {
		t.Errorf("result text block = %v", inner)
	}
	second := items[1].(map[string]any)["content"].(map[string]any)
	if second["type"] != ContentTypeImage || second["data"] != "aW1n" {
		t.Errorf("result image block = %v", second)
	}
	// The orphan result opened a failed card of its own.
	orphan := got[7].Params.Update
	if title, _ := orphan["title"].(string); title != "bash" {
		t.Errorf("orphan card title = %q, want the tool name", title)
	}
	// The open card at the end of the history was failed explicitly.
	last := got[9].Params.Update
	items, _ = last["content"].([]any)
	if len(items) != 1 {
		t.Fatalf("unfinished card content = %v", last["content"])
	}
	text := items[0].(map[string]any)["content"].(map[string]any)["text"].(string)
	if !strings.Contains(text, "interrupted") {
		t.Errorf("unfinished card text = %q, want an interrupted notice", text)
	}
}

func TestReplayMessageIDsAndShapeAreStable(t *testing.T) {
	hist := agentcore.MessageList{
		agentcore.UserMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "q"}}},
		agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "a"}}},
	}
	first, buf1 := newReplaySession(t)
	if err := first.replayHistory(context.Background(), hist); err != nil {
		t.Fatalf("replayHistory: %v", err)
	}
	second, buf2 := newReplaySession(t)
	if err := second.replayHistory(context.Background(), hist); err != nil {
		t.Fatalf("replayHistory: %v", err)
	}
	if buf1.String() != buf2.String() {
		t.Errorf("replaying the same history twice produced different updates:\n%s\n%s", buf1.String(), buf2.String())
	}
	got := notes(t, buf1)
	if len(got) != 2 {
		t.Fatalf("replayed %d updates, want 2", len(got))
	}
	if got[0].Params.Update["messageId"] != "msg-1" || got[1].Params.Update["messageId"] != "msg-2" {
		t.Errorf("message ids = %v, %v", got[0].Params.Update["messageId"], got[1].Params.Update["messageId"])
	}
}

func TestReplayStopsWhenTheLoadIsCancelled(t *testing.T) {
	hist := agentcore.MessageList{
		agentcore.UserMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "one"}}},
		agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "two"}}},
		agentcore.UserMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "three"}}},
	}

	// Already cancelled: nothing is written.
	sess, buf := newReplaySession(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sess.replayHistory(ctx, hist); err == nil {
		t.Fatal("replayHistory with a cancelled context succeeded, want an error")
	}
	if buf.String() != "" {
		t.Errorf("cancelled replay wrote %q, want nothing", buf.String())
	}

	// Cancelled after the first message (the pre-loop check plus the first
	// message's check pass): exactly one update is written.
	sess2, buf2 := newReplaySession(t)
	step := &stepCancelContext{Context: context.Background(), limit: 2}
	if err := sess2.replayHistory(step, hist); err == nil {
		t.Fatal("replayHistory with a mid-way cancellation succeeded, want an error")
	}
	if got := notes(t, buf2); len(got) != 1 {
		t.Errorf("cancelled replay wrote %d updates, want 1", len(got))
	}
}

func TestReplayTruncatesLongToolResults(t *testing.T) {
	sess, buf := newReplaySession(t)
	long := strings.Repeat("a", maxToolResultBytes+512)
	hist := agentcore.MessageList{
		agentcore.AssistantMessage{Content: agentcore.ContentList{
			agentcore.ToolCallContent{ID: "c1", Name: "bash", Arguments: json.RawMessage(`{"command":"x"}`)},
		}},
		agentcore.ToolResultMessage{ToolCallID: "c1", ToolName: "bash", Content: agentcore.ContentList{
			agentcore.TextContent{Text: long},
		}},
	}
	if err := sess.replayHistory(context.Background(), hist); err != nil {
		t.Fatalf("replayHistory: %v", err)
	}
	got := notes(t, buf)
	if len(got) != 2 {
		t.Fatalf("replayed %d updates, want 2", len(got))
	}
	items := got[1].Params.Update["content"].([]any)
	text := items[0].(map[string]any)["content"].(map[string]any)["text"].(string)
	if len(text) != maxToolResultBytes+len(toolResultTruncatedSuffix) {
		t.Errorf("truncated result length = %d, want %d", len(text), maxToolResultBytes+len(toolResultTruncatedSuffix))
	}
	if !strings.HasSuffix(text, toolResultTruncatedSuffix) {
		t.Errorf("truncated result does not end with the explanatory suffix")
	}
}

func TestReplaySkipsUnknownMessageWithDiagnostic(t *testing.T) {
	sess, buf := newReplaySession(t)
	hist := agentcore.MessageList{
		agentcore.UserMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "before"}}},
		// A message kind replay does not know: skipped, not fatal.
		replayUnknownMessage{},
		agentcore.UserMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "after"}}},
	}
	if err := sess.replayHistory(context.Background(), hist); err != nil {
		t.Fatalf("replayHistory: %v", err)
	}
	if got := notes(t, buf); len(got) != 2 {
		t.Errorf("replayed %d updates, want 2 (the unknown message is skipped)", len(got))
	}
}

// replayUnknownMessage is a message kind the replay loop has no case for. It
// satisfies agentcore.Message through embedding a real one but has a distinct
// dynamic type.
type replayUnknownMessage struct{ agentcore.Message }

// ---------------------------------------------------------------------------
// emit gate (spec §4.2, R3-02)
// ---------------------------------------------------------------------------

func gateFrame(text string) SessionUpdate {
	return UserMessageChunkUpdate{
		SessionUpdate: UpdateUserMessageChunk,
		Content:       ContentBlock{Type: ContentTypeText, Text: text},
		MessageID:     "msg-1",
	}
}

func noteTexts(t *testing.T, buf *syncBuffer) []string {
	t.Helper()
	got := notes(t, buf)
	out := make([]string, 0, len(got))
	for _, n := range got {
		content, _ := n.Params.Update["content"].(map[string]any)
		text, _ := content["text"].(string)
		out = append(out, text)
	}
	return out
}

func TestEmitGateBuffersWhilePausedThenFlushesInOrder(t *testing.T) {
	sess, buf := newReplaySession(t)

	sess.pauseGate()
	sess.emitUpdate(gateFrame("live-1"))
	sess.emitUpdate(gateFrame("live-2"))
	if buf.String() != "" {
		t.Fatalf("a paused gate wrote %q, want nothing", buf.String())
	}
	// History written during the pause goes straight out, ahead of the buffer.
	sess.replayUpdate(gateFrame("history"))
	if got := noteTexts(t, buf); len(got) != 1 || got[0] != "history" {
		t.Fatalf("writes during the pause = %v, want just the history frame", got)
	}
	sess.flushFrames()

	got := noteTexts(t, buf)
	want := []string{"history", "live-1", "live-2"}
	if len(got) != len(want) {
		t.Fatalf("frames after flush = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("frames after flush = %v, want %v", got, want)
		}
	}
	// The gate is open again: a later frame goes straight out.
	sess.emitUpdate(gateFrame("live-3"))
	if got := noteTexts(t, buf); len(got) != 4 || got[3] != "live-3" {
		t.Errorf("frames after reopening = %v, want live-3 last", got)
	}
}

func TestEmitGatePendingDetection(t *testing.T) {
	sess, buf := newReplaySession(t)

	sess.pauseGate()
	if sess.gatePending() {
		t.Fatal("gatePending() = true with an empty buffer")
	}
	if !sess.releaseGateNoPending() {
		t.Fatal("releaseGateNoPending() = false with an empty buffer")
	}
	// Nothing is buffered and the gate is open: emits go straight out.
	sess.emitUpdate(gateFrame("a"))
	if got := noteTexts(t, buf); len(got) != 1 {
		t.Fatalf("frames = %v, want one", got)
	}

	// A frame arriving during the pause makes the gate un-releasable and must be
	// flushed (never dropped).
	sess.pauseGate()
	sess.emitUpdate(gateFrame("b"))
	if !sess.gatePending() {
		t.Fatal("gatePending() = false with a buffered frame")
	}
	if sess.releaseGateNoPending() {
		t.Fatal("releaseGateNoPending() = true with a buffered frame")
	}
	sess.flushFrames()
	got := noteTexts(t, buf)
	if len(got) != 2 || got[1] != "b" {
		t.Errorf("frames after flush = %v, want b last", got)
	}
}

func TestEmitGateBackPressuresInsteadOfDropping(t *testing.T) {
	sess, buf := newReplaySession(t)
	sess.pauseGate()

	for i := 0; i < maxPendingFrames; i++ {
		sess.emitUpdate(gateFrame("buffered"))
	}
	if sess.gatePending() != true {
		// A full buffer alone is not "pending" beyond its content, but the check
		// below depends on gatePending seeing the buffer.
		t.Fatal("gatePending() = false with a full buffer")
	}

	done := make(chan struct{})
	go func() {
		sess.emitUpdate(gateFrame("overflow"))
		close(done)
	}()

	// Wait until the emitter has hit the cap and is waiting on the gate.
	deadline := time.Now().Add(2 * time.Second)
	for {
		sess.gateMu.Lock()
		overflow := sess.pendingOverflow
		sess.gateMu.Unlock()
		if overflow {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("emitter never hit the pending-frame cap")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-done:
		t.Fatal("emitter finished while the gate was still paused")
	default:
	}

	sess.flushFrames()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("back-pressured emitter did not resume after the flush")
	}

	got := noteTexts(t, buf)
	if len(got) != maxPendingFrames+1 {
		t.Fatalf("wrote %d frames, want %d (none dropped)", len(got), maxPendingFrames+1)
	}
	if got[maxPendingFrames] != "overflow" {
		t.Errorf("last frame = %q, want the back-pressured one", got[maxPendingFrames])
	}
	for i := 0; i < maxPendingFrames; i++ {
		if got[i] != "buffered" {
			t.Fatalf("frame %d = %q, want the buffered order preserved", i, got[i])
		}
	}
}

// ---------------------------------------------------------------------------
// active-session replay protocol (spec §4.2 steps 1-5)
// ---------------------------------------------------------------------------

// frameInjectingContext injects one live session/update into the emit gate the
// first time the replay loop checks the context — a deterministic stand-in for
// a host event arriving while the history is being written.
type frameInjectingContext struct {
	context.Context
	sess *session
	once sync.Once
}

func (c *frameInjectingContext) Err() error {
	c.once.Do(func() { c.sess.emitUpdate(gateFrame("live")) })
	return nil
}

func TestReplayActiveSuccess(t *testing.T) {
	sess, buf := newReplaySession(t)
	sess.state = stateReplaying
	hist := agentcore.MessageList{
		agentcore.UserMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "q"}}},
		agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "a"}}},
	}
	if err := sess.replayActive(context.Background(), func() agentcore.MessageList { return hist }); err != nil {
		t.Fatalf("replayActive: %v", err)
	}
	if got := sess.runStateString(); got != "idle" {
		t.Errorf("state after replay = %q, want idle", got)
	}
	got := noteTexts(t, buf)
	if len(got) != 2 || got[0] != "q" || got[1] != "a" {
		t.Errorf("replayed = %v, want the history in order", got)
	}
	// The gate is open again: a live frame goes straight out.
	sess.emitUpdate(gateFrame("after"))
	if got := noteTexts(t, buf); len(got) != 3 || got[2] != "after" {
		t.Errorf("live frame after replay = %v", got)
	}
}

func TestReplayActiveBusyWhenAFrameArrivesBeforeTheSnapshot(t *testing.T) {
	sess, buf := newReplaySession(t)
	sess.state = stateReplaying
	hist := agentcore.MessageList{
		agentcore.UserMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "history"}}},
	}
	err := sess.replayActive(context.Background(), func() agentcore.MessageList {
		// A live frame reached the paused gate before the snapshot was taken.
		sess.emitUpdate(gateFrame("live"))
		return hist
	})
	if !errors.Is(err, errReplayBusy) {
		t.Fatalf("replayActive error = %v, want errReplayBusy", err)
	}
	if got := sess.runStateString(); got != "idle" {
		t.Errorf("state after busy replay = %q, want idle", got)
	}
	// Nothing of the history was written (it may duplicate the live frame), and
	// the live frame was flushed rather than dropped.
	got := noteTexts(t, buf)
	if len(got) != 1 || got[0] != "live" {
		t.Errorf("writes = %v, want just the live frame", got)
	}
}

func TestReplayActiveBusyWhenAFrameArrivesDuringTheHistory(t *testing.T) {
	sess, buf := newReplaySession(t)
	sess.state = stateReplaying
	hist := agentcore.MessageList{
		agentcore.UserMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "history-1"}}},
		agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "history-2"}}},
	}
	ctx := &frameInjectingContext{Context: context.Background(), sess: sess}
	err := sess.replayActive(ctx, func() agentcore.MessageList { return hist })
	if !errors.Is(err, errReplayBusy) {
		t.Fatalf("replayActive error = %v, want errReplayBusy", err)
	}
	if got := sess.runStateString(); got != "idle" {
		t.Errorf("state after busy replay = %q, want idle", got)
	}
	// History first, then the buffered live frame, nothing lost and nothing out
	// of order.
	got := noteTexts(t, buf)
	want := []string{"history-1", "history-2", "live"}
	if len(got) != len(want) {
		t.Fatalf("writes = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("writes = %v, want %v", got, want)
		}
	}
}

func TestReplayActiveCancelledMidHistoryFlushesTheBuffer(t *testing.T) {
	sess, buf := newReplaySession(t)
	sess.state = stateReplaying
	hist := agentcore.MessageList{
		agentcore.UserMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "one"}}},
		agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "two"}}},
	}
	step := &stepCancelContext{Context: context.Background(), limit: 2}
	err := sess.replayActive(step, func() agentcore.MessageList { return hist })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("replayActive error = %v, want context.Canceled", err)
	}
	if got := sess.runStateString(); got != "idle" {
		t.Errorf("state after cancelled replay = %q, want idle", got)
	}
	got := noteTexts(t, buf)
	if len(got) != 1 || got[0] != "one" {
		t.Errorf("writes = %v, want just the message written before the cancellation", got)
	}
}

func TestReplayActiveReportsCloseTakeover(t *testing.T) {
	sess, buf := newReplaySession(t)
	sess.state = stateReplaying
	err := sess.replayActive(context.Background(), func() agentcore.MessageList {
		// A concurrent session/close takes the session over.
		sess.lifeMu.Lock()
		sess.state = stateClosing
		sess.lifeMu.Unlock()
		return agentcore.MessageList{
			agentcore.UserMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "q"}}},
		}
	})
	if !errors.Is(err, errReplayClosed) {
		t.Fatalf("replayActive error = %v, want errReplayClosed", err)
	}
	if got := sess.runStateString(); got != "closing" {
		t.Errorf("state after close takeover = %q, want closing", got)
	}
	// The gate must still be open: the close path and any later emitter must not
	// be left parked behind a paused gate.
	sess.emitUpdate(gateFrame("after-close"))
	if got := noteTexts(t, buf); len(got) != 2 || got[1] != "after-close" {
		t.Errorf("writes after close takeover = %v, want the gate reopened", got)
	}
}
