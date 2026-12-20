package agenthost

import (
	"reflect"

	"github.com/roberChen/pigo/internal/agentcore"
)

// This file implements the host's live history projection
// (spec-host-standard-interface §D14, §3.3 item 6, §4.3): ViewChanged and the
// HistorySnapshot seam.
//
// The committed history has one ordered boundary with the public event channel.
// Whenever a path mutates the messages a front-end would replay — a turn end, a
// successful compaction, the user message a run commits, a manual /compact or
// /rebuild, or a session switch — the host takes a deep copy of the full
// replayed history (resume prefix plus live context), bumps ViewRev and sends an
// internal ViewChanged frame synchronously before the public frame that describes
// the same change. A front-end that only reads the public stream can therefore
// reconstruct history at any sequence number without polling.
//
// ViewChanged is local to the process: it is not mapped to a wire event (the
// hub consumes it and maintains its own immutable history). HistorySnapshot is
// the read-only seam for the initial value when no run is in flight and for
// local callers.

// HistorySnapshot is an immutable view of the committed conversation. Complete
// is always true in this package: a snapshot is a full copy, while pagination is
// the hub's concern.
type HistorySnapshot struct {
	History  agentcore.MessageList
	Complete bool
	ViewRev  uint64
}

// pendingViewKind tags a history snapshot staged by the loop's OnHistoryCommit
// callback. The pump flushes the head entry only when the event it is about to
// translate has the matching kind, so a failed or no-op compaction event (which
// stages nothing) can never pop a turn-end snapshot.
type pendingViewKind int

const (
	pendingViewTurnEnd pendingViewKind = iota + 1
	pendingViewCompaction
)

// pendingView is one committed history snapshot waiting for the pump goroutine
// to translate the event that produced it.
type pendingView struct {
	kind    pendingViewKind
	history agentcore.MessageList
}

// historyWithPrefix joins a resumed session's pre-checkpoint replay prefix with
// the live context, deep-copying both sides so the result shares nothing with
// the run goroutine's message list or with the immutable prefix.
func historyWithPrefix(prefix, live agentcore.MessageList) agentcore.MessageList {
	if len(prefix) == 0 {
		return cloneMessageList(live)
	}
	out := make(agentcore.MessageList, 0, len(prefix)+len(live))
	out = append(out, cloneMessageList(prefix)...)
	out = append(out, cloneMessageList(live)...)
	return out
}

// sameHistory compares two message lists by value; nil and empty are equal.
func sameHistory(a, b agentcore.MessageList) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return reflect.DeepEqual(a, b)
}

// queueHistoryCommit is the loop's OnHistoryCommit callback. It runs on the loop
// goroutine right before the corresponding event is emitted on the stream, so
// the snapshot is taken at the exact point the history was committed; the pump
// then flushes it when it receives that event. The snapshot is stored under
// stateMu and retained until the pump pops it.
func (h *agentHost) queueHistoryCommit(ev agentcore.AgentEvent, prefix agentcore.MessageList, msgs agentcore.MessageList) {
	var kind pendingViewKind
	switch e := ev.(type) {
	case agentcore.TurnEndEvent:
		kind = pendingViewTurnEnd
	case agentcore.CompactionEvent:
		// Match the loop's predicate: only a successful compaction that folded
		// something rewrites the committed history.
		if e.ErrorMessage != "" || e.Retrying || e.SummarizedCount <= 0 {
			return
		}
		kind = pendingViewCompaction
	default:
		return
	}
	full := historyWithPrefix(prefix, msgs)
	h.stateMu.Lock()
	h.pendingViews = append(h.pendingViews, pendingView{kind: kind, history: full})
	h.stateMu.Unlock()
}

// historyCommitPrefix returns the current binding's replay prefix for a run's
// history callback. The prefix is immutable until the next session switch, and
// a run cannot overlap one.
func (h *agentHost) historyCommitPrefix() agentcore.MessageList {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return h.replayPrefix
}

// viewUpdateLocked records hist as the committed history when it differs from
// what was last published, bumping ViewRev and returning the frame to emit. hist
// must be a fresh deep copy owned by the caller; the host keeps its own copy so
// the frame and host state never alias. The caller holds stateMu.
func (h *agentHost) viewUpdateLocked(hist agentcore.MessageList) (ViewChanged, bool) {
	if sameHistory(h.viewHistory, hist) {
		return ViewChanged{}, false
	}
	h.viewHistory = cloneMessageList(hist)
	h.viewRev++
	return ViewChanged{History: hist, Complete: true, ViewRev: h.viewRev}, true
}

// commitViewLocked compares the live replayed history with the last published
// one. The caller holds stateMu and must be in a state where the binding's
// message list has no concurrent writer (the pump goroutine, a maintenance
// operation, or a session switch).
func (h *agentHost) commitViewLocked() (ViewChanged, bool) {
	return h.viewUpdateLocked(replayHistoryLocked(h.binding, h.replayPrefix))
}

// commitCurrentView republishes the live history if it changed and emits the
// ViewChanged frame outside stateMu. Staged pending snapshots are discarded: the
// live list is at least as new as any snapshot waiting for a frame that will
// never be translated (a cancelled run, a session switch, a maintenance rewrite).
func (h *agentHost) commitCurrentView() {
	h.stateMu.Lock()
	h.pendingViews = nil
	frame, changed := h.commitViewLocked()
	h.stateMu.Unlock()
	if changed {
		h.emit(frame)
	}
}

// flushPendingView pops the staged snapshot matching ev, updates the committed
// history and emits ViewChanged before the public frame for ev. It is called on
// the pump goroutine, so the ViewChanged frame precedes the TurnEnd or Compaction
// frame translated for the same event.
func (h *agentHost) flushPendingView(ev agentcore.AgentEvent) {
	var kind pendingViewKind
	switch e := ev.(type) {
	case agentcore.TurnEndEvent:
		kind = pendingViewTurnEnd
	case agentcore.CompactionEvent:
		if e.ErrorMessage != "" || e.Retrying || e.SummarizedCount <= 0 {
			return
		}
		kind = pendingViewCompaction
	default:
		return
	}
	h.stateMu.Lock()
	if len(h.pendingViews) == 0 || h.pendingViews[0].kind != kind {
		h.stateMu.Unlock()
		return
	}
	hist := h.pendingViews[0].history
	h.pendingViews = h.pendingViews[1:]
	frame, changed := h.viewUpdateLocked(hist)
	h.stateMu.Unlock()
	if changed {
		h.emit(frame)
	}
}

// HistorySnapshot returns the committed conversation at the current ViewRev as
// an independent deep copy. It is the initial-value seam for a session with no
// run in flight (creation, idle takeover, resume from store) and for local
// callers. While a run is active it returns the last history published through
// ViewChanged, because the live context is owned by the run goroutine.
func (h *agentHost) HistorySnapshot() HistorySnapshot {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	// No run or maintenance op is mutating the context, so the live binding is
	// the authoritative history (this also covers a test that seeded messages
	// directly before any frame was published).
	if h.run == nil && h.maint == nil {
		return HistorySnapshot{
			History:  replayHistoryLocked(h.binding, h.replayPrefix),
			Complete: true,
			ViewRev:  h.viewRev,
		}
	}
	return HistorySnapshot{
		History:  cloneMessageList(h.viewHistory),
		Complete: true,
		ViewRev:  h.viewRev,
	}
}
