// This file implements the SessionHub (spec-host-standard-interface §3.4, §4.4,
// §6.3): the session's single event outlet.
//
// One goroutine per session consumes agenthost.Host.Events(). The hub assigns
// the session-level Seq (1..n within one epoch, never reset by a turn, a
// compaction or a reconnect), keeps an immutable replay ring, derives the
// immutable Partial, maintains the immutable history shadow from the internal
// ViewChanged frames, and fans every sequenced event out to the session's
// subscriptions. Attach (replay + history + partial + subscription) happens in
// one critical section, so live events can never fall between the reply and the
// stream.
//
// Unsequenced control notifications (state.changed, resync.required) never take
// a Seq and never enter the ring.
package hostmanager

import (
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostconvert"
	"github.com/roberChen/pigo/internal/hostwire"
)

// stateInlineLimit is the state.changed inline budget (§4.4 rule 9): a state
// whose serialization exceeds it is omitted and the client refetches.
const stateInlineLimit = 64 << 10

// minHistoryPageBytes is the floor of the session.history maxBytes clamp.
const minHistoryPageBytes = 1 << 10

// historyPageDefaultMessages / Max are the limitMessages default and clamp.
const (
	historyPageDefaultMessages = 200
	historyPageMaxMessages     = 1000
)

// ringEntry is one immutable sequenced event in the replay ring.
type ringEntry struct {
	seq  uint64
	ev   *hostapi.WireEvent
	size int
}

// historySnapshot is an immutable, pinned view of the history at the moment a
// client asked for a full rebuild. Its offsets never shift, whatever the run
// does afterwards (§4.4).
type historySnapshot struct {
	id        string
	messages  agentcore.MessageList
	createdAt time.Time
	expiresAt time.Time
}

// SessionHub is the per-session event outlet and state shadow.
type SessionHub struct {
	sessionID string
	epoch     string
	m         *Manager
	clock     Clock

	// stateFn builds the current WireState for state.changed inlining. It is set
	// by the session before the hub starts and never changes.
	stateFn func() hostapi.WireState
	// cancelledFn reports whether the run that is about to report Done was
	// cancelled by the operator, so the done frame carries ERR_CANCELLED.
	cancelledFn func(runID string) bool
	// session is the owning session, set once before the hub starts. It lets
	// the pump retire the wire attachment of a finished tool call before the
	// tool.end frame is queued (§4.8: tool.closed precedes tool.end).
	session *Session

	mu        sync.Mutex
	seq       uint64
	ring      []ringEntry
	ringBytes int
	// ringTurnSeq is the Seq of the newest run.started the ring still holds:
	// the first event of the current turn. Eviction prefers to keep it and
	// everything after it, and clears the anchor once that event itself goes.
	ringTurnSeq uint64
	partial     *Partial
	history     agentcore.MessageList
	viewRev     uint64
	subs        map[string]*Subscription
	snapshots   map[string]*historySnapshot
	snapshotOrd []string
	snapshotSeq uint64

	pumpDone chan struct{}
	pumpOnce sync.Once
	finished bool

	// state.changed coalescing: the dirty flag and the armed debounce timer.
	dirty      atomic.Bool
	emittedRev uint64
	timerMu    sync.Mutex
	stateTimer Timer

	stopOnce sync.Once
	stopCh   chan struct{}

	// lastEventNanos is the time of the last published event, so the idle TTL
	// counts run activity as activity (§6.1).
	lastEventNanos atomic.Int64

	// stats
	frames atomic.Uint64
}

// lastEventAt returns the time the last sequenced event was published.
func (h *SessionHub) lastEventAt() time.Time {
	ns := h.lastEventNanos.Load()
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

// newHub builds a hub for one session epoch. initialHistory is the idle
// initial value from Host.HistorySnapshot.
func newHub(m *Manager, sessionID, epoch string, initialHistory agentcore.MessageList, viewRev uint64) *SessionHub {
	return &SessionHub{
		sessionID:   sessionID,
		epoch:       epoch,
		m:           m,
		clock:       m.cfg.Clock,
		history:     cloneMessages(initialHistory),
		viewRev:     viewRev,
		subs:        make(map[string]*Subscription),
		snapshots:   make(map[string]*historySnapshot),
		pumpDone:    make(chan struct{}),
		stopCh:      make(chan struct{}),
		stateFn:     func() hostapi.WireState { return hostapi.WireState{} },
		cancelledFn: func(string) bool { return false },
	}
}

// Epoch returns the hub's epoch.
func (h *SessionHub) Epoch() string { return h.epoch }

// Seq returns the last assigned sequence number.
func (h *SessionHub) Seq() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.seq
}

// start launches the event pump and the state.changed watcher. Both goroutines
// end with the host's event channel and the hub's stopCh (finish, called from
// the session finalizer after session.closed), so none outlives the session.
func (h *SessionHub) start(events <-chan agenthost.Event) {
	go func() {
		// A panic in the pump or the state loop must not take the host process
		// down with it: the front-end is on the other end of a socket (TC-LIFE-006).
		defer recoverGoroutine("event-pump", h.sessionID)
		h.runPump(events)
	}()
	go func() {
		defer recoverGoroutine("state-loop", h.sessionID)
		h.runStateLoop()
	}()
}

