package agenthost

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/roberChen/pigo/internal/agentcore"
	runcli "github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/compaction"
	"github.com/roberChen/pigo/internal/perf"
	"github.com/roberChen/pigo/internal/runtime"
)

// This file implements the host's run pump (spec-tui-host-split §4.1, §4.4, §4.8):
// one goroutine that owns the run from its RunStarted frame to its Done frame.
//
// The pump is the only place a run is executed, and it is started from inside the
// critical section that registered the run (the `go` there is the only thing done
// under the lock). Everything else — the hook, buildConfig, StartRun, the drain —
// happens off the lock, on this goroutine.
//
// Two rules matter more than they look:
//
//   - the finish closure is deferred first, so every exit path (including a
//     blocked prompt and a panic) clears the slot, resumes the queue and closes
//     run.done. Without it Close would wait forever on a run that has ended.
//   - the UserPromptSubmit hook runs inside the pump, before buildConfig and
//     before the user message is committed. That is the one place every start
//     path passes through, so a prompt is hooked exactly once, and a blocked
//     prompt leaves no dangling user message and writes nothing to the session.

// pump executes one foreground run. It is launched as `go h.pump(run)` from the
// critical section that registered the run; `run` shadows the run package inside
// this file, which is why the package is imported as runcli here.
func (h *agentHost) pump(run *activeRun) {
	// Snapshot the durable delivery batch under stateMu (the watcher installs it
	// before unlocking and starting the pump).
	h.stateMu.Lock()
	deliveryBatch := run.deliveryBatch
	h.stateMu.Unlock()
	if deliveryBatch != nil {
		defer deliveryBatch.Release()
	}
	fin := sync.OnceFunc(func() {
		// The post-Done pop side: the test-only stop sits before the lock is
		// taken, so a test can hold the run's exit open while a Submit lands (or
		// hold a Submit open until this pop has happened).
		if h.spec.QueueBarrier != nil {
			h.spec.QueueBarrier(BarrierBeforeDrainSnapshot)
		}
		// The change check is five stats, so it happens off the lock.
		var changed bool
		if h.reloader != nil {
			changed = h.reloader.Changed()
		}
		h.stateMu.Lock()
		if h.run == run {
			run.finished = true
			h.run = nil
		}
		// Done is the fallback for a compaction the run ended inside of: the
		// final CompactionEvent normally cleared the gate and returned the phase
		// to prompt, but an interrupted or crashed attempt never sent one. A
		// provider-held compaction is the exception: keep its gate so the
		// session stays in compaction mode for an explicit operator retry.
		if !run.compactionProviderHeld {
			h.clearAutoCompactGateLocked()
		}
		// Clearing the slot, popping the queue and registering the next run all
		// happen in this one critical section: a window where run == nil and
		// maint == nil would let a report in between and strand the head of the
		// queue.
		h.maybeResumeLocked(changed)
		h.publishSnapshotLocked()
		h.stateMu.Unlock()
		h.kickIdleSubAgentWatcher()
		// Closed outside the lock: a finalizer woken by done must see a published
		// final state.
		close(run.done)
	})
	defer fin()

	// The first run-scoped frame. RunStarted is emitted before the hook so a
	// blocked prompt still satisfies "every RunID has a start and an end". The
	// structured content is deep-copied: the frame must not alias the queued
	// prompt, which the run goroutine appends to the context.
	h.emit(RunStarted{RunID: run.runID, Prompt: run.prompt.Text, Content: cloneContentList(run.prompt.Content)})

	h.stateMu.Lock()
	b := h.binding
	h.stateMu.Unlock()
	if b == nil || b.agentCtx == nil {
		h.emitDone(run, Done{RunID: run.runID, Err: fmt.Errorf("agenthost: no session binding")})
		return
	}

	ctx := run.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	// Tag the run with this host's job scope so background sub-agent jobs it
	// launches are isolated from any other host sharing the registry.
	ctx = runtime.WithSubAgentOwnerScope(ctx, h.jobScope)
	// A synthetic idle sub-agent report run is unattended: mark it so the
	// permission gate fails closed instead of invoking an interactive Approver,
	// and install no Prompter asker below so the question tool reports that no
	// one can answer rather than hanging.
	synthetic := run.prompt.Origin == agentcore.UserMessageOriginSubAgentReport
	if synthetic {
		ctx = withNonInteractiveRun(ctx)
	}

	// UserPromptSubmit runs before the prompt is committed to the context: a
	// block aborts the turn without leaving a dangling user message, and the
	// notice goes through the one sequencer so its revision is monotonic.
	hs := h.hookSurfaceSnapshot(b)
	if hs.dispatcher != nil && run.prompt.Origin != agentcore.UserMessageOriginSubAgentReport {
		pc := runtime.RunConfig{Reminders: h.remindersSnapshot()}
		if block, reason := runcli.DispatchUserPromptSubmit(ctx, hs.dispatcher, &pc, hs.deps, run.prompt.Text); block {
			h.stateMu.Lock()
			h.reminders = pc.Reminders
			h.publishLocked(Notice{Text: "prompt blocked by hook: " + reason})
			h.stateMu.Unlock()
			h.emitDone(run, Done{RunID: run.runID, Err: fmt.Errorf("prompt blocked by hook: %s", reason)})
			return
		}
		// The hook may have registered reminder providers for this turn only.
		h.stateMu.Lock()
		h.reminders = pc.Reminders
		h.stateMu.Unlock()
	}

	// The prompt joins the context only after the hook admitted it. Content was
	// parsed by Submit from the composed text, so local images survive the queue.
	content := run.prompt.Content
	if content == nil {
		content = agentcore.ContentList{agentcore.NewTextContent(run.prompt.Text)}
	}
	b.agentCtx.Messages = append(b.agentCtx.Messages, agentcore.UserMessage{
		RoleField:  agentcore.RoleUser,
		Content:    content,
		Origin:     run.prompt.Origin,
		OutcomeIDs: append([]string(nil), run.prompt.OutcomeIDs...),
	})
	// The user message is now committed: publish the new history before the run
	// starts producing frames, so a front-end that saw RunStarted can already see
	// the prompt in the history. A hook-blocked prompt returned above and never
	// reaches here, so it publishes nothing.
	if deliveryBatch != nil {
		deliveryBatch.Appended()
	}
	h.commitCurrentView()

	tc, cfg := h.buildConfig(b)
	// A model whose provider never resolved (no credentials, or a host built
	// without one) would dereference nil inside the stream adapter on this
	// goroutine and take the process down. Report it as a failed run instead: the
	// front-end renders the Done error like any other, and the operator can see
	// which model could not be reached.
	if tc.Provider == nil {
		h.emitDone(run, Done{RunID: run.runID, Err: fmt.Errorf("no provider configured for model %q", tc.Model)})
		return
	}
	// The applied generation is stored here, right before the run uses it, and
	// published at once: Snapshot.Model.Budget must not wait for the run to end.
	h.applied.Store(tc)
	h.stateMu.Lock()
	h.publishSnapshotLocked()
	h.stateMu.Unlock()

	// The up-front image notice: the request layer strips an image the selected
	// model cannot accept, so without saying so the operator would think the
	// picture had been read. It is session-scoped, so it travels the sequencer.
	if notice := h.imageNoticeFor(content, tc); notice != "" {
		h.stateMu.Lock()
		h.publishLocked(Notice{Text: notice})
		h.stateMu.Unlock()
	}

	tr := &translator{runID: run.runID, emit: h.emit}
	tr.onTelemetry = h.foldTelemetry
	tr.onCompactionStart = func(attempt int) { h.enterAutoCompact(run, attempt) }
	tr.onCompaction = func(ev agentcore.CompactionEvent) { h.settleCompaction(run, ev) }

	if h.prompter != nil && !synthetic {
		ctx = agentcore.WithAskUser(ctx, h.prompter.Ask)
	}
	stream := runtime.StartRun(ctx, b.agentCtx, cfg)
	// Every agent event is observed before it is translated: a plugin or a
	// SessionEnd/PreCompact hook sees the raw event, never its frame.
	_, err := runtime.DrainStream(ctx, stream, runtime.StreamHandler{
		OnText:    tr.OnText,
		OnTurnEnd: tr.OnTurnEnd,
		OnEvent: func(ev agentcore.AgentEvent) {
			// The loop staged a history snapshot right before emitting this event;
			// flush it first so ViewChanged precedes the public frame describing
			// the same change (TurnEnd, Compaction).
			h.flushPendingView(ev)
			if hs.onEvent != nil {
				hs.onEvent(ev)
			}
			tr.OnEvent(ev)
		},
	})
	if err != nil && errors.Is(err, compaction.ErrProviderException) && !run.compactionProviderHeld {
		// The provider-held CompactionEvent may have been lost; the typed stream
		// error still guarantees the gate survives fin and Done carries the cause.
		h.stateMu.Lock()
		if h.run == run {
			run.compactionProviderHeld = true
			run.phase = phaseAutoCompact
			if h.gate.Attempt < 1 {
				h.gate.Attempt = 1
			}
			h.gate.Active, h.gate.Automatic = true, true
			h.gate.LastErr = err.Error()
			h.publishSnapshotLocked()
		}
		h.stateMu.Unlock()
	}
	// One perf report per user-visible run (never per sub-agent).
	perf.RunEnd(cfg.SessionID)
	// The run's messages settle the context readout once, before Done, so a
	// front-end that reads the snapshot when it sees Done has the final figures.
	h.settleUsage(b)
	// Persist the run's tail before Done, and keep the failure out of Err: a save
	// that failed did not fail the run, and a front-end reports it as
	// "Session save failed: …" beside a successful answer.
	var saveWarning error
	if perr := h.persist(); perr != nil {
		saveWarning = perr
	}
	h.stateMu.Lock()
	h.runSaveWarning = saveWarning
	h.stateMu.Unlock()
	// Publish any final history change the event stream did not carry (a
	// cancelled run records a terminal assistant turn in finish(), and a
	// compaction/follow-up rewrite may not have produced its own TurnEnd). This
	// runs before Done so a front-end reading history when it sees Done has the
	// final conversation.
	h.commitCurrentView()
	// An auto-run stopped by owner detach carries its documented cause on Done
	// so the front-end can distinguish it from a clean finish or a human cancel.
	if cause := h.runCancelCause(run); cause != nil {
		if err == nil {
			err = cause
		} else if !errors.Is(err, cause) {
			err = errors.Join(err, cause)
		}
	}
	h.emitDone(run, Done{RunID: run.runID, Err: err, SaveWarning: saveWarning})
}

