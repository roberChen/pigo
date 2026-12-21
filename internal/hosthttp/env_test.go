// This file holds the hosthttp test harness: the manager + transport fixture,
// the token constants, the HTTP/RPC call helpers and the assertion helpers the
// transport tests share. It is adapted from the hostmanager fixture so the HTTP
// tests drive the real manager with a scripted host and a fake clock, and never
// touch the developer's ~/.pigo state.
package hosthttp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostmanager"
	"github.com/roberChen/pigo/internal/hostpath"
	"github.com/roberChen/pigo/internal/trust"
)

// streamExitTimeout is the liveness bound of an SSE stream-exit wait; a passing
// test never reaches it.
const streamExitTimeout = 5 * time.Second

// rpcCallTimeout bounds an ordinary (non-SSE) HTTP request in the tests.
const rpcCallTimeout = 10 * time.Second

// envConfig carries the per-test overrides newTestEnv applies before the manager
// and the transport are built.
type envConfig struct {
	manager func(*hostmanager.Config)
	server  func(*Config)
	noStart bool
}

// testEnv is one manager plus one started HTTP server sharing a fake clock.
type testEnv struct {
	t      *testing.T
	m      *hostmanager.Manager
	srv    *Server
	client *http.Client

	factory *fakeFactory
	clock   *fakeClock
	cwd     string
	dir     string

	ownerToken    string
	observerToken string

	exitCh chan string
	seq    atomic.Int64
}

// newTestEnv builds the manager and the HTTP server with the defaults the
// transport tests assume, starts the listener and registers the cleanup that
// shuts the host down.
func newTestEnv(t *testing.T, opts ...func(*envConfig)) *testEnv {
	t.Helper()
	// Hermetic state: nothing in this package may read the developer's ~/.pigo
	// (AGENTS.md testing notes).
	t.Setenv("PIGO_HOME", t.TempDir())
	clock := newFakeClock()
	cwd := t.TempDir()
	factory := &fakeFactory{}
	trustMgr, err := trust.NewManager(filepath.Join(t.TempDir(), "trust.json"))
	if err != nil {
		t.Fatalf("trust.NewManager: %v", err)
	}
	mgrCfg := hostmanager.Config{
		SessionsDir:   t.TempDir(),
		Trust:         trustMgr,
		Factory:       factory,
		Clock:         clock,
		StartupCwd:    cwd,
		Limits:        hostapi.DefaultLimits(),
		SweepInterval: time.Hour,
		StateDebounce: 10 * time.Millisecond,
		Diagf:         func(string, ...any) {},
	}
	ownerToken, err := hostpath.NewToken()
	if err != nil {
		t.Fatalf("generate owner token: %v", err)
	}
	observerToken, err := hostpath.NewToken()
	if err != nil {
		t.Fatalf("generate observer token: %v", err)
	}
	dir := t.TempDir()
	srvCfg := Config{
		Manager:       nil, // filled after the manager exists
		Dir:           dir,
		OwnerToken:    ownerToken,
		ObserverToken: observerToken,
		Now:           clock.Now,
		Diagf:         func(string, ...any) {},
	}
	ec := &envConfig{}
	for _, opt := range opts {
		opt(ec)
	}
	if ec.manager != nil {
		ec.manager(&mgrCfg)
	}
	mgr, err := hostmanager.New(mgrCfg)
	if err != nil {
		t.Fatalf("hostmanager.New: %v", err)
	}
	srvCfg.Manager = mgr
	if ec.server != nil {
		ec.server(&srvCfg)
	}
	srv, err := New(srvCfg)
	if err != nil {
		t.Fatalf("hosthttp.New: %v", err)
	}
	env := &testEnv{
		t:             t,
		m:             mgr,
		srv:           srv,
		client:        &http.Client{Transport: &http.Transport{DisableKeepAlives: true}},
		factory:       factory,
		clock:         clock,
		cwd:           cwd,
		dir:           dir,
		ownerToken:    ownerToken,
		observerToken: observerToken,
		exitCh:        make(chan string, 64),
	}
	srv.onStreamExit = func(reason string) {
		select {
		case env.exitCh <- reason:
		default:
		}
	}
	if !ec.noStart {
		if err := srv.Start(); err != nil {
			t.Fatalf("server.Start: %v", err)
		}
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		env.m.Shutdown(ctx, hostapi.ShutdownReasonShutdown)
		env.srv.Wait()
		_ = env.srv.Close()
	})
	return env
}

