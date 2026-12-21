// This file pins the tool-interaction wire protocol (spec-host-standard-interface
// §4.8, §4.10, TC-TOOL-001..016): tool.attach/tool.input/tool.detach against the
// session's attachment broker, conflating tool.view and ordered tool.closed
// control notifications, input idempotency and bounds, and teardown on call
// end / detach / close / lease release.
package hostmanager

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

func attachToolResult(t *testing.T, f *fixture, lease, sessionID, callID string) hostapi.WireToolAttachment {
	t.Helper()
	res := f.mustCall(lease, hostapi.MethodToolAttach, hostapi.WireToolAttachParams{
		SessionID: sessionID, CallID: callID,
	})
	out, ok := res.(hostapi.WireToolAttachment)
	if !ok {
		t.Fatalf("tool.attach returned %T", res)
	}
	return out
}

func toolInputParams(sessionID, attID string, seq uint64, payload string) hostapi.WireToolInputParams {
	return hostapi.WireToolInputParams{
		SessionID:    sessionID,
		AttachmentID: attID,
		InputSeq:     seq,
		Input:        json.RawMessage(payload),
	}
}

func toolInputResult(t *testing.T, f *fixture, lease string, p hostapi.WireToolInputParams) hostapi.WireToolInputResult {
	t.Helper()
	res := f.mustCall(lease, hostapi.MethodToolInput, p)
	out, ok := res.(hostapi.WireToolInputResult)
	if !ok {
		t.Fatalf("tool.input returned %T", res)
	}
	return out
}

// queuedEvents returns the event frames currently queued on sub, in order.
func queuedEvents(sub *Subscription) []*hostapi.WireEvent {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	out := make([]*hostapi.WireEvent, 0, len(sub.queue))
	for _, f := range sub.queue {
		if f.Event != nil {
			out = append(out, f.Event)
		}
	}
	return out
}

// queuedViewSeqs returns the viewSeq of every queued tool.view of attachment.
func queuedViewSeqs(sub *Subscription, attachmentID string) []uint64 {
	var out []uint64
	for _, ev := range queuedEvents(sub) {
		if ev.Type != hostapi.EventTypeToolView {
			continue
		}
		var data hostapi.WireToolViewData
		if json.Unmarshal(ev.Data, &data) == nil && data.AttachmentID == attachmentID {
			out = append(out, data.ViewSeq)
		}
	}
	return out
}

// nextOfType drains sub until it yields an event of typ, returning every frame
// it saw on the way (including the match).
func nextOfType(t *testing.T, sub *Subscription, typ string) ([]*hostapi.WireEvent, *hostapi.WireEvent) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), frameTimeout)
	defer cancel()
	var seen []*hostapi.WireEvent
	for {
		frame, err := sub.Next(ctx)
		if err != nil {
			t.Fatalf("Subscription.Next: %v", err)
		}
		if frame.Event == nil {
			continue
		}
		seen = append(seen, frame.Event)
		if frame.Event.Type == typ {
			return seen, frame.Event
		}
	}
}

func decodeToolView(t *testing.T, ev *hostapi.WireEvent) hostapi.WireToolViewData {
	t.Helper()
	var data hostapi.WireToolViewData
	eventData(t, ev, &data)
	return data
}

func decodeToolClosed(t *testing.T, ev *hostapi.WireEvent) hostapi.WireToolClosedData {
	t.Helper()
	var data hostapi.WireToolClosedData
	eventData(t, ev, &data)
	return data
}

