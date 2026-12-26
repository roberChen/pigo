// This file implements the ACP session core (spec-acp-osc §4.2, §3.5, §3.6,
// §3.11): the host lifecycle state machine, the explicit FIFO prompt queue and
// its dispatcher, the cancel-owner / decision-barrier protocol, the host event
// pump and its text/thinking/tool-card translation, the interaction outbound
// registry, and session/close.
//
// One ACP session is one agenthost.Host plus this adapter. Three locks guard it,
// with a fixed order — lifeMu → promptMu, emitMu entirely independent, interMu
// only ever held for map operations:
//
//   - lifeMu guards the lifecycle state (loading/idle/running/replaying/closing/
//     closed), the mode, and the loading-to-idle handover.
//   - promptMu guards the prompt queue, the active waiter and every waiter's
//     cancel bookkeeping (the decision barrier of §3.5 step 6).
//   - emitMu serializes session/update writes and the tool-card map, so the
//     event pump and the permission/elicitation goroutines cannot interleave
//     halves of a card update or write two notifications out of order.
//
// No lock is ever held across a blocking host call or a connection write that
// could block: Submit, CancelDetailed, Close and the outbound interaction
// cancellation all run off the locks.
package acp

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/jsonrpc"
	"github.com/roberChen/pigo/internal/mcp"
	sessionstore "github.com/roberChen/pigo/internal/session"
)

// Tunables that tests may shorten. Production values follow spec-acp-osc §3.5
// (a bounded wait for the host to become idle, mapped to -32900 on timeout) and
// keep the event pump quiet on a busy host.
var (
	// hostIdleTimeout bounds how long the prompt dispatcher waits for the host
	// to publish an idle snapshot before refusing the prompt with -32900.
	hostIdleTimeout = 5 * time.Second
	// hostIdlePoll is the idle-wait poll interval (the host publishes no
	// condition variable an adapter can wait on).
	hostIdlePoll = 5 * time.Millisecond
	// pumpDrainGrace bounds how long session/close waits for the event pump to
	// exit after host.Close returned.
	pumpDrainGrace = 2 * time.Second
)

// maxModelOptions is the configOptions model list budget (spec §3.11): past
// 100 directory entries only the current/pending values plus the first 99 are
// advertised, so the current value is always present.
const maxModelOptions = 100

// lifecycleState is the session lifecycle of spec §4.2.
type lifecycleState int

const (
	// stateLoading is the placeholder while session/new's factory builds the
	// host. Requests other than close are busy (-32900).
	stateLoading lifecycleState = iota
	// stateIdle is a serviceable session with no run in flight.
	stateIdle
	// stateRunning is a serviceable session with a run in flight (prompts still
	// queue behind it in the ACP FIFO).
	stateRunning
	// stateReplaying is the history-replay window of session/load: an inactive
	// load writes the history before its pump exists, an active load writes it
	// behind the paused emit gate. Every other session request is busy (-32900).
	stateReplaying
	// stateClosing is the shutdown window: new requests are busy, a repeated
	// close waits for the same finalizer.
	stateClosing
	// stateClosed is removed from the server map.
	stateClosed
)

// promptResult is what a prompt waiter settles on: a stopReason or a JSON-RPC
// error.
type promptResult struct {
	stopReason string
	err        error
	isErr      bool
}

// arrivalState is the read-loop arrival bookkeeping of one session/prompt ticket
// (spec §3.5 step 2, §4.2). Handlers run concurrently, so a later, smaller
// prompt can finish decoding before an earlier, larger one: the read loop
// announces every prompt ticket before the handler goroutine starts, and the
// dispatcher holds a later waiter back until no earlier ticket is still being
// decoded.
type arrivalState uint8

const (
	// arrivalDecoding: the read loop accepted the request, its handler has not
	// yet put the waiter in the queue.
	arrivalDecoding arrivalState = iota + 1
	// arrivalCancelled: a session/cancel arrived after this request did but
	// before its waiter was queued, so the waiter is cancelled on arrival
	// (spec §3.5: session/cancel cancels the session's queued prompts, and a
	// prompt the read loop already accepted is one of them).
	arrivalCancelled
)

// promptWaiter is one session/prompt request as it moves through the explicit
// FIFO queue, the dispatcher and the event pump.
type promptWaiter struct {
	// Immutable after enqueue.
	content agentcore.ContentList
	display string
	ticket  uint64
	// done is closed when the waiter is settled (result written first).
	done chan struct{}

	// Guarded by promptMu unless noted.
	result  promptResult
	failErr *jsonrpc.Error

	cancelled       bool // removed from the queue or otherwise abandoned
	cancelRequested bool // a cancel arrived targeting this waiter
	cancelPending   bool // a cancel owner is deciding right now (decision barrier)
	cancelDecided   bool // an owner already settled its CancelDetailed decision
	cancelConfirmed bool // CancelDetailed confirmed this waiter's run was stopped
	cancelSettled   chan struct{}

	submitting bool
	running    bool
	finished   bool
	runID      string

	// Facts recorded by the pump before finalizeWaiterLocked runs.
	doneRecorded bool
	doneErr      error
	hadTurnEnd   bool
	lastStop     string
	lastErrMsg   string
	saveWarning  error
}

// toolCard is the idempotence state of one ACP tool call card (spec §3.6). It
// is guarded by emitMu, like the writes that advance it.
type toolCard struct {
	emitted   bool // the tool_call update has been sent
	finalized bool // a completed/failed update has been sent
}

// pendingInteraction is one outbound request the client still owes an answer
// to (session/request_permission or elicitation/create). It is registered with
// the active waiter so cancelling that run can send a best-effort
// $/cancel_request naming the outbound id and cancel the wait context.
type pendingInteraction struct {
	waiter *promptWaiter
	id     jsonrpc.ID
	cancel context.CancelFunc
}

// turnState is the event pump's per-run, per-turn cursor (only the pump touches
// it).
type turnState struct {
	runID      string
	turnIndex  int
	text       string // streamed assistant text emitted so far this turn
	thinking   string // cumulative thinking emitted so far this turn
	hadTurnEnd bool
	lastStop   string
	lastErrMsg string
}

// session is one ACP session over one agenthost.Host.
type session struct {
	server *Server
	conn   *jsonrpc.Conn
	store  *sessionstore.Store

	id          string
	cwd         string
	readOnly    bool
	initialDeny bool
	createdAt   time.Time

	// Lifecycle state (lifeMu).
	lifeMu      sync.Mutex
	state       lifecycleState
	host        agenthost.Host
	mode        string
	buildCtx    context.Context
	buildCancel context.CancelFunc
	loadingDone chan struct{}
	loadingOnce sync.Once
	// mcpSnapshot is the canonical copy of the client MCP servers this session
	// was created or resumed with (spec-acp-osc §4.4). It is written before the
	// session is published to the server table and read-only afterwards, so the
	// active session/load|resume consistency check can compare against it.
	mcpSnapshot []canonicalMCPServer
	// title is the in-memory title override of session/set_title (spec §3.12);
	// empty means no override, so session/list falls back to the stored header
	// title and then to the prompt preview.
	title string
	// firstPrompt is the text of the first prompt the session accepted, kept so
	// session/list can show a preview for a session that has not been persisted
	// yet (spec §3.12: "未落盘且无标题时用第一条用户消息预览").
	firstPrompt string

	// Prompt FIFO + cancel bookkeeping (promptMu).
	promptMu          sync.Mutex
	promptQueue       []*promptWaiter
	promptActive      *promptWaiter
	dispatcherRunning bool

	// Arrival bookkeeping (arrivalMu): ticket -> state of the session/prompt
	// requests the read loop has accepted whose waiter is not in the queue yet.
	// Lock order: promptMu → arrivalMu; the read loop only ever takes arrivalMu.
	arrivalMu sync.Mutex
	arrivals  map[uint64]arrivalState

	// Event pump.
	pumpStop     chan struct{}
	pumpDone     chan struct{}
	pumpStopOnce sync.Once
	// pumpDoneOnce guards closing pumpDone when a placeholder is torn down
	// before its pump ever launched (a load/resume cancelled during the build).
	pumpDoneOnce sync.Once
	turn         turnState

	// Card map and update serialization (emitMu).
	emitMu sync.Mutex
	cards  map[string]*toolCard

	// replayHook, when a test installs one, runs after each message a history
	// replay wrote. It is the seam the active-replay tests use to stop the
	// replay between two messages — a point where no lock is held — and inject
	// a live frame deterministically. Production leaves it nil.
	replayHook func()

	// Emit gate (spec §4.2, R3-02): during an active session/load replay the
	// pump keeps consuming host events while session/update writes are paused
	// and buffered here. Lock order is strictly emitMu → gateMu; the gate is
	// only ever held for memory operations. pendingCond (over gateMu) wakes an
	// emitter that was back-pressured by the pendingUpdates cap.
	gateMu          sync.Mutex
	pendingCond     *sync.Cond
	emitPaused      bool
	pendingUpdates  []SessionUpdate
	pendingOverflow bool

	// Interaction gate and outbound interaction registry.
	interaction *interactionGate
	interMu     sync.Mutex
	outbound    map[*pendingInteraction]struct{}

	// closeActivated marks that the close path already cancelled the active
	// prompt (guarded by lifeMu).
	closeActivated bool
}

