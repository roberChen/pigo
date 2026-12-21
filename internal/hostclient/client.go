// This file implements the connection layer of the v2 host client
// (spec-host-standard-interface §4.1, §4.2, §5.1, §5.5, §7.1): dialing the
// local endpoint, the hello handshake with v1-host detection, request/response
// correlation by id, reverse-request dispatch, the read loop and Close's
// client.detach handshake.
//
// The same Client also rides the HTTP transport (P6, §5.2): POST /v2/rpc for
// every request and GET /v2/events (SSE) for the event stream, in http.go and
// http_sse.go. Everything above the wire — Call, CallBatch, the typed methods,
// the reverse-request handlers and the event pipeline — is shared, so a
// transport change is invisible to a caller (§9.4).
package hostclient

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostpath"
)

const (
	// maxLineBytes is the default inbound NDJSON line cap. It matches the
	// protocol's default maxFrameBytes so a client can read any frame the host
	// can produce; after hello it is raised to the host's advertised limit when
	// that is larger.
	maxLineBytes = hostapi.DefaultMaxFrameBytes
	// readBufferBytes is the size of the bufio staging buffer. A larger line is
	// assembled from several reads, bounded by maxLineBytes.
	readBufferBytes = 64 << 10
	// defaultDialTimeout bounds the connect when Options.DialTimeout is unset.
	defaultDialTimeout = 5 * time.Second
	// defaultCallTimeout bounds an RPC whose context carries no deadline, so a
	// host that accepts the socket but never answers cannot hang a UI forever.
	defaultCallTimeout = 30 * time.Second
	// writeGrace bounds one frame write. A peer that stops reading must not pin
	// a caller inside Write while holding the write lock.
	writeGrace = 30 * time.Second
	// detachTimeout bounds the client.detach handshake Close performs before it
	// tears the socket down. A host that stopped answering must not make Close
	// hang: the socket close releases the same sessions through the EOF path.
	detachTimeout = time.Second
)

// helloTimeout bounds the handshake the same way defaultCallTimeout bounds a
// request: a host that accepts the socket and never answers hello must not hang
// Connect forever. It is a variable only so a test can shorten the wait.
var helloTimeout = 30 * time.Second

// Transport names the wire a Client rides (spec-host-standard-interface §7.1:
// `Options.Transport` = socket / http). Both transports speak the same
// JSON-RPC 2.0 profile; only the framing, the lease lifetime and the event
// channel differ (§5.2 table).
type Transport string

const (
	// TransportSocket is the local endpoint: a unix socket or a named pipe
	// carrying NDJSON. It is the default (the zero value of Options.Transport).
	TransportSocket Transport = "socket"
	// TransportHTTP is POST /v2/rpc + GET /v2/events (SSE) with Bearer auth and
	// an X-Pigo-Lease header.
	TransportHTTP Transport = "http"
)

// Options configures Connect. The socket fields are the default transport's;
// the HTTP fields below only apply when Transport is TransportHTTP.
type Options struct {
	// Dir is the host state directory. Defaults to hostpath.DefaultDir().
	Dir string
	// Socket overrides the endpoint path; empty derives it from Dir.
	Socket string
	// Token overrides the token read from Dir. Mostly for tests.
	Token string
	// Client is the free-form label reported in hello ("attach", "tui", …).
	Client string
	// DialTimeout bounds the connect. Defaults to 5s.
	DialTimeout time.Duration
	// CallTimeout bounds a request whose context carries no deadline. Defaults
	// to 30s. A prompt is asynchronous in v2 (session.prompt returns as soon as
	// the host accepted it), so this bound never cuts a running turn short.
	CallTimeout time.Duration

	// Transport selects the wire: "" or TransportSocket dials the local socket
	// or pipe; TransportHTTP drives the HTTP binding.
	Transport Transport
	// URL is the HTTP base URL (scheme://host:port, an optional trailing slash
	// is ignored), e.g. "http://127.0.0.1:5432". When empty and
	// Transport==TransportHTTP the address is read from the http block of the
	// host's state file (server.json) in Dir.
	URL string
	// TokenFile is a file holding the HTTP bearer token. When empty the token
	// comes from Token and, when that is empty too, from <Dir>/http.token (the
	// owner token hosthttp writes). The file's content is trimmed; its value
	// never appears in an error or a log line.
	TokenFile string
	// HTTPClient overrides the HTTP client used for /v2/rpc and /v2/events.
	// When nil one is built from DialTimeout and TLSConfig. Redirects are never
	// followed (a copied client with a nil CheckRedirect gets the refusal too),
	// so the bearer token cannot be replayed against another location.
	HTTPClient *http.Client
	// TLSConfig configures TLS for HTTPS endpoints when HTTPClient is nil. Nil
	// uses the system roots.
	TLSConfig *tls.Config
	// RenewLead is how early before the lease TTL the background renewer sends
	// its hello. Zero uses min(10s, leaseTtlMs/3). It only runs on HTTP, where
	// the lease is TTL-bound rather than connection-bound (§5.2).
	RenewLead time.Duration
	// ReconnectGrace is how long a dropped SSE stream is retried before the
	// subscription fails. Zero uses 30s (the host's own reconnect grace,
	// hostapi.DefaultReconnectGraceMs). SubscribeOptions.ReconnectGrace wins
	// over it.
	ReconnectGrace time.Duration
}

