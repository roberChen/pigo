package hostremote

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
	"github.com/roberChen/pigo/internal/hostconvert"
	"github.com/roberChen/pigo/internal/hostwire"
	"github.com/roberChen/pigo/internal/runtime"
)

// Timeouts. The seams the Host interface declares without a context
// (Commands, SkillDetail, ListSkills, ComposePrompt, Cancel) run against a
// locally bound of quickTimeout: they are read-only projections the TUI calls
// while rendering, and a hung host must not freeze the UI. Operations that do
// carry a caller context (Submit, Resume, Invoke, Close, ...) use exactly that
// context, so a keystroke-level cancel still reaches the host.
const (
	quickTimeout = 5 * time.Second
	// resyncTimeout bounds one §6.3 rebuild (resume + history pages + state).
	resyncTimeout = 30 * time.Second
	// eventQueueCap is the adapter's own buffer between the client's event
	// dispatcher and the front-end. The dispatcher never blocks on a slow TUI:
	// past the cap the adapter drops frames and treats its stream as untrusted,
	// which triggers the same rebuild an overflow notice does.
	eventQueueCap = 1024
	// pendingCap bounds the frames held back while a rebuild is in flight.
	// Dropping the excess marks the stream untrusted (forceHistory), so a later
	// rebuild re-derives state from authoritative history instead of trusting a
	// cursor that already moved past the lost frames.
	pendingCap = 2048
	// rebuildChanCap is the depth of the rebuild-snapshot channel. One entry is
	// enough: a newer rebuild supersedes an undelivered one, and the snapshot
	// carries a generation so the front-end applies the newest at its own
	// RebuildReady frame instead of at an older one.
	rebuildChanCap = 1
	// historyMessageCap bounds how many messages an attach or rebuild pages in.
	// A transcript past it is left incomplete rather than paged forever; the
	// front-end can still fetch the rest with session.history.
	historyMessageCap = 16000
)

// Options configures Open.
//
// Open takes ownership of Client: Close closes it. The caller (cmd/pigo or a
// test) must not use the client after handing it over.
type Options struct {
	// Client is an already connected, already hello'd client.
	Client *hostclient.Client

	// SessionID resumes an existing session when non-empty; empty creates a new
	// one from Cwd/Model/Title.
	SessionID string
	// Cwd, Model and Title are only used when SessionID is empty.
	Cwd   string
	Model string
	Title string

	// Prompter answers ask.request reverse requests (§4.7). A nil Prompter
	// answers every ask with ERR_UNSUPPORTED, which the host turns into a failed
	// question tool result.
	Prompter agenthost.Prompter
	// Approver answers permission.request reverse requests (§4.7). A nil
	// Approver answers ERR_UNSUPPORTED, which the host treats as a denial.
	Approver agenthost.Approver
}

// Host is a remote session driven through the front-end host contract. It is
// safe for concurrent use: the projections read a cache under a mutex, the
// event channel is fed by a single goroutine, and every RPC goes through the
// client's own correlation.
type Host struct {
	client   *hostclient.Client
	prompter agenthost.Prompter
	approver agenthost.Approver

	// events is owned by the pump goroutine, which closes it on the way out;
	// nothing else may send to or close it.
	events chan agenthost.Event
	// rebuilds carries the authoritative snapshot of a full rebuild to the
	// front-end. The RebuildReady frame enqueued on the event stream says where
	// that snapshot belongs, so the two channels cannot race the repair against
	// the live frames (see agenthost.RebuildSnapshot).
	rebuilds chan agenthost.RebuildSnapshot

	stop     chan struct{}
	stopOnce sync.Once
	pumpDone chan struct{}
	// bgWG tracks the rebuild goroutines so Close can wait for them instead of
	// leaving one running against a closed client.
	bgWG sync.WaitGroup

	// outbound queue: enqueue never blocks, the pump drains it.
	qmu      sync.Mutex
	queue    []agenthost.Event
	qClosed  bool
	qDropped bool
	qWake    chan struct{}

	// seqMu guards the sequenced-delivery path: the delivery gate, its owner,
	// the session generation, the cursor and the pending buffer. Lock order is
	// leaseMu → switchMu → rebuildMu → seqMu → mu → qmu (plus seqMu → subMu when
	// a rebuild installs its subscription).
	//
	// Session generation: sessionGen numbers the session installation. It is
	// bumped under seqMu whenever a session is established — at Open's attach and
	// at every switchTo — and applyAttachWith publishes the new session id under
	// seqMu before its authoritative state install (also under seqMu). A state
	// fetch or push that captured the new generation with the old session id
	// therefore either applies before the publish and is overwritten by the
	// authoritative install, or fails its scope check after it.
	// A rebuild captures the generation and the session id
	// when it takes the gate; before it writes any cache, installs its
	// subscription, commits its cursor or snapshot, opens the gate, records the
	// lease or replays its buffer, it verifies under seqMu that both are still
	// current. A rebuild superseded by a session switch therefore aborts without
	// touching the new session's gate, cursor, cache, buffer or queued requests,
	// and a switch can never be interleaved with a rebuild's commit.
	//
	// Gate ownership (guarded by seqMu, see gateOwnerLocked): the closed gate has
	// at most one owner at a time.
	//
	//   - gateOwnerNone: the stream is live; sequenced frames are delivered.
	//   - gateOwnerAttach: Open's attach or a switchTo closed the gate and
	//     applyAttach is reconciling the stream. startResync defers
	//     (resyncAgain) for applyAttach to schedule once it has replayed the
	//     frames buffered during the attach and reopened the gate.
	//   - gateOwnerRebuild: rebuilding is true for a rebuild in flight (a loop
	//     round or a direct lease recovery); resyncBusy is true while a background
	//     rebuildLoop goroutine is alive. startResync queues behind it
	//     (resyncAgain) instead of mistaking the closed gate for an attach.
	//     beginLoopLocked sets resyncBusy and closes the gate in one seqMu hold,
	//     so a promoted or revived round has no open-gate handoff window.
	//   - gateOwnerDead: the resync loop spent its failure budget and gave up.
	//     The gate stays closed on purpose (no frame may be delivered with a hole
	//     in it) and the front-end was told once. A NEW trigger — startResync from
	//     resync.required / stream.ready / stream-closed / the outbound overflow,
	//     or a pending-buffer overflow — revives a fresh loop with a fresh
	//     failure budget.
	//
	// resyncAgain is the one queued follow-up round: a request raised while a
	// rebuild is in flight, while an attach owns the gate, or a pending-buffer
	// overflow that needs a forced-history round. resyncReqGen numbers every
	// queued request, so a loop's final-failure cleanup can tell a request raised
	// after its last round began (kept and promoted to a fresh loop) from one its
	// own rounds already covered. loopGen is the loop ownership token: the loop
	// carries the token it was launched with, switchTo bumps it to orphan an
	// in-flight loop, and only the loop whose token still matches may clear
	// resyncBusy/resyncAgain or report a failure. rebuilding marks a rebuild()
	// in flight (it closed the gate and owns it).
	seqMu        sync.Mutex
	epoch        string
	lastSeq      uint64
	gate         bool
	pending      []hostapi.WireEvent
	sessionGen   uint64
	gateDead     bool
	resyncBusy   bool
	rebuilding   bool
	resyncAgain  bool
	resyncReqGen uint64
	loopGen      uint64
	// forceHistory asks the next rebuild to fall back on authoritative history
	// instead of replaying from the cursor. It is set when the adapter's own
	// buffer dropped a frame the cursor had already advanced past, which no
	// incremental replay can recover.
	//
	// It is consumed only when a rebuild actually commits authoritative history
	// (rebuild, under seqMu): a rebuild that fails before that point — a resume,
	// subscribe or history page error — leaves it raised so the retry asks for
	// history again, and an observer without the history capability never
	// consumes it because it can never ask for history. forceHistoryGen makes
	// that clear a consume-the-old-value: a drop recorded while the rebuild ran
	// bumped the generation, so the clear is skipped and the queued round asks
	// for history again instead of trusting an incremental replay.
	forceHistory bool
	// forceHistoryGen counts every drop that raised forceHistory (markForceHistoryLocked),
	// so a rebuild can tell whether a drop landed after it captured the flag.
	forceHistoryGen uint64
	// selfAttachAt is when this adapter last issued a session.create /
	// session.resume of its own; it bounds the window in which a resync notice
	// is attributed to that call rather than to another client.
	selfAttachAt time.Time
	// pt records what the front-end was already given for the unfinished turn,
	// so an incremental rebuild's partial extends it instead of restating it
	// (and a full rebuild adopts the authoritative tail into it).
	pt partialTrack
	// rebuildGen numbers full rebuilds (seqMu), matching the snapshot handed
	// over on rebuilds with the RebuildReady frame that orders it.
	rebuildGen uint64

	// mu guards the projection cache.
	mu        sync.Mutex
	sessionID string
	// role is the role the host granted this attachment (owner or observer). It
	// is informational today: every mutating RPC is gated by the host's own
	// principal check, and the observer's narrower capability list is what
	// AttachTool consults.
	role             string
	haveState        bool
	stateRev         uint64
	snapshot         agenthost.Snapshot
	subAgents        []agenthost.SubAgentSnapshot
	subAgentsVersion uint64
	resumeHint       string
	frozenHint       string
	commands         []agenthost.CommandInfo
	skills           []agenthost.SkillRef
	skillCache       map[string]agenthost.SkillInfo
	history          agentcore.MessageList
	historyComplete  bool
	closeResult      agenthost.CloseResult
	closed           bool
	// closing is set by Close before its session.close, so no in-flight call can
	// start a lease recovery that resurrects the connection Close is tearing down.
	closing bool

	// runMu guards the connection-loss report state: liveRun is the run this
	// adapter last saw start and not yet end (from Submit or a RunStarted frame),
	// runActive covers a run whose id is not known yet (SubmitAwaitingReload),
	// runGen counts every run transition so a Submit that raced a fast finish
	// cannot resurrect a run that already ended, and connLost dedupes the one
	// report a dying client connection produces. syntheticDone/syntheticDoneRun
	// let deliverLocked drop a real Done that lands after the synthesized one.
	// It is a leaf: never held while enqueuing.
	runMu            sync.Mutex
	liveRun          string
	runActive        bool
	runGen           uint64
	connLost         bool
	syntheticDone    bool
	syntheticDoneRun string

	// leaseMu serializes the §4.6 lease recovery: one goroutine re-hellos and
	// re-resumes at a time and the other victims of the same loss adopt its
	// outcome. leaseStateMu is a leaf guarding the bookkeeping below, so the
	// lock order is leaseMu → leaseStateMu (never the reverse).
	leaseMu      sync.Mutex
	leaseStateMu sync.Mutex
	// leaseID is the lease this attachment was last established under. A call
	// that fails Forbidden while the client already carries a different lease
	// was refused because the renewer swapped it under us and the session went
	// ownerless — that is a lease loss, not a policy refusal.
	leaseID string
	// leaseGen counts the recovery attempts and leaseErr is the outcome of the
	// last one, so a caller that lost the same lease while a recovery was in
	// flight adopts it instead of running a second one.
	leaseGen uint64
	leaseErr error
	// rebuildMu serializes rebuild runs: the background resync loop and a
	// foreground lease recovery may both want one, and two interleaved rebuilds
	// would race for the delivery gate and replace each other's subscription.
	// rebuildWith holds it for the whole run, including its abort cleanup.
	rebuildMu sync.Mutex
	// switchMu serializes session switches (switchTo and the applyAttach that
	// installs the new session), so two concurrent NewSession/Resume calls
	// cannot interleave their generation bumps, cache writes and subscriptions.
	// It is never held by a rebuild.
	switchMu sync.Mutex

	// closeOnce makes Close idempotent and remembers its error.
	closeOnce sync.Once
	closeErr  error
	closeDone chan struct{}

	// subs holds the current SSE subscription (HTTP transport only) and the
	// unregister functions of every client callback this adapter installed.
	subMu     sync.Mutex
	sub       *hostclient.Subscription
	subCancel context.CancelFunc
	unsub     []func()

	// attachments holds the live tool attachments keyed by attachment id.
	attMu       sync.Mutex
	attachments map[string]*remoteAttachment
	toolViews   map[string]earlyTool
}