// newSession builds a session placeholder in the loading state.
func newSession(srv *Server, id, cwd string) *session {
	initialDeny := srv.opts.ReadOnly
	s := &session{
		server:      srv,
		conn:        srv.conn,
		store:       srv.store,
		id:          id,
		cwd:         cwd,
		readOnly:    srv.opts.ReadOnly,
		initialDeny: initialDeny,
		createdAt:   time.Now().UTC(),
		lifeMu:      sync.Mutex{},
		state:       stateLoading,
		mode:        ModeDefault,
		loadingDone: make(chan struct{}),
		pumpStop:    make(chan struct{}),
		pumpDone:    make(chan struct{}),
		cards:       make(map[string]*toolCard),
		interaction: newInteractionGate(),
		outbound:    make(map[*pendingInteraction]struct{}),
		arrivals:    make(map[uint64]arrivalState),
	}
	s.pendingCond = sync.NewCond(&s.gateMu)
	if initialDeny {
		s.mode = ModePlan
	}
	return s
}

// setMCPSnapshot records the canonical client MCP snapshot (spec §4.4). The
// session/new, session/load and session/resume handlers call it while the
// session is still in the loading placeholder, before any other request can
// observe the session as serviceable.
func (s *session) setMCPSnapshot(servers []mcp.ServerConfig) {
	snap := canonicalMCPSnapshot(servers)
	s.lifeMu.Lock()
	s.mcpSnapshot = snap
	s.lifeMu.Unlock()
}

// mcpSnapshotValue reads the canonical client MCP snapshot (spec §4.4). The
// slice is immutable once set, so the value can be compared without copying.
// The caller must not mutate it.
func (s *session) mcpSnapshotValue() []canonicalMCPServer {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	return s.mcpSnapshot
}

// setTitle records the in-memory title override after session/set_title has
// persisted it (spec §3.12).
func (s *session) setTitle(title string) {
	s.lifeMu.Lock()
	s.title = title
	s.lifeMu.Unlock()
}

// titleValue reads the in-memory title override ("" when session/set_title was
// never called on this session).
func (s *session) titleValue() string {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	return s.title
}

// listing is what session/list needs from one live session, read under one
// lifeMu hold so a page never mixes two lifecycle states.
type listing struct {
	state       lifecycleState
	cwd         string
	createdAt   time.Time
	title       string
	firstPrompt string
}

// listingSnapshot reads the session/list view of a live session (spec §3.12).
func (s *session) listingSnapshot() listing {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	return listing{
		state:       s.state,
		cwd:         s.cwd,
		createdAt:   s.createdAt,
		title:       s.title,
		firstPrompt: s.firstPrompt,
	}
}

// ---------------------------------------------------------------------------
// lifecycle admission (spec §4.2)
// ---------------------------------------------------------------------------

// admitLocked is the unified lifecycle admission predicate. The caller holds
// lifeMu. busyLifecycle states refuse any session request with -32900; a closed
// session is resource-not-found. idle and running are serviceable.
func (s *session) admitLocked() *jsonrpc.Error {
	switch s.state {
	case stateLoading, stateReplaying, stateClosing:
		return errSessionBusy("session %s is busy", s.id)
	case stateClosed:
		return errResourceNotFound(s.id)
	}
	return nil
}

// admit checks the unified admission rule for a session request.
func (s *session) admit() error {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if e := s.admitLocked(); e != nil {
		return e
	}
	return nil
}

// markRunning moves an idle session to running (the pump calls it on RunStarted).
func (s *session) markRunning() {
	s.lifeMu.Lock()
	if s.state == stateIdle {
		s.state = stateRunning
	}
	s.lifeMu.Unlock()
}

// markIdle moves a running session back to idle (the pump calls it on Done).
func (s *session) markIdle() {
	s.lifeMu.Lock()
	if s.state == stateRunning {
		s.state = stateIdle
	}
	s.lifeMu.Unlock()
}

// setBuildContext installs the context session/new's factory runs under so a
// concurrent close can cancel the build.
func (s *session) setBuildContext(ctx context.Context, cancel context.CancelFunc) {
	s.lifeMu.Lock()
	s.buildCtx = ctx
	s.buildCancel = cancel
	s.lifeMu.Unlock()
}

// closeLoadingDone releases any close waiting on the loading placeholder.
func (s *session) closeLoadingDone() {
	s.loadingOnce.Do(func() { close(s.loadingDone) })
}

// completeLoad publishes a built host: it becomes idle and the event pump
// starts. When a concurrent close already took the session over (state moved
// to closing) the host is NOT published — the caller must close it and report
// the request cancelled; completeLoad only signals loadingDone in that case.
// It is what session/new and an inactive session/resume use (no replay).
func (s *session) completeLoad(host agenthost.Host) (published bool) {
	s.lifeMu.Lock()
	if s.state != stateLoading {
		// close (or shutdown) took the placeholder while the factory ran; the
		// caller owns the host (it closes it and then calls failLoad, which
		// releases the close waiters) and nothing is published.
		s.lifeMu.Unlock()
		return false
	}
	s.host = host
	s.state = stateIdle
	// Keep the connection reference current: the session was created after Serve
	// installed it, so this is a no-op in production and a seam for tests that
	// build a server before wiring its connection.
	s.conn = s.server.conn
	s.lifeMu.Unlock()
	go s.pumpLoop()
	s.closeLoadingDone()
	return true
}

// beginReplay moves an inactive session/load from the loading placeholder to
// the replay state and installs the host it just built, before any history is
// written (spec §4.2). It reports false when a concurrent close already took
// the placeholder over: the caller then owns the host (it closes it) and must
// answer the request cancelled.
//
// The pump is NOT started here: replaying the history before the pump exists is
// what keeps a new event from interleaving with the replayed conversation.
func (s *session) beginReplay(host agenthost.Host) bool {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if s.state != stateLoading {
		return false
	}
	s.host = host
	s.conn = s.server.conn
	s.state = stateReplaying
	return true
}

// serveAfterReplay finishes an inactive session/load once its history has been
// written: the session becomes idle and its event pump starts. It reports false
// when a concurrent close took the session over during the replay — the close
// path owns the host then, and the caller must not start a pump.
func (s *session) serveAfterReplay() bool {
	s.lifeMu.Lock()
	if s.state != stateReplaying {
		s.lifeMu.Unlock()
		return false
	}
	s.state = stateIdle
	s.lifeMu.Unlock()
	go s.pumpLoop()
	s.closeLoadingDone()
	return true
}

// endActiveReplay moves an active session out of the replay state back to
// idle, whether the replay completed or was abandoned because a live frame
// arrived (spec §4.2 step 5: a busy rejection also leaves the session idle).
// It reports false when a concurrent close already took the session over, in
// which case the caller answers cancelled and leaves the close path in charge.
func (s *session) endActiveReplay() bool {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if s.state != stateReplaying {
		return false
	}
	s.state = stateIdle
	// The replay's request context is no longer the session's build context: a
	// later close must not cancel a request that has already been answered.
	s.buildCtx, s.buildCancel = nil, nil
	return true
}

// abandonReplay releases the bookkeeping of a load that was cancelled before
// its pump ever started: pumpDone is closed (so a close waiting for the pump
// returns immediately) and any close waiting on the loading placeholder is
// released. It never touches the host — closeSession owns that.
func (s *session) abandonReplay() {
	s.finishPump()
	s.closeLoadingDone()
}

// finishPump closes pumpDone exactly once, whether the pump ran or was never
// started.
func (s *session) finishPump() {
	s.pumpDoneOnce.Do(func() { close(s.pumpDone) })
}

