package hostremote

// This file implements the front-end half of the lease-retry rule
// (spec-host-standard-interface §4.6 "lease 重试", §5.2 lease lifecycle,
// TC-TUI-016): when a call answers ERR_LEASE_EXPIRED (1018) — or the
// ERR_FORBIDDEN the host answers once the client's own HTTP renewer has
// silently minted a fresh lease — the adapter re-hellos, re-resumes the session
// under the new lease and retries the call exactly once.
//
// The rules it keeps:
//
//   - Recovery is not replay. 1018 is answered before dispatch, so a refused
//     call never ran; the retry therefore reuses the exact same params, and for
//     a prompt that means the same clientPromptID. Even a host that had
//     dispatched the first attempt could not open a second turn, because prompt
//     idempotency is scoped to (sessionId, clientPromptID) (§4.6).
//   - Rehello alone is not recovery. Ownership was released with the old lease
//     (§5.2), so the adapter runs the §6.3 rebuild to become owner again — or an
//     observer, when the session is running without an owner — and only then
//     retries. The rebuild keeps the cursor whenever the host can still replay
//     from it, so the transcript the front-end already holds is not lost; a full
//     history rebuild reaches the front-end as one RebuildSnapshot on Rebuilds()
//     (ordered by its RebuildReady frame) only when the host forces one.
//   - One recovery per loss. leaseMu serializes the recovery of one lease loss
//     and the generation counter in leaseState makes every other concurrent
//     victim adopt that outcome, so one lapsed lease produces one hello, one
//     resume and one notice.
//   - Nothing is silent. A successful recovery emits one notice naming the
//     session; a failed one emits an actionable notice (session id, reason, what
//     to do about it) and returns an error from the call.
//   - A closed adapter is never resurrected: Close marks the adapter closing
//     before its session.close and recovery refuses once it is.

import (
	"context"
	"errors"
	"fmt"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

// errLeaseReadOnly reports that the lease was renewed but the session came back
// read-only, so a write the caller issued was not retried: the host would refuse
// it (§6.1: an ownerless running session is observable, not claimable).
var errLeaseReadOnly = errors.New("hostremote: the host lease was renewed but the session is read-only (observer role); the write was not sent")

// leaseMark is what one failed call saw of the lease bookkeeping. The
// generation tells two victims of the same lapsed lease apart from two separate
// losses.
type leaseMark struct {
	id  string
	gen uint64
}

// quickCtx bounds one attempt of a no-argument seam with quickTimeout.
func quickCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), quickTimeout)
}

// callerCtx bounds every attempt of a call with the caller's own context: an
// operation that carries one (Submit, Resume, ...) is governed by exactly that.
func callerCtx(ctx context.Context) func() (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return func() (context.Context, context.CancelFunc) { return ctx, func() {} }
}

// guardLease runs one RPC and recovers from a lost lease at most once (§4.6).
//
// write marks an operation the host refuses to an observer: a recovery that
// only regained observer standing reports the refusal instead of replaying a
// write the host would turn down. newCtx builds the deadline for each attempt,
// so the retry after a recovery is not squeezed by the budget the first attempt
// already spent.
func guardLease[T any](h *Host, write bool, newCtx func() (context.Context, context.CancelFunc), op func(context.Context) (T, error)) (T, error) {
	ctx, cancel := newCtx()
	res, err := op(ctx)
	if err == nil {
		cancel()
		return res, nil
	}
	mark, lost := h.leaseLost(err)
	if !lost {
		cancel()
		return res, err
	}
	rerr := h.recoverLease(ctx, err, mark, write)
	cancel()
	if rerr != nil {
		var zero T
		return zero, rerr
	}
	rctx, rcancel := newCtx()
	defer rcancel()
	return op(rctx)
}

// leaseLost reports whether err shows that this adapter's lease was lost, and
// the bookkeeping the failed call observed.
//
// Two wire answers mean the same thing (§4.6, §5.2):
//
//   - ERR_LEASE_EXPIRED (1018): the lease the request carried is missing, lapsed
//     or belongs to another principal. The host answers it before dispatch, so
//     the request never ran.
//   - ERR_FORBIDDEN after the client's own HTTP renewer already minted a fresh
//     lease: the call ran under a lease that owns nothing, so the host refuses
//     it ("session has no owner; resume it to take ownership"). Only a lease id
//     that moved under this adapter is read that way; a Forbidden with the lease
//     intact is a real refusal (an observer token, another client's session) and
//     is returned unchanged.
func (h *Host) leaseLost(err error) (leaseMark, bool) {
	if err == nil || h.client == nil {
		return leaseMark{}, false
	}
	expired := hasWireCode(err, hostapi.ErrCodeLeaseExpired)
	forbidden := hasWireCode(err, hostapi.ErrCodeForbidden)
	if !expired && !forbidden {
		return leaseMark{}, false
	}
	current := h.client.LeaseID()
	h.leaseStateMu.Lock()
	held, gen := h.leaseID, h.leaseGen
	h.leaseStateMu.Unlock()
	if expired {
		return leaseMark{id: held, gen: gen}, true
	}
	if held != "" && current != "" && current != held {
		// The lease moved under us: the renewer swapped it and the session is
		// ownerless now.
		return leaseMark{id: held, gen: gen}, true
	}
	return leaseMark{}, false
}

