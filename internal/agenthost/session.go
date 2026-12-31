package agenthost

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/cli/ui"
	"github.com/roberChen/pigo/internal/compaction"
	"github.com/roberChen/pigo/internal/logging"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/session"
)

// This file implements the host's session and execution face
// (spec-tui-host-split §4.3, §4.4, §4.6): Submit and the queue, Cancel, the
// session switch (/new and /resume), and the persistence that keeps a session
// resumable. The close protocol lives in close.go: its seven-step finalizer has
// its own lifetime and is not part of the ordinary method matrix.
//
// The sequencing rule that shapes everything here is the one critical section:
// a run is registered, the queue entry is popped and the RunID is allocated in
// the same stateMu block, so there is never a window where run == nil and
// maint == nil and a report could slip in and strand the head of the queue.
// `go h.pump(run)` is the only thing the lock is held across.

// Submit accepts one prompt. The prompt is composed (skills expanded) and parsed
// into content off the lock, then the queue/run decision is made under stateMu:
// a run starts when nothing else owns the session, and otherwise the prompt
// joins the queue (or the pending auto-reload's payload).
//
// BuildUserContent returns an error only for a bad image reference. That must
// not swallow the message: the prompt falls back to plain text, so the operator
// sees "the picture was not attached" instead of "submit failed".
func (h *agentHost) Submit(ctx context.Context, req SubmitRequest) (SubmitResult, error) {
	var (
		text    string
		content agentcore.ContentList
	)
	if len(req.Content) > 0 {
		// Structured-content path (remote wire, spec-host-standard-interface
		// §3.3 item 5a): the caller built the content, so Raw is never parsed for
		// local image references and ui.BuildUserContent is skipped entirely.
		// Skills, when present, render as one leading text block using the same
		// framing as ComposePrompt (without appending Raw).
		if body, _, _ := h.renderSkillText(req.Skills); body != "" {
			content = append(content, agentcore.NewTextContent(body))
		}
		content = append(content, cloneContentList(req.Content)...)
		text = agentcore.ContentToText(content)
	} else {
		composed, err := h.ComposePrompt(req.Raw, req.Skills)
		if err != nil {
			return SubmitResult{}, err
		}
		text = composed.Prompt
		var cerr error
		content, cerr = ui.BuildUserContent(composed.Prompt)
		if cerr != nil {
			content = agentcore.ContentList{agentcore.NewTextContent(composed.Prompt)}
		}
	}
	display := req.Display
	if display == "" {
		display = req.Raw
	}
	if display == "" {
		display = firstTextBlockSummary(content)
	}
	p := QueuedPrompt{Text: text, Content: content, Display: display}

	if h.spec.QueueBarrier != nil {
		h.spec.QueueBarrier(BarrierBeforeEnqueue)
	}
	changed := h.reloader != nil && h.reloader.Changed()

	h.stateMu.Lock()
	h.idleAutoRuns = 0
	// The queue id is allocated lazily, at the first place the prompt can
	// actually be seen (the queue or the reload payload), and reused through
	// every later transition — see ensureQueueIDLocked. A Submit refused by
	// NoQueue therefore never advances nextQueueID (spec-acp-osc §4.1, R3-05).
	state, run, queueID, err := h.startRunLocked(changed, &p, req.NoQueue)
	h.stateMu.Unlock()
	if err != nil {
		return SubmitResult{State: SubmitRefused}, err
	}
	res := SubmitResult{State: state, QueueID: queueID}
	if run != nil {
		res.RunID = run.runID
	}
	return res, nil
}

// firstTextBlockSummary returns a short one-line preview of the first text block
// in content, used as the queue/UI display when the caller supplied structured
// content without a display string.
func firstTextBlockSummary(content agentcore.ContentList) string {
	for _, c := range content {
		tc, ok := c.(agentcore.TextContent)
		if !ok {
			continue
		}
		s := strings.Join(strings.Fields(tc.Text), " ")
		if s == "" {
			continue
		}
		if runes := []rune(s); len(runes) > 80 {
			s = string(runes[:80]) + "…"
		}
		return s
	}
	return ""
}

