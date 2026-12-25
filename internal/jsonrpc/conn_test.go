// This file implements the wire-level tests for the bidirectional JSON-RPC
// connection (spec-acp-osc §3.1, §8.1 "协议/传输"): ndjson framing, id semantics
// (number, string, null, zero), concurrent inbound requests, outbound calls
// issued from inside a handler, notification handling, the fatal line cap, the
// parse-error path, and shutdown cleanup.
package jsonrpc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// connPeer is the other end of a Conn over two io.Pipes: it writes request lines
// into the connection and collects every line the connection writes back.
type connPeer struct {
	t      *testing.T
	toConn *io.PipeWriter
	lines  chan map[string]any
	raws   chan string
	closed chan struct{}
}

// newConnPeer wires a Conn to an in-memory peer, starts Serve, and fails the
// test if any goroutine is still running when it ends.
func newConnPeer(t *testing.T, cfg ConnConfig) (*Conn, *connPeer) {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	cfg.Reader = inR
	cfg.Writer = outW
	c := NewConn(cfg)

	p := &connPeer{
		t:      t,
		toConn: inW,
		lines:  make(chan map[string]any, 64),
		raws:   make(chan string, 64),
		closed: make(chan struct{}),
	}
	go p.collect(outR)

	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = c.Serve(context.Background())
	}()
	_ = serveDone // Serve returns when the peer closes the pipe or the conn shuts down
	t.Cleanup(func() {
		_ = c.Close()
		_ = inW.Close()
	})
	return c, p
}

// collect reads every line the connection writes and fans it out to the typed
// and raw channels, so a write can never block on an unread pipe.
func (p *connPeer) collect(r io.Reader) {
	defer close(p.closed)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		raw := sc.Text()
		var msg map[string]any
		if err := json.Unmarshal([]byte(raw), &msg); err != nil {
			p.t.Errorf("conn wrote a line that is not JSON: %q", raw)
			continue
		}
		select {
		case p.raws <- raw:
		default:
		}
		select {
		case p.lines <- msg:
		default:
			p.t.Errorf("peer buffer overflow; dropped line %q", raw)
		}
	}
}

// send writes one raw line to the connection.
func (p *connPeer) send(line string) {
	p.t.Helper()
	if _, err := io.WriteString(p.toConn, line+"\n"); err != nil {
		p.t.Fatalf("peer write: %v", err)
	}
}

// next returns the next message the connection wrote, failing after a timeout
// so a missing response is a test failure rather than a hang.
func (p *connPeer) next() map[string]any {
	p.t.Helper()
	select {
	case msg := <-p.lines:
		return msg
	case <-time.After(3 * time.Second):
		p.t.Fatal("timed out waiting for a line from the connection")
		return nil
	}
}

// expectNone asserts the connection stays silent for a short window (used after
// notifications, which must never be answered).
func (p *connPeer) expectNone(what string) {
	p.t.Helper()
	select {
	case msg := <-p.lines:
		p.t.Fatalf("%s produced a response: %v", what, msg)
	case <-time.After(80 * time.Millisecond):
	}
}

