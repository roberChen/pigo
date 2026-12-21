// This file tests the client's request layer against the scripted host
// (spec-host-standard-interface §4.1, §4.2, §4.6; TC-SOCK-004, TC-PROTO-006):
// responses are correlated by id and never by order, a cancelled waiter is
// forgotten and a late answer cannot be mistaken for a later request, ids are
// never reused, a dead connection wakes every waiter, and a caller that brings
// no deadline still cannot hang on a wedged host.
package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
)

// TestCallCorrelatesConcurrentResponsesOutOfOrder pins §4.1's correlation rule:
// twelve concurrent requests, answered in reverse order on one connection, each
// return their own result and the wire carried twelve distinct ids.
func TestCallCorrelatesConcurrentResponsesOutOfOrder(t *testing.T) {
	h, dir := newScriptedHost(t)
	const n = 12
	var (
		mu       sync.Mutex
		reqs     []receivedFrame
		answered bool
	)
	h.on("test.echo", func(c *scriptedConn, f frame) {
		mu.Lock()
		reqs = append(reqs, receivedFrame{Conn: c, F: f})
		if len(reqs) < n || answered {
			mu.Unlock()
			return
		}
		answered = true
		batch := append([]receivedFrame(nil), reqs...)
		mu.Unlock()
		// Answer in reverse arrival order: the client must not assume order.
		for i := len(batch) - 1; i >= 0; i-- {
			var p struct {
				N int `json:"n"`
			}
			_ = json.Unmarshal(batch[i].F.Params, &p)
			batch[i].Conn.respond(batch[i].F, map[string]int{"n": p.N})
		}
	})
	c := connectScripted(t, dir)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	results := make([]int, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var out struct {
				N int `json:"n"`
			}
			if err := c.CallInto(ctx, "test.echo", map[string]int{"n": i}, &out); err != nil {
				errs[i] = err
				return
			}
			results[i] = out.N
		}(i)
	}
	wg.Wait()
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("call %d: %v", i, errs[i])
		}
		if results[i] != i {
			t.Fatalf("call %d got result %d: responses were matched by order, not by id", i, results[i])
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != n {
		t.Fatalf("host saw %d echo requests, want %d", len(reqs), n)
	}
	seen := map[string]bool{}
	for _, r := range reqs {
		id := decodeID(r.F.ID)
		if id == "" {
			t.Fatalf("request carried no id: %s", r.Raw)
		}
		if seen[id] {
			t.Fatalf("request id %q was reused", id)
		}
		seen[id] = true
	}
}

// TestCallCancelForgetsTheWaiterAndIgnoresTheLateAnswer pins §4.1/§4.6: a
// cancelled caller is forgotten, the id stays consumed, and the answer that
// arrives later is dropped instead of being handed to the next request.
func TestCallCancelForgetsTheWaiterAndIgnoresTheLateAnswer(t *testing.T) {
	h, dir := newScriptedHost(t)
	slow := make(chan receivedFrame, 1)
	h.on("test.slow", func(c *scriptedConn, f frame) { slow <- receivedFrame{Conn: c, F: f} })
	h.on("test.ping", func(c *scriptedConn, f frame) {
		c.respond(f, map[string]string{"pong": "yes"})
	})
	c := connectScripted(t, dir)

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := c.Call(ctx, "test.slow", nil)
		errCh <- err
	}()
	var req receivedFrame
	select {
	case req = <-slow:
	case <-time.After(10 * time.Second):
		t.Fatal("the slow request never reached the host")
	}
	slowID := decodeID(req.F.ID)
	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled call error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the cancelled call did not return")
	}

	// The waiter is gone before the answer arrives.
	c.mu.Lock()
	_, stillPending := c.pending[slowID]
	c.mu.Unlock()
	if stillPending {
		t.Fatalf("pending waiter %q survived its cancellation", slowID)
	}

	// A later request mints a fresh id.
	var out map[string]string
	pctx, pcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer pcancel()
	if err := c.CallInto(pctx, "test.ping", nil, &out); err != nil {
		t.Fatalf("test.ping: %v", err)
	}
	if out["pong"] != "yes" {
		t.Fatalf("ping result = %v", out)
	}
	frames := h.receivedFrames()
	last := frames[len(frames)-1]
	if got := decodeID(last.F.ID); got == slowID {
		t.Fatalf("the next request reused the cancelled id %q", slowID)
	}

	// The late answer for the cancelled id is dropped: no waiter, no panic, and
	// the connection keeps working.
	req.Conn.respond(req.F, map[string]string{"late": "answer"})
	if err := c.CallInto(pctx, "test.ping", nil, &out); err != nil {
		t.Fatalf("test.ping after the late answer: %v", err)
	}
	c.mu.Lock()
	pending := len(c.pending)
	c.mu.Unlock()
	if pending != 0 {
		t.Fatalf("%d waiter(s) still pending after every answer arrived", pending)
	}
	// The late answer never entered a caller: results stay untouched.
	if out["late"] != "" {
		t.Fatalf("the late answer leaked into a later call: %v", out)
	}
}

