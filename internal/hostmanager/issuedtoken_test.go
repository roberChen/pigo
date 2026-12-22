// This file pins the dynamic token registry and `host.issueToken`
// (spec-host-standard-interface §4.3 host.issueToken, §5.4 item 9, TC-SEC-019):
// role validation and the observer refusal, the requested ∩ caller capability
// intersection, the `sessionIds` scope (issuance and later enforcement), ttlMs
// clamping and expiry, the bounded registry, and the rule that the token value
// never leaves the success response.
package hostmanager

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
)

// issueTokenReq calls host.issueToken through the rpc entry and returns the
// typed wire result.
func issueTokenReq(t *testing.T, f *fixture, lease string, params hostapi.WireIssueTokenParams) hostapi.WireIssueTokenResult {
	t.Helper()
	res := f.mustCall(lease, hostapi.MethodHostIssueToken, params)
	out, ok := res.(hostapi.WireIssueTokenResult)
	if !ok {
		t.Fatalf("host.issueToken returned %T", res)
	}
	if out.Token == "" {
		t.Fatal("host.issueToken returned an empty token")
	}
	return out
}

// resolveIssued resolves an issued token through the manager registry and
// requires the principal to exist.
func resolveIssued(t *testing.T, f *fixture, token string) *Principal {
	t.Helper()
	p, ok := f.m.ResolveIssuedToken(token)
	if !ok || p == nil {
		t.Fatalf("ResolveIssuedToken(%d chars) = (%v, %v), want a live principal", len(token), p, ok)
	}
	return p
}

// countCapability reports how many times capability appears in list.
func countCapability(list []string, capability string) int {
	n := 0
	for _, c := range list {
		if c == capability {
			n++
		}
	}
	return n
}

// TestIssueTokenRoleValidation pins the role gate of §4.3: role must be one of
// the two wire roles (an empty or unknown value is INVALID_PARAMS, never
// defaulted), and an observer caller never reaches the operation.
func TestIssueTokenRoleValidation(t *testing.T) {
	f := newFixture(t)
	owner := f.localLease()
	now := f.clock.Now()

	invalid := []string{"", "   ", "admin", "root", "Owner", "owner observer", "superuser"}
	for _, role := range invalid {
		_, err := f.call(owner, hostapi.MethodHostIssueToken, hostapi.WireIssueTokenParams{Role: role})
		if code := errCodeOf(t, err); code != hostapi.CodeInvalidParams {
			t.Fatalf("role %q: code = %d, want INVALID_PARAMS", role, code)
		}
	}

	// Both wire roles are minted as requested; surrounding whitespace is
	// trimmed and the resolved principal carries the exact role.
	for _, tc := range []struct {
		role string
		want string
	}{
		{"owner", hostapi.RoleOwner},
		{"observer", hostapi.RoleObserver},
		{"  owner  ", hostapi.RoleOwner},
		{"\tobserver", hostapi.RoleObserver},
	} {
		res := issueTokenReq(t, f, owner, hostapi.WireIssueTokenParams{Role: tc.role})
		p := resolveIssued(t, f, res.Token)
		if p.Role != tc.want {
			t.Fatalf("requested role %q resolved as %q, want %q", tc.role, p.Role, tc.want)
		}
		if p.Transport != transportHTTP {
			t.Fatalf("issued principal transport = %q, want %q", p.Transport, transportHTTP)
		}
		if !res.ExpiresAt.After(now) {
			t.Fatalf("expiry %v is not after now %v", res.ExpiresAt, now)
		}
	}

	// An observer caller is refused by the role gate before role validation and
	// before the operation runs, whatever role it asks for.
	obsP := f.m.NewHTTPPrincipal("obs-caller", hostapi.RoleObserver)
	obs := f.hello(obsP)
	if _, err := f.call(obs, hostapi.MethodHostIssueToken, hostapi.WireIssueTokenParams{Role: hostapi.RoleOwner}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
		t.Fatalf("observer issuing an owner token: code = %d, want ERR_FORBIDDEN", errCodeOf(t, err))
	}
	if _, err := f.call(obs, hostapi.MethodHostIssueToken, hostapi.WireIssueTokenParams{Role: hostapi.RoleObserver}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
		t.Fatalf("observer issuing an observer token: code = %d, want ERR_FORBIDDEN", errCodeOf(t, err))
	}
}