// TestToolAttachViewInputDetach walks the happy path (TC-TOOL-001, TC-TOOL-004,
// TC-TOOL-005, TC-TOOL-006, TC-TOOL-007): attach a live call, stream conflating
// views without consuming Seq, send idempotent FIFO input, then detach.
func TestToolAttachViewInputDetach(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("create returned no subscription")
	}
	host := f.factory.last()
	call := host.addToolCall("call-1")

	att := attachToolResult(t, f, lease, id, "call-1")
	if att.AttachmentID == "" || att.CallID != "call-1" || att.Closed {
		t.Fatalf("tool.attach result = %+v", att)
	}

	seqBefore := sessionSeq(f, id)
	call.views <- agenthost.ToolViewFrame{View: agentcoreToolView("alpha", "first", map[string]any{"n": 1})}
	call.views <- agenthost.ToolViewFrame{View: agentcoreToolView("alpha", "second", nil)}
	waitFor(t, func() bool {
		seqs := queuedViewSeqs(sub, att.AttachmentID)
		return len(seqs) > 0 && seqs[len(seqs)-1] == 2
	})
	if got := sessionSeq(f, id); got != seqBefore {
		t.Fatalf("tool.view changed the session Seq: %d -> %d", seqBefore, got)
	}

	seen, ev := nextOfType(t, sub, hostapi.EventTypeToolView)
	if len(seen) > 1 {
		t.Fatalf("conflating slot delivered %d frames before the newest", len(seen))
	}
	view := decodeToolView(t, ev)
	if view.ViewSeq != 2 || view.Kind != "alpha" || view.Text != "second" || view.DataOmitted || len(view.Data) != 0 {
		t.Fatalf("tool.view data = %+v, want the conflated newest frame (nil data omitted)", view)
	}

	// A later view carries structured Data as opaque JSON.
	call.views <- agenthost.ToolViewFrame{View: agentcoreToolView("beta", "third", map[string]any{"x": "y"})}
	waitFor(t, func() bool {
		seqs := queuedViewSeqs(sub, att.AttachmentID)
		return len(seqs) > 0 && seqs[len(seqs)-1] == 3
	})
	_, ev = nextOfType(t, sub, hostapi.EventTypeToolView)
	view = decodeToolView(t, ev)
	if view.ViewSeq != 3 || view.Kind != "beta" || string(view.Data) != `{"x":"y"}` {
		t.Fatalf("tool.view data = %+v, want kind beta with data {\"x\":\"y\"}", view)
	}

	// Input is a FIFO: seq 1 and 2 arrive in order, byte-safe JSON passes
	// through untouched.
	r1 := toolInputResult(t, f, lease, toolInputParams(id, att.AttachmentID, 1, `{"kind":"key","data":{"bytes":"eA=="}}`))
	if !r1.OK || r1.Duplicate {
		t.Fatalf("tool.input seq 1 = %+v", r1)
	}
	r2 := toolInputResult(t, f, lease, toolInputParams(id, att.AttachmentID, 2, `{"kind":"resize","data":{"rows":24}}`))
	if !r2.OK || r2.Duplicate {
		t.Fatalf("tool.input seq 2 = %+v", r2)
	}
	in1, in2 := <-call.inputs, <-call.inputs
	if in1.Kind != "key" || in2.Kind != "resize" {
		t.Fatalf("tool received inputs %q then %q, want key then resize", in1.Kind, in2.Kind)
	}
	// Duplicate replay of seq 1 with the same payload returns duplicate and is
	// not delivered a second time.
	rdup := toolInputResult(t, f, lease, toolInputParams(id, att.AttachmentID, 1, `{"kind":"key","data":{"bytes":"eA=="}}`))
	if !rdup.OK || !rdup.Duplicate {
		t.Fatalf("duplicate tool.input = %+v, want ok+duplicate", rdup)
	}
	select {
	case extra := <-call.inputs:
		t.Fatalf("duplicate input was delivered: %+v", extra)
	default:
	}
	// Same seq with a different payload is ERR_CONFLICT.
	_, err := f.call(lease, hostapi.MethodToolInput, toolInputParams(id, att.AttachmentID, 1, `{"kind":"key","data":{"bytes":"eQ=="}}`))
	if errCodeOf(t, err) != hostapi.ErrCodeConflict {
		t.Fatalf("conflicting tool.input code = %d, want ERR_CONFLICT", errCodeOf(t, err))
	}

	// Detach closes the tool's Detached() channel, emits tool.closed and drops
	// the attachment; input after detach answers ERR_NO_SUCH_CALL.
	if _, err := f.call(lease, hostapi.MethodToolDetach, hostapi.WireToolDetachParams{
		SessionID: id, AttachmentID: att.AttachmentID,
	}); err != nil {
		t.Fatalf("tool.detach: %v", err)
	}
	select {
	case <-call.detached:
	default:
		t.Fatal("tool.detach did not close the tool session's Detached()")
	}
	_, closedEv := nextOfType(t, sub, hostapi.EventTypeToolClosed)
	if c := decodeToolClosed(t, closedEv); c.AttachmentID != att.AttachmentID || c.Reason != hostapi.ToolCloseDetached {
		t.Fatalf("tool.closed data = %+v, want detached reason", c)
	}
	if _, err := f.call(lease, hostapi.MethodToolInput, toolInputParams(id, att.AttachmentID, 3, `{"kind":"key"}`)); errCodeOf(t, err) != hostapi.ErrCodeNoSuchCall {
		t.Fatalf("tool.input after detach code = %d, want ERR_NO_SUCH_CALL", errCodeOf(t, err))
	}
	// Detach is idempotent for an unknown attachment.
	if res := f.mustCall(lease, hostapi.MethodToolDetach, hostapi.WireToolDetachParams{
		SessionID: id, AttachmentID: "att-unknown",
	}); !res.(hostapi.WireToolInputResult).OK {
		t.Fatalf("tool.detach unknown = %+v, want ok", res)
	}
	host.endToolCall("call-1")
}

