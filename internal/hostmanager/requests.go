// This file implements the reverse-request routing of the host manager
// (spec-host-standard-interface §3.3 item 3, §4.7, §8 P4): the pending table
// keyed by a server-generated requestId, the delivery of one request to the
// owner lease's control stream, and the Approver/Prompter pair that turns
// agenthost's permission and ask seams into ask.request/permission.request
// frames.
//
// The rules that hold for every request (§4.7):
//
//   - the target is the control subscription of the session's owner lease; an
//     observer subscription never receives a request, and an observer's answer
//     is ignored;
//   - the requestId and the JSON-RPC id ("srv-"+requestId) are server-generated
//     with at least 128 bits of entropy — nothing the client sends is trusted as
//     an identity;
//   - a response is only accepted from the owner lease the request was delivered
//     to, for a request that is still pending, and only once: the first answer
//     wins and a late, duplicate, forged or cross-lease answer is ignored;
//   - a request that cannot be delivered, times out, is cancelled, or loses its
//     control stream (lease release/expiry, detach, close, subscription removal,
//     replacement, overflow, reconnect-grace exhaustion) fails at once: a
//     permission is denied, an ask errors. Nothing waits forever.
//
// The manager-side timeout is driven by Config.Clock, not by context.WithTimeout,
// so the fake-clock tests are deterministic; the caller's context is honoured as
// well, because agenthost cancels a run's context on cancel/close.
package hostmanager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostwire"
)

// Reverse request kinds.
const (
	reverseKindAsk        = "ask"
	reverseKindPermission = "permission"
)

// reverseRequestIDBytes is the entropy of a server-generated requestId (§4.7:
// ≥128 bits). 16 bytes is exactly 128 bits, rendered as 32 hex characters.
const reverseRequestIDBytes = 16

// pendingRequest is one outstanding server→client reverse request. RequestID is
// server-generated (never client input), and the JSON-RPC id is "srv-"+RequestID
// (§4.7).
type pendingRequest struct {
	RequestID string
	SessionID string
	LeaseID   string
	Epoch     string
	Kind      string
	// Payload is the serialized request params (WireAskRequest or
	// WirePermissionRequest); the control queue budget is its size.
	Payload []byte
	// CreatedAt is when waitReverse registered the row and Deadline is
	// CreatedAt+timeout (the zero time when the timeout was negative, "no
	// timeout"). Both are recorded for diagnostics and for the P5/P6
	// transport-reconnect path (which needs to know how long a row may still
	// wait); the enforced timeout itself is the Config.Clock timer armed by
	// waitReverse, and the caller's context is honoured separately. Directly
	// registered test rows may set CreatedAt; the fields are not read by the
	// router.
	CreatedAt time.Time
	Deadline  time.Time
	// SubscriptionID names the control subscription the frame was handed to; it
	// is written by the delivery hook under the router's lock (bindSubscription)
	// and is what FailSubscription matches on (§4.7). It is a P5/P6
	// transport-reconnect input: a resumed connection re-binds through the
	// subscription it reopens.
	SubscriptionID string
	// DeliveredAt records when the request was handed to a live stream. It is a
	// P5/P6 transport-reconnect input, reserved for the rule that a new
	// connection re-sends only undelivered requests (§4.7); nothing reads it in
	// P4.
	DeliveredAt time.Time
	// deliveryErr explains why the delivery hook refused the request, so the
	// waiter can report the reason instead of a generic unreachable. It is
	// written by the hook and read by the goroutine that registered the row.
	deliveryErr error

	resolve func(resp []byte, err error)
}

// RequestRouter owns the pending reverse-request table: it registers requests,
// hands them to the owner's control stream, and settles or fails them.
type RequestRouter struct {
	mu      sync.Mutex
	pending map[string]*pendingRequest
	// deliver hands one request to the owner's control stream. A nil hook fails
	// every request at once; New installs the manager's real hook, and tests may
	// replace it with a stub (the P3 tests do).
	deliver func(req *pendingRequest) bool
	clock   Clock
}

// newRequestRouter builds the table with the wall clock and no delivery hook:
// nothing can answer a request until SetDelivery installs a control stream, so a
// bare router stays fail-closed (§4.7).
func newRequestRouter() *RequestRouter {
	return &RequestRouter{
		pending: make(map[string]*pendingRequest),
		clock:   systemClock{},
	}
}

