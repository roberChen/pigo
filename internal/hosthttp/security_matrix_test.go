// This file tests the authorization surface of the HTTP transport end to end:
// the observer role matrix (TC-SEC-001), the lease-level history.page
// capability and the observer-history grant (TC-SEC-013), the bounded history
// page (history.page / §4.9.9), cross-principal and cross-lease isolation with
// id guessing (TC-SEC-007), the cwd allowlist for create, list and persisted
// resume (TC-SEC-012), and the promise that no long-term token ever appears in a
// response, a header, a URL or a diagnostic line (TC-SEC-005).
package hosthttp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostmanager"
	"github.com/roberChen/pigo/internal/session"
)

// TestObserverRoleMatrixOverHTTP covers TC-SEC-001: every mutating or
// owner-only method answers the observer ERR_FORBIDDEN at HTTP 200 (never HTTP
// 403), the read methods the observer is allowed still work, and an observer can
// neither take over an owned session nor claim an ownerless one.
func TestObserverRoleMatrixOverHTTP(t *testing.T) {
	env := newTestEnv(t)
	ownerLease := env.ownerLease(t)
	created := env.createSession(t, env.ownerToken, ownerLease)
	obsLease := env.observerLease(t)
	if obsLease == "" {
		t.Fatal("the observer token produced no lease")
	}

	// Read methods stay available to the observer on a session it may see — an
	// owned session is not visible to it until it observes, so the list stays
	// empty of the owner's session.
	env.mustRPC(t, env.observerToken, obsLease, hostapi.MethodHostStatus, nil)
	var list hostapi.WireListSessionsResult
	if err := json.Unmarshal(env.mustRPC(t, env.observerToken, obsLease, hostapi.MethodSessionList,
		hostapi.WireSessionListParams{}), &list); err != nil {
		t.Fatalf("decode session.list: %v", err)
	}
	for _, s := range list.Sessions {
		if s.ID == created.Session.ID {
			t.Fatal("the observer's session.list returned the owner's owned session (§6.1 hides it)")
		}
	}
	// Even session.state hides the owned session from a lease that does not own
	// or observe it.
	env.requireErrorCode(t, env.observerToken, obsLease, hostapi.MethodSessionState,
		hostapi.WireSessionIDParams{SessionID: created.Session.ID}, hostapi.ErrCodeNotFound)

	// Every owner-only method is 200 + 1004 for the observer.
	denied := []struct {
		method string
		params any
	}{
		{hostapi.MethodSessionCreate, hostapi.WireSessionCreateParams{}},
		{hostapi.MethodSessionPrompt, hostapi.WirePromptParams{SessionID: created.Session.ID, Text: "hi", ClientPromptID: "obs-1"}},
		{hostapi.MethodSessionCancel, hostapi.WireSessionIDParams{SessionID: created.Session.ID}},
		{hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: created.Session.ID}},
		{hostapi.MethodSessionView, hostapi.WireSessionIDParams{SessionID: created.Session.ID}},
		{hostapi.MethodSessionHistory, hostapi.WireSessionHistoryParams{SessionID: created.Session.ID}},
		{hostapi.MethodSessionReport, hostapi.WireSessionReportParams{SessionID: created.Session.ID, Kind: "status"}},
		{hostapi.MethodSessionCommands, hostapi.WireSessionIDParams{SessionID: created.Session.ID}},
		{hostapi.MethodSessionCompact, hostapi.WireSessionIDParams{SessionID: created.Session.ID}},
		{hostapi.MethodSessionRebuild, hostapi.WireSessionIDParams{SessionID: created.Session.ID}},
		{hostapi.MethodSessionReload, hostapi.WireSessionIDParams{SessionID: created.Session.ID}},
		{hostapi.MethodSessionSetModel, hostapi.WireSessionSetModelParams{SessionID: created.Session.ID, Model: "other"}},
		{hostapi.MethodSessionSetThinking, hostapi.WireSessionSetThinkingParams{SessionID: created.Session.ID}},
		{hostapi.MethodSessionListModels, hostapi.WireSessionIDParams{SessionID: created.Session.ID}},
		{hostapi.MethodSessionInvoke, hostapi.WireSessionInvokeParams{SessionID: created.Session.ID, Line: "/status"}},
	}
	for _, tc := range denied {
		env.requireErrorCode(t, env.observerToken, obsLease, tc.method, tc.params, hostapi.ErrCodeForbidden)
	}
	// tool.attach is an owner capability since P7 (§4.8; TC-TOOL-013): the
	// observer is refused with ERR_FORBIDDEN by the role gate, while the owner
	// reaches the operation and gets ERR_NO_SUCH_CALL for a call id that does
	// not exist.
	env.requireErrorCode(t, env.observerToken, obsLease, hostapi.MethodToolAttach,
		hostapi.WireToolAttachParams{SessionID: created.Session.ID, CallID: "call-1"}, hostapi.ErrCodeForbidden)
	env.requireErrorCode(t, env.ownerToken, ownerLease, hostapi.MethodToolAttach,
		hostapi.WireToolAttachParams{SessionID: created.Session.ID, CallID: "call-1"}, hostapi.ErrCodeNoSuchCall)

	// The observer cannot become the owner of the session that is already owned…
	env.requireErrorCode(t, env.observerToken, obsLease, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: created.Session.ID, Mode: hostapi.ResumeModeOwner, Subscribe: boolPtr(false),
	}, hostapi.ErrCodeForbidden)
	env.requireErrorCode(t, env.observerToken, obsLease, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: created.Session.ID, Mode: hostapi.ResumeModeAuto, Subscribe: boolPtr(false),
	}, hostapi.ErrCodeForbidden)

	// …nor claim one that became ownerless.
	env.mustRPC(t, env.ownerToken, ownerLease, hostapi.MethodSessionDetach, hostapi.WireSessionDetachParams{
		SessionID: created.Session.ID, Reason: "owner left",
	})
	for _, mode := range []string{hostapi.ResumeModeOwner, hostapi.ResumeModeAuto} {
		env.requireErrorCode(t, env.observerToken, obsLease, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
			SessionID: created.Session.ID, Mode: mode, Subscribe: boolPtr(false),
		}, hostapi.ErrCodeForbidden)
	}

	// The observer may still observe the ownerless session it is allowed to see.
	observed := env.resumeOver(t, env.observerToken, obsLease, hostapi.WireSessionResumeParams{
		SessionID: created.Session.ID, Mode: hostapi.ResumeModeObserver, Subscribe: boolPtr(true),
	})
	if observed.Role != hostapi.RoleObserver {
		t.Fatalf("observer resume role %q, want observer", observed.Role)
	}
	if observed.SubscriptionID == "" {
		t.Fatal("observer resume returned no subscription")
	}
	// Observing makes the read methods work: state and list now see the session,
	// while the ungranted history read stays forbidden.
	env.mustRPC(t, env.observerToken, obsLease, hostapi.MethodSessionState,
		hostapi.WireSessionIDParams{SessionID: created.Session.ID})
	if err := json.Unmarshal(env.mustRPC(t, env.observerToken, obsLease, hostapi.MethodSessionList,
		hostapi.WireSessionListParams{}), &list); err != nil {
		t.Fatalf("decode session.list: %v", err)
	}
	listed := false
	for _, s := range list.Sessions {
		if s.ID == created.Session.ID {
			listed = true
		}
	}
	if !listed {
		t.Fatalf("the observer's session.list does not show the session it observes: %+v", list.Sessions)
	}
	env.requireErrorCode(t, env.observerToken, obsLease, hostapi.MethodSessionHistory,
		hostapi.WireSessionHistoryParams{SessionID: created.Session.ID}, hostapi.ErrCodeForbidden)
	// Its stream receives events, and event tickets work for it too.
	env.drainStreamExits()
	obs := openStreamFor(t, env, env.observerToken, obsLease, created.Session.ID, observed.SubscriptionID, observed.Epoch, nil)
	env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: "for the observer"})
	frame, n := obs.nextEvent()
	assertEventType(t, frame, n, hostapi.EventTypeTextDelta)
	assertSequencedID(t, frame, n)
	obs.stream.close()
	env.waitStreamExit(t, streamExitTimeout, "client-gone")
	tk := env.issueTicket(t, env.observerToken, obsLease, created.Session.ID, observed.SubscriptionID)
	if tk.Role != hostapi.RoleObserver {
		t.Fatalf("the observer's ticket role %q, want observer (never client input)", tk.Role)
	}
}