// ErrNotRunning reports that no host answered on the socket.
type ErrNotRunning struct {
	Dir    string
	Socket string
}

func (e ErrNotRunning) Error() string {
	return fmt.Sprintf("no pigo host is running (socket %s)", e.Socket)
}

// ErrLegacyHost reports that the host on the other end speaks protocol v1: its
// hello answered -32601/-32602 or a payload that is not a v2 handshake. The
// client shows hostapi.LegacyHostHint and stops — v1 and v2 do not coexist, and
// half-compatibility is exactly what would hide the upgrade the user needs
// (§4.2, §5.5, TC-COMPAT-002).
type ErrLegacyHost struct {
	Socket string
	// Cause is the host's answer when there was one (a -32601/-32602
	// *hostapi.WireError); nil when the result merely failed validation.
	Cause error
}

func (e *ErrLegacyHost) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("hostclient: %s (host at %s answered hello with %v)", hostapi.LegacyHostHint, e.Socket, e.Cause)
	}
	return fmt.Sprintf("hostclient: %s (host at %s did not answer a v2 hello)", hostapi.LegacyHostHint, e.Socket)
}

// Unwrap exposes the host's answer so errors.As can recover the *WireError.
func (e *ErrLegacyHost) Unwrap() error { return e.Cause }

// RequestHandler answers one server-initiated reverse request (§4.7). It runs
// off the read loop, so it may block (a permission prompt waits for the
// operator) without stalling responses or events. Returning a *WireError sends
// a JSON-RPC error response; returning a value sends it as the result.
type RequestHandler func(ctx context.Context, params json.RawMessage) (any, *hostapi.WireError)

// PermissionResponse is the reply to a permission.request (§4.7). Always only
// grants session-scoped trust on the host; it never persists a directory
// decision.
type PermissionResponse = hostapi.WirePermissionResponse

// callResult is one request's outcome: a result frame, a wire error or a
// transport failure.
type callResult struct {
	result json.RawMessage
	werr   *hostapi.WireError
	err    error
}