// TestIssueTokenCapabilityIntersection pins the §4.3 intersection rule: the new
// token holds requested ∩ caller-granted, deduplicated, never a capability the
// caller itself did not hold.
func TestIssueTokenCapabilityIntersection(t *testing.T) {
	f := newFixture(t)

	t.Run("full local caller narrows to the request", func(t *testing.T) {
		caller := f.localLease()
		res := issueTokenReq(t, f, caller, hostapi.WireIssueTokenParams{
			Role:         hostapi.RoleOwner,
			Capabilities: []string{hostapi.CapInvoke, hostapi.CapHistory, "not.a.real.capability"},
		})
		p := resolveIssued(t, f, res.Token)
		if !p.Can(hostapi.CapInvoke) || !p.Can(hostapi.CapHistory) {
			t.Fatalf("granted capabilities = %v, want invoke and history", p.Capabilities)
		}
		if hostapi.HasCapability(p.Capabilities, "not.a.real.capability") {
			t.Fatalf("granted an unknown capability: %v", p.Capabilities)
		}
		// A capability the caller holds but did not ask for is not granted.
		if hostapi.HasCapability(p.Capabilities, hostapi.CapShell) {
			t.Fatalf("granted shell without it being requested: %v", p.Capabilities)
		}
		// shell is a capability of a local caller; requesting it narrows to it,
		// but the host switch still gates /sh (AllowShell is the AND of the
		// configured switch and the capability).
		shellRes := issueTokenReq(t, f, caller, hostapi.WireIssueTokenParams{
			Role:         hostapi.RoleOwner,
			Capabilities: []string{hostapi.CapShell},
		})
		shellP := resolveIssued(t, f, shellRes.Token)
		if !hostapi.HasCapability(shellP.Capabilities, hostapi.CapShell) {
			t.Fatalf("shell was requested from a caller holding it: %v", shellP.Capabilities)
		}
		if shellP.AllowShell {
			t.Fatal("issued token was allowed /sh although --http-allow-shell is off")
		}
	})

	t.Run("narrow HTTP caller cannot widen", func(t *testing.T) {
		// An HTTP owner with no optional capability grants holds only the
		// baseline set (observer/queue/permission/ask/client.detach + the owner's
		// tools.attach). Its owner role still reads history, so `history` is
		// delegatable by role; the string-gated optional capabilities it does not
		// hold are not.
		narrowP := f.m.NewHTTPPrincipal("narrow-http-owner", hostapi.RoleOwner)
		narrow := f.hello(narrowP)
		res := issueTokenReq(t, f, narrow, hostapi.WireIssueTokenParams{
			Role: hostapi.RoleOwner,
			Capabilities: []string{
				hostapi.CapInvoke, hostapi.CapHistory, hostapi.CapShell, hostapi.CapModelsFetch,
				hostapi.CapToolsAttach, hostapi.CapClientDetach,
			},
		})
		p := resolveIssued(t, f, res.Token)
		for _, wantAbsent := range []string{hostapi.CapInvoke, hostapi.CapShell, hostapi.CapModelsFetch} {
			if hostapi.HasCapability(p.Capabilities, wantAbsent) {
				t.Fatalf("narrow caller widened the grant to %s: %v", wantAbsent, p.Capabilities)
			}
		}
		// The string-gated capabilities the narrow caller really holds survive
		// the intersection, and the owner's role-derived history is narrowed in.
		for _, want := range []string{hostapi.CapToolsAttach, hostapi.CapClientDetach, hostapi.CapHistory} {
			if !hostapi.HasCapability(p.Capabilities, want) {
				t.Fatalf("capability %s was delegatable by the caller but dropped: %v", want, p.Capabilities)
			}
		}
		// The gate agrees with the resolved principal: invoke is not granted.
		// The gate agrees with the resolved principal: a token minted from this
		// caller cannot invoke either, because the caller holds no invoke.
		minted := issueTokenReq(t, f, narrow, hostapi.WireIssueTokenParams{
			Role: hostapi.RoleOwner, Capabilities: []string{hostapi.CapInvoke},
		})
		mintedLease := f.hello(resolveIssued(t, f, minted.Token))
		sessionID := f.create(f.localLease()).Session.ID
		if _, err := f.call(mintedLease, hostapi.MethodSessionInvoke, hostapi.WireSessionInvokeParams{
			SessionID: sessionID, Line: "/status",
		}); errCodeOf(t, err) != hostapi.ErrCodeUnavailable {
			t.Fatalf("invoke on a token minted without invoke: code = %d, want ERR_UNAVAILABLE", errCodeOf(t, err))
		}
	})

	t.Run("empty request and duplicates", func(t *testing.T) {
		caller := f.localLease()
		empty := issueTokenReq(t, f, caller, hostapi.WireIssueTokenParams{Role: hostapi.RoleOwner})
		ep := resolveIssued(t, f, empty.Token)
		for _, extra := range []string{hostapi.CapInvoke, hostapi.CapHistory, hostapi.CapShell} {
			if hostapi.HasCapability(ep.Capabilities, extra) {
				t.Fatalf("empty capability request granted %s: %v", extra, ep.Capabilities)
			}
		}
		dup := issueTokenReq(t, f, caller, hostapi.WireIssueTokenParams{
			Role:         hostapi.RoleOwner,
			Capabilities: []string{hostapi.CapInvoke, hostapi.CapInvoke, hostapi.CapInvoke},
		})
		dp := resolveIssued(t, f, dup.Token)
		if n := countCapability(dp.Capabilities, hostapi.CapInvoke); n != 1 {
			t.Fatalf("invoke appears %d times in %v, want once", n, dp.Capabilities)
		}
	})
}

// TestIssueTokenHTTPOwnerDelegatesHistoryToObserver pins the §5.4 item 9
// refinement of TC-SEC-019: an HTTP owner principal does not carry the history
// string (NewHTTPPrincipal adds it only when the token presents it), yet its
// owner role already reads history through CanReadHistory(). It may therefore
// narrow that role-derived read into an issued observer token carrying
// CapHistory; the resolved observer+history principal then passes session.history
// through the needHistory gate while session.prompt stays forbidden.
func TestIssueTokenHTTPOwnerDelegatesHistoryToObserver(t *testing.T) {
	f := newFixture(t)

	httpOwner := f.m.NewHTTPPrincipal("http-owner-no-history-string", hostapi.RoleOwner)
	if hostapi.HasCapability(httpOwner.Capabilities, hostapi.CapHistory) {
		t.Fatalf("fixture HTTP owner unexpectedly carries the history string: %v", httpOwner.Capabilities)
	}
	ownerLease := f.hello(httpOwner)
	sessionID := f.create(ownerLease).Session.ID

	// The owner delegates only history, and only as an observer token: the
	// issued principal must not gain the owner role just because the caller has
	// it.
	res := issueTokenReq(t, f, ownerLease, hostapi.WireIssueTokenParams{
		Role:         hostapi.RoleObserver,
		Capabilities: []string{hostapi.CapHistory},
	})
	obsP := resolveIssued(t, f, res.Token)
	if obsP.Role != hostapi.RoleObserver {
		t.Fatalf("issued token role = %q, want observer", obsP.Role)
	}
	if !obsP.CanReadHistory() {
		t.Fatalf("issued observer with history cannot read history: %v", obsP.Capabilities)
	}
	if obsP.IsOwner() {
		t.Fatalf("issued observer token still reports as owner: %+v", obsP)
	}
	for _, extra := range []string{hostapi.CapInvoke, hostapi.CapShell, hostapi.CapModelsFetch} {
		if hostapi.HasCapability(obsP.Capabilities, extra) {
			t.Fatalf("history-only delegation widened the token to %s: %v", extra, obsP.Capabilities)
		}
	}

	obsLease := f.hello(obsP)
	attached := resumeResult(t, f, obsLease, hostapi.WireSessionResumeParams{
		SessionID:      sessionID,
		Mode:           hostapi.ResumeModeObserver,
		Subscribe:      ptrBool(false),
		IncludeHistory: ptrBool(false),
	})
	if attached.Role != hostapi.RoleObserver {
		t.Fatalf("observer resume role = %q, want observer", attached.Role)
	}

	// session.history is gated by needHistory → CanReadHistory: observer +
	// history is admitted (§5.4.4).
	historyResult(t, f, obsLease, hostapi.WireSessionHistoryParams{SessionID: sessionID})

	// session.prompt is owner-gated; the observer+history token must stay out.
	_, promptErr := f.call(obsLease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: sessionID, Text: "hi", ClientPromptID: "p1",
	})
	if code := errCodeOf(t, promptErr); code != hostapi.ErrCodeForbidden {
		t.Fatalf("session.prompt on an observer token: code = %d, want ERR_FORBIDDEN", code)
	}
}