// recoverLease re-hellos and re-resumes after err showed the lease was lost. It
// returns nil when the adapter is attached under a live lease again and the
// caller may retry its RPC, or the error when recovery failed.
//
// Only the goroutine that actually performs the recovery emits the notice;
// callers that lost the same lease concurrently adopt its outcome.
func (h *Host) recoverLease(ctx context.Context, cause error, mark leaseMark, write bool) error {
	h.leaseMu.Lock()
	defer h.leaseMu.Unlock()

	h.leaseStateMu.Lock()
	gen, id, lastErr := h.leaseGen, h.leaseID, h.leaseErr
	h.leaseStateMu.Unlock()
	if gen != mark.gen {
		// Somebody already tried for this loss: adopt the outcome rather than
		// spending a second hello, a second resume and a second notice on it.
		if lastErr != nil {
			return lastErr
		}
		if write && h.ReadOnly() {
			return errLeaseReadOnly
		}
		return nil
	}
	if mark.id != "" && id != "" && id != mark.id && h.client.LeaseID() == id {
		// A background rebuild (the resync the host triggers with
		// resync.required lease_released) already re-attached under the new
		// lease and recorded it.
		if write && h.ReadOnly() {
			return errLeaseReadOnly
		}
		return nil
	}
	if h.halted() {
		return fmt.Errorf("hostremote: the host lease was lost and the adapter is closed: %w", cause)
	}
	sid := h.sessionIDValue()
	// Publish the attempt before running it, so a concurrent caller that lost
	// the same lease waits behind leaseMu and then adopts this outcome.
	h.leaseStateMu.Lock()
	h.leaseGen++
	h.leaseStateMu.Unlock()

	err := h.recoverLeaseLocked(ctx, sid)

	h.leaseStateMu.Lock()
	h.leaseErr = err
	h.leaseStateMu.Unlock()
	if err != nil {
		return err
	}
	if write && h.ReadOnly() {
		return errLeaseReadOnly
	}
	return nil
}

// recoverLeaseLocked performs the recovery the caller serializes on leaseMu:
// hello for a new lease, then the §6.3 rebuild to become owner of the session
// again (or an observer, if the session is running without an owner).
//
// Rehello alone is not enough. The lease that owned the session is gone, so the
// host has already released ownership (§5.2) and only a session.resume makes
// this lease the owner again. Reusing the rebuild keeps the recovery on the
// incremental path: the front-end's cursor is sent as afterSeq, so only the
// frames it missed are replayed and its transcript stays intact.
//
// The rebuild is called directly, outside the background resync loop, so it
// owns the delivery gate itself: it closes the gate before its first network
// call (rebuild) and reopens it only after the reply has been committed and the
// frames buffered meanwhile replayed, so no live frame overtakes the snapshot or
// rolls the cursor back. A direct rebuild that fails has no retry loop of its
// own, so it restores the previous gate state, replays what it buffered and
// promotes a still-needed (forced-history) round to the normal coordinator
// (abortRebuild) — the flow is never left permanently gated by a failure here,
// and a resync requested while this recovery runs is queued rather than dropped
// (startResync). If a session switch supersedes the recovery (or an attach owns
// the gate), rebuild reports errRebuildSuperseded and this returns nil: the
// switch attached the session under the fresh lease, so the caller's retried RPC
// proceeds against it. The lock order is leaseMu → rebuildMu → seqMu; rebuild
// never takes leaseMu, so the two cannot deadlock.
func (h *Host) recoverLeaseLocked(ctx context.Context, sid string) error {
	wasObserver := h.ReadOnly()
	// Capture the session generation before anything else: the recovery runs on
	// the lease's goroutine, and a session switch that lands while the rebuild
	// is in flight supersedes it (rebuild returns errRebuildSuperseded) or, in
	// the narrow window after the rebuild committed, suppresses the renewal
	// notice below so it never leaks into the new session.
	h.seqMu.Lock()
	gen := h.sessionGen
	h.seqMu.Unlock()
	// The failed call's context may have expired with it. Recovery gets its own
	// bounded window and is not cancelled by the caller's deadline: a
	// half-recovered adapter is worse than a slow one.
	if ctx == nil {
		ctx = context.Background()
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resyncTimeout)
	defer cancel()

	if _, err := h.client.Rehello(rctx); err != nil {
		h.enqueue(agenthost.Notice{Text: fmt.Sprintf(
			"the host lease expired and could not be renewed: %v; session %s is no longer attached — resume it from the session picker or reopen it with pigo attach",
			err, sid)})
		return fmt.Errorf("hostremote: the host lease expired and could not be renewed: %w", err)
	}
	if sid == "" {
		// Nothing is attached, so a fresh lease is all a lease-free call (the
		// session picker's session.list) needs: there is no ownership to take.
		h.recordLease()
		h.enqueue(leaseRenewedNotice("", wasObserver, h.ReadOnly()))
		return nil
	}
	if err := h.rebuild(); err != nil {
		if errors.Is(err, errRebuildSuperseded) {
			// A session switch (or an attach that owns the gate) superseded the
			// rebuild while it ran: the switch established the new session under
			// the lease this recovery just renewed, so there is nothing left to
			// resume and no notice to emit for the session that was left.
			h.recordLease()
			return nil
		}
		h.enqueue(agenthost.Notice{Text: fmt.Sprintf(
			"the host lease expired and session %s could not be resumed: %v; the transcript is kept — resume the session from the picker or reopen it with pigo attach",
			sid, err)})
		return fmt.Errorf("hostremote: the host lease was renewed but session %s could not be resumed: %w", sid, err)
	}
	if h.halted() {
		return fmt.Errorf("hostremote: the adapter closed while recovering the host lease: %w", agenthost.ErrClosed)
	}
	h.recordLease()
	// Guarded by the generation captured at the start: a switch that landed
	// after the rebuild committed must not be told the old session's lease was
	// renewed.
	h.enqueueForSession(gen, sid, leaseRenewedNotice(sid, wasObserver, h.ReadOnly()))
	return nil
}

