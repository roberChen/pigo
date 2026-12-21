// This file implements the HTTP transport's request and stream accounting
// (spec-host-standard-interface §5.2, §5.4 item 5, TC-HTTP-024, TC-SEC-008):
// the per-principal RPC rate limiter, the per-principal in-flight request gate,
// the per-lease/per-principal SSE stream counters and the active-request tracker
// shutdown and tests wait on.
//
// None of these take a lock while calling into the manager or writing to the
// network: every method is a short critical section over the counters alone.
package hosthttp

import (
	"context"
	"sync"
	"time"
)

// rateLimiter is a per-key token bucket. A denied request consumes nothing, so
// a client that backs off recovers at the configured refill rate.
type rateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*tokenBucket
	rate    float64
	burst   float64
	now     func() time.Time
}

// tokenBucket is one key's bucket state.
type tokenBucket struct {
	tokens float64
	last   time.Time
}

// newRateLimiter builds a limiter refilling ratePerSecond tokens per second up
// to burst, driven by the transport's clock.
func newRateLimiter(ratePerSecond, burst int, now func() time.Time) *rateLimiter {
	if ratePerSecond <= 0 {
		ratePerSecond = defaultRPCRatePerSecond
	}
	if burst <= 0 {
		burst = defaultRPCRateBurst
	}
	return &rateLimiter{
		buckets: make(map[string]*tokenBucket),
		rate:    float64(ratePerSecond),
		burst:   float64(burst),
		now:     now,
	}
}

// allow takes one token for key and reports whether the request may proceed.
func (r *rateLimiter) allow(key string) bool {
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	b := r.buckets[key]
	if b == nil {
		if len(r.buckets) >= 1024 {
			r.pruneLocked(now)
		}
		b = &tokenBucket{tokens: r.burst, last: now}
		r.buckets[key] = b
	}
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens += elapsed * r.rate
		if b.tokens > r.burst {
			b.tokens = r.burst
		}
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// pruneLocked drops buckets that had time to refill completely; the caller
// holds r.mu. It bounds the table without ever resetting a hot bucket.
func (r *rateLimiter) pruneLocked(now time.Time) {
	idle := time.Duration(float64(time.Second) * (r.burst / r.rate))
	if idle < time.Second {
		idle = time.Second
	}
	for key, b := range r.buckets {
		if now.Sub(b.last) > idle {
			delete(r.buckets, key)
		}
	}
}

// concurrencyGate caps the in-flight requests of one key. A refusal is an
// immediate 429, never a queue: the caller is told to retry instead of holding
// server resources.
type concurrencyGate struct {
	mu     sync.Mutex
	active map[string]int
	max    int
}

// newConcurrencyGate builds a gate admitting max in-flight requests per key.
func newConcurrencyGate(max int) *concurrencyGate {
	if max <= 0 {
		max = defaultMaxConcurrentRPC
	}
	return &concurrencyGate{active: make(map[string]int), max: max}
}

// acquire reserves one slot for key and reports whether it was available.
func (g *concurrencyGate) acquire(key string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active[key] >= g.max {
		return false
	}
	g.active[key]++
	return true
}

// release returns one slot for key.
func (g *concurrencyGate) release(key string) {
	g.mu.Lock()
	if g.active[key]--; g.active[key] <= 0 {
		delete(g.active, key)
	}
	g.mu.Unlock()
}

// sseCounters bounds the concurrent SSE streams of one lease and of one
// principal (§5.2: ≤4 per lease, ≤16 per principal, both configurable). The
// counters are reserved before the stream is upgraded and released on every
// exit path.
type sseCounters struct {
	mu              sync.Mutex
	perLease        map[string]int
	perPrincipal    map[string]int
	maxPerLease     int
	maxPerPrincipal int
}

// newSSECounters builds the stream counters with the configured caps.
func newSSECounters(maxPerLease, maxPerPrincipal int) *sseCounters {
	if maxPerLease <= 0 {
		maxPerLease = defaultMaxSSEPerLease
	}
	if maxPerPrincipal <= 0 {
		maxPerPrincipal = defaultMaxSSEPerPrincipal
	}
	return &sseCounters{
		perLease:        make(map[string]int),
		perPrincipal:    make(map[string]int),
		maxPerLease:     maxPerLease,
		maxPerPrincipal: maxPerPrincipal,
	}
}

// acquire reserves one stream slot for (leaseID, identity). It returns the
// release function and true, or (nil, false) when either cap is already reached.
// A refused stream changes nothing.
func (c *sseCounters) acquire(leaseID, identity string) (func(), bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.maxPerLease > 0 && c.perLease[leaseID] >= c.maxPerLease {
		return nil, false
	}
	if c.maxPerPrincipal > 0 && c.perPrincipal[identity] >= c.maxPerPrincipal {
		return nil, false
	}
	c.perLease[leaseID]++
	c.perPrincipal[identity]++
	var once sync.Once
	release := func() {
		once.Do(func() {
			c.mu.Lock()
			if c.perLease[leaseID]--; c.perLease[leaseID] <= 0 {
				delete(c.perLease, leaseID)
			}
			if c.perPrincipal[identity]--; c.perPrincipal[identity] <= 0 {
				delete(c.perPrincipal, identity)
			}
			c.mu.Unlock()
		})
	}
	return release, true
}

// activeTracker counts the HTTP requests a server is still handling, so Wait
// can block until every handler — the long-lived SSE streams included — has
// returned. idle is closed while the count is zero and replaced when a request
// starts again.
type activeTracker struct {
	mu   sync.Mutex
	n    int
	idle chan struct{}
}

// newActiveTracker builds a tracker in the idle state.
func newActiveTracker() *activeTracker {
	idle := make(chan struct{})
	close(idle)
	return &activeTracker{idle: idle}
}

// begin records one active request and returns the function that ends it.
func (t *activeTracker) begin() func() {
	t.mu.Lock()
	if t.n == 0 {
		t.idle = make(chan struct{})
	}
	t.n++
	t.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			t.n--
			if t.n == 0 {
				close(t.idle)
			}
			t.mu.Unlock()
		})
	}
}

// waitIdle blocks until no request is active or ctx is done.
func (t *activeTracker) waitIdle(ctx context.Context) error {
	for {
		t.mu.Lock()
		n := t.n
		idle := t.idle
		t.mu.Unlock()
		if n == 0 {
			return nil
		}
		select {
		case <-idle:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