// agentcoreToolView builds a ToolView literal through a helper so the test file
// keeps one import list.
func agentcoreToolView(kind, text string, data any) agentcore.ToolView {
	return agentcore.ToolView{Kind: kind, Text: text, Data: data}
}

// TestToolAttachErrorMatrix pins the attachments' error codes (TC-TOOL-002,
// TC-TOOL-003, TC-TOOL-014): unknown/ended call, duplicate attach, no control
// subscription, closing session and foreign lease.
func TestToolAttachErrorMatrix(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()

	// Unknown call → ERR_NO_SUCH_CALL.
	if _, err := f.call(lease, hostapi.MethodToolAttach, hostapi.WireToolAttachParams{
		SessionID: id, CallID: "nope",
	}); errCodeOf(t, err) != hostapi.ErrCodeNoSuchCall {
		t.Fatalf("attach unknown call code = %d, want ERR_NO_SUCH_CALL", errCodeOf(t, err))
	}

	host.addToolCall("call-1")
	att := attachToolResult(t, f, lease, id, "call-1")
	if _, err := f.call(lease, hostapi.MethodToolAttach, hostapi.WireToolAttachParams{
		SessionID: id, CallID: "call-1",
	}); errCodeOf(t, err) != hostapi.ErrCodeAttached {
		t.Fatalf("duplicate attach code = %d, want ERR_ATTACHED", errCodeOf(t, err))
	}

	// A different owner lease cannot attach to a session it does not own.
	other := f.localLease()
	if _, err := f.call(other, hostapi.MethodToolAttach, hostapi.WireToolAttachParams{
		SessionID: id, CallID: "call-1",
	}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
		t.Fatalf("foreign lease attach code = %d, want ERR_FORBIDDEN", errCodeOf(t, err))
	}

	// A session created without a subscription has no control stream → the
	// attachment is refused with ERR_UNAVAILABLE (TC-TOOL-014).
	subFalse := false
	res := f.mustCall(lease, hostapi.MethodSessionCreate, hostapi.WireSessionCreateParams{Subscribe: &subFalse})
	noSub := res.(hostapi.WireCreateResult).Session.ID
	host2 := f.factory.last()
	host2.addToolCall("call-2")
	if _, err := f.call(lease, hostapi.MethodToolAttach, hostapi.WireToolAttachParams{
		SessionID: noSub, CallID: "call-2",
	}); errCodeOf(t, err) != hostapi.ErrCodeUnavailable {
		t.Fatalf("attach without control stream code = %d, want ERR_UNAVAILABLE", errCodeOf(t, err))
	}

	// A narrowed lease without tools.attach is refused ERR_UNAVAILABLE (the
	// role gate still passes).
	narrow := f.hello(&Principal{ID: "narrow", Role: hostapi.RoleOwner, Transport: transportHTTP})
	if _, err := f.call(narrow, hostapi.MethodToolAttach, hostapi.WireToolAttachParams{
		SessionID: id, CallID: "call-1",
	}); errCodeOf(t, err) != hostapi.ErrCodeUnavailable {
		t.Fatalf("attach without tools.attach code = %d, want ERR_UNAVAILABLE", errCodeOf(t, err))
	}

	_ = att
	host.endToolCall("call-1")
}