// SetClock replaces the router's clock (tests, and the manager's injected one).
func (r *RequestRouter) SetClock(c Clock) {
	if c == nil {
		return
	}
	r.mu.Lock()
	r.clock = c
	r.mu.Unlock()
}

// SetDelivery installs the delivery hook. It reports whether the request was
// handed to a live control stream; false fails the request immediately. A nil
// hook disables routing and keeps the router fail-closed.
func (r *RequestRouter) SetDelivery(fn func(req *pendingRequest) bool) {
	r.mu.Lock()
	r.deliver = fn
	r.mu.Unlock()
}

// hasDelivery reports whether a delivery hook is installed. The approve/ask
// seams read it instead of touching the hook field directly, so installing the
// hook can never race with a permission check.
func (r *RequestRouter) hasDelivery() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.deliver != nil
}

// register adds one pending request and attempts delivery. A request that could
// not be handed to a control stream is removed from the table and settled again,
// so it never lingers as a pending row nothing will ever answer or fail (§4.7).
//
// The removal commits the delivery failure as the row's outcome under the
// router's lock (settleLocked), so the waiter's done channel is always populated
// by the time register reports false.
func (r *RequestRouter) register(req *pendingRequest) bool {
	r.mu.Lock()
	if prev, ok := r.pending[req.RequestID]; ok && prev != req {
		// A duplicate requestId is impossible for the server-generated 128-bit
		// ids, but displacing a row must still commit its outcome or its waiter
		// would never wake.
		r.settleLocked(prev, nil, &reverseFailure{reason: "replaced"})
	}
	r.pending[req.RequestID] = req
	deliver := r.deliver
	r.mu.Unlock()
	delivered := false
	if deliver != nil {
		delivered = deliver(req)
	}
	r.mu.Lock()
	if cur, ok := r.pending[req.RequestID]; ok && cur == req {
		if delivered {
			req.DeliveredAt = r.clock.Now()
		} else {
			err := req.deliveryErr
			if err == nil {
				err = &reverseFailure{reason: "unreachable"}
			}
			r.settleLocked(req, nil, err)
		}
	}
	r.mu.Unlock()
	return delivered
}

// settleLocked removes one pending row and commits its outcome while the
// router's lock is still held. Removal and resolution are therefore one atomic
// step: a waiter (or a racing resolver) that observes the row gone knows the
// winning outcome is already buffered in the waiter's done channel. That is what
// turns "the first decision wins" into a guarantee rather than a race (§4.7).
//
// resolve is a non-blocking send on a capacity-1 channel (see waitReverse), so
// calling it under the lock can never block or deadlock the router. It is nil
// only for rows a test registers without a waiter.
func (r *RequestRouter) settleLocked(req *pendingRequest, payload []byte, err error) {
	delete(r.pending, req.RequestID)
	if req.resolve != nil {
		req.resolve(payload, err)
	}
}

// bindSubscription records which control subscription received the request. It
// runs before the frame is queued, so a subscription that is removed concurrently
// still finds the row through FailSubscription instead of leaving it pending
// (§4.7).
func (r *RequestRouter) bindSubscription(req *pendingRequest, subID string) {
	r.mu.Lock()
	req.SubscriptionID = subID
	r.mu.Unlock()
}

// Resolve settles one pending request from a client response. It reports
// whether the request was known, live, and answered by the owner lease that
// received it (§4.7): a response without a lease id, from another lease, for an
// unknown request, or a second response for an already-answered one is ignored
// (never an error). The first answer wins.
//
// Resolve is the epoch-agnostic form; ResolveEpoch additionally enforces the
// epoch binding, ResolveResponse/ResolveResponseEpoch are the transport-facing
// forms that decode a wire response.
func (r *RequestRouter) Resolve(requestID, leaseID string, payload []byte, err error) bool {
	return r.ResolveEpoch(requestID, leaseID, "", payload, err)
}

