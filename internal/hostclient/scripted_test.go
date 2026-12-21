// This file is the scripted host double the client contract tests drive. It is
// a hand-written v2 host on a real endpoint (hostpath.Listen/Dial) whose every
// answer is supplied by the test: the handshake, each method, the reverse
// requests it sends and the frames it pushes.
//
// It exists beside fakeHost in client_test.go rather than replacing it: fakeHost
// pins the ordinary happy path of the existing tests, while a test that has to
// make the host misbehave — answer hello with a v1 payload, answer out of order,
// stall a response, ask a reverse request nobody registered — needs per-method
// scripts and a record of every raw line the client wrote.
package hostclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostpath"
)

// receivedFrame is one client → host frame the scripted host decoded, together
// with the raw line it arrived on.
type receivedFrame struct {
	Conn *scriptedConn
	F    frame
	Raw  string
}

// scriptedHost is a v2 host whose behaviour every test scripts.
type scriptedHost struct {
	t  *testing.T
	ln net.Listener

	mu        sync.Mutex
	conns     []*scriptedConn
	received  []receivedFrame
	connCount int

	// hello, when set, answers the hello request instead of the default v2
	// handshake. It is called on the connection's read goroutine, so it may
	// write anything it likes — including nothing, to stall the handshake.
	hello func(c *scriptedConn, f frame)
	// methods maps a method name to its handler. A method with no handler
	// answers -32601 (method not found), exactly like a host that never had it.
	methods map[string]func(c *scriptedConn, f frame)

	wg sync.WaitGroup
}

// newScriptedHost starts a scripted host on a fresh state dir holding the fake
// token, and returns it with that dir.
func newScriptedHost(t *testing.T) (*scriptedHost, string) {
	t.Helper()
	dir := t.TempDir()
	if err := hostpath.WriteFileAtomic(hostpath.TokenPath(dir), []byte(fakeToken+"\n"), 0o600); err != nil {
		t.Fatalf("write token: %v", err)
	}
	ln, err := hostpath.Listen(hostpath.SocketPath(dir))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	h := &scriptedHost{t: t, ln: ln, methods: map[string]func(c *scriptedConn, f frame){}}
	h.wg.Add(1)
	go h.accept()
	t.Cleanup(func() {
		_ = ln.Close()
		h.mu.Lock()
		for _, c := range h.conns {
			c.close()
		}
		h.mu.Unlock()
		h.wg.Wait()
	})
	return h, dir
}

// on registers the handler for one client method.
func (h *scriptedHost) on(method string, fn func(c *scriptedConn, f frame)) {
	h.mu.Lock()
	h.methods[method] = fn
	h.mu.Unlock()
}

// wedges registers a method that accepts the request and never answers it: the
// host equivalent of a wedged call.
func (h *scriptedHost) wedges(method string) {
	h.on(method, func(c *scriptedConn, f frame) {})
}

// onHello installs the handshake answer.
func (h *scriptedHost) onHello(fn func(c *scriptedConn, f frame)) {
	h.mu.Lock()
	h.hello = fn
	h.mu.Unlock()
}

func (h *scriptedHost) accept() {
	defer h.wg.Done()
	for {
		nc, err := h.ln.Accept()
		if err != nil {
			return
		}
		c := &scriptedConn{
			h:           h,
			nc:          nc,
			responses:   make(chan frame, 8),
			closedCh:    make(chan struct{}),
			serverWrite: make(chan struct{}, 1),
		}
		h.mu.Lock()
		h.conns = append(h.conns, c)
		h.connCount++
		h.mu.Unlock()
		h.wg.Add(2)
		go c.readLoop()
		go c.writeLoop()
	}
}

// connsSnapshot returns the connections accepted so far.
func (h *scriptedHost) connsSnapshot() []*scriptedConn {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]*scriptedConn(nil), h.conns...)
}

// firstConn waits for the first connection to arrive.
func (h *scriptedHost) firstConn() *scriptedConn {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if cs := h.connsSnapshot(); len(cs) > 0 {
			return cs[0]
		}
		if time.Now().After(deadline) {
			h.t.Fatal("the client never connected")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// receivedFrames returns every frame received so far, in arrival order.
func (h *scriptedHost) receivedFrames() []receivedFrame {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]receivedFrame(nil), h.received...)
}

// methodsSeen lists the methods received so far, in arrival order.
func (h *scriptedHost) methodsSeen() []string {
	out := []string{}
	for _, r := range h.receivedFrames() {
		out = append(out, r.F.Method)
	}
	return out
}

