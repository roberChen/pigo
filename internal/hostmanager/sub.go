// This file implements a session subscription (spec-host-standard-interface
// §3.4, §4.4, §4.7, §5.2): the atomic attach/replay→live handoff object the
// transport drains.
//
// A subscription owns one bounded delivery queue. The hub hands it every
// sequenced event with seq > replayTo plus the unsequenced control
// notifications, in publish order. When the queue would exceed its budget the
// subscription is removed from the hub and a resync.required frame is left in
// its place: the client re-resumes, the run is never blocked, and no text.delta
// is dropped silently (§4.4 rule 3).
package hostmanager

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
)

// ErrSubscriptionEnded is returned by Next once the subscription is closed and
// its queue has been drained. The transport ends the client's stream; the
// reason is available through CloseReason.
var ErrSubscriptionEnded = errors.New("hostmanager: subscription ended")

// eventEnvelopeOverhead approximates the per-frame cost outside the event data
// payload (type, sessionId, epoch, seq, runId and JSON punctuation) so the byte
// budget tracks the serialized frame rather than only its data.
const eventEnvelopeOverhead = 128

// OutFrame is one message the transport writes to a client: a wire event
// notification (method:"event") or, from P4 on, a server→client reverse
// request (ask.request / permission.request).
type OutFrame struct {
	Event   *hostapi.WireEvent
	Request *hostapi.Request
}

// isControl reports whether the frame is unsequenced control traffic: a control
// notification or a server→client reverse request. Neither takes a Seq, and
// both are bounded by the control queue (§4.4 rule 4, §4.7).
func (f OutFrame) isControl() bool {
	if f.Request != nil {
		return true
	}
	return f.Event != nil && f.Event.IsControl()
}

// size estimates the frame's serialized size for the byte budget.
func (f OutFrame) size() int {
	switch {
	case f.Event != nil:
		return len(f.Event.Data) + eventEnvelopeOverhead
	case f.Request != nil:
		return len(f.Request.Params) + eventEnvelopeOverhead
	default:
		return 0
	}
}

// Subscription is one client's ordered view of a session's events. It is
// created by the hub in the same critical section that fixes the replay window,
// so no event can slip between the replay the client receives in the RPC result
// and the live stream that follows it (§4.4).
type Subscription struct {
	id        string
	sessionID string
	epoch     string
	hub       *SessionHub

	mu           sync.Mutex
	queue        []OutFrame
	bytes        int
	controlBytes int // control frames' bytes, counted against the control byte cap
	pending      int // sequenced frames in queue (control frames are budgeted separately)
	control      int // control frames (notifications and reverse requests) in queue
	requests     int // pending reverse requests in queue: the §4.7 item-cap count
	closed       bool
	reason       string
	notify       chan struct{}
	done         chan struct{}
	lastSeq      uint64
	fromSeq      uint64
	replayTo     uint64

	// ownerLease is the lease that created the subscription and role is its
	// relation to the session (owner/observer). A lease holds at most one
	// subscription per session; a new attach replaces it (§6.1).
	ownerLease string
	role       string

	// Stream lifecycle (§5.2): the first-open window runs until the transport
	// drains the subscription for the first time; a disconnected stream gets the
	// reconnect grace instead.
	opened   bool
	timer    Timer
	ttl      time.Duration
	grace    time.Duration
	onExpire func(reason string)
}

// ID returns the subscription's opaque id.
func (s *Subscription) ID() string { return s.id }

// SessionID returns the session the subscription delivers.
func (s *Subscription) SessionID() string { return s.sessionID }

// Epoch returns the session epoch the subscription was created in.
func (s *Subscription) Epoch() string { return s.epoch }

// OwnerLease returns the lease that created the subscription. Together with
// SessionID, ID and Role it is the (lease, session, subscription, role) binding
// host.issueEventTicket verifies in P6 (§4.3); the lease is immutable once the
// subscription exists.
func (s *Subscription) OwnerLease() string { return s.ownerLease }

// Role returns the caller's relation to the session when the subscription was
// created (hostapi.RoleOwner or hostapi.RoleObserver). It is the role recorded
// in the subscription's access binding and never changes for the subscription's
// lifetime (a later resume creates a new subscription).
func (s *Subscription) Role() string { return s.role }

// ReplayTo returns the last seq the client already has from the attach result.
func (s *Subscription) ReplayTo() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.replayTo
}

// FromSeq returns the first seq the live stream will carry.
func (s *Subscription) FromSeq() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fromSeq
}

// CloseReason returns why the subscription ended, or "" while it is open.
func (s *Subscription) CloseReason() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reason
}

