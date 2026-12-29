// This file implements restart/resume recovery for durable sub-agent outcomes
// and full-history OutcomeIDs dedupe (subagent dispatch reliability §3.4.2).
package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/logging"
	"github.com/roberChen/pigo/internal/session"
)

// recoverSession loads pending/delivered outcomes for a session from its durable
// store, committing any outcome already present in the session JSONL (full
// history, including compacted entries) so at-least-once delivery becomes
// exactly-once. It runs store I/O outside jobs.mu.
func (r *SubAgentJobs) recoverSession(sessionID string) {
	if r == nil || sessionID == "" {
		return
	}
	for {
		r.storeMu.Lock()
		if r.recovered == nil {
			r.recovered = make(map[string]bool)
		}
		if r.recovering == nil {
			r.recovering = make(map[string]chan struct{})
		}
		if r.recovered[sessionID] {
			r.storeMu.Unlock()
			return
		}
		if ch := r.recovering[sessionID]; ch != nil {
			r.storeMu.Unlock()
			<-ch
			// Re-check recovered and retry if the leader failed.
			continue
		}
		wait := make(chan struct{})
		r.recovering[sessionID] = wait
		gen := r.recoveryGen
		r.storeMu.Unlock()

		done := r.recoverSessionAttempt(sessionID)

		r.storeMu.Lock()
		if r.recovering[sessionID] == wait {
			delete(r.recovering, sessionID)
		}
		sameGen := r.recoveryGen == gen
		if done && sameGen {
			r.recovered[sessionID] = true
		}
		close(wait)
		r.storeMu.Unlock()
		if !sameGen {
			// The configured root changed while this attempt was running. Retry
			// immediately against the new generation so outcomes already written
			// under the new root are visible in this call.
			continue
		}
		return
	}
}

func (r *SubAgentJobs) recoverSessionAttempt(sessionID string) bool {
	store := r.storeForSession(sessionID)
	if store == nil || !store.Durable() {
		if r.outcomeStoreDir() == "" {
			// Explicitly sessionless/memory-only: there is no durable source to
			// recover, so repeated reads need not retry.
			return true
		}
		// A configured root that failed to open (permissions, regular file, race)
		// is transient: leave recovery unmarked so a later retry can reopen it.
		return false
	}
	// Full-session dedupe: if the parent session file already contains an
	// OutcomeID, it was persisted before a crash/restart and must be committed
	// rather than injected again. A read failure must not silently skip dedupe.
	if dir := r.outcomeStoreDir(); dir != "" {
		st, err := session.NewStore(dir)
		if err != nil {
			logging.Resolve(context.Background()).With("component", "subagent.recovery", "session_id", sessionID).Warn("session store open failed during outcome recovery", "error", err)
			return false
		}
		_, entries, lerr := st.LoadEntries(sessionID)
		if lerr != nil && !errors.Is(lerr, os.ErrNotExist) {
			logging.Resolve(context.Background()).With("component", "subagent.recovery", "session_id", sessionID).Warn("session history read failed during outcome recovery", "error", lerr)
			return false
		}
		if lerr == nil {
			var ids []string
			for _, e := range entries {
				switch m := e.Message.(type) {
				case agentcore.UserMessage:
					ids = append(ids, m.OutcomeIDs...)
				case agentcore.ToolResultMessage:
					ids = append(ids, m.OutcomeIDs...)
				}
			}
			if len(ids) > 0 {
				if err := store.Commit(ids); err != nil {
					logging.Resolve(context.Background()).With("component", "subagent.recovery", "session_id", sessionID).Warn("outcome history dedupe commit failed", "error", err)
					return false
				}
			}
		}
	}
	// Promote crash-left tentative results to durable pending before reading.
	// Valid tentative records are still promoted when a sibling is corrupt; the
	// error keeps recovery unmarked for retry, but must not block valid pending
	// outcomes from becoming visible to the parent in this pass.
	_, promotionErr := r.promoteTentatives(store)
	if promotionErr != nil {
		logging.Resolve(context.Background()).With("component", "subagent.recovery", "session_id", sessionID).Warn("tentative outcome promotion failed", "error", promotionErr)
	}
	pending, perr := store.LoadPendingWithError()
	loadErr := perr
	if len(pending) > 0 {
		for _, o := range pending {
			r.recoverOutcome(store, o, false, time.Now())
		}
	}
	delivered, derr := store.LoadDeliveredWithError()
	if len(delivered) > 0 {
		for _, o := range delivered {
			r.recoverOutcome(store, o, true, time.Now())
		}
	}
	if promotionErr != nil || loadErr != nil || derr != nil {
		// Preserve diagnostics and retry; valid records above are already visible,
		// and recovery stays retryable until all tentative/pending reads succeed.
		logging.Resolve(context.Background()).With("component", "subagent.recovery", "session_id", sessionID).Warn("outcome recovery incomplete", "promotion_error", promotionErr, "pending_error", loadErr, "delivered_error", derr)
		return false
	}
	return true
}

