// This file is the SSE test client: it reads text/event-stream from a live
// /v2/events connection, parses the framing (§5.2) and hands the tests the raw
// frames plus decoded view of each one. It also fails a test on framing
// violations (an `event:` field, an id on an unsequenced frame).
package hosthttp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
)

// errSSETimeout is returned when no frame arrived within the caller's bound.
var errSSETimeout = errors.New("sse: no frame before the timeout")

// sseFrame is one dispatched SSE block: an `id:` line (optional), a `data:`
// line (zero for a comment-only block) and a `: comment` line (the keep-alive).
type sseFrame struct {
	ID      string
	HasID   bool
	Data    string
	Comment string
}

// sseClient reads one /v2/events stream.
type sseClient struct {
	t      *testing.T
	resp   *http.Response
	reader *bufio.Reader
	cancel context.CancelFunc
	retry  string
	closed bool
}

// openSSE opens GET /v2/events and requires the stream to be established (HTTP
// 200 with text/event-stream). Error answers are asserted through do() instead.
func openSSE(t *testing.T, client *http.Client, base, path string, headers map[string]string) *sseClient {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		cancel()
		t.Fatalf("build GET %s: %v", path, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("GET %s: %v", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()
		t.Fatalf("GET %s: HTTP %d, want 200 (body %q)", path, resp.StatusCode, truncate(body, 200))
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()
		t.Fatalf("GET %s: Content-Type %q, want text/event-stream", path, ct)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-cache") {
		resp.Body.Close()
		cancel()
		t.Fatalf("GET %s: Cache-Control %q, want no-cache", path, cc)
	}
	c := &sseClient{t: t, resp: resp, reader: bufio.NewReader(resp.Body), cancel: cancel}
	t.Cleanup(c.close)
	return c
}

// close cancels the request and closes the body, ending the stream from the
// client side like a browser tab being closed.
func (c *sseClient) close() {
	if c.closed {
		return
	}
	c.closed = true
	c.cancel()
	c.resp.Body.Close()
}

// next reads one SSE frame, bounded by timeout. On a timeout the stream is
// closed so the reader goroutine cannot leak.
func (c *sseClient) next(timeout time.Duration) (sseFrame, error) {
	type result struct {
		f   sseFrame
		err error
	}
	ch := make(chan result, 1)
	go func() {
		f, err := c.readFrame()
		ch <- result{f, err}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		return res.f, res.err
	case <-timer.C:
		c.close()
		return sseFrame{}, errSSETimeout
	}
}

// nextFrame requires one frame within timeout, failing the test otherwise.
func (c *sseClient) nextFrame(timeout time.Duration) sseFrame {
	c.t.Helper()
	f, err := c.next(timeout)
	if err != nil {
		c.t.Fatalf("read SSE frame: %v", err)
	}
	return f
}

// readFrame reads one SSE block. It fails the test on an `event:` field (the
// protocol forbids it: the event type lives in the JSON payload, §5.2).
func (c *sseClient) readFrame() (sseFrame, error) {
	var (
		frame      sseFrame
		dataLines  []string
		hasData    bool
		hasComment bool
	)
	for {
		line, err := c.reader.ReadString('\n')
		if err != nil && line == "" {
			return sseFrame{}, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			// Block delimiter: dispatch what we have, or keep reading when the
			// block held nothing (a bare retry or an empty line).
			if hasData || hasComment || frame.HasID {
				if hasData {
					frame.Data = strings.Join(dataLines, "\n")
				}
				if hasComment {
					frame.Comment = "ping"
				}
				return frame, nil
			}
			if err != nil {
				return sseFrame{}, err
			}
			continue
		}
		if err != nil {
			return sseFrame{}, err
		}
		switch {
		case strings.HasPrefix(line, ":"):
			hasComment = true
			if comment := strings.TrimSpace(strings.TrimPrefix(line, ":")); comment != "ping" {
				c.t.Errorf("SSE keep-alive comment %q, want \": ping\"", line)
			}
		case strings.HasPrefix(line, "id:"):
			frame.ID = strings.TrimSpace(strings.TrimPrefix(line, "id:"))
			frame.HasID = true
		case strings.HasPrefix(line, "data:"):
			v := strings.TrimPrefix(line, "data:")
			v = strings.TrimPrefix(v, " ")
			dataLines = append(dataLines, v)
			hasData = true
		case strings.HasPrefix(line, "event:"):
			c.t.Errorf("SSE frame carried a forbidden event: field: %q", line)
		case strings.HasPrefix(line, "retry:"):
			c.retry = strings.TrimSpace(strings.TrimPrefix(line, "retry:"))
		default:
			c.t.Errorf("unrecognised SSE line: %q", line)
		}
	}
}

// nextData returns the next frame that carries a data payload, skipping the
// keep-alive comment frames.
func (c *sseClient) nextData(timeout time.Duration) sseFrame {
	c.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			c.t.Fatalf("no data frame within %v", timeout)
		}
		f, err := c.next(remaining)
		if err != nil {
			c.t.Fatalf("read SSE frame: %v", err)
		}
		if f.Comment != "" && f.Data == "" {
			continue
		}
		return f
	}
}