// ErrNotConnected reports an Open whose client never completed hello.
var ErrNotConnected = errors.New("hostremote: client is not connected")

// Compile-time proof that the adapter is a drop-in for the local host: the TUI
// holds an agenthost.Host, so a missing method here is a build error rather than
// a runtime surprise.
var _ agenthost.Host = (*Host)(nil)
var _ agenthost.SubAgentTranscriptHost = (*Host)(nil)

// Open attaches to the client's session (resuming SessionID, or creating one)
// and returns the adapter ready to hand to the TUI.
//
// The returned *Host owns the client. On failure Open closes the client: a half
// attached adapter would silently drop the event stream.
func Open(ctx context.Context, opts Options) (*Host, error) {
	if opts.Client == nil {
		return nil, ErrNotConnected
	}
	c := opts.Client
	if c.LeaseID() == "" {
		_ = c.Close()
		return nil, ErrNotConnected
	}

	h := &Host{
		client:      c,
		prompter:    opts.Prompter,
		approver:    opts.Approver,
		events:      make(chan agenthost.Event, 64),
		rebuilds:    make(chan agenthost.RebuildSnapshot, rebuildChanCap),
		stop:        make(chan struct{}),
		pumpDone:    make(chan struct{}),
		qWake:       make(chan struct{}, 1),
		closeDone:   make(chan struct{}),
		skillCache:  map[string]agenthost.SkillInfo{},
		attachments: map[string]*remoteAttachment{},
		toolViews:   map[string]earlyTool{},
	}
	// The gate starts closed: callbacks may arrive before the attach response
	// is applied, and those frames must not overtake the replay tail. Anything
	// buffered here is re-checked against the settled cursor by applyAttach.
	h.gate = true

	h.installCallbacks()
	go h.pump()
	if err := h.attach(ctx, opts); err != nil {
		_ = h.Close(ctx)
		return nil, err
	}
	// The connection watcher is armed only once the session is attached: a
	// loss during attach is reported by the Open error itself.
	h.bgWG.Add(1)
	go h.watchConnection()
	return h, nil
}

