package hostremote

// Regression tests for the full-rebuild handoff (spec-host-standard-interface
// §7.2, TC-TUI-006, TC-TUI-014): a full rebuild must hand the front-end ONE
// authoritative snapshot (committed history + the unfinished turn's tail)
// ordered by a single in-band RebuildReady fence, never restating the tail as
// RunStarted/TextDelta/ToolStart frames on top of the snapshot (the old
// duplication defect), and the forceHistory path (a frame the adapter's own
// queue dropped) must make the rebuild fall back on authoritative history rather
// than an incremental replay from a cursor that already moved past the loss.

import (
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

// TestPendingBufferOverflowForcesHistory pins the two places that raise
// forceHistory: the bounded pending buffer dropping a frame while the gate is
// closed, and the pump's own queue-overflow notice. Both mean the cursor moved
// past a frame the front-end never saw, which no incremental replay can repair.
func TestPendingBufferOverflowForcesHistory(t *testing.T) {
	t.Run("dropping a held-back frame marks the stream for a history rebuild", func(t *testing.T) {
		h := newUnitHost()
		h.seqMu.Lock()
		h.gate = true
		for i := 0; i < pendingCap; i++ {
			h.bufferLocked(wireEv(hostapi.EventTypeTextDelta, "e1", uint64(i+1), `{"delta":"x"}`))
		}
		if h.forceHistory {
			t.Fatal("forceHistory was set before the pending buffer overflowed")
		}
		if len(h.pending) != pendingCap {
			t.Fatalf("pending = %d, want the cap %d", len(h.pending), pendingCap)
		}
		h.bufferLocked(wireEv(hostapi.EventTypeTextDelta, "e1", uint64(pendingCap+1), `{"delta":"dropped"}`))
		h.seqMu.Unlock()

		if !h.forceHistory {
			t.Fatal("a dropped held-back frame did not set forceHistory")
		}
		if len(h.pending) != pendingCap {
			t.Fatalf("pending after the overflow = %d, want the buffer kept at its cap %d", len(h.pending), pendingCap)
		}
	})

	t.Run("overflowResync raises the flag even with nothing held back", func(t *testing.T) {
		h := newUnitHost()
		// Stop the adapter before startResync so the client-less unit host does
		// not spawn a rebuild goroutine; overflowResync raises the flag first.
		h.qmu.Lock()
		h.qClosed = true
		h.qmu.Unlock()
		h.overflowResync()

		h.seqMu.Lock()
		defer h.seqMu.Unlock()
		if !h.forceHistory {
			t.Fatal("overflowResync did not force a history rebuild")
		}
	})
}

// TestPublishRebuildNewestWinsAndGenerationsIncrease pins the snapshot channel
// contract the front-end relies on: each full rebuild bumps the generation, the
// fence enqueued on the event stream carries the snapshot's own generation, and
// an undelivered snapshot is superseded by the newer one instead of queueing
// behind it.
func TestPublishRebuildNewestWinsAndGenerationsIncrease(t *testing.T) {
	h := newUnitHost()
	history := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("committed")}},
	}
	partial := &hostapi.WirePartial{RunID: "r2", UserPrompt: "go", Text: "tail text"}

	h.seqMu.Lock()
	h.publishRebuildLocked(nil, nil)
	h.publishRebuildLocked(history, partial)
	h.seqMu.Unlock()

	fences := drainQueue(h)
	if len(fences) != 2 {
		t.Fatalf("two full rebuilds enqueued %d frames, want only the two RebuildReady fences: %#v", len(fences), fences)
	}
	first, ok := fences[0].(agenthost.RebuildReady)
	if !ok {
		t.Fatalf("frame 0 = %T, want RebuildReady", fences[0])
	}
	second, ok := fences[1].(agenthost.RebuildReady)
	if !ok {
		t.Fatalf("frame 1 = %T, want RebuildReady", fences[1])
	}
	if second.Generation != first.Generation+1 {
		t.Fatalf("generations = %d then %d, want consecutive", first.Generation, second.Generation)
	}

	// The channel holds one entry: the undelivered first snapshot was superseded.
	snap := <-h.Rebuilds()
	if snap.Generation != second.Generation {
		t.Fatalf("snapshot generation = %d, want the newest %d", snap.Generation, second.Generation)
	}
	if len(snap.History) != 1 || snap.Tail == nil || snap.Tail.RunID != "r2" || snap.Tail.Prompt != "go" || snap.Tail.Text != "tail text" {
		t.Fatalf("snapshot = %+v, want the newest history and tail", snap)
	}
	select {
	case extra := <-h.Rebuilds():
		t.Fatalf("an older snapshot was still queued behind the newest one: %+v", extra)
	default:
	}
}

