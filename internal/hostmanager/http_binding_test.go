// This file pins the HTTP binding surface hostmanager exposes for P6b
// (spec-host-standard-interface §4.2, §4.3, §5.2, §5.4, §6.4, TC-HTTP-009/010/
// 011/019/020/021/026, TC-SEC-013): host.issueEventTicket and its (lease,
// session, subscription, role) binding, the ticket revocation matrix, the
// Bearer stream authorization (403-vs-410 split), CallFor's lease gate and
// lease-free host.status, TouchLease/LeaseIdentity, SetHTTP and the capability
// sets of hello vs GET /v2/host, and the shutdown hook fanout.
package hostmanager

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

// httpLease creates an HTTP principal (an HTTP token identity) and runs hello
// for it, returning the principal and its lease id.
func httpLease(t *testing.T, f *fixture, role string, caps ...string) (*Principal, string) {
	t.Helper()
	p := f.m.NewHTTPPrincipal("tok-"+newID(6), role, caps...)
	res, err := f.m.Hello(p, hostapi.WireHelloParams{Version: hostapi.Version})
	if err != nil {
		t.Fatalf("Hello(http %s): %v", role, err)
	}
	return p, res.LeaseID
}

// issueTicket calls host.issueEventTicket through the rpc entry and returns the
// typed wire ticket.
func issueTicket(t *testing.T, f *fixture, lease, sessionID, subID string, ttlMs int) hostapi.WireEventTicket {
	t.Helper()
	res := f.mustCall(lease, hostapi.MethodHostIssueEventTicket, hostapi.WireEventTicketParams{
		SessionID:      sessionID,
		SubscriptionID: subID,
		TTLMs:          ttlMs,
	})
	tk, ok := res.(hostapi.WireEventTicket)
	if !ok {
		t.Fatalf("host.issueEventTicket returned %T", res)
	}
	return tk
}

// newHTTPSubscription creates a session on the lease and returns its session id
// and the subscription id create returned.
func newHTTPSubscription(t *testing.T, f *fixture, lease string) (sessionID, subID string) {
	t.Helper()
	created := f.create(lease)
	return created.Session.ID, created.SubscriptionID
}