// ResolveEpoch settles one pending request from a client response and enforces
// the full §4.7 binding: the response must come from the owner lease that
// received the request, and its epoch must match the epoch the request belongs
// to. A non-empty epoch that differs from the recorded one is ignored exactly
// like a cross-lease answer (never an error, and the pending request stays
// put); an empty epoch on either side is not compared, so a transport that
// carries no epoch keeps working.
//
// The row is removed and the outcome committed under the router's lock
// (settleLocked), so when ResolveEpoch reports true the waiter is guaranteed to
// observe this answer — a concurrent cancellation or timeout that lost the race
// reports the answer instead of its own failure (the first decision wins,
// §4.7).
func (r *RequestRouter) ResolveEpoch(requestID, leaseID, epoch string, payload []byte, err error) bool {
	if leaseID == "" {
		// §4.7: the response must come from the same owner lease; an anonymous
		// response can never settle a pending request.
		return false
	}
	r.mu.Lock()
	req, ok := r.pending[requestID]
	if !ok || req.LeaseID != leaseID || (epoch != "" && req.Epoch != "" && epoch != req.Epoch) {
		r.mu.Unlock()
		return false
	}
	r.settleLocked(req, payload, err)
	r.mu.Unlock()
	return true
}

// ResolveResponse settles one pending request from a client's JSON-RPC response
// (§4.7). It is the transport-facing seam P5/P6 call for a socket line or a POST
// /v2/rpc body: the pending-table key is recovered from the "srv-" id, a
// JSON-RPC error becomes a bounded internal failure (1015 → cancelled, anything
// else → rejected) and the lease binding is enforced by ResolveEpoch.
//
// It reports whether a pending request was settled. An unknown, duplicate, late
// or forged response, a response with a non-"srv-" id, and a response from a
// lease that does not own the request are all ignored: the caller answers 204 /
// writes nothing, and pending state never leaks (§4.7, TC-ASK-006).
//
// ResolveResponse skips the epoch leg because it does not carry an epoch; a
// transport that knows the session's current epoch calls ResolveResponseEpoch
// instead.
func (r *RequestRouter) ResolveResponse(leaseID string, resp *hostapi.Response) bool {
	return r.ResolveResponseEpoch(leaseID, "", resp)
}

// ResolveResponseEpoch is ResolveResponse with the §4.7 epoch leg enforced when
// the transport knows the session's current epoch. A non-empty epoch that does
// not match the epoch the request was issued in is ignored exactly like a
// cross-lease answer (the row stays pending).
//
// An empty epoch skips the epoch comparison, as in ResolveEpoch. That is sound
// for a transport that does not track the epoch: a pending row cannot outlive
// an epoch change, because closing or finalizing the session, releasing the
// lease, replacing the subscription and reassembling the session all fail their
// rows, and the lease binding, the server-generated "srv-" id and the session
// ownership still apply on every response.
func (r *RequestRouter) ResolveResponseEpoch(leaseID, epoch string, resp *hostapi.Response) bool {
	if resp == nil || leaseID == "" {
		return false
	}
	var id string
	if err := json.Unmarshal(resp.ID, &id); err != nil {
		return false
	}
	requestID, ok := hostapi.ParseServerRequestID(id)
	if !ok {
		return false
	}
	if resp.Error != nil {
		return r.ResolveEpoch(requestID, leaseID, epoch, nil, clientFailure(resp.Error))
	}
	return r.ResolveEpoch(requestID, leaseID, epoch, resp.Result, nil)
}

// clientFailure maps a client's JSON-RPC error response onto a bounded internal
// failure. The client's message text is deliberately dropped: it is unvalidated
// input that would otherwise reach the model's tool result (§4.7).
func clientFailure(we *hostapi.WireError) error {
	if we != nil && we.Code == hostapi.ErrCodeCancelled {
		return &reverseFailure{reason: "cancelled"}
	}
	return &reverseFailure{reason: "rejected"}
}

// FailRequest fails one pending request by its requestId and reports whether a
// row was removed. It is the timeout/cancellation entry point: a late response
// for the same id is then ignored like any other unknown response (§4.7).
//
// The row is removed and the failure committed under the router's lock
// (settleLocked), so a caller that sees true knows the waiter observes this
// failure, and a caller that sees false knows another path already committed an
// outcome (the first decision wins).
func (r *RequestRouter) FailRequest(requestID, reason string) bool {
	r.mu.Lock()
	req, ok := r.pending[requestID]
	if !ok {
		r.mu.Unlock()
		return false
	}
	r.settleLocked(req, nil, &reverseFailure{reason: reason})
	r.mu.Unlock()
	return true
}

// FailSubscription fails every pending request bound to one control
// subscription and reports how many rows it removed. It is what makes a removed,
// expired, replaced or overflowed subscription fail its requests immediately
// instead of leaving them queued on a stream that will never be read again
// (§4.7, TC-PERM-034).
func (r *RequestRouter) FailSubscription(subID, reason string) int {
	if subID == "" {
		return 0
	}
	return r.failWhere(func(req *pendingRequest) bool { return req.SubscriptionID == subID }, reason)
}