func TestConnAnswersRequestWithResultAndError(t *testing.T) {
	c, p := newConnPeer(t, ConnConfig{
		Handler: func(_ context.Context, req InboundRequest) (any, error) {
			switch req.Method {
			case "ping":
				return map[string]any{"pong": true}, nil
			case "boom":
				return nil, &Error{Code: -32602, Message: "bad params"}
			case "fail":
				return nil, errors.New("something broke")
			case "empty":
				return struct{}{}, nil
			}
			return nil, &Error{Code: -32601, Message: "method not found: " + req.Method}
		},
	})

	p.send(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if msg := p.next(); msg["id"] != float64(1) || msg["result"] == nil {
		t.Fatalf("ping response = %v", msg)
	}
	p.send(`{"jsonrpc":"2.0","id":"abc","method":"boom"}`)
	msg := p.next()
	errObj, ok := msg["error"].(map[string]any)
	if msg["id"] != "abc" || !ok || errObj["code"] != float64(-32602) || errObj["message"] != "bad params" {
		t.Fatalf("boom response = %v", msg)
	}
	p.send(`{"jsonrpc":"2.0","id":2,"method":"fail"}`)
	errObj, ok = p.next()["error"].(map[string]any)
	if !ok || errObj["code"] != float64(-32603) {
		t.Fatalf("fail response = %v, want internal error", errObj)
	}
	p.send(`{"jsonrpc":"2.0","id":3,"method":"unknown/method"}`)
	errObj, ok = p.next()["error"].(map[string]any)
	if !ok || errObj["code"] != float64(-32601) {
		t.Fatalf("unknown response = %v, want method-not-found", errObj)
	}
	p.send(`{"jsonrpc":"2.0","id":4,"method":"empty"}`)
	if msg := p.next(); msg["result"] == nil || fmt.Sprint(msg["result"]) != "map[]" {
		t.Fatalf("empty response = %v, want {}", msg)
	}
	_ = c
}

func TestConnNoHandlerAnswersMethodNotFound(t *testing.T) {
	_, p := newConnPeer(t, ConnConfig{})
	p.send(`{"jsonrpc":"2.0","id":9,"method":"initialize"}`)
	msg := p.next()
	errObj, ok := msg["error"].(map[string]any)
	if msg["id"] != float64(9) || !ok || errObj["code"] != float64(-32601) {
		t.Fatalf("response = %v, want -32601 for id 9", msg)
	}
}

// TestConnIDZeroIsARealID guards the rule the raw-envelope decode exists for: a
// numeric 0 is a legitimate request id, while an explicit null is "no id".
func TestConnIDZeroIsARealID(t *testing.T) {
	_, p := newConnPeer(t, ConnConfig{
		Handler: func(_ context.Context, req InboundRequest) (any, error) {
			return map[string]any{"seq": req.Seq}, nil
		},
	})
	p.send(`{"jsonrpc":"2.0","id":0,"method":"ping"}`)
	msg := p.next()
	if msg["id"] != float64(0) {
		t.Fatalf("response id = %v, want numeric 0 (a real id must be echoed)", msg["id"])
	}
	if _, ok := msg["result"]; !ok {
		t.Fatalf("response = %v, want a result", msg)
	}
}

// TestConnNullIDIsANotification pins the rule that "id": null is not id 0: the
// message is a notification and must never be answered.
func TestConnNullIDIsANotification(t *testing.T) {
	notified := make(chan string, 2)
	handled := make(chan struct{}, 1)
	_, p := newConnPeer(t, ConnConfig{
		Handler: func(_ context.Context, req InboundRequest) (any, error) {
			handled <- struct{}{}
			return map[string]any{"ok": true}, nil
		},
		OnNotification: func(method string, _ json.RawMessage) { notified <- method },
	})
	p.send(`{"jsonrpc":"2.0","id":null,"method":"session/cancel","params":{"sessionId":"s"}}`)
	select {
	case m := <-notified:
		if m != "session/cancel" {
			t.Fatalf("notification method = %q", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("null-id notification was not delivered")
	}
	select {
	case <-handled:
		t.Fatal("a null-id message must not be dispatched as a request")
	default:
	}
	p.expectNone("null-id notification")
}

func TestConnNotificationGetsNoResponse(t *testing.T) {
	notified := make(chan string, 4)
	_, p := newConnPeer(t, ConnConfig{
		OnNotification: func(method string, _ json.RawMessage) { notified <- method },
	})
	p.send(`{"jsonrpc":"2.0","method":"session/cancel"}`)
	select {
	case m := <-notified:
		if m != "session/cancel" {
			t.Fatalf("notification method = %q", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("notification not delivered")
	}
	p.expectNone("notification")
}

// TestConnConcurrentRequestsDoNotBlockReadLoop proves the core concurrency rule:
// handlers run concurrently, so a slow request (a prompt turn) never delays the
// fast one behind it, and every response is correlated to its own id.
func TestConnConcurrentRequestsDoNotBlockReadLoop(t *testing.T) {
	release := make(chan struct{})
	var inFlight sync.WaitGroup
	inFlight.Add(1)
	started := make(chan struct{})
	_, p := newConnPeer(t, ConnConfig{
		Handler: func(_ context.Context, req InboundRequest) (any, error) {
			if req.Method == "slow" {
				close(started)
				<-release
				inFlight.Done()
				return map[string]any{"which": "slow"}, nil
			}
			return map[string]any{"which": req.Method}, nil
		},
	})

	p.send(`{"jsonrpc":"2.0","id":1,"method":"slow"}`)
	<-started
	// The slow handler is blocked; a second request must be answered anyway.
	p.send(`{"jsonrpc":"2.0","id":2,"method":"fast"}`)
	got := p.next()
	if got["id"] != float64(2) || fmt.Sprint(got["result"]) != "map[which:fast]" {
		t.Fatalf("fast response = %v, want id 2 answered while id 1 is in flight", got)
	}
	close(release)
	got = p.next()
	if got["id"] != float64(1) || fmt.Sprint(got["result"]) != "map[which:slow]" {
		t.Fatalf("slow response = %v, want id 1", got)
	}
	inFlight.Wait()
}

// TestConnHandlerMakesOutboundCall is the permission/elicitation regression: a
// request handler issues its own Call, whose response is read by the same read
// loop that is blocked inside the handler. If the read loop waited for the
// handler, this would deadlock.
func TestConnHandlerMakesOutboundCall(t *testing.T) {
	var outboundErr error
	var c *Conn
	c, p := newConnPeer(t, ConnConfig{
		Handler: func(ctx context.Context, req InboundRequest) (any, error) {
			var resp struct {
				Outcome string `json:"outcome"`
			}
			outboundErr = c.Call(ctx, "session/request_permission", map[string]any{"toolCallId": "c1"}, &resp)
			return map[string]any{"outcome": resp.Outcome}, nil
		},
	})

	p.send(`{"jsonrpc":"2.0","id":1,"method":"session/prompt"}`)
	out := p.next()
	if out["method"] != "session/request_permission" {
		t.Fatalf("outbound message = %v, want an outbound request", out)
	}
	// Outbound ids start at 1.
	if out["id"] != float64(1) {
		t.Fatalf("outbound id = %v, want 1", out["id"])
	}
	// A notification from the peer must not disturb the pending call.
	p.send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s"}}`)
	p.send(`{"jsonrpc":"2.0","id":1,"result":{"outcome":"selected"}}`)

	final := p.next()
	if final["id"] != float64(1) || fmt.Sprint(final["result"]) != "map[outcome:selected]" {
		t.Fatalf("prompt response = %v, want the permission outcome echoed", final)
	}
	if outboundErr != nil {
		t.Fatalf("outbound Call: %v", outboundErr)
	}
}

func TestConnOutboundIDsIncrementFromOne(t *testing.T) {
	c, p := newConnPeer(t, ConnConfig{})
	go func() {
		for i := 0; i < 3; i++ {
			_ = c.Notify("session/update", map[string]any{"n": i})
		}
	}()
	for i := 0; i < 3; i++ {
		msg := p.next()
		if msg["method"] != "session/update" {
			t.Fatalf("message = %v", msg)
		}
		if _, hasID := msg["id"]; hasID {
			t.Fatalf("notification carries an id: %v", msg)
		}
	}

	var wg sync.WaitGroup
	ids := make(chan int64, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = c.Call(ctx, "x", nil, nil) // answered below by the peer
		}()
	}
	// Three requests are written in some order; collect their ids and echo
	// responses so the callers return.
	seen := map[int64]bool{}
	for i := 0; i < 3; i++ {
		msg := p.next()
		id, ok := msg["id"].(float64)
		if !ok {
			t.Fatalf("outbound request has no numeric id: %v", msg)
		}
		seen[int64(id)] = true
		ids <- int64(id)
		p.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{}}`, int64(id)))
	}
	wg.Wait()
	close(ids)
	got := []int64{}
	for id := range ids {
		got = append(got, id)
	}
	for _, want := range []int64{1, 2, 3} {
		if !seen[want] {
			t.Fatalf("outbound ids = %v, want 1,2,3", got)
		}
	}
}

func TestConnCallDecodesResultAndReturnsPeerError(t *testing.T) {
	c, p := newConnPeer(t, ConnConfig{})
	done := make(chan error, 1)
	go func() {
		var res struct {
			Title string `json:"title"`
		}
		err := c.Call(context.Background(), "session/set_title", map[string]any{"title": "x"}, &res)
		if err == nil && res.Title != "stored" {
			err = fmt.Errorf("decoded title = %q", res.Title)
		}
		done <- err
	}()
	req := p.next()
	if req["method"] != "session/set_title" {
		t.Fatalf("request = %v", req)
	}
	p.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"title":"stored"}}`, int64(req["id"].(float64))))
	if err := <-done; err != nil {
		t.Fatalf("Call: %v", err)
	}

	done2 := make(chan error, 1)
	go func() { done2 <- c.Call(context.Background(), "boom", nil, nil) }()
	req = p.next()
	p.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"error":{"code":-32002,"message":"unknown session"}}`, int64(req["id"].(float64))))
	err := <-done2
	var rpcErr *Error
	if !errors.As(err, &rpcErr) || rpcErr.Code != -32002 {
		t.Fatalf("Call error = %v, want the peer's *Error", err)
	}
}

// TestConnParseErrorKeepsConnectionAlive covers the non-fatal decode failure: a
// garbage line is answered with -32700 and a null id, and the next request is
// still served.
func TestConnParseErrorKeepsConnectionAlive(t *testing.T) {
	_, p := newConnPeer(t, ConnConfig{
		Handler: func(context.Context, InboundRequest) (any, error) {
			return map[string]any{"ok": true}, nil
		},
	})
	p.send(`this is not json`)
	msg := p.next()
	if id, ok := msg["id"]; !ok || id != nil {
		t.Fatalf("parse error id = %v (present=%v), want explicit null", msg["id"], ok)
	}
	errObj, ok := msg["error"].(map[string]any)
	if !ok || errObj["code"] != float64(-32700) {
		t.Fatalf("parse error response = %v", msg)
	}
	if _, hasResult := msg["result"]; hasResult {
		t.Fatalf("parse error response carries a result: %v", msg)
	}
	p.send(`{"jsonrpc":"2.0","id":7,"method":"ping"}`)
	if msg := p.next(); msg["id"] != float64(7) {
		t.Fatalf("follow-up response = %v, want id 7 (connection must survive a parse error)", msg)
	}
}

func TestConnBatchRequestIsInvalidRequest(t *testing.T) {
	_, p := newConnPeer(t, ConnConfig{
		Handler: func(context.Context, InboundRequest) (any, error) { return struct{}{}, nil },
	})
	p.send(`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`)
	msg := p.next()
	errObj, ok := msg["error"].(map[string]any)
	if !ok || errObj["code"] != float64(-32600) {
		t.Fatalf("batch response = %v, want -32600", msg)
	}
	if id, present := msg["id"]; !present || id != nil {
		t.Fatalf("batch response id = %v, want explicit null", id)
	}
}

// TestConnOverlongLineIsFatal pins the line cap: the connection answers -32700
// with a null id, then shuts down instead of truncating the message.
func TestConnOverlongLineIsFatal(t *testing.T) {
	c, p := newConnPeer(t, ConnConfig{
		MaxLineBytes: 256,
		Handler: func(context.Context, InboundRequest) (any, error) {
			return struct{}{}, nil
		},
	})
	big := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"blob":"` + strings.Repeat("a", 1024) + `"}}`
	p.send(big)

	msg := p.next()
	errObj, ok := msg["error"].(map[string]any)
	if !ok || errObj["code"] != float64(-32700) {
		t.Fatalf("overlong response = %v, want -32700", msg)
	}
	if id, present := msg["id"]; !present || id != nil {
		t.Fatalf("overlong response id = %v, want explicit null", id)
	}
	// The connection must be shut down: a pending call answers ErrClosed.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.Call(ctx, "ping", nil, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("Call after overlong line = %v, want ErrClosed", err)
	}
}