// attach performs the session.create / session.resume that establishes the
// session, its cursor and its first subscription.
//
// This is Open's attach: it starts a new session generation under the closed
// gate (no rebuild can be in flight before Open returns — the gate starts closed
// and callbacks can only buffer/queue until applyAttach opens it), and an
// applyAttach failure is not healed because Open closes the half-attached
// adapter instead of handing it to a caller.
func (h *Host) attach(ctx context.Context, opts Options) error {
	h.seqMu.Lock()
	h.sessionGen++
	h.seqMu.Unlock()
	if opts.SessionID == "" {
		subscribe := true
		h.noteOwnResume()
		res, err := h.client.CreateSession(ctx, hostclient.CreateOptions{
			Cwd:             opts.Cwd,
			Model:           opts.Model,
			Title:           opts.Title,
			ClientRequestID: newRequestID(),
			Subscribe:       &subscribe,
		})
		if err != nil {
			return err
		}
		return h.applyAttachWith(ctx, attachResult{
			sessionID:      res.Session.ID,
			role:           hostapi.RoleOwner,
			state:          res.State,
			epoch:          res.Epoch,
			replay:         res.Replay,
			replayFrom:     res.ReplayFrom,
			replayTo:       res.ReplayTo,
			subscriptionID: res.SubscriptionID,
			partial:        res.Partial,
		}, false)
	}

	includeHistory := true
	subscribe := true
	h.noteOwnResume()
	res, err := h.client.Resume(ctx, opts.SessionID, hostapi.WireSessionResumeParams{
		Mode:           hostapi.ResumeModeAuto,
		IncludeHistory: &includeHistory,
		Subscribe:      &subscribe,
	})
	if err != nil && hasWireCode(err, hostapi.ErrCodeForbidden) {
		// The host refused ownership (an observer token, or a session another
		// client owns). Watching read-only is still worth doing, so attach as an
		// observer instead of failing the whole attach. History is only readable
		// with the history capability (§4.2/§4.3), so asking for it without one
		// would be refused again; the resume reply is then simply empty.
		includeHistory = h.client.HasCapability(hostapi.CapHistory)
		h.noteOwnResume()
		res, err = h.client.Resume(ctx, opts.SessionID, hostapi.WireSessionResumeParams{
			Mode:           hostapi.ResumeModeObserver,
			IncludeHistory: &includeHistory,
			Subscribe:      &subscribe,
		})
	}
	if err != nil {
		return err
	}
	res2 := attachResult{
		sessionID:      opts.SessionID,
		role:           res.Role,
		state:          res.State,
		epoch:          res.Epoch,
		replay:         res.Replay,
		replayFrom:     res.ReplayFrom,
		replayTo:       res.ReplayTo,
		subscriptionID: res.SubscriptionID,
		partial:        res.Partial,
	}
	history, complete, err := h.drainHistory(ctx, opts.SessionID, res)
	if err != nil {
		return err
	}
	res2.history = history
	res2.historyComplete = complete
	return h.applyAttachWith(ctx, res2, false)
}

// attachResult normalizes the create and resume responses so both flow through
// one path.
type attachResult struct {
	sessionID       string
	role            string
	state           hostapi.WireState
	epoch           string
	replay          []hostapi.WireEvent
	replayFrom      uint64
	replayTo        uint64
	subscriptionID  string
	partial         *hostapi.WirePartial
	history         agentcore.MessageList
	historyComplete bool
}

// replayStart is the cursor the reply's replay tail begins after: the first
// replayed event has seq replayFrom, so the cursor before it is replayFrom-1.
func (a attachResult) replayStart() uint64 {
	if a.replayFrom > 0 {
		return a.replayFrom - 1
	}
	return 0
}

// drainHistory collects the first history page the resume response carried and
// pages the rest of the snapshot until the host reports it complete.
func (h *Host) drainHistory(ctx context.Context, sessionID string, res hostapi.WireResumeResult) (agentcore.MessageList, bool, error) {
	var msgs []hostapi.WireMessage
	complete := true
	if res.History != nil {
		msgs = append(msgs, *res.History...)
	}
	if res.HistoryComplete != nil {
		complete = *res.HistoryComplete
	} else if res.History == nil {
		// No history field at all: the host had nothing to send.
		complete = true
	}
	snapshot := res.HistorySnapshotID
	offset := 0
	if res.HistoryNextOffset != nil {
		offset = *res.HistoryNextOffset
	}

	for !complete {
		if len(msgs) >= historyMessageCap {
			// A pathologically long transcript must not pin the attach forever;
			// the view is marked incomplete so history is refetched when asked.
			complete = false
			break
		}
		page, err := h.client.HistoryPage(ctx, hostapi.WireSessionHistoryParams{
			SessionID:  sessionID,
			SnapshotID: snapshot,
			Offset:     offset,
		})
		if err != nil {
			return nil, false, err
		}
		if snapshot == "" {
			snapshot = page.SnapshotID
		}
		msgs = append(msgs, page.Messages...)
		if page.Complete {
			complete = true
			break
		}
		if page.NextOffset <= offset {
			// No progress: stop paging rather than spin.
			complete = false
			break
		}
		offset = page.NextOffset
	}

	out, err := hostwire.ToAgentMessages(msgs)
	if err != nil {
		return nil, false, err
	}
	return out, complete, nil
}

// applyAttach installs the attach result: the cursor, the state cache, the
// command catalog, the subscription and finally the replayed tail plus the
// synthesized partial turn.
//
// The gate is closed for the whole attach (Open sets it before the attach RPC,
// switchTo before it detaches the old session), so every sequenced frame the
// new stream delivers while the subscription opens and the caches are fetched
// is buffered in pending. Opening the gate therefore means re-checking that
// buffer against the settled cursor, through the same ordering rules a live
// frame gets: a frame the reply already covered is a duplicate and dropped, a
// contiguous one is delivered after the partial turn, and a gap or epoch
// mismatch buffers the frame and starts a resync instead of being lost. A resync
// request raised while the gate was closed (an overflow, a stream that died, a
// resync.required) could not be honoured then; it is deferred in resyncAgain and
// scheduled here once the gate is open. An overflow during the attach is the
// case gap detection cannot see when the dropped frames are the tail, so a
// still-raised forceHistory also forces a history resync.
//
// A switchTo that precedes applyAttach has already closed the gate under the
// attach owner and bumped sessionGen; an in-flight rebuild of the previous
// session can no longer write the cursor, the cache, a snapshot/fence or the
// gate (its generation check fails), and its abort leaves this attach's buffer
// and deferred flags alone.
//
// Failure contract: the only step that can fail is opening the subscription. At
// that point the switch has already happened on the wire (session.create /
// session.resume succeeded, the previous session was detached) and the cache
// already names the new session, so there is nothing to roll back to. The
// adapter is declared attached-but-streamless: the gate owner gives the gate up
// and the old-session pending/deferred flags are discarded, and — for a switch
// (heal=true) — the normal resync coordinator takes over with a fresh loop that
// re-resumes the session and opens a subscription from the reset cursor, using
// the usual three-attempt budget and the "could not resynchronize" report. The
// caller still gets the attach error. Open's attach (heal=false) skips the heal
// because Open closes the half-attached adapter immediately.
func (h *Host) applyAttach(ctx context.Context, res attachResult) error {
	return h.applyAttachWith(ctx, res, true)
}

