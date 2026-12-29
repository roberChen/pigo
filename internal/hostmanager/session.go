// This file implements Session: one live session's host, hub, ownership and
// lifecycle (spec-host-standard-interface §3.4, §6.1, §6.2, §6.4).
//
// The manager never holds a reference to a session's mutation state; everything
// that changes ownership or closes the session goes through the methods here so
// the policy switch, the grant reset and the ownerless mark always happen in the
// order §3.4 fixes.
package hostmanager

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostconvert"
)

// Session is one live session: the agenthost host, its hub and its ownership.
// It never holds alwaysApproved/sessionTrusted — those live in agenthost; the
// manager only clears them when the owner changes.
type Session struct {
	m     *Manager
	id    string
	epoch string
	host  agenthost.Host
	hub   *SessionHub

	mu            sync.Mutex
	ownerLease    string
	observers     map[string]bool
	closing       bool
	closingReason string
	closeDone     chan struct{}
	closeErr      error
	closeResult   *hostapi.WireCloseResult
	lastActivity  time.Time
	createdAt     time.Time
	title         string

	// policyMu serializes ownership transitions so two leases can never cross a
	// policy switch (§3.4).
	policyMu sync.Mutex

	// ownerWatch broadcasts the owner-attached state to the host's auto-idle
	// watcher (set true on claim, false on detach/lease release).
	ownerWatch *ownerWatch

	// cancelledRun marks the run the operator cancelled, so its done frame
	// carries ERR_CANCELLED (1015) rather than looking like a clean finish.
	cancelledRun atomic.Pointer[cancelMark]

	// promptIdem is the per-session session.prompt idempotency table (§4.6).
	idemMu     sync.Mutex
	promptIdem map[string]promptIdemEntry
	promptOrd  []string
	promptSeq  *idCounter
	// promptGate serializes concurrent submits that share a clientPromptID, so a
	// retry waits for the in-flight submit and then replays its row instead of
	// appending the user message twice (§4.6). A leaf lock: no other lock is
	// held while a Submit runs under it.
	promptGate keyedGate

	// attachMu guards the wire-level tool attachments of §4.8: the table keyed
	// by attachmentId, the per-call index, the in-flight close announcements,
	// and every attachment's idempotency and view sequence fields. Lock order is
	// hub.mu → attachMu is never taken (nothing holding attachMu acquires
	// another lock except non-blocking channel operations inside the host's
	// AttachTool), so close paths release it before touching the hub or the host.
	attachMu        sync.Mutex
	attachments     map[string]*wireAttachment
	callAttachments map[string]*wireAttachment
	// announcing maps a callId to the announcement channel of the attachment
	// being retired for it right now. The entry is published in the same
	// critical section that removes the attachment from callAttachments, so a
	// ToolEnd that finds the call already retired can wait for the tool.closed
	// frame that retirement is queueing before it publishes tool.end (§4.4 rule
	// 7, TC-TOOL-008).
	announcing map[string]chan struct{}
}

// cancelMark names one cancelled run.
type cancelMark struct{ runID string }

// newSession builds a session around an assembled host.
func newSession(m *Manager, id, epoch string, host agenthost.Host, hub *SessionHub, now time.Time) *Session {
	s := &Session{
		m:               m,
		id:              id,
		epoch:           epoch,
		host:            host,
		hub:             hub,
		observers:       make(map[string]bool),
		closeDone:       make(chan struct{}),
		lastActivity:    now,
		createdAt:       now,
		promptIdem:      make(map[string]promptIdemEntry),
		promptSeq:       &idCounter{},
		attachments:     make(map[string]*wireAttachment),
		callAttachments: make(map[string]*wireAttachment),
		announcing:      make(map[string]chan struct{}),
	}
	hub.stateFn = s.wireState
	hub.cancelledFn = s.wasCancelled
	hub.session = s
	return s
}

// ID returns the session id.
func (s *Session) ID() string { return s.id }

// Epoch returns the session epoch.
func (s *Session) Epoch() string { return s.epoch }

// Host returns the session's host (tests and diagnostics only).
func (s *Session) Host() agenthost.Host { return s.host }