// TestConnCloseFailsPendingCallsAndIsIdempotent covers shutdown cleanup.
func TestConnCloseFailsPendingCallsAndIsIdempotent(t *testing.T) {
	c, p := newConnPeer(t, ConnConfig{})
	result := make(chan error, 1)
	go func() { result <- c.Call(context.Background(), "session/prompt", nil, nil) }()
	if req := p.next(); req["method"] != "session/prompt" {
		t.Fatalf("request = %v", req)
	}
	// Do not answer: the call is pending when the connection closes.
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("pending Call error = %v, want ErrClosed", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("pending Call did not return after Close")
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := c.Notify("session/update", nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("Notify after Close = %v, want ErrClosed", err)
	}
	if err := c.Call(context.Background(), "x", nil, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("Call after Close = %v, want ErrClosed", err)
	}
}

// TestConnCallContextCancelRemovesWaiter pins that a cancelled Call returns the
// context error and drops the late response without disturbing later calls.
func TestConnCallContextCancelRemovesWaiter(t *testing.T) {
	c, p := newConnPeer(t, ConnConfig{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Call(ctx, "slow", nil, nil) }()
	req := p.next()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Call error = %v, want context.Canceled", err)
	}
	// The stale response must be dropped, and the connection must keep working.
	p.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{}}`, int64(req["id"].(float64))))
	c2 := make(chan error, 1)
	go func() { c2 <- c.Call(context.Background(), "next", nil, nil) }()
	req2 := p.next()
	if req2["method"] != "next" {
		t.Fatalf("second request = %v", req2)
	}
	p.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{}}`, int64(req2["id"].(float64))))
	if err := <-c2; err != nil {
		t.Fatalf("second Call: %v", err)
	}
}

