// This file drives `host.issueToken` end to end through the HTTP binding
// (spec-host-standard-interface §4.3, §5.4 item 9, TC-SEC-019): an owner HTTP
// token mints a dynamic token, and that token authenticates the next request as
// a principal of its own.
//
// The manager-level tests in internal/hostmanager pin the issuance rules; what
// they cannot reach is the seam that makes a minted token usable at all —
// hosthttp resolves a Bearer token that is not one of the two configured tokens
// into an issued principal. Nothing else in this package exercises that path.
package hosthttp

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
)

// issueToken mints one dynamic token through the real host.issueToken RPC.
func (e *testEnv) issueToken(t *testing.T, token, lease string, params hostapi.WireIssueTokenParams) hostapi.WireIssueTokenResult {
	t.Helper()
	var out hostapi.WireIssueTokenResult
	if err := json.Unmarshal(e.mustRPC(t, token, lease, hostapi.MethodHostIssueToken, params), &out); err != nil {
		t.Fatalf("decode host.issueToken result: %v", err)
	}
	if out.Token == "" {
		t.Fatal("host.issueToken returned an empty token")
	}
	return out
}

// TestIssuedTokenAuthenticatesOverHTTP is the P7 happy path: the owner HTTP
// token issues a session-scoped observer token, and that token is a principal in
// its own right — new lease, narrowed capabilities, its own role, its own scope
// — without any new endpoint or credential channel.
func TestIssuedTokenAuthenticatesOverHTTP(t *testing.T) {
	env := newTestEnv(t)
	owner := env.ownerLease(t)
	s1 := env.createSession(t, env.ownerToken, owner).Session.ID
	s2 := env.createSession(t, env.ownerToken, owner).Session.ID

	issued := env.issueToken(t, env.ownerToken, owner, hostapi.WireIssueTokenParams{
		Role:         hostapi.RoleObserver,
		Capabilities: []string{hostapi.CapEventsSeq, hostapi.CapReports},
		SessionIDs:   []string{s1},
		TTLMs:        60_000,
	})
	if issued.Token == env.ownerToken || issued.Token == env.observerToken {
		t.Fatal("host.issueToken returned a configured token instead of a fresh one")
	}
	if !issued.ExpiresAt.After(env.clock.Now()) {
		t.Fatalf("issued expiry %v is not in the future", issued.ExpiresAt)
	}

	// The token value is a credential: neither host surface may echo it.
	for _, path := range []string{"/v2/host", "/healthz"} {
		_, body := env.do(t, http.MethodGet, path, nil, authHeader(env.ownerToken))
		if strings.Contains(string(body), issued.Token) {
			t.Fatalf("%s echoed the issued token", path)
		}
	}

	// hello on the new token mints a lease of its own; the issued principal
	// never inherits the caller's.
	var hello hostapi.WireHelloResult
	if err := json.Unmarshal(env.mustRPC(t, issued.Token, "", hostapi.MethodHello, hostapi.WireHelloParams{Version: hostapi.Version}), &hello); err != nil {
		t.Fatalf("decode hello result: %v", err)
	}
	if hello.LeaseID == "" || hello.LeaseID == owner {
		t.Fatalf("issued token hello lease = %q (owner %q), want a fresh lease", hello.LeaseID, owner)
	}
	if !hostapi.HasCapability(hello.Capabilities, hostapi.CapEventsSeq) {
		t.Errorf("issued lease capabilities = %v, want events.seq", hello.Capabilities)
	}
	for _, banned := range []string{hostapi.CapInvoke, hostapi.CapShell, hostapi.CapToolsAttach} {
		if hostapi.HasCapability(hello.Capabilities, banned) {
			t.Errorf("issued observer lease holds %q: %v", banned, hello.Capabilities)
		}
	}
	if hostapi.HasCapability(hello.Capabilities, hostapi.CapInvoke) {
		t.Errorf("issued token widened to invoke: %v", hello.Capabilities)
	}

	// It observes the session it was scoped to (an observer sees a session only
	// once it watches it, §6.1) and reads its state.
	env.mustRPC(t, issued.Token, hello.LeaseID, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: s1, Mode: hostapi.ResumeModeObserver,
	})
	env.mustRPC(t, issued.Token, hello.LeaseID, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: s1})

	// It is an observer: writes are refused by the role gate.
	env.requireErrorCode(t, issued.Token, hello.LeaseID, hostapi.MethodSessionPrompt,
		hostapi.WirePromptParams{SessionID: s1, Text: "hi", ClientPromptID: "p-1"}, hostapi.ErrCodeForbidden)

	// Its session scope holds: the other session is invisible, and the refusal
	// does not name it.
	status, resp := env.rpcCall(t, issued.Token, hello.LeaseID, hostapi.MethodSessionState,
		hostapi.WireSessionIDParams{SessionID: s2})
	if status != http.StatusOK || resp.Error == nil || resp.Error.Code != hostapi.ErrCodeForbidden {
		t.Fatalf("out-of-scope state: HTTP %d, error %+v", status, resp.Error)
	}
	if strings.Contains(resp.Error.Message, s2) {
		t.Fatalf("out-of-scope refusal names the session: %s", resp.Error.Message)
	}

	// A token is not a lease: the owner's lease id is refused for it.
	env.requireErrorCode(t, issued.Token, owner, hostapi.MethodSessionState,
		hostapi.WireSessionIDParams{SessionID: s1}, hostapi.ErrCodeLeaseExpired)

	// And an issued token is not a licence to mint more: it holds the observer
	// role, so host.issueToken is refused for it as well.
	env.requireErrorCode(t, issued.Token, hello.LeaseID, hostapi.MethodHostIssueToken,
		hostapi.WireIssueTokenParams{Role: hostapi.RoleOwner}, hostapi.ErrCodeForbidden)

	// The owner token keeps its own authority throughout.
	env.mustRPC(t, env.ownerToken, owner, hostapi.MethodSessionPrompt,
		hostapi.WirePromptParams{SessionID: s1, Text: "hi", ClientPromptID: "p-2"})
}

