// This file implements the session-level rpc operations
// (spec-host-standard-interface §4.3, §4.6, §4.10, §6.1, §6.2).
package hostmanager

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostconvert"
	"github.com/roberChen/pigo/internal/hostwire"
)

// maxClientIDBytes bounds clientPromptID (§4.6: ≤128 bytes).
const maxClientIDBytes = 128

// ---------- lookups ----------

// session returns a live registered session (including one that is closing).
func (m *Manager) session(id string) *Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.sessions[id]; ok {
		return e.session
	}
	return nil
}

// sessionForRead resolves a session for a read/observe call. A session owned or
// observed by another lease, or one that was already finalized, is reported as
// not found so its existence does not leak (§4.5).
//
// A session-scoped principal (a token minted by host.issueToken with
// `sessionIds`) is refused with ERR_FORBIDDEN for any id outside its scope
// BEFORE the lookup, so an out-of-scope id answers the same whether or not the
// session exists — the scope cannot be used to probe for other clients'
// sessions (§4.3).
func (m *Manager) sessionForRead(lease *Lease, id string) (*Session, error) {
	if !principalAllowsSession(lease.p, id) {
		return nil, hostapi.NewError(hostapi.ErrCodeForbidden,
			"session is outside this token's session scope")
	}
	s := m.session(id)
	if s == nil {
		return nil, hostapi.NewError(hostapi.ErrCodeNotFound, "session not found")
	}
	if !s.visibleTo(lease.ID) {
		return nil, hostapi.NewError(hostapi.ErrCodeNotFound, "session not found or not visible to this client")
	}
	return s, nil
}

// sessionForControl resolves a session for a mutating or owner-only call: it
// must be owned by this lease, and it must not be closing. The session-scope
// check of sessionForRead applies here too and runs first.
func (m *Manager) sessionForControl(lease *Lease, id string) (*Session, error) {
	if !principalAllowsSession(lease.p, id) {
		return nil, hostapi.NewError(hostapi.ErrCodeForbidden,
			"session is outside this token's session scope")
	}
	s := m.session(id)
	if s == nil {
		return nil, hostapi.NewError(hostapi.ErrCodeNotFound, "session not found")
	}
	if s.isClosing() {
		return nil, hostapi.NewError(hostapi.ErrCodeClosed, "session is closing")
	}
	owner := s.OwnerLease()
	if owner == "" {
		return nil, hostapi.NewError(hostapi.ErrCodeForbidden, "session has no owner; resume it to take ownership")
	}
	if owner != lease.ID {
		return nil, hostapi.NewError(hostapi.ErrCodeForbidden, "session is owned by another client")
	}
	return s, nil
}

// ---------- create ----------

// opSessionCreate creates a session and makes this lease its owner (§4.3,
// §6.1). The cwd is validated against the principal's allowlist before any
// resource is allocated, so a denied request leaves no reservation behind.
func (m *Manager) opSessionCreate(ctx context.Context, lease *Lease, params json.RawMessage) (any, error) {
	var p hostapi.WireSessionCreateParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	// A session-scoped token (host.issueToken with `sessionIds`) may only reach
	// the sessions it was scoped to. A brand-new session id is outside that
	// scope by construction, so the create is refused rather than minting a
	// session the caller could never touch again (§4.3).
	if len(lease.p.SessionIDs) > 0 {
		return nil, hostapi.NewError(hostapi.ErrCodeForbidden,
			"a session-scoped token cannot create sessions")
	}
	cwd, err := m.validateCreateCwd(lease, p.Cwd)
	if err != nil {
		return nil, err
	}
	subscribe := p.Subscribe == nil || *p.Subscribe

	// Idempotency is scoped to (principal, clientRequestID) (§4.6). The gate
	// serializes concurrent retries that share the key: the attempt in flight
	// holds it across the assembly and the remember, so a retry arriving while
	// the factory is still running waits here and then replays the finished row
	// instead of assembling a second session. A failed attempt releases the gate
	// without writing a row, so a later retry proceeds normally.
	if p.ClientRequestID != "" {
		release, gerr := m.createGate.acquire(ctx, createIdemKey(lease, p.ClientRequestID))
		if gerr != nil {
			return nil, gerr
		}
		defer release()
		if entry, ok := m.lookupCreateIdem(lease, p.ClientRequestID); ok {
			if entry.fingerprint != createFingerprint(cwd, p.Model, p.Title) {
				return nil, hostapi.NewError(hostapi.ErrCodeConflict,
					"clientRequestID was already used with different create parameters")
			}
			return m.replayCreate(lease, entry, subscribe)
		}
	}

	id, err := m.allocateID()
	if err != nil {
		return nil, err
	}
	now := m.cfg.Clock.Now()
	epoch := m.newEpoch()

	hub := newHub(m, id, epoch, nil, 0)
	cfg := m.sessionConfig(lease, id, cwd, p.Model, p.Title, false)
	cfg.OnSnapshotChanged = hub.markDirty
	host, err := m.factory.NewSession(ctx, cfg)
	if err != nil {
		m.releaseReservation(id)
		return nil, factoryError(err)
	}
	hs := host.HistorySnapshot()
	hub.setHistory(hs.History, hs.ViewRev)

	s := newSession(m, id, epoch, host, hub, now)
	s.ownerWatch = cfg.ownerWatch
	s.setTitle(p.Title)
	m.register(s)
	s.becomeOwner(lease, true)
	hub.start(host.Events())
	m.stats.created.Add(1)

	res, err := m.createResult(lease, s, subscribe)
	if err != nil {
		return nil, err
	}
	if p.ClientRequestID != "" {
		m.rememberCreateIdem(lease, p.ClientRequestID, createIdemEntry{
			sessionID:   id,
			fingerprint: createFingerprint(cwd, p.Model, p.Title),
			createdAt:   now,
		})
	}
	return res, nil
}

// validateCreateCwd resolves and authorizes a create request's cwd (§5.4): an
// empty cwd is the host's startup directory, which must itself be allowed; a
// relative path resolves against the host's startup directory; the directory
// must exist.
func (m *Manager) validateCreateCwd(lease *Lease, raw string) (string, error) {
	cwd := raw
	if cwd != "" && !isAbsPath(cwd) {
		cwd = joinPath(m.cfg.StartupCwd, cwd)
	}
	resolved, err := m.resolveCwd(cwd)
	if err != nil {
		return "", err
	}
	if !m.allowCwd(lease.p, resolved) {
		return "", hostapi.NewError(hostapi.ErrCodeForbidden, "cwd is not allowed for this client")
	}
	info, statErr := os.Stat(resolved)
	if statErr != nil || !info.IsDir() {
		return "", hostapi.NewError(hostapi.CodeInvalidParams, "cwd is not an existing directory")
	}
	return resolved, nil
}

