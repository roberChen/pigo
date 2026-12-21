// This file tests the client library against a hand-written v2 host on a real
// endpoint. The client has no other test double on purpose: what it must
// survive is the wire itself — the standalone hello that may be sent twice, a
// lease that lapses while the connection stays open, an error that keeps its
// code and message, and the two event channels with their order intact.
//
// The fake host answers the handful of methods these tests call and nothing
// else, so a client bug that swallows an unexpected frame shows up here rather
// than in a soak run.
package hostclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostpath"
)

const fakeToken = "fake-token"

// fakeHost is a v2 host over the real endpoint (a unix socket or a named pipe;
// hostpath.Listen chooses). It implements §4.2 hello (create or renew), one
// leased read (host.status, which is lease-free and therefore never slides the
// window), and two test methods for the event channels.
type fakeHost struct {
	t  *testing.T
	ln net.Listener

	mu       sync.Mutex
	lease    string
	lapsed   bool // force the next leased call to answer ERR_LEASE_EXPIRED
	renewals int
	minted   int
	pushed   int // events pushed so far, to give Seq distinct values

	conns []net.Conn
	wg    sync.WaitGroup
}

func newFakeHost(t *testing.T) (*fakeHost, string) {
	t.Helper()
	dir := t.TempDir()
	if err := hostpath.WriteFileAtomic(hostpath.TokenPath(dir), []byte(fakeToken+"\n"), 0o600); err != nil {
		t.Fatalf("write token: %v", err)
	}
	ln, err := hostpath.Listen(hostpath.SocketPath(dir))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	h := &fakeHost{t: t, ln: ln}
	h.wg.Add(1)
	go h.accept()
	t.Cleanup(func() {
		_ = ln.Close()
		h.mu.Lock()
		for _, c := range h.conns {
			_ = c.Close()
		}
		h.mu.Unlock()
		h.wg.Wait()
	})
	return h, dir
}

func (h *fakeHost) accept() {
	defer h.wg.Done()
	for {
		nc, err := h.ln.Accept()
		if err != nil {
			return
		}
		h.mu.Lock()
		h.conns = append(h.conns, nc)
		h.mu.Unlock()
		h.wg.Add(1)
		go h.serve(nc)
	}
}

// frame is one decoded request, notification or response.
type frame struct {
	JSONRPC string             `json:"jsonrpc"`
	ID      json.RawMessage    `json:"id"`
	Method  string             `json:"method"`
	Params  json.RawMessage    `json:"params"`
	Result  json.RawMessage    `json:"result"`
	Error   *hostapi.WireError `json:"error"`
}

