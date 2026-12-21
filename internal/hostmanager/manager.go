// This file implements the host manager core (spec-host-standard-interface
// §3.4, §4.2, §4.3, §4.10, §6.1, §6.4): the session registry, lease lifecycle,
// the single rpc entry point, the sweeper and the shutdown sequence.
//
// Concurrency model. Lock order is Manager.mu → Session.mu → hub.mu →
// Subscription.mu. Lease.mu is a leaf: nothing is acquired while holding it.
// No lock is held across a factory call, a host call or a channel operation
// that can block on I/O.
package hostmanager

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/session"
	"github.com/roberChen/pigo/internal/trust"
)

// Manager is the host process's single business entry point. Every transport
// (local socket, HTTP) calls Call and drains the subscriptions the manager
// hands it; nothing else in the host touches a session.
type Manager struct {
	cfg     Config
	factory SpecFactory
	store   *session.Store
	router  *RequestRouter

	mu       sync.Mutex
	leases   map[string]*Lease
	sessions map[string]*sessionEntry
	reserved map[string]bool

	// createGate serializes session.create retries that share a
	// (principal identity, clientRequestID) key, so a concurrent retry waits for
	// the in-flight attempt and then replays its row instead of racing it into a
	// second assembly (§4.6). It is a leaf: no manager lock is held across it.
	createGate keyedGate

	// idempotency and result caches
	promptIdem map[string]promptIdemEntry // key sessionID + "\x00" + clientPromptID
	promptOrd  []string
	createIdem map[string]createIdemEntry // key principal identity + "\x00" + clientRequestID
	createOrd  []string
	closeCache map[string]closeCacheEntry
	closeOrd   []string

	sweepTimer Timer
	closed     bool
	shutdownCh chan struct{}
	// shutdownDone is closed once Shutdown finished finalizing every session and
	// releasing every lease. A transport waits on it before cutting connections
	// and deleting its files, so a signalled host never removes state while a
	// transcript is still being persisted (§6.4, TC-LIFE-001).
	shutdownDone chan struct{}
	shutdownOnce sync.Once

	idGen   idCounter
	stats   stats
	started time.Time

	// tickets is the bounded SSE event-ticket table and the removed-
	// subscription tombstone table (§5.2). Its mutex is a leaf.
	tickets eventTicketStore

	// issued is the dynamic token registry host.issueToken mints into (§4.3,
	// §5.4). Only token digests are kept; its mutex is a leaf, so the HTTP
	// transport can resolve a Bearer token from any goroutine.
	issued issuedTokenStore

	// httpInfo is the effective HTTP listener metadata (Config.HTTP resolved by
	// the transport after listening, via SetHTTP). It is an atomic pointer so
	// opHostStatus, hello, GET /v2/host and Config can read it without taking a
	// lock that Hello already holds.
	httpInfo atomic.Pointer[hostapi.WireHTTPInfo]

	// shutdownHooks run once during Shutdown, in registration order, right after
	// cfg.OnServerShutdown (§6.4 step 1). hooksMu is a leaf.
	hooksMu       sync.Mutex
	shutdownHooks []func(reason string)
}

// sessionEntry is a registered live session.
type sessionEntry struct {
	session *Session
}

// stats counts the manager's own diagnostics for tests and host.status.
type stats struct {
	created    atomic.Int64
	resumed    atomic.Int64
	closed     atomic.Int64
	overflow   atomic.Int64
	replaced   atomic.Int64
	expired    atomic.Int64
	leaseGone  atomic.Int64
	idleClosed atomic.Int64
	prompts    atomic.Int64
}

// Stats is a point-in-time copy of the manager counters.
type Stats struct {
	Sessions   int
	Leases     int
	Created    int64
	Resumed    int64
	Closed     int64
	Overflow   int64
	Replaced   int64
	Expired    int64
	LeaseGone  int64
	IdleClosed int64
	Prompts    int64
}