// leaseRenewedNotice is the one line a successful renewal emits (TC-TUI-016:
// "不静默错误" cuts both ways — a silent recovery is no better). It names the
// session and says when the host only granted the observer role, because that
// changes what the operator can do next.
func leaseRenewedNotice(sid string, wasObserver, isObserver bool) agenthost.Notice {
	switch {
	case sid == "":
		return agenthost.Notice{Text: "the host lease expired; renewed it"}
	case isObserver && !wasObserver:
		return agenthost.Notice{Text: "the host lease expired; renewed it and re-attached to session " + sid +
			" as an observer — the session is running without an owner, so writes are refused"}
	case isObserver:
		return agenthost.Notice{Text: "the host lease expired; renewed it and re-attached to session " + sid + " (read-only observer)"}
	default:
		return agenthost.Notice{Text: "the host lease expired; renewed the lease and resumed session " + sid}
	}
}

// recordLease remembers the lease the adapter is attached under: the identity
// every later call must still be running on for leaseLost to read a Forbidden
// as "the renewer swapped the lease".
func (h *Host) recordLease() {
	if h.client == nil {
		return
	}
	id := h.client.LeaseID()
	h.leaseStateMu.Lock()
	h.leaseID = id
	h.leaseStateMu.Unlock()
}

// leaseIDValue reports the lease this adapter is attached under.
func (h *Host) leaseIDValue() string {
	h.leaseStateMu.Lock()
	defer h.leaseStateMu.Unlock()
	return h.leaseID
}

// halted reports whether the adapter is closing or closed: a lease recovery
// must never resurrect a connection Close is tearing down.
func (h *Host) halted() bool {
	if h.stopped() {
		return true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closing || h.closed
}

// resumeWithLeaseRetry sends one session.resume and, when the host answers
// ERR_LEASE_EXPIRED (1018), re-hellos for a fresh lease and sends it once more.
// It reports whether the lease had to be renewed, so the caller can tell the
// operator.
//
// This is what turns the host's lease release into an automatic re-takeover:
// resync.required(lease_released) is exactly the case where the lease has
// already gone, so without the retry the rebuild would fail three times and
// report "could not resynchronize" instead of owning the session again. The
// retry is safe because 1018 is answered before dispatch and session.resume is
// idempotent for the same lease and cursor.
func (h *Host) resumeWithLeaseRetry(ctx context.Context, sid string, params hostapi.WireSessionResumeParams) (hostapi.WireResumeResult, bool, error) {
	h.noteOwnResume()
	res, err := h.client.Resume(ctx, sid, params)
	if err == nil || !hasWireCode(err, hostapi.ErrCodeLeaseExpired) {
		return res, false, err
	}
	if _, rerr := h.client.Rehello(ctx); rerr != nil {
		return res, true, fmt.Errorf("hostremote: the host lease expired and could not be renewed: %w", rerr)
	}
	h.noteOwnResume()
	res, err = h.client.Resume(ctx, sid, params)
	return res, true, err
}
