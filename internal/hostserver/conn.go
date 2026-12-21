// This file implements one local connection: the NDJSON read loop, the ordered
// writer, the hello handshake and the bridge from JSON-RPC messages to the
// manager (spec-host-standard-interface §4.1, §5.1).
//
// Threading model. One goroutine reads lines and never blocks on anything but
// the socket; every request runs on its own goroutine so a long operation
// (prompt, close, shutdown) cannot stall a cancel, a reverse-request answer or a
// client.detach on the same connection. Every outbound message — response,
// event notification, reverse request — goes through one bounded queue drained by
// one writer goroutine, which is what keeps a slow client from blocking the
// manager's hub or any other connection.
package hostserver

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostmanager"
)

// errConnClosed is returned by the outbound helpers once the connection is
// being torn down.
var errConnClosed = errors.New("host: connection closed")

// errQueueFull is returned by notify when the client's outbound queue is full:
// the notification is dropped rather than blocking the caller (shutdown).
var errQueueFull = errors.New("host: outbound queue full")

// readBufferBytes is the size of the read buffer. A bigger line is assembled
// from several reads, bounded by the frame limit.
const readBufferBytes = 64 << 10

// outFrame is one outbound line queued for the connection's writer. ack, when
// set, receives the write result and nothing else is written for that frame.
type outFrame struct {
	line []byte
	ack  chan error
}

// conn is one client connection. It is bound to at most one lease: the one its
// hello created (§5.1).
type conn struct {
	srv *Server
	nc  net.Conn
	id  string

	// out is the bounded outbound queue drained by writeLoop.
	out chan outFrame

	// done is closed when the connection is closing; every blocking helper
	// selects on it so no goroutine can be held by a dead connection.
	done      chan struct{}
	closeOnce sync.Once

	mu     sync.Mutex
	authed bool
	// principal is this connection's identity in the manager. It is created once
	// so a repeated hello renews the same lease instead of minting a new
	// identity.
	principal *hostmanager.Principal
	leaseID   string
	// drains holds the live subscription drainers by subscription id.
	drains map[string]context.CancelFunc
}

// newConn wraps an accepted socket. It registers the writer task before
// returning so shutdown cannot miss it.
func newConn(s *Server, nc net.Conn) *conn {
	c := &conn{
		srv:    s,
		nc:     nc,
		id:     "c-" + randomID(),
		out:    make(chan outFrame, s.cfg.WriteQueueItems),
		done:   make(chan struct{}),
		drains: make(map[string]context.CancelFunc),
	}
	s.tasks.add()
	return c
}

// serve runs the read loop until the client leaves, the connection is closed or
// a fatal protocol error ends it, then releases everything the connection held.
func (c *conn) serve() {
	go c.writeLoop()
	defer c.close()

	br := bufio.NewReaderSize(c.nc, readBufferBytes)
	maxLine := c.srv.mgr.Limits().MaxFrameBytes
	for {
		line, tooLong, err := readLine(br, maxLine)
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) && !c.closed() {
				diag.Diagf("host: read %s: %v", c.id, err)
			}
			return
		}
		if tooLong {
			// The line is discarded unread past the cap, so a hostile client
			// cannot make the host allocate without bound (§4.1, §5.1). The
			// connection closes after the error: a stream whose framing is lost
			// cannot be trusted to resynchronise.
			_ = c.reply(nullID, nil, hostapi.NewError(hostapi.ErrCodePayloadTooLarge,
				fmt.Sprintf("frame exceeds maxFrameBytes (%d)", maxLine)))
			_ = c.flush()
			return
		}
		if c.handleLine(line) {
			return
		}
	}
}

// handleLine processes one inbound line. It reports whether the connection must
// be closed (only the fatal hello failures do).
func (c *conn) handleLine(line []byte) bool {
	if len(bytes.TrimSpace(line)) == 0 {
		return false
	}
	msg, werr := hostapi.ParseClientMessage(line)
	if werr != nil {
		// A malformed message is answered with an error and the connection
		// stays open: only authentication failures and oversized frames close it
		// (§5.1).
		_ = c.reply(nullID, nil, werr)
		return false
	}
	switch msg.Kind {
	case hostapi.KindResponse:
		// The answer to a reverse request (ask.request / permission.request). A
		// late, duplicate or unknown answer is ignored (§4.1).
		if lease := c.lease(); lease != "" {
			c.srv.mgr.ResolveResponse(lease, msg.Response)
		}
		return false
	case hostapi.KindRequest:
		req := msg.Requests[0]
		if req.Method == hostapi.MethodHello {
			return c.handleHello(req)
		}
		c.handleRequest(req)
		return false
	case hostapi.KindBatch:
		c.handleBatch(msg.Requests)
		return false
	}
	return false
}