// New builds a manager. It never starts a session and never touches the session
// store beyond opening its directory. When cfg.Trust is nil it loads the
// host-wide shared trust store once (trust.DefaultPath) and injects that one
// manager into every session (§3.4, §5.4): the host owns exactly one
// trust.Manager, shared by every session's Spec.
func New(cfg Config) (*Manager, error) {
	cfg = cfg.normalize()
	if cfg.Trust == nil {
		mgr, err := trust.NewManager(trust.DefaultPath())
		if err != nil {
			// A corrupt store disables trust rather than failing the host or
			// leaving every session to build its own manager. An in-memory manager
			// keeps the one-shared-manager invariant with persistence off.
			cfg.Diagf("hostmanager: shared trust store unavailable, trust disabled: %v", err)
			mgr, _ = trust.NewManager("")
		}
		cfg.Trust = mgr
	}
	m := &Manager{
		cfg:          cfg,
		factory:      cfg.Factory,
		leases:       make(map[string]*Lease),
		sessions:     make(map[string]*sessionEntry),
		reserved:     make(map[string]bool),
		promptIdem:   make(map[string]promptIdemEntry),
		createIdem:   make(map[string]createIdemEntry),
		closeCache:   make(map[string]closeCacheEntry),
		shutdownCh:   make(chan struct{}),
		shutdownDone: make(chan struct{}),
		tickets:      newEventTicketStore(cfg.EventTicketTTL),
		started:      cfg.Clock.Now(),
	}
	if cfg.HTTP != nil {
		info := *cfg.HTTP
		m.httpInfo.Store(&info)
	}
	if m.factory == nil {
		m.factory = NewProdFactory(ProdConfig{})
	}
	dir := cfg.SessionsDir
	if dir == "" {
		dir = session.DefaultDir()
	}
	if dir != "" {
		if store, err := session.NewStore(dir); err == nil {
			m.store = store
		} else {
			cfg.Diagf("hostmanager: session store unavailable: %v", err)
		}
	}
	m.router = newRequestRouter()
	// The reverse-request table runs on the manager's clock (so request timeouts
	// are deterministic under the fake clock) and delivers through the manager's
	// real hook: the owner lease's control subscription (§4.7, §8 P4). The hook
	// stays a seam — SetDelivery(nil) disables routing and is fail-closed.
	m.router.SetClock(cfg.Clock)
	m.router.SetDelivery(m.deliverReverseRequest)
	m.scheduleSweep()
	return m, nil
}

// Config returns the normalized configuration the manager runs with. The
// transports read the limits and the host metadata from here for hello and
// host.status. The HTTP block is the effective one (SetHTTP), so a transport
// that resolved a port-0 address sees it reflected here as well as in
// host.status.
func (m *Manager) Config() Config {
	cfg := m.cfg
	cfg.HTTP = m.httpInfoSnapshot()
	return cfg
}

// SetHTTP replaces the effective HTTP listener metadata visible through
// host.status, GET /v2/host, hello capabilities and Config. A nil info clears
// it. The value is cloned and stored atomically, so it can be updated after the
// listener bound a port-0 address without racing any reader.
func (m *Manager) SetHTTP(info *hostapi.WireHTTPInfo) {
	if info == nil {
		m.httpInfo.Store(nil)
		return
	}
	cp := *info
	m.httpInfo.Store(&cp)
}

// httpInfoSnapshot returns a copy of the effective HTTP metadata, or nil when
// the host serves no HTTP listener.
func (m *Manager) httpInfoSnapshot() *hostapi.WireHTTPInfo {
	info := m.httpInfo.Load()
	if info == nil {
		return nil
	}
	cp := *info
	return &cp
}

// httpTLS reports whether the effective HTTP listener serves TLS: the `tls`
// capability is announced exactly when it does (§4.2).
func (m *Manager) httpTLS() bool {
	info := m.httpInfo.Load()
	return info != nil && info.TLS
}

// AddShutdownHook registers fn to run once during Shutdown, in registration
// order, immediately after Config.OnServerShutdown (after the server.shutdown
// control frames are published and before any session is cancelled, §6.4 step
// 1). A nil fn is ignored. It is safe to call concurrently with Hello/Call;
// hooks registered after a shutdown already started never run.
func (m *Manager) AddShutdownHook(fn func(reason string)) {
	if fn == nil {
		return
	}
	m.hooksMu.Lock()
	m.shutdownHooks = append(m.shutdownHooks, fn)
	m.hooksMu.Unlock()
}

// runShutdownHooks runs the added hooks in registration order. A panicking hook
// is recovered and logged so it cannot skip the rest of the shutdown sequence.
func (m *Manager) runShutdownHooks(reason string) {
	m.hooksMu.Lock()
	hooks := append([]func(string){}, m.shutdownHooks...)
	m.hooksMu.Unlock()
	for _, fn := range hooks {
		isolate("shutdown-hook", "", func() { fn(reason) })
	}
}

