package agenthost

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/compaction"
	"github.com/roberChen/pigo/internal/runtime"
)

// This file implements the host's maintenance operations (spec-tui-host-split
// §4.3 "可取消 ctx 的来源", §4.7): one maintenance slot, the compaction gate it
// drives, and the two operations that own a cancellable attempt, /compact and
// /rebuild.
//
// startMaint is the only place a maintenance operation is admitted. Its checks
// are ordered (closing → reporting → occupancy → gate) and all live in one
// critical section, so two callers can never both win. The returned finish
// closure is idempotent and is what clears the slot, settles the gate and
// publishes the final snapshot; the caller must call it on every path, including
// a panic.
//
// The gate is sticky for compaction only: a failed or cancelled attempt keeps
// Active set (the session stays in "attempts-between", where reads are allowed
// and input queues) and only a success clears it. That is what makes /compact
// retryable without ever leaving the operator in a state the loop would refuse.

// startMaint admits one maintenance operation. The operation's context is its
// own: only the two cancellable kinds derive from a context that Close can
// cancel, and the caller's ctx is never the operation's (it only bounds how long
// the caller will wait).
func (h *agentHost) startMaint(kind maintKind) (context.Context, func(ok bool, cause error), error) {
	opCtx := context.Background()
	var cancel context.CancelFunc
	switch kind {
	case maintCompactAttempt, maintRebuild:
		opCtx, cancel = context.WithCancel(opCtx)
	}

	h.stateMu.Lock()
	if err := h.startMaintPrecheckLocked(kind); err != nil {
		h.stateMu.Unlock()
		if cancel != nil {
			cancel()
		}
		return nil, nil, err
	}
	m := &activeMaint{kind: kind, cancel: cancel, done: make(chan struct{})}
	if kind == maintCompactAttempt {
		// Invariant: a compact attempt implies the gate is active. The attempt
		// counter advances and the previous error clears, exactly as the sticky
		// compacting state did.
		h.gate.Active, h.gate.Automatic = true, false
		h.gate.Attempt++
		h.gate.LastErr = ""
	}
	if kind == maintReload {
		h.reloadState.InProgress = true
	}
	h.maint = m
	h.publishSnapshotLocked()
	h.stateMu.Unlock()

	var once sync.Once
	fin := func(ok bool, cause error) {
		once.Do(func() {
			if cancel != nil {
				cancel()
			}
			h.stateMu.Lock()
			if h.maint == m {
				h.maint = nil
			}
			if kind == maintCompactAttempt {
				if ok {
					h.gate = GateSnapshot{}
				} else {
					// A failed or cancelled attempt keeps the sticky gate so the
					// front-end can offer a retry; the error is what it shows.
					h.gate.Active, h.gate.Automatic = true, false
					if cause != nil {
						h.gate.LastErr = cause.Error()
					} else {
						h.gate.LastErr = ""
					}
				}
			}
			if kind == maintReload {
				h.reloadState.InProgress = false
			}
			h.publishSnapshotLocked()
			h.stateMu.Unlock()
			// Lock released before close(done): a finalizer woken by done must see
			// the final snapshot, not one still being published.
			close(m.done)
			// Compaction attempts and the auto-reload resume through their own
			// callers; every other maintenance kind resumes here.
			if kind != maintAutoReload && kind != maintCompactAttempt {
				var changed bool
				if h.reloader != nil {
					changed = h.reloader.Changed()
				}
				h.stateMu.Lock()
				h.maybeResumeLocked(changed)
				h.stateMu.Unlock()
			}
		})
	}
	return opCtx, fin, nil
}

// startMaintPrecheckLocked is the ordered admission test. The caller holds
// stateMu.
func (h *agentHost) startMaintPrecheckLocked(kind maintKind) error {
	if h.closing {
		return ErrClosed
	}
	if h.reporting > 0 {
		return ErrBusy
	}
	if h.run != nil || h.maint != nil || h.shell != nil {
		return ErrBusy
	}
	// attempts-between admits compaction retry and /reload (fixing credentials
	// or provider configuration without clearing the gate).
	if kind != maintCompactAttempt && kind != maintReload && h.gate.Active {
		return ErrBusy
	}
	return nil
}

