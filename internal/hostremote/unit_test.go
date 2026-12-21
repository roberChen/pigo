package hostremote

// Unit tests for the adapter's pure paths: the sequenced-delivery rules, the
// partial synthesis, the state cache, control-notification dispatch, the
// resync-reason classification, the wire-error sentinel mapping and the
// fail-closed reverse handlers. Nothing here opens a transport; the end-to-end
// behaviour is covered by the integration tests.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
)

// newUnitHost builds a bare adapter: no client, no pump goroutine. Queued
// frames are inspected directly under qmu, which makes delivery deterministic.
func newUnitHost() *Host {
	return &Host{
		events:      make(chan agenthost.Event, 64),
		rebuilds:    make(chan agenthost.RebuildSnapshot, rebuildChanCap),
		stop:        make(chan struct{}),
		pumpDone:    make(chan struct{}),
		qWake:       make(chan struct{}, 1),
		closeDone:   make(chan struct{}),
		skillCache:  map[string]agenthost.SkillInfo{},
		attachments: map[string]*remoteAttachment{},
		toolViews:   map[string]earlyTool{},
	}
}

// drainQueue returns and clears the outbound queue.
func drainQueue(h *Host) []agenthost.Event {
	h.qmu.Lock()
	defer h.qmu.Unlock()
	out := h.queue
	h.queue = nil
	return out
}

func wireEv(typ, epoch string, seq uint64, data string) hostapi.WireEvent {
	return hostapi.WireEvent{Type: typ, SessionID: "sess", Epoch: epoch, Seq: seq, Data: json.RawMessage(data)}
}