// handleRequest starts one request on its own goroutine. A client notification
// is ignored without a response (§4.1); an unauthenticated request is refused
// without being dispatched (§5.1).
func (c *conn) handleRequest(req hostapi.Request) {
	if req.IsNotification() {
		return
	}
	if !c.isAuthed() {
		_ = c.reply(req.ID, nil, unauthorizedError())
		return
	}
	c.srv.tasks.add()
	go func() {
		defer c.srv.tasks.done()
		defer c.recoverRequest(req.ID)
		c.runRequest(req)
	}()
}

// handleBatch runs a batch strictly in order on one goroutine (§4.1) and answers
// with one array in the same order. Before hello nothing is dispatched: the
// batch is answered with ERR_UNAUTHORIZED per item.
func (c *conn) handleBatch(reqs []hostapi.Request) {
	if !c.isAuthed() {
		resps := make([]hostapi.Response, 0, len(reqs))
		for _, req := range reqs {
			if req.IsNotification() {
				continue
			}
			resps = append(resps, hostapi.ErrorResponse(req.ID, unauthorizedError()))
		}
		if len(resps) > 0 {
			c.sendValue(resps)
		}
		return
	}
	c.srv.tasks.add()
	go func() {
		defer c.srv.tasks.done()
		// Something outside the per-item dispatch panicked (a marshal failure
		// that itself blew up, a manager invariant). A batch is answered by an
		// array, so the fallback answer is an array too: a single object would
		// desynchronise the client's framing of the batch (§4.1).
		defer func() {
			if r := recover(); r != nil {
				diag.Diagf("host: batch panic: %v", r)
				c.sendValue([]hostapi.Response{hostapi.ErrorResponse(nullID,
					hostapi.NewError(hostapi.CodeInternal, hostapi.GenericInternalMessage))})
			}
		}()
		resps := make([]hostapi.Response, 0, len(reqs))
		var subs []string
		for _, req := range reqs {
			if req.IsNotification() {
				continue
			}
			resp, created := c.dispatchIsolated(req)
			resps = append(resps, resp)
			subs = append(subs, created...)
		}
		if len(resps) > 0 {
			// The batch answer is queued before the subscriptions start draining,
			// so no event can overtake the response that created it.
			c.sendValue(resps)
		}
		for _, id := range subs {
			c.startDrain(id)
		}
	}()
}

// dispatchIsolated runs one batch item with its own panic recovery: a panicking
// method answers "internal error" for that item alone, and the rest of the
// batch keeps running and is answered in order (TC-LIFE-006). A batch runs on
// one goroutine, so without this one bad item would take the whole answer — and
// the remaining items — down with it.
func (c *conn) dispatchIsolated(req hostapi.Request) (resp hostapi.Response, subs []string) {
	defer func() {
		if r := recover(); r != nil {
			diag.Diagf("host: handler panic in batch (%s): %v", req.Method, r)
			resp = hostapi.ErrorResponse(req.ID, hostapi.NewError(hostapi.CodeInternal, hostapi.GenericInternalMessage))
			subs = nil
		}
	}()
	return c.dispatch(req)
}

// runRequest dispatches one request and writes its response.
//
// host.shutdown is special: it closes the listener while this handler is still
// running, so the handler registers itself first and shutdown waits for the
// reply to be written before it cuts the connection (§6.4).
func (c *conn) runRequest(req hostapi.Request) {
	isShutdown := req.Method == hostapi.MethodHostShutdown
	if isShutdown {
		c.srv.shutdownRPCs.Add(1)
		defer c.srv.shutdownRPCs.Add(-1)
	}
	resp, subs := c.dispatch(req)
	if err := c.replyValue(resp); err != nil {
		return
	}
	for _, id := range subs {
		c.startDrain(id)
	}
	if isShutdown {
		// The client is waiting for this reply before it reports the host gone.
		_ = c.flush()
	}
}

