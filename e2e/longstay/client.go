package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
)

// turnOutcome is the result of one asynchronous prompt. It carries the attempt
// it belongs to: a client may exit mid-turn, reconnect and start a new prompt
// before the abandoned turn's goroutine returns, and without the token that late
// result would be attributed to (and corrupt the state of) the newer attempt.
type turnOutcome struct {
	attempt int
	token   string
	client  *hostclient.Client
	// model is the model the session was believed to run on when this turn was
	// launched. The mock reports which id actually answered, so comparing the two
	// proves an in-session switch reached the wire instead of only changing the
	// host's header.
	model string
	// result is the settled run outcome, reconstructed from the stream (see
	// v2client.go): the v2 prompt RPC only accepts the prompt.
	result promptResult
	err    error
}

// resumeOwnershipGrace is how long a rejected resume is retried before it is
// reported. Ownership handoff after a dropped connection is normal; staying
// owned by a connection that never went away is not.
const resumeOwnershipGrace = 2 * time.Second

// turnTrace is the stream/plan verification state of one attempt. The mock's
// reply is a pure function of the prompt token, so the client can check the
// authoritative turn_end messages and tool results it receives against the plan
// it derives for the same token. Nothing is shared between the two processes.
type turnTrace struct {
	token string
	// stage is how many assistant messages matched their planned shape, in order.
	stage int
	// runID/maxSeq dedupe replay: a reconnect re-delivers events this trace has
	// already counted, and counting them twice would look like an extra stage.
	// v2 has no turn id on the wire; a run id identifies one prompt's run.
	runID  string
	maxSeq uint64
	// pending maps a tool call id of the current stage to the call it must be.
	pending map[string]plannedCall
	// results buffers tool_end events that arrived before the turn_end naming
	// their calls: the executor emits each tool's result as it completes, which
	// is one event ahead of the TurnEndEvent carrying the assistant message, so
	// a result can never be matched to a plan at the moment it arrives.
	results map[string]toolResult
	// toolNames maps a tool call id to its name, learned from tool.start: the
	// v2 tool.end payload carries the id only.
	toolNames map[string]string
	// dynamicIDs binds placeholders to ids produced earlier in this same turn.
	dynamicIDs map[string]string
	// active is false once the run settled (agent_end) or the client exited.
	active  bool
	summary bool
}

// clientState is one independent UI lifecycle. Prompt execution, event delivery
// and connection loss are all asynchronous; the state machine never waits for a
// turn to finish before allowing an exit or reconnect.
type clientState struct {
	runner *runner
	id     int
	rng    *rand.Rand
	cwd    string

	mu          sync.Mutex
	client      *hostclient.Client
	sessionID   string
	connected   bool
	everJoined  bool
	needsResume bool
	// resumePendingAt marks the first resume this reconnection attempt had
	// rejected because the previous connection was still the session's owner.
	resumePendingAt time.Time
	observed        bool
	running         bool
	// model is the session's current model as this client last saw it. It is
	// updated from every create/resume/switch response, so a turn's expected model
	// is never a local guess.
	model string
	// nextSwitchTurn is the prompt count at which the next switch is due. It
	// advances by ModelSwitchEvery after each switch; a modulo test on turn would
	// retrigger immediately, because a switch does not itself consume a turn.
	nextSwitchTurn int
	exitAt         time.Time
	reconnectAt    time.Time
	nextPrompt     time.Time
	outcomes       chan struct{}
	cancel         context.CancelFunc
	turn           int
	// attempt numbers prompts across reconnects. A late outcome whose attempt no
	// longer matches is discarded instead of being applied to a newer turn.
	attempt int
	// trace is the in-flight attempt's verification state, or nil when this
	// client is only observing a turn it did not start.
	trace *turnTrace
	// inflight is the settled-waiter of the prompt this client submitted, or nil
	// when this client is only observing a turn it did not start.
	inflight *inflightTurn

	// pending holds finished prompts until the loop drains them, and outcomeSignal
	// wakes it. A prompt goroutine must never block on delivery (the loop may have
	// stopped while its turn was in flight) and must never drop a result (a lost
	// live outcome would leave running=true forever and stall the client), so the
	// hand-off is an unbounded under-lock queue rather than a channel.
	outcomeMu     sync.Mutex
	pending       []turnOutcome
	outcomeSignal chan struct{}

	seen    map[string]uint64
	missing map[string]map[uint64]bool
	// baselinePending is true while seen cannot be trusted as a continuity
	// cursor: after a reconnect (until the resume reply names replayTo, the
	// baseline the host's live stream continues from) and after the ordered
	// stream was declared broken (a local queue overflow or resync.required).
	// A live event that beats the resume reply is not a gap against the previous
	// connection's cursor; applyResumeLocked reconciles the lowest live seq seen
	// in the window against replayTo instead.
	baselinePending bool
	// pendingLive holds, per epoch, the lowest seq of the live events observed
	// while baselinePending was set.
	pendingLive map[string]uint64
}

// newClientState allocates a client slot with an isolated workspace and RNG.
func newClientState(r *runner, id int) *clientState {
	cwd := r.workspaceFor(id)
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		r.recordProtocol("create_client_workspace", err)
	}
	return &clientState{
		runner:        r,
		id:            id,
		rng:           rand.New(rand.NewSource(r.cfg.Seed + int64(id)*7919)),
		cwd:           cwd,
		outcomeSignal: make(chan struct{}, 1),
		seen:          make(map[string]uint64),
		missing:       make(map[string]map[uint64]bool),
		pendingLive:   make(map[string]uint64),
	}
}

// run drives this client until the harness stops.
func (s *clientState) run(ctx context.Context) {
	defer s.runner.clients.Done()
	ticker := time.NewTicker(s.runner.cfg.ActionInterval)
	defer ticker.Stop()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.exit("run complete")
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.outcomeSignal:
			for _, outcome := range s.takeOutcomes() {
				s.handleOutcome(outcome)
			}
		case <-ticker.C:
			s.step()
		}
	}
}

// deliverOutcome queues a finished prompt and wakes the loop. It never blocks, so
// a prompt goroutine cannot leak when the loop has already stopped.
func (s *clientState) deliverOutcome(outcome turnOutcome) {
	s.outcomeMu.Lock()
	s.pending = append(s.pending, outcome)
	s.outcomeMu.Unlock()
	select {
	case s.outcomeSignal <- struct{}{}:
	default:
		// A wake-up is already queued, which is enough for the whole batch.
	}
}

// takeOutcomes drains the queue in completion order.
func (s *clientState) takeOutcomes() []turnOutcome {
	s.outcomeMu.Lock()
	defer s.outcomeMu.Unlock()
	outcomes := s.pending
	s.pending = nil
	return outcomes
}