// baseURL is the server's HTTP base URL.
func (e *testEnv) baseURL() string { return e.srv.Scheme() + "://" + e.srv.Addr() }

// do performs one HTTP request and returns the response with its fully read
// body. Every header is applied verbatim.
func (e *testEnv) do(t *testing.T, method, path string, body []byte, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	ctx, cancel := context.WithTimeout(context.Background(), rpcCallTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, e.baseURL()+path, rdr)
	if err != nil {
		t.Fatalf("build %s %s: %v", method, path, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s %s body: %v", method, path, err)
	}
	return resp, data
}

// authHeader builds the Bearer header for token.
func authHeader(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}

// streamAuthHeader builds the Bearer headers of GET /v2/events: a stream is
// scoped to the lease that owns the subscription (§5.4), so the caller names it.
func streamAuthHeader(token, lease string) map[string]string {
	h := authHeader(token)
	if lease != "" {
		h["X-Pigo-Lease"] = lease
	}
	return h
}

// rpcHeaders builds the headers of a JSON-RPC POST: the Bearer token plus the
// optional X-Pigo-Lease header.
func rpcHeaders(token, lease string) map[string]string {
	h := map[string]string{
		"Authorization": "Bearer " + token,
		"Content-Type":  "application/json",
	}
	if lease != "" {
		h["X-Pigo-Lease"] = lease
	}
	return h
}

// rpcResponse is a decoded JSON-RPC response.
type rpcResponse struct {
	JSONRPC string             `json:"jsonrpc"`
	ID      json.RawMessage    `json:"id"`
	Result  json.RawMessage    `json:"result"`
	Error   *hostapi.WireError `json:"error"`
}

// doRPC posts one raw JSON-RPC request and returns the HTTP status and the
// decoded response (nil when the body was not a single JSON-RPC object).
func (e *testEnv) doRPC(t *testing.T, token, lease string, req any) (int, *rpcResponse) {
	t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	resp, body := e.do(t, http.MethodPost, "/v2/rpc", raw, rpcHeaders(token, lease))
	var out rpcResponse
	if len(bytes.TrimSpace(body)) > 0 && resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode JSON-RPC response %q: %v", truncate(body, 200), err)
		}
	}
	return resp.StatusCode, &out
}

// rpcCall builds and sends one JSON-RPC request with a fresh id, returning the
// HTTP status and the decoded response.
func (e *testEnv) rpcCall(t *testing.T, token, lease, method string, params any) (int, *rpcResponse) {
	t.Helper()
	var rawParams json.RawMessage
	if params == nil {
		rawParams = json.RawMessage(`{}`)
	} else {
		b, err := json.Marshal(params)
		if err != nil {
			t.Fatalf("marshal params: %v", err)
		}
		rawParams = b
	}
	id := fmt.Sprintf("c-%d", e.seq.Add(1))
	return e.doRPC(t, token, lease, hostapi.Request{
		JSONRPC: hostapi.JSONRPCVersion,
		ID:      json.RawMessage(fmt.Sprintf("%q", id)),
		Method:  method,
		Params:  rawParams,
	})
}

// mustRPC sends one request and requires HTTP 200 with a result (no error).
func (e *testEnv) mustRPC(t *testing.T, token, lease, method string, params any) json.RawMessage {
	t.Helper()
	status, resp := e.rpcCall(t, token, lease, method, params)
	if status != http.StatusOK || resp.Error != nil {
		t.Fatalf("%s: HTTP %d, error %+v", method, status, resp.Error)
	}
	return resp.Result
}