// TestSequencedOrderingRules pins the at-most-once, in-order, gap-detecting
// cursor rules of acceptLocked and applyReplayLocked.
func TestSequencedOrderingRules(t *testing.T) {
	t.Run("in-order delivery and duplicate suppression", func(t *testing.T) {
		h := newUnitHost()
		h.epoch, h.lastSeq = "e1", 0

		if r := h.acceptLocked(wireEv(hostapi.EventTypeRunStarted, "e1", 1, `{"runId":"r1","prompt":"hi"}`)); r != "" {
			t.Fatalf("seq 1 reason = %q, want acceptance", r)
		}
		if r := h.acceptLocked(wireEv(hostapi.EventTypeTextDelta, "e1", 2, `{"delta":"a"}`)); r != "" {
			t.Fatalf("seq 2 reason = %q, want acceptance", r)
		}
		// A frame at or below the cursor is a duplicate and is dropped silently.
		for _, dup := range []uint64{1, 2} {
			if r := h.acceptLocked(wireEv(hostapi.EventTypeTextDelta, "e1", dup, `{"delta":"dup"}`)); r != "" {
				t.Fatalf("duplicate seq %d returned reason %q, want a silent drop", dup, r)
			}
		}
		q := drainQueue(h)
		if len(q) != 2 {
			t.Fatalf("delivered %d frames, want 2", len(q))
		}
		if _, ok := q[0].(agenthost.RunStarted); !ok {
			t.Fatalf("first frame = %T, want RunStarted", q[0])
		}
		td, ok := q[1].(agenthost.TextDelta)
		if !ok || td.Delta != "a" || td.RunID != "" {
			t.Fatalf("second frame = %#v, want TextDelta a", q[1])
		}
		if h.lastSeq != 2 {
			t.Fatalf("cursor = %d, want 2", h.lastSeq)
		}
	})

	t.Run("sequence gap buffers and reports", func(t *testing.T) {
		h := newUnitHost()
		h.epoch, h.lastSeq = "e1", 2

		ev := wireEv(hostapi.EventTypeTextDelta, "e1", 4, `{"delta":"lost"}`)
		if r := h.acceptLocked(ev); r != hostapi.ResyncSequenceGap {
			t.Fatalf("reason = %q, want %q", r, hostapi.ResyncSequenceGap)
		}
		if len(drainQueue(h)) != 0 {
			t.Fatal("a gapped frame was delivered")
		}
		if h.lastSeq != 2 {
			t.Fatalf("cursor advanced over a gap to %d", h.lastSeq)
		}
		if len(h.pending) != 1 || h.pending[0].Seq != 4 {
			t.Fatalf("pending = %+v, want the gapped frame buffered", h.pending)
		}
	})

	t.Run("epoch mismatch buffers and reports", func(t *testing.T) {
		h := newUnitHost()
		h.epoch, h.lastSeq = "e1", 1
		ev := wireEv(hostapi.EventTypeTextDelta, "e2", 2, `{"delta":"x"}`)
		if r := h.acceptLocked(ev); r != hostapi.ResyncEpochMismatch {
			t.Fatalf("reason = %q, want %q", r, hostapi.ResyncEpochMismatch)
		}
		if len(drainQueue(h)) != 0 || len(h.pending) != 1 {
			t.Fatalf("epoch-mismatch frame: delivered %d, pending %d", len(drainQueue(h)), len(h.pending))
		}
	})

	t.Run("first epoch is adopted, never a mismatch", func(t *testing.T) {
		h := newUnitHost()
		if r := h.acceptLocked(wireEv(hostapi.EventTypeTextDelta, "e9", 1, `{"delta":"x"}`)); r != "" {
			t.Fatalf("reason = %q, want acceptance", r)
		}
		if h.epoch != "e9" || h.lastSeq != 1 {
			t.Fatalf("epoch/cursor = %q/%d, want e9/1", h.epoch, h.lastSeq)
		}
	})

	t.Run("other sessions' frames are ignored", func(t *testing.T) {
		h := newUnitHost()
		h.epoch, h.lastSeq = "e1", 0
		h.mu.Lock()
		h.sessionID = "mine"
		h.mu.Unlock()
		if r := h.acceptLocked(wireEv(hostapi.EventTypeTextDelta, "e1", 1, `{"delta":"other"}`)); r != "" {
			t.Fatalf("foreign-session frame reason = %q", r)
		}
		if h.lastSeq != 0 || len(drainQueue(h)) != 0 {
			t.Fatalf("foreign-session frame touched the cursor (%d) or was delivered", h.lastSeq)
		}
		ev := wireEv(hostapi.EventTypeTextDelta, "e1", 1, `{"delta":"mine"}`)
		ev.SessionID = "mine"
		if r := h.acceptLocked(ev); r != "" {
			t.Fatalf("own-session frame reason = %q", r)
		}
		if h.lastSeq != 1 || len(drainQueue(h)) != 1 {
			t.Fatalf("own-session frame: cursor %d, delivered %d", h.lastSeq, len(drainQueue(h)))
		}
	})

	t.Run("closed gate buffers instead of delivering", func(t *testing.T) {
		h := newUnitHost()
		h.epoch, h.lastSeq, h.gate = "e1", 0, true
		if r := h.acceptLocked(wireEv(hostapi.EventTypeTextDelta, "e1", 1, `{"delta":"held"}`)); r != "" {
			t.Fatalf("reason with the gate closed = %q, want buffering", r)
		}
		if len(drainQueue(h)) != 0 || h.lastSeq != 0 || len(h.pending) != 1 {
			t.Fatalf("gate closed: delivered %d cursor %d pending %d", len(drainQueue(h)), h.lastSeq, len(h.pending))
		}
		// The pending buffer is bounded.
		h.pending = make([]hostapi.WireEvent, pendingCap)
		h.bufferLocked(wireEv(hostapi.EventTypeTextDelta, "e1", 2, `{"delta":"overflow"}`))
		if len(h.pending) != pendingCap {
			t.Fatalf("pending grew to %d, want the cap %d", len(h.pending), pendingCap)
		}
		if !h.forceHistory {
			t.Fatal("dropping a buffered frame must mark the next rebuild for history")
		}
	})

	t.Run("replay advances the cursor and skips covered or foreign frames", func(t *testing.T) {
		h := newUnitHost()
		h.epoch, h.lastSeq = "e1", 1

		h.applyReplayLocked([]hostapi.WireEvent{
			wireEv(hostapi.EventTypeTextDelta, "e1", 0, `{"delta":"zero"}`),    // no seq, skipped
			wireEv(hostapi.EventTypeTextDelta, "e1", 1, `{"delta":"covered"}`), // at cursor
			wireEv(hostapi.EventTypeTextDelta, "e1", 2, `{"delta":"two"}`),     // delivered
			wireEv(hostapi.EventTypeTextDelta, "e2", 3, `{"delta":"foreign"}`), // wrong epoch
			wireEv(hostapi.EventTypeTextDelta, "e1", 4, `{"delta":"four"}`),    // delivered
		})
		q := drainQueue(h)
		if len(q) != 2 {
			t.Fatalf("replay delivered %d frames, want 2", len(q))
		}
		if d := q[0].(agenthost.TextDelta).Delta; d != "two" {
			t.Fatalf("first replayed delta = %q, want two", d)
		}
		if d := q[1].(agenthost.TextDelta).Delta; d != "four" {
			t.Fatalf("second replayed delta = %q, want four", d)
		}
		if h.lastSeq != 4 {
			t.Fatalf("cursor after replay = %d, want 4", h.lastSeq)
		}
	})

	t.Run("unknown and malformed frames are dropped but advance the cursor (TC-SEQ-010)", func(t *testing.T) {
		h := newUnitHost()
		h.epoch, h.lastSeq = "e1", 0
		if r := h.acceptLocked(wireEv("future.event", "e1", 1, `{"x":1}`)); r != "" {
			t.Fatalf("unknown type reason = %q, want silent ignore", r)
		}
		if r := h.acceptLocked(wireEv(hostapi.EventTypeTextDelta, "e1", 2, `{"delta":`)); r != "" {
			t.Fatalf("malformed data reason = %q, want silent ignore", r)
		}
		if len(drainQueue(h)) != 0 {
			t.Fatal("an unknown or malformed frame was delivered")
		}
		if h.lastSeq != 2 {
			t.Fatalf("cursor = %d, want 2 (the stream is still in order)", h.lastSeq)
		}
		// The stream continues normally after the dropped frames.
		if r := h.acceptLocked(wireEv(hostapi.EventTypeTextDelta, "e1", 3, `{"delta":"ok"}`)); r != "" {
			t.Fatalf("frame after dropped ones: reason = %q", r)
		}
		if len(drainQueue(h)) != 1 {
			t.Fatal("the frame after the dropped ones was not delivered")
		}
	})

	t.Run("session.closed becomes a notice, never the raw frame", func(t *testing.T) {
		h := newUnitHost()
		h.epoch, h.lastSeq = "e1", 0
		if r := h.acceptLocked(wireEv(hostapi.EventTypeSessionClosed, "e1", 1, `{"reason":"idle"}`)); r != "" {
			t.Fatalf("session.closed reason = %q", r)
		}
		q := drainQueue(h)
		if len(q) != 1 {
			t.Fatalf("delivered %d frames, want 1", len(q))
		}
		notice, ok := q[0].(agenthost.Notice)
		if !ok || notice.Text != "session closed by the host (idle)" {
			t.Fatalf("frame = %#v, want a session-closed Notice", q[0])
		}
		// Without a reason the text carries no empty parentheses.
		drainQueue(h)
		h.acceptLocked(wireEv(hostapi.EventTypeSessionClosed, "e1", 2, `{}`))
		q = drainQueue(h)
		if len(q) != 1 || q[0].(agenthost.Notice).Text != "session closed by the host" {
			t.Fatalf("reasonless session.closed = %#v", q)
		}
	})

	t.Run("delivery tracks the unfinished turn (TC-SEQ-012: done resets the turn, not the stream)", func(t *testing.T) {
		h := newUnitHost()
		h.epoch, h.lastSeq = "e1", 0
		step := func(typ string, seq uint64, data string) {
			t.Helper()
			if r := h.acceptLocked(wireEv(typ, "e1", seq, data)); r != "" {
				t.Fatalf("%s seq %d: reason %q", typ, seq, r)
			}
		}
		step(hostapi.EventTypeRunStarted, 1, `{"runId":"r1","prompt":"hi"}`)
		step(hostapi.EventTypeTextDelta, 2, `{"delta":"ab"}`)
		step(hostapi.EventTypeTextDelta, 3, `{"delta":"cd"}`)
		step(hostapi.EventTypeThinkingDelta, 4, `{"text":"so far"}`)
		step(hostapi.EventTypeToolStart, 5, `{"id":"t1","name":"bash"}`)
		if h.pt.runID != "r1" || h.pt.text != "abcd" || h.pt.thinking != "so far" || !h.pt.tools["t1"] {
			t.Fatalf("partial track after streaming = %+v", h.pt)
		}
		step(hostapi.EventTypeTurnEnd, 6, `{"message":{"role":"assistant","content":[]}}`)
		if h.pt.text != "" || h.pt.thinking != "" {
			t.Fatalf("track after turn.end = %+v, want the turn text cleared", h.pt)
		}
		if !h.pt.tools["t1"] || h.pt.runID != "r1" {
			t.Fatalf("track after turn.end = %+v, want run and tools kept", h.pt)
		}
		step(hostapi.EventTypeDone, 7, `{}`)
		if h.pt.runID != "" || len(h.pt.tools) != 0 || h.pt.text != "" || h.pt.thinking != "" {
			t.Fatalf("track after done = %+v, want a clean slate", h.pt)
		}
	})
}