// TestIssueTokenSessionScope pins `sessionIds` (§4.3): it may only name
// sessions the caller can already reach, a refusal does not say which id
// failed, a malformed id is INVALID_PARAMS, and the scope is enforced on every
// later call the issued token makes.
func TestIssueTokenSessionScope(t *testing.T) {
	t.Run("scope is enforced on later calls", func(t *testing.T) {
		f := newFixture(t)
		issuer := f.localLease()
		s1 := f.create(issuer).Session.ID
		s2 := f.create(issuer).Session.ID

		res := issueTokenReq(t, f, issuer, hostapi.WireIssueTokenParams{
			Role:       hostapi.RoleOwner,
			SessionIDs: []string{s1},
		})
		p := resolveIssued(t, f, res.Token)
		if len(p.SessionIDs) != 1 || p.SessionIDs[0] != s1 {
			t.Fatalf("resolved scope = %v, want [%s]", p.SessionIDs, s1)
		}
		// Release the issuer so both sessions are ownerless and the scoped token
		// can take over S1 while S2 stays reachable for a same-role lease that is
		// not scoped.
		f.m.ReleaseLease(issuer)
		scoped := f.hello(p)

		// Out of scope: every session-addressed call is refused with
		// ERR_FORBIDDEN before the session is looked up or touched.
		for _, call := range []struct {
			method string
			params any
		}{
			{hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: s2}},
			{hostapi.MethodSessionHistory, hostapi.WireSessionHistoryParams{SessionID: s2}},
			{hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{SessionID: s2, Mode: hostapi.ResumeModeOwner}},
			{hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{SessionID: s2, Mode: hostapi.ResumeModeObserver}},
			{hostapi.MethodSessionPrompt, hostapi.WirePromptParams{SessionID: s2, Text: "hi", ClientPromptID: "p-1"}},
			{hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: s2}},
			{hostapi.MethodSessionDetach, hostapi.WireSessionIDParams{SessionID: s2}},
		} {
			_, err := f.call(scoped, call.method, call.params)
			if code := errCodeOf(t, err); code != hostapi.ErrCodeForbidden {
				t.Fatalf("%s out of scope: code = %d, want ERR_FORBIDDEN", call.method, code)
			}
		}
		// The refused resumes left S2 ownerless: an unscoped lease takes it.
		unscoped := f.localLease()
		stateOf(t, f, unscoped, s2)

		// In scope: the token takes over S1 and reads it.
		resumeResult(t, f, scoped, hostapi.WireSessionResumeParams{
			SessionID:      s1,
			Mode:           hostapi.ResumeModeOwner,
			Subscribe:      ptrBool(false),
			IncludeHistory: ptrBool(false),
		})
		stateOf(t, f, scoped, s1)
		if _, err := f.call(scoped, hostapi.MethodSessionHistory, hostapi.WireSessionHistoryParams{SessionID: s1}); err != nil {
			t.Fatalf("session.history of the scoped session: %v", err)
		}
		// session.list is filtered by the scope too: S2 stays out of sight even
		// though it is ownerless and live.
		list := f.mustCall(scoped, hostapi.MethodSessionList, hostapi.WireSessionListParams{}).(hostapi.WireListSessionsResult)
		ids := make([]string, 0, len(list.Sessions))
		for _, s := range list.Sessions {
			ids = append(ids, s.ID)
		}
		if len(ids) != 1 || ids[0] != s1 {
			t.Fatalf("session.list for the scoped token = %v, want only [%s]", ids, s1)
		}

		// A session-scoped token cannot create sessions either: a new id could
		// never be inside its scope.
		if _, err := f.call(scoped, hostapi.MethodSessionCreate, hostapi.WireSessionCreateParams{}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
			t.Fatalf("session.create on a session-scoped token: code = %d, want ERR_FORBIDDEN", errCodeOf(t, err))
		}
		// The scope is per token: the unscoped lease still sees S2 (S1 now
		// belongs to the scoped token's lease).
		stateOf(t, f, unscoped, s2)

		// Nothing in the refusal message tells the scoped token that S2 exists.
		_, serr := f.call(scoped, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: s2})
		if serr == nil || strings.Contains(serr.Error(), s2) {
			t.Fatalf("out-of-scope refusal = %v, want a message that carries no session id", serr)
		}
	})

	t.Run("closed session outside the scope is still forbidden", func(t *testing.T) {
		f := newFixture(t)
		issuer := f.localLease()
		s1 := f.create(issuer).Session.ID
		s2 := f.create(issuer).Session.ID
		res := issueTokenReq(t, f, issuer, hostapi.WireIssueTokenParams{
			Role: hostapi.RoleOwner, SessionIDs: []string{s1},
		})
		scoped := f.hello(resolveIssued(t, f, res.Token))
		// The issuer finalizes S2, so its close result sits in the bounded
		// close cache. The scoped token must not be able to read it back: a
		// cached result is still a fact about a session outside its scope
		// (§4.3, §5.4 item 9).
		f.mustCall(issuer, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: s2})
		_, err := f.call(scoped, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: s2})
		if code := errCodeOf(t, err); code != hostapi.ErrCodeForbidden {
			t.Fatalf("out-of-scope close of a finalized session: code = %d, want ERR_FORBIDDEN", code)
		}
		if err != nil && strings.Contains(err.Error(), s2) {
			t.Fatalf("out-of-scope refusal names the session: %v", err)
		}
	})

	t.Run("observer scope", func(t *testing.T) {
		f := newFixture(t)
		issuer := f.localLease()
		s1 := f.create(issuer).Session.ID
		s2 := f.create(issuer).Session.ID
		res := issueTokenReq(t, f, issuer, hostapi.WireIssueTokenParams{
			Role:       hostapi.RoleObserver,
			SessionIDs: []string{s1},
		})
		obs := f.hello(resolveIssued(t, f, res.Token))
		// An observer token may observe the session in its scope.
		attached := resumeResult(t, f, obs, hostapi.WireSessionResumeParams{
			SessionID: s1, Mode: hostapi.ResumeModeObserver,
			IncludeHistory: ptrBool(false), Subscribe: ptrBool(true),
		})
		if attached.Role != hostapi.RoleObserver {
			t.Fatalf("observer scoped resume role = %q, want observer", attached.Role)
		}
		if _, err := f.call(obs, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: s1}); err != nil {
			t.Fatalf("observer scoped token reading S1 state: %v", err)
		}
		if _, err := f.call(obs, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: s2}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
			t.Fatalf("observer scoped token reading S2 state: code = %d, want ERR_FORBIDDEN", errCodeOf(t, err))
		}
		if _, err := f.call(obs, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
			SessionID: s2, Mode: hostapi.ResumeModeObserver,
		}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
			t.Fatalf("observer scoped token observing S2: code = %d, want ERR_FORBIDDEN", errCodeOf(t, err))
		}
	})

	t.Run("dedup, empty and unrestricted", func(t *testing.T) {
		f := newFixture(t)
		issuer := f.localLease()
		s1 := f.create(issuer).Session.ID
		dupRes := issueTokenReq(t, f, issuer, hostapi.WireIssueTokenParams{
			Role: hostapi.RoleOwner, SessionIDs: []string{s1, s1, s1},
		})
		if p := resolveIssued(t, f, dupRes.Token); len(p.SessionIDs) != 1 || p.SessionIDs[0] != s1 {
			t.Fatalf("duplicate sessionIds scope = %v, want [%s]", p.SessionIDs, s1)
		}
		emptyRes := issueTokenReq(t, f, issuer, hostapi.WireIssueTokenParams{
			Role: hostapi.RoleOwner, SessionIDs: []string{},
		})
		if p := resolveIssued(t, f, emptyRes.Token); len(p.SessionIDs) != 0 {
			t.Fatalf("empty sessionIds became a scope: %v", p.SessionIDs)
		}
	})

	t.Run("inaccessible and unknown ids share one refusal", func(t *testing.T) {
		f := newFixture(t)
		issuer := f.localLease()
		mine := f.create(issuer).Session.ID
		otherLease := f.localLease()
		other := f.create(otherLease).Session.ID

		var msgs []string
		for _, ids := range [][]string{
			{other},
			{mine, other},
			{"session-that-does-not-exist"},
			{other, "session-that-does-not-exist"},
		} {
			_, err := f.call(issuer, hostapi.MethodHostIssueToken, hostapi.WireIssueTokenParams{
				Role: hostapi.RoleOwner, SessionIDs: ids,
			})
			if code := errCodeOf(t, err); code != hostapi.ErrCodeForbidden {
				t.Fatalf("sessionIds %v: code = %d, want ERR_FORBIDDEN", ids, code)
			}
			for _, id := range ids {
				if strings.Contains(err.Error(), id) {
					t.Fatalf("refusal leaked the session id %q: %v", id, err)
				}
			}
			msgs = append(msgs, err.Error())
		}
		for i := 1; i < len(msgs); i++ {
			if msgs[i] != msgs[0] {
				t.Fatalf("refusals differ, which lets a caller probe other clients' sessions: %q vs %q", msgs[0], msgs[i])
			}
		}
	})

	t.Run("malformed ids are INVALID_PARAMS", func(t *testing.T) {
		f := newFixture(t)
		issuer := f.localLease()
		for _, bad := range []string{"", "../escape", "a/b", "a\\b", ".", "..", "/absolute/path", "x\x01y", "x\x00y", strings.Repeat("s", maxSessionIDBytes+1)} {
			_, err := f.call(issuer, hostapi.MethodHostIssueToken, hostapi.WireIssueTokenParams{
				Role: hostapi.RoleOwner, SessionIDs: []string{bad},
			})
			if code := errCodeOf(t, err); code != hostapi.CodeInvalidParams {
				t.Fatalf("malformed session id %q: code = %d, want INVALID_PARAMS", bad, code)
			}
			if bad != "" && strings.Contains(err.Error(), bad) {
				t.Fatalf("malformed id refusal echoed the value %q: %v", bad, err)
			}
		}
	})

	t.Run("persisted transcripts inside the cwd allowlist", func(t *testing.T) {
		f := newFixture(t)
		// An HTTP owner principal is subject to the cwd allowlist (the startup
		// cwd by default); the local socket principal is unrestricted.
		httpP := f.m.NewHTTPPrincipal("scoped-http-owner", hostapi.RoleOwner)
		httpLeaseID := f.hello(httpP)

		inside := writePersistedSession(t, f, "persist-inside", "fake-model", "hello inside")
		outsideCwd := t.TempDir()
		outside := writePersistedSessionAt(t, f, "persist-outside", outsideCwd, "fake-model", "hello outside")

		// Inside the allowlist: the persisted transcript is reachable, so a
		// token may be scoped to it.
		res := issueTokenReq(t, f, httpLeaseID, hostapi.WireIssueTokenParams{
			Role: hostapi.RoleOwner, SessionIDs: []string{inside},
		})
		if p := resolveIssued(t, f, res.Token); len(p.SessionIDs) != 1 || p.SessionIDs[0] != inside {
			t.Fatalf("persisted scope = %v, want [%s]", p.SessionIDs, inside)
		}
		// Outside the allowlist: refused like any other inaccessible session.
		if _, err := f.call(httpLeaseID, hostapi.MethodHostIssueToken, hostapi.WireIssueTokenParams{
			Role: hostapi.RoleOwner, SessionIDs: []string{outside},
		}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
			t.Fatalf("persisted transcript outside the allowlist: code = %d, want ERR_FORBIDDEN", errCodeOf(t, err))
		}
		// The unrestricted local socket principal can scope to either.
		local := f.localLease()
		localRes := issueTokenReq(t, f, local, hostapi.WireIssueTokenParams{
			Role: hostapi.RoleOwner, SessionIDs: []string{outside},
		})
		if p := resolveIssued(t, f, localRes.Token); len(p.SessionIDs) != 1 || p.SessionIDs[0] != outside {
			t.Fatalf("local persisted scope = %v, want [%s]", p.SessionIDs, outside)
		}
	})
}

