// This file pins the rpc method table contract (§4.2, §4.10, §4.9 item 13):
// every method in the frozen hostapi table is either dispatched or refused with
// a documented wire code — never -32601 (only an unknown name is) and never
// -32603 (an unmapped internal error) — and the methods this phase does not
// serve answer their documented capability codes.
package hostmanager

import (
	"testing"

	"github.com/roberChen/pigo/internal/hostapi"
)

// notServedByTheManager lists the table methods the transport serves itself (or
// a later phase owns) and the manager therefore refuses with ERR_UNSUPPORTED.
// host.issueEventTicket moved into the dispatch table in P6a (the manager owns
// the ticket registry and its (lease, session, subscription, role) binding) and
// host.issueToken moved in with P7 (the manager owns the dynamic token
// registry), so the set is empty today: every method in the frozen table is
// answered by the manager itself.
var notServedByTheManager = map[string]bool{}

// TestMethodTableIsDispatchedOrRefusedWithADocumentedCode walks the frozen
// method table and proves the dispatch table covers it.
func TestMethodTableIsDispatchedOrRefusedWithADocumentedCode(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()

	for _, spec := range hostapi.MethodTable {
		method := spec.Method
		if method == hostapi.MethodHello || method == hostapi.MethodHostShutdown {
			// hello is a standalone first request, reachable through Manager.Hello
			// only; host.shutdown would end the fixture mid-walk. Both are covered
			// by their own contract tests.
			continue
		}

		_, err := f.call(lease, method, struct{}{})
		if err == nil {
			// An empty-params call may legitimately succeed for the reads that
			// take no required field (list, status, detach).
			continue
		}
		code := errCodeOf(t, err)

		switch {
		case code == hostapi.CodeMethodNotFound:
			t.Fatalf("%s is in the frozen table but the manager answers -32601 (missing from the dispatch table)", method)
		case code == hostapi.CodeInternal:
			t.Fatalf("%s answered -32603, an unmapped internal error", method)
		case spec.Reverse && code != hostapi.ErrCodeUnsupported:
			t.Fatalf("reverse request %s answered %d, want ERR_UNSUPPORTED (%d)", method, code, hostapi.ErrCodeUnsupported)
		}
		if spec.Reverse || notServedByTheManager[method] {
			if code != hostapi.ErrCodeUnsupported && code != hostapi.ErrCodeUnavailable {
				t.Fatalf("%s answered %d, want ERR_UNSUPPORTED/ERR_UNAVAILABLE (not served by the manager)", method, code)
			}
			continue
		}

		// Every other method is served: with an empty params object the refusal
		// is a parameter or capability decision, not "method missing".
		switch method {
		case hostapi.MethodSessionCreate, hostapi.MethodSessionList:
			// Both take no required field and succeed with {}.
			t.Fatalf("%s with {} failed: code = %d", method, code)
		default:
			if code != hostapi.CodeInvalidParams && code != hostapi.ErrCodeUnavailable && code != hostapi.ErrCodeForbidden {
				t.Fatalf("%s with {} answered %d, want INVALID_PARAMS or a capability refusal", method, code)
			}
		}
	}
}

// TestUnknownAndReverseMethodsAnswerTheirDocumentedCodes pins the three
// refusals of unknownMethodError: an unknown name is -32601, a reverse request
// name is ERR_UNSUPPORTED, and a known method this build does not serve is
// ERR_UNSUPPORTED/ERR_UNAVAILABLE — never a silent success.
func TestUnknownAndReverseMethodsAnswerTheirDocumentedCodes(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()

	if _, err := f.call(lease, "session.nope", struct{}{}); errCodeOf(t, err) != hostapi.CodeMethodNotFound {
		t.Fatalf("unknown method: code = %d, want -32601", errCodeOf(t, err))
	}
	for _, reverse := range []string{hostapi.MethodPermissionRequest, hostapi.MethodAskRequest} {
		if _, err := f.call(lease, reverse, struct{}{}); errCodeOf(t, err) != hostapi.ErrCodeUnsupported {
			t.Fatalf("reverse request %s via Call: code = %d, want ERR_UNSUPPORTED", reverse, errCodeOf(t, err))
		}
	}
	for _, tool := range []string{hostapi.MethodToolAttach, hostapi.MethodToolInput, hostapi.MethodToolDetach} {
		// Tool interaction is served since P7 (§4.8): with empty params the
		// refusal is a parameter decision, never ERR_UNAVAILABLE.
		if _, err := f.call(lease, tool, struct{}{}); errCodeOf(t, err) != hostapi.CodeInvalidParams {
			t.Fatalf("%s: code = %d, want INVALID_PARAMS", tool, errCodeOf(t, err))
		}
	}
	// The one host method the transport owns is known but not served here.
	// host.issueEventTicket is served by the manager since P6a and
	// host.issueToken since P7; with empty params both answer INVALID_PARAMS.
	for _, m := range []string{hostapi.MethodHostIssueToken} {
		if _, err := f.call(lease, m, struct{}{}); errCodeOf(t, err) != hostapi.CodeInvalidParams {
			t.Fatalf("%s: code = %d, want %d", m, errCodeOf(t, err), hostapi.CodeInvalidParams)
		}
	}
	if _, err := f.call(lease, hostapi.MethodHostIssueEventTicket, struct{}{}); errCodeOf(t, err) != hostapi.CodeInvalidParams {
		t.Fatalf("%s: code = %d, want %d", hostapi.MethodHostIssueEventTicket, errCodeOf(t, err), hostapi.CodeInvalidParams)
	}
}