// TestEventTicketIssueBindAndClamp pins host.issueEventTicket (§4.3, §5.2): the
// ticket is bound to (lease, session, subscription, role) with the role taken
// from the subscription (never from client input), the TTL defaults to 10m and
// clamps to the configured maximum, the value carries at least 128 bits of
// entropy and never leaks through host.status or an error message.
func TestEventTicketIssueBindAndClamp(t *testing.T) {
	t.Run("default ttl, binding and secret", func(t *testing.T) {
		f := newFixture(t)
		_, owner := httpLease(t, f, hostapi.RoleOwner)
		id, subID := newHTTPSubscription(t, f, owner)
		now := f.clock.Now()

		tk := issueTicket(t, f, owner, id, subID, 0)
		if tk.SessionID != id || tk.SubscriptionID != subID || tk.Role != hostapi.RoleOwner {
			t.Fatalf("ticket binding = session %q sub %q role %q, want %q/%q/owner",
				tk.SessionID, tk.SubscriptionID, tk.Role, id, subID)
		}
		if want := now.Add(10 * time.Minute); !tk.ExpiresAt.Equal(want) {
			t.Fatalf("default expiry = %v, want %v (10m)", tk.ExpiresAt, want)
		}
		// 32 random bytes hex-encoded: 256 bits, comfortably above the 128-bit
		// minimum of §5.2.
		if len(tk.Ticket) != 2*eventTicketIDBytes {
			t.Fatalf("ticket length = %d hex chars, want %d (256 bits)", len(tk.Ticket), 2*eventTicketIDBytes)
		}

		// Two tickets for one subscription are distinct and both stay valid
		// until their own expiry (issuing a new ticket does not revoke the old).
		tk2 := issueTicket(t, f, owner, id, subID, 0)
		if tk2.Ticket == tk.Ticket {
			t.Fatal("two issued tickets share a value")
		}
		for i, ticket := range []string{tk.Ticket, tk2.Ticket} {
			b, err := f.m.ValidateEventTicket(ticket, subID)
			if err != nil {
				t.Fatalf("ticket %d failed validation: %v", i, err)
			}
			if b.LeaseID != owner || b.SessionID != id || b.SubscriptionID != subID ||
				b.Role != hostapi.RoleOwner || !b.ExpiresAt.Equal(now.Add(10*time.Minute)) {
				t.Fatalf("ticket %d binding = %+v, want lease %q session %q sub %q role owner", i, b, owner, id, subID)
			}
			// Tickets are reusable until they expire.
			if _, err := f.m.ValidateEventTicket(ticket, subID); err != nil {
				t.Fatalf("ticket %d reuse failed: %v", i, err)
			}
		}

		// The ticket value is a secret: it is never part of host.status or of
		// an error message.
		status, err := json.Marshal(f.m.HostStatus())
		if err != nil {
			t.Fatalf("marshal host.status: %v", err)
		}
		if strings.Contains(string(status), tk.Ticket) {
			t.Fatal("host.status leaked a ticket value")
		}
		_, cerr := f.call(owner, hostapi.MethodHostIssueEventTicket, hostapi.WireEventTicketParams{
			SessionID: id, SubscriptionID: "sub-unknown",
		})
		if cerr == nil {
			t.Fatal("issuing a ticket for an unknown subscription must fail")
		}
		if strings.Contains(cerr.Error(), tk.Ticket) {
			t.Fatal("an error message leaked a ticket value")
		}
	})

	t.Run("role fixed from the subscription", func(t *testing.T) {
		f := newFixture(t)
		_, owner := httpLease(t, f, hostapi.RoleOwner)
		id, ownerSub := newHTTPSubscription(t, f, owner)

		// An observer with a subscription obtains a ticket: the method needs a
		// lease, not the owner role.
		_, obs := httpLease(t, f, hostapi.RoleObserver)
		attached := resumeResult(t, f, obs, hostapi.WireSessionResumeParams{
			SessionID: id, Mode: hostapi.ResumeModeObserver,
			IncludeHistory: ptrBool(false), Subscribe: ptrBool(true),
		})
		obsTicket := issueTicket(t, f, obs, id, attached.SubscriptionID, 0)
		if obsTicket.Role != hostapi.RoleObserver {
			t.Fatalf("observer ticket role = %q, want observer", obsTicket.Role)
		}
		b, err := f.m.ValidateEventTicket(obsTicket.Ticket, attached.SubscriptionID)
		if err != nil {
			t.Fatalf("observer ticket validation: %v", err)
		}
		if b.Role != hostapi.RoleObserver || b.LeaseID != obs {
			t.Fatalf("observer ticket binding = %+v, want role observer on lease %q", b, obs)
		}

		// The owner's own subscription yields an owner ticket.
		ownerTicket := issueTicket(t, f, owner, id, ownerSub, 0)
		if ownerTicket.Role != hostapi.RoleOwner {
			t.Fatalf("owner ticket role = %q, want owner", ownerTicket.Role)
		}
	})

	t.Run("ttl clamped to a configured maximum below the default", func(t *testing.T) {
		f := newFixture(t, func(c *Config) { c.EventTicketTTL = 3 * time.Minute })
		_, lease := httpLease(t, f, hostapi.RoleOwner)
		id, subID := newHTTPSubscription(t, f, lease)
		now := f.clock.Now()
		cases := []struct {
			reqMs int
			want  time.Duration
		}{
			{0, 3 * time.Minute},       // default 10m clamped to the max
			{-5, 3 * time.Minute},      // non-positive is the default
			{30_000, 30 * time.Second}, // below the max is honoured
			{600_000, 3 * time.Minute}, // 10m clamped to the max
			{1 << 40, 3 * time.Minute}, // absurd request clamped, no overflow
			{3 * 60 * 1000, 3 * time.Minute},
		}
		for _, tc := range cases {
			tk := issueTicket(t, f, lease, id, subID, tc.reqMs)
			if want := now.Add(tc.want); !tk.ExpiresAt.Equal(want) {
				t.Fatalf("ttlMs=%d expiry = %v, want %v", tc.reqMs, tk.ExpiresAt, want)
			}
		}
	})

	t.Run("ttl clamped to a configured maximum above the default", func(t *testing.T) {
		f := newFixture(t, func(c *Config) { c.EventTicketTTL = 20 * time.Minute })
		_, lease := httpLease(t, f, hostapi.RoleOwner)
		id, subID := newHTTPSubscription(t, f, lease)
		now := f.clock.Now()
		cases := []struct {
			reqMs int
			want  time.Duration
		}{
			{0, 10 * time.Minute}, // the protocol default is not raised
			{15 * 60 * 1000, 15 * time.Minute},
			{20 * 60 * 1000, 20 * time.Minute},
			{60 * 60 * 1000, 20 * time.Minute}, // clamped
		}
		for _, tc := range cases {
			tk := issueTicket(t, f, lease, id, subID, tc.reqMs)
			if want := now.Add(tc.want); !tk.ExpiresAt.Equal(want) {
				t.Fatalf("ttlMs=%d expiry = %v, want %v", tc.reqMs, tk.ExpiresAt, want)
			}
		}
	})

	t.Run("params validation and refusals", func(t *testing.T) {
		f := newFixture(t)
		_, owner := httpLease(t, f, hostapi.RoleOwner)
		id, subID := newHTTPSubscription(t, f, owner)
		local := f.localLease()
		localCreated := f.create(local)

		invalid := []struct {
			name   string
			params hostapi.WireEventTicketParams
		}{
			{"missing sessionId", hostapi.WireEventTicketParams{SubscriptionID: subID}},
			{"missing subscriptionId", hostapi.WireEventTicketParams{SessionID: id}},
			{"invalid sessionId", hostapi.WireEventTicketParams{SessionID: "../escape", SubscriptionID: subID}},
		}
		for _, tc := range invalid {
			if _, err := f.call(owner, hostapi.MethodHostIssueEventTicket, tc.params); errCodeOf(t, err) != hostapi.CodeInvalidParams {
				t.Fatalf("%s: code = %d, want %d", tc.name, errCodeOf(t, err), hostapi.CodeInvalidParams)
			}
		}

		// A local socket principal has no SSE stream: refused even with a valid
		// subscription of its own.
		if _, err := f.call(local, hostapi.MethodHostIssueEventTicket, hostapi.WireEventTicketParams{
			SessionID: localCreated.Session.ID, SubscriptionID: localCreated.SubscriptionID,
		}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
			t.Fatalf("local socket issueEventTicket: code = %d, want ERR_FORBIDDEN", errCodeOf(t, err))
		}

		// A foreign lease cannot obtain a ticket for someone else's subscription,
		// and an unknown subscription answers the same refusal.
		_, foreign := httpLease(t, f, hostapi.RoleOwner)
		for _, params := range []hostapi.WireEventTicketParams{
			{SessionID: id, SubscriptionID: subID},
			{SessionID: id, SubscriptionID: "sub-does-not-exist"},
		} {
			if _, err := f.call(foreign, hostapi.MethodHostIssueEventTicket, params); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
				t.Fatalf("foreign issueEventTicket (%+v): code = %d, want ERR_FORBIDDEN", params, errCodeOf(t, err))
			}
		}

		// The session id must be the subscription's own session.
		other := f.create(owner)
		if _, err := f.call(owner, hostapi.MethodHostIssueEventTicket, hostapi.WireEventTicketParams{
			SessionID: other.Session.ID, SubscriptionID: subID,
		}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
			t.Fatalf("cross-session issueEventTicket: code = %d, want ERR_FORBIDDEN", errCodeOf(t, err))
		}

		// An observer token cannot obtain a ticket for a subscription it does not
		// own (it never created one).
		_, obs := httpLease(t, f, hostapi.RoleObserver)
		if _, err := f.call(obs, hostapi.MethodHostIssueEventTicket, hostapi.WireEventTicketParams{
			SessionID: id, SubscriptionID: subID,
		}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
			t.Fatalf("observer ticket for the owner's subscription: code = %d, want ERR_FORBIDDEN", errCodeOf(t, err))
		}
	})
}

