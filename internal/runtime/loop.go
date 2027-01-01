// This file implements pi's two-layer agent loop (US-006, FR-1). It strings
// together streaming assistant responses, batch tool execution, and the loop's
// six hooks with control flow kept faithful to pi's runLoop:
//
//   - Inner loop: one turn = stream an assistant response → execute its tool
//     calls → feed the results back, repeating until an assistant message has no
//     tool calls (a natural turn end).
//   - Outer loop: after the inner loop settles, pull getFollowUpMessages; if any
//     are returned they become the next pending input and the inner loop runs
//     again, otherwise the run ends.
//
// Per-turn hooks after each turn_end: getSteeringMessages (pulled after tool
// execution and injected before the next turn), prepareNextTurn (may swap
// context / model / thinkingLevel), shouldStopAfterTurn (true ⇒ agent_end +
// exit). Three stop reasons are handled specially: length (the response was
// truncated by the token cap) fails every tool call so the model resends
// (failToolCallsFromTruncatedMessage); error ends the run, after the narrow
// failed-request repair (tool_fallback.go); aborted ends the run immediately.
//
// agentLoop starts a fresh run from a prompt already appended to the context.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/compaction"
	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/logging"
	"github.com/roberChen/pigo/internal/perf"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/session"
)

// TurnUpdate is the optional result of PrepareNextTurn: any non-nil field
// replaces the corresponding piece of loop state before the next turn. It lets
// a caller swap the trimmed context, system prompt, tool set, model, or
// thinking level between turns (FR-6).
type TurnUpdate struct {
	Messages      *agentcore.MessageList
	SystemPrompt  *string
	Tools         *[]agentcore.AgentTool
	Model         *string
	ThinkingLevel *agentcore.ThinkingLevel
}

// StopDecision is the result of the OnStop seam. Block=true prevents the run
// from ending; Guidance, when non-empty, is appended as a user-role message to
// steer the forced continuation (the Stop / SubagentStop hook's reason). The
// zero value (Block=false) lets the run end.
type StopDecision struct {
	Block    bool
	Guidance string
}

// RunConfig is the full configuration for a loop run: the per-turn streaming
// config (embedded LoopConfig), the batch tool-execution config, and the four
// loop-level hooks. Every hook is optional (nil = default behavior).
type RunConfig struct {
	LoopConfig
	// Batch holds the tool registry and the prepare/before/after hooks used to
	// execute each assistant message's tool calls.
	Batch agenttool.BatchConfig

	// GetFollowUpMessages is consulted after the inner loop settles (an assistant
	// message with no tool calls). Returning messages continues the outer loop
	// with them as the next input; returning none ends the run (FR-9).
	GetFollowUpMessages func(ctx context.Context, agentCtx *agentcore.AgentContext) []agentcore.AgentMessage
	// GetSteeringMessages is pulled after each turn's tool execution and injected
	// before the next turn (pi per-turn semantics, FR-8).
	GetSteeringMessages func(ctx context.Context) []agentcore.AgentMessage
	// ReserveSteeringMessages is the durable delivery counterpart of
	// GetSteeringMessages: the loop calls Appended after appending the batch and
	// Release on any path that does not append it.
	ReserveSteeringMessages func(ctx context.Context, agentCtx *agentcore.AgentContext) *DeliveryBatch
	// ReserveFollowUpMessages is the durable delivery counterpart of
	// GetFollowUpMessages.
	ReserveFollowUpMessages func(ctx context.Context, agentCtx *agentcore.AgentContext) *DeliveryBatch
	// OnToolResultsAppended runs on the loop goroutine right after tool results
	// are appended to agentCtx.Messages (used by the out-of-band outcome ledger).
	OnToolResultsAppended func(ctx context.Context, agentCtx *agentcore.AgentContext, results []agentcore.ToolResultMessage)
	// OnToolResultsDiscarded runs when tool results were produced but never
	// appended; reserved outcome leases are released.
	OnToolResultsDiscarded func(ctx context.Context, results []agentcore.ToolResultMessage)
	// OnMessagesPersisted / OnMessagesPersistenceFailed are driver callbacks.
	// They are invoked on every persistence attempt for the exact persisted or
	// attempted message slice; the runtime loop itself does not call them.
	OnMessagesPersisted         func(ctx context.Context, msgs []agentcore.AgentMessage)
	OnMessagesPersistenceFailed func(ctx context.Context, msgs []agentcore.AgentMessage, err error)
	// OnLoopExit runs when the loop goroutine exits; it releases reservations
	// that were never appended and never judges persistence.
	OnLoopExit func(ctx context.Context)
	// PrepareNextTurn runs after each turn_end and may swap context / model /
	// thinkingLevel for the next turn (FR-6).
	PrepareNextTurn func(ctx context.Context, agentCtx *agentcore.AgentContext) *TurnUpdate
	// ShouldStopAfterTurn runs after each turn_end; true ends the run with an
	// agent_end event (FR-7).
	ShouldStopAfterTurn func(ctx context.Context, agentCtx *agentcore.AgentContext) bool

	// OnStop, when set, is consulted right before the run would end naturally (no
	// tool calls and no follow-up messages). Returning a decision with Block=true
	// keeps the loop running: any Guidance is appended as a user-role message to
	// steer the continued run (Stop / SubagentStop hooks, US-008/009, FR-10). The
	// seam carries no loop-protection itself — the caller's decorator owns the
	// consecutive-block counter and the FR-12 force-stop limit, so an ill-behaved
	// hook cannot loop forever. nil or a non-blocking decision lets the run end.
	OnStop func(ctx context.Context, agentCtx *agentcore.AgentContext) *StopDecision

	// OnHistoryCommit, when set, is called on the loop goroutine at the safe
	// points where the committed message history changed: right before a
	// TurnEndEvent is emitted (after the turn's assistant message and tool
	// results are appended) and right before a successful CompactionEvent is
	// emitted (after the rebuilt context is installed). ev is the event about to
	// be emitted (a TurnEndEvent or a successful CompactionEvent), so a caller
	// can pair the snapshot with its frame. The callback must copy msgs if it
	// keeps them; it must not retain or mutate the slice.
	OnHistoryCommit func(ev agentcore.AgentEvent, msgs agentcore.MessageList)

	// Reminders holds the per-turn system-reminder providers (US-002, FR-1/FR-2).
	// When non-empty, ephemeral <system-reminder> messages are injected into each
	// turn's LLM request through the existing TransformContext seam, so they never
	// enter the persisted history. nil / empty = no injection.
	Reminders *ReminderRegistry

	// EventBuffer is the buffer size of the emitted EventStream. 0 gives fully
	// synchronous back-pressure (matching pi's awaited emit).
	EventBuffer int

	// SessionID, when set, is carried in the run's agent_start event so a
	// stream-json consumer sees the backing session id in the first event and can
	// resume the run later (mirrors pi/Claude Code). It is also the session key
	// under which auto-compaction checkpoints are persisted (see MemoryRoot).
	SessionID string

	// MemoryRoot, when non-empty (together with SessionID), enables checkpoint
	// persistence for the "infinite context" feature (#480/#481): after a
	// successful auto-compaction the collapsed prefix's summary is written as a
	// checkpoint under <MemoryRoot>/sessions/<SessionID>/checkpoint.md so a later
	// run can reload it instead of replaying the whole transcript. It is left ""
	// when persistent memory is disabled (memory.enabled=false), which fully
	// disables checkpoint writing. A checkpoint write failure is non-fatal.
	MemoryRoot string

	// DeferCheckpointWrite lets a driver that controls install and persistence
	// ordering write the checkpoint file itself (runtime.WriteCompactionCheckpoint)
	// after both succeeded. It only affects the manual /compact path.
	DeferCheckpointWrite bool

	// BeforeCompaction persists the live context before summarization and returns
	// how many leading messages are now durable (-1 skips the check, nil skips).
	// It is called once per compaction, after the trigger decision and before any
	// summarization request. A non-nil error aborts compaction permanently; a
	// compaction result whose cut point lies beyond the persisted prefix is
	// refused so a checkpoint never folds a user turn that never reached disk.
	BeforeCompaction func(ctx context.Context, msgs agentcore.MessageList) (persisted int, err error)

	// compactionBlocked suppresses another automatic compaction in the same
	// response epoch (C11/C14): a failed/installed/no-op attempt blocks retries
	// until a fresh assistant response or new user turn resets it.
	compactionBlocked bool
	// budgetExhausted suppresses automatic compaction for the rest of this run
	// after a degraded/permanent failure; it is not reset by an assistant reply.
	budgetExhausted bool
	// compactionSeq gives per-run degradation notices a distinguishable ordinal.
	compactionSeq int
}