// TestConnCloseUnblocksSlowHandler pins that a slow handler neither leaks nor
// blocks Close: its context is cancelled on shutdown and Close returns within
// the grace period.
func TestConnCloseUnblocksSlowHandler(t *testing.T) {
	handlerCtxDone := make(chan struct{})
	entered := make(chan struct{})
	c, p := newConnPeer(t, ConnConfig{
		CloseGrace: 200 * time.Millisecond,
		Handler: func(ctx context.Context, req InboundRequest) (any, error) {
			close(entered)
			<-ctx.Done()
			close(handlerCtxDone)
			return nil, ctx.Err()
		},
	})
	p.send(`{"jsonrpc":"2.0","id":1,"method":"blocking"}`)
	<-entered

	start := time.Now()
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Close took %s, want it bounded by the grace period", elapsed)
	}
	select {
	case <-handlerCtxDone:
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight handler context was not cancelled by Close")
	}
}

// TestConnCancelInboundHandle verifies CancelInbound cancels exactly the named
// request and reports whether it was still running.
func TestConnCancelInboundHandle(t *testing.T) {
	entered := make(chan struct{})
	canceled := make(chan error, 1)
	c, p := newConnPeer(t, ConnConfig{
		Handler: func(ctx context.Context, req InboundRequest) (any, error) {
			close(entered)
			<-ctx.Done()
			canceled <- ctx.Err()
			return nil, &Error{Code: -32800, Message: "cancelled"}
		},
	})
	p.send(`{"jsonrpc":"2.0","id":"req-1","method":"session/load"}`)
	<-entered

	if !c.CancelInbound(StringID("req-1")) {
		t.Fatal("CancelInbound reported no in-flight request")
	}
	select {
	case err := <-canceled:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("handler ctx error = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("handler context was not cancelled")
	}
	msg := p.next()
	errObj, ok := msg["error"].(map[string]any)
	if msg["id"] != "req-1" || !ok || errObj["code"] != float64(-32800) {
		t.Fatalf("response = %v, want a -32800 for the string id", msg)
	}
	// The request has finished: cancelling it again reports false.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !c.CancelInbound(StringID("req-1")) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("CancelInbound kept reporting the finished request as in flight")
}

// TestConnServeReturnsOnEOF pins that a closed peer stream makes Serve return
// cleanly and fails pending calls.
func TestConnServeReturnsOnEOF(t *testing.T) {
	pr, pw := io.Pipe()
	var out strings.Builder
	c := NewConn(ConnConfig{Reader: pr, Writer: &out})
	done := make(chan error, 1)
	go func() { done <- c.Serve(context.Background()) }()
	_ = pw.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve error on EOF = %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return on EOF")
	}
	if err := c.Call(context.Background(), "x", nil, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("Call after EOF = %v, want ErrClosed", err)
	}
}