// TestEventTicketRevocationMatrix pins the §5.2 ticket lifecycle: lease release,
// lease expiry, session close, host shutdown and subscription replacement
// invalidate the ticket (401 → ErrTicketInvalid); removing the subscription by
// first-open expiry, grace exhaustion, overflow or detach leaves the ticket
// valid but answers 410 (ErrStreamGone); a wrong or unknown subscription id and
// a cross-lease subscription answer 403 (ErrStreamScopeMismatch); an expired
// ticket is 401.
func TestEventTicketRevocationMatrix(t *testing.T) {
	type setupResult struct {
		f         *fixture
		lease     string
		sessionID string
		subID     string
		ticket    string
	}
	setup := func(t *testing.T, mutate ...func(*Config)) setupResult {
		t.Helper()
		f := newFixture(t, mutate...)
		_, lease := httpLease(t, f, hostapi.RoleOwner)
		sessionID, subID := newHTTPSubscription(t, f, lease)
		tk := issueTicket(t, f, lease, sessionID, subID, 0)
		return setupResult{f: f, lease: lease, sessionID: sessionID, subID: subID, ticket: tk.Ticket}
	}

	t.Run("lease release", func(t *testing.T) {
		s := setup(t)
		s.f.m.ReleaseLease(s.lease)
		if _, err := s.f.m.ValidateEventTicket(s.ticket, s.subID); !errors.Is(err, ErrTicketInvalid) {
			t.Fatalf("validate after lease release = %v, want ErrTicketInvalid", err)
		}
	})

	t.Run("lease expiry", func(t *testing.T) {
		s := setup(t, withLimits(func(l *hostapi.Limits) {
			l.LeaseTTLMs = 1000
			l.SubTTLMs = 600000
		}))
		s.f.clock.Advance(1500 * time.Millisecond)
		if _, err := s.f.m.ValidateEventTicket(s.ticket, s.subID); !errors.Is(err, ErrTicketInvalid) {
			t.Fatalf("validate after lease expiry = %v, want ErrTicketInvalid", err)
		}
	})

	t.Run("session close", func(t *testing.T) {
		s := setup(t)
		s.f.mustCall(s.lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: s.sessionID})
		if _, err := s.f.m.ValidateEventTicket(s.ticket, s.subID); !errors.Is(err, ErrTicketInvalid) {
			t.Fatalf("validate after session.close = %v, want ErrTicketInvalid", err)
		}
	})

	t.Run("host shutdown", func(t *testing.T) {
		s := setup(t)
		if res := s.f.m.Shutdown(context.Background(), hostapi.ShutdownReasonShutdown); !res.OK {
			t.Fatalf("Shutdown = %+v, want ok", res)
		}
		if _, err := s.f.m.ValidateEventTicket(s.ticket, s.subID); !errors.Is(err, ErrTicketInvalid) {
			t.Fatalf("validate after host shutdown = %v, want ErrTicketInvalid", err)
		}
	})

	t.Run("subscription replacement", func(t *testing.T) {
		s := setup(t)
		next := resumeResult(t, s.f, s.lease, hostapi.WireSessionResumeParams{
			SessionID: s.sessionID, Subscribe: ptrBool(true), IncludeHistory: ptrBool(false),
		})
		if _, err := s.f.m.ValidateEventTicket(s.ticket, s.subID); !errors.Is(err, ErrTicketInvalid) {
			t.Fatalf("validate after subscription replacement = %v, want ErrTicketInvalid", err)
		}
		fresh := issueTicket(t, s.f, s.lease, s.sessionID, next.SubscriptionID, 0)
		if _, err := s.f.m.ValidateEventTicket(fresh.Ticket, next.SubscriptionID); err != nil {
			t.Fatalf("ticket for the replacement subscription: %v", err)
		}
	})

	t.Run("first-open window expiry", func(t *testing.T) {
		s := setup(t, withLimits(func(l *hostapi.Limits) {
			l.SubTTLMs = 1000
			l.LeaseTTLMs = 600000
		}))
		s.f.clock.Advance(1500 * time.Millisecond)
		if _, ok := s.f.m.Subscription(s.subID); ok {
			t.Fatal("the subscription outlived its first-open window")
		}
		if _, err := s.f.m.ValidateEventTicket(s.ticket, s.subID); !errors.Is(err, ErrStreamGone) {
			t.Fatalf("validate after first-open expiry = %v, want ErrStreamGone", err)
		}
	})

	t.Run("reconnect grace exhaustion", func(t *testing.T) {
		s := setup(t,
			func(c *Config) { c.ReconnectGrace = time.Second },
			withLimits(func(l *hostapi.Limits) {
				l.SubTTLMs = 600000
				l.LeaseTTLMs = 600000
			}))
		sub, ok := s.f.m.Subscription(s.subID)
		if !ok {
			t.Fatal("subscription missing")
		}
		if _, err := sub.AcquireStream(); err != nil {
			t.Fatalf("AcquireStream: %v", err)
		}
		sub.Pause()
		s.f.clock.Advance(1500 * time.Millisecond)
		if _, err := s.f.m.ValidateEventTicket(s.ticket, s.subID); !errors.Is(err, ErrStreamGone) {
			t.Fatalf("validate after grace exhaustion = %v, want ErrStreamGone", err)
		}
	})

	t.Run("overflow", func(t *testing.T) {
		s := setup(t, withLimits(func(l *hostapi.Limits) {
			l.MaxSubscriberEvents = 1
			l.SubTTLMs = 600000
			l.LeaseTTLMs = 600000
		}))
		host := s.f.factory.last()
		emitAndWait(t, s.f, s.sessionID, host, agenthost.TextDelta{RunID: "r1", Delta: "a"})
		emitAndWait(t, s.f, s.sessionID, host, agenthost.TextDelta{RunID: "r1", Delta: "b"})
		if _, ok := s.f.m.Subscription(s.subID); ok {
			t.Fatal("the overflowing subscription is still live")
		}
		if _, err := s.f.m.ValidateEventTicket(s.ticket, s.subID); !errors.Is(err, ErrStreamGone) {
			t.Fatalf("validate after overflow = %v, want ErrStreamGone", err)
		}
	})

	t.Run("detach", func(t *testing.T) {
		s := setup(t)
		s.f.mustCall(s.lease, hostapi.MethodSessionDetach, hostapi.WireSessionIDParams{SessionID: s.sessionID})
		if _, err := s.f.m.ValidateEventTicket(s.ticket, s.subID); !errors.Is(err, ErrStreamGone) {
			t.Fatalf("validate after detach = %v, want ErrStreamGone", err)
		}
	})

	t.Run("scope mismatch and unknown subscription", func(t *testing.T) {
		s := setup(t)
		if _, err := s.f.m.ValidateEventTicket(s.ticket, "sub-elsewhere"); !errors.Is(err, ErrStreamScopeMismatch) {
			t.Fatalf("validate with a different subscription id = %v, want ErrStreamScopeMismatch", err)
		}
		if _, err := s.f.m.ValidateEventTicket(s.ticket, "sub-never-existed"); !errors.Is(err, ErrStreamScopeMismatch) {
			t.Fatalf("validate with an unknown subscription id = %v, want ErrStreamScopeMismatch", err)
		}
		// A ticket for one lease never validates for another lease's subscription.
		_, other := httpLease(t, s.f, hostapi.RoleOwner)
		otherSession, otherSub := newHTTPSubscription(t, s.f, other)
		otherTicket := issueTicket(t, s.f, other, otherSession, otherSub, 0)
		if _, err := s.f.m.ValidateEventTicket(s.ticket, otherSub); !errors.Is(err, ErrStreamScopeMismatch) {
			t.Fatalf("cross-lease subscription validate = %v, want ErrStreamScopeMismatch", err)
		}
		if _, err := s.f.m.ValidateEventTicket(otherTicket.Ticket, s.subID); !errors.Is(err, ErrStreamScopeMismatch) {
			t.Fatalf("cross-lease ticket validate = %v, want ErrStreamScopeMismatch", err)
		}
		// Each ticket still validates for its own subscription.
		if _, err := s.f.m.ValidateEventTicket(s.ticket, s.subID); err != nil {
			t.Fatalf("own ticket validate: %v", err)
		}
		if _, err := s.f.m.ValidateEventTicket(otherTicket.Ticket, otherSub); err != nil {
			t.Fatalf("other ticket validate: %v", err)
		}
	})

	t.Run("expired ticket", func(t *testing.T) {
		f := newFixture(t, withLimits(func(l *hostapi.Limits) {
			l.SubTTLMs = 600000
			l.LeaseTTLMs = 600000
		}))
		_, lease := httpLease(t, f, hostapi.RoleOwner)
		sessionID, subID := newHTTPSubscription(t, f, lease)
		tk := issueTicket(t, f, lease, sessionID, subID, 1000)
		f.clock.Advance(1500 * time.Millisecond)
		if _, err := f.m.ValidateEventTicket(tk.Ticket, subID); !errors.Is(err, ErrTicketInvalid) {
			t.Fatalf("validate of an expired ticket = %v, want ErrTicketInvalid", err)
		}
	})

	t.Run("unknown and empty ticket", func(t *testing.T) {
		s := setup(t)
		if _, err := s.f.m.ValidateEventTicket("", s.subID); !errors.Is(err, ErrTicketInvalid) {
			t.Fatalf("validate of an empty ticket = %v, want ErrTicketInvalid", err)
		}
		if _, err := s.f.m.ValidateEventTicket("not-a-ticket", s.subID); !errors.Is(err, ErrTicketInvalid) {
			t.Fatalf("validate of an unknown ticket = %v, want ErrTicketInvalid", err)
		}
	})
}

