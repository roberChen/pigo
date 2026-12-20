// This file implements one client connection: the NDJSON line loop, the hello
// handshake, the per-connection session ownership set, and the serialized
// writer every goroutine that answers a request or pushes an event goes
// through.
//
// Two concurrency rules keep a connection responsive. Each request is handled on
// its own goroutine, so a long prompt never blocks the read loop — otherwise
// `cancel` and `permission.decide` could not arrive while the turn that needs
// them is running. And every write takes conn.writeMu, because responses,
// streamed session events and permission requests are produced by different
// goroutines and must not interleave bytes inside a JSON line.
package hostserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/hostapi/legacy"
)

// conn is one authenticated client connection.
type conn struct {
	srv *Server
	nc  net.Conn

	// writeMu serializes whole JSON lines onto the socket.
	writeMu sync.Mutex

	// mu guards authed, client, owned, detached, watched. It is deliberately
	// separate from writeMu so taking it never blocks behind a slow socket write.
	mu     sync.Mutex
	authed bool
	client string
	owned  map[string]*sessionState
	// detached is set by an explicit client.detach request. Once set, the
	// connection refuses new session work and never claims another session, so
	// the release the detach reply acknowledged cannot be undone by a request
	// that was already in flight on another goroutine.
	detached bool

	// watched are read-only sessions observed after a reconnect. They never
	// authorize prompt, cancel, decide or close. ready is flipped only after the
	// resume response has been written, so replayed events precede live ones.
	watched    map[string]*sessionState
	watchReady map[string]bool
	watchQueue map[string][]hostapi.SessionEvent

	closeOnce sync.Once
	closed    chan struct{}
}

// newConn wraps an accepted socket.
func newConn(srv *Server, nc net.Conn) *conn {
	return &conn{
		srv:        srv,
		nc:         nc,
		owned:      make(map[string]*sessionState),
		watched:    make(map[string]*sessionState),
		watchReady: make(map[string]bool),
		watchQueue: make(map[string][]hostapi.SessionEvent),
		closed:     make(chan struct{}),
	}
}

// serve runs the read loop until the peer disconnects or the server shuts down.
func (c *conn) serve() {
	defer c.close()
	sc := bufio.NewScanner(c.nc)
	sc.Buffer(make([]byte, 0, 64*1024), maxLineBytes)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var env envelope
		if err := json.Unmarshal(line, &env); err != nil {
			c.replyError("", codeParse, "invalid JSON: "+err.Error())
			continue
		}
		// Each request is independent; the loop must keep reading so a second
		// request (cancel, permission.decide, a session.create from a multiplexing
		// UI) is never starved by a long one.
		go c.handle(env)
	}
}

// assemblyContext binds agent assembly to shutdown and the requesting
// connection. A running prompt deliberately uses only runCtx instead.
func (c *conn) assemblyContext() (context.Context, func()) {
	ctx, cancel := context.WithCancel(c.srv.runCtx)
	stop := make(chan struct{})
	go func() {
		select {
		case <-c.closed:
			cancel()
		case <-ctx.Done():
		case <-stop:
		}
	}()
	return ctx, func() {
		close(stop)
		cancel()
	}
}

// handle dispatches one envelope and writes exactly one response.
func (c *conn) handle(env envelope) {
	if env.IsEvent() {
		c.replyError(env.ID, codeInvalidRequest, "clients may not send events")
		return
	}
	if env.ID == "" || env.Method == "" {
		c.replyError(env.ID, codeInvalidRequest, "request needs an id and a method")
		return
	}
	if !c.srv.beginRequest() {
		c.replyError(env.ID, codeUnavailable, "host is shutting down")
		return
	}
	defer c.srv.wg.Done()
	if env.Method != methodHello && !c.isAuthed() {
		c.replyError(env.ID, codeUnauthorized, "send hello with the server token first")
		return
	}
	if env.Method != methodClientDetach && c.isDetached() {
		c.replyError(env.ID, codeUnavailable, "connection has been detached")
		return
	}

	switch env.Method {
	case methodHello:
		c.handleHello(env)
	case methodServerStatus:
		c.handleServerStatus(env)
	case methodServerShutdown:
		c.handleServerShutdown(env)
	case methodSessionCreate:
		c.handleSessionCreate(env)
	case methodSessionList:
		c.handleSessionList(env)
	case methodSessionResume:
		c.handleSessionResume(env)
	case methodSessionClose:
		c.handleSessionClose(env)
	case methodSessionSetModel:
		c.handleSessionSetModel(env)
	case methodPrompt:
		c.handlePrompt(env)
	case methodCancel:
		c.handleCancel(env)
	case methodPermissionDecide:
		c.handlePermissionDecide(env)
	case methodClientDetach:
		c.handleClientDetach(env)
	default:
		c.replyError(env.ID, codeMethodNotFound, "unknown method "+env.Method)
	}
}