// TestUnseenText pins the partial diff: only the part of the cumulative text
// the front-end has not printed yet is returned, never a repeated character.
func TestUnseenText(t *testing.T) {
	cases := []struct {
		name          string
		printed, want string
		out           string
	}{
		{"empty want", "abc", "", ""},
		{"identical", "abc", "abc", ""},
		{"first text", "", "hello", "hello"},
		{"plain extension", "hello", "hello world", " world"},
		{"shrink", "hello world", "hello", ""},
		{"disjoint restatement overlaps the tail", "abc", "cdef", "def"},
		{"out-of-order restatement", "abcd", "bcde", "e"},
		{"no overlap at all", "ab", "xy", "xy"},
		{"shrink inside a restatement", "abcde", "cde", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := unseenText(tc.printed, tc.want); got != tc.out {
				t.Fatalf("unseenText(%q, %q) = %q, want %q", tc.printed, tc.want, got, tc.out)
			}
		})
	}
}

// TestSynthesizePartial pins what a rebuild's partial emits: the run start
// once, only the unseen text, the latest thinking, and one start per live tool
// with its closing frame when the tool already finished.
func TestSynthesizePartial(t *testing.T) {
	h := newUnitHost()

	// Nil and empty partials emit nothing.
	h.synthesizePartial(nil)
	h.synthesizePartial(&hostapi.WirePartial{})
	if len(drainQueue(h)) != 0 {
		t.Fatal("an empty partial emitted frames")
	}

	p := &hostapi.WirePartial{
		RunID:      "r1",
		UserPrompt: "do it",
		Text:       "hello",
		Thinking:   "thinking",
		Tools: []hostapi.WirePartialTool{
			{ID: "t1", Name: "bash", Status: "running", Input: json.RawMessage(`{"cmd":"ls"}`)},
			{ID: "t2", Name: "read", Status: "done", ResultPreview: "ok"},
			{ID: "", Name: "nameless", Status: "running"}, // dropped: no id
		},
	}
	h.synthesizePartial(p)
	q := drainQueue(h)
	if len(q) != 6 {
		t.Fatalf("first partial emitted %d frames, want 6: %#v", len(q), q)
	}
	if rs, ok := q[0].(agenthost.RunStarted); !ok || rs.RunID != "r1" || rs.Prompt != "do it" {
		t.Fatalf("frame 0 = %#v, want RunStarted r1 with the user prompt", q[0])
	}
	if td, ok := q[1].(agenthost.TextDelta); !ok || td.Delta != "hello" || td.RunID != "r1" {
		t.Fatalf("frame 1 = %#v, want TextDelta hello", q[1])
	}
	if th, ok := q[2].(agenthost.ThinkingDelta); !ok || th.Text != "thinking" {
		t.Fatalf("frame 2 = %#v, want ThinkingDelta thinking", q[2])
	}
	if ts, ok := q[3].(agenthost.ToolStart); !ok || ts.ID != "t1" || ts.Name != "bash" {
		t.Fatalf("frame 3 = %#v, want ToolStart t1", q[3])
	}
	if ts, ok := q[4].(agenthost.ToolStart); !ok || ts.ID != "t2" {
		t.Fatalf("frame 4 = %#v, want ToolStart t2", q[4])
	}
	if te, ok := q[5].(agenthost.ToolEnd); !ok || te.ID != "t2" || !te.OK || te.Result != "ok" {
		t.Fatalf("frame 5 = %#v, want a successful ToolEnd for t2", q[5])
	}

	// The same partial again (a second rebuild with nothing new) re-emits only
	// the finished tool's preview, never the run start, text or thinking.
	h.synthesizePartial(p)
	q = drainQueue(h)
	if len(q) != 1 {
		t.Fatalf("repeat partial emitted %d frames, want only the preview end: %#v", len(q), q)
	}
	if te, ok := q[0].(agenthost.ToolEnd); !ok || te.ID != "t2" {
		t.Fatalf("repeat partial frame = %#v, want ToolEnd t2", q[0])
	}

	// A grown partial emits exactly the new text. A tool the front-end already
	// has a card for, finished with no preview to show, gets no duplicate close:
	// the live tool.end stays the single closing frame.
	p2 := &hostapi.WirePartial{
		RunID: "r1",
		Text:  "hello world",
		Tools: []hostapi.WirePartialTool{{ID: "t1", Name: "bash", Status: "done"}},
	}
	h.synthesizePartial(p2)
	q = drainQueue(h)
	if len(q) != 1 {
		t.Fatalf("grown partial emitted %d frames, want only the new text: %#v", len(q), q)
	}
	if td, ok := q[0].(agenthost.TextDelta); !ok || td.Delta != " world" {
		t.Fatalf("grown partial frame 0 = %#v, want TextDelta ' world'", q[0])
	}

	// A tool that failed closes with OK=false.
	h.synthesizePartial(&hostapi.WirePartial{
		RunID: "r1", Text: "hello world",
		Tools: []hostapi.WirePartialTool{{ID: "t3", Name: "x", Status: "error", ResultPreview: "boom"}},
	})
	q = drainQueue(h)
	var sawErrEnd bool
	for _, ev := range q {
		if te, ok := ev.(agenthost.ToolEnd); ok && te.ID == "t3" {
			sawErrEnd = true
			if te.OK {
				t.Fatal("an errored tool closed with OK=true")
			}
		}
	}
	if !sawErrEnd {
		t.Fatalf("errored tool emitted no ToolEnd: %#v", q)
	}

	// A partial for a different run restarts the tracking and announces it.
	h.synthesizePartial(&hostapi.WirePartial{RunID: "r2", Text: "fresh"})
	q = drainQueue(h)
	if len(q) != 2 {
		t.Fatalf("new-run partial emitted %d frames, want RunStarted + TextDelta: %#v", len(q), q)
	}
	if rs, ok := q[0].(agenthost.RunStarted); !ok || rs.RunID != "r2" {
		t.Fatalf("new-run frame 0 = %#v, want RunStarted r2", q[0])
	}
}

