package agenthost

// This file implements the session-scoped event sequencer
// (spec-tui-host-split §4.7).
//
// Two kinds of frame share the event channel. Run-scoped frames are emitted
// directly by the run's pump and are naturally ordered inside that run.
// Session-scoped frames (Notice, QueueUpdate, ReloadNotice) carry a monotonic
// revision and are published from many places, so they must pass through one
// point: publishLocked bumps the revision, rewrites it into the frame, appends
// the frame to the transmit queue and nudges the dispatcher. Only the dispatcher
// emits them, which is what makes the revisions monotonic on the wire even when
// the publishers are on different goroutines.
//
// The two faces make no promise about their relative order, so no frame depends
// on one.

// publishLocked queues one session-scoped frame. The caller must hold stateMu:
// the revision counter, the transmit queue and the wake-up are all guarded by
// it, and a frame must be assigned its revision in the same critical section
// that appends it, or two publishers could interleave and invert them.
//
// Only the three session-scoped frames may go through here; a run-scoped frame
// has no revision and belongs on the pump's own emit path, so it is a
// programming error (a panic, not a silent drop).
func (h *agentHost) publishLocked(ev Event) {
	h.rev++
	switch e := ev.(type) {
	case QueueUpdate:
		// The type assertion yields a copy. Writing the revision back into the
		// copy and re-assigning ev is what actually carries it: without `ev = e`
		// the revision is lost and the frame travels with a zero Rev, which is
		// exactly the value-copy trap the sequencer test guards.
		e.Rev = h.rev
		ev = e
	case ReloadNotice:
		e.Rev = h.rev
		ev = e
	case Notice:
		e.Rev = h.rev
		ev = e
	default:
		panic("publishLocked: run-scoped event")
	}
	h.txq = append(h.txq, ev)
	// Bounded: past the soft limit, fold adjacent QueueUpdates into one. A
	// front-end only ever needs the latest queue, so the older snapshots are
	// dead weight; folding keeps the queue short without ever blocking the
	// publisher.
	if len(h.txq) > txQueueSoftLimit {
		h.txq = compactQueueUpdates(h.txq)
	}
	// Non-blocking wake-up: a pending signal already means the dispatcher has
	// not drained yet, so a second one would be redundant. Blocking here would
	// put a publisher's critical section behind the dispatcher.
	select {
	case h.txSignal <- struct{}{}:
	default:
	}
}

// compactQueueUpdates folds runs of adjacent QueueUpdate frames into one, keeping
// the newest revision and the newest item list. Every other frame — a
// ReloadNotice, a Notice — keeps its exact position and is never merged or
// dropped. The 256 bound is therefore soft: a storm of notices still grows the
// queue, which does not happen in practice.
func compactQueueUpdates(txq []Event) []Event {
	out := make([]Event, 0, len(txq))
	for _, ev := range txq {
		if qu, ok := ev.(QueueUpdate); ok && len(out) > 0 {
			if _, adjacent := out[len(out)-1].(QueueUpdate); adjacent {
				// The newer frame supersedes the one before it: its Rev is
				// higher and its Items are the whole queue as of now.
				out[len(out)-1] = qu
				continue
			}
		}
		out = append(out, ev)
	}
	return out
}