// runPump consumes the host's event channel until it closes, then records that
// no further frame can arrive.
func (h *SessionHub) runPump(events <-chan agenthost.Event) {
	defer h.pumpOnce.Do(func() { close(h.pumpDone) })
	for ev := range events {
		// One unencodable or malformed event must not end the stream (or the
		// process): it is isolated, logged, and the pump moves on.
		isolate("event-pump", h.sessionID, func() { h.consume(ev) })
		h.frames.Add(1)
	}
}

// waitPump blocks until the host's event channel has closed and every buffered
// frame has been published. The close path waits for it before session.closed
// so no event can follow the terminal frame.
func (h *SessionHub) waitPump() {
	<-h.pumpDone
}

// consume handles one agenthost frame.
func (h *SessionHub) consume(ev agenthost.Event) {
	if vc, ok := ev.(agenthost.ViewChanged); ok {
		// Internal frame: the hub keeps the history shadow and emits nothing
		// (hostapi.LocalEventTypes).
		h.setHistory(vc.History, vc.ViewRev)
		return
	}

	in := hostconvert.EventInput{
		SessionID:       h.sessionID,
		Epoch:           h.epoch,
		MaxDetailsBytes: h.m.cfg.Limits.MaxDetailsBytes,
	}
	if d, isDone := ev.(agenthost.Done); isDone {
		// A cancelled run finishes with a nil host error, so the frame needs the
		// cancellation flag from the session to carry ERR_CANCELLED (1015).
		in.Cancelled = h.cancelledFn(d.RunID)
	}
	if te, isToolEnd := ev.(agenthost.ToolEnd); isToolEnd && h.session != nil {
		// The tool call is over: retire its attachment (and emit tool.closed)
		// before the tool.end frame is queued, so every subscription receives
		// tool.closed strictly before tool.end (§4.8, TC-TOOL-008).
		h.session.closeAttachmentByCall(te.ID, hostapi.ToolCloseEnded)
	}
	wire, ok := hostconvert.ToWireEvent(in, ev)
	if !ok {
		return
	}
	h.publish(ev, &wire)
}

// publish assigns the Seq, appends to the ring, derives the partial and fans
// the event out to every subscription, all in one critical section.
func (h *SessionHub) publish(origin agenthost.Event, wire *hostapi.WireEvent) {
	h.lastEventNanos.Store(h.clock.Now().UnixNano())
	h.mu.Lock()
	h.seq++
	wire.Seq = h.seq
	wire.Epoch = h.epoch
	wire.SessionID = h.sessionID
	h.appendRingLocked(wire)
	h.partial = h.derivePartialLocked(origin)
	overflowed := h.broadcastLocked(OutFrame{Event: wire}, h.seq)
	h.mu.Unlock()
	for _, id := range overflowed {
		h.failSubRequests(id, "overflow")
	}
	if len(overflowed) > 0 && h.session != nil {
		h.session.closeAttachmentsForSubs(overflowed, hostapi.ToolCloseOverflow)
	}
	// A published snapshot accompanies every finished run, so the state.changed
	// for it arrives promptly rather than only on the next host signal.
	if _, isDone := origin.(agenthost.Done); isDone {
		h.markDirty()
	}
}

// appendRingLocked adds one entry and evicts the oldest ones while the ring is
// over its count or byte budget (§3.4/§4.4: the count and byte bounds are both
// hard, and the current turn's events are kept in preference).
//
// The current turn starts at the newest run.started in the ring (ringTurnSeq),
// so everything before it belongs to an earlier turn or to the session and is
// evicted first. That preference is not a protection: a single turn alone can
// outgrow the budget, and then its own oldest events go too until the ring fits.
// The newest event always survives, so a replay of the last Seq is never empty.
func (h *SessionHub) appendRingLocked(ev *hostapi.WireEvent) {
	size := len(ev.Data) + eventEnvelopeOverhead
	if ev.Type == hostapi.EventTypeRunStarted {
		// A run opens a new turn: from here on this event — the newest
		// run.started — is the anchor eviction prefers to keep. Anchoring on the
		// newest (not the oldest) run.started is what lets eviction continue once
		// a run is underway; anchoring on the ring head froze it for good.
		h.ringTurnSeq = ev.Seq
	}
	h.ring = append(h.ring, ringEntry{seq: ev.Seq, ev: ev, size: size})
	h.ringBytes += size
	limits := h.m.cfg.Limits
	overBudget := func() bool {
		return len(h.ring) > limits.MaxReplayEvents || h.ringBytes > limits.MaxReplayBytes
	}

	for len(h.ring) > 1 && overBudget() {
		if h.ring[0].seq == h.ringTurnSeq {
			// The head is the current turn's run.started, so the turn alone fills
			// the ring and is still over budget: the bound is hard, and its
			// oldest events go too. The preference is dropped with the anchor
			// that defined it. The newest event is never evicted, so a replay of
			// the last Seq still has something to return.
			h.ringTurnSeq = 0
		}
		h.ringBytes -= h.ring[0].size
		h.ring = h.ring[1:]
	}

	// Release the backing array once it is mostly free so a long session does
	// not pin a grown slice.
	if len(h.ring) == 0 && h.ring != nil {
		h.ring = nil
		h.ringBytes = 0
	} else if cap(h.ring) > 64 && len(h.ring) < cap(h.ring)/4 {
		compact := make([]ringEntry, len(h.ring))
		copy(compact, h.ring)
		h.ring = compact
	}
}