// Client is one connection to a host. Over the socket it owns a live
// connection; over HTTP it owns an endpoint, a lease and (per subscribed
// session) an SSE stream.
type Client struct {
	nc     net.Conn
	opt    Options
	socket string

	// hx is the HTTP transport state; nil while this client rides the socket.
	hx *httpTransport
	// renew keeps the HTTP lease alive while the client is idle; nil on socket.
	renew *leaseRenewer
	// subs holds the live SSE subscriptions (HTTP only) so Close can end them.
	subs map[*Subscription]struct{}

	// leaseMu serializes hello renewals. Two concurrent renewals of the same
	// lapsed lease would each present the old id and each mint a fresh lease;
	// the second would then own the session while the first still thought it
	// did. Holding this lock across the renewal makes the second caller present
	// the lease the first just adopted, so a lapse produces exactly one new
	// identity.
	leaseMu sync.Mutex

	// writeMu serializes whole lines: one JSON message per line (§5.1).
	writeMu sync.Mutex

	// maxLine is the inbound line cap; hello raises it to the host's limit.
	maxLine atomic.Int64

	mu       sync.Mutex
	nextID   uint64
	pending  map[string]chan callResult
	handlers map[string]RequestHandler
	closed   bool
	readErr  error

	hello  hostapi.WireHelloResult
	authed bool

	// Reverse-request handlers get reqCtx, which is cancelled when the
	// connection ends, so a handler blocked on operator input returns promptly.
	reqCtx    context.Context
	reqCancel context.CancelFunc

	// Event pipeline (events.go). Guarded by mu as well.
	nextSub      uint64
	eventSubs    []eventSub
	controlSubs  []controlSub
	overflowSubs []overflowSub
	events       []hostapi.WireEvent
	controls     []hostapi.WireEvent
	dropped      uint64
	enqueued     uint64
	resolved     uint64
	resolvedCh   chan struct{}
	// drainingAfterDeath reports that the dispatcher is currently delivering an
	// item it dequeued after the connection died — the shutdown drain. It is the
	// only in-flight delivery FlushEvents waits for: a callback that was already
	// running when the connection died may never return.
	drainingAfterDeath bool
	eventSig           chan struct{}
	callbackErrs       uint64

	// token authenticates a renewal hello (§4.6). It is kept for the lifetime of
	// the connection: Rehello is the only other place it is needed.
	token string

	done       chan struct{} // closed when the connection ends
	readerDone chan struct{} // closed when the read loop exits
	dispDone   chan struct{} // closed when the event dispatcher exits

	closeOnce sync.Once
}

// inbound is one decoded server frame. A frame carries either method (request
// or notification) or id + result/error (response); the classification below
// follows §4.1 exactly.
type inbound struct {
	JSONRPC string             `json:"jsonrpc"`
	ID      json.RawMessage    `json:"id"`
	Method  string             `json:"method"`
	Params  json.RawMessage    `json:"params"`
	Result  json.RawMessage    `json:"result"`
	Error   *hostapi.WireError `json:"error"`
}

// Connect dials the host, sends the v2 hello as the connection's first request
// and returns a ready client. The token comes from Options.Token or the host's
// token file. With Options.Transport==TransportHTTP the same handshake runs
// over POST /v2/rpc with the HTTP bearer token and the client keeps the lease
// alive in the background.
func Connect(opts Options) (*Client, error) {
	if opts.Dir == "" {
		opts.Dir = hostpath.DefaultDir()
	}
	if opts.Dir == "" {
		return nil, errors.New("hostclient: cannot determine the host state directory (set PIGO_HOME)")
	}
	switch opts.Transport {
	case TransportHTTP:
		return connectHTTP(opts)
	case "", TransportSocket:
	default:
		return nil, fmt.Errorf("hostclient: unknown transport %q (want %q or %q)",
			opts.Transport, TransportSocket, TransportHTTP)
	}
	socket := opts.Socket
	if socket == "" {
		socket = hostpath.SocketPath(opts.Dir)
	}
	token := opts.Token
	if token == "" {
		t, err := hostpath.ReadToken(opts.Dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, ErrNotRunning{Dir: opts.Dir, Socket: socket}
			}
			return nil, fmt.Errorf("hostclient: read token: %w", err)
		}
		token = t
	}
	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultDialTimeout
	}
	nc, err := hostpath.Dial(socket, dialTimeout)
	if err != nil {
		// A pipe created by another local user is a security signal, not the
		// ordinary "nobody is listening" case: report why the client refused.
		if errors.Is(err, hostpath.ErrEndpointOwner) {
			return nil, fmt.Errorf("hostclient: refusing endpoint %s: %w", socket, err)
		}
		return nil, ErrNotRunning{Dir: opts.Dir, Socket: socket}
	}

	reqCtx, reqCancel := context.WithCancel(context.Background())
	c := &Client{
		nc:         nc,
		opt:        opts,
		socket:     socket,
		token:      token,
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

	go c.read()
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
	return c, nil
}