// FailLease fails every pending request of a lease: a released or expired lease
// can never answer again (§4.7).
func (r *RequestRouter) FailLease(leaseID, reason string) {
	r.failWhere(func(req *pendingRequest) bool { return req.LeaseID == leaseID }, reason)
}

// FailSession fails every pending request of one session (cancel, close).
func (r *RequestRouter) FailSession(sessionID, reason string) {
	r.failWhere(func(req *pendingRequest) bool { return req.SessionID == sessionID }, reason)
}

// FailSessionLease fails the pending requests of one lease on one session. It
// is the session.detach scope (§4.3): detaching an observed session fails only
// that lease's requests, so an observer's detach never fails the owner's
// pending request for the same session.
func (r *RequestRouter) FailSessionLease(sessionID, leaseID, reason string) {
	r.failWhere(func(req *pendingRequest) bool {
		return req.SessionID == sessionID && req.LeaseID == leaseID
	}, reason)
}

// FailAll fails every pending request (host shutdown).
func (r *RequestRouter) FailAll(reason string) {
	r.failWhere(func(*pendingRequest) bool { return true }, reason)
}

// failWhere removes and fails every matching request, returning how many. Each
// removal commits its outcome under the router's lock (settleLocked), so no
// waiter can observe its row gone without its failure already buffered.
func (r *RequestRouter) failWhere(match func(*pendingRequest) bool, reason string) int {
	r.mu.Lock()
	failed := 0
	for id, req := range r.pending {
		if match(req) {
			// delete through the row's own key so a mismatch can never leave a
			// stale map entry behind.
			delete(r.pending, id)
			if req.resolve != nil {
				req.resolve(nil, &reverseFailure{reason: reason})
			}
			failed++
		}
	}
	r.mu.Unlock()
	return failed
}

// Pending returns the number of outstanding reverse requests.
func (r *RequestRouter) Pending() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pending)
}

// isPending reports whether requestID still has a pending row. It is called by a
// subscription at dequeue time to skip a queued request frame whose row already
// failed (timeout, cancel, lease release), so the client is never shown a prompt
// the manager gave up on (§4.7).
//
// router.mu is a leaf lock: no code holds it while taking a subscription lock, so
// Subscription.Next may call this after releasing sub.mu without risking a lock
// order cycle.
func (r *RequestRouter) isPending(requestID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.pending[requestID]
	return ok
}

// reverseFailure is a failed reverse request. It reads like a bounded summary of
// the JSON-RPC error the client would have sent; no client-supplied text is ever
// carried (§4.7, §4.9.14).
type reverseFailure struct {
	reason string
	// detail is a server-authored clarification appended to the bounded reason
	// line (for example the expected answer count). It never carries client text.
	detail string
}

func (e *reverseFailure) Error() string {
	base := reverseFailureText(e.reason)
	if e.detail == "" {
		return base
	}
	return base + ": " + e.detail
}

// reverseFailureText maps a failure reason onto the one bounded line that names
// it. An unknown reason falls back to the generic unreachable text, so a new
// reason can never leak free-form text into a tool result.
func reverseFailureText(reason string) string {
	switch reason {
	case "lease-released", "released", "expired":
		return "the control stream is unreachable: the client's lease was released"
	case "shutdown", "closed", "idle-expired":
		return "the session or host is closing"
	case "detached":
		return "the control stream detached"
	case "timeout":
		return "the reverse request timed out"
	case "cancelled":
		return "the reverse request was cancelled"
	case "replaced":
		return "the control stream was replaced by a newer subscription"
	case "overflow":
		return "the control stream overflowed and was removed"
	case "queue-full":
		return "the client's control queue is full"
	case "invalid-response":
		return "the client's response was malformed or incomplete"
	case "rejected":
		return "the client rejected the reverse request"
	case "no-owner":
		return "no client owns this session"
	case "no-control-stream":
		return "the owner has no open control stream"
	}
	return "the control stream is unreachable"
}

// failureReasonOf recovers the bounded reason of an error the router produced.
// Any other error (a test's own, a host sentinel) is reported as "unreachable"
// so its text is never echoed to a model.
func failureReasonOf(err error) string {
	var rf *reverseFailure
	if errors.As(err, &rf) && rf != nil && rf.reason != "" {
		return rf.reason
	}
	return "unreachable"
}