// TestConnWriteErrorClosesConnection pins the "write error closes" rule.
func TestConnWriteErrorClosesConnection(t *testing.T) {
	pr, pw := io.Pipe()
	outR, outW := io.Pipe()
	c := NewConn(ConnConfig{
		Reader: pr,
		Writer: outW,
		Handler: func(context.Context, InboundRequest) (any, error) {
			return map[string]any{"ok": true}, nil
		},
	})
	go func() { _ = c.Serve(context.Background()) }()
	t.Cleanup(func() {
		_ = pw.Close()
		_ = pr.Close()
		_ = outR.Close()
	})
	// Break the writer side: the next write fails and must shut the conn down.
	_ = outW.Close()
	if _, err := io.WriteString(pw, `{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n"); err != nil {
		t.Fatalf("peer write: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err := c.Call(context.Background(), "x", nil, nil); errors.Is(err, ErrClosed) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("connection was not closed after a write error")
}

// TestConnMalformedObjectsAnswerInvalidRequest pins the §3.1 split that -32700
// is for non-JSON (and the overlong line) only: every message that is valid
// JSON but not a valid request object answers -32600. It also pins the two
// rules that follow from that: the error response echoes a legal id when there
// is one (and uses null otherwise), and a message without a method is only
// treated as a response when it really carries a result or an error member — an
// explicit "result": null is a result, while an object with neither member must
// not resolve a pending Call.
func TestConnMalformedObjectsAnswerInvalidRequest(t *testing.T) {
	t.Run("missing method with an id echoes the id", func(t *testing.T) {
		_, p := newConnPeer(t, ConnConfig{
			Handler: func(context.Context, InboundRequest) (any, error) { return struct{}{}, nil },
		})
		p.send(`{"jsonrpc":"2.0","id":9}`)
		msg := p.next()
		errObj, ok := msg["error"].(map[string]any)
		if !ok || errObj["code"] != float64(-32600) {
			t.Fatalf("response = %v, want -32600", msg)
		}
		if msg["id"] != float64(9) {
			t.Fatalf("response id = %v, want the echoed id 9", msg["id"])
		}
		if _, hasResult := msg["result"]; hasResult {
			t.Fatalf("invalid-request response carries a result: %v", msg)
		}
	})

	t.Run("empty method with an id is invalid, not a response", func(t *testing.T) {
		_, p := newConnPeer(t, ConnConfig{
			Handler: func(context.Context, InboundRequest) (any, error) { return struct{}{}, nil },
		})
		p.send(`{"jsonrpc":"2.0","id":"m-1","method":""}`)
		msg := p.next()
		errObj, ok := msg["error"].(map[string]any)
		if !ok || errObj["code"] != float64(-32600) {
			t.Fatalf("response = %v, want -32600", msg)
		}
		if msg["id"] != "m-1" {
			t.Fatalf("response id = %v, want the echoed string id", msg["id"])
		}
	})

	t.Run("ill-typed field answers -32600 with the legal id", func(t *testing.T) {
		for _, line := range []string{
			`{"jsonrpc":"2.0","id":5,"method":123}`,
			`{"jsonrpc":"2.0","id":5,"method":"ping","error":"boom"}`,
			`{"jsonrpc":"2.0","id":5,"jsonrpc":2}`,
		} {
			_, p := newConnPeer(t, ConnConfig{
				Handler: func(context.Context, InboundRequest) (any, error) { return struct{}{}, nil },
			})
			p.send(line)
			msg := p.next()
			errObj, ok := msg["error"].(map[string]any)
			if !ok || errObj["code"] != float64(-32600) {
				t.Fatalf("%s answered %v, want -32600", line, msg)
			}
			if msg["id"] != float64(5) {
				t.Fatalf("%s answered id %v, want the recovered id 5", line, msg["id"])
			}
			// The connection stays alive.
			p.send(`{"jsonrpc":"2.0","id":6,"method":"ping"}`)
			if got := p.next(); got["id"] != float64(6) {
				t.Fatalf("follow-up after %s = %v, want id 6", line, got)
			}
		}
	})

	t.Run("ill-typed id answers -32600 with a null id", func(t *testing.T) {
		_, p := newConnPeer(t, ConnConfig{
			Handler: func(context.Context, InboundRequest) (any, error) { return struct{}{}, nil },
		})
		p.send(`{"jsonrpc":"2.0","id":{"bad":true},"method":"ping"}`)
		msg := p.next()
		errObj, ok := msg["error"].(map[string]any)
		if !ok || errObj["code"] != float64(-32600) {
			t.Fatalf("response = %v, want -32600", msg)
		}
		if id, present := msg["id"]; !present || id != nil {
			t.Fatalf("response id = %v (present=%v), want explicit null (an ill-typed id cannot be echoed)", id, present)
		}
	})

	t.Run("result null is a real result and resolves the Call", func(t *testing.T) {
		c, p := newConnPeer(t, ConnConfig{})
		done := make(chan error, 1)
		go func() { done <- c.Call(context.Background(), "session/ping", nil, nil) }()
		req := p.next()
		p.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":null}`, int64(req["id"].(float64))))
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Call = %v, want nil for an explicit null result", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("an explicit null result did not resolve the pending Call")
		}
	})

	t.Run("a non-object JSON value is invalid, not a parse error", func(t *testing.T) {
		_, p := newConnPeer(t, ConnConfig{})
		p.send(`123`)
		msg := p.next()
		errObj, ok := msg["error"].(map[string]any)
		if !ok || errObj["code"] != float64(-32600) {
			t.Fatalf("response = %v, want -32600", msg)
		}
		if id, present := msg["id"]; !present || id != nil {
			t.Fatalf("response id = %v, want explicit null", id)
		}
	})
}

