// This file implements the client's HTTP transport
// (spec-host-standard-interface §4.5, §5.2, §6.3, §7.1): endpoint and token
// resolution, POST /v2/rpc for every request, the reverse-request response
// POST, the HTTP status → error mapping and the lease keep-alive.
//
// HTTP carries the very same JSON-RPC 2.0 messages as the socket. What differs
// is only transport chrome, and each difference is in one place here:
//
//   - authentication is a Bearer token on every request (not a connection);
//   - the lease is a TTL-bound id sent as X-Pigo-Lease, refreshed by any
//     successful request, the SSE stream opening/heartbeat — and, for a client
//     that sits idle, by the background renewer in this file;
//   - a JSON-RPC application error is HTTP 200 with an error object (so it
//     still becomes a *hostapi.WireError), while an HTTP-level refusal
//     (401/403/404/405/413/415/429/503) never reaches the RPC layer and is
//     reported as *ErrHTTPStatus;
//   - a reverse request is answered by a standalone POST of the response object.
package hostclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostpath"
)

const (
	// rpcPath and eventsPath are the only two endpoints the client uses.
	rpcPath    = "/v2/rpc"
	eventsPath = "/v2/events"
	// httpTokenFileName is the owner token file hosthttp writes into the state
	// directory (§5.2). The client only ever reads it.
	httpTokenFileName = "http.token"
	// rpcRequestTimeout bounds one POST end to end. It is deliberately long:
	// compact/rebuild/invoke may legitimately run for minutes, and a caller
	// whose own context expires stops waiting on its own while the host finishes
	// the work — a client disconnect must not cancel host work (§4.6). The SSE
	// stream carries no such bound: it lives until Close.
	rpcRequestTimeout = 15 * time.Minute
	// replyTimeout bounds the POST that answers one reverse request.
	replyTimeout = 30 * time.Second
	// renewTimeout bounds one renewal hello.
	renewTimeout = 10 * time.Second
	// defaultRenewLead caps how early the renewer wakes before the lease TTL.
	defaultRenewLead = 10 * time.Second
	// minRenewInterval floors the renewer's period so a tiny advertised TTL
	// cannot spin.
	minRenewInterval = 10 * time.Millisecond
	// maxDetailBytes caps the server text carried in an HTTP-level error.
	maxDetailBytes = 120
	// maxStreamErrorBody caps how much of a refused stream response is read to
	// describe the refusal.
	maxStreamErrorBody = 512
)

// httpTransport is the HTTP side of one Client: the HTTP client, the base URL,
// the bearer token and a display form of the endpoint. The token is kept here
// and on Client and is never put into a URL, an error or a log line.
type httpTransport struct {
	client   *http.Client
	base     *url.URL
	endpoint string
	token    string
}

// resolve turns a /v2 path into the full request URL.
func (h *httpTransport) resolve(path string) *url.URL {
	u := *h.base
	u.Path = path
	return &u
}

// ErrNoHTTP reports that no HTTP endpoint could be resolved for the state
// directory: server.json is missing, unreadable, or has no http block (the host
// was not started with --http). It is the HTTP counterpart of ErrNotRunning.
type ErrNoHTTP struct {
	Dir    string
	State  string
	Detail string
}

func (e ErrNoHTTP) Error() string {
	return fmt.Sprintf("no pigo HTTP endpoint in %s: %s (%s)", e.Dir, e.Detail, e.State)
}

// ErrNoHTTPToken reports that no HTTP bearer token was available: none was
// supplied and no token file could be read. The message names the file it
// tried, never a token value.
type ErrNoHTTPToken struct {
	Path string
	Dir  string
}

func (e *ErrNoHTTPToken) Error() string {
	if e.Path != "" {
		return fmt.Sprintf("hostclient: no HTTP bearer token: set Options.Token or Options.TokenFile, or start the host with --http so it writes %s", e.Path)
	}
	return "hostclient: no HTTP bearer token: set Options.Token or Options.TokenFile"
}

