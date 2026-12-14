package agenthost

// This file implements the host's sending side (spec-tui-host-split §4.6, §4.7):
// emit, the send group that finalize waits on, and the single dispatcher that
// turns publishLocked's transmit queue into frames.
//
// Two producers share the channel. The run's pump emits run-scoped frames
// directly, in its own order. Session-scoped frames (Notice, QueueUpdate,
// ReloadNotice) are queued by publishLocked under stateMu and sent here by the
// one dispatcher, which is what makes their revisions monotonic on the wire even
// though many goroutines publish them. The two faces promise no relative order,
// so no frame depends on one.
//
// The event channel is bounded and blocking: a burst of tool events queues
// without stalling the run, and past the cap the producer waits rather than
// losing a frame. Only finalize, which closes drop, abandons a blocked send.

// emit delivers one frame on the event channel. It is safe to call from any
// goroutine and from any lock except emitMu itself.
//
// The closed check and the send-group Add happen under emitMu, so finalize can
// close drop and start its drainer knowing no sender can join afterwards: that
// is what makes sendWG.Wait() converge before close(events).
func (h *agentHost) emit(ev Event) {
	h.emitMu.Lock()
	if h.closed {
		h.emitMu.Unlock()
		return
	}
	h.sendWG.Add(1)
	h.emitMu.Unlock()
	if h.spec.EmitBarrier != nil {
		// Test-only stop between joining the send group and entering the select,
		// so a test can hold a sender that Close's sendWG.Wait must wait for.
		h.spec.EmitBarrier()
	}
	defer h.sendWG.Done()
	select {
	case h.events <- ev:
	case <-h.drop:
		// finalize closed drop: the frame may be dropped. Nothing may block here,
		// or the finalizer could never reach close(events).
	}
}

// dispatch is the single sender of session-scoped frames. It wakes on txSignal,
// takes the whole transmit queue under stateMu, releases the lock, and only then
// emits each frame — so a slow consumer never holds stateMu, and every send
// still goes through emit (and therefore through the send group).
//
// It stops on stopDrain, which finalize closes after the send group has drained:
// any frames still queued at that point are dropped on purpose (the host is
// closing). The dispatcher is deliberately not joined — by then closed is set,
// so its emit is a no-op.
func (h *agentHost) dispatch() {
	for {
		select {
		case <-h.txSignal:
			h.stateMu.Lock()
			queued := h.txq
			h.txq = nil
			h.stateMu.Unlock()
			for _, ev := range queued {
				h.emit(ev)
			}
		case <-h.stopDrain:
			return
		}
	}
}

// drainer discards whatever is still buffered on the event channel while the
// host shuts down. Without it the frames left in the buffer would have no
// consumer, and the send group could only converge because drop is closed; a
// drainer also makes the shutdown deterministic when a front-end is gone.
//
// It is started by finalize (first step b), never by New: starting it earlier
// would compete with the front-end for every frame from the first event on.
func (h *agentHost) drainer() {
	defer close(h.drained)
	for {
		select {
		case <-h.events:
		case <-h.stopDrain:
			return
		}
	}
}
