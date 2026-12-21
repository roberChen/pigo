// This file implements the host manager's tool-interaction attachment broker
// (spec-host-standard-interface §4.8, §6.1, §6.4): the wire-facing half of
// `tool.attach` / `tool.input` / `tool.detach`, the `tool.view` / `tool.closed`
// control notifications and the lifecycle hooks that tear attachments down.
//
// The broker is tool-agnostic, exactly like agenthost's tool-interaction
// surface: a call id is only a key, and the host never reads Kind or Data. Each
// wire attachment is bound to one live call and to the owner lease's control
// subscription; views are conflating (a slot per attachment holds the newest
// frame, never a backlog) and input is an idempotent, bounded FIFO.
package hostmanager

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"sync"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

// maxToolInputPayloadBytes is the per-attachment input byte cap (§4.8).
const maxToolInputPayloadBytes = hostapi.ToolInputMaxBytes

// wireAttachment is one front-end attachment on a live tool call.
//
// Every field is guarded by Session.attachMu. The host-side attachment
// (hostAtt) is the single source of truth for the tool-side session; the pump
// goroutine reads hostAtt.Views and forwards each frame to the bound control
// subscription.
type wireAttachment struct {
	id        string
	sessionID string
	callID    string
	leaseID   string
	subID     string
	hostAtt   agenthost.ToolAttachment

	viewSeq uint64

	// pubMu serializes the attachment's outgoing control frames: a tool.view is
	// enqueued while it is held, and tool.closed takes it too, so no view can be
	// queued after the close notification even when the pump and a teardown race
	// (§4.8, TC-TOOL-008). It is never held while a lock that could call back
	// into the attachment broker is taken, and never across toolSubOverflow.
	pubMu sync.Mutex

	// input idempotency and bounds (§4.8): inputSeq <= lastInputSeq is a
	// duplicate when the payload hash matches and ERR_CONFLICT otherwise.
	lastInputSeq uint64
	hasInput     bool
	inputHashes  map[uint64][sha256.Size]byte
	inputCount   int
	inputBytes   int

	closed      bool
	closeReason string

	// announceDone is closed by the goroutine that retired this attachment once
	// its tool.closed notification is on the queue (or was deliberately
	// skipped). The ToolEnd path waits on it when another goroutine — the
	// attachment's own views pump — retired the attachment first, so tool.end
	// can never be published ahead of the tool.closed it is supposed to follow
	// (§4.4 rule 7, §4.8, TC-TOOL-008). Closed exactly once, by whichever
	// goroutine won the close.
	announceDone chan struct{}
}

// initAttachments lazily builds the attachment maps. The caller holds s.attachMu.
func (s *Session) initAttachmentsLocked() {
	if s.attachments == nil {
		s.attachments = make(map[string]*wireAttachment)
		s.callAttachments = make(map[string]*wireAttachment)
		s.announcing = make(map[string]chan struct{})
	}
}