// derivePartialLocked folds one sequenced event into the partial (§3.4).
func (h *SessionHub) derivePartialLocked(ev agenthost.Event) *Partial {
	switch e := ev.(type) {
	case agenthost.RunStarted:
		return partialRunStarted(e)
	case agenthost.TextDelta:
		return partialTextDelta(h.partial, e.Delta)
	case agenthost.ThinkingDelta:
		return partialThinkingDelta(h.partial, e.Text)
	case agenthost.ToolStart:
		return partialToolStart(h.partial, e)
	case agenthost.ToolEnd:
		return partialToolEnd(h.partial, e)
	case agenthost.TurnEnd:
		// The turn is in the history shadow by now (ViewChanged preceded it):
		// keeping it in the partial would duplicate it on reconstruction.
		return partialTurnCommitted(h.partial)
	case agenthost.Compaction:
		if e.Ev.ErrorMessage == "" && !e.Ev.Retrying && e.Ev.SummarizedCount > 0 {
			// The folded turn is gone from the context; the following
			// ViewChanged is authoritative.
			return partialCompacted(h.partial)
		}
		return h.partial
	case agenthost.Done:
		return partialDone(h.partial)
	default:
		return h.partial
	}
}

// setHistory replaces the history shadow with the immutable list a ViewChanged
// frame carried. No Seq is allocated and nothing is published.
func (h *SessionHub) setHistory(list agentcore.MessageList, viewRev uint64) {
	cp := cloneMessages(list)
	h.mu.Lock()
	h.history = cp
	if viewRev > h.viewRev {
		h.viewRev = viewRev
	}
	h.mu.Unlock()
}

// broadcastLocked enqueues a frame on every subscription, removing any that
// overflows and leaving it a resync.required frame (§4.4 rule 3). It returns the
// ids of the subscriptions it removed, so the caller can fail the pending reverse
// requests bound to them after releasing h.mu (§4.7, TC-PERM-034). The caller
// holds h.mu.
func (h *SessionHub) broadcastLocked(f OutFrame, lastSeq uint64) []string {
	limits := h.m.cfg.Limits
	var overflowed []string
	for id, sub := range h.subs {
		if !sub.enqueue(f, limits.MaxSubscriberEvents, limits.MaxSubscriberBytes,
			h.m.cfg.ControlQueueItems, h.m.cfg.ControlQueueBytes) {
			delete(h.subs, id)
			// Tombstone the removed id so a later stream open for it answers
			// 410 Gone instead of 403 (§5.2). The ticket store's mutex is a
			// leaf: taking it under hub.mu cannot form a lock-order cycle.
			h.m.recordSubscriptionRemoved(id)
			sub.fail(hostapi.ResyncOverflow, lastSeq, h.sessionID)
			h.m.stats.overflow.Add(1)
			overflowed = append(overflowed, id)
		}
	}
	return overflowed
}

// publishControl enqueues an unsequenced control notification on every
// subscription. It never touches the ring or the Seq counter.
func (h *SessionHub) publishControl(frame *hostapi.WireEvent) {
	h.mu.Lock()
	overflowed := h.broadcastLocked(OutFrame{Event: frame}, h.seq)
	h.mu.Unlock()
	for _, id := range overflowed {
		h.failSubRequests(id, "overflow")
	}
	if len(overflowed) > 0 && h.session != nil {
		h.session.closeAttachmentsForSubs(overflowed, hostapi.ToolCloseOverflow)
	}
}

// enqueueToolFrame queues one control frame on the one subscription an
// attachment is bound to (§4.8: tool interaction travels on the owner's control
// stream, never in the sequenced ring). A bound subscription that is gone is a
// silent no-op; one whose control queue cannot take the frame is removed from
// the hub and reported as overflow, so the caller can finish the retirement
// with toolSubOverflow once it holds no other lock. conflate marks a tool.view,
// which drops any older queued view for the same attachment.
func (h *SessionHub) enqueueToolFrame(subID string, frame *hostapi.WireEvent, attachmentID string, conflate bool) bool {
	if subID == "" {
		return false
	}
	h.mu.Lock()
	sub := h.subs[subID]
	if sub == nil {
		h.mu.Unlock()
		return false
	}
	limits := h.m.cfg.Limits
	var ok bool
	if conflate {
		ok = sub.enqueueToolView(OutFrame{Event: frame}, attachmentID,
			limits.MaxSubscriberBytes, h.m.cfg.ControlQueueItems, h.m.cfg.ControlQueueBytes)
	} else {
		ok = sub.enqueue(OutFrame{Event: frame}, limits.MaxSubscriberEvents, limits.MaxSubscriberBytes,
			h.m.cfg.ControlQueueItems, h.m.cfg.ControlQueueBytes)
	}
	if !ok {
		delete(h.subs, subID)
		h.m.recordSubscriptionRemoved(subID)
		sub.fail(hostapi.ResyncOverflow, h.seq, h.sessionID)
		h.m.stats.overflow.Add(1)
	}
	h.mu.Unlock()
	return !ok
}