// TestPublishRebuildHandsOverOneSnapshot pins the full-rebuild handoff: one
// snapshot (history + the unfinished turn's authoritative tail) goes to
// Rebuilds(), the RebuildReady frame that orders it is the only frame on the
// event stream — the tail is never restated as frames on top of the snapshot —
// and the tracking state adopts the tail so a later live delta is emitted once.
func TestPublishRebuildHandsOverOneSnapshot(t *testing.T) {
	h := newUnitHost()
	history := agentcore.MessageList{
		agentcore.UserMessage{Content: agentcore.ContentList{agentcore.NewTextContent("committed")}},
	}
	partial := &hostapi.WirePartial{
		RunID:      "r1",
		UserPrompt: "go",
		Text:       "hello",
		Thinking:   "thinking",
		Tools: []hostapi.WirePartialTool{
			{ID: "t1", Name: "bash", Status: "running", Input: json.RawMessage(`{"cmd":"ls"}`)},
			{ID: "t2", Name: "read", Status: "done", ResultPreview: "preview ok"},
			{ID: "", Name: "nameless", Status: "running"}, // dropped: no id
		},
	}

	h.seqMu.Lock()
	h.publishRebuildLocked(history, partial)
	h.seqMu.Unlock()

	var snap agenthost.RebuildSnapshot
	select {
	case snap = <-h.Rebuilds():
	default:
		t.Fatal("publishRebuildLocked delivered no snapshot")
	}
	if snap.Generation == 0 {
		t.Fatal("snapshot generation is zero")
	}
	if len(snap.History) != 1 {
		t.Fatalf("snapshot history = %d messages, want the committed one", len(snap.History))
	}
	if snap.Tail == nil {
		t.Fatal("snapshot tail is nil, want the unfinished turn")
	}
	if snap.Tail.RunID != "r1" || snap.Tail.Prompt != "go" || snap.Tail.Text != "hello" || snap.Tail.Thinking != "thinking" {
		t.Fatalf("snapshot tail = %+v, want the whole authoritative partial", snap.Tail)
	}
	if len(snap.Tail.Tools) != 2 {
		t.Fatalf("snapshot tail tools = %d, want 2 (the nameless one dropped)", len(snap.Tail.Tools))
	}
	if t1 := snap.Tail.Tools[0]; t1.ID != "t1" || t1.Status != "running" || t1.Input["cmd"] != "ls" {
		t.Fatalf("tail tool 0 = %+v, want the running bash call with decoded input", t1)
	}
	if t2 := snap.Tail.Tools[1]; t2.ID != "t2" || t2.Status != "done" || t2.Result != "preview ok" {
		t.Fatalf("tail tool 1 = %+v, want the finished read call with its preview", t2)
	}

	// The event stream carries only the fence that orders the snapshot: no
	// RunStarted / TextDelta / ToolStart restatement of the tail.
	q := drainQueue(h)
	if len(q) != 1 {
		t.Fatalf("full rebuild emitted %d frames, want only the RebuildReady fence: %#v", len(q), q)
	}
	ready, ok := q[0].(agenthost.RebuildReady)
	if !ok || ready.Generation != snap.Generation {
		t.Fatalf("frame 0 = %#v, want RebuildReady generation %d", q[0], snap.Generation)
	}

	// The tracking state adopted the tail: repeating the same partial restates
	// nothing the snapshot already carries (only the finished tool's preview
	// close, which the incremental path always re-offers).
	h.synthesizePartial(partial)
	q = drainQueue(h)
	if len(q) != 1 {
		t.Fatalf("repeat partial emitted %d frames, want only the finished tool's close: %#v", len(q), q)
	}
	if te, ok := q[0].(agenthost.ToolEnd); !ok || te.ID != "t2" {
		t.Fatalf("repeat partial frame = %#v, want ToolEnd t2", q[0])
	}

	// A grown partial emits exactly the new increment, never the text the
	// snapshot already handed over.
	h.synthesizePartial(&hostapi.WirePartial{
		RunID:    "r1",
		Text:     "hello world",
		Thinking: "thinking more",
		Tools:    []hostapi.WirePartialTool{{ID: "t3", Name: "grep", Status: "running"}},
	})
	q = drainQueue(h)
	if len(q) != 3 {
		t.Fatalf("grown partial emitted %d frames, want TextDelta + ThinkingDelta + ToolStart: %#v", len(q), q)
	}
	if td, ok := q[0].(agenthost.TextDelta); !ok || td.Delta != " world" || td.RunID != "r1" {
		t.Fatalf("grown partial frame 0 = %#v, want only the unseen suffix ' world'", q[0])
	}
	if th, ok := q[1].(agenthost.ThinkingDelta); !ok || th.Text != "thinking more" {
		t.Fatalf("grown partial frame 1 = %#v, want the cumulative thinking", q[1])
	}
	if ts, ok := q[2].(agenthost.ToolStart); !ok || ts.ID != "t3" {
		t.Fatalf("grown partial frame 2 = %#v, want ToolStart t3", q[2])
	}

	// An empty partial resets the tracking: nothing to hand over, no tail.
	h2 := newUnitHost()
	h2.seqMu.Lock()
	h2.publishRebuildLocked(nil, nil)
	h2.seqMu.Unlock()
	snap2 := <-h2.Rebuilds()
	if snap2.Tail != nil {
		t.Fatalf("empty partial produced tail %+v, want nil", snap2.Tail)
	}
	if q := drainQueue(h2); len(q) != 1 {
		t.Fatalf("empty rebuild emitted %d frames, want only the fence: %#v", len(q), q)
	}
}