// cancelBuildContext cancels the request context a loading session was built
// (and replayed) under. It is what close uses to abort an in-flight build or
// replay so the handler unwinds promptly instead of after the grace.
func (s *session) cancelBuildContext() {
	s.lifeMu.Lock()
	cancel := s.buildCancel
	s.lifeMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// failLoad tears the loading placeholder down after a factory error.
func (s *session) failLoad() {
	s.lifeMu.Lock()
	s.state = stateClosed
	s.lifeMu.Unlock()
	s.server.removeSession(s.id, s)
	s.finishPump()
	s.closeLoadingDone()
}

// ---------------------------------------------------------------------------
// modes and configOptions (spec §3.11)
// ---------------------------------------------------------------------------

const (
	modeDefaultName = "Default"
	modePlanName    = "Plan"
	modeDefaultDesc = "Normal tools with permission prompts."
	modePlanDesc    = "Read-only: side-effecting tools are denied."
)

// availableModes lists the modes this session offers: both normally, only plan
// under --read-only.
func (s *session) availableModes() []SessionMode {
	if s.readOnly {
		return []SessionMode{{ID: ModePlan, Name: modePlanName, Description: modePlanDesc}}
	}
	return []SessionMode{
		{ID: ModeDefault, Name: modeDefaultName, Description: modeDefaultDesc},
		{ID: ModePlan, Name: modePlanName, Description: modePlanDesc},
	}
}

// currentMode reads the in-memory mode.
func (s *session) currentMode() string {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	return s.mode
}

// modeState is the legacy modes structure returned by session/new, session/load
// and session/resume.
func (s *session) modeState() *SessionModeState {
	return &SessionModeState{CurrentModeID: s.currentMode(), AvailableModes: s.availableModes()}
}

// modeConfigOption renders the `mode` config option.
func (s *session) modeConfigOption() SessionConfigOption {
	modes := s.availableModes()
	opts := make([]SessionConfigOptionValue, 0, len(modes))
	for _, m := range modes {
		opts = append(opts, SessionConfigOptionValue{Value: m.ID, Name: m.Name, Description: m.Description})
	}
	return SessionConfigOption{
		ID:           ConfigIDMode,
		Name:         "Session Mode",
		Description:  "Controls how the agent requests permission",
		Category:     ConfigCategoryMode,
		Type:         ConfigTypeSelect,
		CurrentValue: s.currentMode(),
		Options:      opts,
	}
}

// modelConfigOption renders the `model` select: the local catalog plus the
// current and pending ids merged in unconditionally (the catalog does not have
// to contain a custom/--model id), deduplicated by id and capped (spec §3.11).
func (s *session) modelConfigOption(ctx context.Context, snap agenthost.Snapshot) SessionConfigOption {
	pending := ""
	if snap.Pending != nil && snap.Pending.ID != "" {
		pending = snap.Pending.ID
	}
	current := pending
	if current == "" {
		current = snap.Model.ID
	}
	choices, _ := s.host.ListModels(ctx)

	var opts []SessionConfigOptionValue
	seen := make(map[string]int, len(choices)+2)
	add := func(id, name string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		if strings.TrimSpace(name) == "" {
			name = id
		}
		seen[id] = len(opts)
		opts = append(opts, SessionConfigOptionValue{Value: id, Name: name})
	}
	for _, c := range choices {
		add(c.ID, c.Label)
	}
	// The current and pending ids are always advertised, even when the catalog
	// does not list them.
	add(snap.Model.ID, snap.Model.ID)
	if pending != "" {
		add(pending, pending)
	}
	if len(opts) > maxModelOptions {
		kept := make([]SessionConfigOptionValue, 0, 101)
		kept = append(kept, opts[:maxModelOptions-1]...)
		inKept := make(map[string]bool, len(kept))
		for _, v := range kept {
			inKept[v.Value] = true
		}
		for _, want := range []string{snap.Model.ID, pending} {
			if want != "" && !inKept[want] {
				if i, ok := seen[want]; ok {
					kept = append(kept, opts[i])
				} else {
					kept = append(kept, SessionConfigOptionValue{Value: want, Name: want})
				}
			}
		}
		opts = kept
	}
	return SessionConfigOption{
		ID:           ConfigIDModel,
		Name:         "Model",
		Category:     ConfigCategoryModel,
		Type:         ConfigTypeSelect,
		CurrentValue: current,
		Options:      opts,
	}
}

// thinkingChoices is the seven reasoning-effort levels in display order.
func thinkingChoices() []SessionConfigOptionValue {
	return []SessionConfigOptionValue{
		{Value: ThinkingOff, Name: "Off"},
		{Value: ThinkingMinimal, Name: "Minimal"},
		{Value: ThinkingLow, Name: "Low"},
		{Value: ThinkingMedium, Name: "Medium"},
		{Value: ThinkingHigh, Name: "High"},
		{Value: ThinkingXHigh, Name: "XHigh"},
		{Value: ThinkingMax, Name: "Max"},
	}
}

// validThinkingValue reports whether v is one of the seven levels.
func validThinkingValue(v string) bool {
	for _, choice := range thinkingChoices() {
		if choice.Value == v {
			return true
		}
	}
	return false
}

// thinkingConfigOption renders the `thinking` select (spec §3.11): the current
// value comes from Pending else Model, falling back to "off" so it is always in
// the option set.
func thinkingConfigOption(snap agenthost.Snapshot) SessionConfigOption {
	current := ""
	if snap.Pending != nil && snap.Pending.Thinking != "" {
		current = string(snap.Pending.Thinking)
	} else if snap.Model.Thinking != "" {
		current = string(snap.Model.Thinking)
	}
	if current == "" {
		current = ThinkingOff
	}
	return SessionConfigOption{
		ID:           ConfigIDThinking,
		Name:         "Thinking",
		Category:     ConfigCategoryThoughtLevel,
		Type:         ConfigTypeSelect,
		CurrentValue: current,
		Options:      thinkingChoices(),
	}
}

// configOptions renders the complete list (mode, model, thinking).
func (s *session) configOptions(ctx context.Context) []SessionConfigOption {
	snap := s.host.Snapshot()
	return []SessionConfigOption{
		s.modeConfigOption(),
		s.modelConfigOption(ctx, snap),
		thinkingConfigOption(snap),
	}
}

// setMode switches the session mode (spec §3.11): default restores the initial
// deny value, plan forces deny; --read-only refuses to leave plan. Mode is
// in-memory state (never persisted in the session file).
func (s *session) setMode(modeID string) error {
	s.lifeMu.Lock()
	if e := s.admitLocked(); e != nil {
		s.lifeMu.Unlock()
		return e
	}
	switch modeID {
	case ModeDefault:
		if s.readOnly {
			s.lifeMu.Unlock()
			return errInvalidParams("mode %q is not available in read-only mode", modeID)
		}
	case ModePlan:
	default:
		s.lifeMu.Unlock()
		return errInvalidParams("unknown mode %q", modeID)
	}
	s.mode = modeID
	deny := s.initialDeny || modeID == ModePlan
	host := s.host
	s.lifeMu.Unlock()

	host.SetDenySideEffects(deny)
	s.emitUpdate(CurrentModeUpdateNotification{SessionUpdate: UpdateCurrentMode, CurrentModeID: modeID})
	return nil
}

// setConfigOption handles session/set_config_option (spec §3.11).
func (s *session) setConfigOption(ctx context.Context, configID, value string) ([]SessionConfigOption, error) {
	if err := s.admit(); err != nil {
		return nil, err
	}
	switch configID {
	case ConfigIDMode:
		if err := s.setMode(value); err != nil {
			return nil, err
		}
		return s.configOptions(ctx), nil
	case ConfigIDModel:
		return s.setModelOption(ctx, value)
	case ConfigIDThinking:
		return s.setThinkingOption(ctx, value)
	default:
		return nil, errInvalidParams("unknown configId %q", configID)
	}
}

// setModelOption validates the value against the advertised model options,
// calls SetModel and verifies the snapshot actually moved (spec §3.11).
func (s *session) setModelOption(ctx context.Context, value string) ([]SessionConfigOption, error) {
	snap := s.host.Snapshot()
	advertised := s.modelConfigOption(ctx, snap)
	found := false
	for _, opt := range advertised.Options {
		if opt.Value == value {
			found = true
			break
		}
	}
	if !found {
		return nil, errInvalidParams("model %q is not an available option", value)
	}
	host := s.host
	if _, err := host.SetModel(ctx, value); err != nil {
		switch {
		case errors.Is(err, agenthost.ErrBusy):
			return nil, errSessionBusy("session is busy")
		case errors.Is(err, agenthost.ErrClosed):
			return nil, errResourceNotFound(s.id)
		case errors.Is(err, agenthost.ErrModelUnresolvable):
			return nil, errInvalidParams("model %q cannot be resolved", value)
		default:
			return nil, errInternal(err.Error())
		}
	}
	after := host.Snapshot()
	effective := after.Model.ID
	if after.Pending != nil && after.Pending.ID != "" {
		effective = after.Pending.ID
	}
	if effective != value {
		return nil, errInvalidParams("model %q did not take effect (host reports %q)", value, effective)
	}
	return s.configOptions(ctx), nil
}

// setThinkingOption validates the level against the seven enums, calls
// SetThinking and returns the refreshed config options (spec §3.11).
func (s *session) setThinkingOption(ctx context.Context, value string) ([]SessionConfigOption, error) {
	if !validThinkingValue(value) {
		return nil, errInvalidParams("invalid thinking level %q", value)
	}
	host := s.host
	if _, err := host.SetThinking(ctx, agentcore.ThinkingLevel(value)); err != nil {
		switch {
		case errors.Is(err, agenthost.ErrBusy):
			return nil, errSessionBusy("session is busy")
		case errors.Is(err, agenthost.ErrClosed):
			return nil, errResourceNotFound(s.id)
		case errors.Is(err, agenthost.ErrInvalidThinking):
			return nil, errInvalidParams("invalid thinking level %q", value)
		default:
			return nil, errInternal(err.Error())
		}
	}
	return s.configOptions(ctx), nil
}

// ---------------------------------------------------------------------------
// interactions (spec §3.1 outbound cancellation, §4.3)
// ---------------------------------------------------------------------------

// activeWaiter returns the currently active prompt waiter, if any.
func (s *session) activeWaiter() *promptWaiter {
	s.promptMu.Lock()
	defer s.promptMu.Unlock()
	return s.promptActive
}

// registerInteraction records a pending outbound interaction against the active
// waiter and returns the unregister function (idempotent).
//
// The registration is re-checked against the cancel/close state: a cancel
// (or session/close) may settle in the window between the request going out on
// the wire and this function storing the interaction. Such a sweep already
// ran — it could not see an interaction that did not exist yet — so without the
// re-check the wait would never be woken and the permission/question request
// would hang forever (the ACP adapter has no timeout by design, spec §3.9).
func (s *session) registerInteraction(id jsonrpc.ID, cancel context.CancelFunc) func() {
	w := s.activeWaiter()
	pi := &pendingInteraction{waiter: w, id: id, cancel: cancel}
	s.interMu.Lock()
	s.outbound[pi] = struct{}{}
	s.interMu.Unlock()
	if s.interactionAlreadyCancelled(w) && s.withdrawInteraction(pi) {
		s.cancelInteractionNow(pi)
	}
	return func() {
		s.interMu.Lock()
		delete(s.outbound, pi)
		s.interMu.Unlock()
	}
}

// interactionAlreadyCancelled reports whether a cancel decision for w's run, or
// the session's close, has already settled — or whether w is gone altogether,
// in which case no run can ever cancel this interaction and it would wait
// forever. Both the cancel decision and the close publish their state before
// they sweep the interaction registry, so an interaction registered afterwards
// always observes it here.
func (s *session) interactionAlreadyCancelled(w *promptWaiter) bool {
	if w == nil {
		// No active prompt: the run that asked is already over (the pump cleared
		// promptActive), so nothing is left that could ever cancel this request.
		return true
	}
	s.promptMu.Lock()
	done := w.finished || w.cancelConfirmed
	s.promptMu.Unlock()
	if done {
		return true
	}
	return s.isClosingOrClosed()
}

// errNoActiveRun is the fail-closed refusal of an interactive request asked
// while no run is active: there is nobody left to answer it and no run whose
// cancellation could withdraw it, so it is refused instead of hanging forever
// (the ACP adapter waits with no timeout by design, spec §3.9, §3.10).
var errNoActiveRun = errors.New("acp: no active run owns this interactive request")

// requireActiveRun refuses an interactive request (permission or question) that
// has no active run to attach it to. The approver/prompter is only ever invoked
// from inside a run, so this fires only when the run has already ended (its
// waiter settled) — the case where an outbound request would otherwise wait for
// an answer that can never be used. Checking here keeps the request off the
// wire entirely; registerInteraction re-checks after the send, for the window in
// which the run settles while the request is travelling.
func (s *session) requireActiveRun() error {
	if s.interactionAlreadyCancelled(s.activeWaiter()) {
		return errNoActiveRun
	}
	return nil
}

// withdrawInteraction removes pi from the registry and reports whether this
// caller is the one that took it (a concurrent sweep may have won the race).
func (s *session) withdrawInteraction(pi *pendingInteraction) bool {
	s.interMu.Lock()
	_, present := s.outbound[pi]
	delete(s.outbound, pi)
	s.interMu.Unlock()
	return present
}

// cancelInteractionNow wakes one interaction this session has just withdrawn:
// its wait context is cancelled and the client gets a best-effort
// $/cancel_request naming the outbound id.
func (s *session) cancelInteractionNow(pi *pendingInteraction) {
	if pi.cancel != nil {
		pi.cancel()
	}
	if s.conn == nil || pi.id == (jsonrpc.ID{}) {
		return
	}
	raw, err := json.Marshal(pi.id)
	if err != nil {
		return
	}
	// Best-effort: a closed connection returns ErrClosed, which is ignored.
	_ = s.conn.Notify(MethodCancelRequest, CancelRequestNotification{RequestID: raw})
}

// cancelInteractions sends a best-effort $/cancel_request naming each pending
// outbound interaction that belongs to w and cancels its wait context
// (spec §3.1). Interactions of other runs are untouched; an interaction that
// already finished is simply gone from the registry.
func (s *session) cancelInteractions(w *promptWaiter) {
	if w == nil {
		return
	}
	s.cancelMatchingInteractions(func(pi *pendingInteraction) bool { return pi.waiter == w })
}

// cancelAllInteractions is the close/shutdown sweep: every pending interactive
// request is refused and withdrawn best-effort.
func (s *session) cancelAllInteractions() {
	s.cancelMatchingInteractions(func(*pendingInteraction) bool { return true })
}

func (s *session) cancelMatchingInteractions(match func(*pendingInteraction) bool) {
	s.interMu.Lock()
	var pending []*pendingInteraction
	for pi := range s.outbound {
		if match(pi) {
			pending = append(pending, pi)
			delete(s.outbound, pi)
		}
	}
	s.interMu.Unlock()
	for _, pi := range pending {
		s.cancelInteractionNow(pi)
	}
}

// ---------------------------------------------------------------------------
// prompt FIFO queue and dispatcher (spec §3.5, §4.2)
// ---------------------------------------------------------------------------

// prompt submits one prompt and waits for its result. seq is the read loop's
// arrival ticket: the waiter is inserted in ticket order, so same-session
// prompts queue exactly in the order the connection received them regardless of
// goroutine scheduling (spec §3.5 step 2).
func (s *session) prompt(ctx context.Context, blocks []ContentBlock, seq uint64) (PromptResponse, error) {
	content, display, err := translatePrompt(blocks)
	if err != nil {
		return PromptResponse{}, err
	}
	w := &promptWaiter{
		content: content,
		display: display,
		done:    make(chan struct{}),
	}

	// Admission and queueing happen under one lifeMu hold (lock order
	// lifeMu → promptMu), so an active session/load cannot pass its
	// "idle with an empty queue" check between this prompt being admitted and
	// its waiter entering the queue (spec §4.2).
	s.lifeMu.Lock()
	if e := s.admitLocked(); e != nil {
		s.lifeMu.Unlock()
		return PromptResponse{}, e
	}
	if s.firstPrompt == "" && display != "" {
		// The preview session/list shows before the session has a file of its
		// own (spec §3.12). It is captured once, under the same lifeMu hold as
		// the admission check, so a list page can never see it change.
		s.firstPrompt = display
	}
	s.promptMu.Lock()
	// The queue key IS the read-loop arrival sequence: never renumber it. A
	// prompt whose body finishes decoding late must still sort ahead of a later
	// arrival (spec §3.5 step 2); a "make it monotonic" bump would put it behind
	// the very prompt it arrived before.
	ticket := seq
	w.ticket = ticket
	// The read loop's arrival ticket is consumed here, so the dispatcher stops
	// treating this prompt as "still being decoded" and can let the queue
	// through.
	arrival := s.claimArrival(seq)
	if arrival == arrivalCancelled {
		// A session/cancel arrived after this prompt did, while its body was
		// still being decoded: it is cancelled like any other queued prompt and
		// never reaches the host (spec §3.5).
		w.cancelled = true
		w.cancelRequested = true
		s.finalizeWaiterLocked(w)
		s.maybeStartDispatcherLocked()
	} else {
		s.insertWaiterLocked(w)
		s.maybeStartDispatcherLocked()
	}
	s.promptMu.Unlock()
	s.lifeMu.Unlock()

	// Wait for the settlement. The request context going away is the inbound
	// $/cancel_request (or a closing connection): it cancels only this waiter.
	var res promptResult
	select {
	case <-w.done:
		res = w.result
	case <-ctx.Done():
		s.cancelPromptWaiter(w)
		<-w.done
		res = w.result
	}
	if res.isErr {
		return PromptResponse{}, res.err
	}
	return PromptResponse{StopReason: res.stopReason}, nil
}

// isClosingOrClosed reports whether the close path has taken the session over.
func (s *session) isClosingOrClosed() bool {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	return s.state == stateClosing || s.state == stateClosed
}

// ---------------------------------------------------------------------------
// read-loop arrival bookkeeping (spec §3.5 step 2, §4.2)
// ---------------------------------------------------------------------------

// announceArrival records that the read loop has accepted a session/prompt with
// arrival sequence seq for this session, before the request's handler goroutine
// starts. It runs on the read loop, so it only touches a map: no host call, no
// decode, no blocking. A prompt the read loop has accepted may not be
// dispatched while an earlier accepted prompt is still being decoded.
func (s *session) announceArrival(seq uint64) {
	s.arrivalMu.Lock()
	if s.arrivals == nil {
		s.arrivals = make(map[uint64]arrivalState)
	}
	s.arrivals[seq] = arrivalDecoding
	s.arrivalMu.Unlock()
}

// claimArrival consumes an arrival ticket when its waiter enters the queue (or
// is cancelled on arrival). It reports the state the ticket was in, or 0 when
// the ticket was never announced (a prompt driven directly by a test).
func (s *session) claimArrival(seq uint64) arrivalState {
	s.arrivalMu.Lock()
	state := s.arrivals[seq]
	delete(s.arrivals, seq)
	s.arrivalMu.Unlock()
	return state
}

// releaseArrival drops a ticket whose request failed before its waiter reached
// the queue (bad params, unknown session, busy). Without the release the
// dispatcher would wait forever for a prompt that will never be queued. It
// wakes the dispatcher when the ticket was still outstanding, because a queued
// prompt may have been held back by it.
func (s *session) releaseArrival(seq uint64) {
	s.arrivalMu.Lock()
	_, present := s.arrivals[seq]
	delete(s.arrivals, seq)
	s.arrivalMu.Unlock()
	if present {
		s.kickDispatcher()
	}
}

// ticketReady reports whether no earlier session/prompt is still being decoded,
// which is what makes the waiter with this ticket the one the read loop saw
// first among the ones not dispatched yet.
func (s *session) ticketReady(ticket uint64) bool {
	s.arrivalMu.Lock()
	defer s.arrivalMu.Unlock()
	for t := range s.arrivals {
		if t < ticket {
			return false
		}
	}
	return true
}

// cancelArrivals marks every prompt the read loop has already accepted for this
// session as cancelled: a session/cancel cancels the session's active run and
// its queued prompts, and a prompt that arrived before the cancel belongs to
// that set even when its body is still being decoded (spec §3.5). Prompts that
// arrive afterwards are unaffected.
func (s *session) cancelArrivals() {
	s.arrivalMu.Lock()
	for t, st := range s.arrivals {
		if st == arrivalDecoding {
			s.arrivals[t] = arrivalCancelled
		}
	}
	s.arrivalMu.Unlock()
}

// kickDispatcher restarts the dispatcher after the arrival a queued prompt was
// waiting on has resolved (its waiter was queued, or its request failed).
// It takes lifeMu before promptMu (the fixed order) so a close that already
// took the session over is observed without reading its state under promptMu.
func (s *session) kickDispatcher() {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if s.state == stateClosing || s.state == stateClosed {
		return
	}
	s.promptMu.Lock()
	s.maybeStartDispatcherLocked()
	s.promptMu.Unlock()
}

// maybeStartDispatcherLocked starts the per-session dispatcher when it is not
// running. The caller holds promptMu.
func (s *session) maybeStartDispatcherLocked() {
	if s.dispatcherRunning {
		return
	}
	s.dispatcherRunning = true
	go s.dispatchLoop()
}

// insertWaiterLocked puts w into the FIFO queue at its ticket position: the
// first waiter whose ticket is larger, or the tail when none is. Tickets are the
// read loop's arrival sequence, so they are unique and a late arrival always
// sorts behind every earlier one; the search is stable because no two waiters
// share a ticket (spec §3.5 step 2, §4.2). The queue is short by design, so the
// O(n) shift is cheaper than a heap. The caller holds promptMu.
func (s *session) insertWaiterLocked(w *promptWaiter) {
	idx := sort.Search(len(s.promptQueue), func(i int) bool { return s.promptQueue[i].ticket > w.ticket })
	s.promptQueue = append(s.promptQueue, nil)
	copy(s.promptQueue[idx+1:], s.promptQueue[idx:])
	s.promptQueue[idx] = w
}

// dispatchLoop drains the FIFO queue one waiter at a time (spec §4.2).
func (s *session) dispatchLoop() {
	for {
		s.promptMu.Lock()
		if s.promptActive != nil || len(s.promptQueue) == 0 {
			s.dispatcherRunning = false
			s.promptMu.Unlock()
			return
		}
		w := s.promptQueue[0]
		if !s.ticketReady(w.ticket) {
			// An earlier prompt for this session has arrived at the read loop
			// but is still being decoded: it must be dispatched first (spec
			// §3.5 step 2). Stop and let its arrival resolve — queueing its
			// waiter or failing its request both restart the dispatcher.
			s.dispatcherRunning = false
			s.promptMu.Unlock()
			return
		}
		s.promptQueue = s.promptQueue[1:]
		if w.finished || w.cancelled {
			s.promptMu.Unlock()
			continue
		}
		s.promptActive = w
		w.submitting = true
		s.promptMu.Unlock()

		s.dispatchWaiter(w)

		// FIFO serial: the next prompt is dispatched only once this waiter has
		// settled (Done recorded and the decision barrier lifted), which also
		// means all of its session/update frames went out first.
		<-w.done
	}
}

// waitHostIdle waits until the host's derived state is idle (spec §3.5 step 4):
// !Busy && !Running && !ShellBusy && !Gate.Active && !Reload.InProgress. The
// display-only Operation is never consulted. It returns false when the waiter
// was cancelled or the bounded wait expired (the waiter is settled in that
// case).
func (s *session) waitHostIdle(w *promptWaiter) bool {
	deadline := time.Now().Add(hostIdleTimeout)
	for {
		s.promptMu.Lock()
		if w.finished {
			s.promptMu.Unlock()
			return false
		}
		if w.cancelled || w.cancelRequested {
			w.cancelRequested = true
			s.finalizeWaiterLocked(w)
			s.promptMu.Unlock()
			return false
		}
		s.promptMu.Unlock()

		snap := s.host.Snapshot()
		if !snap.Busy && !snap.Running && !snap.ShellBusy && !snap.Gate.Active && !snap.Reload.InProgress {
			return true
		}
		if !time.Now().Before(deadline) {
			s.promptMu.Lock()
			if !w.finished {
				w.failErr = errSessionBusy("host did not become idle in time")
				s.finalizeWaiterLocked(w)
			}
			s.promptMu.Unlock()
			return false
		}
		select {
		case <-w.done:
			return false
		case <-time.After(hostIdlePoll):
		}
	}
}

// dispatchWaiter submits one waiter to the host and settles the submit-side
// outcomes (spec §3.5 step 4, §4.2). It never holds promptMu across a host
// call.
func (s *session) dispatchWaiter(w *promptWaiter) {
	if !s.waitHostIdle(w) {
		return
	}
	// Last cancel check before the host sees the prompt.
	s.promptMu.Lock()
	if w.finished {
		s.promptMu.Unlock()
		return
	}
	if w.cancelled || w.cancelRequested {
		w.cancelRequested = true
		s.finalizeWaiterLocked(w)
		s.promptMu.Unlock()
		return
	}
	s.promptMu.Unlock()

	res, err := s.host.Submit(context.Background(), agenthost.SubmitRequest{
		Content: w.content,
		Display: w.display,
		NoQueue: true,
	})

	s.promptMu.Lock()
	switch {
	case w.finished:
		// The pump already saw Done and settled the waiter (a natural end that
		// raced the submit return): keep that real result.
		s.promptMu.Unlock()
		return
	case err != nil:
		w.submitting = false
		if w.cancelRequested {
			// The run never started; the cancel wins.
			s.finalizeWaiterLocked(w)
		} else {
			w.failErr = mapSubmitError(err, s.id)
			s.finalizeWaiterLocked(w)
		}
		s.promptMu.Unlock()
		return
	case res.State == agenthost.SubmitStarted:
		w.runID = res.RunID
		w.running = true
		w.submitting = false
		becomeOwner := false
		if w.cancelRequested {
			// The cancel arrived while Submit was in flight (the submitting
			// window): the dispatcher becomes the owner and cancels the run it
			// just started, unless another owner already settled the decision.
			becomeOwner = s.beginCancelLocked(w)
		}
		s.promptMu.Unlock()
		if becomeOwner {
			s.settleCancelOwner(w, res.RunID)
		}
		return
	case res.State == agenthost.SubmitQueued:
		// NoQueue must never queue. Belt-and-braces: withdraw immediately and
		// fail the prompt. Never wait for the queue, never match by content.
		w.submitting = false
		s.promptMu.Unlock()
		withdrawer, hasCap := s.host.(queueWithdrawer)
		withdrawn := false
		if hasCap {
			withdrawn = withdrawer.WithdrawQueued(res.QueueID)
		}
		s.promptMu.Lock()
		if w.finished {
			s.promptMu.Unlock()
			return
		}
		switch {
		case w.cancelRequested || w.cancelled:
			s.finalizeWaiterLocked(w)
		case !hasCap:
			diag.Diagf("acp: session %s: host queued a NoQueue prompt and does not implement WithdrawQueued", s.id)
			w.failErr = errInternal("host queued a prompt submitted with NoQueue and cannot withdraw it")
			s.finalizeWaiterLocked(w)
		case !withdrawn:
			diag.Diagf("acp: session %s: host queued a NoQueue prompt and withdrawal failed (queue id %d)", s.id, res.QueueID)
			w.failErr = errInternal("host queued a prompt submitted with NoQueue and the withdrawal failed")
			s.finalizeWaiterLocked(w)
		default:
			w.failErr = errSessionBusy("session is busy")
			s.finalizeWaiterLocked(w)
		}
		s.promptMu.Unlock()
		return
	case res.State == agenthost.SubmitAwaitingReload:
		// Under NoQueue and without a Reloader this is unreachable; treat it as
		// a host contract violation (there is no queue id to withdraw).
		diag.Diagf("acp: session %s: host parked a NoQueue prompt in a reload payload (contract violation)", s.id)
		w.submitting = false
		if !w.finished {
			w.failErr = errInternal("host parked the prompt awaiting a reload")
			s.finalizeWaiterLocked(w)
		}
		s.promptMu.Unlock()
		return
	default: // SubmitRefused
		w.submitting = false
		if w.cancelRequested {
			s.finalizeWaiterLocked(w)
		} else {
			w.failErr = mapSubmitError(err, s.id)
			s.finalizeWaiterLocked(w)
		}
		s.promptMu.Unlock()
		return
	}
}

// beginCancelLocked claims the cancel decision for w. The caller holds promptMu.
// It returns false when another owner already owns (or settled) the decision;
// in that case the caller only records cancelRequested and returns.
func (s *session) beginCancelLocked(w *promptWaiter) bool {
	if w.cancelPending || w.cancelDecided || w.finished {
		return false
	}
	w.cancelPending = true
	if w.cancelSettled == nil {
		w.cancelSettled = make(chan struct{})
	}
	return true
}

// settleCancelOwner finishes a cancel decision: it calls CancelDetailed off the
// lock, confirms only when the stopped operation is this waiter's run, cancels
// this run's pending interactions, lifts the barrier and finalizes when the
// pump already recorded Done (spec §3.5 step 6, R3-01).
func (s *session) settleCancelOwner(w *promptWaiter, runID string) {
	res := s.host.CancelDetailed()
	confirmed := res.Stopped && res.Operation == agenthost.CancelOpRun && runID != "" && res.RunID == runID
	if confirmed {
		// The flag is published before the sweep: registerInteraction re-checks
		// it, so an interaction whose outbound request went on the wire while
		// this decision was being taken is withdrawn instead of waiting
		// forever (the sweep cannot see what was not yet registered, §3.1).
		s.promptMu.Lock()
		w.cancelConfirmed = true
		s.promptMu.Unlock()
		// Cancel this run's pending interactive outbound requests (§3.1).
		s.cancelInteractions(w)
	}

	s.promptMu.Lock()
	w.cancelDecided = true
	w.cancelPending = false
	if w.cancelSettled != nil {
		close(w.cancelSettled)
		w.cancelSettled = nil
	}
	if w.doneRecorded && !w.finished {
		s.finalizeWaiterLocked(w)
	}
	s.promptMu.Unlock()
}

// cancelSession is the session-level cancel (spec §3.5 session/cancel): every
// queued waiter returns cancelled immediately, the active waiter is marked, and
// a running active waiter's cancel decision is taken by this caller as the
// owner. A submitting waiter is only marked: the dispatcher owns its cancel
// once Submit returns. No prompt becomes cancelled without a decision.
func (s *session) cancelSession() {
	// Prompts the read loop already accepted but whose handlers are still
	// decoding are part of this cancel too: they arrived before it. Marked
	// before the queue sweep so a prompt that claims its ticket concurrently is
	// cancelled on arrival rather than slipping through.
	s.cancelArrivals()

	s.promptMu.Lock()
	queued := s.promptQueue
	s.promptQueue = nil
	for _, w := range queued {
		if w.finished {
			continue
		}
		w.cancelled = true
		w.cancelRequested = true
		s.finalizeWaiterLocked(w)
	}
	var (
		active *promptWaiter
		owner  bool
		runID  string
	)
	if w := s.promptActive; w != nil && !w.finished {
		w.cancelRequested = true
		if w.running && w.runID != "" {
			if s.beginCancelLocked(w) {
				active = w
				owner = true
				runID = w.runID
			}
		}
	}
	s.promptMu.Unlock()

	if owner {
		s.settleCancelOwner(active, runID)
	}
}

// cancelPromptWaiter is the request-scoped cancel (spec §3.5 $/cancel_request):
// it targets exactly one waiter. A queued waiter is removed and settled
// cancelled without touching the host; a running one gets its own cancel
// owner decision; a submitting one is only marked (the dispatcher takes over).
func (s *session) cancelPromptWaiter(w *promptWaiter) {
	if w == nil {
		return
	}
	s.promptMu.Lock()
	if w.finished {
		s.promptMu.Unlock()
		return
	}
	w.cancelRequested = true
	// Queued: remove and settle without any host call.
	for i, q := range s.promptQueue {
		if q != w {
			continue
		}
		copy(s.promptQueue[i:], s.promptQueue[i+1:])
		s.promptQueue[len(s.promptQueue)-1] = nil
		s.promptQueue = s.promptQueue[:len(s.promptQueue)-1]
		w.cancelled = true
		s.finalizeWaiterLocked(w)
		s.promptMu.Unlock()
		return
	}
	var (
		owner bool
		runID string
	)
	if w.running && w.runID != "" && s.promptActive == w {
		if s.beginCancelLocked(w) {
			owner = true
			runID = w.runID
		}
	}
	s.promptMu.Unlock()
	if owner {
		s.settleCancelOwner(w, runID)
	}
}

// finalizeWaiterLocked computes the waiter's result exactly once (spec §3.5
// step 6) and wakes every observer. The caller holds promptMu.
func (s *session) finalizeWaiterLocked(w *promptWaiter) {
	if w.finished {
		return
	}
	w.finished = true
	var res promptResult
	switch {
	case w.failErr != nil:
		res = promptResult{isErr: true, err: w.failErr}
	case w.doneErr != nil:
		if w.cancelConfirmed {
			res = promptResult{stopReason: StopReasonCancelled}
		} else {
			res = promptResult{isErr: true, err: errInternal(w.doneErr.Error())}
		}
	case w.cancelConfirmed || w.lastStop == agentcore.StopReasonAborted || !w.hadTurnEnd:
		res = promptResult{stopReason: StopReasonCancelled}
	case w.lastStop == agentcore.StopReasonError:
		msg := sanitizeErrorMessage(w.lastErrMsg)
		if msg == "" {
			msg = "run failed"
		}
		res = promptResult{isErr: true, err: rpcError(CodeInternalError, msg)}
	case w.lastStop == agentcore.StopReasonLength:
		res = promptResult{stopReason: StopReasonMaxTokens}
	default: // end_turn, tool_use, empty
		res = promptResult{stopReason: StopReasonEndTurn}
	}
	if w.saveWarning != nil {
		diag.Diagf("acp: session %s: run finished with a session save warning: %v", s.id, w.saveWarning)
	}
	w.result = res
	if s.promptActive == w {
		s.promptActive = nil
	}
	if w.cancelSettled != nil {
		close(w.cancelSettled)
		w.cancelSettled = nil
	}
	close(w.done)
}

// failAllWaitersLocked settles every queued waiter and the active one as
// cancelled (the pump terminal path, spec §4.2).
func (s *session) failAllWaitersLocked() {
	queued := s.promptQueue
	s.promptQueue = nil
	for _, w := range queued {
		if w.finished {
			continue
		}
		w.cancelled = true
		w.cancelRequested = true
		s.finalizeWaiterLocked(w)
	}
	if w := s.promptActive; w != nil && !w.finished {
		w.cancelRequested = true
		w.cancelPending = false
		w.cancelConfirmed = true
		s.finalizeWaiterLocked(w)
	}
}

// ---------------------------------------------------------------------------
// event pump and translation (spec §3.6, §4.2)
// ---------------------------------------------------------------------------

// pumpLoop consumes the host event stream until it closes or the pump is
// stopped. It never calls a blocking host method (Snapshot is not even consulted
// here) and it treats the Events channel closing as a terminal state: `Done`
// does not have to arrive (spec §4.2 terminal rules).
func (s *session) pumpLoop() {
	defer s.finishPump()
	events := s.host.Events()
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				s.terminatePump()
				return
			}
			s.handleEvent(ev)
		case <-s.pumpStop:
			s.terminatePump()
			return
		}
	}
}