// startRunLocked is the single exit every path that starts a run goes through:
// Submit, the pop after Done, the auto-reload (success or failure), the
// post-compaction resume, a report window closing and /sh finishing. The caller
// holds stateMu.
//
// pending is non-nil when the prompt came from Submit (so the idle branch must
// not take the "queue is empty" exit); nil means the caller wants the head of
// the queue. The returned queue id is non-zero only for SubmitQueued.
func (h *agentHost) startRunLocked(changed bool, pending *QueuedPrompt, noQueue bool) (SubmitState, *activeRun, uint64, error) {
	if h.closing {
		return SubmitRefused, nil, 0, ErrClosed
	}
	// noQueue is the "this caller must never enter the host queue" flag a
	// serialized front-end (the ACP adapter) submits with: it drives every run
	// itself, so a prompt that cannot start now must be refused rather than
	// parked in the queue or merged into a pending reload's payload where that
	// front-end could not correlate or cancel it. Each refusal below is the same
	// branch a normal Submit would have queued from; nothing is written to the
	// queue, no QueueUpdate is published, the reload payload is untouched and no
	// queue id is allocated (spec-acp-osc §4.1).
	if h.reporting > 0 && h.shell == nil {
		// A report in flight may only be joined by a prompt that queues: the report
		// reads the message list, and appending to the queue does not touch it.
		if pending != nil {
			if noQueue {
				return SubmitRefused, nil, 0, ErrBusy
			}
			id := h.enqueueLocked(*pending)
			return SubmitQueued, nil, id, nil
		}
		return SubmitRefused, nil, 0, nil
	}
	if h.maint != nil {
		switch h.maint.kind {
		case maintAutoReload:
			// A later Submit replaces the pending reload payload wholesale (it is
			// the newer, complete prompt) but keeps the first id, so a front-end
			// can still correlate it.
			if pending != nil {
				if noQueue {
					return SubmitRefused, nil, 0, ErrBusy
				}
				h.mergeReloadPayloadLocked(*pending)
				return SubmitAwaitingReload, nil, 0, nil
			}
			return SubmitRefused, nil, 0, nil
		case maintCompactAttempt:
			// The gate admits prompts (they queue) but not a second operation.
			if pending != nil {
				if noQueue {
					return SubmitRefused, nil, 0, ErrBusy
				}
				id := h.enqueueLocked(*pending)
				return SubmitQueued, nil, id, nil
			}
			return SubmitRefused, nil, 0, nil
		default:
			// /reload, /rebuild, /mcp, /models fetch and /new /resume are not
			// receiving prompts: refuse rather than silently queue behind them.
			return SubmitRefused, nil, 0, ErrBusy
		}
	}
	if h.run != nil {
		if pending != nil {
			if noQueue {
				return SubmitRefused, nil, 0, ErrBusy
			}
			id := h.enqueueLocked(*pending)
			return SubmitQueued, nil, id, nil
		}
		return SubmitRefused, nil, 0, nil
	}
	// /sh holds the foreground shell. It may coexist with a run, so this check
	// sits after run's: a prompt sent during a run queues instead of failing.
	if h.shell != nil {
		if pending != nil {
			return SubmitRefused, nil, 0, ErrBusy
		}
		return SubmitRefused, nil, 0, nil
	}
	if h.gate.Active {
		if pending != nil {
			if noQueue {
				return SubmitRefused, nil, 0, ErrBusy
			}
			id := h.enqueueLocked(*pending)
			return SubmitQueued, nil, id, nil
		}
		return SubmitRefused, nil, 0, nil
	}
	if pending == nil && len(h.queue) == 0 {
		return SubmitRefused, nil, 0, nil
	}

	// A changed configuration file applies before this run. The prompt is parked
	// in the auto-reload's payload (not the queue), and the reload starts the run
	// when it finishes. The pop happens only here, so a prompt is never in two
	// places at once.
	if changed && h.reloader != nil {
		if noQueue && pending != nil {
			// Parking in the reload payload is a queue in everything but name:
			// refuse instead, leaving the payload (if any) and the queue alone.
			return SubmitRefused, nil, 0, ErrBusy
		}
		var p QueuedPrompt
		popped := false
		if pending != nil {
			p = *pending
		} else {
			p, popped = h.popLocked()
		}
		// The payload is the only place this prompt is visible while the reload
		// runs, so it gets its queue id here — the earliest point it can be
		// parked — and keeps it through a merge and a failed-reload requeue.
		h.ensureQueueIDLocked(&p)
		m := &activeMaint{kind: maintAutoReload, done: make(chan struct{}), payload: &p}
		h.maint = m
		h.reloadState.InProgress = true
		if popped {
			h.publishQueueLocked()
		}
		h.publishSnapshotLocked()
		go h.runAutoReload(m)
		return SubmitAwaitingReload, nil, 0, nil
	}

	var p QueuedPrompt
	popped := false
	if pending != nil {
		p = *pending
	} else {
		p, popped = h.popLocked()
	}
	h.runSeq++
	ctx, cancel := context.WithCancel(context.Background())
	run := &activeRun{
		runID:   fmt.Sprintf("run-%d", h.runSeq),
		prompt:  p,
		cancel:  cancel,
		phase:   phasePrompt,
		done:    make(chan struct{}),
		ctx:     ctx,
		autoRun: p.Origin == agentcore.UserMessageOriginSubAgentReport,
	}
	h.run = run
	if popped {
		// The queue just lost its head, so a front-end showing "queued" must be
		// told in the same critical section that started the run.
		h.publishQueueLocked()
	}
	h.publishSnapshotLocked()
	go h.pump(run)
	return SubmitStarted, run, 0, nil
}

