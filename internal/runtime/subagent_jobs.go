// This file implements async sub-agent jobs: a sub-agent dispatched with
// `mode: "async"` starts on its own goroutine, the tool call returns at once
// with a job id, and the child's report is delivered as a follow-up user turn when
// it finishes (RunConfig.GetFollowUpMessages). The model can also poll, or wait for
// one job or a whole batch, explicitly with the task_output tool.
//
// Lifetime: an async job belongs to the session registry, not the foreground
// answer that launched it. Esc/Ctrl+C cancels that answer without cancelling the
// child; explicit job cancellation and SubAgentJobs.Shutdown still stop it. A run
// waits only for jobs it started, while completed reports from older runs remain
// deliverable to the next run.
//
// Persistence is unchanged: an async child still writes its own session (parented
// to this conversation), and its report carries the session id so the parent can
// continue it later.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/logging"
	"github.com/roberChen/pigo/internal/redact"
)

// JobStatus is the lifecycle state of a background sub-agent job.
type JobStatus string

const (
	JobRunning JobStatus = "running"
	JobDone    JobStatus = "done"
	JobFailed  JobStatus = "failed"
)

// subAgentJob is one background sub-agent run.
type subAgentJob struct {
	id          string
	agent       string
	description string
	prompt      string
	runCtx      context.Context
	marker      *subAgentRunMarker
	startedAt   time.Time
	// ownerScope is the host/session registry scope that launched the job (from
	// the run context). It is nil when the caller carried none, in which case the
	// job is visible to every caller sharing this registry.
	ownerScope any
	// originSessionID/scopeKind/scopeToken record the immutable origin and scope
	// identity of the job (subagent delivery reliability §3.4.1/§3.10).
	originSessionID string
	scopeKind       string
	scopeToken      string

	mu        sync.Mutex
	status    JobStatus
	activity  string
	sessionID string
	result    string
	err       error
	outcome   *SubAgentOutcome
	delivered bool
	releaseFn func()

	done chan struct{}
}

// SubAgentJobs is the session-scoped registry of background sub-agent jobs. It
// is shared by every sub-agent tool plus the follow-up seam and survives reload.
type SubAgentJobs struct {
	mu      sync.Mutex
	seq     int
	jobs    map[string]*subAgentJob
	order   []string
	changed chan struct{} // closed and replaced on every state change (broadcast)
	base    context.Context
	stop    context.CancelFunc

	// live holds the inspector view of every running child, sync or async. It is
	// keyed by the id the child's progress events use (the parent call id for a
	// sync child, the job id for a background child). The digest is owned by the
	// child's drain goroutine; a UI snapshots it on its own frame clock, so the
	// child never pays for per-delta copies or wire events.
	live      map[string]*liveChild
	liveOrder []string
	runs      map[string]*SubAgentRunInfo
	runOrder  []string

	// Full transcript state is separate from background job lifecycle. Instance
	// spools belong to watchChild instances, never to a viewer or its pin.
	instanceSeq     uint64
	snapSeq         uint64
	pins            map[string]pinRecord
	pinSeqSeen      map[string]pinSeen
	releasedAt      map[string]releasedMark
	retired         map[string]*retiredChild
	retiredOrder    []string
	snapshots       map[string]*pinnedSnapshot
	snapOrder       []string
	spools          map[uint64]*transcriptSpool
	spoolIndex      map[spoolKey]*spoolRef
	transcriptSlots chan struct{}

	// Test seams and bounded registry-wide spool configuration. Zero values use
	// the production defaults. All fields below except the atomically readable
	// probes are protected by mu.
	now                 func() time.Time
	spoolRoot           string
	spoolDir            string
	spoolBytes          int64
	spoolQuota          int64
	spoolReserve        int64
	childBudget         int
	aggregateBudget     int
	activeBlockCap      int
	spoolDirLock        *spoolFileLock
	spoolClosed         bool
	spoolRemoveAll      func(string) error
	pendingSpoolRemoves map[string]struct{}
	pendingCompactions  map[uint64]struct{}
	spoolReads          atomic.Int64
	spoolWrites         atomic.Int64

	// Outcome-store bookkeeping for the delivery transaction API
	// (subagent_delivery_tx.go). storeMu guards only the store map/dir; store I/O
	// runs under the store's own lock.
	storeMu       sync.Mutex
	storeDir      string
	stores        map[string]*SubAgentOutcomeStore
	retiredStores []*SubAgentOutcomeStore
	storeRefs     map[*SubAgentOutcomeStore]int
	activeCalls   map[string]bool
	outcomes      map[string]*subAgentOutcomeState
	toolLedger    map[string]*toolOutcomeReservation
	recovered     map[string]bool
	recovering    map[string]chan struct{}
	recoveryGen   uint64
	closed        bool
}

// liveChild is one running child's inspector metadata.
type liveChild struct {
	id        string
	agent     string
	desc      string
	started   time.Time
	activity  string
	mode      string
	isolation string
	state     string
	digest    *subAgentDigest
}

// SubAgentRunInfo is the live visibility record for one dispatched sub-agent,
// including sync and process runs that do not have a background job row.
type SubAgentRunInfo struct {
	ID          string
	Agent       string
	Description string
	Mode        string
	Isolation   string
	State       string
	Activity    string
	StartedAt   time.Time
}