// Hub returns the session's hub (tests and diagnostics only).
func (s *Session) Hub() *SessionHub { return s.hub }

// ---------- ownership ----------

// OwnerLease returns the lease id that owns the session, or "" when ownerless.
func (s *Session) OwnerLease() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ownerLease
}

// Observers returns the lease ids observing the session.
func (s *Session) Observers() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.observers))
	for id := range s.observers {
		out = append(out, id)
	}
	return out
}

// visibleTo reports whether leaseID may read the session: it owns it, observes
// it, or the session is ownerless (§4.3 session.list visibility).
func (s *Session) visibleTo(leaseID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ownerLease == leaseID && leaseID != "" {
		return true
	}
	if s.observers[leaseID] {
		return true
	}
	return s.ownerLease == ""
}

// isClosing reports whether the session started closing (§6.4 step 1).
func (s *Session) isClosing() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closing
}

// touch records activity, deferring the idle TTL.
func (s *Session) touch(now time.Time) {
	s.mu.Lock()
	if now.After(s.lastActivity) {
		s.lastActivity = now
	}
	s.mu.Unlock()
}

// denyFor is the runtime deny-side-effects value for an owner (§5.4): a local
// socket owner gets the local policy (false); an HTTP owner gets the host flag.
// An ownerless session always gets the flag — never false, because a persisted
// Trusted decision is checked before the approver.
func (m *Manager) denyFor(p *Principal) bool {
	if p != nil && p.Local {
		return false
	}
	return m.cfg.DenySideEffects
}

// becomeOwner makes lease the owner, applying the deny policy and clearing the
// previous owner's session grants first (§3.4). isNew is true when the host was
// assembled for this very lease and no earlier owner can have left a grant
// behind: a freshly created session, or one loaded from the store carrying this
// lease's own Spec.Approve seed.
func (s *Session) becomeOwner(lease *Lease, isNew bool) {
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	s.becomeOwnerLocked(lease, isNew)
}

// becomeOwnerLocked is becomeOwner for a caller that already holds policyMu (the
// claim path below, which must decide and flip in one critical section).
//
// The order of the two agenthost policy seams is fixed and must not be swapped
// (§3.4, §5.4): the deny flag is set first and the session grants are cleared
// second, never clear-then-set. The permission gate reads the deny flag live, so
// a clear that ran before the deny flip would briefly leave deny=false with a
// persisted Trusted directory still able to pass the gate. This is deliberately
// two ordered local-seam calls (`SetDenySideEffects` then `ClearSessionGrants`),
// the P3 contract §3.4 states and TC-PROTO-006 allowlists; it is not combined
// into a single host call. Both run under policyMu, so two ownership transitions
// can never interleave their halves.
func (s *Session) becomeOwnerLocked(lease *Lease, isNew bool) {
	deny := s.m.denyFor(lease.p)
	// State first (the permission gate reads it immediately), then the off-lock
	// hook/catalog rebuild inside ClearSessionGrants, then the ownership flip.
	s.host.SetDenySideEffects(deny)
	if !isNew {
		s.host.ClearSessionGrants()
	}
	s.mu.Lock()
	s.ownerLease = lease.ID
	delete(s.observers, lease.ID)
	s.mu.Unlock()
	s.ownerWatch.Set(true)
}

