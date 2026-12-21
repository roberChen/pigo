// Batch support (spec-host-standard-interface §4.1, §4.2): CallBatch sends one
// JSON-RPC batch array and collects the members' answers by id. The read loop
// dispatches a batch response array element by element, so no separate read
// path is needed; this file adds the request side and its result shape.
package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