// Limits returns the hello.limits object.
func (m *Manager) Limits() hostapi.Limits { return m.cfg.Limits }

// Router exposes the reverse-request table: the pending table, the failure hooks
// and the transport-facing ResolveResponse seam (§4.7).
func (m *Manager) Router() *RequestRouter { return m.router }

// ResolveResponse settles one pending reverse request from a client's JSON-RPC
// response. It is the manager-level form of RequestRouter.ResolveResponse for a
// transport that holds the manager rather than the router (§4.7, P5/P6).
//
// It passes no epoch, so the §4.7 epoch leg is skipped; a transport that knows
// the session's current epoch calls ResolveResponseEpoch instead. Skipping the
// epoch leg is sound because a pending row cannot outlive an epoch change (a
// session close/finalize, lease release, subscription replacement or
// reassembly fails its rows), while the lease binding, the "srv-" id and the
// session ownership still apply (see RequestRouter.ResolveResponseEpoch).
func (m *Manager) ResolveResponse(leaseID string, resp *hostapi.Response) bool {
	return m.router.ResolveResponse(leaseID, resp)
}

// ResolveResponseEpoch settles one pending reverse request from a client's
// JSON-RPC response and enforces the §4.7 epoch binding when epoch is non-empty:
// a response from another epoch is ignored like a cross-lease answer and the
// row stays pending. An empty epoch skips the epoch comparison (see
// RequestRouter.ResolveResponseEpoch).
func (m *Manager) ResolveResponseEpoch(leaseID, epoch string, resp *hostapi.Response) bool {
	return m.router.ResolveResponseEpoch(leaseID, epoch, resp)
}

// Stats returns the manager counters.
func (m *Manager) Stats() Stats {
	m.mu.Lock()
	sessions := len(m.sessions)
	leases := len(m.leases)
	m.mu.Unlock()
	return Stats{
		Sessions:   sessions,
		Leases:     leases,
		Created:    m.stats.created.Load(),
		Resumed:    m.stats.resumed.Load(),
		Closed:     m.stats.closed.Load(),
		Overflow:   m.stats.overflow.Load(),
		Replaced:   m.stats.replaced.Load(),
		Expired:    m.stats.expired.Load(),
		LeaseGone:  m.stats.leaseGone.Load(),
		IdleClosed: m.stats.idleClosed.Load(),
		Prompts:    m.stats.prompts.Load(),
	}
}

// SessionIDs returns the live session ids in sorted order (tests, diagnostics).
func (m *Manager) SessionIDs() []string {
	m.mu.Lock()
	ids := make([]string, 0, len(m.sessions))
	for id := range m.sessions {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	sort.Strings(ids)
	return ids
}

// Subscription returns a live subscription by id, for a transport draining a
// stream. It looks in every live session.
func (m *Manager) Subscription(id string) (*Subscription, bool) {
	for _, s := range m.liveSessions() {
		if sub, ok := s.hub.Sub(id); ok {
			return sub, true
		}
	}
	return nil, false
}

// liveSessions returns a snapshot of the registered sessions.
func (m *Manager) liveSessions() []*Session {
	m.mu.Lock()
	out := make([]*Session, 0, len(m.sessions))
	for _, e := range m.sessions {
		out = append(out, e.session)
	}
	m.mu.Unlock()
	return out
}

// ---------- leases ----------

// Lease is one client's hold on the host: the identity that owns sessions,
// observes others, opens control subscriptions and answers reverse requests. On
// a socket a lease is bound to the connection; on HTTP it is bound to the
// X-Pigo-Lease header.
type Lease struct {
	ID string
	p  *Principal

	mu           sync.Mutex
	createdAt    time.Time
	lastActivity time.Time
	closed       bool
	reason       string
}

// Principal returns the lease's principal copy: its ID is the lease id, while
// IdentityKey() stays the principal's stable identity (the token identity for
// HTTP, the connection id for a local socket connection).
func (l *Lease) Principal() *Principal { return l.p }

// CreatedAt returns when the lease was created.
func (l *Lease) CreatedAt() time.Time { return l.createdAt }

// LastActivity returns the last time the lease was renewed.
func (l *Lease) LastActivity() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lastActivity
}