// dispatch turns one authenticated request into its response and the
// subscription ids it created. Callers never pass it a notification: a client
// notification is ignored without a response (§4.1).
func (c *conn) dispatch(req hostapi.Request) (hostapi.Response, []string) {
	if c.srv.down.Load() {
		return hostapi.ErrorResponse(req.ID, hostapi.NewError(hostapi.ErrCodeClosed, "host is shutting down")), nil
	}
	if !c.isAuthed() {
		return hostapi.ErrorResponse(req.ID, unauthorizedError()), nil
	}
	lease := c.lease()
	// The request context is deliberately not tied to the connection: a
	// disconnect must not cancel work that belongs to the session (§6.1). The
	// manager cancels operations on session.close and host.shutdown.
	res, err := c.srv.mgr.Call(context.Background(), lease, req.Method, req.Params)
	if err != nil {
		return hostapi.ErrorResponse(req.ID, hostapi.ToWireError(err)), nil
	}
	raw, merr := json.Marshal(res)
	if merr != nil {
		diag.Diagf("host: marshal %s result: %v", req.Method, merr)
		return hostapi.ErrorResponse(req.ID, hostapi.NewError(hostapi.CodeInternal, hostapi.GenericInternalMessage)), nil
	}
	return hostapi.SuccessResponse(req.ID, raw), subscriptionsOf(res)
}

// handleHello runs the handshake (§4.2). It is the only request allowed before
// authentication, must be sent standalone, and closes the connection when it
// fails so a half-compatible or brute-forcing client cannot keep talking.
func (c *conn) handleHello(req hostapi.Request) bool {
	if req.IsNotification() {
		// A client notification is ignored without a response (§4.1); a hello
		// without an id cannot be answered, so the connection simply stays
		// unauthenticated.
		return false
	}
	var params hostapi.WireHelloParams
	if len(bytes.TrimSpace(req.Params)) > 0 {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			_ = c.reply(req.ID, nil, hostapi.NewError(hostapi.CodeInvalidParams, "invalid hello params"))
			return false
		}
	}
	// A missing version decodes as 0 and lands here with the rest of the
	// unsupported versions: 1012 and close (§4.2).
	if werr := hostapi.CheckProtocolVersion(params.Version); werr != nil {
		return c.failAndClose(req.ID, werr)
	}
	if !helloTokenValid(c.srv.token, params.Token) {
		return c.failAndClose(req.ID, unauthorizedError())
	}

	c.mu.Lock()
	if c.principal == nil {
		c.principal = c.srv.mgr.NewLocalPrincipal(c.id)
	}
	principal, previous := c.principal, c.leaseID
	c.mu.Unlock()

	res, err := c.srv.mgr.Hello(principal, params)
	if err != nil {
		return c.failAndClose(req.ID, hostapi.ToWireError(err))
	}
	c.mu.Lock()
	c.authed = true
	c.leaseID = res.LeaseID
	c.mu.Unlock()
	if previous != "" && previous != res.LeaseID {
		// A second hello that minted a new lease abandons the old one; releasing
		// it here keeps its sessions ownerless now instead of after their TTL.
		c.srv.mgr.ReleaseLease(previous)
	}
	if err := c.replyValue(hostapi.SuccessResponse(req.ID, mustJSON(res))); err != nil {
		return true
	}
	return false
}

// failAndClose writes the error a hello failed with and closes the connection.
// The reply is flushed first so the client sees the reason instead of a bare
// EOF (§5.1).
func (c *conn) failAndClose(id json.RawMessage, werr *hostapi.WireError) bool {
	if err := c.reply(id, nil, werr); err == nil {
		_ = c.flush()
	}
	return true
}

// ---------- outbound ----------

// writeLoop is the connection's only writer. It writes frames in queue order and
// closes the connection when one write fails or exceeds the write grace.
func (c *conn) writeLoop() {
	defer c.srv.tasks.done()
	defer c.close()
	for {
		select {
		case f := <-c.out:
			err := c.writeFrame(f.line)
			if f.ack != nil {
				f.ack <- err
			}
			if err != nil {
				if !errors.Is(err, net.ErrClosed) && !c.closed() {
					diag.Diagf("host: write %s: %v", c.id, err)
				}
				return
			}
		case <-c.done:
			return
		}
	}
}

// writeFrame writes one complete line with a write deadline, so a client that
// stopped reading cannot hold the writer (and its bounded queue) forever.
func (c *conn) writeFrame(line []byte) error {
	if err := c.nc.SetWriteDeadline(time.Now().Add(c.srv.cfg.WriteGrace)); err != nil {
		return err
	}
	_, err := c.nc.Write(line)
	return err
}

// send queues one line (with its trailing newline) and returns once the writer
// has room for it, not once it is on the wire.
func (c *conn) send(line []byte) error {
	select {
	case c.out <- outFrame{line: line}:
		return nil
	case <-c.done:
		return errConnClosed
	}
}