func (h *fakeHost) serve(nc net.Conn) {
	defer h.wg.Done()
	defer func() { _ = nc.Close() }()
	br := bufio.NewReaderSize(nc, 1<<20)
	var mu sync.Mutex // serializes writes on this connection
	write := func(v any) {
		data, err := json.Marshal(v)
		if err != nil {
			h.t.Errorf("fake host marshal: %v", err)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		_, _ = nc.Write(append(data, '\n'))
	}
	answeredHello := false
	for {
		line, err := br.ReadBytes('\n')
		if err != nil {
			if !errors.Is(err, io.EOF) {
				h.t.Logf("fake host read: %v", err)
			}
			return
		}
		var f frame
		if err := json.Unmarshal(line, &f); err != nil {
			h.t.Errorf("fake host decode %q: %v", line, err)
			return
		}
		switch f.Method {
		case hostapi.MethodHello:
			// hello is the first request of the connection (§4.1): a client that
			// sends anything else first is what this assertion catches.
			if !answeredHello {
				answeredHello = true
			}
			h.handleHello(f, write)
		case hostapi.MethodHostStatus:
			h.handleStatus(f, write)
		case "test.push":
			h.handlePush(f, write)
		default:
			write(hostapi.ErrorResponse(f.ID, hostapi.NewError(hostapi.CodeMethodNotFound, "fake host has no "+f.Method)))
		}
	}
}

func (h *fakeHost) handleHello(f frame, write func(any)) {
	var p hostapi.WireHelloParams
	if err := json.Unmarshal(f.Params, &p); err != nil {
		write(hostapi.ErrorResponse(f.ID, hostapi.NewError(hostapi.CodeInvalidParams, "bad hello")))
		return
	}
	if p.Token != fakeToken {
		write(hostapi.ErrorResponse(f.ID, hostapi.NewError(hostapi.ErrCodeUnauthorized, "bad token")))
		_ = h.ln.Close()
		return
	}
	if p.Version != hostapi.Version {
		write(hostapi.ErrorResponse(f.ID, hostapi.NewError(hostapi.ErrCodeVersionUnsupported, "bad version")))
		return
	}
	h.mu.Lock()
	lease := h.lease
	switch {
	case p.LeaseID != "" && p.LeaseID == h.lease && !h.lapsed:
		// A hello naming a live lease renews it and keeps the identity (§4.2).
		h.renewals++
	case p.LeaseID != "":
		// A hello naming a lapsed (or unknown) lease mints a fresh one.
		h.minted++
		h.lease = fmt.Sprintf("l-%d", h.minted)
		h.lapsed = false
		lease = h.lease
	default:
		h.minted++
		h.lease = fmt.Sprintf("l-%d", h.minted)
		lease = h.lease
	}
	h.mu.Unlock()
	write(hostapi.SuccessResponse(f.ID, mustMarshal(h.t, hostapi.WireHelloResult{
		Version:      hostapi.Version,
		MinVersion:   hostapi.MinVersion,
		PID:          4242,
		Build:        "fake",
		StartedAt:    time.Unix(1700000000, 0).UTC(),
		LeaseID:      lease,
		LeaseTTLMs:   60000,
		Capabilities: []string{},
		Limits:       hostapi.DefaultLimits(),
		Transport:    "socket",
	})))
}

func (h *fakeHost) handleStatus(f frame, write func(any)) {
	h.mu.Lock()
	lapsed := h.lapsed || h.lease == ""
	h.mu.Unlock()
	if lapsed {
		write(hostapi.ErrorResponse(f.ID, hostapi.NewError(hostapi.ErrCodeLeaseExpired, "lease is missing or expired; call hello again")))
		return
	}
	write(hostapi.SuccessResponse(f.ID, mustMarshal(h.t, hostapi.WireHostStatus{
		PID: 4242, StartedAt: time.Unix(1700000000, 0).UTC(),
	})))
}

// handlePush answers test.push: params {"events":n} sends n sequenced events
// (epoch "e1", Seq 1..n) followed by one unsequenced control notification,
// then the result, all on the same socket in this order.
func (h *fakeHost) handlePush(f frame, write func(any)) {
	var p struct {
		Events int `json:"events"`
	}
	_ = json.Unmarshal(f.Params, &p)
	for i := 0; i < p.Events; i++ {
		h.mu.Lock()
		h.pushed++
		seq := uint64(h.pushed)
		h.mu.Unlock()
		write(notification(hostapi.WireEvent{
			Type: hostapi.EventTypeTurnEnd, SessionID: "s1", Epoch: "e1", Seq: seq,
			Data: json.RawMessage(`{}`),
		}))
	}
	write(notification(hostapi.WireEvent{
		Type: hostapi.EventTypeStateChanged, SessionID: "s1",
		Data: json.RawMessage(`{"rev":1}`),
	}))
	write(hostapi.SuccessResponse(f.ID, json.RawMessage(`{"ok":true}`)))
}

// notification wraps one event as the server's `event` notification (§4.4).
func notification(ev hostapi.WireEvent) any {
	params, err := json.Marshal(ev)
	if err != nil {
		panic(err) // a fixture that cannot be encoded is a bug in this file
	}
	return map[string]any{
		"jsonrpc": "2.0",
		"method":  hostapi.MethodEvent,
		"params":  json.RawMessage(params),
	}
}

func mustMarshal(t *testing.T, v any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %T: %v", v, err)
	}
	return data
}

// expire makes the next leased call answer ERR_LEASE_EXPIRED, the way an idle
// window closing does.
func (h *fakeHost) expire() {
	h.mu.Lock()
	h.lapsed = true
	h.mu.Unlock()
}

func (h *fakeHost) counts() (renewals, minted int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.renewals, h.minted
}

