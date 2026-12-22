// This file implements the dynamic token registry and the `host.issueToken`
// operation (spec-host-standard-interface §4.3 host.issueToken, §5.4 item 9,
// TC-SEC-019).
//
// An issued token is a NEW principal and a NEW lease, never a view onto the
// caller's own: it has its own stable identity (so its leases renew under it
// alone and its session.create idempotency rows are its own), its own role, its
// own capability set and — when the request names `sessionIds` — its own session
// scope. The registry stores only the SHA-256 digest of the token, so a heap
// dump or a debug print of the table carries no usable credential; the token
// value itself exists once, in the success response, and never enters a log
// line, an event, a header or host.status.
//
// The manager owns the registry (hosthttp must not): the HTTP transport asks it
// to resolve a presented Bearer token through ResolveIssuedToken, which is the
// same direction the transport already uses for every other manager call.
package hostmanager

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
)

// issuedTokenTableCap bounds the registry. Every row is small and expired rows
// are pruned on each add/resolve/sweep, so the cap only guards a host that is
// asked to mint tokens in a loop.
const issuedTokenTableCap = 4096

// issuedTokenEntropyBytes is the token entropy: 32 bytes = 256 bits, the same
// order as the static tokens hostpath.NewToken generates.
const issuedTokenEntropyBytes = 32

// issuedTokenKey is the registry key: the SHA-256 digest of the token value.
type issuedTokenKey [sha256.Size]byte

// issuedTokenRecord is one issued token's authority. It carries no token
// material — the digest in the map key is all that is kept.
type issuedTokenRecord struct {
	// identity is the principal's stable identity across connections. It is
	// derived from the digest, so it is stable for the token's lifetime and
	// carries nothing a log could turn into a credential.
	identity string
	// role is hostapi.RoleOwner or hostapi.RoleObserver: the role the caller
	// minted, never wider than the caller's own.
	role string
	// capabilities is the granted set: requested ∩ caller's delegatable set
	// (§4.3, §5.4 item 9).
	capabilities []string
	// sessionIDs is the session scope. Empty/nil means unrestricted.
	sessionIDs []string
	expiresAt  time.Time
}

// expired reports whether the token is no longer valid at now.
func (r *issuedTokenRecord) expired(now time.Time) bool {
	return !now.Before(r.expiresAt)
}

// issuedTokenStore is the manager's dynamic token table. Its mutex is a leaf:
// nothing is called while it is held, so it can be touched from any path
// (including token resolution on the HTTP request goroutine) without forming a
// lock-order cycle.
type issuedTokenStore struct {
	mu     sync.Mutex
	tokens map[issuedTokenKey]*issuedTokenRecord
	// order records keys in insert order so the oldest row can be evicted when
	// the table is full.
	order []issuedTokenKey
}

// issuedTokenHash returns the digest a token is stored and looked up under.
func issuedTokenHash(token string) issuedTokenKey {
	return sha256.Sum256([]byte(token))
}

// add records one issued token. Expired rows are pruned first, then the oldest
// row is evicted if the table is still full.
func (s *issuedTokenStore) add(key issuedTokenKey, rec *issuedTokenRecord, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tokens == nil {
		s.tokens = make(map[issuedTokenKey]*issuedTokenRecord)
	}
	s.pruneLocked(now)
	for len(s.tokens) >= issuedTokenTableCap && len(s.order) > 0 {
		oldest := s.order[0]
		s.order = s.order[1:]
		delete(s.tokens, oldest)
	}
	s.tokens[key] = rec
	s.order = append(s.order, key)
}