// LoopEventStream is the stream returned by the loop entry points: it carries
// AgentEvents and yields the messages newly produced during the run.
type LoopEventStream = agentcore.EventStream[agentcore.AgentEvent, []agentcore.AgentMessage]

// agentLoop starts a fresh run. The caller has already appended the initiating
// user message(s) to agentCtx.Messages. It returns immediately with an
// EventStream; a producer goroutine drives the loop and closes the stream when
// the run ends.
func agentLoop(ctx context.Context, agentCtx *agentcore.AgentContext, cfg RunConfig) *LoopEventStream {
	stream := agentcore.NewEventStream[agentcore.AgentEvent, []agentcore.AgentMessage](cfg.EventBuffer)
	go runLoop(ctx, agentCtx, cfg, stream)
	return stream
}

// StartRun is the exported entry point for a fresh run, used by out-of-package
// drivers (the interactive REPL, US-022). It is a thin wrapper over agentLoop so
// the loop internals stay unexported while callers outside the package can
// still launch a run and consume its event stream.
func StartRun(ctx context.Context, agentCtx *agentcore.AgentContext, cfg RunConfig) *LoopEventStream {
	return agentLoop(ctx, agentCtx, cfg)
}

// syncProducedAssistantTail reconciles the run journal with a terminal context
// tail without overwriting a newer journal entry with an older retained turn.
// Assistant messages carry a monotonic run timestamp, so a non-zero timestamp
// identifies the journaled copy exactly; only an unstamped legacy tail falls back
// to the positional rule.
func syncProducedAssistantTail(produced []agentcore.AgentMessage, last agentcore.AssistantMessage) []agentcore.AgentMessage {
	if last.Timestamp != 0 {
		for i := len(produced) - 1; i >= 0; i-- {
			if a, ok := produced[i].(agentcore.AssistantMessage); ok && a.Timestamp == last.Timestamp {
				produced[i] = last
				return produced
			}
		}
		return append(produced, last)
	}
	if n := len(produced); n > 0 {
		if a, ok := produced[n-1].(agentcore.AssistantMessage); ok && a.Timestamp == 0 {
			produced[n-1] = last
			return produced
		}
	}
	return append(produced, last)
}

