// This file implements a bidirectional, stream-based JSON-RPC 2.0 connection
// (spec-acp-osc §2.1, §3.1): the transport an ACP server speaks on stdio or any
// pair of pipes.
//
// Where transport.go is a *client* that spawns a child and only ever expects
// results, a Conn is symmetric and long-lived: it reads newline-delimited JSON
// from a reader, dispatches inbound requests concurrently, answers them, sends
// its own requests and notifications, and correlates the replies. The rules the
// ACP wire contract fixes and this file enforces are:
//
//   - Message shape: one JSON object per line, UTF-8, "\n"-terminated. A batch
//     array is rejected with -32600 (batches are not implemented).
//   - Id semantics: the raw envelope decides whether an id is present, and an
//     explicit "id": null counts as *no* id (never as the number 0). A numeric
//     0 sent by the peer is a legitimate id. Outbound request ids start at 1.
//     A notification (no id) never gets a response.
//   - Concurrency: the read loop must never be blocked by a request handler,
//     because a handler (session/prompt, say) makes outbound Calls whose
//     responses are read by that same read loop. Every inbound request is
//     therefore handed to its own goroutine, with an arrival sequence number so
//     a caller can still order requests deterministically. The optional
//     ArrivalHandler (ConnConfig.OnInboundArrival) is called on the read loop
//     the instant a request is accepted, before its goroutine starts, so a
//     layer that must order requests can see a later arrival while an earlier
//     one is still being decoded. Inbound notifications are delivered on the
//     read loop (they must be quick) and inbound responses are handed straight
//     to the waiting Call.
//   - Line cap: a line longer than the configured maximum is a fatal protocol
//     error. The connection writes a best-effort -32700 with a null id and then
//     shuts down; it never silently truncates. A line that is not JSON at all is
//     answered with -32700 (id null) and the connection keeps going. Valid JSON
//     that is not a valid request object — a non-object, a batch array, an
//     ill-typed field, or an object with neither a method nor a result/error
//     member — is -32600 InvalidRequest instead, echoing the id when there is a
//     legal one (spec-acp-osc §3.1: -32700 is reserved for non-JSON and for an
//     overlong line). Only a message that really carries a result or an error
//     member (presence, not value: "result": null is a result) is treated as a
//     response and handed to the waiting Call. A message whose "jsonrpc" member
//     is absent or not "2.0" is the same kind of invalid request object (-32600)
//     — request, notification and response alike.
//   - Request ids: a request that reuses the id of one still in flight is
//     refused with -32600 (an id names one pending request, and ACP's
//     $/cancel_request cancels by id); reuse after the response went out is
//     legal. The handle is retired before the answer is written, so a peer that
//     recycles an id as soon as it sees the reply is never refused.
//   - Panic isolation: a panic in a request handler becomes -32603 and a panic
//     in a notification observer becomes a diagnostic (a notification gets no
//     response) — neither may take the read loop down.
//   - Shutdown: every pending outbound call fails with ErrClosed, in-flight
//     handlers have their context cancelled, and Close waits a bounded grace for
//     them to unwind. Close is idempotent. A write error shuts the connection
//     down.
//
// The package's other client (transport.go) keeps its subprocess semantics; Conn
// shares the ID, Error, Request and Response types with it.
package jsonrpc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/roberChen/pigo/internal/diag"
)

// DefaultMaxLineBytes is the default cap on one inbound message line (16 MiB).
// A caller whose payloads are larger (the ACP connection, which carries
// base64-inlined images and history replays) raises it through
// ConnConfig.MaxLineBytes.
const DefaultMaxLineBytes = 16 << 20

// defaultCloseGrace bounds how long Close waits for in-flight handlers to
// unwind before giving up on them.
const defaultCloseGrace = 2 * time.Second

// connReadBufSize is the bufio.Reader size used by Serve. Reads are chunked
// anyway, so this only bounds the number of syscalls per line.
const connReadBufSize = 64 * 1024

// JSON-RPC error codes this transport produces on its own. Higher layers define
// their own table; these are the transport's.
const (
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInternalError  = -32603
)

// InboundRequest is one request decoded from the wire and handed to a
// RequestHandler. Seq is a monotonically increasing arrival number assigned by
// the read loop before the handler goroutine starts, so a handler that must
// preserve arrival order (the ACP prompt queue) can order on it rather than on
// goroutine scheduling.
type InboundRequest struct {
	ID     ID
	Method string
	Params json.RawMessage
	Seq    uint64
}