// replayCreate answers an idempotent session.create retry (§4.6): the same
// session, the current state, and a fresh subscription per this call's
// subscribe flag. A session that is gone clears the entry.
func (m *Manager) replayCreate(lease *Lease, entry createIdemEntry, subscribe bool) (any, error) {
	s := m.session(entry.sessionID)
	if s == nil {
		m.forgetCreateIdem(lease, entry.clientRequestID)
		if _, ok := m.cachedClose(entry.sessionID); ok {
			return nil, hostapi.NewError(hostapi.ErrCodeClosed, "session was closed")
		}
		return nil, hostapi.NewError(hostapi.ErrCodeNotFound, "session is no longer live")
	}
	owner := s.OwnerLease()
	// §5.4: the cwd allowlist is re-validated before any ownership change. A
	// retry whose cwd is no longer allowed must not first take over an ownerless
	// session (flipping its deny policy and clearing its grants) and only then
	// discover the refusal.
	if !m.cwdAllowed(lease, s) {
		return nil, hostapi.NewError(hostapi.ErrCodeForbidden, "cwd is not allowed for this client")
	}
	switch {
	case owner == lease.ID:
		// Same owner: idempotent, no second assembly.
	case owner == "":
		if !lease.p.IsOwner() {
			return nil, hostapi.NewError(hostapi.ErrCodeForbidden, "session is ownerless and this client cannot own it")
		}
		s.becomeOwner(lease, false)
	default:
		return nil, hostapi.NewError(hostapi.ErrCodeForbidden, "session is owned by another client")
	}
	return m.createResult(lease, s, subscribe)
}

// createResult builds the session.create result: the header, the authoritative
// state, and the attach result for a fresh subscription (§4.3).
func (m *Manager) createResult(lease *Lease, s *Session, subscribe bool) (hostapi.WireCreateResult, error) {
	att, err := s.hub.attach(attachRequest{
		afterSeq:       0,
		includeHistory: false,
		subscribe:      subscribe,
		leaseID:        lease.ID,
		role:           hostapi.RoleOwner,
		replace:        true,
	})
	if err != nil {
		return hostapi.WireCreateResult{}, err
	}
	state := s.wireState()
	out := hostapi.WireCreateResult{
		Session:    s.sessionInfo(),
		State:      state,
		Epoch:      att.Epoch,
		Replay:     att.Replay,
		ReplayFrom: att.ReplayFrom,
		ReplayTo:   att.ReplayTo,
		Partial:    att.Partial.ToWire(),
	}
	if att.Sub != nil {
		out.SubscriptionID = att.Sub.ID()
		out.SubTTLMs = m.cfg.Limits.SubTTLMs
	}
	return out, nil
}

// ---------- resume ----------

// opSessionResume implements the resume matrix of §6.1: it decides the role,
// takes over or observes, applies the deny policy, and attaches atomically with
// replay/history/partial in one hub critical section.
//
// Every rejection runs before anything is claimed, observed or assembled:
//
//   - the session id is validated so no traversal string can reach the store;
//   - the history page budget is validated before the resume matrix runs (§4.3);
//   - an observer token asking for mode owner is refused;
//   - for a live target: its closing state (ERR_CLOSED, §4.6/§6.4: closing
//     allows only state/history/close/detach), its cwd allowlist (§5.4: resume
//     re-validates the effective cwd regardless of mode — owner, observer, auto,
//     or the idempotent repeat), and afterSeq against the live hub sequence
//     (§4.4: afterSeq ahead of lastSeq is ERR_INVALID_PARAMS);
//   - for a non-live target: afterSeq must be 0 (a load from the store starts a
//     new epoch at seq 0, so any non-zero cursor is ahead of it) and the
//     persisted transcript must exist and pass the cwd allowlist;
//   - an explicit includeHistory:true without the history capability answers
//     ERR_FORBIDDEN before claimOwner can add an observer.
//
// Only then does claimOwner flip a deny policy, clear grants or add an observer
// (§3.4), and only then is a persisted session assembled. hub.attach keeps its
// own afterSeq check as defense in depth.
func (m *Manager) opSessionResume(ctx context.Context, lease *Lease, params json.RawMessage) (any, error) {
	var p hostapi.WireSessionResumeParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	if p.SessionID == "" {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "sessionId is required")
	}
	if err := checkSessionID(p.SessionID); err != nil {
		return nil, err
	}
	mode := p.Mode
	if mode == "" {
		mode = hostapi.ResumeModeAuto
	}
	if !hostapi.ValidResumeMode(mode) {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "mode must be owner, observer or auto")
	}
	// resume's history page has the same maxBytes semantics as session.history,
	// so a negative budget is rejected here — before the resume matrix claims or
	// observes anything (§4.3/§4.9 item 9).
	if _, err := historyPageBudget(m.cfg.Limits, p.MaxBytes); err != nil {
		return nil, err
	}
	if lease.p.Role != hostapi.RoleOwner && mode == hostapi.ResumeModeOwner {
		// An observer token can never become an owner (§5.4.4).
		return nil, hostapi.NewError(hostapi.ErrCodeForbidden, "an observer token cannot take ownership of a session")
	}
	// A session-scoped token may only resume the sessions it was scoped to
	// (§4.3). The check runs before the resume matrix touches the session, so a
	// refused resume leaves no observer relation and no ownership change behind.
	if !principalAllowsSession(lease.p, p.SessionID) {
		return nil, hostapi.NewError(hostapi.ErrCodeForbidden,
			"session is outside this token's session scope")
	}
	afterSeq := uint64(0)
	if p.AfterSeq != nil {
		afterSeq = *p.AfterSeq
	}
	subscribe := p.Subscribe == nil || *p.Subscribe
	includeHistory := p.IncludeHistory != nil && *p.IncludeHistory
	// An explicit includeHistory:true for a principal that may not read history
	// is refused before the resume matrix registers an observer or claims
	// ownership (§4.4, §6.1): a rejected request leaves no trace on the session.
	denyHistory := func() error {
		if includeHistory && !lease.p.CanReadHistory() {
			return hostapi.NewError(hostapi.ErrCodeForbidden,
				"observer role cannot read session history without the history capability")
		}
		return nil
	}

	s := m.session(p.SessionID)
	var (
		role string
		err  error
	)
	if s != nil {
		if s.isClosing() {
			// Closing accepts only state/history/close/detach: resume answers
			// ERR_CLOSED and must not mutate the closing session first (§4.6, §6.4).
			return nil, hostapi.NewError(hostapi.ErrCodeClosed, "session is closing")
		}
		if !m.cwdAllowed(lease, s) {
			// §5.4: the effective cwd is re-validated for every mode, including
			// observer and the repeat-owner path that claims nothing.
			return nil, hostapi.NewError(hostapi.ErrCodeForbidden, "cwd is not allowed for this client")
		}
		// §4.4: afterSeq is checked against the live sequence before claimOwner
		// can flip the deny policy, clear grants or add an observer. hub.attach
		// repeats the check under the hub lock as defense in depth.
		if afterSeq > s.hub.Seq() {
			return nil, hostapi.NewError(hostapi.CodeInvalidParams,
				"afterSeq is ahead of the session sequence; the client must not send it")
		}
		if herr := denyHistory(); herr != nil {
			return nil, herr
		}
		// A live session is not fresh: an ownerless one may carry grants from a
		// previous owner, and the takeover must clear them.
		role, err = s.claimOwner(lease, mode, false)
		if err != nil {
			return nil, err
		}
	} else {
		// §4.4: a session loaded from the store starts a new epoch at seq 0, so
		// any non-zero afterSeq names a sequence it will not have. Rejecting it
		// here keeps the store, the factory and the registry untouched.
		if afterSeq != 0 {
			return nil, hostapi.NewError(hostapi.CodeInvalidParams,
				"afterSeq is ahead of the session sequence; the client must not send it")
		}
		if herr := denyHistory(); herr != nil {
			return nil, herr
		}
		s, role, err = m.resumePersisted(ctx, lease, p.SessionID, mode)
		if err != nil {
			return nil, err
		}
	}

	// includeHistory defaults: owner → afterSeq == 0; an observer only when it
	// holds the history capability; an explicit true without the capability was
	// already refused above (§4.4).
	if p.IncludeHistory == nil {
		includeHistory = afterSeq == 0 && (role == hostapi.RoleOwner || lease.p.CanReadHistory())
	}

	att, err := s.hub.attach(attachRequest{
		afterSeq:       afterSeq,
		includeHistory: includeHistory,
		subscribe:      subscribe,
		maxBytes:       p.MaxBytes,
		leaseID:        lease.ID,
		role:           role,
		replace:        true,
	})
	if err != nil {
		return nil, err
	}

	state := s.wireState()
	out := hostapi.WireResumeResult{
		Role:            role,
		State:           state,
		Epoch:           att.Epoch,
		Replay:          att.Replay,
		ReplayFrom:      att.ReplayFrom,
		ReplayTo:        att.ReplayTo,
		EventsTruncated: att.EventsTruncated,
		Partial:         att.Partial.ToWire(),
	}
	if att.History != nil {
		first := hostapi.WireMessageList(att.History.Messages)
		next := att.History.NextOffset
		complete := att.History.Complete
		out.History = &first
		out.HistoryNextOffset = &next
		out.HistoryComplete = &complete
		out.HistorySnapshotID = att.History.SnapshotID
	}
	if att.Sub != nil {
		out.SubscriptionID = att.Sub.ID()
		out.SubTTLMs = m.cfg.Limits.SubTTLMs
	}
	m.stats.resumed.Add(1)
	s.touch(m.cfg.Clock.Now())
	return out, nil
}