// ErrHTTPStatus is a transport-level HTTP refusal: the request never reached the
// JSON-RPC layer, or the host refused it before dispatch (401, 403, 404, 405,
// 413, 415, 429, 503). A JSON-RPC application error is HTTP 200 with a
// *hostapi.WireError instead (§4.5) and is never reported as one of these.
//
// Cause carries the closest hostapi sentinel where one fits (401 →
// ErrUnauthorized, 413 → ErrPayloadTooLarge, 429 → ErrBusy, 503 →
// ErrUnavailable), so errors.Is keeps working across the transport.
type ErrHTTPStatus struct {
	Status int
	// Detail is a short, sanitized excerpt of the server's text. It never
	// contains the bearer token.
	Detail string
	Cause  error
}

func (e *ErrHTTPStatus) Error() string {
	base := fmt.Sprintf("hostclient: %s (HTTP %d)", httpStatusReason(e.Status), e.Status)
	if e.Detail != "" && e.Status != http.StatusUnauthorized && e.Status != http.StatusForbidden {
		return base + ": " + e.Detail
	}
	return base
}

// Unwrap exposes the hostapi sentinel, when one applies.
func (e *ErrHTTPStatus) Unwrap() error { return e.Cause }

// httpStatusReason names a status in the client's own words rather than
// echoing the server's body: an HTTP-level refusal carries no business detail.
func httpStatusReason(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "unauthorized"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "not found"
	case http.StatusMethodNotAllowed:
		return "method not allowed"
	case http.StatusBadRequest:
		return "bad request"
	case http.StatusGone:
		return "event subscription gone"
	case http.StatusRequestEntityTooLarge:
		return "payload too large"
	case http.StatusUnsupportedMediaType:
		return "unsupported media type"
	case http.StatusTooManyRequests:
		return "rate limited"
	case http.StatusServiceUnavailable:
		return "host is shutting down"
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return "host attempted a redirect, which the client refuses to follow"
	}
	if text := http.StatusText(status); text != "" {
		return strings.ToLower(text)
	}
	return "request failed"
}

// connectHTTP builds a Client for the HTTP transport, runs the hello handshake
// and starts the lease renewer.
func connectHTTP(opts Options) (*Client, error) {
	base, err := resolveHTTPBase(opts)
	if err != nil {
		return nil, err
	}
	token, err := resolveHTTPToken(opts)
	if err != nil {
		return nil, err
	}
	hx := &httpTransport{
		client:   buildHTTPClient(opts, base),
		base:     base,
		endpoint: base.String(),
		token:    token,
	}
	reqCtx, reqCancel := context.WithCancel(context.Background())
	c := &Client{
		opt:        opts,
		socket:     hx.endpoint,
		token:      token,
		hx:         hx,
		subs:       make(map[*Subscription]struct{}),
		pending:    make(map[string]chan callResult),
		handlers:   make(map[string]RequestHandler),
		reqCtx:     reqCtx,
		reqCancel:  reqCancel,
		eventSig:   make(chan struct{}, 1),
		done:       make(chan struct{}),
		readerDone: make(chan struct{}),
		dispDone:   make(chan struct{}),
	}
	c.maxLine.Store(maxLineBytes)
	// HTTP has no socket read loop: responses arrive on their own POST and
	// events on the SSE streams. readerDone is closed immediately so the
	// shutdown path's reader wait is a no-op instead of a two-second stall.
	close(c.readerDone)
	go c.dispatchLoop()

	ctx, cancel := context.WithTimeout(context.Background(), helloTimeout)
	defer cancel()
	res, herr := c.handshake(ctx, token)
	if herr != nil {
		c.shutdown()
		return nil, herr
	}
	if res.Limits.MaxFrameBytes > maxLineBytes {
		c.maxLine.Store(int64(res.Limits.MaxFrameBytes))
	}
	c.startRenewer()
	return c, nil
}

// resolveHTTPBase returns the HTTP base URL: Options.URL, or the http block of
// the host's state file in Options.Dir.
func resolveHTTPBase(opts Options) (*url.URL, error) {
	if raw := strings.TrimSpace(opts.URL); raw != "" {
		return parseHTTPBase(raw)
	}
	return httpURLFromState(opts.Dir)
}