// TestAuthorizeStreamScopeAndGone pins the Bearer SSE path (§5.2): the token's
// principal must match the subscription's owner lease AND name that same lease,
// a foreign principal, role or lease is 403, an unknown subscription is 403 (no
// existence leak), a removed subscription and a lapsed lease are 410.
func TestAuthorizeStreamScopeAndGone(t *testing.T) {
	f := newFixture(t, withLimits(func(l *hostapi.Limits) {
		l.LeaseTTLMs = 60000
		l.SubTTLMs = 600000
	}))
	p1, lease1 := httpLease(t, f, hostapi.RoleOwner)
	p2, lease2 := httpLease(t, f, hostapi.RoleOwner)
	_, subID := newHTTPSubscription(t, f, lease1)

	if _, err := f.m.AuthorizeStream(nil, lease1, subID); !errors.Is(err, ErrStreamScopeMismatch) {
		t.Fatalf("nil principal = %v, want ErrStreamScopeMismatch", err)
	}
	sub, err := f.m.AuthorizeStream(p1, lease1, subID)
	if err != nil {
		t.Fatalf("owner Bearer stream: %v", err)
	}
	if sub == nil || sub.ID() != subID {
		t.Fatalf("AuthorizeStream returned %v, want subscription %q", sub, subID)
	}
	if _, err := f.m.AuthorizeStream(p1, "", subID); !errors.Is(err, ErrStreamScopeMismatch) {
		t.Fatalf("missing lease = %v, want ErrStreamScopeMismatch", err)
	}
	if _, err := f.m.AuthorizeStream(p2, lease2, subID); !errors.Is(err, ErrStreamScopeMismatch) {
		t.Fatalf("other principal = %v, want ErrStreamScopeMismatch", err)
	}
	// The same token identity is a different client on a different lease (§5.4):
	// a second lease of the same principal may not take over this stream. Two
	// hellos on the same principal without a leaseId mint two distinct leases.
	second, err := f.m.Hello(p1, hostapi.WireHelloParams{Version: hostapi.Version})
	if err != nil {
		t.Fatalf("second Hello for the same principal: %v", err)
	}
	lease1b := second.LeaseID
	if lease1b == "" || lease1b == lease1 {
		t.Fatalf("second Hello leaseId %q, want a distinct lease from %q", lease1b, lease1)
	}
	if _, err := f.m.AuthorizeStream(p1, lease1b, subID); !errors.Is(err, ErrStreamScopeMismatch) {
		t.Fatalf("same principal, other lease = %v, want ErrStreamScopeMismatch", err)
	}
	// The same token identity with the observer role is a different principal.
	wrongRole := f.m.NewHTTPPrincipal(p1.ID, hostapi.RoleObserver)
	if _, err := f.m.AuthorizeStream(wrongRole, lease1, subID); !errors.Is(err, ErrStreamScopeMismatch) {
		t.Fatalf("role mismatch = %v, want ErrStreamScopeMismatch", err)
	}
	if _, err := f.m.AuthorizeStream(p1, lease1, "sub-unknown"); !errors.Is(err, ErrStreamScopeMismatch) {
		t.Fatalf("unknown subscription = %v, want ErrStreamScopeMismatch", err)
	}
	if _, err := f.m.AuthorizeStream(p1, lease1, ""); !errors.Is(err, ErrStreamScopeMismatch) {
		t.Fatalf("empty subscription = %v, want ErrStreamScopeMismatch", err)
	}

	// A lapsed lease: the subscription may still sit in the hub, but its
	// binding lease is gone, so the scope answers 410.
	f.clock.Advance(61 * time.Second)
	if _, err := f.m.AuthorizeStream(p1, lease1, subID); !errors.Is(err, ErrStreamGone) {
		t.Fatalf("lapsed lease = %v, want ErrStreamGone", err)
	}

	// A removed subscription is 410 for its own principal and lease.
	p3, lease3 := httpLease(t, f, hostapi.RoleOwner)
	session3, sub3 := newHTTPSubscription(t, f, lease3)
	if _, err := f.m.AuthorizeStream(p3, lease3, sub3); err != nil {
		t.Fatalf("live subscription: %v", err)
	}
	f.mustCall(lease3, hostapi.MethodSessionDetach, hostapi.WireSessionIDParams{SessionID: session3})
	if _, err := f.m.AuthorizeStream(p3, lease3, sub3); !errors.Is(err, ErrStreamGone) {
		t.Fatalf("removed subscription = %v, want ErrStreamGone", err)
	}
}