// ErrSubAgentRunConflict reports a duplicate active RunID registration.
var ErrSubAgentRunConflict = errors.New("subagent: active run id already exists")

// SubAgentRunHandle updates and removes one live run registration.
type SubAgentRunHandle struct {
	jobs     *SubAgentJobs
	id       string
	once     sync.Once
	conflict error
}

// Err reports why this handle could not register (currently only a duplicate
// active RunID). A nil result means the handle owns the registration.
func (h *SubAgentRunHandle) Err() error {
	if h == nil {
		return nil
	}
	return h.conflict
}

// BeginRun registers an active sub-agent before it can block on a semaphore or
// start its child session. It makes foreground sync/process runs visible to
// /jobs, the status bar and LiveSnapshot from dispatch until settlement.
func (r *SubAgentJobs) BeginRun(info SubAgentRunInfo) *SubAgentRunHandle {
	h := &SubAgentRunHandle{jobs: r, id: info.ID}
	if r == nil || info.ID == "" {
		return h
	}
	info.ID = agentcore.CanonicalSubAgentID(info.ID)
	h.id = info.ID
	if info.StartedAt.IsZero() {
		info.StartedAt = time.Now()
	}
	if info.State == "" {
		info.State = "starting"
	}
	if info.Activity == "" {
		info.Activity = "Starting"
	}
	r.mu.Lock()
	r.ensureRunMapsLocked()
	if _, exists := r.runs[info.ID]; exists {
		h.conflict = fmt.Errorf("%w: %s", ErrSubAgentRunConflict, info.ID)
		r.mu.Unlock()
		return h
	}
	cp := info
	r.runs[info.ID] = &cp
	foundRun := false
	for _, id := range r.runOrder {
		if id == info.ID {
			foundRun = true
			break
		}
	}
	if !foundRun {
		r.runOrder = append(r.runOrder, info.ID)
	}
	if c := r.live[info.ID]; c != nil {
		if c.agent == "" {
			c.agent = info.Agent
		}
		if info.Mode != "" {
			c.mode = info.Mode
		}
		if info.Isolation != "" {
			c.isolation = info.Isolation
		}
		if info.State != "" {
			c.state = info.State
		}
		if info.Description != "" {
			c.desc = transcriptMeta(info.Description)
		}
	} else {
		r.live[info.ID] = &liveChild{
			id: info.ID, agent: info.Agent, desc: transcriptMeta(info.Description), started: info.StartedAt,
			activity: info.Activity, mode: info.Mode, isolation: info.Isolation, state: info.State,
		}
		r.liveOrder = append(r.liveOrder, info.ID)
	}
	r.mu.Unlock()
	return h
}

func (r *SubAgentJobs) ensureRunMapsLocked() {
	if r.runs == nil {
		r.runs = make(map[string]*SubAgentRunInfo)
	}
}

// SetState updates the lifecycle state shown for an active run.
func (h *SubAgentRunHandle) SetState(state string) {
	if h == nil || h.jobs == nil || state == "" || h.conflict != nil {
		return
	}
	h.jobs.mu.Lock()
	if info := h.jobs.runs[h.id]; info != nil {
		info.State = state
	}
	if c := h.jobs.live[h.id]; c != nil {
		c.state = state
	}
	h.jobs.mu.Unlock()
}

// SetActivity updates the activity string for an active run.
func (h *SubAgentRunHandle) SetActivity(activity string) {
	if h == nil || h.jobs == nil || activity == "" || h.conflict != nil {
		return
	}
	activity = transcriptMeta(activity)
	h.jobs.mu.Lock()
	if info := h.jobs.runs[h.id]; info != nil {
		info.Activity = activity
	}
	if c := h.jobs.live[h.id]; c != nil {
		c.activity = activity
		h.jobs.mu.Unlock()
		return
	}
	h.jobs.mu.Unlock()
}

// Finish removes a live run registration exactly once.
func (h *SubAgentRunHandle) Finish(state string) {
	if h == nil || h.jobs == nil || h.conflict != nil {
		return
	}
	h.once.Do(func() {
		h.jobs.mu.Lock()
		delete(h.jobs.runs, h.id)
		for i, id := range h.jobs.runOrder {
			if id == h.id {
				h.jobs.runOrder = append(h.jobs.runOrder[:i], h.jobs.runOrder[i+1:]...)
				break
			}
		}
		if c := h.jobs.live[h.id]; c != nil && c.digest == nil {
			delete(h.jobs.live, h.id)
			for i, id := range h.jobs.liveOrder {
				if id == h.id {
					h.jobs.liveOrder = append(h.jobs.liveOrder[:i], h.jobs.liveOrder[i+1:]...)
					break
				}
			}
		}
		h.jobs.mu.Unlock()
	})
}

// ActiveRuns returns a snapshot of all live foreground/background runs.
func (r *SubAgentJobs) ActiveRuns() []SubAgentRunInfo {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]SubAgentRunInfo, 0, len(r.runOrder))
	for _, id := range r.runOrder {
		if info := r.runs[id]; info != nil {
			out = append(out, *info)
		}
	}
	return out
}

