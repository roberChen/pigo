// This file implements restart/resume recovery for durable sub-agent outcomes
// and full-history OutcomeIDs dedupe (subagent dispatch reliability §3.4.2).
package runtime

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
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
	r.storeMu.Lock()
	if r.recovered == nil {
		r.recovered = make(map[string]bool)
	}
	if r.recovering == nil {
		r.recovering = make(map[string]bool)
	}
	if r.recovered[sessionID] || r.recovering[sessionID] {
		r.storeMu.Unlock()
		return
	}
	r.recovering[sessionID] = true
	r.storeMu.Unlock()
	done := false
	defer func() {
		r.storeMu.Lock()
		delete(r.recovering, sessionID)
		if done {
			r.recovered[sessionID] = true
		}
		r.storeMu.Unlock()
	}()

	store := r.storeForSession(sessionID)
	if store == nil || !store.Durable() {
		// Nothing durable to recover; mark done so repeated reads do not retry.
		done = true
		return
	}
	// Full-session dedupe: if the parent session file already contains an
	// OutcomeID, it was persisted before a crash/restart and must be committed
	// rather than injected again.
	if dir := r.outcomeStoreDir(); dir != "" {
		if st, err := session.NewStore(dir); err == nil {
			_, entries, lerr := st.LoadEntries(sessionID)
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
						// Keep the recovery unmarked so a later read retries; no
						// outcomes have been published yet.
						return
					}
				}
			}
		}
	}
	pending, perr := store.LoadPendingWithError()
	if perr != nil {
		// Transient store read failure: leave recovery unmarked for retry.
		return
	}
	delivered, derr := store.LoadDeliveredWithError()
	if derr != nil {
		return
	}
	now := time.Now()
	for _, o := range pending {
		r.recoverOutcome(store, o, false, now)
	}
	for _, o := range delivered {
		r.recoverOutcome(store, o, true, now)
	}
	done = true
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
	st := &subAgentOutcomeState{OutcomeID: o.OutcomeID, SessionID: o.ParentSessionID, Store: store, State: "pending", JobID: o.JobID}
	if delivered {
		st.State = "delivered"
	}
	r.outcomes[o.OutcomeID] = st
	jobID := o.JobID
	if jobID == "" {
		jobID = "out-" + o.OutcomeID
	}
	if existing := r.jobs[jobID]; existing != nil {
		if existing.outcome == nil {
			existing.outcome = o
		}
		return
	}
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