// RequestHandler answers one inbound request. Returning a *Error sends that
// error back verbatim — Code, Message and Data alike, which is how a handler
// emits spec-acp-osc §3.1's -32002 with data: {"sessionId": "<id>"}; any other
// error becomes an internal error (-32603) whose message is err.Error() and
// which carries no data. Returning nil sends "result": null — a method whose
// schema is the empty object returns struct{}{} instead.
type RequestHandler func(ctx context.Context, req InboundRequest) (any, error)

// NotificationHandler observes one inbound notification (a message with a method
// and no id, or an explicit null id). It runs on the read loop, so it must be
// quick and must not block on network or disk I/O; work that can block belongs
// on its own goroutine.
type NotificationHandler func(method string, params json.RawMessage)

// ArrivalHandler observes one inbound request the moment the read loop accepts
// it, before the handler goroutine starts, together with the arrival sequence
// number that request's InboundRequest will carry.
//
// It exists because handlers run concurrently: a layer that must preserve the
// order in which requests arrived (ACP's per-session prompt queue, spec-acp-osc
// §3.5 step 2) can only learn about a later request while an earlier one is
// still being decoded if the read loop tells it. Because it runs on the read
// loop it must be quick, must not block on I/O, must not call back into the
// connection (Call/Notify), and must not decode a large payload — read the few
// fields the ordering key needs and return. A panic in it is isolated and
// logged like a handler panic; it never takes the read loop down.
type ArrivalHandler func(method string, params json.RawMessage, seq uint64)

// ConnConfig describes one bidirectional connection. Reader and Writer are
// typically a process's stdin/stdout or the two ends of a pipe; the Conn never
// depends on them being the same object.
type ConnConfig struct {
	// Reader carries inbound messages (one JSON object per line).
	Reader io.Reader
	// Writer receives outbound messages.
	Writer io.Writer
	// MaxLineBytes caps one inbound line. Zero means DefaultMaxLineBytes.
	MaxLineBytes int
	// Handler answers inbound requests. When nil every request is answered with
	// -32601 so the peer is never left waiting.
	Handler RequestHandler
	// OnNotification observes inbound notifications. When nil they are ignored.
	OnNotification NotificationHandler
	// OnInboundArrival, when set, is called on the read loop for every inbound
	// request that is about to be dispatched (see ArrivalHandler for the rules
	// it must follow). When nil it is not called.
	OnInboundArrival ArrivalHandler
	// CloseGrace bounds how long Close waits for in-flight handlers. Zero means
	// 2s.
	CloseGrace time.Duration
}

// Conn is a live bidirectional JSON-RPC connection. It is safe for concurrent
// use: Call and Notify may be called from any number of goroutines (including
// from inside a Handler), while Serve owns the read side.
type Conn struct {
	r io.Reader
	w io.Writer

	maxLineBytes int
	closeGrace   time.Duration

	handlerSwapMu  sync.RWMutex
	handler        RequestHandler
	onNotification NotificationHandler
	onArrival      ArrivalHandler

	writeMu sync.Mutex // serializes whole-line writes
	nextID  atomic.Int64
	seq     atomic.Uint64

	mu       sync.Mutex
	pending  map[string]chan callReply // outbound id -> waiter
	inflight map[string]context.CancelFunc
	closed   bool
	closeErr error

	connCtx    context.Context
	cancelConn context.CancelFunc

	wg sync.WaitGroup
}

// callReply carries a response (or a transport-level failure) to a Call waiter.
type callReply struct {
	resp *Response
	err  error
}