// permissionFailureError builds the Approver's error for a permission request
// the operator did not answer: the bounded reason plus the actionable guidance of
// TC-PERM-022 (shared with agenthost so the two layers cannot drift).
func permissionFailureError(reason string) error {
	return fmt.Errorf("%s — %s", reverseFailureText(reason), agenthost.PermissionGuidanceText)
}

// contextFailureReason maps a cancelled/deadlined caller context onto a
// reverse-failure reason.
func contextFailureReason(ctx context.Context) string {
	if ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "timeout"
	}
	return "cancelled"
}

// ---------- Approver / Prompter ----------

// approver is the manager's Approver implementation (§3.3 item 3, §4.7): it
// routes a side_effect tool's approval request to the owner lease's control
// stream as one permission.request and fails closed whenever that stream is not
// reachable.
type approver struct {
	m         *Manager
	sessionID string
	// owner returns the current owner lease of the session, or nil.
	owner func() *Lease
}

// ApproveTool routes the request to the owner's control stream and waits for the
// operator's decision. Without an owner lease and a delivery hook the request
// fails closed at once — it never waits for a client that cannot be reached
// (§4.7).
func (a *approver) ApproveTool(ctx context.Context, req agenthost.PermissionRequest) (agenthost.PermissionDecision, error) {
	if l := a.ownerOrNil(); l != nil && a.m.router.hasDelivery() {
		return a.m.approveViaRouter(ctx, l, a.sessionID, req)
	}
	return agenthost.PermissionDecision{Allow: false}, permissionFailureError("no-owner")
}

// ownerOrNil resolves the session's owner lease at call time.
func (a *approver) ownerOrNil() *Lease {
	if a.owner == nil {
		return nil
	}
	l := a.owner()
	if l == nil {
		return nil
	}
	return l
}

// prompter is the manager's Prompter implementation (§4.7): it routes the
// question tool's ask to the owner lease's control stream and returns an error
// (which the tool turns into an error result) whenever the ask cannot be
// answered.
type prompter struct {
	m         *Manager
	sessionID string
	// owner returns the current owner lease of the session, or nil.
	owner func() *Lease
}

// Ask routes the ask to the owner's control stream. Without an owner lease and a
// delivery hook it errors at once; a prompter built without an owner fails closed
// instead of panicking.
func (p *prompter) Ask(ctx context.Context, req agentcore.AskRequest) (agentcore.AskResponse, error) {
	if l := p.ownerOrNil(); l != nil && p.m.router.hasDelivery() {
		return p.m.askViaRouter(ctx, l, p.sessionID, req)
	}
	return agentcore.AskResponse{}, &reverseFailure{reason: "no-owner"}
}

// ownerOrNil resolves the session's owner lease at call time, matching the
// approver's guard so a nil owner function fails closed instead of panicking.
func (p *prompter) ownerOrNil() *Lease {
	if p.owner == nil {
		return nil
	}
	return p.owner()
}

// ---------- delivery ----------

// reverseMethod maps a pending request kind onto its wire method name.
func reverseMethod(kind string) string {
	switch kind {
	case reverseKindAsk:
		return hostapi.MethodAskRequest
	case reverseKindPermission:
		return hostapi.MethodPermissionRequest
	}
	return ""
}

// reverseRequestFrame builds the server→client JSON-RPC request frame for one
// pending request. The id is the JSON string "srv-"+requestId (§4.7).
func reverseRequestFrame(req *pendingRequest, method string) (*hostapi.Request, error) {
	idJSON, err := json.Marshal(hostapi.ServerRequestID(req.RequestID))
	if err != nil {
		return nil, err
	}
	return &hostapi.Request{
		JSONRPC: hostapi.JSONRPCVersion,
		ID:      idJSON,
		Method:  method,
		Params:  json.RawMessage(req.Payload),
	}, nil
}

