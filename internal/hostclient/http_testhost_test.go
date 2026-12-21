// This file is the HTTP test fixture: a hand-written v2 host on an httptest
// server whose /v2/rpc answers are scripted per method and whose /v2/events
// answers are scripted per test, plus a record of every request it saw. It is
// what lets the HTTP tests assert on the wire itself — the Bearer header, the
// X-Pigo-Lease header, the Last-Event-ID, the one-POST batch and the 204
// reverse-request answer — without a session kernel.
package hostclient

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
)

// rpcRecord is one POST /v2/rpc the test host received.
type rpcRecord struct {
	Method string
	ID     json.RawMessage
	Params json.RawMessage
	Result json.RawMessage
	Error  *hostapi.WireError
	Header http.Header
	Body   []byte
}

// leaseHeader is the X-Pigo-Lease header value the request carried ("" when
// absent).
func (r rpcRecord) leaseHeader() string { return r.Header.Get("X-Pigo-Lease") }

// bearer is the Authorization header value the request carried.
func (r rpcRecord) bearer() string { return r.Header.Get("Authorization") }

// sseRecord is one GET /v2/events the test host received.
type sseRecord struct {
	Query  url.Values
	Header http.Header
}

// httpTestHost is a scripted HTTP v2 host on a loopback httptest server.
type httpTestHost struct {
	t   *testing.T
	srv *httptest.Server

	token      string
	ticket     string
	leaseTTLMs int

	mu        sync.Mutex
	lease     string
	leases    int
	helloLog  []rpcRecord
	calls     []rpcRecord
	replies   []rpcRecord
	batches   [][]byte
	sseReqs   []sseRecord
	helloFn   func(rec rpcRecord) (hostapi.WireHelloResult, int, *hostapi.WireError)
	methods   map[string]func(rec rpcRecord) (any, *hostapi.WireError)
	status    map[string]int
	batchCode int // forced HTTP status for a batch POST
	reverse   bool
	eventsFn  func(w http.ResponseWriter, r *http.Request, n int)
	// denyRPC makes every POST answer 401, to exercise an auth refusal after
	// Connect already succeeded.
	denyRPC bool
	// replyStatus overrides the answer to a pure reverse-response POST.
	replyStatus int
}

// newHTTPTestHost starts a test host accepting token.
func newHTTPTestHost(t *testing.T, token string) *httpTestHost {
	t.Helper()
	h := &httpTestHost{
		t:          t,
		token:      token,
		leaseTTLMs: hostapi.DefaultLeaseTTLMs,
		methods:    map[string]func(rec rpcRecord) (any, *hostapi.WireError){},
		status:     map[string]int{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v2/rpc", h.serveRPC)
	mux.HandleFunc("/v2/events", h.serveEvents)
	h.srv = httptest.NewServer(mux)
	t.Cleanup(func() {
		h.srv.CloseClientConnections()
		h.srv.Close()
	})
	return h
}

// URL is the host's base URL.
func (h *httpTestHost) URL() string { return h.srv.URL }

// on scripts one method's JSON-RPC answer.
func (h *httpTestHost) on(method string, fn func(rec rpcRecord) (any, *hostapi.WireError)) {
	h.mu.Lock()
	h.methods[method] = fn
	h.mu.Unlock()
}

// onHello scripts the hello answer. Returning a non-zero status answers that
// HTTP status; a non-nil WireError answers a JSON-RPC error.
func (h *httpTestHost) onHello(fn func(rec rpcRecord) (hostapi.WireHelloResult, int, *hostapi.WireError)) {
	h.mu.Lock()
	h.helloFn = fn
	h.mu.Unlock()
}

// onEvents scripts GET /v2/events. n is the 0-based index of the stream request,
// so a test can drop the first stream and behave differently on the reconnect.
func (h *httpTestHost) onEvents(fn func(w http.ResponseWriter, r *http.Request, n int)) {
	h.mu.Lock()
	h.eventsFn = fn
	h.mu.Unlock()
}

// setStatus forces one method to answer with an HTTP status instead of a
// JSON-RPC response.
func (h *httpTestHost) setStatus(method string, status int) {
	h.mu.Lock()
	h.status[method] = status
	h.mu.Unlock()
}

// hellos returns the hello requests seen so far.
func (h *httpTestHost) hellos() []rpcRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]rpcRecord(nil), h.helloLog...)
}

