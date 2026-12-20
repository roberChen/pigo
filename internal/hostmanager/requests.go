// This file implements the reverse-request seam (spec-host-standard-interface
// §3.3 item 3, §4.7, §8 P3/P4).
//
// P3 ships the fail-closed half: the pending table, the per-subscription control
// queue accounting and an Approver/Prompter pair that refuse instead of waiting
// forever. P4 fills in delivery (the subscription's control queue plus the
// socket/SSE writer); the table below is already keyed and scoped the way §4.7
// requires, so P4 changes the delivery side only.
//
// Fail-closed rules that hold from P3 on:
//
//   - no reachable control stream, an unreachable (detached) subscription, a
//     released lease, an expired timeout or a cancelled run all deny a
//     permission and error an ask (§4.7);
//   - a response is only accepted from the owner lease that received the request
//     (the caller passes its lease id);
//   - nothing here writes to the wire: pending state never leaks to another
//     client.
package hostmanager

import (
	"context"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// Reverse request kinds.
const (
	reverseKindAsk        = "ask"
	reverseKindPermission = "permission"
)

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
	// CreatedAt / Deadline bound the wait. Deadline is the zero time when the
	// configured timeout was negative ("no timeout").
	CreatedAt time.Time
	Deadline  time.Time
	// DeliveredAt records when the request was handed to a live stream, so a
	// reconnect re-sends only undelivered requests (§4.7).
	DeliveredAt time.Time

	resolve func(resp []byte, err error)
}

// RequestRouter owns the pending reverse-request table. P3 uses it to fail
// pending requests on lease release and session close; P4 delivers them.
type RequestRouter struct {
	mu      sync.Mutex
	pending map[string]*pendingRequest
	// deliver hands one request to the owner's control stream. P3 leaves it nil:
	// no control stream is wired yet, so a request fails at once. P4 sets it.
	deliver func(req *pendingRequest) bool
	clock   Clock
}

// newRequestRouter builds the table with the wall clock.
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

// SetDelivery installs the P4 delivery hook. It reports whether the request was
// handed to a live control stream; false fails the request immediately.
func (r *RequestRouter) SetDelivery(fn func(req *pendingRequest) bool) {
	r.mu.Lock()
	r.deliver = fn
	r.mu.Unlock()
}

// hasDelivery reports whether a delivery hook is installed. The P3 approve/ask
// seams read it instead of touching the hook field directly, so installing the
// P4 hook can never race with a permission check.
func (r *RequestRouter) hasDelivery() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.deliver != nil
}

// register adds one pending request and attempts delivery. A request that could
// not be handed to a control stream is removed from the table again, so it never
// lingers as a pending row nothing will ever answer or fail (§4.7).
func (r *RequestRouter) register(req *pendingRequest) bool {
	r.mu.Lock()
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
			delete(r.pending, req.RequestID)
		}
	}
	r.mu.Unlock()
	return delivered
}

// Resolve settles one pending request from a client response. It reports
// whether the request was known, live, and answered by the owner lease that
// received it (§4.7): a response without a lease id, from another lease, for an
// unknown request, or a second response for an already-answered one is ignored
// (never an error). The first answer wins.
//
// Resolve is the epoch-agnostic form kept for the P3 callers that carry no
// epoch; ResolveEpoch is the §4.7 form and additionally enforces the epoch
// binding.
func (r *RequestRouter) Resolve(requestID, leaseID string, payload []byte, err error) bool {
	return r.ResolveEpoch(requestID, leaseID, "", payload, err)
}

// ResolveEpoch settles one pending request from a client response and enforces
// the full §4.7 binding: the response must come from the owner lease that
// received the request, and its epoch must match the epoch the request belongs
// to. A non-empty epoch that differs from the recorded one is ignored exactly
// like a cross-lease answer (never an error, and the pending request stays
// put); an empty epoch on either side is not compared, so a pending row
// recorded without an epoch (P3) and a legacy Resolve caller keep working.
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
	delete(r.pending, requestID)
	r.mu.Unlock()
	req.resolve(payload, err)
	return true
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

