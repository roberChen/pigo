// This file implements the manager's registry helpers, id reservation and the
// bounded idempotency / result caches (spec-host-standard-interface §4.6, §6.1,
// §6.4).
package hostmanager

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostconvert"
	"github.com/roberChen/pigo/internal/session"
)

// promptIdemEntry is one session.prompt idempotency row, keyed by
// (sessionId, clientPromptID) (§4.6).
type promptIdemEntry struct {
	clientPromptID string
	fingerprint    string
	result         hostapi.WireSubmitResult
	createdAt      time.Time
}

// createIdemEntry is one session.create idempotency row, keyed by
// (principal, clientRequestID) (§4.6).
type createIdemEntry struct {
	clientRequestID string
	sessionID       string
	fingerprint     string
	createdAt       time.Time
}

// closeCacheEntry is one finalized session's cached close result (§6.4).
type closeCacheEntry struct {
	result hostapi.WireCloseResult
	at     time.Time
}

// register adds a live session to the registry.
func (m *Manager) register(s *Session) {
	m.mu.Lock()
	m.sessions[s.id] = &sessionEntry{session: s}
	delete(m.reserved, s.id)
	m.mu.Unlock()
}

// deleteSession removes a finalized session from the registry, caches its close
// result and fails any reverse requests that were still pending for it.
func (m *Manager) deleteSession(id string, result hostapi.WireCloseResult, reason string) {
	now := m.cfg.Clock.Now()
	m.mu.Lock()
	delete(m.sessions, id)
	delete(m.reserved, id)
	m.closeCache[id] = closeCacheEntry{result: result, at: now}
	m.closeOrd = append(m.closeOrd, id)
	m.pruneCloseCacheLocked(now)
	m.mu.Unlock()
	m.router.FailSession(id, reason)
	// session.close invalidates every SSE ticket bound to the session (§5.2).
	// publishSessionClosed already revoked them; this is the deletion-path
	// backstop.
	m.revokeSessionTickets(id)
}

// pruneCloseCacheLocked drops expired entries and trims the cache to its bound.
// The caller holds m.mu.
func (m *Manager) pruneCloseCacheLocked(now time.Time) {
	ttl := m.cfg.CloseResultTTL
	kept := m.closeOrd[:0]
	for _, id := range m.closeOrd {
		entry, ok := m.closeCache[id]
		if !ok {
			continue
		}
		if now.Sub(entry.at) > ttl {
			delete(m.closeCache, id)
			continue
		}
		kept = append(kept, id)
	}
	m.closeOrd = kept
	for len(m.closeCache) > m.cfg.CloseResultCap && len(m.closeOrd) > 0 {
		oldest := m.closeOrd[0]
		m.closeOrd = m.closeOrd[1:]
		delete(m.closeCache, oldest)
	}
}

// cachedClose returns a finalized session's cached close result while it is
// still inside the cache window (§6.4).
func (m *Manager) cachedClose(id string) (hostapi.WireCloseResult, bool) {
	now := m.cfg.Clock.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.closeCache[id]
	if !ok {
		return hostapi.WireCloseResult{}, false
	}
	if now.Sub(entry.at) > m.cfg.CloseResultTTL {
		delete(m.closeCache, id)
		return hostapi.WireCloseResult{}, false
	}
	return entry.result, true
}

// allocateID reserves a fresh session id. Reservation happens before the factory
// runs so two concurrent creates can never share an id (§6.1).
//
// The id is never reused while it is reserved (a create in flight) or registered
// (a live session, including one that is closing: a session stays in sessions
// until its finalizer has persisted it and deleteSession runs, so "not reusable
// until finalization" is enforced by the registry itself rather than a separate
// tombstone table). The monotonic idGen also keeps two allocations in the same
// microsecond apart.
func (m *Manager) allocateID() (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for attempt := 0; attempt < 64; attempt++ {
		ts := m.idGen.next(m.cfg.Clock.Now().UnixMicro())
		id := session.NewID(time.UnixMicro(ts))
		if m.reserved[id] || m.sessions[id] != nil {
			continue
		}
		m.reserved[id] = true
		return id, nil
	}
	return "", hostapi.NewError(hostapi.CodeInternal, "could not allocate a session id")
}