// TestToolViewDataOmittedAndCloseOrdering covers TC-TOOL-008, TC-TOOL-012: an
// unserializable or oversized Data keeps Text and sets dataOmitted; tool.closed
// precedes tool.end; after the end the call is no longer attachable.
func TestToolViewDataOmittedAndCloseOrdering(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	sub, _ := f.m.Subscription(created.SubscriptionID)
	host := f.factory.last()
	call := host.addToolCall("call-1")
	att := attachToolResult(t, f, lease, id, "call-1")

	// A channel can never be JSON-serialized: dataOmitted, Text intact.
	call.views <- agenthost.ToolViewFrame{View: agentcoreToolView("terminal", "fallback text", make(chan int))}
	waitFor(t, func() bool { return len(queuedViewSeqs(sub, att.AttachmentID)) >= 1 })
	_, ev := nextOfType(t, sub, hostapi.EventTypeToolView)
	view := decodeToolView(t, ev)
	if !view.DataOmitted || view.Text != "fallback text" || view.Kind != "terminal" {
		t.Fatalf("unserializable view = %+v, want dataOmitted with Text intact", view)
	}

	// Oversized Data > maxDetailsBytes is omitted too.
	big := strings.Repeat("x", f.m.cfg.Limits.MaxDetailsBytes+1)
	call.views <- agenthost.ToolViewFrame{View: agentcoreToolView("nope", "big", big)}
	waitFor(t, func() bool { return len(queuedViewSeqs(sub, att.AttachmentID)) >= 1 })
	_, ev = nextOfType(t, sub, hostapi.EventTypeToolView)
	view = decodeToolView(t, ev)
	if !view.DataOmitted || view.Text != "big" {
		t.Fatalf("oversized view = %+v, want dataOmitted with Text intact", view)
	}

	// ToolEnd ends the call: tool.closed is queued strictly before tool.end.
	host.endToolCall("call-1") // remove the call so a later attach is ErrNoSuchCall
	// Re-establish a live call on the same id for the ordering assertion, since
	// endToolCall closed the views stream (which already retired the attachment).
	call2 := host.addToolCall("call-2")
	att2 := attachToolResult(t, f, lease, id, "call-2")
	// Clear any queued control frames from the earlier attachment.
	for len(queuedEvents(sub)) > 0 {
		nextFrame(t, sub)
	}
	emitAndWait(t, f, id, host, agenthost.ToolEnd{RunID: "r1", ID: "call-2", OK: true, Result: "done"})
	frames := drainUntilEndedAfter(t, sub, hostapi.EventTypeToolEnd)
	var types []string
	for _, ev := range frames {
		types = append(types, ev.Type)
	}
	closedIdx, endIdx := -1, -1
	for i, typ := range types {
		if typ == hostapi.EventTypeToolClosed && closedIdx < 0 {
			closedIdx = i
		}
		if typ == hostapi.EventTypeToolEnd && endIdx < 0 {
			endIdx = i
		}
	}
	if closedIdx < 0 || endIdx < 0 || closedIdx > endIdx {
		t.Fatalf("event order = %v, want tool.closed before tool.end", types)
	}
	select {
	case <-call2.detached:
	default:
		t.Fatal("tool.end did not close the tool session's Detached()")
	}
	_ = att2
	host.endToolCall("call-2")

	// After the call ended, attach answers ERR_NO_SUCH_CALL (call-2 is gone).
	if _, err := f.call(lease, hostapi.MethodToolAttach, hostapi.WireToolAttachParams{
		SessionID: id, CallID: "call-2",
	}); errCodeOf(t, err) != hostapi.ErrCodeNoSuchCall {
		t.Fatalf("attach ended call code = %d, want ERR_NO_SUCH_CALL", errCodeOf(t, err))
	}
}

// drainUntilEndedAfter drains sub until it yields a frame of typ, returning
// every event frame read (including the match).
func drainUntilEndedAfter(t *testing.T, sub *Subscription, typ string) []*hostapi.WireEvent {
	t.Helper()
	seen, _ := nextOfType(t, sub, typ)
	return seen
}

