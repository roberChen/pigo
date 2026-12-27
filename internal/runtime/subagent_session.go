// This file implements the persisted session of a sub-agent conversation.
//
// A sub-agent is a complete agent: its run is persisted exactly like a top-level
// conversation — same store, same JSONL schema, same entry tree — except that its
// header is parented to the conversation that dispatched it and carries the agent
// name. That makes the child's transcript inspectable after the fact, and it is
// what lets the parent agent continue the same sub-agent conversation later
// ("session_id" on the next call) instead of starting from a fresh context.
//
// The one thing a sub-agent session cannot do is stand alone: it is hidden from
// the resume listings and the drivers refuse to resume it directly
// (session.ErrNotResumableSubAgent). Only its parent continues it.
package runtime

import (
	"fmt"
	"os"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/session"
)

// subAgentSession is the persistence state of one sub-agent conversation: the
// store, the child session's header, and the branch cursor so each run appends
// only its new messages.
type subAgentSession struct {
	store     *session.Store
	header    session.SessionHeader
	curLeaf   string
	persisted int
	// compacted marks that the child's live context was rewritten by a
	// compaction and must be persisted through the checkpoint path even when the
	// carry-forward anchor keeps its length unchanged. Cleared by a successful
	// save.
	compacted bool
}

// openSubAgentSession resolves the session backing a sub-agent run. parentSession
// is the dispatching conversation's id; when it is empty (a run without a backing
// session, e.g. an SDK session with persistence disabled) nothing is persisted
// and a nil session is returned.
//
// continueID, when non-empty, selects an earlier run of the same agent to
// continue: it must be a sub-agent session whose parent is this very conversation
// and whose agent matches, so a child cannot be pointed at an unrelated session.
// A fresh run creates a child header parented to parentSession.
func openSubAgentSession(parentSession, continueID, agentName, model, providerName, systemPrompt string) (*subAgentSession, agentcore.MessageList, error) {
	return openSubAgentSessionIn("", parentSession, continueID, agentName, model, providerName, systemPrompt)
}

// openSubAgentSessionIn is openSubAgentSession with an explicit session store
// directory. Process-isolated sub-agents need it because their environment is
// scrubbed of PIGO_HOME: the parent resolves its store directory and forwards it
// explicitly so the child writes into the same session tree. An empty storeDir
// falls back to the default store, matching the in-process path.
func openSubAgentSessionIn(storeDir, parentSession, continueID, agentName, model, providerName, systemPrompt string) (*subAgentSession, agentcore.MessageList, error) {
	if parentSession == "" {
		return nil, nil, nil
	}
	store, err := openSubAgentStore(storeDir)
	if err != nil {
		return nil, nil, fmt.Errorf("open session store: %w", err)
	}
	now := time.Now().UTC()
	cwd, _ := os.Getwd()

	if continueID != "" {
		// LoadPath follows the active branch. LoadEntries would return the whole
		// file including abandoned sibling branches, so a continued child that had
		// been rewound would replay turns it no longer descends from and re-anchor
		// its leaf on the last line of the file instead of the live tip.
		header, entries, err := store.LoadPath(continueID)
		if err != nil {
			return nil, nil, fmt.Errorf("load sub-agent session %s: %w", continueID, err)
		}
		if !header.IsSubAgent() {
			return nil, nil, fmt.Errorf("session %s is not a sub-agent session and cannot be continued by an agent", continueID)
		}
		if header.ParentSession != parentSession {
			return nil, nil, fmt.Errorf("session %s belongs to another conversation and cannot be continued here", continueID)
		}
		if agentName != "" && header.SubAgent != agentName {
			return nil, nil, fmt.Errorf("session %s belongs to sub-agent %q, not %q", continueID, header.SubAgent, agentName)
		}
		// Continue from the last compaction checkpoint on, applying the same
		// durable-anchor rules as a top-level resume: the child's own summarized
		// history stays on disk for replay, while the context it continues from
		// starts at its checkpoint and always carries an anchorable user turn.
		resumed, err := session.ResumeContext(store, header, session.TipLeaf(entries), session.Messages(entries))
		if err != nil {
			return nil, nil, fmt.Errorf("resume sub-agent session %s: %w", continueID, err)
		}
		return &subAgentSession{
			store:     store,
			header:    header,
			curLeaf:   resumed.Leaf,
			persisted: len(resumed.Messages),
		}, resumed.Messages, nil
	}

	header := session.SessionHeader{
		ID:            session.NewID(now),
		CreatedAt:     now,
		UpdatedAt:     now,
		Model:         model,
		Provider:      providerName,
		SystemPrompt:  systemPrompt,
		Cwd:           cwd,
		ParentSession: parentSession,
		SubAgent:      agentName,
	}
	return &subAgentSession{store: store, header: header}, nil, nil
}

// openSubAgentStore opens the session store at dir, or the default store when
// dir is empty.
func openSubAgentStore(dir string) (*session.Store, error) {
	if dir == "" {
		return session.OpenDefaultStore()
	}
	return session.NewStore(dir)
}

// subAgentSessionDir returns the parent's default session store directory so a
// process-isolated child can persist into the same tree despite having PIGO_HOME
// scrubbed from its environment. An empty string means the default could not be
// resolved.
func subAgentSessionDir() string { return session.DefaultDir() }

// save persists the messages produced since the last save as a branch of the
// child session. A child compacts like any other agent, which rewrites its
// context into checkpoint + anchor + retained tail; in that case the cursor
// model no longer holds and the rewritten context is attached at its cut point
// through AppendCompactedContext, exactly as the top-level drivers do. A failed
// save is returned to the caller, which surfaces it on the tool result text: the
// child's work must not be silently lost.
func (s *subAgentSession) save(msgs agentcore.MessageList) error {
	if s == nil {
		return nil
	}
	s.header.UpdatedAt = time.Now().UTC()
	if s.compacted || s.persisted > len(msgs) {
		leaf, appended, err := s.store.AppendCompactedContext(s.header, s.curLeaf, msgs)
		if err != nil {
			return err
		}
		if !appended {
			return fmt.Errorf("sub-agent session %s: compaction checkpoint could not be attached", s.header.ID)
		}
		s.curLeaf = leaf
		s.persisted = len(msgs)
		s.compacted = false
		return nil
	}
	if s.persisted >= len(msgs) {
		return nil
	}
	tail := msgs[s.persisted:]
	leaf, err := s.store.AppendBranch(s.header, s.curLeaf, tail)
	if err != nil {
		return err
	}
	s.curLeaf = leaf
	s.persisted = len(msgs)
	return nil
}
