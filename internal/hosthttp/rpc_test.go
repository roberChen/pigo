// This file tests POST /v2/rpc: the JSON-RPC envelope, hello, notifications,
// batches, pure responses, the error shapes of §4.5 and the HTTP-level answers
// (415, 413, 200-with-error, 204) (spec-host-standard-interface §4.1, §4.2,
// §4.5, §4.6, §4.7, §5.2).
package hosthttp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostmanager"
)

// postRaw posts one raw body to /v2/rpc and returns the status, headers and body.
func (e *testEnv) postRaw(t *testing.T, token, lease string, body []byte, contentType string) (*http.Response, []byte) {
	t.Helper()
	h := map[string]string{"Authorization": "Bearer " + token}
	if contentType != "" {
		h["Content-Type"] = contentType
	}
	if lease != "" {
		h["X-Pigo-Lease"] = lease
	}
	return e.do(t, http.MethodPost, "/v2/rpc", body, h)
}

// TestRPCContentTypeGate covers §4.1: only application/json (parameters allowed)
// and application/json-rpc are accepted, and the refusal is a 415 before any
// JSON-RPC parsing.
func TestRPCContentTypeGate(t *testing.T) {
	env := newTestEnv(t)
	body := []byte(`{"jsonrpc":"2.0","id":"1","method":"host.status","params":{}}`)

	for _, ct := range []string{"", "text/plain", "application/x-www-form-urlencoded", "application/json; charset", "application/JSON2"} {
		resp, got := env.postRaw(t, env.ownerToken, "", body, ct)
		if resp.StatusCode != http.StatusUnsupportedMediaType {
			t.Fatalf("POST /v2/rpc with Content-Type %q: HTTP %d, want 415 (%s)", ct, resp.StatusCode, got)
		}
		assertNoSecret(t, "the 415 answer", got, resp.Header, env.ownerToken, env.observerToken)
	}

	for _, ct := range []string{"application/json", "application/json; charset=utf-8", "application/json-rpc", "Application/JSON; charset=UTF-8"} {
		resp, got := env.postRaw(t, env.ownerToken, "", body, ct)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST /v2/rpc with Content-Type %q: HTTP %d, want 200 (%s)", ct, resp.StatusCode, got)
		}
	}

	// The auth gate runs before the content-type gate: no credential is a 401
	// even without a content type.
	resp, got := env.do(t, http.MethodPost, "/v2/rpc", body, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("POST /v2/rpc without credentials or content type: HTTP %d, want 401 (%s)", resp.StatusCode, got)
	}
}

