// This file tests the client's lifecycle contract (spec-host-standard-interface
// §4.2, §4.6, §5.1, §6.3; TC-SOCK-007, TC-SOCK-009, TC-SOCK-011, TC-SOCK-012):
// Close runs the client.detach handshake when the connection is authenticated and
// bounded, tears the socket down even when the host does not answer, is
// idempotent, never runs against an unauthenticated connection, and leaves the
// negotiated handshake (server info, lease, limits, capabilities, socket) readable
// for the connection's whole life.
package hostclient

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostpath"
)

// TestCloseRunsClientDetachBeforeTearingDown pins §5.1/§6.3: Close asks the host
// to release this lease's sessions (client.detach) and waits for the answer, so
// a client that resumes the session right after cannot race the old owner's
// release.
func TestCloseRunsClientDetachBeforeTearingDown(t *testing.T) {
	h, dir := newScriptedHost(t)
	answered := make(chan struct{}, 1)
	h.on(hostapi.MethodClientDetach, func(c *scriptedConn, f frame) {
		// A short delay makes "waited for the reply" observable.
		time.Sleep(30 * time.Millisecond)
		c.respond(f, hostapi.WireDetachResult{OK: true, Detached: 2, Watching: 1})
		answered <- struct{}{}
	})
	c, err := Connect(Options{Dir: dir, Client: "test/1", Token: fakeToken, CallTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}

	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-answered:
	default:
		t.Fatal("Close returned before the host answered client.detach")
	}
	var detach receivedFrame
	for _, r := range h.receivedFrames() {
		if r.F.Method == hostapi.MethodClientDetach {
			detach = r
		}
	}
	if detach.F.Method == "" {
		t.Fatalf("Close sent no client.detach (saw %v)", h.methodsSeen())
	}
	var p hostapi.WireClientDetachParams
	if err := unmarshalRaw(detach.F.Params, &p); err != nil {
		t.Fatalf("decode client.detach params: %v", err)
	}
	if p.Reason == "" {
		t.Fatalf("client.detach carried no reason: %+v", p)
	}
	// The socket is gone and the connection reports itself closed.
	if !h.connsSnapshot()[0].waitClosed(5 * time.Second) {
		t.Fatal("the socket was left open after Close")
	}
	select {
	case <-c.Done():
	default:
		t.Fatal("Done is not closed after Close")
	}
	if c.ReadErr() == nil {
		t.Fatal("ReadErr is nil after Close")
	}
}

// TestCloseIsIdempotentAndRunsDetachOnce pins Close's idempotency: a second call
// is a no-op, and the host sees exactly one client.detach.
func TestCloseIsIdempotentAndRunsDetachOnce(t *testing.T) {
	h, dir := newScriptedHost(t)
	h.on(hostapi.MethodClientDetach, func(c *scriptedConn, f frame) {
		c.respond(f, hostapi.WireDetachResult{OK: true})
	})
	c := connectScripted(t, dir)
	if err := c.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	n := 0
	for _, r := range h.receivedFrames() {
		if r.F.Method == hostapi.MethodClientDetach {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("host received %d client.detach frames, want exactly 1", n)
	}
}

// TestCloseStillClosesWhenDetachNeverAnswers pins the bounded handshake: a host
// that wedged after the connection was established must not make Close hang —
// the socket close releases the same sessions through the EOF path.
func TestCloseStillClosesWhenDetachNeverAnswers(t *testing.T) {
	h, dir := newScriptedHost(t)
	h.wedges(hostapi.MethodClientDetach)
	c := connectScripted(t, dir)

	start := time.Now()
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("Close waited %v for a wedged client.detach; detachTimeout is 1s", elapsed)
	}
	if !h.connsSnapshot()[0].waitClosed(5 * time.Second) {
		t.Fatal("the socket was left open although detach never answered")
	}
	select {
	case <-c.Done():
	default:
		t.Fatal("Done is not closed after a timed-out detach")
	}
}

// TestFailedConnectSendsNoDetach pins §4.2: a connection that never completed
// the handshake is not authenticated, so the client must not send client.detach
// — the v1 host saw only the hello.
func TestFailedConnectSendsNoDetach(t *testing.T) {
	h, dir := newScriptedHost(t)
	h.onHello(func(c *scriptedConn, f frame) {
		c.respondError(f.ID, hostapi.NewError(hostapi.ErrCodeUnauthorized, "bad token"))
	})
	if _, err := Connect(Options{Dir: dir, Client: "test/1"}); err == nil {
		t.Fatal("Connect succeeded with a bad token")
	}
	time.Sleep(50 * time.Millisecond)
	for _, r := range h.receivedFrames() {
		if r.F.Method == hostapi.MethodClientDetach {
			t.Fatalf("an unauthenticated connection sent client.detach: %v", h.methodsSeen())
		}
	}
	if got := h.methodsSeen(); len(got) != 1 || got[0] != hostapi.MethodHello {
		t.Fatalf("host saw %v, want only the hello", got)
	}
}

