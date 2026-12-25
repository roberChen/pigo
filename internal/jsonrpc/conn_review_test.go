package jsonrpc

// Independent A0 review tests for the bidirectional connection (spec-acp-osc
// §3.1, §7 A0 item 1, §8.1 "协议/传输"). They complement conn_test.go with the
// rules that file does not pin:
//
//   - concurrent writers never interleave halves of two messages (each Write is
//     exactly one JSON line, even under heavy Call + Notify + handler traffic);
//   - an unknown or expired response is dropped without disturbing the
//     connection;
//   - the line cap is configurable (64 MiB for ACP, 16 MiB default) and the
//     boundary is exact; an overlong line never reaches the handler and never
//     produces a truncated message;
//   - cancelling the Serve context closes the connection, fails pending calls
//     with ErrClosed and cancels in-flight handler contexts;
//   - malformed envelopes are answered with the right error code (the last test
//     records the two dispositions found to disagree with §3.1).

import (
	"bytes"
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

// lineSink is the io.Writer the Conn side writes to. It behaves like a real peer
// reading a byte stream: it swallows each Write in small chunks (with a yield
// between them), reassembles lines by newline, and hands each complete line to a
// buffered channel. mirror, when set, is called with each line so a test can
// answer outbound requests without stealing lines from the channel the assertions
// read.
//
// The chunking is what makes the sink able to detect a missing write lock: two
// unsynchronized writers' chunks interleave in the shared stream and the
// reassembled line is no longer valid JSON, which the sink reports as a failure.
type lineSink struct {
	t      *testing.T
	out    chan string
	mirror chan string
	mu     sync.Mutex
	stream []byte
	closed bool
}

func newLineSink(t *testing.T) *lineSink {
	return &lineSink{t: t, out: make(chan string, 4096)}
}

// sinkChunkSize and sinkChunkDelay shape the short-write simulation: small
// enough that a few-hundred-byte message takes several chunks, short enough that
// the whole test stays well under a second.
const (
	sinkChunkSize  = 64
	sinkChunkDelay = 50 * time.Microsecond
)

func (s *lineSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return 0, io.ErrClosedPipe
	}
	for off := 0; off < len(p); off += sinkChunkSize {
		end := off + sinkChunkSize
		if end > len(p) {
			end = len(p)
		}
		s.mu.Lock()
		s.stream = append(s.stream, p[off:end]...)
		for {
			idx := bytes.IndexByte(s.stream, '\n')
			if idx < 0 {
				break
			}
			line := string(bytes.TrimRight(s.stream[:idx], "\r"))
			s.stream = s.stream[idx+1:]
			s.deliverLocked(line)
		}
		s.mu.Unlock()
		time.Sleep(sinkChunkDelay)
	}
	return len(p), nil
}

// deliverLocked validates one reassembled line and publishes it. The caller holds
// s.mu, so the channel sends must not block: out and mirror are generously
// buffered and mirror is only set on tests that drain it.
func (s *lineSink) deliverLocked(line string) {
	if !strings.HasPrefix(line, "{") || !json.Valid([]byte(line)) {
		s.t.Errorf("reassembled line is not a JSON object (interleaved writers?): %q", line)
		return
	}
	select {
	case s.out <- line:
	default:
		s.t.Errorf("line sink overflow; dropped %q", line)
	}
	if s.mirror != nil {
		select {
		case s.mirror <- line:
		default:
			s.t.Errorf("mirror overflow; dropped %q", line)
		}
	}
}

// finish asserts the stream ended on a line boundary (no half-written message).
func (s *lineSink) finish() {
	s.t.Helper()
	s.mu.Lock()
	rest := string(s.stream)
	s.mu.Unlock()
	if rest != "" {
		s.t.Errorf("%d trailing bytes after the last newline: %q", len(rest), rest)
	}
}

func (s *lineSink) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}

// harness wires a Conn to an in-memory peer: inbound lines are written to a pipe
// the Conn's reader consumes, outbound lines land in the sink channel.
type harness struct {
	t         *testing.T
	conn      *Conn
	inW       *io.PipeWriter
	sink      *lineSink
	sendMu    sync.Mutex
	serveDone chan error
}