// handshake sends the standalone first request (§4.2) and validates the result
// against the v2 handshake, so a v1 host is reported as such instead of being
// half-driven.
func (c *Client) handshake(ctx context.Context, token string) (hostapi.WireHelloResult, error) {
	var res hostapi.WireHelloResult
	raw, err := c.Call(ctx, hostapi.MethodHello, hostapi.WireHelloParams{
		Version: hostapi.Version,
		Token:   token,
		Client:  c.opt.Client,
	})
	if err != nil {
		var werr *hostapi.WireError
		if errors.As(err, &werr) {
			switch werr.Code {
			case hostapi.CodeMethodNotFound, hostapi.CodeInvalidParams:
				// A v1 host answers version>1 with -32602 (and -32601 for the
				// method it never had); it does not close the connection, which
				// is why the client must stop on its own (§4.2).
				return res, &ErrLegacyHost{Socket: c.socket, Cause: werr}
			}
			// ERR_VERSION_UNSUPPORTED / ERR_UNAUTHORIZED and everything else
			// keep their code, message and data.
			return res, fmt.Errorf("hostclient: hello: %w", werr)
		}
		return res, err
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return res, &ErrLegacyHost{Socket: c.socket, Cause: err}
	}
	if !hostapi.ValidateHelloResult(res) {
		return res, &ErrLegacyHost{Socket: c.socket}
	}
	c.mu.Lock()
	c.hello = res
	c.authed = true
	c.mu.Unlock()
	return res, nil
}

// ServerInfo is the negotiated handshake result (version, pid, capabilities,
// limits). It is copied under the lock: Rehello replaces it when the lease is
// renewed, so a caller reading the struct field directly would race it.
func (c *Client) ServerInfo() hostapi.WireHelloResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hello
}

// LeaseID is the lease the host granted this connection.
func (c *Client) LeaseID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hello.LeaseID
}

// Rehello renews this connection's lease by presenting the one it already
// holds (§4.2: hello creates *or renews* a lease; §4.6: a client that gets
// ERR_LEASE_EXPIRED calls hello again rather than replaying its last request).
//
// A lease is idle-window bound: a connection that only makes lease-free calls
// (host.status) or none at all loses it, and its sessions become ownerless.
// Rehello slides the window without touching any session, so ownership, the
// epoch and Seq all survive. When the lease has already lapsed the host mints a
// fresh one: LeaseID changes and the caller must session.resume to become owner
// again, exactly as after a reconnect.
func (c *Client) Rehello(ctx context.Context) (hostapi.WireHelloResult, error) {
	// Serialize with the background renewer and any concurrent caller: reading
	// LeaseID and storing the new one must be atomic with respect to other
	// renewals, or two callers present the same lapsed id and the host mints
	// two leases.
	c.leaseMu.Lock()
	defer c.leaseMu.Unlock()
	var res hostapi.WireHelloResult
	raw, err := c.Call(ctx, hostapi.MethodHello, hostapi.WireHelloParams{
		Version: hostapi.Version,
		Token:   c.token,
		Client:  c.opt.Client,
		LeaseID: c.LeaseID(),
	})
	if err != nil {
		return res, err
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return res, fmt.Errorf("hostclient: hello: %w", err)
	}
	if !hostapi.ValidateHelloResult(res) {
		return res, errors.New("hostclient: malformed hello result")
	}
	c.mu.Lock()
	c.hello = res
	c.mu.Unlock()
	return res, nil
}

// Limits is the host's protocol limits from hello.
func (c *Client) Limits() hostapi.Limits { return c.ServerInfo().Limits }

// Capabilities is the capability set this lease was granted. Capabilities are
// additive: callers gate optional methods on HasCapability.
func (c *Client) Capabilities() []string {
	return append([]string(nil), c.ServerInfo().Capabilities...)
}

// HasCapability reports whether this lease holds capability.
func (c *Client) HasCapability(capability string) bool {
	return hostapi.HasCapability(c.ServerInfo().Capabilities, capability)
}

// Socket is the endpoint this client is connected to: the socket path for the
// socket transport, the base URL for HTTP (which never contains a credential).
func (c *Client) Socket() string { return c.socket }

// Endpoint is Socket under the transport-neutral name.
func (c *Client) Endpoint() string { return c.socket }

// Transport reports which wire this client rides.
func (c *Client) Transport() Transport {
	if c.hx != nil {
		return TransportHTTP
	}
	return TransportSocket
}

// NewClientID returns a fresh random id for the protocol's idempotency keys
// (clientPromptID, clientRequestID): 16 bytes of crypto/rand, hex encoded.
func NewClientID() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(buf[:])
}

// ---------- requests ----------

// Call sends one JSON-RPC request and returns its raw result. A wire error is
// returned as *hostapi.WireError (errors.As recovers Code/Message/Data, and
// errors.Is matches the §4.5 sentinels). When ctx carries no deadline the
// client's CallTimeout bounds the wait, so a wedged host cannot hang a caller.
// Cancelling ctx stops the wait and forgets the waiter; the id is never reused,
// so a late answer cannot be mistaken for a later request.
func (c *Client) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	return c.call(ctx, method, params, nil)
}