// claimOwner is the resume ownership matrix of §6.1 as one atomic decision: the
// check, the policy switch and the ownership flip happen under policyMu, so two
// resumes arriving at an ownerless session cannot both read it as ownerless and
// both claim it (the loser sees the winner's ownership and is refused). The
// release path (becomeOwnerless) takes the same mutex, so a takeover never
// interleaves with an owner being released (§3.4).
//
// It returns the role the caller ends up with. mode is the resume mode:
//
//	observer — never changes the owner; the caller observes.
//	owner    — claims an ownerless idle session; an owned session is
//	           ERR_FORBIDDEN and an ownerless running one is ERR_BUSY.
//	auto     — claims like owner, except that an ownerless running session is
//	           observed instead (the running turn keeps going and only its
//	           owner could cancel it).
//
// An observer token can never become the owner (§5.4.4).
//
// The cwd allowlist is not checked here: opSessionResume re-validates the target
// session's cwd for every mode and role (owner, observer, auto, and the
// idempotent repeat) before it calls claimOwner, so an observer or an
// already-owned resume cannot slip past the allowlist (§5.4, §3.4).
//
// fresh is true when the session was assembled for this lease in the same
// resume (the persisted-load path): there is no previous owner whose grants
// must be cleared, and the host carries this lease's own Spec.Approve seed — a
// local socket session resumed from the store under --approve keeps it, because
// clearing here would wipe the seed agenthost.New just installed (§3.4). For a
// live session fresh is false: an ownerless live session may still hold grants
// from the previous owner, and the takeover must clear them.
func (s *Session) claimOwner(lease *Lease, mode string, fresh bool) (string, error) {
	s.policyMu.Lock()
	defer s.policyMu.Unlock()

	s.mu.Lock()
	owner := s.ownerLease
	s.mu.Unlock()

	if mode == hostapi.ResumeModeObserver {
		if owner == lease.ID {
			return hostapi.RoleOwner, nil
		}
		s.addObserver(lease.ID)
		return hostapi.RoleObserver, nil
	}

	switch {
	case owner == lease.ID:
		// Already ours: idempotent, no second policy switch.
		return hostapi.RoleOwner, nil
	case owner != "":
		return "", hostapi.NewError(hostapi.ErrCodeForbidden, "session is owned by another client")
	case mode == hostapi.ResumeModeAuto && s.isRunning():
		// An ownerless running session is observable, not claimable: the running
		// turn keeps going and only its owner could cancel it (§6.1).
		s.addObserver(lease.ID)
		return hostapi.RoleObserver, nil
	}
	if !lease.p.IsOwner() {
		return "", hostapi.NewError(hostapi.ErrCodeForbidden,
			"an observer token cannot take ownership of a session")
	}
	if s.isRunning() {
		return "", hostapi.NewError(hostapi.ErrCodeBusy,
			"session is running without an owner; resume it as an observer")
	}
	s.becomeOwnerLocked(lease, fresh)
	return hostapi.RoleOwner, nil
}

// becomeOwnerless releases ownership. The policy switch and the grant clear
// happen before the session is visible as ownerless (§3.4).
//
// Like becomeOwnerLocked, the order is fixed: deny first, then clear grants,
// never the other way round (§5.4). Both seams run under policyMu so a release
// never interleaves with a takeover's own deny/clear pair.
func (s *Session) becomeOwnerless() {
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	s.host.SetDenySideEffects(s.m.cfg.DenySideEffects)
	s.host.ClearSessionGrants()
	s.mu.Lock()
	s.ownerLease = ""
	s.mu.Unlock()
	s.ownerWatch.Set(false)
	// The host cancels only an in-flight synthetic sub-agent report run (and
	// drops a queued one): human runs and async children keep going.
	s.cancelAutoRun()
}

// cancelAutoRun tells the host (when it supports idle auto-runs) that the owner
// detached. The host's CancelAutoRun implementation is optional and leaves a
// human run and every async child untouched.
func (s *Session) cancelAutoRun() {
	if c, ok := s.host.(agenthost.AutoRunCanceller); ok {
		c.CancelAutoRun(agenthost.ErrOwnerDetached)
	}
}

// addObserver registers leaseID as an observer.
func (s *Session) addObserver(leaseID string) {
	s.mu.Lock()
	if leaseID != "" && s.ownerLease != leaseID {
		s.observers[leaseID] = true
	}
	s.mu.Unlock()
}

// removeObserver drops an observer relation.
func (s *Session) removeObserver(leaseID string) {
	s.mu.Lock()
	delete(s.observers, leaseID)
	s.mu.Unlock()
}