// maybeResumeLocked starts the head of the queue when nothing else owns the
// session. Its guard list mirrors startRunLocked's precedence exactly, including
// /sh: a resume that ignored one of them would collide with the op that is
// finishing right now.
func (h *agentHost) maybeResumeLocked(changed bool) {
	defer h.kickIdleSubAgentWatcher()
	if h.closing || h.reporting > 0 || h.run != nil || h.maint != nil || h.gate.Active || h.shell != nil {
		return
	}
	if len(h.queue) == 0 {
		return
	}
	h.startRunLocked(changed, nil, false)
}

// enqueueLocked appends one prompt and republishes the queue. It also wakes any
// run parked in the follow-up wait (see queueWakeCh). The caller holds stateMu.
// It returns the prompt's queue id — allocated here when the prompt has none
// yet, kept when it already has one (a failed reload putting its payload back).
func (h *agentHost) enqueueLocked(p QueuedPrompt) uint64 {
	h.ensureQueueIDLocked(&p)
	h.queue = append(h.queue, p)
	// Close the current wake channel and install the next one: a run selecting on
	// the closed channel returns to drain the queue instead of waiting for a
	// background job. Queued human input wins over the background wait.
	if h.queueWake != nil {
		close(h.queueWake)
	}
	h.queueWake = make(chan struct{})
	h.publishQueueLocked()
	return p.ID
}

// ensureQueueIDLocked gives a prompt its queue id exactly once. A prompt's id is
// allocated the first time it becomes visible anywhere a front-end can see it —
// appended to the queue, or parked in the pending reload's payload — and is then
// carried through every later transition (merge into the payload, requeue after
// a failed reload). Allocating at Submit time instead would burn ids on prompts
// that were refused, and would leave a reload-parked prompt with no id at all.
// The caller holds stateMu.
func (h *agentHost) ensureQueueIDLocked(p *QueuedPrompt) {
	if p == nil || p.ID != 0 {
		return
	}
	h.nextQueueID++
	p.ID = h.nextQueueID
}

// queueWakeCh returns the channel the current follow-up wait should select on. It
// is captured before the queue is checked: an enqueue that races with an empty
// check closes the captured channel, so the wait cannot miss it (the usual
// capture-then-check broadcast pattern). It takes stateMu, so the pairing with
// enqueueLocked is exact.
func (h *agentHost) queueWakeCh() <-chan struct{} {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	if h.queueWake == nil {
		h.queueWake = make(chan struct{})
	}
	return h.queueWake
}

// WithdrawQueued removes one pending prompt by its queue id and reports whether
// it was there. It is a local-only optional seam — deliberately NOT part of the
// Host interface, which is frozen at its 36 methods, and never sent over the
// wire — for a front-end that submits with SubmitRequest.NoQueue and wants a
// belt-and-braces withdrawal if the host ever queued a prompt anyway
// (spec-acp-osc §3.5 step 4, §4.1).
//
// The id may name an entry in the queue or the prompt parked in a pending
// auto-reload's payload: both are queues in the only sense that matters to the
// caller, so both are withdrawn. An unknown id (never allocated, already
// drained, already withdrawn) reports false rather than guessing.
func (h *agentHost) WithdrawQueued(queueID uint64) bool {
	if queueID == 0 {
		return false
	}
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	for i := range h.queue {
		if h.queue[i].ID != queueID {
			continue
		}
		copy(h.queue[i:], h.queue[i+1:])
		h.queue[len(h.queue)-1] = QueuedPrompt{}
		h.queue = h.queue[:len(h.queue)-1]
		h.publishQueueLocked()
		return true
	}
	if h.maint != nil && h.maint.payload != nil && h.maint.payload.ID == queueID {
		// Drop the parked prompt itself, not just its id: the reload's completion
		// path starts whatever payload is left, and a withdrawn prompt must not
		// start a run nobody is waiting for.
		h.maint.payload = nil
		return true
	}
	return false
}

