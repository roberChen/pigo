// This file implements the SSE event-ticket registry, the removed-subscription
// tombstones and the ticket-driven stream authorization of the HTTP binding
// (spec-host-standard-interface §4.3 host.issueEventTicket, §5.2, §5.4,
// TC-HTTP-009/TC-HTTP-010/TC-HTTP-026).
//
// A ticket is an opaque, short-lived credential that only opens one SSE stream
// (GET /v2/events?subscription=<id>); it is never accepted by /v2/rpc. The
// manager issues it for an authenticated HTTP lease, bound to the
// (lease, session, subscription, role) tuple of a live subscription, and the
// HTTP transport (internal/hosthttp, P6b) validates it here. The sentinel errors
// below are the frozen HTTP status mapping:
//
//	ErrTicketInvalid       → 401: unknown, expired (clock now > ExpiresAt) or
//	                         revoked ticket.
//	ErrStreamScopeMismatch → 403: valid credential, but not authorized for the
//	                         requested subscription (session/subscription/role
//	                         mismatch, including an unknown subscription — the
//	                         answer never reveals whether the id exists).
//	ErrStreamGone          → 410: the scope matched, but the subscription is
//	                         gone (removed, first-open window expired, reconnect
//	                         grace exhausted).
//
// Ticket values are 256 bits of crypto/rand output (≥ the 128-bit minimum of
// §5.2). They are never logged, never put into an error message and never appear
// in host.status, GET /v2/host or hello.
package hostmanager

import (
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
)

var (
	// ErrStreamScopeMismatch maps to HTTP 403: the credential is valid, but it
	// does not authorize the requested subscription (session, subscription or
	// role mismatch). An unknown subscription id answers this too, so a caller
	// can never probe for the existence of another client's subscription.
	ErrStreamScopeMismatch = errors.New("hostmanager: stream scope mismatch")
	// ErrStreamGone maps to HTTP 410: the scope matched, but the subscription
	// was removed (first-open window expired, reconnect grace exhausted,
	// overflow, detach, replacement or lease release).
	ErrStreamGone = errors.New("hostmanager: subscription is gone")
	// ErrTicketInvalid maps to HTTP 401: the ticket is unknown, expired or
	// revoked, or the lease it was bound to is no longer live.
	ErrTicketInvalid = errors.New("hostmanager: event ticket is invalid")
)

// Ticket-store bounds (§5.2, "bounded table"). The ticket table is pruned of
// expired rows on every issue/validate/sweep and evicts the oldest rows once it
// is full; the tombstone table remembers removed subscription ids for one ticket
// lifetime so the 410-vs-403 split can still be made after the hub forgot the
// subscription.
const (
	eventTicketTableCap      = 8192
	subscriptionTombstoneCap = 4096
	// eventTicketIDBytes is the ticket entropy: 32 bytes = 256 bits.
	eventTicketIDBytes = 32
)

// EventTicketBinding is the access binding recorded on one issued SSE ticket:
// the HTTP lease that obtained it, the session and subscription it may open and
// the role the subscription was created with (§4.3). Role is always the
// subscription's role, never client input.
type EventTicketBinding struct {
	LeaseID        string
	SessionID      string
	SubscriptionID string
	Role           string
	ExpiresAt      time.Time
}

// eventTicketStore is the manager's ticket and tombstone table. Its mutex is a
// leaf: no other lock is ever acquired while it is held, and none of its methods
// call back into the manager, a session, a hub or a subscription. That is what
// lets it be touched from anywhere (including under hub.mu at a removal site)
// without forming a lock-order cycle.
type eventTicketStore struct {
	mu      sync.Mutex
	tickets map[string]EventTicketBinding
	order   []string // ticket values in issue order (oldest first)
	max     int

	// removed remembers subscription ids that left the hub, with the time they
	// were removed. A tombstone is retained for one ticket lifetime (the longest
	// a ticket for it could still be valid) and the table is bounded.
	removed    map[string]time.Time
	removedOrd []string
	removedMax int
	retention  time.Duration
}

// newEventTicketStore builds the bounded ticket/tombstone tables. retention is
// the configured maximum ticket lifetime.
func newEventTicketStore(retention time.Duration) eventTicketStore {
	return eventTicketStore{
		tickets:    make(map[string]EventTicketBinding),
		max:        eventTicketTableCap,
		removed:    make(map[string]time.Time),
		removedMax: subscriptionTombstoneCap,
		retention:  retention,
	}
}

// add stores one issued ticket, pruning expired rows first and evicting the
// oldest row when the table is full.
func (s *eventTicketStore) add(ticket string, binding EventTicketBinding, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	for len(s.tickets) >= s.max && len(s.order) > 0 {
		oldest := s.order[0]
		s.order = s.order[1:]
		delete(s.tickets, oldest)
	}
	s.tickets[ticket] = binding
	s.order = append(s.order, ticket)
}