// TestCallForLeaseGateAndLeaseFreeStatus pins the HTTP call gate (§5.2): a
// missing, unknown, expired or foreign-principal lease on session.* answers
// ERR_LEASE_EXPIRED (1018); a valid lease works and slides lastActivity;
// host.status is lease-free (nil/unknown/live lease id all answer) and never
// slides any lease; hello is -32600, an unknown method -32601 and a shut-down
// manager ERR_CLOSED.
func TestCallForLeaseGateAndLeaseFreeStatus(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p, lease := httpLease(t, f, hostapi.RoleOwner)

	// A valid lease works.
	res, err := f.m.CallFor(ctx, p, lease, hostapi.MethodSessionCreate, json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("CallFor(session.create): %v", err)
	}
	created, ok := res.(hostapi.WireCreateResult)
	if !ok || created.Session.ID == "" {
		t.Fatalf("CallFor(session.create) = %T %+v, want a created session", res, res)
	}

	// A successful call slides lastActivity.
	l, ok := f.m.lease(lease)
	if !ok {
		t.Fatal("live lease vanished")
	}
	before := l.LastActivity()
	f.clock.Advance(5 * time.Second)
	if _, err := f.m.CallFor(ctx, p, lease, hostapi.MethodSessionList, json.RawMessage(`{}`)); err != nil {
		t.Fatalf("CallFor(session.list): %v", err)
	}
	if got := l.LastActivity(); !got.After(before) {
		t.Fatalf("CallFor did not renew the lease: lastActivity %v -> %v", before, got)
	}

	// Missing / unknown / foreign-principal leases are ERR_LEASE_EXPIRED (1018),
	// not 401 (§5.2).
	other, _ := httpLease(t, f, hostapi.RoleOwner)
	for _, tc := range []struct {
		name  string
		p     *Principal
		lease string
	}{
		{"missing lease id", p, ""},
		{"unknown lease id", p, "l-does-not-exist"},
		{"foreign principal", other, lease},
		{"nil principal", nil, lease},
	} {
		_, err := f.m.CallFor(ctx, tc.p, tc.lease, hostapi.MethodSessionList, json.RawMessage(`{}`))
		if errCodeOf(t, err) != hostapi.ErrCodeLeaseExpired {
			t.Fatalf("%s: code = %d, want %d", tc.name, errCodeOf(t, err), hostapi.ErrCodeLeaseExpired)
		}
	}

	// host.status is lease-free: no lease id, an unknown lease id and even the
	// live lease id all answer, and none of them slides any lease.
	statusBefore := l.LastActivity()
	f.clock.Advance(5 * time.Second)
	for _, leaseID := range []string{"", "l-does-not-exist", lease} {
		res, err := f.m.CallFor(ctx, p, leaseID, hostapi.MethodHostStatus, json.RawMessage(`{}`))
		if err != nil {
			t.Fatalf("CallFor(host.status, lease %q): %v", leaseID, err)
		}
		st, ok := res.(hostapi.WireHostStatus)
		if !ok || st.PID == 0 {
			t.Fatalf("CallFor(host.status, lease %q) = %T %+v, want WireHostStatus", leaseID, res, res)
		}
	}
	if got := l.LastActivity(); !got.Equal(statusBefore) {
		t.Fatalf("host.status slid the lease: lastActivity %v -> %v", statusBefore, got)
	}
	// An unauthenticated caller cannot read host.status.
	if _, err := f.m.CallFor(ctx, nil, "", hostapi.MethodHostStatus, json.RawMessage(`{}`)); errCodeOf(t, err) != hostapi.ErrCodeUnauthorized {
		t.Fatalf("host.status with no principal: code = %d, want %d", errCodeOf(t, err), hostapi.ErrCodeUnauthorized)
	}
	// An observer may poll host.status (needAuth, not needOwner).
	obs, _ := httpLease(t, f, hostapi.RoleObserver)
	if _, err := f.m.CallFor(ctx, obs, "", hostapi.MethodHostStatus, json.RawMessage(`{}`)); err != nil {
		t.Fatalf("observer host.status: %v", err)
	}

	// hello is refused with -32600 before any lease logic; an unknown method is
	// -32601.
	if _, err := f.m.CallFor(ctx, p, lease, hostapi.MethodHello, json.RawMessage(`{}`)); errCodeOf(t, err) != hostapi.CodeInvalidRequest {
		t.Fatalf("CallFor(hello): code = %d, want %d", errCodeOf(t, err), hostapi.CodeInvalidRequest)
	}
	if _, err := f.m.CallFor(ctx, p, lease, "session.nope", json.RawMessage(`{}`)); errCodeOf(t, err) != hostapi.CodeMethodNotFound {
		t.Fatalf("CallFor(unknown): code = %d, want %d", errCodeOf(t, err), hostapi.CodeMethodNotFound)
	}

	// An expired lease answers ERR_LEASE_EXPIRED too.
	f.clock.Advance(2 * time.Minute)
	if _, err := f.m.CallFor(ctx, p, lease, hostapi.MethodSessionList, json.RawMessage(`{}`)); errCodeOf(t, err) != hostapi.ErrCodeLeaseExpired {
		t.Fatalf("CallFor with an expired lease: code = %d, want %d", errCodeOf(t, err), hostapi.ErrCodeLeaseExpired)
	}

	// A shut-down manager refuses every call with ERR_CLOSED, while hello keeps
	// its shape error.
	if res := f.m.Shutdown(ctx, hostapi.ShutdownReasonShutdown); !res.OK {
		t.Fatalf("Shutdown = %+v, want ok", res)
	}
	if _, err := f.m.CallFor(ctx, p, lease, hostapi.MethodSessionList, json.RawMessage(`{}`)); errCodeOf(t, err) != hostapi.ErrCodeClosed {
		t.Fatalf("CallFor after shutdown: code = %d, want %d", errCodeOf(t, err), hostapi.ErrCodeClosed)
	}
	if _, err := f.m.CallFor(ctx, p, lease, hostapi.MethodHello, json.RawMessage(`{}`)); errCodeOf(t, err) != hostapi.CodeInvalidRequest {
		t.Fatalf("CallFor(hello) after shutdown: code = %d, want %d", errCodeOf(t, err), hostapi.CodeInvalidRequest)
	}
}