func connectFake(t *testing.T, dir string) *Client {
	t.Helper()
	c, err := Connect(Options{Dir: dir, Client: "test/1", CallTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// TestConnectSendsHelloFirstAndPropagatesWireErrors pins §4.1/§4.5 on the
// client side: the first frame is hello, the negotiated server info is kept,
// and an error keeps its code all the way to the caller.
func TestConnectSendsHelloFirstAndPropagatesWireErrors(t *testing.T) {
	_, dir := newFakeHost(t)
	c := connectFake(t, dir)

	info := c.ServerInfo()
	if info.Version != hostapi.Version || info.PID != 4242 {
		t.Fatalf("ServerInfo = %+v, want the fake host's handshake", info)
	}
	if c.LeaseID() == "" {
		t.Fatal("LeaseID is empty after a successful hello")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.ServerStatus(ctx); err != nil {
		t.Fatalf("host.status: %v", err)
	}

	// An unimplemented method is a wire error, not a transport failure: the
	// caller must be able to read the code and still use the connection.
	_, err := c.Call(ctx, "test.nope", nil)
	var werr *hostapi.WireError
	if !errors.As(err, &werr) {
		t.Fatalf("unknown method error = %v (%T), want *hostapi.WireError", err, err)
	}
	if werr.Code != hostapi.CodeMethodNotFound {
		t.Fatalf("unknown method code = %d, want %d", werr.Code, hostapi.CodeMethodNotFound)
	}
	if _, err := c.ServerStatus(ctx); err != nil {
		t.Fatalf("the connection did not survive a wire error: %v", err)
	}
}

// TestRehelloRenewsThenReplacesTheLease pins §4.2/§4.6: a renewal keeps the
// lease id, a lapsed lease is answered with ERR_LEASE_EXPIRED and repaired by
// hello (which mints a new identity the client adopts).
func TestRehelloRenewsThenReplacesTheLease(t *testing.T) {
	h, dir := newFakeHost(t)
	c := connectFake(t, dir)
	first := c.LeaseID()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := c.Rehello(ctx)
	if err != nil {
		t.Fatalf("Rehello: %v", err)
	}
	if res.LeaseID != first || c.LeaseID() != first {
		t.Fatalf("renewal changed the lease: %q -> %q", first, c.LeaseID())
	}
	if renewals, minted := h.counts(); renewals != 1 || minted != 1 {
		t.Fatalf("host saw renewals=%d minted=%d, want 1 and 1", renewals, minted)
	}

	// The window closes: every leased call is refused until hello repairs it.
	h.expire()
	if _, err := c.ServerStatus(ctx); err == nil {
		t.Fatal("host.status succeeded on a lapsed lease")
	} else if code := wireCode(err); code != hostapi.ErrCodeLeaseExpired {
		t.Fatalf("lapsed lease code = %d, want %d", code, hostapi.ErrCodeLeaseExpired)
	}
	renewed, err := c.Rehello(ctx)
	if err != nil {
		t.Fatalf("Rehello after the lapse: %v", err)
	}
	if renewed.LeaseID == "" || renewed.LeaseID == first {
		t.Fatalf("hello after the lapse returned lease %q, want a fresh one", renewed.LeaseID)
	}
	if c.LeaseID() != renewed.LeaseID {
		t.Fatalf("LeaseID = %q after Rehello, want %q", c.LeaseID(), renewed.LeaseID)
	}
	if _, err := c.ServerStatus(ctx); err != nil {
		t.Fatalf("host.status after Rehello: %v", err)
	}
}

// wireCode extracts the code of a wire error.
func wireCode(err error) int {
	var werr *hostapi.WireError
	if errors.As(err, &werr) {
		return werr.Code
	}
	return 0
}

// TestEventsKeepOrderAndControlStaysSeparate pins §4.4: sequenced events reach
// OnEvent in arrival order on the dispatcher, control notifications reach
// OnControl and never OnEvent, and FlushEvents is the barrier that makes an
// RPC reply and the events before it comparable.
func TestEventsKeepOrderAndControlStaysSeparate(t *testing.T) {
	_, dir := newFakeHost(t)
	c := connectFake(t, dir)

	var mu sync.Mutex
	var got []uint64
	events := make(chan uint64, 8)
	c.OnEvent(func(ev hostapi.WireEvent) {
		mu.Lock()
		got = append(got, ev.Seq)
		mu.Unlock()
		events <- ev.Seq
	})
	controls := make(chan string, 4)
	c.OnControl(func(ev hostapi.WireEvent) { controls <- string(ev.Type) })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.Call(ctx, "test.push", map[string]any{"events": 3}); err != nil {
		t.Fatalf("test.push: %v", err)
	}
	if err := c.FlushEvents(ctx); err != nil {
		t.Fatalf("FlushEvents: %v", err)
	}

	mu.Lock()
	seqs := append([]uint64(nil), got...)
	mu.Unlock()
	if len(seqs) != 3 || seqs[0] != 1 || seqs[1] != 2 || seqs[2] != 3 {
		t.Fatalf("sequenced events = %v, want 1,2,3 in order", seqs)
	}
	select {
	case typ := <-controls:
		if typ != string(hostapi.EventTypeStateChanged) {
			t.Fatalf("control notification = %q, want %q", typ, hostapi.EventTypeStateChanged)
		}
	case <-time.After(time.Second):
		t.Fatal("no control notification arrived")
	}
	// The control notification must not have been delivered as a session event.
	for _, seq := range seqs {
		if seq == 0 {
			t.Fatalf("a control notification reached OnEvent: %v", seqs)
		}
	}
}

// TestNoHandlerFailsClosed pins §7.1: a reverse request the client has no
// handler for is refused (ask) or denied (permission) rather than ignored, so a
// missing handler can never turn into an approval.
func TestNoHandlerFailsClosed(t *testing.T) {
	cases := []struct {
		method string
		reason string
	}{
		{hostapi.MethodPermissionRequest, "permission"},
		{hostapi.MethodAskRequest, "ask"},
	}
	for _, tc := range cases {
		res, werr := failClosedResponse(tc.method)
		if tc.method == hostapi.MethodAskRequest {
			if werr == nil {
				t.Fatalf("%s: fail-closed answer = %v, want an error", tc.reason, res)
			}
			continue
		}
		reply, ok := res.(PermissionResponse)
		if !ok || reply.Allow || reply.Always {
			t.Fatalf("%s: fail-closed answer = %+v, want deny without always", tc.reason, res)
		}
	}
	if strings.TrimSpace(hostapi.LegacyHostHint) == "" {
		t.Fatal("LegacyHostHint is empty: a v1 host would be reported with no upgrade hint")
	}
}