// waitForFrames waits until n frames were received.
func (h *scriptedHost) waitForFrames(n int) []receivedFrame {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		got := h.receivedFrames()
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("host received %d frames, want at least %d (%v)", len(got), n, h.methodsSeen())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// waitForMethod waits until the host received a frame with the given method.
func (h *scriptedHost) waitForMethod(method string) receivedFrame {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		for _, r := range h.receivedFrames() {
			if r.F.Method == method {
				return r
			}
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("host never received %q (saw %v)", method, h.methodsSeen())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// acceptCount reports how many connections the host has accepted.
func (h *scriptedHost) acceptCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.connCount
}

// scriptedConn is one client connection to the scripted host. Every write goes
// through a single writer goroutine, so a test can queue frames from any
// goroutine without interleaving bytes on the wire.
type scriptedConn struct {
	h    *scriptedHost
	nc   net.Conn
	br   *bufio.Reader
	once sync.Once

	outMu       sync.Mutex
	outQueue    [][]byte
	closeAfter  bool // flush what is queued, then hang up
	serverWrite chan struct{}
	closedCh    chan struct{}
	closed      bool

	// responses carries the client's answers to server-initiated requests.
	responses chan frame
}

// readLoop decodes client frames and dispatches them to the scripted handlers.
func (c *scriptedConn) readLoop() {
	defer c.h.wg.Done()
	c.br = bufio.NewReaderSize(c.nc, 1<<20)
	for {
		line, err := c.br.ReadString('\n')
		if err != nil {
			c.close()
			return
		}
		raw := strings.TrimSpace(line)
		if raw == "" {
			continue
		}
		var f frame
		if derr := json.Unmarshal([]byte(raw), &f); derr != nil {
			if !strings.HasPrefix(raw, "[") {
				c.h.t.Errorf("scripted host: decode %q: %v", raw, derr)
				return
			}
			// A request batch (§4.1): one array line of request objects. Each
			// item is recorded and dispatched through the same handlers as a
			// standalone request; a handler answers per item as it likes.
			var batch []frame
			if berr := json.Unmarshal([]byte(raw), &batch); berr != nil {
				c.h.t.Errorf("scripted host: decode batch %q: %v", raw, berr)
				return
			}
			for _, item := range batch {
				c.record(item, raw)
				c.dispatch(item)
			}
			continue
		}
		c.record(f, raw)
		c.dispatch(f)
	}
}

// record logs one decoded client frame. A batch's items share one raw line.
func (c *scriptedConn) record(f frame, raw string) {
	c.h.mu.Lock()
	c.h.received = append(c.h.received, receivedFrame{Conn: c, F: f, Raw: raw})
	c.h.mu.Unlock()
}

// dispatch routes one decoded client frame to the scripted handlers.
func (c *scriptedConn) dispatch(f frame) {
	c.h.mu.Lock()
	helloFn := c.h.hello
	handler := c.h.methods[f.Method]
	c.h.mu.Unlock()
	switch {
	case f.Method == "" && len(f.ID) > 0 && (len(f.Result) > 0 || f.Error != nil):
		// The client's answer to a server-initiated request.
		select {
		case c.responses <- f:
		default:
		}
	case f.Method == hostapi.MethodHello && helloFn != nil:
		helloFn(c, f)
	case handler != nil:
		handler(c, f)
	case f.Method == hostapi.MethodHello:
		c.defaultHello(f)
	case f.Method != "":
		c.respondError(f.ID, hostapi.NewError(hostapi.CodeMethodNotFound, "scripted host has no "+f.Method))
	}
}

// writeLoop serializes every frame the host sends on this connection.
func (c *scriptedConn) writeLoop() {
	defer c.h.wg.Done()
	for {
		select {
		case <-c.closedCh:
			return
		case <-c.serverWrite:
			c.flushOut()
			c.outMu.Lock()
			hangUp := c.closeAfter && len(c.outQueue) == 0
			c.outMu.Unlock()
			if hangUp {
				c.close()
				return
			}
		}
	}
}

// closeAfterFlush answers and hangs up in one breath: everything queued so far
// is written, then the connection is closed (an unauthorized hello does this).
func (c *scriptedConn) closeAfterFlush() {
	c.outMu.Lock()
	if c.closed {
		c.outMu.Unlock()
		return
	}
	c.closeAfter = true
	c.outMu.Unlock()
	select {
	case c.serverWrite <- struct{}{}:
	default:
	}
}

// flushOut writes everything queued since the last flush.
func (c *scriptedConn) flushOut() {
	for {
		c.outMu.Lock()
		if len(c.outQueue) == 0 {
			c.outMu.Unlock()
			return
		}
		line := c.outQueue[0]
		c.outQueue = c.outQueue[1:]
		c.outMu.Unlock()
		if _, err := c.nc.Write(line); err != nil {
			c.close()
			return
		}
	}
}

// writeRaw queues one raw line (a trailing newline is added). A write after the
// connection closed is dropped, exactly like a socket write to a gone peer.
func (c *scriptedConn) writeRaw(line string) {
	c.outMu.Lock()
	if c.closed {
		c.outMu.Unlock()
		return
	}
	c.outQueue = append(c.outQueue, []byte(line+"\n"))
	c.outMu.Unlock()
	select {
	case c.serverWrite <- struct{}{}:
	default:
	}
}

// writeJSON queues one JSON message.
func (c *scriptedConn) writeJSON(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		c.h.t.Fatalf("scripted host marshal: %v", err)
	}
	c.writeRaw(string(data))
}

// respond queues a success response echoing f's id.
func (c *scriptedConn) respond(f frame, result any) {
	data, err := json.Marshal(result)
	if err != nil {
		c.h.t.Fatalf("scripted host marshal result: %v", err)
	}
	c.writeJSON(hostapi.SuccessResponse(f.ID, data))
}

// respondRaw queues a success response with a pre-encoded result payload.
func (c *scriptedConn) respondRaw(f frame, result json.RawMessage) {
	c.writeJSON(hostapi.SuccessResponse(f.ID, result))
}

// respondError queues an error response echoing f's id.
func (c *scriptedConn) respondError(id json.RawMessage, werr *hostapi.WireError) {
	c.writeJSON(hostapi.ErrorResponse(id, werr))
}

// notify queues one `method:"event"` notification.
func (c *scriptedConn) pushEvent(ev hostapi.WireEvent) {
	params, err := json.Marshal(ev)
	if err != nil {
		c.h.t.Fatalf("scripted host marshal event: %v", err)
	}
	c.writeJSON(map[string]any{
		"jsonrpc": hostapi.JSONRPCVersion,
		"method":  hostapi.MethodEvent,
		"params":  json.RawMessage(params),
	})
}

// notify queues an arbitrary notification.
func (c *scriptedConn) notify(method string, params any) {
	c.writeJSON(hostapi.NewNotification(method, mustMarshal(c.h.t, params)))
}

// serverRequest queues a server → client reverse request with a raw id, so a
// test can also use a numeric id to prove the client echoes it verbatim.
func (c *scriptedConn) serverRequest(rawID json.RawMessage, method string, params any) {
	c.writeJSON(map[string]any{
		"jsonrpc": hostapi.JSONRPCVersion,
		"id":      rawID,
		"method":  method,
		"params":  json.RawMessage(mustMarshal(c.h.t, params)),
	})
}

// awaitResponse waits for the client's response to one server request.
func (c *scriptedConn) awaitResponse(timeout time.Duration) (frame, bool) {
	select {
	case f := <-c.responses:
		return f, true
	case <-time.After(timeout):
		return frame{}, false
	}
}

// defaultHello answers the v2 handshake with the default fixture payload.
func (c *scriptedConn) defaultHello(f frame) {
	c.respond(f, hostapi.WireHelloResult{
		Version:      hostapi.Version,
		MinVersion:   hostapi.MinVersion,
		PID:          4242,
		Build:        "scripted",
		StartedAt:    time.Unix(1700000000, 0).UTC(),
		LeaseID:      "l-1",
		LeaseTTLMs:   60000,
		Capabilities: hostapi.FixedCapabilities,
		Limits:       hostapi.DefaultLimits(),
		Transport:    "socket",
	})
}

// close tears the connection down exactly once.
func (c *scriptedConn) close() {
	c.once.Do(func() {
		c.outMu.Lock()
		c.closed = true
		c.outMu.Unlock()
		close(c.closedCh)
		_ = c.nc.Close()
	})
}

// waitClosed waits until the connection was closed (by either side).
func (c *scriptedConn) waitClosed(timeout time.Duration) bool {
	select {
	case <-c.closedCh:
		return true
	case <-time.After(timeout):
		return false
	}
}

// connectScripted connects a client to the scripted host and closes it on
// cleanup.
func connectScripted(t *testing.T, dir string) *Client {
	t.Helper()
	c, err := Connect(Options{Dir: dir, Client: "test/1", Token: fakeToken, CallTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// unmarshalRaw decodes a raw JSON payload into out, treating an absent payload
// as a no-op (params are optional on several methods).
func unmarshalRaw(raw json.RawMessage, out any) error {
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// isTimeout reports whether err is a deadline error (used by the timeout tests).
func isTimeout(err error) bool {
	if err == nil {
		return false
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return errors.Is(err, context.DeadlineExceeded)
}