// applyAttachWith is applyAttach with the failure policy made explicit: heal
// hands a failed subscription to the resync coordinator (a session switch the
// caller will keep using), !heal leaves it to the caller (Open, which closes).
func (h *Host) applyAttachWith(ctx context.Context, res attachResult, heal bool) error {
	// A session switch starts from the new session's own run state; anything the
	// previous session had live belongs to a session this front-end left.
	h.resetRunTracking()
	// Publish the new session id under seqMu (seqMu → mu). A state reply or
	// state.changed that captured the switch's new generation but the old
	// session id either runs before this hold (and is overwritten by the
	// authoritative state installed below) or after it (and is dropped because
	// the session id no longer matches).
	h.seqMu.Lock()
	h.mu.Lock()
	h.sessionID = res.sessionID
	h.role = res.role
	h.history = res.history
	h.historyComplete = res.historyComplete
	if res.history == nil {
		h.history = agentcore.MessageList{}
	}
	h.mu.Unlock()
	h.seqMu.Unlock()

	// HTTP transport: the events arrive over a separate SSE stream that has to
	// be opened for the subscription the host minted. A socket connection has
	// no subscribe step — session.create/resume already bound it.
	if err := h.subscribe(ctx, res.subscriptionID, res.sessionID, ""); err != nil {
		return h.failAttach(err, heal)
	}

	// force: an attach reply is authoritative for the session just attached to,
	// and a switch moves to another session's revision space, so the old rev
	// filter must not drop it. The apply shares seqMu with the scope checks of
	// state writers, so no old-session reply can land between its check and this
	// install.
	h.seqMu.Lock()
	h.applyState(res.state, true)
	h.seqMu.Unlock()

	if cmds, err := h.fetchCommands(ctx, res.sessionID); err == nil {
		h.mu.Lock()
		h.commands = cmds
		h.mu.Unlock()
	}

	if skills, err := h.client.ListSkills(ctx, res.sessionID); err == nil {
		refs := make([]agenthost.SkillRef, 0, len(skills))
		for _, sk := range skills {
			refs = append(refs, hostconvert.FromWireSkillRef(sk))
		}
		h.mu.Lock()
		h.skills = refs
		h.mu.Unlock()
	}

	// Now that the cache is consistent, set the cursor. The reply's replay tail
	// is applied first (it is what the host considers unrendered), then the
	// partial turn, and only then is the gate opened: a live frame may not
	// overtake either of them.
	h.seqMu.Lock()
	h.epoch = res.epoch
	h.lastSeq = res.replayStart()
	h.applyReplayLocked(res.replay)
	if res.replayTo > h.lastSeq {
		h.lastSeq = res.replayTo
	}
	h.seqMu.Unlock()

	h.synthesizePartial(res.partial)

	// Open the gate and take the frames buffered while it was closed in one
	// seqMu critical section, so no live frame can slip between the two, then
	// re-check the buffer against the settled cursor with the normal ordering
	// rules. A gap or epoch mismatch in the replay calls startResync itself.
	h.seqMu.Lock()
	pending := h.pending
	h.pending = nil
	h.gate = false
	h.gateDead = false
	deferred := h.resyncAgain
	h.resyncAgain = false
	h.seqMu.Unlock()

	for _, ev := range pending {
		h.onSequenced(ev)
	}

	// Honour what could not be honoured while the gate was closed. A round the
	// replay already started (resyncBusy) will itself ask for history when
	// forceHistory is raised, so only schedule one when nothing is running.
	h.seqMu.Lock()
	forced := h.forceHistory
	needResync := !h.stopped() && !h.resyncBusy && !h.rebuilding && (deferred || forced)
	h.seqMu.Unlock()
	if needResync {
		reason := "deferred"
		if forced {
			reason = hostapi.ResyncOverflow
		}
		h.startResync(reason)
	}
	// The attachment is established under whatever lease the client carries now:
	// that id is what a later Forbidden is compared against to tell a swapped
	// lease (§4.6) from a policy refusal.
	h.recordLease()
	return nil
}

// failAttach settles the sequenced-delivery state after applyAttach could not
// open the subscription. The switch is already done on the host (the previous
// session was detached, the new one created/resumed) and the cache already names
// the new session, so the adapter gives the attach gate up instead of leaving it
// closed with no owner: the buffer, the deferred request and the drop flag that
// belonged to the half-finished attach are discarded (the new session has no
// stream yet, and the heal rebuild re-derives everything from afterSeq 0), and
// with heal the resync coordinator takes over: its loop re-resumes the session,
// retries the subscription with the usual budget and reports "could not
// resynchronize" if the host stays unreachable. The caller still gets err.
func (h *Host) failAttach(err error, heal bool) error {
	h.seqMu.Lock()
	if !h.stopped() {
		h.gate = false
		h.gateDead = false
		h.pending = nil
		h.resyncAgain = false
		h.forceHistory = false
	}
	h.seqMu.Unlock()
	if heal && !h.stopped() {
		h.startResync("attach-failed")
	}
	return err
}

func (h *Host) fetchCommands(ctx context.Context, sessionID string) ([]agenthost.CommandInfo, error) {
	cmds, err := h.client.Commands(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return hostconvert.FromWireCommands(cmds), nil
}

// installCallbacks wires the client's event, control, overflow and reverse
// request handlers to this adapter. Every unregister function is remembered so
// Close leaves the client clean.
func (h *Host) installCallbacks() {
	c := h.client
	h.unsub = append(h.unsub,
		c.OnEvent(h.onSequenced),
		c.OnControl(h.onControl),
		c.OnOverflow(func(dropped uint64) { h.startResync(hostapi.ResyncOverflow) }),
	)
	h.installReverseHandlers()
}

// ---------- state cache ----------

// stateScope identifies the session a state-producing call was started for.
// A state reply is only allowed to install into the cache for the session that
// was attached when the call began: snapshot revisions are counted per session,
// so a late reply for a session the front-end has since switched away from (a
// TUI /new or /resume) carries a rev that can compare higher than the new
// session's and would otherwise overwrite it.
type stateScope struct {
	gen uint64
	sid string
}

// captureStateScope records the attached session under seqMu (seqMu → mu), so
// the generation and id are one consistent pair under the same lock a switch
// uses to bump the generation.
func (h *Host) captureStateScope() stateScope {
	h.seqMu.Lock()
	defer h.seqMu.Unlock()
	return stateScope{gen: h.sessionGen, sid: h.currentSessionID()}
}

// stateScopeStale reports whether scope is no longer the attached session, or
// the adapter is stopping. The caller holds seqMu.
func (h *Host) stateScopeStale(scope stateScope) bool {
	return h.stopped() || h.sessionGen != scope.gen || h.currentSessionID() != scope.sid
}

// applyState installs a decoded state unless the cache already holds a newer
// revision (§4.4: an older rev is dropped, never applied backwards).
func (h *Host) applyState(w hostapi.WireState, force bool) {
	ds := hostconvert.FromWireState(w)
	h.applyDecodedState(ds, force)
}

func (h *Host) applyDecodedState(ds hostconvert.DecodedState, force bool) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	if !force && h.haveState && ds.Rev <= h.stateRev {
		h.mu.Unlock()
		return
	}
	h.haveState = true
	h.stateRev = ds.Rev
	h.snapshot = ds.Snapshot
	h.subAgents = ds.SubAgents
	h.subAgentsVersion = ds.SubAgentsVersion
	h.resumeHint = ds.ResumeHint
	h.mu.Unlock()
}

// refreshState refetches session.state and installs it if it is newer than the
// cache. It runs off the delivery path: a state fetch must never delay an event.
//
// The fetch is scoped to the session that was current when it started: the
// reply is applied only while that session (its generation and id) is still
// the attached one. Snapshot revisions are counted per session, so a late
// reply for a session the adapter has since switched away from (a TUI /new or
// /resume) carries a rev that compares higher than the new session's and must
// not overwrite its cache. The check and the apply share one seqMu hold
// (seqMu → mu is the documented lock order), and a switch publishes the new
// session id and installs its state under the same lock, so a switch cannot
// interleave between them.
func (h *Host) refreshState() {
	scope := h.captureStateScope()
	h.mu.Lock()
	closed := h.closed
	h.mu.Unlock()
	if closed || scope.sid == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), quickTimeout)
	defer cancel()
	st, err := h.client.SessionState(ctx, scope.sid)
	if err != nil {
		return
	}
	h.seqMu.Lock()
	defer h.seqMu.Unlock()
	if h.stateScopeStale(scope) {
		// The session moved on while the reply was in flight: this state
		// belongs to the session the adapter left.
		return
	}
	h.applyState(st, false)
}

// Snapshot returns the latest published projection. It never blocks on the
// host: the cache is refreshed by state.changed notifications and by a fetch
// after every turn-end.
func (h *Host) Snapshot() agenthost.Snapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.snapshot
}

// SubAgentsSnapshot returns the last known sub-agent projection and its
// version, which is the dedupe key the TUI keys a repaint off.
func (h *Host) SubAgentsSnapshot() ([]agenthost.SubAgentSnapshot, uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.subAgents, h.subAgentsVersion
}

// ResumeHint is the session's resume hint, or the frozen one after Close.
func (h *Host) ResumeHint() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.resumeHint
}