// lookup resolves a presented token to its record. An unknown, expired or
// already pruned token answers false; an expired row is dropped on the way out
// so the table never accumulates stale rows. The lookup is a Go map lookup on a
// SHA-256 digest: its timing cannot be turned into a usable credential because
// the digest has no invertible relation to the token value.
func (s *issuedTokenStore) lookup(token string, now time.Time) (*issuedTokenRecord, bool) {
	key := issuedTokenHash(token)
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.tokens[key]
	if !ok {
		return nil, false
	}
	if rec.expired(now) {
		s.deleteLocked(key)
		return nil, false
	}
	cp := *rec
	cp.capabilities = cloneStrings(rec.capabilities)
	cp.sessionIDs = cloneStrings(rec.sessionIDs)
	return &cp, true
}

// prune removes every expired row and reports how many went.
func (s *issuedTokenStore) prune(now time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := len(s.tokens)
	s.pruneLocked(now)
	return before - len(s.tokens)
}

// clear drops every row (host shutdown).
func (s *issuedTokenStore) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens = nil
	s.order = nil
}

// pruneLocked drops expired rows. The caller holds s.mu.
func (s *issuedTokenStore) pruneLocked(now time.Time) {
	if len(s.tokens) == 0 {
		return
	}
	kept := s.order[:0]
	for _, key := range s.order {
		rec, ok := s.tokens[key]
		if !ok {
			continue
		}
		if rec.expired(now) {
			delete(s.tokens, key)
			continue
		}
		kept = append(kept, key)
	}
	s.order = kept
}