// popLocked removes the head of the queue. The caller holds stateMu and must
// publish the QueueUpdate itself (some paths pop and then start a run in the
// same critical section).
func (h *agentHost) popLocked() (QueuedPrompt, bool) {
	if len(h.queue) == 0 {
		return QueuedPrompt{}, false
	}
	p := h.queue[0]
	copy(h.queue, h.queue[1:])
	h.queue[len(h.queue)-1] = QueuedPrompt{}
	h.queue = h.queue[:len(h.queue)-1]
	return p, true
}

// publishQueueLocked republishes the whole queue as one session-scoped frame.
// The caller holds stateMu.
func (h *agentHost) publishQueueLocked() {
	items := append([]QueuedPrompt(nil), h.queue...)
	h.publishLocked(QueueUpdate{Items: items})
}

// mergeReloadPayloadLocked replaces the pending auto-reload's prompt wholesale.
// The content, text and display are the newer Submit's complete product, not a
// concatenation; the id stays so the front-end can still correlate it. A payload
// without an id yet (an older/abnormal state) gets one now, so the invariant
// "every parked prompt has an id" holds however it got there.
func (h *agentHost) mergeReloadPayloadLocked(p QueuedPrompt) {
	if h.maint == nil {
		return
	}
	var keep uint64
	if h.maint.payload != nil {
		keep = h.maint.payload.ID
	}
	merged := p
	merged.ID = keep
	h.ensureQueueIDLocked(&merged)
	h.maint.payload = &merged
}

// drainQueuedPrompts converts the queued prompts into user messages. It runs on
// the run goroutine (the seam is the loop's steering/follow-up hook), so the
// AgentContext is never mutated by the UI goroutine.
func (h *agentHost) drainQueuedPrompts() []agentcore.AgentMessage {
	h.stateMu.Lock()
	if len(h.queue) == 0 {
		h.stateMu.Unlock()
		return nil
	}
	items := h.queue
	h.queue = nil
	h.publishQueueLocked()
	h.stateMu.Unlock()

	msgs := make([]agentcore.AgentMessage, 0, len(items))
	for _, item := range items {
		content := item.Content
		if content == nil {
			content = agentcore.ContentList{agentcore.NewTextContent(item.Text)}
		}
		msgs = append(msgs, agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: content})
	}
	return msgs
}

// Cancel stops the cancellable work in flight: the foreground run (whatever its
// phase, until its Done frame is emitted), a manual compaction attempt, a
// rebuild, or an in-flight /sh. It never touches the queue — input the operator
// already sent survives an interrupt — and it returns false when there is
// nothing cancellable (the sticky gate between two attempts, an uncancellable
// maintenance op, a run that has already emitted Done, or a closing host).
func (h *agentHost) Cancel() bool {
	return h.CancelDetailed().Stopped
}

// CancelDetailed reads the active operation under stateMu, signals whatever is
// cancellable and reports what it found (spec-host-standard-interface §3.3 item
// 6). The operation precedence is run > maintenance > shell, and a run that has
// already emitted Done is no longer active (the slot may still be held until the
// deferred cleanup pops the queue). A non-cancellable maintenance op reports
// Running=true with Stopped=false. Nothing is cancelled while the host is
// closing: the finalizer already owns that.
func (h *agentHost) CancelDetailed() CancelResult {
	h.stateMu.Lock()
	if h.closing {
		h.stateMu.Unlock()
		return CancelResult{}
	}
	var res CancelResult
	var cancels []context.CancelFunc
	switch {
	case h.run != nil && !h.run.finished:
		res.Operation, res.RunID, res.Running = CancelOpRun, h.run.runID, true
		if h.run.cancel != nil {
			cancels = append(cancels, h.run.cancel)
		}
	case h.maint != nil:
		res.Running = true
		switch h.maint.kind {
		case maintCompactAttempt:
			res.Operation = CancelOpCompactAttempt
			if h.maint.cancel != nil {
				cancels = append(cancels, h.maint.cancel)
			}
		case maintRebuild:
			res.Operation = CancelOpRebuild
			if h.maint.cancel != nil {
				cancels = append(cancels, h.maint.cancel)
			}
		case maintReload, maintAutoReload:
			res.Operation = CancelOpReload
		case maintMCP:
			res.Operation = CancelOpMCP
		case maintFetch:
			res.Operation = CancelOpFetch
		case maintNewResume:
			res.Operation = CancelOpNewResume
		}
	case h.shell != nil:
		res.Operation, res.Running = CancelOpShell, true
		if h.shell.cancel != nil {
			cancels = append(cancels, h.shell.cancel)
		}
	}
	res.Stopped = len(cancels) > 0
	h.stateMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	return res
}