// touch slides the lease's idle window.
func (l *Lease) touch(now time.Time) {
	l.mu.Lock()
	l.lastActivity = now
	l.mu.Unlock()
}

// lapsed reports whether the lease is no longer usable at now: a closed lease
// always is, and the idle window only applies when ttlApplies is true (see
// leaseTTLApplies).
func (l *Lease) lapsed(now time.Time, ttl time.Duration, ttlApplies bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return true
	}
	return ttlApplies && now.Sub(l.lastActivity) > ttl
}

// leaseTTLApplies reports whether the idle TTL governs a lease.
//
// A connection-scoped lease — a local socket connection — lives exactly as long
// as its connection: §5.1 "socket 连接存活即 lease 存活" and D13 "socket 的连接
// 创建租约、断开即释放". It is released by the connection's EOF, by
// client.detach or by an explicit shutdown, never by sitting idle at a prompt.
// Only the HTTP transport, whose leases are minted and renewed by hello and
// survive a dropped SSE stream, keeps the sliding TTL.
func leaseTTLApplies(p *Principal) bool {
	return p != nil && !p.Local && p.Transport != transportSocket
}

// Hello creates or renews a lease for a principal and returns the handshake
// result (§4.2). The transport authenticates the token before calling: a
// Principal is never derived from client input.
//
// Renewal is scoped to the principal that minted the lease (§4.2, §6.3): a hello
// carrying the id of an unexpired lease only renews it when the calling
// principal has the same stable identity, transport and role. Any other caller —
// another token, another role, another transport — gets a fresh lease and the
// old one is left untouched, so presenting someone else's lease id can neither
// slide their TTL nor act as them. An unknown or expired id also creates a fresh
// lease. The returned leaseId is the client's identity for every later call.
func (m *Manager) Hello(p *Principal, params hostapi.WireHelloParams) (hostapi.WireHelloResult, error) {
	if err := hostapi.CheckProtocolVersion(params.Version); err != nil {
		return hostapi.WireHelloResult{}, err
	}
	if p == nil {
		return hostapi.WireHelloResult{}, hostapi.NewError(hostapi.ErrCodeUnauthorized, "hello requires an authenticated connection")
	}
	now := m.cfg.Clock.Now()

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return hostapi.WireHelloResult{}, hostapi.NewError(hostapi.ErrCodeClosed, "host is shutting down")
	}
	var lease *Lease
	if params.LeaseID != "" {
		if existing, ok := m.leases[params.LeaseID]; ok &&
			!existing.lapsed(now, m.cfg.leaseTTL(), leaseTTLApplies(existing.p)) &&
			p.sameIdentity(existing.p) {
			lease = existing
			lease.touch(now)
		}
	}
	if lease == nil {
		lease = m.newLeaseLocked(p, now)
	}
	caps := m.leaseCapabilities(lease.p)
	return hostapi.WireHelloResult{
		Version:      hostapi.Version,
		MinVersion:   hostapi.MinVersion,
		PID:          m.cfg.PID,
		Build:        m.cfg.Build,
		StartedAt:    m.cfg.StartedAt.UTC(),
		LeaseID:      lease.ID,
		LeaseTTLMs:   m.cfg.Limits.LeaseTTLMs,
		Capabilities: caps,
		Limits:       m.cfg.Limits,
		Transport:    p.Transport,
	}, nil
}

// newLeaseLocked registers a new lease for p. The caller holds m.mu.
//
// The lease's copy gets the lease id as its ID (the application identity of the
// lease), but an empty Identity is first resolved to the caller's original ID so
// IdentityKey keeps returning the stable identity the caller presented: a hello
// renewal by the same principal, and the (principal, clientRequestID) create
// idempotency key, must not resolve to the lease id (§4.2, §4.6).
func (m *Manager) newLeaseLocked(p *Principal, now time.Time) *Lease {
	id := "l-" + newID(12)
	cp := *p
	if cp.Identity == "" {
		cp.Identity = cp.ID
	}
	cp.ID = id
	if cp.Capabilities != nil {
		cp.Capabilities = cloneStrings(cp.Capabilities)
	}
	if cp.SessionIDs != nil {
		cp.SessionIDs = cloneStrings(cp.SessionIDs)
	}
	lease := &Lease{ID: id, p: &cp, createdAt: now, lastActivity: now}
	m.leases[id] = lease
	return lease
}