// rpcCalls returns the non-hello, non-response RPC requests seen so far.
func (h *httpTestHost) rpcCalls() []rpcRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]rpcRecord(nil), h.calls...)
}

// replyPosts returns the pure response POSTs (reverse-request answers) seen.
func (h *httpTestHost) replyPosts() []rpcRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]rpcRecord(nil), h.replies...)
}

// batchBodies returns the raw bodies of every batch POST seen.
func (h *httpTestHost) batchBodies() [][]byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([][]byte(nil), h.batches...)
}

// sseRequests returns every GET /v2/events seen so far.
func (h *httpTestHost) sseRequests() []sseRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]sseRecord(nil), h.sseReqs...)
}

// currentLease is the lease the host last minted.
func (h *httpTestHost) currentLease() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lease
}

// defaultHello is the ordinary v2 handshake: renew the presented lease when it
// matches the one this host minted, otherwise create a fresh one.
func (h *httpTestHost) defaultHello(rec rpcRecord) (hostapi.WireHelloResult, int, *hostapi.WireError) {
	var params hostapi.WireHelloParams
	if len(bytes.TrimSpace(rec.Params)) > 0 {
		_ = json.Unmarshal(rec.Params, &params)
	}
	presented := params.LeaseID
	if presented == "" {
		presented = rec.leaseHeader()
	}
	h.mu.Lock()
	if presented == "" || presented != h.lease {
		h.leases++
		h.lease = fmt.Sprintf("l-%d", h.leases)
	}
	lease := h.lease
	limits := hostapi.DefaultLimits()
	limits.LeaseTTLMs = h.leaseTTLMs
	ttl := h.leaseTTLMs
	h.mu.Unlock()
	return hostapi.WireHelloResult{
		Version:      hostapi.Version,
		MinVersion:   hostapi.MinVersion,
		PID:          4242,
		Build:        "http-test-host",
		StartedAt:    time.Unix(1700000000, 0).UTC(),
		LeaseID:      lease,
		LeaseTTLMs:   ttl,
		Capabilities: hostapi.FixedCapabilities,
		Limits:       limits,
		Transport:    "http",
	}, 0, nil
}