// isAuthed reports whether hello has succeeded on this connection.
func (c *conn) isAuthed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.authed
}

// isDetached reports whether an explicit client.detach has released this
// connection's sessions. A detached connection accepts no further work; it only
// answers a repeated detach idempotently until the peer closes the socket.
func (c *conn) isDetached() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.detached
}

// close tears the connection down. It is idempotent because both the read loop
// and a server shutdown may call it.
//
// A turn belongs to the host, so a disconnect only *detaches* its sessions: a
// running turn finishes and persists, and an idle session is closed. During
// shutdown there is no host left to finish anything, so sessions are closed
// outright. Either way the transcript on disk is the reconnect path.
func (c *conn) close() {
	c.closeOnce.Do(func() {
		close(c.closed)
		_ = c.nc.Close()
		shutdown := c.srv.isShuttingDown()
		if shutdown {
			for _, s := range c.snapshotOwned() {
				s.perms.abortAll()
				c.srv.closeSession(s, "server shutdown")
			}
			for _, s := range c.snapshotWatched() {
				c.detachWatch(s)
			}
			return
		}
		c.releaseSessions("client disconnected")
	})
}

// releaseSessions detaches everything this connection owns or watches. Both
// the explicit client.detach handshake and the socket-close path go through
// here, so a client that asked for a synchronous release and then closed its
// socket does not detach its sessions twice (and never touches a session a new
// connection has since adopted).
func (c *conn) releaseSessions(reason string) (detached, watching int) {
	owned, watched := c.takeAttachments()
	for _, s := range owned {
		// A pending permission question can only be answered by this
		// connection. With it gone, fail the requests so the gate denies
		// instead of blocking forever on a channel nobody will write to; the
		// turn would stay "running" and the session could never be resumed.
		s.perms.abortAll()
		c.srv.detachSession(s, c, reason)
	}
	for _, s := range watched {
		c.detachWatch(s)
	}
	return len(owned), len(watched)
}

// takeAttachments atomically drains the owned and watched sets and marks the
// connection detached. Draining under one lock is what makes release
// idempotent and prevents a claim or watch that was already in flight from
// landing after the release (watch and claim both refuse a detached conn).
func (c *conn) takeAttachments() (owned, watched []*sessionState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.detached = true
	owned = make([]*sessionState, 0, len(c.owned))
	for id, s := range c.owned {
		owned = append(owned, s)
		delete(c.owned, id)
	}
	watched = make([]*sessionState, 0, len(c.watched))
	for id, s := range c.watched {
		watched = append(watched, s)
		delete(c.watched, id)
		delete(c.watchReady, id)
		delete(c.watchQueue, id)
	}
	return owned, watched
}

// detachWatch removes c from a session's observer set. It tolerates a stale
// entry (the session may already have dropped this observer).
func (c *conn) detachWatch(s *sessionState) {
	s.mu.Lock()
	delete(s.observers, c)
	s.mu.Unlock()
	// If this was the last observer, an idle orphan can now be reaped.
	c.srv.closeSessionIfUnattached(s, "client disconnected")
}

// snapshotOwned returns a copy of the owned session list so callers can iterate
// without holding c.mu across a close (which takes other locks).
func (c *conn) snapshotOwned() []*sessionState {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*sessionState, 0, len(c.owned))
	for _, s := range c.owned {
		out = append(out, s)
	}
	return out
}