// requireErrorCode asserts that a JSON-RPC call answered HTTP 200 with the given
// JSON-RPC error code (§4.5: application errors are HTTP 200 + error object).
func (e *testEnv) requireErrorCode(t *testing.T, token, lease, method string, params any, want int) {
	t.Helper()
	status, resp := e.rpcCall(t, token, lease, method, params)
	if status != http.StatusOK {
		t.Fatalf("%s: HTTP %d, want 200 with a JSON-RPC error", method, status)
	}
	if resp.Error == nil {
		t.Fatalf("%s: result %s, want error code %d", method, truncate(resp.Result, 200), want)
	}
	if resp.Error.Code != want {
		t.Fatalf("%s: error code %d (%s), want %d", method, resp.Error.Code, resp.Error.Message, want)
	}
}

// hello creates a lease for token and returns its id.
func (e *testEnv) hello(t *testing.T, token string) string {
	t.Helper()
	var res hostapi.WireHelloResult
	if err := json.Unmarshal(e.mustRPC(t, token, "", hostapi.MethodHello, hostapi.WireHelloParams{Version: hostapi.Version}), &res); err != nil {
		t.Fatalf("decode hello result: %v", err)
	}
	if res.LeaseID == "" {
		t.Fatal("hello returned no leaseId")
	}
	return res.LeaseID
}

// ownerLease creates a lease for the owner token.
func (e *testEnv) ownerLease(t *testing.T) string { t.Helper(); return e.hello(t, e.ownerToken) }

// observerLease creates a lease for the observer token.
func (e *testEnv) observerLease(t *testing.T) string { t.Helper(); return e.hello(t, e.observerToken) }

// createSession creates a session on lease and returns the typed result. The
// subscription id is present because session.create subscribes by default.
func (e *testEnv) createSession(t *testing.T, token, lease string) hostapi.WireCreateResult {
	t.Helper()
	var res hostapi.WireCreateResult
	if err := json.Unmarshal(e.mustRPC(t, token, lease, hostapi.MethodSessionCreate, hostapi.WireSessionCreateParams{}), &res); err != nil {
		t.Fatalf("decode session.create result: %v", err)
	}
	if res.Session.ID == "" || res.SubscriptionID == "" {
		t.Fatalf("session.create returned session %q subscription %q, want both", res.Session.ID, res.SubscriptionID)
	}
	return res
}

// issueTicket mints one SSE ticket for (session, subscription) on lease through
// the real host.issueEventTicket RPC.
func (e *testEnv) issueTicket(t *testing.T, token, lease, sessionID, subID string) hostapi.WireEventTicket {
	t.Helper()
	var tk hostapi.WireEventTicket
	raw := e.mustRPC(t, token, lease, hostapi.MethodHostIssueEventTicket, hostapi.WireEventTicketParams{
		SessionID:      sessionID,
		SubscriptionID: subID,
	})
	if err := json.Unmarshal(raw, &tk); err != nil {
		t.Fatalf("decode ticket: %v", err)
	}
	if tk.Ticket == "" {
		t.Fatal("host.issueEventTicket returned an empty ticket")
	}
	return tk
}

// emit publishes one event from the i-th fake host into its pump, as the
// production host would.
func (e *testEnv) emit(t *testing.T, hostIndex int, ev agenthost.Event) {
	t.Helper()
	e.factory.hostAt(t, hostIndex).emit(ev)
}

// startPermission begins one Approver call against the i-th session's manager
// approver, which publishes a reverse request onto the owner lease's control
// stream. The returned channel receives the final decision.
func (e *testEnv) startPermission(t *testing.T, sessionIndex int, callID, tool string) <-chan permResult {
	t.Helper()
	approver := e.factory.configAt(t, sessionIndex).Approver
	if approver == nil {
		t.Fatal("the session has no manager approver")
	}
	out := make(chan permResult, 1)
	go func() {
		dec, err := approver.ApproveTool(context.Background(), agenthost.PermissionRequest{
			CallID:       callID,
			ToolName:     tool,
			InputPreview: "echo hi",
			Cwd:          e.cwd,
		})
		out <- permResult{allow: dec.Allow, always: dec.Always, err: err}
	}()
	return out
}

// permResult is the outcome of one Approver call.
type permResult struct {
	allow  bool
	always bool
	err    error
}