// emitDone publishes the run's final frame and marks the run finished in the
// same step. The mark happens first so a front-end that reacts to Done with
// Cancel() can never reach a cancel func for a run that is already over, while
// the run slot itself stays registered until the deferred finish has popped the
// queue (a prompt submitted in that window must queue, not race the idle path).
// Every Done site in pump goes through here; the deferred finish also marks the
// run finished so a panic exit cannot leave it cancellable.
func (h *agentHost) emitDone(run *activeRun, done Done) {
	h.stateMu.Lock()
	run.finished = true
	h.stateMu.Unlock()
	h.emit(done)
}

// enterAutoCompact records that the loop started its own compaction attempt
// (spec-tui-host-split §4.3): the run stays the same run — same RunID, same
// cancel — and only its phase and the gate change, published together so no
// front-end sees Operation=auto-compact without the gate that explains it.
//
// The attempt number comes from the loop (CompactionStartEvent.Attempt). The
// host must not count it again: the gate's own counter belongs to the manual
// /compact attempt slot, which is a different thing entirely.
func (h *agentHost) enterAutoCompact(run *activeRun, attempt int) {
	if attempt < 1 {
		attempt = 1
	}
	h.stateMu.Lock()
	if h.run == run {
		run.phase = phaseAutoCompact
		h.gate.Active = true
		h.gate.Automatic = true
		h.gate.Attempt = attempt
		h.publishSnapshotLocked()
	}
	h.stateMu.Unlock()
}

