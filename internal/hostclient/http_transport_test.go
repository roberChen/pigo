// This file tests the client's HTTP transport
// (spec-host-standard-interface §4.5, §5.2, §7.1): the Connect hello and lease
// header, the HTTP status → error mapping, the redirect refusal, the one-POST
// batch, the reverse-request response POST, Close's detach and SSE teardown,
// the transport guard and TLS.
package hostclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
)

// helloResultFixture is a minimal valid v2 hello result with leaseID.
func helloResultFixture(leaseID string, limits hostapi.Limits) hostapi.WireHelloResult {
	return hostapi.WireHelloResult{
		Version:      hostapi.Version,
		MinVersion:   hostapi.MinVersion,
		PID:          4242,
		Build:        "raw-test-host",
		StartedAt:    time.Unix(1700000000, 0).UTC(),
		LeaseID:      leaseID,
		LeaseTTLMs:   limits.LeaseTTLMs,
		Capabilities: append([]string(nil), hostapi.FixedCapabilities...),
		Limits:       limits,
		Transport:    "http",
	}
}

// simpleRPCServer answers hello and host.status only. extra, when set, sees each
// decoded request first and reports whether it wrote the response itself.
func simpleRPCServer(token string, extra func(w http.ResponseWriter, r *http.Request, msg inbound) bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/rpc" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var msg inbound
		if err := json.Unmarshal(body, &msg); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if extra != nil && extra(w, r, msg) {
			return
		}
		switch msg.Method {
		case hostapi.MethodHello:
			raw, _ := json.Marshal(helloResultFixture("l-raw", hostapi.DefaultLimits()))
			writeRPCResult(w, msg.ID, raw)
		case hostapi.MethodHostStatus:
			raw, _ := json.Marshal(hostapi.WireHostStatus{PID: 4242})
			writeRPCResult(w, msg.ID, raw)
		default:
			writeRPCError(w, msg.ID, hostapi.NewError(hostapi.CodeMethodNotFound, "no method "+msg.Method))
		}
	}
}