// TestEnqueueBounds pins the outbound queue's two defences: a closed queue
// takes nothing and a full queue drops the frame and flags the untrusted stream.
func TestEnqueueBounds(t *testing.T) {
	h := newUnitHost()
	h.enqueue(agenthost.Notice{Text: "one"})
	if q := drainQueue(h); len(q) != 1 {
		t.Fatalf("queue = %d frames, want 1", len(q))
	}

	// Full queue: the frame is dropped and the drop flag is raised for the pump.
	h.queue = make([]agenthost.Event, eventQueueCap)
	h.enqueue(agenthost.Notice{Text: "overflow"})
	h.qmu.Lock()
	dropped, length := h.qDropped, len(h.queue)
	h.qmu.Unlock()
	if !dropped {
		t.Fatal("a full queue did not flag the stream as untrusted")
	}
	if length != eventQueueCap {
		t.Fatalf("queue length = %d, want the cap %d", length, eventQueueCap)
	}

	// Closed queue: nothing is queued and no wake is signalled.
	h2 := newUnitHost()
	h2.qmu.Lock()
	h2.qClosed = true
	h2.qmu.Unlock()
	h2.enqueue(agenthost.Notice{Text: "late"})
	if q := drainQueue(h2); len(q) != 0 {
		t.Fatalf("closed queue took %d frames", len(q))
	}
}