// httpStateFile mirrors the http block of server.json (§5.2). hostpath owns the
// state file but not this field, so the client reads the block itself instead
// of growing hostpath's API for a client-only need.
type httpStateFile struct {
	HTTP *struct {
		Addr   string `json:"addr"`
		Scheme string `json:"scheme"`
		TLS    bool   `json:"tls"`
	} `json:"http"`
}

// httpURLFromState derives the base URL from the host state file. A missing
// file or a missing http block is reported as ErrNoHTTP naming the directory.
func httpURLFromState(dir string) (*url.URL, error) {
	path := hostpath.StatePath(dir)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNoHTTP{Dir: dir, State: path, Detail: "no state file (is pigo serve running?)"}
		}
		return nil, fmt.Errorf("hostclient: read %s: %w", path, err)
	}
	var st httpStateFile
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, ErrNoHTTP{Dir: dir, State: path, Detail: "unreadable state file"}
	}
	if st.HTTP == nil || strings.TrimSpace(st.HTTP.Addr) == "" {
		return nil, ErrNoHTTP{Dir: dir, State: path, Detail: "the host has no http block (start it with pigo serve --http 127.0.0.1:0)"}
	}
	scheme := strings.TrimSpace(st.HTTP.Scheme)
	if scheme == "" {
		scheme = "http"
		if st.HTTP.TLS {
			scheme = "https"
		}
	}
	return parseHTTPBase(scheme + "://" + strings.TrimSpace(st.HTTP.Addr))
}

// parseHTTPBase validates an HTTP base URL: scheme http/https, a host, and no
// path, query, fragment or userinfo. A trailing slash is accepted and dropped.
// An unspecified wildcard host ("0.0.0.0" or "::") is normalized to loopback
// ("127.0.0.1" or "::1"): a wildcard listener is reachable on loopback, while
// dialing 0.0.0.0/:: itself is not a connection target the client should keep
// (server.json publishes the kernel-bound wildcard address, §5.2).
func parseHTTPBase(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("hostclient: invalid HTTP URL %q: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("hostclient: invalid HTTP URL %q: scheme must be http or https", raw)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("hostclient: invalid HTTP URL %q: missing host and port", raw)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("hostclient: invalid HTTP URL %q: userinfo, query and fragment are not allowed", raw)
	}
	if u.Path != "" && u.Path != "/" {
		return nil, fmt.Errorf("hostclient: invalid HTTP URL %q: want scheme://host:port with no path", raw)
	}
	u.Path = ""
	u.RawPath = ""
	if ip := net.ParseIP(u.Hostname()); ip != nil && ip.IsUnspecified() {
		loopback := "127.0.0.1"
		bracketed := "127.0.0.1"
		if ip.To4() == nil {
			loopback = "::1"
			bracketed = "[::1]"
		}
		if port := u.Port(); port != "" {
			u.Host = net.JoinHostPort(loopback, port)
		} else {
			u.Host = bracketed
		}
	}
	return u, nil
}

// resolveHTTPToken picks the bearer token: Options.Token, then Options.TokenFile,
// then <Dir>/http.token. The file's content is trimmed. A missing token is a
// clear error naming the file, never a value.
func resolveHTTPToken(opts Options) (string, error) {
	if tok := strings.TrimSpace(opts.Token); tok != "" {
		return tok, nil
	}
	if path := strings.TrimSpace(opts.TokenFile); path != "" {
		return readTokenFile(path, "")
	}
	if opts.Dir == "" {
		return "", &ErrNoHTTPToken{}
	}
	return readTokenFile(filepath.Join(opts.Dir, httpTokenFileName), opts.Dir)
}

// readTokenFile reads one token file, trimming surrounding whitespace. The
// error names the path only.
func readTokenFile(path, dir string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", &ErrNoHTTPToken{Path: path, Dir: dir}
		}
		return "", fmt.Errorf("hostclient: read HTTP token file %s: %w", path, err)
	}
	tok := strings.TrimSpace(string(data))
	if tok == "" {
		return "", &ErrNoHTTPToken{Path: path, Dir: dir}
	}
	return tok, nil
}