func newHarness(t *testing.T, cfg ConnConfig) *harness {
	t.Helper()
	inR, inW := io.Pipe()
	sink := newLineSink(t)
	cfg.Reader = inR
	cfg.Writer = sink
	c := NewConn(cfg)
	h := &harness{t: t, conn: c, inW: inW, sink: sink, serveDone: make(chan error, 1)}
	go func() { h.serveDone <- c.Serve(context.Background()) }()
	t.Cleanup(func() {
		_ = c.Close()
		_ = inW.Close()
		_ = inR.Close()
	})
	return h
}

// send writes one raw line to the connection.
func (h *harness) send(line string) {
	h.t.Helper()
	h.sendMu.Lock()
	defer h.sendMu.Unlock()
	if _, err := io.WriteString(h.inW, line+"\n"); err != nil {
		h.t.Fatalf("peer write: %v", err)
	}
}

// next returns the next raw line the connection wrote, or fails on timeout.
func (h *harness) next(timeout time.Duration) string {
	h.t.Helper()
	select {
	case line := <-h.sink.out:
		return line
	case <-time.After(timeout):
		h.t.Fatalf("timed out after %s waiting for a line from the connection", timeout)
		return ""
	}
}

// expectSilence asserts the connection writes nothing for the window.
func (h *harness) expectSilence(window time.Duration, what string) {
	h.t.Helper()
	select {
	case line := <-h.sink.out:
		h.t.Fatalf("%s produced a line: %s", what, line)
	case <-time.After(window):
	}
}

// TestReviewConcurrentWritesAreSingleLineAtomic hammers the connection from many
// goroutines at once: Notify calls, Call calls (whose responses the peer sends
// back), and inbound requests whose handlers answer concurrently. Every Write
// must be one complete JSON line (lineSink fails the test otherwise), every call
// must correlate to its own id, and every inbound request must be answered.
func TestReviewConcurrentWritesAreSingleLineAtomic(t *testing.T) {
	h := newHarness(t, ConnConfig{
		Handler: func(_ context.Context, req InboundRequest) (any, error) {
			return map[string]any{"seq": req.Seq, "method": req.Method}, nil
		},
	})
	h.sink.mirror = make(chan string, 4096)

	// The peer answers every outbound request (a mirrored line with an id and a
	// method) with a result so the callers return.
	stop := make(chan struct{})
	responderDone := make(chan struct{})
	go func() {
		defer close(responderDone)
		for {
			select {
			case <-stop:
				return
			case line := <-h.sink.mirror:
				var msg struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
				}
				if err := json.Unmarshal([]byte(line), &msg); err != nil {
					t.Errorf("connection wrote invalid JSON: %q (%v)", line, err)
					continue
				}
				if msg.Method == "" || len(msg.ID) == 0 {
					continue // a notification or a response; nothing to answer
				}
				h.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"echo":true}}`, msg.ID))
			}
		}
	}()

	const writers = 8
	const notifyPerWriter = 25
	const callPerWriter = 8
	var wg sync.WaitGroup
	callErrs := make(chan error, writers*callPerWriter)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < notifyPerWriter; i++ {
				if err := h.conn.Notify("session/update", map[string]any{
					"writer": w, "n": i, "pad": strings.Repeat("x", 256),
				}); err != nil {
					t.Errorf("Notify: %v", err)
					return
				}
			}
			for i := 0; i < callPerWriter; i++ {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				var out struct {
					Echo bool `json:"echo"`
				}
				err := h.conn.Call(ctx, "session/ping", map[string]any{"writer": w, "n": i}, &out)
				cancel()
				if err == nil && !out.Echo {
					err = fmt.Errorf("call result did not decode: %+v", out)
				}
				callErrs <- err
			}
		}(w)
	}

	// Inbound requests from the peer are handled concurrently while all of the
	// above is going on.
	const inbound = 20
	for i := 0; i < inbound; i++ {
		h.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":"in-%d","method":"session/observe"}`, i))
	}
	wg.Wait()
	close(callErrs)
	for err := range callErrs {
		if err != nil {
			t.Fatalf("Call under concurrent traffic: %v", err)
		}
	}

	// Every inbound request must be answered exactly once; every line on the
	// channel has already been validated as one JSON line by the sink.
	deadline := time.After(5 * time.Second)
	seenInbound := map[string]bool{}
	for len(seenInbound) < inbound {
		select {
		case line := <-h.sink.out:
			var msg struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if err := json.Unmarshal([]byte(line), &msg); err != nil {
				t.Fatalf("invalid JSON under concurrent writes: %q (%v)", line, err)
			}
			if msg.Method == "" && bytes.HasPrefix(msg.ID, []byte(`"in-`)) {
				id := string(bytes.Trim(msg.ID, `"`))
				if seenInbound[id] {
					t.Fatalf("duplicate response for inbound id %s", id)
				}
				seenInbound[id] = true
			}
		case <-deadline:
			t.Fatalf("only %d/%d inbound responses arrived", len(seenInbound), inbound)
		}
	}
	h.sink.finish()
	close(stop)
	<-responderDone
}

