// This file tests the two transport rules that are about what a request must
// NOT be cut short by: a long-running RPC (compact/rebuild/reload/invoke) is
// never killed by the transport's SSE timeouts or by a server write timeout, and
// a panic inside the host is turned into a plain -32603 for that one item while
// the host, the session and the stream stay alive
// (spec-host-standard-interface §4.5, §5.2, TC-HTTP-015, TC-LIFE-006).
package hosthttp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

// callRPCPost sends one JSON-RPC request on a caller-owned context so a test can
// abandon the connection (or observe the handler outliving it).
func (e *testEnv) callRPCPost(ctx context.Context, token, lease, method string, params any) (*http.Response, []byte, error) {
	var rawParams json.RawMessage = json.RawMessage(`{}`)
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return nil, nil, err
		}
		rawParams = b
	}
	body, err := json.Marshal(hostapi.Request{
		JSONRPC: hostapi.JSONRPCVersion,
		ID:      json.RawMessage(`"c-long"`),
		Method:  method,
		Params:  rawParams,
	})
	if err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.baseURL()+"/v2/rpc", bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	for k, v := range rpcHeaders(token, lease) {
		req.Header.Set(k, v)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, rerr := io.ReadAll(resp.Body)
	if rerr != nil {
		return resp, nil, rerr
	}
	return resp, data, nil
}

// TestLongRPCNotCutByTightTimeouts covers TC-HTTP-015: with the SSE timeouts
// configured far shorter than the RPC, a maintenance call that outlives them is
// still answered normally, other clients keep working while it runs, and a client
// that reconnects after dropping its connection finds a healthy session because
// the host work is not cancelled by the disconnect.
func TestLongRPCNotCutByTightTimeouts(t *testing.T) {
	env := newTestEnv(t, func(ec *envConfig) {
		ec.server = func(c *Config) {
			// Deliberately tiny: these bound SSE frames, never an RPC.
			c.SSEWriteTimeout = 25 * time.Millisecond
			c.HeartbeatInterval = 25 * time.Millisecond
		}
	})
	// The transport must not arm a server write timeout: that is what would cut a
	// long RPC (and what SSE's per-frame deadline exists instead of).
	if got := env.srv.httpSrv.WriteTimeout; got != 0 {
		t.Fatalf("the HTTP server has WriteTimeout %v, want none (a long RPC must not be cut)", got)
	}

	lease := env.ownerLease(t)
	created := env.createSession(t, env.ownerToken, lease)
	host := env.factory.hostAt(t, 0)
	entered := make(chan struct{}, 1)
	host.script(func(h *fakeHost) {
		h.onCompactEnter = func() {
			select {
			case entered <- struct{}{}:
			default:
			}
		}
	})

	release := host.blockCompact()
	type result struct {
		status int
		body   []byte
		err    error
	}
	done := make(chan result, 1)
	// The client connection stays open for the whole call: the transport has no
	// timeout of its own that could close it.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		resp, body, err := env.callRPCPost(ctx, env.ownerToken, lease, hostapi.MethodSessionCompact,
			hostapi.WireSessionIDParams{SessionID: created.Session.ID})
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		done <- result{status: status, body: body, err: err}
	}()

	select {
	case <-entered:
	case <-time.After(streamExitTimeout):
		t.Fatal("session.compact never reached the host")
	}

	// Hold the RPC well past every timeout the transport configured for SSE.
	time.Sleep(150 * time.Millisecond)

	// While the long RPC is in flight the transport is not blocked: another
	// principal's request and the owner's own lease both answer normally.
	if status, resp := env.rpcCall(t, env.observerToken, "", hostapi.MethodHostStatus, nil); status != http.StatusOK || resp.Error != nil {
		t.Fatalf("observer host.status during the long RPC: HTTP %d, error %+v", status, resp.Error)
	}
	env.mustRPC(t, env.ownerToken, lease, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: created.Session.ID})

	release()
	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("the long RPC was cut: %v", res.err)
		}
		if res.status != http.StatusOK {
			t.Fatalf("the long RPC answered HTTP %d, want 200 (%s)", res.status, truncate(res.body, 160))
		}
		var out rpcResponse
		if err := json.Unmarshal(res.body, &out); err != nil {
			t.Fatalf("decode the long RPC answer %q: %v", truncate(res.body, 160), err)
		}
		if out.Error != nil {
			t.Fatalf("the long RPC failed: %+v", out.Error)
		}
		var compact hostapi.WireCompactResult
		if err := json.Unmarshal(out.Result, &compact); err != nil {
			t.Fatalf("decode the compact result %s: %v", truncate(out.Result, 160), err)
		}
		if !compact.Applied {
			t.Fatalf("the compact result %+v, want applied", compact)
		}
	case <-time.After(streamExitTimeout):
		t.Fatal("the long RPC never returned after the host was released")
	}

	// The other maintenance calls share the same path — no per-method transport
	// timeout is applied to them either, while the SSE timings stay tiny.
	env.mustRPC(t, env.ownerToken, lease, hostapi.MethodSessionReload,
		hostapi.WireSessionIDParams{SessionID: created.Session.ID})
	env.mustRPC(t, env.ownerToken, lease, hostapi.MethodSessionRebuild,
		hostapi.WireSessionIDParams{SessionID: created.Session.ID})

	// A client that loses its connection: the host work continues, and a fresh
	// request finds the session healthy instead of stuck.
	release2 := host.blockCompact()
	ctx, cancel := context.WithCancel(context.Background())
	abandoned := make(chan struct{})
	go func() {
		defer close(abandoned)
		_, _, _ = env.callRPCPost(ctx, env.ownerToken, lease, hostapi.MethodSessionCompact,
			hostapi.WireSessionIDParams{SessionID: created.Session.ID})
	}()
	select {
	case <-entered:
	case <-time.After(streamExitTimeout):
		t.Fatal("the abandoned compact never reached the host")
	}
	cancel()
	<-abandoned

	// Querying state from a new connection works while that work is still running.
	env.mustRPC(t, env.ownerToken, lease, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: created.Session.ID})
	release2()
	env.mustRPC(t, env.ownerToken, lease, hostapi.MethodSessionCompact, hostapi.WireSessionIDParams{SessionID: created.Session.ID})
}

