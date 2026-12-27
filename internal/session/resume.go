// This file implements reading a session back as the conversation it represents:
// the path from the root to the session's active leaf, and the slice of that path
// the agent should continue from after a compaction.
//
// Two things make this more than a copy of every entry in the file. A session is a
// tree, not a list: /tree leaf switches, /rewind and a continued fork all append
// sibling branches, so "every entry, in file order" is not a conversation — it is
// the union of several. And a compaction checkpoint stands in for the history it
// summarizes, so the checkpoint and everything after it is the context, while the
// summarized prefix is history to display rather than tokens to resend.
package session

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
)

// ErrCompactionCutUnsaved marks a compaction checkpoint whose cut point does not
// lie inside the persisted session history. Persisting such a checkpoint would
// either branch off the wrong node or silently discard unpersisted messages, so
// AppendCompactedContext refuses it instead of clamping or rewriting the file.
var ErrCompactionCutUnsaved = errors.New("session: compaction cut point is not in the persisted session")

// TipLeaf returns the id of a session's active leaf: the entry written last. A
// session is appended to in conversation order, so the last entry in the file is
// always the leaf the next turn should descend from — including after a leaf
// switch, which appends the new branch after the abandoned one.
func TipLeaf(entries []Entry) string {
	if len(entries) == 0 {
		return ""
	}
	return entries[len(entries)-1].ID
}

// LoadPath reads a session and returns its header plus the entries from the root
// down to the active leaf (see TipLeaf). Unlike LoadEntries, which returns the
// whole file including abandoned sibling branches, this is the linear conversation
// a resume continues. For a session that never branched the two are identical.
func (s *Store) LoadPath(id string) (SessionHeader, []Entry, error) {
	header, entries, err := s.LoadEntries(id)
	if err != nil {
		return SessionHeader{}, nil, err
	}
	path := PathToLeaf(entries, TipLeaf(entries))
	if len(path) == 0 {
		// A file with no entries (or an unrecoverable chain) still has a header;
		// report it as an empty conversation rather than an error.
		return header, nil, nil
	}
	return header, path, nil
}

// Messages maps entries to their messages, in order. It is the bridge between a
// loaded path and an agent context, so resume paths do not each re-implement it.
func Messages(entries []Entry) agentcore.MessageList {
	msgs := make(agentcore.MessageList, len(entries))
	for i, e := range entries {
		msgs[i] = e.Message
	}
	return msgs
}

// MessagesSinceLastCompaction returns the messages an agent should continue from:
// from the last compaction checkpoint onward, or the whole list when the
// conversation was never compacted. The checkpoint itself is included — it renders
// as a user message describing what came before — while the summarized prefix is
// dropped, so resuming a compacted session does not resend (and re-compact) the
// history the summary already covers.
//
// This is the raw slice helper. Resume paths use ResumeContext, which also
// guarantees the resumed active context carries a durable task anchor.
func MessagesSinceLastCompaction(msgs agentcore.MessageList) agentcore.MessageList {
	for i := len(msgs) - 1; i >= 0; i-- {
		if _, ok := msgs[i].(agentcore.CompactionMessage); ok {
			return msgs[i:]
		}
	}
	return msgs
}

// ResumeAnchorStore is the narrow persistence port ResumeContext needs to make
// a synthesized anchor part of the session tree. Both *Store and the host's
// SessionStore satisfy it.
type ResumeAnchorStore interface {
	LoadPath(id string) (SessionHeader, []Entry, error)
	AppendBranch(header SessionHeader, parentLeafID string, msgs agentcore.MessageList) (string, error)
}

// ResumeResult is the outcome of ResumeContext.
type ResumeResult struct {
	// Messages is the context the resumed agent continues from: the last
	// checkpoint, the durable task anchor (when one had to be synthesized), and
	// the retained tail.
	Messages agentcore.MessageList
	// Prefix is the summarized history before the checkpoint (empty when the
	// conversation was never compacted). Front-ends replay it verbatim.
	Prefix agentcore.MessageList
	// Leaf is the session's active leaf after normalization. It equals the input
	// leaf when no anchor had to be persisted.
	Leaf string
}