// releaseReservation frees an id reserved by a create that failed.
func (m *Manager) releaseReservation(id string) {
	m.mu.Lock()
	delete(m.reserved, id)
	m.mu.Unlock()
}

// newEpoch returns a fresh epoch id for one session assembly (§4.4 rule 1).
func (m *Manager) newEpoch() string { return "e-" + newID(8) }

// hasPersisted reports whether the session store holds a transcript for id.
func (m *Manager) hasPersisted(id string) bool {
	return m.store != nil && m.store.Exists(id)
}

// storeHeader loads a persisted session header.
func (m *Manager) storeHeader(id string) (session.SessionHeader, error) {
	if m.store == nil {
		return session.SessionHeader{}, os.ErrNotExist
	}
	return m.store.LoadHeader(id)
}

// cwdAllowed reports whether the lease's principal may act on the session's
// working directory (§5.4).
func (m *Manager) cwdAllowed(lease *Lease, s *Session) bool {
	cwd := s.currentCwd()
	if resolved, err := m.resolveCwd(cwd); err == nil {
		cwd = resolved
	}
	return m.allowCwd(lease.p, cwd)
}

// sessionConfig assembles the factory input for one session (§3.4). Only cwd,
// model, title and the session id come from the request; the approver, prompter,
// trust store and policy are the server's.
func (m *Manager) sessionConfig(lease *Lease, id, cwd, model, title string, resume bool) SessionConfig {
	cfg := SessionConfig{
		Cwd:               cwd,
		Model:             model,
		Title:             title,
		SessionID:         id,
		Resume:            resume,
		Approve:           lease.p.Local && m.cfg.Approve,
		DenySideEffects:   m.denyFor(lease.p),
		PermissionTimeout: m.cfg.PermissionTimeout,
		AskTimeout:        m.cfg.AskTimeout,
		Trust:             m.cfg.Trust,
		Prompter:          &prompter{m: m, sessionID: id, owner: m.ownerLookup(id)},
		Approver:          &approver{m: m, sessionID: id, owner: m.ownerLookup(id)},
		ownerWatch:        newOwnerWatch(false),
	}
	return cfg
}

// ownerLookup returns a function resolving the session's current owner lease at
// call time, so the approver and prompter always address the live owner.
func (m *Manager) ownerLookup(id string) func() *Lease {
	return func() *Lease {
		s := m.session(id)
		if s == nil {
			return nil
		}
		ownerID := s.OwnerLease()
		if ownerID == "" {
			return nil
		}
		l, ok := m.lease(ownerID)
		if !ok {
			return nil
		}
		return l
	}
}

// factoryError maps a factory failure onto a wire error without leaking
// internals: a factory's message describes configuration (unknown model, bad
// provider settings), which the client needs, but it is bounded and single-line.
func factoryError(err error) error {
	if err == nil {
		return nil
	}
	var we *hostapi.WireError
	if errors.As(err, &we) && we.Code != 0 {
		cp := *we
		return &cp
	}
	return hostapi.NewError(hostapi.ErrCodeUnavailable, sanitizeMessage(err.Error()))
}

// sanitizeMessage trims a user-facing message to one bounded line (§4.9.14).
func sanitizeMessage(s string) string {
	const maxRunes = 512
	runes := []rune(s)
	for i, r := range runes {
		if r == '\n' || r == '\r' {
			runes[i] = ' '
		}
	}
	if len(runes) > maxRunes {
		runes = append(runes[:maxRunes], '…')
	}
	return string(runes)
}

// isAbsPath / joinPath wrap filepath so the cwd resolution reads the same as
// §5.4 describes.
func isAbsPath(p string) bool       { return filepath.IsAbs(p) }
func joinPath(dir, p string) string { return filepath.Join(dir, p) }

// ---------- idempotency tables ----------

