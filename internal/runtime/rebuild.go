// Context rebuild for the "infinite context" feature (#482). Where auto-
// compaction (loop.go) collapses history *lossily* on the fly, a rebuild
// reconstructs the working context deterministically from a persisted
// checkpoint: everything before the checkpoint watermark is replaced by the
// distilled checkpoint summary, and everything at/after the watermark is kept
// verbatim. This is what the /rebuild command (REPL + TUI) invokes, and what
// the run loop (#481) will call on resume to reload a collapsed prefix instead
// of replaying the whole transcript.
//
// When no checkpoint exists yet there is nothing to reload, so a rebuild falls
// back to the ordinary lossy compaction path (the same compaction.Compact flow
// runCompaction drives) so /rebuild still shrinks an overgrown context.
//
// This file is deliberately side-effect free with respect to the loop: it never
// mutates the caller's AgentContext. It returns the rebuilt MessageList (plus a
// RebuildResult describing what happened and an equivalent CompactionEvent) so
// the CLI handlers — and, later, #481 — decide when and how to apply it.
package runtime

import (
	"context"
	"fmt"
	"strings"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/compaction"
	"github.com/roberChen/pigo/internal/session"
)

// RebuildResult describes the outcome of a context rebuild. Messages is the
// rebuilt list ready to replace the live context; the remaining fields mirror
// CompactionEvent so a front-end can report the same before/after summary as a
// compaction.
type RebuildResult struct {
	// Messages is the rebuilt context: a single summary/checkpoint message
	// followed by the retained recent tail. When NoOp is true it is the original
	// list, unchanged.
	Messages agentcore.MessageList
	// FromCheckpoint is true when the boundary came from a persisted checkpoint;
	// false when the no-checkpoint fallback ran a lossy compaction.
	FromCheckpoint bool
	// Watermark is the boundary index used: the checkpoint watermark, or the
	// compaction cut point in the fallback path.
	Watermark int
	// SummarizedCount is how many leading messages were collapsed into the summary.
	SummarizedCount int
	// KeptCount is how many recent messages were preserved verbatim.
	KeptCount int
	// TokensBefore / TokensAfter are the estimated context tokens before and after
	// the rebuild (equal when NoOp).
	TokensBefore int
	TokensAfter  int
	// NoOp is true when nothing changed: no checkpoint existed and there was
	// nothing to compact (an empty summarization range).
	NoOp bool
	// Result is the raw compaction result for the no-checkpoint fallback (nil on
	// a loaded checkpoint or no-op), so a host can write checkpoint.md only after
	// installing and persisting the rebuilt context.
	Result *compaction.CompactionResult
}

// Event renders the rebuild as a CompactionEvent so consumers that already
// handle compaction reporting (the REPL/TUI event surfaces) can present a
// rebuild with the same shape. Reason is "rebuild". Summary carries the rebuilt
// checkpoint text (the compaction message at the head of Messages), so a rebuild
// reports what replaced the collapsed prefix just like a compaction does.
func (r *RebuildResult) Event() agentcore.CompactionEvent {
	return agentcore.CompactionEvent{
		Reason:          "rebuild",
		TokensBefore:    r.TokensBefore,
		TokensAfter:     r.TokensAfter,
		SummarizedCount: r.SummarizedCount,
		KeptCount:       r.KeptCount,
		Summary:         compactionText(r.Messages),
	}
}

// compactionText returns the text of the checkpoint at the head of msgs, or ""
// when the list does not start with one (a no-op rebuild keeps the original
// list, whose head is an ordinary turn).
func compactionText(msgs agentcore.MessageList) string {
	if len(msgs) == 0 {
		return ""
	}
	if cp, ok := msgs[0].(agentcore.CompactionMessage); ok {
		return cp.Text()
	}
	return ""
}

// RebuildFromCheckpoint reconstructs the working context for sessionID.
//
// If a checkpoint exists under memoryRoot, the compression boundary is inserted
// at checkpoint.Watermark: messages before the watermark collapse to the
// checkpoint summary (rendered as a single compaction message), and messages
// at/after the watermark are preserved verbatim. The watermark is clamped to
// [0, len(msgs)] so a stale checkpoint recorded against a longer history (or one
// that has since been re-compacted) never slices out of range.
//
// If no checkpoint exists, it falls back to the lossy compaction path — the same
// compaction.Compact flow the loop's auto-compaction uses (runCompaction) — so
// /rebuild still shrinks the context. When there is nothing to compact the
// original list is returned with NoOp set.
//
// It performs no mutation of the caller's context and no checkpoint writes; the
// returned RebuildResult carries the rebuilt list for the caller to apply. When
// waitForCheckpoint is non-nil it is invoked before reading, so a caller that
// has an in-flight checkpoint write can block until it lands (kept as a callback
// so this stays decoupled from the loop's write path).
func RebuildFromCheckpoint(
	ctx context.Context,
	msgs agentcore.MessageList,
	sessionID, memoryRoot string,
	cfg *RunConfig,
	waitForCheckpoint func(),
) (*RebuildResult, error) {
	return RebuildFromCheckpointWithProgress(ctx, msgs, sessionID, memoryRoot, cfg, waitForCheckpoint, nil)
}