// deleteLocked removes one row. The caller holds s.mu.
func (s *issuedTokenStore) deleteLocked(key issuedTokenKey) {
	if _, ok := s.tokens[key]; !ok {
		return
	}
	delete(s.tokens, key)
	for i, k := range s.order {
		if k == key {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
}

// resolveIssuedTokenTTL resolves the requested ttlMs into the effective token
// lifetime (§4.3): an omitted or non-positive request means the protocol
// default (10m) clamped to the configured maximum; a larger request is clamped
// to the configured maximum. The comparison happens in milliseconds before the
// conversion, so a huge ttlMs can neither overflow a time.Duration nor escape
// the clamp.
func (m *Manager) resolveIssuedTokenTTL(ttlMs int) time.Duration {
	max := m.cfg.IssuedTokenTTL
	if max <= 0 {
		max = defaultIssuedTokenTTL
	}
	def := defaultIssuedTokenLifetime
	if def > max {
		def = max
	}
	if ttlMs <= 0 {
		return def
	}
	if int64(ttlMs) > int64(max/time.Millisecond) {
		return max
	}
	if d := time.Duration(ttlMs) * time.Millisecond; d > 0 {
		return d
	}
	return def
}

// opHostIssueToken implements host.issueToken (§4.3, §5.4 item 9).
//
// Callable only by an owner token or a local socket control connection; the
// method table already refuses an observer with ERR_FORBIDDEN, and the check is
// repeated here so the operation is safe even if a future policy table widens
// the gate. The granted capability set is requested ∩ caller's delegatable set:
// issuance can narrow authority, never widen it. The role may not escalate —
// only an owner can mint an owner, and an observer never reaches this code.
//
// The delegatable set is the caller's Capabilities strings plus one role-derived
// capability that is both actually held and expressed as a capability string:
// an owner's CanReadHistory() is true by role, so an owner may delegate
// CapHistory to an issued observer token even when the HTTP owner principal
// does not carry the history string (NewHTTPPrincipal only adds it when the
// token presents it). At this point CanReadHistory() is equivalent to owner:
// the !IsOwner() gate above has already hard-refused every non-owner, so
// adding CapHistory can only narrow the history read the owner already holds,
// never widen it. The observer token reads exactly that history, and
// ResolveIssuedToken rebuilds the principal as observer+history, which
// CanReadHistory() admits. The reports/skills capability strings exist, but the
// role-derived permissions they resemble (CanReport/CanView/CanControl) consult
// only IsOwner(), never those strings — so they grant no role-derived
// permission and take no part in role-derived delegation; only history is
// delegatable because CanReadHistory() admits both the owner role and the
// history string. Issuance never widens.
//
// `sessionIds` may only name sessions the calling lease can already reach (a
// live session it owns or observes, or a persisted transcript inside its cwd
// allowlist); anything else answers ERR_FORBIDDEN without saying which part
// failed. Every id is checked, so the answer cannot be used to probe for
// another client's live session. A caller whose own principal carries a
// non-empty SessionIDs scope may only issue a subset of that scope (possibly
// the whole scope): an omitted or empty request is ERR_FORBIDDEN, never an
// unscoped token, and an out-of-scope id is refused like any inaccessible one
// — issuance must fail closed and can never enlarge the caller's session
// scope.
//
// The token value never appears in a log line, an error message or an event.
func (m *Manager) opHostIssueToken(lease *Lease, params json.RawMessage) (any, error) {
	if lease == nil || lease.p == nil {
		return nil, hostapi.NewError(hostapi.ErrCodeUnauthorized, "host.issueToken requires an authenticated connection")
	}
	var p hostapi.WireIssueTokenParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	// The role must be one of the two wire roles. An empty or unknown value is
	// refused rather than defaulted: silently minting an owner token from a typo
	// is exactly the escalation this method must not allow.
	role := strings.TrimSpace(p.Role)
	if role != hostapi.RoleOwner && role != hostapi.RoleObserver {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "role must be owner or observer")
	}
	if !lease.p.IsOwner() {
		return nil, hostapi.NewError(hostapi.ErrCodeForbidden, "host.issueToken requires an owner token")
	}

	// Capability intersection: only what the caller can already delegate may be
	// granted (§4.3, §5.4 item 9). Start from the caller's capability strings
	// and add CapHistory when the caller's role already reads history — an owner
	// always does, so an HTTP owner without the history string can still narrow
	// it into an issued observer token. hostapi's vocabulary is the shared one,
	// so a capability the caller never held is dropped rather than escalated.
	delegatable := cloneStrings(lease.p.Capabilities)
	if lease.p.CanReadHistory() && !hostapi.HasCapability(delegatable, hostapi.CapHistory) {
		delegatable = append(delegatable, hostapi.CapHistory)
	}
	granted := make([]string, 0, len(p.Capabilities))
	for _, c := range p.Capabilities {
		if !hostapi.HasCapability(delegatable, c) {
			continue
		}
		if !hostapi.HasCapability(granted, c) {
			granted = append(granted, c)
		}
	}

	// Session scope: every named session must already be reachable by the
	// caller, and a session-scoped caller may only issue a subset of its own
	// scope. A malformed id is a parameter error (it can never name a session);
	// an id outside the caller's reach is ERR_FORBIDDEN and reveals nothing.
	scope := make([]string, 0, len(p.SessionIDs))
	seenSession := make(map[string]bool, len(p.SessionIDs))
	for _, id := range p.SessionIDs {
		if err := checkSessionID(id); err != nil {
			return nil, err
		}
		if !m.sessionAccessible(lease, id) {
			return nil, hostapi.NewError(hostapi.ErrCodeForbidden,
				"sessionIds may only cover sessions this client can access")
		}
		if !seenSession[id] {
			seenSession[id] = true
			scope = append(scope, id)
		}
	}
	if len(scope) == 0 {
		// A session-scoped caller cannot mint an unscoped token: an omitted or
		// empty request must fail closed instead of escaping the caller's own
		// scope. Unscoped callers (local socket owner, static HTTP owner) keep
		// the existing behaviour and get an unrestricted token.
		if len(lease.p.SessionIDs) > 0 {
			return nil, hostapi.NewError(hostapi.ErrCodeForbidden,
				"a session-scoped token cannot issue an unscoped token")
		}
		scope = nil
	}

	now := m.cfg.Clock.Now()
	expiresAt := now.Add(m.resolveIssuedTokenTTL(p.TTLMs)).UTC()
	token := newID(issuedTokenEntropyBytes)
	key := issuedTokenHash(token)
	rec := &issuedTokenRecord{
		identity:     issuedTokenIdentity(key),
		role:         role,
		capabilities: granted,
		sessionIDs:   scope,
		expiresAt:    expiresAt,
	}
	m.issued.add(key, rec, now)
	return hostapi.WireIssueTokenResult{Token: token, ExpiresAt: expiresAt}, nil
}

// issuedTokenIdentity derives the stable principal identity of an issued token
// from its digest. Like the static token identities of hosthttp it is derived
// from the digest, so it is stable for the token's lifetime and carries no
// material a log could turn back into a credential.
func issuedTokenIdentity(key issuedTokenKey) string {
	return "issued-token:" + hex.EncodeToString(key[:16])
}

// sessionAccessible reports whether the calling lease can already reach id: a
// live session it owns or observes (inside its cwd allowlist), or a persisted
// transcript whose cwd its principal may use. It is the §4.3 "sessionIds 只能
// 覆盖调用者可访问会话" check. The first gate is the caller's own principal
// scope: a session-scoped caller may only issue tokens for sessions inside that
// scope, so issuance can never escape it. Its only call site is
// opHostIssueToken, and the check lives here so every path (live and persisted)
// shares the same fail-closed scope check.
func (m *Manager) sessionAccessible(lease *Lease, id string) bool {
	if !principalAllowsSession(lease.p, id) {
		return false
	}
	if s := m.session(id); s != nil {
		if !s.visibleTo(lease.ID) {
			return false
		}
		return m.cwdAllowed(lease, s)
	}
	// A persisted transcript that is not live: the same reachability
	// session.resume would grant, minus the live-session visibility rules.
	if !m.hasPersisted(id) {
		return false
	}
	hdr, err := m.storeHeader(id)
	if err != nil {
		return false
	}
	cwd := hdr.Cwd
	if strings.TrimSpace(cwd) == "" {
		cwd = m.cfg.StartupCwd
	}
	if resolved, rerr := m.resolveCwd(cwd); rerr == nil {
		cwd = resolved
	}
	return m.allowCwd(lease.p, cwd)
}

// ResolveIssuedToken resolves a presented bearer token against the dynamic
// token registry and returns the principal it stands for (§4.3, §5.4). The
// second result is false for a token this host never issued, for an expired one
// and for an empty value — the HTTP transport then falls back to its static
// owner/observer comparison.
//
// The principal is built exactly like a static HTTP principal (role, cwd and
// invoke allowlists from the host configuration) from the issued record's role
// and granted capability set, plus the record's session scope. Its stable
// identity is the record's, so two connections presenting the same issued token
// are the same principal — but each hello mints its own lease, never the
// issuing caller's (§4.3: 不继承调用者 lease).
func (m *Manager) ResolveIssuedToken(token string) (*Principal, bool) {
	if token == "" || m.isClosed() {
		return nil, false
	}
	rec, ok := m.issued.lookup(token, m.cfg.Clock.Now())
	if !ok {
		return nil, false
	}
	p := m.NewHTTPPrincipal(rec.identity, rec.role, rec.capabilities...)
	// The record is authoritative about the role: a token minted as an observer
	// resolves as an observer whatever the host switches are.
	p.Role = rec.role
	if len(rec.sessionIDs) > 0 {
		p.SessionIDs = rec.sessionIDs
	}
	return p, true
}

// principalAllowsSession reports whether a session-scoped principal may act on
// id. A nil principal or an empty scope is unrestricted, so static tokens and
// local socket connections are unaffected by the scope field.
func principalAllowsSession(p *Principal, id string) bool {
	if p == nil || len(p.SessionIDs) == 0 {
		return true
	}
	for _, s := range p.SessionIDs {
		if s == id {
			return true
		}
	}
	return false
}

// sweepIssuedTokens drops expired rows. It runs from the periodic sweep.
func (m *Manager) sweepIssuedTokens() { m.issued.prune(m.cfg.Clock.Now()) }
