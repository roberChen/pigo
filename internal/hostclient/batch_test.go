// This file tests the client's batch support (spec-host-standard-interface
// §4.1, §4.2, §7.1): CallBatch writes one batch array, the read loop accepts a
// batch response array line, members are matched by id and returned in request
// order, a member error stays with its member, and the connection survives both.
package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
)

// batchItems pulls the frames of one batch out of the host's log, in the order
// the items appeared inside the array line.
func batchItems(t *testing.T, h *scriptedHost, method string) []frame {
	t.Helper()
	var out []frame
	for _, r := range h.receivedFrames() {
		if r.F.Method == method {
			out = append(out, r.F)
		}
	}
	return out
}

// TestCallBatchOneArrayLineAndResultsInRequestOrder pins §4.1: CallBatch writes
// the requests as one JSON array line with one id each, the read loop accepts
// the answer as one array line, responses are matched by id even out of order,
// and a member error stays on its member without failing the batch.
func TestCallBatchOneArrayLineAndResultsInRequestOrder(t *testing.T) {
	h, dir := newScriptedHost(t)
	answered := make(chan struct{}, 3)
	h.on("batch.echo", func(c *scriptedConn, f frame) { answered <- struct{}{} })
	c := connectScripted(t, dir)
	conn := h.firstConn()

	type callOut struct {
		res []BatchResult
		err error
	}
	done := make(chan callOut, 1)
	go func() {
		res, err := c.CallBatch(context.Background(), []BatchRequest{
			{Method: "batch.echo", Params: map[string]int{"n": 1}},
			{Method: "batch.echo", Params: map[string]int{"n": 2}},
			{Method: "batch.echo", Params: map[string]int{"n": 3}},
		})
		done <- callOut{res, err}
	}()

	for i := 0; i < 3; i++ {
		select {
		case <-answered:
		case <-time.After(10 * time.Second):
			t.Fatalf("the host saw %d batch items, want 3", i)
		}
	}
	items := batchItems(t, h, "batch.echo")
	if len(items) != 3 {
		t.Fatalf("host saw %d batch.echo items, want 3", len(items))
	}
	// All three arrived on one array line carrying distinct ids.
	var rawLine string
	for _, r := range h.receivedFrames() {
		if r.F.Method == "batch.echo" {
			rawLine = r.Raw
			break
		}
	}
	if !strings.HasPrefix(rawLine, "[") {
		t.Fatalf("batch line = %q, want a JSON array", rawLine)
	}
	var wireReqs []hostapi.Request
	if err := json.Unmarshal([]byte(rawLine), &wireReqs); err != nil {
		t.Fatalf("batch line is not an array of requests: %v (%q)", err, rawLine)
	}
	if len(wireReqs) != 3 {
		t.Fatalf("batch line holds %d requests, want 3", len(wireReqs))
	}
	seen := map[string]bool{}
	for _, r := range wireReqs {
		id := string(r.ID)
		if id == "" || id == "null" || seen[id] {
			t.Fatalf("batch ids must be present and distinct, got %q (all: %v)", id, wireReqs)
		}
		seen[id] = true
	}

	// Answer as one array line, in reverse order, with the middle member an error.
	respond := func(id json.RawMessage, n int) map[string]any {
		return map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]int{"n": n}}
	}
	fail := map[string]any{
		"jsonrpc": "2.0",
		"id":      items[1].ID,
		"error":   map[string]any{"code": -32000, "message": "boom"},
	}
	conn.writeJSON([]any{respond(items[2].ID, 3), fail, respond(items[0].ID, 1)})

	var out callOut
	select {
	case out = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("CallBatch did not return")
	}
	if out.err != nil {
		t.Fatalf("CallBatch: %v", out.err)
	}
	if len(out.res) != 3 {
		t.Fatalf("CallBatch returned %d results, want 3", len(out.res))
	}
	decodeN := func(i int) int {
		t.Helper()
		if out.res[i].Err != nil {
			t.Fatalf("result %d: unexpected error %v", i, out.res[i].Err)
		}
		var v struct {
			N int `json:"n"`
		}
		if err := json.Unmarshal(out.res[i].Result, &v); err != nil {
			t.Fatalf("result %d: decode %s: %v", i, out.res[i].Result, err)
		}
		return v.N
	}
	if got := []int{decodeN(0), decodeN(2)}; got[0] != 1 || got[1] != 3 {
		t.Fatalf("results out of request order: %v, want [1 _ 3]", got)
	}
	var we *hostapi.WireError
	if !errors.As(out.res[1].Err, &we) {
		t.Fatalf("middle result error = %v, want *hostapi.WireError", out.res[1].Err)
	}
	if we.Code != -32000 || we.Message != "boom" {
		t.Fatalf("middle result error = %+v, want -32000 boom", we)
	}
	if len(out.res[1].Result) != 0 {
		t.Fatalf("errored member carries a result: %s", out.res[1].Result)
	}

	// The batch answer did not disturb the connection: a plain call still works.
	h.on("test.small", func(c *scriptedConn, f frame) {
		c.respond(f, map[string]string{"ok": "yes"})
	})
	var small map[string]string
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.CallInto(ctx, "test.small", nil, &small); err != nil {
		t.Fatalf("test.small after a batch: %v", err)
	}
	if small["ok"] != "yes" {
		t.Fatalf("test.small result = %v", small)
	}
}