// TestHTTPConnectHelloAndLeaseHeader pins §5.2 item 1-2: Connect performs hello
// over POST /v2/rpc with the Bearer token and no lease header, the returned
// lease rides every later request as X-Pigo-Lease, the endpoint and token come
// from Options, a token file or <Dir>/http.token, the URL from Options or the
// host state file, and a refusal never leaks the token.
func TestHTTPConnectHelloAndLeaseHeader(t *testing.T) {
	const token = "sekret-token-value"
	h := newHTTPTestHost(t, token)
	h.on(hostapi.MethodHostStatus, func(rec rpcRecord) (any, *hostapi.WireError) {
		return hostapi.WireHostStatus{PID: 4242, Build: "http-test-host"}, nil
	})
	h.on(hostapi.MethodSessionList, func(rec rpcRecord) (any, *hostapi.WireError) {
		return hostapi.WireListSessionsResult{Sessions: []hostapi.WireSessionSummary{}}, nil
	})

	c := connectHTTPTest(t, h, token, nil)

	// The handshake was one POST /v2/rpc carrying hello, the Bearer token and
	// no lease header (there is no lease yet).
	hellos := h.hellos()
	if len(hellos) != 1 {
		t.Fatalf("host saw %d hello requests, want 1", len(hellos))
	}
	hello := hellos[0]
	if hello.Method != hostapi.MethodHello {
		t.Fatalf("first request method = %q, want hello", hello.Method)
	}
	if got := hello.bearer(); got != "Bearer "+token {
		t.Fatalf("hello Authorization = %q, want the Bearer token", got)
	}
	if got := hello.leaseHeader(); got != "" {
		t.Fatalf("hello X-Pigo-Lease = %q, want none on the initial handshake", got)
	}
	if ct := hello.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("hello Content-Type = %q, want application/json", ct)
	}
	var helloParams hostapi.WireHelloParams
	if err := json.Unmarshal(hello.Params, &helloParams); err != nil {
		t.Fatalf("decode hello params: %v", err)
	}
	if helloParams.Version != hostapi.Version || helloParams.Client != "http-test/1" || helloParams.Token != token {
		t.Fatalf("hello params = %+v, want version 2, client http-test/1 and the token", helloParams)
	}

	// The lease from hello is the id the client reports and carries on every
	// later request.
	lease := h.currentLease()
	if lease == "" {
		t.Fatal("the host minted no lease")
	}
	if got := c.LeaseID(); got != lease {
		t.Fatalf("LeaseID() = %q, want %q", got, lease)
	}
	info := c.ServerInfo()
	if info.Version != hostapi.Version || info.LeaseID != lease || info.Transport != "http" {
		t.Fatalf("ServerInfo() = %+v, want a v2 http handshake with lease %q", info, lease)
	}
	if c.Transport() != TransportHTTP {
		t.Fatalf("Transport() = %q, want http", c.Transport())
	}
	if c.Socket() != h.URL() || c.Endpoint() != h.URL() {
		t.Fatalf("Socket()/Endpoint() = %q/%q, want the base URL %q", c.Socket(), c.Endpoint(), h.URL())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.ServerStatus(ctx); err != nil {
		t.Fatalf("host.status over HTTP: %v", err)
	}
	if _, err := c.ListSessions(ctx, 0); err != nil {
		t.Fatalf("session.list over HTTP: %v", err)
	}
	calls := h.rpcCalls()
	if len(calls) != 2 {
		t.Fatalf("host saw %d RPC calls, want 2", len(calls))
	}
	for _, call := range calls {
		if call.Method != hostapi.MethodHostStatus && call.Method != hostapi.MethodSessionList {
			t.Fatalf("unexpected method %q", call.Method)
		}
		if got := call.leaseHeader(); got != lease {
			t.Fatalf("%s X-Pigo-Lease = %q, want %q", call.Method, got, lease)
		}
		if got := call.bearer(); got != "Bearer "+token {
			t.Fatalf("%s Authorization = %q, want the Bearer token", call.Method, got)
		}
	}

	t.Run("trailing slash in URL and Rehello renewal", func(t *testing.T) {
		c2 := connectHTTPTest(t, h, token, func(o *Options) { o.URL = h.URL() + "/" })
		held := c2.LeaseID()
		if held == "" {
			t.Fatal("the second client holds no lease")
		}
		before := len(h.hellos())
		res, err := c2.Rehello(ctx)
		if err != nil {
			t.Fatalf("Rehello over HTTP: %v", err)
		}
		if res.LeaseID != held {
			t.Fatalf("Rehello lease = %q, want the renewed lease %q", res.LeaseID, held)
		}
		hellos := h.hellos()
		if len(hellos) != before+1 {
			t.Fatalf("host saw %d hellos after Rehello, want %d", len(hellos), before+1)
		}
		renewal := hellos[len(hellos)-1]
		if got := renewal.leaseHeader(); got != held {
			t.Fatalf("Rehello X-Pigo-Lease = %q, want %q", got, held)
		}
		var params hostapi.WireHelloParams
		if err := json.Unmarshal(renewal.Params, &params); err != nil {
			t.Fatalf("decode renewal params: %v", err)
		}
		if params.LeaseID != held {
			t.Fatalf("Rehello params.leaseId = %q, want %q", params.LeaseID, held)
		}
	})

	t.Run("token file is trimmed", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "token.txt")
		if err := os.WriteFile(path, []byte("  "+token+"\n"), 0o600); err != nil {
			t.Fatalf("write token file: %v", err)
		}
		before := len(h.hellos())
		connectHTTPTest(t, h, "", func(o *Options) { o.Token = ""; o.TokenFile = path })
		got := h.hellos()
		if len(got) != before+1 {
			t.Fatalf("host saw %d hellos after the token-file connect, want %d", len(got), before+1)
		}
		if b := got[len(got)-1].bearer(); b != "Bearer "+token {
			t.Fatalf("token-file Authorization = %q, want the trimmed token", b)
		}
	})

	t.Run("Dir http.token fallback", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "http.token"), []byte(token+"\n"), 0o600); err != nil {
			t.Fatalf("write http.token: %v", err)
		}
		before := len(h.hellos())
		connectHTTPTest(t, h, "", func(o *Options) { o.Token = ""; o.Dir = dir })
		got := h.hellos()
		if len(got) != before+1 {
			t.Fatalf("host saw %d hellos after the Dir-token connect, want %d", len(got), before+1)
		}
		if b := got[len(got)-1].bearer(); b != "Bearer "+token {
			t.Fatalf("Dir-token Authorization = %q, want the http.token value", b)
		}
	})

	t.Run("URL from server.json", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "http.token"), []byte(token+"\n"), 0o600); err != nil {
			t.Fatalf("write http.token: %v", err)
		}
		addr := strings.TrimPrefix(h.URL(), "http://")
		state := fmt.Sprintf(`{"pid":1,"version":2,"socket":"/tmp/x.sock","http":{"addr":%q,"scheme":"http","tls":false}}`, addr)
		if err := os.WriteFile(filepath.Join(dir, "server.json"), []byte(state), 0o600); err != nil {
			t.Fatalf("write server.json: %v", err)
		}
		c := connectHTTPTest(t, h, "", func(o *Options) {
			o.Token = ""
			o.URL = ""
			o.Dir = dir
		})
		if c.Endpoint() != h.URL() {
			t.Fatalf("Endpoint() = %q, want the server.json URL %q", c.Endpoint(), h.URL())
		}
	})

	t.Run("missing state file", func(t *testing.T) {
		_, err := Connect(Options{Dir: t.TempDir(), Transport: TransportHTTP, Token: token})
		var noHTTP ErrNoHTTP
		if !errors.As(err, &noHTTP) {
			t.Fatalf("Connect error = %v (%T), want ErrNoHTTP", err, err)
		}
	})

	t.Run("missing token", func(t *testing.T) {
		_, err := Connect(Options{Dir: t.TempDir(), Transport: TransportHTTP, URL: h.URL()})
		var noToken *ErrNoHTTPToken
		if !errors.As(err, &noToken) {
			t.Fatalf("Connect error = %v (%T), want ErrNoHTTPToken", err, err)
		}
		if !strings.Contains(err.Error(), "http.token") {
			t.Fatalf("Connect error = %v, want it to name the token file it tried", err)
		}
	})

	t.Run("401 does not leak the token", func(t *testing.T) {
		const wrong = "wrong-token-value"
		_, err := Connect(Options{
			Dir:       t.TempDir(),
			Transport: TransportHTTP,
			URL:       h.URL(),
			Token:     wrong,
			Client:    "http-test/1",
		})
		if err == nil {
			t.Fatal("Connect with a wrong token succeeded, want 401")
		}
		var se *ErrHTTPStatus
		if !errors.As(err, &se) || se.Status != http.StatusUnauthorized {
			t.Fatalf("Connect error = %v (%T), want *ErrHTTPStatus 401", err, err)
		}
		if !errors.Is(err, hostapi.ErrUnauthorized) {
			t.Fatalf("Connect error = %v, want it to match hostapi.ErrUnauthorized", err)
		}
		if strings.Contains(err.Error(), wrong) || strings.Contains(err.Error(), token) {
			t.Fatalf("Connect error %q leaks a token value", err.Error())
		}
	})

	t.Run("legacy host answers -32601", func(t *testing.T) {
		h.onHello(func(rec rpcRecord) (hostapi.WireHelloResult, int, *hostapi.WireError) {
			return hostapi.WireHelloResult{}, 0, hostapi.NewError(hostapi.CodeMethodNotFound, "no such method hello")
		})
		defer h.onHello(nil)
		_, err := Connect(Options{Dir: t.TempDir(), Transport: TransportHTTP, URL: h.URL(), Token: token, Client: "http-test/1"})
		var legacy *ErrLegacyHost
		if !errors.As(err, &legacy) {
			t.Fatalf("Connect error = %v (%T), want *ErrLegacyHost", err, err)
		}
		if legacy.Socket != h.URL() {
			t.Fatalf("ErrLegacyHost.Socket = %q, want the URL %q", legacy.Socket, h.URL())
		}
	})
}