// TestCallRefusesHelloBeforeTheMethodTable pins the Call entry's guard order:
// `hello` is refused with -32600 (the same code a batch carrying hello gets)
// before the method table and the lease lookup, so a request-shape error never
// depends on host state — an unknown lease or a shut-down manager does not turn
// it into ERR_LEASE_EXPIRED/ERR_CLOSED, and it is never answered with the
// misleading ERR_UNSUPPORTED from the policy table (hello has no policy entry
// because it mints the lease).
func TestCallRefusesHelloBeforeTheMethodTable(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()

	// A live lease: -32600, and the hello did not mint or refresh anything.
	if _, err := f.call(lease, hostapi.MethodHello, struct{}{}); errCodeOf(t, err) != hostapi.CodeInvalidRequest {
		t.Fatalf("Call(hello) with a live lease: code = %d, want %d", errCodeOf(t, err), hostapi.CodeInvalidRequest)
	}
	// No lease at all: the shape error still wins over ERR_LEASE_EXPIRED.
	if _, err := f.m.Call(t.Context(), "no-such-lease", hostapi.MethodHello, []byte(`{}`)); errCodeOf(t, err) != hostapi.CodeInvalidRequest {
		t.Fatalf("Call(hello) with an unknown lease: code = %d, want %d", errCodeOf(t, err), hostapi.CodeInvalidRequest)
	}
	// An unknown method keeps its own -32601 (also before the lease lookup).
	if _, err := f.m.Call(t.Context(), "no-such-lease", "session.nope", []byte(`{}`)); errCodeOf(t, err) != hostapi.CodeMethodNotFound {
		t.Fatalf("Call(unknown) with an unknown lease: code = %d, want %d", errCodeOf(t, err), hostapi.CodeMethodNotFound)
	}
	// A known method with an unknown lease is ERR_LEASE_EXPIRED.
	if _, err := f.m.Call(t.Context(), "no-such-lease", hostapi.MethodSessionList, []byte(`{}`)); errCodeOf(t, err) != hostapi.ErrCodeLeaseExpired {
		t.Fatalf("Call(session.list) with an unknown lease: code = %d, want %d", errCodeOf(t, err), hostapi.ErrCodeLeaseExpired)
	}

	// After shutdown the manager refuses every Call: hello is still -32600, a
	// known method is ERR_CLOSED regardless of the lease argument.
	if res := f.m.Shutdown(t.Context(), hostapi.ShutdownReasonShutdown); !res.OK {
		t.Fatalf("Shutdown = %+v", res)
	}
	if _, err := f.m.Call(t.Context(), lease, hostapi.MethodHello, []byte(`{}`)); errCodeOf(t, err) != hostapi.CodeInvalidRequest {
		t.Fatalf("Call(hello) after shutdown: code = %d, want %d", errCodeOf(t, err), hostapi.CodeInvalidRequest)
	}
	if _, err := f.m.Call(t.Context(), lease, hostapi.MethodSessionList, []byte(`{}`)); errCodeOf(t, err) != hostapi.ErrCodeClosed {
		t.Fatalf("Call(session.list) after shutdown: code = %d, want %d", errCodeOf(t, err), hostapi.ErrCodeClosed)
	}
	if _, err := f.m.Call(t.Context(), "no-such-lease", "session.nope", []byte(`{}`)); errCodeOf(t, err) != hostapi.CodeMethodNotFound {
		t.Fatalf("Call(unknown) after shutdown: code = %d, want %d", errCodeOf(t, err), hostapi.CodeMethodNotFound)
	}
}