// ResumeHintBeforeClose is the hint captured before session.close; it stays
// readable after Close so the TUI can still print how to resume.
func (h *Host) ResumeHintBeforeClose() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.frozenHint != "" {
		return h.frozenHint
	}
	return h.resumeHint
}

// Commands returns the slash-command catalog last fetched from the host. The
// cache is refreshed on attach and on every reload notice, so the TUI can read
// it synchronously.
func (h *Host) Commands() []agenthost.CommandInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.commands
}

// ---------- reports and the replayed view ----------

// SessionView reads session.view from the host. The host answers ERR_BUSY while
// a turn runs; the error is mapped so the caller can branch on it. The cached
// snapshot is only replaced when the reply still belongs to the attached
// session: a view fetched before a /new or /resume must not overwrite the new
// session's cache.
func (h *Host) SessionView() (agenthost.SessionView, error) {
	scope := h.captureStateScope()
	sid := scope.sid
	w, err := guardLease(h, false, quickCtx, func(ctx context.Context) (hostapi.WireSessionView, error) {
		return h.client.SessionView(ctx, sid)
	})
	if err != nil {
		return agenthost.SessionView{}, mapError(err)
	}
	dec, err := hostconvert.FromWireSessionView(w)
	if err != nil {
		return agenthost.SessionView{}, mapError(err)
	}
	h.seqMu.Lock()
	if !h.stateScopeStale(scope) {
		h.mu.Lock()
		h.snapshot = dec.View.Snapshot
		h.subAgents = dec.SubAgents
		h.subAgentsVersion = dec.SubAgentsVersion
		if dec.ResumeHint != "" {
			h.resumeHint = dec.ResumeHint
		}
		h.mu.Unlock()
	}
	h.seqMu.Unlock()
	return dec.View, nil
}

// StatusReport renders host.status as the text the /status command prints.
func (h *Host) StatusReport() (string, error) {
	return h.report(hostapi.ReportKindStatus, false)
}

// SessionReport renders session.report(kind=session) for /context.
func (h *Host) SessionReport() (string, error) {
	return h.report(hostapi.ReportKindSession, false)
}

// MemoryReport renders session.report(kind=memory) for /memory.
func (h *Host) MemoryReport() (string, error) {
	return h.report(hostapi.ReportKindMemory, false)
}

// PerfReport renders session.report(kind=perf) for /perf; reset zeroes the
// host-side counters after rendering, exactly like the local host.
func (h *Host) PerfReport(reset bool) (string, error) {
	return h.report(hostapi.ReportKindPerf, reset)
}

func (h *Host) report(kind string, reset bool) (string, error) {
	sid := h.sessionIDValue()
	res, err := guardLease(h, false, quickCtx, func(ctx context.Context) (hostapi.WireReportResult, error) {
		return h.client.Report(ctx, sid, kind, reset)
	})
	if err != nil {
		return "", mapError(err)
	}
	return res.Text, nil
}

// ---------- session and execution ----------

// Submit sends one prompt (§4.3). A structured Content is forwarded verbatim;
// otherwise Raw plus the skill selections travel as the wire prompt params, and
// the host composes them exactly as the local host does.
//
// The params — including the clientPromptID — are built once and reused by the
// retry a lease recovery may make (§4.6): 1018 is answered before dispatch, so
// the refused prompt never ran, and a host that had dispatched it would still
// deduplicate on (sessionId, clientPromptID) instead of opening a second turn.
func (h *Host) Submit(ctx context.Context, req agenthost.SubmitRequest) (agenthost.SubmitResult, error) {
	params := hostapi.WirePromptParams{
		SessionID:      h.sessionIDValue(),
		ClientPromptID: newRequestID(),
		Display:        req.Display,
	}
	if len(req.Content) > 0 {
		params.Content = hostwire.ToWireContentList(req.Content)
	} else {
		params.Text = req.Raw
	}
	for _, sk := range req.Skills {
		params.Skills = append(params.Skills, hostapi.WireSkillSelection{Name: sk.Name, Args: sk.Args})
	}
	h.runMu.Lock()
	gen := h.runGen
	h.runMu.Unlock()
	wire, err := guardLease(h, true, callerCtx(ctx), func(c context.Context) (hostapi.WireSubmitResult, error) {
		return h.client.SubmitPromptParams(c, params)
	})
	if err != nil {
		return agenthost.SubmitResult{State: agenthost.SubmitRefused}, mapError(err)
	}
	out := hostconvert.FromWireSubmitResult(wire)
	if out.State == agenthost.SubmitStarted || out.State == agenthost.SubmitAwaitingReload {
		// A RunStarted or Done frame may already have reached the dispatcher
		// while the RPC was in flight (a run can finish before its reply is
		// read): recordSubmittedRun compares the generation and leaves the
		// frame's state alone when that happened.
		h.recordSubmittedRun(gen, out.RunID)
	}
	return out, nil
}

// NewSession creates a fresh session on the same connection and makes it the
// active one. The returned view carries the empty history a new session has.
//
// The idempotency key is minted once and reused across a lease-recovery retry,
// so a recovery can never leave a second session behind: the host replays the
// session the first attempt created for the same (principal, clientRequestID).
func (h *Host) NewSession(ctx context.Context) (agenthost.SessionResult, error) {
	reqID := newRequestID()
	return guardLease(h, true, callerCtx(ctx), func(c context.Context) (agenthost.SessionResult, error) {
		return h.createAndSwitch(c, reqID)
	})
}

// createAndSwitch is NewSession's body, so a lease recovery can retry it whole.
func (h *Host) createAndSwitch(ctx context.Context, reqID string) (agenthost.SessionResult, error) {
	subscribe := true
	h.noteOwnResume()
	res, err := h.client.CreateSession(ctx, hostclient.CreateOptions{
		Cwd:             h.snapshotCwd(),
		ClientRequestID: reqID,
		Subscribe:       &subscribe,
	})
	if err != nil {
		return agenthost.SessionResult{}, mapError(err)
	}
	if err := h.switchTo(ctx, attachResult{
		sessionID:      res.Session.ID,
		role:           hostapi.RoleOwner,
		state:          res.State,
		epoch:          res.Epoch,
		replay:         res.Replay,
		replayFrom:     res.ReplayFrom,
		replayTo:       res.ReplayTo,
		subscriptionID: res.SubscriptionID,
		partial:        res.Partial,
	}); err != nil {
		return agenthost.SessionResult{}, mapError(err)
	}
	return agenthost.SessionResult{View: h.viewFromCache()}, nil
}

// Resume switches the connection to another session id (§4.3). The whole
// history is fetched, the cursor is reset to the new epoch and the previous
// subscription is replaced, which is how the TUI's /resume swaps sessions
// without rebuilding the client.
func (h *Host) Resume(ctx context.Context, id string) (agenthost.SessionResult, error) {
	if id == "" {
		return agenthost.SessionResult{}, fmt.Errorf("hostremote: resume needs a session id")
	}
	// A resume is not a write the host refuses to an observer — attaching
	// read-only is how a watcher gets to a session — so it is retried after any
	// successful recovery.
	return guardLease(h, false, callerCtx(ctx), func(c context.Context) (agenthost.SessionResult, error) {
		return h.resumeAndSwitch(c, id)
	})
}