// TestRPCBodyLimit covers the body cap: a body over hello.limits.maxFrameBytes is
// a 413, both when the client declares the length and when it streams the body
// (§4.5, §5.4).
func TestRPCBodyLimit(t *testing.T) {
	const frameLimit = 1024
	env := newTestEnv(t, func(ec *envConfig) {
		ec.manager = func(c *hostmanager.Config) {
			lim := hostapi.DefaultLimits()
			lim.MaxFrameBytes = frameLimit
			c.Limits = lim
		}
	})
	big := make([]byte, frameLimit*4)
	for i := range big {
		big[i] = 'x'
	}
	body := append([]byte(`{"jsonrpc":"2.0","id":"1","method":"host.status","params":{"pad":"`), big...)
	body = append(body, []byte(`"}}`)...)

	resp, got := env.postRaw(t, env.ownerToken, "", body, "application/json")
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("POST /v2/rpc over the limit: HTTP %d, want 413 (%s)", resp.StatusCode, truncate(got, 120))
	}
	assertNoSecret(t, "the 413 answer", got, resp.Header, env.ownerToken, env.observerToken)

	// The same limit applies to a chunked body (no Content-Length).
	req, err := http.NewRequest(http.MethodPost, env.baseURL()+"/v2/rpc", io.NopCloser(bytes.NewReader(body)))
	if err != nil {
		t.Fatalf("build the chunked request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+env.ownerToken)
	req.Header.Set("Content-Type", "application/json")
	resp2, err := env.client.Do(req)
	if err != nil {
		t.Fatalf("POST the chunked body: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusRequestEntityTooLarge {
		data, _ := io.ReadAll(resp2.Body)
		t.Fatalf("POST /v2/rpc with a chunked oversize body: HTTP %d, want 413 (%s)", resp2.StatusCode, truncate(data, 120))
	}
}

// TestHelloContract covers hello over HTTP: the result carries the version
// window, the lease, the lease TTL, the lease capabilities, the limits and the
// "http" transport — and never a token (§4.2, §5.2).
func TestHelloContract(t *testing.T) {
	env := newTestEnv(t)
	status, resp := env.rpcCall(t, env.ownerToken, "", hostapi.MethodHello, hostapi.WireHelloParams{
		Version: hostapi.Version,
		Client:  "pigo-test/1",
	})
	if status != http.StatusOK {
		t.Fatalf("hello: HTTP %d", status)
	}
	if resp.Error != nil {
		t.Fatalf("hello error: %+v", resp.Error)
	}
	if string(resp.ID) != `"c-1"` {
		t.Fatalf("hello response id %s, want the request id", resp.ID)
	}
	var res hostapi.WireHelloResult
	decodeResult(t, resp, &res)
	if res.Version != hostapi.Version || res.MinVersion != hostapi.MinVersion {
		t.Fatalf("hello version %d min %d, want %d/%d", res.Version, res.MinVersion, hostapi.Version, hostapi.MinVersion)
	}
	if res.LeaseID == "" {
		t.Fatal("hello returned no leaseId")
	}
	if res.LeaseTTLMs != hostapi.DefaultLeaseTTLMs {
		t.Fatalf("hello leaseTtlMs %d, want %d", res.LeaseTTLMs, hostapi.DefaultLeaseTTLMs)
	}
	if res.Transport != "http" {
		t.Fatalf("hello transport %q, want http", res.Transport)
	}
	if res.Limits.MaxFrameBytes != hostapi.DefaultMaxFrameBytes {
		t.Fatalf("hello limits.maxFrameBytes %d, want the configured %d", res.Limits.MaxFrameBytes, hostapi.DefaultMaxFrameBytes)
	}
	for _, cap := range []string{hostapi.CapLease, hostapi.CapSubscription, hostapi.CapHTTP, hostapi.CapEventsSSE} {
		if !containsString(res.Capabilities, cap) {
			t.Fatalf("hello capabilities %v, missing %q", res.Capabilities, cap)
		}
	}
	raw, _ := json.Marshal(res)
	assertNoSecret(t, "the hello result", raw, nil, env.ownerToken, env.observerToken)

	// The observer's hello carries the observer role capability and no owner-only
	// grant.
	status, resp = env.rpcCall(t, env.observerToken, "", hostapi.MethodHello, hostapi.WireHelloParams{Version: hostapi.Version})
	if status != http.StatusOK || resp.Error != nil {
		t.Fatalf("observer hello: HTTP %d, error %+v", status, resp.Error)
	}
	var obs hostapi.WireHelloResult
	decodeResult(t, resp, &obs)
	if !containsString(obs.Capabilities, hostapi.CapObserver) {
		t.Fatalf("observer hello capabilities %v, missing %q", obs.Capabilities, hostapi.CapObserver)
	}
	if containsString(obs.Capabilities, hostapi.CapInvoke) {
		t.Fatalf("observer hello capabilities %v must not include invoke", obs.Capabilities)
	}

	// A wrong version is 1012 at HTTP 200.
	env.requireErrorCode(t, env.ownerToken, "", hostapi.MethodHello, hostapi.WireHelloParams{Version: hostapi.Version + 1},
		hostapi.ErrCodeVersionUnsupported)
}

// TestHelloTokenMustMatchBearer covers the HTTP-specific hello rule: a
// params.token, when sent, must equal the Bearer credential, otherwise 401
// (§5.2). A matching one is accepted.
func TestHelloTokenMustMatchBearer(t *testing.T) {
	env := newTestEnv(t)

	// A matching token is fine.
	status, resp := env.rpcCall(t, env.ownerToken, "", hostapi.MethodHello, hostapi.WireHelloParams{
		Version: hostapi.Version,
		Token:   env.ownerToken,
	})
	if status != http.StatusOK || resp.Error != nil {
		t.Fatalf("hello with a matching params.token: HTTP %d, error %+v", status, resp.Error)
	}

	// A mismatched token is a 401 with a bare body.
	status, resp = env.rpcCall(t, env.ownerToken, "", hostapi.MethodHello, hostapi.WireHelloParams{
		Version: hostapi.Version,
		Token:   env.observerToken,
	})
	if status != http.StatusUnauthorized {
		t.Fatalf("hello with another principal's params.token: HTTP %d, want 401", status)
	}
	if resp.Error != nil || len(resp.Result) != 0 {
		t.Fatalf("the 401 answer carried a JSON-RPC object: %+v", resp)
	}

	// The observer's Bearer with the owner's token in params is a 401 too.
	status, _ = env.rpcCall(t, env.observerToken, "", hostapi.MethodHello, hostapi.WireHelloParams{
		Version: hostapi.Version,
		Token:   env.ownerToken,
	})
	if status != http.StatusUnauthorized {
		t.Fatalf("observer hello claiming the owner token: HTTP %d, want 401", status)
	}
}

// TestHelloRenewsLeaseAndHeaderWins covers lease renewal: a hello naming the
// lease returns the same lease id, the X-Pigo-Lease header wins over
// params.leaseId, and an expired lease yields a new one.
func TestHelloRenewsLeaseAndHeaderWins(t *testing.T) {
	env := newTestEnv(t)
	lease := env.ownerLease(t)

	// params.leaseId renews the same lease.
	status, resp := env.rpcCall(t, env.ownerToken, "", hostapi.MethodHello, hostapi.WireHelloParams{
		Version: hostapi.Version,
		LeaseID: lease,
	})
	if status != http.StatusOK || resp.Error != nil {
		t.Fatalf("hello renewal: HTTP %d, error %+v", status, resp.Error)
	}
	var renewed hostapi.WireHelloResult
	decodeResult(t, resp, &renewed)
	if renewed.LeaseID != lease {
		t.Fatalf("hello renewal returned lease %q, want %q", renewed.LeaseID, lease)
	}

	// The X-Pigo-Lease header wins over a bogus params.leaseId: the header names
	// the live lease, so the renewal keeps it.
	status, resp = env.rpcCall(t, env.ownerToken, lease, hostapi.MethodHello, hostapi.WireHelloParams{
		Version: hostapi.Version,
		LeaseID: "l-bogus",
	})
	if status != http.StatusOK || resp.Error != nil {
		t.Fatalf("hello renewal through the header: HTTP %d, error %+v", status, resp.Error)
	}
	var headerRenewed hostapi.WireHelloResult
	decodeResult(t, resp, &headerRenewed)
	if headerRenewed.LeaseID != lease {
		t.Fatalf("hello with the X-Pigo-Lease header returned lease %q, want %q", headerRenewed.LeaseID, lease)
	}

	// An expired lease is not renewed: hello creates a fresh one.
	env.clock.Advance(hostapi.DefaultLeaseTTLMs*time.Millisecond + time.Second)
	status, resp = env.rpcCall(t, env.ownerToken, "", hostapi.MethodHello, hostapi.WireHelloParams{
		Version: hostapi.Version,
		LeaseID: lease,
	})
	if status != http.StatusOK || resp.Error != nil {
		t.Fatalf("hello after the lease lapsed: HTTP %d, error %+v", status, resp.Error)
	}
	var fresh hostapi.WireHelloResult
	decodeResult(t, resp, &fresh)
	if fresh.LeaseID == "" || fresh.LeaseID == lease {
		t.Fatalf("hello after the lease lapsed returned lease %q, want a new one", fresh.LeaseID)
	}
}

// TestHelloParamsShapeErrors covers the -32602 answers of a malformed hello.
func TestHelloParamsShapeErrors(t *testing.T) {
	env := newTestEnv(t)
	for _, params := range []json.RawMessage{
		json.RawMessage(`42`),
		json.RawMessage(`"hello"`),
		json.RawMessage(`{"version":"two"}`),
	} {
		req := hostapi.Request{JSONRPC: hostapi.JSONRPCVersion, ID: json.RawMessage(`"p1"`), Method: hostapi.MethodHello, Params: params}
		status, resp := env.doRPC(t, env.ownerToken, "", req)
		if status != http.StatusOK {
			t.Fatalf("hello with params %s: HTTP %d, want 200", params, status)
		}
		if resp.Error == nil || resp.Error.Code != hostapi.CodeInvalidParams {
			t.Fatalf("hello with params %s: error %+v, want -32602", params, resp.Error)
		}
		if string(resp.ID) != `"p1"` {
			t.Fatalf("hello with params %s: id %s, want p1", params, resp.ID)
		}
	}
}

// TestLeaseIsolation covers the lease rules on HTTP: a missing lease is 1018, a
// lease of another principal is 1018 (not 401), and params.leaseId stands in
// for the X-Pigo-Lease header (§4.2, §5.2).
func TestLeaseIsolation(t *testing.T) {
	env := newTestEnv(t)
	ownerLease := env.ownerLease(t)
	created := env.createSession(t, env.ownerToken, ownerLease)

	// No lease at all: 1018.
	env.requireErrorCode(t, env.ownerToken, "", hostapi.MethodSessionState,
		hostapi.WireSessionIDParams{SessionID: created.Session.ID}, hostapi.ErrCodeLeaseExpired)

	// The owner's lease presented with the observer token: 1018, not 401/403.
	env.requireErrorCode(t, env.observerToken, ownerLease, hostapi.MethodSessionState,
		hostapi.WireSessionIDParams{SessionID: created.Session.ID}, hostapi.ErrCodeLeaseExpired)

	// An unknown lease: 1018.
	env.requireErrorCode(t, env.ownerToken, "l-does-not-exist", hostapi.MethodSessionState,
		hostapi.WireSessionIDParams{SessionID: created.Session.ID}, hostapi.ErrCodeLeaseExpired)

	// The lease in params works without the header.
	status, resp := env.rpcCall(t, env.ownerToken, "", hostapi.MethodSessionState, struct {
		SessionID string `json:"sessionId"`
		LeaseID   string `json:"leaseId"`
	}{SessionID: created.Session.ID, LeaseID: ownerLease})
	if status != http.StatusOK || resp.Error != nil {
		t.Fatalf("session.state with params.leaseId: HTTP %d, error %+v", status, resp.Error)
	}

	// The header wins over a bogus params.leaseId: the header names the live
	// lease, so the read succeeds.
	status, resp = env.rpcCall(t, env.ownerToken, ownerLease, hostapi.MethodSessionState, struct {
		SessionID string `json:"sessionId"`
		LeaseID   string `json:"leaseId"`
	}{SessionID: created.Session.ID, LeaseID: "l-bogus"})
	if status != http.StatusOK || resp.Error != nil {
		t.Fatalf("session.state with the header beating params.leaseId: HTTP %d, error %+v", status, resp.Error)
	}

	// The host.status method needs no lease at all.
	status, resp = env.rpcCall(t, env.ownerToken, "", hostapi.MethodHostStatus, nil)
	if status != http.StatusOK || resp.Error != nil {
		t.Fatalf("host.status without a lease: HTTP %d, error %+v", status, resp.Error)
	}
}

// TestJSONRPCMalformedRequests covers the parse-level answers of §4.5: an
// unrecoverable payload is a 400 with a JSON-RPC error body, a recoverable one
// (a usable id) is a 200 with the error object so the client can correlate it.
func TestJSONRPCMalformedRequests(t *testing.T) {
	env := newTestEnv(t)

	badRequests := []struct {
		name     string
		body     string
		wantCode int
	}{
		{"truncated object", `{"jsonrpc":"2.0","id":"1","method":"host.status"`, hostapi.CodeParse},
		{"not json", `not json at all`, hostapi.CodeParse},
		{"empty body", ``, hostapi.CodeParse},
		{"bare string", `"hello"`, hostapi.CodeInvalidRequest},
		{"bare number", `42`, hostapi.CodeInvalidRequest},
		{"empty batch", `[]`, hostapi.CodeInvalidRequest},
		{"batch of scalars", `[1,2]`, hostapi.CodeInvalidRequest},
		{"batch with a non-object", `[{"jsonrpc":"2.0","id":"1","method":"host.status"},7]`, hostapi.CodeInvalidRequest},
		{"hello inside a batch", `[{"jsonrpc":"2.0","id":"1","method":"hello","params":{"version":2}}]`, hostapi.CodeInvalidRequest},
		{"response inside a batch", `[{"jsonrpc":"2.0","id":"srv-1","result":{}}]`, hostapi.CodeInvalidRequest},
		{"boolean id", `{"jsonrpc":"2.0","id":true,"method":"host.status"}`, hostapi.CodeInvalidRequest},
		{"object id", `{"jsonrpc":"2.0","id":{"a":1},"method":"host.status"}`, hostapi.CodeInvalidRequest},
		{"response without id", `{"jsonrpc":"2.0","result":{}}`, hostapi.CodeInvalidRequest},
		{"null id request", `{"jsonrpc":"2.0","id":null,"method":"host.status"}`, -1}, // a notification: 204
	}
	for _, tc := range badRequests {
		resp, body := env.postRaw(t, env.ownerToken, "", []byte(tc.body), "application/json")
		if tc.wantCode == -1 {
			if resp.StatusCode != http.StatusNoContent {
				t.Fatalf("%s: HTTP %d, want 204 (%s)", tc.name, resp.StatusCode, truncate(body, 120))
			}
			if len(body) != 0 {
				t.Fatalf("%s: 204 body %q, want empty", tc.name, body)
			}
			continue
		}
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: HTTP %d, want 400 (%s)", tc.name, resp.StatusCode, truncate(body, 120))
		}
		var out hostapi.Response
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("%s: 400 body %q is not a JSON-RPC error: %v", tc.name, truncate(body, 120), err)
		}
		if out.Error == nil || out.Error.Code != tc.wantCode {
			t.Fatalf("%s: 400 body %s, want error code %d", tc.name, truncate(body, 160), tc.wantCode)
		}
		if string(out.ID) != "null" {
			t.Fatalf("%s: 400 error id %s, want null", tc.name, out.ID)
		}
		assertNoSecret(t, tc.name, body, resp.Header, env.ownerToken, env.observerToken)
	}

	// A request object that is invalid but still carries a usable id keeps HTTP
	// 200 so the client can match the error to its request.
	for _, body := range []string{
		`{"jsonrpc":"1.0","id":"corr-1","method":"host.status"}`,
		`{"id":"corr-1","method":"host.status"}`,
		`{"jsonrpc":"2.0","id":"corr-1"}`,
		`{"jsonrpc":"2.0","id":"corr-1","method":""}`,
		`{"jsonrpc":"2.0","id":"corr-1","method":"host.status","result":{}}`,
		`{"jsonrpc":"2.0","id":"corr-1","result":{},"error":{"code":1,"message":"x"}}`,
	} {
		resp, got := env.postRaw(t, env.ownerToken, "", []byte(body), "application/json")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: HTTP %d, want 200 (%s)", body, resp.StatusCode, truncate(got, 120))
		}
		var out hostapi.Response
		if err := json.Unmarshal(got, &out); err != nil {
			t.Fatalf("%s: probe body %q: %v", body, truncate(got, 120), err)
		}
		if out.Error == nil || out.Error.Code != hostapi.CodeInvalidRequest {
			t.Fatalf("%s: response %s, want -32600", body, truncate(got, 160))
		}
		if string(out.ID) != `"corr-1"` {
			t.Fatalf("%s: response id %s, want the recoverable id corr-1", body, out.ID)
		}
	}
}