// NewSubAgentJobs returns an empty session-scoped registry.
func NewSubAgentJobs() *SubAgentJobs {
	base, stop := context.WithCancel(context.Background())
	return &SubAgentJobs{
		jobs: make(map[string]*subAgentJob), live: make(map[string]*liveChild),
		runs:     make(map[string]*SubAgentRunInfo),
		outcomes: make(map[string]*subAgentOutcomeState), toolLedger: make(map[string]*toolOutcomeReservation),
		changed: make(chan struct{}), base: base, stop: stop,
		pins: make(map[string]pinRecord), pinSeqSeen: make(map[string]pinSeen),
		releasedAt: make(map[string]releasedMark), retired: make(map[string]*retiredChild),
		snapshots: make(map[string]*pinnedSnapshot), spools: make(map[uint64]*transcriptSpool),
		spoolIndex:      make(map[spoolKey]*spoolRef),
		transcriptSlots: make(chan struct{}, agentcore.SubAgentTranscriptSlots),
	}
}

// Shutdown cancels every background job belonging to this session. It is a
// terminal operation: reload reuses the registry and must not call it.
func (r *SubAgentJobs) Shutdown() {
	if r != nil && r.stop != nil {
		r.stop()
	}
}

// Close releases every durable outcome store owned by this registry. It is
// called at host/session shutdown after jobs have settled.
func (r *SubAgentJobs) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	r.storeMu.Lock()
	stores := r.stores
	retired := r.retiredStores
	r.stores = nil
	r.retiredStores = nil
	r.recovered = nil
	r.recovering = nil
	r.storeMu.Unlock()
	for _, s := range stores {
		_ = s.Close()
	}
	for _, s := range retired {
		_ = s.Close()
	}
}

// reserveToolCall reserves a parent tool-call ID for an async dispatch. It is
// released when the child settles, so the same ID can be reused after finish
// but a duplicate active call is rejected before another child/job starts.
func (r *SubAgentJobs) reserveToolCall(id string) (func(), error) {
	if r == nil || id == "" {
		return func() {}, nil
	}
	id = agentcore.CanonicalSubAgentID(id)
	r.mu.Lock()
	if r.activeCalls == nil {
		r.activeCalls = make(map[string]bool)
	}
	if r.activeCalls[id] {
		r.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrSubAgentRunConflict, id)
	}
	r.activeCalls[id] = true
	r.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			delete(r.activeCalls, id)
			r.mu.Unlock()
		})
	}, nil
}

// CloseIdleStoresExcept releases durable stores for sessions other than keep
// that have no running background jobs. /new and /resume switch sessions in the
// same host; without this each switch would retain an owner lock until Close.
// SessionStoreDir returns the configured session/outcome store root.
func (r *SubAgentJobs) SessionStoreDir() string { return r.outcomeStoreDir() }

func (r *SubAgentJobs) CloseIdleStoresExcept(keep string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	active := make(map[string]bool)
	nonDelivered := make(map[string]bool)
	for _, j := range r.jobs {
		j.mu.Lock()
		running := j.status == JobRunning
		orig := j.originSessionID
		j.mu.Unlock()
		if running && orig != "" {
			active[orig] = true
		}
	}
	for _, st := range r.outcomes {
		if st == nil || st.SessionID == "" {
			continue
		}
		// Switching contexts discards in-memory persistence suppression so a
		// later resume can re-offer the durable pending outcome.
		if st.SessionID != keep && (st.State == "persist_failed" || st.Suppressed) {
			st.State = "pending"
			st.Suppressed = false
			st.LeaseToken = ""
		}
		if st.State != "delivered" {
			nonDelivered[st.SessionID] = true
		}
	}
	for _, st := range r.outcomes {
		if st != nil && st.SessionID != keep && st.State == "pending" && !st.Suppressed {
			nonDelivered[st.SessionID] = true
		}
	}
	r.mu.Unlock()
	r.storeMu.Lock()
	for sid := range r.recovered {
		if sid != keep {
			delete(r.recovered, sid)
		}
	}
	// Snapshot outcome store references while holding the lock order
	// storeMu -> r.mu; recordOutcome publishes state before releasing its ref.
	r.mu.Lock()
	referencedStores := make(map[*SubAgentOutcomeStore]bool)
	for _, st := range r.outcomes {
		if st != nil && st.Store != nil && st.State != "delivered" {
			referencedStores[st.Store] = true
		}
	}
	r.mu.Unlock()
	var closeList []*SubAgentOutcomeStore
	for sid, st := range r.stores {
		if st == nil || sid == keep || active[sid] || nonDelivered[sid] || referencedStores[st] {
			continue
		}
		closeList = append(closeList, st)
		delete(r.stores, sid)
	}
	if len(r.retiredStores) > 0 {
		kept := r.retiredStores[:0]
		for _, st := range r.retiredStores {
			if st == nil {
				continue
			}
			if referencedStores[st] || r.storeRefs[st] > 0 {
				kept = append(kept, st)
				continue
			}
			closeList = append(closeList, st)
		}
		r.retiredStores = kept
	}
	r.storeMu.Unlock()
	for _, st := range closeList {
		_ = st.Close()
	}
}