// TestHelloCapabilitiesAdvertiseHistoryPagePerLease covers TC-SEC-013 on the
// wire: history.page is a lease-level capability decided by whether THIS lease
// may read history — it is on the owner's hello, absent from the ungranted
// observer's hello and from the principal-level GET /v2/host, never on
// host.status, and granted to the observer only with --http-observer-history
// (which opens session.history and nothing else).
func TestHelloCapabilitiesAdvertiseHistoryPagePerLease(t *testing.T) {
	env := newTestEnv(t)
	ownerLease := env.ownerLease(t)
	created := env.createSession(t, env.ownerToken, ownerLease)

	hello := func(token, lease string) hostapi.WireHelloResult {
		t.Helper()
		var res hostapi.WireHelloResult
		if err := json.Unmarshal(env.mustRPC(t, token, lease, hostapi.MethodHello,
			hostapi.WireHelloParams{Version: hostapi.Version, LeaseID: lease}), &res); err != nil {
			t.Fatalf("decode hello: %v", err)
		}
		return res
	}

	// The owner's lease advertises history.page and the fixed transport set.
	ownerHello := hello(env.ownerToken, ownerLease)
	if !hostapi.HasCapability(ownerHello.Capabilities, hostapi.CapHistoryPage) {
		t.Fatalf("owner hello capabilities %v, want %s", ownerHello.Capabilities, hostapi.CapHistoryPage)
	}
	for _, cap := range []string{hostapi.CapEventsSeq, hostapi.CapEventsReplay, hostapi.CapSubscription, hostapi.CapLease, hostapi.CapHTTP, hostapi.CapEventsSSE} {
		if !hostapi.HasCapability(ownerHello.Capabilities, cap) {
			t.Fatalf("owner hello capabilities %v, want %s", ownerHello.Capabilities, cap)
		}
	}

	// The ungranted observer's lease does not.
	obsLease := env.observerLease(t)
	obsHello := hello(env.observerToken, obsLease)
	if hostapi.HasCapability(obsHello.Capabilities, hostapi.CapHistoryPage) {
		t.Fatalf("observer hello capabilities %v must not include %s", obsHello.Capabilities, hostapi.CapHistoryPage)
	}
	// …and the history read it would unlock is refused.
	env.requireErrorCode(t, env.observerToken, obsLease, hostapi.MethodSessionHistory,
		hostapi.WireSessionHistoryParams{SessionID: created.Session.ID}, hostapi.ErrCodeForbidden)
	env.requireErrorCode(t, env.observerToken, obsLease, hostapi.MethodSessionView,
		hostapi.WireSessionIDParams{SessionID: created.Session.ID}, hostapi.ErrCodeForbidden)

	// GET /v2/host is principal-level: it carries capabilities, never the
	// lease-level history.page.
	resp, body := env.do(t, http.MethodGet, "/v2/host", nil, authHeader(env.observerToken))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v2/host: HTTP %d", resp.StatusCode)
	}
	var info hostInfoResponse
	if err := json.Unmarshal(body, &info); err != nil {
		t.Fatalf("decode GET /v2/host: %v", err)
	}
	if hostapi.HasCapability(info.Capabilities, hostapi.CapHistoryPage) {
		t.Fatalf("GET /v2/host capabilities %v must not include the lease-level %s", info.Capabilities, hostapi.CapHistoryPage)
	}
	// The owner's GET /v2/host does not carry it either (it is per lease).
	resp, body = env.do(t, http.MethodGet, "/v2/host", nil, authHeader(env.ownerToken))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v2/host as owner: HTTP %d", resp.StatusCode)
	}
	info = hostInfoResponse{}
	if err := json.Unmarshal(body, &info); err != nil {
		t.Fatalf("decode the owner's GET /v2/host: %v", err)
	}
	if hostapi.HasCapability(info.Capabilities, hostapi.CapHistoryPage) {
		t.Fatalf("the owner's GET /v2/host capabilities %v must not include %s", info.Capabilities, hostapi.CapHistoryPage)
	}

	// host.status is frozen: it has no capabilities field at all.
	statusRaw := env.mustRPC(t, env.ownerToken, "", hostapi.MethodHostStatus, nil)
	var statusObj map[string]json.RawMessage
	if err := json.Unmarshal(statusRaw, &statusObj); err != nil {
		t.Fatalf("decode host.status: %v", err)
	}
	if _, ok := statusObj["capabilities"]; ok {
		t.Fatalf("host.status grew a capabilities field: %s", truncate(statusRaw, 200))
	}

	// With --http-observer-history the observer's lease advertises history.page
	// and session.history works — but session.view stays owner-only.
	grantedEnv := newTestEnv(t, func(ec *envConfig) {
		ec.server = func(c *Config) { c.ObserverHistory = true }
	})
	grantedOwnerLease := grantedEnv.ownerLease(t)
	granted := grantedEnv.createSession(t, grantedEnv.ownerToken, grantedOwnerLease)
	grantedObsLease := grantedEnv.observerLease(t)
	var grantedHello hostapi.WireHelloResult
	if err := json.Unmarshal(grantedEnv.mustRPC(t, grantedEnv.observerToken, grantedObsLease, hostapi.MethodHello,
		hostapi.WireHelloParams{Version: hostapi.Version, LeaseID: grantedObsLease}), &grantedHello); err != nil {
		t.Fatalf("decode the granted observer's hello: %v", err)
	}
	if !hostapi.HasCapability(grantedHello.Capabilities, hostapi.CapHistoryPage) {
		t.Fatalf("the granted observer's hello capabilities %v, want %s", grantedHello.Capabilities, hostapi.CapHistoryPage)
	}
	// Attach the observer so the session is visible to it, then read history.
	grantedEnv.resumeOver(t, grantedEnv.observerToken, grantedObsLease, hostapi.WireSessionResumeParams{
		SessionID: granted.Session.ID, Mode: hostapi.ResumeModeObserver, Subscribe: boolPtr(false),
	})
	var page hostapi.WireHistoryPage
	if err := json.Unmarshal(grantedEnv.mustRPC(t, grantedEnv.observerToken, grantedObsLease,
		hostapi.MethodSessionHistory, hostapi.WireSessionHistoryParams{SessionID: granted.Session.ID}), &page); err != nil {
		t.Fatalf("decode the observer's session.history: %v", err)
	}
	if len(page.Messages) == 0 || page.SnapshotID == "" {
		t.Fatalf("the granted observer's history page %+v, want the transcript page", page)
	}
	grantedEnv.requireErrorCode(t, grantedEnv.observerToken, grantedObsLease, hostapi.MethodSessionView,
		hostapi.WireSessionIDParams{SessionID: granted.Session.ID}, hostapi.ErrCodeForbidden)
	// The grant is still a per-lease capability: the owner keeps it, and the
	// other lease of the same observer principal is independent only in that it
	// must read the same history.
	grantedEnv.mustRPC(t, grantedEnv.ownerToken, grantedOwnerLease, hostapi.MethodSessionHistory,
		hostapi.WireSessionHistoryParams{SessionID: granted.Session.ID})
}