// runLoop is the producer: it drives the two-layer loop, emitting events onto
// stream and setting the stream result to the messages produced during the run.
func runLoop(ctx context.Context, agentCtx *agentcore.AgentContext, cfg RunConfig, stream *LoopEventStream) {
	// C14: initialize the run's monotonic message clock from the loaded history
	// so a resume never reuses a timestamp from before the last persisted turn.
	if cfg.Clock == nil {
		cfg.Clock = agentcore.NewMessageClock(agentcore.MaxMessageTimestamp(agentCtx.Messages))
	} else {
		cfg.Clock.Observe(agentcore.MaxMessageTimestamp(agentCtx.Messages))
	}
	if cfg.Notice != nil {
		seen := make(map[string]struct{}, len(cfg.Warnings))
		for _, warning := range cfg.Warnings {
			if warning == "" {
				continue
			}
			if _, dup := seen[warning]; dup {
				continue
			}
			seen[warning] = struct{}{}
			cfg.Notice(warning)
		}
	}
	// Carry the session id on the run context so sub-agent outcome delivery and
	// tool calls resolve the current session scope (not just tools that inject it).
	if cfg.SessionID != "" && agentcore.SessionIDFromContext(ctx) == "" {
		ctx = agentcore.WithSessionID(ctx, cfg.SessionID)
	}
	// Background jobs remember which foreground run launched them. This lets a
	// later run deliver old reports without waiting for unrelated running jobs.
	ctx = withSubAgentRunMarker(ctx)
	// Wire request-view tool-result folding before reminders: stale large tool
	// results are replaced only in the per-request copy when the context nears
	// the compaction trigger, so the durable history stays complete.
	if cfg.Compaction.Enabled && cfg.Compaction.PruneToolResults {
		cfg.TransformContext = wrapToolResultPrune(cfg.TransformContext, func() int {
			b := resolveRunBudget(&cfg)
			if b.Disabled {
				return 0
			}
			return b.TriggerTokens
		})
	}
	// Wire per-turn system-reminder injection (US-002) onto the TransformContext
	// seam. Reminders are appended to the request-shaped copy only, so they stay
	// ephemeral: never written back to agentCtx.Messages, never persisted, never
	// swept into a compaction summary.
	if !cfg.Reminders.Empty() {
		cfg.TransformContext = cfg.Reminders.wrapTransform(cfg.TransformContext)
	}
	startIdx := len(agentCtx.Messages)
	runStarted := time.Now()
	if cfg.OnLoopExit != nil {
		defer cfg.OnLoopExit(ctx)
	}
	runLog := logging.Resolve(ctx).With("component", "agent.loop", "session_id", agentcore.SessionIDFromContext(ctx), "model", cfg.Model)
	runLog.Info("agent run start", "messages", len(agentCtx.Messages), "tools", len(agentCtx.Tools))
	defer func() {
		status := "done"
		if ctx.Err() != nil {
			status = ctx.Err().Error()
		}
		// Do not read agentCtx.Messages here: the stream closes after the loop
		// exits, and a caller may append to the context once its drain returns.
		// The start message count is captured before the loop instead.
		runLog.Info("agent run end", "status", status, "start_messages", startIdx, "duration_ms", time.Since(runStarted).Milliseconds())
	}()
	// Failed-request recovery: see tool_fallback.go for the scenarios in which a
	// rejected turn has its images removed, or the tool output it just added
	// replaced by an abnormal placeholder, and is retried once. The policy touches
	// only that turn: it installs nothing on the context, so later calls behave as
	// they always did.
	toolPolicy := newToolFallback(provider.ModelImageSupportDeclared(cfg.Provider, cfg.Model))
	// lastReqLen tracks how many messages the most recent request carried. The
	// repair needs the delta between two requests to tell "this request added a
	// view_image picture" from "the conversation already had one".
	lastReqLen := startIdx
	// tel accumulates structured telemetry (turn count, per-tool durations,
	// truncation count, compaction count, latest context-utilization ratio) from
	// the events emitted below, surfaced as a TelemetryEvent at run end.
	tel := newTelemetry()
	// produced is the run's independent journal of messages it created. It is
	// deliberately not derived from agentCtx.Messages[startIdx:]: auto-compaction
	// rewrites the live context to a shorter checkpoint + tail, so an index-based
	// delta would vanish or expose unrelated retained messages at run end.
	produced := make([]agentcore.AgentMessage, 0, 8)
	record := func(msgs ...agentcore.AgentMessage) {
		produced = append(produced, msgs...)
	}
	newMessages := func() []agentcore.AgentMessage {
		if len(produced) == 0 {
			return nil
		}
		out := make([]agentcore.AgentMessage, len(produced))
		copy(out, produced)
		return out
	}
	notifyHistoryCommit := func(ev agentcore.AgentEvent) {
		if cfg.OnHistoryCommit == nil {
			return
		}
		switch e := ev.(type) {
		case agentcore.TurnEndEvent:
			cfg.OnHistoryCommit(ev, agentCtx.Messages)
		case agentcore.CompactionEvent:
			// A successful compaction (no error, not a retry, something folded)
			// is the only compaction that rewrites the committed history; a
			// failed or no-op attempt leaves the context untouched.
			if e.ErrorMessage == "" && !e.Retrying && e.SummarizedCount > 0 {
				cfg.OnHistoryCommit(ev, agentCtx.Messages)
			}
		}
	}
	emit := func(ev agentcore.AgentEvent) error {
		notifyHistoryCommit(ev)
		tel.observe(ev)
		return stream.Emit(ctx, ev)
	}
	// emitFrom wraps the raw stream.Emit callback handed to streamAssistantResponse
	// and ExecuteToolCalls so telemetry observes those events (message_* and
	// tool_execution_*) too, without changing their signatures.
	emitFrom := func(c context.Context, ev agentcore.AgentEvent) error {
		tel.observe(ev)
		return stream.Emit(c, ev)
	}

	// emitFinal delivers one event after the run's context is already done, which
	// is exactly when stream.Emit drops events: a cancelled run still owes its
	// consumer the closing "compaction gave up" report, or a front-end would hold
	// a retrying indicator that never resolves. The short independent deadline is
	// enough for a consumer still draining, and cannot stall shutdown for one that
	// has walked away.
	emitFinal := func(ev agentcore.AgentEvent) {
		tel.observe(ev)
		c, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), time.Second)
		defer cancel()
		_ = stream.Emit(c, ev)
	}

	// abortErr, when set, terminates the run with a provider/compaction error
	// without recording a cancelled turn.
	var abortErr error
	// finish emits the telemetry summary then agent_end (unless suppressed by a
	// prior emit error), records the run result, and closes the stream exactly
	// once. Telemetry is emitted first so a consumer sees the run's structured
	// metrics immediately before the terminal event.
	finish := func() {
		// A run cancelled by the caller still owes the transcript a terminal
		// assistant turn: without one, a resume sees a question that was never
		// answered, and the partial text the user already watched stream in would
		// vanish from the history. recordCancelledTurn is idempotent (it leaves an
		// already-terminal assistant message untouched) and is a no-op while the
		// context is alive.
		if ctx.Err() != nil {
			recordCancelledTurn(agentCtx, cfg.LoopConfig)
		}
		// Keep the journal in sync with a terminal assistant turn that was
		// appended or rewritten by the cancel path or by an emit failure. Match
		// the context tail by its monotonic timestamp rather than blindly
		// replacing the last journal entry: after a request repair the tail may be
		// an older retained failed assistant while the newest journal entry is the
		// retried terminal error.
		if len(agentCtx.Messages) > 0 {
			if last, ok := agentCtx.Messages[len(agentCtx.Messages)-1].(agentcore.AssistantMessage); ok {
				produced = syncProducedAssistantTail(produced, last)
			}
		}
		_ = emit(tel.summary())
		msgs := newMessages()
		_ = emit(agentcore.AgentEndEvent{Messages: msgs})
		if abortErr != nil {
			stream.SetError(abortErr)
		} else {
			stream.SetResult(msgs)
		}
		stream.Close()
	}
	finishWithError := func(err error) {
		abortErr = err
		finish()
	}

	if err := emit(agentcore.AgentStartEvent{SessionID: cfg.SessionID}); err != nil {
		finish()
		return
	}

	for { // outer loop: pending / follow-up messages
		for { // inner loop: turns until no tool calls
			if err := emit(agentcore.TurnStartEvent{}); err != nil {
				finish()
				return
			}

			// The request about to be sent carries everything up to lastReqLen; the
			// messages appended after it are what this request adds. Snapshot the
			// boundary before the stream appends its partial assistant message.
			prevReqLen := lastReqLen
			lastReqLen = len(agentCtx.Messages)
			assistant, err := streamAssistantResponse(ctx, agentCtx, cfg.LoopConfig, emitFrom)
			if err != nil {
				// emit was cancelled mid-stream; finish records the terminal turn.
				finish()
				return
			}
			if assistant.StopReason != agentcore.StopReasonError && assistant.StopReason != agentcore.StopReasonAborted {
				cfg.compactionBlocked = false
			}

			switch assistant.StopReason {
			case agentcore.StopReasonLength:
				// Truncated by the token cap: fail every tool call so the model
				// resends, then continue feeding back.
				toolResults := failToolCallsFromTruncatedMessage(agentCtx, assistant, cfg.Clock)
				record(assistant)
				for _, tr := range toolResults {
					record(tr)
				}
				if err := emit(agentcore.TurnEndEvent{Message: assistant, ToolResults: toolResults}); err != nil {
					finish()
					return
				}
				if stop, abortErr := afterTurn(ctx, agentCtx, &cfg, true, emit, emitFinal, tel, record); abortErr != nil {
					finishWithError(abortErr)
					return
				} else if stop {
					finish()
					return
				}
				continue
			case agentcore.StopReasonError:
				// Record a non-empty failed assistant before asking the repair policy
				// whether to retry, so its text/thinking survives in durable history
				// instead of being deleted by the retry. Only a completely empty error
				// turn is omitted (after a diagnostic); recover itself never mutates
				// the failed message.
				recorded := false
				if assistantHasContent(assistant) {
					record(assistant)
					recorded = true
				}
				// tool_fallback.go decides whether the request is repairable: the
				// provider named an image (explicit), the conversation shape isolates
				// one (structural: image-free before this request, one added now by a
				// tool call, model not declared vision-capable), or the request added
				// tool output that the endpoint may be rejecting (general). The images
				// are removed / the output is replaced by an abnormal placeholder and
				// this turn is retried, once per run. Anything else keeps the error
				// terminal.
				if toolPolicy.recover(ctx, agentCtx, prevReqLen, assistant, emit) {
					if !recorded {
						dropEmptyFailedAssistant(agentCtx, assistant)
						diag.Diagf("omitting completely empty failed assistant turn before repair retry")
					}
					continue
				}
				// Terminal failure: emit the turn end and stop.
				if !recorded {
					record(assistant)
				}
				_ = emit(agentcore.TurnEndEvent{Message: assistant})
				finish()
				return
			case agentcore.StopReasonAborted:
				// Terminal: emit the turn end and stop.
				record(assistant)
				_ = emit(agentcore.TurnEndEvent{Message: assistant})
				finish()
				return
			}

			calls := toAgentToolCalls(assistant.ToolCalls())
			if len(calls) == 0 {
				// Natural turn end: no tools to run.
				record(assistant)
				if err := emit(agentcore.TurnEndEvent{Message: assistant}); err != nil {
					finish()
					return
				}
				if stop, abortErr := afterTurn(ctx, agentCtx, &cfg, false, emit, emitFinal, tel, record); abortErr != nil {
					finishWithError(abortErr)
					return
				} else if stop {
					finish()
					return
				}
				break // exit inner loop → consult follow-up messages
			}

			// Inject the run-level emitter into the context so tools (notably the
			// generic task tool) can retrieve it via ProgressEmitterFromContext and
			// surface a dispatched sub-agent's progress up this parent event stream.
			// emitFrom feeds the parent stream and is run-scoped, so a child's
			// SubAgentProgressEvent lands on the right run's stream.
			toolCtx := agentcore.WithProgressEmitter(ctx, emitFrom)
			// Carry the session id too: a sub-agent tool parents the session it creates
			// to this conversation so a later continuation call can find it.
			toolCtx = agentcore.WithSessionID(toolCtx, cfg.SessionID)
			toolResults, allTerminate := agenttool.ExecuteToolCalls(toolCtx, cfg.Batch, calls, emitFrom)
			for i := range toolResults {
				if toolResults[i].Timestamp == 0 {
					toolResults[i].Timestamp = cfg.Clock.Next()
				}
			}
			if len(toolResults) == 0 {
				record(assistant)
			} else {
				appended := false
				func() {
					defer func() {
						if !appended && cfg.OnToolResultsDiscarded != nil {
							cfg.OnToolResultsDiscarded(ctx, toolResults)
						}
					}()
					record(assistant)
					for _, tr := range toolResults {
						agentCtx.Messages = append(agentCtx.Messages, tr)
						record(tr)
					}
					appended = true
				}()
				if cfg.OnToolResultsAppended != nil {
					cfg.OnToolResultsAppended(ctx, agentCtx, toolResults)
				}
			}
			if err := emit(agentcore.TurnEndEvent{Message: assistant, ToolResults: toolResults}); err != nil {
				finish()
				return
			}
			if allTerminate {
				// Every tool asked to terminate the run.
				finish()
				return
			}
			if stop, abortErr := afterTurn(ctx, agentCtx, &cfg, true, emit, emitFinal, tel, record); abortErr != nil {
				finishWithError(abortErr)
				return
			} else if stop {
				finish()
				return
			}
			// Feed the tool results back into the next turn.
		}

		// Inner loop settled: consult follow-up messages. The durable reserve seam
		// wins when installed; legacy GetFollowUpMessages remains for tests and
		// sessionless/ephemeral drivers.
		if cfg.ReserveFollowUpMessages != nil {
			if batch := cfg.ReserveFollowUpMessages(ctx, agentCtx); batch != nil {
				appended := appendDeliveryBatch(agentCtx, batch, record)
				if appended {
					cfg.compactionBlocked = false
					continue // outer loop with the follow-ups as new input
				}
			}
		} else if cfg.GetFollowUpMessages != nil {
			if follow := cfg.GetFollowUpMessages(ctx, agentCtx); len(follow) > 0 {
				agentCtx.Messages = append(agentCtx.Messages, follow...)
				record(follow...)
				cfg.compactionBlocked = false
				continue // outer loop with the follow-ups as new input
			}
		}
		// Stop hook: the run is about to end naturally. A hook may block the end
		// and force a continuation, feeding its guidance back as the next input
		// (US-008/009, FR-10). The consecutive-block counter and force-stop limit
		// (FR-12) live in the decorator behind OnStop, so this seam stays simple.
		if cfg.OnStop != nil {
			if dec := cfg.OnStop(ctx, agentCtx); dec != nil && dec.Block {
				if dec.Guidance != "" {
					// The guidance is harness text, not something the human typed:
					// mark it so the compaction ledger does not record it as a user
					// requirement (agentcore.UserMessage.IsSynthetic).
					guidance := agentcore.UserMessage{
						RoleField: agentcore.RoleUser,
						Content:   agentcore.ContentList{agentcore.NewTextContent(dec.Guidance)},
						Origin:    agentcore.UserMessageOriginHookGuidance,
					}
					agentCtx.Messages = append(agentCtx.Messages, guidance)
					record(guidance)
				}
				cfg.compactionBlocked = false
				continue // outer loop: keep the run alive
			}
		}
		break
	}

	finish()
}