// lookup returns the binding of a valid (known and unexpired) ticket. An expired
// row is dropped on the spot.
func (s *eventTicketStore) lookup(ticket string, now time.Time) (EventTicketBinding, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	binding, ok := s.tickets[ticket]
	if !ok {
		return EventTicketBinding{}, false
	}
	if now.After(binding.ExpiresAt) {
		delete(s.tickets, ticket)
		return EventTicketBinding{}, false
	}
	return binding, true
}

// revoke deletes every ticket whose binding matches.
func (s *eventTicketStore) revoke(match func(EventTicketBinding) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ticket, binding := range s.tickets {
		if match(binding) {
			delete(s.tickets, ticket)
		}
	}
}

// clear drops every ticket and every tombstone (host shutdown).
func (s *eventTicketStore) clear() {
	s.mu.Lock()
	s.tickets = make(map[string]EventTicketBinding)
	s.order = nil
	s.removed = make(map[string]time.Time)
	s.removedOrd = nil
	s.mu.Unlock()
}

// recordRemoved remembers that subscription id left the hub. The first removal
// time wins so a repeated record cannot extend the tombstone's life.
func (s *eventTicketStore) recordRemoved(id string, now time.Time) {
	if id == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.removed[id]; ok {
		return
	}
	s.removed[id] = now
	s.removedOrd = append(s.removedOrd, id)
	for len(s.removed) > s.removedMax && len(s.removedOrd) > 0 {
		oldest := s.removedOrd[0]
		s.removedOrd = s.removedOrd[1:]
		delete(s.removed, oldest)
	}
}

// wasRemoved reports whether id is still inside the tombstone retention window.
// An expired tombstone is dropped on the spot: past the retention it is
// indistinguishable from an id that never existed (403, no existence leak).
func (s *eventTicketStore) wasRemoved(id string, now time.Time) bool {
	if id == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	at, ok := s.removed[id]
	if !ok {
		return false
	}
	if s.retention > 0 && now.Sub(at) > s.retention {
		delete(s.removed, id)
		return false
	}
	return true
}

// sweep prunes expired tickets and stale tombstones.
func (s *eventTicketStore) sweep(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
}

// pruneLocked drops expired rows and trims both tables to their bounds. The
// caller holds s.mu.
func (s *eventTicketStore) pruneLocked(now time.Time) {
	if len(s.tickets) > 0 {
		kept := s.order[:0]
		for _, ticket := range s.order {
			binding, ok := s.tickets[ticket]
			if !ok {
				continue
			}
			if now.After(binding.ExpiresAt) {
				delete(s.tickets, ticket)
				continue
			}
			kept = append(kept, ticket)
		}
		s.order = kept
		for len(s.tickets) > s.max && len(s.order) > 0 {
			oldest := s.order[0]
			s.order = s.order[1:]
			delete(s.tickets, oldest)
		}
	}
	if len(s.removed) > 0 {
		kept := s.removedOrd[:0]
		for _, id := range s.removedOrd {
			at, ok := s.removed[id]
			if !ok {
				continue
			}
			if s.retention > 0 && now.Sub(at) > s.retention {
				delete(s.removed, id)
				continue
			}
			kept = append(kept, id)
		}
		s.removedOrd = kept
		for len(s.removed) > s.removedMax && len(s.removedOrd) > 0 {
			oldest := s.removedOrd[0]
			s.removedOrd = s.removedOrd[1:]
			delete(s.removed, oldest)
		}
	}
}

// ticketCount is the number of stored tickets (tests and diagnostics).
func (s *eventTicketStore) ticketCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.tickets)
}

// tombstoneCount is the number of remembered removed subscription ids (tests and
// diagnostics).
func (s *eventTicketStore) tombstoneCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.removed)
}

// ---------- manager ticket API ----------

// resolveEventTicketTTL resolves the requested ttlMs into the effective ticket
// lifetime (§5.2): an omitted or non-positive request means the protocol default
// (10m) clamped to the configured maximum; a larger request is clamped to the
// configured maximum.
func (m *Manager) resolveEventTicketTTL(ttlMs int) time.Duration {
	max := m.cfg.EventTicketTTL
	if max <= 0 {
		max = defaultEventTicketTTL
	}
	def := defaultEventTicketTTL
	if def > max {
		def = max
	}
	if ttlMs <= 0 {
		return def
	}
	// Compare in milliseconds before multiplying so a huge ttlMs can neither
	// overflow a time.Duration nor escape the clamp.
	if int64(ttlMs) > int64(max/time.Millisecond) {
		return max
	}
	if d := time.Duration(ttlMs) * time.Millisecond; d > 0 {
		return d
	}
	return def
}