// NewSession starts a fresh session, persisting the outgoing one first.
func (h *agentHost) NewSession(ctx context.Context) (SessionResult, error) {
	return h.switchSession("")
}

// Resume loads a stored session, persisting the outgoing one first.
func (h *agentHost) Resume(ctx context.Context, id string) (SessionResult, error) {
	if err := h.closedErr(); err != nil {
		return SessionResult{}, err
	}
	if id == "" {
		return SessionResult{}, fmt.Errorf("agenthost: resume needs a session id")
	}
	return h.switchSession(id)
}

// switchSession is the one session-swap path: /new is the empty resume id. A
// save failure of the outgoing session is reported in PreviousSaveErr and does
// not stop the switch (the operator asked to leave, and the new session is
// independent); an assembly failure leaves the current session untouched.
func (h *agentHost) switchSession(resumeID string) (res SessionResult, err error) {
	// The maintenance slot keeps every other operation out for the duration: a
	// run, a report or a /sh that slipped in would be reading the binding while
	// it is replaced.
	_, fin, err := h.startMaint(maintNewResume)
	if err != nil {
		return SessionResult{}, err
	}
	defer func() { fin(err == nil, err) }()

	// 1. The outgoing session's unsaved tail. A failure is the warning, not the
	// end: the switch still happens.
	saveErr := h.persist()

	// 2. Clear the outgoing session's grants before anything is wired for the new
	// session: a new session never inherits the previous session's sessionTrusted
	// or alwaysApproved. This is the drop half of the policy transition, serialised
	// with ClearSessionGrants and /trust once under policyMu; switchSession's own
	// path then builds the new binding, reminder registry, hooks and catalog (so it
	// must NOT call ClearSessionGrants here).
	h.policyMu.Lock()
	h.dropSessionGrantsForSwitch()
	h.policyMu.Unlock()

	// 3. The new binding, assembled off the lock from everything the session does
	// not own (the configuration generation, the tool set, the prompt, the skills
	// and the shared collaborators).
	h.stateMu.Lock()
	prev := h.binding
	h.stateMu.Unlock()
	if prev == nil {
		return SessionResult{}, ErrBusy
	}
	var tools []agentcore.AgentTool
	sysPrompt := ""
	if prev.agentCtx != nil {
		tools = prev.agentCtx.Tools
		sysPrompt = prev.agentCtx.SystemPrompt
	}
	if len(tools) == 0 {
		tools = prev.tools
	}
	skills := prev.skills

	// A /new switch always mints a fresh session id: Spec.SessionID seeded the
	// first binding only, and a /resume takes the id from the stored header.
	b, replayPrefix, err := h.buildBinding(resumeID, "", tools, sysPrompt, skills)
	if err != nil {
		return SessionResult{}, err
	}
	b.telemetry = cli.NewTelemetryHolder()
	if h.jobs != nil {
		keep := b.header.ID
		if resumeID != "" {
			keep = b.header.ID
		}
		h.jobs.CloseIdleStoresExcept(keep)
	}
	// A new session starts a new reminder registry: the providers the previous
	// session's hooks registered must not follow the operator into this one. It
	// is built here and installed under stateMu — the registry is a host field the
	// pump reads through remindersSnapshot, so writing it unlocked would race that
	// reader. wireHooks below reuses this instance rather than creating another.
	freshReminders := run.TodoReminders(tools)
	h.stateMu.Lock()
	h.reminders = freshReminders
	h.stateMu.Unlock()
	h.wireHooks(context.Background(), b, resumeID != "")
	// The image gate is re-attached to this session's tool set: a /new or /resume
	// replaces agentCtx, and the tools' gate must keep reading the applied model.
	run.AttachImageCapability(tools, h.imageCap)
	// Sub-agent tools carried into the new session keep the host's permission gate.
	run.AttachAuthorizeToolCall(tools, h.authorizeToolCall)
	run.AttachHooksTrusted(tools, h.hooksTrusted)
	// A /new or /resume can change the actual system prompt/tools; re-resolve the
	// desired plan's fixed overhead for the new binding before any config is
	// built, preserving the model, window and shell choices.
	if prevDesired := h.desired.Load(); prevDesired != nil {
		next := *prevDesired
		if resumeID == "" {
			// /new is not a resume: drop any resumed-model reload override so a
			// later reload follows the reloaded configuration's model.
			if setter, ok := h.reloader.(interface{ SetResumedModel(string, string) }); ok {
				setter.SetResumedModel("", "")
			}
		} else if changed, restored := adoptResumedModel(b.header, &next); restored {
			// /resume adopts the stored session's model when it still resolves; an
			// invalid or removed configuration keeps the current default (prevDesired).
			if changed {
				if h.spec.APIKey != "" {
					h.creds.SetOverride(next.ProviderName, h.spec.APIKey)
				}
				b.header.Model, b.header.Provider = next.Model, next.ProviderName
			}
			if setter, ok := h.reloader.(interface{ SetResumedModel(string, string) }); ok {
				setter.SetResumedModel(next.Model, next.ProviderName)
			}
		} else if setter, ok := h.reloader.(interface{ SetResumedModel(string, string) }); ok {
			// Fallback kept the current default: drop a previous session's override.
			setter.SetResumedModel("", "")
		}
		next.Plan = h.planCompactionForBinding(next.ProviderName, next.Model, b)
		h.desired.Store(&next)
	}

	tc, _ := h.buildConfig(b)
	shared := h.sharedSnapshot()
	slashReg, catalog := h.buildCommandSurface(tc, b, shared)
	// Both projections come from collaborators with locks of their own (the MCP
	// manager and the trust store), so they are sampled before stateMu is taken:
	// the two locks never nest.
	mcpStatus := sampleMCPStatus(shared.mcp)
	var mcpTools []agentcore.AgentTool
	if shared.mcp != nil {
		mcpTools = shared.mcp.Tools()
	}
	trustInfo := sampleTrustInfo(h.trust, h.cwd)
	// The hint checks the store (os.Stat), so it is computed before the lock.
	// The hint belongs to the session the operator is now on: a fresh session has
	// nothing on disk yet, so it has no hint; a resumed one is already there.
	resumeHint := computeResumeHint(h.store, b.header)
	// The context-usage readout belongs to the conversation being entered, not the
	// one being left: /new resets it to zero, /resume derives it from the resumed
	// context (a resumed session with checkpoints has a known figure immediately).
	usage := usageForMessages(b.agentCtx.Messages, tc.Plan.Settings.ReplaysThinking())

	h.stateMu.Lock()
	h.binding = b
	h.replayPrefix = replayPrefix
	h.usageInfo = usage
	h.applied.Store(tc)
	h.commandCatalog = catalog
	h.skillRefs = projectSkills(b.skills)
	h.toolsSnapshot = append([]agentcore.AgentTool(nil), tools...)
	h.syncMCPToolsLocked(b, mcpTools)
	h.mcpStatus = mcpStatus
	h.trustInfo = trustInfo
	b.slashReg = slashReg
	h.resumeHint = resumeHint
	// The conversation changed because the session did: discard any snapshot a
	// previous run staged and publish the new history when its content actually
	// differs (a fresh empty session from an empty one emits nothing).
	h.pendingViews = nil
	h.publishSnapshotLocked()
	frame, viewChanged := h.commitViewLocked()
	view := SessionView{Snapshot: h.Snapshot(), History: replayHistoryLocked(b, h.replayPrefix)}
	h.stateMu.Unlock()
	if viewChanged {
		h.emit(frame)
	}

	return SessionResult{View: view, PreviousSaveErr: saveErr}, nil
}