// ShutdownAndWait cancels every background job belonging to this session and
// then waits for the children already registered to settle, or until ctx is
// done. It is the bounded counterpart of Shutdown: a caller that is tearing the
// session down (the host's close protocol) needs to know whether the children
// actually exited rather than just that they were signalled, and needs a way out
// when one of them refuses to.
//
// The set of jobs is snapshotted before waiting, so a child launched after the
// call is not part of this barrier — the same rule task_output's batch wait
// follows. An expired ctx returns an error wrapping ctx.Err(); the jobs keep
// running and a later call waits for them again. A nil registry is a no-op and
// a nil ctx behaves like context.Background, so a session with no sub-agent
// tools can call it unconditionally at a shutdown site with no budget.
func (r *SubAgentJobs) ShutdownAndWait(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	r.Shutdown()
	r.mu.Lock()
	r.ensureTranscriptMapsLocked()
	jobs := make([]*subAgentJob, 0, len(r.order))
	for _, id := range r.order {
		if job, ok := r.jobs[id]; ok {
			jobs = append(jobs, job)
		}
	}
	r.mu.Unlock()
	if len(jobs) == 0 {
		// Sync children never register in r.jobs, but they still create an
		// instance spool when they retire. ShutdownTranscript is idempotent and
		// independent of job cancellation, so the no-async-job path must not
		// leak the spool directory and its sibling lock.
		r.ShutdownTranscript()
		return nil
	}
	if !r.waitJobs(ctx, jobs) {
		return fmt.Errorf("runtime: sub-agent jobs did not settle before shutdown: %w", ctx.Err())
	}
	r.ShutdownTranscript()
	return nil
}

// detach keeps session/progress values but removes the foreground run's cancel
// signal. The returned cleanup only unlinks the registry shutdown hook; normal
// job completion must not mark its context cancelled or its report would be
// mistaken for an explicitly cancelled job and suppressed.
func (r *SubAgentJobs) detach(ctx context.Context) (context.Context, func()) {
	jobCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	if r.base == nil {
		return jobCtx, cancel
	}
	unlink := context.AfterFunc(r.base, cancel)
	return jobCtx, func() { unlink() }
}

// subAgentRunMarker identifies the foreground run that launched a job. Keep a
// non-zero size: Go permits pointers to distinct zero-sized variables to compare
// equal, which would make unrelated runs share a marker.
type subAgentRunMarker struct{ _ byte }
type subAgentRunMarkerKey struct{}

func withSubAgentRunMarker(ctx context.Context) context.Context {
	return context.WithValue(ctx, subAgentRunMarkerKey{}, &subAgentRunMarker{})
}

func subAgentRunMarkerFrom(ctx context.Context) *subAgentRunMarker {
	marker, _ := ctx.Value(subAgentRunMarkerKey{}).(*subAgentRunMarker)
	return marker
}

// subAgentOwnerScopeKey carries an opaque owner identity (for the host: the
// session owner) on the run context. A job launched from a scoped context
// records it, and follow-up delivery only hands its report back to a caller
// carrying the same scope. An unscoped caller (a direct test) stays unscoped.
type subAgentOwnerScopeKey struct{}

// WithSubAgentOwnerScope tags ctx with an opaque owner scope that background
// sub-agent jobs launched beneath it remember. Reports from those jobs are
// delivered only to follow-up calls carrying the same scope, so two hosts that
// happened to share one job registry never see each other's reports. The host
// keeps one scope per host instance, so a /new or /resume on the same host still
// receives its surviving background jobs' reports.
func WithSubAgentOwnerScope(ctx context.Context, scope any) context.Context {
	if scope == nil {
		return ctx
	}
	return context.WithValue(ctx, subAgentOwnerScopeKey{}, scope)
}

func subAgentOwnerScopeFrom(ctx context.Context) any {
	return ctx.Value(subAgentOwnerScopeKey{})
}

// followUpWakeKey carries an optional channel to wake a foreground run parked in
// SubAgentJobs.FollowUpMessages waiting for a background job. The host uses it so
// queued human input is delivered instead of waiting behind a long-running child.
type followUpWakeKey struct{}

// WithFollowUpWake makes SubAgentJobs.FollowUpMessages stop waiting for the next
// background completion when wake is closed, returning nil so the caller can
// check its own input and deliver it first. A nil wake leaves ctx unchanged.
// The caller must capture wake before it checks whether it has pending input:
// that ordering is what makes an enqueue racing with the check impossible to
// miss (the enqueue closes the captured channel).
func WithFollowUpWake(ctx context.Context, wake <-chan struct{}) context.Context {
	if wake == nil {
		return ctx
	}
	return context.WithValue(ctx, followUpWakeKey{}, wake)
}

func followUpWakeFrom(ctx context.Context) <-chan struct{} {
	wake, _ := ctx.Value(followUpWakeKey{}).(<-chan struct{})
	return wake
}

// Start launches run on its own goroutine and returns the job handle. Callers
// choose the lifetime through ctx; startBackground passes a detached context.
// run receives the job id and returns its report, session id and error.
func (r *SubAgentJobs) Start(agent, description, prompt string, ctx context.Context, run func(ctx context.Context, jobID string) (text, sessionID string, err error), release ...func()) *subAgentJob {
	r.mu.Lock()
	r.seq++
	var releaseFn func()
	if len(release) > 0 {
		releaseFn = release[0]
	}
	job := &subAgentJob{
		id:              fmt.Sprintf("job-%d", r.seq),
		agent:           agent,
		description:     strings.TrimSpace(description),
		prompt:          prompt,
		runCtx:          ctx,
		marker:          subAgentRunMarkerFrom(ctx),
		startedAt:       time.Now(),
		ownerScope:      subAgentOwnerScopeFrom(ctx),
		originSessionID: agentcore.SessionIDFromContext(ctx),
		releaseFn:       releaseFn,
		status:          JobRunning,
		activity:        "Starting",
		done:            make(chan struct{}),
	}
	job.scopeKind, job.scopeToken = subAgentScopeFromContext(ctx)
	r.jobs[job.id] = job
	r.order = append(r.order, job.id)
	r.broadcastLocked()
	r.mu.Unlock()
	logging.Resolve(ctx).With("component", "subagent.jobs").Info("subagent job start", "job_id", job.id, "agent", agent, "description", job.description)

	go func() {
		text, sessionID, err := run(ctx, job.id)
		r.finish(job, text, sessionID, err)
	}()
	return job
}