// issueEventTicket mints one ticket bound to (lease, session, subscription,
// role). The caller has already validated that the subscription is live and
// belongs to the lease.
func (m *Manager) issueEventTicket(leaseID, sessionID, subscriptionID, role string, ttlMs int) hostapi.WireEventTicket {
	now := m.cfg.Clock.Now()
	expiresAt := now.Add(m.resolveEventTicketTTL(ttlMs)).UTC()
	ticket := newID(eventTicketIDBytes)
	binding := EventTicketBinding{
		LeaseID:        leaseID,
		SessionID:      sessionID,
		SubscriptionID: subscriptionID,
		Role:           role,
		ExpiresAt:      expiresAt,
	}
	m.tickets.add(ticket, binding, now)
	return hostapi.WireEventTicket{
		Ticket:         ticket,
		ExpiresAt:      expiresAt,
		SessionID:      sessionID,
		SubscriptionID: subscriptionID,
		Role:           role,
	}
}

// revokeLeaseTickets invalidates every ticket bound to a lease (lease release or
// expiry, §5.2).
func (m *Manager) revokeLeaseTickets(leaseID string) {
	if leaseID == "" {
		return
	}
	m.tickets.revoke(func(b EventTicketBinding) bool { return b.LeaseID == leaseID })
}

// revokeSessionTickets invalidates every ticket bound to a session (session
// close/finalize, §5.2).
func (m *Manager) revokeSessionTickets(sessionID string) {
	if sessionID == "" {
		return
	}
	m.tickets.revoke(func(b EventTicketBinding) bool { return b.SessionID == sessionID })
}

// revokeSubscriptionTickets invalidates every ticket bound to a subscription
// (subscription replacement, §5.2). Removal for any other reason deliberately
// does NOT revoke: those tickets must keep answering 410 (ErrStreamGone) rather
// than 401 (ErrTicketInvalid).
func (m *Manager) revokeSubscriptionTickets(subscriptionID string) {
	if subscriptionID == "" {
		return
	}
	m.tickets.revoke(func(b EventTicketBinding) bool { return b.SubscriptionID == subscriptionID })
}

// clearEventTickets drops every ticket and every tombstone (host shutdown).
func (m *Manager) clearEventTickets() { m.tickets.clear() }

// recordSubscriptionRemoved records a tombstone for a subscription leaving the
// hub, so a later GET /v2/events for it answers 410 instead of 403.
func (m *Manager) recordSubscriptionRemoved(id string) {
	if id == "" {
		return
	}
	m.tickets.recordRemoved(id, m.cfg.Clock.Now())
}

// subscriptionRemoved reports whether id is in the tombstone table.
func (m *Manager) subscriptionRemoved(id string) bool {
	return m.tickets.wasRemoved(id, m.cfg.Clock.Now())
}

// SubscriptionRemoved reports whether the subscription id was removed recently
// enough to answer 410 Gone (the tombstone window is one ticket lifetime).
func (m *Manager) SubscriptionRemoved(id string) bool { return m.subscriptionRemoved(id) }

// sweepEventTickets prunes expired tickets and stale tombstones. It runs from
// the manager's periodic sweep.
func (m *Manager) sweepEventTickets() { m.tickets.sweep(m.cfg.Clock.Now()) }

// ValidateEventTicket verifies a ticket for GET /v2/events?subscription=<id> and
// returns the binding it was issued with.
//
// The checks run in the order the HTTP status codes are frozen (§5.2,
// TC-HTTP-009):
//
//  1. An empty, unknown, expired (clock now > ExpiresAt) or revoked ticket is
//     ErrTicketInvalid (401).
//  2. A subscription id that differs from the ticket's binding — including an
//     unknown one — is ErrStreamScopeMismatch (403); the answer never reveals
//     whether a subscription exists.
//  3. A binding whose lease is no longer live (released or lapsed; covering a
//     lease that escaped explicit revocation) is ErrTicketInvalid (401).
//  4. The matching subscription is looked up live: absent or closed is
//     ErrStreamGone (410) — it was removed, its first-open window expired or its
//     reconnect grace ran out. A live subscription whose session, role or owner
//     lease differs from the binding is ErrStreamScopeMismatch (403).
//
// On success the binding is returned; the caller must not log the ticket value.
func (m *Manager) ValidateEventTicket(ticket, subscriptionID string) (EventTicketBinding, error) {
	if ticket == "" {
		return EventTicketBinding{}, ErrTicketInvalid
	}
	now := m.cfg.Clock.Now()
	binding, ok := m.tickets.lookup(ticket, now)
	if !ok {
		return EventTicketBinding{}, ErrTicketInvalid
	}
	if subscriptionID != binding.SubscriptionID {
		return EventTicketBinding{}, ErrStreamScopeMismatch
	}
	// m.lease releases a lapsed lease (which drops its subscriptions and revokes
	// its tickets); either way the ticket can no longer open a stream.
	if _, live := m.lease(binding.LeaseID); !live {
		return EventTicketBinding{}, ErrTicketInvalid
	}
	sub, ok := m.Subscription(binding.SubscriptionID)
	if !ok || sub.Closed() {
		return EventTicketBinding{}, ErrStreamGone
	}
	if sub.SessionID() != binding.SessionID ||
		sub.Role() != binding.Role ||
		sub.OwnerLease() != binding.LeaseID {
		return EventTicketBinding{}, ErrStreamScopeMismatch
	}
	return binding, nil
}