// attachTool implements tool.attach (§4.8): attach this lease's control stream
// to one live tool call. The host's own AttachTool enforces one attachment per
// call, so exclusivity is decided by the host that owns the call, not here.
func (s *Session) attachTool(lease *Lease, callID string) (hostapi.WireToolAttachment, error) {
	if callID == "" {
		return hostapi.WireToolAttachment{}, hostapi.NewError(hostapi.CodeInvalidParams, "callId is required")
	}
	if s.isClosing() {
		return hostapi.WireToolAttachment{}, hostapi.NewError(hostapi.ErrCodeClosed, "session is closing")
	}
	owner := s.OwnerLease()
	if owner == "" {
		return hostapi.WireToolAttachment{}, hostapi.NewError(hostapi.ErrCodeForbidden,
			"session has no owner; resume it to take ownership")
	}
	if owner != lease.ID {
		return hostapi.WireToolAttachment{}, hostapi.NewError(hostapi.ErrCodeForbidden,
			"session is owned by another client")
	}
	sub, ok := s.hub.ownerControlSub(lease.ID)
	if !ok {
		// No control stream means no way to deliver tool.view/tool.closed: the
		// attachment would be a black hole, so refuse it instead (§4.8,
		// TC-TOOL-014).
		return hostapi.WireToolAttachment{}, hostapi.NewError(hostapi.ErrCodeUnavailable,
			"no control subscription available for tool attachment")
	}
	att, err := s.host.AttachTool(callID)
	if err != nil {
		switch {
		case errors.Is(err, agenthost.ErrNoSuchCall):
			return hostapi.WireToolAttachment{}, hostapi.NewError(hostapi.ErrCodeNoSuchCall, "no such tool call")
		case errors.Is(err, agenthost.ErrAttached):
			return hostapi.WireToolAttachment{}, hostapi.NewError(hostapi.ErrCodeAttached,
				"tool call is already attached")
		case errors.Is(err, agenthost.ErrClosed):
			return hostapi.WireToolAttachment{}, hostapi.NewError(hostapi.ErrCodeClosed, "session is closing")
		default:
			return hostapi.WireToolAttachment{}, hostapi.NewError(hostapi.ErrCodeUnsupported,
				"tool attachment is not available")
		}
	}

	wa := &wireAttachment{
		id:           "att-" + newID(12),
		sessionID:    s.id,
		callID:       callID,
		leaseID:      lease.ID,
		subID:        sub.ID(),
		hostAtt:      att,
		inputHashes:  make(map[uint64][sha256.Size]byte),
		announceDone: make(chan struct{}),
	}
	s.attachMu.Lock()
	s.initAttachmentsLocked()
	if s.isClosing() {
		s.attachMu.Unlock()
		att.Detach()
		return hostapi.WireToolAttachment{}, hostapi.NewError(hostapi.ErrCodeClosed, "session is closing")
	}
	s.attachments[wa.id] = wa
	s.callAttachments[callID] = wa
	s.attachMu.Unlock()

	go s.pumpAttachment(wa)
	return hostapi.WireToolAttachment{AttachmentID: wa.id, CallID: callID, Closed: false}, nil
}

// pumpAttachment forwards every frame the tool sends into the conflating
// control notification bound to the attachment's subscription. The pump exits
// when Views closes: either the attachment was retired by us (detach/close/end)
// or the tool call finished on its own.
func (s *Session) pumpAttachment(wa *wireAttachment) {
	for frame := range wa.hostAtt.Views {
		s.publishAttachmentView(wa, frame)
	}
	// The tool's view stream is the end-of-life signal. If nothing else closed
	// the attachment first, the call ended naturally.
	s.closeAttachment(wa.id, hostapi.ToolCloseEnded)
}

// publishAttachmentView publishes one view frame on the bound control
// subscription as a conflating tool.view notification. Data is opaque: it is
// serialized as JSON, and when it cannot be serialized or exceeds the details
// budget the frame is still sent with DataOmitted and Text intact (§4.8).
//
// pubMu is held across the enqueue so a teardown that is publishing tool.closed
// cannot interleave: either the view is queued first, or the attachment is
// already marked closed and the frame is dropped. The overflow handling runs
// after pubMu is released, because retiring the subscription closes the
// attachments bound to it (this one included).
func (s *Session) publishAttachmentView(wa *wireAttachment, frame agenthost.ToolViewFrame) {
	wa.pubMu.Lock()
	s.attachMu.Lock()
	if wa.closed {
		s.attachMu.Unlock()
		wa.pubMu.Unlock()
		return
	}
	wa.viewSeq++
	seq := wa.viewSeq
	subID := wa.subID
	s.attachMu.Unlock()

	view := frame.View
	data, omitted := toolViewDataJSON(view.Data, s.m.cfg.Limits.MaxDetailsBytes)
	payload := hostapi.WireToolViewData{
		AttachmentID: wa.id,
		CallID:       wa.callID,
		ViewSeq:      seq,
		Kind:         view.Kind,
		Text:         view.Text,
		Data:         data,
		DataOmitted:  omitted,
	}
	overflowed := s.hub.enqueueToolFrame(subID,
		controlEvent(hostapi.EventTypeToolView, s.id, "", payload), wa.id, true)
	wa.pubMu.Unlock()
	if overflowed {
		s.hub.toolSubOverflow(subID)
	}
}