// stopPump asks the pump to exit (idempotent).
func (s *session) stopPump() {
	s.pumpStopOnce.Do(func() { close(s.pumpStop) })
}

// terminatePump is the pump's terminal state: unfinished cards become failed,
// pending interactions are withdrawn, every waiter settles cancelled, and the
// queue is released.
func (s *session) terminatePump() {
	s.cancelAllInteractions()
	s.failOpenCards("run ended before the tool completed")
	s.promptMu.Lock()
	s.failAllWaitersLocked()
	s.promptMu.Unlock()
}

// handleEvent dispatches one host event frame.
func (s *session) handleEvent(ev agenthost.Event) {
	switch e := ev.(type) {
	case agenthost.RunStarted:
		s.markRunning()
		s.resetTurnState(e.RunID)
		s.promptMu.Lock()
		if w := s.promptActive; w != nil && !w.finished && w.runID == "" {
			w.runID = e.RunID
			w.running = true
			w.submitting = false
		}
		s.promptMu.Unlock()
	case agenthost.TextDelta:
		s.ensureRun(e.RunID)
		if e.Delta == "" {
			return
		}
		s.turn.text += e.Delta
		s.emitUpdate(AgentMessageChunkUpdate{
			SessionUpdate: UpdateAgentMessageChunk,
			Content:       ContentBlock{Type: ContentTypeText, Text: e.Delta},
			MessageID:     messageID(s.turn.runID, s.turn.turnIndex),
		})
	case agenthost.ThinkingDelta:
		s.ensureRun(e.RunID)
		delta, next, send := thinkingDelta(s.turn.thinking, e.Text)
		s.turn.thinking = next
		if send && delta != "" {
			s.emitUpdate(AgentThoughtChunkUpdate{
				SessionUpdate: UpdateAgentThoughtChunk,
				Content:       ContentBlock{Type: ContentTypeText, Text: delta},
				MessageID:     messageID(s.turn.runID, s.turn.turnIndex),
			})
		}
	case agenthost.ToolStart:
		s.ensureRun(e.RunID)
		s.handleToolStart(e)
	case agenthost.ToolEnd:
		s.ensureRun(e.RunID)
		s.handleToolEnd(e)
	case agenthost.TurnEnd:
		s.ensureRun(e.RunID)
		s.handleTurnEnd(e)
	case agenthost.Telemetry:
		window := e.Ev.ContextWindow
		if window <= 0 {
			return
		}
		used := e.Ev.ContextTokens
		if used < 0 {
			used = 0
		}
		s.emitUpdate(UsageUpdateNotification{
			SessionUpdate: UpdateUsage,
			Used:          int64(used),
			Size:          int64(window),
		})
	case agenthost.Done:
		s.handleDone(e)
	case agenthost.Notice:
		if s.supportsNotices() {
			s.emitUpdate(NoticeUpdateNotification{
				SessionUpdate: UpdateNotice,
				Severity:      NoticeSeverityWarning,
				Title:         noticeTitle(e.Text),
			})
		} else {
			diag.Diagf("acp: session %s: notice dropped (client did not declare session.notices): %s", s.id, e.Text)
		}
	case agenthost.ReloadNotice:
		diag.Diagf("acp: session %s: reload notice ignored: %s", s.id, e.Text)
	default:
		// ViewChanged, QueueUpdate, SubAgentProgress, SubAgentEnd,
		// CompactionStart, CompactionProgress, Compaction: deliberately not
		// mapped in the baseline
		// (spec §3.6).
	}
}