// TestToolAttachmentTeardown covers TC-TOOL-016: session.close, lease release
// and a session detach all close the tool's Detached() and leave no attachment
// behind; close also emits tool.closed before session.closed while reachable.
func TestToolAttachmentTeardown(t *testing.T) {
	t.Run("session.close", func(t *testing.T) {
		f := newFixture(t)
		lease := f.localLease()
		created := f.create(lease)
		id := created.Session.ID
		sub, _ := f.m.Subscription(created.SubscriptionID)
		host := f.factory.last()
		call := host.addToolCall("call-1")
		att := attachToolResult(t, f, lease, id, "call-1")

		f.mustCall(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id})
		select {
		case <-call.detached:
		default:
			t.Fatal("session.close did not close the tool session's Detached()")
		}
		s := liveSessionIfPresent(f, id)
		if s != nil && s.attachmentCount() != 0 {
			t.Fatalf("attachments left after close: %d", s.attachmentCount())
		}
		// tool.closed is queued before session.closed on the still-open queue.
		frames := drainUntilEnd(t, sub)
		closedIdx, sessIdx := -1, -1
		for i, fr := range frames {
			if fr.Event == nil {
				continue
			}
			if fr.Event.Type == hostapi.EventTypeToolClosed && closedIdx < 0 {
				closedIdx = i
				if c := decodeToolClosed(t, fr.Event); c.AttachmentID != att.AttachmentID || c.Reason != hostapi.ToolCloseClosed {
					t.Fatalf("tool.closed data = %+v, want closed reason", c)
				}
			}
			if fr.Event.Type == hostapi.EventTypeSessionClosed {
				sessIdx = i
			}
		}
		if closedIdx < 0 || sessIdx < 0 || closedIdx > sessIdx {
			t.Fatalf("close frame order: tool.closed idx %d, session.closed idx %d (types %v)", closedIdx, sessIdx, eventTypes(frames))
		}
	})

	t.Run("lease release", func(t *testing.T) {
		f := newFixture(t)
		lease := f.localLease()
		created := f.create(lease)
		id := created.Session.ID
		host := f.factory.last()
		call := host.addToolCall("call-1")
		attachToolResult(t, f, lease, id, "call-1")

		f.m.ReleaseLease(lease)
		select {
		case <-call.detached:
		default:
			t.Fatal("lease release did not close the tool session's Detached()")
		}
		if s := f.m.session(id); s != nil && s.attachmentCount() != 0 {
			t.Fatalf("attachments left after lease release: %d", s.attachmentCount())
		}
		host.endToolCall("call-1")
	})

	t.Run("session.detach", func(t *testing.T) {
		f := newFixture(t)
		lease := f.localLease()
		created := f.create(lease)
		id := created.Session.ID
		host := f.factory.last()
		call := host.addToolCall("call-1")
		attachToolResult(t, f, lease, id, "call-1")

		f.mustCall(lease, hostapi.MethodSessionDetach, hostapi.WireSessionDetachParams{SessionID: id})
		select {
		case <-call.detached:
		default:
			t.Fatal("session.detach did not close the tool session's Detached()")
		}
		if s := f.m.session(id); s != nil && s.attachmentCount() != 0 {
			t.Fatalf("attachments left after session.detach: %d", s.attachmentCount())
		}
		host.endToolCall("call-1")
	})
}

// liveSessionIfPresent returns the registered session or nil after a close
// finalized it.
func liveSessionIfPresent(f *fixture, id string) *Session {
	return f.m.session(id)
}

// TestToolInputBounds covers TC-TOOL-015: the per-attachment byte cap refuses
// new input with ERR_PAYLOAD_TOO_LARGE instead of silently dropping the oldest.
func TestToolInputBounds(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	host.addToolCall("call-1")
	att := attachToolResult(t, f, lease, id, "call-1")

	// One input larger than the byte cap is refused before it is queued.
	bigPayload := `{"kind":"blob","data":"` + strings.Repeat("a", hostapi.ToolInputMaxBytes+1) + `"}`
	_, err := f.call(lease, hostapi.MethodToolInput, toolInputParams(id, att.AttachmentID, 1, bigPayload))
	if errCodeOf(t, err) != hostapi.ErrCodePayloadTooLarge {
		t.Fatalf("oversized tool.input code = %d, want ERR_PAYLOAD_TOO_LARGE", errCodeOf(t, err))
	}
	// The attachment is still usable afterwards.
	r := toolInputResult(t, f, lease, toolInputParams(id, att.AttachmentID, 2, `{"kind":"key"}`))
	if !r.OK || r.Duplicate {
		t.Fatalf("tool.input after refusal = %+v", r)
	}
	host.endToolCall("call-1")
}