// appendDeliveryBatch appends a reserved delivery batch exactly once and marks
// it appended; on any non-append path its leases are released. It returns
// whether messages were appended.
func appendDeliveryBatch(agentCtx *agentcore.AgentContext, batch *DeliveryBatch, record func(...agentcore.AgentMessage)) bool {
	if batch == nil {
		return false
	}
	defer batch.Release()
	if len(batch.Messages) == 0 {
		return false
	}
	agentCtx.Messages = append(agentCtx.Messages, batch.Messages...)
	if record != nil {
		record(batch.Messages...)
	}
	batch.Appended()
	return true
}

// afterTurn runs the per-turn hooks after a turn_end. When hadToolExecution is
// true it first pulls getSteeringMessages and injects them before the next turn
// (pi per-turn semantics). It then applies prepareNextTurn, runs auto-compaction
// when the context has outgrown its window, and finally consults
// shouldStopAfterTurn, returning true when the run should end.
func afterTurn(ctx context.Context, agentCtx *agentcore.AgentContext, cfg *RunConfig, hadToolExecution bool, emit func(agentcore.AgentEvent) error, emitFinal func(agentcore.AgentEvent), tel *telemetry, record func(...agentcore.AgentMessage)) (stop bool, abortErr error) {
	if hadToolExecution {
		if cfg.ReserveSteeringMessages != nil {
			if batch := cfg.ReserveSteeringMessages(ctx, agentCtx); batch != nil {
				if appendDeliveryBatch(agentCtx, batch, record) {
					cfg.compactionBlocked = false
				}
			}
		} else if cfg.GetSteeringMessages != nil {
			if steer := cfg.GetSteeringMessages(ctx); len(steer) > 0 {
				agentCtx.Messages = append(agentCtx.Messages, steer...)
				if record != nil {
					record(steer...)
				}
				cfg.compactionBlocked = false
			}
		}
	}
	if cfg.PrepareNextTurn != nil {
		if upd := cfg.PrepareNextTurn(ctx, agentCtx); upd != nil {
			applyTurnUpdate(agentCtx, cfg, upd)
		}
	}
	if err := maybeAutoCompact(ctx, agentCtx, cfg, emit, emitFinal, tel); err != nil {
		return true, err
	}
	// Record the latest context-utilization ratio once the turn has settled (after
	// any compaction), so the telemetry summary reports the current used/window
	// figure. This runs even when auto-compaction is disabled so utilization is
	// still observable whenever the context window is known.
	if tel != nil {
		window := resolveRunBudget(cfg).EffectiveInputTokens
		if window <= 0 {
			window = cfg.ContextWindow
		}
		if window > 0 {
			tokens := estimateRequestTokens(agentCtx.Messages, cfg, resolveRunBudget(cfg))
			tel.recordContext(tokens, window)
		}
	}
	if cfg.ShouldStopAfterTurn != nil {
		return cfg.ShouldStopAfterTurn(ctx, agentCtx), nil
	}
	return false, nil
}