// TestUnknownMethodAndNotification covers -32601 for an unknown method and the
// 204 answer for a notification (which is never dispatched, §4.1).
func TestUnknownMethodAndNotification(t *testing.T) {
	env := newTestEnv(t)
	lease := env.ownerLease(t)

	// An unknown method is HTTP 200 with -32601.
	env.requireErrorCode(t, env.ownerToken, lease, "session.doesNotExist", nil, hostapi.CodeMethodNotFound)

	// A request without an id is a notification: 204, no body, no dispatch.
	resp, body := env.postRaw(t, env.ownerToken, lease,
		[]byte(`{"jsonrpc":"2.0","method":"session.create","params":{}}`), "application/json")
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("a notification: HTTP %d, want 204 (%s)", resp.StatusCode, truncate(body, 120))
	}
	if len(body) != 0 {
		t.Fatalf("a notification answered with a body: %q", body)
	}
	// The notification created nothing.
	var st hostapi.WireHostStatus
	decodeResult(t, func() *rpcResponse {
		_, r := env.rpcCall(t, env.ownerToken, "", hostapi.MethodHostStatus, nil)
		return r
	}(), &st)
	if st.Sessions != 0 {
		t.Fatalf("a notification created %d sessions, want 0", st.Sessions)
	}

	// A notification with an unknown method is accepted silently as well.
	resp, body = env.postRaw(t, env.ownerToken, lease,
		[]byte(`{"jsonrpc":"2.0","method":"no.such.method","params":{}}`), "application/json")
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("an unknown notification: HTTP %d, want 204 (%s)", resp.StatusCode, truncate(body, 120))
	}
}