// supportsNotices reports whether the client declared session.notices.
func (s *session) supportsNotices() bool {
	if s.server == nil {
		return false
	}
	return s.server.clientSupportsNotices()
}

// supportsElicitation reports whether the client declared form elicitation.
func (s *session) supportsElicitation() bool {
	if s.server == nil {
		return false
	}
	return s.server.clientSupportsFormElicitation()
}

// resetTurnState starts a fresh run's translation cursor.
func (s *session) resetTurnState(runID string) {
	s.turn = turnState{runID: runID}
	// A new run starts with a clean card map: the previous run's cards were all
	// finalized at its Done (or terminatePump), and keeping them would only make
	// a reused tool-call id look finalized. Only finalized cards are dropped: a
	// card that is still pending cannot belong to the previous run (Done failed
	// every open card), it was announced by a permission request for THIS run
	// whose approval arrived before the pump processed RunStarted — dropping it
	// would announce the same tool call twice, which spec §3.6 forbids.
	s.emitMu.Lock()
	for id, card := range s.cards {
		if card.finalized {
			delete(s.cards, id)
		}
	}
	s.emitMu.Unlock()
}

// ensureRun keeps the translation cursor on the run the frame names. A frame
// for a run the pump has not seen start (a fake host in a test, or a missed
// RunStarted) opens a fresh cursor rather than mis-attributing deltas.
func (s *session) ensureRun(runID string) {
	if runID == "" || s.turn.runID == runID {
		return
	}
	s.resetTurnState(runID)
}