// resumeAndSwitch is Resume's body, so a lease recovery can retry it whole.
func (h *Host) resumeAndSwitch(ctx context.Context, id string) (agenthost.SessionResult, error) {
	includeHistory := true
	subscribe := true
	h.noteOwnResume()
	res, err := h.client.Resume(ctx, id, hostapi.WireSessionResumeParams{
		Mode:           hostapi.ResumeModeAuto,
		IncludeHistory: &includeHistory,
		Subscribe:      &subscribe,
	})
	if err != nil {
		return agenthost.SessionResult{}, mapError(err)
	}
	history, complete, err := h.drainHistory(ctx, id, res)
	if err != nil {
		return agenthost.SessionResult{}, mapError(err)
	}
	if err := h.switchTo(ctx, attachResult{
		sessionID:       id,
		role:            res.Role,
		state:           res.State,
		epoch:           res.Epoch,
		replay:          res.Replay,
		replayFrom:      res.ReplayFrom,
		replayTo:        res.ReplayTo,
		subscriptionID:  res.SubscriptionID,
		partial:         res.Partial,
		history:         history,
		historyComplete: complete,
	}); err != nil {
		return agenthost.SessionResult{}, mapError(err)
	}
	return agenthost.SessionResult{View: h.viewFromCache()}, nil
}

// switchTo replaces the active session. The delivery gate is closed for the
// duration so no frame from the new stream can overtake the new history, and
// the previous subscription is released before the new one is opened.
//
// The cursor, the buffer, the drop/deferred flags and any in-flight rebuild or
// resync loop all belong to the session being left: the new attach reply is
// authoritative for the new session (it carries its own epoch, cursor and
// history), so a stale forceHistory from an overflow on the old session must not
// schedule a spurious resync, and a deferred request must not be honoured
// against the new cursor. They are reset together here; anything raised after
// this point belongs to the new session and is handled by applyAttach (pending
// replay + deferred resync).
//
// The reset also starts a new session generation (sessionGen++) and orphans any
// background loop (loopGen++, resyncBusy=false) and in-flight rebuild
// (rebuilding=false) under the same seqMu hold. That is the mutual exclusion
// between a switch and a rebuild:
//
//   - A rebuild that started for the old session captured the previous
//     generation and session id; every write it makes — the subscription it
//     installs, the cache, the cursor, the snapshot/fence, the gate, the lease,
//     the buffered replay — re-checks them under seqMu, so it aborts cleanly
//     without touching what this switch and its applyAttach installed.
//   - A direct rebuild that starts while the attach owns the gate sees the attach
//     owner and does not run; a loop round that was launched before the switch
//     carries a loopGen token that no longer matches and exits without touching
//     the flags or reporting a failure.
//   - Clearing rebuilding/resyncBusy here means applyAttach's deferred/forced
//     scheduling is not fooled by a stale rebuild that is still winding down. A
//     loop this attach schedules later runs behind rebuildMu once the stale one
//     has released it.
func (h *Host) switchTo(ctx context.Context, res attachResult) error {
	h.switchMu.Lock()
	defer h.switchMu.Unlock()

	old := h.sessionIDValue()
	h.seqMu.Lock()
	h.sessionGen++
	// Orphan any running or just-finishing loop: only the loop whose token
	// matches loopGen may clear resyncBusy/resyncAgain, touch the gate or report
	// a failure from here on. Bumped unconditionally (not only while resyncBusy)
	// so a loop that already cleared resyncBusy but has not yet queued its final
	// failure notice still sees loopGen moved and stays silent, instead of
	// leaking the old session's "could not resynchronize" line into the new one.
	h.loopGen++
	h.resyncBusy = false
	h.rebuilding = false
	h.gate = true
	h.gateDead = false
	h.pending = nil
	h.epoch = ""
	h.lastSeq = 0
	h.forceHistory = false
	h.resyncAgain = false
	h.seqMu.Unlock()

	h.closeSubscription()
	if old != "" && old != res.sessionID {
		// Releasing the session being left keeps it alive for a later resume
		// while dropping this lease's ownership and its subscription (§7.2).
		dctx, cancel := context.WithTimeout(context.Background(), quickTimeout)
		_, _ = h.client.DetachSession(dctx, old, "switched")
		cancel()
	}
	return h.applyAttachWith(ctx, res, true)
}

// viewFromCache builds the SessionView the TUI needs right after a switch: the
// cached snapshot plus the history the switch fetched.
func (h *Host) viewFromCache() agenthost.SessionView {
	h.mu.Lock()
	defer h.mu.Unlock()
	hist := h.history
	if hist == nil {
		hist = agentcore.MessageList{}
	}
	return agenthost.SessionView{Snapshot: h.snapshot, History: hist}
}

// ListSessions lists the sessions visible to this lease for the /resume picker.
func (h *Host) ListSessions(ctx context.Context, limit int) ([]agenthost.SessionSummary, error) {
	rows, err := guardLease(h, false, callerCtx(ctx), func(c context.Context) ([]hostapi.WireSessionSummary, error) {
		return h.client.ListSessions(c, limit)
	})
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]agenthost.SessionSummary, 0, len(rows))
	for _, r := range rows {
		out = append(out, hostconvert.FromWireSessionSummary(r))
	}
	return out, nil
}

// SubAgentTranscript queries the explicitly addressed session. params is built
// once outside guardLease so a lease-recovery retry cannot silently redirect a
// query or Release to whichever session became current while it recovered.
func (h *Host) SubAgentTranscript(ctx context.Context, sessionID, id string, q agentcore.SubAgentTranscriptQuery) (agentcore.SubAgentTranscriptSnapshot, error) {
	if sessionID == "" {
		sessionID = h.sessionIDValue()
	}
	params := hostwire.ToWireSubAgentTranscriptParams(sessionID, id, q)
	res, err := guardLease(h, false, callerCtx(ctx), func(c context.Context) (hostapi.WireSubAgentTranscriptResult, error) {
		return h.client.SubAgentTranscript(c, params)
	})
	if err != nil {
		return agentcore.SubAgentTranscriptSnapshot{}, mapTranscriptError(err)
	}
	return hostwire.FromWireSubAgentTranscript(res), nil
}

// ---------- maintenance ----------

// Compact runs session.compact. The wire result carries the compaction event as
// JSON; hostconvert rebuilds the agentcore value.
func (h *Host) Compact(ctx context.Context) (agenthost.CompactResult, error) {
	sid := h.sessionIDValue()
	wire, err := guardLease(h, true, callerCtx(ctx), func(c context.Context) (hostapi.WireCompactResult, error) {
		return h.client.Compact(c, sid)
	})
	if err != nil {
		return agenthost.CompactResult{}, mapError(err)
	}
	res, derr := hostconvert.FromWireCompactResult(wire)
	if derr != nil {
		return agenthost.CompactResult{}, mapError(derr)
	}
	return res, nil
}

// Rebuild runs session.rebuild.
func (h *Host) Rebuild(ctx context.Context) (agenthost.RebuildResult, error) {
	sid := h.sessionIDValue()
	wire, err := guardLease(h, true, callerCtx(ctx), func(c context.Context) (hostapi.WireRebuildResult, error) {
		return h.client.Rebuild(c, sid)
	})
	if err != nil {
		return agenthost.RebuildResult{}, mapError(err)
	}
	return hostconvert.FromWireRebuildResult(wire), nil
}

// Reload runs session.reload. When the host omits the view (viewOmitted) the
// result carries an empty view and the caller refetches with SessionView or
// session.history, exactly as §4.9.9 prescribes. The command catalog is
// refreshed from the fresh snapshot.
func (h *Host) Reload(ctx context.Context) (agenthost.ReloadResult, error) {
	scope := h.captureStateScope()
	sid := scope.sid
	wire, err := guardLease(h, true, callerCtx(ctx), func(c context.Context) (hostapi.WireReloadResult, error) {
		return h.client.Reload(c, sid)
	})
	if err != nil {
		return agenthost.ReloadResult{}, mapError(err)
	}
	res, derr := hostconvert.FromWireReloadResult(wire)
	if derr != nil {
		return agenthost.ReloadResult{}, mapError(derr)
	}
	if !wire.ViewOmitted && res.View.Snapshot.Session.ID != "" {
		h.seqMu.Lock()
		if !h.stateScopeStale(scope) {
			h.mu.Lock()
			h.snapshot = res.View.Snapshot
			h.mu.Unlock()
		}
		h.seqMu.Unlock()
	}
	if cmds, cerr := h.fetchCommands(ctx, sid); cerr == nil {
		h.seqMu.Lock()
		if !h.stateScopeStale(scope) {
			h.mu.Lock()
			h.commands = cmds
			h.mu.Unlock()
		}
		h.seqMu.Unlock()
	}
	return res, nil
}