// lookupCreateIdem finds a create idempotency row for (principal, ID). The key
// is the principal's stable identity, not the lease id: the same token across a
// reconnect is the same principal, while a different token always gets its own
// row (§4.6).
func (m *Manager) lookupCreateIdem(lease *Lease, clientRequestID string) (createIdemEntry, bool) {
	key := createIdemKey(lease, clientRequestID)
	now := m.cfg.Clock.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.createIdem[key]
	if !ok {
		return createIdemEntry{}, false
	}
	if now.Sub(entry.createdAt) > m.cfg.CreateIdempotencyTTL {
		delete(m.createIdem, key)
		return createIdemEntry{}, false
	}
	entry.clientRequestID = clientRequestID
	return entry, true
}

// rememberCreateIdem records a create idempotency row, trimming the table.
func (m *Manager) rememberCreateIdem(lease *Lease, clientRequestID string, entry createIdemEntry) {
	key := createIdemKey(lease, clientRequestID)
	entry.clientRequestID = clientRequestID
	now := m.cfg.Clock.Now()
	m.mu.Lock()
	m.createIdem[key] = entry
	m.createOrd = append(m.createOrd, key)
	ttl := m.cfg.CreateIdempotencyTTL
	kept := m.createOrd[:0]
	for _, k := range m.createOrd {
		e, ok := m.createIdem[k]
		if !ok {
			continue
		}
		if now.Sub(e.createdAt) > ttl {
			delete(m.createIdem, k)
			continue
		}
		kept = append(kept, k)
	}
	m.createOrd = kept
	for len(m.createIdem) > m.cfg.CreateIdempotencyCap && len(m.createOrd) > 0 {
		oldest := m.createOrd[0]
		m.createOrd = m.createOrd[1:]
		delete(m.createIdem, oldest)
	}
	m.mu.Unlock()
}

// forgetCreateIdem drops one row (the session behind it is gone).
func (m *Manager) forgetCreateIdem(lease *Lease, clientRequestID string) {
	key := createIdemKey(lease, clientRequestID)
	m.mu.Lock()
	delete(m.createIdem, key)
	m.mu.Unlock()
}

// createIdemKey is the session.create idempotency key: (principal identity,
// clientRequestID) (§4.6).
func createIdemKey(lease *Lease, clientRequestID string) string {
	return lease.p.IdentityKey() + "\x00" + clientRequestID
}

// maxSessionIDBytes bounds a client-supplied session id. A real id from
// session.NewID is about 30 bytes; the cap keeps an over-long id from becoming
// a long filename or a pointless lookup.
const maxSessionIDBytes = 128

// validSessionID reports whether id is a safe single-token session id. Session
// ids reach the session store as a filename ("<id>.jsonl") and the factory as
// the runtime's session id, so a client-supplied id must never carry a path
// separator, a NUL or a traversal component (§5.4 secret/parameter hygiene).
//
// The check is deliberately a charset-and-traversal rule rather than a strict
// timestamp regex: ids minted by session.NewID ("20260710-142530-000123-a1b2c3d4")
// and ids already persisted by earlier builds or tests ("stored-outside",
// "claim-race-1") are all single tokens of letters, digits, '-' and '_'.
func validSessionID(id string) bool {
	if id == "" || len(id) > maxSessionIDBytes {
		return false
	}
	if id == "." || id == ".." {
		return false
	}
	if filepath.IsAbs(id) || filepath.VolumeName(id) != "" {
		return false
	}
	for _, r := range id {
		switch {
		case r == '/' || r == '\\' || r == 0:
			return false
		case r < 0x20 || r == 0x7f:
			return false
		}
	}
	return true
}

// checkSessionID validates a client-supplied session id and returns the wire
// error a malformed id deserves. The message never echoes the value back.
func checkSessionID(id string) error {
	if !validSessionID(id) {
		return hostapi.NewError(hostapi.CodeInvalidParams, "sessionId is not a valid session identifier")
	}
	return nil
}