// resumePersisted handles a resume whose session is not live: a finalized id
// inside the close-result cache with no transcript answers ERR_CLOSED, a missing
// transcript answers ERR_NOT_FOUND, an observer never assembles a session, and
// otherwise the transcript is loaded from the store as a new epoch owned by
// lease (§6.1).
func (m *Manager) resumePersisted(ctx context.Context, lease *Lease, id, mode string) (*Session, string, error) {
	if _, ok := m.cachedClose(id); ok {
		// Finalized and still inside the close-result cache: the id is gone for
		// good, but a persisted transcript may still be loadable.
		if !m.hasPersisted(id) {
			return nil, "", hostapi.NewError(hostapi.ErrCodeClosed, "session was closed and has no stored transcript")
		}
	}
	if !m.hasPersisted(id) {
		return nil, "", hostapi.NewError(hostapi.ErrCodeNotFound, "session not found")
	}
	if mode == hostapi.ResumeModeObserver || !lease.p.IsOwner() {
		// Only an owner token loads a session from the store; an observer can
		// observe a live session but cannot assemble one (§6.1).
		return nil, "", hostapi.NewError(hostapi.ErrCodeForbidden,
			"the session is not live; only an owner token can load it")
	}
	return m.loadPersisted(ctx, lease, id, mode)
}

// loadPersisted assembles a session from the store as a new epoch owned by
// lease (§6.1: 存在持久化文件但已最终化关闭 → 从 store 载入为新 epoch).
//
// Ownership is claimed before the session is registered: a session that is
// visible in the registry but not yet owned would be a session another resume
// could legally claim, so a concurrent resume must either be stopped by the id
// reservation (ERR_BUSY) or, once registered, see the settled owner.
func (m *Manager) loadPersisted(ctx context.Context, lease *Lease, id, mode string) (*Session, string, error) {
	header, err := m.storeHeader(id)
	if err != nil {
		return nil, "", hostapi.NewError(hostapi.ErrCodeNotFound, "session not found")
	}
	cwd := header.Cwd
	if cwd == "" {
		cwd = m.cfg.StartupCwd
	}
	resolved, err := m.resolveCwd(cwd)
	if err != nil {
		return nil, "", err
	}
	if !m.allowCwd(lease.p, resolved) {
		return nil, "", hostapi.NewError(hostapi.ErrCodeForbidden, "cwd is not allowed for this client")
	}
	if info, statErr := os.Stat(resolved); statErr != nil || !info.IsDir() {
		return nil, "", hostapi.NewError(hostapi.ErrCodeForbidden, "the session's working directory no longer exists")
	}

	m.mu.Lock()
	if m.reserved[id] {
		m.mu.Unlock()
		return nil, "", hostapi.NewError(hostapi.ErrCodeBusy, "session is already being loaded")
	}
	if _, ok := m.sessions[id]; ok {
		m.mu.Unlock()
		return nil, "", hostapi.NewError(hostapi.ErrCodeBusy, "session is already live")
	}
	m.reserved[id] = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.reserved, id)
		m.mu.Unlock()
	}()

	now := m.cfg.Clock.Now()
	epoch := m.newEpoch()
	hub := newHub(m, id, epoch, nil, 0)
	cfg := m.sessionConfig(lease, id, resolved, header.Model, "", true)
	cfg.ProviderName = header.Provider
	cfg.OnSnapshotChanged = hub.markDirty
	host, err := m.factory.NewSession(ctx, cfg)
	if err != nil {
		return nil, "", factoryError(err)
	}
	hs := host.HistorySnapshot()
	hub.setHistory(hs.History, hs.ViewRev)

	s := newSession(m, id, epoch, host, hub, now)
	s.ownerWatch = cfg.ownerWatch
	// The host was assembled for this lease just now, with its own Spec.Approve
	// seed and no previous owner: claim fresh so the takeover does not clear the
	// seed it was just constructed with (D1, §3.4).
	role, cerr := s.claimOwner(lease, mode, true)
	if cerr != nil {
		// Nothing was registered, so nothing can observe this host: close it and
		// let the reservation go (the deferred release above).
		_ = host.Close(ctx)
		return nil, "", cerr
	}
	m.register(s)
	hub.start(host.Events())
	return s, role, nil
}