// ResumeContext prepares the active context for a resumed session from the full
// persisted history (the path from root to leaf). It slices from the last
// compaction checkpoint and guarantees the resumed context carries a durable task
// anchor — the requirement that compaction itself enforces, applied on resume too:
//
//   - When the retained tail already contains an anchorable user message (a real
//     request or an existing carry-forward anchor), the context is returned as-is.
//   - Otherwise the newest anchorable user turn in the summarized prefix is deep
//     copied after the checkpoint; if the prefix has none (e.g. an old checkpoint
//     over an assistant-only history), the checkpoint's last verbatim request is
//     used as a legacy fallback.
//
// When an anchor is synthesized and a store is supplied, it is appended under the
// checkpoint as a new branch so the persisted active path matches the live
// context (keeping later compaction cut points aligned). Repeated resumes then
// see the anchor in the tail and become a no-op. A write failure is returned; the
// caller decides whether to abort the resume.
//
// A nil store, empty leaf, or session with no checkpoint leaves the context
// in-memory only (used by tests and callers without persistence).
func ResumeContext(store ResumeAnchorStore, header SessionHeader, leaf string, history agentcore.MessageList) (ResumeResult, error) {
	cpIdx := -1
	for i := len(history) - 1; i >= 0; i-- {
		if _, ok := history[i].(agentcore.CompactionMessage); ok {
			cpIdx = i
			break
		}
	}
	if cpIdx < 0 {
		return ResumeResult{Messages: history, Leaf: leaf}, nil
	}
	prefix := history[:cpIdx]
	ctx := history[cpIdx:]
	res := ResumeResult{Messages: ctx, Prefix: prefix, Leaf: leaf}
	if agentcore.HasAnchorableUser(ctx[1:]) {
		return res, nil
	}
	anchor := resumeAnchor(prefix, ctx[0].(agentcore.CompactionMessage))
	if anchor == nil {
		return res, nil
	}
	// Place the anchor immediately after the checkpoint, before the retained tail.
	normalized := make(agentcore.MessageList, 0, len(ctx)+1)
	normalized = append(normalized, ctx[0], *anchor)
	normalized = append(normalized, ctx[1:]...)
	res.Messages = normalized
	if store == nil || leaf == "" || header.ID == "" {
		return res, nil
	}
	pathEntries, err := resumePathEntries(store, header.ID)
	if err != nil {
		return ResumeResult{}, fmt.Errorf("session: resume anchor: read persisted path: %w", err)
	}
	if cpIdx >= len(pathEntries) {
		return ResumeResult{}, fmt.Errorf("%w: checkpoint index %d is outside the %d-entry persisted path", ErrCompactionCutUnsaved, cpIdx, len(pathEntries))
	}
	// Re-attach the checkpoint at its own entry and append the anchor plus the
	// retained tail as a new branch: the active path becomes prefix + checkpoint
	// + anchor + tail, so the anchor sits in the designed position and the
	// previous tail stays recoverable as a sibling branch.
	tail := append(agentcore.MessageList{*anchor}, ctx[1:]...)
	header.UpdatedAt = time.Now().UTC()
	newLeaf, err := store.AppendBranch(header, pathEntries[cpIdx].ID, tail)
	if err != nil {
		return ResumeResult{}, fmt.Errorf("session: persist resume anchor: %w", err)
	}
	res.Leaf = newLeaf
	return res, nil
}

// resumeAnchor selects the carry-forward anchor for a resumed context whose tail
// has none: the newest anchorable user turn in the summarized prefix, or the
// checkpoint's last verbatim request as a legacy fallback.
func resumeAnchor(prefix agentcore.MessageList, cp agentcore.CompactionMessage) *agentcore.UserMessage {
	if u, _, ok := agentcore.LatestAnchorableUser(prefix); ok {
		cf := agentcore.CarryForwardUser(u)
		return &cf
	}
	return agentcore.LegacyAnchorFromVerbatim(cp.UserInstructions)
}