// step performs at most one lifecycle transition.
func (s *clientState) step() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if s.client == nil {
		if now.Before(s.reconnectAt) {
			return
		}
		s.connect()
		return
	}
	if now.After(s.exitAt) {
		s.exit("lifetime elapsed")
		return
	}
	if s.sessionID == "" {
		s.createSession()
		return
	}
	if s.running {
		return
	}
	if s.needsResume {
		s.resume()
		return
	}
	if now.After(s.nextPrompt) {
		// A switch is attempted between turns, never during one: a mid-turn switch
		// is recorded as pending for the next turn (§4.4), and a maintenance
		// operation answers ERR_BUSY, so this client keeps the switch cleanly
		// between runs and attributes the next turn to the model it asked for.
		if s.shouldSwitchModel() {
			s.switchModel()
			return
		}
		s.startPrompt()
	}
}

// shouldSwitchModel reports whether this session is due for a model switch. It
// counts prompts rather than wall time so a short run still exercises the seam,
// and it keeps no RNG state, so a seeded run switches at the same points.
func (s *clientState) shouldSwitchModel() bool {
	if s.runner.cfg.ModelSwitchEvery <= 0 {
		return false
	}
	return s.turn >= s.nextSwitchTurn
}

// scheduleNextSwitch arms the following switch. It is called after a switch
// lands, so a rejected one is retried on the next tick instead of being pushed
// a whole interval into the future.
func (s *clientState) scheduleNextSwitch() {
	if s.runner.cfg.ModelSwitchEvery <= 0 {
		return
	}
	s.nextSwitchTurn = s.turn + s.runner.cfg.ModelSwitchEvery
}

// switchModel moves the session to the next model in the rotation and checks what
// the host resolved for it.
//
// The budget check is the point of the scenario. Only the host knows the layered
// configuration that decides where auto-compaction fires, so it returns the
// resolved window/budget/trigger and this side compares them against pigo's
// built-in limit table. A switch that changes the model id but leaves the old
// model's plan in place (the bug this covers) is invisible in the RPC's success
// and shows up exactly here.
func (s *clientState) switchModel() {
	client, session := s.client, s.sessionID
	from := s.model
	if from == "" {
		from = baseModel
	}
	to := nextLongstayModel(from)
	res, err := client.SetModel(context.Background(), session, to)
	if err != nil {
		// Every one of these is a legitimate race with the lifecycle, not a host
		// defect: a turn this client is only observing is still running, or the
		// previous connection's ownership has not been released yet.
		switch {
		case isCode(err, hostapi.ErrCodeBusy):
			s.nextPrompt = time.Now().Add(50 * time.Millisecond)
		case isCode(err, hostapi.ErrCodeNotFound):
			// Nothing persisted yet, or the session was closed under us.
			s.sessionID = ""
		case isCode(err, hostapi.ErrCodeForbidden):
			s.needsResume = true
			s.nextPrompt = time.Now().Add(50 * time.Millisecond)
		default:
			s.runner.recordProtocol("session_set_model", err)
		}
		return
	}
	// v2 answers a switch with the session snapshot: the applied model (still the
	// one this generation runs on) and, when the host queued the change, the
	// pending model the next run will resolve. A setModel writes pending by
	// contract (§4.4 "setModel during a run writes pending; effective next turn"),
	// so the model that will answer is pending when it is set and model when it
	// was applied outright.
	snap := res.Snapshot
	if snap.Session.ID != session {
		s.runner.recordProtocol("model_switch_session", fmt.Errorf("client %d switched %s, host answered for %s", s.id, session, snap.Session.ID))
		return
	}
	next := nextModel(snap)
	if next.ID != to {
		s.runner.recordProtocol("model_switch_identity", fmt.Errorf("client %d asked for %q, host resolved %q", s.id, to, next.ID))
		return
	}
	if err := verifySwitchBudget(next); err != nil {
		s.runner.recordProtocol("model_switch_budget", fmt.Errorf("client %d %s -> %s: %w", s.id, from, to, err))
		return
	}
	if next.Provider != providerNameOpenAI {
		s.runner.recordProtocol("model_switch_provider", fmt.Errorf("client %d switch changed provider to %q", s.id, next.Provider))
	}
	s.model = next.ID
	s.scheduleNextSwitch()
	s.runner.metrics.modelSwitchVerified.Add(1)
	// Prompt immediately: the next turn is what proves the new model is the one
	// answering, and keeping the gap small keeps the check attributable.
	s.nextPrompt = time.Now()
	s.runner.log.write("model_switched", map[string]any{
		"client": s.id, "session": session, "from": from, "to": s.model,
		"contextWindow": next.Budget.LoopWindow, "inputBudget": next.Budget.InputBudget,
		"triggerPoint": next.Budget.TriggerPoint, "triggerSource": next.Budget.TriggerSource,
	})
}

// nextModel is the model the next run will resolve: the pending generation when
// the host queued a switch, the applied model otherwise. session.setModel writes
// pending (§4.4) and the applied generation is only replaced when a run starts,
// so snapshot.model alone would name the model of the last run rather than the
// next one — and its budget figure would be the old model's.
func nextModel(snap hostapi.WireSnapshot) hostapi.WireModelInfo {
	if snap.Pending != nil && snap.Pending.ID != "" {
		return *snap.Pending
	}
	return snap.Model
}

// connect establishes a fresh host connection and installs event callbacks
// before resuming, so live events cannot be missed during the handshake.
func (s *clientState) connect() {
	client, err := hostclient.Connect(hostclient.Options{
		Dir: s.runner.homeDir, Client: fmt.Sprintf("longstay-%03d", s.id),
		CallTimeout: s.runner.cfg.CallTimeout,
	})
	if err != nil {
		s.reconnectAt = time.Now().Add(s.delay(s.runner.cfg.MinReconnectDelay, s.runner.cfg.MaxReconnectDelay))
		s.runner.metrics.transportErrors.Add(1)
		s.runner.log.write("connect_error", map[string]any{"client": s.id, "error": err.Error()})
		return
	}
	s.client = client
	// Sequenced events go to onEvent, control notifications to handleControl, and
	// permission requests are answered through a reverse-request handler: the v2
	// channels are separate, so nothing here has to demux them.
	s.client.OnEvent(s.onEvent)
	s.client.OnControl(s.handleControl)
	s.client.OnOverflow(func(uint64) {
		// The local queue overflowed: the ordered stream can no longer be trusted
		// and the session has to be re-read (resume) instead of patched. The
		// events dropped locally are not a host gap, so the cursor is
		// re-baselined from the resume reply rather than counted.
		s.runner.metrics.queueOverflows.Add(1)
		s.mu.Lock()
		s.needsResume = true
		s.baselinePending = true
		clear(s.pendingLive)
		s.mu.Unlock()
	})
	s.client.OnRequest(hostapi.MethodPermissionRequest, s.permissionHandler())
	s.client.OnRequest(hostapi.MethodAskRequest, s.askHandler())
	s.connected = true
	// A fresh connection has no continuity cursor yet: the events of the old
	// connection say nothing about the seq the new subscription starts at, so
	// the resume reply re-establishes the baseline (or the first event of a new
	// epoch, which starts at seq 1).
	s.baselinePending = s.sessionID != ""
	clear(s.pendingLive)
	if s.everJoined {
		s.runner.metrics.reconnects.Add(1)
	} else {
		s.everJoined = true
	}
	s.runner.metrics.clientsStarted.Add(1)
	countPeak(&s.runner.metrics.peakClients, s.runner.connectedClients.Add(1))
	s.needsResume = s.sessionID != ""
	s.exitAt = time.Now().Add(s.delay(s.runner.cfg.MinClientLifetime, s.runner.cfg.MaxClientLifetime))
	s.runner.log.write("client_connected", map[string]any{"client": s.id, "session": s.sessionID})
}