// ---------- list ----------

// opSessionList returns the sessions visible to this lease: the live ones it
// owns, observes or that are ownerless, plus persisted summaries. Sessions
// outside the principal's cwd allowlist are filtered out (§4.3, §5.4).
func (m *Manager) opSessionList(lease *Lease, params json.RawMessage) (any, error) {
	var p hostapi.WireSessionListParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	limit := p.Limit
	if limit < 0 {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "limit must not be negative")
	}
	if limit == 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	out := make([]hostapi.WireSessionSummary, 0, limit)
	// Every live session id is marked seen before any filter runs: a live
	// session this lease may not see (owned or observed by another lease, or
	// outside the cwd allowlist) already has its transcript on disk, and the
	// store loop below must not resurrect it as a persisted summary (§6.1:
	// other-lease live sessions are hidden). Only genuinely non-live persisted
	// sessions are added from the store.
	live := m.liveSessions()
	seen := make(map[string]bool, len(live)+limit)
	for _, s := range live {
		seen[s.ID()] = true
	}
	for _, s := range live {
		if !s.visibleTo(lease.ID) {
			continue
		}
		// A session-scoped token only lists the sessions it was scoped to
		// (§4.3): the scope is a hard filter, exactly as it is for
		// session.state/history/resume.
		if !principalAllowsSession(lease.p, s.ID()) {
			continue
		}
		if !m.cwdAllowed(lease, s) {
			continue
		}
		if lease.p.Role == hostapi.RoleObserver && s.OwnerLease() != "" && !s.observedBy(lease.ID) {
			// An observer only sees ownerless sessions plus what it observes.
			continue
		}
		out = append(out, s.sessionSummary())
	}

	// The candidate set is merged in full before the limit is applied, so a
	// newer persisted session is never crowded out by older live rows, and the
	// final order is deterministic: newest UpdatedAt first, then id ascending so
	// equal timestamps never depend on map iteration order (§4.3 session.list).
	if m.store != nil {
		if summaries, err := m.store.Summaries(0); err == nil {
			for _, sum := range summaries {
				if seen[sum.Header.ID] {
					continue
				}
				if !principalAllowsSession(lease.p, sum.Header.ID) {
					continue
				}
				cwd := sum.Header.Cwd
				if cwd == "" {
					cwd = m.cfg.StartupCwd
				}
				if resolved, rerr := m.resolveCwd(cwd); rerr == nil {
					cwd = resolved
				}
				if !m.allowCwd(lease.p, cwd) {
					continue
				}
				seen[sum.Header.ID] = true
				out = append(out, hostconvert.ToWireSessionSummary(agenthost.SessionSummary{
					ID:        sum.Header.ID,
					Cwd:       sum.Header.Cwd,
					Model:     sum.Header.Model,
					Preview:   sum.Preview,
					UpdatedAt: sum.Header.UpdatedAt,
				}))
			}
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].ID < out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return hostapi.WireListSessionsResult{Sessions: out}, nil
}

// ---------- state / history / view / report / commands ----------

// opSessionState returns the authoritative state (§4.3). It stays readable while
// the session is closing (§6.4 step 1).
func (m *Manager) opSessionState(lease *Lease, params json.RawMessage) (any, error) {
	id, err := decodeSessionID(params)
	if err != nil {
		return nil, err
	}
	s, err := m.sessionForRead(lease, id)
	if err != nil {
		return nil, err
	}
	return s.wireState(), nil
}

// opSessionHistory serves one page of an immutable history snapshot (§4.3).
func (m *Manager) opSessionHistory(lease *Lease, params json.RawMessage) (any, error) {
	var p hostapi.WireSessionHistoryParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	if p.SessionID == "" {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "sessionId is required")
	}
	if err := checkSessionID(p.SessionID); err != nil {
		return nil, err
	}
	s, err := m.sessionForRead(lease, p.SessionID)
	if err != nil {
		return nil, err
	}
	return s.hub.HistoryPage(p.SnapshotID, p.Offset, p.LimitMessages, p.MaxBytes)
}

// opSessionView returns the idle-only view (§4.3). A busy session answers
// ERR_BUSY, straight from the host.
func (m *Manager) opSessionView(lease *Lease, params json.RawMessage) (any, error) {
	id, err := decodeSessionID(params)
	if err != nil {
		return nil, err
	}
	s, err := m.sessionForRead(lease, id)
	if err != nil {
		return nil, err
	}
	view, verr := s.host.SessionView()
	if verr != nil {
		return nil, hostError(verr)
	}
	return hostconvert.ToWireSessionView(s.viewInput(view)), nil
}

// opSessionReport serves the four reports (§4.3). reset is only valid for perf
// and only for an owner.
func (m *Manager) opSessionReport(lease *Lease, params json.RawMessage) (any, error) {
	var p hostapi.WireSessionReportParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	if p.SessionID == "" {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "sessionId is required")
	}
	if err := checkSessionID(p.SessionID); err != nil {
		return nil, err
	}
	if !hostapi.ValidReportKind(p.Kind) {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "kind must be status, session, memory or perf")
	}
	if p.Reset && p.Kind != hostapi.ReportKindPerf {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "reset is only valid for kind perf")
	}
	s, err := m.sessionForRead(lease, p.SessionID)
	if err != nil {
		return nil, err
	}
	var (
		text string
		rerr error
	)
	switch p.Kind {
	case hostapi.ReportKindStatus:
		text, rerr = s.host.StatusReport()
	case hostapi.ReportKindSession:
		text, rerr = s.host.SessionReport()
	case hostapi.ReportKindMemory:
		text, rerr = s.host.MemoryReport()
	case hostapi.ReportKindPerf:
		text, rerr = s.host.PerfReport(p.Reset)
	}
	if rerr != nil {
		return nil, hostError(rerr)
	}
	return hostapi.WireReportResult{Text: text}, nil
}

