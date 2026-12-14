package agenthost

import (
	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/session"
)

// This file defines the session persistence port (spec-tui-host-split §8 P1).
//
// The host talks to the session store through this narrow interface rather than
// *session.Store directly, so a test can inject a fake and drive the failure
// paths (a save that fails, a load that errors). Production passes a
// *session.Store, which already satisfies every method.
//
// The seven methods are exactly the ones the host uses. Load is deliberately
// absent: it returns a flat message list, while resuming has to walk the active
// leaf path (LoadPath). SaveEntries is absent too: the host never writes entries
// wholesale.

// SessionStore is *session.Store narrowed to what the host needs.
type SessionStore interface {
	// AppendBranch appends msgs as a new branch under parentLeafID and returns
	// the new leaf id.
	AppendBranch(header session.SessionHeader, parentLeafID string, msgs agentcore.MessageList) (string, error)
	// AppendCompactedContext attaches a compaction checkpoint to the tree at
	// leafID. appended is false when there was nothing new to attach.
	AppendCompactedContext(header session.SessionHeader, leafID string, msgs agentcore.MessageList) (leaf string, appended bool, err error)
	// Save rewrites the session as a linear file, the fallback when a branch
	// append cannot be used.
	Save(header session.SessionHeader, msgs agentcore.MessageList) error
	// LoadEntries reads every entry of a session, for recomputing the persisted
	// cursor after a Save fallback.
	LoadEntries(id string) (session.SessionHeader, []session.Entry, error)
	// LoadPath reads the entries along a session's active leaf path, which is
	// what a resume replays.
	LoadPath(id string) (session.SessionHeader, []session.Entry, error)
	// Summaries describes the stored sessions, newest first; a limit <= 0 lists
	// them all.
	Summaries(limit int) ([]session.SessionSummary, error)
	// Exists reports whether a session with that id is on disk.
	Exists(id string) bool
}

// *session.Store is the production implementation; this assertion is the
// compile-time proof that the narrow interface is a true subset of it.
var _ SessionStore = (*session.Store)(nil)