// TestDoneAndReadErrFollowTheConnection pins the liveness surface: Done closes
// and ReadErr names the reason when the host hangs up, and both are empty while
// the connection is live.
func TestDoneAndReadErrFollowTheConnection(t *testing.T) {
	h, dir := newScriptedHost(t)
	h.on("test.ping", func(c *scriptedConn, f frame) { c.respond(f, map[string]bool{"ok": true}) })
	c := connectScripted(t, dir)

	select {
	case <-c.Done():
		t.Fatal("Done is closed on a live connection")
	default:
	}
	if err := c.ReadErr(); err != nil {
		t.Fatalf("ReadErr on a live connection = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.Call(ctx, "test.ping", nil); err != nil {
		t.Fatalf("test.ping: %v", err)
	}

	h.connsSnapshot()[0].close()
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Done did not close when the host hung up")
	}
	if err := c.ReadErr(); !errors.Is(err, io.EOF) {
		t.Fatalf("ReadErr = %v, want io.EOF", err)
	}
}

// TestConnectReportsNoHost pins §4.2's "nobody is listening" case: no token file
// and a token with no listener both answer ErrNotRunning naming the directory and
// socket, so `pigo attach` can print a clean error instead of a dial failure.
func TestConnectReportsNoHost(t *testing.T) {
	t.Run("no-token", func(t *testing.T) {
		dir := t.TempDir()
		_, err := Connect(Options{Dir: dir})
		var notRunning ErrNotRunning
		if !errors.As(err, &notRunning) {
			t.Fatalf("Connect error = %v (%T), want ErrNotRunning", err, err)
		}
		if notRunning.Dir != dir || notRunning.Socket != hostpath.SocketPath(dir) {
			t.Fatalf("ErrNotRunning = %+v, want Dir %q and the derived socket", notRunning, dir)
		}
		if !strings.Contains(err.Error(), "no pigo host is running") {
			t.Fatalf("error = %q, want it to say no host is running", err)
		}
	})
	t.Run("token-without-listener", func(t *testing.T) {
		dir := t.TempDir()
		if err := hostpath.WriteFileAtomic(hostpath.TokenPath(dir), []byte("t\n"), 0o600); err != nil {
			t.Fatalf("write token: %v", err)
		}
		_, err := Connect(Options{Dir: dir})
		var notRunning ErrNotRunning
		if !errors.As(err, &notRunning) {
			t.Fatalf("Connect error = %v (%T), want ErrNotRunning", err, err)
		}
	})
	t.Run("explicit-token-skips-the-token-file", func(t *testing.T) {
		dir := t.TempDir()
		_, err := Connect(Options{Dir: dir, Token: "explicit"})
		var notRunning ErrNotRunning
		if !errors.As(err, &notRunning) {
			t.Fatalf("Connect error = %v (%T), want ErrNotRunning", err, err)
		}
	})
}

// TestHandshakeAccessors pins the negotiated handshake the UI reads: server info,
// lease, limits, capabilities (returned as a copy), HasCapability and the socket.
func TestHandshakeAccessors(t *testing.T) {
	h, dir := newScriptedHost(t)
	limits := hostapi.DefaultLimits()
	limits.MaxFrameBytes = 1 << 20
	limits.LeaseTTLMs = 12345
	caps := []string{hostapi.CapEventsSeq, hostapi.CapLease, hostapi.CapSubscription, hostapi.CapObserver}
	h.onHello(func(c *scriptedConn, f frame) {
		c.respond(f, hostapi.WireHelloResult{
			Version: hostapi.Version, MinVersion: hostapi.MinVersion, PID: 9876,
			Build: "test-build", StartedAt: time.Unix(1700000000, 0).UTC(),
			LeaseID: "lease-abc", LeaseTTLMs: limits.LeaseTTLMs,
			Capabilities: caps, Limits: limits, Transport: "socket",
		})
	})
	c := connectScripted(t, dir)

	info := c.ServerInfo()
	if info.PID != 9876 || info.Version != hostapi.Version || info.Build != "test-build" {
		t.Fatalf("ServerInfo = %+v, want the host's handshake", info)
	}
	if c.LeaseID() != "lease-abc" {
		t.Fatalf("LeaseID = %q, want lease-abc", c.LeaseID())
	}
	if got := c.Limits(); got != limits {
		t.Fatalf("Limits = %+v, want %+v", got, limits)
	}
	gotCaps := c.Capabilities()
	if len(gotCaps) != len(caps) {
		t.Fatalf("Capabilities = %v, want %v", gotCaps, caps)
	}
	// The returned slice is a copy: a caller cannot mutate the client's view.
	gotCaps[0] = "mutated"
	if c.Capabilities()[0] != caps[0] {
		t.Fatal("Capabilities returned the client's own slice: a caller mutated the handshake")
	}
	for _, cap := range caps {
		if !c.HasCapability(cap) {
			t.Fatalf("HasCapability(%q) = false, want true", cap)
		}
	}
	if c.HasCapability(hostapi.CapHTTP) {
		t.Fatal("HasCapability(http) = true although the host did not grant it")
	}
	if c.Socket() != hostpath.SocketPath(dir) {
		t.Fatalf("Socket = %q, want %q", c.Socket(), hostpath.SocketPath(dir))
	}
}

