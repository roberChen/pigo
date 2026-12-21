// Batch support (spec-host-standard-interface §4.1, §4.2): CallBatch sends one
// JSON-RPC batch array and collects the members' answers by id. The read loop
// dispatches a batch response array element by element, so no separate read
// path is needed; this file adds the request side and its result shape.
package hostclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/roberChen/pigo/internal/hostapi"
)

// BatchRequest is one member of a CallBatch: the method and its params, which
// are marshalled exactly as Call would marshal them (nil params omit the
// member). Batches carry requests only; hello must stay standalone (§4.1).
type BatchRequest struct {
	Method string
	Params any
}

// BatchResult is one member's outcome, in the order of the CallBatch requests.
// Err carries that member's own JSON-RPC error; a failed member never fails the
// batch or the other members.
type BatchResult struct {
	Result json.RawMessage
	Err    error
}

// CallBatch sends requests as one JSON-RPC batch array (§4.1) and returns one
// BatchResult per request, in request order. The host may answer the members in
// any order; responses are matched by id, and an error on one member is
// reported in that member's BatchResult.Err.
//
// The returned error is the batch call's own failure (transport, timeout, a
// local limit or a malformed answer). A member that the host never answered
// leaves the batch waiting until ctx ends, so the caller's deadline bounds the
// whole batch just as it bounds a single Call.
func (c *Client) CallBatch(ctx context.Context, reqs []BatchRequest) ([]BatchResult, error) {
	if len(reqs) == 0 {
		return nil, errors.New("hostclient: CallBatch needs at least one request")
	}
	if _, ok := ctx.Deadline(); !ok {
		timeout := c.opt.CallTimeout
		if timeout <= 0 {
			timeout = defaultCallTimeout
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	wire := make([]hostapi.Request, len(reqs))
	for i, r := range reqs {
		if r.Method == "" {
			return nil, fmt.Errorf("hostclient: batch item %d has no method", i)
		}
		var raw json.RawMessage
		if r.Params != nil {
			b, err := json.Marshal(r.Params)
			if err != nil {
				return nil, fmt.Errorf("hostclient: encode %s params: %w", r.Method, err)
			}
			raw = b
		}
		wire[i] = hostapi.Request{JSONRPC: hostapi.JSONRPCVersion, Method: r.Method, Params: raw}
	}

	if c.hx != nil {
		return c.callBatchHTTP(ctx, wire)
	}

	chans := make([]chan callResult, len(reqs))
	ids := make([]string, len(reqs))
	c.mu.Lock()
	if c.closed {
		err := c.readErr
		c.mu.Unlock()
		if err == nil {
			err = errors.New("hostclient: connection closed")
		}
		return nil, err
	}
	if limit := c.hello.Limits.Batch; c.authed && limit > 0 && len(reqs) > limit {
		c.mu.Unlock()
		return nil, fmt.Errorf("hostclient: batch of %d requests exceeds the host's limit of %d: %w",
			len(reqs), limit, hostapi.ErrPayloadTooLarge)
	}
	for i := range reqs {
		c.nextID++
		id := "c-" + strconv.FormatUint(c.nextID, 10)
		ch := make(chan callResult, 1)
		c.pending[id] = ch
		ids[i] = id
		chans[i] = ch
		rawID, _ := json.Marshal(id)
		wire[i].ID = rawID
	}
	c.mu.Unlock()

	forgetAll := func() {
		for _, id := range ids {
			c.forget(id)
		}
	}
	line, err := marshalLine(wire)
	if err != nil {
		forgetAll()
		return nil, fmt.Errorf("hostclient: encode batch: %w", err)
	}
	if err := c.checkFrameSize("batch", line); err != nil {
		forgetAll()
		return nil, err
	}
	if err := c.writeLine(line); err != nil {
		forgetAll()
		return nil, err
	}

	out := make([]BatchResult, len(reqs))
	for i, ch := range chans {
		select {
		case r := <-ch:
			if r.err != nil {
				out[i].Err = r.err
				continue
			}
			if r.werr != nil {
				out[i].Err = r.werr
				continue
			}
			out[i].Result = r.result
		case <-ctx.Done():
			forgetAll()
			return nil, ctx.Err()
		}
	}
	return out, nil
}

// errBatchMemberUnanswered reports that the host's batch answer carried no
// response item for one member. On the socket a missing member leaves the batch
// waiting for its context; over HTTP the answer is complete, so a missing item
// is a definite outcome for that member.
var errBatchMemberUnanswered = errors.New("hostclient: the host did not answer this batch member")

// callBatchHTTP sends the batch as ONE POST /v2/rpc array and maps the answer
// array back onto the requests by id (§4.1): the host may answer the members in
// any order, and a member error stays on its member. The whole batch is one
// request, so a transport or HTTP-level refusal is the batch call's own error
// rather than a per-member one.
func (c *Client) callBatchHTTP(ctx context.Context, wire []hostapi.Request) ([]BatchResult, error) {
	ids := make([]string, len(wire))
	c.mu.Lock()
	if c.closed {
		err := c.readErr
		c.mu.Unlock()
		if err == nil {
			err = errors.New("hostclient: connection closed")
		}
		return nil, err
	}
	if limit := c.hello.Limits.Batch; c.authed && limit > 0 && len(wire) > limit {
		c.mu.Unlock()
		return nil, fmt.Errorf("hostclient: batch of %d requests exceeds the host's limit of %d: %w",
			len(wire), limit, hostapi.ErrPayloadTooLarge)
	}
	for i := range wire {
		c.nextID++
		ids[i] = "c-" + strconv.FormatUint(c.nextID, 10)
		rawID, _ := json.Marshal(ids[i])
		wire[i].ID = rawID
	}
	leaseID := c.hello.LeaseID
	c.mu.Unlock()

	body, err := json.Marshal(wire)
	if err != nil {
		return nil, fmt.Errorf("hostclient: encode batch: %w", err)
	}
	if err := c.checkFrameSize("batch", body); err != nil {
		return nil, err
	}

	type outcome struct {
		body []byte
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		// The POST runs on its own goroutine with a generous bound so the
		// caller's context can end the wait without cancelling host work (§4.6).
		reqCtx, cancel := context.WithTimeout(context.Background(), rpcRequestTimeout)
		defer cancel()
		res, rerr := c.roundTrip(reqCtx, body, leaseID)
		if rerr != nil {
			done <- outcome{err: rerr}
			return
		}
		if res.status == http.StatusNoContent {
			done <- outcome{err: errors.New("hostclient: batch: the host returned no response (HTTP 204)")}
			return
		}
		done <- outcome{body: res.body}
	}()
	select {
	case out := <-done:
		if out.err != nil {
			return nil, out.err
		}
		return mapBatchHTTPResponse(ids, out.body)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// mapBatchHTTPResponse turns one batch response body into per-member results in
// request order. Responses correlate by id only; array order is never trusted.
func mapBatchHTTPResponse(ids []string, body []byte) ([]BatchResult, error) {
	out := make([]BatchResult, len(ids))
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		for i := range out {
			out[i].Err = fmt.Errorf("hostclient: batch: the host returned no response item: %w", errBatchMemberUnanswered)
		}
		return out, nil
	}
	if trimmed[0] != '[' {
		// A single response object: a batch-level refusal (-32600/-32700) that
		// carries no usable member id, which fails the batch call itself.
		var msg inbound
		if err := json.Unmarshal(trimmed, &msg); err != nil {
			return nil, fmt.Errorf("hostclient: decode batch response: %w", err)
		}
		if msg.Error != nil {
			if id := decodeID(msg.ID); inboundHasID(msg.ID) {
				for i, want := range ids {
					if want == id {
						out[i].Err = msg.Error
						return out, nil
					}
				}
			}
			return nil, msg.Error
		}
		return nil, errors.New("hostclient: batch response is not an array")
	}
	var items []inbound
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, fmt.Errorf("hostclient: decode batch response: %w", err)
	}
	index := make(map[string]int, len(ids))
	for i, id := range ids {
		index[id] = i
	}
	seen := make([]bool, len(ids))
	for _, msg := range items {
		i, ok := index[decodeID(msg.ID)]
		if !ok || seen[i] {
			// An unknown or duplicate member is ignored: a hostile or buggy
			// host cannot overwrite an answer that already arrived.
			continue
		}
		seen[i] = true
		if msg.Error != nil {
			out[i].Err = msg.Error
			continue
		}
		out[i].Result = msg.Result
	}
	for i := range out {
		if !seen[i] {
			out[i].Err = errBatchMemberUnanswered
		}
	}
	return out, nil
}