// runAutoReload runs one automatic reload and then starts the prompt that was
// waiting for it. Both the success and the failure path continue that prompt:
// the operator's message is never dropped because a config file changed.
//
// The applied-changed flag is false on the failure path: recordStamps does not
// run when a reload fails, so reporting "changed" would register another
// auto-reload and loop forever.
func (h *agentHost) runAutoReload(m *activeMaint) {
	if h.spec.ReloadBarrier != nil {
		h.spec.ReloadBarrier("before")
	}
	out, reloadErr := h.reloader.Reload()
	if h.spec.ReloadBarrier != nil {
		h.spec.ReloadBarrier("after")
	}
	applied := false
	switch {
	case reloadErr != nil:
		h.stateMu.Lock()
		h.reloadState.LastErr = reloadErr.Error()
		h.reloadState.Summary = nil
		h.reloadState.At = time.Now()
		h.publishLocked(ReloadNotice{Text: fmt.Sprintf("config reload failed: %v", reloadErr)})
		h.publishSnapshotLocked()
		h.stateMu.Unlock()
	default:
		if _, err := h.applyReload(out); err != nil {
			h.stateMu.Lock()
			h.reloadState.LastErr = err.Error()
			h.reloadState.Summary = nil
			h.reloadState.At = time.Now()
			h.publishLocked(ReloadNotice{Text: fmt.Sprintf("config reload failed: %v", err)})
			h.publishSnapshotLocked()
			h.stateMu.Unlock()
			break
		}
		applied = true
		h.stateMu.Lock()
		h.reloadState.LastErr = ""
		h.reloadState.Summary = append([]string(nil), out.Summary...)
		h.reloadState.At = time.Now()
		h.publishLocked(ReloadNotice{Text: reloadNoticeText(out.Summary)})
		h.publishSnapshotLocked()
		h.stateMu.Unlock()
	}

	// Clear the slot and publish the final state, then (off the lock) compute
	// changed and continue the pending prompt exactly once.
	h.stateMu.Lock()
	payload := m.payload
	if h.maint == m {
		h.maint = nil
	}
	h.reloadState.InProgress = false
	h.publishSnapshotLocked()
	h.stateMu.Unlock()
	close(m.done)

	// appliedChanged answers one question only: did the reload we just ran leave
	// the disk differing from what is applied *again*? On the success path the
	// reloader recorded its stamps, so this is normally false and the pending
	// prompt starts immediately. On the failure path it must be false outright:
	// recordStamps never ran, so Changed() would still be true and re-checking it
	// would register another auto-reload, and another, forever — the prompt would
	// never start.
	appliedChanged := false
	if applied && h.reloader != nil {
		appliedChanged = h.reloader.Changed()
	}

	h.stateMu.Lock()
	state, _, _, err := h.startRunLocked(appliedChanged, payload, false)
	if state == SubmitRefused && !errors.Is(err, ErrClosed) && payload != nil {
		// Something else took the slot while the reload ran (a /reload, or a /sh):
		// put this prompt back at the tail of the queue and let the resume hook
		// pick it up. What goes back is the payload's own value — the same ID (no
		// fresh one is allocated, nextQueueID does not move), the same Text,
		// Content and Display, appended last — so the front-end keeps correlating
		// the row it was already shown. A closing host abandons it: the queue is
		// already void.
		h.enqueueLocked(*payload)
		h.maybeResumeLocked(appliedChanged)
	}
	h.stateMu.Unlock()
}