// Closed reports whether the subscription has ended. A closed subscription may
// still have frames queued; Next drains them first.
func (s *Subscription) Closed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// enqueue appends one frame. It returns false when the frame would overflow the
// budget, which tells the hub to remove this subscription and leave a
// resync.required frame in its place (§4.4 rule 3). The caller holds hub.mu.
//
// Sequenced frames are bounded by maxEvents and maxBytes. Control traffic is
// bounded by controlItems and controlBytes as well (§4.7, TC-PERM-034): control
// notifications are idempotent and never replayed, so the oldest queued control
// *notification* is dropped to make room (rule 4). A control notification that
// still does not fit — it exceeds the whole control budget on its own, or only
// frames that must not be dropped are left — behaves as the §4.7 eviction rule
// fixes: when the queue still holds a pending reverse request the notification
// itself is dropped (the pending requests survive and the subscription stays),
// and only a queue with no pending request left overflows. A reverse request is
// never routed through this path: enqueueRequest refuses instead of evicting.
//
// s.control counts every control frame for the notification bound, while the
// §4.7 item cap on pending reverse requests is counted separately (s.requests in
// enqueueRequest), so queued notifications can never crowd out a request.
func (s *Subscription) enqueue(f OutFrame, maxEvents, maxBytes, controlItems, controlBytes int) bool {
	if f.Request != nil {
		// Defense in depth: a reverse request must never be enqueued through the
		// eviction-capable path (see enqueueRequest).
		return s.enqueueRequest(f)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return true
	}
	size := f.size()
	control := f.isControl()
	if !control {
		if len(s.queue)+1 > maxEvents || s.bytes+size > maxBytes {
			return false
		}
	} else {
		overBudget := func() bool {
			return s.control >= controlItems || s.controlBytes+size > controlBytes || s.bytes+size > maxBytes
		}
		for s.control > 0 && overBudget() {
			if !s.dropOldestControlLocked() {
				break
			}
		}
		if overBudget() {
			if s.hasRequestLocked() {
				// §4.7/TC-PERM-034: pending reverse requests are never evicted to
				// make room for a notification — the notification is dropped
				// instead and the subscription keeps running.
				return true
			}
			return false
		}
	}
	s.queue = append(s.queue, f)
	s.bytes += size
	if control {
		s.control++
		s.controlBytes += size
	} else {
		s.pending++
	}
	if f.Event != nil && f.Event.Seq > s.lastSeq {
		s.lastSeq = f.Event.Seq
	}
	s.notifyLocked()
	return true
}

// enqueueRequest hands one reverse request to this subscription's control
// stream (§4.7, TC-PERM-034). Unlike a control notification it is never dropped
// or evicted to make room: the frame is either appended within the §4.7 item cap
// (counted in pending reverse requests, so queued notifications cannot crowd it
// out), the control byte cap and the total queue cap, or the call reports false
// and the caller fails the request at once. A closed subscription refuses it too.
//
// The request is already bound to this subscription through
// RequestRouter.bindSubscription, so a refusal never leaves an unreachable row
// behind: register settles it.
func (s *Subscription) enqueueRequest(f OutFrame) bool {
	if f.Request == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	if s.hub == nil {
		return false
	}
	cfg := s.hub.m.cfg
	size := f.size()
	if s.requests >= cfg.ControlQueueItems ||
		s.controlBytes+size > cfg.ControlQueueBytes ||
		s.bytes+size > cfg.Limits.MaxSubscriberBytes {
		return false
	}
	s.queue = append(s.queue, f)
	s.bytes += size
	s.control++
	s.controlBytes += size
	s.requests++
	s.notifyLocked()
	return true
}

// notifyLocked wakes a waiting Next without blocking. The caller holds s.mu.
func (s *Subscription) notifyLocked() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

// hasRequestLocked reports whether the queue holds a pending reverse request.
// The caller holds s.mu.
func (s *Subscription) hasRequestLocked() bool {
	for _, f := range s.queue {
		if f.Request != nil {
			return true
		}
	}
	return false
}

// dropOldestControlLocked removes the oldest queued control *notification* from
// the queue and reports whether one was found. A queued reverse request is never
// dropped (§4.7). The caller holds s.mu.
func (s *Subscription) dropOldestControlLocked() bool {
	for i, f := range s.queue {
		if f.Request == nil && f.isControl() {
			size := f.size()
			s.bytes -= size
			s.controlBytes -= size
			s.control--
			s.queue = append(s.queue[:i], s.queue[i+1:]...)
			return true
		}
	}
	return false
}

// fail ends the subscription with reason and leaves one resync.required control
// frame for the client, clearing whatever was queued: the client must
// re-resume, so replaying stale deltas would only be misleading (§4.4 rule 5).
// The caller holds hub.mu.
func (s *Subscription) fail(reason string, lastSeq uint64, sessionID string) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.queue = nil
	s.bytes = 0
	s.controlBytes = 0
	s.pending = 0
	s.control = 0
	s.requests = 0
	frame := controlEvent(hostapi.EventTypeResyncRequired, sessionID, "",
		hostapi.WireResyncRequiredData{SessionID: sessionID, LastSeq: lastSeq, Reason: reason})
	terminal := OutFrame{Event: frame}
	s.queue = append(s.queue, terminal)
	s.control = 1
	s.bytes = terminal.size()
	// The terminal frame is placed directly rather than through enqueue: it must
	// be delivered even when the queue it replaces was over budget (§4.4 rule 5).
	s.controlBytes = s.bytes
	s.closed = true
	s.reason = reason
	s.stopTimerLocked()
	s.mu.Unlock()
	s.signalClose()
}