// TestHTTPURLNormalizesWildcardHost pins the client-side half of wildcard
// binds: server.json publishes the kernel-bound address, which for
// --http 0.0.0.0:port is [::]:<port> (or 0.0.0.0:<port>), and dialing a wildcard
// address is not a connection target. parseHTTPBase normalizes an unspecified
// host to loopback (0.0.0.0 -> 127.0.0.1, :: -> ::1) while leaving every other
// host untouched; httpURLFromState inherits the normalization.
func TestHTTPURLNormalizesWildcardHost(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"http://0.0.0.0:8080", "http://127.0.0.1:8080"},
		{"http://[::]:8080", "http://[::1]:8080"},
		{"https://0.0.0.0:8443/", "https://127.0.0.1:8443"},
		{"http://[::]:0", "http://[::1]:0"},
		// Portless wildcard: the IPv6 loopback has to stay bracketed.
		{"http://0.0.0.0", "http://127.0.0.1"},
		{"https://[::]", "https://[::1]"},
		// Ordinary hosts are never rewritten.
		{"http://127.0.0.1:8080", "http://127.0.0.1:8080"},
		{"http://localhost:8080", "http://localhost:8080"},
		{"https://example.com:443", "https://example.com:443"},
		{"http://[::1]:8080", "http://[::1]:8080"},
	}
	for _, tc := range cases {
		u, err := parseHTTPBase(tc.raw)
		if err != nil {
			t.Fatalf("parseHTTPBase(%q): %v", tc.raw, err)
		}
		if got := u.String(); got != tc.want {
			t.Fatalf("parseHTTPBase(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	// A wildcard address in server.json yields a dialable loopback URL.
	dir := t.TempDir()
	state := `{"pid":1,"version":2,"socket":"/tmp/x.sock","http":{"addr":"[::]:8443","scheme":"https","tls":true}}`
	if err := os.WriteFile(filepath.Join(dir, "server.json"), []byte(state), 0o600); err != nil {
		t.Fatalf("write server.json: %v", err)
	}
	u, err := httpURLFromState(dir)
	if err != nil {
		t.Fatalf("httpURLFromState: %v", err)
	}
	if got := u.String(); got != "https://[::1]:8443" {
		t.Fatalf("httpURLFromState wildcard = %q, want https://[::1]:8443", got)
	}

	// Invalid shapes are still refused.
	for _, bad := range []string{
		"ws://127.0.0.1:8080",
		"http://user@127.0.0.1:8080",
		"http://127.0.0.1:8080/path",
		"http://127.0.0.1:8080/?q=1",
		"http://",
	} {
		if _, err := parseHTTPBase(bad); err == nil {
			t.Fatalf("parseHTTPBase(%q) succeeded, want an error", bad)
		}
	}
}

// TestHTTPCallErrorAndStatusMapping pins §4.5 over HTTP: a JSON-RPC application
// error is HTTP 200 + error object and keeps its *WireError; an HTTP-level
// refusal maps to *ErrHTTPStatus with the closest sentinel; a malformed body is
// a transport error; and a redirect is refused rather than replayed (with the
// bearer token) against another host.
func TestHTTPCallErrorAndStatusMapping(t *testing.T) {
	const token = "status-token-value"
	h := newHTTPTestHost(t, token)
	c := connectHTTPTest(t, h, token, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	t.Run("application error is HTTP 200 with a WireError", func(t *testing.T) {
		h.on(hostapi.MethodHostStatus, func(rec rpcRecord) (any, *hostapi.WireError) {
			return nil, hostapi.NewError(hostapi.ErrCodeNotFound, "no such session")
		})
		_, err := c.ServerStatus(ctx)
		if err == nil {
			t.Fatal("host.status returned nil error, want the host's WireError")
		}
		var werr *hostapi.WireError
		if !errors.As(err, &werr) {
			t.Fatalf("error = %v (%T), want *hostapi.WireError", err, err)
		}
		if werr.Code != hostapi.ErrCodeNotFound || werr.Message != "no such session" {
			t.Fatalf("WireError = %+v, want code 1002 with the host's message", werr)
		}
		if !errors.Is(err, hostapi.ErrNotFound) {
			t.Fatalf("error = %v, want it to match hostapi.ErrNotFound", err)
		}
	})

	for _, tc := range []struct {
		name   string
		status int
		want   error // sentinel the error must match (nil = none)
	}{
		{"401", http.StatusUnauthorized, hostapi.ErrUnauthorized},
		{"403", http.StatusForbidden, nil},
		{"413", http.StatusRequestEntityTooLarge, hostapi.ErrPayloadTooLarge},
		{"415", http.StatusUnsupportedMediaType, nil},
		{"429", http.StatusTooManyRequests, hostapi.ErrBusy},
		{"503", http.StatusServiceUnavailable, hostapi.ErrUnavailable},
		{"400", http.StatusBadRequest, nil},
	} {
		t.Run("HTTP "+tc.name, func(t *testing.T) {
			h.setStatus(hostapi.MethodHostStatus, tc.status)
			defer h.setStatus(hostapi.MethodHostStatus, 0)
			_, err := c.ServerStatus(ctx)
			if err == nil {
				t.Fatalf("host.status with forced HTTP %d returned nil error", tc.status)
			}
			var se *ErrHTTPStatus
			if !errors.As(err, &se) {
				t.Fatalf("error = %v (%T), want *ErrHTTPStatus", err, err)
			}
			if se.Status != tc.status {
				t.Fatalf("ErrHTTPStatus.Status = %d, want %d", se.Status, tc.status)
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want it to match %v", err, tc.want)
			}
			if tc.want == nil && errors.Unwrap(se) != nil {
				t.Fatalf("ErrHTTPStatus for %d carries cause %v, want none", tc.status, se.Cause)
			}
			if strings.Contains(err.Error(), token) {
				t.Fatalf("error %q leaks the bearer token", err.Error())
			}
		})
	}

	t.Run("malformed response body", func(t *testing.T) {
		srv := httptest.NewServer(simpleRPCServer(token, func(w http.ResponseWriter, r *http.Request, msg inbound) bool {
			if msg.Method == hostapi.MethodHello {
				return false
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "not json at all")
			return true
		}))
		defer srv.Close()
		c2 := connectHTTPTest(t, h, token, func(o *Options) { o.URL = srv.URL })
		if _, err := c2.ServerStatus(ctx); err == nil {
			t.Fatal("a malformed response body returned nil error")
		} else if !strings.Contains(err.Error(), "decode") {
			t.Fatalf("malformed response error = %v, want a decode failure", err)
		}
	})

	t.Run("redirect is not followed", func(t *testing.T) {
		var targetHits atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits.Add(1)
			http.Error(w, "should never be reached", http.StatusTeapot)
		}))
		defer target.Close()
		srv := httptest.NewServer(simpleRPCServer(token, func(w http.ResponseWriter, r *http.Request, msg inbound) bool {
			if msg.Method == hostapi.MethodHello {
				return false
			}
			http.Redirect(w, r, target.URL+"/v2/rpc", http.StatusFound)
			return true
		}))
		defer srv.Close()
		c2 := connectHTTPTest(t, h, token, func(o *Options) { o.URL = srv.URL })
		_, err := c2.ServerStatus(ctx)
		if err == nil {
			t.Fatal("a redirect response returned nil error, want a refusal")
		}
		var se *ErrHTTPStatus
		if !errors.As(err, &se) || se.Status != http.StatusFound {
			t.Fatalf("redirect error = %v (%T), want *ErrHTTPStatus 302", err, err)
		}
		if n := targetHits.Load(); n != 0 {
			t.Fatalf("the redirect target received %d requests, want 0 (the Authorization header must not be replayed)", n)
		}
	})
}

