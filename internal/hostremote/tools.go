package hostremote

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
)

// This file implements the front-end half of the tool-interaction surface
// (§4.8) over the wire: tool.attach mints an attachment on the host, the control
// notifications tool.view / tool.closed feed the conflating Views channel, and
// Send / Detach are tool.input / tool.detach.
//
// The front-end contract is preserved exactly: Views has capacity one and the
// newest frame wins, an older viewSeq is dropped, the channel closes when the
// call ends or the front-end detaches, and Send fails with ErrDetached once the
// attachment is gone.

// toolViewEarlyCap is how many attachments' notifications the adapter parks
// while an attach response is in flight. Bounded so an attachment that never
// answers cannot accumulate state.
const toolViewEarlyCap = 8

// earlyTool is a tool.view / tool.closed that arrived before the attach answer
// named its attachment. view is nil when only the close was seen.
type earlyTool struct {
	view   *hostapi.WireToolViewData
	closed bool
}

// remoteAttachment is one attachment this lease holds on a live tool call.
type remoteAttachment struct {
	host   *Host
	id     string
	callID string

	views chan agenthost.ToolViewFrame

	// mu serializes every use of the views channel — the done check, the
	// newest-wins send in push and the close in finish — so a send can never
	// race a close (defect: "send on closed channel"). Send is non-blocking, so
	// holding the lock across it is short and cannot deadlock.
	mu       sync.Mutex
	lastSeq  uint64
	haveSeq  bool
	inputSeq uint64
	done     bool
}

// AttachTool attaches this lease to one live tool call (§4.8).
//
// An observer, a principal that was not granted the tools.attach capability, or
// a connection with no control stream (HTTP without an event subscription)
// cannot attach at all: the answer is ErrUnsupported, and the TUI degrades to a
// plain text card. A call that already an attachment holds answers ErrAttached,
// one that has ended ErrNoSuchCall.
func (h *Host) AttachTool(callID string) (agenthost.ToolAttachment, error) {
	if callID == "" {
		return agenthost.ToolAttachment{}, agenthost.ErrNoSuchCall
	}
	if h.stopped() {
		return agenthost.ToolAttachment{}, agenthost.ErrClosed
	}
	if !h.client.HasCapability(hostapi.CapToolsAttach) {
		return agenthost.ToolAttachment{}, agenthost.ErrUnsupported
	}
	if h.client.Transport() == hostclient.TransportHTTP && !h.hasSubscription() {
		// tool.view rides the lease's control stream; without an event stream
		// there is nowhere for the views to arrive.
		return agenthost.ToolAttachment{}, agenthost.ErrUnsupported
	}

	// One attachment per call: the host refuses a second one too, but catching it
	// here keeps the caller from an unnecessary round trip.
	h.attMu.Lock()
	for _, att := range h.attachments {
		if att.callID == callID && !att.isDone() {
			h.attMu.Unlock()
			return agenthost.ToolAttachment{}, agenthost.ErrAttached
		}
	}
	h.attMu.Unlock()

	// The call is retried once if the lease was lost: an attachment is bound to
	// the lease's control stream (§4.8), so the first one is gone with the old
	// lease and the retry attaches a fresh one.
	sid := h.sessionIDValue()
	wire, err := guardLease(h, true, quickCtx, func(c context.Context) (hostapi.WireToolAttachment, error) {
		return h.client.AttachTool(c, sid, callID)
	})
	if err != nil {
		if hasWireCode(err, hostapi.ErrCodeForbidden) {
			// Another principal owns the session: this front-end cannot attach,
			// which the TUI renders as the plain text card.
			return agenthost.ToolAttachment{}, wrapSentinel(agenthost.ErrUnsupported, err)
		}
		return agenthost.ToolAttachment{}, mapError(err)
	}

	att := &remoteAttachment{
		host:   h,
		id:     wire.AttachmentID,
		callID: callID,
		views:  make(chan agenthost.ToolViewFrame, 1),
	}
	h.attMu.Lock()
	if h.attachments == nil {
		h.attachments = map[string]*remoteAttachment{}
	}
	h.attachments[att.id] = att
	early, hasEarly := h.toolViews[att.id]
	delete(h.toolViews, att.id)
	h.attMu.Unlock()

	switch {
	case wire.Closed || (hasEarly && early.closed):
		// The call ended between the attach and its answer: the attachment is
		// still returned so the caller gets the documented end-of-life signal
		// (a closed Views channel) instead of an error it cannot act on.
		att.finish()
	case hasEarly && early.view != nil:
		// A view arrived before the answer named the attachment: deliver it now
		// rather than losing the newest frame.
		att.push(*early.view)
	}

	return agenthost.ToolAttachment{
		Views:  att.views,
		Send:   att.send,
		Detach: att.detach,
	}, nil
}

// hasSubscription reports whether an HTTP event stream is open.
func (h *Host) hasSubscription() bool {
	h.subMu.Lock()
	defer h.subMu.Unlock()
	return h.sub != nil
}

// isDone reports whether the attachment has ended or been detached.
func (a *remoteAttachment) isDone() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.done
}