// TestToolInputWaitNoBlockOnClosed ensures a tool.input racing a call end
// returns ERR_NO_SUCH_CALL rather than hanging or panicking.
func TestToolInputWaitNoBlockOnClosed(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	call := host.addToolCall("call-1")
	att := attachToolResult(t, f, lease, id, "call-1")

	// Close the tool's own views stream and detach via tool.detach, then input.
	host.endToolCall("call-1")
	deadline := time.Now().Add(frameTimeout)
	for {
		if _, err := f.call(lease, hostapi.MethodToolInput, toolInputParams(id, att.AttachmentID, 1, `{"kind":"key"}`)); err != nil {
			if code := errCodeOf(t, err); code != hostapi.ErrCodeNoSuchCall && code != hostapi.ErrCodeClosed {
				t.Fatalf("input after call end code = %d, want ERR_NO_SUCH_CALL/ERR_CLOSED", code)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("tool.input never observed the ended call")
		}
		time.Sleep(time.Millisecond)
	}
	_ = call
}

// TestToolAttachmentEndsOnSubscriptionReplacement covers TC-TOOL-010: a
// reconnect (a resumed subscription) retires the attachment instead of reviving
// it, and the new stream downgrades to the textual tool.end view.
func TestToolAttachmentEndsOnSubscriptionReplacement(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	oldSub, _ := f.m.Subscription(created.SubscriptionID)
	host := f.factory.last()
	call := host.addToolCall("call-1")
	att := attachToolResult(t, f, lease, id, "call-1")

	call.views <- agenthost.ToolViewFrame{View: agentcoreToolView("terminal", "old view", nil)}
	waitFor(t, func() bool { return len(queuedViewSeqs(oldSub, att.AttachmentID)) >= 1 })

	// A second resume of the same session replaces this lease's subscription.
	res := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(0),
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(true),
	})
	if res.SubscriptionID == "" || res.SubscriptionID == created.SubscriptionID {
		t.Fatalf("resume returned subscription %q, want a replacement of %q", res.SubscriptionID, created.SubscriptionID)
	}
	newSub, ok := f.m.Subscription(res.SubscriptionID)
	if !ok {
		t.Fatal("resume returned no live subscription")
	}

	// The old attachment is closed and the tool sees Detached().
	select {
	case <-call.detached:
	default:
		t.Fatal("subscription replacement did not close the tool attachment")
	}
	if n := liveSession(t, f, id).attachmentCount(); n != 0 {
		t.Fatalf("attachments left after replacement: %d", n)
	}
	// The replaced stream is told to resync with the "replaced" reason.
	frame := nextFrame(t, oldSub)
	if frame.Event == nil || frame.Event.Type != hostapi.EventTypeResyncRequired {
		t.Fatalf("replaced stream got %+v, want resync.required", frame)
	}
	var rd hostapi.WireResyncRequiredData
	eventData(t, frame.Event, &rd)
	if rd.Reason != hostapi.ResyncReplaced {
		t.Fatalf("resync reason = %q, want %q", rd.Reason, hostapi.ResyncReplaced)
	}
	// Control notifications are never replayed: the new stream starts without
	// the old attachment's view.
	if got := queuedViewSeqs(newSub, att.AttachmentID); len(got) != 0 {
		t.Fatalf("new stream replayed tool.view frames %v, want none", got)
	}
	// The call is not attachable again: the host remembers it was attached once,
	// so a reconnect cannot revive the attachment.
	if _, err := f.call(lease, hostapi.MethodToolAttach, hostapi.WireToolAttachParams{
		SessionID: id, CallID: "call-1",
	}); errCodeOf(t, err) != hostapi.ErrCodeAttached {
		t.Fatalf("re-attach after reconnect code = %d, want ERR_ATTACHED", errCodeOf(t, err))
	}

	// Views the tool keeps writing after the reconnect reach nobody, and the
	// new stream downgrades to the textual tool.end event.
	call.views <- agenthost.ToolViewFrame{View: agentcoreToolView("terminal", "after reconnect", nil)}
	host.endToolCall("call-1")
	emitAndWait(t, f, id, host, agenthost.ToolEnd{RunID: "r1", ID: "call-1", OK: true, Result: "done"})
	seen, _ := nextOfType(t, newSub, hostapi.EventTypeToolEnd)
	for _, ev := range seen {
		if ev.Type == hostapi.EventTypeToolView || ev.Type == hostapi.EventTypeToolClosed {
			t.Fatalf("new stream received %s for the retired attachment", ev.Type)
		}
	}
}

// TestToolAttachmentClosedOnSubscriptionOverflow covers TC-TOOL-016's overflow
// case: a tool.view too large for the control budget retires the subscription
// and closes the attachment bound to it, so the tool sees Detached().
func TestToolAttachmentClosedOnSubscriptionOverflow(t *testing.T) {
	f := newFixture(t, func(c *Config) { c.ControlQueueBytes = 512 })
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	sub, _ := f.m.Subscription(created.SubscriptionID)
	host := f.factory.last()
	call := host.addToolCall("call-1")
	att := attachToolResult(t, f, lease, id, "call-1")

	// The view payload alone exceeds the whole control byte budget, so the
	// subscription overflows instead of queueing it.
	call.views <- agenthost.ToolViewFrame{View: agentcoreToolView("terminal", strings.Repeat("x", 2048), nil)}
	waitFor(t, func() bool { return sub.Closed() })
	select {
	case <-call.detached:
	default:
		t.Fatal("subscription overflow did not close the tool attachment")
	}
	if n := liveSession(t, f, id).attachmentCount(); n != 0 {
		t.Fatalf("attachments left after overflow: %d", n)
	}
	if got := f.m.Stats().Overflow; got != 1 {
		t.Fatalf("overflow counter = %d, want 1", got)
	}
	frame := nextFrame(t, sub)
	if frame.Event == nil || frame.Event.Type != hostapi.EventTypeResyncRequired {
		t.Fatalf("overflowed stream got %+v, want resync.required", frame)
	}
	var rd hostapi.WireResyncRequiredData
	eventData(t, frame.Event, &rd)
	if rd.Reason != hostapi.ResyncOverflow {
		t.Fatalf("resync reason = %q, want %q", rd.Reason, hostapi.ResyncOverflow)
	}
	_ = att
	host.endToolCall("call-1")
}