// TestPanicInsideTheHostBecomesInternalError covers TC-LIFE-006 over HTTP: a
// panic raised by the host inside an RPC is answered with a bare -32603 for that
// item only, without the panic value or a stack, and neither the host, the
// session, the stream nor the rest of a batch is affected.
func TestPanicInsideTheHostBecomesInternalError(t *testing.T) {
	env := newTestEnv(t)
	lease := env.ownerLease(t)
	created := env.createSession(t, env.ownerToken, lease)
	f := openStreamFor(t, env, env.ownerToken, lease, created.Session.ID, created.SubscriptionID, created.Epoch, nil)
	host := env.factory.hostAt(t, 0)
	host.setPanicSubmit(true)

	prompt := hostapi.WirePromptParams{SessionID: created.Session.ID, Text: "boom", ClientPromptID: "p-panic"}
	status, resp := env.rpcCall(t, env.ownerToken, lease, hostapi.MethodSessionPrompt, prompt)
	if status != http.StatusOK {
		t.Fatalf("a panicking prompt: HTTP %d, want 200 with a JSON-RPC error", status)
	}
	if resp.Error == nil {
		t.Fatalf("a panicking prompt returned the result %s, want -32603", truncate(resp.Result, 160))
	}
	if resp.Error.Code != hostapi.CodeInternal {
		t.Fatalf("a panicking prompt answered code %d, want %d", resp.Error.Code, hostapi.CodeInternal)
	}
	if resp.Error.Message != hostapi.GenericInternalMessage {
		t.Fatalf("a panicking prompt answered message %q, want the generic internal message", resp.Error.Message)
	}
	if len(resp.Error.Data) > 0 && string(resp.Error.Data) != "null" {
		t.Fatalf("a panicking prompt carried error data %s, want none", truncate(resp.Error.Data, 120))
	}
	raw, _ := json.Marshal(resp)
	assertNoSecret(t, "the -32603 answer", raw, nil, "panic", "goroutine", "fake host")

	// A batch: the panicking item alone fails, the rest of the batch answers.
	batch := []json.RawMessage{
		json.RawMessage(fmt.Sprintf(`{"jsonrpc":"2.0","id":"p1","method":"session.prompt","params":{"sessionId":%q,"text":"boom","clientPromptID":"p-batch"}}`, created.Session.ID)),
		json.RawMessage(fmt.Sprintf(`{"jsonrpc":"2.0","id":"p2","method":"session.state","params":{"sessionId":%q}}`, created.Session.ID)),
	}
	raw, err := json.Marshal(batch)
	if err != nil {
		t.Fatalf("marshal the batch: %v", err)
	}
	httpResp, body := env.postRaw(t, env.ownerToken, lease, raw, "application/json")
	if httpResp.StatusCode != http.StatusOK {
		t.Fatalf("the batch with a panicking item: HTTP %d, want 200 (%s)", httpResp.StatusCode, truncate(body, 160))
	}
	var items []hostapi.Response
	if err := json.Unmarshal(body, &items); err != nil {
		t.Fatalf("decode the batch response %q: %v", truncate(body, 160), err)
	}
	if len(items) != 2 {
		t.Fatalf("the batch answered %d items, want 2", len(items))
	}
	if items[0].Error == nil || items[0].Error.Code != hostapi.CodeInternal {
		t.Fatalf("the panicking batch item answered %+v, want -32603", items[0].Error)
	}
	if items[1].Error != nil {
		t.Fatalf("the healthy batch item failed: %+v", items[1].Error)
	}

	// The host is still alive: the same lease, session and stream keep working,
	// and the panicked prompts wrote no idempotency row (the same clientPromptID
	// is accepted now).
	host.setPanicSubmit(false)
	env.mustRPC(t, env.ownerToken, lease, hostapi.MethodSessionPrompt, prompt)
	env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: "alive"})
	frame, n := f.nextEvent()
	assertEventType(t, frame, n, hostapi.EventTypeTextDelta)
	assertSequencedID(t, frame, n)
	env.mustRPC(t, env.ownerToken, lease, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: created.Session.ID})

	// No stream was broken by the panic: the only exit reported is none.
	env.drainStreamExits()
	f.stream.close()
	env.waitStreamExit(t, streamExitTimeout, "client-gone")
}