// notify queues one line without blocking. It is used for control frames that
// must not wait on a slow client (the shutdown broadcast); the line is dropped
// when the queue is full, which means the client is not reading anyway and its
// connection is about to be closed.
func (c *conn) notify(line []byte) error {
	select {
	case c.out <- outFrame{line: line}:
		return nil
	case <-c.done:
		return errConnClosed
	default:
		return errQueueFull
	}
}

// flush waits until everything queued before it has been written.
func (c *conn) flush() error {
	ack := make(chan error, 1)
	select {
	case c.out <- outFrame{ack: ack}:
	case <-c.done:
		return errConnClosed
	}
	select {
	case err := <-ack:
		return err
	case <-c.done:
		return errConnClosed
	}
}

// nullID is the id of a response to a message whose id could not be recovered
// (parse error, oversized frame). JSON-RPC requires `"id": null` there.
var nullID = json.RawMessage("null")

// sendValue marshals v and queues it as one line. The write is best-effort: a
// connection that closed while the frame was queued has nowhere to send it, and
// that is not a failure worth a diagnostic. Any other send error is.
func (c *conn) sendValue(v any) {
	line, err := marshalLine(v)
	if err != nil {
		diag.Diagf("host: marshal outbound frame: %v", err)
		return
	}
	if err := c.send(line); err != nil && !errors.Is(err, errConnClosed) {
		diag.Diagf("host: send %s: %v", c.id, err)
	}
}

// replyValue queues an already-built response.
func (c *conn) replyValue(resp hostapi.Response) error {
	line, err := marshalLine(resp)
	if err != nil {
		diag.Diagf("host: marshal response: %v", err)
		return err
	}
	return c.send(line)
}

// reply builds and queues a response: exactly one of result and werr is used.
func (c *conn) reply(id json.RawMessage, result any, werr *hostapi.WireError) error {
	var resp hostapi.Response
	if werr != nil {
		resp = hostapi.ErrorResponse(id, werr)
	} else {
		raw, err := json.Marshal(result)
		if err != nil {
			diag.Diagf("host: marshal result: %v", err)
			resp = hostapi.ErrorResponse(id, hostapi.NewError(hostapi.CodeInternal, hostapi.GenericInternalMessage))
		} else {
			resp = hostapi.SuccessResponse(id, raw)
		}
	}
	return c.replyValue(resp)
}

// marshalLine encodes one message as a single NDJSON line: JSON escapes any
// newline inside a string, so appending one terminator is all the framing there
// is (§5.1).
func marshalLine(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// mustJSON marshals a value that cannot fail (a wire DTO with concrete fields).
func mustJSON(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("null")
	}
	return raw
}

// shutdownFrame builds the server.shutdown notification the transport sends to
// connections that have no subscription to deliver it through.
func shutdownFrame(reason string) []byte {
	ev := hostapi.WireEvent{
		Type: hostapi.EventTypeServerShutdown,
		Data: mustJSON(hostapi.WireServerShutdownData{Reason: reason}),
	}
	line, err := marshalLine(hostapi.NewNotification(hostapi.MethodEvent, mustJSON(ev)))
	if err != nil {
		return nil
	}
	return line
}

// ---------- subscriptions ----------

// subscriptionsOf returns the subscription ids a successful result handed the
// client. session.create and session.resume are the only methods that mint one;
// everything else returns nil.
func subscriptionsOf(res any) []string {
	var id string
	switch v := res.(type) {
	case hostapi.WireCreateResult:
		id = v.SubscriptionID
	case *hostapi.WireCreateResult:
		if v != nil {
			id = v.SubscriptionID
		}
	case hostapi.WireResumeResult:
		id = v.SubscriptionID
	case *hostapi.WireResumeResult:
		if v != nil {
			id = v.SubscriptionID
		}
	}
	if id == "" {
		return nil
	}
	return []string{id}
}

// startDrain subscribes to one subscription's frames and queues them on this
// connection until the subscription ends (overflow, detach, close) or the
// connection goes away. Each subscription has exactly one drainer, so a client
// cannot make the host spawn goroutines by repeating a resume.
func (c *conn) startDrain(subID string) {
	sub, ok := c.srv.mgr.Subscription(subID)
	if !ok {
		return
	}
	ctx, ok := c.beginDrain(subID)
	if !ok {
		return
	}
	c.srv.tasks.add()
	go func() {
		defer c.srv.tasks.done()
		defer c.endDrain(subID)
		for {
			f, err := sub.Next(ctx)
			if err != nil {
				// ErrSubscriptionEnded (removed, overflowed, replaced) or a
				// cancelled context: nothing more will arrive for this one.
				return
			}
			line, ok := encodeFrame(f)
			if !ok {
				continue
			}
			if err := c.send(line); err != nil {
				return
			}
		}
	}()
}