// estimateContextTokens counts the context's tokens and publishes the size of
// what the next request will carry (messages, tokens, and — when the caller knows
// it — the window). The estimate is a full walk over every message, so it is
// measured per turn: with a long history it is the part of a turn that grows even
// though the reply is short, and /perf's context.estimate row is where that shows.
//
// Thinking blocks are always counted: every wire replays historical thinking,
// and omitting it would undercount the context and delay compaction.
func estimateContextTokens(msgs agentcore.MessageList, replaysThinking bool) int {
	start := time.Now()
	tokens := compaction.EstimateContextTokensForWire(msgs, replaysThinking).Tokens
	perf.Record("context.estimate", time.Since(start))
	perf.SetGauge("context.messages", int64(len(msgs)))
	perf.SetGauge("context.tokens", int64(tokens))
	return tokens
}

// estimateRequestTokens returns the token size of the request the next turn
// would carry. With tool-result folding active it normally uses the pure
// estimate of the folded view (deterministic, so the fold decision cannot
// oscillate with provider usage); once the provider has measured a folded
// request, the larger of that measurement and the pure estimate wins so an
// undercounting chars/4 estimate cannot delay full compaction. With folding
// inactive it preserves the usage-preferring estimate the loop has always used.
// It is the single source both the compaction trigger and telemetry read, so the
// UI and the decision cannot disagree about whether folding happened.
func estimateRequestTokens(msgs agentcore.MessageList, cfg *RunConfig, budget compaction.ResolvedBudget) int {
	replays := cfg.Compaction.ReplaysThinking()
	if cfg.Compaction.PruneToolResults && budget.TriggerTokens > 0 {
		if pr := pruneToolResults(msgs, budget.TriggerTokens); pr.PrunedCount > 0 {
			// The folded pure estimate is deterministic and avoids the usage
			// feedback loop (a folded request reports a smaller usage, which
			// must not stop the next request from folding). But chars/4 can
			// undercount the real tokenizer by 10-20% on code/CJK, and when the
			// provider already measured a folded request, its usage is the
			// actual size of that view. Taking the larger of the two preserves
			// the latency win when folding is enough while still letting full
			// compaction fire once the measured folded view crosses the trigger.
			if previousRequestWasFolded(msgs, budget.TriggerTokens) {
				if measured := estimateContextTokens(msgs, replays); measured > pr.FoldedTokens {
					return measured
				}
			}
			return pr.FoldedTokens
		}
	}
	return estimateContextTokens(msgs, replays)
}