// exit closes the current connection without waiting for the turn. The host may
// continue running it; a later resume is what restores observation and writing.
func (s *clientState) exit(reason string) {
	if s.client == nil {
		return
	}
	if s.cancel != nil {
		s.cancel()
	}
	_ = s.client.Close()
	s.client = nil
	s.connected = false
	s.running = false
	s.cancel = nil
	// The attempt's events can no longer arrive on this connection. Its trace is
	// dropped rather than merged into whatever the next lifetime observes. The
	// gap ledger is kept: a gap observed on this continuous stream was already
	// counted in gapsObserved, and a later full rebuild supersedes the outstanding
	// entries without decrementing it. The continuity cursor itself starts over
	// with the next connection (connect sets baselinePending).
	s.trace = nil
	s.inflight = nil
	s.baselinePending = false
	clear(s.pendingLive)
	s.reconnectAt = time.Now().Add(s.delay(s.runner.cfg.MinReconnectDelay, s.runner.cfg.MaxReconnectDelay))
	s.runner.connectedClients.Add(-1)
	s.runner.log.write("client_exited", map[string]any{"client": s.id, "session": s.sessionID, "reason": reason})
}

// createSession starts a conversation in this client's own directory.
func (s *clientState) createSession() {
	res, err := s.client.CreateSession(context.Background(), hostclient.CreateOptions{
		Cwd:   s.cwd,
		Model: "mock-chat",
		Title: fmt.Sprintf("longstay-%03d", s.id),
	})
	if err != nil {
		s.runner.recordProtocol("session_create", err)
		return
	}
	info := res.Session
	s.sessionID = info.ID
	s.model = nextModel(res.State.Snapshot).ID
	s.nextSwitchTurn = s.runner.cfg.ModelSwitchEvery
	s.needsResume = false
	s.observed = false
	s.baselinePending = false
	clear(s.pendingLive)
	s.turn = 0
	s.nextPrompt = time.Now()
	s.runner.log.write("session_created", map[string]any{"client": s.id, "session": info.ID, "cwd": s.cwd})
}

// resume inspects an existing session. Running sessions are observed only;
// idle sessions are adopted and can receive the next prompt.
func (s *clientState) resume() {
	rr, err := s.client.ResumeSession(context.Background(), s.sessionID)
	if err != nil {
		if isCode(err, hostapi.ErrCodeNotFound) {
			// A session that never persisted a turn has no file to resume: the next
			// step creates a fresh one, whose stream starts from a new epoch anyway.
			s.sessionID = ""
			s.baselinePending = false
			clear(s.pendingLive)
			return
		}
		if isCode(err, hostapi.ErrCodeBusy) {
			// Final persistence and tombstone removal race with turn_end.
			s.nextPrompt = time.Now().Add(50 * time.Millisecond)
			return
		}
		// The host releases ownership when its read loop notices the socket the
		// harness just dropped, which is a few milliseconds after the client's
		// resume arrives. Rejecting the resume in that window is correct host
		// behaviour, so it is retried for a bounded stretch and only counted as a
		// violation if the session stays owned by a connection that never died.
		if isCode(err, hostapi.ErrCodeForbidden) && strings.Contains(err.Error(), "owned by another client") {
			if s.resumePendingAt.IsZero() {
				s.resumePendingAt = time.Now()
			}
			if time.Since(s.resumePendingAt) < resumeOwnershipGrace {
				s.nextPrompt = time.Now().Add(50 * time.Millisecond)
				return
			}
		}
		s.runner.recordProtocol("session_resume", err)
		return
	}
	s.applyResumeLocked(rr)
	snap := rr.State.Snapshot
	session := snap.Session
	if session.ID != "" && session.ID != s.sessionID {
		s.runner.recordProtocol("resume_session", fmt.Errorf("client %d resumed %s, host answered for %s", s.id, s.sessionID, session.ID))
		return
	}
	if rr.Role == hostapi.RoleObserver || snap.Running {
		// A running session this lease does not own is observed read-only; the
		// next lifetime adopts it once the run settles (§6.3).
		s.observed = true
		s.nextPrompt = time.Now().Add(50 * time.Millisecond)
		return
	}
	s.observed = false
	s.needsResume = false
	s.resumePendingAt = time.Time{}
	if m := nextModel(snap).ID; m != "" {
		// The host is authoritative: a switch made by an earlier lifetime of this
		// slot (or by anything else), applied or still queued, must not leave a
		// stale expectation here.
		s.model = m
	}
	// A resumed idle session keeps its history; the plan is keyed by the token in
	// each user prompt, so the next turn verifies exactly like the first one did.
	s.runner.metrics.adoptions.Add(1)
	s.nextPrompt = time.Now().Add(s.delay(s.runner.cfg.MinPromptDelay, s.runner.cfg.MaxPromptDelay))
	mm := 0
	if rr.History != nil {
		mm = len(*rr.History)
	}
	s.runner.log.write("session_adopted", map[string]any{"client": s.id, "session": s.sessionID, "messages": mm})
}

