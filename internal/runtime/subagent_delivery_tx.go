// This file implements delivery leases and the append/persist transaction
// callbacks for sub-agent outcomes (subagent dispatch reliability §3.4.2).
package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/logging"
)

// DeliveryLease is one reserved outcome, owned until Append/Release/Commit.
type DeliveryLease struct {
	OutcomeID       string
	LeaseToken      string
	OriginSessionID string
}

// DeliveryBatch is the messages and leases reserved for one injection point.
// Appended marks messages as appended, Release drops still-unappended leases,
// and DurableAck commits/clears a non-durable (memory-only) delivery.
type DeliveryBatch struct {
	Messages []agentcore.AgentMessage
	Leases   []DeliveryLease

	jobs     *SubAgentJobs
	mu       sync.Mutex
	appended bool
	released bool
	acked    bool
}

// Appended marks the reserved messages as appended to the in-memory context.
// For a memory-only store (Durable=false) the outcomes are committed at once;
// a durable store waits for the driver's OnMessagesPersisted callback.
func (b *DeliveryBatch) Appended() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.appended || b.released {
		b.mu.Unlock()
		return
	}
	b.appended = true
	b.mu.Unlock()
	if b.jobs != nil {
		b.jobs.markOutcomesAppended(b.Leases)
		b.jobs.ackMemoryOutcomes(b.Leases)
	}
}

// Release releases leases that have not been marked appended. It is safe to
// call after Appended (no-op for append-confirmed leases).
func (b *DeliveryBatch) Release() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.released {
		b.mu.Unlock()
		return
	}
	b.released = true
	appended := b.appended
	b.mu.Unlock()
	if b.jobs != nil {
		b.jobs.releaseUnappended(b.Leases, appended)
	}
}

// DurableAck commits every lease in the batch. It is idempotent and is used by
// non-durable runs (or tests) where no parent session persistence callback is
// installed.
func (b *DeliveryBatch) DurableAck() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.acked {
		b.mu.Unlock()
		return
	}
	b.acked = true
	b.mu.Unlock()
	if b.jobs == nil {
		return
	}
	// Durable leases may only be committed by the parent persistence callback.
	// Legacy/direct callers acknowledge memory-only deliveries; durable leases
	// are released instead of pretending they were persisted.
	var mem, durable []DeliveryLease
	r := b.jobs
	r.mu.Lock()
	for _, l := range b.Leases {
		st := r.outcomes[l.OutcomeID]
		if st != nil && st.Store != nil && st.Store.Durable() {
			durable = append(durable, l)
			continue
		}
		mem = append(mem, l)
	}
	r.mu.Unlock()
	if len(mem) > 0 {
		r.commitOutcomeLeases(mem)
	}
	if len(durable) > 0 {
		r.releaseLeases(durable)
	}
}

type subAgentOutcomeState struct {
	OutcomeID  string
	SessionID  string
	Store      *SubAgentOutcomeStore
	State      string // pending | reserved | appended | persisting | delivered | persist_failed
	LeaseToken string
	OwnerRunID string
	ToolCallID string
	JobID      string
	Suppressed bool
}

type toolOutcomeReservation struct {
	CallID   string
	Leases   []DeliveryLease
	Appended bool
}

func messageOutcomeIDs(m agentcore.AgentMessage) []string {
	switch v := m.(type) {
	case agentcore.UserMessage:
		return v.OutcomeIDs
	case agentcore.ToolResultMessage:
		return v.OutcomeIDs
	}
	return nil
}