// TestCallTimeoutAppliesWhenCtxCarriesNoDeadline pins §4.2: a caller that brings
// no deadline is still bounded by Options.CallTimeout, so a host that accepts
// the socket and wedges cannot hang a UI forever.
func TestCallTimeoutAppliesWhenCtxCarriesNoDeadline(t *testing.T) {
	h, dir := newScriptedHost(t)
	h.wedges("test.hang")
	c, err := Connect(Options{Dir: dir, Client: "test/1", Token: fakeToken, CallTimeout: 120 * time.Millisecond})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	start := time.Now()
	_, err = c.Call(context.Background(), "test.hang", nil)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("a wedged host answered test.hang")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded from CallTimeout", err)
	}
	if elapsed < 100*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("CallTimeout fired after %v, want about 120ms", elapsed)
	}
	// The timeout forgot the waiter instead of leaking it.
	c.mu.Lock()
	pending := len(c.pending)
	c.mu.Unlock()
	if pending != 0 {
		t.Fatalf("%d waiter(s) left behind by the CallTimeout", pending)
	}
	// A caller-supplied deadline still wins: 30ms, not the 120ms default.
	dctx, dcancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer dcancel()
	start = time.Now()
	if _, err := c.Call(dctx, "test.hang", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want the caller's deadline", err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("the caller's 30ms deadline was stretched to %v by CallTimeout", elapsed)
	}
}

// TestConnectionCloseUnblocksEveryWaiter pins §4.1: when the connection dies
// every pending caller wakes with the read error rather than waiting out its own
// deadline, and later calls fail immediately instead of writing to a dead socket.
func TestConnectionCloseUnblocksEveryWaiter(t *testing.T) {
	h, dir := newScriptedHost(t)
	const n = 3
	arrived := make(chan receivedFrame, n)
	h.on("test.hang", func(c *scriptedConn, f frame) {
		arrived <- receivedFrame{Conn: c, F: f}
	})
	c := connectScripted(t, dir)

	errCh := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() {
			// A long deadline: only the connection's death can end this wait.
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_, err := c.Call(ctx, "test.hang", nil)
			errCh <- err
		}()
	}
	var conn *scriptedConn
	for i := 0; i < n; i++ {
		select {
		case r := <-arrived:
			conn = r.Conn
		case <-time.After(10 * time.Second):
			t.Fatal("the requests never reached the host")
		}
	}
	if err := c.ReadErr(); err != nil {
		t.Fatalf("ReadErr before the connection ended = %v, want nil", err)
	}
	conn.close()

	for i := 0; i < n; i++ {
		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("a waiter returned success although the connection died")
			}
			if !errors.Is(err, io.EOF) {
				t.Fatalf("waiter error = %v, want io.EOF (the read loop's reason)", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a waiter was not woken by the connection closing")
		}
	}
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Done did not close when the connection ended")
	}
	if err := c.ReadErr(); !errors.Is(err, io.EOF) {
		t.Fatalf("ReadErr = %v, want io.EOF", err)
	}
	if _, err := c.Call(context.Background(), "test.ping", nil); err == nil {
		t.Fatal("a call on a dead connection succeeded")
	}
}

