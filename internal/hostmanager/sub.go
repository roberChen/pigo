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

// ErrSubscriptionEnded is returned by Next (and PeekStream) once the
// subscription is closed and its queue has been drained. The transport ends the
// client's stream; the reason is available through CloseReason.
var ErrSubscriptionEnded = errors.New("hostmanager: subscription ended")

// ErrStreamSuperseded is returned by PeekStream and CommitStream when a newer
// AcquireStream took the subscription over (a second SSE connection for the
// same subscription, §5.2 "新连接接管"). The caller closes its stream; the new
// connection keeps draining the queue from the head, so nothing peeked but
// uncommitted is lost.
var ErrStreamSuperseded = errors.New("hostmanager: subscription stream superseded")

// eventEnvelopeOverhead approximates the per-frame cost outside the event data
// payload (type, sessionId, epoch, seq, runId and JSON punctuation) so the byte
// budget tracks the serialized frame rather than only its data.
const eventEnvelopeOverhead = 128

// OutFrame is one message the transport writes to a client: a wire event
// notification (method:"event"), or, from P4 on, a server→client reverse
// request (ask.request / permission.request).
type OutFrame struct {
	Event   *hostapi.WireEvent
	Request *hostapi.Request

	// toolAttachmentID tags a queued tool.view frame with the attachment it
	// belongs to, so a newer view for the same attachment conflates it away
	// instead of piling up in the control queue (§4.8). It is internal
	// bookkeeping only and never reaches the wire.
	toolAttachmentID string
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

	// Stream generation (SSE takeover, §5.2). AcquireStream bumps gen and closes
	// the previous genWake, which wakes an old stream blocked in PeekStream
	// (broadcast: closing a channel wakes every waiter). peeked records that the
	// current generation peeked the queue head and may commit it.
	gen     uint64
	genWake chan struct{}
	peeked  bool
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

// LastSeq returns the highest sequenced seq known to this subscription (0 when
// none): it starts at replayTo — the seq the attach result already delivered —
// and follows the hub sequence as events are published to the subscription. It
// is the `lastSeq` of stream.ready and the upper bound of the Last-Event-ID
// replay window (§4.4, §5.2).
func (s *Subscription) LastSeq() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastSeq
}

// Opened reports whether the first-open window has ended, i.e. the stream was
// opened (AcquireStream, MarkOpened, a resumed stream or the first dequeued
// frame).
func (s *Subscription) Opened() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.opened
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
	return s.enqueueLocked(f, maxEvents, maxBytes, controlItems, controlBytes)
}

// enqueueToolView hands one tool.view control notification to this
// subscription, conflating it with any older queued view for the same
// attachment: the slot keeps only the newest frame (§4.8). The caller holds no
// subscription lock.
func (s *Subscription) enqueueToolView(f OutFrame, attachmentID string, maxBytes, controlItems, controlBytes int) bool {
	f.toolAttachmentID = attachmentID
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return true
	}
	s.dropToolViewLocked(attachmentID)
	return s.enqueueLocked(f, 0, maxBytes, controlItems, controlBytes)
}

// dropToolViewLocked removes every queued tool.view frame of one attachment,
// adjusting the control and byte accounting. The caller holds s.mu.
func (s *Subscription) dropToolViewLocked(attachmentID string) {
	if attachmentID == "" || len(s.queue) == 0 {
		return
	}
	kept := s.queue[:0]
	for _, f := range s.queue {
		if f.toolAttachmentID == attachmentID && f.Event != nil && f.Event.Type == hostapi.EventTypeToolView {
			size := f.size()
			s.bytes -= size
			s.controlBytes -= size
			s.control--
			continue
		}
		kept = append(kept, f)
	}
	s.queue = kept
}