// toolSubOverflow finishes retiring an overflowed subscription: it fails its
// pending reverse requests and closes every attachment bound to the dead stream
// so the tool sees Detached() (§4.8, TC-TOOL-016). It is called after the
// enqueue lock has been released so the attachment broker can take its own.
func (h *SessionHub) toolSubOverflow(subID string) {
	h.failSubRequests(subID, "overflow")
	if h.session != nil {
		h.session.closeAttachmentsForSubs([]string{subID}, hostapi.ToolCloseOverflow)
	}
}

// failSubRequests fails the pending reverse requests bound to one control
// subscription. It is called after the hub and subscription locks are released,
// so a removal, expiry, replacement or overflow always fails its requests at once
// instead of leaving them queued on a stream nobody will read (§4.7,
// TC-PERM-034).
func (h *SessionHub) failSubRequests(subID, reason string) {
	if subID == "" {
		return
	}
	h.m.router.FailSubscription(subID, reason)
}

// ownerControlSub returns the live control subscription of the session's owner
// lease whose role is owner (§4.7): a reverse request is delivered to that
// subscription and never to an observer's (TC-PERM-012). A lease holds at most
// one subscription per session (a new attach replaces it), so the first match is
// the only match.
func (h *SessionHub) ownerControlSub(leaseID string) (*Subscription, bool) {
	if leaseID == "" {
		return nil, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, sub := range h.subs {
		if sub.ownerLease == leaseID && sub.role == hostapi.RoleOwner && !sub.Closed() {
			return sub, true
		}
	}
	return nil, false
}

// ---------- attach ----------

// attachRequest is one client's attach request.
type attachRequest struct {
	afterSeq       uint64
	includeHistory bool
	subscribe      bool
	maxBytes       int
	// leaseID is the lease that owns the new subscription; role is the caller's
	// relation to the session (owner/observer).
	leaseID string
	role    string
	// replace marks an attach that replaces this lease's existing subscription
	// for the session (§6.1): the old one is removed with resync reason
	// "replaced".
	replace bool
}

// attachResult is the atomically computed attach outcome. Everything but Sub is
// already a wire value.
type attachResult struct {
	Epoch           string
	LastSeq         uint64
	Replay          []hostapi.WireEvent
	ReplayFrom      uint64
	ReplayTo        uint64
	EventsTruncated bool
	Partial         *Partial
	History         *hostapi.WireHistoryPage
	Sub             *Subscription
}

// attach computes the replay window, the history page and the partial, and
// registers the subscription, all in one critical section. A subscription this
// attach replaces fails its pending reverse requests outside the hub lock
// (§4.7, TC-PERM-034).
func (h *SessionHub) attach(req attachRequest) (attachResult, error) {
	h.mu.Lock()
	res, replaced, err := h.attachLocked(req)
	h.mu.Unlock()
	for _, id := range replaced {
		// A replaced subscription invalidates its tickets (§5.2). Both the
		// router failure and the ticket revocation run after hub.mu is
		// released, mirroring the failSubRequests pattern.
		h.m.revokeSubscriptionTickets(id)
		h.failSubRequests(id, "replaced")
	}
	if len(replaced) > 0 && h.session != nil {
		h.session.closeAttachmentsForSubs(replaced, hostapi.ToolCloseDetached)
	}
	return res, err
}

// attachLocked is attach for a caller that already holds h.mu. It reports the
// ids of the subscriptions the attach replaced.
func (h *SessionHub) attachLocked(req attachRequest) (attachResult, []string, error) {
	res := attachResult{Epoch: h.epoch, LastSeq: h.seq, Partial: h.partial}
	if req.afterSeq > h.seq {
		// Defense in depth: opSessionResume already validated afterSeq against
		// the sequence before claiming ownership or loading a session (§4.4).
		return attachResult{}, nil, hostapi.NewError(hostapi.CodeInvalidParams,
			"afterSeq is ahead of the session sequence; the client must not send it")
	}

	// Ring coverage of afterSeq: the ring holds a contiguous suffix of the
	// sequence, so coverage is decided by its oldest seq alone.
	covered := h.ringCoversLocked(req.afterSeq)
	res.EventsTruncated = req.afterSeq < h.seq && !covered

	switch {
	case req.includeHistory:
		// Full rebuild: the history page (fixed snapshot) is authoritative and
		// replay is empty (§4.4). The page uses the same maxBytes semantics as
		// session.history, so an omitted maxBytes means the configured budget and
		// not a zero-byte page (§4.3/§4.9 item 9).
		pageBytes, perr := historyPageBudget(h.m.cfg.Limits, req.maxBytes)
		if perr != nil {
			return attachResult{}, nil, perr
		}
		res.Replay = []hostapi.WireEvent{}
		res.ReplayFrom = h.seq
		res.ReplayTo = h.seq
		snap := h.captureSnapshotLocked()
		page := h.historyPageLocked(snap, 0, historyPageDefaultMessages, pageBytes)
		res.History = &page
	default:
		if req.afterSeq == h.seq {
			res.Replay = []hostapi.WireEvent{}
			res.ReplayFrom = h.seq
			res.ReplayTo = h.seq
			break
		}
		if !covered {
			res.Replay = []hostapi.WireEvent{}
			res.ReplayFrom = h.seq
			res.ReplayTo = h.seq
			break
		}
		replay := make([]hostapi.WireEvent, 0, h.seq-req.afterSeq)
		for _, e := range h.ring {
			if e.seq > req.afterSeq {
				replay = append(replay, *e.ev)
			}
		}
		res.Replay = replay
		res.ReplayFrom = req.afterSeq + 1
		res.ReplayTo = h.seq
	}

	var replaced []string
	if req.subscribe {
		res.Sub, replaced = h.newSubLocked(req, res.ReplayTo)
	}
	return res, replaced, nil
}

// ringCoversLocked reports whether the ring still holds every event after
// afterSeq. The caller holds h.mu.
func (h *SessionHub) ringCoversLocked(afterSeq uint64) bool {
	if afterSeq == h.seq {
		return true
	}
	if len(h.ring) == 0 {
		return false
	}
	return h.ring[0].seq <= afterSeq+1
}

// newSubLocked registers a new subscription whose live stream starts after
// replayTo. It returns the new subscription and the ids of the subscriptions it
// replaced, whose pending reverse requests the caller fails after releasing h.mu
// (§4.7, TC-PERM-034: a replaced subscription fails its requests immediately).
// The caller holds h.mu.
func (h *SessionHub) newSubLocked(req attachRequest, replayTo uint64) (*Subscription, []string) {
	var replaced []string
	if req.replace && req.leaseID != "" {
		for id, old := range h.subs {
			if old.ownerLease == req.leaseID {
				delete(h.subs, id)
				h.m.recordSubscriptionRemoved(id)
				// The client asked for this replacement: tell the old stream to
				// resync and end.
				old.fail(hostapi.ResyncReplaced, h.seq, h.sessionID)
				h.m.stats.replaced.Add(1)
				replaced = append(replaced, id)
			}
		}
	}
	sub := &Subscription{
		id:         "sub-" + newID(12),
		sessionID:  h.sessionID,
		epoch:      h.epoch,
		hub:        h,
		notify:     make(chan struct{}, 1),
		done:       make(chan struct{}),
		lastSeq:    h.seq,
		fromSeq:    replayTo + 1,
		replayTo:   replayTo,
		ownerLease: req.leaseID,
		role:       req.role,
		ttl:        h.m.cfg.subTTL(),
		grace:      h.m.cfg.ReconnectGrace,
	}
	sub.onExpire = func(reason string) { h.expireSub(sub, reason) }
	h.subs[sub.id] = sub
	sub.timer = h.clock.AfterFunc(sub.ttl, func() {
		defer recoverGoroutine("sub-expiry", h.sessionID)
		h.expireSub(sub, hostapi.ResyncDetached)
	})
	return sub, replaced
}

// expireSub removes one subscription whose first-open window or reconnect grace
// elapsed, leaving a resync.required frame behind.
func (h *SessionHub) expireSub(sub *Subscription, reason string) {
	h.mu.Lock()
	cur, ok := h.subs[sub.id]
	if !ok || cur != sub {
		// Already removed (or replaced): nothing to do.
		h.mu.Unlock()
		return
	}
	delete(h.subs, sub.id)
	lastSeq := h.seq
	h.mu.Unlock()
	h.m.recordSubscriptionRemoved(sub.id)
	sub.fail(reason, lastSeq, h.sessionID)
	h.m.stats.expired.Add(1)
	// The first-open window or the reconnect grace ran out: no answer can arrive
	// for this subscription any more (§4.7, TC-ASK-007).
	h.failSubRequests(sub.id, "expired")
	if h.session != nil {
		h.session.closeAttachmentsForSubs([]string{sub.id}, hostapi.ToolCloseDetached)
	}
}

// Sub returns a live subscription by id.
func (h *SessionHub) Sub(id string) (*Subscription, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	sub, ok := h.subs[id]
	return sub, ok
}

// removeLeaseSubs detaches every subscription owned by leaseID, used when the
// lease is released (§3.4).
func (h *SessionHub) removeLeaseSubs(leaseID, reason string) int {
	h.mu.Lock()
	var gone []*Subscription
	for id, sub := range h.subs {
		if sub.ownerLease == leaseID {
			delete(h.subs, id)
			gone = append(gone, sub)
		}
	}
	lastSeq := h.seq
	h.mu.Unlock()
	for _, sub := range gone {
		h.m.recordSubscriptionRemoved(sub.id)
		if isResyncReason(reason) {
			sub.fail(reason, lastSeq, h.sessionID)
		} else {
			sub.end(reason)
		}
		h.failSubRequests(sub.id, reason)
	}
	return len(gone)
}

// isResyncReason reports whether reason is one of the resync.required reasons of
// §4.4, which tell the client to re-resume rather than that the session ended.
func isResyncReason(reason string) bool {
	switch reason {
	case hostapi.ResyncOverflow, hostapi.ResyncReplaced, hostapi.ResyncDetached,
		hostapi.ResyncLeaseReleased, hostapi.ResyncEpochMismatch, hostapi.ResyncSequenceGap:
		return true
	}
	return false
}

// SubCount returns the number of live subscriptions.
func (h *SessionHub) SubCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

// ---------- history ----------

// captureSnapshotLocked pins the current immutable history and returns the new
// snapshot id, evicting the least recently used one when the cache is full. The
// caller holds h.mu.
//
// snapshotOrd is the LRU order, oldest first: a new snapshot is appended at the
// end, a hit in snapshotByID moves its id to the end, and eviction takes from
// the front (§3.4/§4.4). The snapshot this call is returning is never evicted.
func (h *SessionHub) captureSnapshotLocked() *historySnapshot {
	now := h.clock.Now()
	h.snapshotSeq++
	id := "hsnap-" + newID(9)
	snap := &historySnapshot{
		id:        id,
		messages:  h.history,
		createdAt: now,
		expiresAt: now.Add(h.m.cfg.HistorySnapshotTTL),
	}
	h.snapshots[id] = snap
	h.snapshotOrd = append(h.snapshotOrd, id)
	max := h.m.cfg.Limits.MaxHistorySnapshots
	for len(h.snapshots) > max && len(h.snapshotOrd) > 0 {
		oldest := h.snapshotOrd[0]
		h.snapshotOrd = h.snapshotOrd[1:]
		if oldest == id {
			// Never evict the snapshot this call is returning.
			h.snapshotOrd = append(h.snapshotOrd, oldest)
			break
		}
		delete(h.snapshots, oldest)
	}
	return snap
}

// snapshotByID returns a pinned snapshot, honouring its TTL and refreshing its
// recency in the LRU order. It returns nil for an unknown or expired id; the
// caller answers ERR_NOT_FOUND and never falls back to the live history (§4.4).
func (h *SessionHub) snapshotByID(id string) *historySnapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	snap, ok := h.snapshots[id]
	if !ok {
		return nil
	}
	if !snap.expiresAt.IsZero() && h.clock.Now().After(snap.expiresAt) {
		h.dropSnapshotLocked(id)
		return nil
	}
	h.touchSnapshotLocked(id)
	return snap
}