// startAsk begins one Prompter call against the i-th session's manager prompter,
// which publishes a reverse ask request onto the owner lease's control stream.
func (e *testEnv) startAsk(t *testing.T, sessionIndex int, question string) <-chan askResult {
	t.Helper()
	prompter := e.factory.configAt(t, sessionIndex).Prompter
	if prompter == nil {
		t.Fatal("the session has no manager prompter")
	}
	out := make(chan askResult, 1)
	go func() {
		res, err := prompter.Ask(context.Background(), agentcore.AskRequest{Questions: []agentcore.AskQuestion{{Question: question, Options: []string{"yes", "no"}}}})
		out <- askResult{response: res, err: err}
	}()
	return out
}

// askResult is the outcome of one Prompter call.
type askResult struct {
	response agentcore.AskResponse
	err      error
}

// waitStreamExit waits for an SSE handler to report one of reasons.
func (e *testEnv) waitStreamExit(t *testing.T, timeout time.Duration, reasons ...string) string {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		select {
		case got := <-e.exitCh:
			for _, want := range reasons {
				if got == want {
					return got
				}
			}
		case <-deadline.C:
			t.Fatalf("no SSE stream exit %v within %v", reasons, timeout)
			return ""
		}
	}
}

// drainStreamExits discards any pending stream-exit notifications.
func (e *testEnv) drainStreamExits() {
	for {
		select {
		case <-e.exitCh:
		default:
			return
		}
	}
}

// reverseRequest is a decoded server reverse request received over SSE.
type reverseRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      string          `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

// postResponseBody builds the pure response body answering one reverse request.
func postResponseBody(id string, result any, werr *hostapi.WireError) []byte {
	resp := hostapi.Response{JSONRPC: hostapi.JSONRPCVersion, ID: json.RawMessage(strconvQuote(id))}
	if werr != nil {
		resp.Error = werr
	} else {
		raw, err := json.Marshal(result)
		if err != nil {
			panic(err)
		}
		resp.Result = raw
	}
	body, err := json.Marshal(resp)
	if err != nil {
		panic(err)
	}
	return body
}

// strconvQuote quotes a string as a JSON string.
func strconvQuote(s string) string {
	raw, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// errorCodeOf returns the JSON-RPC code of a decoded error response.
func errorCodeOf(t *testing.T, resp *rpcResponse) int {
	t.Helper()
	if resp == nil || resp.Error == nil {
		t.Fatalf("response carries no error: %+v", resp)
	}
	return resp.Error.Code
}

// decodeResult unmarshals a JSON-RPC result into dst.
func decodeResult(t *testing.T, resp *rpcResponse, dst any) {
	t.Helper()
	if resp == nil || resp.Error != nil {
		t.Fatalf("response is an error: %+v", resp)
	}
	if err := json.Unmarshal(resp.Result, dst); err != nil {
		t.Fatalf("decode result %s: %v", truncate(resp.Result, 200), err)
	}
}

// truncate shortens a payload for a failure message.
func truncate(data []byte, n int) string {
	if len(data) <= n {
		return string(data)
	}
	return string(data[:n]) + "..."
}

// waitFor polls cond until it holds or the deadline passes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("condition not reached: %s", what)
}

// mustJSONValid asserts the body is valid JSON.
func mustJSONValid(t *testing.T, data []byte) {
	t.Helper()
	if !json.Valid(data) {
		t.Fatalf("body is not valid JSON: %q", truncate(data, 200))
	}
}

// isWireErrorCode reports whether err carries the given JSON-RPC code.
func isWireErrorCode(err error, code int) bool {
	var we *hostapi.WireError
	return errors.As(err, &we) && we.Code == code
}

// assertNoSecret fails when any of the secrets appears in the body or headers.
func assertNoSecret(t *testing.T, what string, body []byte, headers http.Header, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if bytes.Contains(body, []byte(secret)) {
			t.Fatalf("%s leaked a secret value in its body", what)
		}
		for name, values := range headers {
			for _, v := range values {
				if strings.Contains(v, secret) {
					t.Fatalf("%s leaked a secret value in header %s", what, name)
				}
			}
		}
	}
}