// persist writes the messages produced since the last save, advancing the leaf
// and the persisted cursor. It is a no-op when nothing new was produced, so an
// idle turn end never regenerates entry ids, and it never advances the cursor
// before the write succeeded.
//
// The three steps are inlined here rather than delegated to cli's helper: that
// helper takes the concrete *session.Store, and persistence must go through the
// narrow SessionStore so a test can inject a failure.
func (h *agentHost) persist() error {
	h.stateMu.Lock()
	b := h.binding
	if b == nil || b.agentCtx == nil || h.store == nil {
		h.stateMu.Unlock()
		return nil
	}
	store := h.store
	jobs := h.jobs
	header := b.header
	msgs := b.agentCtx.Messages
	curLeaf, persisted, compacted := b.curLeaf, b.persisted, b.compacted
	tc := h.desired.Load()
	suppressHint := h.maint != nil && h.maint.kind == maintNewResume
	h.stateMu.Unlock()

	changed := false
	var newLeaf string
	compactionPath := compacted || persisted > len(msgs)
	var attempted []agentcore.AgentMessage
	if compactionPath {
		attempted = append(attempted, msgs...)
	} else if persisted < len(msgs) {
		attempted = append(attempted, msgs[persisted:]...)
	}
	if len(attempted) == 0 && !compactionPath {
		return nil
	}
	persistCtx := context.Background()
	if header.ID != "" {
		persistCtx = agentcore.WithSessionID(persistCtx, header.ID)
	}
	if compactionPath {
		if tc != nil {
			header.Model, header.Provider = tc.Model, tc.ProviderName
		}
		header.UpdatedAt = time.Now().UTC()
		leaf, err := h.persistCompacted(store, header, curLeaf, msgs)
		if err != nil {
			logging.Logger("agenthost.persist").Error("session persist failed", "session_id", header.ID, "error", err)
			if jobs != nil {
				jobs.OnMessagesPersistenceFailed(persistCtx, attempted, err)
			}
			return err
		}
		newLeaf, changed = leaf, true
	} else {
		tail := msgs[persisted:]
		if tc != nil {
			header.Model, header.Provider = tc.Model, tc.ProviderName
		}
		header.UpdatedAt = time.Now().UTC()
		leaf, err := store.AppendBranch(header, curLeaf, tail)
		if err != nil {
			logging.Logger("agenthost.persist").Error("session persist failed", "session_id", header.ID, "error", err)
			if jobs != nil {
				jobs.OnMessagesPersistenceFailed(persistCtx, attempted, err)
			}
			return err
		}
		newLeaf, changed = leaf, true
	}
	if jobs != nil && len(attempted) > 0 {
		jobs.OnMessagesPersisted(persistCtx, attempted)
	}

	// The resume hint checks the store (os.Stat), so it is computed off-lock: a
	// publish and every lock-taking entry point must never wait on disk I/O.
	needHint := changed && !suppressHint && (newLeaf != curLeaf || len(msgs) != persisted)
	var hint string
	if needHint {
		hint = computeResumeHint(store, header)
	}

	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	if h.binding != b {
		// A session switch replaced the binding while we were writing: the cursor
		// belongs to a session nobody is on any more.
		return nil
	}
	b.header = header
	if changed {
		b.curLeaf = newLeaf
		b.persisted = len(msgs)
		b.compacted = false
		// The resume hint is recomputed when a persist of the session that is
		// still current actually moved a cursor — not when the switch saved the
		// session being left.
		if needHint {
			h.resumeHint = hint
		}
	}
	return nil
}