// onLeaseReleased detaches a released lease: its subscriptions go, its
// observer relation goes, and if it owned the session the session becomes
// ownerless (the running turn is never cancelled).
func (s *Session) onLeaseReleased(leaseID string) {
	wasOwner := s.OwnerLease() == leaseID
	if wasOwner {
		s.becomeOwnerless()
	}
	s.mu.Lock()
	delete(s.observers, leaseID)
	closing := s.closing
	s.mu.Unlock()
	if closing {
		return
	}
	// Subscriptions of a released lease get a resync reason so the client knows
	// to re-resume on its next lease.
	s.hub.removeLeaseSubs(leaseID, hostapi.ResyncLeaseReleased)
	// Attachments bound to the released lease's control stream end too: the
	// tool sees Detached() and the panel closes (§4.8, TC-TOOL-016).
	s.closeAttachmentsForLease(leaseID, hostapi.ToolCloseLeaseReleased)
	if wasOwner {
		s.touch(s.m.cfg.Clock.Now())
	}
}

// shouldIdleExpire reports whether an ownerless, observer-less, idle session
// passed the idle TTL (§6.1).
func (s *Session) shouldIdleExpire(now time.Time, ttl time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return false
	}
	if s.ownerLease != "" || len(s.observers) > 0 {
		return false
	}
	base := s.lastActivity
	if s.hub.lastEventAt().After(base) {
		base = s.hub.lastEventAt()
	}
	if now.Sub(base) < ttl {
		return false
	}
	// A running turn keeps the session alive whatever the idle timer says.
	snap := s.host.Snapshot()
	return !snap.Busy && !snap.ShellBusy
}

// ---------- cancellation ----------

// markCancelled records that the operator cancelled runID so its done frame
// reports ERR_CANCELLED (1015).
func (s *Session) markCancelled(runID string) {
	s.cancelledRun.Store(&cancelMark{runID: runID})
}

// wasCancelled reports whether runID was cancelled.
func (s *Session) wasCancelled(runID string) bool {
	mark := s.cancelledRun.Load()
	if mark == nil {
		return false
	}
	if runID == "" || mark.runID == runID {
		s.cancelledRun.CompareAndSwap(mark, nil)
		return true
	}
	return false
}

// ---------- close ----------

// startClose begins the background finalization. It is idempotent.
func (s *Session) startClose(reason string) {
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return
	}
	s.closing = true
	s.closingReason = reason
	s.mu.Unlock()
	// Attachments end before the close sequence runs: the tool parked in Recv
	// sees Detached() at once, and a reachable control stream gets tool.closed
	// before session.closed (§4.8, §6.4 step 2).
	s.closeAllAttachments(hostapi.ToolCloseClosed)
	// A session that started closing can no longer answer a reverse request:
	// failing them here (not only in the finalizer) means no permission/ask
	// waiter outlives the close request and none of them can hold the close
	// sequence (§4.7, TC-PERM-023). deleteSession repeats the call as an
	// idempotent backstop.
	s.m.router.FailSession(s.id, reason)
	go s.finalize(reason)
}

// errHostClosePanicked stands in for a close that panicked. It never reaches a
// client (session.close reports ok=false, not this error) and carries no
// internals, so it is safe to log either way (§4.9.14).
var errHostClosePanicked = errors.New("the host did not close cleanly")

// finalize is the close sequence of §6.4 steps 2-5: cancel and wait for the
// host, take the close result, publish session.closed, then release the
// registration and keep the disk files.
//
// It runs on a goroutine of its own, so a panic in the host's Close is recovered
// here rather than killing the process (TC-LIFE-006). The panic is logged on the
// diagnostic sink and turned into a close that reports ok=false — never a
// fabricated success, never a hang. The terminal steps below run either way, so
// session.close always comes back.
func (s *Session) finalize(reason string) {
	closeErr, result, panicked := s.closeHost()
	if panicked {
		// Nothing about the panic — its value or its stack — goes to the wire;
		// the client only learns that the close did not succeed.
		closeErr = errHostClosePanicked
		result = hostapi.WireCloseResult{OK: false}
	}

	s.mu.Lock()
	s.closeErr = closeErr
	s.closeResult = &result
	s.mu.Unlock()

	// Each terminal step is isolated: one failing step must not skip the rest,
	// and close(s.closeDone) comes last so every waiter in session.close sees a
	// finished teardown.
	isolate("finalize.session-closed", s.id, func() { s.hub.publishSessionClosed(reason) })
	isolate("finalize.hub-finish", s.id, func() { s.hub.finish() })
	isolate("finalize.deregister", s.id, func() { s.m.deleteSession(s.id, result, reason) })
	s.m.stats.closed.Add(1)
	close(s.closeDone)
}