// previousRequestWasFolded reports whether the request that produced the latest
// assistant usage block would itself have been folded by the current trigger.
// If so, the provider's reported input tokens describe the folded view and can
// be trusted as its measured size; before the first folded response there is no
// such measurement, and the pure folded estimate stays authoritative.
func previousRequestWasFolded(msgs agentcore.MessageList, triggerTokens int) bool {
	if triggerTokens <= 0 {
		return false
	}
	_, lastIdx := compaction.FreshAssistantUsage(msgs)
	if lastIdx <= 0 {
		return false
	}
	return pruneToolResults(msgs[:lastIdx], triggerTokens).PrunedCount > 0
}

// resolveRunBudget returns the resolved budget attached by AttachCompaction, or
// resolves one from the hand-built RunConfig fields on first use.
func resolveRunBudget(cfg *RunConfig) compaction.ResolvedBudget {
	b := cfg.Budget
	if b.EffectiveInputTokens == 0 && b.RawContextWindow == 0 && b.RawInputBudget == 0 &&
		b.PlanningInputTokens == 0 && b.FitInputTokens == 0 && b.TriggerTokens == 0 &&
		b.ReserveTokens == 0 && b.KeepRecentTokens == 0 && !b.Disabled && len(b.Warnings) == 0 {
		b = compaction.ResolveBudget(cfg.ContextWindow, cfg.Compaction.MaxInputTokens, 0, cfg.Compaction, 0)
	}
	return b
}

// maybeAutoCompact checks whether the context has outgrown its usable window and,
// if so, compacts it in place and emits a CompactionEvent. Compaction is a no-op
// when disabled, when the context window is unknown (<= 0), or when usage is
// under threshold.
//
// Once it has decided to compact, it does not give up: a failed attempt is
// reported (CompactionEvent with ErrorMessage and Retrying=true) and retried
// after a backoff until it succeeds. Leaving an over-budget context in place is
// not a stable state — the next turn crosses the same threshold again, so a
// single transient summarizer failure would degrade every later turn of the run.
// The loop is bound to ctx, so a user interrupt still ends it; the last failure
// then carries Retrying=false, which is how a front-end knows the compacting
// state is over.
//
// The rebuilt list installs only on success: a failed attempt leaves the context
// exactly as it was, so the next attempt summarizes the same history rather than
// a half-folded one (see compaction.Compact, which is a pure function of msgs).
func maybeAutoCompact(ctx context.Context, agentCtx *agentcore.AgentContext, cfg *RunConfig, emit func(agentcore.AgentEvent) error, emitFinal func(agentcore.AgentEvent), tel *telemetry) error {
	if !cfg.Compaction.Enabled {
		return nil
	}
	if cfg.compactionBlocked || cfg.budgetExhausted {
		return nil
	}
	budget := resolveRunBudget(cfg)
	if budget.Disabled || budget.TriggerTokens <= 0 {
		return nil
	}
	// Measure the same request view the next turn will send: when tool-result
	// folding is active that is normally the folded view's pure estimate, but
	// once a folded request has been measured by the provider, its larger
	// measured size also counts (see estimateRequestTokens). The durable history
	// is still what compaction summarizes, so a compaction at the adjusted point
	// loses nothing.
	before := estimateRequestTokens(agentCtx.Messages, cfg, budget)
	if tel != nil {
		window := budget.EffectiveInputTokens
		if window <= 0 {
			window = cfg.ContextWindow
		}
		tel.recordContext(before, window)
	}
	outcome := compaction.DecideCompact(ctx, compaction.TriggerInput{
		ContextTokens:        before,
		ContextWindow:        cfg.ContextWindow,
		InputBudget:          budget.EffectiveInputTokens,
		EffectiveInputTokens: budget.EffectiveInputTokens,
		FitInputTokens:       budget.FitInputTokens,
		ReserveTokens:        budget.ReserveTokens,
		TriggerPoint:         budget.TriggerTokens,
		Messages:             len(agentCtx.Messages),
		Model:                cfg.Model,
		Provider:             cfg.Provider,
		Usage:                lastAssistantUsage(agentCtx.Messages),
		ResponseMeta:         freshResponseMeta(cfg.ResponseMeta),
	}, cfg.Compaction, cfg.Trigger)
	if !outcome.Compact {
		return nil
	}
	cfg.compactionBlocked = true
	if cfg.ResponseMeta != nil {
		cfg.ResponseMeta.MarkStale()
	}
	reason := autoCompactReason(outcome)
	logging.Resolve(ctx).With("component", "agent.compaction", "session_id", cfg.SessionID).Info("auto compaction trigger", "reason", reason, "tokens_before", before, "messages", len(agentCtx.Messages))
	persisted := -1
	if cfg.BeforeCompaction != nil {
		p, err := cfg.BeforeCompaction(ctx, agentCtx.Messages)
		if err != nil {
			logging.Resolve(ctx).With("component", "agent.compaction", "session_id", cfg.SessionID).Error("compaction persist before summarize failed", "error", err)
			_ = emit(agentcore.CompactionStartEvent{Reason: reason, TokensBefore: before, Attempt: 1})
			emitFinal(attemptFailure(before, reason, len(agentCtx.Messages), 1,
				fmt.Errorf("compaction: persist before compaction: %w", err), false))
			cfg.budgetExhausted = true
			return nil
		}
		persisted = p
	}
	_ = emit(agentcore.CompactionStartEvent{Reason: reason, TokensBefore: before, Attempt: 1})
	prog := stampCompactionProgress(1, func(ev agentcore.CompactionProgressEvent) { _ = emit(ev) })
	att := attemptCompaction(ctx, agentCtx.Messages, cfg, prog)
	if att.err != nil {
		logging.Resolve(ctx).With("component", "agent.compaction", "session_id", cfg.SessionID).Warn("compaction attempt failed", "tokens_before", before, "error", att.err)
	}
	if att.err == nil && att.noop {
		emitFinal(agentcore.CompactionEvent{Reason: reason, TokensBefore: before, TokensAfter: before, KeptCount: len(agentCtx.Messages), Attempt: 1})
		return nil
	}
	if att.err != nil {
		if ctx.Err() != nil {
			emitFinal(attemptFailure(before, reason, len(agentCtx.Messages), 1, att.err, false))
			return nil
		}
		if errors.Is(att.err, compaction.ErrProviderException) {
			// Provider exception: report with Retrying=true (compat carrier for
			// provider-held compaction mode) and the internal ProviderError marker,
			// abort the run without installing.
			ev := attemptFailure(before, reason, len(agentCtx.Messages), 1, att.err, true)
			ev.ProviderError = true
			emitFinal(ev)
			return att.err
		}
		// Structural/content-unrecoverable failure: final failure, suppress loop.
		emitFinal(attemptFailure(before, reason, len(agentCtx.Messages), 1, att.err, false))
		cfg.budgetExhausted = true
		return nil
	}
	if persisted >= 0 && att.res.FirstKeptIndex > persisted {
		emitFinal(attemptFailure(before, reason, len(agentCtx.Messages), 1,
			fmt.Errorf("%w: compaction cut %d exceeds persisted %d", session.ErrCompactionCutUnsaved, att.res.FirstKeptIndex, persisted), false))
		cfg.budgetExhausted = true
		return nil
	}
	preLen := len(agentCtx.Messages)
	rebuilt := att.res.RebuildContext(agentCtx.Messages, cfg.Clock.Next())
	if err := compaction.CheckPostCompactionFit(budget, rebuilt, cfg.Compaction.ReplaysThinking()); err != nil {
		emitFinal(attemptFailure(before, reason, len(agentCtx.Messages), 1, err, false))
		cfg.budgetExhausted = true
		return nil
	}
	writeCompactionCheckpoint(ctx, agentCtx.Messages, att.res, cfg)
	summarized := att.res.FirstKeptIndex
	kept := preLen - att.res.FirstKeptIndex
	agentCtx.Messages = rebuilt
	if cfg.ResponseMeta != nil {
		cfg.ResponseMeta.Invalidate()
	}
	after := compaction.EstimatePostCompactionTokensForWire(rebuilt, cfg.Compaction.ReplaysThinking())
	logFields := []any{"tokens_before", before, "tokens_after", after, "summarized", summarized, "kept", kept}
	if d := att.res.Details.Degradation; d != nil {
		logFields = append(logFields, "degraded", true, "hard_truncated", d.HardTruncated, "omitted_bytes", d.OmittedBytes, "rewrite_used", d.RewriteUsed, "transcript_trimmed_messages", len(d.TranscriptTrimmedMessages))
	}
	logging.Resolve(ctx).With("component", "agent.compaction", "session_id", cfg.SessionID).Info("compaction installed", logFields...)
	if after >= budget.TriggerTokens {
		cfg.budgetExhausted = true
	}
	if att.res.Details.Degradation != nil {
		d := att.res.Details.Degradation
		if d.Notice != "" && cfg.Notice != nil {
			cfg.compactionSeq++
			cfg.Notice(fmt.Sprintf("%s (compaction #%d)", d.Notice, cfg.compactionSeq))
		}
	}
	_ = emit(agentcore.CompactionEvent{
		Reason:          reason,
		TokensBefore:    before,
		TokensAfter:     after,
		SummarizedCount: summarized,
		KeptCount:       kept,
		Summary:         att.res.Text(),
		Attempt:         1,
	})
	return nil
}