// deliverReverseRequest is the router's delivery hook (installed by New): it
// hands one pending request to the owner lease's control subscription as an
// unsequenced control frame (§4.7).
//
// The request is refused — with a bounded reason on req.deliveryErr and a
// diagnostic for the bounded-queue case — when the session is gone or closing,
// the owner lease changed, the epoch no longer matches, the owner has no live
// owner-role control subscription (an observer subscription never receives a
// reverse request, TC-PERM-012), or the control queue cannot take the frame
// without evicting what is already queued (TC-PERM-034). register then drops the
// row, so the waiter fails closed at once.
func (m *Manager) deliverReverseRequest(req *pendingRequest) bool {
	s := m.session(req.SessionID)
	if s == nil {
		req.deliveryErr = &reverseFailure{reason: "closed"}
		return false
	}
	if s.isClosing() {
		req.deliveryErr = &reverseFailure{reason: "closed"}
		return false
	}
	if req.LeaseID == "" || s.OwnerLease() != req.LeaseID {
		req.deliveryErr = &reverseFailure{reason: "no-owner"}
		return false
	}
	if req.Epoch != "" && req.Epoch != s.Epoch() {
		req.deliveryErr = &reverseFailure{reason: "unreachable"}
		return false
	}
	sub, ok := s.hub.ownerControlSub(req.LeaseID)
	if !ok {
		req.deliveryErr = &reverseFailure{reason: "no-control-stream"}
		return false
	}
	method := reverseMethod(req.Kind)
	if method == "" {
		req.deliveryErr = &reverseFailure{reason: "rejected"}
		return false
	}
	frame, err := reverseRequestFrame(req, method)
	if err != nil {
		req.deliveryErr = &reverseFailure{reason: "rejected"}
		return false
	}
	// Bind before queueing: a subscription that is removed between the lookup
	// and the enqueue is then still found by FailSubscription, so the row cannot
	// outlive the stream that was supposed to answer it (§4.7).
	m.router.bindSubscription(req, sub.ID())
	if !sub.enqueueRequest(OutFrame{Request: frame}) {
		if sub.Closed() {
			req.deliveryErr = &reverseFailure{reason: "closed"}
			return false
		}
		req.deliveryErr = &reverseFailure{reason: "queue-full"}
		// Only the bounded facts go to diagnostics: no tool arguments, no paths,
		// no token, no client text (§4.9.14).
		m.cfg.Diagf("hostmanager: reverse request rejected: control queue full (session %s, kind %s)",
			req.SessionID, req.Kind)
		return false
	}
	return true
}

// ---------- permission ----------

// approveViaRouter delivers one permission.request and waits for the operator's
// answer. Every failure path is fail-closed and returns a readable, bounded error
// (§4.7):
//
//   - an already-cancelled caller context fails immediately without registering;
//   - an undeliverable request (no owner, no control stream, queue full, lease
//     released, closing) fails without waiting;
//   - the configured timeout (§4.7 timeoutMs) is applied locally through
//     Config.Clock and fails the row as "timeout";
//   - the caller's context (agenthost's derived timeout, or a cancelled run)
//     fails the row and returns at once.
//
// An operator deny returns {Allow:false} with no error (agenthost reports
// "permission denied by the operator"); every other failure returns an error
// carrying the actionable guidance of TC-PERM-022.
func (m *Manager) approveViaRouter(ctx context.Context, l *Lease, sessionID string, req agenthost.PermissionRequest) (agenthost.PermissionDecision, error) {
	deny := agenthost.PermissionDecision{Allow: false}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return deny, permissionFailureError(contextFailureReason(ctx))
	}
	s := m.session(sessionID)
	if s == nil || l == nil {
		return deny, permissionFailureError("closed")
	}

	timeoutMs := m.cfg.permissionTimeoutMs()
	requestID := newID(reverseRequestIDBytes)
	cwd := req.Cwd
	if eff := s.currentCwd(); eff != "" {
		cwd = eff
	}
	params, err := json.Marshal(hostapi.WirePermissionRequest{
		SessionID: sessionID,
		RequestID: requestID,
		CallID:    req.CallID,
		ToolName:  req.ToolName,
		Summary:   req.InputPreview,
		Cwd:       cwd,
		TimeoutMs: timeoutMs,
	})
	if err != nil {
		return deny, permissionFailureError("rejected")
	}

	out, err := m.waitReverse(ctx, &pendingRequest{
		RequestID: requestID,
		SessionID: sessionID,
		LeaseID:   l.ID,
		Epoch:     s.Epoch(),
		Kind:      reverseKindPermission,
		Payload:   params,
	}, timeoutMs)
	if err != nil {
		return deny, permissionFailureError(failureReasonOf(err))
	}
	dec, derr := decodePermissionResponse(out.payload)
	if derr != nil {
		// A malformed response is a permission failure the operator did not
		// cause, so it carries the same TC-PERM-022 guidance as every other
		// non-operator-deny failure.
		return deny, permissionFailureError(failureReasonOf(derr))
	}
	return dec, nil
}