// TestHistoryPagingIsBoundedOverHTTP covers the history.page contract on the
// wire (§4.9.9, TC-SEC-013): a page never exceeds maxHistoryPageBytes, the
// client pages through one immutable snapshot without gaps or duplicates,
// maxBytes is clamped into [1 KiB, maxHistoryPageBytes], and a negative value
// is a parameter error rather than an unbounded read.
func TestHistoryPagingIsBoundedOverHTTP(t *testing.T) {
	limits := hostapi.DefaultLimits()
	limits.MaxHistoryPageBytes = 2048
	limits.MaxFrameBytes = 8192
	env := newTestEnv(t, func(ec *envConfig) {
		ec.manager = func(c *hostmanager.Config) { c.Limits = limits }
		// The paging loop polls history back to back; keep the transport's rate
		// limiter out of the way.
		ec.server = func(c *Config) {
			c.RPCRatePerSecond = 10000
			c.RPCRateBurst = 10000
		}
	})
	lease := env.ownerLease(t)
	created := env.createSession(t, env.ownerToken, lease)

	// A transcript of twelve ~200-byte messages: the 2048-byte budget fits only
	// a few of them per page.
	msgs := make(agentcore.MessageList, 0, 12)
	for i := 0; i < 12; i++ {
		msgs = append(msgs, agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content:   agentcore.ContentList{agentcore.NewTextContent(fmt.Sprintf("m%02d-%s", i, strings.Repeat("x", 180)))},
			Timestamp: int64(i),
		})
	}
	env.emit(t, 0, agenthost.ViewChanged{History: msgs, Complete: true, ViewRev: 2})

	// Page through the snapshot one page at a time, following the snapshot id.
	// The shadow is filled asynchronously by the hub's pump, so the first pass may
	// still see the previous transcript: retry until it carries all twelve.
	var seen map[int64]bool
	deadline := time.Now().Add(4 * time.Second)
	for {
		seen = map[int64]bool{}
		snapshot := ""
		total := 0
		for guard := 0; guard < 50; guard++ {
			raw := env.mustRPC(t, env.ownerToken, lease, hostapi.MethodSessionHistory, hostapi.WireSessionHistoryParams{
				SessionID: created.Session.ID, SnapshotID: snapshot, Offset: total,
			})
			if len(raw) > limits.MaxHistoryPageBytes+4096 {
				// The page is framed as JSON: the byte budget covers the message
				// payload, so allow the envelope but nothing like the whole
				// transcript landing in one page.
				t.Fatalf("one history page serialized to %d bytes, want it bounded by maxHistoryPageBytes=%d",
					len(raw), limits.MaxHistoryPageBytes)
			}
			var page hostapi.WireHistoryPage
			if err := json.Unmarshal(raw, &page); err != nil {
				t.Fatalf("decode session.history: %v", err)
			}
			if snapshot == "" {
				snapshot = page.SnapshotID
				if snapshot == "" {
					t.Fatal("session.history returned no snapshotId")
				}
			} else if page.SnapshotID != snapshot {
				t.Fatalf("the snapshot id changed mid-paging: %q then %q", snapshot, page.SnapshotID)
			}
			if len(page.Messages) == 0 && !page.Complete {
				t.Fatalf("session.history returned an empty page that is not complete (nextOffset %d)", page.NextOffset)
			}
			for _, m := range page.Messages {
				if seen[m.Timestamp] {
					t.Fatalf("message %d appeared on two pages", m.Timestamp)
				}
				seen[m.Timestamp] = true
				total++
			}
			if page.Complete {
				break
			}
			if page.NextOffset <= total-1 {
				t.Fatalf("session.history made no progress: nextOffset %d at %d messages", page.NextOffset, total)
			}
		}
		if len(seen) == len(msgs) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("paging yielded %d messages, want %d with no gaps", len(seen), len(msgs))
		}
		time.Sleep(2 * time.Millisecond)
	}
	// Every message of the transcript came back exactly once, across pages.
	for i := 0; i < len(msgs); i++ {
		if !seen[int64(i)] {
			t.Fatalf("message %d is missing from the paged transcript", i)
		}
	}

	// maxBytes below the floor is clamped up to 1 KiB, not honoured as a
	// zero-byte page; maxBytes far above the ceiling is clamped down; a negative
	// value is a parameter error.
	var tiny hostapi.WireHistoryPage
	if err := json.Unmarshal(env.mustRPC(t, env.ownerToken, lease, hostapi.MethodSessionHistory,
		hostapi.WireSessionHistoryParams{SessionID: created.Session.ID, MaxBytes: 1}), &tiny); err != nil {
		t.Fatalf("decode the clamped history page: %v", err)
	}
	if len(tiny.Messages) == 0 {
		t.Fatal("maxBytes=1 returned an empty page; the floor clamp was not applied")
	}
	if tiny.Complete {
		t.Fatal("maxBytes=1 returned the whole transcript as complete")
	}
	env.requireErrorCode(t, env.ownerToken, lease, hostapi.MethodSessionHistory,
		hostapi.WireSessionHistoryParams{SessionID: created.Session.ID, MaxBytes: -1}, hostapi.CodeInvalidParams)
	env.requireErrorCode(t, env.ownerToken, lease, hostapi.MethodSessionHistory,
		hostapi.WireSessionHistoryParams{SessionID: created.Session.ID, Offset: -1}, hostapi.CodeInvalidParams)
	env.requireErrorCode(t, env.ownerToken, lease, hostapi.MethodSessionHistory,
		hostapi.WireSessionHistoryParams{SessionID: created.Session.ID, LimitMessages: -1}, hostapi.CodeInvalidParams)
}