// AuthorizeStream authorizes the Bearer path of GET /v2/events: the caller has
// authenticated with a token (p), presents the lease its client holds
// (leaseID, from X-Pigo-Lease) and names a subscription; no ticket is involved.
// It is the Bearer counterpart of ValidateEventTicket and implements the same
// 403-vs-410 split:
//
//   - a nil principal, an empty leaseID, or a subscription id that is neither
//     live nor in the tombstone table, is ErrStreamScopeMismatch (403; unknown
//     ids never leak existence);
//   - a live subscription is resolved to its owner lease (m.lease may release a
//     lapsed lease). A subscription whose lease is missing or lapsed is gone
//     (ErrStreamGone); a live lease that is not the subscription's owner lease,
//     whose principal identity or role differs from p, is
//     ErrStreamScopeMismatch — a different lease of the same token is a
//     different client (§5.4) and may not take over this stream; otherwise the
//     subscription is returned;
//   - a removed subscription id (tombstoned within one ticket lifetime) is
//     ErrStreamGone (410).
func (m *Manager) AuthorizeStream(p *Principal, leaseID, subscriptionID string) (*Subscription, error) {
	if p == nil || leaseID == "" || subscriptionID == "" {
		return nil, ErrStreamScopeMismatch
	}
	if sub, ok := m.Subscription(subscriptionID); ok {
		if sub.Closed() {
			return nil, ErrStreamGone
		}
		lease, live := m.lease(sub.OwnerLease())
		if !live {
			// The lease binding the subscription is gone, so the subscription is
			// on its way out (or already removed): the scope exists but has no
			// stream left.
			return nil, ErrStreamGone
		}
		if p.IdentityKey() != lease.p.IdentityKey() || p.Role != lease.p.Role {
			return nil, ErrStreamScopeMismatch
		}
		if lease.ID != leaseID {
			return nil, ErrStreamScopeMismatch
		}
		// The lease named by the caller must also be live on its own account.
		if _, live := m.lease(leaseID); !live {
			return nil, ErrStreamScopeMismatch
		}
		return sub, nil
	}
	if m.subscriptionRemoved(subscriptionID) {
		return nil, ErrStreamGone
	}
	return nil, ErrStreamScopeMismatch
}

// opHostIssueEventTicket implements host.issueEventTicket (§4.3): it mints a
// short-lived SSE ticket for one of the calling lease's live subscriptions.
//
// The method is only meaningful on the HTTP transport: a local socket principal
// has no SSE stream to open and is refused (ERR_FORBIDDEN). The check runs after
// parameter validation so a malformed request still answers INVALID_PARAMS.
//
// The subscription must exist, belong to this lease, name the requested session
// and still be live. Every failure answers the same ERR_FORBIDDEN message so the
// method can never be used to probe for other leases' subscriptions, and the
// role is always the subscription's own role — never client input.
func (m *Manager) opHostIssueEventTicket(lease *Lease, params json.RawMessage) (any, error) {
	if lease == nil || lease.p == nil {
		return nil, hostapi.NewError(hostapi.ErrCodeUnauthorized, "event tickets require an authenticated lease")
	}
	var p hostapi.WireEventTicketParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	if p.SessionID == "" {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "sessionId is required")
	}
	if p.SubscriptionID == "" {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "subscriptionId is required")
	}
	if err := checkSessionID(p.SessionID); err != nil {
		return nil, err
	}
	if lease.p.Transport != transportHTTP {
		return nil, hostapi.NewError(hostapi.ErrCodeForbidden, "event tickets are only issued for HTTP sessions")
	}
	sub, ok := m.Subscription(p.SubscriptionID)
	if !ok || sub.SessionID() != p.SessionID || sub.OwnerLease() != lease.ID || sub.Closed() {
		return nil, hostapi.NewError(hostapi.ErrCodeForbidden, "subscription is not available for this lease")
	}
	ticket := m.issueEventTicket(lease.ID, p.SessionID, p.SubscriptionID, sub.Role(), p.TTLMs)
	return ticket, nil
}