// decodePermissionResponse turns the operator's permission result into a
// PermissionDecision (§4.7). The wait already turned every transport, timeout
// and cancellation failure into an error, so only the payload can be malformed
// here:
//
//   - {"allow":false,...} → {Allow:false} with no error: the operator said no;
//   - {"allow":true,"always":false} → {Allow:true};
//   - {"allow":true,"always":true} → {Allow:true,Always:true}, which agenthost
//     turns into its session-level alwaysApproved — the manager never writes
//     trust.json, so another session (or a later one) still asks;
//   - {"allow":false,"always":true} → a plain deny (Allow:false, Always:false);
//   - malformed JSON, an empty/null result or a missing `allow` → fail-closed
//     deny with "invalid-response" (approveViaRouter adds the guidance).
func decodePermissionResponse(payload []byte) (agenthost.PermissionDecision, error) {
	deny := agenthost.PermissionDecision{Allow: false}
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return deny, &reverseFailure{reason: "invalid-response"}
	}
	// Pointer fields distinguish a present boolean from a missing one: `{}` and
	// `{"always":true}` must not read as a deny.
	var probe struct {
		Allow  *bool `json:"allow"`
		Always *bool `json:"always"`
	}
	if jerr := json.Unmarshal(trimmed, &probe); jerr != nil || probe.Allow == nil {
		return deny, &reverseFailure{reason: "invalid-response"}
	}
	if !*probe.Allow {
		// "always":true with "allow":false is a plain deny (§4.7).
		return agenthost.PermissionDecision{Allow: false}, nil
	}
	return agenthost.PermissionDecision{
		Allow:  true,
		Always: probe.Always != nil && *probe.Always,
	}, nil
}

// ---------- ask ----------

// askViaRouter delivers one ask.request and waits for the operator's answers.
// Timeout, cancellation and every control-stream failure are errors, so the
// question tool ends with an error result and the run is never blocked (§4.7).
//
// agenthost installs Prompter.Ask with agentcore.WithAskUser and does not wrap it
// in a timeout, so the manager applies Config.AskTimeout itself.
func (m *Manager) askViaRouter(ctx context.Context, l *Lease, sessionID string, req agentcore.AskRequest) (agentcore.AskResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return agentcore.AskResponse{}, &reverseFailure{reason: contextFailureReason(ctx)}
	}
	s := m.session(sessionID)
	if s == nil || l == nil {
		return agentcore.AskResponse{}, &reverseFailure{reason: "closed"}
	}

	timeoutMs := m.cfg.askTimeoutMs()
	requestID := newID(reverseRequestIDBytes)
	wire := hostwire.ToWireAskRequest(req)
	wire.SessionID = sessionID
	wire.RequestID = requestID
	wire.TimeoutMs = timeoutMs
	params, err := json.Marshal(wire)
	if err != nil {
		return agentcore.AskResponse{}, &reverseFailure{reason: "rejected"}
	}

	out, err := m.waitReverse(ctx, &pendingRequest{
		RequestID: requestID,
		SessionID: sessionID,
		LeaseID:   l.ID,
		Epoch:     s.Epoch(),
		Kind:      reverseKindAsk,
		Payload:   params,
	}, timeoutMs)
	if err != nil {
		return agentcore.AskResponse{}, &reverseFailure{reason: failureReasonOf(err)}
	}
	return decodeAskResponse(out.payload, len(req.Questions))
}