// handleToolStart opens a tool card: tool_call the first time, tool_call_update
// when a permission request already announced the card (spec §3.6).
//
// The card state is advanced under emitMu and the frame is written after the
// lock is released through the emit gate (emitUpdate): the gate may pause
// writes during an active session/load replay and back-pressure on a full
// buffer, and an emitter must not hold emitMu while it waits (the replay flush
// needs emitMu to drain the buffer). The pump is the only goroutine that
// advances a card past its permission announcement, and it emits in program
// order, so the per-card write order is unchanged.
func (s *session) handleToolStart(e agenthost.ToolStart) {
	title := toolTitle(e.Name, e.Input, e.RawArgs)
	kind := toolKind(e.Name)
	rawInput := toolRawInput(e.Input, e.RawArgs)
	locs := toolLocations(s.cwd, e.Input)
	patch := ToolCallUpdate{
		ToolCallID: e.ID,
		Title:      title,
		Kind:       kind,
		Status:     ToolStatusInProgress,
		RawInput:   rawInput,
		Locations:  locs,
	}

	var update SessionUpdate
	s.emitMu.Lock()
	card := s.cardLocked(e.ID)
	switch {
	case !card.emitted:
		card.emitted = true
		update = ToolCallUpdateNotification{SessionUpdate: UpdateToolCall, ToolCallUpdate: patch}
	case card.finalized:
		diag.Diagf("acp: session %s: duplicate ToolStart for finalized tool call %s ignored", s.id, e.ID)
	default:
		update = ToolCallPatchNotification{SessionUpdate: UpdateToolCallUpdate, ToolCallUpdate: patch}
	}
	s.emitMu.Unlock()
	if update != nil {
		s.emitUpdate(update)
	}
}