// opSessionCommands returns the command catalog (§4.3).
func (m *Manager) opSessionCommands(lease *Lease, params json.RawMessage) (any, error) {
	id, err := decodeSessionID(params)
	if err != nil {
		return nil, err
	}
	s, err := m.sessionForRead(lease, id)
	if err != nil {
		return nil, err
	}
	return hostapi.WireCommandsResult{Commands: hostconvert.ToWireCommands(s.host.Commands())}, nil
}

// ---------- prompt ----------

// opSessionPrompt submits a prompt (§4.3, §4.6). It returns as soon as the host
// accepted it; the stream carries the rest. clientPromptID is the idempotency
// key and is required.
func (m *Manager) opSessionPrompt(ctx context.Context, lease *Lease, params json.RawMessage) (any, error) {
	var p hostapi.WirePromptParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	if p.SessionID == "" {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "sessionId is required")
	}
	if err := checkSessionID(p.SessionID); err != nil {
		return nil, err
	}
	if p.ClientPromptID == "" {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "clientPromptID is required")
	}
	if len(p.ClientPromptID) > maxClientIDBytes {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "clientPromptID exceeds 128 bytes")
	}
	s, err := m.sessionForControl(lease, p.SessionID)
	if err != nil {
		return nil, err
	}
	if err := m.validatePromptContent(p.Content); err != nil {
		return nil, err
	}
	fingerprint := promptFingerprint(p)

	// The gate serializes retries that share this clientPromptID, so a
	// concurrent retry waits for the submit in flight and then observes its
	// idempotency row: the user message is appended exactly once (§4.6). A
	// failed submit writes no row, so the next attempt proceeds normally. No
	// manager lock or session idem lock is held while Submit runs.
	release, gerr := s.promptGate.acquire(ctx, p.ClientPromptID)
	if gerr != nil {
		return nil, gerr
	}
	defer release()

	if cached, ok := s.lookupPromptIdem(p.ClientPromptID); ok {
		if cached.fingerprint != fingerprint {
			return nil, hostapi.NewError(hostapi.ErrCodeConflict,
				"clientPromptID was already used with a different payload")
		}
		// An idempotent replay only tells the client the prompt was accepted; it
		// does not claim the item is still queued or running (§4.6).
		return cached.result, nil
	}

	req, err := m.buildSubmitRequest(p)
	if err != nil {
		return nil, err
	}
	res, err := s.host.Submit(ctx, req)
	if err != nil {
		return nil, hostError(err)
	}
	wireResult, ok := hostconvert.ToWireSubmitResult(res)
	if !ok {
		// SubmitRefused must never reach the wire (§4.10): with an error we map
		// the host's sentinel, without one it is a state contradiction.
		if s.isClosing() {
			return nil, hostapi.NewError(hostapi.ErrCodeClosed, "session is closing")
		}
		return nil, hostapi.NewError(hostapi.ErrCodeBusy, "the session cannot accept a prompt right now")
	}
	// A fresh submission clears the previous cancellation mark.
	s.cancelledRun.Store(nil)
	s.rememberPromptIdem(p.ClientPromptID, promptIdemEntry{
		clientPromptID: p.ClientPromptID,
		fingerprint:    fingerprint,
		result:         wireResult,
		createdAt:      m.cfg.Clock.Now(),
	})
	m.stats.prompts.Add(1)
	return wireResult, nil
}

// supportedPromptImageMIMEs is the image type set a wire prompt may carry
// (§4.9 item 5, §5.4). It is the same four types internal/imageload decides on
// for every other image path in pigo (imageload.WireMIMETypes: the union of what
// the hosted multimodal endpoints accept). The manager keeps its own copy rather
// than importing the loader, so the §3.5 dependency surface of the manager does
// not grow; the two tables are kept in sync by hand if the loader's set ever
// changes.
var supportedPromptImageMIMEs = map[string]bool{
	"image/png":  true,
	"image/jpeg": true,
	"image/gif":  true,
	"image/webp": true,
}

// canonicalPromptImageMIME lowercases the mime, drops any parameters
// ("image/png; charset=…") and folds the aliases seen in the wild onto the
// registered names, mirroring imageload.CanonicalMIME so the lookup is a plain
// map hit and both paths accept exactly the same strings.
func canonicalPromptImageMIME(mime string) string {
	m := strings.ToLower(strings.TrimSpace(mime))
	if i := strings.IndexByte(m, ';'); i >= 0 {
		m = strings.TrimSpace(m[:i])
	}
	switch m {
	case "image/jpg", "image/pjpeg":
		return "image/jpeg"
	case "image/x-png":
		return "image/png"
	case "image/x-webp":
		return "image/webp"
	}
	return m
}

// inlineBase64 reports whether s is well-formed standard base64 (padding
// included; newlines are tolerated the way encoding/base64 tolerates them). The
// decoder streams into io.Discard, so validating an 8 MiB image costs no
// materialized copy of the payload.
func inlineBase64(s string) bool {
	_, err := io.Copy(io.Discard, base64.NewDecoder(base64.StdEncoding, strings.NewReader(strings.TrimSpace(s))))
	return err == nil
}

// normalizePromptContent copies the wire content with every image mime folded to
// its registered name. Validation accepts the aliases the loader accepts
// (image/jpg, image/x-png, …), but the provider adapters put MimeType straight
// on the wire ("media_type"), so an alias or a parameterized type would be
// rejected by the endpoint later — the same reason imageload canonicalizes
// before storing an image. The caller's slice is never modified.
func normalizePromptContent(content hostapi.WireContentList) hostapi.WireContentList {
	out := make(hostapi.WireContentList, len(content))
	copy(out, content)
	for i := range out {
		if out[i].Type == agentcore.ContentTypeImage {
			out[i].MimeType = canonicalPromptImageMIME(out[i].MimeType)
		}
	}
	return out
}

