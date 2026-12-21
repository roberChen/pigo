// This file tests the transport's admission limits: the per-principal RPC rate
// limiter, the per-principal in-flight RPC cap and the per-principal SSE cap —
// every refusal is a 429 with Retry-After and the JSON-RPC busy error of §4.5,
// and none of them performs any host work (§4.5, §5.4 item 5).
package hosthttp

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostmanager"
)

// requireBusy429 asserts a 429 with Retry-After and a JSON-RPC busy error body.
func requireBusy429(t *testing.T, what string, resp *http.Response, body []byte, token, observerToken string) {
	t.Helper()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("%s: HTTP %d, want 429 (%s)", what, resp.StatusCode, truncate(body, 160))
	}
	if ra := resp.Header.Get("Retry-After"); ra == "" {
		t.Fatalf("%s: the 429 carries no Retry-After", what)
	}
	var out hostapi.Response
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("%s: the 429 body %q is not a JSON-RPC error: %v", what, truncate(body, 160), err)
	}
	if out.Error == nil || out.Error.Code != hostapi.ErrCodeBusy {
		t.Fatalf("%s: the 429 body %s, want a %d busy error", what, truncate(body, 160), hostapi.ErrCodeBusy)
	}
	if string(out.ID) != "null" {
		t.Fatalf("%s: the 429 error id %s, want null", what, out.ID)
	}
	assertNoSecret(t, what, body, resp.Header, token, observerToken)
}

// TestRPCRateLimit covers the token bucket: a burst is served, the next request
// is refused with 429, and the bucket refills on the (fake) clock.
func TestRPCRateLimit(t *testing.T) {
	env := newTestEnv(t, func(ec *envConfig) {
		ec.server = func(c *Config) {
			c.RPCRatePerSecond = 1
			c.RPCRateBurst = 2
		}
	})
	// Burst: hello consumes one token, host.status the second.
	if lease := env.ownerLease(t); lease == "" {
		t.Fatal("hello did not return a lease")
	}
	if status, resp := env.rpcCall(t, env.ownerToken, "", hostapi.MethodHostStatus, nil); status != http.StatusOK || resp.Error != nil {
		t.Fatalf("the request inside the burst: HTTP %d, error %+v", status, resp.Error)
	}

	// The bucket is empty now.
	resp, body := env.postRaw(t, env.ownerToken, "",
		[]byte(`{"jsonrpc":"2.0","id":"r1","method":"host.status","params":{}}`), "application/json")
	requireBusy429(t, "POST /v2/rpc over the rate limit", resp, body, env.ownerToken, env.observerToken)

	// One second of (fake) time refills exactly one token.
	env.clock.Advance(time.Second)
	if status, resp := env.rpcCall(t, env.ownerToken, "", hostapi.MethodHostStatus, nil); status != http.StatusOK || resp.Error != nil {
		t.Fatalf("the request after one refill: HTTP %d, error %+v", status, resp.Error)
	}
	// The next one is refused again.
	resp, body = env.postRaw(t, env.ownerToken, "",
		[]byte(`{"jsonrpc":"2.0","id":"r2","method":"host.status","params":{}}`), "application/json")
	requireBusy429(t, "POST /v2/rpc after the refill was spent", resp, body, env.ownerToken, env.observerToken)

	// The limiter is per principal: the observer's bucket is untouched.
	if lease := env.observerLease(t); lease == "" {
		t.Fatal("the observer's hello was refused although only the owner was limited")
	}
}