// failWhere removes and fails every matching request.
func (r *RequestRouter) failWhere(match func(*pendingRequest) bool, reason string) {
	r.mu.Lock()
	var failed []*pendingRequest
	for id, req := range r.pending {
		if match(req) {
			delete(r.pending, id)
			failed = append(failed, req)
		}
	}
	r.mu.Unlock()
	for _, req := range failed {
		req.resolve(nil, &reverseFailure{reason: reason})
	}
}

// Pending returns the number of outstanding reverse requests.
func (r *RequestRouter) Pending() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pending)
}

// reverseFailure is a failed reverse request. It reads like the JSON-RPC error
// the client would have sent.
type reverseFailure struct{ reason string }

func (e *reverseFailure) Error() string {
	switch e.reason {
	case "lease-released", "released", "expired":
		return "the control stream is unreachable: the client's lease was released"
	case "shutdown", "closed", "idle-expired":
		return "the session or host is closing"
	case "detached":
		return "the control stream detached"
	case "timeout":
		return "the reverse request timed out"
	default:
		return "the control stream is unreachable"
	}
}

// ---------- fail-closed seams ----------

// approver is the manager's Approver implementation. In P3 it denies any request
// it is asked about (fail-closed): a side-effect tool in an untrusted session
// can only run when the session or the directory is trusted, which the permission
// gate decides before consulting the Approver.
//
// P4 replaces the body with a permission.request routed to the owner lease; the
// type and the fail-closed default stay.
type approver struct {
	m         *Manager
	sessionID string
	// owner returns the current owner lease of the session, or nil.
	owner func() *Lease
}

// ApproveTool denies. See the type comment: P4 delivers the request, P3 cannot.
func (a *approver) ApproveTool(ctx context.Context, req agenthost.PermissionRequest) (agenthost.PermissionDecision, error) {
	if l := a.ownerOrNil(); l != nil && a.m.router.hasDelivery() {
		return a.m.approveViaRouter(ctx, l, a.sessionID, req)
	}
	return agenthost.PermissionDecision{Allow: false}, nil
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

// prompter is the manager's Prompter implementation: a fail-closed Ask that
// returns an error (the question tool turns it into an error tool result).
type prompter struct {
	m         *Manager
	sessionID string
	owner     func() *Lease
}

// Ask errors. See approver for the P3/P4 split.
func (p *prompter) Ask(ctx context.Context, req agentcore.AskRequest) (agentcore.AskResponse, error) {
	if l := p.owner(); l != nil && p.m.router.hasDelivery() {
		return p.m.askViaRouter(ctx, l, p.sessionID, req)
	}
	return agentcore.AskResponse{}, &reverseFailure{reason: "unreachable"}
}

// approveViaRouter is the P4 delivery path for one permission request. The
// request's deadline comes from the server's configured timeout (0 means the
// protocol default, negative means no timeout) and is sent to the client as
// timeoutMs (§4.7).
//
// P3 installs no delivery hook, so this is never reached (ApproveTool only calls
// it when router.hasDelivery() reports a hook); the body is the seam P4 fills
// in: encode the WirePermissionRequest, register the pending request with its
// deadline, then wait for Resolve or ctx. Until then it answers fail-closed.
func (m *Manager) approveViaRouter(ctx context.Context, l *Lease, sessionID string, req agenthost.PermissionRequest) (agenthost.PermissionDecision, error) {
	return agenthost.PermissionDecision{Allow: false}, &reverseFailure{reason: "unreachable"}
}

// askViaRouter is the P4 delivery path for one ask request. Same seam as
// approveViaRouter, with the ask timeout and the answers-length validation.
func (m *Manager) askViaRouter(ctx context.Context, l *Lease, sessionID string, req agentcore.AskRequest) (agentcore.AskResponse, error) {
	return agentcore.AskResponse{}, &reverseFailure{reason: "unreachable"}
}
