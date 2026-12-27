// This file holds PersistTurn, the session-tree persistence step shared by the
// REPL loop and the /goal autonomous loop. It reads and advances a session's
// mutable cursor state through the Host contract, so a command need not import
// the concrete replDeps aggregate to persist the tail of a turn.
package cli

import (
	"fmt"
	"io"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/session"
)

// PersistTurn appends the messages produced since the last persist as a new
// branch descending from the host's current leaf, advancing the leaf and the
// persisted-message cursor. Growing the tree with AppendBranch (rather than a
// full linear Save) is what lets a later /tree leaf-switch fork the on-disk
// history instead of clobbering it. If nothing new was produced it is a no-op:
// rewriting the file would regenerate entry ids and flatten the tree.
func PersistTurn(out io.Writer, h Host) {
	if err := PersistTurnErr(out, h); err != nil {
		fmt.Fprintf(out, "pigo: session save failed: %v\n", err)
	}
}

// PersistTurnErr is PersistTurn without printing: it returns the persistence
// failure so a compaction hook can abort before summarizing instead of swallowing
// the error behind stdout output. On success it advances the leaf and persisted
// cursor and clears the compacted flag. The out parameter is retained so callers
// can pass their stream uniformly; nothing is written to it.
func PersistTurnErr(_ io.Writer, h Host) error {
	agentCtx := h.AgentCtx()
	msgs := agentCtx.Messages
	// Automatic compaction during a turn rewrote Messages into a checkpoint +
	// recent tail; a carry-forward anchor can keep the length unchanged, so the
	// compacted flag (not only the shrinking cursor) selects the checkpoint path.
	if h.Compacted() || h.Persisted() > len(msgs) {
		leaf, err := PersistCompactedContext(h.Store(), h.Header(), h.CurLeaf(), msgs)
		if err != nil {
			return err
		}
		h.SetPersisted(len(msgs))
		h.SetCurLeaf(leaf)
		h.SetCompacted(false)
		return nil
	}
	tail := msgs[h.Persisted():]
	if len(tail) == 0 {
		return nil
	}
	header := h.Header()
	header.UpdatedAt = time.Now().UTC()
	leaf, err := h.Store().AppendBranch(header, h.CurLeaf(), tail)
	if err != nil {
		return err
	}
	h.SetCurLeaf(leaf)
	h.SetPersisted(len(msgs))
	return nil
}

// PersistCompactedContext writes a context that begins with a compaction
// checkpoint, returning the session's new active leaf. The checkpoint is attached
// to the session tree at the last summarized entry and the rest of the context
// follows it, so the conversation the summary replaces stays on disk instead of
// being deleted (a resume then replays the full history while the agent continues
// from the checkpoint — see session.ResumeContext).
//
// There is no linear-rewrite fallback: a context that cannot be attached (not
// starting with a checkpoint that records its cut point, or a cut beyond the
// persisted active path) is an error wrapping session.ErrCompactionCutUnsaved, so
// callers must persist the pending turn first and retry the compaction.
func PersistCompactedContext(store *session.Store, header session.SessionHeader, curLeaf string, msgs agentcore.MessageList) (string, error) {
	header.UpdatedAt = time.Now().UTC()
	leaf, appended, err := store.AppendCompactedContext(header, curLeaf, msgs)
	if err != nil {
		return "", err
	}
	if !appended {
		return "", fmt.Errorf("session: compaction checkpoint could not be attached")
	}
	return leaf, nil
}