// call is Call with an optional X-Pigo-Lease override. leaseOverride is nil for
// every ordinary request (send then uses the current lease) and non-nil only
// for the renewer's fresh-lease retry after ERR_LEASE_EXPIRED, which must omit
// the header entirely (§6.3). The socket transport ignores it: a lease there is
// bound to the connection, not to a header.
func (c *Client) call(ctx context.Context, method string, params any, leaseOverride *string) (json.RawMessage, error) {
	if _, ok := ctx.Deadline(); !ok {
		timeout := c.opt.CallTimeout
		if timeout <= 0 {
			timeout = defaultCallTimeout
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	var raw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return nil, fmt.Errorf("hostclient: encode %s params: %w", method, err)
		}
		raw = b
	}
	id, ch, err := c.send(method, raw, leaseOverride)
	if err != nil {
		return nil, err
	}
	select {
	case r := <-ch:
		if r.err != nil {
			return nil, r.err
		}
		if r.werr != nil {
			return nil, r.werr
		}
		return r.result, nil
	case <-ctx.Done():
		c.forget(id)
		return nil, ctx.Err()
	}
}

// CallInto is Call plus decoding the result into out. A nil out discards the
// result; a null/absent result leaves out untouched.
func (c *Client) CallInto(ctx context.Context, method string, params any, out any) error {
	raw, err := c.Call(ctx, method, params)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if err := json.Unmarshal(trimmed, out); err != nil {
		return fmt.Errorf("hostclient: decode %s result: %w", method, err)
	}
	return nil
}

// send registers a waiter and writes the request: one NDJSON line on the
// socket, or one POST /v2/rpc launched on its own goroutine for HTTP. The
// returned channel receives exactly one outcome.
//
// The HTTP POST cannot run inline: Call's context select only starts once send
// returns, so blocking here would ignore the caller's deadline. Running it off
// the caller's goroutine also keeps the host's work uncancelled when the caller
// gives up (§4.6) and lets a late answer be dropped on the floor.
func (c *Client) send(method string, params json.RawMessage, leaseOverride *string) (string, chan callResult, error) {
	ch := make(chan callResult, 1)
	c.mu.Lock()
	if c.closed {
		err := c.readErr
		c.mu.Unlock()
		if err == nil {
			err = errors.New("hostclient: connection closed")
		}
		return "", nil, err
	}
	c.nextID++
	id := "c-" + strconv.FormatUint(c.nextID, 10)
	c.pending[id] = ch
	leaseID := c.hello.LeaseID
	c.mu.Unlock()
	if leaseOverride != nil {
		leaseID = *leaseOverride
	}

	req := hostapi.NewRequest(id, method, params)
	if c.hx != nil {
		body, err := json.Marshal(req)
		if err != nil {
			c.forget(id)
			return "", nil, fmt.Errorf("hostclient: encode %s request: %w", method, err)
		}
		if err := c.checkFrameSize(method, body); err != nil {
			c.forget(id)
			return "", nil, err
		}
		go c.postRPCRequest(id, method, body, leaseID)
		return id, ch, nil
	}

	line, err := marshalLine(req)
	if err != nil {
		c.forget(id)
		return "", nil, fmt.Errorf("hostclient: encode %s request: %w", method, err)
	}
	if err := c.checkFrameSize(method, line); err != nil {
		c.forget(id)
		return "", nil, err
	}
	if err := c.writeLine(line); err != nil {
		c.forget(id)
		return "", nil, err
	}
	return id, ch, nil
}

// checkFrameSize refuses a request frame the host advertised it will reject
// (hello.limits.maxFrameBytes, §4.2). Writing it would make the host answer
// ERR_PAYLOAD_TOO_LARGE and close the connection because its framing is lost
// (§5.1); failing locally keeps the connection usable and the caller informed.
func (c *Client) checkFrameSize(method string, line []byte) error {
	c.mu.Lock()
	authed := c.authed
	limit := c.hello.Limits.MaxFrameBytes
	c.mu.Unlock()
	if !authed || limit <= 0 || len(line) <= limit {
		return nil
	}
	return fmt.Errorf("hostclient: %s frame is %d bytes, over the host's maxFrameBytes limit of %d (split the payload or raise the host's limit): %w",
		method, len(line), limit, hostapi.ErrPayloadTooLarge)
}