// attemptFailure builds the CompactionEvent reporting one failed compaction
// attempt. retrying distinguishes "another attempt follows" from "this is the
// last word on it", which is the only signal a front-end needs to decide whether
// to keep its compacting indicator up. The token counts describe the unchanged
// context: a failed attempt never installs anything.
func attemptFailure(before int, reason string, kept, attempt int, err error, retrying bool) agentcore.CompactionEvent {
	return agentcore.CompactionEvent{
		Reason:       reason,
		TokensBefore: before,
		TokensAfter:  before,
		KeptCount:    kept,
		Attempt:      attempt,
		ErrorMessage: err.Error(),
		Retrying:     retrying,
	}
}

// autoCompactReason renders a compaction trigger outcome as the short label the
// compaction events carry, so the status panel and the transcript can say why a
// compaction the user did not ask for happened.
func autoCompactReason(outcome compaction.TriggerOutcome) string {
	switch outcome.Reason {
	case compaction.TriggerPolicy:
		if d := strings.TrimSpace(outcome.Detail); d != "" {
			return "policy: " + d
		}
		return "policy"
	case compaction.TriggerBudgetGuard:
		return "input budget guard"
	case compaction.TriggerPolicyError:
		return "policy failed; threshold"
	default:
		return "threshold"
	}
}

// lastAssistantUsage returns the fresh assistant usage block (C14): a stale
// block from before a checkpoint is hidden from trigger policies.
func lastAssistantUsage(msgs agentcore.MessageList) *agentcore.Usage {
	usage, _ := compaction.FreshAssistantUsage(msgs)
	return usage
}

// freshResponseMeta hides a stale response record (C14) from trigger policies.
func freshResponseMeta(meta *agentcore.ResponseMeta) *agentcore.ResponseMeta {
	if meta == nil || meta.IsStale() {
		return nil
	}
	return meta
}

// runCompaction invokes compaction.Compact with the loop's summarization config,
// falling back to the primary Stream/Model when the summary-specific fields are
// unset. Compact derives the cut point from settings.KeepRecentTokens.
//
// The checkpoint that precedes this one (if any) is looked up in msgs so a
// re-compaction consolidates the existing summary and continues the
// user-instruction ledger instead of starting over from nothing — see
// compaction.Compact's prevCompactionIndex/prevInstructions arguments.
func runCompaction(ctx context.Context, msgs agentcore.MessageList, cfg *RunConfig, onProgress compaction.ProgressFunc) (*compaction.CompactionResult, error) {
	stream := cfg.SummaryStream
	if stream == nil {
		stream = cfg.Stream
	}
	budget := resolveRunBudget(cfg)
	settings := cfg.Compaction
	if budget.ReserveTokens > 0 {
		settings.ReserveTokens = budget.ReserveTokens
	}
	if budget.KeepRecentTokens > 0 {
		settings.KeepRecentTokens = budget.KeepRecentTokens
	}
	model := cfg.SummaryModel
	if model.ID == "" {
		model = provider.Model{Provider: cfg.Provider, ID: cfg.Model, ContextWindow: cfg.ContextWindow}
	}
	if budget.EffectiveInputTokens > 0 {
		model.ContextWindow = budget.EffectiveInputTokens
	}
	// Resolve the API key the same way the primary turn does (dynamic key wins,
	// static APIKey is the fallback) so the summarization stream authenticates
	// against auth-requiring providers instead of failing with "missing API key".
	key := cfg.APIKey
	if cfg.GetAPIKey != nil {
		if dyn := cfg.GetAPIKey(ctx, cfg.Provider); dyn != "" {
			key = dyn
		}
	}
	// Summarization must not inherit the run's thinking level. On the Anthropic
	// budget dialect a high thinking budget lifts max_tokens above what the
	// compaction reserve planned for (think budget + headroom), and the thinking
	// output can consume the whole reply allowance, leaving the summary empty —
	// a failure while the ordinary conversation (which has a much larger budget)
	// still sends. The summary prompt wants a compact structured checkpoint, not
	// a reasoning pass, so reasoning is explicitly disabled on this call.
	scfg := provider.StreamConfig{APIKey: key, ThinkingLevel: agentcore.ThinkingOff}

	prior := compaction.PriorCheckpoint(msgs)
	return compaction.CompactWithProgress(ctx, stream, model, msgs, settings, prior.Index, prior.Details, prior.Summary, prior.UserInstructions, scfg, onProgress, budget)
}