// buildHTTPClient returns the HTTP client: the injected one (copied so a nil
// CheckRedirect still gets the redirect refusal), or one built from Options.
// No client timeout is set — a long RPC and an SSE stream must both be allowed
// to run for minutes; the per-request contexts carry the bounds.
func buildHTTPClient(opts Options, base *url.URL) *http.Client {
	if opts.HTTPClient != nil {
		hc := *opts.HTTPClient
		if hc.CheckRedirect == nil {
			hc.CheckRedirect = refuseRedirects
		}
		return &hc
	}
	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultDialTimeout
	}
	tr := &http.Transport{
		Proxy:                 proxyForEndpoint(base),
		DialContext:           (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:       cloneTLSConfig(opts.TLSConfig),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          8,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	return &http.Client{Transport: tr, CheckRedirect: refuseRedirects}
}

// cloneTLSConfig copies the configured TLS settings and enforces the protocol's
// floor (TLS 1.2, matching hosthttp).
func cloneTLSConfig(cfg *tls.Config) *tls.Config {
	if cfg == nil {
		return nil
	}
	c := cfg.Clone()
	if c.MinVersion < tls.VersionTLS12 {
		c.MinVersion = tls.VersionTLS12
	}
	return c
}

// proxyForEndpoint disables the environment proxy for a loopback endpoint: a
// local host must never be routed through a proxy, which would see the bearer
// token. A remote endpoint keeps the standard environment proxy rules.
func proxyForEndpoint(base *url.URL) func(*http.Request) (*url.URL, error) {
	host := base.Hostname()
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return http.ProxyFromEnvironment
}

// refuseRedirects stops the client from following a redirect. A 3xx therefore
// surfaces as *ErrHTTPStatus instead of replaying the request — and its bearer
// token — against another location.
func refuseRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// httpResult is one HTTP response with its fully read, size-capped body.
type httpResult struct {
	status int
	body   []byte
}

// bodyLimit is the largest response body the client will buffer: the host's
// maxFrameBytes after hello, the protocol default before it.
func (c *Client) bodyLimit() int64 {
	if limit := c.maxLine.Load(); limit > 0 {
		return limit
	}
	return maxLineBytes
}

// roundTrip performs one POST /v2/rpc and maps a non-2xx status onto an
// *ErrHTTPStatus. ctx governs the HTTP request; callers that must not abandon
// host work pass a background context bounded by rpcRequestTimeout.
func (c *Client) roundTrip(ctx context.Context, body []byte, leaseID string) (*httpResult, error) {
	hx := c.hx
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, hx.resolve(rpcPath).String(), bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("hostclient: build request for %s: %w", hx.endpoint, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+hx.token)
	if leaseID != "" {
		req.Header.Set("X-Pigo-Lease", leaseID)
	}
	resp, err := hx.client.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("hostclient: host at %s is unreachable: %w", hx.endpoint, err)
	}
	defer resp.Body.Close()
	data, rerr := readCapped(resp.Body, c.bodyLimit())
	if rerr != nil {
		return nil, fmt.Errorf("hostclient: read %s response: %w", hx.endpoint, rerr)
	}
	res := &httpResult{status: resp.StatusCode, body: data}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return res, c.httpStatusError(resp.StatusCode, data)
	}
	return res, nil
}

// readCapped reads at most limit bytes and reports an over-limit body as
// ErrPayloadTooLarge instead of buffering it.
func readCapped(r io.Reader, limit int64) ([]byte, error) {
	if limit <= 0 {
		limit = maxLineBytes
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response exceeds maxFrameBytes (%d): %w", limit, hostapi.ErrPayloadTooLarge)
	}
	return data, nil
}

// httpStatusError maps one HTTP status onto *ErrHTTPStatus and the closest
// hostapi sentinel (§4.5). The detail is sanitized: the token is redacted,
// whitespace collapsed and the text capped.
func (c *Client) httpStatusError(status int, body []byte) error {
	var cause error
	switch status {
	case http.StatusUnauthorized:
		cause = hostapi.ErrUnauthorized
	case http.StatusRequestEntityTooLarge:
		cause = hostapi.ErrPayloadTooLarge
	case http.StatusTooManyRequests:
		cause = hostapi.ErrBusy
	case http.StatusServiceUnavailable:
		cause = hostapi.ErrUnavailable
	}
	return &ErrHTTPStatus{Status: status, Detail: sanitizeDetail(body, c.hx.token), Cause: cause}
}

