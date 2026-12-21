package hostremote

// This file implements the connection-loss report (spec-host-standard-interface
// §10.10 TC-TUI-013, §7.2): when the client connection dies while a run is live,
// the adapter closes that run out with a failed Done frame.
//
// The host owns the running turn, so a client that loses its connection does not
// cancel anything host-side (§3.4). The front-end, however, is still showing a
// spinner, and the reverse request that was parked in a permission panel has
// been failed with no frame to say so. No wire frame can arrive on a dead
// connection, so without this report the TUI would stay "running" forever and
// would never show the failure TC-TUI-013 requires.
//
// The rules it keeps:
//
//   - Only a live run is reported. A connection that dies while the session is
//     idle has nothing to close out, and a synthesized Done would print a
//     failure line for no run.
//   - Close is not a loss. Close marks the adapter closing before it tears the
//     connection down, so a deliberate shutdown reports nothing.
//   - One report per connection. The watcher waits for the client's event
//     dispatcher to drain what it already received: a Done that won the race is
//     the one the front-end sees, and a real Done that lands right after the
//     synthesized one is dropped rather than duplicated.

import (
	"context"
	"errors"
	"fmt"

	"github.com/roberChen/pigo/internal/agenthost"
)

// errConnectionLost is the base error of the synthesized Done frame. The
// client's own read error is appended as detail when there is one.
var errConnectionLost = errors.New("connection to the host was lost")

// markLiveRun records that runID is in flight. It is called for every RunStarted
// the adapter delivers and for a partial that describes an unfinished turn, so
// a run the front-end learned about from a rebuild is covered too.
func (h *Host) markLiveRun(runID string) {
	h.runMu.Lock()
	h.liveRun = runID
	h.runActive = true
	h.runGen++
	h.runMu.Unlock()
}

// recordSubmittedRun installs a run the Submit reply started, unless a frame
// already moved the run generation while the RPC was in flight: a fast run can
// start and finish before its reply is read, and the frames are the truth.
// runID is empty for a prompt awaiting an automatic reload: a run is coming,
// but its id is not known until RunStarted arrives.
//
// A reply that lands after the connection watcher already reported the loss is
// the one race this state exists for: the run started host-side before the
// wire died, so it gets the same failed Done the watcher would have emitted.
func (h *Host) recordSubmittedRun(gen uint64, runID string) {
	h.runMu.Lock()
	if h.runGen != gen {
		h.runMu.Unlock()
		return
	}
	h.liveRun = runID
	h.runActive = true
	h.runGen++
	if !h.connLost {
		h.runMu.Unlock()
		return
	}
	if h.syntheticDone {
		// An earlier loss was already reported for another run; this connection
		// is gone, so the new run gets its own report rather than silence.
		h.syntheticDone = false
	}
	h.runActive = false
	h.liveRun = ""
	h.syntheticDone = true
	h.syntheticDoneRun = runID
	h.runMu.Unlock()
	h.enqueue(agenthost.Done{RunID: runID, Err: h.connectionLostCause()})
}

// connectionLostCause builds the error a synthesized Done carries: the base
// sentinel plus the client's own read error, when there is one.
func (h *Host) connectionLostCause() error {
	if h.client != nil {
		if rerr := h.client.ReadErr(); rerr != nil {
			return fmt.Errorf("%w: %v", errConnectionLost, rerr)
		}
	}
	return errConnectionLost
}

// clearLiveRun records that the live run ended (a Done frame was delivered).
func (h *Host) clearLiveRun() {
	h.runMu.Lock()
	h.liveRun = ""
	h.runActive = false
	h.runGen++
	h.runMu.Unlock()
}

// resetRunTracking forgets the previous session's live run and any report state.
// It runs on every attach and session switch: the new session starts from its
// own run state.
func (h *Host) resetRunTracking() {
	h.runMu.Lock()
	h.liveRun = ""
	h.runActive = false
	h.connLost = false
	h.syntheticDone = false
	h.syntheticDoneRun = ""
	h.runMu.Unlock()
}

// dropDuplicateDone reports whether ev is the real Done for a run whose failure
// the connection-loss report already synthesized. The cursor has already
// advanced; the front-end must see the run end once, not twice.
func (h *Host) dropDuplicateDone(runID string) bool {
	h.runMu.Lock()
	defer h.runMu.Unlock()
	if !h.syntheticDone || h.syntheticDoneRun != runID {
		return false
	}
	h.syntheticDone = false
	h.syntheticDoneRun = ""
	return true
}

// watchConnection waits for the client connection to end and reports it when a
// run was live. Open starts it after attach succeeds and tracks it with bgWG so
// Close waits for it.
func (h *Host) watchConnection() {
	defer h.bgWG.Done()
	select {
	case <-h.stop:
		return
	case <-h.client.Done():
	}
	if h.stopped() {
		return
	}
	// Let the client's dispatcher drain the frames it had already received: a
	// Done that arrived just before the connection died is the authoritative
	// end of the run and must win over the synthesized report.
	ctx, cancel := context.WithTimeout(context.Background(), quickTimeout)
	_ = h.client.FlushEvents(ctx)
	cancel()
	h.reportConnectionLost()
}

// reportConnectionLost emits the failed Done frame for a live run, exactly once.
// It is silent when the adapter is closing, when nothing was running, or when a
// loss for this connection was already reported.
func (h *Host) reportConnectionLost() {
	if h.halted() {
		return
	}
	h.runMu.Lock()
	if h.connLost || !h.runActive {
		h.runMu.Unlock()
		return
	}
	h.connLost = true
	h.runActive = false
	runID := h.liveRun
	h.liveRun = ""
	h.syntheticDone = true
	h.syntheticDoneRun = runID
	h.runMu.Unlock()

	h.enqueue(agenthost.Done{RunID: runID, Err: h.connectionLostCause()})
}