// finish records a job's terminal outcome, durably enqueues it in the origin
// session store, and wakes anyone waiting on the registry. Store I/O runs
// outside job.mu and the registry mutex.
func (r *SubAgentJobs) finish(job *subAgentJob, text, sessionID string, err error) {
	outcome := buildJobOutcome(job, text, sessionID, err)
	r.recordOutcome(job.runCtx, outcome)
	job.mu.Lock()
	job.result = text
	job.sessionID = sessionID
	job.err = err
	job.outcome = outcome
	if err != nil {
		job.status = JobFailed
	} else {
		job.status = JobDone
	}
	status := string(job.status)
	job.mu.Unlock()
	logging.Resolve(job.runCtx).With("component", "subagent.jobs", "job_id", job.id, "agent", job.agent, "child_session_id", sessionID, "outcome_id", outcome.OutcomeID).Info("subagent job finish", "status", status, "duration_ms", time.Since(job.startedAt).Milliseconds(), "error", err)
	// Retire the live row only after the job is terminal and visible as settled,
	// and before signalling waiters: SubAgentsSnapshot becoming empty is then a
	// safe "report deliverable" signal and the spool freeze cannot race a
	// completed waiter's temp-dir cleanup.
	r.unwatchChild(job.id)
	r.mu.Lock()
	r.broadcastLocked()
	r.mu.Unlock()
	// Keep the parent tool-call reservation active until finish has published the
	// terminal outcome/status; release just before done so sequential reuse after
	// job.done is allowed.
	if job.releaseFn != nil {
		job.releaseFn()
	}
	close(job.done)
}

// broadcastLocked closes the current change channel and installs a fresh one, the
// usual broadcast idiom. Callers hold r.mu.
func (r *SubAgentJobs) broadcastLocked() {
	close(r.changed)
	r.changed = make(chan struct{})
}

// Get returns a job by id.
func (r *SubAgentJobs) Get(id string) (*subAgentJob, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	job, ok := r.jobs[id]
	return job, ok
}

// List returns the jobs in start order.
func (r *SubAgentJobs) List() []*subAgentJob {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*subAgentJob, 0, len(r.order))
	for _, id := range r.order {
		if job, ok := r.jobs[id]; ok {
			out = append(out, job)
		}
	}
	return out
}

// SubAgentJobsFromTools returns the registry a tool set's sub-agent tools share, or
// nil when the set has none. Drivers use it to wire the follow-up seam without
// threading the registry through their own options.
func SubAgentJobsFromTools(tools []agentcore.AgentTool) *SubAgentJobs {
	for _, tool := range tools {
		if st, ok := tool.(*SubAgentTool); ok && st.spec.Jobs != nil {
			return st.spec.Jobs
		}
	}
	return nil
}

// ID returns the job's id.
func (j *subAgentJob) ID() string { return j.id }

// StartedAt returns when the job was launched.
func (j *subAgentJob) StartedAt() time.Time { return j.startedAt }

// Agent returns the agent name ("task" for the generic sub-agent).
func (j *subAgentJob) Agent() string { return j.agent }

// Description returns the short task description, falling back to the prompt.
func (j *subAgentJob) Description() string {
	if j.description != "" {
		return j.description
	}
	return j.prompt
}

// setActivity records the child's current phase for task_output. The inspector
// keeps its own copy so it can outlive the job's terminal state.
func (j *subAgentJob) setActivity(activity string) {
	if activity == "" {
		return
	}
	j.mu.Lock()
	j.activity = activity
	j.mu.Unlock()
}

// Outcome returns the structured terminal outcome (nil only while running).
func (j *subAgentJob) Outcome() *SubAgentOutcome {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.outcome
}

// Snapshot returns the job's current status, activity, report and error.
func (j *subAgentJob) Snapshot() (status JobStatus, activity, result, sessionID string, err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.status, j.activity, j.result, j.sessionID, j.err
}

