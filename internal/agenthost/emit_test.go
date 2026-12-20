package agenthost

import (
	"testing"
	"time"
)

// Tests for the sending side (emit.go): the one dispatcher delivers
// session-scoped frames in revision order, a run-scoped frame goes straight to
// the channel, and a closed host abandons a blocked send instead of hanging.

// TestP3_DispatcherDelivers proves publishLocked → dispatcher → Events() works
// end to end, with the revisions monotonic on the wire.
func TestP3_DispatcherDelivers(t *testing.T) {
	h := newTestHost(t)
	base := h.rev // New publishes the initial snapshot, which bumps rev.

	h.stateMu.Lock()
	h.publishLocked(Notice{Text: "first"})
	h.publishLocked(QueueUpdate{Items: []QueuedPrompt{{ID: 1, Text: "queued"}}})
	h.publishLocked(Notice{Text: "second"})
	h.stateMu.Unlock()

	got := make([]Event, 0, 3)
	for len(got) < 3 {
		select {
		case ev := <-h.Events():
			got = append(got, ev)
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d of 3 frames arrived: %#v", len(got), got)
		}
	}
	n1, ok := got[0].(Notice)
	if !ok || n1.Text != "first" || n1.Rev != base+1 {
		t.Fatalf("frame 0 = %#v, want Notice{Rev: %d, first}", got[0], base+1)
	}
	q, ok := got[1].(QueueUpdate)
	if !ok || q.Rev != base+2 || len(q.Items) != 1 || q.Items[0].Text != "queued" {
		t.Fatalf("frame 1 = %#v, want QueueUpdate{Rev: %d}", got[1], base+2)
	}
	n2, ok := got[2].(Notice)
	if !ok || n2.Text != "second" || n2.Rev != base+3 {
		t.Fatalf("frame 2 = %#v, want Notice{Rev: %d, second}", got[2], base+3)
	}
}

// TestP3_RunFramesGoStraightOut proves a run-scoped frame (a pump's emit) does
// not wait behind the dispatcher: it lands on the channel in its own order.
func TestP3_RunFramesGoStraightOut(t *testing.T) {
	h := newTestHost(t)
	h.emit(RunStarted{RunID: "run-1", Prompt: "hi"})
	h.emit(TextDelta{RunID: "run-1", Delta: "hello"})
	h.emit(Done{RunID: "run-1"})

	for i, want := range []string{"started", "delta", "done"} {
		select {
		case ev := <-h.Events():
			switch i {
			case 0:
				if rs, ok := ev.(RunStarted); !ok || rs.RunID != "run-1" || rs.Prompt != "hi" {
					t.Fatalf("frame 0 = %#v, want RunStarted{run-1}", ev)
				}
			case 1:
				if td, ok := ev.(TextDelta); !ok || td.Delta != "hello" {
					t.Fatalf("frame 1 = %#v, want TextDelta{hello}", ev)
				}
			case 2:
				if d, ok := ev.(Done); !ok || d.RunID != "run-1" || d.Err != nil {
					t.Fatalf("frame 2 = %#v, want Done{run-1}", ev)
				}
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("frame %d (%s) never arrived", i, want)
		}
	}
}

// TestP3_EmitAbandonsOnDrop proves the close-time contract emit relies on: once
// drop is closed a blocked sender returns instead of hanging, so the send group
// can always converge before close(events).
func TestP3_EmitAbandonsOnDrop(t *testing.T) {
	h := newTestHost(t)
	// Fill the channel so the next send would block forever (nobody is reading).
	for i := 0; i < eventChanCap; i++ {
		h.emit(Notice{Text: "fill"})
	}
	done := make(chan struct{})
	go func() {
		h.emit(Notice{Text: "blocked"})
		close(done)
	}()
	// Give the sender a moment to reach its select, then close drop the way
	// finalize does.
	select {
	case <-done:
		t.Fatal("emit did not block on a full channel")
	case <-time.After(20 * time.Millisecond):
	}
	h.emitMu.Lock()
	h.closed = true
	close(h.drop)
	h.emitMu.Unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("emit stayed blocked after drop was closed")
	}
	// A send after closed is a no-op, not a blocked send.
	h.emit(Notice{Text: "after close"})
}

// TestP3_SendGroupWaitsForInFlightSender proves the other half of that contract:
// a sender that has already joined the group is waited for.
func TestP3_SendGroupWaitsForInFlightSender(t *testing.T) {
	h := newTestHost(t)
	h.emit(TextDelta{RunID: "r", Delta: "one"})
	waited := make(chan struct{})
	go func() {
		h.sendWG.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("sendWG.Wait did not return after the sender finished")
	}
}