// validatePromptContent enforces the inline image rules (§4.9 item 5, §5.4): MIME
// and size per image, a total byte cap, a count cap, and above all that the
// block is *inline* — base64 data plus a supported image mime type. A local path
// form (which decodes to neither) is refused with INVALID_PARAMS: the wire path
// never reads host files, and the error message must not echo the value back so
// it cannot be used to probe for a file's existence.
//
// The envelope limits are checked before the per-block format, so a request that
// is over budget answers ERR_PAYLOAD_TOO_LARGE rather than a format complaint
// about one of the blocks it would have rejected anyway.
func (m *Manager) validatePromptContent(content hostapi.WireContentList) error {
	images := 0
	total := 0
	for _, c := range content {
		switch c.Type {
		case agentcore.ContentTypeImage:
			if strings.TrimSpace(c.ImageData) == "" || strings.TrimSpace(c.MimeType) == "" {
				return hostapi.NewError(hostapi.CodeInvalidParams,
					"an image block must carry inline base64 data and a mime type; local paths are not accepted")
			}
			images++
			total += len(c.ImageData)
		case agentcore.ContentTypeText, "":
			// Plain text; a markdown image reference is just text on this path.
		default:
			return hostapi.NewError(hostapi.CodeInvalidParams, "unsupported content block type: "+c.Type)
		}
	}
	if images > m.cfg.Limits.MaxInlineImages {
		return hostapi.NewError(hostapi.ErrCodePayloadTooLarge,
			"too many inline images in one prompt")
	}
	if total > m.cfg.Limits.MaxInlineImageBytes {
		return hostapi.NewError(hostapi.ErrCodePayloadTooLarge,
			"inline image payload exceeds maxInlineImageBytes")
	}
	for _, c := range content {
		if c.Type != agentcore.ContentTypeImage {
			continue
		}
		if !supportedPromptImageMIMEs[canonicalPromptImageMIME(c.MimeType)] {
			return hostapi.NewError(hostapi.CodeInvalidParams,
				"an image block must use a supported image type: PNG, JPEG, GIF or WebP")
		}
		if !inlineBase64(c.ImageData) {
			return hostapi.NewError(hostapi.CodeInvalidParams,
				"an image block must carry inline base64 image data, not a path or other reference")
		}
	}
	return nil
}

// skillSelections converts the wire skill selections into the host's form.
func skillSelections(skills []hostapi.WireSkillSelection) []agenthost.SkillSelection {
	if len(skills) == 0 {
		return nil
	}
	out := make([]agenthost.SkillSelection, 0, len(skills))
	for _, sk := range skills {
		out = append(out, agenthost.SkillSelection{Name: sk.Name, Args: cloneStrings(sk.Args)})
	}
	return out
}

// buildSubmitRequest turns the wire params into a host SubmitRequest (§4.9 item
// 5, §3.3 item 5a, D15) and is the one place that decides what the model
// actually receives:
//
//   - The request always carries a non-empty Content, so agenthost.Submit takes
//     its structured branch and never reaches ui.BuildUserContent: the wire path
//     must not read `![...](path)`/`@image:path` as local files (TC-SEC-016).
//   - `content` non-empty is used verbatim (hostwire.ToAgentContentList). `text`
//     is then only a display/summary string and is NOT appended to the message
//     (§4.9 item 5): with both supplied, the message is exactly `content`.
//   - `content` empty makes `text` a single plain text block.
//   - Both empty is INVALID_PARAMS even when skills are selected: a skill
//     selection annotates a message, it is not one.
//   - Skills travel as req.Skills and are rendered by agenthost.Submit's
//     structured branch as one leading independent text block (renderSkillText,
//     the framing ComposePrompt uses). The manager never calls ComposePrompt
//     here: that helper returns "<skill frame>" + prompt as a single string, so
//     the manager would have to stitch it back into blocks and would either
//     duplicate `text` (the earlier bug) or splice a display-only `text` into the
//     message. `Raw` stays set to `text` purely as the host's display fallback
//     (display → text → first text block summary).
func (m *Manager) buildSubmitRequest(p hostapi.WirePromptParams) (agenthost.SubmitRequest, error) {
	req := agenthost.SubmitRequest{
		Raw:     p.Text,
		Display: p.Display,
		Skills:  skillSelections(p.Skills),
	}

	var content agentcore.ContentList
	if len(p.Content) > 0 {
		converted, err := hostwire.ToAgentContentList(normalizePromptContent(p.Content))
		if err != nil {
			return agenthost.SubmitRequest{}, hostapi.NewError(hostapi.CodeInvalidParams, err.Error())
		}
		content = converted
	}
	if len(content) == 0 {
		// No structured content: `text` is the whole message and becomes one plain
		// text block. An empty text here means neither was supplied.
		if strings.TrimSpace(p.Text) == "" {
			return agenthost.SubmitRequest{}, hostapi.NewError(hostapi.CodeInvalidParams,
				"text and content must not both be empty")
		}
		content = agentcore.ContentList{agentcore.NewTextContent(p.Text)}
	}
	req.Content = content
	return req, nil
}