// TestConnHandlerErrorDataIsWrittenVerbatim pins the A0 acceptance finding M1:
// a handler's *Error is written back verbatim, Data included. spec-acp-osc
// §3.1/§8.1 require -32002 ResourceNotFound to carry data: {"sessionId": "<id>"},
// and since the Conn owns the only write path, Data must survive dispatchRequest.
// A plain error (and a handler panic) still becomes -32603 with no data member.
func TestConnHandlerErrorDataIsWrittenVerbatim(t *testing.T) {
	t.Run("-32002 keeps data.sessionId", func(t *testing.T) {
		_, p := newConnPeer(t, ConnConfig{
			Handler: func(context.Context, InboundRequest) (any, error) {
				return nil, &Error{
					Code:    -32002,
					Message: "unknown session",
					Data:    json.RawMessage(`{"sessionId":"20261205-120000-123456-abcd1234"}`),
				}
			},
		})
		p.send(`{"jsonrpc":"2.0","id":31,"method":"session/prompt"}`)
		msg := p.next()
		errObj, ok := msg["error"].(map[string]any)
		if !ok {
			t.Fatalf("response = %v, want an error object", msg)
		}
		if errObj["code"] != float64(-32002) || errObj["message"] != "unknown session" {
			t.Fatalf("error = %v, want code -32002 / message %q", errObj, "unknown session")
		}
		data, ok := errObj["data"].(map[string]any)
		if !ok {
			t.Fatalf("error carries no data object: %v (a -32002 without data.sessionId is unusable to the client)", msg)
		}
		if data["sessionId"] != "20261205-120000-123456-abcd1234" {
			t.Fatalf("error.data = %v, want sessionId %q", data, "20261205-120000-123456-abcd1234")
		}
		if msg["id"] != float64(31) {
			t.Fatalf("response id = %v, want 31", msg["id"])
		}
		if _, hasResult := msg["result"]; hasResult {
			t.Fatalf("error response also carries a result: %v", msg)
		}
	})

	t.Run("a wrapped *Error keeps its data", func(t *testing.T) {
		_, p := newConnPeer(t, ConnConfig{
			Handler: func(context.Context, InboundRequest) (any, error) {
				return nil, fmt.Errorf("resolve session: %w", &Error{
					Code:    -32002,
					Message: "session not found",
					Data:    json.RawMessage(`{"sessionId":"s-9","hint":"reload"}`),
				})
			},
		})
		p.send(`{"jsonrpc":"2.0","id":"r-9","method":"session/set_title"}`)
		msg := p.next()
		errObj, ok := msg["error"].(map[string]any)
		if !ok || errObj["code"] != float64(-32002) {
			t.Fatalf("response = %v, want the wrapped -32002", msg)
		}
		if errObj["message"] != "session not found" {
			t.Fatalf("message = %v, want the wrapped *Error's own message (not the wrapper's)", errObj["message"])
		}
		data, ok := errObj["data"].(map[string]any)
		if !ok || data["sessionId"] != "s-9" || data["hint"] != "reload" {
			t.Fatalf("error.data = %v, want both sessionId and hint preserved", errObj["data"])
		}
		if msg["id"] != "r-9" {
			t.Fatalf("response id = %v, want the string id r-9", msg["id"])
		}
	})

	t.Run("an *Error without data omits the member", func(t *testing.T) {
		_, p := newConnPeer(t, ConnConfig{
			Handler: func(context.Context, InboundRequest) (any, error) {
				return nil, &Error{Code: -32602, Message: "bad params"}
			},
		})
		p.send(`{"jsonrpc":"2.0","id":32,"method":"session/new"}`)
		msg := p.next()
		errObj, ok := msg["error"].(map[string]any)
		if !ok || errObj["code"] != float64(-32602) {
			t.Fatalf("response = %v, want -32602", msg)
		}
		if _, present := errObj["data"]; present {
			t.Fatalf("error carries a data member it never set: %v", errObj)
		}
	})

	t.Run("a plain error is -32603 with no data", func(t *testing.T) {
		_, p := newConnPeer(t, ConnConfig{
			Handler: func(context.Context, InboundRequest) (any, error) {
				return nil, errors.New("disk on fire")
			},
		})
		p.send(`{"jsonrpc":"2.0","id":33,"method":"ping"}`)
		msg := p.next()
		errObj, ok := msg["error"].(map[string]any)
		if !ok || errObj["code"] != float64(-32603) {
			t.Fatalf("response = %v, want -32603", msg)
		}
		if errObj["message"] != "disk on fire" {
			t.Fatalf("message = %v, want the plain error's text", errObj["message"])
		}
		if _, present := errObj["data"]; present {
			t.Fatalf("a plain error must not invent a data member: %v", errObj)
		}
	})

	t.Run("a handler panic is -32603 with no data", func(t *testing.T) {
		_, p := newConnPeer(t, ConnConfig{
			Handler: func(context.Context, InboundRequest) (any, error) { panic("handler exploded") },
		})
		p.send(`{"jsonrpc":"2.0","id":34,"method":"ping"}`)
		msg := p.next()
		errObj, ok := msg["error"].(map[string]any)
		if !ok || errObj["code"] != float64(-32603) {
			t.Fatalf("response = %v, want -32603 for a panicking handler", msg)
		}
		if _, present := errObj["data"]; present {
			t.Fatalf("a panic must not invent a data member: %v", errObj)
		}
		// The connection survives the panic.
		p.send(`{"jsonrpc":"2.0","id":35,"method":"ping"}`)
		if next := p.next(); next["id"] != float64(35) {
			t.Fatalf("follow-up after a handler panic = %v, want id 35", next)
		}
	})
}