// watchChild registers a running child's digest for live inspection. It is
// deliberately silent: the registry's broadcast wakes the follow-up seam, and a
// token delta must not make a parent run look ready to finish.
func (r *SubAgentJobs) watchChild(id, desc string, started time.Time, digest *subAgentDigest) {
	if r == nil || digest == nil {
		return
	}
	id = agentcore.CanonicalSubAgentID(id)
	r.mu.Lock()
	r.ensureTranscriptMapsLocked()
	now := r.nowLocked()
	r.pruneLocked(now)
	if old := r.retired[id]; old != nil {
		r.removeRetiredLocked(id)
	}
	// Cursors name immutable snapshots, so a reused public id invalidates all of
	// that id's old pages while deliberately retaining pins for the new instance.
	for key, snap := range r.snapshots {
		if snap.targetID == id {
			r.removeSnapshotLocked(key)
		}
	}
	existing := r.live[id]
	r.instanceSeq++
	instance := r.instanceSeq
	digest.setInstance(instance)
	digest.setOwner(r)
	digest.setIdentity(desc, started)
	digest.noteActivity("Starting")
	child := existing
	if child == nil {
		child = &liveChild{id: id}
		r.liveOrder = append(r.liveOrder, id)
	}
	child.desc = transcriptMeta(desc)
	child.started = started
	child.activity = "Starting"
	child.digest = digest
	r.live[id] = child
	r.mu.Unlock()
	r.removeSpoolPaths()
	r.fitAllLive()
}

// setChildActivity records the last meaningful phase for the inspector and the
// activity-boundary event the child emits alongside it. Digest metadata is the
// single source for both LiveSnapshot and Transcript.
func (r *SubAgentJobs) setChildActivity(id, activity string) {
	if r == nil || activity == "" {
		return
	}
	id = agentcore.CanonicalSubAgentID(id)
	r.mu.Lock()
	if c := r.live[id]; c != nil {
		activity = transcriptMeta(activity)
		c.activity = activity
		if c.digest != nil {
			c.digest.noteActivity(activity)
		}
	}
	r.mu.Unlock()
}

// unwatchChild atomically marks the digest done before moving its metadata into
// the retired cache. Freezing bodies into the instance spool happens outside the
// registry lock, and the retired item is published only after that freeze.
func (r *SubAgentJobs) unwatchChild(id string) {
	if r == nil {
		return
	}
	id = agentcore.CanonicalSubAgentID(id)
	r.mu.Lock()
	c := r.live[id]
	if c == nil {
		r.mu.Unlock()
		return
	}
	if c.digest == nil {
		delete(r.live, id)
		for i, v := range r.liveOrder {
			if v == id {
				r.liveOrder = append(r.liveOrder[:i], r.liveOrder[i+1:]...)
				break
			}
		}
		r.mu.Unlock()
		return
	}
	c.digest.markDone()
	state := c.digest.transcriptState()
	delete(r.live, id)
	for i, v := range r.liveOrder {
		if v == id {
			r.liveOrder = append(r.liveOrder[:i], r.liveOrder[i+1:]...)
			break
		}
	}
	now := r.nowLocked()
	retired := &retiredChild{
		id: id, instance: state.instance, rev: state.rev, blocks: state.blocks,
		desc: state.desc, activity: state.activity, tokens: state.tokens,
		startedAt: state.startedAt, retiredAt: now, expiresAt: now.Add(agentcore.SubAgentRetiredTTL),
	}
	r.mu.Unlock()

	r.freezeRetired(retired)

	r.mu.Lock()
	if current := r.live[id]; current == nil {
		r.retired[id] = retired
		r.retiredOrder = append(r.retiredOrder, id)
		r.pruneLocked(now)
	} else {
		// A same-id run replaced this instance while the freeze was in flight.
		// Its watchChild removed the old public id; do not resurrect stale data.
		r.releaseInstanceSpoolLocked(retired.instance)
	}
	r.mu.Unlock()
	r.removeSpoolPaths()
	r.fitAllLive()
}

func (r *SubAgentJobs) fitLiveDigest(id string, digest *subAgentDigest) {
	r.mu.Lock()
	child := r.live[id]
	if child == nil || child.digest != digest {
		r.mu.Unlock()
		return
	}
	cap := r.childCapLocked(len(r.live))
	r.mu.Unlock()
	digest.fit(cap)
}

func (r *SubAgentJobs) fitAllLive() {
	r.mu.Lock()
	n := len(r.live)
	fits := make([]digestFit, 0, n)
	for _, child := range r.live {
		fits = append(fits, digestFit{digest: child.digest, cap: r.childCapLocked(n)})
	}
	r.mu.Unlock()
	for _, fit := range fits {
		fit.digest.fit(fit.cap)
	}
}

type digestFit struct {
	digest *subAgentDigest
	cap    int
}

// LiveSnapshot returns one immutable inspector snapshot of every running child,
// sync and async alike. Digests are copied here, at the caller's frame rate, not
// on the child's event path.
func (r *SubAgentJobs) LiveSnapshot() []agentcore.SubAgentProgressEvent {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	children := make([]liveChild, 0, len(r.liveOrder))
	for _, id := range r.liveOrder {
		if c := r.live[id]; c != nil {
			children = append(children, *c)
		}
	}
	r.mu.Unlock()
	out := make([]agentcore.SubAgentProgressEvent, 0, len(children))
	for _, c := range children {
		var blocks []agentcore.SubAgentBlock
		tokens := 0
		if c.digest != nil {
			tokens, blocks = c.digest.snapshot()
		}
		out = append(out, agentcore.SubAgentProgressEvent{
			ToolCallID: c.id, Description: c.desc, Activity: c.activity,
			Tokens: tokens, Blocks: blocks, StartedAt: c.started,
		})
	}
	return out
}

// wait blocks until the job settles or ctx is done. It reports whether the job
// finished.
func (j *subAgentJob) wait(ctx context.Context) bool {
	select {
	case <-j.done:
		return true
	case <-ctx.Done():
		return false
	}
}