// sanitizeDetail turns an HTTP error body into a short, log-safe detail: the
// token is redacted, whitespace collapsed and the text capped.
func sanitizeDetail(body []byte, token string) string {
	s := strings.TrimSpace(string(body))
	if s == "" {
		return ""
	}
	if token != "" {
		s = strings.ReplaceAll(s, token, "***")
	}
	if len(s) > maxDetailBytes {
		s = s[:maxDetailBytes] + "…"
	}
	return strings.Join(strings.Fields(s), " ")
}

// postRPCRequest performs one request's POST on its own goroutine and completes
// the waiter registered by send. A late answer for an id whose caller already
// gave up is dropped by completePending.
func (c *Client) postRPCRequest(id, method string, body []byte, leaseID string) {
	ctx, cancel := context.WithTimeout(context.Background(), rpcRequestTimeout)
	defer cancel()
	res, err := c.roundTrip(ctx, body, leaseID)
	if err != nil {
		c.completePending(id, callResult{err: err})
		return
	}
	trimmed := bytes.TrimSpace(res.body)
	switch {
	case res.status == http.StatusNoContent:
		// 204 is the pure-response answer: a request must be answered with a
		// JSON-RPC response, so a 204 leaves the caller nothing.
		c.completePending(id, callResult{err: fmt.Errorf("hostclient: %s: the host returned no response (HTTP %d)", method, res.status)})
		return
	case len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")):
		// A 200 with an empty or null body is a null result.
		c.completePending(id, callResult{result: json.RawMessage("null")})
		return
	case trimmed[0] == '[':
		c.completePending(id, callResult{err: fmt.Errorf("hostclient: %s: unexpected batch response to a single request", method)})
		return
	}
	var msg inbound
	if derr := json.Unmarshal(trimmed, &msg); derr != nil {
		c.completePending(id, callResult{err: fmt.Errorf("hostclient: %s: decode response: %w", method, derr)})
		return
	}
	if msg.Method != "" || !inboundHasID(msg.ID) || decodeID(msg.ID) != id {
		// §4.1: responses correlate by id. An answer for another id cannot be
		// this request's outcome, and pretending otherwise would hand a caller
		// someone else's result.
		c.completePending(id, callResult{err: fmt.Errorf("hostclient: %s: response does not match request id %s", method, id)})
		return
	}
	if msg.Error != nil {
		c.completePending(id, callResult{werr: msg.Error})
		return
	}
	if len(msg.Result) == 0 {
		c.completePending(id, callResult{err: fmt.Errorf("hostclient: %s: response carries neither result nor error", method)})
		return
	}
	c.completePending(id, callResult{result: msg.Result})
}

// completePending hands one outcome to a waiting Call and forgets the waiter. A
// missing waiter (the caller's context expired) is not an error: the answer is
// simply late.
func (c *Client) completePending(id string, r callResult) {
	c.mu.Lock()
	ch, ok := c.pending[id]
	if ok {
		delete(c.pending, id)
	}
	c.mu.Unlock()
	if !ok {
		return
	}
	select {
	case ch <- r:
	default:
	}
}

// postRPCResponse answers one reverse request over HTTP: a standalone POST of
// the JSON-RPC response object, authenticated with the Bearer token and the
// current lease (§5.2). The host answers 204; any 2xx is accepted and a failure
// is deliberately swallowed — the host settles the request on its own timeout
// and there is nobody left to report the failure to.
func (c *Client) postRPCResponse(resp hostapi.Response) {
	body, err := json.Marshal(resp)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), replyTimeout)
	defer cancel()
	_, _ = c.roundTrip(ctx, body, c.LeaseID())
}

// ---------- lease renewal ----------

// leaseRenewer keeps an HTTP lease alive while the client is idle. On the socket
// the connection is the lease; on HTTP the lease is a sliding TTL refreshed by
// any successful request and by the SSE stream, so a client that makes no call
// for a whole TTL would lose its sessions to ownerlessness (§5.2 item 3).
type leaseRenewer struct {
	stop   chan struct{}
	done   chan struct{}
	cancel context.CancelFunc
	once   sync.Once
}

