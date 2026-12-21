// This file implements the client's bounded local event pipeline
// (spec-host-standard-interface §4.4, §7.1): the two-channel delivery
// (sequenced events vs unsequenced control notifications), the overflow policy
// that keeps a slow consumer from growing without bound, the overflow notice
// that tells the caller its stream is untrusted, and FlushEvents — the ordering
// barrier a caller uses when an RPC reply can overtake the events that preceded
// it on the same socket.
package hostclient

import (
	"context"
	"errors"

	"github.com/roberChen/pigo/internal/hostapi"
)

const (
	// maxQueuedEvents bounds the local sequenced-event queue. A slow consumer
	// never blocks the socket reader: past this bound the oldest droppable
	// streaming increment is evicted and an overflow notice is raised.
	maxQueuedEvents = 4096
	// maxQueuedControls bounds the control-notification queue. Control
	// notifications are low-rate (state.changed is debounced on the host), so
	// this bound only guards a pathological peer.
	maxQueuedControls = 512
)

// eventSub is one sequenced-event callback. An empty session matches every
// session.
type eventSub struct {
	id      uint64
	session string
	fn      func(hostapi.WireEvent)
}

// controlSub is one control-notification callback.
type controlSub struct {
	id uint64
	fn func(hostapi.WireEvent)
}

// overflowSub is one overflow-notice callback.
type overflowSub struct {
	id uint64
	fn func(dropped uint64)
}

// OnEvent registers a callback for sequenced session events (run.started,
// text.delta, turn.end, tool.start/end, done, session.closed, …). It is
// delivered on the dispatcher goroutine in arrival order.
//
// Control notifications never reach this callback: state.changed,
// resync.required, stream.ready, tool.view, tool.closed and server.shutdown are
// an unsequenced side channel (§4.4) and belong to OnControl. An event type the
// client does not know is still delivered with Type preserved so a consumer can
// ignore it (forward compatibility); it is never an error.
func (c *Client) OnEvent(fn func(hostapi.WireEvent)) (unregister func()) {
	return c.OnSessionEvent("", fn)
}

// OnSessionEvent is OnEvent restricted to one session id. It is what lets a
// multi-session UI keep one renderer per session without a demux of its own.
func (c *Client) OnSessionEvent(sessionID string, fn func(hostapi.WireEvent)) (unregister func()) {
	c.mu.Lock()
	c.nextSub++
	id := c.nextSub
	c.eventSubs = append(c.eventSubs, eventSub{id: id, session: sessionID, fn: fn})
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		for i := range c.eventSubs {
			if c.eventSubs[i].id == id {
				c.eventSubs = append(c.eventSubs[:i], c.eventSubs[i+1:]...)
				return
			}
		}
	}
}

// OnControl registers a callback for unsequenced control notifications
// (state.changed, resync.required, stream.ready, tool.view, tool.closed,
// server.shutdown). They are idempotent and never replayed, so a callback must
// tolerate seeing one twice. Control notifications are delivered on the same
// dispatcher goroutine as OnEvent, which serializes every callback of one
// client but does not make them part of the ordered event stream: a consumer
// must not feed them into a Seq-based reconstruction.
func (c *Client) OnControl(fn func(hostapi.WireEvent)) (unregister func()) {
	c.mu.Lock()
	c.nextSub++
	id := c.nextSub
	c.controlSubs = append(c.controlSubs, controlSub{id: id, fn: fn})
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		for i := range c.controlSubs {
			if c.controlSubs[i].id == id {
				c.controlSubs = append(c.controlSubs[:i], c.controlSubs[i+1:]...)
				return
			}
		}
	}
}

// OnOverflow registers a callback invoked when the local event queue had to
// drop events. The count is the number dropped since the previous notice.
//
// An overflow means the ordered stream can no longer be trusted: events were
// lost, the consumer is behind, and the session state must be re-read rather
// than patched. The caller's answer is to re-subscribe with session.resume
// (afterSeq for an incremental repair, or afterSeq 0 + includeHistory for a
// full rebuild) — the client never re-subscribes on its own and never replays a
// prompt (§7.1).
func (c *Client) OnOverflow(fn func(dropped uint64)) (unregister func()) {
	c.mu.Lock()
	c.nextSub++
	id := c.nextSub
	c.overflowSubs = append(c.overflowSubs, overflowSub{id: id, fn: fn})
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		for i := range c.overflowSubs {
			if c.overflowSubs[i].id == id {
				c.overflowSubs = append(c.overflowSubs[:i], c.overflowSubs[i+1:]...)
				return
			}
		}
	}
}

// CallbackErrors reports how many callbacks panicked. A UI can surface this to
// its diagnostics instead of losing the whole connection.
func (c *Client) CallbackErrors() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.callbackErrs
}