// forget drops a waiter that will never be answered (timeout). The id stays
// consumed: a late response for it is ignored by the read loop.
func (c *Client) forget(id string) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

// marshalLine encodes one message as a single NDJSON line. json.Marshal escapes
// any newline inside a string, so appending the terminator is the whole framing
// (§5.1).
func marshalLine(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// writeLine writes one complete line under the write lock. The caller passes a
// line marshalLine already terminated: NDJSON is one message per line, and a
// second terminator would send an empty line the host has to ignore (or refuse)
// for every request.
//
// The deadline is cleared afterwards: SetWriteDeadline is absolute, so leaving
// it set would make every later write fail once that instant passed.
func (c *Client) writeLine(line []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.nc.SetWriteDeadline(time.Now().Add(writeGrace))
	n, err := c.nc.Write(line)
	_ = c.nc.SetWriteDeadline(time.Time{})
	if err != nil {
		c.fail(err)
		return err
	}
	if n != len(line) {
		c.fail(io.ErrShortWrite)
		return io.ErrShortWrite
	}
	return nil
}

// ---------- read loop ----------

// read is the connection's only reader. It classifies every inbound message:
// responses complete waiters, server requests go to their handler goroutine,
// notifications go to the event pipeline.
func (c *Client) read() {
	defer close(c.readerDone)
	br := bufio.NewReaderSize(c.nc, readBufferBytes)
	for {
		line, err := readLine(br, int(c.maxLine.Load()))
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
				c.fail(io.EOF)
				return
			}
			c.fail(err)
			return
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		if trimmed[0] == '[' {
			// A batch response is one array line of ordinary response objects
			// (§4.1): each member completes its own waiter by id.
			var batch []inbound
			if derr := json.Unmarshal(trimmed, &batch); derr != nil {
				c.fail(fmt.Errorf("hostclient: decode frame: %w", derr))
				return
			}
			for _, msg := range batch {
				c.dispatchInbound(msg)
			}
			continue
		}
		var msg inbound
		if derr := json.Unmarshal(trimmed, &msg); derr != nil {
			// A malformed frame means the stream lost its framing; the client
			// cannot resynchronise, so the connection ends (§5.1).
			c.fail(fmt.Errorf("hostclient: decode frame: %w", derr))
			return
		}
		c.dispatchInbound(msg)
	}
}

// readLine reads one newline-terminated line of at most max bytes. A longer
// line is a protocol violation: the caller drops the connection rather than
// buffer without bound.
func readLine(br *bufio.Reader, max int) ([]byte, error) {
	var buf []byte
	for {
		chunk, rerr := br.ReadSlice('\n')
		if len(buf)+len(chunk) > max+1 {
			return nil, fmt.Errorf("hostclient: frame exceeds maxFrameBytes (%d)", max)
		}
		buf = append(buf, chunk...)
		switch rerr {
		case nil:
			return bytes.TrimRight(buf, "\r\n"), nil
		case bufio.ErrBufferFull:
			continue
		default:
			if len(buf) > 0 && errors.Is(rerr, io.EOF) {
				return bytes.TrimRight(buf, "\r\n"), nil
			}
			return nil, rerr
		}
	}
}

// dispatchInbound routes one decoded server frame (§4.1).
func (c *Client) dispatchInbound(msg inbound) {
	switch {
	case msg.Method != "" && inboundHasID(msg.ID):
		// Server → client reverse request (permission.request / ask.request),
		// id "srv-…".
		c.handleServerRequest(msg)
	case msg.Method != "":
		// Notification. `event` carries the session event stream; any other
		// method is ignored (forward compatible).
		c.handleNotification(msg)
	case inboundHasID(msg.ID) && (len(msg.Result) > 0 || msg.Error != nil):
		c.handleResponse(msg)
	default:
		// Neither a request nor a response: ignore (§4.1).
	}
}