func collectOutcomeIDs(msgs []agentcore.AgentMessage) []string {
	seen := make(map[string]bool)
	var out []string
	for _, m := range msgs {
		for _, id := range messageOutcomeIDs(m) {
			if id != "" && !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	return out
}

// outcomeRootChangeHook is a test-only barrier called after a root change has
// retired old stores and before returning. Production leaves it nil.
var outcomeRootChangeHook func()

// SetSessionStoreDir overrides the session store root used for durable outcome
// stores. It is intended for assembly/tests; empty uses session.DefaultDir().
func (r *SubAgentJobs) SetSessionStoreDir(dir string) {
	if r == nil {
		return
	}
	r.storeMu.Lock()
	changed := r.storeDir != dir
	r.storeDir = dir
	var candidates []*SubAgentOutcomeStore
	if changed {
		r.recoveryGen++
		for sid, st := range r.stores {
			if st != nil {
				candidates = append(candidates, st)
				delete(r.stores, sid)
			}
		}
		r.stores = nil
		r.recovered = nil
		r.recovering = nil
		// Retire every old store instead of closing it synchronously: a finish or
		// sync recordOutcome may already hold this store's pointer while writing
		// pending. CloseIdleStoresExcept/Close reclaim unreferenced retired stores
		// once in-flight refs and non-delivered outcomes are gone.
		if len(candidates) > 0 {
			r.retiredStores = append(r.retiredStores, candidates...)
		}
	}
	r.storeMu.Unlock()
	if changed && outcomeRootChangeHook != nil {
		outcomeRootChangeHook()
	}
}

func (r *SubAgentJobs) outcomeStoreDir() string {
	if r == nil {
		return ""
	}
	r.storeMu.Lock()
	dir := r.storeDir
	r.storeMu.Unlock()
	return dir
}

func (r *SubAgentJobs) storeForSession(sessionID string) *SubAgentOutcomeStore {
	return r.storeForSessionWithRef(sessionID, false)
}

// storeForSessionRef returns the store with an in-flight reference held, so a
// concurrent CloseIdleStoresExcept/root change cannot close it between selection
// and the caller's first use. The caller must releaseStoreRef when done.
func (r *SubAgentJobs) storeForSessionRef(sessionID string) *SubAgentOutcomeStore {
	return r.storeForSessionWithRef(sessionID, true)
}

func (r *SubAgentJobs) incStoreRefLocked(st *SubAgentOutcomeStore) {
	if r.storeRefs == nil {
		r.storeRefs = make(map[*SubAgentOutcomeStore]int)
	}
	r.storeRefs[st]++
}

func (r *SubAgentJobs) storeForSessionWithRef(sessionID string, ref bool) *SubAgentOutcomeStore {
	if r == nil {
		return newMemoryOutcomeStore(sessionID, errors.New("no job registry"))
	}
	if sessionID == "" {
		return newMemoryOutcomeStore("", errors.New("subagent outcome store: no parent session"))
	}
	for {
		if r.isClosed() {
			return newMemoryOutcomeStore(sessionID, errors.New("subagent outcome store: registry closed"))
		}
		r.storeMu.Lock()
		if r.closed {
			r.storeMu.Unlock()
			return newMemoryOutcomeStore(sessionID, errors.New("subagent outcome store: registry closed"))
		}
		if r.stores == nil {
			r.stores = make(map[string]*SubAgentOutcomeStore)
		}
		if s := r.stores[sessionID]; s != nil {
			if ref {
				r.incStoreRefLocked(s)
			}
			r.storeMu.Unlock()
			return s
		}
		dir := r.storeDir
		r.storeMu.Unlock()
		if dir == "" {
			// No session store dir configured: stay memory-only rather than writing
			// into the developer's real ~/.pigo state from tests/embedded callers.
			return newMemoryOutcomeStore(sessionID, errors.New("subagent outcome store: session store dir not configured"))
		}
		s := openOutcomeStore(dir, sessionID)
		if !s.Durable() {
			// Do not cache a failed open: a later retry after the root/permissions are
			// repaired must be able to open the durable store again.
			return s
		}
		r.storeMu.Lock()
		if r.closed {
			r.storeMu.Unlock()
			_ = s.Close()
			return newMemoryOutcomeStore(sessionID, errors.New("subagent outcome store: registry closed"))
		}
		if r.storeDir != dir {
			// The root changed while this store was being opened; never cache a
			// store for the old root. Retry against the current root.
			r.storeMu.Unlock()
			_ = s.Close()
			continue
		}
		if existing := r.stores[sessionID]; existing != nil {
			if ref {
				r.incStoreRefLocked(existing)
			}
			r.storeMu.Unlock()
			_ = s.Close()
			return existing
		}
		r.stores[sessionID] = s
		if ref {
			r.incStoreRefLocked(s)
		}
		r.storeMu.Unlock()
		return s
	}
}

func (r *SubAgentJobs) isClosed() bool {
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

func (r *SubAgentJobs) acquireStoreRef(st *SubAgentOutcomeStore) {
	if r == nil || st == nil {
		return
	}
	r.storeMu.Lock()
	if r.storeRefs == nil {
		r.storeRefs = make(map[*SubAgentOutcomeStore]int)
	}
	r.storeRefs[st]++
	r.storeMu.Unlock()
}

func (r *SubAgentJobs) releaseStoreRef(st *SubAgentOutcomeStore) {
	if r == nil || st == nil {
		return
	}
	r.storeMu.Lock()
	if n := r.storeRefs[st]; n <= 1 {
		delete(r.storeRefs, st)
	} else {
		r.storeRefs[st] = n - 1
	}
	r.storeMu.Unlock()
}

// recordOutcome durably enqueues an outcome in its origin session store and
// indexes it in memory. Store I/O runs outside the registry mutex.
func (r *SubAgentJobs) recordOutcome(ctx context.Context, o *SubAgentOutcome) {
	if r == nil || o == nil {
		return
	}
	o = normalizeOutcome(o)
	store := r.storeForSessionRef(o.ParentSessionID)
	defer r.releaseStoreRef(store)
	if _, err := store.PutPending(o); err != nil {
		logging.Resolve(ctx).With("component", "subagent.outcomes").Warn("outcome persist failed; using in-memory fallback", "outcome_id", o.OutcomeID, "session_id", o.ParentSessionID, "error", err)
		// The durable write failed (quota/disk/permission). Keep the outcome in a
		// memory-only store so follow-up/idle/task_output delivery still works;
		// Durable=false and PersistError on the outcome make the loss of crash
		// durability explicit.
		mem := newMemoryOutcomeStore(o.ParentSessionID, err)
		o.Durable = false
		o.PersistError = err.Error()
		mem.mu.Lock()
		mem.memory[o.OutcomeID] = o
		mem.mu.Unlock()
		store = mem
	}
	r.mu.Lock()
	if r.outcomes == nil {
		r.outcomes = make(map[string]*subAgentOutcomeState)
	}
	st := r.outcomes[o.OutcomeID]
	if st == nil {
		st = &subAgentOutcomeState{OutcomeID: o.OutcomeID, SessionID: o.ParentSessionID}
		r.outcomes[o.OutcomeID] = st
	}
	st.SessionID = o.ParentSessionID
	st.Store = store
	st.JobID = o.JobID
	if st.State == "" {
		st.State = "pending"
	}
	if !store.Durable() {
		// Memory-only stores still track state; durable=false is explicit.
		st.State = "pending"
	}
	r.mu.Unlock()
}

// ReserveOutcomes acquires leases for one or more outcomes, used before a sync
// tool result or task_output result is returned. If any lease fails, leases
// already acquired in this call are released.
func (r *SubAgentJobs) ReserveOutcomes(ids []string, ownerRunID, toolCallID string) ([]DeliveryLease, error) {
	if r == nil {
		return nil, nil
	}
	var leases []DeliveryLease
	for _, id := range ids {
		if id == "" {
			continue
		}
		r.mu.Lock()
		st := r.outcomes[id]
		if st == nil {
			r.mu.Unlock()
			r.releaseLeases(leases)
			return nil, errors.New("subagent outcome: unknown outcome " + id)
		}
		if st.State == "delivered" || st.State == "persist_failed" {
			r.mu.Unlock()
			continue
		}
		if st.Suppressed || st.State == "reserved" || st.State == "appended" || st.State == "persisting" || (st.State == "") {
			r.mu.Unlock()
			if st.Suppressed || st.State == "" {
				r.releaseLeases(leases)
				return nil, fmt.Errorf("%w: %s suppression/invalid state", ErrOutcomeLeaseHeld, id)
			}
			r.releaseLeases(leases)
			return nil, fmt.Errorf("%w: %s", ErrOutcomeLeaseHeld, id)
		}
		store := st.Store
		sessionID := st.SessionID
		r.mu.Unlock()
		if store == nil {
			store = r.storeForSession(sessionID)
		}
		lease, err := store.Reserve(id, ownerRunID, toolCallID)
		if err != nil {
			r.releaseLeases(leases)
			return nil, err
		}
		r.mu.Lock()
		st = r.outcomes[id]
		if st == nil {
			r.mu.Unlock()
			_ = store.Release(lease)
			r.releaseLeases(leases)
			return nil, errors.New("subagent outcome: outcome disappeared " + id)
		}
		if st.State == "delivered" || st.State == "persist_failed" || st.Suppressed {
			r.mu.Unlock()
			if lease.LeaseToken != "" {
				_ = store.Release(lease)
			}
			continue
		}
		if st.State == "reserved" || st.State == "appended" || st.State == "persisting" {
			r.mu.Unlock()
			if lease.LeaseToken != "" {
				_ = store.Release(lease)
			}
			r.releaseLeases(leases)
			return nil, fmt.Errorf("%w: %s", ErrOutcomeLeaseHeld, id)
		}
		st.State = "reserved"
		st.LeaseToken = lease.LeaseToken
		st.OwnerRunID = ownerRunID
		st.ToolCallID = toolCallID
		r.mu.Unlock()
		if lease.LeaseToken != "" {
			leases = append(leases, lease)
		}
	}
	if len(leases) > 0 && toolCallID != "" {
		r.mu.Lock()
		if r.toolLedger == nil {
			r.toolLedger = make(map[string]*toolOutcomeReservation)
		}
		led := r.toolLedger[toolCallID]
		if led == nil {
			led = &toolOutcomeReservation{CallID: toolCallID}
			r.toolLedger[toolCallID] = led
		}
		led.Leases = append(led.Leases, leases...)
		r.mu.Unlock()
	}
	return leases, nil
}

func (r *SubAgentJobs) releaseLeases(leases []DeliveryLease) {
	for _, l := range leases {
		r.mu.Lock()
		st := r.outcomes[l.OutcomeID]
		var store *SubAgentOutcomeStore
		if st != nil {
			store = st.Store
			if st.State == "reserved" && st.LeaseToken == l.LeaseToken {
				st.State = "pending"
				st.LeaseToken = ""
			}
		}
		r.mu.Unlock()
		if store != nil {
			_ = store.Release(l)
		}
	}
}

func (r *SubAgentJobs) commitOutcomeLeases(leases []DeliveryLease) {
	if r == nil || len(leases) == 0 {
		return
	}
	byStore := map[*SubAgentOutcomeStore][]DeliveryLease{}
	for _, l := range leases {
		r.mu.Lock()
		st := r.outcomes[l.OutcomeID]
		var store *SubAgentOutcomeStore
		if st != nil {
			store = st.Store
		}
		r.mu.Unlock()
		if store != nil {
			byStore[store] = append(byStore[store], l)
		}
	}
	for store, ls := range byStore {
		ids := make([]string, 0, len(ls))
		for _, l := range ls {
			ids = append(ids, l.OutcomeID)
		}
		_ = store.Commit(ids)
		r.mu.Lock()
		for _, l := range ls {
			if st := r.outcomes[l.OutcomeID]; st != nil {
				st.State = "delivered"
				st.LeaseToken = ""
				st.Suppressed = false
			}
		}
		r.mu.Unlock()
	}
}

func (r *SubAgentJobs) markOutcomesAppended(leases []DeliveryLease) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, l := range leases {
		if st := r.outcomes[l.OutcomeID]; st != nil && st.State == "reserved" {
			if l.LeaseToken == "" || st.LeaseToken == "" || st.LeaseToken == l.LeaseToken {
				st.State = "appended"
			}
		}
	}
}

func (r *SubAgentJobs) ackMemoryOutcomes(leases []DeliveryLease) {
	if r == nil {
		return
	}
	var mem []DeliveryLease
	for _, l := range leases {
		r.mu.Lock()
		st := r.outcomes[l.OutcomeID]
		if st != nil && st.Store != nil && !st.Store.Durable() {
			mem = append(mem, l)
		}
		r.mu.Unlock()
	}
	r.commitOutcomeLeases(mem)
}

func (r *SubAgentJobs) releaseUnappended(leases []DeliveryLease, appended bool) {
	if appended {
		// Appended leases are owned by the driver's persistence callbacks; only
		// memory-only deliveries were already acked.
		return
	}
	r.releaseLeases(leases)
}

// OnToolResultsAppended is the loop callback after tool result messages join
// the context. It marks the out-of-band ledger's leases appended.
func (r *SubAgentJobs) OnToolResultsAppended(ctx context.Context, results []agentcore.ToolResultMessage) {
	if r == nil {
		return
	}
	var appended []DeliveryLease
	var release []DeliveryLease
	r.mu.Lock()
	for _, res := range results {
		led := r.toolLedger[res.ToolCallID]
		if led == nil {
			continue
		}
		ids := make(map[string]bool, len(res.OutcomeIDs))
		for _, id := range res.OutcomeIDs {
			ids[id] = true
		}
		matched := 0
		for _, l := range led.Leases {
			if ids[l.OutcomeID] {
				matched++
				if st := r.outcomes[l.OutcomeID]; st != nil && st.State == "reserved" {
					st.State = "appended"
					appended = append(appended, l)
				}
			} else {
				// A partial result leaves unmatched reservations without an
				// append/commit path; release them explicitly instead of losing
				// them when the ledger entry is removed.
				release = append(release, l)
			}
		}
		if matched != len(led.Leases) {
			logging.Resolve(ctx).With("component", "subagent.outcomes").Warn("tool result matched only part of reserved outcomes", "tool_call_id", res.ToolCallID, "matched", matched, "reserved", len(led.Leases))
		}
		led.Appended = true
		delete(r.toolLedger, res.ToolCallID)
	}
	r.mu.Unlock()
	if len(release) > 0 {
		r.releaseLeases(release)
	}
	if len(appended) > 0 {
		r.ackMemoryOutcomes(appended)
	}
}

// OnToolResultsDiscarded is the loop callback when tool results never reach the
// context (emit error/abort/panic). Leases still reserved are released.
func (r *SubAgentJobs) OnToolResultsDiscarded(ctx context.Context, results []agentcore.ToolResultMessage) {
	if r == nil {
		return
	}
	var release []DeliveryLease
	r.mu.Lock()
	for _, res := range results {
		led := r.toolLedger[res.ToolCallID]
		if led == nil {
			continue
		}
		for _, l := range led.Leases {
			if st := r.outcomes[l.OutcomeID]; st != nil && st.State == "reserved" {
				release = append(release, l)
			}
		}
		delete(r.toolLedger, res.ToolCallID)
	}
	r.mu.Unlock()
	r.releaseLeases(release)
}

// OnLoopExit is the runtime loop exit callback: release any tool result leases
// that were reserved but never appended. Appended leases remain owned by the
// driver's persistence callbacks.
func (r *SubAgentJobs) OnLoopExit(ctx context.Context) {
	if r == nil {
		return
	}
	var release []DeliveryLease
	r.mu.Lock()
	for callID, led := range r.toolLedger {
		if led.Appended {
			continue
		}
		for _, l := range led.Leases {
			if st := r.outcomes[l.OutcomeID]; st != nil && st.State == "reserved" {
				release = append(release, l)
			}
		}
		delete(r.toolLedger, callID)
	}
	r.mu.Unlock()
	r.releaseLeases(release)
}

// OnMessagesPersisted is the driver callback after a successful session save.
// Every OutcomeID present in the persisted messages is durably committed, even
// if its lease token was invalidated by an intermediate failed save.
func (r *SubAgentJobs) OnMessagesPersisted(ctx context.Context, msgs []agentcore.AgentMessage) {
	if r == nil {
		return
	}
	ids := collectOutcomeIDs(msgs)
	if len(ids) == 0 {
		return
	}
	byStore := map[*SubAgentOutcomeStore][]string{}
	r.mu.Lock()
	for _, id := range ids {
		st := r.outcomes[id]
		if st == nil || st.State == "delivered" {
			continue
		}
		store := st.Store
		if store == nil {
			continue
		}
		byStore[store] = append(byStore[store], id)
	}
	r.mu.Unlock()
	for store, list := range byStore {
		if err := store.Commit(list); err != nil {
			logging.Resolve(ctx).With("component", "subagent.outcomes").Error("outcome commit failed", "outcome_ids", list, "error", err)
			var releases []DeliveryLease
			r.mu.Lock()
			for _, id := range list {
				if st := r.outcomes[id]; st != nil && st.State != "delivered" {
					if st.LeaseToken != "" {
						releases = append(releases, DeliveryLease{OutcomeID: id, LeaseToken: st.LeaseToken, OriginSessionID: st.SessionID})
					}
					st.State = "persist_failed"
					st.Suppressed = true
					st.LeaseToken = ""
				}
			}
			r.mu.Unlock()
			for _, l := range releases {
				_ = store.Release(l)
			}
			continue
		}
		r.mu.Lock()
		for _, id := range list {
			st := r.outcomes[id]
			if st != nil {
				st.State = "delivered"
				st.LeaseToken = ""
				st.Suppressed = false
			}
			if st != nil && st.JobID != "" {
				if job := r.jobs[st.JobID]; job != nil {
					job.mu.Lock()
					job.delivered = true
					job.mu.Unlock()
				}
			}
		}
		r.mu.Unlock()
	}
}

// OnMessagesPersistenceFailed is the driver callback after a failed session
// save. Appended outcomes become persist_failed (in-memory suppression keeps
// the current process from re-injecting them while durable pending remains);
// never-appended reservations are released back to pending.
func (r *SubAgentJobs) OnMessagesPersistenceFailed(ctx context.Context, msgs []agentcore.AgentMessage, err error) {
	if r == nil {
		return
	}
	ids := collectOutcomeIDs(msgs)
	if len(ids) == 0 {
		return
	}
	var release []DeliveryLease
	r.mu.Lock()
	for _, id := range ids {
		st := r.outcomes[id]
		if st == nil || st.State == "delivered" {
			continue
		}
		switch st.State {
		case "appended", "persisting":
			st.State = "persist_failed"
			st.Suppressed = true
			if st.LeaseToken != "" {
				release = append(release, DeliveryLease{OutcomeID: st.OutcomeID, LeaseToken: st.LeaseToken, OriginSessionID: st.SessionID})
				st.LeaseToken = ""
			}
		case "reserved":
			release = append(release, DeliveryLease{OutcomeID: st.OutcomeID, LeaseToken: st.LeaseToken, OriginSessionID: st.SessionID})
			st.State = "pending"
			st.LeaseToken = ""
		}
	}
	r.mu.Unlock()
	for _, l := range release {
		if st := r.outcomeState(l.OutcomeID); st != nil && st.Store != nil {
			_ = st.Store.Release(l)
		}
	}
	if err != nil {
		logging.Resolve(ctx).With("component", "subagent.outcomes").Warn("outcomes not persisted", "outcome_ids", ids, "error", err)
	}
}

func (r *SubAgentJobs) outcomeState(id string) *subAgentOutcomeState {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.outcomes[id]
}

func (r *SubAgentJobs) jobsByOutcomeLocked(id string) *subAgentJob {
	for _, j := range r.jobs {
		j.mu.Lock()
		match := j.outcome != nil && j.outcome.OutcomeID == id
		j.mu.Unlock()
		if match {
			return j
		}
	}
	return nil
}

// hasDurableLease reports whether any lease in the batch belongs to a durable
// store. Legacy callers must not auto-commit those deliveries.
func (r *SubAgentJobs) hasDurableLease(leases []DeliveryLease) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, l := range leases {
		if st := r.outcomes[l.OutcomeID]; st != nil && st.Store != nil && st.Store.Durable() {
			return true
		}
	}
	return false
}

// ReserveFollowUpMessagesNow is the non-blocking durable follow-up reserve used
// by idle watchers. It returns a DeliveryBatch with one lease per completed
// outcome, or nil when nothing is currently deliverable.
func (r *SubAgentJobs) ReserveFollowUpMessagesNow(ctx context.Context, _ *agentcore.AgentContext) *DeliveryBatch {
	if r == nil {
		return nil
	}
	r.recoverForContext(ctx)
	msgs, ids := r.reserveCompleted(ctx)
	if len(msgs) == 0 {
		return nil
	}
	leases, err := r.ReserveOutcomes(ids, subAgentRunIDFromContext(ctx), "")
	if err != nil {
		logging.Resolve(ctx).With("component", "subagent.delivery").Warn("reserve follow-up outcomes failed", "outcome_ids", ids, "error", err)
		return nil
	}
	leased := make(map[string]bool, len(leases))
	for _, l := range leases {
		if l.LeaseToken != "" {
			leased[l.OutcomeID] = true
		}
	}
	// Only messages whose outcome actually received a lease may enter the
	// batch. A concurrent consumer may have delivered/persisted an outcome
	// between reserveCompleted and ReserveOutcomes; never re-inject it.
	var keptMsgs []agentcore.AgentMessage
	var keptLeases []DeliveryLease
	seen := make(map[string]bool, len(leases))
	for i, id := range ids {
		if !leased[id] {
			continue
		}
		keptMsgs = append(keptMsgs, msgs[i])
		if !seen[id] {
			seen[id] = true
			for _, l := range leases {
				if l.OutcomeID == id && l.LeaseToken != "" {
					keptLeases = append(keptLeases, l)
				}
			}
		}
	}
	if len(keptMsgs) == 0 {
		r.releaseLeases(leases)
		return nil
	}
	// Release any lease that ended up without a message (should not happen).
	var unused []DeliveryLease
	for _, l := range leases {
		if !seen[l.OutcomeID] {
			unused = append(unused, l)
		}
	}
	if len(unused) > 0 {
		r.releaseLeases(unused)
	}
	return &DeliveryBatch{Messages: keptMsgs, Leases: keptLeases, jobs: r}
}

// ReserveFollowUpMessagesWait is the loop's durable follow-up seam: it delivers
// completed outcomes immediately and, while jobs from this foreground run are
// still active, waits for the next completion (or WithFollowUpWake/ctx cancel)
// before returning. It returns nil when there is nothing left to wait for.
func (r *SubAgentJobs) ReserveFollowUpMessagesWait(ctx context.Context, agentCtx *agentcore.AgentContext) *DeliveryBatch {
	if r == nil {
		return nil
	}
	for {
		if batch := r.ReserveFollowUpMessagesNow(ctx, agentCtx); batch != nil {
			return batch
		}
		scope := subAgentOwnerScopeFrom(ctx)
		if !r.pending(subAgentRunMarkerFrom(ctx), scope) {
			return nil
		}
		r.mu.Lock()
		changed := r.changed
		r.mu.Unlock()
		select {
		case <-changed:
		case <-followUpWakeFrom(ctx):
			return nil
		case <-ctx.Done():
			return nil
		}
	}
}

// reserveCompleted builds follow-up messages for completed jobs in ctx's
// session/owner scope. It does not mark jobs delivered: only a durable commit
// does.
func (r *SubAgentJobs) reserveCompleted(ctx context.Context) ([]agentcore.AgentMessage, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var msgs []agentcore.AgentMessage
	var ids []string
	for _, id := range r.order {
		job := r.jobs[id]
		if job == nil {
			continue
		}
		if !r.jobVisibleInContext(ctx, job) {
			continue
		}
		job.mu.Lock()
		if job.status == JobRunning || job.delivered || job.outcome == nil {
			job.mu.Unlock()
			continue
		}
		oid := job.outcome.OutcomeID
		st := r.outcomes[oid]
		if st == nil || st.State == "delivered" || st.State == "persist_failed" || st.State == "reserved" || st.State == "appended" || st.State == "persisting" || st.Suppressed {
			job.mu.Unlock()
			continue
		}
		msg := job.describeMessageLocked()
		job.mu.Unlock()
		msgs = append(msgs, msg)
		ids = append(ids, oid)
	}
	return msgs, ids
}

func subAgentRunIDFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(subAgentRunIDKey{}).(string); ok {
		return v
	}
	return ""
}

type subAgentRunIDKey struct{}

// truncateOutcomeError keeps error strings within the outcome bound.
func truncateOutcomeError(s string) string {
	return strings.TrimSpace(s)
}