// NewConn builds a connection over the given streams. Serve must be called to
// read from it; Call and Notify may be used once the peer is reading.
func NewConn(cfg ConnConfig) *Conn {
	maxLine := cfg.MaxLineBytes
	if maxLine <= 0 {
		maxLine = DefaultMaxLineBytes
	}
	grace := cfg.CloseGrace
	if grace <= 0 {
		grace = defaultCloseGrace
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Conn{
		r:              cfg.Reader,
		w:              cfg.Writer,
		maxLineBytes:   maxLine,
		closeGrace:     grace,
		handler:        cfg.Handler,
		onNotification: cfg.OnNotification,
		onArrival:      cfg.OnInboundArrival,
		pending:        make(map[string]chan callReply),
		inflight:       make(map[string]context.CancelFunc),
		connCtx:        ctx,
		cancelConn:     cancel,
	}
}

// SetHandler replaces the request handler. It exists so a server can install its
// dispatcher after the Conn (and the server that owns it) exists.
func (c *Conn) SetHandler(h RequestHandler) {
	c.handlerSwapMu.Lock()
	c.handler = h
	c.handlerSwapMu.Unlock()
}

// SetNotificationHandler replaces the notification handler.
func (c *Conn) SetNotificationHandler(fn NotificationHandler) {
	c.handlerSwapMu.Lock()
	c.onNotification = fn
	c.handlerSwapMu.Unlock()
}

// SetArrivalHandler replaces the inbound-arrival observer.
func (c *Conn) SetArrivalHandler(fn ArrivalHandler) {
	c.handlerSwapMu.Lock()
	c.onArrival = fn
	c.handlerSwapMu.Unlock()
}

func (c *Conn) currentArrivalHandler() ArrivalHandler {
	c.handlerSwapMu.RLock()
	defer c.handlerSwapMu.RUnlock()
	return c.onArrival
}

func (c *Conn) currentHandler() RequestHandler {
	c.handlerSwapMu.RLock()
	defer c.handlerSwapMu.RUnlock()
	return c.handler
}

func (c *Conn) currentNotificationHandler() NotificationHandler {
	c.handlerSwapMu.RLock()
	defer c.handlerSwapMu.RUnlock()
	return c.onNotification
}

// rawEnvelope is the wire shape as read: every field is kept raw so the
// presence of "id" (and whether it is null) can be decided before any typed
// decoding. json.RawMessage distinguishes absent (nil) from null ("null") from a
// value ("0", "\"abc\""), which typed decoding cannot.
type rawEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   *Error          `json:"error"`
}