// TestBatchRequests covers the batch rules of §4.1: strict sequential order, one
// response item per request, nothing for notifications, and 204 when the batch
// only held notifications.
func TestBatchRequests(t *testing.T) {
	env := newTestEnv(t)
	lease := env.ownerLease(t)
	created := env.createSession(t, env.ownerToken, lease)

	// A mixed batch: two requests and one notification in the middle.
	batch := []json.RawMessage{
		json.RawMessage(`{"jsonrpc":"2.0","id":"b1","method":"host.status","params":{}}`),
		json.RawMessage(`{"jsonrpc":"2.0","method":"session.create","params":{}}`),
		json.RawMessage(fmt.Sprintf(`{"jsonrpc":"2.0","id":"b2","method":"session.state","params":{"sessionId":%q}}`, created.Session.ID)),
	}
	raw, err := json.Marshal(batch)
	if err != nil {
		t.Fatalf("marshal the batch: %v", err)
	}
	resp, body := env.postRaw(t, env.ownerToken, lease, raw, "application/json")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("batch: HTTP %d, want 200 (%s)", resp.StatusCode, truncate(body, 160))
	}
	var items []hostapi.Response
	if err := json.Unmarshal(body, &items); err != nil {
		t.Fatalf("decode the batch response %q: %v", truncate(body, 160), err)
	}
	if len(items) != 2 {
		t.Fatalf("the batch answered %d items, want 2 (the notification produces none)", len(items))
	}
	if string(items[0].ID) != `"b1"` || string(items[1].ID) != `"b2"` {
		t.Fatalf("batch response ids %s, %s; want b1 then b2 in input order", items[0].ID, items[1].ID)
	}
	if items[0].Error != nil || items[1].Error != nil {
		t.Fatalf("batch item errors %+v, %+v; want none", items[0].Error, items[1].Error)
	}
	if !json.Valid(items[0].Result) || !json.Valid(items[1].Result) {
		t.Fatal("a batch item carried an invalid result")
	}

	// An error in one item stays in that item: the rest of the batch succeeds.
	batch = []json.RawMessage{
		json.RawMessage(fmt.Sprintf(`{"jsonrpc":"2.0","id":"e1","method":"host.issueEventTicket","params":{"sessionId":%q,"subscriptionId":"sub_bogus"}}`, created.Session.ID)),
		json.RawMessage(`{"jsonrpc":"2.0","id":"e2","method":"no.such.method","params":{}}`),
		json.RawMessage(`{"jsonrpc":"2.0","id":"e3","method":"host.status","params":{}}`),
	}
	raw, _ = json.Marshal(batch)
	resp, body = env.postRaw(t, env.ownerToken, lease, raw, "application/json")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("batch with a failing item: HTTP %d, want 200", resp.StatusCode)
	}
	items = nil
	if err := json.Unmarshal(body, &items); err != nil {
		t.Fatalf("decode the batch response: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("the batch answered %d items, want 3", len(items))
	}
	if items[0].Error == nil || items[0].Error.Code != hostapi.ErrCodeForbidden {
		t.Fatalf("item e1 error %+v, want %d", items[0].Error, hostapi.ErrCodeForbidden)
	}
	if items[1].Error == nil || items[1].Error.Code != hostapi.CodeMethodNotFound {
		t.Fatalf("item e2 error %+v, want -32601", items[1].Error)
	}
	if items[2].Error != nil {
		t.Fatalf("item e3 error %+v, want none", items[2].Error)
	}

	// A batch of notifications only is a 204 with no body.
	raw = []byte(`[{"jsonrpc":"2.0","method":"host.status","params":{}},{"jsonrpc":"2.0","method":"host.status","params":{}}]`)
	resp, body = env.postRaw(t, env.ownerToken, lease, raw, "application/json")
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("a notifications-only batch: HTTP %d, want 204 (%s)", resp.StatusCode, truncate(body, 120))
	}
	if len(body) != 0 {
		t.Fatalf("a notifications-only batch answered with a body: %q", body)
	}

	// A batch over the item limit is a 400 with -32600.
	tooMany := make([]json.RawMessage, hostapi.MaxBatch+1)
	for i := range tooMany {
		tooMany[i] = json.RawMessage(fmt.Sprintf(`{"jsonrpc":"2.0","id":"x%d","method":"host.status","params":{}}`, i))
	}
	raw, _ = json.Marshal(tooMany)
	resp, body = env.postRaw(t, env.ownerToken, lease, raw, "application/json")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("an oversize batch: HTTP %d, want 400", resp.StatusCode)
	}
	var out hostapi.Response
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode the oversize batch answer: %v", err)
	}
	if out.Error == nil || out.Error.Code != hostapi.CodeInvalidRequest {
		t.Fatalf("oversize batch error %+v, want -32600", out.Error)
	}
}