// TestIssueTokenSessionScopeCannotWiden pins the fail-closed half of §4.3:
// a session-scoped caller may only issue a subset of its own scope (possibly
// the whole scope), an omitted/empty sessionIds request is refused instead of
// minting an unscoped token, and the newly issued token's scope is enforced
// like any other.
func TestIssueTokenSessionScopeCannotWiden(t *testing.T) {
	t.Run("scoped caller cannot name an out-of-scope ownerless session", func(t *testing.T) {
		f := newFixture(t)
		issuer := f.localLease()
		s1 := f.create(issuer).Session.ID
		s2 := f.create(issuer).Session.ID
		res := issueTokenReq(t, f, issuer, hostapi.WireIssueTokenParams{
			Role: hostapi.RoleOwner, SessionIDs: []string{s1},
		})
		scopedP := resolveIssued(t, f, res.Token)
		// Make S2 ownerless: it is then visibleTo any lease, so without the
		// principal-scope gate in sessionAccessible it would have been issuable.
		f.m.ReleaseLease(issuer)
		scoped := f.hello(scopedP)

		_, err := f.call(scoped, hostapi.MethodHostIssueToken, hostapi.WireIssueTokenParams{
			Role: hostapi.RoleOwner, SessionIDs: []string{s2},
		})
		if code := errCodeOf(t, err); code != hostapi.ErrCodeForbidden {
			t.Fatalf("scoped caller issuing [s2]: code = %d, want ERR_FORBIDDEN", code)
		}
		if err != nil && strings.Contains(err.Error(), s2) {
			t.Fatalf("out-of-scope issuance leaked the session id %q: %v", s2, err)
		}
	})

	t.Run("scoped caller cannot issue an unscoped token", func(t *testing.T) {
		f := newFixture(t)
		issuer := f.localLease()
		s1 := f.create(issuer).Session.ID
		res := issueTokenReq(t, f, issuer, hostapi.WireIssueTokenParams{
			Role: hostapi.RoleOwner, SessionIDs: []string{s1},
		})
		scoped := f.hello(resolveIssued(t, f, res.Token))

		for _, params := range []hostapi.WireIssueTokenParams{
			{Role: hostapi.RoleOwner},
			{Role: hostapi.RoleOwner, SessionIDs: []string{}},
		} {
			_, err := f.call(scoped, hostapi.MethodHostIssueToken, params)
			if code := errCodeOf(t, err); code != hostapi.ErrCodeForbidden {
				t.Fatalf("scoped caller issuing %+v: code = %d, want ERR_FORBIDDEN", params, code)
			}
		}
	})

	t.Run("scoped caller can issue a subset token", func(t *testing.T) {
		f := newFixture(t)
		issuer := f.localLease()
		s1 := f.create(issuer).Session.ID
		s2 := f.create(issuer).Session.ID
		res := issueTokenReq(t, f, issuer, hostapi.WireIssueTokenParams{
			Role: hostapi.RoleOwner, SessionIDs: []string{s1},
		})
		scoped := f.hello(resolveIssued(t, f, res.Token))
		// Release the issuer so both sessions are ownerless and the newly issued
		// scoped lease can reach S1 while S2 stays out of scope.
		f.m.ReleaseLease(issuer)

		sub := issueTokenReq(t, f, scoped, hostapi.WireIssueTokenParams{
			Role: hostapi.RoleOwner, SessionIDs: []string{s1},
		})
		subP := resolveIssued(t, f, sub.Token)
		if len(subP.SessionIDs) != 1 || subP.SessionIDs[0] != s1 {
			t.Fatalf("subset token scope = %v, want [%s]", subP.SessionIDs, s1)
		}
		subLease := f.hello(subP)
		stateOf(t, f, subLease, s1)
		if _, err := f.call(subLease, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: s2}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
			t.Fatalf("subset token reading S2: code = %d, want ERR_FORBIDDEN", errCodeOf(t, err))
		}
	})

	t.Run("scoped caller can issue an observer subset token", func(t *testing.T) {
		f := newFixture(t)
		issuer := f.localLease()
		s1 := f.create(issuer).Session.ID
		res := issueTokenReq(t, f, issuer, hostapi.WireIssueTokenParams{
			Role: hostapi.RoleOwner, SessionIDs: []string{s1},
		})
		scoped := f.hello(resolveIssued(t, f, res.Token))
		// Release the issuer so S1 is ownerless and the scoped lease can reach
		// it while it is still inside the caller's scope.
		f.m.ReleaseLease(issuer)

		sub := issueTokenReq(t, f, scoped, hostapi.WireIssueTokenParams{
			Role:         hostapi.RoleObserver,
			SessionIDs:   []string{s1},
			Capabilities: []string{hostapi.CapHistory},
		})
		subP := resolveIssued(t, f, sub.Token)
		if subP.Role != hostapi.RoleObserver {
			t.Fatalf("observer subset token role = %q, want observer", subP.Role)
		}
		if len(subP.SessionIDs) != 1 || subP.SessionIDs[0] != s1 {
			t.Fatalf("observer subset token scope = %v, want [%s]", subP.SessionIDs, s1)
		}
		subLease := f.hello(subP)
		historyResult(t, f, subLease, hostapi.WireSessionHistoryParams{SessionID: s1})
		if _, err := f.call(subLease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
			SessionID: s1, Text: "hi", ClientPromptID: "p1",
		}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
			t.Fatalf("observer subset token prompting S1: code = %d, want ERR_FORBIDDEN", errCodeOf(t, err))
		}
	})

	t.Run("scoped caller's duplicate session ids are deduplicated", func(t *testing.T) {
		f := newFixture(t)
		issuer := f.localLease()
		s1 := f.create(issuer).Session.ID
		res := issueTokenReq(t, f, issuer, hostapi.WireIssueTokenParams{
			Role: hostapi.RoleOwner, SessionIDs: []string{s1},
		})
		scoped := f.hello(resolveIssued(t, f, res.Token))
		f.m.ReleaseLease(issuer)

		sub := issueTokenReq(t, f, scoped, hostapi.WireIssueTokenParams{
			Role: hostapi.RoleOwner, SessionIDs: []string{s1, s1},
		})
		subP := resolveIssued(t, f, sub.Token)
		if len(subP.SessionIDs) != 1 || subP.SessionIDs[0] != s1 {
			t.Fatalf("duplicate sessionIds scope = %v, want [%s]", subP.SessionIDs, s1)
		}
	})

	t.Run("scoped caller's malformed ids are INVALID_PARAMS", func(t *testing.T) {
		f := newFixture(t)
		issuer := f.localLease()
		s1 := f.create(issuer).Session.ID
		res := issueTokenReq(t, f, issuer, hostapi.WireIssueTokenParams{
			Role: hostapi.RoleOwner, SessionIDs: []string{s1},
		})
		scoped := f.hello(resolveIssued(t, f, res.Token))

		_, err := f.call(scoped, hostapi.MethodHostIssueToken, hostapi.WireIssueTokenParams{
			Role: hostapi.RoleOwner, SessionIDs: []string{"../bad"},
		})
		if code := errCodeOf(t, err); code != hostapi.CodeInvalidParams {
			t.Fatalf("scoped caller with malformed session id: code = %d, want INVALID_PARAMS", code)
		}
		if strings.Contains(err.Error(), "../bad") {
			t.Fatalf("malformed id refusal echoed the value: %v", err)
		}
	})

	t.Run("scoped caller cannot issue an in-scope but unreachable id", func(t *testing.T) {
		f := newFixture(t)
		issuer := f.localLease()
		s1 := f.create(issuer).Session.ID
		res := issueTokenReq(t, f, issuer, hostapi.WireIssueTokenParams{
			Role: hostapi.RoleOwner, SessionIDs: []string{s1},
		})
		scoped := f.hello(resolveIssued(t, f, res.Token))
		// Keep S1 owned by the issuer: it is inside the caller's principal scope
		// but not visible to the caller's lease, so issuance must refuse it
		// exactly like an unreachable session.
		_, err := f.call(scoped, hostapi.MethodHostIssueToken, hostapi.WireIssueTokenParams{
			Role: hostapi.RoleOwner, SessionIDs: []string{s1},
		})
		if code := errCodeOf(t, err); code != hostapi.ErrCodeForbidden {
			t.Fatalf("scoped caller issuing [s1] while it is owned elsewhere: code = %d, want ERR_FORBIDDEN", code)
		}
		if err != nil && strings.Contains(err.Error(), s1) {
			t.Fatalf("in-scope but unreachable issuance leaked the session id %q: %v", s1, err)
		}
	})

	t.Run("unscoped local caller can still issue an unscoped token", func(t *testing.T) {
		f := newFixture(t)
		local := f.localLease()
		res := issueTokenReq(t, f, local, hostapi.WireIssueTokenParams{Role: hostapi.RoleOwner})
		p := resolveIssued(t, f, res.Token)
		if len(p.SessionIDs) != 0 {
			t.Fatalf("unscoped caller's omitted sessionIds became a scope: %v", p.SessionIDs)
		}
	})
}