// decodeAskResponse validates the operator's ask result and converts it into
// agentcore answers aligned by index (§4.7, TC-ASK-009). The wait already turned
// every transport, timeout and cancellation failure into an error, so only the
// payload is validated here:
//
// Validation is strict and never truncates or pads:
//
//   - `answers` must be present and a JSON array (not null, not missing);
//   - its length must equal the number of questions that were asked;
//   - every answer must carry `selected` (a JSON array, not null/missing) and
//     `text` (a JSON string, not null/missing); unknown extra fields are ignored
//     and a wrong JSON type is an error.
//
// The errors are bounded and readable: they become the question tool's error
// result, so they name what was wrong and never echo the client's payload.
func decodeAskResponse(payload []byte, questions int) (agentcore.AskResponse, error) {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return agentcore.AskResponse{}, &reverseFailure{reason: "invalid-response"}
	}
	// Pointer fields distinguish a present-but-null value from a missing one:
	// `"selected":null` and an absent `selected` are both errors.
	type answerProbe struct {
		Selected *[]string `json:"selected"`
		Text     *string   `json:"text"`
	}
	var probe struct {
		Answers *[]answerProbe `json:"answers"`
	}
	if jerr := json.Unmarshal(trimmed, &probe); jerr != nil {
		return agentcore.AskResponse{}, &reverseFailure{reason: "invalid-response"}
	}
	if probe.Answers == nil {
		return agentcore.AskResponse{}, &reverseFailure{reason: "invalid-response", detail: "answers is required and must be an array"}
	}
	answers := *probe.Answers
	if len(answers) != questions {
		return agentcore.AskResponse{}, &reverseFailure{
			reason: "invalid-response",
			detail: fmt.Sprintf("expected %d answers, got %d", questions, len(answers)),
		}
	}
	wire := hostapi.WireAskResponse{Answers: make([]hostapi.WireAskAnswer, 0, len(answers))}
	for _, a := range answers {
		if a.Selected == nil || a.Text == nil {
			return agentcore.AskResponse{}, &reverseFailure{
				reason: "invalid-response",
				detail: "every answer needs a selected array and a text string",
			}
		}
		wire.Answers = append(wire.Answers, hostapi.WireAskAnswer{
			Selected: cloneStrings(*a.Selected),
			Text:     *a.Text,
		})
	}
	return hostwire.FromWireAskResponse(wire), nil
}

// ---------- shared wait ----------

// reverseOutcome is what a pending request resolves to: the client's result
// payload, or the failure that ended the wait.
type reverseOutcome struct {
	payload []byte
	err     error
}

// result turns a buffered outcome into the wait result: the payload on success,
// or the failure that ended the wait.
func (o reverseOutcome) result() (reverseOutcome, error) {
	if o.err != nil {
		return reverseOutcome{}, o.err
	}
	return o, nil
}

// waitReverse registers one pending request, arms its clock-driven timeout, and
// waits for the answer, the timeout, or the caller's context.
//
// It returns the outcome or the failure that ended the wait. The timer is always
// stopped (a stray timer would keep firing against a dead request under a fake
// clock).
//
// "The first decision wins" (§4.7) is a guarantee here, not a best effort: every
// path that removes the row commits its outcome through
// RequestRouter.settleLocked while the router's lock is still held, so by the
// time the waiter observes the outcome of its own FailRequest (or that register
// refused delivery) the winning outcome is already buffered in done. The waiter
// therefore reads done rather than guessing with a non-blocking check. That
// covers the answer-vs-cancel race (ResolveEpoch/ResolveResponse against this
// function's ctx.Done branch) and both timeout races (the timer's FailRequest
// against an answer or a cancel): whichever path removed the row first decides,
// and the other reports it.
func (m *Manager) waitReverse(ctx context.Context, req *pendingRequest, timeoutMs int) (reverseOutcome, error) {
	done := make(chan reverseOutcome, 1)
	req.CreatedAt = m.cfg.Clock.Now()
	req.resolve = func(payload []byte, err error) {
		// Buffered with capacity 1 and non-blocking: the row may be settled
		// after the waiter has already given up (a late answer, a timeout that
		// raced a cancel), and a resolver must never block the router. This is
		// what makes it safe to call resolve under the router's lock.
		select {
		case done <- reverseOutcome{payload: payload, err: err}:
		default:
		}
	}
	timeout := time.Duration(timeoutMs) * time.Millisecond
	if timeout > 0 {
		req.Deadline = req.CreatedAt.Add(timeout)
	}
	if !m.router.register(req) {
		// register committed the delivery failure as the row's outcome (or
		// another path removed the row first and committed its own), so the
		// deciding outcome is already buffered in done.
		return (<-done).result()
	}
	if timeout > 0 {
		timer := m.cfg.Clock.AfterFunc(timeout, func() {
			defer recoverGoroutine("reverse-timeout", req.SessionID)
			m.router.FailRequest(req.RequestID, "timeout")
		})
		defer timer.Stop()
	}
	select {
	case out := <-done:
		return out.result()
	case <-ctx.Done():
		// FailRequest commits the cancellation failure when this waiter still
		// owns the row. If an answer (or the timeout) removed it first, that
		// path already committed its outcome under the lock, so done is
		// populated and the first decision wins (§4.7).
		m.router.FailRequest(req.RequestID, contextFailureReason(ctx))
		return (<-done).result()
	}
}