// persistCompacted writes a context that begins with a compaction checkpoint.
// It attaches the checkpoint to the session tree at its recorded cut point; a
// checkpoint that cannot be attached is an error (there is no linear-rewrite
// fallback, which could branch off the wrong node or discard unpersisted turns).
func (h *agentHost) persistCompacted(store SessionStore, header session.SessionHeader, curLeaf string, msgs agentcore.MessageList) (string, error) {
	leaf, appended, err := store.AppendCompactedContext(header, curLeaf, msgs)
	if err != nil {
		return "", err
	}
	if !appended {
		return "", fmt.Errorf("agenthost: compaction checkpoint could not be attached at leaf %q", curLeaf)
	}
	return leaf, nil
}

// settleUsage computes the run's context usage once, at the end of the run, and
// stores it for the next snapshot publish. There is no streaming field on
// purpose: a per-delta publish would make every text increment republish the
// whole snapshot.
func (h *agentHost) settleUsage(b *binding) {
	if b == nil || b.agentCtx == nil {
		return
	}
	replaysThinking := true
	if tc := h.applied.Load(); tc != nil {
		replaysThinking = tc.Plan.Settings.ReplaysThinking()
	}
	usage := usageForMessages(b.agentCtx.Messages, replaysThinking)
	h.stateMu.Lock()
	h.usageInfo = usage
	h.publishSnapshotLocked()
	h.stateMu.Unlock()
}

// usageForMessages computes the context-usage readout for a message list. It is
// the one estimator shared by run-end settlement, assembly and the session switch,
// so those paths cannot report different figures for the same conversation.
// An empty history yields the zero value (nothing measured yet).
//
// replaysThinking defaults to true (count thinking) when no wire capability is
// supplied; callers that know the model's wire pass it so the readout matches
// what the provider actually receives.
func usageForMessages(msgs agentcore.MessageList, replaysThinking ...bool) UsageInfo {
	if len(msgs) == 0 {
		return UsageInfo{}
	}
	replays := true
	if len(replaysThinking) > 0 {
		replays = replaysThinking[0]
	}
	est := compaction.EstimateContextTokensForWire(msgs, replays).Tokens
	usage := UsageInfo{
		Known:    true,
		Used:     est,
		Appended: est,
	}
	compactions := 0
	var lastCompaction *CompactionInfo
	for _, m := range msgs {
		if cm, ok := m.(agentcore.CompactionMessage); ok {
			compactions++
			lastCompaction = &CompactionInfo{
				Reason: "checkpoint",
				Before: cm.TokensBefore,
				After:  est,
			}
		}
	}
	usage.Compactions = compactions
	usage.LastCompaction = lastCompaction
	if last := lastAssistantUsage(msgs); last != nil {
		usage.Measured = true
		usage.Provider = last.InputTokens + last.OutputTokens
	}
	return usage
}

// lastAssistantUsage returns the fresh assistant usage block (C14); usage
// invalidated by a checkpoint is hidden from the context readout.
func lastAssistantUsage(msgs agentcore.MessageList) *agentcore.Usage {
	usage, _ := compaction.FreshAssistantUsage(msgs)
	return usage
}

// imageNoticeFor renders the up-front warning for a prompt that attached an
// image the selected model cannot accept. The request layer strips the image, so
// without this the operator would think it had been read.
func (h *agentHost) imageNoticeFor(content agentcore.ContentList, tc *turnConfig) string {
	if tc == nil || !agentcore.ContentHasImage(content) {
		return ""
	}
	if provider.ModelSupportsImages(tc.ProviderName, tc.Model) {
		return ""
	}
	return tc.Model + " does not accept image input; the attached image was not sent"
}