// lookupPromptIdem finds a session's prompt idempotency row.
func (s *Session) lookupPromptIdem(clientPromptID string) (promptIdemEntry, bool) {
	s.idemMu.Lock()
	defer s.idemMu.Unlock()
	entry, ok := s.promptIdem[clientPromptID]
	if !ok {
		return promptIdemEntry{}, false
	}
	if s.m.cfg.Clock.Now().Sub(entry.createdAt) > s.m.cfg.PromptIdempotencyTTL {
		delete(s.promptIdem, clientPromptID)
		return promptIdemEntry{}, false
	}
	return entry, true
}

// rememberPromptIdem records a prompt idempotency row, trimming the table.
func (s *Session) rememberPromptIdem(clientPromptID string, entry promptIdemEntry) {
	now := s.m.cfg.Clock.Now()
	s.idemMu.Lock()
	defer s.idemMu.Unlock()
	s.promptIdem[clientPromptID] = entry
	s.promptOrd = append(s.promptOrd, clientPromptID)
	ttl := s.m.cfg.PromptIdempotencyTTL
	kept := s.promptOrd[:0]
	for _, id := range s.promptOrd {
		e, ok := s.promptIdem[id]
		if !ok {
			continue
		}
		if now.Sub(e.createdAt) > ttl {
			delete(s.promptIdem, id)
			continue
		}
		kept = append(kept, id)
	}
	s.promptOrd = kept
	for len(s.promptIdem) > s.m.cfg.PromptIdempotencyCap && len(s.promptOrd) > 0 {
		oldest := s.promptOrd[0]
		s.promptOrd = s.promptOrd[1:]
		delete(s.promptIdem, oldest)
	}
}

// setTitle records the session title given at creation.
func (s *Session) setTitle(title string) {
	s.mu.Lock()
	s.title = title
	s.mu.Unlock()
}

// sessionInfo is the session header projection. It goes through the hostconvert
// encoder so createdAt/updatedAt are normalized to UTC like every other wire
// time (§4.9.2); the id is the manager's session id, not the host snapshot's
// internal label.
func (s *Session) sessionInfo() hostapi.WireSessionInfo {
	snap := s.host.Snapshot()
	snap.Session.ID = s.id
	return hostconvert.ToWireSessionInfo(hostconvert.SnapshotInput{
		Snapshot: snap,
		Meta: hostconvert.SnapshotMeta{
			Model:    snap.Model.ID,
			Provider: snap.Model.Provider,
			Title:    s.Title(),
		},
	})
}

// currentCwd is the session's effective working directory.
func (s *Session) currentCwd() string {
	if cwd := s.host.Snapshot().Session.Cwd; cwd != "" {
		return cwd
	}
	return s.m.cfg.StartupCwd
}

// isRunning reports whether the session has an operation in flight, which is
// what makes an ownerless session observer-only (§6.1).
func (s *Session) isRunning() bool {
	snap := s.host.Snapshot()
	return snap.Busy || snap.ShellBusy
}

// observedBy reports whether leaseID observes the session.
func (s *Session) observedBy(leaseID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.observers[leaseID]
}

// detachLease drops one lease from the session: ownership becomes ownerless, an
// observer relation is removed, and the lease's subscriptions end with a
// detached reason. A running turn is never cancelled (§4.3, §6.1).
func (s *Session) detachLease(leaseID string) (owned, observed bool) {
	if s.OwnerLease() == leaseID {
		s.becomeOwnerless()
		owned = true
	}
	if s.observedBy(leaseID) {
		s.removeObserver(leaseID)
		observed = true
	}
	s.hub.removeLeaseSubs(leaseID, hostapi.ResyncDetached)
	s.closeAttachmentsForLease(leaseID, hostapi.ToolCloseDetached)
	return owned, observed
}

// setResult projects one configuration setter's result (§4.3).
func (s *Session) setResult(res agenthost.SetResult) hostapi.WireSetResult {
	in := s.snapshotInput()
	in.Snapshot = res.Snapshot
	return hostapi.WireSetResult{
		Snapshot: hostconvert.ToWireSnapshot(in),
		Text:     res.Text,
	}
}

// Compile-time proof that the two reverse-request seams satisfy the host's
// interfaces (§3.3 item 3).
var (
	_ agenthost.Approver = (*approver)(nil)
	_ agenthost.Prompter = (*prompter)(nil)
)