// TestTouchLeaseAndLeaseIdentity pins the two lease helpers the SSE transport
// uses (§5.2): TouchLease renews only a live lease (never a lapsed, released or
// unknown one), LeaseIdentity reports the stable identity and role of a live
// lease and ok=false once it lapsed or was released.
func TestTouchLeaseAndLeaseIdentity(t *testing.T) {
	f := newFixture(t)
	p, lease := httpLease(t, f, hostapi.RoleOwner)

	identity, role, ok := f.m.LeaseIdentity(lease)
	if !ok || identity != p.IdentityKey() || role != hostapi.RoleOwner {
		t.Fatalf("LeaseIdentity(live) = (%q, %q, %v), want (%q, owner, true)", identity, role, ok, p.IdentityKey())
	}
	l, ok := f.m.lease(lease)
	if !ok {
		t.Fatal("live lease vanished")
	}
	before := l.LastActivity()
	f.clock.Advance(5 * time.Second)
	if !f.m.TouchLease(lease) {
		t.Fatal("TouchLease refused a live lease")
	}
	if got := l.LastActivity(); !got.Equal(f.clock.Now()) || !got.After(before) {
		t.Fatalf("TouchLease lastActivity = %v, want %v (from %v)", got, f.clock.Now(), before)
	}
	if _, _, ok := f.m.LeaseIdentity(lease); !ok {
		t.Fatal("LeaseIdentity refused a live lease")
	}

	// Unknown and empty ids.
	if f.m.TouchLease("") || f.m.TouchLease("l-does-not-exist") {
		t.Fatal("TouchLease accepted an unknown lease")
	}
	if _, _, ok := f.m.LeaseIdentity(""); ok {
		t.Fatal("LeaseIdentity(\"\") reported ok")
	}
	if _, _, ok := f.m.LeaseIdentity("l-does-not-exist"); ok {
		t.Fatal("LeaseIdentity accepted an unknown lease")
	}

	// An observer principal's role is reported as observer.
	pObs, obsLease := httpLease(t, f, hostapi.RoleObserver)
	if id, r, ok := f.m.LeaseIdentity(obsLease); !ok || id != pObs.IdentityKey() || r != hostapi.RoleObserver {
		t.Fatalf("LeaseIdentity(observer) = (%q, %q, %v), want (%q, observer, true)", id, r, ok, pObs.IdentityKey())
	}
	if !f.m.TouchLease(obsLease) {
		t.Fatal("TouchLease refused a live observer lease")
	}

	// A released lease is gone for both helpers.
	f.m.ReleaseLease(lease)
	if f.m.TouchLease(lease) {
		t.Fatal("TouchLease renewed a released lease")
	}
	if _, _, ok := f.m.LeaseIdentity(lease); ok {
		t.Fatal("LeaseIdentity reported a released lease live")
	}

	// A lapsed lease is gone and is never resurrected by a touch.
	_, expLease := httpLease(t, f, hostapi.RoleOwner)
	expL, ok := f.m.lease(expLease)
	if !ok {
		t.Fatal("live lease vanished")
	}
	f.clock.Advance(2 * time.Minute) // past the 60s lease TTL
	last := expL.LastActivity()
	if f.m.TouchLease(expLease) {
		t.Fatal("TouchLease resurrected a lapsed lease")
	}
	if got := expL.LastActivity(); !got.Equal(last) {
		t.Fatalf("a refused TouchLease moved lastActivity: %v -> %v", last, got)
	}
	if _, _, ok := f.m.LeaseIdentity(expLease); ok {
		t.Fatal("LeaseIdentity reported a lapsed lease live")
	}

	// A connection-scoped local socket lease never lapses from idleness.
	local := f.localLease()
	f.clock.Advance(10 * time.Minute)
	if !f.m.TouchLease(local) {
		t.Fatal("TouchLease refused an idle connection-scoped lease")
	}
	if _, role, ok := f.m.LeaseIdentity(local); !ok || role != hostapi.RoleOwner {
		t.Fatalf("LeaseIdentity(local) = role %q ok %v, want owner/true", role, ok)
	}
}