// touchSnapshotLocked moves id to the most-recently-used end of the eviction
// order. The caller holds h.mu.
func (h *SessionHub) touchSnapshotLocked(id string) {
	for i, cur := range h.snapshotOrd {
		if cur == id {
			copy(h.snapshotOrd[i:], h.snapshotOrd[i+1:])
			h.snapshotOrd = h.snapshotOrd[:len(h.snapshotOrd)-1]
			break
		}
	}
	h.snapshotOrd = append(h.snapshotOrd, id)
}

// dropSnapshotLocked removes one snapshot and its eviction-order entry. The
// caller holds h.mu.
func (h *SessionHub) dropSnapshotLocked(id string) {
	delete(h.snapshots, id)
	for i, cur := range h.snapshotOrd {
		if cur == id {
			copy(h.snapshotOrd[i:], h.snapshotOrd[i+1:])
			h.snapshotOrd = h.snapshotOrd[:len(h.snapshotOrd)-1]
			break
		}
	}
}

// historyPageBudget resolves the effective byte budget of one history page
// (§4.9 item 9), for session.history and for the first page of a
// session.resume{includeHistory:true}, which share the same maxBytes semantics:
// an absent or zero maxBytes means the configured page budget, a positive value
// is clamped to [1 KiB, MaxHistoryPageBytes], and a negative value is
// ERR_INVALID_PARAMS. Passing the raw 0 through instead would leave every resume
// with a one-message page.
func historyPageBudget(limits hostapi.Limits, maxBytes int) (int, error) {
	if maxBytes < 0 {
		return 0, hostapi.NewError(hostapi.CodeInvalidParams, "maxBytes must not be negative")
	}
	pageBytes := maxBytes
	if pageBytes == 0 {
		pageBytes = limits.MaxHistoryPageBytes
	}
	if pageBytes < minHistoryPageBytes {
		pageBytes = minHistoryPageBytes
	}
	if pageBytes > limits.MaxHistoryPageBytes {
		pageBytes = limits.MaxHistoryPageBytes
	}
	return pageBytes, nil
}