// TestToolAttachIsExclusiveUnderConcurrency covers TC-TOOL-015's single
// attachment guarantee: concurrent tool.attach calls for one live call admit
// exactly one winner and refuse the rest with ERR_ATTACHED.
func TestToolAttachIsExclusiveUnderConcurrency(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	host.addToolCall("call-1")

	const callers = 8
	var wg sync.WaitGroup
	var wins atomic.Int32
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := f.call(lease, hostapi.MethodToolAttach, hostapi.WireToolAttachParams{
				SessionID: id, CallID: "call-1",
			})
			if err == nil {
				wins.Add(1)
				return
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)

	if got := wins.Load(); got != 1 {
		t.Fatalf("concurrent tool.attach winners = %d, want exactly 1", got)
	}
	for err := range errs {
		if code := errCodeOf(t, err); code != hostapi.ErrCodeAttached {
			t.Fatalf("losing attach code = %d, want ERR_ATTACHED", code)
		}
	}
	if n := liveSession(t, f, id).attachmentCount(); n != 1 {
		t.Fatalf("attachments after concurrent attach = %d, want 1", n)
	}
	// Ending the call retires the winner's attachment through the views close.
	host.endToolCall("call-1")
	waitFor(t, func() bool { return liveSession(t, f, id).attachmentCount() == 0 })
}

// TestToolClosedPrecedesToolEndWhenTheToolEndsTheCall pins the ordering
// guarantee of §4.4 rule 7 / §4.8 (TC-TOOL-008) on the path a real tool takes.
//
// The tool side retires the attachment itself: agenttool's executor calls
// att.End() before the end event is emitted, which closes the views stream and
// wakes this attachment's pump goroutine, so the pump usually wins the race to
// retire the attachment. The hub's ToolEnd consumption then finds the call
// already retired — and must still see that attachment's tool.closed queued
// before it publishes tool.end. Without that wait the two goroutines race and
// tool.closed lands behind tool.end on the subscription queue (the bug this test
// was written against, reproducible in roughly one iteration out of twenty).
func TestToolClosedPrecedesToolEndWhenTheToolEndsTheCall(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	sub, _ := f.m.Subscription(created.SubscriptionID)
	host := f.factory.last()

	// Many rounds so the race has a chance to lose: each round attaches a fresh
	// call, closes its views stream (what att.End() does), and then emits the
	// ToolEnd the executor emits afterwards.
	const rounds = 400
	var violations []string
	for i := 0; i < rounds; i++ {
		callID := fmt.Sprintf("call-%d", i)
		host.addToolCall(callID)
		attachToolResult(t, f, lease, id, callID)
		for len(queuedEvents(sub)) > 0 {
			nextFrame(t, sub)
		}
		host.endToolCall(callID) // the tool ends the call: views close first
		host.emit(agenthost.ToolEnd{RunID: "r1", ID: callID, OK: true})
		frames := drainUntilEndedAfter(t, sub, hostapi.EventTypeToolEnd)
		closedIdx, endIdx := -1, -1
		for k, ev := range frames {
			if ev.Type == hostapi.EventTypeToolClosed && closedIdx < 0 {
				closedIdx = k
			}
			if ev.Type == hostapi.EventTypeToolEnd && endIdx < 0 {
				endIdx = k
			}
		}
		if closedIdx < 0 || closedIdx > endIdx {
			var types []string
			for _, ev := range frames {
				types = append(types, ev.Type)
			}
			violations = append(violations, fmt.Sprintf("round %d: %v", i, types))
		}
	}
	if len(violations) > 0 {
		t.Fatalf("tool.closed did not precede tool.end in %d/%d rounds: %s",
			len(violations), rounds, strings.Join(violations[:min(len(violations), 3)], "; "))
	}
	if n := liveSession(t, f, id).attachmentCount(); n != 0 {
		t.Fatalf("attachments left after %d ended calls: %d", rounds, n)
	}
}