// TestRPCConcurrencyLimit covers the in-flight cap: while one RPC is blocked in
// the host, another request from the same principal is refused with 429; the
// blocked call still finishes normally and the slot is released.
func TestRPCConcurrencyLimit(t *testing.T) {
	env := newTestEnv(t, func(ec *envConfig) {
		ec.manager = func(c *hostmanager.Config) {
			lim := hostapi.DefaultLimits()
			lim.LeaseTTLMs = 600000
			c.Limits = lim
		}
		ec.server = func(c *Config) {
			c.MaxConcurrentRPC = 1
			// The limiter would otherwise refuse the second request before the
			// concurrency gate is reached.
			c.RPCRatePerSecond = 1000
			c.RPCRateBurst = 1000
		}
	})
	lease := env.ownerLease(t)
	created := env.createSession(t, env.ownerToken, lease)

	entered := make(chan struct{}, 1)
	host := env.factory.hostAt(t, 0)
	host.script(func(h *fakeHost) {
		h.onCompactEnter = func() {
			select {
			case entered <- struct{}{}:
			default:
			}
		}
	})
	release := host.blockCompact()

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, resp := env.rpcCall(t, env.ownerToken, lease, hostapi.MethodSessionCompact,
			hostapi.WireSessionIDParams{SessionID: created.Session.ID})
		if resp.Error != nil {
			t.Errorf("session.compact error: %+v", resp.Error)
		}
	}()

	select {
	case <-entered:
	case <-time.After(streamExitTimeout):
		t.Fatal("session.compact never reached the host")
	}

	// The single in-flight slot is taken: a second request is a 429.
	resp, body := env.postRaw(t, env.ownerToken, lease,
		[]byte(`{"jsonrpc":"2.0","id":"c2","method":"host.status","params":{}}`), "application/json")
	requireBusy429(t, "a second in-flight RPC from the same principal", resp, body, env.ownerToken, env.observerToken)

	// The observer is a different principal and keeps its own slot.
	if status, r := env.rpcCall(t, env.observerToken, "", hostapi.MethodHostStatus, nil); status != http.StatusOK || r.Error != nil {
		t.Fatalf("the observer's request while the owner was saturated: HTTP %d, error %+v", status, r.Error)
	}

	release()
	select {
	case <-done:
	case <-time.After(streamExitTimeout):
		t.Fatal("session.compact did not finish after the release")
	}

	// The slot is free again.
	if status, r := env.rpcCall(t, env.ownerToken, "", hostapi.MethodHostStatus, nil); status != http.StatusOK || r.Error != nil {
		t.Fatalf("host.status after the blocked call finished: HTTP %d, error %+v", status, r.Error)
	}
}

// TestSSEPerPrincipalLimit covers the per-principal SSE cap: one token identity
// holds two leases, and the second stream is refused with 429 even though no
// per-lease cap is reached (§5.2).
func TestSSEPerPrincipalLimit(t *testing.T) {
	env := newTestEnv(t, func(ec *envConfig) {
		ec.server = func(c *Config) {
			c.MaxSSEPerLease = 4
			c.MaxSSEPerPrincipal = 1
		}
	})
	// Two leases on the same owner token (same principal identity).
	leaseA := env.ownerLease(t)
	createdA := env.createSession(t, env.ownerToken, leaseA)
	leaseB := env.ownerLease(t)
	createdB := env.createSession(t, env.ownerToken, leaseB)
	if leaseA == leaseB {
		t.Fatal("two hellos produced the same lease")
	}

	// The first stream is fine.
	stream := openSSE(t, env.client, env.baseURL(), "/v2/events?subscription="+url.QueryEscape(createdA.SubscriptionID), streamAuthHeader(env.ownerToken, leaseA))
	stream.nextData(streamExitTimeout)

	// The second stream for the same principal is refused before the connection
	// is upgraded.
	resp, body := env.do(t, http.MethodGet, "/v2/events?subscription="+url.QueryEscape(createdB.SubscriptionID), nil, streamAuthHeader(env.ownerToken, leaseB))
	requireBusy429(t, "the second stream for one principal", resp, body, env.ownerToken, env.observerToken)

	// The observer is another principal: its own stream is allowed.
	observer := openObserverStream(t, env, createdA.Session.ID)
	observer.stream.close()
	env.drainStreamExits()

	// Once the first stream ends, the owner may open another one.
	stream.close()
	env.waitStreamExit(t, streamExitTimeout, "client-gone")
	again := openSSE(t, env.client, env.baseURL(), "/v2/events?subscription="+url.QueryEscape(createdA.SubscriptionID), streamAuthHeader(env.ownerToken, leaseA))
	again.nextData(streamExitTimeout)
}