// TestCrossPrincipalAndCrossLeaseIsolation covers TC-SEC-007 (and TC-LIFE-009's
// cross-principal/lease isolation over the transport):
// a second lease of the same owner principal sees and controls nothing of the
// first one's owned session, an id it guesses answers exactly like a missing id,
// a subscription id it guesses answers 403 exactly like an unknown one, a detach
// does not disturb the other lease, and an ownerless session is available to the
// next owner lease per §6.1.
func TestCrossPrincipalAndCrossLeaseIsolation(t *testing.T) {
	env := newTestEnv(t)
	leaseA := env.ownerLease(t)
	createdA := env.createSession(t, env.ownerToken, leaseA)
	leaseB := env.ownerLease(t) // a second lease of the same owner principal
	createdB := env.createSession(t, env.ownerToken, leaseB)
	env.drainStreamExits()

	// Ownership is per lease, not per principal: B cannot read A's session …
	env.requireErrorCode(t, env.ownerToken, leaseB, hostapi.MethodSessionState,
		hostapi.WireSessionIDParams{SessionID: createdA.Session.ID}, hostapi.ErrCodeNotFound)
	// … nor control it.
	env.requireErrorCode(t, env.ownerToken, leaseB, hostapi.MethodSessionPrompt,
		hostapi.WirePromptParams{SessionID: createdA.Session.ID, Text: "hijack", ClientPromptID: "b-1"},
		hostapi.ErrCodeForbidden)
	env.requireErrorCode(t, env.ownerToken, leaseB, hostapi.MethodSessionClose,
		hostapi.WireSessionIDParams{SessionID: createdA.Session.ID}, hostapi.ErrCodeForbidden)
	env.requireErrorCode(t, env.ownerToken, leaseB, hostapi.MethodSessionResume,
		hostapi.WireSessionResumeParams{SessionID: createdA.Session.ID, Mode: hostapi.ResumeModeOwner, Subscribe: boolPtr(false)},
		hostapi.ErrCodeForbidden)

	// The answer for another lease's live session is the same as for an id that
	// does not exist, so guessing cannot probe for existence.
	status, missing := env.rpcCall(t, env.ownerToken, leaseB, hostapi.MethodSessionState,
		hostapi.WireSessionIDParams{SessionID: "no-such-session"})
	statusOther, hidden := env.rpcCall(t, env.ownerToken, leaseB, hostapi.MethodSessionState,
		hostapi.WireSessionIDParams{SessionID: createdA.Session.ID})
	if status != http.StatusOK || statusOther != http.StatusOK {
		t.Fatalf("session.state HTTP %d/%d, want 200 for both", status, statusOther)
	}
	if errorCodeOf(t, missing) != hostapi.ErrCodeNotFound || errorCodeOf(t, hidden) != hostapi.ErrCodeNotFound {
		t.Fatalf("a missing id answered %d and another lease's id %d, want %d for both",
			errorCodeOf(t, missing), errorCodeOf(t, hidden), hostapi.ErrCodeNotFound)
	}
	if len(missing.Result) != 0 || len(hidden.Result) != 0 {
		t.Fatal("a not-found answer carried a result")
	}

	// A guessed subscription id is a 403 exactly like an unknown one, and a
	// subscription of another principal is a 403 too: the answer never reveals
	// whether the id exists.
	obsLease := env.observerLease(t)
	// The observer principal sees neither owned session in its list.
	var obsList hostapi.WireListSessionsResult
	if err := json.Unmarshal(env.mustRPC(t, env.observerToken, obsLease, hostapi.MethodSessionList,
		hostapi.WireSessionListParams{}), &obsList); err != nil {
		t.Fatalf("decode the observer's session.list: %v", err)
	}
	for _, sm := range obsList.Sessions {
		if sm.ID == createdA.Session.ID || sm.ID == createdB.Session.ID {
			t.Fatalf("the observer's session.list returned an owned session %q", sm.ID)
		}
	}
	for _, tc := range []struct{ sub, token, lease string }{
		{"sub-guess-000000", env.ownerToken, leaseA},
		{createdA.SubscriptionID, env.observerToken, obsLease},
	} {
		resp, body := env.do(t, http.MethodGet, "/v2/events?subscription="+tc.sub, nil, streamAuthHeader(tc.token, tc.lease))
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("GET /v2/events?subscription=%s: HTTP %d, want 403 (%s)", tc.sub, resp.StatusCode, truncate(body, 120))
		}
		if string(body) != "forbidden\n" && string(body) != "forbidden" {
			t.Fatalf("GET /v2/events?subscription=%s body %q, want the uniform refusal", tc.sub, body)
		}
	}
	// A subscription is scoped to the lease that owns it: lease B opens B's own
	// subscription, while the same owner token from lease A is a different client
	// and is refused the uniform 403 (§5.4, §5.2).
	crossLease, crossBody := env.do(t, http.MethodGet,
		"/v2/events?subscription="+createdB.SubscriptionID, nil, streamAuthHeader(env.ownerToken, leaseA))
	if crossLease.StatusCode != http.StatusForbidden {
		t.Fatalf("B's subscription opened from lease A: HTTP %d, want 403 (%s)", crossLease.StatusCode, truncate(crossBody, 120))
	}
	if string(crossBody) != "forbidden\n" && string(crossBody) != "forbidden" {
		t.Fatalf("B's subscription from lease A body %q, want the uniform refusal", crossBody)
	}
	ownStream := openSSE(t, env.client, env.baseURL(),
		"/v2/events?subscription="+createdB.SubscriptionID, streamAuthHeader(env.ownerToken, leaseB))
	readyFrame := ownStream.nextData(streamExitTimeout)
	ready := decodeNotification(t, readyFrame)
	assertEventType(t, readyFrame, ready, hostapi.EventTypeStreamReady)
	ownStream.close()
	env.waitStreamExit(t, streamExitTimeout, "client-gone")
	// A ticket is bound to its own subscription: it cannot be replayed against
	// another subscription of the same principal.
	ticketA := env.issueTicket(t, env.ownerToken, leaseA, createdA.Session.ID, createdA.SubscriptionID)
	resp, body := env.do(t, http.MethodGet, ticketPath(createdB.SubscriptionID, ticketA.Ticket), nil, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("another subscription with A's ticket: HTTP %d, want 403 (%s)", resp.StatusCode, truncate(body, 120))
	}

	// A detaches its own session; B's session is untouched and A's session is
	// left ownerless for the next owner lease.
	env.mustRPC(t, env.ownerToken, leaseA, hostapi.MethodSessionDetach, hostapi.WireSessionDetachParams{
		SessionID: createdA.Session.ID, Reason: "done",
	})
	env.mustRPC(t, env.ownerToken, leaseB, hostapi.MethodSessionState,
		hostapi.WireSessionIDParams{SessionID: createdB.Session.ID})
	// The ownerless session is read-only and claimable (§6.1).
	taken := env.resumeOver(t, env.ownerToken, leaseB, hostapi.WireSessionResumeParams{
		SessionID: createdA.Session.ID, Mode: hostapi.ResumeModeOwner, Subscribe: boolPtr(true),
	})
	if taken.Role != hostapi.RoleOwner {
		t.Fatalf("taking over the ownerless session gave role %q, want owner", taken.Role)
	}
	if taken.SubscriptionID == "" {
		t.Fatal("the takeover returned no subscription")
	}
	// The old subscription of A is gone: lease A is no longer the owner, so the
	// stream cannot be reopened.
	resp, body = env.do(t, http.MethodGet, "/v2/events?subscription="+createdA.SubscriptionID, nil, streamAuthHeader(env.ownerToken, leaseA))
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusGone {
		t.Fatalf("the detached owner's subscription reopened with HTTP %d (%s)", resp.StatusCode, truncate(body, 120))
	}
}