// encodeFrame turns one manager out frame into its NDJSON line: an event
// notification (method "event") or a server reverse request.
func encodeFrame(f hostmanager.OutFrame) ([]byte, bool) {
	switch {
	case f.Event != nil:
		line, err := marshalLine(hostapi.NewNotification(hostapi.MethodEvent, mustJSON(f.Event)))
		return line, err == nil
	case f.Request != nil:
		line, err := marshalLine(f.Request)
		return line, err == nil
	default:
		return nil, false
	}
}

// beginDrain registers the drainer's context and reports whether this
// subscription is not already being drained by this connection.
func (c *conn) beginDrain(subID string) (context.Context, bool) {
	ctx, cancel := context.WithCancel(context.Background())
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.drains[subID]; ok {
		cancel()
		return nil, false
	}
	c.drains[subID] = cancel
	return ctx, true
}

// endDrain forgets one drainer and cancels its context.
func (c *conn) endDrain(subID string) {
	c.mu.Lock()
	cancel := c.drains[subID]
	delete(c.drains, subID)
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// drainCount reports how many subscriptions this connection is draining.
func (c *conn) drainCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.drains)
}

// cancelDrains stops every drainer; their subscriptions are released by the
// lease release that follows.
func (c *conn) cancelDrains() {
	c.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(c.drains))
	for id, cancel := range c.drains {
		cancels = append(cancels, cancel)
		delete(c.drains, id)
	}
	c.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// ---------- lifecycle ----------

// isAuthed reports whether this connection completed a hello.
func (c *conn) isAuthed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.authed
}

// lease returns the lease this connection is bound to, or "" before hello.
func (c *conn) lease() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.leaseID
}

// closed reports whether the connection is being torn down.
func (c *conn) closed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// close tears the connection down exactly once: it wakes every blocked helper,
// stops the drainers, closes the socket and releases the lease. The release does
// not cancel a running turn — the session becomes ownerless and keeps going
// (§6.1) — and is idempotent, so a disconnect after a client.detach or after
// another connection took over the session is harmless.
func (c *conn) close() {
	c.closeOnce.Do(func() {
		close(c.done)
		c.cancelDrains()
		if c.nc != nil {
			_ = c.nc.Close()
		}
		if lease := c.lease(); lease != "" {
			c.srv.mgr.ReleaseLease(lease)
		}
		c.srv.unregisterConn(c)
	})
}

// recoverRequest keeps one panicking handler from taking the host down with it:
// the client gets an internal error and the connection stays usable.
func (c *conn) recoverRequest(id json.RawMessage) {
	r := recover()
	if r == nil {
		return
	}
	diag.Diagf("host: handler panic: %v", r)
	_ = c.reply(id, nil, hostapi.NewError(hostapi.CodeInternal, hostapi.GenericInternalMessage))
}

// unauthorizedError is the single answer for every pre-hello request (§4.1).
func unauthorizedError() *hostapi.WireError {
	return hostapi.NewError(hostapi.ErrCodeUnauthorized, "unauthorized: a hello with the host token is required first")
}

// randomID returns a short random hex string for connection ids.
func randomID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf[:])
}

// readLine reads one newline-terminated line of at most max bytes (plus its
// terminator). tooLong reports that the line exceeded the cap: the rest of it is
// left unread and the caller closes the connection, so a hostile client cannot
// make the host buffer a line of unbounded size.
func readLine(br *bufio.Reader, max int) (line []byte, tooLong bool, err error) {
	var buf []byte
	for {
		chunk, rerr := br.ReadSlice('\n')
		if len(buf)+len(chunk) > max+1 {
			return nil, true, nil
		}
		buf = append(buf, chunk...)
		switch rerr {
		case nil:
			return bytes.TrimRight(buf, "\r\n"), false, nil
		case bufio.ErrBufferFull:
			continue
		default:
			if len(buf) > 0 && errors.Is(rerr, io.EOF) {
				// A final line without a terminator is still a message; the
				// connection closes right after it.
				return bytes.TrimRight(buf, "\r\n"), false, nil
			}
			return nil, false, rerr
		}
	}
}