// enqueueEvent appends one sequenced event to the bounded queue and wakes the
// dispatcher.
//
// On overflow the oldest streaming increment (text.delta, thinking.delta,
// subagent.progress) is evicted: a delta is the only event whose loss the
// protocol repairs from the next authoritative frame. If every queued event is
// authoritative, the oldest non-terminal one is evicted instead, so the events
// that settle a turn (done, session.closed) always make it into the queue. The
// reader never blocks and never panics; the overflow notice tells the caller the
// stream must be re-read.
func (c *Client) enqueueEvent(ev hostapi.WireEvent) {
	c.mu.Lock()
	if c.closed {
		// The dispatcher drains what is already queued and then exits; appending
		// now would strand the event forever and leave a FlushEvents waiter
		// blocked on a target that can no longer resolve.
		c.mu.Unlock()
		return
	}
	if len(c.events) >= maxQueuedEvents {
		if at := firstEvictableEvent(c.events); at >= 0 {
			c.events = append(c.events[:at], c.events[at+1:]...)
			c.dropped++
			// The evicted event left the pipeline (it will never be delivered),
			// so it counts as resolved: a FlushEvents barrier must not wait for
			// an event that no longer exists.
			c.resolveLocked()
		} else {
			// Every queued event is terminal (done / session.closed): the
			// incoming event is dropped instead, and the caller is told through
			// the overflow notice that it must re-resume.
			c.dropped++
			c.mu.Unlock()
			c.nudgeDispatcher()
			return
		}
	}
	c.events = append(c.events, ev)
	c.enqueued++
	c.mu.Unlock()
	c.nudgeDispatcher()
}

// enqueueControl appends one control notification to its own bounded queue.
func (c *Client) enqueueControl(ev hostapi.WireEvent) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	if len(c.controls) >= maxQueuedControls {
		c.controls = c.controls[1:]
		c.dropped++
		c.resolveLocked()
	}
	c.controls = append(c.controls, ev)
	c.enqueued++
	c.mu.Unlock()
	c.nudgeDispatcher()
}

// firstEvictableEvent returns the index of the oldest event that may be
// evicted under backpressure, or -1. Preference order: a streaming increment
// (its loss is repaired by the next authoritative frame), then any event that
// does not settle the turn. A caller must hold c.mu.
func firstEvictableEvent(queue []hostapi.WireEvent) int {
	for i, ev := range queue {
		if isStreamingIncrement(ev) {
			return i
		}
	}
	for i, ev := range queue {
		if !isTerminalEvent(ev) {
			return i
		}
	}
	return -1
}

// isStreamingIncrement reports whether losing ev only costs an increment whose
// full value arrives again in a later authoritative event.
func isStreamingIncrement(ev hostapi.WireEvent) bool {
	switch ev.Type {
	case hostapi.EventTypeTextDelta, hostapi.EventTypeThinkingDelta, hostapi.EventTypeSubAgentProgress:
		return true
	}
	return false
}

// isTerminalEvent reports whether ev is the settle point of a run or a session.
// Those are never evicted while any other event can be: dropping done would
// leave a consumer waiting for a turn that already finished.
func isTerminalEvent(ev hostapi.WireEvent) bool {
	switch ev.Type {
	case hostapi.EventTypeDone, hostapi.EventTypeSessionClosed:
		return true
	}
	return false
}

// resolveLocked marks one queued event as having left the pipeline (delivered
// or evicted) and wakes every FlushEvents waiter. A caller must hold c.mu.
func (c *Client) resolveLocked() {
	c.resolved++
	if c.resolvedCh != nil {
		close(c.resolvedCh)
		c.resolvedCh = nil
	}
}

// nudgeDispatcher wakes the event dispatcher without blocking.
func (c *Client) nudgeDispatcher() {
	select {
	case c.eventSig <- struct{}{}:
	default:
	}
}

// dispatchLoop delivers queued events on its own goroutine, so a callback may
// call back into the client (answering a reverse request, cancelling a turn)
// without deadlocking the socket reader.
func (c *Client) dispatchLoop() {
	defer close(c.dispDone)
	for {
		select {
		case <-c.done:
			// Deliver what already arrived (a final session.closed or done, for
			// example) before stopping.
			c.drainEvents()
			return
		case <-c.eventSig:
			c.drainEvents()
		}
	}
}