// TestReviewUnknownAndExpiredResponsesAreDropped pins that a response nobody is
// waiting for (an id never sent, and a response with no id at all) is dropped
// silently and leaves the connection fully usable.
func TestReviewUnknownAndExpiredResponsesAreDropped(t *testing.T) {
	h := newHarness(t, ConnConfig{
		Handler: func(context.Context, InboundRequest) (any, error) {
			return map[string]any{"ok": true}, nil
		},
	})

	h.send(`{"jsonrpc":"2.0","id":424242,"result":{"stale":true}}`)
	h.send(`{"jsonrpc":"2.0","result":{"no-id":true}}`)
	h.send(`{"jsonrpc":"2.0","id":"never-sent","error":{"code":-32603,"message":"late"}}`)
	h.expectSilence(200*time.Millisecond, "unknown/expired responses")

	// Still healthy: an inbound request is answered normally.
	h.send(`{"jsonrpc":"2.0","id":5,"method":"ping"}`)
	line := h.next(3 * time.Second)
	var msg map[string]any
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		t.Fatalf("response is not JSON: %q", line)
	}
	if msg["id"] != float64(5) {
		t.Fatalf("response = %v, want id 5", msg)
	}
}

// TestReviewLineCapIsConfigurable pins the two caps §3.1 names: the 16 MiB
// default and the 64 MiB an ACP connection configures. It also checks that a
// large line under the raised cap really is accepted (the cap is not merely
// stored), and that the boundary is exact: a line of exactly max bytes including
// its newline is accepted, one byte more is fatal.
func TestReviewLineCapIsConfigurable(t *testing.T) {
	if DefaultMaxLineBytes != 16<<20 {
		t.Fatalf("DefaultMaxLineBytes = %d, want 16 MiB (%d)", DefaultMaxLineBytes, 16<<20)
	}
	big := NewConn(ConnConfig{MaxLineBytes: 64 << 20})
	if big.maxLineBytes != 64<<20 {
		t.Fatalf("configured max line = %d, want 64 MiB (%d)", big.maxLineBytes, 64<<20)
	}
	if def := NewConn(ConnConfig{}); def.maxLineBytes != DefaultMaxLineBytes {
		t.Fatalf("default max line = %d, want %d", def.maxLineBytes, DefaultMaxLineBytes)
	}

	// A large line (1 MiB) must pass a 64 MiB connection unharmed.
	t.Run("large line under 64 MiB", func(t *testing.T) {
		h := newHarness(t, ConnConfig{
			MaxLineBytes: 64 << 20,
			Handler: func(_ context.Context, req InboundRequest) (any, error) {
				var params struct {
					Blob string `json:"blob"`
				}
				_ = json.Unmarshal(req.Params, &params)
				return map[string]any{"len": len(params.Blob)}, nil
			},
		})
		blob := strings.Repeat("b", 1<<20)
		h.send(`{"jsonrpc":"2.0","id":1,"method":"ping","params":{"blob":"` + blob + `"}}`)
		line := h.next(10 * time.Second)
		if !strings.Contains(line, `"len":1048576`) {
			t.Fatalf("large-line response = %.120s..., want len 1048576", line)
		}
	})

	// Exact boundary: the cap counts the terminating newline (the delimiter is
	// part of the bytes the reader consumes), so cap-1 payload bytes fit.
	t.Run("exact boundary", func(t *testing.T) {
		const cap0 = 256
		base := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
		padTo := cap0 - 1 - len(base) // payload bytes; +1 for '\n' == cap0
		if padTo < 0 {
			t.Fatalf("test is mis-sized: base %d > cap %d", len(base), cap0)
		}
		okLine := base + strings.Repeat(" ", padTo)
		if len(okLine)+1 != cap0 {
			t.Fatalf("test payload is %d bytes (+newline %d), want exactly %d", len(okLine), len(okLine)+1, cap0)
		}

		h := newHarness(t, ConnConfig{
			MaxLineBytes: cap0,
			Handler: func(context.Context, InboundRequest) (any, error) {
				return map[string]any{"fits": true}, nil
			},
		})
		h.send(okLine)
		line := h.next(3 * time.Second)
		if !strings.Contains(line, `"fits":true`) {
			t.Fatalf("boundary line response = %s, want a normal result", line)
		}

		// One byte over: the same request plus one padding space is fatal.
		h2 := newHarness(t, ConnConfig{
			MaxLineBytes: cap0,
			Handler: func(context.Context, InboundRequest) (any, error) {
				t.Error("handler was invoked for an overlong line")
				return struct{}{}, nil
			},
		})
		h2.send(okLine + " ")
		errLine := h2.next(3 * time.Second)
		var msg map[string]any
		if err := json.Unmarshal([]byte(errLine), &msg); err != nil {
			t.Fatalf("overlong response is not JSON: %q", errLine)
		}
		errObj, ok := msg["error"].(map[string]any)
		if !ok || errObj["code"] != float64(-32700) {
			t.Fatalf("overlong response = %s, want -32700", errLine)
		}
		if id, present := msg["id"]; !present || id != nil {
			t.Fatalf("overlong response id = %v (present=%v), want explicit null", id, present)
		}
	})
}