// TestCwdAllowlistOverHTTP covers TC-SEC-012: with no allowlist only the host's
// startup directory is allowed, an escape attempt (a relative path, a symlink)
// is judged by its real path, an outside directory is ERR_FORBIDDEN while a
// non-existent one inside the allowlist is ERR_INVALID_PARAMS, and a persisted
// session whose cwd is outside the allowlist is neither listed nor resumable
// until it is.
func TestCwdAllowlistOverHTTP(t *testing.T) {
	allowed := t.TempDir()
	outside := t.TempDir()
	sessionsDir := t.TempDir()

	// Seed a persisted transcript whose cwd is outside the allowlist.
	store, err := session.NewStore(sessionsDir)
	if err != nil {
		t.Fatalf("session.NewStore: %v", err)
	}
	persistedID := session.NewID(time.Unix(1700000100, 0).UTC())
	if err := store.Save(session.SessionHeader{
		Version:   session.SchemaVersion,
		ID:        persistedID,
		CreatedAt: time.Unix(1700000100, 0).UTC(),
		UpdatedAt: time.Unix(1700000100, 0).UTC(),
		Cwd:       outside,
	}, agentcore.MessageList{agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent("from another host")},
		Timestamp: 1700000100000,
	}}); err != nil {
		t.Fatalf("seed the persisted session: %v", err)
	}

	newCwdEnv := func(allowedCwds []string) *testEnv {
		return newTestEnv(t, func(ec *envConfig) {
			ec.manager = func(c *hostmanager.Config) {
				c.StartupCwd = allowed
				c.SessionsDir = sessionsDir
				c.AllowedCwds = allowedCwds
			}
		})
	}
	env := newCwdEnv(nil)
	lease := env.ownerLease(t)

	// The empty cwd is the startup directory and is allowed.
	var created hostapi.WireCreateResult
	if err := json.Unmarshal(env.mustRPC(t, env.ownerToken, lease, hostapi.MethodSessionCreate,
		hostapi.WireSessionCreateParams{}), &created); err != nil {
		t.Fatalf("decode session.create: %v", err)
	}
	if created.Session.ID == "" {
		t.Fatal("session.create with the default cwd returned no session")
	}

	// An existing directory outside the allowlist is ERR_FORBIDDEN.
	env.requireErrorCode(t, env.ownerToken, lease, hostapi.MethodSessionCreate,
		hostapi.WireSessionCreateParams{Cwd: outside}, hostapi.ErrCodeForbidden)
	// A relative escape is resolved against the startup directory and refused.
	env.requireErrorCode(t, env.ownerToken, lease, hostapi.MethodSessionCreate,
		hostapi.WireSessionCreateParams{Cwd: filepath.Join("..", filepath.Base(outside))}, hostapi.ErrCodeForbidden)
	// A symlink inside the allowed directory that points outside is judged by its
	// real path, not by the path the client wrote.
	link := filepath.Join(allowed, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatalf("create the escaping symlink: %v", err)
	}
	env.requireErrorCode(t, env.ownerToken, lease, hostapi.MethodSessionCreate,
		hostapi.WireSessionCreateParams{Cwd: link}, hostapi.ErrCodeForbidden)
	// A path that does not exist at all inside the allowlist is a parameter error.
	env.requireErrorCode(t, env.ownerToken, lease, hostapi.MethodSessionCreate,
		hostapi.WireSessionCreateParams{Cwd: filepath.Join(allowed, "no-such-dir")}, hostapi.CodeInvalidParams)

	// The persisted session is not listed and cannot be resumed.
	var list hostapi.WireListSessionsResult
	if err := json.Unmarshal(env.mustRPC(t, env.ownerToken, lease, hostapi.MethodSessionList,
		hostapi.WireSessionListParams{}), &list); err != nil {
		t.Fatalf("decode session.list: %v", err)
	}
	for _, s := range list.Sessions {
		if s.ID == persistedID {
			t.Fatalf("session.list returned the out-of-allowlist persisted session %q", persistedID)
		}
	}
	env.requireErrorCode(t, env.ownerToken, lease, hostapi.MethodSessionResume,
		hostapi.WireSessionResumeParams{SessionID: persistedID, Mode: hostapi.ResumeModeOwner, Subscribe: boolPtr(false)},
		hostapi.ErrCodeForbidden)

	// With the directory on the allowlist the same transcript lists and resumes.
	env2 := newCwdEnv([]string{allowed, outside})
	lease2 := env2.ownerLease(t)
	if err := json.Unmarshal(env2.mustRPC(t, env2.ownerToken, lease2, hostapi.MethodSessionList,
		hostapi.WireSessionListParams{}), &list); err != nil {
		t.Fatalf("decode session.list: %v", err)
	}
	found := false
	for _, s := range list.Sessions {
		if s.ID == persistedID {
			found = true
		}
	}
	if !found {
		t.Fatalf("session.list did not return the now-allowed persisted session %q: %+v", persistedID, list.Sessions)
	}
	resumed := env2.resumeOver(t, env2.ownerToken, lease2, hostapi.WireSessionResumeParams{
		SessionID: persistedID, Mode: hostapi.ResumeModeOwner, IncludeHistory: boolPtr(true), Subscribe: boolPtr(false),
	})
	if resumed.Role != hostapi.RoleOwner {
		t.Fatalf("resuming the persisted session gave role %q, want owner", resumed.Role)
	}
	if resumed.History == nil || len(*resumed.History) == 0 {
		t.Fatal("resuming the persisted session lost its transcript")
	}
	// The resumed session is live under the new lease and reported in state.
	env2.mustRPC(t, env2.ownerToken, lease2, hostapi.MethodSessionState,
		hostapi.WireSessionIDParams{SessionID: persistedID})
}