// HistoryPage returns one page of a snapshot. An empty snapshotID pins a fresh
// snapshot of the current history and returns its id (§4.3).
func (h *SessionHub) HistoryPage(snapshotID string, offset, limitMessages, maxBytes int) (hostapi.WireHistoryPage, error) {
	if offset < 0 {
		return hostapi.WireHistoryPage{}, hostapi.NewError(hostapi.CodeInvalidParams, "offset must not be negative")
	}
	if limitMessages < 0 {
		return hostapi.WireHistoryPage{}, hostapi.NewError(hostapi.CodeInvalidParams, "limitMessages must not be negative")
	}
	pageBytes, err := historyPageBudget(h.m.cfg.Limits, maxBytes)
	if err != nil {
		return hostapi.WireHistoryPage{}, err
	}
	if limitMessages == 0 {
		limitMessages = historyPageDefaultMessages
	}
	if limitMessages > historyPageMaxMessages {
		limitMessages = historyPageMaxMessages
	}

	var snap *historySnapshot
	if snapshotID == "" {
		h.mu.Lock()
		snap = h.captureSnapshotLocked()
		h.mu.Unlock()
	} else {
		snap = h.snapshotByID(snapshotID)
		if snap == nil {
			return hostapi.WireHistoryPage{}, hostapi.NewError(hostapi.ErrCodeNotFound,
				"unknown or expired history snapshot; resume the session or request a new page")
		}
	}

	h.mu.Lock()
	page := h.historyPageFrom(snap, offset, limitMessages, pageBytes)
	h.mu.Unlock()
	return page, nil
}