// end closes the subscription after its queue drains, without a resync frame.
// It is used for a normal session close (session.closed already went out) and
// for lease release.
func (s *Subscription) end(reason string) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.reason = reason
	s.stopTimerLocked()
	s.mu.Unlock()
	s.signalClose()
}

// signalClose wakes a waiting Next.
func (s *Subscription) signalClose() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
	close(s.done)
}

// stopTimerLocked stops the stream lifecycle timer. The caller holds s.mu.
func (s *Subscription) stopTimerLocked() {
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
}

// Next returns the next frame for the client, blocking until one is queued, the
// subscription ends, or ctx is done. The first call marks the stream opened and
// stops the first-open window (§5.2).
//
// A queued reverse request whose pending row already failed (timeout, cancel,
// lease release, detach, a scope failure that keeps the subscription alive) is
// skipped rather than delivered: the client must never be shown a prompt the
// manager gave up on, and its answer would be ignored anyway (§4.7). The frame's
// queue accounting was already decremented when it was popped.
//
// When the queue is drained and the subscription has ended, Next returns
// ErrSubscriptionEnded; the transport then ends the stream.
func (s *Subscription) Next(ctx context.Context) (OutFrame, error) {
	for {
		s.mu.Lock()
		if len(s.queue) > 0 {
			f := s.queue[0]
			s.queue = s.queue[1:]
			size := f.size()
			s.bytes -= size
			if f.isControl() {
				s.control--
				s.controlBytes -= size
				if f.Request != nil {
					s.requests--
				}
			} else {
				s.pending--
			}
			s.mu.Unlock()
			// Dequeuing any frame proves the transport is draining the stream,
			// so the first-open window ends even when the frame is skipped.
			s.markOpened()
			if f.Request != nil && !s.requestLive(f.Request) {
				continue
			}
			return f, nil
		}
		if s.closed {
			s.mu.Unlock()
			return OutFrame{}, ErrSubscriptionEnded
		}
		s.mu.Unlock()

		select {
		case <-s.notify:
		case <-ctx.Done():
			return OutFrame{}, ctx.Err()
		}
	}
}

// requestLive reports whether the pending reverse request behind a queued frame
// is still outstanding. It runs after Next released sub.mu: the router's lock is
// a leaf, so the check cannot form a lock-order cycle. A subscription built
// without a manager (unit tests) cannot check and delivers the frame; a frame
// whose id does not parse as a server-generated request id has no pending row
// and is treated as stale.
func (s *Subscription) requestLive(req *hostapi.Request) bool {
	if s.hub == nil || s.hub.m == nil {
		return true
	}
	var id string
	if err := json.Unmarshal(req.ID, &id); err != nil {
		return false
	}
	requestID, ok := hostapi.ParseServerRequestID(id)
	if !ok {
		return false
	}
	return s.hub.m.router.isPending(requestID)
}

// markOpened records that the transport is draining the stream, ending the
// first-open window.
func (s *Subscription) markOpened() {
	s.mu.Lock()
	if s.opened {
		s.mu.Unlock()
		return
	}
	s.opened = true
	s.stopTimerLocked()
	s.mu.Unlock()
}

// MarkOpened records that the transport opened the stream, ending the first-open
// window (§4.7, §5.2) even before any frame is dequeued: an SSE transport calls
// it when the stream opens (P6), so a stream that opens and receives nothing
// yet is not expired by the subTtlMs window. Next calls it on the first
// dequeued frame as well, so both paths are interchangeable and idempotent.
func (s *Subscription) MarkOpened() { s.markOpened() }

// Pause records that the transport's stream broke. The subscription keeps
// buffering live events and gets the reconnect grace before it is removed
// (§5.2); the client's pending reverse requests keep queueing during the grace
// (P4).
func (s *Subscription) Pause() {
	s.mu.Lock()
	if s.closed || !s.opened {
		s.mu.Unlock()
		return
	}
	s.stopTimerLocked()
	grace := s.grace
	s.timer = s.hub.clock.AfterFunc(grace, func() {
		defer recoverGoroutine("sub-grace", s.sessionID)
		s.onExpire(hostapi.ResyncDetached)
	})
	s.mu.Unlock()
}

// Resume records that the transport resumed draining after a Pause. It is
// idempotent, and it does not replay what was already delivered: events that
// arrived during the grace are still queued exactly once.
func (s *Subscription) Resume() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.opened = true
	s.stopTimerLocked()
	s.mu.Unlock()
}

// controlEvent builds an unsequenced control notification frame.
func controlEvent(typ, sessionID, runID string, data any) *hostapi.WireEvent {
	return &hostapi.WireEvent{
		Type:      typ,
		SessionID: sessionID,
		RunID:     runID,
		Data:      mustJSON(data),
	}
}