// promoteTentatives converts crash-left process tentative results into durable
// pending outcomes, then removes each tentative file only after the durable
// pending write succeeded. A failed write keeps the tentative record for retry.
func (r *SubAgentJobs) promoteTentatives(store *SubAgentOutcomeStore) (int, error) {
	if store == nil || !store.Durable() || store.tentativeDir == "" {
		return 0, nil
	}
	entries, err := os.ReadDir(store.tentativeDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	promoted := 0
	var errs []error
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		if !validOutcomeID(id) {
			errs = append(errs, fmt.Errorf("tentative outcome has invalid id %q", e.Name()))
			continue
		}
		res, ok := ReadTentativeOutcome(store.tentativeDir, id)
		if !ok {
			errs = append(errs, fmt.Errorf("tentative outcome %s is unreadable or invalid", id))
			continue
		}
		o := outcomeFromTentative(id, store.sessionID, res)
		durable, perr := store.PutPending(o)
		if perr != nil || !durable {
			if perr == nil {
				perr = errors.New("pending outcome was not durable")
			}
			errs = append(errs, fmt.Errorf("promote tentative %s: %w", id, perr))
			continue
		}
		RemoveTentativeOutcome(store.tentativeDir, id)
		promoted++
	}
	return promoted, errors.Join(errs...)
}

func outcomeFromTentative(id, sessionID string, res SubAgentRunResult) *SubAgentOutcome {
	status := res.Status
	if status == "" {
		if res.ErrorMessage != "" || res.ErrorClass != "" {
			status = OutcomeStatusFailed
		} else {
			status = OutcomeStatusDone
		}
	}
	report := res.Text
	if report == "" {
		report = res.PartialText
	}
	o := &SubAgentOutcome{
		OutcomeID: id, RunID: id, ParentSessionID: sessionID,
		Status: status, ErrorClass: res.ErrorClass, StopReason: res.StopReason,
		ErrorMessage: res.ErrorMessage, ErrorCauses: res.ErrorCauses,
		Error: res.ErrorMessage, Report: report, ReportBytes: res.ReportBytes,
		ReportTruncated: res.ReportTruncated, ChildSessionID: res.SessionID,
		SessionPath: res.SessionPath, LogDir: res.LogDir, LogPath: res.LogPath,
		StderrTail: res.StderrTail, Command: res.Command, ChildPID: res.ChildPID,
		ExitCode: res.ExitCode, Signal: res.Signal, RPCErrorCode: res.RPCErrorCode,
		FinishedAt: time.Now(), ScopeKind: SubAgentScopeSession,
		ScopeToken: stableSessionScopeToken(sessionID),
	}
	if o.ReportBytes == 0 {
		o.ReportBytes = int64(len(report))
	}
	return normalizeOutcome(o)
}

func (r *SubAgentJobs) recoverOutcome(store *SubAgentOutcomeStore, o *SubAgentOutcome, delivered bool, now time.Time) {
	if o == nil || !validOutcomeID(o.OutcomeID) {
		return
	}
	if o.JobID != "" && !validOutcomeID(o.JobID) {
		return
	}
	o = normalizeOutcome(o)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.outcomes == nil {
		r.outcomes = make(map[string]*subAgentOutcomeState)
	}
	if _, exists := r.outcomes[o.OutcomeID]; exists {
		return
	}
	jobID := o.JobID
	if jobID == "" {
		jobID = "out-" + o.OutcomeID
	}
	if existing := r.jobs[jobID]; existing != nil {
		existing.mu.Lock()
		same := existing.outcome != nil && existing.outcome.OutcomeID == o.OutcomeID
		existing.mu.Unlock()
		if same {
			return
		}
		// job-N ids are process-local and restart at job-1. Never attach an old
		// outcome to a replacement live job; give the recovered outcome its own
		// synthetic, stable id instead.
		jobID = o.JobID + "-recovered-" + o.OutcomeID
		if o.JobID == "" {
			jobID = "out-" + o.OutcomeID
		}
		if existing2 := r.jobs[jobID]; existing2 != nil {
			return
		}
	}
	st := &subAgentOutcomeState{OutcomeID: o.OutcomeID, SessionID: o.ParentSessionID, Store: store, State: "pending", JobID: jobID}
	if delivered {
		st.State = "delivered"
	}
	r.outcomes[o.OutcomeID] = st
	status := JobDone
	var jerr error
	if o.Status != "" && o.Status != OutcomeStatusDone {
		status = JobFailed
		if o.Error != "" {
			jerr = errors.New(o.Error)
		} else if o.ErrorMessage != "" {
			jerr = errors.New(o.ErrorMessage)
		} else {
			jerr = errors.New(o.Status)
		}
	}
	done := make(chan struct{})
	close(done)
	job := &subAgentJob{
		id: jobID, agent: o.Agent, description: o.Description, prompt: o.Description,
		startedAt: o.StartedAt, ownerScope: nil, originSessionID: o.ParentSessionID,
		scopeKind: o.ScopeKind, scopeToken: o.ScopeToken,
		status: status, sessionID: o.ChildSessionID, result: o.Report, err: jerr,
		outcome: o, delivered: delivered, done: done,
	}
	if job.startedAt.IsZero() {
		job.startedAt = now
	}
	r.jobs[jobID] = job
	r.order = append(r.order, jobID)
}

// recoverForContext recovers pending outcomes for ctx's current session before a
// follow-up/list/task_output read. It is a no-op when no session or no durable
// store is configured.
func (r *SubAgentJobs) recoverForContext(ctx context.Context) {
	if r == nil || ctx == nil {
		return
	}
	if sid := agentcore.SessionIDFromContext(ctx); sid != "" {
		r.recoverSession(sid)
	}
}

// sessionStatePath is exposed for tests that need the store base without
// importing session directly.
func sessionStatePath(storeDir, sessionID string) string {
	return session.SessionStateBase(filepath.Clean(storeDir), sessionID)
}