// leaseCapabilities computes the lease-level capability set announced by hello
// (§4.2): capability strings, not principal policy. history.page is present
// only when this lease may actually read history; batch is granted always, tls
// when the effective HTTP listener serves TLS, http/events.sse on the HTTP
// transport and client.detach when the principal was granted it.
func (m *Manager) leaseCapabilities(p *Principal) []string {
	caps := make([]string, 0, len(hostapi.FixedCapabilities)+8)
	caps = append(caps, hostapi.FixedCapabilities...)
	if p.CanReadHistory() {
		caps = append(caps, hostapi.CapHistoryPage)
	}
	if p.CanInvoke() {
		caps = append(caps, hostapi.CapInvoke)
	}
	if p.Local || p.AllowShell {
		caps = append(caps, hostapi.CapShell)
	}
	if m.cfg.ModelFetch && p.CanModelFetch() {
		caps = append(caps, hostapi.CapModelsFetch)
	}
	if p.Transport == transportHTTP {
		caps = append(caps, hostapi.CapHTTP, hostapi.CapEventsSSE)
	}
	if m.httpTLS() {
		caps = append(caps, hostapi.CapTLS)
	}
	caps = append(caps, hostapi.CapBatch)
	if hostapi.HasCapability(p.Capabilities, hostapi.CapHistory) {
		caps = append(caps, hostapi.CapHistory)
	}
	if hostapi.HasCapability(p.Capabilities, hostapi.CapClientDetach) {
		caps = append(caps, hostapi.CapClientDetach)
	}
	if hostapi.HasCapability(p.Capabilities, hostapi.CapToolsAttach) {
		caps = append(caps, hostapi.CapToolsAttach)
	}
	return caps
}

// lease looks up a live lease, expiring it when its idle TTL elapsed. A
// connection-scoped lease never expires from idleness (leaseTTLApplies): only
// ReleaseLease (connection EOF / detach) or shutdown releases it.
func (m *Manager) lease(id string) (*Lease, bool) {
	if id == "" {
		return nil, false
	}
	now := m.cfg.Clock.Now()
	m.mu.Lock()
	l, ok := m.leases[id]
	m.mu.Unlock()
	if !ok {
		return nil, false
	}
	if l.lapsed(now, m.cfg.leaseTTL(), leaseTTLApplies(l.p)) {
		m.releaseLease(id, "expired")
		return nil, false
	}
	return l, true
}

// ReleaseLease releases a lease on behalf of the transport (socket EOF). It does
// not cancel any running turn: the session becomes ownerless and keeps running
// (§6.1).
func (m *Manager) ReleaseLease(id string) { m.releaseLease(id, "released") }