// push delivers one view frame through the conflating slot: newest wins, and a
// frame no newer than the last one delivered is dropped.
//
// The done check, the sequence bookkeeping and the send all happen under a.mu,
// the same lock finish takes before closing Views: once finish has closed the
// channel push observes done and drops silently, and finish cannot close the
// channel between push's check and its send. Every send is non-blocking, so the
// dispatcher (and any Detach/Close calling finish) never waits on a reader.
func (a *remoteAttachment) push(data hostapi.WireToolViewData) {
	// Decode the opaque payload before taking the lock: it is the only part of
	// the frame that can be arbitrarily large, and it does not depend on the
	// attachment state.
	var payload any
	if len(data.Data) > 0 {
		var decoded any
		if json.Unmarshal(data.Data, &decoded) == nil {
			payload = decoded
		}
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.done {
		return
	}
	if a.haveSeq && data.ViewSeq <= a.lastSeq {
		return
	}
	a.haveSeq = true
	a.lastSeq = data.ViewSeq
	frame := agenthost.ToolViewFrame{
		Seq: data.ViewSeq,
		View: agentcore.ToolView{
			Kind: data.Kind,
			Text: data.Text,
			// The wire carries no focus bit: the "input" Kind is the one a tool
			// uses to ask for the keyboard (agentcore.ToolView.Focus), so the
			// implication is re-applied here.
			Focus: data.Kind == "input",
		},
	}
	if payload != nil {
		frame.View.Data = payload
	}

	// Conflating slot: drop an unread frame rather than block the dispatcher.
	select {
	case a.views <- frame:
	default:
		select {
		case <-a.views:
		default:
		}
		select {
		case a.views <- frame:
		default:
		}
	}
}

// finish closes Views exactly once: it is the documented end-of-life signal.
//
// It is idempotent and safe to call concurrently from any goroutine (tool.closed,
// Detach, Host.Close, AttachTool's early close). Holding a.mu is what makes the
// close mutually exclusive with push, so no send can happen after the close.
func (a *remoteAttachment) finish() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.done {
		return
	}
	a.done = true
	close(a.views)
}

// detach tells the host to drop the attachment and closes the local stream.
func (a *remoteAttachment) detach() {
	if a.isDone() {
		return
	}
	sid := a.host.sessionIDValue()
	_, _ = guardLease(a.host, true, quickCtx, func(ctx context.Context) (hostapi.WireToolInputResult, error) {
		return a.host.client.DetachTool(ctx, sid, a.id)
	})
	a.host.forgetAttachment(a.id)
	a.finish()
}

// send delivers one opaque input event to the tool (tool.input).
func (a *remoteAttachment) send(input agentcore.ToolInput) error {
	if a.isDone() {
		return agenthost.ErrDetached
	}
	payload, err := json.Marshal(struct {
		Kind string `json:"kind"`
		Data any    `json:"data,omitempty"`
	}{Kind: input.Kind, Data: input.Data})
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.inputSeq++
	seq := a.inputSeq
	a.mu.Unlock()

	// The inputSeq is fixed before the attempt, so a retry after a lease
	// recovery carries the same idempotency key and cannot duplicate the input.
	sid := a.host.sessionIDValue()
	_, err = guardLease(a.host, true, quickCtx, func(ctx context.Context) (hostapi.WireToolInputResult, error) {
		return a.host.client.ToolInput(ctx, hostapi.WireToolInputParams{
			SessionID:    sid,
			AttachmentID: a.id,
			InputSeq:     seq,
			Input:        payload,
		})
	})
	if err != nil {
		if hasWireCode(err, hostapi.ErrCodeDetached, hostapi.ErrCodeNoSuchCall) {
			a.host.forgetAttachment(a.id)
			a.finish()
			return agenthost.ErrDetached
		}
		return mapError(err)
	}
	return nil
}

// onToolView routes a tool.view control notification to its attachment, or
// parks it for an attachment the attach response has not named yet.
func (h *Host) onToolView(d hostapi.WireToolViewData) {
	h.attMu.Lock()
	att := h.attachments[d.AttachmentID]
	if att == nil {
		if len(h.toolViews) < toolViewEarlyCap {
			view := d
			h.toolViews[d.AttachmentID] = earlyTool{view: &view}
		}
		h.attMu.Unlock()
		return
	}
	h.attMu.Unlock()
	att.push(d)
}

// onToolClosed handles tool.closed: the attachment's Views channel closes, which
// is the front-end's end-of-life signal.
func (h *Host) onToolClosed(d hostapi.WireToolClosedData) {
	h.attMu.Lock()
	att := h.attachments[d.AttachmentID]
	if att != nil {
		delete(h.attachments, d.AttachmentID)
	} else if len(h.toolViews) < toolViewEarlyCap {
		// The close arrived before the attach answer: park it so the attachment
		// is finished as soon as it is created.
		state := h.toolViews[d.AttachmentID]
		state.closed = true
		h.toolViews[d.AttachmentID] = state
	}
	h.attMu.Unlock()
	if att != nil {
		att.finish()
	}
}

// forgetAttachment removes an attachment from the routing table.
func (h *Host) forgetAttachment(id string) {
	h.attMu.Lock()
	delete(h.attachments, id)
	h.attMu.Unlock()
}

// teardownAttachments finishes every live attachment. It runs on Close (reason
// closed) so a front-end blocked on Views unblocks instead of leaking.
func (h *Host) teardownAttachments(reason string) {
	_ = reason
	h.attMu.Lock()
	atts := make([]*remoteAttachment, 0, len(h.attachments))
	for id, att := range h.attachments {
		atts = append(atts, att)
		delete(h.attachments, id)
	}
	h.toolViews = map[string]earlyTool{}
	h.attMu.Unlock()
	for _, att := range atts {
		att.finish()
	}
}

// hasWireCode reports whether err carries one of the given wire codes.
func hasWireCode(err error, codes ...int) bool {
	var werr *hostapi.WireError
	if !errors.As(err, &werr) {
		return false
	}
	for _, code := range codes {
		if werr.Code == code {
			return true
		}
	}
	return false
}