// TestIssueTokenTTLClamping pins the ttlMs rules of §4.3: omitted or
// non-positive means the protocol default (10m), a request is clamped to
// IssuedTokenTTL, and an absurd value cannot overflow the duration or escape
// the clamp.
func TestIssueTokenTTLClamping(t *testing.T) {
	cases := []struct {
		name   string
		maxTTL time.Duration // zero keeps the default 24h maximum
		reqMs  int
		want   time.Duration
	}{
		{name: "default 24h max: omitted", maxTTL: 0, reqMs: 0, want: 10 * time.Minute},
		{name: "default 24h max: negative", maxTTL: 0, reqMs: -5, want: 10 * time.Minute},
		{name: "default 24h max: below default", maxTTL: 0, reqMs: 30_000, want: 30 * time.Second},
		{name: "default 24h max: fifteen minutes", maxTTL: 0, reqMs: 15 * 60 * 1000, want: 15 * time.Minute},
		{name: "default 24h max: at the max", maxTTL: 0, reqMs: 24 * 60 * 60 * 1000, want: 24 * time.Hour},
		{name: "default 24h max: above the max", maxTTL: 0, reqMs: 25 * 60 * 60 * 1000, want: 24 * time.Hour},
		{name: "default 24h max: absurd", maxTTL: 0, reqMs: 1 << 62, want: 24 * time.Hour},

		{name: "3m max: omitted clamps the default", maxTTL: 3 * time.Minute, reqMs: 0, want: 3 * time.Minute},
		{name: "3m max: negative clamps the default", maxTTL: 3 * time.Minute, reqMs: -1, want: 3 * time.Minute},
		{name: "3m max: honoured below", maxTTL: 3 * time.Minute, reqMs: 30_000, want: 30 * time.Second},
		{name: "3m max: clamped above", maxTTL: 3 * time.Minute, reqMs: 10 * 60 * 1000, want: 3 * time.Minute},
		{name: "3m max: exact", maxTTL: 3 * time.Minute, reqMs: 3 * 60 * 1000, want: 3 * time.Minute},
		{name: "3m max: absurd", maxTTL: 3 * time.Minute, reqMs: 1 << 62, want: 3 * time.Minute},

		{name: "20m max: default stays 10m", maxTTL: 20 * time.Minute, reqMs: 0, want: 10 * time.Minute},
		{name: "20m max: above the default", maxTTL: 20 * time.Minute, reqMs: 15 * 60 * 1000, want: 15 * time.Minute},
		{name: "20m max: clamped", maxTTL: 20 * time.Minute, reqMs: 60 * 60 * 1000, want: 20 * time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mutate []func(*Config)
			if tc.maxTTL > 0 {
				maxTTL := tc.maxTTL
				mutate = append(mutate, func(c *Config) { c.IssuedTokenTTL = maxTTL })
			}
			f := newFixture(t, mutate...)
			lease := f.localLease()
			now := f.clock.Now()
			res := issueTokenReq(t, f, lease, hostapi.WireIssueTokenParams{
				Role: hostapi.RoleObserver, TTLMs: tc.reqMs,
			})
			if want := now.Add(tc.want).UTC(); !res.ExpiresAt.Equal(want) {
				t.Fatalf("ttlMs=%d (max %v): expiresAt = %v, want %v", tc.reqMs, tc.maxTTL, res.ExpiresAt, want)
			}
			if !res.ExpiresAt.Equal(res.ExpiresAt.UTC()) {
				t.Fatalf("expiresAt %v is not UTC", res.ExpiresAt)
			}
		})
	}
}