// TestHTTPCapabilitiesAndSetHTTP pins the HTTP metadata and the two capability
// sets (§4.2, §5.2, TC-SEC-013): SetHTTP is visible in HostStatus, Config, hello
// and PrincipalCapabilities; hello carries http/events.sse/tls/batch and keeps
// history.page lease-level; GET /v2/host capabilities never contain history.page
// and do contain client.detach; concurrent SetHTTP is race-free.
func TestHTTPCapabilitiesAndSetHTTP(t *testing.T) {
	f := newFixture(t, func(c *Config) {
		c.HTTP = &hostapi.WireHTTPInfo{Addr: "127.0.0.1:0", Scheme: "http"}
	})
	if got := f.m.HostStatus().HTTP; got == nil || got.Addr != "127.0.0.1:0" || got.Scheme != "http" || got.TLS {
		t.Fatalf("initial HostStatus().HTTP = %+v, want the configured 127.0.0.1:0/http", got)
	}
	if got := f.m.Config().HTTP; got == nil || got.Addr != "127.0.0.1:0" {
		t.Fatalf("initial Config().HTTP = %+v, want the configured listener", got)
	}

	effective := &hostapi.WireHTTPInfo{Addr: "127.0.0.1:54321", Scheme: "https", TLS: true}
	f.m.SetHTTP(effective)
	for name, got := range map[string]*hostapi.WireHTTPInfo{
		"HostStatus": f.m.HostStatus().HTTP,
		"Config":     f.m.Config().HTTP,
	} {
		if got == nil || got.Addr != "127.0.0.1:54321" || got.Scheme != "https" || !got.TLS {
			t.Fatalf("%s().HTTP = %+v, want the effective 127.0.0.1:54321/https/tls", name, got)
		}
	}
	// SetHTTP clones: mutating the caller's value afterwards changes nothing.
	effective.Addr = "0.0.0.0:1"
	if got := f.m.HostStatus().HTTP; got == nil || got.Addr != "127.0.0.1:54321" {
		t.Fatalf("SetHTTP stored the caller's pointer: HostStatus().HTTP = %+v", got)
	}

	// hello (lease level): http, events.sse, tls, batch and client.detach;
	// history.page only when the lease may read history.
	pOwner := f.m.NewHTTPPrincipal("tok-owner-caps", hostapi.RoleOwner, hostapi.CapInvoke)
	ownerHello, err := f.m.Hello(pOwner, hostapi.WireHelloParams{Version: hostapi.Version})
	if err != nil {
		t.Fatalf("Hello(owner): %v", err)
	}
	for _, want := range []string{
		hostapi.CapHTTP, hostapi.CapEventsSSE, hostapi.CapTLS, hostapi.CapBatch,
		hostapi.CapClientDetach, hostapi.CapHistoryPage,
	} {
		if !hostapi.HasCapability(ownerHello.Capabilities, want) {
			t.Fatalf("owner hello capabilities lack %q: %v", want, ownerHello.Capabilities)
		}
	}
	pObs := f.m.NewHTTPPrincipal("tok-obs-caps", hostapi.RoleObserver)
	obsHello, err := f.m.Hello(pObs, hostapi.WireHelloParams{Version: hostapi.Version})
	if err != nil {
		t.Fatalf("Hello(observer): %v", err)
	}
	for _, want := range []string{
		hostapi.CapHTTP, hostapi.CapEventsSSE, hostapi.CapTLS, hostapi.CapBatch, hostapi.CapClientDetach,
	} {
		if !hostapi.HasCapability(obsHello.Capabilities, want) {
			t.Fatalf("observer hello capabilities lack %q: %v", want, obsHello.Capabilities)
		}
	}
	if hostapi.HasCapability(obsHello.Capabilities, hostapi.CapHistoryPage) {
		t.Fatalf("observer without the history capability announces history.page: %v", obsHello.Capabilities)
	}
	if hostapi.HasCapability(obsHello.Capabilities, hostapi.CapInvoke) {
		t.Fatalf("observer announces invoke: %v", obsHello.Capabilities)
	}

	// GET /v2/host (principal level): never history.page, includes client.detach
	// and the transport/config capabilities, and is deduplicated.
	ownerCaps := f.m.PrincipalCapabilities(pOwner)
	if hostapi.HasCapability(ownerCaps, hostapi.CapHistoryPage) {
		t.Fatalf("principal capabilities include the lease-level history.page: %v", ownerCaps)
	}
	for _, want := range []string{
		hostapi.CapHTTP, hostapi.CapEventsSSE, hostapi.CapTLS, hostapi.CapBatch,
		hostapi.CapClientDetach, hostapi.CapInvoke, hostapi.CapObserver, hostapi.CapLease,
	} {
		if !hostapi.HasCapability(ownerCaps, want) {
			t.Fatalf("principal capabilities lack %q: %v", want, ownerCaps)
		}
	}
	seen := map[string]int{}
	for _, c := range ownerCaps {
		seen[c]++
		if seen[c] > 1 {
			t.Fatalf("principal capabilities repeat %q: %v", c, ownerCaps)
		}
	}
	obsCaps := f.m.PrincipalCapabilities(pObs)
	for _, bad := range []string{hostapi.CapHistoryPage, hostapi.CapHistory, hostapi.CapInvoke} {
		if hostapi.HasCapability(obsCaps, bad) {
			t.Fatalf("observer principal capabilities include %q: %v", bad, obsCaps)
		}
	}
	for _, want := range []string{hostapi.CapHTTP, hostapi.CapEventsSSE, hostapi.CapTLS, hostapi.CapBatch, hostapi.CapClientDetach} {
		if !hostapi.HasCapability(obsCaps, want) {
			t.Fatalf("observer principal capabilities lack %q: %v", want, obsCaps)
		}
	}
	histP := f.m.NewHTTPPrincipal("tok-obs-hist", hostapi.RoleObserver, hostapi.CapHistory)
	histCaps := f.m.PrincipalCapabilities(histP)
	if !hostapi.HasCapability(histCaps, hostapi.CapHistory) {
		t.Fatalf("history-capable observer principal lacks history: %v", histCaps)
	}
	if hostapi.HasCapability(histCaps, hostapi.CapHistoryPage) {
		t.Fatalf("history-capable observer principal announces history.page: %v", histCaps)
	}

	// Clearing the HTTP info drops host.status.http and the tls capability.
	f.m.SetHTTP(nil)
	if got := f.m.HostStatus().HTTP; got != nil {
		t.Fatalf("HostStatus().HTTP after SetHTTP(nil) = %+v, want nil", got)
	}
	if got := f.m.Config().HTTP; got != nil {
		t.Fatalf("Config().HTTP after SetHTTP(nil) = %+v, want nil", got)
	}
	plainHello, err := f.m.Hello(f.m.NewHTTPPrincipal("tok-owner-caps2", hostapi.RoleOwner), hostapi.WireHelloParams{Version: hostapi.Version})
	if err != nil {
		t.Fatalf("Hello after SetHTTP(nil): %v", err)
	}
	if hostapi.HasCapability(plainHello.Capabilities, hostapi.CapTLS) {
		t.Fatalf("tls announced without a TLS HTTP listener: %v", plainHello.Capabilities)
	}
	if !hostapi.HasCapability(plainHello.Capabilities, hostapi.CapBatch) {
		t.Fatalf("batch is not announced unconditionally: %v", plainHello.Capabilities)
	}

	// Concurrent SetHTTP with hello/status/capabilities/Config must be race-free.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 300; i++ {
			f.m.SetHTTP(&hostapi.WireHTTPInfo{Addr: "127.0.0.1:1", Scheme: "https", TLS: i%2 == 0})
		}
	}()
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := f.m.NewHTTPPrincipal("tok-race-"+newID(4), hostapi.RoleOwner)
			for j := 0; j < 50; j++ {
				_, _ = f.m.Hello(p, hostapi.WireHelloParams{Version: hostapi.Version})
				_ = f.m.HostStatus()
				_ = f.m.Config()
				_ = f.m.PrincipalCapabilities(p)
			}
		}()
	}
	wg.Wait()
}