// TestHTTPBatchPostsSingleArrayAndMapsIDs pins §4.1/§5.2 for the batch: one POST
// carrying one JSON array of requests (no notifications), answers correlated by
// id regardless of array order, a member error kept on its member, the host's
// batch limit checked locally and a batch-level HTTP refusal surfacing as the
// call's own error.
func TestHTTPBatchPostsSingleArrayAndMapsIDs(t *testing.T) {
	const token = "batch-token-value"
	h := newHTTPTestHost(t, token)
	h.reverse = true // answer out of order to prove ids, not positions, correlate
	h.on("batch.echo", func(rec rpcRecord) (any, *hostapi.WireError) {
		var params struct {
			N int `json:"n"`
		}
		if err := json.Unmarshal(rec.Params, &params); err != nil {
			return nil, hostapi.NewError(hostapi.CodeInvalidParams, "bad params")
		}
		if params.N == 2 {
			return nil, hostapi.NewError(-32000, "boom")
		}
		return map[string]int{"n": params.N}, nil
	})
	c := connectHTTPTest(t, h, token, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := c.CallBatch(ctx, []BatchRequest{
		{Method: "batch.echo", Params: map[string]int{"n": 1}},
		{Method: "batch.echo", Params: map[string]int{"n": 2}},
		{Method: "batch.echo", Params: map[string]int{"n": 3}},
	})
	if err != nil {
		t.Fatalf("CallBatch over HTTP: %v", err)
	}
	if len(res) != 3 {
		t.Fatalf("CallBatch returned %d results, want 3", len(res))
	}
	for i, want := range []int{1, 3} {
		idx := []int{0, 2}[i]
		if res[idx].Err != nil {
			t.Fatalf("member %d error = %v, want a result", idx, res[idx].Err)
		}
		var got struct {
			N int `json:"n"`
		}
		if err := json.Unmarshal(res[idx].Result, &got); err != nil {
			t.Fatalf("member %d result %s: %v", idx, res[idx].Result, err)
		}
		if got.N != want {
			t.Fatalf("member %d result n = %d, want %d", idx, got.N, want)
		}
	}
	var werr *hostapi.WireError
	if !errors.As(res[1].Err, &werr) || werr.Code != -32000 || werr.Message != "boom" {
		t.Fatalf("member 1 error = %v, want the host's -32000 error", res[1].Err)
	}

	// Exactly ONE POST carried the whole batch, as a JSON array of requests.
	bodies := h.batchBodies()
	if len(bodies) != 1 {
		t.Fatalf("host saw %d batch POSTs, want 1", len(bodies))
	}
	trimmed := bytes.TrimSpace(bodies[0])
	if len(trimmed) == 0 || trimmed[0] != '[' {
		t.Fatalf("batch body = %q, want one JSON array", bodies[0])
	}
	var wireReqs []hostapi.Request
	if err := json.Unmarshal(trimmed, &wireReqs); err != nil {
		t.Fatalf("batch body is not an array of requests: %v", err)
	}
	if len(wireReqs) != 3 {
		t.Fatalf("batch body holds %d requests, want 3", len(wireReqs))
	}
	seen := map[string]bool{}
	for i, req := range wireReqs {
		id := string(req.ID)
		if id == "" || id == "null" || seen[id] {
			t.Fatalf("batch item %d id = %q, want a distinct id", i, id)
		}
		seen[id] = true
		if req.Method != "batch.echo" || req.JSONRPC != hostapi.JSONRPCVersion {
			t.Fatalf("batch item %d = %+v, want a v2 batch.echo request", i, req)
		}
	}
	if calls := h.rpcCalls(); len(calls) != 0 {
		t.Fatalf("the batch leaked %d separate RPC POSTs, want 0", len(calls))
	}

	t.Run("host batch limit checked locally", func(t *testing.T) {
		h.onHello(func(rec rpcRecord) (hostapi.WireHelloResult, int, *hostapi.WireError) {
			limits := hostapi.DefaultLimits()
			limits.Batch = 2
			return helloResultFixture("l-limit", limits), 0, nil
		})
		defer h.onHello(nil)
		c2 := connectHTTPTest(t, h, token, nil)
		before := len(h.batchBodies())
		_, err := c2.CallBatch(ctx, []BatchRequest{
			{Method: "batch.echo", Params: map[string]int{"n": 1}},
			{Method: "batch.echo", Params: map[string]int{"n": 2}},
			{Method: "batch.echo", Params: map[string]int{"n": 3}},
		})
		if err == nil {
			t.Fatal("CallBatch over the host's limit succeeded, want a local refusal")
		}
		if !errors.Is(err, hostapi.ErrPayloadTooLarge) {
			t.Fatalf("over-limit batch error = %v, want hostapi.ErrPayloadTooLarge", err)
		}
		if got := len(h.batchBodies()); got != before {
			t.Fatalf("the over-limit batch was still POSTed (%d -> %d)", before, got)
		}
	})

	t.Run("batch-level HTTP refusal is the call's error", func(t *testing.T) {
		h.mu.Lock()
		h.batchCode = http.StatusRequestEntityTooLarge
		h.mu.Unlock()
		defer func() {
			h.mu.Lock()
			h.batchCode = 0
			h.mu.Unlock()
		}()
		_, err := c.CallBatch(ctx, []BatchRequest{{Method: "batch.echo", Params: map[string]int{"n": 1}}})
		var se *ErrHTTPStatus
		if !errors.As(err, &se) || se.Status != http.StatusRequestEntityTooLarge {
			t.Fatalf("batch refusal = %v (%T), want *ErrHTTPStatus 413", err, err)
		}
	})
}

// TestHTTPReverseRequestReplyPostsResponse204 pins §5.2's reverse-request path:
// a permission.request / ask.request arrives on SSE with a srv- id and no id
// line; the registered handler's answer is a standalone POST /v2/rpc carrying
// the response object (no method), Bearer and X-Pigo-Lease, and the host's 204
// is accepted. An unregistered handler stays fail-closed.
func TestHTTPReverseRequestReplyPostsResponse204(t *testing.T) {
	const token = "reverse-token-value"
	h := newHTTPTestHost(t, token)
	// afterFirst lets the test unregister the handler between the answered
	// request and the fail-closed ones, so each request's registration state is
	// unambiguous.
	afterFirst := make(chan struct{})
	h.onEvents(func(w http.ResponseWriter, r *http.Request, n int) {
		s := sseStart(t, w)
		s.notify(hostapi.WireEvent{Type: hostapi.EventTypeStreamReady, SessionID: "s1",
			Data: mustRaw(t, hostapi.WireStreamReadyData{Epoch: "e-1", FromSeq: 1, LastSeq: 0, SubscriptionID: "sub-1"})})
		s.reverse("srv-1", hostapi.MethodPermissionRequest, hostapi.WirePermissionRequest{
			SessionID: "s1", RequestID: "r1", CallID: "c1", ToolName: "bash", Summary: "echo hi", Cwd: "/tmp",
		})
		select {
		case <-afterFirst:
		case <-r.Context().Done():
			return
		}
		s.reverse("srv-2", hostapi.MethodPermissionRequest, hostapi.WirePermissionRequest{
			SessionID: "s1", RequestID: "r2", CallID: "c2", ToolName: "bash", Summary: "rm -rf", Cwd: "/tmp",
		})
		s.reverse("srv-3", hostapi.MethodAskRequest, hostapi.WireAskRequest{
			SessionID: "s1", RequestID: "r3",
		})
		s.keepOpen(r)
	})
	c := connectHTTPTest(t, h, token, nil)

	allow := PermissionResponse{Allow: true, Always: true}
	unregister := c.OnRequest(hostapi.MethodPermissionRequest, func(ctx context.Context, params json.RawMessage) (any, *hostapi.WireError) {
		return allow, nil
	})
	sub, err := c.Subscribe(context.Background(), SubscribeOptions{SubscriptionID: "sub-1", SessionID: "s1"})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer func() { _ = sub.Close() }()

	waitForHTTP(t, 5*time.Second, "the first reverse-request answer", func() bool {
		return len(h.replyPosts()) >= 1
	})
	unregister()
	close(afterFirst)
	waitForHTTP(t, 5*time.Second, "three reverse-request answers", func() bool {
		return len(h.replyPosts()) >= 3
	})

	leases := c.LeaseID()
	if leases == "" {
		t.Fatal("the client holds no lease")
	}
	replies := h.replyPosts()
	if len(replies) != 3 {
		t.Fatalf("host saw %d response POSTs, want 3", len(replies))
	}
	for i, rep := range replies {
		if rep.Method != "" {
			t.Fatalf("reply %d carries method %q, want a pure response object", i, rep.Method)
		}
		if got := rep.bearer(); got != "Bearer "+token {
			t.Fatalf("reply %d Authorization = %q, want the Bearer token", i, got)
		}
		if got := rep.leaseHeader(); got != leases {
			t.Fatalf("reply %d X-Pigo-Lease = %q, want %q", i, got, leases)
		}
		if ct := rep.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("reply %d Content-Type = %q, want application/json", i, ct)
		}
	}

	// Replies are POSTed from one goroutine per request, so assert by id rather
	// than by arrival order.
	byID := map[string]rpcRecord{}
	for _, rep := range replies {
		byID[string(rep.ID)] = rep
	}
	for _, want := range []string{`"srv-1"`, `"srv-2"`, `"srv-3"`} {
		if _, ok := byID[want]; !ok {
			t.Fatalf("no response POST for id %s (got %v)", want, keysOf(byID))
		}
	}

	// srv-1: the registered handler's approval, id echoed verbatim.
	approvedRec := byID[`"srv-1"`]
	if approvedRec.Error != nil {
		t.Fatalf("srv-1 answered error %v, want the handler's approval", approvedRec.Error)
	}
	var approved PermissionResponse
	if err := json.Unmarshal(approvedRec.Result, &approved); err != nil {
		t.Fatalf("srv-1 result %s: %v", approvedRec.Result, err)
	}
	if !approved.Allow || !approved.Always {
		t.Fatalf("srv-1 result = %+v, want the handler's allow/always", approved)
	}

	// srv-2: no handler registered any more → fail-closed denial.
	deniedRec := byID[`"srv-2"`]
	if deniedRec.Error != nil {
		t.Fatalf("srv-2 answered error %v, want a fail-closed denial result", deniedRec.Error)
	}
	var denied PermissionResponse
	if err := json.Unmarshal(deniedRec.Result, &denied); err != nil {
		t.Fatalf("srv-2 result %s: %v", deniedRec.Result, err)
	}
	if denied.Allow || denied.Always {
		t.Fatalf("unregistered permission.request answered %+v, want a fail-closed denial", denied)
	}

	// srv-3: ask.request with no handler → ERR_UNSUPPORTED, never silence.
	askRec := byID[`"srv-3"`]
	if askRec.Error == nil {
		t.Fatalf("unregistered ask.request answered result %s, want an error", askRec.Result)
	}
	if askRec.Error.Code != hostapi.ErrCodeUnsupported {
		t.Fatalf("unregistered ask.request error code = %d, want %d", askRec.Error.Code, hostapi.ErrCodeUnsupported)
	}
}