// TestIssueTokenExpiryAndSweep pins expiry on the fake clock: a token resolves
// until its expiry instant, then stops resolving, the lookup drops the expired
// row, and the periodic sweep prunes expired rows only.
func TestIssueTokenExpiryAndSweep(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()

	short := issueTokenReq(t, f, lease, hostapi.WireIssueTokenParams{Role: hostapi.RoleOwner, TTLMs: 10_000})
	long := issueTokenReq(t, f, lease, hostapi.WireIssueTokenParams{Role: hostapi.RoleOwner, TTLMs: 60_000})

	resolveIssued(t, f, short.Token)
	// One tick before expiry: still valid.
	f.clock.Advance(9999 * time.Millisecond)
	resolveIssued(t, f, short.Token)
	resolveIssued(t, f, long.Token)

	// At the expiry instant the token is no longer valid.
	f.clock.Advance(time.Millisecond)
	if p, ok := f.m.ResolveIssuedToken(short.Token); ok || p != nil {
		t.Fatalf("expired token still resolved: %v", p)
	}
	// The failed lookup dropped the expired row; the long-lived one stays.
	f.m.issued.mu.Lock()
	rows := len(f.m.issued.tokens)
	f.m.issued.mu.Unlock()
	if rows != 1 {
		t.Fatalf("registry rows after the expired lookup = %d, want 1", rows)
	}
	resolveIssued(t, f, long.Token)

	// The sweep leaves live rows alone and prunes expired ones.
	f.clock.Advance(60 * time.Second)
	f.m.sweepIssuedTokens()
	f.m.issued.mu.Lock()
	rows = len(f.m.issued.tokens)
	order := len(f.m.issued.order)
	f.m.issued.mu.Unlock()
	if rows != 0 || order != 0 {
		t.Fatalf("registry after sweep = %d rows / %d order entries, want 0/0", rows, order)
	}
	if _, ok := f.m.ResolveIssuedToken(long.Token); ok {
		t.Fatal("token resolved after its expiry")
	}

	// Unknown, empty and near-miss tokens never resolve.
	for _, bad := range []string{"", "not-a-token", short.Token + "x", short.Token[:len(short.Token)-1]} {
		if p, ok := f.m.ResolveIssuedToken(bad); ok || p != nil {
			t.Fatalf("ResolveIssuedToken(%q) resolved", bad)
		}
	}
}