// TestReviewOverlongLineIsNotTruncatedNorDispatched pins the fatal line-cap
// contract from the handler's side: the overlong request is never handed to the
// handler (a truncation bug would deliver a mangled request), exactly one error
// frame is written, and the connection is then closed.
func TestReviewOverlongLineIsNotTruncatedNorDispatched(t *testing.T) {
	calls := make(chan InboundRequest, 4)
	h := newHarness(t, ConnConfig{
		MaxLineBytes: 200,
		Handler: func(_ context.Context, req InboundRequest) (any, error) {
			calls <- req
			return struct{}{}, nil
		},
	})

	overlong := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"blob":"` + strings.Repeat("y", 4096) + `"}}`
	h.send(overlong)

	line := h.next(3 * time.Second)
	var msg map[string]any
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		t.Fatalf("overlong response is not JSON: %q", line)
	}
	errObj, ok := msg["error"].(map[string]any)
	if !ok || errObj["code"] != float64(-32700) {
		t.Fatalf("overlong response = %s, want -32700", line)
	}
	if id, present := msg["id"]; !present || id != nil {
		t.Fatalf("overlong response id = %v (present=%v), want explicit null", id, present)
	}
	// A truncation bug would hand the handler a shorter request (or write a second
	// response); neither may happen.
	select {
	case req := <-calls:
		t.Fatalf("handler was invoked with %+v for an overlong line; the line must not be truncated and dispatched", req)
	case <-time.After(200 * time.Millisecond):
	}
	h.expectSilence(200*time.Millisecond, "overlong line")

	// The connection is shut down: a new outbound call reports ErrClosed.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := h.conn.Call(ctx, "ping", nil, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("Call after an overlong line = %v, want ErrClosed", err)
	}
}

// TestReviewServeContextCancelClosesConnection pins that cancelling the context
// handed to Serve is a shutdown: the connection closes, pending calls resolve
// with ErrClosed, and in-flight handlers see their context cancelled.
func TestReviewServeContextCancelClosesConnection(t *testing.T) {
	inR, inW := io.Pipe()
	defer inW.Close()
	sink := newLineSink(t)
	entered := make(chan struct{})
	handlerDone := make(chan error, 1)
	c := NewConn(ConnConfig{
		Reader: inR,
		Writer: sink,
		Handler: func(ctx context.Context, req InboundRequest) (any, error) {
			close(entered)
			<-ctx.Done()
			handlerDone <- ctx.Err()
			return nil, &Error{Code: -32800, Message: "cancelled"}
		},
	})
	serveCtx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() { serveDone <- c.Serve(serveCtx) }()
	t.Cleanup(func() { _ = c.Close(); _ = inR.Close() })

	// One long-lived handler and one pending outbound call.
	if _, err := io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"session/load"}`+"\n"); err != nil {
		t.Fatalf("peer write: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("handler never started")
	}
	callDone := make(chan error, 1)
	go func() { callDone <- c.Call(context.Background(), "session/request_permission", nil, nil) }()

	// Let the outbound request reach the sink.
	select {
	case <-sink.out:
	case <-time.After(3 * time.Second):
		t.Fatal("outbound call was never written")
	}

	cancel()
	select {
	case err := <-callDone:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("pending Call after ctx cancel = %v, want ErrClosed", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("pending Call did not return after the Serve context was cancelled")
	}
	select {
	case err := <-handlerDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("in-flight handler ctx err = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight handler context was not cancelled")
	}
	select {
	case <-serveDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return after the context was cancelled")
	}
}

// TestSpecFinding_MalformedMessageDisposition records how the connection answers
// messages that are valid JSON but not valid JSON-RPC. spec-acp-osc §3.1 assigns
// -32600 InvalidRequest to "非法请求对象" and -32700 ParseError to "非法 JSON /
// 超限行", so each case below asserts the spec's code. Failures here are
// implementation defects, not test bugs.
func TestSpecFinding_MalformedMessageDisposition(t *testing.T) {
	t.Run("object with neither method nor result nor error is InvalidRequest", func(t *testing.T) {
		h := newHarness(t, ConnConfig{
			Handler: func(context.Context, InboundRequest) (any, error) { return struct{}{}, nil },
		})
		h.send(`{"jsonrpc":"2.0","id":9}`)
		line := h.next(1 * time.Second)
		var msg map[string]any
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			t.Fatalf("response is not JSON: %q", line)
		}
		errObj, ok := msg["error"].(map[string]any)
		if !ok || errObj["code"] != float64(-32600) {
			t.Fatalf("response to %s = %s, want -32600 InvalidRequest", `{"jsonrpc":"2.0","id":9}`, line)
		}
	})

	t.Run("malformed object must not resolve a pending outbound call as success", func(t *testing.T) {
		h := newHarness(t, ConnConfig{})
		ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- h.conn.Call(ctx, "session/request_permission", nil, nil) }()
		reqLine := h.next(3 * time.Second)
		var req struct {
			ID int64 `json:"id"`
		}
		if err := json.Unmarshal([]byte(reqLine), &req); err != nil || req.ID == 0 {
			t.Fatalf("outbound request = %s (id %d), want a numeric id", reqLine, req.ID)
		}
		// A message with only that id: neither a request nor a response.
		h.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d}`, req.ID))
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("Call returned success for a message carrying neither result nor error")
			}
			t.Fatalf("Call returned %v for a malformed message; want it to keep waiting for a real response", err)
		case <-time.After(150 * time.Millisecond):
			// Correct: still waiting for an actual result/error.
		}
	})

	t.Run("valid JSON with an ill-typed field is InvalidRequest not ParseError", func(t *testing.T) {
		h := newHarness(t, ConnConfig{
			Handler: func(context.Context, InboundRequest) (any, error) { return struct{}{}, nil },
		})
		h.send(`{"jsonrpc":"2.0","id":5,"method":123}`)
		line := h.next(1 * time.Second)
		var msg map[string]any
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			t.Fatalf("response is not JSON: %q", line)
		}
		errObj, ok := msg["error"].(map[string]any)
		if !ok {
			t.Fatalf("response = %s, want an error object", line)
		}
		if errObj["code"] != float64(-32600) {
			t.Fatalf("ill-typed method response = %s, want -32600 InvalidRequest (valid JSON, invalid request object), not -32700 ParseError", line)
		}
	})
}