// handleToolEnd closes a tool card with completed/failed and the (truncated)
// result content (spec §3.6). Card state is advanced under emitMu; the frame
// goes out through the emit gate afterwards, like handleToolStart.
func (s *session) handleToolEnd(e agenthost.ToolEnd) {
	status := ToolStatusFailed
	if e.OK {
		status = ToolStatusCompleted
	}
	content := toolResultContent(e.Result)
	patch := ToolCallUpdate{
		ToolCallID: e.ID,
		Status:     status,
		Content:    content,
	}

	var update SessionUpdate
	s.emitMu.Lock()
	card := s.cardLocked(e.ID)
	if card.finalized {
		diag.Diagf("acp: session %s: duplicate ToolEnd for finalized tool call %s ignored", s.id, e.ID)
	} else if !card.emitted {
		// A ToolEnd without a ToolStart: still open the card so the client sees
		// the result rather than an orphan update.
		card.emitted = true
		card.finalized = true
		update = ToolCallUpdateNotification{SessionUpdate: UpdateToolCall, ToolCallUpdate: patch}
	} else {
		card.finalized = true
		update = ToolCallPatchNotification{SessionUpdate: UpdateToolCallUpdate, ToolCallUpdate: patch}
	}
	s.emitMu.Unlock()
	if update != nil {
		s.emitUpdate(update)
	}
}

// handleTurnEnd catches the final message up on anything the streamed deltas
// missed, reconciles TurnEnd.Results into the card map and records the stop
// reason facts the waiter settles on (spec §3.6, §3.8).
func (s *session) handleTurnEnd(e agenthost.TurnEnd) {
	msg := e.Message
	var fullText, fullThinking strings.Builder
	for _, c := range msg.Content {
		switch v := c.(type) {
		case agentcore.TextContent:
			fullText.WriteString(v.Text)
		case agentcore.ThinkingContent:
			if v.Redacted {
				continue
			}
			fullThinking.WriteString(v.Thinking)
		}
	}
	msgID := messageID(s.turn.runID, s.turn.turnIndex)

	if suffix, send, bad := turnCatchUp(s.turn.text, fullText.String()); bad {
		diag.Diagf("acp: session %s: TurnEnd text is inconsistent with the streamed text; not resending", s.id)
	} else if send && suffix != "" {
		s.turn.text += suffix
		s.emitUpdate(AgentMessageChunkUpdate{
			SessionUpdate: UpdateAgentMessageChunk,
			Content:       ContentBlock{Type: ContentTypeText, Text: suffix},
			MessageID:     msgID,
		})
	}
	if suffix, send, bad := turnCatchUp(s.turn.thinking, fullThinking.String()); bad {
		diag.Diagf("acp: session %s: TurnEnd thinking is inconsistent with the streamed thinking; not resending", s.id)
	} else if send && suffix != "" {
		s.turn.thinking += suffix
		s.emitUpdate(AgentThoughtChunkUpdate{
			SessionUpdate: UpdateAgentThoughtChunk,
			Content:       ContentBlock{Type: ContentTypeText, Text: suffix},
			MessageID:     msgID,
		})
	}

	// Tool results of this turn: a result with no card is a call that never
	// reached ToolStart (a permission/policy block surfaces only here); a card
	// still pending is reconciled to its real outcome.
	for _, r := range e.Results {
		s.reconcileToolResult(r)
	}

	s.turn.hadTurnEnd = true
	s.turn.lastStop = msg.StopReason
	s.turn.lastErrMsg = msg.ErrorMessage
	// Next turn in the same run gets a fresh message id and fresh cursors.
	s.turn.turnIndex++
	s.turn.text = ""
	s.turn.thinking = ""
}

// reconcileToolResult turns one TurnEnd tool result into a card update or a
// new failed/completed card (spec §3.6).
func (s *session) reconcileToolResult(r agentcore.ToolResultMessage) {
	status := ToolStatusCompleted
	if r.IsError {
		status = ToolStatusFailed
	}
	content := toolResultContent(toolResultText(r))

	s.emitMu.Lock()
	card := s.cardLocked(r.ToolCallID)
	var update SessionUpdate
	switch {
	case card.finalized:
		// Already closed: keep the first outcome.
	case card.emitted:
		card.finalized = true
		update = ToolCallPatchNotification{
			SessionUpdate:  UpdateToolCallUpdate,
			ToolCallUpdate: ToolCallUpdate{ToolCallID: r.ToolCallID, Status: status, Content: content},
		}
	default:
		card.emitted = true
		card.finalized = true
		title := strings.TrimSpace(r.ToolName)
		if title == "" {
			title = "tool"
		}
		update = ToolCallUpdateNotification{
			SessionUpdate: UpdateToolCall,
			ToolCallUpdate: ToolCallUpdate{
				ToolCallID: r.ToolCallID,
				Title:      title,
				Kind:       toolKind(r.ToolName),
				Status:     status,
				Content:    content,
			},
		}
	}
	s.emitMu.Unlock()
	if update != nil {
		s.emitUpdate(update)
	}
}

// emitToolCardPending announces (or patches) the pending card of a permission
// request before the request is sent (spec §3.6, §3.9). Like the pump's card
// handlers it advances the card under emitMu and writes through the emit gate
// afterwards (spec §4.3: an update produced by the approver must go through the
// same gate as the pump's).
func (s *session) emitToolCardPending(callID, title, kind string, rawInput json.RawMessage) {
	if callID == "" {
		return
	}
	patch := ToolCallUpdate{
		ToolCallID: callID,
		Title:      title,
		Kind:       kind,
		Status:     ToolStatusPending,
		RawInput:   rawInput,
	}
	var update SessionUpdate
	s.emitMu.Lock()
	card := s.cardLocked(callID)
	switch {
	case !card.emitted:
		card.emitted = true
		update = ToolCallUpdateNotification{SessionUpdate: UpdateToolCall, ToolCallUpdate: patch}
	case card.finalized:
	default:
		update = ToolCallPatchNotification{SessionUpdate: UpdateToolCallUpdate, ToolCallUpdate: patch}
	}
	s.emitMu.Unlock()
	if update != nil {
		s.emitUpdate(update)
	}
}

// handleDone is the run's final frame: finalize open cards first, then record
// the run's facts on the active waiter and settle it unless a cancel decision
// is still in flight (spec §3.5 step 6, §4.2).
func (s *session) handleDone(e agenthost.Done) {
	s.failOpenCards("run ended before the tool completed")

	s.promptMu.Lock()
	w := s.promptActive
	if w != nil && !w.finished && (w.runID == "" || e.RunID == "" || w.runID == e.RunID) {
		if w.runID == "" {
			w.runID = e.RunID
			w.running = true
			w.submitting = false
		}
		w.doneErr = e.Err
		w.saveWarning = e.SaveWarning
		w.hadTurnEnd = s.turn.hadTurnEnd
		w.lastStop = s.turn.lastStop
		w.lastErrMsg = s.turn.lastErrMsg
		w.doneRecorded = true
		if e.SaveWarning != nil {
			diag.Diagf("acp: session %s: session save failed: %v", s.id, e.SaveWarning)
		}
		if !w.cancelPending {
			s.finalizeWaiterLocked(w)
		}
	}
	s.promptMu.Unlock()
	s.markIdle()
}

// cardLocked returns the card for id, creating it. The caller holds emitMu.
func (s *session) cardLocked(id string) *toolCard {
	c, ok := s.cards[id]
	if !ok {
		c = &toolCard{}
		s.cards[id] = c
	}
	return c
}