// waitJobs waits until every job in jobs has settled or ctx is done, and reports
// whether all of them settled. The jobs are awaited together, not one after the
// other: the loop wakes on any registry state change, so a batch barrier returns
// as soon as the last job finishes, whatever order they complete in. The caller's
// slice is a snapshot - a job started after the call is not part of this barrier.
func (r *SubAgentJobs) waitJobs(ctx context.Context, jobs []*subAgentJob) bool {
	for {
		// Capture the change channel before inspecting the jobs: a completion
		// broadcasts by closing the captured channel, so a finish that races this
		// check either leaves the job settled (loop exits) or closes the channel we
		// are about to wait on (loop re-checks) - never a missed wakeup.
		r.mu.Lock()
		changed := r.changed
		r.mu.Unlock()
		pending := false
		for _, job := range jobs {
			if job == nil {
				continue
			}
			job.mu.Lock()
			running := job.status == JobRunning
			job.mu.Unlock()
			if running {
				pending = true
				break
			}
		}
		if !pending {
			return true
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return false
		}
	}
}

// markRead marks settled jobs as delivered so their report is not injected again as
// a follow-up turn. A job still running stays eligible: the caller only saw status.
func (r *SubAgentJobs) markRead(jobs []*subAgentJob) {
	// Reading a settled job marks its report as delivered only when there is no
	// durable outcome to lease (legacy/direct callers). Normal task_output calls
	// reserve the outcome lease and let OnMessagesPersisted commit it, so a failed
	// parent save never loses the report.
	for _, job := range jobs {
		if job == nil {
			continue
		}
		job.mu.Lock()
		if job.status != JobRunning && job.outcome == nil {
			job.delivered = true
		}
		job.mu.Unlock()
	}
}

// SubAgentReportHeader is the first line of the follow-up user message a
// finished background sub-agent job is delivered as.
//
// It is exported because the sentence is the only thing on the wire that says
// "this user message is a background job report, not something the human typed"
// — UserMessage.Origin is not serialized. Anything that has to recognise one
// from the messages alone (the longstay mock deciding whether a turn carried a
// late report, a component classifying an incoming conversation) must compare
// against this constant rather than a copy, or a rewording here silently
// disables it.
const SubAgentReportHeader = "A background sub-agent you started has finished."

// describeMessageLocked renders the follow-up user message for a finished job.
// Callers hold job.mu.
func (j *subAgentJob) describeMessageLocked() agentcore.AgentMessage {
	var b strings.Builder
	b.WriteString(SubAgentReportHeader)
	b.WriteByte('\n')
	fmt.Fprintf(&b, "job: %s (agent: %s, ran %s)\n", j.id, j.agent, time.Since(j.startedAt).Round(time.Second))
	if task := clipLine(j.Description(), 160); task != "" {
		fmt.Fprintf(&b, "task: %s\n", task)
	}
	var outcomeIDs []string
	if j.outcome != nil {
		outcomeIDs = []string{j.outcome.OutcomeID}
	}
	if j.err != nil {
		if j.outcome != nil {
			b.WriteString("status: " + j.outcome.Status + "\n")
			b.WriteString(formatSubAgentOutcome(j.outcome))
		} else {
			b.WriteString("status: failed\n")
			b.WriteString("error: " + j.err.Error())
		}
	} else {
		b.WriteString("status: done\n")
		report := j.result
		if j.outcome != nil {
			fmt.Fprintf(&b, "outcome_id: %s\n", j.outcome.OutcomeID)
			fmt.Fprintf(&b, "durable: %t\n", j.outcome.Durable)
			if j.outcome.PersistError != "" {
				fmt.Fprintf(&b, "persist_error: %s\n", j.outcome.PersistError)
			}
			if j.outcome.Report != "" {
				report = j.outcome.Report
				if j.outcome.ReportTruncated {
					fmt.Fprintf(&b, "[report truncated at %d of %d bytes]\n", len(report), j.outcome.ReportBytes)
				}
			}
		}
		b.WriteString("report:\n" + redact.Redact(report))
	}
	// Origin marks this as a harness-injected turn, not something the human typed:
	// the model must see it as input, but a resumed session must not replay the
	// child's report behind a "you" gutter as if the user had said it.
	return agentcore.UserMessage{
		RoleField:  agentcore.RoleUser,
		Content:    agentcore.ContentList{agentcore.NewTextContent(b.String())},
		Origin:     agentcore.UserMessageOriginSubAgentReport,
		OutcomeIDs: outcomeIDs,
	}
}

// pending reports whether jobs from the selected foreground run are still
// active. A nil marker preserves the registry-wide behavior for direct tests and
// tools; a real run does not wait for jobs launched by an earlier run.
func (r *SubAgentJobs) pending(marker *subAgentRunMarker, scope any) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, job := range r.jobs {
		if marker != nil && job.marker != marker {
			continue
		}
		if scope != nil && job.ownerScope != nil && job.ownerScope != scope {
			continue
		}
		job.mu.Lock()
		running := job.status == JobRunning && (job.runCtx == nil || job.runCtx.Err() == nil)
		job.mu.Unlock()
		if running {
			return true
		}
	}
	return false
}