// TestIssueTokenRefusedAfterShutdown pins that the registry dies with the host:
// a token minted before shutdown no longer resolves afterwards.
func TestIssueTokenRefusedAfterShutdown(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	res := issueTokenReq(t, f, lease, hostapi.WireIssueTokenParams{Role: hostapi.RoleOwner})
	resolveIssued(t, f, res.Token)

	f.m.Shutdown(t.Context(), hostapi.ShutdownReasonShutdown)
	if p, ok := f.m.ResolveIssuedToken(res.Token); ok || p != nil {
		t.Fatalf("issued token resolved after host shutdown: %v", p)
	}
}

// TestIssueTokenSecretAndIdentity pins the credential hygiene of §4.3: 256 bits
// of entropy, a distinct and stable identity per token, and a value that never
// appears in host.status, an error message or the registry row itself.
func TestIssueTokenSecretAndIdentity(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	callerIdentity, _, ok := f.m.LeaseIdentity(lease)
	if !ok {
		t.Fatal("caller lease is not live")
	}

	first := issueTokenReq(t, f, lease, hostapi.WireIssueTokenParams{Role: hostapi.RoleOwner, Capabilities: []string{hostapi.CapInvoke}})
	second := issueTokenReq(t, f, lease, hostapi.WireIssueTokenParams{Role: hostapi.RoleOwner, Capabilities: []string{hostapi.CapInvoke}})

	if first.Token == second.Token {
		t.Fatal("two issued tokens share a value")
	}
	if len(first.Token) != 2*issuedTokenEntropyBytes {
		t.Fatalf("token length = %d chars, want %d (256 bits)", len(first.Token), 2*issuedTokenEntropyBytes)
	}

	p1 := resolveIssued(t, f, first.Token)
	p2 := resolveIssued(t, f, second.Token)
	if p1.Identity == p2.Identity {
		t.Fatalf("two tokens share the principal identity %q", p1.Identity)
	}
	if strings.Contains(p1.Identity, first.Token) || strings.Contains(p1.Identity, second.Token) {
		t.Fatal("principal identity carries token material")
	}
	if p1.Identity == callerIdentity {
		t.Fatalf("issued token inherited the caller's identity %q", p1.Identity)
	}
	// The identity is stable across resolutions (so leases renew under it).
	if again := resolveIssued(t, f, first.Token); again.Identity != p1.Identity {
		t.Fatalf("identity changed between resolutions: %q -> %q", p1.Identity, again.Identity)
	}

	// The token value never appears in host.status.
	status, err := json.Marshal(f.m.HostStatus())
	if err != nil {
		t.Fatalf("marshal host.status: %v", err)
	}
	for _, secret := range []string{first.Token, second.Token, first.Token[:16]} {
		if strings.Contains(string(status), secret) {
			t.Fatalf("host.status leaked token material")
		}
	}
	// Nor in any error a refused issuance produces.
	_, ierr := f.call(lease, hostapi.MethodHostIssueToken, hostapi.WireIssueTokenParams{
		Role: hostapi.RoleOwner, SessionIDs: []string{"no-such-session"},
	})
	if ierr == nil {
		t.Fatal("issuance for an unknown session id must fail")
	}
	if strings.Contains(ierr.Error(), first.Token) {
		t.Fatal("error message leaked a token value")
	}
	// The registry keeps only the digest: the record reached by the digest
	// carries no token material, and a different digest does not find it.
	rec, ok := f.m.issued.lookup(first.Token, f.clock.Now())
	if !ok {
		t.Fatal("issued token missing from the registry")
	}
	if rec.identity == "" || strings.Contains(rec.identity, first.Token) {
		t.Fatalf("registry record identity %q is empty or carries token material", rec.identity)
	}
	key := issuedTokenHash(first.Token)
	f.m.issued.mu.Lock()
	_, byDigest := f.m.issued.tokens[key]
	f.m.issued.mu.Unlock()
	if !byDigest {
		t.Fatal("registry is not keyed by the token digest")
	}
}