// TestRehelloPresentsTheCurrentLeaseAndAdoptsTheNewOne pins §4.2/§4.6: Rehello
// sends the lease this connection holds (so a live lease is renewed, not
// replaced), and when the host mints a fresh one the client adopts its identity
// and capabilities.
func TestRehelloPresentsTheCurrentLeaseAndAdoptsTheNewOne(t *testing.T) {
	h, dir := newScriptedHost(t)
	hellos := 0
	lease := "l-original"
	// The hello handler runs on the connection's read goroutine, so the counters
	// below need no lock.
	h.onHello(func(c *scriptedConn, f frame) {
		var p hostapi.WireHelloParams
		if err := unmarshalRaw(f.Params, &p); err != nil {
			t.Errorf("decode hello params: %v", err)
		}
		hellos++
		presented := p.LeaseID
		var caps []string
		switch hellos {
		case 1:
			caps = []string{hostapi.CapLease, hostapi.CapEventsSeq}
		case 2:
			// Renewal: the lease the client presented is kept.
			if presented != lease {
				t.Errorf("renewal presented lease %q, want %q", presented, lease)
			}
			caps = []string{hostapi.CapLease, hostapi.CapEventsSeq}
		default:
			// The host decided to mint a new identity (e.g. the lease lapsed).
			if presented != lease {
				t.Errorf("re-hello presented lease %q, want %q", presented, lease)
			}
			lease = "l-fresh"
			caps = []string{hostapi.CapLease, hostapi.CapEventsSeq, hostapi.CapObserver}
		}
		if p.Token != fakeToken {
			t.Errorf("hello token = %q, want the connection's token", p.Token)
		}
		if p.Client != "test/1" {
			t.Errorf("hello client = %q, want the stored label", p.Client)
		}
		c.respond(f, hostapi.WireHelloResult{
			Version: hostapi.Version, MinVersion: hostapi.MinVersion, PID: 4242,
			LeaseID: lease, LeaseTTLMs: 60000, Capabilities: caps,
			Limits: hostapi.DefaultLimits(), Transport: "socket",
		})
	})
	c := connectScripted(t, dir)
	if c.LeaseID() != "l-original" {
		t.Fatalf("initial LeaseID = %q", c.LeaseID())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := c.Rehello(ctx)
	if err != nil {
		t.Fatalf("first Rehello: %v", err)
	}
	if res.LeaseID != "l-original" || c.LeaseID() != "l-original" {
		t.Fatalf("renewal changed the lease: %q", c.LeaseID())
	}
	if c.HasCapability(hostapi.CapObserver) {
		t.Fatal("Capabilities grew without the host granting it")
	}

	res, err = c.Rehello(ctx)
	if err != nil {
		t.Fatalf("second Rehello: %v", err)
	}
	if res.LeaseID != "l-fresh" || c.LeaseID() != "l-fresh" {
		t.Fatalf("LeaseID = %q after the replacement, want l-fresh", c.LeaseID())
	}
	if !c.HasCapability(hostapi.CapObserver) {
		t.Fatalf("Capabilities = %v after the replacement, want the new grant", c.Capabilities())
	}
}

// TestRehelloRejectsAMalformedHandshakeWithoutChangingTheClient pins the
// validation on the renewal path too: a malformed answer is an error and the
// previous handshake stays in place.
func TestRehelloRejectsAMalformedHandshakeWithoutChangingTheClient(t *testing.T) {
	h, dir := newScriptedHost(t)
	calls := 0
	h.onHello(func(c *scriptedConn, f frame) {
		calls++
		if calls == 1 {
			c.defaultHello(f)
			return
		}
		c.respondRaw(f, []byte(`{"version":1}`))
	})
	c := connectScripted(t, dir)
	before := c.ServerInfo()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.Rehello(ctx); err == nil {
		t.Fatal("Rehello accepted a malformed hello result")
	}
	if c.LeaseID() != before.LeaseID || c.ServerInfo().PID != before.PID {
		t.Fatalf("ServerInfo changed after a rejected Rehello: %+v", c.ServerInfo())
	}
}

// TestNewClientIDMintsDistinctHexIDs pins the idempotency-key generator: 16 random
// bytes, hex encoded, never repeating.
func TestNewClientIDMintsDistinctHexIDs(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		id := NewClientID()
		if len(id) != 32 {
			t.Fatalf("NewClientID = %q (len %d), want 32 hex chars", id, len(id))
		}
		for _, r := range id {
			if !strings.ContainsRune("0123456789abcdef", r) {
				t.Fatalf("NewClientID = %q, want lowercase hex", id)
			}
		}
		if seen[id] {
			t.Fatalf("NewClientID repeated %q", id)
		}
		seen[id] = true
	}
}