// releaseLease detaches a lease from every session it owns or observes, fails
// its pending reverse requests and drops its subscriptions. The ownership
// transition runs the policy switch first and marks the session ownerless last
// (§3.4).
func (m *Manager) releaseLease(id, reason string) {
	m.mu.Lock()
	l, ok := m.leases[id]
	if ok {
		delete(m.leases, id)
	}
	m.mu.Unlock()
	if !ok {
		return
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	l.reason = reason
	l.mu.Unlock()
	m.stats.leaseGone.Add(1)

	// Every SSE ticket bound to this lease becomes invalid at once (§5.2:
	// lease release). The ticket store's mutex is a leaf, so this is safe from
	// any path.
	m.revokeLeaseTickets(id)

	// Pending reverse requests of this lease fail immediately (P4 fills the
	// delivery side; the table exists from P3).
	m.router.FailLease(id, reason)

	for _, s := range m.liveSessions() {
		s.onLeaseReleased(id)
	}
}

// ---------- rpc entry ----------

// Call is the single entry point for every rpc method except hello. leaseID is
// the lease the transport resolved for the request (socket: the lease bound to
// the connection; HTTP: X-Pigo-Lease). params is the raw JSON params object.
//
// The returned value is the wire result to marshal. An error is always a
// *hostapi.WireError whose message never carries internals (§4.5, §4.9.14).
func (m *Manager) Call(ctx context.Context, leaseID, method string, params json.RawMessage) (any, error) {
	// hello is not a Call method (§4.1): it is the standalone first request that
	// mints the lease, and it is refused here with -32600 — the same code a batch
	// carrying hello gets — rather than falling through the dispatch table. It is
	// checked before the method table on purpose: hello is not in methodPolicies
	// (the lease it would slide does not exist yet), so a lookup-first order
	// would answer the misleading ERR_UNSUPPORTED, and a request-shape error
	// should not depend on the host's state.
	if method == hostapi.MethodHello {
		return nil, hostapi.NewError(hostapi.CodeInvalidRequest, "hello is dispatched through Hello, not Call")
	}
	pol, ok := methodPolicies[method]
	if !ok {
		return nil, m.unknownMethodError(method)
	}
	if m.isClosed() {
		return nil, hostapi.NewError(hostapi.ErrCodeClosed, "host is shutting down")
	}
	lease, ok := m.lease(leaseID)
	if !ok {
		return nil, hostapi.NewError(hostapi.ErrCodeLeaseExpired,
			"lease is missing or expired; call hello again")
	}
	if !pol.need.allow(lease.p) {
		return nil, errorForbidden(pol.need)
	}

	res, err := m.dispatch(ctx, lease, method, params)
	if err != nil {
		return nil, wireErrorOf(err)
	}
	if !pol.noLease {
		lease.touch(m.cfg.Clock.Now())
	}
	return res, nil
}

// CallFor is the rpc entry point of the HTTP binding (§5.2): the transport
// authenticates the Bearer token into p, reads X-Pigo-Lease into leaseID, and
// the manager resolves the lease itself instead of trusting a transport-supplied
// id.
//
// The guard order mirrors Call: hello is refused with -32600 before the method
// table, an unknown method is -32601, and a shut-down manager answers
// ERR_CLOSED. Then the policy is applied:
//
//   - a lease-free method (only host.status) requires an authenticated
//     principal (ERR_UNAUTHORIZED when p is nil) but NEVER resolves or touches
//     any lease: status polling must not slide a lease, and an unknown or
//     expired lease id must still answer (§5.2);
//   - every other method needs a lease that is live and belongs to this
//     principal: a missing, unknown, lapsed or foreign-principal lease is
//     ERR_LEASE_EXPIRED (1018) — a JSON-RPC application error, not HTTP 401
//     (§5.2). The capability gate reads the lease's principal, the call
//     dispatches, and a successful non-lease-free call slides the lease's
//     lastActivity.
//
// Errors are always *hostapi.WireError (§4.5, §4.9.14).
func (m *Manager) CallFor(ctx context.Context, p *Principal, leaseID, method string, params json.RawMessage) (any, error) {
	// Same shape guards as Call: hello is not a Call method and an unknown name
	// is -32601, both decided before the host's state.
	if method == hostapi.MethodHello {
		return nil, hostapi.NewError(hostapi.CodeInvalidRequest, "hello is dispatched through Hello, not Call")
	}
	pol, ok := methodPolicies[method]
	if !ok {
		return nil, m.unknownMethodError(method)
	}
	if m.isClosed() {
		return nil, hostapi.NewError(hostapi.ErrCodeClosed, "host is shutting down")
	}
	if pol.noLease {
		// host.status: no lease is resolved, created or slid (§5.2).
		if p == nil {
			return nil, hostapi.NewError(hostapi.ErrCodeUnauthorized, "authentication is required")
		}
		if !pol.need.allow(p) {
			return nil, errorForbidden(pol.need)
		}
		res, err := m.dispatch(ctx, nil, method, params)
		if err != nil {
			return nil, wireErrorOf(err)
		}
		return res, nil
	}
	if leaseID == "" {
		return nil, hostapi.NewError(hostapi.ErrCodeLeaseExpired,
			"lease is missing or expired; call hello again")
	}
	lease, ok := m.lease(leaseID)
	if !ok {
		return nil, hostapi.NewError(hostapi.ErrCodeLeaseExpired,
			"lease is missing or expired; call hello again")
	}
	// A lease belonging to another principal is indistinguishable from an
	// expired one (§5.2: 1018, not 401) and must never be used or slid.
	if p == nil || !p.sameIdentity(lease.p) {
		return nil, hostapi.NewError(hostapi.ErrCodeLeaseExpired,
			"lease is missing or expired; call hello again")
	}
	if !pol.need.allow(lease.p) {
		return nil, errorForbidden(pol.need)
	}
	res, err := m.dispatch(ctx, lease, method, params)
	if err != nil {
		return nil, wireErrorOf(err)
	}
	lease.touch(m.cfg.Clock.Now())
	return res, nil
}

// TouchLease slides a live lease's sliding TTL (§5.2). The HTTP transport calls
// it when an SSE stream opens and after every successfully written heartbeat or
// event: only a successful write renews the lease, a failed or timed-out write
// is a broken stream and renews nothing. It returns false — and changes nothing
// — when the lease is unknown, closed or already lapsed, so a lapsed lease is
// never resurrected.
func (m *Manager) TouchLease(id string) bool {
	if id == "" {
		return false
	}
	now := m.cfg.Clock.Now()
	m.mu.Lock()
	l, ok := m.leases[id]
	m.mu.Unlock()
	if !ok {
		return false
	}
	if l.lapsed(now, m.cfg.leaseTTL(), leaseTTLApplies(l.p)) {
		return false
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return false
	}
	l.lastActivity = now
	l.mu.Unlock()
	return true
}

// LeaseIdentity returns the stable principal identity and role of a live lease
// (§5.2), so a transport can compare the Bearer principal with the lease it
// presents. A missing, released or lapsed lease reports ok=false — a lapsed
// lease is treated as gone, never renewed.
func (m *Manager) LeaseIdentity(id string) (identity, role string, ok bool) {
	if id == "" {
		return "", "", false
	}
	now := m.cfg.Clock.Now()
	m.mu.Lock()
	l, found := m.leases[id]
	m.mu.Unlock()
	if !found {
		return "", "", false
	}
	if l.lapsed(now, m.cfg.leaseTTL(), leaseTTLApplies(l.p)) {
		return "", "", false
	}
	return l.p.IdentityKey(), l.p.Role, true
}

// HostStatus returns the host.status payload for the lease-free GET /v2/host
// endpoint (§5.2), including the effective HTTP metadata set with SetHTTP. The
// principal-level capabilities are added by PrincipalCapabilities, never here:
// WireHostStatus is frozen and carries no capabilities (§4.2).
func (m *Manager) HostStatus() hostapi.WireHostStatus { return m.opHostStatus() }

// isClosed reports whether the manager started shutting down.
func (m *Manager) isClosed() bool {
	select {
	case <-m.shutdownCh:
		return true
	default:
		return false
	}
}

// unknownMethodError answers a method the manager does not dispatch. A name that
// is not in the frozen method table is -32601; a known method P3 does not serve
// yet answers ERR_UNAVAILABLE (its capability is not granted), and a reverse
// request name answers ERR_UNSUPPORTED.
func (m *Manager) unknownMethodError(method string) error {
	spec, known := hostapi.MethodByName(method)
	if !known {
		return hostapi.NewError(hostapi.CodeMethodNotFound, "unknown method: "+method)
	}
	switch {
	case spec.Reverse:
		return hostapi.NewError(hostapi.ErrCodeUnsupported, method+" is a reverse request, not a client method")
	default:
		return hostapi.NewError(hostapi.ErrCodeUnsupported, method+" is not available on this host")
	}
}

// ---------- sweeper ----------

// scheduleSweep arms the periodic sweep of expired leases and idle sessions.
func (m *Manager) scheduleSweep() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	m.sweepTimer = m.cfg.Clock.AfterFunc(m.cfg.SweepInterval, func() {
		// The sweep is the manager's own housekeeping timer: a panic here would
		// kill an otherwise healthy host, so it is recovered and logged.
		defer recoverGoroutine("sweep", "")
		m.sweep()
		m.scheduleSweep()
	})
}