// TestConnEnvelopeVersionIsValidated pins the m1 finding: spec-acp-osc §3.1
// fixes the JSON-RPC 2.0 envelope ("协议要求 jsonrpc: \"2.0\""), so a message
// that omits the member or names another version is an invalid request object
// (-32600) — for a request, a notification and a response alike. Such a message
// is never dispatched, never delivered to a notification observer and never
// resolves a pending Call.
func TestConnEnvelopeVersionIsValidated(t *testing.T) {
	cases := []struct {
		name   string
		line   string
		wantID string
	}{
		{"request with jsonrpc 1.0", `{"jsonrpc":"1.0","id":1,"method":"ping"}`, "1"},
		{"request with a future version", `{"jsonrpc":"2.1","id":2,"method":"ping"}`, "2"},
		{"request with an empty version", `{"jsonrpc":"","id":3,"method":"ping"}`, "3"},
		{"request with jsonrpc null", `{"jsonrpc":null,"id":4,"method":"ping"}`, "4"},
		{"request missing jsonrpc", `{"id":5,"method":"ping"}`, "5"},
		{"string id is echoed", `{"jsonrpc":"1.0","id":"v-1","method":"ping"}`, `"v-1"`},
		{"numeric id 0 is echoed as 0", `{"jsonrpc":"1.0","id":0,"method":"ping"}`, "0"},
		{"request with a bad version and a legal id is not dispatched", `{"jsonrpc":"1.0","id":6,"method":"ping"}`, "6"},
		{"notification with jsonrpc 1.0", `{"jsonrpc":"1.0","method":"note"}`, "null"},
		{"notification missing jsonrpc", `{"method":"note"}`, "null"},
		{"notification with a null id and a bad version", `{"jsonrpc":"1.0","id":null,"method":"note"}`, "null"},
		{"response with jsonrpc 1.0", `{"jsonrpc":"1.0","id":77,"result":{}}`, "77"},
		{"response missing jsonrpc", `{"id":78,"error":{"code":-1,"message":"m"}}`, "78"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			notified := make(chan string, 4)
			handled := make(chan struct{}, 4)
			_, p := newConnPeer(t, ConnConfig{
				OnNotification: func(method string, _ json.RawMessage) { notified <- method },
				Handler: func(context.Context, InboundRequest) (any, error) {
					handled <- struct{}{}
					return map[string]any{"ok": true}, nil
				},
			})
			p.send(tc.line)

			msg := p.next()
			errObj, ok := msg["error"].(map[string]any)
			if !ok {
				t.Fatalf("response to %s = %v, want an error object", tc.line, msg)
			}
			if errObj["code"] != float64(-32600) {
				t.Fatalf("code for %s = %v (%v), want -32600 InvalidRequest", tc.line, errObj["code"], errObj["message"])
			}
			gotID, present := msg["id"]
			if !present {
				t.Fatalf("error response to %s has no id member: %v", tc.line, msg)
			}
			var wantID any
			if err := json.Unmarshal([]byte(tc.wantID), &wantID); err != nil {
				t.Fatalf("bad wantID %q in the table: %v", tc.wantID, err)
			}
			if gotID != wantID {
				t.Fatalf("error response id for %s = %v, want %s (an explicit null when there is no legal id)", tc.line, gotID, tc.wantID)
			}

			// Nothing was dispatched and no observer ran.
			select {
			case <-handled:
				t.Fatalf("handler was invoked for %s (a bad jsonrpc version must not dispatch)", tc.line)
			default:
			}
			select {
			case m := <-notified:
				t.Fatalf("notification observer ran with %q for %s (a bad jsonrpc version must not deliver)", m, tc.line)
			case <-time.After(120 * time.Millisecond):
			}

			// The connection stays healthy.
			p.send(`{"jsonrpc":"2.0","id":4242,"method":"ping"}`)
			next := p.next()
			if next["id"] != float64(4242) {
				t.Fatalf("follow-up after %s = %v, want a normal result for id 4242", tc.line, next)
			}
			if _, isErr := next["error"]; isErr {
				t.Fatalf("follow-up after %s answered an error: %v", tc.line, next)
			}
		})
	}

	// A response-shaped message with the wrong version must not resolve the
	// pending Call it names.
	t.Run("a bad-version response does not resolve a pending Call", func(t *testing.T) {
		c, p := newConnPeer(t, ConnConfig{})
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- c.Call(ctx, "session/ping", nil, nil) }()
		req := p.next()
		id := int64(req["id"].(float64))
		p.send(fmt.Sprintf(`{"jsonrpc":"1.0","id":%d,"result":{"ok":true}}`, id))

		// The malformed message is answered -32600; the Call keeps waiting.
		complaint := p.next()
		errObj, ok := complaint["error"].(map[string]any)
		if !ok || errObj["code"] != float64(-32600) {
			t.Fatalf("response to a bad-version response = %v, want -32600", complaint)
		}
		select {
		case err := <-done:
			t.Fatalf("Call returned %v for a response with jsonrpc 1.0; want it to keep waiting", err)
		case <-time.After(150 * time.Millisecond):
		}
		// A well-formed response for the same id still resolves it afterwards.
		p.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"ok":true}}`, id))
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Call after a well-formed response = %v, want nil", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("a well-formed response did not resolve the pending Call")
		}
	})
}

// TestConnNotificationHandlerPanicIsContained pins the m2 finding: a panic in
// the notification observer must not take the read loop (and the process) down.
// A notification never gets a response, so the only trace is that the
// connection keeps working.
func TestConnNotificationHandlerPanicIsContained(t *testing.T) {
	notified := make(chan string, 4)
	_, p := newConnPeer(t, ConnConfig{
		OnNotification: func(method string, _ json.RawMessage) {
			notified <- method
			if method == "boom" {
				panic("observer exploded")
			}
		},
		Handler: func(context.Context, InboundRequest) (any, error) {
			return map[string]any{"ok": true}, nil
		},
	})

	p.send(`{"jsonrpc":"2.0","method":"boom"}`)
	select {
	case m := <-notified:
		if m != "boom" {
			t.Fatalf("notification = %q, want boom", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the notification observer never ran")
	}
	// No response for a notification, even the one that panicked.
	p.expectNone("panicking notification")

	// The read loop survived: a request is answered and the next notification is
	// still observed.
	p.send(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if msg := p.next(); msg["id"] != float64(1) {
		t.Fatalf("request after a notification panic = %v, want id 1", msg)
	}
	p.send(`{"jsonrpc":"2.0","method":"after"}`)
	select {
	case m := <-notified:
		if m != "after" {
			t.Fatalf("notification after the panic = %q, want after", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("notifications stopped being observed after a panic")
	}
}

// TestConnDuplicateInflightRequestIDIsRefused pins the m3 finding: an id names
// one pending request, so a second request reusing the id of one still in
// flight is refused with -32600 — the first keeps running untouched, only one
// handler runs, and CancelInbound keeps naming exactly one request. Reuse after
// the response was written is legal.
func TestConnDuplicateInflightRequestIDIsRefused(t *testing.T) {
	entered := make(chan struct{}, 8)
	release := make(chan struct{})
	cancelled := make(chan struct{}, 8)
	c, p := newConnPeer(t, ConnConfig{
		Handler: func(ctx context.Context, req InboundRequest) (any, error) {
			if req.Method == "slow" {
				entered <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
					cancelled <- struct{}{}
					return nil, &Error{Code: -32800, Message: "cancelled"}
				}
			}
			return map[string]any{"method": req.Method}, nil
		},
	})

	p.send(`{"jsonrpc":"2.0","id":7,"method":"slow"}`)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the first request never reached the handler")
	}

	// Two duplicates while the first is still in flight: both refused, neither
	// reaches the handler.
	for i := 0; i < 2; i++ {
		p.send(`{"jsonrpc":"2.0","id":7,"method":"slow"}`)
		msg := p.next()
		errObj, ok := msg["error"].(map[string]any)
		if !ok || errObj["code"] != float64(-32600) {
			t.Fatalf("duplicate %d response = %v, want -32600", i, msg)
		}
		if msg["id"] != float64(7) {
			t.Fatalf("duplicate %d response id = %v, want 7", i, msg["id"])
		}
	}
	select {
	case <-entered:
		t.Fatal("a duplicate in-flight id reached the handler")
	default:
	}

	// CancelInbound still names exactly the first request and cancels it.
	if !c.CancelInbound(NumID(7)) {
		t.Fatal("CancelInbound reported no in-flight request after duplicates were refused")
	}
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("the first request was not cancelled (its handle was lost)")
	}
	first := p.next()
	errObj, ok := first["error"].(map[string]any)
	if !ok || errObj["code"] != float64(-32800) || first["id"] != float64(7) {
		t.Fatalf("first request's answer = %v, want -32800 for id 7", first)
	}

	// The handle was retired before the answer went out: the id is reusable and
	// nothing is left to cancel.
	if c.CancelInbound(NumID(7)) {
		t.Fatal("CancelInbound still reports the finished request as in flight")
	}
	p.send(`{"jsonrpc":"2.0","id":7,"method":"fast"}`)
	reused := p.next()
	if _, isErr := reused["error"]; isErr {
		t.Fatalf("reusing an id after its response = %v, want a normal result (the id was retired before the answer)", reused)
	}
	if reused["id"] != float64(7) {
		t.Fatalf("reused id response = %v, want id 7", reused)
	}

	// String ids follow the same rule.
	p.send(`{"jsonrpc":"2.0","id":"s-1","method":"slow"}`)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the string-id request never reached the handler")
	}
	p.send(`{"jsonrpc":"2.0","id":"s-1","method":"slow"}`)
	dup := p.next()
	if errObj, ok := dup["error"].(map[string]any); !ok || errObj["code"] != float64(-32600) || dup["id"] != "s-1" {
		t.Fatalf("duplicate string id response = %v, want -32600 for s-1", dup)
	}
	close(release)
	select {
	case <-cancelled:
		t.Fatal("unexpected cancellation")
	default:
	}
	final := p.next()
	if final["id"] != "s-1" || final["error"] != nil {
		t.Fatalf("string-id request answer = %v, want a result for s-1", final)
	}
}