// TestCallBatchLocalRefusals pins the two cases the client answers itself: an
// empty batch is rejected, and a batch larger than hello.limits.batch is never
// written.
func TestCallBatchLocalRefusals(t *testing.T) {
	h, dir := newScriptedHost(t)
	limits := hostapi.DefaultLimits()
	limits.Batch = 2
	h.onHello(helloWithLimits(limits))
	c := connectScripted(t, dir)

	if _, err := c.CallBatch(context.Background(), nil); err == nil {
		t.Fatal("an empty batch was accepted")
	}
	reqs := []BatchRequest{{Method: "batch.echo"}, {Method: "batch.echo"}, {Method: "batch.echo"}}
	_, err := c.CallBatch(context.Background(), reqs)
	if !errors.Is(err, hostapi.ErrPayloadTooLarge) {
		t.Fatalf("oversized batch error = %v, want ErrPayloadTooLarge", err)
	}
	if !strings.Contains(err.Error(), "2") {
		t.Fatalf("oversized batch error %q does not mention the host's limit", err)
	}
	for _, m := range h.methodsSeen() {
		if m == "batch.echo" {
			t.Fatalf("a refused batch still reached the host: %v", h.methodsSeen())
		}
	}
}

// TestCallBatchTimeoutWhenAMemberIsNeverAnswered pins the deadline contract: a
// batch whose member the host never answers fails with the caller's ctx error
// rather than returning a partial result.
func TestCallBatchTimeoutWhenAMemberIsNeverAnswered(t *testing.T) {
	h, dir := newScriptedHost(t)
	h.on("batch.one", func(c *scriptedConn, f frame) { c.respond(f, map[string]string{"ok": "yes"}) })
	h.wedges("batch.wedged")
	c := connectScripted(t, dir)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	start := time.Now()
	res, err := c.CallBatch(ctx, []BatchRequest{{Method: "batch.one"}, {Method: "batch.wedged"}})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CallBatch error = %v, want DeadlineExceeded", err)
	}
	if res != nil {
		t.Fatalf("CallBatch returned partial results on timeout: %v", res)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("CallBatch took %v to honor the deadline", elapsed)
	}
}

// TestMalformedBatchResponseArrayEndsTheConnection pins the read loop's framing
// rule: an array line that is not a JSON array of messages is undecodable, so
// the connection ends instead of silently ignoring the answer.
func TestMalformedBatchResponseArrayEndsTheConnection(t *testing.T) {
	h, dir := newScriptedHost(t)
	c := connectScripted(t, dir)
	conn := h.firstConn()
	conn.writeRaw(fmt.Sprintf(`[{"jsonrpc":"2.0","id":"c-1","result":{}},`))
	select {
	case <-c.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("a malformed batch response array did not end the connection")
	}
}