// TestMiniredForceHistoryRebuildSnapshotCarriesHistoryAndTail is the end-to-end
// regression over the real hostmanager + hosthttp + hostclient stack: after a
// local frame drop (overflowResync) the rebuild must fall back on authoritative
// history even though the host's ring still covers the cursor. One snapshot must
// carry both the committed history and the unfinished turn's whole tail, the
// event stream must carry exactly one RebuildReady fence for it and no restated
// tail frames, and the next live delta must be delivered once.
func TestMiniredForceHistoryRebuildSnapshotCarriesHistoryAndTail(t *testing.T) {
	m := newMinired(t)
	c := m.connect(m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	host := m.factory.last(t)

	// One committed turn in the host's history shadow.
	committed := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("earlier question")}},
		assistantMsg("committed answer"),
	}
	host.emit(agenthost.ViewChanged{History: committed, Complete: true, ViewRev: 1})

	// A second turn is in flight: text, reasoning and one still-running tool.
	host.emit(agenthost.RunStarted{RunID: "r2", Prompt: "next"})
	host.emit(agenthost.TextDelta{RunID: "r2", Delta: "hel"})
	host.emit(agenthost.ThinkingDelta{RunID: "r2", Text: "weighing"})
	host.emit(agenthost.ToolStart{RunID: "r2", ID: "t1", Name: "bash", Input: map[string]any{"cmd": "ls"}})

	if ev, ok := nextEvent(t, h, 10*time.Second).(agenthost.RunStarted); !ok || ev.RunID != "r2" {
		t.Fatalf("event 0 = %#v, want RunStarted r2", ev)
	}
	if ev, ok := nextEvent(t, h, 10*time.Second).(agenthost.TextDelta); !ok || ev.Delta != "hel" {
		t.Fatalf("event 1 = %#v, want TextDelta hel", ev)
	}
	if ev, ok := nextEvent(t, h, 10*time.Second).(agenthost.ThinkingDelta); !ok || ev.Text != "weighing" {
		t.Fatalf("event 2 = %#v, want ThinkingDelta weighing", ev)
	}
	if ev, ok := nextEvent(t, h, 10*time.Second).(agenthost.ToolStart); !ok || ev.ID != "t1" || ev.Name != "bash" {
		t.Fatalf("event 3 = %#v, want ToolStart t1 bash", ev)
	}

	// The adapter's own queue dropped a frame: the cursor is current and the
	// ring still covers it, so only forceHistory asks for authoritative history.
	h.overflowResync()
	waitUntil(t, "the forced history rebuild settles", func() bool {
		h.seqMu.Lock()
		defer h.seqMu.Unlock()
		return !h.gate && !h.resyncBusy
	})

	var snap agenthost.RebuildSnapshot
	select {
	case snap = <-h.Rebuilds():
	case <-time.After(5 * time.Second):
		t.Fatal("a rebuild after a local drop delivered no snapshot")
	}
	if len(snap.History) != len(committed) {
		t.Fatalf("snapshot history = %d messages, want the %d committed ones: %+v", len(snap.History), len(committed), snap.History)
	}
	var histText strings.Builder
	for _, msg := range snap.History {
		switch mm := msg.(type) {
		case agentcore.UserMessage:
			histText.WriteString(agentcore.ContentToText(mm.Content))
		case *agentcore.UserMessage:
			histText.WriteString(agentcore.ContentToText(mm.Content))
		case agentcore.AssistantMessage:
			histText.WriteString(agentcore.ContentToText(mm.Content))
		case *agentcore.AssistantMessage:
			histText.WriteString(agentcore.ContentToText(mm.Content))
		}
		histText.WriteString("\n")
	}
	for _, want := range []string{"earlier question", "committed answer"} {
		if !strings.Contains(histText.String(), want) {
			t.Fatalf("snapshot history text %q is missing %q", histText.String(), want)
		}
	}
	if snap.Tail == nil {
		t.Fatal("snapshot tail is nil, want the unfinished turn")
	}
	if snap.Tail.RunID != "r2" || snap.Tail.Prompt != "next" || snap.Tail.Text != "hel" || snap.Tail.Thinking != "weighing" {
		t.Fatalf("snapshot tail = %+v, want run r2 with prompt/text/thinking", snap.Tail)
	}
	if len(snap.Tail.Tools) != 1 || snap.Tail.Tools[0].ID != "t1" || snap.Tail.Tools[0].Name != "bash" || snap.Tail.Tools[0].Status != "running" {
		t.Fatalf("snapshot tail tools = %+v, want the one running bash call", snap.Tail.Tools)
	}

	// The fence is the only frame the rebuild added to the stream.
	ev := nextEvent(t, h, 10*time.Second)
	ready, ok := ev.(agenthost.RebuildReady)
	if !ok || ready.Generation != snap.Generation {
		t.Fatalf("first event after the rebuild = %#v, want RebuildReady generation %d", ev, snap.Generation)
	}
	expectNoEvent(t, h, 200*time.Millisecond)

	// The tracking state adopted the tail, so the next live delta is delivered
	// once as its own increment, never as a restatement of what the snapshot had.
	host.emit(agenthost.TextDelta{RunID: "r2", Delta: "lo"})
	ev = nextEvent(t, h, 10*time.Second)
	td, ok := ev.(agenthost.TextDelta)
	if !ok || td.Delta != "lo" || td.RunID != "r2" {
		t.Fatalf("post-rebuild event = %#v, want only TextDelta lo", ev)
	}
	host.emit(agenthost.Done{RunID: "r2"})
	if ev, ok := nextEvent(t, h, 10*time.Second).(agenthost.Done); !ok {
		t.Fatalf("final event = %#v, want Done", ev)
	}
}