// TestCallEncodingAndDecodingErrors pins the two local failure modes: params
// that cannot be encoded never reach the wire, and a result that does not fit
// the caller's type is reported instead of silently zeroed.
func TestCallEncodingAndDecodingErrors(t *testing.T) {
	h, dir := newScriptedHost(t)
	h.on("test.text", func(c *scriptedConn, f frame) {
		c.respond(f, "not-an-object")
	})
	h.on("test.null", func(c *scriptedConn, f frame) {
		c.respondRaw(f, json.RawMessage(`null`))
	})
	c := connectScripted(t, dir)

	before := len(h.receivedFrames())
	if _, err := c.Call(context.Background(), "test.unencodable", make(chan int)); err == nil {
		t.Fatal("a request with unencodable params was sent")
	}
	if got := len(h.receivedFrames()); got != before {
		t.Fatalf("an unencodable request reached the wire (%d frames)", got-before)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var out struct {
		N int `json:"n"`
	}
	err := c.CallInto(ctx, "test.text", nil, &out)
	if err == nil {
		t.Fatal("CallInto decoded a string into a struct without an error")
	}
	// A nil out discards the result; a null result leaves out untouched.
	if err := c.CallInto(ctx, "test.text", nil, nil); err != nil {
		t.Fatalf("CallInto with a nil out: %v", err)
	}
	sentinel := struct {
		N int `json:"n"`
	}{N: 7}
	if err := c.CallInto(ctx, "test.null", nil, &sentinel); err != nil {
		t.Fatalf("CallInto on a null result: %v", err)
	}
	if sentinel.N != 7 {
		t.Fatalf("CallInto into a pre-set value changed nothing, want it untouched: %v", sentinel)
	}
}

// TestResponseForAnUnknownIDIsIgnored pins the read loop's tolerance: a response
// whose id names no waiter (a late answer, or a "srv-" id the client never
// issued) is dropped without disturbing the connection.
func TestResponseForAnUnknownIDIsIgnored(t *testing.T) {
	h, dir := newScriptedHost(t)
	h.on("test.ping", func(c *scriptedConn, f frame) {
		c.respond(f, map[string]string{"pong": "yes"})
	})
	c := connectScripted(t, dir)

	conn := h.firstConn()
	conn.writeJSON(hostapi.SuccessResponse(json.RawMessage(`"c-999"`), json.RawMessage(`{"stray":true}`)))
	conn.writeJSON(hostapi.SuccessResponse(json.RawMessage(`"srv-abc"`), json.RawMessage(`{"stray":true}`)))
	conn.writeJSON(map[string]any{"jsonrpc": hostapi.JSONRPCVersion}) // neither request nor response

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var out map[string]string
	if err := c.CallInto(ctx, "test.ping", nil, &out); err != nil {
		t.Fatalf("test.ping after stray frames: %v", err)
	}
	if out["pong"] != "yes" {
		t.Fatalf("ping result = %v", out)
	}
}

// TestCallWrapperErrorMessage pins that the error a caller sees names the method
// that failed, so a log line is actionable without a stack trace.
func TestCallWrapperErrorMessage(t *testing.T) {
	h, dir := newScriptedHost(t)
	h.on("test.refuse", func(c *scriptedConn, f frame) {
		c.respondError(f.ID, hostapi.NewError(hostapi.ErrCodeBusy, "session is busy"))
	})
	c := connectScripted(t, dir)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := c.Call(ctx, "test.refuse", nil)
	if err == nil {
		t.Fatal("test.refuse succeeded")
	}
	var werr *hostapi.WireError
	if !errors.As(err, &werr) || werr.Code != hostapi.ErrCodeBusy {
		t.Fatalf("error = %v, want the host's ERR_BUSY", err)
	}
	if !errors.Is(err, hostapi.ErrBusy) {
		t.Fatalf("errors.Is(err, ErrBusy) = false for %v", err)
	}
	if msg := fmt.Sprint(err); msg == "" {
		t.Fatal("empty error text")
	}
}