// wireNotification is a decoded JSON-RPC notification read from an SSE frame:
// either an `event` notification (control or event) or a reverse request.
type wireNotification struct {
	JSONRPC string `json:"jsonrpc"`
	ID      string `json:"id"`
	Method  string `json:"method"`
	Params  struct {
		Type      string          `json:"type"`
		SessionID string          `json:"sessionId"`
		Epoch     string          `json:"epoch"`
		Seq       uint64          `json:"seq"`
		RunID     string          `json:"runId"`
		Data      json.RawMessage `json:"data"`
	} `json:"params"`
}

// decodeNotification parses a data frame as a JSON-RPC notification.
func decodeNotification(t *testing.T, frame sseFrame) wireNotification {
	t.Helper()
	var n wireNotification
	if err := json.Unmarshal([]byte(frame.Data), &n); err != nil {
		t.Fatalf("decode SSE frame %s: %v", frame.Data, err)
	}
	return n
}

// decodeReverseRequest parses a data frame as a server reverse request.
func decodeReverseRequest(t *testing.T, frame sseFrame) reverseRequest {
	t.Helper()
	var r reverseRequest
	if err := json.Unmarshal([]byte(frame.Data), &r); err != nil {
		t.Fatalf("decode reverse request %s: %v", frame.Data, err)
	}
	return r
}

// assertSequencedID checks the id line of a sequenced event frame equals
// "<epoch>:<seq>", and that its payload carries the same epoch and seq.
func assertSequencedID(t *testing.T, frame sseFrame, n wireNotification) {
	t.Helper()
	if !frame.HasID {
		t.Fatalf("sequenced event %s carries no SSE id line", n.Params.Type)
	}
	wantID := n.Params.Epoch + ":" + itoa(n.Params.Seq)
	if frame.ID != wantID {
		t.Fatalf("SSE id %q, want %q", frame.ID, wantID)
	}
	if n.Params.Epoch == "" || n.Params.Seq == 0 {
		t.Fatalf("sequenced event %s has epoch %q seq %d", n.Params.Type, n.Params.Epoch, n.Params.Seq)
	}
}

// assertNoIDLine checks that an unsequenced frame (control notification or
// reverse request) carries no SSE id line (§5.2).
func assertNoIDLine(t *testing.T, frame sseFrame) {
	t.Helper()
	if frame.HasID {
		t.Fatalf("unsequenced frame carried an SSE id line %q", frame.ID)
	}
}

// itoa renders a uint64 for id assertions.
func itoa(n uint64) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// waitForNotification reads frames until one carries the wanted type (skipping
// heartbeats). It returns the frame and its decoded notification.
func (c *sseClient) waitForNotification(typ string, timeout time.Duration) (sseFrame, wireNotification) {
	c.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		frame := c.nextData(time.Until(deadline))
		n := decodeNotification(c.t, frame)
		if n.Params.Type == typ {
			return frame, n
		}
	}
}

// assertEventType fails unless the frame is an `event` notification of type.
func assertEventType(t *testing.T, frame sseFrame, n wireNotification, want string) {
	t.Helper()
	if n.Method != hostapi.MethodEvent {
		t.Fatalf("frame method %q, want %q", n.Method, hostapi.MethodEvent)
	}
	if n.Params.Type != want {
		t.Fatalf("event type %q, want %q (data %s)", n.Params.Type, want, truncate(n.Params.Data, 200))
	}
}