// TestShutdownHookFanoutOrder pins the §6.4 step 1 hook point: after the
// server.shutdown control frame is published, Config.OnServerShutdown runs and
// then every AddShutdownHook hook in registration order exactly once — before
// any session is cancelled — and a second Shutdown does not re-run them.
func TestShutdownHookFanoutOrder(t *testing.T) {
	var (
		mu    sync.Mutex
		order []string
	)
	record := func(step string) {
		mu.Lock()
		order = append(order, step)
		mu.Unlock()
	}
	f := newFixture(t, func(c *Config) {
		c.OnServerShutdown = func(reason string) { record("on-server-shutdown:" + reason) }
		c.SessionCloseGrace = 2 * time.Second
	})
	f.m.AddShutdownHook(func(reason string) { record("hook1:" + reason) })
	f.m.AddShutdownHook(nil) // ignored
	f.m.AddShutdownHook(func(reason string) { record("hook2:" + reason) })
	f.m.AddShutdownHook(func(reason string) { record("hook3:" + reason) })

	lease := f.localLease()
	created := f.create(lease)
	host := f.factory.last()
	host.setOnClose(func() { record("host.close") })
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("create returned no subscription")
	}
	release := host.blockClose()

	done := make(chan hostapi.WireShutdownResult, 1)
	go func() { done <- f.m.Shutdown(context.Background(), hostapi.ShutdownReasonSignal) }()

	// The callback and every hook ran while host.Close is still blocked: the
	// hook point is before any session is cancelled.
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(order) == 4
	})
	// The server.shutdown frame was published before the callbacks ran.
	frame := nextFrame(t, sub)
	if frame.Event == nil || frame.Event.Type != hostapi.EventTypeServerShutdown {
		t.Fatalf("first frame during shutdown = %+v, want server.shutdown", frame.Event)
	}
	var data hostapi.WireServerShutdownData
	eventData(t, frame.Event, &data)
	if data.Reason != hostapi.ShutdownReasonSignal {
		t.Fatalf("server.shutdown reason = %q, want %q", data.Reason, hostapi.ShutdownReasonSignal)
	}
	mu.Lock()
	got := append([]string(nil), order...)
	mu.Unlock()
	want := []string{
		"on-server-shutdown:signal",
		"hook1:signal",
		"hook2:signal",
		"hook3:signal",
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("shutdown hook order = %v, want %v", got, want)
	}

	release()
	res := <-done
	if !res.OK || res.TimedOut {
		t.Fatalf("Shutdown = %+v, want ok", res)
	}
	mu.Lock()
	got = append([]string(nil), order...)
	mu.Unlock()
	if len(got) != 5 || got[4] != "host.close" {
		t.Fatalf("shutdown order = %v, want host.close after the hooks", got)
	}

	// A second Shutdown does not re-run the hooks.
	if again := f.m.Shutdown(context.Background(), hostapi.ShutdownReasonShutdown); !again.OK {
		t.Fatalf("second Shutdown = %+v, want ok", again)
	}
	mu.Lock()
	got = append([]string(nil), order...)
	mu.Unlock()
	if len(got) != 5 {
		t.Fatalf("second Shutdown re-ran hooks: %v", got)
	}
}