// handleResponse completes the waiter for msg's id. A response whose id has
// the "srv-" prefix addresses a server request (this client never sends one),
// and an unknown id is a late answer to a request the caller stopped waiting
// for; both are ignored silently.
func (c *Client) handleResponse(msg inbound) {
	id := decodeID(msg.ID)
	if _, isServer := hostapi.ParseServerRequestID(id); isServer {
		return
	}
	c.mu.Lock()
	ch, ok := c.pending[id]
	if ok {
		delete(c.pending, id)
	}
	c.mu.Unlock()
	if !ok {
		return
	}
	ch <- callResult{result: msg.Result, werr: msg.Error}
}

// handleNotification routes a server notification into the event pipeline.
func (c *Client) handleNotification(msg inbound) {
	if ev, ok := decodeEventNotification(msg); ok {
		c.enqueueNotificationEvent(ev)
	}
}

// decodeEventNotification extracts the WireEvent carried by a `method:"event"`
// notification. Any other method, malformed params or an empty type is not an
// event and is ignored (forward compatibility, §4.4 rule 6). Both transports
// classify a notification through this one function, so an event delivered over
// SSE reaches the callbacks in exactly the shape the socket produced.
func decodeEventNotification(msg inbound) (hostapi.WireEvent, bool) {
	if msg.Method != hostapi.MethodEvent {
		return hostapi.WireEvent{}, false
	}
	var ev hostapi.WireEvent
	if err := json.Unmarshal(msg.Params, &ev); err != nil || ev.Type == "" {
		return hostapi.WireEvent{}, false
	}
	return ev, true
}

// enqueueNotificationEvent sends one event notification down its channel: a
// sequenced event (epoch + seq) enters the ordered event queue, an unsequenced
// control notification the control queue (§4.4).
func (c *Client) enqueueNotificationEvent(ev hostapi.WireEvent) {
	if ev.IsControl() {
		c.enqueueControl(ev)
		return
	}
	c.enqueueEvent(ev)
}

// handleServerRequest runs the registered handler for one reverse request on
// its own goroutine and writes the answer back. A request with no handler (or a
// panicking handler) is answered fail-closed: permission denied, ask refused.
func (c *Client) handleServerRequest(msg inbound) {
	method := msg.Method
	id := cloneRaw(msg.ID)
	params := cloneRaw(msg.Params)
	c.mu.Lock()
	handler := c.handlers[method]
	c.mu.Unlock()
	go func() {
		res, werr := c.runRequestHandler(method, handler, params)
		c.replyToServerRequest(id, res, werr)
	}()
}

// runRequestHandler invokes one handler with panic isolation. It never runs
// with a client lock held.
func (c *Client) runRequestHandler(method string, handler RequestHandler, params json.RawMessage) (res any, werr *hostapi.WireError) {
	defer func() {
		if r := recover(); r != nil {
			res, werr = failClosedResponse(method)
		}
	}()
	if handler == nil {
		return failClosedResponse(method)
	}
	res, werr = handler(c.reqCtx, params)
	if werr == nil && res == nil {
		res = json.RawMessage("null")
	}
	return res, werr
}

// failClosedResponse is the answer for a reverse request no handler accepted
// (§4.7, §7.1): permission is denied and ask is refused with an error. A
// missing handler must never turn into an approval.
func failClosedResponse(method string) (any, *hostapi.WireError) {
	switch method {
	case hostapi.MethodPermissionRequest:
		return PermissionResponse{Allow: false, Always: false}, nil
	case hostapi.MethodAskRequest:
		return nil, hostapi.NewError(hostapi.ErrCodeUnsupported, "no handler for ask.request")
	default:
		return nil, hostapi.NewError(hostapi.CodeMethodNotFound, "no handler for "+method)
	}
}

// replyToServerRequest answers a reverse request: one NDJSON response line on
// the socket, a standalone POST /v2/rpc (expecting 204) over HTTP (§5.2). A
// closed connection or a failed POST drops the answer; the host fails the
// request on its own timeout either way.
func (c *Client) replyToServerRequest(id json.RawMessage, res any, werr *hostapi.WireError) {
	resp := hostapi.ErrorResponse(id, werr)
	if werr == nil {
		raw, err := json.Marshal(res)
		if err != nil {
			resp = hostapi.ErrorResponse(id, hostapi.NewError(hostapi.CodeInternal, hostapi.GenericInternalMessage))
		} else {
			resp = hostapi.SuccessResponse(id, raw)
		}
	}
	if c.hx != nil {
		c.postRPCResponse(resp)
		return
	}
	line, err := marshalLine(resp)
	if err != nil {
		return
	}
	_ = c.writeLine(line)
}