// historyPageLocked is historyPageFrom for the caller that already holds h.mu.
func (h *SessionHub) historyPageLocked(snap *historySnapshot, offset, limitMessages, maxBytes int) hostapi.WireHistoryPage {
	return h.historyPageFrom(snap, offset, limitMessages, maxBytes)
}

// historyPageFrom slices one page out of snap. The soft byte limit is respected
// unless a single message exceeds it: that message then occupies a page alone
// and pageOversize is set. A message above the frame limit degrades to a
// contentOmitted placeholder instead of breaking the stream (§4.9 item 9).
func (h *SessionHub) historyPageFrom(snap *historySnapshot, offset, limitMessages, maxBytes int) hostapi.WireHistoryPage {
	msgs := snap.messages
	page := hostapi.WireHistoryPage{
		Messages:   []hostapi.WireMessage{},
		NextOffset: offset,
		Complete:   true,
		SnapshotID: snap.id,
	}
	if offset >= len(msgs) {
		page.NextOffset = len(msgs)
		return page
	}
	if limitMessages <= 0 {
		limitMessages = historyPageDefaultMessages
	}
	detailsLimit := h.m.cfg.Limits.MaxDetailsBytes
	frameLimit := h.m.cfg.Limits.MaxFrameBytes

	bytes := 0
	i := offset
	for ; i < len(msgs) && len(page.Messages) < limitMessages; i++ {
		converted := hostwire.ToWireMessagesLimit(agentcore.MessageList{msgs[i]}, detailsLimit)
		if len(converted) == 0 {
			continue
		}
		wm := converted[0]
		size := messageSize(wm)
		if size > frameLimit {
			wm = degradeMessage(wm, frameLimit)
			page.ContentOmitted = true
			size = messageSize(wm)
		}
		if len(page.Messages) > 0 && bytes+size > maxBytes {
			break
		}
		if len(page.Messages) == 0 && size > maxBytes {
			page.PageOversize = true
		}
		page.Messages = append(page.Messages, wm)
		bytes += size
	}
	page.NextOffset = i
	page.Complete = i >= len(msgs)
	return page
}

// messageSize is the serialized size of one wire message.
func messageSize(m hostapi.WireMessage) int {
	raw, err := json.Marshal(m)
	if err != nil {
		return 0
	}
	return len(raw)
}

// degradeMessage replaces an over-limit message's content with a short text
// placeholder, marking contentOmitted (§4.9 item 9).
func degradeMessage(m hostapi.WireMessage, limit int) hostapi.WireMessage {
	out := m
	out.Content = hostapi.WireContentList{{
		Type: agentcore.ContentTypeText,
		Text: "[content omitted: message exceeds the frame limit]",
	}}
	out.ContentOmitted = true
	// Drop the heavy optional payloads that could still exceed the limit.
	out.Details = nil
	out.CompactionDetails = nil
	out.DetailsOmitted = false
	if messageSize(out) > limit {
		out.Summary = ""
		out.ErrorMessage = ""
	}
	return out
}

// ---------- state.changed ----------

// markDirty records that the snapshot changed and arms the debounce window
// (§4.4 rule 9: coalescing happens where the signal is produced).
func (h *SessionHub) markDirty() {
	h.dirty.Store(true)
	h.timerMu.Lock()
	if h.stateTimer == nil {
		h.stateTimer = h.clock.AfterFunc(h.m.cfg.StateDebounce, h.flushStateChanged)
	}
	h.timerMu.Unlock()
}