// ---------- configuration ----------

// SetModel switches the model (session.setModel).
func (h *Host) SetModel(ctx context.Context, id string) (agenthost.SetResult, error) {
	scope := h.captureStateScope()
	wire, err := guardLease(h, true, callerCtx(ctx), func(c context.Context) (hostapi.WireSetResult, error) {
		return h.client.SetModel(c, scope.sid, id)
	})
	if err != nil {
		return agenthost.SetResult{}, mapError(err)
	}
	return h.installSetResult(scope, wire), nil
}

// SetThinking sets the thinking level (session.setThinking).
func (h *Host) SetThinking(ctx context.Context, l agentcore.ThinkingLevel) (agenthost.SetResult, error) {
	scope := h.captureStateScope()
	level := thinkingLevelToWire(l)
	wire, err := guardLease(h, true, callerCtx(ctx), func(c context.Context) (hostapi.WireSetResult, error) {
		return h.client.SetThinking(c, scope.sid, level)
	})
	if err != nil {
		return agenthost.SetResult{}, mapError(err)
	}
	return h.installSetResult(scope, wire), nil
}

// SetMCP toggles one MCP server (session.setMCP).
func (h *Host) SetMCP(ctx context.Context, name string, on bool) (agenthost.SetResult, error) {
	scope := h.captureStateScope()
	wire, err := guardLease(h, true, callerCtx(ctx), func(c context.Context) (hostapi.WireSetResult, error) {
		return h.client.SetMCP(c, scope.sid, name, on)
	})
	if err != nil {
		return agenthost.SetResult{}, mapError(err)
	}
	return h.installSetResult(scope, wire), nil
}

// installSetResult caches the snapshot a setter published and returns it with
// the host's display text. The cache write is skipped when the adapter has
// switched sessions since the call began: the returned snapshot still describes
// the call's own result, but it must not replace the new session's cache.
func (h *Host) installSetResult(scope stateScope, w hostapi.WireSetResult) agenthost.SetResult {
	snap := hostconvert.FromWireSnapshot(w.Snapshot)
	h.seqMu.Lock()
	if !h.stateScopeStale(scope) {
		// Read the hint inside the same seqMu hold so a concurrent rebuild
		// commit cannot update it between the read and the install; the closed
		// check inside applyDecodedState is the remaining guard.
		h.mu.Lock()
		resumeHint := h.resumeHint
		h.mu.Unlock()
		h.applyDecodedState(hostconvert.DecodedState{
			Snapshot:   snap,
			Rev:        w.Snapshot.Rev,
			ResumeHint: resumeHint,
		}, true)
	}
	h.seqMu.Unlock()
	return agenthost.SetResult{Snapshot: snap, Text: w.Text}
}

// FetchModels refreshes the model catalog from the provider through the host.
func (h *Host) FetchModels(ctx context.Context) (agenthost.FetchResult, error) {
	sid := h.sessionIDValue()
	wire, err := guardLease(h, true, callerCtx(ctx), func(c context.Context) (hostapi.WireFetchResult, error) {
		return h.client.FetchModels(c, sid)
	})
	if err != nil {
		return agenthost.FetchResult{}, mapError(err)
	}
	return agenthost.FetchResult{Models: hostconvert.FromWireModelChoices(wire.Models), Text: wire.Text}, nil
}

// ListModels returns the catalog the host already knows.
func (h *Host) ListModels(ctx context.Context) ([]agenthost.ModelChoice, error) {
	sid := h.sessionIDValue()
	models, err := guardLease(h, false, callerCtx(ctx), func(c context.Context) ([]hostapi.WireModelChoice, error) {
		return h.client.ListModels(c, sid)
	})
	if err != nil {
		return nil, mapError(err)
	}
	return hostconvert.FromWireModelChoices(models), nil
}

// ListSkills returns the lightweight skill projection. It is a no-context seam,
// so it is bounded by quickTimeout and falls back to the cached list.
func (h *Host) ListSkills() []agenthost.SkillRef {
	sid := h.sessionIDValue()
	skills, err := guardLease(h, false, quickCtx, func(ctx context.Context) ([]hostapi.WireSkillRef, error) {
		return h.client.ListSkills(ctx, sid)
	})
	if err != nil {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.skills
	}
	out := make([]agenthost.SkillRef, 0, len(skills))
	for _, sk := range skills {
		out = append(out, hostconvert.FromWireSkillRef(sk))
	}
	h.mu.Lock()
	h.skills = out
	h.mu.Unlock()
	return out
}

// Skills returns nil: the raw skill slice lives in the host process and never
// crosses the wire. The front-end layer reads ListSkills and SkillDetail.
func (h *Host) Skills() []*runtime.Skill { return nil }

// SkillDetail fetches a skill's body and argument slots (session.skillDetail),
// cached per session because the TUI asks again on every keystroke of the
// argument form.
func (h *Host) SkillDetail(name string) (agenthost.SkillInfo, bool) {
	h.mu.Lock()
	if cached, ok := h.skillCache[name]; ok {
		h.mu.Unlock()
		return cached, true
	}
	h.mu.Unlock()

	sid := h.sessionIDValue()
	wire, err := guardLease(h, false, quickCtx, func(ctx context.Context) (hostapi.WireSkillInfo, error) {
		return h.client.SkillDetail(ctx, sid, name)
	})
	if err != nil {
		return agenthost.SkillInfo{}, false
	}
	info := hostconvert.FromWireSkillInfo(wire)
	h.mu.Lock()
	if h.skillCache == nil {
		h.skillCache = map[string]agenthost.SkillInfo{}
	}
	h.skillCache[name] = info
	h.mu.Unlock()
	return info, true
}

// ComposePrompt asks the host to expand skill selections into a prompt.
func (h *Host) ComposePrompt(prompt string, skills []agenthost.SkillSelection) (agenthost.ComposedPrompt, error) {
	params := hostapi.WireComposePromptParams{SessionID: h.sessionIDValue(), Prompt: prompt}
	for _, sk := range skills {
		params.Skills = append(params.Skills, hostapi.WireSkillSelection{Name: sk.Name, Args: sk.Args})
	}
	wire, err := guardLease(h, false, quickCtx, func(ctx context.Context) (hostapi.WireComposedPrompt, error) {
		return h.client.ComposePrompt(ctx, params)
	})
	if err != nil {
		return agenthost.ComposedPrompt{}, mapError(err)
	}
	return hostconvert.FromWireComposedPrompt(wire), nil
}

// Invoke runs one slash command on the host (session.invoke, §4.9.12). The
// structured outcome (compact/rebuild/reload) is rebuilt by hostconvert.
func (h *Host) Invoke(ctx context.Context, line string) (agenthost.Outcome, error) {
	sid := h.sessionIDValue()
	wire, err := guardLease(h, true, callerCtx(ctx), func(c context.Context) (hostapi.WireOutcome, error) {
		return h.client.Invoke(c, sid, line)
	})
	if err != nil {
		return agenthost.Outcome{}, mapError(err)
	}
	out, oerr := hostconvert.FromWireOutcome(wire)
	if oerr != nil {
		return agenthost.Outcome{}, mapError(oerr)
	}
	return out, nil
}