// closeHost runs the panic-prone half of the close sequence: the host's own
// Close, draining its event pump, and reading back its close result. panicked
// reports that a step panicked — recovered and logged here, so the caller can
// record an honest ok=false instead of losing the session's teardown.
func (s *Session) closeHost() (closeErr error, result hostapi.WireCloseResult, panicked bool) {
	defer func() {
		if r := recover(); r != nil {
			logPanic("finalize", s.id, r)
			panicked = true
		}
	}()
	// The finalizer itself is unbounded; a caller's grace only bounds how long
	// that caller waits (agenthost.Close semantics).
	closeErr = s.host.Close(context.Background())
	// No frame may follow session.closed, so the normal close path waits for the
	// pump to drain before emitting the terminal frame.
	s.hub.waitPump()
	result = hostconvert.ToWireCloseResult(s.host.CloseResult())
	return closeErr, result, false
}

// waitClose ensures finalization started and waits for it up to ctx. On a
// deadline it returns hostapi.ErrCloseTimeout (ERR_DEADLINE, §6.4): the session
// stays closing and the finalizer keeps running, so a retry observes the real
// result.
func (s *Session) waitClose(ctx context.Context, reason string) (*hostapi.WireCloseResult, error) {
	s.startClose(reason)
	select {
	case <-s.closeDone:
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closeResult != nil {
			cp := *s.closeResult
			return &cp, nil
		}
		return &hostapi.WireCloseResult{OK: s.closeErr == nil}, nil
	case <-ctx.Done():
		return nil, hostapi.ErrCloseTimeout
	}
}

// ---------- projections ----------

// snapshotInput assembles the conversion input for the session's current
// state. The host publishes Snapshot atomically, so this never blocks a run.
func (s *Session) snapshotInput() hostconvert.SnapshotInput {
	snap := s.host.Snapshot()
	subAgents, version := s.host.SubAgentsSnapshot()
	return hostconvert.SnapshotInput{
		Snapshot:         snap,
		SubAgents:        subAgents,
		SubAgentsVersion: version,
		ResumeHint:       s.host.ResumeHint(),
		Meta: hostconvert.SnapshotMeta{
			Title:     s.Title(),
			CreatedAt: snap.Session.CreatedAt,
			UpdatedAt: snap.Session.UpdatedAt,
		},
		MaxDetailsBytes: s.m.cfg.Limits.MaxDetailsBytes,
	}
}

// wireState builds the authoritative session state (§4.3). It reads the host's
// atomically published snapshot and never takes the hub lock.
func (s *Session) wireState() hostapi.WireState {
	return hostconvert.ToWireState(s.snapshotInput())
}

// viewInput is the conversion input for one SessionView projection.
func (s *Session) viewInput(view agenthost.SessionView) hostconvert.ViewInput {
	in := s.snapshotInput()
	in.Snapshot = view.Snapshot
	return hostconvert.ViewInput{SnapshotInput: in, View: view}
}

// Title returns the session title given at creation (never client-mutable after
// that: there is no session.setTitle method in the frozen table).
func (s *Session) Title() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.title
}

// sessionSummary is the session.list row for a live session. It goes through
// the hostconvert projection so updatedAt is normalized to UTC like every other
// wire time (§4.9.2).
func (s *Session) sessionSummary() hostapi.WireSessionSummary {
	snap := s.host.Snapshot()
	return hostconvert.ToWireSessionSummary(agenthost.SessionSummary{
		ID:        s.id,
		Cwd:       snap.Session.Cwd,
		Model:     snap.Model.ID,
		UpdatedAt: snap.Session.UpdatedAt,
	})
}