// Compact runs one manual compaction attempt of the live context and installs
// the rebuilt list. It is only admitted while nothing else owns the session: the
// pump owns agentCtx.Messages during a run.
//
// A compaction that applied is persisted before the attempt settles, and only
// then: the rewritten context is what the next tail append descends from, so a
// save that failed has to be reported with the result rather than discovered by
// the next turn. A failed save is a warning, not a failed compaction — the
// context really was compacted, and the operator's session file is the only
// thing that lagged behind.
func (h *agentHost) Compact(ctx context.Context) (res CompactResult, err error) {
	opCtx, fin, err := h.startMaint(maintCompactAttempt)
	if err != nil {
		return CompactResult{}, err
	}
	defer func() { fin(err == nil, err) }()
	res, err = h.compact(opCtx)
	if err != nil {
		return CompactResult{}, err
	}
	// Settle the slot (clear maint, release the gate, publish) before resuming:
	// the queue's head can only start once the gate is clear, and `fin` is
	// idempotent so the deferred call above becomes a no-op on this path.
	fin(true, nil)
	var changed bool
	if h.reloader != nil {
		changed = h.reloader.Changed()
	}
	h.stateMu.Lock()
	h.maybeResumeLocked(changed)
	h.stateMu.Unlock()
	return res, nil
}

// compact performs the attempt itself. The compaction event goes through the
// session's observer chain, so a manual /compact reaches the PreCompact hook
// (with the manual trigger) and subscribed plugins exactly like an automatic one.
func (h *agentHost) compact(ctx context.Context) (CompactResult, error) {
	h.stateMu.Lock()
	b := h.binding
	h.stateMu.Unlock()
	if b == nil || b.agentCtx == nil {
		return CompactResult{}, ErrBusy
	}
	_, cfg := h.buildConfig(b)
	// Manual compaction streams its summarization output as CompactionProgress
	// frames (RunID empty: it belongs to no run; Attempt always 1) so a front-end
	// renders the summary live exactly as it does an automatic one. No
	// CompactionStart is emitted: the local TUI treats that frame as the start of
	// an automatic compaction and would hijack its sticky manual state.
	//
	// The observer chain is snapshotted before the summarization starts, so the
	// same snapshot serves both the progress callback and the terminal report
	// below: a plugin subscribed to compaction_progress hears about a manual
	// compaction too, in the same observe-then-frame order the automatic path
	// keeps (turn.go passes every event to hs.onEvent before translating it).
	// hs is a value copy taken under stateMu, so calling its callback or h.emit
	// never holds the lock. A hook notifier ignores this event type; a plugin
	// event notifier delivers it to its subscribers.
	hs := h.hookSurfaceSnapshot(b)
	progress := func(ev agentcore.CompactionProgressEvent) {
		if hs.onEvent != nil {
			hs.onEvent(ev)
		}
		h.emit(CompactionProgress{
			RunID:    "",
			Attempt:  1,
			Thinking: ev.Thinking,
			Text:     ev.Text,
			Content:  cloneContentList(ev.Content),
		})
	}
	// The host controls ordering: persist before summarizing (the BeforeCompaction
	// hook from buildConfig), install and persist the rebuilt context, and only
	// then write checkpoint.md. A failed install-persist rolls the context back
	// and emits no ViewChanged/Compaction frame.
	cfg.DeferCheckpointWrite = true
	oldMsgs := b.agentCtx.Messages
	res, err := runtime.CompactContextWithProgress(ctx, oldMsgs, &cfg, "manual", progress)
	if err != nil {
		return CompactResult{}, err
	}
	ev := res.Event
	if res.NoOp {
		// Nothing was rewritten: the history and ViewRev stay untouched, but the
		// result is still announced as a Compaction frame so a wire observer sees
		// the same outcome the caller got in CompactResult.
		if hs.onEvent != nil {
			hs.onEvent(res.Event)
		}
		h.emit(Compaction{RunID: "", Ev: ev})
		return CompactResult{
			NoOp:    true,
			Summary: fmt.Sprintf("nothing to compact (%s tokens, %d messages)", humanizeInt(res.Event.TokensBefore), len(res.Messages)),
			Event:   &ev,
		}, nil
	}
	// Applied: install the rewritten context, then persist it. If persistence
	// fails, roll the context back so the live list still matches the session
	// file and nothing is announced.
	h.stateMu.Lock()
	if h.binding != b {
		h.stateMu.Unlock()
		return CompactResult{}, ErrBusy
	}
	wasCompacted := b.compacted
	b.agentCtx.Messages = res.Messages
	b.compacted = true
	h.stateMu.Unlock()
	if perr := h.persist(); perr != nil {
		h.stateMu.Lock()
		if h.binding == b {
			b.agentCtx.Messages = oldMsgs
			b.compacted = wasCompacted
		}
		h.stateMu.Unlock()
		return CompactResult{}, perr
	}
	runtime.WriteCompactionCheckpoint(ctx, oldMsgs, res.Result, &cfg)
	h.stateMu.Lock()
	viewFrame, viewChanged := h.commitViewLocked()
	h.stateMu.Unlock()
	if viewChanged {
		h.emit(viewFrame)
	}
	if hs.onEvent != nil {
		hs.onEvent(res.Event)
	}
	h.emit(Compaction{RunID: "", Ev: ev})
	return CompactResult{
		Applied: true,
		Summary: fmt.Sprintf("context compacted: %s → %s tokens, summarized %d messages, kept %d",
			humanizeInt(res.Event.TokensBefore), humanizeInt(res.Event.TokensAfter),
			res.Event.SummarizedCount, res.Event.KeptCount),
		Event: &ev,
	}, nil
}