// runStateLoop waits for the hub to finish so the debounce timer is stopped
// deterministically.
func (h *SessionHub) runStateLoop() {
	<-h.stopCh
	h.timerMu.Lock()
	if h.stateTimer != nil {
		h.stateTimer.Stop()
		h.stateTimer = nil
	}
	h.timerMu.Unlock()
}

// flushStateChanged publishes one state.changed for the coalesced window. The
// state is inlined only when it fits the 64 KiB budget; otherwise only rev goes
// out and the client refetches with session.state.
func (h *SessionHub) flushStateChanged() {
	// The debounce callback runs on the clock's own goroutine (a real timer in
	// production), where an unrecovered panic would kill the host process. It is
	// recovered and logged, and the next markDirty arms a fresh window (TC-LIFE-006).
	defer recoverGoroutine("state-loop", h.sessionID)

	h.timerMu.Lock()
	h.stateTimer = nil
	h.timerMu.Unlock()

	if !h.dirty.Swap(false) {
		return
	}
	state := h.stateFn()
	if state.Rev == 0 || state.Rev == h.lastEmittedRev() {
		return
	}
	h.setEmittedRev(state.Rev)
	data := hostapi.WireStateChangedData{Rev: state.Rev}
	if raw, err := json.Marshal(state); err == nil && len(raw) <= stateInlineLimit {
		data.State = &state
	}
	frame := controlEvent(hostapi.EventTypeStateChanged, h.sessionID, "", data)
	h.publishControl(frame)
	if h.m.cfg.OnStateChanged != nil {
		h.m.cfg.OnStateChanged(h.sessionID, state.Rev, data.State != nil)
	}
}

// lastEmittedRev / setEmittedRev guard the rev dedup (§4.4 rule 9).
func (h *SessionHub) lastEmittedRev() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.emittedRev
}

func (h *SessionHub) setEmittedRev(rev uint64) {
	h.mu.Lock()
	h.emittedRev = rev
	h.mu.Unlock()
}

// ---------- terminal frames ----------

// publishSessionClosed emits the sequenced terminal frame and then ends every
// subscription once its queue drains (§4.4 rule 7: the stream ends after
// session.closed).
func (h *SessionHub) publishSessionClosed(reason string) {
	h.mu.Lock()
	if h.finished {
		h.mu.Unlock()
		return
	}
	h.seq++
	ev := &hostapi.WireEvent{
		Type:      hostapi.EventTypeSessionClosed,
		SessionID: h.sessionID,
		Epoch:     h.epoch,
		Seq:       h.seq,
		Data: mustJSON(hostapi.WireSessionClosedData{
			Reason:    reason,
			SessionID: h.sessionID,
		}),
	}
	h.appendRingLocked(ev)
	h.partial = nil
	subs := make([]*Subscription, 0, len(h.subs))
	for id, sub := range h.subs {
		subs = append(subs, sub)
		delete(h.subs, id)
	}
	h.finished = true
	h.mu.Unlock()

	// Deliver the terminal frame first, then end each stream: the queue is
	// drained before ErrSubscriptionEnded, so no client misses the frame.
	for _, sub := range subs {
		h.m.recordSubscriptionRemoved(sub.id)
		sub.enqueue(OutFrame{Event: ev}, h.m.cfg.Limits.MaxSubscriberEvents+1,
			h.m.cfg.Limits.MaxSubscriberBytes+len(ev.Data)+eventEnvelopeOverhead,
			h.m.cfg.ControlQueueItems, h.m.cfg.ControlQueueBytes)
		sub.end(reason)
		h.failSubRequests(sub.id, reason)
	}
	// session.close invalidates every SSE ticket bound to this session (§5.2):
	// a ticket is a 401 after the session closed, never a 410.
	h.m.revokeSessionTickets(h.sessionID)
}

// finish stops the hub's timers and drops its snapshot cache. It is idempotent
// and runs after session.closed has been published.
func (h *SessionHub) finish() {
	h.stopOnce.Do(func() { close(h.stopCh) })
	h.mu.Lock()
	h.snapshots = make(map[string]*historySnapshot)
	h.snapshotOrd = nil
	h.ring = nil
	h.ringBytes = 0
	h.ringTurnSeq = 0
	h.history = nil
	h.mu.Unlock()
	h.timerMu.Lock()
	if h.stateTimer != nil {
		h.stateTimer.Stop()
		h.stateTimer = nil
	}
	h.timerMu.Unlock()
}

// cloneMessages deep-copies a message list into an immutable shadow. The
// ViewChanged frame already carries a deep copy, so this only needs to copy the
// slice header and each message value.
func cloneMessages(list agentcore.MessageList) agentcore.MessageList {
	if len(list) == 0 {
		return nil
	}
	out := make(agentcore.MessageList, len(list))
	copy(out, list)
	return out
}