// FollowUpMessages is the RunConfig.GetFollowUpMessages seam for background jobs.
// It delivers every finished job's report as a user turn, and, when work is still
// outstanding, waits for the next completion so the run does not settle while the
// model has sub-agents running. A cancelled run stops waiting, and a caller that
// armed WithFollowUpWake is handed control back as soon as it closes the wake
// channel (human input wins over a background report).
func (r *SubAgentJobs) FollowUpMessages(ctx context.Context, _ *agentcore.AgentContext) []agentcore.AgentMessage {
	if r == nil {
		return nil
	}
	scope := subAgentOwnerScopeFrom(ctx)
	if batch := r.ReserveFollowUpMessagesNow(ctx, nil); batch != nil {
		// Legacy/direct callers have no driver persistence callbacks. Only
		// memory-only outcomes may be acknowledged immediately; durable outcomes
		// require the Reserve*/OnMessagesPersisted driver path.
		if r.hasDurableLease(batch.Leases) {
			batch.Release()
			return nil
		}
		batch.Appended()
		batch.DurableAck()
		return batch.Messages
	}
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
	if batch := r.ReserveFollowUpMessagesNow(ctx, nil); batch != nil {
		if r.hasDurableLease(batch.Leases) {
			batch.Release()
			return nil
		}
		batch.Appended()
		batch.DurableAck()
		return batch.Messages
	}
	return nil
}

// statusLines renders the registry as a table for task_output (no job id given).
func (r *SubAgentJobs) statusLines() []string {
	jobs := r.List()
	if len(jobs) == 0 {
		return nil
	}
	lines := make([]string, 0, len(jobs))
	for _, job := range jobs {
		status, activity, result, _, err := job.Snapshot()
		line := fmt.Sprintf("%s  %-6s  %-10s  %-8s  %s", job.id, job.agent, status, time.Since(job.StartedAt()).Round(time.Second), clipLine(job.Description(), 80))
		if status == JobRunning && activity != "" {
			line += " (" + activity + ")"
		}
		if err != nil {
			line += " [" + clipLine(err.Error(), 80) + "]"
		}
		if status == JobDone && len(result) == 0 {
			line += " (no output)"
		}
		lines = append(lines, line)
	}
	return lines
}

// sortedJobIDs returns the registry's job ids sorted, for deterministic tests and
// diagnostics.
func (r *SubAgentJobs) sortedJobIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make([]string, len(r.order))
	copy(ids, r.order)
	sort.Strings(ids)
	return ids
}

// clipLine collapses whitespace and truncates s to max runes, for one-line status
// and message rendering.
func clipLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if max <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "…"
}

// Changed returns the registry's current broadcast channel. Callers capture it
// before checking for deliverable outcomes so a completion racing the check is
// never missed.
func (r *SubAgentJobs) Changed() <-chan struct{} {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.changed
}

// TakeDeliveries returns and marks delivered every settled background outcome
// visible to ctx's owner scope. It is the idle-delivery counterpart of
// FollowUpMessages: the host calls it while holding its own idle decision lock.
func (r *SubAgentJobs) TakeDeliveries(ctx context.Context) []agentcore.AgentMessage {
	if r == nil {
		return nil
	}
	batch := r.ReserveFollowUpMessagesNow(ctx, nil)
	if batch == nil {
		return nil
	}
	if r.hasDurableLease(batch.Leases) {
		batch.Release()
		return nil
	}
	batch.Appended()
	batch.DurableAck()
	return batch.Messages
}

// jobVisibleInContext reports whether job belongs to ctx's session/owner/scope.
func (r *SubAgentJobs) jobVisibleInContext(ctx context.Context, job *subAgentJob) bool {
	if job == nil {
		return false
	}
	scope := subAgentOwnerScopeFrom(ctx)
	if scope != nil && job.ownerScope != nil && job.ownerScope != scope {
		return false
	}
	curSession := agentcore.SessionIDFromContext(ctx)
	explicitScope, hasExplicit := ctx.Value(subAgentScopeKey{}).(SubAgentScope)
	if hasExplicit {
		if job.scopeKind != "" && (job.scopeKind != explicitScope.Kind || job.scopeToken != explicitScope.Token) {
			return false
		}
	} else if curSession != "" {
		if job.originSessionID != "" && job.originSessionID != curSession {
			return false
		}
		if job.originSessionID == "" && job.scopeKind == SubAgentScopeSession {
			return false
		}
	}
	// With neither a session id nor an explicit scope the caller is a direct
	// caller/test (production hosts and /btw always carry one); owner-scope
	// isolation still applies above.
	return true
}

// ListForContext returns the background jobs visible to ctx's owner/session
// scope, preserving start order.
func (r *SubAgentJobs) ListForContext(ctx context.Context) []*subAgentJob {
	if r == nil {
		return nil
	}
	r.recoverForContext(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*subAgentJob, 0, len(r.order))
	for _, id := range r.order {
		job := r.jobs[id]
		if job != nil && r.jobVisibleInContext(ctx, job) {
			out = append(out, job)
		}
	}
	return out
}

// GetForContext resolves one background job in ctx's owner/session scope.
func (r *SubAgentJobs) GetForContext(ctx context.Context, id string) (*subAgentJob, bool) {
	if r == nil {
		return nil, false
	}
	r.recoverForContext(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	job := r.jobs[id]
	if job == nil || !r.jobVisibleInContext(ctx, job) {
		return nil, false
	}
	return job, true
}