// Rebuild reconstructs the shared context from the session's persisted
// checkpoint, falling back to lossy compaction when no checkpoint exists.
func (h *agentHost) Rebuild(ctx context.Context) (res RebuildResult, err error) {
	opCtx, fin, err := h.startMaint(maintRebuild)
	if err != nil {
		return RebuildResult{}, err
	}
	defer func() { fin(err == nil, err) }()
	return h.rebuild(opCtx)
}

// rebuild performs the rebuild itself. Unlike the old front-end path it runs on
// the operation's context, so a Close cancels the summarization request instead
// of waiting it out.
func (h *agentHost) rebuild(ctx context.Context) (RebuildResult, error) {
	h.stateMu.Lock()
	b := h.binding
	h.stateMu.Unlock()
	if b == nil || b.agentCtx == nil {
		return RebuildResult{}, ErrBusy
	}
	// Persist the live context before rewriting it, so the rebuilt context is
	// always attached to a persisted tree and the current request cannot be lost.
	if err := h.persist(); err != nil {
		return RebuildResult{}, err
	}
	msgs := b.agentCtx.Messages
	_, cfg := h.buildConfig(b)
	before := compaction.EstimateContextTokensForWire(msgs, cfg.Compaction.ReplaysThinking()).Tokens
	// The rebuild's no-checkpoint fallback runs a summarization call, so it
	// streams CompactionProgress frames too; a checkpoint load is local and emits
	// none. Same shape as the manual compact frames: RunID empty, Attempt 1.
	// The progress also goes through the observer chain first (same reason and
	// same order as the manual compact path above): the snapshot is taken before
	// the fallback starts and, as in compact(), the rebuild never reports through
	// hs.onEvent itself — only the progress callback does.
	hs := h.hookSurfaceSnapshot(b)
	progress := func(ev agentcore.CompactionProgressEvent) {
		if hs.onEvent != nil {
			hs.onEvent(ev)
		}
		h.emit(CompactionProgress{
			RunID:    "",
			Attempt:  1,
			Thinking: ev.Thinking,
			Text:     ev.Text,
			Content:  cloneContentList(ev.Content),
		})
	}
	res, err := runtime.RebuildFromCheckpointWithProgress(ctx, msgs, b.header.ID, b.memoryRoot, &cfg, nil, progress)
	if err != nil {
		return RebuildResult{}, err
	}
	if res.NoOp {
		return RebuildResult{Summary: fmt.Sprintf("nothing to rebuild (%d tokens, %d messages)", before, len(msgs))}, nil
	}
	h.stateMu.Lock()
	if h.binding != b {
		h.stateMu.Unlock()
		return RebuildResult{}, ErrBusy
	}
	wasCompacted := b.compacted
	b.agentCtx.Messages = res.Messages
	b.compacted = true
	h.stateMu.Unlock()
	if perr := h.persist(); perr != nil {
		h.stateMu.Lock()
		if h.binding == b {
			b.agentCtx.Messages = msgs
			b.compacted = wasCompacted
		}
		h.stateMu.Unlock()
		return RebuildResult{}, perr
	}
	// The fallback produced a new summary; write checkpoint.md only after install
	// and session persistence succeeded. A loaded checkpoint already exists.
	if !res.FromCheckpoint && res.Result != nil {
		runtime.WriteCompactionCheckpoint(ctx, msgs, res.Result, &cfg)
	}
	h.stateMu.Lock()
	viewFrame, viewChanged := h.commitViewLocked()
	h.stateMu.Unlock()
	if viewChanged {
		h.emit(viewFrame)
	}
	source := "checkpoint"
	if !res.FromCheckpoint {
		source = "compaction (no checkpoint)"
	}
	return RebuildResult{
		Summary: fmt.Sprintf("context rebuilt from %s: %d → %d tokens, collapsed %d messages, kept %d",
			source, res.TokensBefore, res.TokensAfter, res.SummarizedCount, res.KeptCount),
		Body: res.Event().Summary,
	}, nil
}

// humanizeInt renders n with thousands separators, e.g. 90866 → "90,866".
// The report strings a front-end prints carry these, so the formatting lives
// with the host that produces them.
func humanizeInt(n int) string {
	s := fmt.Sprintf("%d", n)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// ensure the event type stays referenced: a CompactionEvent is what the observer
// chain above receives.
var _ agentcore.AgentEvent = agentcore.CompactionEvent{}