// startRenewer launches the background renewal loop (HTTP only).
func (c *Client) startRenewer() {
	ctx, cancel := context.WithCancel(context.Background())
	r := &leaseRenewer{stop: make(chan struct{}), done: make(chan struct{}), cancel: cancel}
	c.mu.Lock()
	c.renew = r
	c.mu.Unlock()
	go c.renewLoop(ctx, r)
}

// stopRenewer ends the renewal loop and waits (bounded) for it to exit. It is
// idempotent and a no-op on the socket transport.
func (c *Client) stopRenewer() {
	c.mu.Lock()
	r := c.renew
	c.mu.Unlock()
	if r == nil {
		return
	}
	r.once.Do(func() {
		close(r.stop)
		r.cancel()
	})
	select {
	case <-r.done:
	case <-time.After(2 * time.Second):
	}
}

// renewLoop wakes every renewInterval and renews the lease once.
func (c *Client) renewLoop(ctx context.Context, r *leaseRenewer) {
	defer close(r.done)
	timer := time.NewTimer(c.renewInterval())
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.done:
			return
		case <-r.stop:
			return
		case <-timer.C:
		}
		c.renewOnce(ctx)
		timer.Reset(c.renewInterval())
	}
}

// leaseTTL is the lease TTL the host advertised (hello.leaseTtlMs, then
// hello.limits.leaseTtlMs, then the protocol default).
func (c *Client) leaseTTL() time.Duration {
	c.mu.Lock()
	ms := c.hello.LeaseTTLMs
	if ms <= 0 {
		ms = c.hello.Limits.LeaseTTLMs
	}
	c.mu.Unlock()
	if ms <= 0 {
		ms = hostapi.DefaultLeaseTTLMs
	}
	return time.Duration(ms) * time.Millisecond
}

// renewInterval is how long the renewer waits between hellos: the advertised
// TTL minus RenewLead (default min(10s, ttl/3)), floored so a tiny TTL cannot
// spin the loop.
func (c *Client) renewInterval() time.Duration {
	ttl := c.leaseTTL()
	lead := c.opt.RenewLead
	if lead <= 0 {
		lead = ttl / 3
		if lead > defaultRenewLead {
			lead = defaultRenewLead
		}
	}
	if lead >= ttl {
		lead = ttl / 2
	}
	interval := ttl - lead
	if interval < minRenewInterval {
		interval = minRenewInterval
	}
	return interval
}

// renewOnce sends one renewal hello carrying the lease this client holds. A host
// that already dropped the lease may answer ERR_LEASE_EXPIRED (1018); the retry
// without any lease id then mints a fresh one (§6.3). Any other failure is
// transient and the next tick retries — Close cancels the context, so a wedged
// host cannot pin this goroutine.
func (c *Client) renewOnce(ctx context.Context) {
	c.leaseMu.Lock()
	defer c.leaseMu.Unlock()
	helloCtx, cancel := context.WithTimeout(ctx, renewTimeout)
	defer cancel()
	err := c.helloRenew(helloCtx, c.LeaseID(), false)
	if err == nil {
		return
	}
	var werr *hostapi.WireError
	if errors.As(err, &werr) && werr.Code == hostapi.ErrCodeLeaseExpired {
		_ = c.helloRenew(helloCtx, "", true)
	}
}

// helloRenew sends one hello and stores its result. With emptyHeader the
// X-Pigo-Lease header is omitted entirely, which is what the fresh-lease retry
// after ERR_LEASE_EXPIRED needs.
func (c *Client) helloRenew(ctx context.Context, lease string, emptyHeader bool) error {
	var override *string
	if emptyHeader {
		empty := ""
		override = &empty
	}
	raw, err := c.call(ctx, hostapi.MethodHello, hostapi.WireHelloParams{
		Version: hostapi.Version,
		Token:   c.token,
		Client:  c.opt.Client,
		LeaseID: lease,
	}, override)
	if err != nil {
		return err
	}
	var res hostapi.WireHelloResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return fmt.Errorf("hostclient: hello: %w", err)
	}
	if !hostapi.ValidateHelloResult(res) {
		return errors.New("hostclient: malformed hello result")
	}
	c.mu.Lock()
	c.hello = res
	c.mu.Unlock()
	return nil
}