// ClearSessionGrants is a local policy seam (§3.3) with no wire form. The host
// owns its own grant table; a remote client cannot clear it.
func (h *Host) ClearSessionGrants() {}

// SetDenySideEffects is a local policy seam (§3.3, §5.4) with no wire form: the
// host derives the readonly policy from this connection's transport and role.
func (h *Host) SetDenySideEffects(deny bool) {}

// HistorySnapshot returns the history the adapter already holds: the transcript
// fetched on attach and on the last rebuild. A remote front-end gets its
// authoritative history from the SessionResult of Open/Resume instead.
func (h *Host) HistorySnapshot() agenthost.HistorySnapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	hist := h.history
	if hist == nil {
		hist = agentcore.MessageList{}
	}
	return agenthost.HistorySnapshot{History: hist, Complete: h.historyComplete, ViewRev: h.snapshot.Rev}
}

// CloseResult reports the finalizer's outcome. It is populated by Close; a host
// that was never closed reports a zero result.
func (h *Host) CloseResult() agenthost.CloseResult {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closeResult
}

// CancelDetailed is the two-argument-free seam the TUI uses to stop whatever is
// running. The wire has one cancel (§4.3 session.cancel): it stops the active
// run, compaction attempt, rebuild or reload and reports what it stopped.
func (h *Host) CancelDetailed() agenthost.CancelResult {
	sid := h.sessionIDValue()
	wire, err := guardLease(h, true, quickCtx, func(ctx context.Context) (hostapi.WireCancelResult, error) {
		return h.client.Cancel(ctx, sid)
	})
	if err != nil {
		return agenthost.CancelResult{}
	}
	res := hostconvert.FromWireCancelResult(wire)
	if res.Stopped {
		h.refreshState()
	}
	return res
}

// Cancel stops the active run. It is the no-argument form the TUI calls on
// Esc/Ctrl-C; the detailed form is CancelDetailed.
func (h *Host) Cancel() bool {
	return h.CancelDetailed().Stopped
}

// Role reports the role the host granted this attachment: hostapi.RoleOwner or
// hostapi.RoleObserver (§4.3, §5.4). It follows every attach, resume and
// rebuild, so after a session switch it is the role of the session the front-end
// is on now.
func (h *Host) Role() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.role
}

// ReadOnly reports whether this attachment holds the observer role. An observer
// may watch the session and read its state, but the host refuses every write —
// prompt, cancel, close, session set*, invoke, tool.attach — so a front-end
// should not offer them. It is the optional capability the TUI's observer gate
// looks for (internal/cli/tui/readonly.go, §5.4, TC-TUI-015).
func (h *Host) ReadOnly() bool { return h.Role() == hostapi.RoleObserver }

// ---------- shutdown ----------

// Close sends session.close, freezes the resume hint, stops the event pump and
// closes the connection. It is idempotent and safe to call concurrently: every
// later call waits for the first and returns its error.
//
// A wire deadline means the host was still finalizing when the client gave up:
// the error is reported as agenthost.ErrCloseTimeout, the documented "close
// timed out" contract, while the session id in the hint stays valid.
//
// Close is the one RPC that never recovers a lost lease (§4.6). The adapter is
// being torn down, and a lapsed lease has already released the session (§5.2),
// so re-helloing and re-resuming just to finalize it would claim ownership of a
// session this client no longer has any business touching. session.close then
// answers ERR_LEASE_EXPIRED, which maps to agenthost.ErrClosed, and the resume
// hint stays valid for a later attach.
func (h *Host) Close(ctx context.Context) error {
	h.closeOnce.Do(func() {
		h.closeErr = h.close(ctx)
		close(h.closeDone)
	})
	<-h.closeDone
	return h.closeErr
}

func (h *Host) close(ctx context.Context) error {
	// Published before session.close: any RPC that hits a lost lease from here on
	// must fail rather than start a recovery that resurrects this connection.
	h.mu.Lock()
	h.closing = true
	h.mu.Unlock()

	var closeErr error
	sid := h.sessionIDValue()
	if sid != "" && !h.stopped() {
		wire, err := h.client.CloseSession(ctx, sid)
		h.mu.Lock()
		h.closeResult = hostconvert.FromWireCloseResult(wire)
		h.mu.Unlock()
		switch {
		case err != nil && hasWireCode(err, hostapi.ErrCodeForbidden):
			// An observer cannot close a session it only watches (§4.3, §5.4).
			// Detaching is the strongest shutdown it is allowed: it drops this
			// lease's subscription and observer relation and leaves the session
			// running for its owner, which is what "quit the watch" should do.
			dctx, cancel := context.WithTimeout(context.Background(), quickTimeout)
			_, _ = h.client.DetachSession(dctx, sid, "observer")
			cancel()
		case err != nil:
			closeErr = mapError(err)
		default:
			h.mu.Lock()
			h.frozenHint = wire.ResumeHint
			h.mu.Unlock()
		}
	}

	// Snapshot the hint before the session is gone: ResumeHintBeforeClose must
	// keep working after Close.
	h.mu.Lock()
	if h.frozenHint == "" {
		h.frozenHint = h.resumeHint
	}
	h.closed = true
	h.mu.Unlock()

	h.stopOnce.Do(func() {
		h.qmu.Lock()
		h.qClosed = true
		h.qmu.Unlock()
		close(h.stop)
	})
	<-h.pumpDone

	h.closeSubscription()
	h.teardownAttachments(hostapi.ToolCloseClosed)
	h.uninstallCallbacks()
	_ = h.client.Close()
	// Closing the client fails every in-flight call, so a rebuild that was
	// waiting on the host returns immediately.
	h.bgWG.Wait()
	return closeErr
}

// Events is the sequenced event stream the TUI reads. The channel is closed
// when Close returns, so a blocked reader unblocks instead of leaking.
func (h *Host) Events() <-chan agenthost.Event { return h.events }

// stopped reports whether the outbound queue has been closed.
func (h *Host) stopped() bool {
	h.qmu.Lock()
	defer h.qmu.Unlock()
	return h.qClosed
}

// ---------- delivery ----------

// enqueue puts an event on the outbound queue without blocking. A full queue
// drops the frame and marks the stream untrusted: the pump turns that into a
// full rebuild, so a slow front-end loses nothing it cannot recover.
func (h *Host) enqueue(ev agenthost.Event) {
	h.qmu.Lock()
	if h.qClosed {
		h.qmu.Unlock()
		return
	}
	if len(h.queue) >= eventQueueCap {
		h.qDropped = true
		h.qmu.Unlock()
		return
	}
	h.queue = append(h.queue, ev)
	h.qmu.Unlock()
	select {
	case h.qWake <- struct{}{}:
	default:
	}
}

// pump is the only goroutine that writes to (and closes) the events channel.
func (h *Host) pump() {
	defer close(h.pumpDone)
	defer close(h.events)
	for {
		select {
		case <-h.stop:
			return
		case <-h.qWake:
		}
		for {
			h.qmu.Lock()
			if len(h.queue) == 0 {
				dropped := h.qDropped
				h.qDropped = false
				h.qmu.Unlock()
				if dropped {
					h.overflowResync()
				}
				break
			}
			ev := h.queue[0]
			h.queue[0] = nil
			h.queue = h.queue[1:]
			h.qmu.Unlock()

			select {
			case h.events <- ev:
			case <-h.stop:
				return
			}
		}
	}
}

// ---------- small helpers ----------

func (h *Host) sessionIDValue() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessionID
}

func (h *Host) snapshotCwd() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.snapshot.Session.Cwd
}

// newRequestID mints an idempotency id for one client-initiated write.
func newRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failing is fatal for the process, but a fallback keeps the
		// id non-empty rather than sending "".
		return fmt.Sprintf("req-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