// serveRPC serves POST /v2/rpc.
func (h *httpTestHost) serveRPC(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST, OPTIONS")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		http.Error(w, "unsupported media type", http.StatusUnsupportedMediaType)
		return
	}
	h.mu.Lock()
	deny := h.denyRPC
	h.mu.Unlock()
	if deny || r.Header.Get("Authorization") != "Bearer "+h.token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if trimmed[0] == '[' {
		h.serveBatch(w, body, trimmed)
		return
	}
	var msg inbound
	if err := json.Unmarshal(trimmed, &msg); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	rec := rpcRecord{
		Method: msg.Method,
		ID:     msg.ID,
		Params: msg.Params,
		Result: msg.Result,
		Error:  msg.Error,
		Header: r.Header.Clone(),
		Body:   body,
	}
	if msg.Method == "" {
		// A pure response to a reverse request: recorded and answered 204.
		h.mu.Lock()
		h.replies = append(h.replies, rec)
		status := h.replyStatus
		h.mu.Unlock()
		if status != 0 {
			http.Error(w, http.StatusText(status), status)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if msg.Method == hostapi.MethodHello {
		h.mu.Lock()
		h.helloLog = append(h.helloLog, rec)
		fn := h.helloFn
		h.mu.Unlock()
		if fn == nil {
			fn = h.defaultHello
		}
		res, status, werr := fn(rec)
		if status != 0 {
			http.Error(w, http.StatusText(status), status)
			return
		}
		if werr != nil {
			writeRPCError(w, msg.ID, werr)
			return
		}
		raw, err := json.Marshal(res)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		writeRPCResult(w, msg.ID, raw)
		return
	}
	h.mu.Lock()
	h.calls = append(h.calls, rec)
	status := h.status[msg.Method]
	fn := h.methods[msg.Method]
	h.mu.Unlock()
	if status != 0 {
		http.Error(w, http.StatusText(status), status)
		return
	}
	if fn == nil {
		writeRPCError(w, msg.ID, hostapi.NewError(hostapi.CodeMethodNotFound, "no method "+msg.Method))
		return
	}
	res, werr := fn(rec)
	if werr != nil {
		writeRPCError(w, msg.ID, werr)
		return
	}
	raw, err := json.Marshal(res)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeRPCResult(w, msg.ID, raw)
}

// serveBatch serves one batch POST: one response item per request, matched by
// id (in reverse order when reverse is set, to prove the client does not rely
// on array order).
func (h *httpTestHost) serveBatch(w http.ResponseWriter, body, trimmed []byte) {
	var reqs []hostapi.Request
	if err := json.Unmarshal(trimmed, &reqs); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	h.mu.Lock()
	h.batches = append(h.batches, body)
	code := h.batchCode
	reverse := h.reverse
	h.mu.Unlock()
	if code != 0 {
		http.Error(w, http.StatusText(code), code)
		return
	}
	items := make([]json.RawMessage, 0, len(reqs))
	for _, req := range reqs {
		h.mu.Lock()
		fn := h.methods[req.Method]
		h.mu.Unlock()
		var resp hostapi.Response
		switch {
		case fn == nil:
			resp = hostapi.ErrorResponse(req.ID, hostapi.NewError(hostapi.CodeMethodNotFound, "no method "+req.Method))
		default:
			rec := rpcRecord{Method: req.Method, ID: req.ID, Params: req.Params, Body: trimmed}
			res, werr := fn(rec)
			if werr != nil {
				resp = hostapi.ErrorResponse(req.ID, werr)
				break
			}
			raw, err := json.Marshal(res)
			if err != nil {
				resp = hostapi.ErrorResponse(req.ID, hostapi.NewError(hostapi.CodeInternal, hostapi.GenericInternalMessage))
				break
			}
			resp = hostapi.SuccessResponse(req.ID, raw)
		}
		raw, err := json.Marshal(resp)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		items = append(items, raw)
	}
	if reverse {
		for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
			items[i], items[j] = items[j], items[i]
		}
	}
	out, err := json.Marshal(items)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

// serveEvents serves GET /v2/events: the afterSeq refusal, the auth rules
// (Bearer wins, otherwise ticket) and then the test's stream script.
func (h *httpTestHost) serveEvents(w http.ResponseWriter, r *http.Request) {
	rec := sseRecord{Query: r.URL.Query(), Header: r.Header.Clone()}
	h.mu.Lock()
	h.sseReqs = append(h.sseReqs, rec)
	n := len(h.sseReqs) - 1
	fn := h.eventsFn
	h.mu.Unlock()

	if _, bad := rec.Query["afterSeq"]; bad {
		http.Error(w, "afterSeq is not accepted on /v2/events", http.StatusBadRequest)
		return
	}
	if rec.Query.Get("subscription") == "" {
		http.Error(w, "subscription is required", http.StatusBadRequest)
		return
	}
	if auth := r.Header.Get("Authorization"); auth != "" {
		if auth != "Bearer "+h.token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	} else {
		ticket := rec.Query.Get("ticket")
		if ticket == "" || h.ticket == "" || ticket != h.ticket {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}
	if fn == nil {
		http.Error(w, "gone", http.StatusGone)
		return
	}
	fn(w, r, n)
}

// writeRPCResult writes one JSON-RPC success response with HTTP 200.
func writeRPCResult(w http.ResponseWriter, id json.RawMessage, result json.RawMessage) {
	raw, err := json.Marshal(hostapi.SuccessResponse(id, result))
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

// writeRPCError writes one JSON-RPC error response with HTTP 200 (an
// application error never carries an HTTP error status, §4.5).
func writeRPCError(w http.ResponseWriter, id json.RawMessage, werr *hostapi.WireError) {
	raw, err := json.Marshal(hostapi.ErrorResponse(id, werr))
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

// ---------- SSE frame helpers ----------

// testSSE writes SSE frames and flushes each one, the way hosthttp does.
type testSSE struct {
	w http.ResponseWriter
	f http.Flusher
	t *testing.T
}

// sseStart writes the SSE response headers and returns the frame writer.
func sseStart(t *testing.T, w http.ResponseWriter) *testSSE {
	t.Helper()
	fl, ok := w.(http.Flusher)
	if !ok {
		t.Fatal("the test response writer is not a flusher")
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	fl.Flush()
	return &testSSE{w: w, f: fl, t: t}
}

// raw writes one pre-formatted SSE block and flushes it.
func (s *testSSE) raw(block string) {
	if _, err := io.WriteString(s.w, block); err != nil {
		return
	}
	s.f.Flush()
}

// comment writes a keep-alive comment line (`: ping`), which carries no id.
func (s *testSSE) comment(text string) { s.raw(": " + text + "\n\n") }

// retry writes the advisory `retry:` frame.
func (s *testSSE) retry(ms int) { s.raw(fmt.Sprintf("retry: %d\n\n", ms)) }

// notify writes one event notification without an id line.
func (s *testSSE) notify(ev hostapi.WireEvent) {
	s.data("", ev)
}

// event writes one sequenced event: id line `<epoch>:<seq>` plus the frame.
func (s *testSSE) event(ev hostapi.WireEvent) {
	id := ""
	if ev.Seq > 0 {
		id = fmt.Sprintf("%s:%d", ev.Epoch, ev.Seq)
	}
	s.data(id, ev)
}

// data writes one `method:"event"` notification frame, optionally with an id
// line.
func (s *testSSE) data(id string, ev hostapi.WireEvent) {
	evRaw, err := json.Marshal(ev)
	if err != nil {
		s.t.Fatalf("marshal event: %v", err)
	}
	msg, err := json.Marshal(hostapi.NewNotification(hostapi.MethodEvent, evRaw))
	if err != nil {
		s.t.Fatalf("marshal notification: %v", err)
	}
	var b strings.Builder
	if id != "" {
		b.WriteString("id: " + id + "\n")
	}
	b.WriteString("data: " + string(msg) + "\n\n")
	s.raw(b.String())
}

// reverse writes one reverse request (`permission.request` / `ask.request`) with
// a `srv-` id and no id line, as the host does.
func (s *testSSE) reverse(id, method string, params any) {
	raw, err := json.Marshal(params)
	if err != nil {
		s.t.Fatalf("marshal reverse params: %v", err)
	}
	rawID, _ := json.Marshal(id)
	msg, err := json.Marshal(hostapi.Request{
		JSONRPC: hostapi.JSONRPCVersion,
		ID:      rawID,
		Method:  method,
		Params:  raw,
	})
	if err != nil {
		s.t.Fatalf("marshal reverse request: %v", err)
	}
	s.raw("data: " + string(msg) + "\n\n")
}

// notifyMethod writes an arbitrary JSON-RPC notification (an unknown method the
// client must ignore).
func (s *testSSE) notifyMethod(method string, params any) {
	raw, err := json.Marshal(params)
	if err != nil {
		s.t.Fatalf("marshal params: %v", err)
	}
	msg, err := json.Marshal(hostapi.NewNotification(method, raw))
	if err != nil {
		s.t.Fatalf("marshal notification: %v", err)
	}
	s.raw("data: " + string(msg) + "\n\n")
}

// keepOpen blocks until the client goes away, so the stream stays live without
// producing anything. It returns when the request context ends.
func (s *testSSE) keepOpen(r *http.Request) {
	<-r.Context().Done()
}

// ---------- client helpers ----------

// connectHTTPTest connects one client to h over HTTP with the given token,
// applying mutate to the options first, and closes it on cleanup.
func connectHTTPTest(t *testing.T, h *httpTestHost, token string, mutate func(*Options)) *Client {
	t.Helper()
	opts := Options{
		Dir:         t.TempDir(),
		Transport:   TransportHTTP,
		URL:         h.URL(),
		Token:       token,
		Client:      "http-test/1",
		CallTimeout: 5 * time.Second,
	}
	if mutate != nil {
		mutate(&opts)
	}
	c, err := Connect(opts)
	if err != nil {
		t.Fatalf("Connect over HTTP: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// waitForHTTP polls cond until it holds or the deadline passes.
func waitForHTTP(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}
