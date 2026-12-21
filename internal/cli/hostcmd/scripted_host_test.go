// This file tests `pigo attach`'s recovery paths against a scripted v2 socket
// host (spec-host-standard-interface §4.4, §4.6, §6.3, §7.1): a hand-written
// host on a real endpoint whose every answer the test supplies, so a scenario
// that production no longer reaches on its own — an ERR_LEASE_EXPIRED (1018)
// answer to session.prompt or session.resume, a stale done for another run, a
// session.closed with a terminal reason, a delta arriving while a permission
// question is on screen — stays covered without changing production to make it
// reachable.
package hostcmd

import (
	"bufio"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
	"github.com/roberChen/pigo/internal/hostpath"
)

// scriptedFrame is one request the client wrote to the scripted host.
type scriptedFrame struct {
	ID     json.RawMessage
	Method string
	Params json.RawMessage
}

// scriptedHost is a scripted v2 host on a real local endpoint. Every request is
// appended to frames and handed to the handler the test installed for its
// method; hello has a default v2 answer the test may replace.
type scriptedHost struct {
	t  *testing.T
	ln net.Listener

	mu      sync.Mutex
	conns   []*scriptedConn
	frames  []scriptedFrame
	methods map[string]func(c *scriptedConn, f scriptedFrame)
	hello   func(c *scriptedConn, f scriptedFrame)
	closed  bool
	wg      sync.WaitGroup
}

// startScriptedHost starts a scripted host on a fresh state directory holding
// its token file.
func startScriptedHost(t *testing.T) (*scriptedHost, string) {
	t.Helper()
	dir := t.TempDir()
	if err := hostpath.WriteFileAtomic(hostpath.TokenPath(dir), []byte("scripted-token\n"), 0o600); err != nil {
		t.Fatalf("write token: %v", err)
	}
	ln, err := hostpath.Listen(hostpath.SocketPath(dir))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	h := &scriptedHost{t: t, ln: ln, methods: map[string]func(c *scriptedConn, f scriptedFrame){}}
	h.wg.Add(1)
	go h.accept()
	t.Cleanup(func() {
		h.mu.Lock()
		h.closed = true
		conns := append([]*scriptedConn(nil), h.conns...)
		h.mu.Unlock()
		_ = ln.Close()
		for _, c := range conns {
			c.close()
		}
		h.wg.Wait()
	})
	return h, dir
}

// on installs the handler for a client method.
func (h *scriptedHost) on(method string, fn func(c *scriptedConn, f scriptedFrame)) {
	h.mu.Lock()
	h.methods[method] = fn
	h.mu.Unlock()
}

// onHello replaces the default v2 handshake.
func (h *scriptedHost) onHello(fn func(c *scriptedConn, f scriptedFrame)) {
	h.mu.Lock()
	h.hello = fn
	h.mu.Unlock()
}

// methodsSeen lists the methods the client sent so far, in arrival order.
func (h *scriptedHost) methodsSeen() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0, len(h.frames))
	for _, f := range h.frames {
		out = append(out, f.Method)
	}
	return out
}

// waitForMethod blocks until a request with the given method arrived.
func (h *scriptedHost) waitForMethod(method string) {
	h.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		for _, m := range h.methodsSeen() {
			if m == method {
				return
			}
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("scripted host never received %q (saw %v)", method, h.methodsSeen())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// firstConn waits for the first client connection.
func (h *scriptedHost) firstConn() *scriptedConn {
	h.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		h.mu.Lock()
		if len(h.conns) > 0 {
			c := h.conns[0]
			h.mu.Unlock()
			return c
		}
		h.mu.Unlock()
		if time.Now().After(deadline) {
			h.t.Fatal("the client never connected to the scripted host")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (h *scriptedHost) accept() {
	defer h.wg.Done()
	for {
		nc, err := h.ln.Accept()
		if err != nil {
			return
		}
		c := &scriptedConn{t: h.t, h: h, nc: nc}
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			_ = nc.Close()
			return
		}
		h.conns = append(h.conns, c)
		h.mu.Unlock()
		h.wg.Add(1)
		go c.readLoop()
	}
}

// scriptedConn is one client connection. Every write is serialized so a test
// goroutine can push an event while the read goroutine answers a request.
type scriptedConn struct {
	t  *testing.T
	h  *scriptedHost
	nc net.Conn

	writeMu sync.Mutex
	closed  bool
}

func (c *scriptedConn) readLoop() {
	defer c.h.wg.Done()
	defer c.close()
	br := bufio.NewReaderSize(c.nc, 1<<20)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		raw := strings.TrimSpace(line)
		if raw == "" {
			continue
		}
		var f scriptedFrame
		if derr := json.Unmarshal([]byte(raw), &f); derr != nil {
			c.t.Errorf("scripted host: decode %q: %v", raw, derr)
			return
		}
		if f.Method == "" {
			// A client answer to a reverse request: tests await it explicitly.
			continue
		}
		c.h.mu.Lock()
		c.h.frames = append(c.h.frames, f)
		helloFn := c.h.hello
		handler := c.h.methods[f.Method]
		c.h.mu.Unlock()
		switch {
		case f.Method == hostapi.MethodHello && helloFn != nil:
			helloFn(c, f)
		case handler != nil:
			handler(c, f)
		case f.Method == hostapi.MethodHello:
			c.defaultHello(f)
		default:
			c.respondError(f.ID, hostapi.NewError(hostapi.CodeMethodNotFound, "scripted host has no "+f.Method))
		}
	}
}

// writeRaw writes one NDJSON line.
func (c *scriptedConn) writeRaw(line string) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed {
		return
	}
	_ = c.nc.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, _ = c.nc.Write([]byte(line + "\n"))
}

// writeJSON writes one JSON message.
func (c *scriptedConn) writeJSON(v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		c.t.Fatalf("scripted host marshal: %v", err)
	}
	c.writeRaw(string(raw))
}