// OnRequest registers the handler for one server-initiated request method
// (hostapi.MethodPermissionRequest / hostapi.MethodAskRequest). Without a
// handler the client answers fail-closed. The returned function unregisters and
// is safe to call twice.
func (c *Client) OnRequest(method string, handler RequestHandler) (unregister func()) {
	c.mu.Lock()
	if handler == nil {
		delete(c.handlers, method)
	} else {
		c.handlers[method] = handler
	}
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		if c.handlers[method] != nil {
			delete(c.handlers, method)
		}
		c.mu.Unlock()
	}
}

// inboundHasID reports whether a frame carries a usable id (present and not
// null).
func inboundHasID(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

// decodeID renders a JSON-RPC id as a string. The client only mints string ids,
// but a number is accepted and compared by its literal text (§4.1).
func decodeID(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	return string(bytes.TrimSpace(raw))
}

// cloneRaw copies a raw JSON payload out of the read buffer.
func cloneRaw(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	out := make(json.RawMessage, len(raw))
	copy(out, raw)
	return out
}

// ---------- lifecycle ----------

// fail marks the connection dead exactly once and wakes every waiter and
// reverse-request handler.
func (c *Client) fail(err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.readErr = err
	pending := c.pending
	c.pending = make(map[string]chan callResult)
	cancel := c.reqCancel
	c.mu.Unlock()
	close(c.done)
	if cancel != nil {
		cancel()
	}
	for _, ch := range pending {
		ch <- callResult{err: err}
	}
}

// Done is closed when the connection is gone (peer disconnect, host shutdown or
// Close). ReadErr reports why.
func (c *Client) Done() <-chan struct{} { return c.done }

// ReadErr is the reason the connection ended, or nil while it is live.
func (c *Client) ReadErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.readErr
}

// detach performs the client.detach handshake: the host releases every session
// this lease owns or observes before it answers, which closes the ownership
// race with a client that resumes the session right after (§5.1, §6.3). It is
// best-effort and bounded; on success the connection and lease stay valid, but
// this client is about to close anyway.
func (c *Client) detach() {
	c.mu.Lock()
	authed := c.authed
	closed := c.closed
	c.mu.Unlock()
	if !authed || closed {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), detachTimeout)
	defer cancel()
	var out hostapi.WireDetachResult
	_ = c.CallInto(ctx, hostapi.MethodClientDetach, hostapi.WireClientDetachParams{Reason: "closed by client"}, &out)
}

// Close releases this connection's sessions on the host (client.detach), then
// tears the transport down and stops the client's goroutines. On HTTP it also
// ends every SSE stream and stops the lease renewer. It is idempotent and never
// deletes a session: disk history survives and `attach <id>` picks it up.
func (c *Client) Close() error {
	var err error
	c.closeOnce.Do(func() {
		// The renewer stops before detach: a renewal that landed afterwards
		// would re-touch a lease this client is releasing (harmless on the real
		// host, but it would race the detach in a short-TTL deployment).
		c.stopRenewer()
		c.detach()
		err = c.shutdown()
	})
	return err
}

// shutdown tears the transport down and waits (bounded) for the client's
// goroutines to exit. It is the shared path of Close and a failed Connect.
func (c *Client) shutdown() error {
	c.fail(errors.New("hostclient: closed by client"))
	if c.hx != nil {
		// There is no socket to close: end the SSE streams and let the event
		// dispatcher drain what is already queued.
		c.failPendingSubscriptions()
		select {
		case <-c.dispDone:
		case <-time.After(2 * time.Second):
		}
		return nil
	}
	// Close the socket before waiting for the reader: it is parked in Read, so
	// waiting first would burn the whole grace period on a healthy peer.
	err := c.nc.Close()
	select {
	case <-c.readerDone:
	case <-time.After(2 * time.Second):
	}
	select {
	case <-c.dispDone:
	case <-time.After(2 * time.Second):
	}
	return err
}

// failPendingSubscriptions ends every live SSE subscription (HTTP only).
func (c *Client) failPendingSubscriptions() {
	c.mu.Lock()
	subs := make([]*Subscription, 0, len(c.subs))
	for s := range c.subs {
		subs = append(subs, s)
	}
	c.mu.Unlock()
	for _, s := range subs {
		_ = s.Close()
	}
}