// watch records a read-only session subscription. It reports false when the
// connection has already detached, so an in-flight resume cannot re-register
// an observer the detach just released.
func (c *conn) watch(s *sessionState) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.detached {
		return false
	}
	c.watched[s.id] = s
	c.watchReady[s.id] = false
	c.watchQueue[s.id] = nil
	return true
}

// watchReadyAfterResume releases events that arrived while the resume response
// was being written, preserving replay-then-live ordering.
func (c *conn) watchReadyAfterResume(id string) {
	c.mu.Lock()
	if c.detached {
		c.mu.Unlock()
		return
	}
	c.watchReady[id] = true
	pending := append([]hostapi.SessionEvent(nil), c.watchQueue[id]...)
	c.watchQueue[id] = nil
	c.mu.Unlock()
	for _, ev := range pending {
		_ = c.notify(eventSession, ev)
	}
}

// notifyObserver queues an event until the resume reply is flushed, then sends
// live events in order.
func (c *conn) notifyObserver(ev hostapi.SessionEvent) error {
	c.mu.Lock()
	if _, ok := c.watched[ev.SessionID]; !ok {
		c.mu.Unlock()
		return nil
	}
	if !c.watchReady[ev.SessionID] {
		c.watchQueue[ev.SessionID] = append(c.watchQueue[ev.SessionID], ev)
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()
	return c.notify(eventSession, ev)
}

// unwatch removes a read-only subscription.
func (c *conn) unwatch(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.watched, id)
	delete(c.watchReady, id)
	delete(c.watchQueue, id)
}

// watching reports whether c already observes id.
func (c *conn) watching(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.watched[id]
	return ok
}

// snapshotWatched copies read-only subscriptions for connection teardown.
func (c *conn) snapshotWatched() []*sessionState {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*sessionState, 0, len(c.watched))
	for _, s := range c.watched {
		out = append(out, s)
	}
	return out
}

// owns reports whether this connection owns the session. Ownership, not
// existence, is what authorizes every session-scoped request: two UIs attached
// to one host must not be able to drive each other's turns.
func (c *conn) owns(id string) (*sessionState, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.owned[id]
	return s, ok
}

// claim records ownership of a session. It refuses after the connection has
// detached, so a create/resume that was already assembling when client.detach
// ran cannot re-claim a session the detach reply promised to release.
func (c *conn) claim(s *sessionState) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.detached {
		return false
	}
	c.owned[s.id] = s
	return true
}

// release forgets a session (after close).
func (c *conn) release(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.owned, id)
}

// connWriteGrace prevents a client that stopped reading from blocking event
// delivery forever. A write failure detaches the connection and its sessions.
const connWriteGrace = 2 * time.Second

// writeLine marshals v and writes it as one line. Writes are serialized and
// bounded. A dead or wedged socket makes the write fail and the connection is
// closed, so a slow client cannot pin the host's handlers indefinitely.
func (c *conn) writeLine(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	c.writeMu.Lock()
	_ = c.nc.SetWriteDeadline(time.Now().Add(connWriteGrace))
	_, err = c.nc.Write(data)
	c.writeMu.Unlock()
	if err != nil && !c.isClosed() {
		c.close()
	}
	return err
}

// reply sends a successful result. A nil result is encoded as an empty object so
// the response still satisfies IsResponse.
func (c *conn) reply(id string, result any) {
	if result == nil {
		result = struct{}{}
	}
	raw, err := json.Marshal(result)
	if err != nil {
		c.replyError(id, codeInternal, err.Error())
		return
	}
	_ = c.writeLine(envelope{ID: id, Result: raw})
}

// replyError sends a structured failure for request id.
func (c *conn) replyError(id string, code int, message string) {
	_ = c.writeLine(envelope{ID: id, Error: &protoError{Code: code, Message: message}})
}

// notify pushes a server event. A failed write means the peer is gone; the read
// loop will observe the closed socket and clean up, so the error is only
// returned for tests.
func (c *conn) notify(event string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return c.writeLine(envelope{Event: event, Params: raw})
}

// errConnClosed is returned by helpers that race with a disconnect.
var errConnClosed = errors.New("host: connection closed")

// isClosed reports whether the connection has been torn down.
func (c *conn) isClosed() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

// ensure io is used for the reader docs above (Scanner wraps it).
var _ io.Reader = (*net.TCPConn)(nil)