// enqueueLocked is enqueue for a caller that holds s.mu. It appends one frame,
// applying the sequenced/control budgets and the control-notification eviction
// rule described on enqueue.
func (s *Subscription) enqueueLocked(f OutFrame, maxEvents, maxBytes, controlItems, controlBytes int) bool {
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
	// Whatever was peeked is gone with the discarded queue, and the subscription
	// now knows the hub's latest seq (the resync.required payload's lastSeq).
	s.peeked = false
	if lastSeq > s.lastSeq {
		s.lastSeq = lastSeq
	}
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
			f := s.popHeadLocked()
			s.peeked = false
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

// popHeadLocked removes the queue head and updates every queue counter the way
// enqueue maintains them (bytes, control/controlBytes/requests, pending). It
// returns the popped frame. The caller holds s.mu.
func (s *Subscription) popHeadLocked() OutFrame {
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
	return f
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
// first-open window and cancelling any pending reconnect grace timer.
func (s *Subscription) markOpened() {
	s.mu.Lock()
	s.markOpenedLocked()
	s.mu.Unlock()
}

// markOpenedLocked is markOpened for a caller that already holds s.mu. The
// timer is stopped unconditionally: once a stream is draining (a frame was
// dequeued, the transport resumed, or a new connection took over through
// AcquireStream) neither the first-open window nor a pending reconnect grace
// may still fire.
func (s *Subscription) markOpenedLocked() {
	s.opened = true
	s.stopTimerLocked()
}

// MarkOpened records that the transport opened the stream, ending the first-open
// window (§4.7, §5.2) even before any frame is dequeued: an SSE transport calls
// it when the stream opens (P6), so a stream that opens and receives nothing
// yet is not expired by the subTtlMs window. Next calls it on the first
// dequeued frame as well, so both paths are interchangeable and idempotent.
func (s *Subscription) MarkOpened() { s.markOpened() }

// AcquireStream takes the subscription over for one SSE connection (§5.2: a
// second connection for the same subscription takes over, the old one is told
// to resync and closed). It
//
//   - bumps the stream generation, so every older generation's PeekStream and
//     CommitStream answer ErrStreamSuperseded;
//   - wakes an older generation blocked in PeekStream (its wake channel is
//     closed, which broadcasts);
//   - ends the first-open window / cancels a pending reconnect grace timer
//     (opening the stream is what stops them);
//   - returns the new generation.
//
// A subscription that is already closed with nothing left to deliver answers
// ErrSubscriptionEnded. A closed subscription that still holds a queued frame
// (typically the resync.required of a failure) may still be acquired so that
// terminal frame is delivered before the stream ends.
func (s *Subscription) AcquireStream() (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed && len(s.queue) == 0 {
		return 0, ErrSubscriptionEnded
	}
	if s.genWake != nil {
		// Broadcast to any waiter of the superseded generation.
		close(s.genWake)
	}
	s.gen++
	s.genWake = make(chan struct{})
	s.peeked = false
	s.markOpenedLocked()
	return s.gen, nil
}

// PeekStream is the SSE stream's read half: it blocks until the next
// deliverable frame is available and returns it WITHOUT removing it from the
// queue, so a failed or timed-out write never loses a frame — the frame stays
// the queue head for the next PeekStream (same connection retry or a
// reconnected/taken-over stream) until CommitStream removes it.
//
// It returns:
//
//   - ErrStreamSuperseded when gen is no longer the current generation (a newer
//     AcquireStream took over), even if frames are queued;
//   - ErrSubscriptionEnded once the subscription is closed and its queue is
//     drained;
//   - ctx.Err() when ctx is done;
//   - otherwise the queue head. A queued reverse request whose pending row is
//     gone is skipped and dropped exactly like Next does, so a stale request
//     never blocks the head (§4.7).
//
// A successful peek marks the stream opened (ending the first-open window).
func (s *Subscription) PeekStream(ctx context.Context, gen uint64) (OutFrame, error) {
	for {
		s.mu.Lock()
		if gen != s.gen {
			s.mu.Unlock()
			return OutFrame{}, ErrStreamSuperseded
		}
		if len(s.queue) > 0 {
			head := s.queue[0]
			if head.Request == nil {
				s.peeked = true
				s.markOpenedLocked()
				s.mu.Unlock()
				return head, nil
			}
			// The head is a reverse request: deliver it only while its pending
			// row is live. requestLive runs without s.mu held (router.mu is a
			// leaf; Next takes the same care).
			s.mu.Unlock()
			if !s.requestLive(head.Request) {
				s.mu.Lock()
				if gen == s.gen && len(s.queue) > 0 &&
					s.queue[0].Request == head.Request && s.queue[0].Event == head.Event {
					s.popHeadLocked()
				}
				s.mu.Unlock()
				continue
			}
			s.mu.Lock()
			if gen != s.gen {
				s.mu.Unlock()
				return OutFrame{}, ErrStreamSuperseded
			}
			if len(s.queue) == 0 || s.queue[0].Request != head.Request || s.queue[0].Event != head.Event {
				// The head changed while the liveness check ran: re-evaluate.
				s.mu.Unlock()
				continue
			}
			s.peeked = true
			s.markOpenedLocked()
			s.mu.Unlock()
			return head, nil
		}
		if s.closed {
			s.mu.Unlock()
			return OutFrame{}, ErrSubscriptionEnded
		}
		wake := s.genWake
		s.mu.Unlock()

		select {
		case <-s.notify:
		case <-wake:
		case <-ctx.Done():
			return OutFrame{}, ctx.Err()
		}
	}
}

// CommitStream removes the queue head returned by the last PeekStream of gen and
// updates the queue accounting (bytes, pending, control, controlBytes,
// requests) exactly like Next. The transport calls it only after the frame was
// successfully written.
//
// A superseded generation answers ErrStreamSuperseded and removes nothing. When
// there is nothing peeked (never peeked, or already committed) it is an
// idempotent no-op returning nil.
func (s *Subscription) CommitStream(gen uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if gen != s.gen {
		return ErrStreamSuperseded
	}
	if !s.peeked || len(s.queue) == 0 {
		return nil
	}
	s.popHeadLocked()
	s.peeked = false
	return nil
}

// ResumeFrom is the Last-Event-ID reconnect of §5.2: the client already
// received every sequenced event up to after and reconnected within the grace.
//
// The reconnect is accepted only while the subscription is open and after is
// inside the replay window [replayTo, lastSeq]: the caller then sends
// stream.ready{epoch, fromSeq: after+1, lastSeq, eventsTruncated:false}, the
// buffered sequenced frames with Seq <= after are dropped (they were already
// delivered), fromSeq becomes after+1 and the pending reconnect grace timer is
// cancelled. An out-of-range after, or a closed subscription, returns ok=false:
// the caller sends stream.ready{eventsTruncated:true, fromSeq: lastSeq+1} and
// then a resync.required, closing the stream.
func (s *Subscription) ResumeFrom(after uint64) (fromSeq, lastSeq uint64, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, 0, false
	}
	lastSeq = s.lastSeq
	if after < s.replayTo || after > lastSeq {
		return 0, 0, false
	}
	kept := s.queue[:0]
	for _, f := range s.queue {
		if f.Event != nil && !f.Event.IsControl() && f.Event.Seq <= after {
			size := f.size()
			s.bytes -= size
			s.pending--
			continue
		}
		kept = append(kept, f)
	}
	s.queue = kept
	if len(s.queue) == 0 {
		s.queue = nil
	}
	// The queue changed under any pending peek; the reconnected stream peeks
	// again for its new generation.
	s.peeked = false
	s.fromSeq = after + 1
	s.opened = true
	s.stopTimerLocked()
	return after + 1, lastSeq, true
}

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