// RebuildFromCheckpointWithProgress is RebuildFromCheckpoint plus live
// progress for the no-checkpoint fallback: when no persisted checkpoint exists
// the rebuild runs the lossy compaction path, and onProgress (when non-nil)
// receives each cumulative summarization snapshot as a CompactionProgressEvent
// stamped with Attempt 1. The checkpoint load path is local and emits nothing.
func RebuildFromCheckpointWithProgress(
	ctx context.Context,
	msgs agentcore.MessageList,
	sessionID, memoryRoot string,
	cfg *RunConfig,
	waitForCheckpoint func(),
	onProgress func(agentcore.CompactionProgressEvent),
) (*RebuildResult, error) {
	if waitForCheckpoint != nil {
		waitForCheckpoint()
	}
	clock := cfg.Clock
	if clock == nil {
		clock = agentcore.NewMessageClock(agentcore.MaxMessageTimestamp(msgs))
	}
	cfg.compactionBlocked = false
	installed := false
	defer func() {
		if cfg.ResponseMeta != nil {
			if installed {
				cfg.ResponseMeta.Invalidate()
			} else {
				cfg.ResponseMeta.MarkStale()
			}
		}
	}()
	now := clock.Next()
	replaysThinking := cfg.Compaction.ReplaysThinking()
	budget := resolveRunBudget(cfg)
	if budget.Disabled && budget.EffectiveInputTokens < compaction.MinSummaryInputTokens {
		return nil, fmt.Errorf("%w: effective input budget %d is below %d",
			compaction.ErrNoRoomForConversation, budget.EffectiveInputTokens, compaction.MinSummaryInputTokens)
	}
	tokensBefore := compaction.EstimateContextTokensForWire(msgs, replaysThinking).Tokens

	cp, ok, err := LoadCheckpoint(sessionID, memoryRoot)
	if err != nil {
		return nil, err
	}
	if ok && !checkpointMatchesContext(msgs, cp) {
		// A checkpoint whose watermark lies past this context belongs to a
		// longer or diverged branch. Clamping it to len(msgs) would fold every
		// live message into an unrelated summary, so ignore it and let the
		// normal compaction path handle the current context instead.
		ok = false
	}
	if ok {
		rebuild := rebuildFromLoadedCheckpoint(msgs, cp, tokensBefore, now, replaysThinking)
		if err := compaction.CheckPostCompactionFit(budget, rebuild.Messages, replaysThinking); err != nil {
			return nil, err
		}
		installed = true
		return rebuild, nil
	}

	// No checkpoint: fall back to the ordinary lossy compaction path. Only this
	// path talks to the model, so it is the only one that can stream progress.
	// Persist the live context before summarizing, exactly as /compact does: the
	// cut point must not exceed what is durable on disk.
	persisted := -1
	if cfg.BeforeCompaction != nil {
		p, err := cfg.BeforeCompaction(ctx, msgs)
		if err != nil {
			return nil, fmt.Errorf("compaction: persist before compaction: %w", err)
		}
		persisted = p
	}
	att := attemptCompaction(ctx, msgs, cfg, stampCompactionProgress(1, onProgress))
	if att.err != nil {
		return nil, att.err
	}
	res := att.res
	if res == nil {
		// Nothing to summarize (no valid cut point / empty range): leave as-is.
		return &RebuildResult{
			Messages:     msgs,
			TokensBefore: tokensBefore,
			TokensAfter:  tokensBefore,
			KeptCount:    len(msgs),
			NoOp:         true,
		}, nil
	}
	if persisted >= 0 && res.FirstKeptIndex > persisted {
		return nil, fmt.Errorf("%w: compaction cut %d exceeds persisted %d", session.ErrCompactionCutUnsaved, res.FirstKeptIndex, persisted)
	}
	rebuilt := res.RebuildContext(msgs, now)
	if err := compaction.CheckPostCompactionFit(budget, rebuilt, replaysThinking); err != nil {
		return nil, err
	}
	installed = true
	return &RebuildResult{
		Messages:        rebuilt,
		FromCheckpoint:  false,
		Watermark:       res.FirstKeptIndex,
		SummarizedCount: res.FirstKeptIndex,
		KeptCount:       len(msgs) - res.FirstKeptIndex,
		TokensBefore:    tokensBefore,
		TokensAfter:     compaction.EstimatePostCompactionTokensForWire(rebuilt, replaysThinking),
		Result:          res,
	}, nil
}