// toolViewDataJSON serializes a tool view's Data for the wire. A nil value is
// omitted; a marshaling failure or an over-budget value sets dataOmitted so the
// plain-text fallback still arrives.
func toolViewDataJSON(data any, maxBytes int) (json.RawMessage, bool) {
	if data == nil {
		return nil, false
	}
	raw, err := json.Marshal(data)
	if err != nil || len(raw) == 0 || string(raw) == "null" {
		return nil, err != nil
	}
	if maxBytes > 0 && len(raw) > maxBytes {
		return nil, true
	}
	return json.RawMessage(raw), false
}

// inputTool implements tool.input (§4.8): one idempotent, bounded FIFO input
// event for an attachment. Ordering and idempotency are decided under the
// session's attachment lock, so concurrent RPCs cannot reorder input or admit a
// duplicate with a different payload.
func (s *Session) inputTool(lease *Lease, p hostapi.WireToolInputParams) (hostapi.WireToolInputResult, error) {
	if p.AttachmentID == "" {
		return hostapi.WireToolInputResult{}, hostapi.NewError(hostapi.CodeInvalidParams, "attachmentId is required")
	}
	if s.isClosing() {
		return hostapi.WireToolInputResult{}, hostapi.NewError(hostapi.ErrCodeClosed, "session is closing")
	}
	if s.OwnerLease() != lease.ID {
		return hostapi.WireToolInputResult{}, hostapi.NewError(hostapi.ErrCodeForbidden,
			"session is owned by another client")
	}
	if len(p.Input) == 0 {
		return hostapi.WireToolInputResult{}, hostapi.NewError(hostapi.CodeInvalidParams, "input is required")
	}
	in, err := decodeWireToolInput(p.Input)
	if err != nil {
		return hostapi.WireToolInputResult{}, hostapi.NewError(hostapi.CodeInvalidParams, err.Error())
	}
	hash := sha256.Sum256(p.Input)

	s.attachMu.Lock()
	defer s.attachMu.Unlock()
	wa := s.attachments[p.AttachmentID]
	if wa == nil || wa.closed || wa.leaseID != lease.ID {
		return hostapi.WireToolInputResult{}, hostapi.NewError(hostapi.ErrCodeNoSuchCall,
			"no such tool attachment")
	}
	if wa.hasInput && p.InputSeq <= wa.lastInputSeq {
		prev, seen := wa.inputHashes[p.InputSeq]
		if !seen || prev != hash {
			return hostapi.WireToolInputResult{}, hostapi.NewError(hostapi.ErrCodeConflict,
				"inputSeq was already used with a different payload")
		}
		return hostapi.WireToolInputResult{OK: true, Duplicate: true}, nil
	}
	// Bounds are enforced before anything is queued: a full attachment refuses
	// new input rather than silently dropping the oldest (§4.8, TC-TOOL-015).
	if wa.inputCount+1 > hostapi.ToolInputMaxItems ||
		wa.inputBytes+len(p.Input) > maxToolInputPayloadBytes {
		return hostapi.WireToolInputResult{}, hostapi.NewError(hostapi.ErrCodePayloadTooLarge,
			"tool input exceeds the attachment limit")
	}
	if err := wa.hostAtt.Send(in); err != nil {
		// The call went away between the lookup and the send. The attachment is
		// gone for the client's purposes too.
		return hostapi.WireToolInputResult{}, hostapi.NewError(hostapi.ErrCodeNoSuchCall,
			"no such tool attachment")
	}
	wa.hasInput = true
	wa.lastInputSeq = p.InputSeq
	wa.inputHashes[p.InputSeq] = hash
	wa.inputCount++
	wa.inputBytes += len(p.Input)
	return hostapi.WireToolInputResult{OK: true}, nil
}