// promptFingerprint is the canonical form of a prompt's payload for the
// idempotency table: text, content, display and skills (§4.6).
func promptFingerprint(p hostapi.WirePromptParams) string {
	type fp struct {
		Text    string                       `json:"text"`
		Content hostapi.WireContentList      `json:"content"`
		Display string                       `json:"display"`
		Skills  []hostapi.WireSkillSelection `json:"skills"`
	}
	raw, _ := json.Marshal(fp{Text: p.Text, Content: p.Content, Display: p.Display, Skills: p.Skills})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// createFingerprint is the canonical form of a create request's payload: cwd,
// model and title. subscribe does not take part (§4.6).
func createFingerprint(cwd, model, title string) string {
	raw, _ := json.Marshal([3]string{cwd, model, title})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ---------- cancel / maintenance ----------

// opSessionCancel cancels the active operation through CancelDetailed (§4.3,
// §4.6) and never reads the display-only Snapshot.Operation.
func (m *Manager) opSessionCancel(lease *Lease, params json.RawMessage) (any, error) {
	id, err := decodeSessionID(params)
	if err != nil {
		return nil, err
	}
	s, err := m.sessionForControl(lease, id)
	if err != nil {
		return nil, err
	}
	res := s.host.CancelDetailed()
	if res.Stopped {
		if res.RunID != "" {
			s.markCancelled(res.RunID)
		}
		m.router.FailSession(s.ID(), "cancelled")
	}
	return hostconvert.ToWireCancelResult(res), nil
}

// outcomeInput is the conversion input for an outcome-shaped result.
func (m *Manager) outcomeInput(s *Session) hostconvert.OutcomeInput {
	return hostconvert.OutcomeInput{
		MaxDetailsBytes: m.cfg.Limits.MaxDetailsBytes,
		MaxViewBytes:    m.cfg.MaxViewBytes,
		View: func(v agenthost.SessionView) hostapi.WireSessionView {
			return hostconvert.ToWireSessionView(s.viewInput(v))
		},
	}
}

// opSessionCompact runs one compaction attempt (§4.3).
func (m *Manager) opSessionCompact(ctx context.Context, lease *Lease, params json.RawMessage) (any, error) {
	id, err := decodeSessionID(params)
	if err != nil {
		return nil, err
	}
	s, err := m.sessionForControl(lease, id)
	if err != nil {
		return nil, err
	}
	res, cerr := s.host.Compact(ctx)
	if cerr != nil {
		return nil, hostError(cerr)
	}
	out := hostconvert.ToWireOutcome(m.outcomeInput(s), agenthost.Outcome{Compact: &res})
	if out.Compact != nil {
		return *out.Compact, nil
	}
	return hostapi.WireCompactResult{}, nil
}

// opSessionRebuild rebuilds the context from a checkpoint (§4.3).
func (m *Manager) opSessionRebuild(ctx context.Context, lease *Lease, params json.RawMessage) (any, error) {
	id, err := decodeSessionID(params)
	if err != nil {
		return nil, err
	}
	s, err := m.sessionForControl(lease, id)
	if err != nil {
		return nil, err
	}
	res, rerr := s.host.Rebuild(ctx)
	if rerr != nil {
		return nil, hostError(rerr)
	}
	out := hostconvert.ToWireOutcome(m.outcomeInput(s), agenthost.Outcome{Rebuild: &res})
	if out.Rebuild != nil {
		return *out.Rebuild, nil
	}
	return hostapi.WireRebuildResult{}, nil
}

// opSessionReload reloads the environment (§4.3). The view is omitted and
// viewOmitted set when it does not fit the frame budget (§4.9 item 9).
func (m *Manager) opSessionReload(ctx context.Context, lease *Lease, params json.RawMessage) (any, error) {
	id, err := decodeSessionID(params)
	if err != nil {
		return nil, err
	}
	s, err := m.sessionForControl(lease, id)
	if err != nil {
		return nil, err
	}
	res, rerr := s.host.Reload(ctx)
	if rerr != nil {
		return nil, hostError(rerr)
	}
	out := hostconvert.ToWireOutcome(m.outcomeInput(s), agenthost.Outcome{Reload: &res})
	if out.Reload != nil {
		return *out.Reload, nil
	}
	return hostapi.WireReloadResult{}, nil
}

// ---------- configuration ----------

// opSessionSetModel applies or pends a model change (§4.3). While a run is
// active the host writes a pending configuration; maintenance answers ERR_BUSY.
func (m *Manager) opSessionSetModel(ctx context.Context, lease *Lease, params json.RawMessage) (any, error) {
	var p hostapi.WireSessionSetModelParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	if p.SessionID == "" || strings.TrimSpace(p.Model) == "" {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "sessionId and model are required")
	}
	if err := checkSessionID(p.SessionID); err != nil {
		return nil, err
	}
	s, err := m.sessionForControl(lease, p.SessionID)
	if err != nil {
		return nil, err
	}
	res, serr := s.host.SetModel(ctx, p.Model)
	if serr != nil {
		return nil, hostError(serr)
	}
	return s.setResult(res), nil
}

// opSessionSetThinking sets the reasoning level (§4.3).
func (m *Manager) opSessionSetThinking(ctx context.Context, lease *Lease, params json.RawMessage) (any, error) {
	var p hostapi.WireSessionSetThinkingParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	if p.SessionID == "" {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "sessionId is required")
	}
	if err := checkSessionID(p.SessionID); err != nil {
		return nil, err
	}
	if !validThinkingLevel(string(p.Thinking)) {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "unknown thinking level")
	}
	s, err := m.sessionForControl(lease, p.SessionID)
	if err != nil {
		return nil, err
	}
	res, serr := s.host.SetThinking(ctx, agentcore.ThinkingLevel(p.Thinking))
	if serr != nil {
		return nil, hostError(serr)
	}
	return s.setResult(res), nil
}

// opSessionSetMCP toggles one MCP server; idle only (§4.3).
func (m *Manager) opSessionSetMCP(ctx context.Context, lease *Lease, params json.RawMessage) (any, error) {
	var p hostapi.WireSessionSetMCPParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	if p.SessionID == "" || strings.TrimSpace(p.Name) == "" {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "sessionId and name are required")
	}
	if err := checkSessionID(p.SessionID); err != nil {
		return nil, err
	}
	s, err := m.sessionForControl(lease, p.SessionID)
	if err != nil {
		return nil, err
	}
	res, serr := s.host.SetMCP(ctx, p.Name, p.On)
	if serr != nil {
		return nil, hostError(serr)
	}
	return s.setResult(res), nil
}

// validThinkingLevel reports whether raw is one of the wire thinking levels.
func validThinkingLevel(raw string) bool {
	switch hostapi.WireThinkingLevel(raw) {
	case hostapi.ThinkingOff, hostapi.ThinkingMinimal, hostapi.ThinkingLow, hostapi.ThinkingMedium,
		hostapi.ThinkingHigh, hostapi.ThinkingXHigh, hostapi.ThinkingMax:
		return true
	}
	return false
}

// opSessionFetchModels refreshes the model catalog (owner summary §4.3).
func (m *Manager) opSessionFetchModels(ctx context.Context, lease *Lease, params json.RawMessage) (any, error) {
	id, err := decodeSessionID(params)
	if err != nil {
		return nil, err
	}
	s, err := m.sessionForControl(lease, id)
	if err != nil {
		return nil, err
	}
	res, ferr := s.host.FetchModels(ctx)
	if ferr != nil {
		return nil, hostError(ferr)
	}
	return hostapi.WireFetchResult{
		Models: hostconvert.ToWireModelChoices(res.Models),
		Text:   res.Text,
	}, nil
}

// opSessionListModels lists the selectable models (§4.3).
func (m *Manager) opSessionListModels(ctx context.Context, lease *Lease, params json.RawMessage) (any, error) {
	id, err := decodeSessionID(params)
	if err != nil {
		return nil, err
	}
	s, err := m.sessionForRead(lease, id)
	if err != nil {
		return nil, err
	}
	models, lerr := s.host.ListModels(ctx)
	if lerr != nil {
		return nil, hostError(lerr)
	}
	return hostapi.WireListModelsResult{Models: hostconvert.ToWireModelChoices(models)}, nil
}