// TestPumpDrainsAndCloses pins the pump's ownership of the events channel: it
// delivers queued frames in order, turns a recorded drop into a resync, and
// closes the channel when the stop signal arrives.
func TestPumpDrainsAndCloses(t *testing.T) {
	h := newUnitHost()
	go h.pump()

	h.enqueue(agenthost.Notice{Text: "first"})
	h.enqueue(agenthost.Notice{Text: "second"})
	for _, want := range []string{"first", "second"} {
		select {
		case ev := <-h.events:
			n, ok := ev.(agenthost.Notice)
			if !ok || n.Text != want {
				t.Fatalf("event = %#v, want Notice %q", ev, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("pump did not deliver a queued frame")
		}
	}

	close(h.stop)
	select {
	case <-h.pumpDone:
	case <-time.After(2 * time.Second):
		t.Fatal("pump did not stop")
	}
	select {
	case _, open := <-h.events:
		if open {
			t.Fatal("an event arrived after the pump stopped")
		}
	default:
		t.Fatal("the events channel was not closed by the pump")
	}
}

// TestStateCacheRevisionOrder pins TC-TUI-003 and TC-TUI-004: Snapshot() serves
// the cached projection synchronously (the bare adapter has no client, so no RPC
// can be issued and nothing can block the UI goroutine), and the monotonic
// revision filter keeps state.changed/state updates from moving the cache
// backwards — an older or equal revision is dropped, a forced apply always
// lands, and a closed adapter refuses new state.
func TestStateCacheRevisionOrder(t *testing.T) {
	h := newUnitHost()
	h.mu.Lock()
	h.closed = false
	h.mu.Unlock()

	state := func(rev uint64, model string) hostapi.WireState {
		return hostapi.WireState{
			Rev:      rev,
			Snapshot: hostapi.WireSnapshot{Rev: rev, Model: hostapi.WireModelInfo{ID: model}},
		}
	}
	h.applyState(state(5, "m5"), false)
	if got := h.Snapshot().Model.ID; got != "m5" {
		t.Fatalf("snapshot model = %q, want m5", got)
	}
	// Older and equal revisions are dropped.
	h.applyState(state(4, "m4"), false)
	h.applyState(state(5, "m5-again"), false)
	if got := h.Snapshot().Model.ID; got != "m5" {
		t.Fatalf("stale revision was applied: model = %q", got)
	}
	// A newer revision lands.
	h.applyState(state(6, "m6"), false)
	if got := h.Snapshot().Model.ID; got != "m6" {
		t.Fatalf("newer revision dropped: model = %q", got)
	}
	// force overrides the filter (attach and session switches rely on it).
	h.applyState(state(1, "forced"), true)
	if got := h.Snapshot().Model.ID; got != "forced" {
		t.Fatalf("forced state was dropped: model = %q", got)
	}

	// onStateChanged with an inline state applies the same filter.
	h.onControl(hostapi.WireEvent{
		Type: hostapi.EventTypeStateChanged,
		Data: json.RawMessage(`{"rev":9,"state":{"rev":9,"snapshot":{"rev":9,"model":{"id":"m9"}}}}`),
	})
	if got := h.Snapshot().Model.ID; got != "m9" {
		t.Fatalf("state.changed inline state not applied: model = %q", got)
	}
	// A stale inline state is ignored.
	h.onControl(hostapi.WireEvent{
		Type: hostapi.EventTypeStateChanged,
		Data: json.RawMessage(`{"rev":8,"state":{"rev":8,"snapshot":{"rev":8,"model":{"id":"m8"}}}}`),
	})
	if got := h.Snapshot().Model.ID; got != "m9" {
		t.Fatalf("stale state.changed applied: model = %q", got)
	}
	// Malformed payloads are dropped quietly.
	h.onControl(hostapi.WireEvent{Type: hostapi.EventTypeStateChanged, Data: json.RawMessage(`{`)})
	h.onControl(hostapi.WireEvent{Type: hostapi.EventTypeStreamReady, Data: json.RawMessage(`{`)})

	// A closed adapter ignores every later state.
	h.mu.Lock()
	h.closed = true
	h.mu.Unlock()
	h.applyState(state(100, "late"), true)
	if got := h.Snapshot().Model.ID; got != "m9" {
		t.Fatalf("state applied after close: model = %q", got)
	}
}

// TestControlNotificationDispatch pins the unsequenced notifications: shutdown
// becomes a notice, resync.required is suppressed while gated or right after
// this adapter's own resume, and a real takeover request closes the gate.
func TestControlNotificationDispatch(t *testing.T) {
	t.Run("server.shutdown becomes a notice", func(t *testing.T) {
		h := newUnitHost()
		h.onControl(hostapi.WireEvent{Type: hostapi.EventTypeServerShutdown, Data: json.RawMessage(`{"reason":"upgrade"}`)})
		h.onControl(hostapi.WireEvent{Type: hostapi.EventTypeServerShutdown, Data: json.RawMessage(`{}`)})
		q := drainQueue(h)
		if len(q) != 2 {
			t.Fatalf("notices = %d, want 2", len(q))
		}
		if got := q[0].(agenthost.Notice).Text; got != "host is shutting down (upgrade)" {
			t.Fatalf("shutdown notice = %q", got)
		}
		if got := q[1].(agenthost.Notice).Text; got != "host is shutting down" {
			t.Fatalf("reasonless shutdown notice = %q", got)
		}
		h.onControl(hostapi.WireEvent{Type: hostapi.EventTypeServerShutdown, Data: json.RawMessage(`{`)})
		if len(drainQueue(h)) != 0 {
			t.Fatal("malformed server.shutdown emitted a notice")
		}
	})

	t.Run("resync.required respects the gate and the own-resume window", func(t *testing.T) {
		// resyncBusy is preset so a triggered resync only records the request
		// instead of launching a rebuild goroutine.
		newHost := func() *Host {
			h := newUnitHost()
			h.epoch = "e1"
			h.resyncBusy = true
			return h
		}
		d := func(reason string) hostapi.WireEvent {
			raw, _ := json.Marshal(hostapi.WireResyncRequiredData{SessionID: "sess", Reason: reason})
			return hostapi.WireEvent{Type: hostapi.EventTypeResyncRequired, Data: raw}
		}

		// Gated attach/switch in flight: ignored.
		h := newHost()
		h.gate = true
		h.onControl(d(hostapi.ResyncLeaseReleased))
		if h.resyncAgain || h.gate != true {
			t.Fatal("gated resync.required was not ignored")
		}

		// Our own resume just replaced the subscription: ignored.
		h = newHost()
		h.selfAttachAt = time.Now()
		h.onControl(d(hostapi.ResyncReplaced))
		h.onControl(d(hostapi.ResyncDetached))
		if h.resyncAgain || h.gate {
			t.Fatalf("own-resume notice started a resync: gate=%v again=%v", h.gate, h.resyncAgain)
		}

		// A takeover later than the window is real: the gate closes.
		h = newHost()
		h.selfAttachAt = time.Now().Add(-2 * selfResyncWindow)
		h.onControl(d(hostapi.ResyncReplaced))
		if !h.gate || !h.resyncAgain {
			t.Fatalf("late replaced notice: gate=%v again=%v, want a resync request", h.gate, h.resyncAgain)
		}

		// Any other reason triggers immediately even inside the window.
		h = newHost()
		h.selfAttachAt = time.Now()
		h.onControl(d(hostapi.ResyncOverflow))
		if !h.gate || !h.resyncAgain {
			t.Fatalf("overflow notice: gate=%v again=%v, want a resync request", h.gate, h.resyncAgain)
		}
	})
}

// TestStreamReadyClassification pins what stream.ready decides: a position in
// order is fine, a truncated stream, a new epoch or a stream starting past the
// cursor is a rebuild, and a gated attach settles the cursor itself.
func TestStreamReadyClassification(t *testing.T) {
	d := func(epoch string, fromSeq uint64, truncated bool) hostapi.WireEvent {
		raw, _ := json.Marshal(hostapi.WireStreamReadyData{Epoch: epoch, FromSeq: fromSeq, EventsTruncated: truncated})
		return hostapi.WireEvent{Type: hostapi.EventTypeStreamReady, Data: raw}
	}
	// resyncBusy is preset so a triggered resync records the request without
	// launching a rebuild goroutine.
	newHost := func() *Host {
		h := newUnitHost()
		h.epoch, h.lastSeq = "e1", 5
		h.resyncBusy = true
		return h
	}

	t.Run("in order is fine", func(t *testing.T) {
		h := newHost()
		h.onControl(d("e1", 6, false))
		if h.gate || h.resyncAgain {
			t.Fatalf("in-order stream.ready: gate=%v again=%v, want nothing", h.gate, h.resyncAgain)
		}
	})
	t.Run("gap triggers", func(t *testing.T) {
		h := newHost()
		h.onControl(d("e1", 8, false))
		if !h.gate || !h.resyncAgain {
			t.Fatalf("gap stream.ready: gate=%v again=%v, want a resync", h.gate, h.resyncAgain)
		}
	})
	t.Run("truncated triggers", func(t *testing.T) {
		h := newHost()
		h.onControl(d("e1", 6, true))
		if !h.gate || !h.resyncAgain {
			t.Fatal("truncated stream.ready did not trigger a resync")
		}
	})
	t.Run("epoch mismatch triggers", func(t *testing.T) {
		h := newHost()
		h.onControl(d("e2", 6, false))
		if !h.gate || !h.resyncAgain {
			t.Fatal("epoch-mismatch stream.ready did not trigger a resync")
		}
	})
	t.Run("gated attach ignores it", func(t *testing.T) {
		h := newHost()
		h.gate = true
		h.onControl(d("e2", 99, true))
		if !h.gate || h.resyncAgain {
			t.Fatal("a gated stream.ready was not ignored")
		}
	})
}

// TestMapErrorSentinels pins the §6 sentinel mapping table and the invariant
// that policy refusals pass through verbatim (a front-end reads them).
func TestMapErrorSentinels(t *testing.T) {
	if mapError(nil) != nil {
		t.Fatal("mapError(nil) != nil")
	}
	plain := errors.New("plain failure")
	if got := mapError(plain); got != plain {
		t.Fatalf("mapError(plain) = %v, want the error unchanged", got)
	}

	cases := []struct {
		code     int
		sentinel error
	}{
		{hostapi.ErrCodeBusy, agenthost.ErrBusy},
		{hostapi.ErrCodeConflict, agenthost.ErrBusy},
		{hostapi.ErrCodeInternalTimeout, agenthost.ErrBusy},
		{hostapi.ErrCodeClosed, agenthost.ErrClosed},
		{hostapi.ErrCodeDetached, agenthost.ErrClosed},
		{hostapi.ErrCodeLeaseExpired, agenthost.ErrClosed},
		{hostapi.ErrCodeDeadline, agenthost.ErrCloseTimeout},
		{hostapi.ErrCodeNotACommand, agenthost.ErrNotACommand},
		{hostapi.ErrCodeUnsupported, agenthost.ErrUnsupported},
		{hostapi.ErrCodeUnavailable, agenthost.ErrUnsupported},
		{hostapi.ErrCodeAttached, agenthost.ErrAttached},
		{hostapi.ErrCodeNoSuchCall, agenthost.ErrNoSuchCall},
		{hostapi.ErrCodeNotFound, agenthost.ErrNoSuchCall},
	}
	for _, tc := range cases {
		wire := hostapi.NewError(tc.code, "host said no")
		got := mapError(wire)
		if !errors.Is(got, tc.sentinel) {
			t.Fatalf("code %d: errors.Is(%v, %v) = false, want true", tc.code, got, tc.sentinel)
		}
		// The wire detail stays reachable for errors.As and in the message.
		var werr *hostapi.WireError
		if !errors.As(got, &werr) || werr.Code != tc.code {
			t.Fatalf("code %d: wire error lost in %v", tc.code, got)
		}
		if !strings.Contains(got.Error(), "host said no") {
			t.Fatalf("code %d: message %q dropped the host detail", tc.code, got.Error())
		}
	}

	// Policy and credential refusals are returned verbatim.
	for _, code := range []int{hostapi.ErrCodeForbidden, hostapi.ErrCodeUnauthorized, hostapi.CodeInvalidParams, hostapi.ErrCodeRunFailed} {
		wire := hostapi.NewError(code, "policy detail")
		got := mapError(wire)
		if got != wire {
			t.Fatalf("code %d: mapError wrapped a verbatim refusal: %v", code, got)
		}
	}
}

// TestReverseHandlersFailClosed pins handleAsk and handlePermission (TC-TUI-008):
// an unreadable request, a foreign session or a missing seam answers without
// granting anything, and a permission is only ever allowed on an explicit
// allow from the operator.
func TestReverseHandlersFailClosed(t *testing.T) {
	askParams := func(sessionID string, questions ...hostapi.WireAskQuestion) json.RawMessage {
		raw, err := json.Marshal(hostapi.WireAskRequest{
			SessionID: sessionID, RequestID: "req-1", Questions: questions, TimeoutMs: 1000,
		})
		if err != nil {
			t.Fatalf("marshal ask request: %v", err)
		}
		return raw
	}
	permParams := func(sessionID string) json.RawMessage {
		raw, err := json.Marshal(hostapi.WirePermissionRequest{
			SessionID: sessionID, RequestID: "req-2", CallID: "call-1",
			ToolName: "bash", Summary: "rm -rf /", Cwd: "/work", TimeoutMs: 1000,
		})
		if err != nil {
			t.Fatalf("marshal permission request: %v", err)
		}
		return raw
	}

	t.Run("ask", func(t *testing.T) {
		h := newUnitHost()
		h.mu.Lock()
		h.sessionID = "sess"
		h.mu.Unlock()

		// Unreadable params are INVALID_PARAMS.
		if _, werr := h.handleAsk(context.Background(), json.RawMessage(`{`)); werr == nil || werr.Code != hostapi.CodeInvalidParams {
			t.Fatalf("malformed ask params: %v, want INVALID_PARAMS", werr)
		}
		// A foreign session is refused before the prompter is consulted.
		if _, werr := h.handleAsk(context.Background(), askParams("other", hostapi.WireAskQuestion{Question: "q"})); werr == nil || werr.Code != hostapi.ErrCodeForbidden {
			t.Fatalf("foreign-session ask: %v, want ERR_FORBIDDEN", werr)
		}
		// No prompter: unsupported, never an invented answer.
		params := askParams("sess",
			hostapi.WireAskQuestion{Question: "pick", Options: []string{"a", "b"}, Multi: true},
			hostapi.WireAskQuestion{Question: "why"},
		)
		if _, werr := h.handleAsk(context.Background(), params); werr == nil || werr.Code != hostapi.ErrCodeUnsupported {
			t.Fatalf("nil prompter: %v, want ERR_UNSUPPORTED", werr)
		}

		// The prompter sees the questions converted, and a cancelled wait is
		// ERR_CANCELLED.
		var seen agentcore.AskRequest
		calls := 0
		h.prompter = prompterFunc(func(ctx context.Context, req agentcore.AskRequest) (agentcore.AskResponse, error) {
			calls++
			seen = req
			return agentcore.AskResponse{}, context.Canceled
		})
		if _, werr := h.handleAsk(context.Background(), params); werr == nil || werr.Code != hostapi.ErrCodeCancelled {
			t.Fatalf("cancelled ask: %v, want ERR_CANCELLED", werr)
		}
		if calls != 1 {
			t.Fatalf("prompter calls = %d, want 1", calls)
		}
		if len(seen.Questions) != 2 || seen.Questions[0].Question != "pick" || !seen.Questions[0].Multi ||
			len(seen.Questions[0].Options) != 2 || seen.Questions[1].Question != "why" {
			t.Fatalf("prompter saw %+v, want the two converted questions", seen.Questions)
		}

		// Any other prompter failure is ERR_UNAVAILABLE.
		h.prompter = prompterFunc(func(context.Context, agentcore.AskRequest) (agentcore.AskResponse, error) {
			return agentcore.AskResponse{}, errors.New("no terminal")
		})
		if _, werr := h.handleAsk(context.Background(), params); werr == nil || werr.Code != hostapi.ErrCodeUnavailable {
			t.Fatalf("failed ask: %v, want ERR_UNAVAILABLE", werr)
		}

		// A short answer list is refused rather than padded or truncated.
		h.prompter = prompterFunc(func(context.Context, agentcore.AskRequest) (agentcore.AskResponse, error) {
			return agentcore.AskResponse{Answers: []agentcore.AskAnswer{{Text: "only one"}}}, nil
		})
		_, werr := h.handleAsk(context.Background(), params)
		if werr == nil || werr.Code != hostapi.ErrCodeUnavailable {
			t.Fatalf("short answer list: %v, want ERR_UNAVAILABLE", werr)
		}
		if !strings.Contains(werr.Message, "answered 1 of 2") {
			t.Fatalf("short answer message = %q, want the counts", werr.Message)
		}

		// A full answer list is returned aligned by index.
		h.prompter = prompterFunc(func(context.Context, agentcore.AskRequest) (agentcore.AskResponse, error) {
			return agentcore.AskResponse{Answers: []agentcore.AskAnswer{
				{Selected: []string{"a"}, Text: "note"},
				{Text: "because"},
			}}, nil
		})
		res, werr := h.handleAsk(context.Background(), params)
		if werr != nil {
			t.Fatalf("successful ask: %v", werr)
		}
		wire, ok := res.(hostapi.WireAskResponse)
		if !ok || len(wire.Answers) != 2 {
			t.Fatalf("ask result = %#v, want two wire answers", res)
		}
		if wire.Answers[0].Text != "note" || len(wire.Answers[0].Selected) != 1 || wire.Answers[0].Selected[0] != "a" {
			t.Fatalf("answer 0 = %+v, want selected [a] and text note", wire.Answers[0])
		}
		if wire.Answers[1].Text != "because" {
			t.Fatalf("answer 1 = %+v, want text because", wire.Answers[1])
		}

		// An unattached adapter (empty own session) accepts the request, as does
		// a request without a session id.
		loose := newUnitHost()
		loose.prompter = h.prompter
		if _, werr := loose.handleAsk(context.Background(), params); werr != nil {
			t.Fatalf("unattached adapter refused ask: %v", werr)
		}
		h.prompter = prompterFunc(func(context.Context, agentcore.AskRequest) (agentcore.AskResponse, error) {
			return agentcore.AskResponse{Answers: []agentcore.AskAnswer{{}, {}}}, nil
		})
		if _, werr := h.handleAsk(context.Background(), askParams("", hostapi.WireAskQuestion{Question: "a"}, hostapi.WireAskQuestion{Question: "b"})); werr != nil {
			t.Fatalf("sess-less ask on an attached adapter: %v", werr)
		}
	})

	t.Run("permission", func(t *testing.T) {
		deny := hostclient.PermissionResponse{Allow: false, Always: false}
		h := newUnitHost()
		h.mu.Lock()
		h.sessionID = "sess"
		h.mu.Unlock()

		// Every failure path is an explicit denial.
		for name, check := range map[string]func() (any, *hostapi.WireError){
			"malformed params": func() (any, *hostapi.WireError) {
				return h.handlePermission(context.Background(), json.RawMessage(`{`))
			},
			"foreign session": func() (any, *hostapi.WireError) { return h.handlePermission(context.Background(), permParams("other")) },
			"no approver":     func() (any, *hostapi.WireError) { return h.handlePermission(context.Background(), permParams("sess")) },
		} {
			res, werr := check()
			if werr != nil {
				t.Fatalf("%s: permission must answer a result, not an error: %v", name, werr)
			}
			if res != any(deny) {
				t.Fatalf("%s: result = %#v, want a denial", name, res)
			}
		}

		var seen agenthost.PermissionRequest
		calls := 0
		h.approver = approverFunc(func(ctx context.Context, req agenthost.PermissionRequest) (agenthost.PermissionDecision, error) {
			calls++
			seen = req
			return agenthost.PermissionDecision{Allow: false, Always: true}, nil
		})
		// The operator denying wins, even with Always set.
		res, werr := h.handlePermission(context.Background(), permParams("sess"))
		if werr != nil || res != any(deny) {
			t.Fatalf("operator denial: result %#v error %v, want a denial", res, werr)
		}
		if calls != 1 || seen.CallID != "call-1" || seen.ToolName != "bash" || seen.InputPreview != "rm -rf /" || seen.Cwd != "/work" {
			t.Fatalf("approver saw %+v (calls=%d), want the converted request", seen, calls)
		}

		// An approver error is a denial, never a grant.
		h.approver = approverFunc(func(context.Context, agenthost.PermissionRequest) (agenthost.PermissionDecision, error) {
			return agenthost.PermissionDecision{Allow: true}, errors.New("ui crashed")
		})
		if res, werr := h.handlePermission(context.Background(), permParams("sess")); werr != nil || res != any(deny) {
			t.Fatalf("approver error: result %#v error %v, want a denial", res, werr)
		}

		// Only an explicit allow grants, and Always travels with it.
		h.approver = approverFunc(func(context.Context, agenthost.PermissionRequest) (agenthost.PermissionDecision, error) {
			return agenthost.PermissionDecision{Allow: true, Always: true}, nil
		})
		res, werr = h.handlePermission(context.Background(), permParams("sess"))
		allow, ok := res.(hostclient.PermissionResponse)
		if werr != nil || !ok || !allow.Allow || !allow.Always {
			t.Fatalf("explicit allow: result %#v error %v, want allow+always", res, werr)
		}
		h.approver = approverFunc(func(context.Context, agenthost.PermissionRequest) (agenthost.PermissionDecision, error) {
			return agenthost.PermissionDecision{Allow: true}, nil
		})
		res, _ = h.handlePermission(context.Background(), permParams("sess"))
		allow = res.(hostclient.PermissionResponse)
		if !allow.Allow || allow.Always {
			t.Fatalf("one-shot allow: result %#v, want allow without always", allow)
		}

		// A foreign-session request never reaches the approver.
		calls = 0
		h.approver = approverFunc(func(context.Context, agenthost.PermissionRequest) (agenthost.PermissionDecision, error) {
			calls++
			return agenthost.PermissionDecision{Allow: true}, nil
		})
		if res, _ := h.handlePermission(context.Background(), permParams("other")); res != any(deny) || calls != 0 {
			t.Fatalf("foreign-session permission reached the approver: result %#v calls %d", res, calls)
		}
	})

	t.Run("ownsSession", func(t *testing.T) {
		h := newUnitHost()
		if !h.ownsSession("anything") {
			t.Fatal("an unattached adapter rejected every session")
		}
		h.mu.Lock()
		h.sessionID = "mine"
		h.mu.Unlock()
		if !h.ownsSession("mine") || !h.ownsSession("") {
			t.Fatal("own or empty session id was rejected")
		}
		if h.ownsSession("other") {
			t.Fatal("a foreign session id was accepted")
		}
	})
}

// prompterFunc adapts a function to the Prompter seam.
type prompterFunc func(ctx context.Context, req agentcore.AskRequest) (agentcore.AskResponse, error)

func (f prompterFunc) Ask(ctx context.Context, req agentcore.AskRequest) (agentcore.AskResponse, error) {
	return f(ctx, req)
}

// approverFunc adapts a function to the Approver seam.
type approverFunc func(ctx context.Context, req agenthost.PermissionRequest) (agenthost.PermissionDecision, error)

func (f approverFunc) ApproveTool(ctx context.Context, req agenthost.PermissionRequest) (agenthost.PermissionDecision, error) {
	return f(ctx, req)
}

// TestRequestIDMinted pins the idempotency id every client-initiated write
// carries: 128 bits of randomness, hex-encoded, and never repeated.
func TestRequestIDMinted(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 64; i++ {
		id := newRequestID()
		if len(id) != 32 {
			t.Fatalf("request id %q has %d chars, want 32", id, len(id))
		}
		if seen[id] {
			t.Fatalf("request id %q was reused", id)
		}
		seen[id] = true
	}
}