// stampCompactionProgress adapts the compaction package's SummaryProgress
// callback to the runtime event shape, filling in the attempt number. A nil
// onProgress yields a nil callback, which makes the summarizer emit nothing, so
// callers that do not render live output pay no cost and see no events.
func stampCompactionProgress(attempt int, onProgress func(agentcore.CompactionProgressEvent)) compaction.ProgressFunc {
	if onProgress == nil {
		return nil
	}
	return func(p compaction.SummaryProgress) {
		onProgress(agentcore.CompactionProgressEvent{
			Attempt:  attempt,
			Thinking: p.Thinking,
			Text:     p.Text,
			Content:  p.Content,
		})
	}
}

// writeCompactionCheckpoint persists the just-produced compaction summary as a
// session checkpoint so a later run can reload the collapsed prefix instead of
// replaying it (#480/#481). It is a no-op unless checkpoint persistence is wired
// (MemoryRoot and SessionID both set) — which is how memory.enabled=false keeps
// the whole subsystem inert. It reuses res.Summary (no extra summarization call)
// via BuildCheckpoint, tagging the checkpoint with the compaction cut point as
// its watermark. All failures are non-fatal: they go to the diag sink (silent
// unless PIGO_DEBUG or a front-end collector is installed) and the run continues
// on the compacted context (WriteCheckpoint's log-and-continue contract).
//
// The user-instruction section travels with the checkpoint: without it a resumed
// run (/rebuild, session resume) would reload a summary whose requirements have
// already been paraphrased away, which is exactly the drift the section exists to
// prevent.
func writeCompactionCheckpoint(ctx context.Context, msgs agentcore.MessageList, res *compaction.CompactionResult, cfg *RunConfig) {
	WriteCompactionCheckpoint(ctx, msgs, res, cfg)
}

// WriteCompactionCheckpoint is the exported form of the checkpoint write used by
// drivers that control install and persistence ordering themselves (manual
// /compact and /rebuild). It is best-effort and logs failures through diag.
func WriteCompactionCheckpoint(ctx context.Context, msgs agentcore.MessageList, res *compaction.CompactionResult, cfg *RunConfig) {
	if cfg == nil || cfg.MemoryRoot == "" || cfg.SessionID == "" || res == nil {
		return
	}
	watermark := res.FirstKeptIndex
	if watermark < 0 {
		watermark = 0
	}
	if watermark > len(msgs) {
		watermark = len(msgs)
	}
	// summarize returns the summary the compaction already computed, so
	// BuildCheckpoint records an honest CoveredMessages count without a second
	// LLM round-trip.
	summarize := func(context.Context, []agentcore.Message) (string, error) {
		return res.Summary, nil
	}
	cp, err := BuildCheckpoint(ctx, msgs[:watermark], watermark, time.Now(), summarize)
	if err != nil {
		diag.Diagf("checkpoint: build for session %s: %v", cfg.SessionID, err)
		return
	}
	cp.UserInstructions = res.UserInstructions
	if err := WriteCheckpoint(cfg.SessionID, cfg.MemoryRoot, cp); err != nil {
		diag.Diagf("checkpoint: write for session %s: %v", cfg.SessionID, err)
	}
}

// applyTurnUpdate applies a non-nil TurnUpdate to the mutable loop state: any
// set field replaces the current context / config value for the next turn.
func applyTurnUpdate(agentCtx *agentcore.AgentContext, cfg *RunConfig, upd *TurnUpdate) {
	if upd.Messages != nil {
		agentCtx.Messages = *upd.Messages
	}
	if upd.SystemPrompt != nil {
		agentCtx.SystemPrompt = *upd.SystemPrompt
	}
	if upd.Tools != nil {
		agentCtx.Tools = *upd.Tools
	}
	if upd.Model != nil {
		cfg.Model = *upd.Model
	}
	if upd.ThinkingLevel != nil {
		cfg.ThinkingLevel = *upd.ThinkingLevel
	}
}

// failToolCallsFromTruncatedMessage produces an error tool-result message for
// every tool call in a truncated (stopReason=length) assistant message, telling
// the model the response was cut off and to resend. The results are appended to
// the context and returned. Mirrors pi's failToolCallsFromTruncatedMessage.
func failToolCallsFromTruncatedMessage(agentCtx *agentcore.AgentContext, assistant agentcore.AssistantMessage, clock *agentcore.MessageClock) []agentcore.ToolResultMessage {
	calls := assistant.ToolCalls()
	if len(calls) == 0 {
		return nil
	}
	results := make([]agentcore.ToolResultMessage, 0, len(calls))
	for _, c := range calls {
		results = append(results, agentcore.ToolResultMessage{
			RoleField:  agentcore.RoleToolResult,
			ToolCallID: c.ID,
			ToolName:   c.Name,
			Content: agentcore.ContentList{agentcore.NewTextContent(
				"The previous response was truncated because it hit the output token limit, " +
					"so this tool call was not executed. Please send a shorter response and retry.")},
			IsError:   true,
			Timestamp: clock.Next(),
		})
	}
	for _, r := range results {
		agentCtx.Messages = append(agentCtx.Messages, r)
	}
	return results
}

// toAgentToolCalls converts the assistant message's ToolCallContent blocks into
// the loop-level AgentToolCall view executeToolCalls consumes.
func toAgentToolCalls(blocks []agentcore.ToolCallContent) []agentcore.AgentToolCall {
	if len(blocks) == 0 {
		return nil
	}
	calls := make([]agentcore.AgentToolCall, len(blocks))
	for i, b := range blocks {
		calls[i] = agentcore.AgentToolCall{ID: b.ID, Name: b.Name, Arguments: b.Arguments}
	}
	return calls
}