// TestIssuedTokenStoreRegistry pins the registry's bounds directly: refused
// duplicate/expired rows, the insert-order eviction at the table cap, clone
// semantics of a lookup, and clear.
func TestIssuedTokenStoreRegistry(t *testing.T) {
	base := time.Unix(1700000000, 0).UTC()
	later := base.Add(time.Hour)

	t.Run("lookup clones the record", func(t *testing.T) {
		var s issuedTokenStore
		rec := &issuedTokenRecord{
			identity: "issued-token:x", role: hostapi.RoleOwner,
			capabilities: []string{hostapi.CapInvoke, hostapi.CapHistory},
			sessionIDs:   []string{"s1"}, expiresAt: later,
		}
		s.add(issuedTokenHash("tok-a"), rec, base)
		got, ok := s.lookup("tok-a", base)
		if !ok {
			t.Fatal("lookup missed a live row")
		}
		got.capabilities[0] = "mutated"
		got.sessionIDs[0] = "mutated"
		got.role = hostapi.RoleObserver
		again, ok := s.lookup("tok-a", base)
		if !ok {
			t.Fatal("lookup missed a live row on the second read")
		}
		if again.capabilities[0] != hostapi.CapInvoke || again.sessionIDs[0] != "s1" || again.role != hostapi.RoleOwner {
			t.Fatalf("mutating a lookup result changed the stored row: %+v", again)
		}
	})

	t.Run("prune drops only expired rows", func(t *testing.T) {
		var s issuedTokenStore
		s.add(issuedTokenHash("dead-1"), &issuedTokenRecord{identity: "a", role: hostapi.RoleOwner, expiresAt: base.Add(time.Minute)}, base)
		s.add(issuedTokenHash("live-1"), &issuedTokenRecord{identity: "b", role: hostapi.RoleOwner, expiresAt: later}, base)
		s.add(issuedTokenHash("dead-2"), &issuedTokenRecord{identity: "c", role: hostapi.RoleOwner, expiresAt: base.Add(2 * time.Minute)}, base)

		if n := s.prune(base.Add(3 * time.Minute)); n != 2 {
			t.Fatalf("prune removed %d rows, want 2", n)
		}
		if _, ok := s.lookup("live-1", base.Add(3*time.Minute)); !ok {
			t.Fatal("prune removed a live row")
		}
		if _, ok := s.lookup("dead-1", base.Add(3*time.Minute)); ok {
			t.Fatal("prune kept an expired row")
		}
		// add prunes expired rows before inserting.
		s.add(issuedTokenHash("live-2"), &issuedTokenRecord{identity: "d", role: hostapi.RoleOwner, expiresAt: later}, base.Add(time.Hour))
		s.add(issuedTokenHash("live-3"), &issuedTokenRecord{identity: "e", role: hostapi.RoleOwner, expiresAt: later.Add(2 * time.Hour)}, base.Add(2*time.Hour))
		s.mu.Lock()
		rows := len(s.tokens)
		s.mu.Unlock()
		if rows != 1 {
			t.Fatalf("rows after pruning add = %d, want 1", rows)
		}
	})

	t.Run("table cap evicts the oldest row", func(t *testing.T) {
		var s issuedTokenStore
		total := issuedTokenTableCap + 3
		for i := 0; i < total; i++ {
			token := fmt.Sprintf("tok-%04d", i)
			s.add(issuedTokenHash(token), &issuedTokenRecord{
				identity: "id", role: hostapi.RoleOwner, expiresAt: later,
			}, base)
		}
		s.mu.Lock()
		rows := len(s.tokens)
		order := len(s.order)
		s.mu.Unlock()
		if rows != issuedTokenTableCap || order != issuedTokenTableCap {
			t.Fatalf("registry holds %d rows / %d order entries, want %d", rows, order, issuedTokenTableCap)
		}
		for i := 0; i < 3; i++ {
			if _, ok := s.lookup(fmt.Sprintf("tok-%04d", i), base); ok {
				t.Fatalf("oldest row tok-%04d survived the cap", i)
			}
		}
		for i := 3; i < total; i++ {
			if _, ok := s.lookup(fmt.Sprintf("tok-%04d", i), base); !ok {
				t.Fatalf("recent row tok-%04d was evicted", i)
			}
		}
	})

	t.Run("clear empties the registry", func(t *testing.T) {
		var s issuedTokenStore
		s.add(issuedTokenHash("tok-a"), &issuedTokenRecord{identity: "a", role: hostapi.RoleOwner, expiresAt: later}, base)
		s.clear()
		if _, ok := s.lookup("tok-a", base); ok {
			t.Fatal("token resolved after clear")
		}
		s.mu.Lock()
		rows, order := len(s.tokens), len(s.order)
		s.mu.Unlock()
		if rows != 0 || order != 0 {
			t.Fatalf("registry after clear = %d rows / %d order entries, want 0/0", rows, order)
		}
		// The store is reusable after a clear.
		s.add(issuedTokenHash("tok-b"), &issuedTokenRecord{identity: "b", role: hostapi.RoleOwner, expiresAt: later}, base)
		if _, ok := s.lookup("tok-b", base); !ok {
			t.Fatal("store is unusable after clear")
		}
	})
}