// resumePathEntries loads the session's active path entries for ResumeContext.
// LoadPath on ResumeAnchorStore is split out so tests can pass small fakes.
func resumePathEntries(store ResumeAnchorStore, id string) ([]Entry, error) {
	_, entries, err := store.LoadPath(id)
	return entries, err
}

// AppendCompactedContext persists a context that begins with a compaction
// checkpoint, keeping the conversation the checkpoint summarizes instead of
// overwriting it.
//
// It attaches the checkpoint to the session tree at the last summarized entry and
// appends the rest of the context under it, so the file becomes:
//
//	... summarized entries ...          (kept, now a sibling branch)
//	        └── checkpoint -> retained tail -> later messages
//
// The retained tail was already on disk as part of the summarized branch; it is
// re-appended under the checkpoint so the active path still contains it. The
// resumed context therefore equals what the live run held (checkpoint + tail), and
// the earlier conversation remains recoverable (/tree, export) rather than being
// deleted by the rewrite.
//
// The cut point must be inside the persisted history. If the context is empty,
// does not start with a checkpoint, has no covered count, the session has no
// persisted path, the cut reaches past the active path, or the cut entry is not
// on the active path, the call returns an error wrapping ErrCompactionCutUnsaved
// and writes nothing. There is no silent clamp or linear-rewrite fallback: the
// caller must persist the pending user turn first and retry the compaction.
func (s *Store) AppendCompactedContext(header SessionHeader, leafID string, msgs agentcore.MessageList) (leaf string, appended bool, err error) {
	if err := ValidateID(header.ID); err != nil {
		return "", false, fmt.Errorf("session: %w", err)
	}
	// One lock hold covers the whole read-modify-write: the tree is read, the
	// checkpoint is attached and the result is written without another writer
	// (a rename, a concurrent persist) slipping in between.
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendCompactedLocked(header, leafID, msgs)
}

// appendCompactedLocked is AppendCompactedContext with the write lock held.
func (s *Store) appendCompactedLocked(header SessionHeader, leafID string, msgs agentcore.MessageList) (leaf string, appended bool, err error) {
	if len(msgs) == 0 {
		return "", false, fmt.Errorf("%w: empty compacted context", ErrCompactionCutUnsaved)
	}
	marker, ok := msgs[0].(agentcore.CompactionMessage)
	if !ok || marker.CoveredMessages <= 0 {
		return "", false, fmt.Errorf("%w: first message is not a checkpoint with a covered count", ErrCompactionCutUnsaved)
	}
	_, entries, loadErr := s.loadEntriesLocked(header.ID)
	if loadErr != nil {
		if errors.Is(loadErr, os.ErrNotExist) {
			return "", false, fmt.Errorf("%w: session %s has no persisted history", ErrCompactionCutUnsaved, header.ID)
		}
		return "", false, loadErr
	}
	path := PathToLeaf(entries, leafID)
	if len(path) == 0 {
		return "", false, fmt.Errorf("%w: session %s has no active path at leaf %q", ErrCompactionCutUnsaved, header.ID, leafID)
	}
	// The checkpoint's covered count indexes the CONTEXT it was taken over, which
	// starts at the previous checkpoint (a resumed compacted session has history on
	// disk that is not in context). Translate it into a position on the active path.
	offset := 0
	pathMsgs := Messages(path)
	for i := len(pathMsgs) - 1; i >= 0; i-- {
		if _, ok := pathMsgs[i].(agentcore.CompactionMessage); ok {
			offset = i
			break
		}
	}
	covered := marker.CoveredMessages
	cutIdx := offset + covered - 1
	if cutIdx < offset || cutIdx >= len(path) {
		return "", false, fmt.Errorf("%w: cut index %d (offset %d, covered %d) is outside the %d-entry active path",
			ErrCompactionCutUnsaved, cutIdx, offset, covered, len(path))
	}
	cutID := path[cutIdx].ID
	if len(PathToLeaf(entries, cutID)) == 0 {
		return "", false, fmt.Errorf("%w: cut entry %q is not on the active path", ErrCompactionCutUnsaved, cutID)
	}
	leaf, err = s.appendBranchLocked(header, cutID, msgs)
	if err != nil {
		return "", false, err
	}
	return leaf, true, nil
}