// TestPureResponsePosts covers the pure-response branch of POST /v2/rpc: every
// answer is a bare 204 (§4.1, §4.7) — no pending state leaks to the client.
func TestPureResponsePosts(t *testing.T) {
	env := newTestEnv(t)
	lease := env.ownerLease(t)

	bodies := []struct {
		name   string
		body   string
		header map[string]string
	}{
		{"known-looking id, no lease header", `{"jsonrpc":"2.0","id":"srv-abc","result":{"allow":true}}`, nil},
		{"known-looking id, with lease", `{"jsonrpc":"2.0","id":"srv-abc","result":{"allow":true}}`, map[string]string{"X-Pigo-Lease": lease}},
		{"error response", `{"jsonrpc":"2.0","id":"srv-abc","error":{"code":1015,"message":"cancelled"}}`, map[string]string{"X-Pigo-Lease": lease}},
		{"non-server id", `{"jsonrpc":"2.0","id":"c-1","result":{}}`, map[string]string{"X-Pigo-Lease": lease}},
		{"id with a ticket-ish lease", `{"jsonrpc":"2.0","id":"srv-abc","result":null}`, map[string]string{"X-Pigo-Lease": "l-unknown"}},
	}
	for _, tc := range bodies {
		h := map[string]string{
			"Content-Type":  "application/json",
			"Authorization": "Bearer " + env.ownerToken,
		}
		for k, v := range tc.header {
			h[k] = v
		}
		resp, body := env.do(t, http.MethodPost, "/v2/rpc", []byte(tc.body), h)
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("%s: HTTP %d, want 204 (%s)", tc.name, resp.StatusCode, truncate(body, 120))
		}
		if len(body) != 0 {
			t.Fatalf("%s: 204 body %q, want empty", tc.name, body)
		}
	}

	// A response typed request is still refused: a payload with both a method and
	// a result is not a response.
	resp, body := env.postRaw(t, env.ownerToken, lease,
		[]byte(`{"jsonrpc":"2.0","id":"srv-abc","method":"host.status","result":{}}`), "application/json")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("a malformed response-shaped request: HTTP %d, want 200 (%s)", resp.StatusCode, truncate(body, 120))
	}
	var out hostapi.Response
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode the answer: %v", err)
	}
	if out.Error == nil || out.Error.Code != hostapi.CodeInvalidRequest {
		t.Fatalf("error %+v, want -32600", out.Error)
	}
}