// failOpenCards marks every unfinished card failed and emits the patch (spec
// §3.6 "Done 时仍未完成的卡片"). The caller holds no lock: the card states are
// advanced under emitMu and the frames go out through the emit gate afterwards.
func (s *session) failOpenCards(reason string) {
	content := toolResultContent(reason)

	var updates []SessionUpdate
	s.emitMu.Lock()
	if len(s.cards) > 0 {
		ids := make([]string, 0, len(s.cards))
		for id, c := range s.cards {
			if !c.finalized {
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
		for _, id := range ids {
			c := s.cards[id]
			c.finalized = true
			patch := ToolCallUpdate{ToolCallID: id, Status: ToolStatusFailed, Content: content}
			if !c.emitted {
				c.emitted = true
				updates = append(updates, ToolCallUpdateNotification{SessionUpdate: UpdateToolCall, ToolCallUpdate: patch})
				continue
			}
			updates = append(updates, ToolCallPatchNotification{SessionUpdate: UpdateToolCallUpdate, ToolCallUpdate: patch})
		}
	}
	s.emitMu.Unlock()
	for _, update := range updates {
		s.emitUpdate(update)
	}
}

// maxPendingFrames is the emit-gate buffer budget of an active session/load
// replay (spec §4.2, §12 item 19): once this many frames are buffered the
// emitter is back-pressured (waits for the gate to open) instead of growing the
// buffer without bound. Frames are never dropped.
const maxPendingFrames = 1024

// emitUpdate writes one session/update notification through the emit gate
// (spec §4.2): frames from the pump, the approver and the prompter all take
// emitMu → gateMu and either write under emitMu (gate open), buffer in order
// (gate paused, budget left), or wait for the gate to open (gate paused, buffer
// full) — the fixed lock order is what keeps history, buffered frames and live
// frames strictly ordered with no loss and no duplication.
func (s *session) emitUpdate(update SessionUpdate) {
	for {
		s.emitMu.Lock()
		s.gateMu.Lock()
		if !s.emitPaused {
			s.gateMu.Unlock()
			s.emitUpdateLocked(update)
			s.emitMu.Unlock()
			return
		}
		if len(s.pendingUpdates) < maxPendingFrames {
			s.pendingUpdates = append(s.pendingUpdates, update)
			s.gateMu.Unlock()
			s.emitMu.Unlock()
			return
		}
		// Buffer full: flag the overflow and back-pressure. Both locks are
		// released before waiting, so the replay's flushFrames (which needs
		// emitMu) can drain the buffer and open the gate. The frame is kept in
		// the caller's variable and retried, so nothing is dropped.
		s.pendingOverflow = true
		s.pendingCond.Broadcast()
		s.gateMu.Unlock()
		s.emitMu.Unlock()

		s.gateMu.Lock()
		for s.emitPaused {
			s.pendingCond.Wait()
		}
		s.gateMu.Unlock()
	}
}

// pauseGate closes the emit gate for an active session/load replay: every
// session/update produced while it is closed is buffered (spec §4.2 step 1).
func (s *session) pauseGate() {
	s.emitMu.Lock()
	s.gateMu.Lock()
	s.pendingUpdates = nil
	s.pendingOverflow = false
	s.emitPaused = true
	s.gateMu.Unlock()
	s.emitMu.Unlock()
}

// gatePending reports whether any live frame has arrived since the gate was
// closed: buffered frames or an emitter that hit the buffer cap.
func (s *session) gatePending() bool {
	s.gateMu.Lock()
	defer s.gateMu.Unlock()
	return len(s.pendingUpdates) > 0 || s.pendingOverflow
}

// releaseGateNoPending opens the emit gate when nothing was buffered, and
// reports false when a live frame did arrive (the caller must flushFrames
// instead, so nothing is dropped). The check and the state change are one
// emitMu → gateMu hold, so an emitter cannot slip a frame in between: an
// emitter that already took emitMu runs before this and buffers its frame (and
// this call then sees it), an emitter that comes after sees the open gate.
func (s *session) releaseGateNoPending() bool {
	s.emitMu.Lock()
	s.gateMu.Lock()
	if len(s.pendingUpdates) > 0 || s.pendingOverflow {
		s.gateMu.Unlock()
		s.emitMu.Unlock()
		return false
	}
	s.emitPaused = false
	// Wake any emitter still parked from an earlier pause: an emitter can reach
	// its wait after a previous flush already broadcast (a new replay pausing
	// the gate in between), and it must not stay parked once the gate is open.
	s.pendingCond.Broadcast()
	s.gateMu.Unlock()
	s.emitMu.Unlock()
	return true
}

// flushFrames opens the emit gate and writes every buffered frame in its
// original order, still under emitMu, so no live frame can overtake the buffer
// (spec §4.2). Back-pressured emitters are woken once the buffer has been
// drained and the gate is open; their frames are then written after every
// buffered one. It is also the cancellation path's way of losing nothing.
func (s *session) flushFrames() {
	s.emitMu.Lock()
	s.gateMu.Lock()
	s.emitPaused = false
	pending := s.pendingUpdates
	s.pendingUpdates = nil
	s.pendingOverflow = false
	s.gateMu.Unlock()
	for _, update := range pending {
		s.emitUpdateLocked(update)
	}
	s.emitMu.Unlock()

	s.gateMu.Lock()
	s.pendingCond.Broadcast()
	s.gateMu.Unlock()
}

// emitUpdateLocked writes one session/update notification. The caller holds
// emitMu (and has already decided, under gateMu, that this frame may go out
// now: the gate is open, or this is the replay's own history write).
func (s *session) emitUpdateLocked(update SessionUpdate) {
	if s.conn == nil {
		return
	}
	if err := s.conn.Notify(MethodSessionUpdate, SessionUpdateNotification{SessionID: s.id, Update: update}); err != nil {
		// A closed connection is the normal end of a write; anything else is
		// worth one diagnostic. Never fatal: the session close path owns state.
		if !errors.Is(err, jsonrpc.ErrClosed) {
			diag.Diagf("acp: session %s: session/update write failed: %v", s.id, err)
		}
	}
}

// ---------------------------------------------------------------------------
// session/close (spec §3.4, §4.2)
// ---------------------------------------------------------------------------

// closeSession implements session/close for an active session. It is idempotent
// and re-entrant: a second call waits on the same teardown, and a host that
// timed out once can be waited for again. The request context is deliberately
// not used — a cancelled close request must not abandon cleanup — only the
// bounded CloseGrace is.
func (s *session) closeSession() error {
	s.lifeMu.Lock()
	switch s.state {
	case stateClosed:
		s.lifeMu.Unlock()
		return nil
	case stateLoading:
		// No host exists yet: cancel the factory's context and wait for the
		// build goroutine to unwind (the factory rolls back what it created).
		s.state = stateClosing
		activate := !s.closeActivated
		s.closeActivated = true
		cancel := s.buildCancel
		s.lifeMu.Unlock()
		if activate && cancel != nil {
			cancel()
		}
		return s.waitLoadingDone(s.server.closeGrace)
	case stateClosing:
		if s.host == nil {
			// Still inside the loading handover: cancel the build (idempotent)
			// and wait for the same placeholder teardown as above.
			s.closeActivated = true
			cancel := s.buildCancel
			s.lifeMu.Unlock()
			if cancel != nil {
				cancel()
			}
			return s.waitLoadingDone(s.server.closeGrace)
		}
		activate := !s.closeActivated
		s.closeActivated = true
		cancel := s.buildCancel
		s.lifeMu.Unlock()
		// A session/load replay (inactive or active) runs under the build
		// context; cancelling it makes the load handler unwind instead of
		// writing the rest of the history into a closing session.
		if cancel != nil {
			cancel()
		}
		if activate {
			s.cancelSession()
			s.cancelAllInteractions()
		}
	default: // idle / running / replaying
		s.state = stateClosing
		if !s.closeActivated {
			s.closeActivated = true
			cancel := s.buildCancel
			s.lifeMu.Unlock()
			if cancel != nil {
				cancel()
			}
			s.cancelSession()
			s.cancelAllInteractions()
		} else {
			s.lifeMu.Unlock()
		}
	}

	// Wait for the host finalizer with a bounded grace.
	grace := s.server.closeGrace
	gctx, cancel := context.WithTimeout(context.Background(), grace)
	err := s.host.Close(gctx)
	cancel()
	if err != nil {
		// ErrCloseTimeout or another host error: the host finalizer keeps
		// running in the background; the session stays closing so a later close
		// waits again (spec §3.4). PersistErr is diagnostics only.
		if errors.Is(err, agenthost.ErrCloseTimeout) {
			return agenthost.ErrCloseTimeout
		}
		return err
	}
	if res := s.host.CloseResult(); res.PersistErr != nil {
		diag.Diagf("acp: session %s: close persist failed: %v", s.id, res.PersistErr)
	} else if res.SaveWarning != nil {
		diag.Diagf("acp: session %s: close reported a save warning: %v", s.id, res.SaveWarning)
	}

	// Ask the pump to exit and wait (bounded) for it. Events() is usually
	// already closed by the host finalizer; pumpStop is the belt-and-braces.
	s.stopPump()
	select {
	case <-s.pumpDone:
	case <-time.After(pumpDrainGrace):
		diag.Diagf("acp: session %s: event pump did not exit within %s", s.id, pumpDrainGrace)
	}

	s.lifeMu.Lock()
	if s.state != stateClosed {
		s.state = stateClosed
	}
	s.lifeMu.Unlock()
	s.server.removeSession(s.id, s)
	return nil
}

// waitLoadingDone waits (bounded by grace) for a loading build to unwind.
func (s *session) waitLoadingDone(grace time.Duration) error {
	if grace <= 0 {
		grace = DefaultCloseGrace
	}
	select {
	case <-s.loadingDone:
		return nil
	case <-time.After(grace):
		return agenthost.ErrCloseTimeout
	}
}

// runStateString names a lifecycle state for diagnostics and tests.
func (s *session) runStateString() string {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	switch s.state {
	case stateLoading:
		return "loading"
	case stateIdle:
		return "idle"
	case stateRunning:
		return "running"
	case stateReplaying:
		return "replaying"
	case stateClosing:
		return "closing"
	case stateClosed:
		return "closed"
	default:
		return "unknown"
	}
}

// compile-time assertion that the store type stays the shared session store.
var _ = sessionstore.ValidateID