// startPrompt sends one random prompt carrying a marker token and returns
// immediately, allowing a lifetime expiry or disconnect to happen while the
// provider is still running. It is called with s.mu held.
func (s *clientState) startPrompt() {
	s.turn++
	s.attempt++
	token := fmt.Sprintf("client-%03d/turn-%d/attempt-%d", s.id, s.turn, s.attempt)
	// Prepare this turn's editable fixture before the first tool call, so edit
	// never depends on an earlier write that the plan did not select.
	for _, call := range sequence(token) {
		if call.Name == "edit" {
			path := filepath.Join(s.cwd, "editable-"+artifactName(token)+".txt")
			if err := os.WriteFile(path, []byte("WRITE-MARKER\n"), 0o644); err != nil {
				s.runner.recordProtocol("prepare_edit_fixture", err)
			}
		}
	}
	// Capture the connection and session for this attempt: both fields are
	// cleared by exit() under the same mutex, and reading them from the goroutine
	// would both race and let a reply be sent on the next attempt's connection.
	client, session := s.client, s.sessionID
	prompt := promptFor(s.rng, token)
	outcome := turnOutcome{attempt: s.attempt, token: token, client: client, model: s.model}
	s.trace = &turnTrace{
		token:      token,
		pending:    make(map[string]plannedCall),
		results:    make(map[string]toolResult),
		toolNames:  make(map[string]string),
		dynamicIDs: make(map[string]string),
		active:     true,
	}
	// The settle waiter is registered before the prompt is sent: a done event
	// that reaches the dispatcher while the submit reply is still in flight must
	// not be missed (both arrive on the same socket).
	s.inflight = &inflightTurn{token: token, settle: make(chan turnCompletion, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.running = true
	s.runner.metrics.prompts.Add(1)
	s.runner.log.write("prompt_started", map[string]any{"client": s.id, "session": session, "turn": s.turn, "token": token})
	go func() {
		outcome.result, outcome.err = s.runPrompt(ctx, client, session, prompt)
		cancel()
		s.deliverOutcome(outcome)
	}()
}

// lateReportAllowance returns how many extra stages the turn for token may run
// beyond its plan. pigo delivers every finished background job to whichever run
// is active, and each undelivered report becomes a follow-up user turn, so a
// turn answers one more planned-shape stage per late report. The mock records
// the highest stage index whose request carried one, which makes that count
// lateReportStage - planRounds; zero when nothing arrived mid-turn (the
// strictest case, where an extra stage stays an unexplained incomplete turn).
func (r *runner) lateReportAllowance(token string) int {
	if !r.toolsEnabled() {
		return 0
	}
	stage := r.lateReportStage(token)
	rounds := planRounds(token)
	if stage <= rounds {
		return 0
	}
	return stage - rounds
}

// acceptableFinalText reports whether text is a prompt result the turn for token
// can legitimately end with, and returns the value to compare against for
// diagnostics. Without a late report this is exactly the planned final text; with
// n late reports any stage between the plan and planRounds+n is a valid ending,
// because the turn stops once the last injected follow-up has been answered.
func acceptableFinalText(r *runner, token, text string) (string, bool) {
	want := expectedFinalText(token, r.toolsEnabled())
	if text == want {
		return want, true
	}
	for k := 1; k <= r.lateReportAllowance(token); k++ {
		if candidate := finalText(token, planRounds(token)+k); text == candidate {
			return candidate, true
		}
	}
	return want, false
}

// handleOutcome distinguishes expected provider faults and disconnects from
// actual protocol failures or crossed replies.
func (s *clientState) handleOutcome(outcome turnOutcome) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if outcome.attempt != s.attempt {
		// A late result from an abandoned attempt (the client exited mid-turn and
		// has since reconnected). It says nothing about the current attempt, so it
		// must not clear its running flag or move its next prompt.
		s.runner.log.write("stale_outcome", map[string]any{"client": s.id, "attempt": outcome.attempt, "current": s.attempt})
		return
	}
	s.running = false
	s.cancel = nil
	if outcome.err != nil {
		if s.client == nil || s.client != outcome.client {
			// Expected when exit() closed the connection during the turn.
			return
		}
		if isCode(outcome.err, hostapi.ErrCodeBusy) || isCode(outcome.err, hostapi.ErrCodeForbidden) {
			// Observer-to-owner adoption can race with the old turn's final write.
			s.needsResume = true
			s.nextPrompt = time.Now().Add(50 * time.Millisecond)
			return
		}
		s.runner.metrics.transportErrors.Add(1)
		s.runner.log.write("prompt_transport_error", map[string]any{"client": s.id, "session": s.sessionID, "error": outcome.err.Error()})
		return
	}
	if outcome.result.Error != "" {
		// Only the mock knows whether this failure was the one it injected. An
		// unexpected provider error is evidence of a defect, not a scenario.
		if s.runner.injectedFailure(outcome.token) {
			s.runner.metrics.providerErrors.Add(1)
			s.runner.log.write("provider_error", map[string]any{"client": s.id, "session": s.sessionID, "turn": s.turn, "injected": true})
		} else {
			s.runner.recordProtocol("unexpected_provider_error", fmt.Errorf("token %s: %s", outcome.token, outcome.result.Error))
		}
	} else if outcome.result.StopReason == "aborted" {
		s.runner.metrics.aborted.Add(1)
	} else if s.trace != nil && s.trace.token == outcome.token && s.trace.summary {
		s.runner.metrics.turnsCompacted.Add(1)
		s.runner.log.write("turn_compacted", map[string]any{"client": s.id, "session": s.sessionID, "token": outcome.token})
	} else if s.runner.injectedFailure(outcome.token) {
		// The turn saw a deliberate 500. pigo's repair path may have degraded a
		// tool result and finished on a shorter path than the plan describes, so
		// the reply cannot be compared against the full plan; the verified stages
		// and the persisted transcript still are.
		s.runner.metrics.turnsDegraded.Add(1)
		s.runner.log.write("turn_degraded", map[string]any{"client": s.id, "session": s.sessionID, "token": outcome.token})
	} else {
		s.runner.metrics.completed.Add(1)
		s.verifyTurnModel(outcome)
		// Compaction may replace the user-visible tail with a mock summary. The
		// persisted plan stages are still checked by verifyTranscript.
		if !strings.HasPrefix(outcome.result.Text, "SUMMARY-MARKER") {
			if want, ok := acceptableFinalText(s.runner, outcome.token, outcome.result.Text); !ok {
				if extra := s.runner.lateReportAllowance(outcome.token); extra > 0 {
					s.runner.recordProtocol("reply_mismatch", fmt.Errorf("got %q, want %q or the %d late-report stage(s) past it", outcome.result.Text, want, extra))
				} else {
					s.runner.recordProtocol("reply_mismatch", fmt.Errorf("got %q, want %q", outcome.result.Text, want))
				}
			}
		}
	}
	s.nextPrompt = time.Now().Add(s.delay(s.runner.cfg.MinPromptDelay, s.runner.cfg.MaxPromptDelay))
}

// verifyTurnModel checks that the model the mock actually saw on the wire is the
// one this client believed the session ran on.
//
// A successful session.setModel only proves the host accepted the request. The
// budget it returned could still be computed for a model that never answers, so
// the authoritative signal is the mock's record of the request: it is the only
// party that sees the model id pigo sends. A mismatch means the switch changed
// the session header without reaching the loop's streaming config.
func (s *clientState) verifyTurnModel(outcome turnOutcome) {
	// Child-agent requests are keyed by their own tokens and never carry the
	// parent's, so only parent turns are consulted here.
	if outcome.model == "" {
		return
	}
	answered := s.runner.turnModel(outcome.token)
	if answered == "" {
		// The mock saw no parent turn for this token. It may have been evicted from
		// the bound, or the turn degraded before the request; neither is evidence
		// about the model.
		return
	}
	if answered != outcome.model {
		s.runner.metrics.modelSwitchTurnsWrong.Add(1)
		s.runner.recordProtocol("turn_model_mismatch", fmt.Errorf("client %d token %s answered by %q, expected %q", s.id, outcome.token, answered, outcome.model))
	}
}

// onEvent validates event ownership and sequence continuity, including events
// recovered by a later replay. Missing sequence numbers are filled out of order.
func (s *clientState) onEvent(ev hostapi.WireEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordEvent(ev)
}

// recordEvent is called with s.mu held, by either a live callback or replay.
//
// v2 sequence rules (§4.4): Seq is per session and per epoch, starts at 1 when
// an epoch begins and is monotonic across turns, so continuity is keyed by
// epoch instead of the v1 turn id.
//
// Gap accounting: a live event that jumps past the cursor of a continuous
// stream (ev.Seq > previous+1 with previous > 0) records every skipped seq in
// missing and raises gapsObserved at that moment, so a later resume or full
// rebuild cannot launder a gap the client already saw. The only jump that is
// not a gap is across an interrupted stream boundary (a reconnect awaiting its
// resume reply, a local queue overflow, a host resync): there the resume reply
// names replayTo and the live stream starts after it, so the previous cursor
// says nothing about continuity. A jump from replayTo+1 to the first live event
// of a resumed stream is still a gap and applyResumeLocked counts it.
func (s *clientState) recordEvent(ev hostapi.WireEvent) {
	if s.sessionID != "" && ev.SessionID != "" && ev.SessionID != s.sessionID {
		s.runner.recordProtocol("cross_session_event", fmt.Errorf("client %d got %s, own %s", s.id, ev.SessionID, s.sessionID))
		return
	}
	if ev.Epoch == "" || ev.Seq == 0 {
		return
	}
	epoch := ev.Epoch
	previous := s.seen[epoch]
	if ev.Seq > previous {
		suppressGap := false
		if s.baselinePending {
			if s.pendingLive == nil {
				s.pendingLive = make(map[string]uint64)
			}
			if cur, ok := s.pendingLive[epoch]; !ok {
				// First live event of this epoch on the interrupted stream: it
				// becomes the provisional base, reconciled against replayTo by
				// applyResumeLocked.
				s.pendingLive[epoch] = ev.Seq
				suppressGap = true
			} else if ev.Seq < cur {
				s.pendingLive[epoch] = ev.Seq
			}
		}
		if !suppressGap && previous > 0 && ev.Seq > previous+1 {
			s.observeGapLocked(epoch, previous+1, ev.Seq)
		}
		s.seen[epoch] = ev.Seq
		// Only a newly seen event is verified: a replay re-delivers events this
		// client already counted.
		s.verifyEvent(ev)
	} else {
		s.runner.metrics.duplicates.Add(1)
	}
	if missing := s.missing[epoch]; missing != nil {
		if missing[ev.Seq] {
			delete(missing, ev.Seq)
			s.runner.metrics.gapsRepaired.Add(1)
		}
		if len(missing) == 0 {
			delete(s.missing, epoch)
		}
	}
	switch ev.Type {
	case hostapi.EventTypeRunStarted:
		// run.started is the first frame of one run and the only event that can
		// bind a queued prompt's run id: a started submit already carries the
		// runId in its reply, a queued one only learns it here.
		if t := s.inflight; t != nil && !t.sent {
			s.inflightRunMatches(ev)
		}
	case hostapi.EventTypeTurnEnd:
		// A turn.end of another run (the stale tail of the previous owner's
		// prompt, or the run this prompt is queued behind) must not overwrite
		// this prompt's result.
		if t := s.inflight; t != nil && !t.sent && s.inflightRunMatches(ev) {
			var data hostapi.WireTurnEndData
			if json.Unmarshal(ev.Data, &data) == nil {
				if msg, err := assistantFromWire(data.Message); err == nil {
					t.text = agentcore.ContentToText(msg.Content)
				}
				t.stopReason = data.Message.StopReason
			}
		}
	case hostapi.EventTypeDone:
		// done is the per-run settle point (what v1 called agent_end): it is what
		// completes the in-flight prompt and what wakes an observing client. Only
		// the done of the run that answers this prompt settles it.
		var data hostapi.WireDoneData
		_ = json.Unmarshal(ev.Data, &data)
		if t := s.inflight; t != nil && !t.sent && s.inflightRunMatches(ev) {
			t.sent = true
			t.settle <- turnCompletion{text: t.text, stopReason: t.stopReason, done: &data}
		}
		if s.observed {
			s.needsResume = true
		}
	case hostapi.EventTypeSessionClosed:
		var data hostapi.WireSessionClosedData
		_ = json.Unmarshal(ev.Data, &data)
		if t := s.inflight; t != nil && !t.sent {
			t.sent = true
			t.settle <- turnCompletion{text: t.text, stopReason: t.stopReason, closed: data.Reason}
		}
		if s.observed {
			s.needsResume = true
		}
	}
}

// observeGapLocked records the missing seqs [from, to) of one epoch. Each seq
// is counted once (the missing map dedupes) and gapsObserved rises at detection
// time; a newly detected gap is also a protocol violation, because a healthy
// host never drops events on a continuous stream. The caller holds s.mu.
func (s *clientState) observeGapLocked(epoch string, from, to uint64) {
	if to <= from {
		return
	}
	missing := s.missing[epoch]
	if missing == nil {
		missing = make(map[uint64]bool)
		s.missing[epoch] = missing
	}
	added := 0
	for seq := from; seq < to; seq++ {
		if missing[seq] {
			continue
		}
		missing[seq] = true
		s.runner.metrics.gapsObserved.Add(1)
		added++
	}
	if added == 0 {
		return
	}
	s.runner.recordProtocol("event_gap", fmt.Errorf("client %d epoch %s skipped seq %d..%d (%d missing)", s.id, epoch, from, to-1, added))
}

// inflightRunMatches reports whether a run-scoped event belongs to the run that
// answers the in-flight prompt. A prompt submitted with state=started knows its
// runID from the submit reply; one submitted with state=queued has no run yet,
// so it binds the runID from the first run.started of this attempt. Until the
// run id is known, any other run-scoped frame (the previous run's turn.end or
// done, a run this prompt is queued behind) is rejected: accepting it would
// settle the prompt with another run's result. The caller holds s.mu.
func (s *clientState) inflightRunMatches(ev hostapi.WireEvent) bool {
	t := s.inflight
	if t == nil {
		return false
	}
	runID := ev.RunID
	if runID == "" && ev.Type == hostapi.EventTypeRunStarted {
		var data hostapi.WireRunStartedData
		if json.Unmarshal(ev.Data, &data) == nil {
			runID = data.RunID
		}
	}
	if runID == "" {
		// Not run-scoped (or the host omitted the envelope id): nothing can
		// contradict this prompt's run.
		return true
	}
	if t.runID != "" {
		return t.runID == runID
	}
	if ev.Type == hostapi.EventTypeRunStarted {
		t.runID = runID
		return true
	}
	return false
}

// verifyEvent checks one newly seen event against the in-flight attempt's plan.
// It is called with s.mu held.
func (s *clientState) verifyEvent(ev hostapi.WireEvent) {
	t := s.trace
	if t == nil || !t.active {
		return
	}
	if s.inflight != nil && !s.inflightRunMatches(ev) {
		// The event belongs to another run (a stale tail while this attempt is
		// still queued): it must not bind the trace's run id or advance its
		// stage. inflightRunMatches binds our own run.id from run.started.
		return
	}
	if ev.RunID != "" {
		if t.runID == "" {
			t.runID = ev.RunID
		} else if t.runID != ev.RunID {
			return // a later attempt's run; the trace belongs to an older turn
		}
	}
	if ev.Seq <= t.maxSeq {
		return
	}
	t.maxSeq = ev.Seq
	switch ev.Type {
	case hostapi.EventTypeTurnEnd:
		var data hostapi.WireTurnEndData
		if json.Unmarshal(ev.Data, &data) != nil {
			return
		}
		msg, err := assistantFromWire(data.Message)
		if err != nil {
			s.runner.recordProtocol("decode_turn_end", err)
			return
		}
		s.verifyStage(t, msg)
	case hostapi.EventTypeToolStart:
		var data hostapi.WireToolStartData
		if json.Unmarshal(ev.Data, &data) == nil {
			// tool.end carries the call id only, so the name is remembered here.
			t.toolNames[data.ID] = data.Name
		}
	case hostapi.EventTypeToolEnd:
		var data hostapi.WireToolEndData
		if json.Unmarshal(ev.Data, &data) != nil {
			s.runner.recordProtocol("decode_tool_end", errors.New("invalid tool.end payload"))
			return
		}
		name := t.toolNames[data.ID]
		delete(t.toolNames, data.ID)
		s.bufferToolResult(t, toolResult{ID: data.ID, Name: name, OK: data.OK, Result: data.Result})
	case hostapi.EventTypeSubAgentProgress:
		var data hostapi.WireSubAgentProgressData
		if json.Unmarshal(ev.Data, &data) != nil || data.ID == "" || data.Activity == "" {
			s.runner.recordProtocol("subagent_progress_mismatch", fmt.Errorf("token %s: invalid progress event", t.token))
			return
		}
		s.runner.metrics.subAgentProgress.Add(1)
	case hostapi.EventTypeSubAgentEnd:
		var data hostapi.WireSubAgentEndData
		if json.Unmarshal(ev.Data, &data) != nil || data.ID == "" {
			s.runner.recordProtocol("subagent_done_mismatch", fmt.Errorf("token %s: missing id", t.token))
			return
		}
		s.runner.metrics.subAgentDone.Add(1)
	case hostapi.EventTypeDone:
		s.finishTrace(t)
	}
}

// verifyStage compares one assistant message with the plan's next stage: its
// thinking, its text, and the names and arguments of its tool calls.
func (s *clientState) verifyStage(t *turnTrace, msg agentcore.AssistantMessage) {
	if !s.connected {
		// Exiting mid-turn is an intended lifecycle event, not a protocol error.
		return
	}
	gotText := agentcore.ContentToText(msg.Content)
	if strings.HasPrefix(gotText, "SUMMARY-MARKER") {
		// Compaction summaries are provider work, not a planned assistant stage.
		t.summary = true
		t.active = false
		return
	}
	if msg.StopReason == agentcore.StopReasonAborted || msg.StopReason == agentcore.StopReasonError {
		// A cancelled or failed turn legitimately stops before the plan's end.
		return
	}
	want := planFor(t.token, t.stage, s.runner.toolsEnabled())
	if s.runner.toolsEnabled() && len(want.Calls) > 0 && msg.StopReason != agentcore.StopReasonToolUse {
		if s.runner.injectedFailure(t.token) {
			// The repair path degraded this turn's output; it is allowed to stop
			// before the plan's round count.
			return
		}
		s.runner.recordProtocol("stage_missing_tool_calls", fmt.Errorf("token %s stage %d stopped with %q", t.token, t.stage, msg.StopReason))
		return
	}
	gotThinking := agentcore.ThinkingText(msg.Content)
	if gotText != want.Text {
		s.runner.recordProtocol("stage_text_mismatch", fmt.Errorf("token %s stage %d: got %q, want %q", t.token, t.stage, gotText, want.Text))
		return
	}
	if gotThinking != want.Thinking {
		s.runner.recordProtocol("stage_thinking_mismatch", fmt.Errorf("token %s stage %d: got %q, want %q", t.token, t.stage, gotThinking, want.Thinking))
		return
	}
	calls := msg.ToolCalls()
	if len(calls) != len(want.Calls) {
		s.runner.recordProtocol("stage_call_count_mismatch", fmt.Errorf("token %s stage %d: got %d calls, want %d", t.token, t.stage, len(calls), len(want.Calls)))
		return
	}
	t.pending = make(map[string]plannedCall, len(calls))
	for i, call := range calls {
		planned := want.Calls[i]
		expectedArgs, err := resolvePlannedArguments(planned.Arguments, t.dynamicIDs)
		if err != nil {
			s.runner.recordProtocol("stage_call_mismatch", fmt.Errorf("token %s stage %d call %d: %w", t.token, t.stage, i, err))
			return
		}
		if call.Name != planned.Name || string(call.Arguments) != expectedArgs {
			s.runner.recordProtocol("stage_call_mismatch", fmt.Errorf("token %s stage %d call %d: got %s%s, want %s%s",
				t.token, t.stage, i, call.Name, call.Arguments, planned.Name, expectedArgs))
			return
		}
		t.pending[call.ID] = planned
		// The result normally arrived while this message was still streaming.
		if ev, ok := t.results[call.ID]; ok {
			delete(t.pending, call.ID)
			delete(t.results, call.ID)
			s.checkToolResult(t, call.ID, planned, ev)
		}
	}
	if len(want.Calls) > 0 {
		s.runner.log.write("stage_verified", map[string]any{"client": s.id, "token": t.token, "stage": t.stage, "calls": len(want.Calls)})
	}
	t.stage++
}

// bufferToolResult holds a completed call's result until the turn_end that names
// the call arrives; the ordering is fixed by the runtime (see turnTrace.results).
// A result for a call already planned is verified at once, which keeps verification
// correct if that ordering ever changes.
func (s *clientState) bufferToolResult(t *turnTrace, ev toolResult) {
	t.results[ev.ID] = ev
	if planned, ok := t.pending[ev.ID]; ok {
		delete(t.pending, ev.ID)
		delete(t.results, ev.ID)
		s.checkToolResult(t, ev.ID, planned, ev)
	}
}

// checkToolResult proves a planned call really executed inside a workspace: the
// result must carry the marker that only that file contains.
//
// The one tolerated error is a tool result the runtime itself degraded into an
// abnormal placeholder after the provider rejected the request: that is the
// documented recovery path for an injected upstream failure (the harness runs
// with a nonzero -llm-error-rate on purpose), not a defect in the call. The
// original output is kept ahead of the placeholder, so the marker check still
// proves the tool ran.
func (s *clientState) checkToolResult(t *turnTrace, callID string, planned plannedCall, ev toolResult) {
	// tool.end carries the call id only. The name comes from the tool.start that
	// opened the call; when that event was never seen the plan's own name is the
	// best available label for the diagnostic.
	toolName := ev.Name
	if toolName == "" {
		toolName = planned.Name
	}
	degraded := strings.Contains(ev.Result, agentcore.AbnormalToolResultMarker)
	// v2 reports success as ok=true, so an error is the negation.
	if !ev.OK && !degraded && !planned.AllowError {
		s.runner.recordProtocol("tool_call_error", fmt.Errorf("token %s tool %s: %s", t.token, toolName, strings.TrimSpace(ev.Result)))
		return
	}
	matched := false
	for _, want := range planned.ExpectAny {
		if strings.Contains(ev.Result, want) {
			matched = true
			break
		}
	}
	if !matched {
		s.runner.recordProtocol("tool_result_mismatch", fmt.Errorf("token %s tool %s: result %q lacks any of %v", t.token, toolName, truncate(ev.Result, 160), planned.ExpectAny))
		return
	}
	recordDynamicID(t.dynamicIDs, toolName, ev.Result)
	if planned.Name == "task" {
		recordTaskDynamicID(t.dynamicIDs, planned.Arguments, ev.Result)
	}
	if planned.CheckResult != nil {
		if err := planned.CheckResult(ev.Result); err != nil {
			s.runner.recordProtocol("tool_result_mismatch", fmt.Errorf("token %s tool %s: %w", t.token, toolName, err))
			return
		}
	}
	if planned.Name == "task_output" {
		switch {
		case planned.Arguments == `{}`:
			s.runner.metrics.taskOutputList.Add(1)
		case strings.Contains(planned.Arguments, `"wait_all":true`):
			s.runner.metrics.taskOutputWaitAll.Add(1)
		case strings.Contains(planned.Arguments, `"job_ids"`):
			s.runner.metrics.taskOutputBatch.Add(1)
		default:
			s.runner.metrics.taskOutputSingle.Add(1)
		}
	}
	if (planned.Name == "task" || planned.Name == "task_output") && strings.Contains(ev.Result, taskReportMarker) {
		s.verifyTaskSessionIDs(t.token, ev.Result)
	}
	s.verifyWorkspaceEffect(t, planned)
	if degraded {
		s.runner.metrics.degradedResults.Add(1)
	}
	s.runner.metrics.toolVerifications.Add(1)
}

// verifyWorkspaceEffect checks the postcondition that cannot be inferred from a
// tool's textual result alone: a write/edit actually changed the intended file.
func (s *clientState) verifyWorkspaceEffect(t *turnTrace, planned plannedCall) {
	if planned.Effect == nil {
		return
	}
	data, err := os.ReadFile(filepath.Join(s.cwd, planned.Effect.Path))
	if err != nil {
		s.runner.recordProtocol("workspace_effect", fmt.Errorf("token %s tool %s: read %s: %w", t.token, planned.Name, planned.Effect.Path, err))
		return
	}
	if !strings.Contains(string(data), planned.Effect.Contains) {
		s.runner.recordProtocol("workspace_effect", fmt.Errorf("token %s tool %s: %s lacks %q", t.token, planned.Name, planned.Effect.Path, planned.Effect.Contains))
	}
}

func (s *clientState) verifyTaskSessionIDs(token, result string) {
	matches := successfulTaskSessionMatches(result)
	seen := make(map[string]bool, len(matches))
	for _, match := range matches {
		id := match[1]
		if seen[id] {
			continue
		}
		seen[id] = true
		if id == "" || filepath.Base(id) != id {
			s.runner.recordProtocol("task_session_mismatch", fmt.Errorf("token %s: invalid child session id %q", token, id))
			continue
		}
		path := filepath.Join(s.runner.homeDir, "sessions", id+".jsonl")
		data, err := os.ReadFile(path)
		if err != nil {
			s.runner.recordProtocol("task_session_mismatch", fmt.Errorf("token %s: read child %s: %w", token, id, err))
			continue
		}
		text := string(data)
		required := []string{
			`"parentSession":"` + s.sessionID + `"`,
			`"subAgent":"task"`,
			`"toolName":"read"`,
			notesMarker,
			taskReportMarker,
		}
		for _, marker := range required {
			if !strings.Contains(text, marker) {
				s.runner.recordProtocol("task_session_mismatch", fmt.Errorf("token %s child %s lacks %q", token, id, marker))
			}
		}
		s.runner.metrics.taskSessionsVerified.Add(1)
	}
}

// finishTrace closes the attempt's verification and counts it when every planned
// stage was seen. A turn cut short by an exit is not a failure: the client's own
// `aborted`/`stale_outcome` handling accounts for those separately.
func (s *clientState) finishTrace(t *turnTrace) {
	if t.summary || !s.connected {
		return
	}
	t.active = false
	for callID, planned := range t.pending {
		if ev, ok := t.results[callID]; ok {
			s.checkToolResult(t, callID, planned, ev)
			continue
		}
		s.runner.metrics.turnsUnverified.Add(1)
		s.runner.log.write("tool_result_missing", map[string]any{"client": s.id, "token": t.token, "call": callID})
	}
	stages := 1
	if s.runner.toolsEnabled() {
		stages += planRounds(t.token)
	}
	if t.stage == stages {
		s.runner.metrics.turnsVerified.Add(1)
		return
	}
	if extra := t.stage - stages; extra > 0 && extra <= s.runner.lateReportAllowance(t.token) {
		// Extra stages are legitimate when pigo injected finished background
		// sub-agent reports from earlier turns' jobs as follow-up user turns
		// mid-run: the loop answers each as one more planned-shape stage. Batching
		// usually keeps it to one, but a second report landing while the extra
		// stage's request is in flight makes it two, and that is the same
		// mechanism, not a defect.
		s.runner.metrics.turnsVerified.Add(1)
		s.runner.metrics.turnsLateReport.Add(1)
		s.runner.metrics.lateReportStages.Add(int64(extra))
		s.runner.log.write("turn_late_report", map[string]any{
			"client": s.id, "token": t.token, "stages": t.stage, "planStages": stages, "extraStages": extra,
		})
		return
	}
	if s.runner.injectedFailure(t.token) {
		// A turn cut short by the harness's own 500 is an expected outcome; it is
		// counted, not treated as an unexplained incomplete turn.
		s.runner.metrics.turnsDegraded.Add(1)
		s.runner.log.write("turn_short_after_injection", map[string]any{"client": s.id, "token": t.token, "stages": t.stage, "want": stages})
		return
	}
	s.runner.metrics.turnsUnverified.Add(1)
	s.runner.log.write("turn_incomplete", map[string]any{"client": s.id, "token": t.token, "stages": t.stage, "want": stages})
}

// replay feeds retained events through the same continuity checks as live ones.
// The caller holds s.mu.
func (s *clientState) replay(events []hostapi.WireEvent) {
	for _, ev := range events {
		s.recordEvent(ev)
	}
}

// verifyReconnect confirms that a session with persisted history is resumable
// and that every sequence gap seen by this client has been repaired. It runs
// after the client goroutine has stopped, so it may reconnect and replay
// directly; every slot is accounted for in the summary either way, so a silent
// skip cannot look like a passing verification.
func (s *clientState) verifyReconnect() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessionID == "" {
		s.runner.metrics.verificationSkips.Add(1)
		s.runner.log.write("verification_skipped", map[string]any{"client": s.id, "reason": "no session"})
		return
	}
	if s.turn == 0 {
		s.runner.metrics.verificationSkips.Add(1)
		s.runner.log.write("verification_skipped", map[string]any{"client": s.id, "reason": "no turn sent"})
		return
	}
	s.runner.metrics.verifications.Add(1)
	if s.client == nil {
		s.connect()
	}
	if s.client == nil {
		s.runner.recordProtocol("final_reconnect", errors.New("could not reconnect"))
		return
	}
	rr, err := s.client.ResumeSession(context.Background(), s.sessionID)
	if err != nil {
		if !isCode(err, hostapi.ErrCodeBusy) {
			s.runner.recordProtocol("final_resume", err)
		}
	} else {
		s.applyResumeLocked(rr)
		// The persisted transcript is the authoritative record of the session:
		// every assistant message in it must still be a planned stage of the
		// prompt it answers, including the ones from turns this lifetime never saw.
		msgs, herr := s.fetchTranscript(context.Background(), s.client, s.sessionID, rr)
		if herr != nil {
			s.runner.recordProtocol("final_history", herr)
		} else if agentMsgs, cerr := transcriptFromWire(msgs); cerr != nil {
			s.runner.recordProtocol("final_history_decode", cerr)
		} else {
			s.verifyTranscript(agentMsgs)
		}
	}
	missing := 0
	for _, seqs := range s.missing {
		missing += len(seqs)
	}
	if missing != 0 {
		s.runner.metrics.missingEvents.Add(int64(missing))
		s.runner.recordProtocol("unrepaired_event_gap", fmt.Errorf("client %d has %d missing events", s.id, missing))
	}
	s.runner.log.write("verification_complete", map[string]any{"client": s.id, "session": s.sessionID, "turns": s.turn})
}