// sweep expires idle leases and closes ownerless idle sessions. Everything that
// can block runs outside Manager.mu.
func (m *Manager) sweep() {
	if m.isClosed() {
		return
	}
	now := m.cfg.Clock.Now()

	// Expired SSE tickets and stale tombstones (§5.2).
	m.sweepEventTickets()
	// Expired dynamic tokens (host.issueToken, §4.3).
	m.sweepIssuedTokens()

	// Expired leases. A connection-scoped lease (local socket) lives as long as
	// its connection and is never swept by the idle TTL (leaseTTLApplies).
	m.mu.Lock()
	var expired []string
	for id, l := range m.leases {
		if l.lapsed(now, m.cfg.leaseTTL(), leaseTTLApplies(l.p)) {
			expired = append(expired, id)
		}
	}
	m.mu.Unlock()
	for _, id := range expired {
		m.releaseLease(id, "expired")
	}

	// Ownerless idle sessions.
	idleTTL := m.cfg.idleTTL()
	for _, s := range m.liveSessions() {
		if s.shouldIdleExpire(now, idleTTL) {
			m.stats.idleClosed.Add(1)
			s.startClose(hostapi.CloseReasonIdleExpired)
		}
	}
}

// ---------- shutdown ----------

// Shutdown cancels every session, waits for their finalization up to the close
// grace, releases every lease and stops accepting work (§6.4). reason is the
// server.shutdown reason ("shutdown" or "signal").
func (m *Manager) Shutdown(ctx context.Context, reason string) hostapi.WireShutdownResult {
	if reason == "" {
		reason = hostapi.ShutdownReasonShutdown
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return hostapi.WireShutdownResult{OK: true}
	}
	m.closed = true
	close(m.shutdownCh)
	if m.sweepTimer != nil {
		m.sweepTimer.Stop()
		m.sweepTimer = nil
	}
	sessions := make([]*Session, 0, len(m.sessions))
	for _, e := range m.sessions {
		sessions = append(sessions, e.session)
	}
	m.mu.Unlock()
	// Whatever path runs this shutdown — the host.shutdown rpc, a signal watcher
	// or a test — completion is announced exactly once when it returns.
	defer m.shutdownOnce.Do(func() { close(m.shutdownDone) })

	// Step 1: tell every connected client the host is going away.
	shutdownFrame := controlEvent(hostapi.EventTypeServerShutdown, "", "",
		hostapi.WireServerShutdownData{Reason: reason})
	for _, s := range sessions {
		s.hub.publishControl(shutdownFrame)
	}
	if m.cfg.OnServerShutdown != nil {
		m.cfg.OnServerShutdown(reason)
	}
	m.runShutdownHooks(reason)

	// Step 2: cancel and finalize every session in parallel, bounded by the
	// close grace. Sessions always close with CloseReasonShutdown: `reason`
	// ("shutdown"/"signal") belongs to the server.shutdown frame only — the
	// session.closed enum is closed|shutdown|idle-expired|replaced (§4.4).
	grace := m.cfg.SessionCloseGrace
	if grace <= 0 {
		grace = defaultSessionCloseGrace
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		closeErr error
		timedOut atomic.Bool
	)
	for _, s := range sessions {
		wg.Add(1)
		go func(s *Session) {
			defer wg.Done()
			defer recoverGoroutine("shutdown", s.id)
			res, err := s.waitClose(waitCtx, hostapi.CloseReasonShutdown)
			if err != nil {
				if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, hostapi.ErrCloseTimeout) {
					timedOut.Store(true)
					return
				}
				errMu.Lock()
				if closeErr == nil {
					closeErr = err
				}
				errMu.Unlock()
				return
			}
			if res != nil && !res.OK {
				errMu.Lock()
				if closeErr == nil {
					closeErr = hostapi.NewError(hostapi.ErrCodePersistFailed, "a session did not close cleanly")
				}
				errMu.Unlock()
			}
		}(s)
	}
	wg.Wait()

	// Step 3: fail every remaining reverse request, then release every lease and
	// subscription.
	m.router.FailAll("shutdown")

	m.mu.Lock()
	leaseIDs := make([]string, 0, len(m.leases))
	for id := range m.leases {
		leaseIDs = append(leaseIDs, id)
	}
	m.mu.Unlock()
	for _, id := range leaseIDs {
		m.releaseLease(id, "shutdown")
	}
	// Host shutdown invalidates every SSE ticket and clears the tombstone
	// table (§5.2).
	m.clearEventTickets()

	res := hostapi.WireShutdownResult{OK: true}
	if timedOut.Load() {
		res.OK = false
		res.TimedOut = true
	} else if closeErr != nil {
		res.OK = false
		res.Error = wireErrorOf(closeErr)
	}
	return res
}

// ShutdownDone is closed once Shutdown finished finalizing every session and
// releasing every lease. A transport waits on it before cutting its connections
// and removing its files (§6.4, TC-LIFE-001).
func (m *Manager) ShutdownDone() <-chan struct{} { return m.shutdownDone }

// Wait blocks until the manager has shut down or ctx is done.
func (m *Manager) Wait(ctx context.Context) error {
	select {
	case <-m.shutdownCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