// respond answers f with result.
func (c *scriptedConn) respond(f scriptedFrame, result any) {
	data, err := json.Marshal(result)
	if err != nil {
		c.t.Fatalf("scripted host marshal result: %v", err)
	}
	c.writeJSON(hostapi.SuccessResponse(f.ID, data))
}

// respondError answers f with werr.
func (c *scriptedConn) respondError(id json.RawMessage, werr *hostapi.WireError) {
	c.writeJSON(hostapi.ErrorResponse(id, werr))
}

// pushEvent sends one `method:"event"` notification.
func (c *scriptedConn) pushEvent(ev hostapi.WireEvent) {
	params, err := json.Marshal(ev)
	if err != nil {
		c.t.Fatalf("scripted host marshal event: %v", err)
	}
	c.writeJSON(map[string]any{
		"jsonrpc": hostapi.JSONRPCVersion,
		"method":  hostapi.MethodEvent,
		"params":  json.RawMessage(params),
	})
}

// serverRequest sends a server → client reverse request.
func (c *scriptedConn) serverRequest(id, method string, params any) {
	data, err := json.Marshal(params)
	if err != nil {
		c.t.Fatalf("scripted host marshal params: %v", err)
	}
	c.writeJSON(map[string]any{
		"jsonrpc": hostapi.JSONRPCVersion,
		"id":      id,
		"method":  method,
		"params":  json.RawMessage(data),
	})
}

// defaultHello answers the v2 handshake.
func (c *scriptedConn) defaultHello(f scriptedFrame) {
	c.respond(f, hostapi.WireHelloResult{
		Version:      hostapi.Version,
		MinVersion:   hostapi.MinVersion,
		PID:          4242,
		Build:        "scripted",
		StartedAt:    time.Unix(1700000000, 0).UTC(),
		LeaseID:      "l-scripted-1",
		LeaseTTLMs:   60000,
		Capabilities: hostapi.FixedCapabilities,
		Limits:       hostapi.DefaultLimits(),
		Transport:    "socket",
	})
}

// close tears the connection down once.
func (c *scriptedConn) close() {
	c.writeMu.Lock()
	if c.closed {
		c.writeMu.Unlock()
		return
	}
	c.closed = true
	c.writeMu.Unlock()
	_ = c.nc.Close()
}

// scriptedState is an idle wire state for a session, the shape resume/state
// answers carry.
func scriptedState(sessionID, cwd string) hostapi.WireState {
	return hostapi.WireState{
		Snapshot: hostapi.WireSnapshot{
			Rev: 1,
			Session: hostapi.WireSessionInfo{
				ID:        sessionID,
				Cwd:       cwd,
				CreatedAt: time.Unix(1700000000, 0).UTC(),
				UpdatedAt: time.Unix(1700000001, 0).UTC(),
			},
			Model:          hostapi.WireModelInfo{ID: "scripted-model", Provider: "fake"},
			InputQueueable: true,
			Operation:      "idle",
		},
		Rev: 1,
	}
}

// scriptedResume builds an owner, subscribed, idle resume result with no history.
func scriptedResume(sessionID, cwd, role string) hostapi.WireResumeResult {
	complete := true
	empty := hostapi.WireMessageList{}
	return hostapi.WireResumeResult{
		Role:            role,
		State:           scriptedState(sessionID, cwd),
		Epoch:           "e-scripted-1",
		SubscriptionID:  "sub-scripted-1",
		History:         &empty,
		HistoryComplete: &complete,
		Replay:          []hostapi.WireEvent{},
	}
}

// connectScriptedHost connects a hostclient to a scripted host and closes it on
// cleanup. The token comes from the host's token file, exactly as production
// attach resolves it.
func connectScriptedHost(t *testing.T, dir, label string) *hostclient.Client {
	t.Helper()
	c, err := hostclient.Connect(hostclient.Options{Dir: dir, Client: label, CallTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("connect scripted host: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}