// responseWire is the outbound response envelope. Unlike Response it always
// emits "id", so a parse error can carry the required "id": null.
type responseWire struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *ID             `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

// Serve reads and dispatches messages until the peer closes the stream, the
// context is cancelled, or Close is called. It returns nil on a clean EOF and an
// error otherwise (ErrClosed when this side shut the connection down).
//
// A context cancellation closes the connection (pending calls fail with
// ErrClosed, handlers are cancelled) and unblocks Serve at the next read.
func (c *Conn) Serve(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()

	br := bufio.NewReaderSize(c.r, connReadBufSize)
	for {
		line, tooLong, err := c.readLine(br)
		if tooLong {
			// A line past the cap is fatal: answer -32700 best-effort and shut
			// the connection down rather than truncating the message.
			msg := fmt.Sprintf("message exceeds the %d-byte line limit", c.maxLineBytes)
			c.writeErrorLine(nil, codeParseError, msg)
			cerr := fmt.Errorf("jsonrpc: %s", msg)
			_ = c.shutdown(cerr)
			return cerr
		}
		if len(bytes.TrimSpace(line)) > 0 {
			c.handleLine(line)
		}
		if err != nil {
			if c.isClosed() {
				return c.closedErr()
			}
			// The peer closed the stream (EOF) or the read failed: fail every
			// pending call so nobody waits on a connection that is gone.
			_ = c.shutdown(nil)
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("jsonrpc: read: %w", err)
		}
	}
}

// readLine reads one newline-terminated message. The returned line excludes the
// terminating newline. tooLong reports that the line exceeded the cap (the
// caller must shut the connection down); the remaining bytes of that line are
// deliberately left unread. err is io.EOF for a clean end of stream (with any
// trailing unterminated line returned in line).
func (c *Conn) readLine(br *bufio.Reader) (line []byte, tooLong bool, err error) {
	for {
		chunk, rerr := br.ReadSlice('\n')
		if len(line)+len(chunk) > c.maxLineBytes {
			return nil, true, nil
		}
		line = append(line, chunk...)
		if errors.Is(rerr, bufio.ErrBufferFull) {
			continue
		}
		if rerr == nil {
			// Strip the delimiter (and a CR, for CRLF peers).
			return bytes.TrimRight(line, "\r\n"), false, nil
		}
		return bytes.TrimRight(line, "\r\n"), false, rerr
	}
}

// handleLine decodes and dispatches one message. It never blocks: requests go
// to their own goroutine, notifications run inline (they must be quick) and
// responses are handed to the waiting call.
func (c *Conn) handleLine(line []byte) {
	trimmed := bytes.TrimSpace(line)
	if !json.Valid(trimmed) {
		c.writeErrorLine(nil, codeParseError, "parse error")
		return
	}
	switch trimmed[0] {
	case '[':
		// JSON-RPC batches are not implemented; answer invalid-request.
		c.writeErrorLine(nil, codeInvalidRequest, "batch requests are not supported")
		return
	case '{':
	default:
		c.writeErrorLine(nil, codeInvalidRequest, "invalid request: not a JSON object")
		return
	}
	var env rawEnvelope
	if err := json.Unmarshal(trimmed, &env); err != nil {
		c.handleEnvelopeFailure(trimmed)
		return
	}

	// Id presence is decided on the raw field: absent and explicit null both
	// mean "no id" (a notification); 0 is a real id.
	rawID := bytes.TrimSpace(env.ID)
	hasID := len(rawID) > 0 && !bytes.Equal(rawID, []byte("null"))
	var id ID
	if hasID {
		if err := json.Unmarshal(rawID, &id); err != nil {
			c.writeErrorLine(nil, codeInvalidRequest, "invalid request: id must be a number or a string")
			return
		}
	}

	// The envelope version is part of the message contract: spec-acp-osc §3.1
	// fixes the JSON-RPC 2.0 envelope, so a message that omits "jsonrpc" or
	// names another version is not a valid request object and answers -32600 —
	// the same disposition for a request, a notification and a response alike
	// (never dispatched, never delivered to an observer, never applied to a
	// waiting Call). A legal id is echoed so the peer can correlate the
	// complaint, matching how every other invalid request object is answered.
	if env.JSONRPC != Version {
		var idPtr *ID
		if hasID {
			idPtr = &id
		}
		c.writeErrorLine(idPtr, codeInvalidRequest, `invalid request: jsonrpc must be "2.0"`)
		return
	}

	// "Response-ness" is decided on field presence, not on the typed value: an
	// explicit "result": null is a legitimate result (json.RawMessage keeps it
	// as the two bytes "null", while an absent member leaves it nil). A message
	// without a method is only a response when one of those two members is
	// there; anything else is a valid JSON object that is not a valid request
	// (spec-acp-osc §3.1: -32600 InvalidRequest, never silently dropped and
	// never mistaken for a successful reply to a pending Call).
	isResponse := len(env.Result) > 0 || env.Error != nil
	hasMethod := env.Method != ""

	switch {
	case hasMethod && hasID:
		c.dispatchRequest(id, env)
	case hasMethod:
		c.deliverNotification(env.Method, env.Params)
	case isResponse:
		if !hasID {
			// A result/error with no id answers nothing we can correlate.
			diag.Diagf("jsonrpc: dropping response with no id")
			return
		}
		c.deliver(id.String(), callReply{resp: &Response{
			JSONRPC: Version,
			ID:      &id,
			Result:  env.Result,
			Error:   env.Error,
		}})
	default:
		// Neither a method (empty or absent) nor a result/error member: the
		// object is valid JSON but not a valid request. Answer -32600, echoing
		// the id when there is a legal one so the peer can correlate the error
		// (an id is present -> that id; otherwise null). It must not be handed
		// to deliver: a malformed object whose id happens to match a pending
		// outbound Call would otherwise resolve that Call as a success.
		var idPtr *ID
		if hasID {
			idPtr = &id
		}
		c.writeErrorLine(idPtr, codeInvalidRequest, "invalid request: missing method")
	}
}

// deliverNotification hands one inbound notification to the observer. A
// notification never gets a response, so a panicking observer is contained with
// a diagnostic instead of taking the read loop (and the whole process) down.
// It runs on the read loop, so the observer must still be quick.
func (c *Conn) deliverNotification(method string, params json.RawMessage) {
	fn := c.currentNotificationHandler()
	if fn == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			diag.Diagf("jsonrpc: notification handler for %q panicked: %v", method, r)
		}
	}()
	fn(method, params)
}

// handleEnvelopeFailure classifies a message that did not decode into the
// envelope (a field has the wrong JSON type: a numeric "method", a string
// "error", …). The input is already known to be valid JSON — handleLine rejects
// non-JSON before unmarshalling — so this is an invalid request object
// (-32600), not a parse error: spec-acp-osc §3.1 reserves -32700 for content
// that is not JSON at all and for an overlong line. The legal id is recovered
// from a raw probe so the error response can carry it; when the id itself is
// ill-typed (neither a number nor a string) there is nothing legal to echo and
// the answer uses a null id.
func (c *Conn) handleEnvelopeFailure(trimmed []byte) {
	if !json.Valid(trimmed) {
		c.writeErrorLine(nil, codeParseError, "parse error")
		return
	}
	var idPtr *ID
	var probe struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(trimmed, &probe); err == nil {
		rawID := bytes.TrimSpace(probe.ID)
		if len(rawID) > 0 && !bytes.Equal(rawID, []byte("null")) {
			var id ID
			if ierr := json.Unmarshal(rawID, &id); ierr != nil {
				c.writeErrorLine(nil, codeInvalidRequest, "invalid request: id must be a number or a string")
				return
			}
			idPtr = &id
		}
	}
	c.writeErrorLine(idPtr, codeInvalidRequest, "invalid request")
}

// dispatchRequest runs one inbound request on its own goroutine, registering a
// cancel handle so a higher layer can abort it (ACP's $/cancel_request).
//
// Ids identify a pending request, so the read loop refuses a second request
// that reuses the id of one still in flight (-32600): two concurrent handlers
// under one key would make CancelInbound (and ACP's $/cancel_request, which
// names a request id) ambiguous and would let the first request's cleanup
// delete the second one's handle. Reuse *after* the response has been written
// is legal and accepted — the handle is retired before the answer goes out, so
// a peer that recycles an id the moment it sees the reply is never refused.
func (c *Conn) dispatchRequest(id ID, env rawEnvelope) {
	h := c.currentHandler()
	if h == nil {
		c.writeErrorLine(&id, codeMethodNotFound, "method not found: "+env.Method)
		return
	}
	reqCtx, cancel := context.WithCancel(c.connCtx)
	key := id.String()

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		cancel()
		return
	}
	if _, dup := c.inflight[key]; dup {
		c.mu.Unlock()
		cancel()
		c.writeErrorLine(&id, codeInvalidRequest, "invalid request: duplicate in-flight request id")
		return
	}
	c.inflight[key] = cancel
	c.wg.Add(1)
	c.mu.Unlock()

	seq := c.seq.Add(1)
	// Tell the arrival observer before the handler goroutine exists: it is the
	// read loop's word on which request got here first, and it is the only
	// moment a later, faster-decoding request can be made to wait for an
	// earlier, slower one.
	c.notifyArrival(env.Method, env.Params, seq)
	req := InboundRequest{ID: id, Method: env.Method, Params: env.Params, Seq: seq}
	go func() {
		defer c.wg.Done()
		result, err := invokeHandler(reqCtx, h, req)
		// Retire the handle before answering: once the handler has returned
		// there is nothing left to cancel, and the peer may reuse the id as soon
		// as it sees the response.
		c.retireInflight(key, cancel)
		if err != nil {
			var rpcErr *Error
			if errors.As(err, &rpcErr) {
				// Sent back verbatim — Code, Message *and* Data, which is how a
				// handler emits spec-acp-osc §3.1's -32002 with
				// data: {"sessionId": "<id>"}. This connection is the only write
				// path, so dropping Data here would make that error unsendable.
				c.writeError(&id, rpcErr)
				return
			}
			c.writeErrorLine(&id, codeInternalError, err.Error())
			return
		}
		c.writeResult(&id, result)
	}()
}

// notifyArrival hands one accepted request to the arrival observer, isolating a
// panic so the read loop survives a misbehaving observer (a handler panic is
// isolated the same way).
func (c *Conn) notifyArrival(method string, params json.RawMessage, seq uint64) {
	fn := c.currentArrivalHandler()
	if fn == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			diag.Diagf("jsonrpc: inbound arrival observer panicked (method %s, seq %d): %v", method, seq, r)
		}
	}()
	fn(method, params, seq)
}

// retireInflight drops the cancel handle for a finished request and releases
// its context. The caller must not hold c.mu.
func (c *Conn) retireInflight(key string, cancel context.CancelFunc) {
	if cancel != nil {
		cancel()
	}
	c.mu.Lock()
	delete(c.inflight, key)
	c.mu.Unlock()
}

// invokeHandler calls h with panic isolation: a handler panic becomes an
// internal error rather than taking the process down mid-conversation.
func invokeHandler(ctx context.Context, h RequestHandler, req InboundRequest) (res any, err error) {
	defer func() {
		if r := recover(); r != nil {
			diag.Diagf("jsonrpc: handler for %q panicked: %v", req.Method, r)
			res, err = nil, &Error{Code: codeInternalError, Message: fmt.Sprintf("internal error: %v", r)}
		}
	}()
	return h(ctx, req)
}

// CancelInbound cancels the in-flight handler for the given request id (the
// mechanism behind ACP's inbound $/cancel_request). It reports whether a
// matching request was still running.
func (c *Conn) CancelInbound(id ID) bool {
	c.mu.Lock()
	cancel, ok := c.inflight[id.String()]
	c.mu.Unlock()
	if !ok || cancel == nil {
		return false
	}
	cancel()
	return true
}

// deliver hands a response to its waiter, or drops it with a diagnostic when
// nobody is waiting any more (a cancelled call, or an id we never sent).
func (c *Conn) deliver(key string, reply callReply) {
	c.mu.Lock()
	ch, ok := c.pending[key]
	if ok {
		delete(c.pending, key)
	}
	c.mu.Unlock()
	if !ok {
		diag.Diagf("jsonrpc: dropping response for unknown or expired id %s", key)
		return
	}
	ch <- reply
}

// Call sends a request and waits for the matching response, decoding a
// non-empty result into result when result is non-nil. It returns the peer's
// *Error verbatim on an error response, the context error when ctx is done
// (the waiter is removed and a late response is dropped), and ErrClosed when
// the connection has been closed.
func (c *Conn) Call(ctx context.Context, method string, params, result any) error {
	_, wait, err := c.BeginCall(method, params)
	if err != nil {
		return err
	}
	return wait(ctx, result)
}

// BeginCall sends an outbound request and returns the request id assigned to it
// together with a wait function that blocks for the reply. It is Call split in
// two so that a caller who must name the request while it is still pending can
// learn its id before the reply arrives: the ACP server cancels a pending
// session/request_permission (or elicitation/create) by sending
// $/cancel_request {requestId: <id>} and cancelling the wait context
// (spec-acp-osc §3.1). The request is on the wire when BeginCall returns.
//
// wait must be called exactly once; it has Call's return semantics (the peer's
// *Error verbatim, ctx.Err() when ctx is done with the waiter removed, ErrClosed
// when the connection closes). Call is BeginCall followed by wait.
func (c *Conn) BeginCall(method string, params any) (ID, func(ctx context.Context, result any) error, error) {
	id := NumID(c.nextID.Add(1))
	req, err := newRequest(&id, method, params)
	if err != nil {
		return ID{}, nil, err
	}
	key := id.String()
	ch := make(chan callReply, 1)

	c.mu.Lock()
	if c.closed {
		cerr := c.closedErrLocked()
		c.mu.Unlock()
		return ID{}, nil, cerr
	}
	c.pending[key] = ch
	c.mu.Unlock()

	if err := c.write(req); err != nil {
		c.mu.Lock()
		delete(c.pending, key)
		closed := c.closed
		cerr := c.closedErrLocked()
		c.mu.Unlock()
		if closed {
			// A write failure shuts the connection down; report it the same way
			// as any other shutdown so callers need one code path.
			return ID{}, nil, cerr
		}
		return ID{}, nil, err
	}

	wait := func(ctx context.Context, result any) error {
		if ctx == nil {
			ctx = context.Background()
		}
		select {
		case <-ctx.Done():
			c.mu.Lock()
			delete(c.pending, key)
			c.mu.Unlock()
			return ctx.Err()
		case reply := <-ch:
			if reply.err != nil {
				return reply.err
			}
			if reply.resp == nil {
				return ErrClosed
			}
			if reply.resp.Error != nil {
				return reply.resp.Error
			}
			if result != nil && len(reply.resp.Result) > 0 {
				if err := json.Unmarshal(reply.resp.Result, result); err != nil {
					return fmt.Errorf("jsonrpc: decode %s result: %w", method, err)
				}
			}
			return nil
		}
	}
	return id, wait, nil
}

// Notify sends a notification: no id, no response expected. It returns ErrClosed
// once the connection is shut down.
func (c *Conn) Notify(method string, params any) error {
	req, err := newRequest(nil, method, params)
	if err != nil {
		return err
	}
	if c.isClosed() {
		return c.closedErr()
	}
	if err := c.write(req); err != nil {
		if c.isClosed() {
			return c.closedErr()
		}
		return err
	}
	return nil
}

// writeResult answers a request with a result payload. A nil result marshals to
// "result": null; a method whose schema is the empty object returns struct{}{}.
func (c *Conn) writeResult(id *ID, result any) {
	raw, err := json.Marshal(result)
	if err != nil {
		c.writeErrorLine(id, codeInternalError, "cannot encode result: "+err.Error())
		return
	}
	_ = c.write(responseWire{JSONRPC: Version, ID: id, Result: raw})
}

// writeError writes an error response carrying e verbatim: its Code, Message
// and Data are the handler's own. Data is what spec-acp-osc §3.1/§8.1 require
// for -32002 ResourceNotFound (data: {"sessionId": "<id>"}), and because the
// Conn owns the only write path, a handler's *Error has to survive this call
// with its Data intact. The error is copied so a handler that keeps a reference
// to its *Error cannot race the writer.
func (c *Conn) writeError(id *ID, e *Error) {
	if e == nil {
		e = &Error{Code: codeInternalError, Message: "internal error"}
	}
	cp := *e
	_ = c.write(responseWire{JSONRPC: Version, ID: id, Error: &cp})
}

// writeErrorLine writes an error response built from code and message (no
// data). A nil id emits "id": null, which is what a parse or envelope error
// must carry.
func (c *Conn) writeErrorLine(id *ID, code int, message string) {
	c.writeError(id, &Error{Code: code, Message: message})
}

// write marshals msg as one line and writes it under the write lock, so
// concurrent senders can never interleave halves of two messages. A write
// failure shuts the connection down: a stream that cannot be written is gone.
func (c *Conn) write(msg any) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("jsonrpc: marshal message: %w", err)
	}
	data = append(data, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.w == nil {
		return fmt.Errorf("jsonrpc: no writer configured")
	}
	if _, err := c.w.Write(data); err != nil {
		werr := fmt.Errorf("jsonrpc: write: %w", err)
		// Shutdown (not Close) so this call does not wait for the handler that
		// is, quite possibly, the goroutine running us. The transport reason is
		// logged; callers see ErrClosed like every other shutdown.
		_ = c.shutdown(werr)
		return werr
	}
	return nil
}

// shutdown marks the connection closed, fails every pending call, cancels the
// in-flight handlers and closes the streams. It does not wait for handlers.
// Callers always see ErrClosed; the transport-level reason is what Serve
// returns (and what reason is logged for).
func (c *Conn) shutdown(reason error) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.closeErr = ErrClosed
	err := c.closeErr
	if reason != nil && !errors.Is(reason, ErrClosed) {
		diag.Diagf("jsonrpc: connection closed: %v", reason)
	}
	pending := c.pending
	c.pending = make(map[string]chan callReply)
	inflight := c.inflight
	c.inflight = make(map[string]context.CancelFunc)
	c.mu.Unlock()

	for _, ch := range pending {
		ch <- callReply{err: err}
	}
	for _, cancel := range inflight {
		if cancel != nil {
			cancel()
		}
	}
	if c.cancelConn != nil {
		c.cancelConn()
	}
	if rc, ok := c.r.(io.Closer); ok && rc != nil {
		_ = rc.Close()
	}
	if wc, ok := c.w.(io.Closer); ok && wc != nil {
		_ = wc.Close()
	}
	return err
}

// Close shuts the connection down and waits (bounded by the close grace) for
// in-flight handlers to unwind. It is idempotent: every call after the first
// still waits out the grace and returns nil.
func (c *Conn) Close() error {
	_ = c.shutdown(ErrClosed)
	done := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(c.closeGrace)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		diag.Diagf("jsonrpc: handlers still running %s after close", c.closeGrace)
	}
	return nil
}

// isClosed reports whether the connection has been shut down.
func (c *Conn) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// closedErr reports the reason the connection is closed, defaulting to
// ErrClosed.
func (c *Conn) closedErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closedErrLocked()
}

// closedErrLocked is closedErr for callers already holding c.mu.
func (c *Conn) closedErrLocked() error {
	if c.closeErr != nil {
		return c.closeErr
	}
	return ErrClosed
}