// opSessionListSkills lists the lightweight skill references (§4.3).
func (m *Manager) opSessionListSkills(lease *Lease, params json.RawMessage) (any, error) {
	id, err := decodeSessionID(params)
	if err != nil {
		return nil, err
	}
	s, err := m.sessionForRead(lease, id)
	if err != nil {
		return nil, err
	}
	refs := s.host.ListSkills()
	out := make([]hostapi.WireSkillRef, 0, len(refs))
	for _, r := range refs {
		out = append(out, hostconvert.ToWireSkillRef(r))
	}
	return hostapi.WireListSkillsResult{Skills: out}, nil
}

// opSessionSkillDetail fetches one skill's body and slots on demand (§4.9 item
// 7): the body never rides the snapshot.
func (m *Manager) opSessionSkillDetail(lease *Lease, params json.RawMessage) (any, error) {
	var p hostapi.WireSkillDetailParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	if p.SessionID == "" || p.Name == "" {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "sessionId and name are required")
	}
	if err := checkSessionID(p.SessionID); err != nil {
		return nil, err
	}
	s, err := m.sessionForRead(lease, p.SessionID)
	if err != nil {
		return nil, err
	}
	info, ok := s.host.SkillDetail(p.Name)
	if !ok {
		return nil, hostapi.NewError(hostapi.ErrCodeNotFound, "skill not found")
	}
	return hostapi.WireSkillDetailResult{Skill: hostconvert.ToWireSkillInfo(info)}, nil
}

// opSessionComposePrompt composes a prompt with skill selections (§4.3). It is a
// pure computation on the host: no image path is read.
func (m *Manager) opSessionComposePrompt(lease *Lease, params json.RawMessage) (any, error) {
	var p hostapi.WireComposePromptParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	if p.SessionID == "" {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "sessionId is required")
	}
	if err := checkSessionID(p.SessionID); err != nil {
		return nil, err
	}
	s, err := m.sessionForRead(lease, p.SessionID)
	if err != nil {
		return nil, err
	}
	sel := make([]agenthost.SkillSelection, 0, len(p.Skills))
	for _, sk := range p.Skills {
		sel = append(sel, agenthost.SkillSelection{Name: sk.Name, Args: cloneStrings(sk.Args)})
	}
	composed, cerr := s.host.ComposePrompt(p.Prompt, sel)
	if cerr != nil {
		return nil, hostError(cerr)
	}
	return hostconvert.ToWireComposedPrompt(composed), nil
}

// ---------- invoke ----------

// opSessionInvoke runs a whitelisted slash command (§4.2, §4.3, §5.4.4). The
// invoke capability is checked here rather than in the gate so a missing
// capability answers ERR_UNAVAILABLE while a non-whitelisted command answers
// ERR_FORBIDDEN.
func (m *Manager) opSessionInvoke(ctx context.Context, lease *Lease, params json.RawMessage) (any, error) {
	var p hostapi.WireSessionInvokeParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	if p.SessionID == "" {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "sessionId is required")
	}
	if err := checkSessionID(p.SessionID); err != nil {
		return nil, err
	}
	line := strings.TrimSpace(p.Line)
	if line == "" {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "line is required")
	}
	// The capability is checked before the local exemption: a local socket
	// principal normally holds CapInvoke and InvokeAll (NewLocalPrincipal), but a
	// narrowed local principal that lost the capability must still answer
	// ERR_UNAVAILABLE rather than slip past the allowlist on its Local flag
	// (§4.2, §6.2).
	if !lease.p.CanInvoke() {
		return nil, hostapi.NewError(hostapi.ErrCodeUnavailable, "capability not granted: "+hostapi.CapInvoke)
	}
	if !lease.p.Local {
		first := firstToken(line)
		if !m.invokeAllowed(lease.p, first) {
			return nil, hostapi.NewError(hostapi.ErrCodeForbidden,
				"command is not allowed for this client: "+first)
		}
	}
	s, err := m.sessionForControl(lease, p.SessionID)
	if err != nil {
		return nil, err
	}
	outcome, ierr := s.host.Invoke(ctx, line)
	if ierr != nil {
		return nil, hostError(ierr)
	}
	return hostconvert.ToWireOutcome(m.outcomeInput(s), outcome), nil
}

// firstToken returns the first whitespace-separated token of a command line
// (with its leading slash), the unit the invoke allowlist matches (§4.2).
func firstToken(line string) string {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

// ---------- close ----------

// opSessionClose closes a session (§4.3, §6.4). It is idempotent: a repeated or
// concurrent call waits for the same finalization and returns the same result.
// On the close grace it answers ERR_DEADLINE (1008) while the finalizer keeps
// running; a finalized session's result stays cached for a bounded time and
// then answers ERR_NOT_FOUND (1002).
func (m *Manager) opSessionClose(ctx context.Context, lease *Lease, params json.RawMessage) (any, error) {
	id, err := decodeSessionID(params)
	if err != nil {
		return nil, err
	}
	// A session-scoped token closes only the sessions it was issued for
	// (§4.3, §5.4 item 9). The check runs before the registry lookup and before
	// the cached-close shortcut, so neither a live id nor a recently finalized
	// one tells a scoped token that a session outside its scope ever existed.
	if !principalAllowsSession(lease.p, id) {
		return nil, hostapi.NewError(hostapi.ErrCodeForbidden,
			"session is outside this token's session scope")
	}
	s := m.session(id)
	if s == nil {
		if cached, ok := m.cachedClose(id); ok {
			return cached, nil
		}
		return nil, hostapi.NewError(hostapi.ErrCodeNotFound, "session not found")
	}
	owner := s.OwnerLease()
	if owner != "" && owner != lease.ID {
		return nil, hostapi.NewError(hostapi.ErrCodeForbidden, "session is owned by another client")
	}
	if owner == "" && !s.isClosing() {
		// An ownerless session can only be closed after being taken over; the
		// client resumes it first (§6.1).
		return nil, hostapi.NewError(hostapi.ErrCodeForbidden,
			"session has no owner; resume it before closing")
	}

	grace := m.cfg.SessionCloseGrace
	waitCtx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	res, werr := s.waitClose(waitCtx, hostapi.CloseReasonClosed)
	if werr != nil {
		// The finalizer continues in the background; the session stays closing
		// and a retry observes the real outcome.
		return nil, hostapi.NewError(hostapi.ErrCodeDeadline, "session close did not finish within the close grace")
	}
	return *res, nil
}
