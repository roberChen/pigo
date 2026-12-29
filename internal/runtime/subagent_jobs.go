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
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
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

	mu        sync.Mutex
	status    JobStatus
	activity  string
	sessionID string
	result    string
	err       error
	delivered bool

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
}

// liveChild is one running child's inspector metadata.
type liveChild struct {
	id       string
	desc     string
	started  time.Time
	activity string
	digest   *subAgentDigest
}

// NewSubAgentJobs returns an empty session-scoped registry.
func NewSubAgentJobs() *SubAgentJobs {
	base, stop := context.WithCancel(context.Background())
	return &SubAgentJobs{
		jobs: make(map[string]*subAgentJob), live: make(map[string]*liveChild),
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
func (r *SubAgentJobs) Start(agent, description, prompt string, ctx context.Context, run func(ctx context.Context, jobID string) (text, sessionID string, err error)) *subAgentJob {
	r.mu.Lock()
	r.seq++
	job := &subAgentJob{
		id:          fmt.Sprintf("job-%d", r.seq),
		agent:       agent,
		description: strings.TrimSpace(description),
		prompt:      prompt,
		runCtx:      ctx,
		marker:      subAgentRunMarkerFrom(ctx),
		startedAt:   time.Now(),
		ownerScope:  subAgentOwnerScopeFrom(ctx),
		status:      JobRunning,
		activity:    "Starting",
		done:        make(chan struct{}),
	}
	r.jobs[job.id] = job
	r.order = append(r.order, job.id)
	r.broadcastLocked()
	r.mu.Unlock()

	go func() {
		text, sessionID, err := run(ctx, job.id)
		r.finish(job, text, sessionID, err)
	}()
	return job
}

// finish records a job's outcome and wakes anyone waiting on the registry.
func (r *SubAgentJobs) finish(job *subAgentJob, text, sessionID string, err error) {
	job.mu.Lock()
	job.result = text
	job.sessionID = sessionID
	job.err = err
	if err != nil {
		job.status = JobFailed
	} else {
		job.status = JobDone
	}
	job.mu.Unlock()
	close(job.done)
	r.mu.Lock()
	r.broadcastLocked()
	r.mu.Unlock()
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
	if old := r.live[id]; old != nil {
		delete(r.live, id)
	}
	r.instanceSeq++
	instance := r.instanceSeq
	digest.setInstance(instance)
	digest.setOwner(r)
	digest.setIdentity(desc, started)
	digest.noteActivity("Starting")
	if _, exists := r.live[id]; !exists {
		r.liveOrder = append(r.liveOrder, id)
	}
	r.live[id] = &liveChild{id: id, desc: transcriptMeta(desc), started: started, activity: "Starting", digest: digest}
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
		c.digest.noteActivity(activity)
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
		tokens, blocks := c.digest.snapshot()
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
	for _, job := range jobs {
		if job == nil {
			continue
		}
		job.mu.Lock()
		if job.status != JobRunning {
			job.delivered = true
		}
		job.mu.Unlock()
	}
}

// deliverCompleted returns the finished, not-yet-delivered jobs' reports as user
// messages and marks them delivered. When scope is non-nil, a job launched under
// a different owner scope is skipped: a registry shared between two owners must
// never hand one owner's report to another. A job with no recorded scope (a
// direct caller) stays visible.
func (r *SubAgentJobs) deliverCompleted(scope any) []agentcore.AgentMessage {
	r.mu.Lock()
	defer r.mu.Unlock()
	var msgs []agentcore.AgentMessage
	for _, id := range r.order {
		job := r.jobs[id]
		if job == nil {
			continue
		}
		if scope != nil && job.ownerScope != nil && job.ownerScope != scope {
			continue
		}
		job.mu.Lock()
		if job.runCtx != nil && job.runCtx.Err() != nil {
			// Explicitly cancelled jobs remain queryable through task_output but
			// are not injected into a later conversation turn.
			if job.status != JobRunning {
				job.delivered = true
			}
			job.mu.Unlock()
			continue
		}
		if job.delivered || job.status == JobRunning {
			job.mu.Unlock()
			continue
		}
		job.delivered = true
		msg := job.describeMessageLocked()
		job.mu.Unlock()
		msgs = append(msgs, msg)
	}
	return msgs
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
	if j.err != nil {
		b.WriteString("status: failed\n")
		b.WriteString("error: " + j.err.Error())
	} else {
		b.WriteString("status: done\n")
		b.WriteString("report:\n" + j.result)
	}
	// Origin marks this as a harness-injected turn, not something the human typed:
	// the model must see it as input, but a resumed session must not replay the
	// child's report behind a "you" gutter as if the user had said it.
	return agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent(b.String())},
		Origin:    agentcore.UserMessageOriginSubAgentReport,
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
	if msgs := r.deliverCompleted(scope); len(msgs) > 0 {
		return msgs
	}
	if !r.pending(subAgentRunMarkerFrom(ctx), scope) {
		return nil
	}
	// Wait for the next state change (a completion), bounded by the run's ctx or
	// woken early by the caller when it has input to deliver first.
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
	return r.deliverCompleted(scope)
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