// keysOf lists the ids of a reply map for a failure message.
func keysOf(m map[string]rpcRecord) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestHTTPCloseDetachesAndClosesSSE pins §7.1's Close over HTTP: client.detach
// is a POST carrying the lease header, every SSE stream ends, the client's Done
// closes and Close is idempotent.
func TestHTTPCloseDetachesAndClosesSSE(t *testing.T) {
	const token = "close-token-value"
	h := newHTTPTestHost(t, token)
	h.on(hostapi.MethodClientDetach, func(rec rpcRecord) (any, *hostapi.WireError) {
		return hostapi.WireDetachResult{OK: true, Detached: 1}, nil
	})
	streamClosed := make(chan struct{}, 4)
	h.onEvents(func(w http.ResponseWriter, r *http.Request, n int) {
		s := sseStart(t, w)
		s.notify(hostapi.WireEvent{Type: hostapi.EventTypeStreamReady, SessionID: "s1",
			Data: mustRaw(t, hostapi.WireStreamReadyData{Epoch: "e-1", FromSeq: 1, LastSeq: 0})})
		s.keepOpen(r)
		streamClosed <- struct{}{}
	})

	c, err := Connect(Options{
		Dir: t.TempDir(), Transport: TransportHTTP, URL: h.URL(), Token: token,
		Client: "http-test/1", CallTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	ready := make(chan hostapi.WireEvent, 4)
	c.OnControl(func(ev hostapi.WireEvent) { ready <- ev })
	sub, err := c.Subscribe(context.Background(), SubscribeOptions{SubscriptionID: "sub-1", SessionID: "s1"})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	select {
	case ev := <-ready:
		if ev.Type != hostapi.EventTypeStreamReady {
			t.Fatalf("first control event = %q, want stream.ready", ev.Type)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no stream.ready arrived")
	}
	lease := c.LeaseID()

	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Client.Done did not close after Close")
	}
	if c.ReadErr() == nil {
		t.Fatal("ReadErr is nil after Close")
	}
	select {
	case <-sub.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Subscription.Done did not close after Close")
	}
	select {
	case <-streamClosed:
	case <-time.After(5 * time.Second):
		t.Fatal("the SSE handler never saw the stream end")
	}

	detaches := 0
	for _, call := range h.rpcCalls() {
		if call.Method != hostapi.MethodClientDetach {
			continue
		}
		detaches++
		if got := call.leaseHeader(); got != lease {
			t.Fatalf("client.detach X-Pigo-Lease = %q, want %q", got, lease)
		}
		if got := call.bearer(); got != "Bearer "+token {
			t.Fatalf("client.detach Authorization = %q, want the Bearer token", got)
		}
	}
	if detaches != 1 {
		t.Fatalf("host saw %d client.detach calls, want 1", detaches)
	}

	// Close is idempotent: no second detach, no error, no panic.
	if err := c.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	detaches = 0
	for _, call := range h.rpcCalls() {
		if call.Method == hostapi.MethodClientDetach {
			detaches++
		}
	}
	if detaches != 1 {
		t.Fatalf("after a second Close the host saw %d client.detach calls, want 1", detaches)
	}
}

// TestHTTPSubscribeRequiresHTTPTransport pins that Subscribe is the HTTP
// transport's entry point: a socket client already gets its events from its
// connection, so asking it for an SSE subscription is a clear error.
func TestHTTPSubscribeRequiresHTTPTransport(t *testing.T) {
	_, dir := newScriptedHost(t)
	c := connectScripted(t, dir)
	sub, err := c.Subscribe(context.Background(), SubscribeOptions{SubscriptionID: "sub-1"})
	if err == nil {
		_ = sub.Close()
		t.Fatal("Subscribe on a socket client succeeded, want an error")
	}
	if !strings.Contains(err.Error(), "HTTP transport") {
		t.Fatalf("Subscribe error = %v, want it to say HTTP transport", err)
	}
}

// TestHTTPImportsStayTLSOnlyAndGuardHolds pins the §3.5 dependency surface with
// the HTTP transport in place (net/http and crypto/tls are stdlib, nothing
// internal is added) and proves TLS end to end: a TLSConfig against a TLS
// endpoint works, and a plain http URL against a TLS listener fails cleanly
// instead of hanging.
func TestHTTPImportsStayTLSOnlyAndGuardHolds(t *testing.T) {
	imports := prodImports(t)
	allowed := map[string]bool{
		"github.com/roberChen/pigo/internal/hostapi":  true,
		"github.com/roberChen/pigo/internal/hostpath": true,
	}
	sawHTTP, sawTLS := false, false
	for _, imp := range imports {
		if imp == "net/http" {
			sawHTTP = true
		}
		if imp == "crypto/tls" {
			sawTLS = true
		}
		if !strings.Contains(strings.SplitN(imp, "/", 2)[0], ".") {
			continue // stdlib
		}
		if !allowed[imp] {
			t.Fatalf("hostclient imports %s, which the §3.5 allowlist forbids (hostapi + hostpath + stdlib)", imp)
		}
	}
	if !sawHTTP || !sawTLS {
		t.Fatalf("hostclient production imports lack net/http (%v) or crypto/tls (%v)", sawHTTP, sawTLS)
	}

	const token = "tls-token-value"
	srv := httptest.NewTLSServer(simpleRPCServer(token, nil))
	defer srv.Close()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	t.Run("TLSConfig against a TLS host", func(t *testing.T) {
		c, err := Connect(Options{
			Dir:       t.TempDir(),
			Transport: TransportHTTP,
			URL:       srv.URL,
			Token:     token,
			Client:    "http-test/1",
			TLSConfig: &tls.Config{RootCAs: pool},
		})
		if err != nil {
			t.Fatalf("Connect over TLS: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		if _, err := c.ServerStatus(ctx); err != nil {
			t.Fatalf("host.status over TLS: %v", err)
		}
	})

	t.Run("TLS host rejects an untrusted certificate", func(t *testing.T) {
		_, err := Connect(Options{
			Dir:       t.TempDir(),
			Transport: TransportHTTP,
			URL:       srv.URL,
			Token:     token,
			Client:    "http-test/1",
		})
		if err == nil {
			t.Fatal("Connect without the test root succeeded against a self-signed TLS host")
		}
	})

	t.Run("plain http URL against a TLS listener fails cleanly", func(t *testing.T) {
		plain := "http://" + strings.TrimPrefix(srv.URL, "https://")
		_, err := Connect(Options{
			Dir:       t.TempDir(),
			Transport: TransportHTTP,
			URL:       plain,
			Token:     token,
			Client:    "http-test/1",
		})
		if err == nil {
			t.Fatal("Connect with a plain http URL against a TLS listener succeeded")
		}
	})
}

// mustRaw marshals v and fails the test on error.
func mustRaw(t *testing.T, v any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %T: %v", v, err)
	}
	return raw
}