// TestSessionLifecycleOverHTTP drives one session end to end over the HTTP
// transport: create, state, idempotent close and the post-close read.
func TestSessionLifecycleOverHTTP(t *testing.T) {
	env := newTestEnv(t)
	lease := env.ownerLease(t)
	created := env.createSession(t, env.ownerToken, lease)
	if created.Session.Cwd == "" {
		t.Fatal("session.create returned no cwd")
	}
	if created.State.Snapshot.Session.Cwd != created.Session.Cwd {
		t.Fatalf("session.create state cwd %q, want %q", created.State.Snapshot.Session.Cwd, created.Session.Cwd)
	}
	if created.State.Snapshot.Model.ID != "fake-model" {
		t.Fatalf("session.create state model %q, want the fake host's model", created.State.Snapshot.Model.ID)
	}

	// session.state reads the same session.
	var st hostapi.WireState
	raw := env.mustRPC(t, env.ownerToken, lease, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: created.Session.ID})
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("decode session.state: %v", err)
	}
	if st.Snapshot.Session.Cwd != created.Session.Cwd {
		t.Fatalf("session.state cwd %q, want %q", st.Snapshot.Session.Cwd, created.Session.Cwd)
	}
	if st.Snapshot.Model.ID != "fake-model" {
		t.Fatalf("session.state model %q, want the fake host's model", st.Snapshot.Model.ID)
	}
	if st.Snapshot.Rev == 0 {
		t.Fatalf("session.state carries no snapshot rev: %+v", st)
	}

	// session.close answers the close result.
	var closed hostapi.WireCloseResult
	raw = env.mustRPC(t, env.ownerToken, lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: created.Session.ID})
	if err := json.Unmarshal(raw, &closed); err != nil {
		t.Fatalf("decode session.close: %v", err)
	}
	if !closed.OK {
		t.Fatalf("session.close result %+v, want ok", closed)
	}

	// A second close replays the cached result.
	var again hostapi.WireCloseResult
	raw = env.mustRPC(t, env.ownerToken, lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: created.Session.ID})
	if err := json.Unmarshal(raw, &again); err != nil {
		t.Fatalf("decode the repeated session.close: %v", err)
	}
	if !again.OK || again.ResumeHint != closed.ResumeHint {
		t.Fatalf("the repeated session.close answered %+v, want the cached %+v", again, closed)
	}

	// The session is gone afterwards.
	env.requireErrorCode(t, env.ownerToken, lease, hostapi.MethodSessionState,
		hostapi.WireSessionIDParams{SessionID: created.Session.ID}, hostapi.ErrCodeNotFound)

	// The observer could not create a session in the first place.
	obsLease := env.observerLease(t)
	env.requireErrorCode(t, env.observerToken, obsLease, hostapi.MethodSessionCreate,
		hostapi.WireSessionCreateParams{}, hostapi.ErrCodeForbidden)
}