// verifyTranscript re-derives every turn's plan from the markers in the persisted
// user messages and checks the assistant messages that answer them. It is the
// end-of-run, authoritative complement to the live event checks.
func (s *clientState) verifyTranscript(msgs agentcore.MessageList) {
	var token string
	stages := 0
	dynamicIDs := make(map[string]string)
	taskCalls := make(map[string]agentcore.ToolCallContent)
	tools := s.runner.toolsEnabled()
	for _, m := range msgs {
		switch msg := m.(type) {
		case agentcore.UserMessage:
			text := agentcore.ContentToText(msg.Content)
			if next := promptToken(text); next != "" {
				token = next
				stages = 0
				dynamicIDs = make(map[string]string)
				taskCalls = make(map[string]agentcore.ToolCallContent)
			} else if msg.Origin == agentcore.UserMessageOriginSubAgentReport && token != "" {
				// A report carrying this token's own child marker belongs to this
				// turn and must be the automatic follow-up the plan promised. A
				// report tagged with an earlier turn's child token is a late report:
				// pigo delivers a finished job to whichever run is active, so it is
				// legitimate and only counted, never judged against this token's plan.
				if !strings.Contains(text, token+"/") {
					s.runner.metrics.taskLateReports.Add(1)
					s.runner.log.write("late_task_report", map[string]any{"client": s.id, "token": token})
				} else if taskAutoFollowUp(token) {
					if !strings.Contains(text, "task: longstay auto") || !strings.Contains(text, taskReportMarker) {
						s.runner.recordProtocol("task_followup_mismatch", fmt.Errorf("token %s: invalid automatic child report", token))
					} else {
						s.runner.metrics.taskFollowUpsVerified.Add(1)
					}
				}
			} else {
				token, stages = "", 0
				dynamicIDs = make(map[string]string)
				taskCalls = make(map[string]agentcore.ToolCallContent)
			}
		case agentcore.ToolResultMessage:
			result := agentcore.ContentToText(msg.Content)
			recordDynamicID(dynamicIDs, msg.ToolName, result)
			if call, ok := taskCalls[msg.ToolCallID]; ok && msg.ToolName == "task" {
				recordTaskDynamicID(dynamicIDs, string(call.Arguments), result)
			}
			if (msg.ToolName == "task" || msg.ToolName == "task_output") && strings.Contains(result, taskReportMarker) {
				s.verifyTaskSessionIDs(token, result)
			}
		case agentcore.CompactionMessage:
			// The checkpoint stands in for the history before it, so nothing
			// before it can answer a later turn's plan.
			token, stages = "", 0
			dynamicIDs = make(map[string]string)
			taskCalls = make(map[string]agentcore.ToolCallContent)
		case agentcore.AssistantMessage:
			if token == "" {
				// Not a harness turn (a compacted summary, or a message from a
				// session this client did not create).
				continue
			}
			if strings.HasPrefix(agentcore.ContentToText(msg.Content), "SUMMARY-MARKER") {
				continue
			}
			if msg.StopReason == agentcore.StopReasonAborted || msg.StopReason == agentcore.StopReasonError {
				continue
			}
			want := planFor(token, stages, tools)
			if got := agentcore.ContentToText(msg.Content); got != want.Text {
				s.runner.recordProtocol("transcript_text_mismatch", fmt.Errorf("token %s stage %d: got %q, want %q", token, stages, got, want.Text))
			}
			if got := agentcore.ThinkingText(msg.Content); got != want.Thinking {
				s.runner.recordProtocol("transcript_thinking_mismatch", fmt.Errorf("token %s stage %d: got %q, want %q", token, stages, got, want.Thinking))
			}
			calls := msg.ToolCalls()
			for _, call := range calls {
				taskCalls[call.ID] = call
			}
			if len(calls) != len(want.Calls) {
				s.runner.recordProtocol("transcript_calls_mismatch", fmt.Errorf("token %s stage %d: got %d calls, want %d", token, stages, len(calls), len(want.Calls)))
			} else {
				for i, call := range calls {
					expectedArgs, err := resolvePlannedArguments(want.Calls[i].Arguments, dynamicIDs)
					if err != nil {
						s.runner.recordProtocol("transcript_call_mismatch", fmt.Errorf("token %s stage %d call %d: %w", token, stages, i, err))
						continue
					}
					if call.Name != want.Calls[i].Name || string(call.Arguments) != expectedArgs {
						s.runner.recordProtocol("transcript_call_mismatch", fmt.Errorf("token %s stage %d call %d", token, stages, i))
					}
				}
			}
			stages++
		}
	}
	s.runner.metrics.transcriptsVerified.Add(1)
}

// delay chooses a duration uniformly in [min,max].
func (s *clientState) delay(min, max time.Duration) time.Duration {
	if max <= min {
		return min
	}
	return min + time.Duration(s.rng.Int63n(int64(max-min)+1))
}

// truncate shortens s for a log line without splitting a rune.
func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// isCode reports whether err is a protocol error with the given code. A v2 wire
// error keeps its code all the way to the caller (§4.5).
func isCode(err error, code int) bool {
	var wireError *hostapi.WireError
	return errors.As(err, &wireError) && wireError.Code == code
}

// workspaceFor maps a client slot onto a workspace directory. With
// -workspace-pool N, N>0, several clients share one directory, which is the
// "two sessions in one workspace" case; N=0 gives every client its own.
func (r *runner) workspaceFor(id int) string {
	index := id
	if r.cfg.WorkspacePool > 0 {
		index = (id-1)%r.cfg.WorkspacePool + 1
	}
	return filepath.Join(r.workDir, fmt.Sprintf("client-%03d", index))
}
