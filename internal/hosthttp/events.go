// This file implements GET /v2/events: the SSE binding of the subscription
// stream (spec-host-standard-interface §4.4, §4.7, §5.2, TC-HTTP-008/009/011/
// 012/013/014/019/020/022/025/027/028).
//
// The handler authorizes the stream (Bearer or ticket), reserves the per-lease
// and per-principal stream slots, takes the subscription over and then loops on
// the manager's lossless PeekStream/CommitStream pair: a frame is removed from
// the subscription queue only after it was written and flushed successfully, so
// a failed or timed-out write loses nothing and renews no lease.
//
// SSE framing rules (§5.2): only sequenced events carry `id: <epoch>:<seq>`; no
// `event:` field is ever emitted (the type lives in the JSON payload); control
// notifications and reverse requests carry no id; a `: ping` comment is the
// keep-alive; the stream opens with `retry: 2000`.
package hosthttp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostmanager"
)

// handleEvents serves GET /v2/events.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", s.allowForPath(r.URL.Path))
		writePlain(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	query := r.URL.Query()
	// §5.2: /v2/events only accepts `subscription`; an afterSeq query parameter
	// — in any case or with any value — is refused with 400 and no stream is
	// established (the replay start is session.resume's afterSeq).
	for key := range query {
		if strings.EqualFold(key, "afterSeq") {
			writePlain(w, http.StatusBadRequest, "afterSeq is not accepted on /v2/events")
			return
		}
	}
	subscriptionID := query.Get("subscription")
	if subscriptionID == "" {
		writePlain(w, http.StatusBadRequest, "subscription is required")
		return
	}
	ticket := query.Get("ticket")

	// Authorization: Bearer wins when present; otherwise a ticket is required.
	// A ticket-only stream can never answer reverse requests and settles them
	// fail-closed (§5.2, TC-HTTP-028).
	var (
		sub        *hostmanager.Subscription
		leaseID    string
		sessionID  string
		identity   string
		ticketOnly bool
	)
	if r.Header.Get("Authorization") != "" {
		p, _, ok := s.authenticate(r)
		if !ok {
			writePlain(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		// The stream belongs to the lease that owns the subscription: a different
		// lease of the same token is a different client (§5.4).
		authed, err := s.mgr.AuthorizeStream(p, r.Header.Get("X-Pigo-Lease"), subscriptionID)
		if err != nil {
			s.writeStreamAuthError(w, err)
			return
		}
		sub = authed
		identity = p.IdentityKey()
		leaseID = sub.OwnerLease()
		sessionID = sub.SessionID()
	} else {
		if ticket == "" {
			writePlain(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		binding, err := s.mgr.ValidateEventTicket(ticket, subscriptionID)
		if err != nil {
			s.writeStreamAuthError(w, err)
			return
		}
		found, ok := s.mgr.Subscription(binding.SubscriptionID)
		if !ok || found.Closed() {
			writePlain(w, http.StatusGone, "gone")
			return
		}
		sub = found
		ticketOnly = true
		leaseID = binding.LeaseID
		sessionID = sub.SessionID()
		if id, _, live := s.mgr.LeaseIdentity(binding.LeaseID); live && id != "" {
			identity = id
		} else {
			identity = "lease:" + binding.LeaseID
		}
	}

	// Reserve the stream slots before the connection is upgraded (§5.2).
	release, allowed := s.sse.acquire(leaseID, identity)
	if !allowed {
		writeBusyJSON(w, tooManyEventStreamsText)
		return
	}
	defer release()

	gen, err := sub.AcquireStream()
	if err != nil {
		// ErrSubscriptionEnded (nothing left to deliver) or any other refusal:
		// the stream is gone.
		writePlain(w, http.StatusGone, "gone")
		return
	}
	// Opening the stream renews the lease (§5.2); a failed write later does not.
	s.mgr.TouchLease(leaseID)

	writer := newSSEWriter(s, w)
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	if werr := writer.writeRaw(sseRetryFrame); werr != nil {
		sub.Pause()
		s.streamExit("write-failed")
		return
	}

	// A panic inside the stream loop must still release the counters and start
	// the reconnect grace instead of leaving a half-open subscription behind.
	defer func() {
		if rec := recover(); rec != nil {
			s.cfg.Diagf("hosthttp: panic in event stream: %v", rec)
			sub.Pause()
			s.streamExit("panic")
		}
	}()

	if !s.streamOpening(r, sub, writer, subscriptionID, sessionID) {
		return
	}
	s.streamLoop(r, sub, writer, gen, leaseID, sessionID, ticketOnly)
}

// writeStreamAuthError maps the manager's stream authorization sentinels onto
// the frozen HTTP status codes: 401 invalid ticket, 403 scope mismatch
// (including an unknown subscription), 410 gone (§5.2, TC-HTTP-009).
func (s *Server) writeStreamAuthError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, hostmanager.ErrTicketInvalid):
		writePlain(w, http.StatusUnauthorized, "unauthorized")
	case errors.Is(err, hostmanager.ErrStreamGone):
		writePlain(w, http.StatusGone, "gone")
	case errors.Is(err, hostmanager.ErrStreamScopeMismatch):
		writePlain(w, http.StatusForbidden, "forbidden")
	default:
		writePlain(w, http.StatusForbidden, "forbidden")
	}
}

// streamOpening writes the stream.ready frame (and the resync.required that
// ends a refused Last-Event-ID resume). It reports whether the stream should
// continue into the frame loop.
func (s *Server) streamOpening(r *http.Request, sub *hostmanager.Subscription, writer *sseWriter, subscriptionID, sessionID string) bool {
	lastEventID := r.Header.Get("Last-Event-ID")
	if lastEventID == "" {
		// First open: live starts at replayTo+1, which is what FromSeq reports.
		ready := hostapi.WireStreamReadyData{
			Epoch:          sub.Epoch(),
			FromSeq:        sub.FromSeq(),
			LastSeq:        sub.LastSeq(),
			SubscriptionID: subscriptionID,
		}
		if err := writer.writeControl(sessionID, hostapi.EventTypeStreamReady, ready); err != nil {
			sub.Pause()
			s.streamExit("write-failed")
			return false
		}
		return true
	}
	epoch, seq, parsed := parseLastEventID(lastEventID)
	if parsed && epoch == sub.Epoch() {
		if fromSeq, lastSeq, ok := sub.ResumeFrom(seq); ok {
			ready := hostapi.WireStreamReadyData{
				Epoch:          sub.Epoch(),
				FromSeq:        fromSeq,
				LastSeq:        lastSeq,
				SubscriptionID: subscriptionID,
			}
			if err := writer.writeControl(sessionID, hostapi.EventTypeStreamReady, ready); err != nil {
				sub.Pause()
				s.streamExit("write-failed")
				return false
			}
			return true
		}
	}
	// Refused resume: the client's position cannot be honoured, so the stream
	// announces the truncation and closes with resync.required; the client must
	// call session.resume again. The subscription enters its reconnect grace so
	// it is removed if the client never comes back.
	lastSeq := sub.LastSeq()
	reason := hostapi.ResyncSequenceGap
	if parsed && epoch != sub.Epoch() {
		reason = hostapi.ResyncEpochMismatch
	}
	ready := hostapi.WireStreamReadyData{
		Epoch:           sub.Epoch(),
		FromSeq:         lastSeq + 1,
		LastSeq:         lastSeq,
		EventsTruncated: true,
		SubscriptionID:  subscriptionID,
	}
	_ = writer.writeControl(sessionID, hostapi.EventTypeStreamReady, ready)
	_ = writer.writeControl(sessionID, hostapi.EventTypeResyncRequired, hostapi.WireResyncRequiredData{
		SessionID: sessionID,
		LastSeq:   lastSeq,
		Reason:    reason,
	})
	sub.Pause()
	s.streamExit("truncated")
	return false
}

// streamLoop drains the subscription until the stream ends for good, breaks, or
// a newer connection takes over.
func (s *Server) streamLoop(
	r *http.Request,
	sub *hostmanager.Subscription,
	writer *sseWriter,
	gen uint64,
	leaseID, sessionID string,
	ticketOnly bool,
) {
	for {
		// Bound the wait so an idle stream still sends its keep-alive; the
		// request context is the parent, so a client disconnect wakes the loop.
		waitCtx, cancel := context.WithTimeout(r.Context(), s.cfg.HeartbeatInterval)
		frame, err := sub.PeekStream(waitCtx, gen)
		cancel()
		if err != nil {
			switch {
			case errors.Is(err, hostmanager.ErrSubscriptionEnded):
				// Every queued frame (session.closed, resync.required, ...) was
				// already delivered and committed: the stream ends normally.
				s.streamExit("ended")
				return
			case errors.Is(err, hostmanager.ErrStreamSuperseded):
				_ = writer.writeControl(sessionID, hostapi.EventTypeResyncRequired, hostapi.WireResyncRequiredData{
					SessionID: sessionID,
					LastSeq:   sub.LastSeq(),
					Reason:    hostapi.ResyncReplaced,
				})
				s.streamExit("superseded")
				return
			case r.Context().Err() != nil:
				// The client went away: start the reconnect grace.
				sub.Pause()
				s.streamExit("client-gone")
				return
			case errors.Is(err, context.DeadlineExceeded):
				if werr := writer.writeRaw(ssePingFrame); werr != nil {
					sub.Pause()
					s.streamExit("write-failed")
					return
				}
				s.mgr.TouchLease(leaseID)
				continue
			default:
				s.cfg.Diagf("hosthttp: event stream peek: %v", err)
				sub.Pause()
				s.streamExit("peek-error")
				return
			}
		}

		// A ticket-only client cannot answer reverse requests: settle the frame
		// fail-closed right here (permission denied / ask error), never write it
		// and never renew the lease for it (§5.2, TC-HTTP-028).
		if frame.Request != nil && ticketOnly {
			_ = s.mgr.ResolveResponse(leaseID, &hostapi.Response{
				JSONRPC: hostapi.JSONRPCVersion,
				ID:      cloneRaw(frame.Request.ID),
				Error:   hostapi.NewError(hostapi.ErrCodeForbidden, reverseRequestRefusedText),
			})
			if cerr := sub.CommitStream(gen); errors.Is(cerr, hostmanager.ErrStreamSuperseded) {
				_ = writer.writeControl(sessionID, hostapi.EventTypeResyncRequired, hostapi.WireResyncRequiredData{
					SessionID: sessionID,
					LastSeq:   sub.LastSeq(),
					Reason:    hostapi.ResyncReplaced,
				})
				s.streamExit("superseded")
				return
			}
			continue
		}

		idLine, payload, perr := sseFramePayload(frame)
		if perr != nil {
			// An unencodable frame is a host bug; log it (never the payload) and
			// drop that one frame rather than stalling the stream forever.
			s.cfg.Diagf("hosthttp: marshal SSE frame: %v", perr)
			if cerr := sub.CommitStream(gen); errors.Is(cerr, hostmanager.ErrStreamSuperseded) {
				_ = writer.writeControl(sessionID, hostapi.EventTypeResyncRequired, hostapi.WireResyncRequiredData{
					SessionID: sessionID,
					LastSeq:   sub.LastSeq(),
					Reason:    hostapi.ResyncReplaced,
				})
				s.streamExit("superseded")
				return
			}
			continue
		}
		if werr := writer.writeFrame(idLine, payload); werr != nil {
			// The frame was not committed: it stays the queue head for the next
			// connection, and the failed write renews nothing.
			sub.Pause()
			s.streamExit("write-failed")
			return
		}
		if cerr := sub.CommitStream(gen); errors.Is(cerr, hostmanager.ErrStreamSuperseded) {
			_ = writer.writeControl(sessionID, hostapi.EventTypeResyncRequired, hostapi.WireResyncRequiredData{
				SessionID: sessionID,
				LastSeq:   sub.LastSeq(),
				Reason:    hostapi.ResyncReplaced,
			})
			s.streamExit("superseded")
			return
		}
		// Only a successfully written frame renews the lease (§5.2).
		s.mgr.TouchLease(leaseID)
	}
}

// sseWriter writes SSE frames with a per-frame write deadline and flushes each
// one. A ResponseWriter that cannot carry a deadline (httptest's recorder) is
// tolerated: the deadline is skipped, the write still happens.
type sseWriter struct {
	s      *Server
	w      http.ResponseWriter
	rc     *http.ResponseController
	warned bool
}

// newSSEWriter wraps w for SSE framing.
func newSSEWriter(s *Server, w http.ResponseWriter) *sseWriter {
	return &sseWriter{s: s, w: w, rc: http.NewResponseController(w)}
}

// setDeadline arms the per-frame write deadline. Only a stream that blocked
// longer than SSEWriteTimeout fails its write; that is what turns a half-open
// connection into a broken stream instead of a stuck goroutine (§5.2).
func (sw *sseWriter) setDeadline() {
	if err := sw.rc.SetWriteDeadline(time.Now().Add(sw.s.cfg.SSEWriteTimeout)); err != nil && !sw.warned {
		sw.warned = true
		sw.s.cfg.Diagf("hosthttp: cannot set the SSE write deadline: %v", err)
	}
}

// writeRaw writes one pre-formatted SSE block and flushes it.
func (sw *sseWriter) writeRaw(frame string) error {
	sw.setDeadline()
	if _, err := io.WriteString(sw.w, frame); err != nil {
		return err
	}
	return sw.rc.Flush()
}

// writeFrame writes one `data:` frame, optionally preceded by its `id:` line,
// and flushes it.
func (sw *sseWriter) writeFrame(idLine string, payload []byte) error {
	var buf bytes.Buffer
	if idLine != "" {
		buf.WriteString("id: ")
		buf.WriteString(idLine)
		buf.WriteByte('\n')
	}
	buf.WriteString("data: ")
	buf.Write(payload)
	buf.WriteString("\n\n")
	return sw.writeRaw(buf.String())
}

// writeControl writes an unsequenced control notification (stream.ready,
// resync.required, ...) without an id line.
func (sw *sseWriter) writeControl(sessionID, eventType string, data any) error {
	payload, err := controlPayload(sessionID, eventType, data)
	if err != nil {
		return err
	}
	return sw.writeFrame("", payload)
}

// controlPayload marshals an unsequenced control notification as the JSON-RPC
// notification frame sent in the SSE `data:` line: method "event", params being
// the WireEvent carrying type + data (no seq, no id).
func controlPayload(sessionID, eventType string, data any) ([]byte, error) {
	rawData, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	event := hostapi.WireEvent{Type: eventType, SessionID: sessionID, Data: rawData}
	eventRaw, err := json.Marshal(event)
	if err != nil {
		return nil, err
	}
	return json.Marshal(hostapi.NewNotification(hostapi.MethodEvent, eventRaw))
}

// sseFramePayload serializes one queued frame into its SSE id line and JSON
// payload. A sequenced event carries `id: <epoch>:<seq>`; a control event and a
// reverse request carry none (§5.2).
func sseFramePayload(frame hostmanager.OutFrame) (idLine string, payload []byte, err error) {
	switch {
	case frame.Request != nil:
		payload, err = json.Marshal(frame.Request)
		if err != nil {
			return "", nil, err
		}
		return "", payload, nil
	case frame.Event != nil:
		event := frame.Event
		eventRaw, merr := json.Marshal(event)
		if merr != nil {
			return "", nil, merr
		}
		payload, err = json.Marshal(hostapi.NewNotification(hostapi.MethodEvent, eventRaw))
		if err != nil {
			return "", nil, err
		}
		if event.IsSequenced() {
			idLine = fmt.Sprintf("%s:%d", event.Epoch, event.Seq)
		}
		return idLine, payload, nil
	default:
		return "", nil, errors.New("empty frame")
	}
}

// parseLastEventID parses the `Last-Event-ID: <epoch>:<seq>` header. A
// malformed value is reported as not parsed (and then treated as out of range
// by the caller).
func parseLastEventID(raw string) (epoch string, seq uint64, ok bool) {
	i := strings.LastIndex(raw, ":")
	if i <= 0 || i == len(raw)-1 {
		return "", 0, false
	}
	n, err := strconv.ParseUint(raw[i+1:], 10, 64)
	if err != nil {
		return "", 0, false
	}
	return raw[:i], n, true
}

// cloneRaw copies a raw JSON fragment so a response never aliases the frame it
// was built from.
func cloneRaw(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	out := make(json.RawMessage, len(raw))
	copy(out, raw)
	return out
}