// TestToolInputCountCap covers TC-TOOL-015's item bound: an attachment accepts
// at most ToolInputMaxItems (4096) inputs, refuses the next new one with
// ERR_PAYLOAD_TOO_LARGE instead of silently dropping the oldest, stays usable
// for an idempotent replay after the refusal, and answers ERR_NO_SUCH_CALL once
// it was detached.
//
// fakeHost.AttachTool's Send blocks on a 16-deep channel, so the 4096 accepted
// inputs are drained concurrently: the test never sleeps and never weakens the
// production bound.
func TestToolInputCountCap(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	call := host.addToolCall("call-1")
	att := attachToolResult(t, f, lease, id, "call-1")

	// Drain the tool's inputs channel concurrently and record what the tool
	// actually received, so a silently dropped or reordered input fails here.
	var mu sync.Mutex
	var received []int
	record := func(in agentcore.ToolInput) {
		n, _ := in.Data.(float64)
		mu.Lock()
		received = append(received, int(n))
		mu.Unlock()
	}
	stop := make(chan struct{})
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for {
			select {
			case in := <-call.inputs:
				record(in)
			case <-stop:
				// Every Send already returned when stop closes, so whatever is
				// still on the channel is the buffered tail: drain it before
				// leaving so the FIFO assertion sees every accepted input.
				for {
					select {
					case in := <-call.inputs:
						record(in)
					default:
						return
					}
				}
			}
		}
	}()

	for i := 1; i <= hostapi.ToolInputMaxItems; i++ {
		payload := fmt.Sprintf(`{"kind":"key","data":%d}`, i)
		r := toolInputResult(t, f, lease, toolInputParams(id, att.AttachmentID, uint64(i), payload))
		if !r.OK || r.Duplicate {
			t.Fatalf("tool.input %d = %+v, want accepted", i, r)
		}
	}

	// The input past the item bound is refused before it is queued.
	overflowSeq := uint64(hostapi.ToolInputMaxItems + 1)
	_, err := f.call(lease, hostapi.MethodToolInput,
		toolInputParams(id, att.AttachmentID, overflowSeq, `{"kind":"key","data":0}`))
	if errCodeOf(t, err) != hostapi.ErrCodePayloadTooLarge {
		t.Fatalf("tool.input past the item cap code = %d, want ERR_PAYLOAD_TOO_LARGE", errCodeOf(t, err))
	}
	// The bound stays in force: another new input is refused too, so the cap is
	// a hard limit rather than a one-off rejection.
	_, err = f.call(lease, hostapi.MethodToolInput,
		toolInputParams(id, att.AttachmentID, overflowSeq+1, `{"kind":"key","data":0}`))
	if errCodeOf(t, err) != hostapi.ErrCodePayloadTooLarge {
		t.Fatalf("second over-cap tool.input code = %d, want ERR_PAYLOAD_TOO_LARGE", errCodeOf(t, err))
	}
	// The attachment itself is still alive: an idempotent replay of an accepted
	// input answers duplicate (the idempotency check precedes the bound).
	if r := toolInputResult(t, f, lease, toolInputParams(id, att.AttachmentID, 1, `{"kind":"key","data":1}`)); !r.OK || !r.Duplicate {
		t.Fatalf("replay after the cap = %+v, want ok+duplicate", r)
	}

	// Everything accepted reached the tool in FIFO order and nothing else did.
	// Sends are synchronous, so once the refused RPC returned, an input it had
	// wrongly admitted would already be buffered and is drained with the rest.
	close(stop)
	<-drained
	mu.Lock()
	got := append([]int(nil), received...)
	mu.Unlock()
	if len(got) != hostapi.ToolInputMaxItems {
		t.Fatalf("tool received %d inputs, want %d", len(got), hostapi.ToolInputMaxItems)
	}
	for i, n := range got {
		if n != i+1 {
			t.Fatalf("tool received input %d at position %d, want FIFO order 1..%d", n, i+1, hostapi.ToolInputMaxItems)
		}
	}

	// After tool.detach the attachment is gone and input answers
	// ERR_NO_SUCH_CALL.
	if _, err := f.call(lease, hostapi.MethodToolDetach, hostapi.WireToolDetachParams{
		SessionID: id, AttachmentID: att.AttachmentID,
	}); err != nil {
		t.Fatalf("tool.detach: %v", err)
	}
	_, err = f.call(lease, hostapi.MethodToolInput,
		toolInputParams(id, att.AttachmentID, overflowSeq+2, `{"kind":"key","data":1}`))
	if errCodeOf(t, err) != hostapi.ErrCodeNoSuchCall {
		t.Fatalf("tool.input after detach code = %d, want ERR_NO_SUCH_CALL", errCodeOf(t, err))
	}
	host.endToolCall("call-1")
}
