package agenthost

import "github.com/roberChen/pigo/internal/agentcore"

// This file defines the rebuild handoff a remote host adapter uses when a full
// rebuild replaces the front-end's transcript (spec-host-standard-interface
// §7.2, TC-TUI-006, TC-TUI-014).
//
// A full rebuild happens when the stream cursor is void: the epoch changed, the
// host's ring no longer holds what was missed, or an overflow dropped frames.
// The event stream cannot restate committed turns as deltas, so the adapter
// hands over one authoritative snapshot instead: the committed History plus the
// unfinished turn's Tail. The front-end replaces its transcript with History
// and restores Tail in the same step, so the repair is atomic — there is no
// second reader racing it against the event stream, and no frame order that can
// duplicate or lose the unfinished turn.
//
// The snapshot travels on the optional Rebuilds() channel of a host, and the
// in-band RebuildReady frame says where in the ordered event stream it belongs:
// a front-end applies the snapshot when it reaches that frame, so every event
// delivered before the rebuild is behind the replacement (and can never be
// replayed on top of it) and every event after it is applied to the rebuilt
// transcript. The local host emits neither the frame nor the channel, so its
// front-end is untouched.

// RebuildReady is the in-band frame that orders a rebuild snapshot within the
// ordered event stream. Generation names the RebuildSnapshot the adapter is
// handing over; a front-end that finds a newer snapshot already waiting applies
// it at its own frame, because a newer snapshot supersedes the older one
// completely. RebuildReady never crosses the wire: like ViewChanged it is
// produced only inside a front-end's adapter.
type RebuildReady struct {
	Generation uint64
}

// RebuildSnapshot is the authoritative state a full rebuild hands to the
// front-end: the committed conversation the host holds and the tail of the turn
// that is still running.
type RebuildSnapshot struct {
	// Generation matches the RebuildReady frame that places this snapshot in the
	// event stream.
	Generation uint64
	// History is the committed conversation. It holds finished turns only, so the
	// front-end replaces its transcript with it and re-seeds the tool cards from
	// the calls it contains.
	History agentcore.MessageList
	// Tail is the unfinished turn History does not contain yet, or nil when no
	// turn is in flight. A nil Tail is authoritative: the host has no run open at
	// the snapshot's point in the stream, so a front-end that was still showing a
	// run must end it (a run that starts later arrives as a post-fence
	// RunStarted frame, which re-arms the state).
	Tail *TurnTail
}

// TurnTail is the authoritative state of one unfinished turn (§3.4 Partial).
// Text and Thinking are cumulative — the whole value produced so far, not a
// delta — so a front-end restores them as one value and the next live delta
// continues the same stream cursor.
type TurnTail struct {
	// RunID names the live run this tail belongs to. A host partial carries its
	// run's id from RunStarted until Done clears it, so an empty RunID is not a
	// live run: the tail's text and tools are still authoritative and are
	// restored, but a front-end showing a run must end it, exactly as for a nil
	// Tail.
	RunID    string
	Prompt   string
	Text     string
	Thinking string
	Tools    []TurnTailTool
}

// TurnTailTool is one live tool call of the unfinished turn, in start order.
// Status is the host's partial status: "running" while the call is open,
// "done" or "error" once it closed, in which case Result carries its bounded
// preview. A front-end renders the card from the tool's Name/Input/RawArgs (the
// history already holds any call that committed) and never duplicates one the
// committed History already contains.
type TurnTailTool struct {
	ID      string
	Name    string
	Input   map[string]any
	RawArgs string
	Status  string
	Result  string
}

func (RebuildReady) isHostEvent() {}