// settleCompaction applies one compaction outcome to the gate: a retry keeps it
// active and records the attempt and the failure (so a front-end can say
// "attempt 2 failed: …" without keeping its own copy of the state), while the
// final event — success or the last failure — clears the gate and returns the
// run to an ordinary turn.
func (h *agentHost) settleCompaction(run *activeRun, ev agentcore.CompactionEvent) {
	h.stateMu.Lock()
	if h.run == run {
		if ev.Retrying {
			if ev.Attempt > 0 {
				h.gate.Attempt = ev.Attempt
			}
			h.gate.LastErr = ev.ErrorMessage
			h.gate.Active, h.gate.Automatic = true, true
			if ev.ErrorMessage != "" {
				run.compactionProviderHeld = true
			}
		} else {
			run.phase = phasePrompt
			h.gate = GateSnapshot{}
		}
		h.publishSnapshotLocked()
	}
	h.stateMu.Unlock()
}

// clearAutoCompactGateLocked is the Done fallback (spec §4.3): an automatic
// gate cannot outlive the run that raised it, and no other writer ever sets
// Automatic. It clears the gate without touching the manual one. The caller
// holds stateMu.
func (h *agentHost) clearAutoCompactGateLocked() {
	if h.gate.Automatic {
		h.gate = GateSnapshot{}
	}
}