// TestForceHistoryIsConsumedOnlyAtCommit pins the retry invariant of the
// forceHistory handoff: the drop request a rebuild captures at its start is
// cleared only when the authoritative history it asked for is committed, and the
// clear consumes only that request. A drop that lands while the rebuild runs
// (its generation moved) must stay raised for the next round, so a failed or
// superseded rebuild can never silently downgrade the retry to an incremental
// replay the advanced cursor cannot repair.
func TestForceHistoryIsConsumedOnlyAtCommit(t *testing.T) {
	h := newUnitHost()

	// The drop that triggers a rebuild: captured at its start, consumed when the
	// history it asked for is committed.
	h.seqMu.Lock()
	h.markForceHistoryLocked()
	captured := h.forceHistoryGen
	h.seqMu.Unlock()
	if captured == 0 {
		t.Fatal("a drop did not bump forceHistoryGen")
	}

	h.seqMu.Lock()
	h.consumeForceHistoryLocked(captured)
	cleared := !h.forceHistory
	h.seqMu.Unlock()
	if !cleared {
		t.Fatal("committing the authoritative history did not consume the captured drop request")
	}

	// A second drop starts another rebuild, and a further drop lands while it is
	// still running: the older snapshot's clear must not erase the newer raise.
	h.seqMu.Lock()
	h.markForceHistoryLocked()
	captured = h.forceHistoryGen
	h.markForceHistoryLocked()
	newer := h.forceHistoryGen
	h.consumeForceHistoryLocked(captured)
	stillRaised := h.forceHistory
	h.seqMu.Unlock()
	if newer == captured {
		t.Fatal("a drop during the rebuild did not bump forceHistoryGen")
	}
	if !stillRaised {
		t.Fatal("a drop recorded during the rebuild was clobbered by the older snapshot's clear")
	}

	// The next round captures the newer generation and consumes it at its commit.
	h.seqMu.Lock()
	h.consumeForceHistoryLocked(newer)
	clearedAgain := !h.forceHistory
	h.seqMu.Unlock()
	if !clearedAgain {
		t.Fatal("the next rebuild round did not consume the newer drop request")
	}
}
