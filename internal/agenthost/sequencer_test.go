package agenthost

// Tests for the session-scoped event sequencer (sequencer.go): the revision is
// written back into a copy of the frame rather than lost on the caller's value,
// the revision is monotonic, only the three session-scoped frames may go through
// it, and the transmit queue folds runs of QueueUpdates without disturbing
// anything in between.

import (
	"reflect"
	"strings"
	"testing"
)

// TestP1_SequencerValueCopy pins the value-copy semantics of publishLocked: the
// type assertion yields a copy, so assigning the revision back into that copy is
// the only thing that carries it, and the struct the caller passed keeps its
// zero Rev. Getting this wrong loses every revision silently.
func TestP1_SequencerValueCopy(t *testing.T) {
	newHost := func() *agentHost {
		return &agentHost{txSignal: make(chan struct{}, 1)}
	}

	t.Run("revisions are assigned to the copy, not the caller", func(t *testing.T) {
		h := newHost()

		notice := Notice{Text: "a"}
		queue := QueueUpdate{Items: []QueuedPrompt{{ID: 7, Text: "hello"}}}
		reload := ReloadNotice{Text: "r"}

		h.publishLocked(notice)
		h.publishLocked(queue)
		h.publishLocked(reload)

		if len(h.txq) != 3 {
			t.Fatalf("txq has %d frames, want 3", len(h.txq))
		}
		if h.rev != 3 {
			t.Fatalf("h.rev = %d, want 3", h.rev)
		}

		// The frames on the queue carry the revisions.
		wantRevs := []uint64{1, 2, 3}
		for i, want := range wantRevs {
			rev, ok := eventRev(h.txq[i])
			if !ok {
				t.Fatalf("txq[%d] is %T, which has no revision", i, h.txq[i])
			}
			if rev != want {
				t.Fatalf("txq[%d] Rev = %d, want %d", i, rev, want)
			}
		}

		// The values the caller passed must be untouched: this is the assertion
		// that catches a missing `ev = e` (the revision would still show up on
		// the queue only by accident of pointer semantics, which value types do
		// not have).
		if notice.Rev != 0 {
			t.Fatalf("the caller's Notice.Rev = %d, want 0", notice.Rev)
		}
		if queue.Rev != 0 {
			t.Fatalf("the caller's QueueUpdate.Rev = %d, want 0", queue.Rev)
		}
		if reload.Rev != 0 {
			t.Fatalf("the caller's ReloadNotice.Rev = %d, want 0", reload.Rev)
		}

		// The payload survived the copy.
		queued, ok := h.txq[1].(QueueUpdate)
		if !ok {
			t.Fatalf("txq[1] is %T, want QueueUpdate", h.txq[1])
		}
		if len(queued.Items) != 1 || queued.Items[0].ID != 7 || queued.Items[0].Text != "hello" {
			t.Fatalf("txq[1].Items = %+v, want the queued prompt", queued.Items)
		}

		// The wake-up is non-blocking and holds at most one pending signal.
		if len(h.txSignal) != 1 {
			t.Fatalf("pending txSignal wakes = %d, want exactly 1", len(h.txSignal))
		}
		for i := 0; i < 100; i++ {
			h.publishLocked(Notice{Text: "flood"})
		}
		if len(h.txSignal) != 1 {
			t.Fatalf("a flooded publisher left %d wakes, want 1 (it must never block)", len(h.txSignal))
		}
		if h.rev != 103 {
			t.Fatalf("h.rev = %d after 103 frames, want 103", h.rev)
		}
	})

	t.Run("run-scoped frames panic", func(t *testing.T) {
		runScoped := []struct {
			name string
			ev   Event
		}{
			{"RunStarted", RunStarted{RunID: "r"}},
			{"TextDelta", TextDelta{RunID: "r", Delta: "d"}},
			{"ThinkingDelta", ThinkingDelta{RunID: "r", Text: "t"}},
			{"TurnEnd", TurnEnd{RunID: "r"}},
			{"ToolStart", ToolStart{RunID: "r", ID: "c", Name: "bash"}},
			{"ToolEnd", ToolEnd{RunID: "r", ID: "c"}},
			{"SubAgentProgress", SubAgentProgress{RunID: "r", ID: "c"}},
			{"SubAgentEnd", SubAgentEnd{RunID: "r", ID: "c"}},
			{"CompactionStart", CompactionStart{RunID: "r"}},
			{"Compaction", Compaction{RunID: "r"}},
			{"Telemetry", Telemetry{RunID: "r"}},
			{"Done", Done{RunID: "r"}},
		}
		for _, tc := range runScoped {
			h := newHost()
			msg := panicMessage(func() { h.publishLocked(tc.ev) })
			if msg == "" {
				t.Fatalf("%s did not panic: only the three session-scoped frames may use the sequencer", tc.name)
			}
			if !strings.Contains(msg, "run-scoped") {
				t.Fatalf("%s panicked with %q, want a run-scoped event panic", tc.name, msg)
			}
			// A rejected frame is never queued: the check happens before the
			// append, so a programming error cannot leak a Rev-less frame into
			// the transmit queue.
			if len(h.txq) != 0 {
				t.Fatalf("%s was queued despite the panic: txq = %#v", tc.name, h.txq)
			}
			if len(h.txSignal) != 0 {
				t.Fatalf("%s woke the dispatcher despite the panic", tc.name)
			}
		}
	})

	t.Run("compactQueueUpdates folds adjacent queue updates", func(t *testing.T) {
		in := []Event{
			Notice{Rev: 1, Text: "n1"},
			QueueUpdate{Rev: 2, Items: []QueuedPrompt{{ID: 1}}},
			QueueUpdate{Rev: 3, Items: []QueuedPrompt{{ID: 2}}},
			QueueUpdate{Rev: 4, Items: []QueuedPrompt{{ID: 3}}},
			ReloadNotice{Rev: 5, Text: "r"},
			QueueUpdate{Rev: 6, Items: []QueuedPrompt{{ID: 4}}},
			QueueUpdate{Rev: 7, Items: []QueuedPrompt{{ID: 5}}},
		}
		out := compactQueueUpdates(in)

		if len(out) != 4 {
			t.Fatalf("compacted to %d frames, want 4: %#v", len(out), out)
		}
		// Position 0: the notice is untouched.
		if n, ok := out[0].(Notice); !ok || n.Rev != 1 || n.Text != "n1" {
			t.Fatalf("out[0] = %#v, want Notice{Rev:1, Text:\"n1\"}", out[0])
		}
		// Position 1: the three adjacent queue updates collapse to the newest.
		if qu, ok := out[1].(QueueUpdate); !ok || qu.Rev != 4 {
			t.Fatalf("out[1] = %#v, want the newest QueueUpdate (Rev 4)", out[1])
		} else if len(qu.Items) != 1 || qu.Items[0].ID != 3 {
			t.Fatalf("out[1].Items = %+v, want the newest item list (ID 3)", qu.Items)
		}
		// Position 2: the reload notice keeps its place between the two runs of
		// queue updates — it is never merged away.
		if rn, ok := out[2].(ReloadNotice); !ok || rn.Rev != 5 || rn.Text != "r" {
			t.Fatalf("out[2] = %#v, want ReloadNotice{Rev:5, Text:\"r\"}", out[2])
		}
		// Position 3: the trailing pair collapses to the newest.
		if qu, ok := out[3].(QueueUpdate); !ok || qu.Rev != 7 {
			t.Fatalf("out[3] = %#v, want the newest QueueUpdate (Rev 7)", out[3])
		} else if len(qu.Items) != 1 || qu.Items[0].ID != 5 {
			t.Fatalf("out[3].Items = %+v, want the newest item list (ID 5)", qu.Items)
		}

		// The input slice is not rewritten under the caller.
		if qu, ok := in[1].(QueueUpdate); !ok || qu.Rev != 2 {
			t.Fatalf("compactQueueUpdates mutated its input: in[1] = %#v", in[1])
		}
		if qu, ok := in[2].(QueueUpdate); !ok || qu.Rev != 3 {
			t.Fatalf("compactQueueUpdates mutated its input: in[2] = %#v", in[2])
		}

		// A single queue update, an empty queue and a queue with no adjacent
		// duplicates all come back unchanged.
		if got := compactQueueUpdates(nil); len(got) != 0 {
			t.Fatalf("compactQueueUpdates(nil) = %#v, want empty", got)
		}
		single := []Event{QueueUpdate{Rev: 9}}
		if got := compactQueueUpdates(single); len(got) != 1 || !reflect.DeepEqual(got, single) {
			t.Fatalf("compactQueueUpdates(single) = %#v, want it unchanged", got)
		}
		alternating := []Event{
			QueueUpdate{Rev: 1}, Notice{Rev: 2}, QueueUpdate{Rev: 3}, Notice{Rev: 4},
		}
		if got := compactQueueUpdates(alternating); len(got) != 4 {
			t.Fatalf("non-adjacent queue updates were merged: %#v", got)
		}
	})

	t.Run("the soft limit folds on publish", func(t *testing.T) {
		h := newHost()
		for i := 0; i < 300; i++ {
			h.publishLocked(QueueUpdate{Items: []QueuedPrompt{{ID: uint64(i + 1)}}})
		}
		if len(h.txq) >= 300 {
			t.Fatalf("txq grew to %d frames: the soft limit did not fold", len(h.txq))
		}
		if len(h.txq) > txQueueSoftLimit {
			t.Fatalf("txq has %d frames, want at most the soft limit %d", len(h.txq), txQueueSoftLimit)
		}
		// Every surviving frame is a queue update with a strictly increasing
		// revision, and the last one is the newest publish.
		var lastRev uint64
		for i, ev := range h.txq {
			qu, ok := ev.(QueueUpdate)
			if !ok {
				t.Fatalf("txq[%d] is %T, want QueueUpdate", i, ev)
			}
			if qu.Rev <= lastRev {
				t.Fatalf("txq[%d].Rev = %d, want it above %d", i, qu.Rev, lastRev)
			}
			lastRev = qu.Rev
		}
		if lastRev != 300 {
			t.Fatalf("last Rev = %d, want 300", lastRev)
		}
		tail := h.txq[len(h.txq)-1].(QueueUpdate)
		if len(tail.Items) != 1 || tail.Items[0].ID != 300 {
			t.Fatalf("the newest frame carries %+v, want prompt 300", tail.Items)
		}
		// Folding really dropped the oldest frame rather than keeping them all.
		head := h.txq[0].(QueueUpdate)
		if head.Rev == 1 {
			t.Fatal("the very first queue update survived: nothing was folded")
		}
	})
}

// eventRev returns the revision of a session-scoped frame.
func eventRev(ev Event) (uint64, bool) {
	switch e := ev.(type) {
	case Notice:
		return e.Rev, true
	case QueueUpdate:
		return e.Rev, true
	case ReloadNotice:
		return e.Rev, true
	default:
		return 0, false
	}
}