// checkpointMatchesContext reports whether a persisted checkpoint can safely be
// applied to the live context. An empty context or one already led by a
// compaction message is safe (the leading checkpoint takes precedence); for a
// plain history, a watermark past the end means the checkpoint describes a
// different, longer branch and must not be clamped into a destructive rebuild.
func checkpointMatchesContext(msgs agentcore.MessageList, cp *Checkpoint) bool {
	if cp == nil {
		return false
	}
	if len(msgs) == 0 || cp.Watermark < 0 {
		return true
	}
	if _, leading := msgs[0].(agentcore.CompactionMessage); leading {
		return true
	}
	return cp.Watermark <= len(msgs)
}

// rebuildFromLoadedCheckpoint builds the rebuilt context from a loaded
// checkpoint: the pre-watermark prefix collapses to a single compaction message
// carrying cp.Summary, and the tail from the (clamped) watermark on is preserved
// verbatim. It reuses compaction.CompactionResult.RebuildContext so the summary
// message is shaped exactly like a compaction checkpoint.
func rebuildFromLoadedCheckpoint(msgs agentcore.MessageList, cp *Checkpoint, tokensBefore int, now int64, replaysThinking bool) *RebuildResult {
	// Clamp the persisted watermark to the live context unconditionally: even an
	// empty context must collapse to w=0 rather than reporting a stale count that
	// would make a later AppendCompactedContext refuse the checkpoint.
	w := cp.Watermark
	if w < 0 {
		w = 0
	}
	if w > len(msgs) {
		w = len(msgs)
	}
	summary, instructions := cp.Summary, cp.UserInstructions
	if len(msgs) > 0 {
		if leading, ok := msgs[0].(agentcore.CompactionMessage); ok {
			// The active context already begins with a checkpoint: fold THAT
			// checkpoint (w = 1) and ignore a possibly stale watermark measured
			// against the full history. Its summary and instruction ledger are
			// the live ones; checkpoint.md is written best-effort and may lag
			// behind after a failed write, so preferring the in-context text
			// avoids silently downgrading the checkpoint on /rebuild.
			w = 1
			if strings.TrimSpace(leading.Summary) != "" || leading.UserInstructions != nil {
				summary = leading.Summary
				instructions = leading.UserInstructions
			}
		}
	}
	res := &compaction.CompactionResult{
		Summary:          summary,
		UserInstructions: instructions,
		FirstKeptIndex:   w,
		TokensBefore:     tokensBefore,
		// A loaded checkpoint may be replayed over either the full history or an
		// already-compacted active context. Normalize to at most one anchor:
		// keep the tail's own anchorable user, else copy the newest one from the
		// folded prefix, else fall back to the last verbatim request.
		CarryForward: rebuildCarryForward(msgs, w, instructions),
	}
	rebuilt := res.RebuildContext(msgs, now)
	return &RebuildResult{
		Messages:        rebuilt,
		FromCheckpoint:  true,
		Watermark:       w,
		SummarizedCount: w,
		KeptCount:       len(msgs) - w,
		TokensBefore:    tokensBefore,
		TokensAfter:     compaction.EstimatePostCompactionTokensForWire(rebuilt, replaysThinking),
	}
}

// rebuildCarryForward selects the single durable anchor for a checkpoint rebuild:
// nil when the retained tail already contains an anchorable user message;
// otherwise a copy of the newest anchorable user in the folded prefix, falling
// back to the last verbatim request of the previous checkpoint.
func rebuildCarryForward(msgs agentcore.MessageList, w int, prev *agentcore.UserInstructionBlock) *agentcore.UserMessage {
	if w > len(msgs) {
		w = len(msgs)
	}
	if w < 0 {
		w = 0
	}
	if compaction.HasAnchorableUser(msgs[w:]) {
		return nil
	}
	if u, _, ok := compaction.LatestAnchorableUser(msgs[:w]); ok {
		cp := compaction.CarryForwardUser(u)
		return &cp
	}
	return compaction.LegacyAnchorFromVerbatim(prev)
}