// diagCapture records the diagnostics the manager and the transport emit so a
// test can assert no credential ever reaches them.
type diagCapture struct {
	mu    sync.Mutex
	lines []string
}

func (d *diagCapture) logf(format string, args ...any) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lines = append(d.lines, fmt.Sprintf(format, args...))
}

func (d *diagCapture) all() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.lines...)
}

// TestNoLongTermTokenLeaksOverHTTP covers TC-SEC-005: neither token appears in a
// response body, a response header, a URL, or a diagnostic line, while every
// credential-bearing path is exercised — hello, host.status, GET /v2/host, the
// schema, error answers, a ticket issue, an SSE open and a host panic.
func TestNoLongTermTokenLeaksOverHTTP(t *testing.T) {
	diag := &diagCapture{}
	env := newTestEnv(t, func(ec *envConfig) {
		ec.manager = func(c *hostmanager.Config) { c.Diagf = diag.logf }
		ec.server = func(c *Config) { c.Diagf = diag.logf }
	})
	lease := env.ownerLease(t)
	created := env.createSession(t, env.ownerToken, lease)
	tk := env.issueTicket(t, env.ownerToken, lease, created.Session.ID, created.SubscriptionID)
	secrets := []string{env.ownerToken, env.observerToken, tk.Ticket}

	// The credential-bearing endpoints answer without echoing any credential.
	for _, tc := range []struct {
		method string
		path   string
		body   []byte
		header map[string]string
	}{
		{http.MethodGet, "/v2/host", nil, authHeader(env.ownerToken)},
		{http.MethodGet, "/v2/schema", nil, authHeader(env.ownerToken)},
		{http.MethodPost, "/v2/rpc", []byte(`{"jsonrpc":"2.0","id":"h","method":"hello","params":{"version":2}}`), rpcHeaders(env.ownerToken, lease)},
		{http.MethodPost, "/v2/rpc", []byte(`{"jsonrpc":"2.0","id":"s","method":"host.status","params":{}}`), rpcHeaders(env.ownerToken, "")},
		// Errors from every layer: a bad token, a forbidden method, a bad method
		// name, malformed JSON and an unknown path.
		{http.MethodPost, "/v2/rpc", []byte(`{"jsonrpc":"2.0","id":"x","method":"session.list","params":{}}`), rpcHeaders("wrong-token", lease)},
		{http.MethodPost, "/v2/rpc", []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":"f","method":"session.prompt","params":{"sessionId":%q,"text":"x","clientPromptID":"c1"}}`, created.Session.ID)), rpcHeaders(env.observerToken, env.observerLease(t))},
		{http.MethodPost, "/v2/rpc", []byte(`{"jsonrpc":"2.0","id":"m","method":"no.such.method","params":{}}`), rpcHeaders(env.ownerToken, lease)},
		{http.MethodPost, "/v2/rpc", []byte(`{"jsonrpc":`), rpcHeaders(env.ownerToken, lease)},
		{http.MethodGet, "/v2/nope", nil, authHeader(env.ownerToken)},
	} {
		resp, body := env.do(t, tc.method, tc.path, tc.body, tc.header)
		assertNoSecret(t, tc.method+" "+tc.path, body, resp.Header, secrets...)
	}

	// The SSE ticket URL carries the ticket and no long-term token.
	path := ticketPath(created.SubscriptionID, tk.Ticket)
	stream := openSSE(t, env.client, env.baseURL(), path, nil)
	readyFrame := stream.nextData(streamExitTimeout)
	assertNoSecret(t, "the SSE handshake", []byte(readyFrame.Data), stream.resp.Header, secrets...)
	env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: "no secrets here"})
	frame := stream.nextData(streamExitTimeout)
	assertNoSecret(t, "the SSE event frame", []byte(frame.Data), stream.resp.Header, secrets...)
	stream.close()
	env.waitStreamExit(t, streamExitTimeout, "client-gone")

	// A ticket presented for another subscription: 403, echoing nothing.
	resp, body := env.do(t, http.MethodGet, ticketPath("sub-unknown", tk.Ticket), nil, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a ticket for an unknown subscription: HTTP %d, want 403", resp.StatusCode)
	}
	assertNoSecret(t, "the 403 answer", body, resp.Header, secrets...)

	// A host panic is logged and answered without the panic value reaching the
	// client and without a credential reaching the log.
	env.factory.hostAt(t, 0).setPanicSubmit(true)
	status, rpcResp := env.rpcCall(t, env.ownerToken, lease, hostapi.MethodSessionPrompt,
		hostapi.WirePromptParams{SessionID: created.Session.ID, Text: "boom", ClientPromptID: "c-panic"})
	if status != http.StatusOK || rpcResp.Error == nil || rpcResp.Error.Code != hostapi.CodeInternal {
		t.Fatalf("the panicking prompt: HTTP %d, error %+v; want -32603", status, rpcResp.Error)
	}
	raw, _ := json.Marshal(rpcResp)
	assertNoSecret(t, "the -32603 answer", raw, nil, secrets...)

	// No diagnostic line carries a credential, and the diagnostics did record the
	// panic (the sink is real, not silently discarded).
	lines := diag.all()
	if len(lines) == 0 {
		t.Fatal("no diagnostics were captured; the panic path did not log")
	}
	panicLogged := false
	for _, line := range lines {
		for _, secret := range secrets {
			if strings.Contains(line, secret) {
				t.Fatalf("a diagnostic line leaked a credential: %s", truncate([]byte(line), 200))
			}
		}
		if strings.Contains(line, "panic") {
			panicLogged = true
		}
	}
	if !panicLogged {
		t.Fatalf("the recovered panic was not logged: %v", lines)
	}
}