// TestIssuedTokenIsSessionScopedThroughHTTP pins the scope end to end: a token
// minted for one session never reaches the other, whichever surface is asked.
func TestIssuedTokenIsSessionScopedThroughHTTP(t *testing.T) {
	env := newTestEnv(t)
	owner := env.ownerLease(t)
	s1 := env.createSession(t, env.ownerToken, owner).Session.ID
	s2 := env.createSession(t, env.ownerToken, owner).Session.ID

	issued := env.issueToken(t, env.ownerToken, owner, hostapi.WireIssueTokenParams{
		Role:       hostapi.RoleOwner,
		SessionIDs: []string{s1},
	})
	var hello hostapi.WireHelloResult
	if err := json.Unmarshal(env.mustRPC(t, issued.Token, "", hostapi.MethodHello, hostapi.WireHelloParams{Version: hostapi.Version}), &hello); err != nil {
		t.Fatalf("decode hello result: %v", err)
	}

	// session.list shows only what this principal can already reach, so the
	// owner hands the scoped session over first (§6.1).
	env.mustRPC(t, env.ownerToken, owner, hostapi.MethodSessionDetach, hostapi.WireSessionIDParams{SessionID: s1})
	env.mustRPC(t, issued.Token, hello.LeaseID, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: s1, Mode: hostapi.ResumeModeOwner,
	})

	// session.list shows only the scoped session.
	var list hostapi.WireListSessionsResult
	if err := json.Unmarshal(env.mustRPC(t, issued.Token, hello.LeaseID, hostapi.MethodSessionList, hostapi.WireSessionListParams{}), &list); err != nil {
		t.Fatalf("decode session.list: %v", err)
	}
	if len(list.Sessions) != 1 || list.Sessions[0].ID != s1 {
		t.Fatalf("scoped session.list = %+v, want only %s", list.Sessions, s1)
	}

	// Every session-addressed method refuses the out-of-scope id, including
	// session.close (which would otherwise answer from the close cache).
	for _, call := range []struct {
		method string
		params any
	}{
		{hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: s2}},
		{hostapi.MethodSessionHistory, hostapi.WireSessionHistoryParams{SessionID: s2}},
		{hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{SessionID: s2, Mode: hostapi.ResumeModeOwner}},
		{hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: s2}},
		{hostapi.MethodSessionDetach, hostapi.WireSessionIDParams{SessionID: s2}},
		{hostapi.MethodToolAttach, hostapi.WireToolAttachParams{SessionID: s2, CallID: "call-1"}},
	} {
		env.requireErrorCode(t, issued.Token, hello.LeaseID, call.method, call.params, hostapi.ErrCodeForbidden)
	}

	// An out-of-scope create is refused too: a new id could never be in scope.
	env.requireErrorCode(t, issued.Token, hello.LeaseID, hostapi.MethodSessionCreate,
		hostapi.WireSessionCreateParams{}, hostapi.ErrCodeForbidden)

	// The scoped owner may take over and close the session it does cover.
	env.mustRPC(t, issued.Token, hello.LeaseID, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: s1, Mode: hostapi.ResumeModeOwner,
	})
	env.mustRPC(t, issued.Token, hello.LeaseID, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: s1})
}

// TestIssuedTokenExpiresThroughHTTP pins that the registry, not the transport,
// decides liveness: once the fake clock passes the issued expiry the token is
// no longer a principal and the request is unauthenticated.
func TestIssuedTokenExpiresThroughHTTP(t *testing.T) {
	env := newTestEnv(t)
	owner := env.ownerLease(t)
	issued := env.issueToken(t, env.ownerToken, owner, hostapi.WireIssueTokenParams{
		Role:  hostapi.RoleObserver,
		TTLMs: 1_000,
	})
	lease := env.hello(t, issued.Token)

	env.clock.Advance(2 * time.Second)

	// The lease was minted under the issued principal; once the token lapses the
	// principal is gone with it, so the call is unauthenticated (HTTP 401), not
	// merely expired-lease.
	status, _ := env.rpcCall(t, issued.Token, lease, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: "s1"})
	if status != http.StatusUnauthorized {
		t.Fatalf("expired issued token: HTTP %d, want 401", status)
	}
	// The configured owner token is unaffected.
	env.mustRPC(t, env.ownerToken, owner, hostapi.MethodHostStatus, struct{}{})
}