// drainEvents delivers every queued control notification and event in arrival
// order, raising an overflow notice first when events were dropped.
func (c *Client) drainEvents() {
	for {
		c.mu.Lock()
		if c.dropped > 0 {
			dropped := c.dropped
			c.dropped = 0
			subs := append([]overflowSub(nil), c.overflowSubs...)
			c.mu.Unlock()
			for _, s := range subs {
				c.callOverflow(s.fn, dropped)
			}
			continue
		}
		if len(c.controls) > 0 {
			ev := c.controls[0]
			c.controls = c.controls[1:]
			// Record whether this delivery began after the connection died: such a
			// delivery belongs to the dispatcher's shutdown drain and will resolve,
			// so a FlushEvents waiter may still wait for it.
			c.drainingAfterDeath = c.closed
			subs := append([]controlSub(nil), c.controlSubs...)
			c.mu.Unlock()
			for _, s := range subs {
				c.callControl(s.fn, ev)
			}
			c.mu.Lock()
			c.drainingAfterDeath = false
			c.resolveLocked()
			c.mu.Unlock()
			continue
		}
		if len(c.events) > 0 {
			ev := c.events[0]
			c.events = c.events[1:]
			c.drainingAfterDeath = c.closed
			subs := append([]eventSub(nil), c.eventSubs...)
			c.mu.Unlock()
			for _, s := range subs {
				if s.session != "" && s.session != ev.SessionID {
					continue
				}
				c.callEvent(s.fn, ev)
			}
			c.mu.Lock()
			c.drainingAfterDeath = false
			// Resolve after the callbacks ran, so a FlushEvents waiter observes
			// the event only once its subscribers have rendered it.
			c.resolveLocked()
			c.mu.Unlock()
			continue
		}
		c.mu.Unlock()
		return
	}
}

// callEvent invokes one event callback with panic isolation: a panicking
// subscriber must not take the dispatcher (and with it every later event) down.
func (c *Client) callEvent(fn func(hostapi.WireEvent), ev hostapi.WireEvent) {
	defer c.recoverCallback()
	fn(ev)
}

// callControl is callEvent for control notifications.
func (c *Client) callControl(fn func(hostapi.WireEvent), ev hostapi.WireEvent) {
	defer c.recoverCallback()
	fn(ev)
}

// callOverflow is callEvent for overflow notices.
func (c *Client) callOverflow(fn func(dropped uint64), dropped uint64) {
	defer c.recoverCallback()
	fn(dropped)
}

// recoverCallback contains one callback's panic and counts it.
func (c *Client) recoverCallback() {
	if recover() != nil {
		c.mu.Lock()
		c.callbackErrs++
		c.mu.Unlock()
	}
}

// FlushEvents blocks until every event and control notification enqueued before
// the call has been delivered to its callbacks (or evicted), or until ctx ends.
//
// It is the ordering barrier a caller needs when an RPC response can overtake
// the events that preceded it on the same socket: the reader goroutine enqueues
// events and wakes the dispatcher, while a response goes straight to the
// caller, so a prompt's completion and its turn tail are not automatically
// ordered. It is opt-in: a caller that mixes RPC results with rendered events
// calls it where order matters. It must not be called from inside one of the
// client's own callbacks (the dispatcher that has to drain is the caller).
//
// When the connection ends, the dispatcher still delivers what was already
// queued before it exits; FlushEvents waits for that drain (bounded by ctx) and
// only reports the read error for work that can truly no longer resolve. Work
// counts as still resolvable while it is queued, or while its delivery began
// after the connection died (a shutdown-drain delivery). A callback that was
// already running when the connection died is deliberately not waited for — it
// is the caller's own code and may never return — so in that case FlushEvents
// reports the connection's read error promptly instead of hanging.
func (c *Client) FlushEvents(ctx context.Context) error {
	c.mu.Lock()
	target := c.enqueued
	c.mu.Unlock()
	for {
		c.mu.Lock()
		if c.resolved >= target {
			c.mu.Unlock()
			return nil
		}
		ch := c.resolvedCh
		if ch == nil {
			ch = make(chan struct{})
			c.resolvedCh = ch
		}
		dead := c.closed
		// On a dead connection only work the dispatcher will still resolve keeps
		// the barrier waiting; everything else can never arrive.
		deliverable := dead && c.deliverableLocked()
		err := c.readErr
		c.mu.Unlock()

		if dead && !deliverable {
			return flushReadErr(err)
		}
		if dead {
			// Events are still queued, or a shutdown-drain delivery is in flight.
			// Wait for it under ctx; the dispatcher exiting settles the question.
			select {
			case <-ch:
			case <-c.dispDone:
				c.mu.Lock()
				done := c.resolved >= target
				err := c.readErr
				c.mu.Unlock()
				if done {
					return nil
				}
				return flushReadErr(err)
			case <-ctx.Done():
				return ctx.Err()
			}
			continue
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		case <-c.done:
			// The connection died: re-evaluate with the dead-connection rule.
		}
	}
}

// deliverableLocked reports whether the dispatcher can still resolve work a
// FlushEvents waiter may be blocked on: an item is either still queued, or it
// was dequeued after the connection died and is being delivered by the
// dispatcher's shutdown drain. A callback that was already running when the
// connection died is deliberately not counted — it may never return. A caller
// must hold c.mu.
func (c *Client) deliverableLocked() bool {
	return len(c.events)+len(c.controls) > 0 || c.drainingAfterDeath
}

// flushReadErr is the error FlushEvents reports for work that can no longer be
// delivered: the connection's read error, or a generic one when the connection
// ended without one.
func flushReadErr(err error) error {
	if err == nil {
		return errors.New("hostclient: connection closed")
	}
	return err
}
