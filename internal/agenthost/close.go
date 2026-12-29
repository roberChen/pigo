package agenthost

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// This file implements the host's close protocol (spec-tui-host-split §4.6):
// Close is the caller's bounded wait, finalize is the seven-step shutdown that
// owns its own lifetime.
//
// The finalizer never borrows a caller's context and has no "give up" branch: it
// walks all seven steps to close(closeDone). A caller's ctx only bounds how long
// *that* call waits, so a host stuck behind an uncancellable reload still has a
// finalizer that finishes when the reload does — the front-end returns
// ErrCloseTimeout and lets the process exit.
//
// Only two of the waits are bounded (the /sh drain and the sub-agent job
// shutdown, both by Spec.Graces). The send group wait must not be: closing the
// event channel while a sender that already joined the group is still parked in
// its select would panic on send-to-closed-channel. drop (closed in step 1b)
// plus the drainer is what makes that wait converge instead of hang.
//
// Step order is load-bearing:
//
//	1a closing=true (stateMu): write methods start answering ErrClosed, the
//	   resume hint freezes, the queue stops popping and no run can start;
//	1b closed=true + close(drop) (emitMu) then the drainer: no sender can join
//	   the send group afterwards, and blocked senders can leave;
//	1c wait for the report window to close (unbounded);
//	2  cancel the cancellable work (the run — whatever its phase — a compaction
//	   attempt, a rebuild, /sh) and wait for every producer to exit (unbounded);
//	3  /sh bounded by ShellGrace;
//	4  sendWG.Wait, stop the drain side;
//	5  close(events);
//	6  jobs.ShutdownAndWait bounded by JobGrace;
//	7  freeze the snapshot, publish the error, release the waiters.

// defaultCloseGrace is what a zero Spec.Graces field means. A driver that does
// not care about shutdown bounds never sets them.
const defaultCloseGrace = 2 * time.Second

// shellGrace / jobGrace resolve the two bounded waits; the zero value means the
// default rather than "no wait at all".
func (h *agentHost) shellGrace() time.Duration {
	if h.spec.Graces.Shell > 0 {
		return h.spec.Graces.Shell
	}
	return defaultCloseGrace
}

func (h *agentHost) jobGrace() time.Duration {
	if h.spec.Graces.Job > 0 {
		return h.spec.Graces.Job
	}
	return defaultCloseGrace
}

// Close shuts the host down and waits for the finalizer, up to ctx.
//
// Every call is idempotent and returns the same error: the first call starts the
// finalizer, later calls only wait for it. A ctx that expires first returns
// ErrCloseTimeout without stopping the finalizer — the caller may call Close
// again with a larger budget and observe the real outcome.
func (h *agentHost) Close(ctx context.Context) error {
	h.closeOnce.Do(func() { go h.finalize() })
	if err, ok := h.tryClose(); ok {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-h.closeDone:
		return h.closeErr
	case <-ctx.Done():
		// Re-check after the deadline: a finalizer that finished in the same
		// instant must report its real error, not the timeout.
		if err, ok := h.tryClose(); ok {
			return err
		}
		return ErrCloseTimeout
	}
}

// tryClose reports the finalizer's error if it has already finished.
func (h *agentHost) tryClose() (error, bool) {
	select {
	case <-h.closeDone:
		return h.closeErr, true
	default:
		return nil, false
	}
}