// decodeWireToolInput turns the wire's opaque JSON input into the value the tool
// side receives. The shape is the tool-facing `{kind, data}` pair; Data stays an
// opaque JSON value (the host never interprets either field).
func decodeWireToolInput(raw json.RawMessage) (agentcore.ToolInput, error) {
	var envelope struct {
		Kind string          `json:"kind"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return agentcore.ToolInput{}, errors.New("input must be a JSON object with kind and data")
	}
	var data any
	if len(envelope.Data) > 0 && string(envelope.Data) != "null" {
		if err := json.Unmarshal(envelope.Data, &data); err != nil {
			return agentcore.ToolInput{}, errors.New("input.data is not valid JSON")
		}
	}
	return agentcore.ToolInput{Kind: envelope.Kind, Data: data}, nil
}

// detachTool implements tool.detach (§4.8). It is idempotent: an unknown or
// already-closed attachment still answers {ok:true}.
func (s *Session) detachTool(lease *Lease, attachmentID string) (hostapi.WireToolInputResult, error) {
	if attachmentID == "" {
		return hostapi.WireToolInputResult{}, hostapi.NewError(hostapi.CodeInvalidParams, "attachmentId is required")
	}
	s.attachMu.Lock()
	wa := s.attachments[attachmentID]
	owner := wa != nil && wa.leaseID == lease.ID
	s.attachMu.Unlock()
	if wa != nil && owner {
		s.closeAttachment(attachmentID, hostapi.ToolCloseDetached)
	}
	return hostapi.WireToolInputResult{OK: true}, nil
}

// closeAttachment retires one attachment exactly once: it removes it from the
// registry, detaches the tool-side session, and (when the bound control stream
// is still reachable) sends one tool.closed control notification. It reports
// whether this call is the one that retired the attachment.
//
// Retirement is also an announcement: from the moment the attachment leaves the
// registry until its tool.closed frame is queued, the call is registered in
// s.announcing, so a concurrent ToolEnd can wait for the frame instead of
// publishing tool.end ahead of it (§4.4 rule 7, TC-TOOL-008).
func (s *Session) closeAttachment(id, reason string) bool {
	s.attachMu.Lock()
	wa := s.attachments[id]
	if wa == nil || wa.closed {
		s.attachMu.Unlock()
		return false
	}
	wa.closed = true
	wa.closeReason = reason
	delete(s.attachments, id)
	if s.callAttachments[wa.callID] == wa {
		delete(s.callAttachments, wa.callID)
	}
	if wa.callID != "" {
		s.announcing[wa.callID] = wa.announceDone
	}
	subID := wa.subID
	callID := wa.callID
	att := wa.hostAtt
	s.attachMu.Unlock()

	// Detach closes the tool-side channel; it is idempotent, and running it
	// before the notification matches the order the tool sees (Detached first).
	att.Detach()
	if reason != "" {
		// The close frame is queued under pubMu so it lands after every view that
		// was already enqueued, and no later view can follow it (§4.8,
		// TC-TOOL-008).
		frame := controlEvent(hostapi.EventTypeToolClosed, s.id, "", hostapi.WireToolClosedData{
			AttachmentID: id,
			CallID:       callID,
			Reason:       toolCloseReason(reason),
		})
		wa.pubMu.Lock()
		overflowed := s.hub.enqueueToolFrame(subID, frame, "", false)
		wa.pubMu.Unlock()
		// The announcement is complete: the frame is on the queue, so a ToolEnd
		// waiting on it may publish tool.end now. Releasing the waiters before
		// the overflow handling keeps that path off the critical window.
		s.finishAnnounce(wa)
		if overflowed {
			// The overflow handling runs after pubMu is released, because
			// retiring the subscription closes the attachments bound to it (this
			// one included).
			s.hub.toolSubOverflow(subID)
		}
		return true
	}
	s.finishAnnounce(wa)
	return true
}

// finishAnnounce marks an attachment's retirement announcement as delivered and
// drops the in-flight entry, so later ToolEnds stop waiting. It is called
// exactly once per attachment, by the goroutine that retired it.
func (s *Session) finishAnnounce(wa *wireAttachment) {
	close(wa.announceDone)
	if wa.callID == "" {
		return
	}
	s.attachMu.Lock()
	if s.announcing[wa.callID] == wa.announceDone {
		delete(s.announcing, wa.callID)
	}
	s.attachMu.Unlock()
}

// closeAttachmentByCall retires the attachment bound to callID, if any. The hub
// calls it while consuming a ToolEnd event, before the event is published, so
// tool.closed always precedes tool.end on every subscription queue (§4.4 rule 7,
// §4.8, TC-TOOL-008).
//
// The tool side is the one that usually retires the attachment: agenthost closes
// the views stream before the end event is emitted, which wakes this
// attachment's pump goroutine. When the pump wins the race, this call waits for
// the tool.closed that pump is queueing instead of letting the caller publish
// tool.end first — that wait is what makes the ordering a guarantee rather than
// a race the pump usually loses.
func (s *Session) closeAttachmentByCall(callID, reason string) {
	if callID == "" {
		return
	}
	s.attachMu.Lock()
	wa := s.callAttachments[callID]
	announce := s.announcing[callID]
	s.attachMu.Unlock()
	if wa != nil && s.closeAttachment(wa.id, reason) {
		// Retired here: the frame was queued before this returned.
		return
	}
	if announce == nil {
		// Removal from callAttachments and the announcing entry are published
		// under one lock acquisition, so an empty announcing map means the
		// retirement already finished announcing (or there was none).
		s.attachMu.Lock()
		announce = s.announcing[callID]
		s.attachMu.Unlock()
	}
	if announce != nil {
		<-announce
	}
}

// closeAttachmentsForSubs retires every attachment bound to one of the removed
// subscriptions. The subscription is already gone, so the notification is
// unreachable; the tool-side Detached() close still must happen (§4.8).
func (s *Session) closeAttachmentsForSubs(subIDs []string, reason string) {
	if len(subIDs) == 0 {
		return
	}
	want := make(map[string]bool, len(subIDs))
	for _, id := range subIDs {
		want[id] = true
	}
	s.attachMu.Lock()
	var ids []string
	for id, wa := range s.attachments {
		if want[wa.subID] {
			ids = append(ids, id)
		}
	}
	s.attachMu.Unlock()
	for _, id := range ids {
		s.closeAttachment(id, reason)
	}
}

// closeAttachmentsForLease retires every attachment owned by leaseID.
func (s *Session) closeAttachmentsForLease(leaseID, reason string) {
	if leaseID == "" {
		return
	}
	s.attachMu.Lock()
	var ids []string
	for id, wa := range s.attachments {
		if wa.leaseID == leaseID {
			ids = append(ids, id)
		}
	}
	s.attachMu.Unlock()
	for _, id := range ids {
		s.closeAttachment(id, reason)
	}
}

// closeAllAttachments retires every live attachment, used when the session
// starts closing (§6.4 step 2).
func (s *Session) closeAllAttachments(reason string) {
	s.attachMu.Lock()
	ids := make([]string, 0, len(s.attachments))
	for id := range s.attachments {
		ids = append(ids, id)
	}
	s.attachMu.Unlock()
	for _, id := range ids {
		s.closeAttachment(id, reason)
	}
}

// attachmentCount is a test seam for leak assertions.
func (s *Session) attachmentCount() int {
	s.attachMu.Lock()
	defer s.attachMu.Unlock()
	return len(s.attachments)
}

// toolCloseReason normalizes a tool.closed reason to the frozen enum of §4.4 so
// a control frame never carries an arbitrary string. Anything unrecognized is
// reported as "ended", the neutral end-of-life value for an attachment.
func toolCloseReason(reason string) string {
	switch reason {
	case hostapi.ToolCloseEnded, hostapi.ToolCloseDetached, hostapi.ToolCloseClosed,
		hostapi.ToolCloseOverflow, hostapi.ToolCloseLeaseReleased:
		return reason
	default:
		return hostapi.ToolCloseEnded
	}
}