// finalize is the seven-step shutdown. It runs exactly once, on its own
// goroutine, and always ends with close(closeDone).
func (h *agentHost) finalize() {
	var closeErr error

	// Step 1a: close the entrance. closing and the three slots are read in the
	// same critical section that sets closing, so a run or maintenance op that
	// starts afterwards cannot exist and one that already exists is waited for.
	h.stateMu.Lock()
	h.closing = true
	// The hint is frozen as a pure value copy: after this, ResumeHint and
	// ResumeHintBeforeClose both return it and neither looks at the store again.
	h.resumeFrozen = h.resumeHint
	reportsIdle := h.reportIdle
	run, maint, sh := h.run, h.maint, h.shell
	// The queue is discarded rather than drained: nothing may start a run after
	// this point, so a pending prompt would only be a leak (spec §4.4 closing
	// row, §11.4). Cancel keeps it; Close drops it.
	h.queue = nil
	h.stateMu.Unlock()

	// Step 1b: install the drain side. closed and sendWG.Add share emitMu, so
	// after this no sender can join the group that sendWG.Wait will not see.
	h.emitMu.Lock()
	h.closed = true
	close(h.drop)
	h.emitMu.Unlock()
	go h.drainer()

	// Step 1c: wait for the report window to close. Unbounded: a report reading
	// the store off-lock must finish before the store's owner is torn down.
	<-reportsIdle

	// Step 2: the tool attachments are detached first (spec §4.6 puts this
	// before the cancellation because a tool parked in Recv is woken by the
	// close, not by the ctx). Taking the table and shutting each attachment down
	// outside attachmentMu means a tool blocked in Recv answers ErrDetached at
	// once, and its front-end sees Views closed, whatever its own context's
	// reachability from run.cancel.
	h.detachAllAttachments()

	// Then cancel everything cancellable. A run is cancelled whatever its phase:
	// an auto-compaction inherited the turn's context and its cancel, so the same
	// run.cancel stops the provider request, the summarizer and the question tool
	// alike. Maintenance ops are cancellable only for a compaction attempt and a
	// rebuild; a reload closes resources before it returns and is waited out.
	if run != nil && run.cancel != nil {
		run.cancel()
	}
	if maint != nil && maint.cancel != nil {
		maint.cancel()
	}
	if sh != nil && sh.cancel != nil {
		sh.cancel()
	}
	// The producers must really have exited before the channel is torn down:
	// the pump is the only emitter of run-scoped frames.
	if run != nil {
		<-run.done
	}
	if maint != nil {
		<-maint.done
	}

	// Step 3: the /sh drain, bounded. Skipped entirely when no shell command was
	// in flight — which is almost every shutdown, so it must not wait at all.
	if sh != nil {
		timer := time.NewTimer(h.shellGrace())
		select {
		case <-sh.done:
		case <-timer.C:
			closeErr = errors.Join(closeErr, fmt.Errorf("%w: /sh did not finish before the shell grace expired", ErrCloseTimeout))
		}
		timer.Stop()
	}

	// Step 3b: persist whatever the stopped run or maintenance produced after
	// its own last save. This is the final durable write, done after every
	// producer has exited and before any resource is torn down. Its failure is
	// a close warning (CloseResult.PersistErr), not a close error: the process
	// is shutting down and there is nothing left to retry.
	var persistErr error
	if perr := h.persist(); perr != nil {
		persistErr = perr
	}

	// Step 4: the send group, then stop the drain side. The wait converges
	// because drop is closed: a sender parked on a full channel leaves at once
	// and the drainer is consuming meanwhile.
	h.sendWG.Wait()
	close(h.stopDrain)
	<-h.drained

	// Step 5: no sender can reach the channel any more.
	close(h.events)

	// Step 6: the sub-agent jobs, bounded. A residual job would still emit, but
	// step 1b set closed, so its emit returns immediately instead of blocking.
	// The registry is read under stateMu: a reload may have replaced it, and
	// every such writer has already closed its maint.done (step 2) by now.
	h.stateMu.Lock()
	jobs := h.jobs
	h.stateMu.Unlock()
	jobCtx, cancel := context.WithTimeout(context.Background(), h.jobGrace())
	if h.spec.JobShutdownBarrier != nil {
		h.spec.JobShutdownBarrier("before")
	}
	if jerr := jobs.ShutdownAndWait(jobCtx); jerr != nil {
		closeErr = errors.Join(closeErr, fmt.Errorf("%w: sub-agent jobs: %w", ErrCloseTimeout, jerr))
	}
	cancel()
	if jobs != nil {
		jobs.Close()
	}
	if h.spec.JobShutdownBarrier != nil {
		h.spec.JobShutdownBarrier("after")
	}

	// Step 6b: release the session resources the host currently owns. A reload
	// replaces these pointers wholesale and closes the old generation, so after
	// any number of reloads the live ones are the host's to close — the driver's
	// initial defers only know the first assembly. Close them after jobs (which
	// may still use tools) and before the snapshot freezes. Under stateMu the
	// pointers are detached first, so an overlap with a completed reload cannot
	// double-close the newest generation.
	h.stateMu.Lock()
	plugins, mcpMgr, memstore := h.plugins, h.mcp, h.memstore
	shellInst, bashJobs := h.shellInst, h.bashJobs
	h.plugins, h.mcp, h.memstore = nil, nil, nil
	h.shellInst, h.bashJobs = nil, nil
	h.stateMu.Unlock()
	if plugins != nil {
		if err := plugins.Close(); err != nil {
			closeErr = errors.Join(closeErr, fmt.Errorf("closing plugins: %w", err))
		}
	}
	if mcpMgr != nil {
		if err := mcpMgr.Close(); err != nil {
			closeErr = errors.Join(closeErr, fmt.Errorf("closing MCP: %w", err))
		}
	}
	if memstore != nil {
		if err := memstore.Close(); err != nil {
			closeErr = errors.Join(closeErr, fmt.Errorf("closing memory: %w", err))
		}
	}
	// The shell and its background jobs are per-session resources too: closing
	// the shell cancels its in-flight runs and closes any forked children, and
	// KillAll stops background bash jobs that outlived their run. Neither
	// reports an error, and both are idempotent.
	if bashJobs != nil {
		bashJobs.KillAll()
	}
	if shellInst != nil {
		shellInst.Close()
	}

	// Step 7: freeze the snapshot, record the close result and release the
	// waiters. After frozen is set, publishSnapshotLocked is a no-op, so a late
	// /sh finish (step 3 timed out) can neither publish nor restart the queue.
	h.stateMu.Lock()
	h.frozen.Store(h.snapshot.Load())
	h.closeResult = CloseResult{
		SaveWarning: h.runSaveWarning,
		PersistErr:  persistErr,
		ResumeHint:  h.resumeFrozen,
		Closed:      closeErr == nil,
	}
	h.stateMu.Unlock()
	h.closeErr = closeErr
	close(h.closeDone)
}

// CloseResult reports the finalizer's outcome. It is meaningful once Close has
// returned (or closeDone is closed); before that it is the zero value. It exists
// because a Done frame can be dropped by the drainer during shutdown, and the
// end-of-run save warning must still reach the caller (spec §3.3 item 6).
func (h *agentHost) CloseResult() CloseResult {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return h.closeResult
}
