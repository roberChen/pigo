package tui

import (
	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agenthost"
)

// This file connects the TUI to the rebuild handoff of a remote host adapter
// (internal/hostremote.Host.Rebuilds, spec-host-standard-interface §7.2,
// TC-TUI-006, TC-TUI-014).
//
// A local host never needs it: the model owns the runtime, so every turn it
// shows is one it watched happen. A remote session can rebuild its event
// sequence from history (an epoch change, a ring truncation, an overflow that
// forces a resync) and the adapter then has no way to re-state the committed
// turns as incremental deltas — it hands over the authoritative state instead.
// One agenthost.RebuildSnapshot carries both the committed history and the
// unfinished turn's tail, and the in-band agenthost.RebuildReady frame in the
// event stream says where in that stream the snapshot belongs. The model
// replaces the rendered transcript with exactly History + Tail in one step when
// it reaches the frame: there is no second reader to race live frames, nothing
// delivered before the frame can be replayed on top of the new transcript, and
// nothing delivered after it can be folded in before the rebuild. That is what
// makes the repair converge whichever order the old two-reader design happened
// to win, without duplicating or losing a character of the unfinished turn.
//
// A snapshot is also authoritative about what the host has in flight: a Tail
// that is absent (or names no live run) means the host has no run open at that
// point in the stream. A front-end still showing a run then must end it the way
// a clean Done does, because the Done frame can have been among those the dropped
// stream lost and nothing else will arrive to clear it; a run that starts after
// the snapshot is a normal RunStarted frame after the RebuildReady fence and
// re-arms the state.
//
// The capability is optional on purpose. The local host and every test host do
// not implement it and never emit RebuildReady, so no existing behaviour
// changes: a host without the channel keeps the transcript it built from events.

// historyRebuildHost is the optional capability a remote adapter implements to
// publish the authoritative snapshot when it rebuilt its sequence. It is a
// separate interface so the core agenthost.Host stays the single contract every
// host satisfies.
type historyRebuildHost interface {
	Rebuilds() <-chan agenthost.RebuildSnapshot
}

// applyRebuildReady handles the in-band RebuildReady frame: it looks up the
// snapshot that belongs to this frame's generation and applies it atomically.
// A snapshot that is already newer than this frame is held back — its own frame
// is later in the stream, and applying it here would put later state under
// earlier frames.
func (m Model) applyRebuildReady(gen uint64) (tea.Model, tea.Cmd) {
	snap, ok := m.takeRebuild(gen)
	if !ok {
		return m, m.waitHostEvent()
	}
	next, cmd := m.applyRebuildSnapshot(snap)
	if cmd == nil {
		return next, next.waitHostEvent()
	}
	return next, tea.Batch(next.waitHostEvent(), cmd)
}

// takeRebuild pulls the snapshot that belongs at the RebuildReady frame for
// gen. The adapter buffers one snapshot (newest wins) and delivers it before the
// frame, so the frame's snapshot is either waiting in the channel or was
// already superseded by a newer one, which is held until its own frame arrives.
func (m *Model) takeRebuild(gen uint64) (agenthost.RebuildSnapshot, bool) {
	if m.rebuildCh == nil {
		return agenthost.RebuildSnapshot{}, false
	}
	if m.pendingRebuild != nil {
		if m.pendingRebuild.Generation == gen {
			snap := *m.pendingRebuild
			m.pendingRebuild = nil
			return snap, true
		}
		if m.pendingRebuild.Generation < gen {
			// A snapshot older than this frame is stale: a newer rebuild
			// superseded it.
			m.pendingRebuild = nil
		}
	}
	select {
	case snap, ok := <-m.rebuildCh:
		if !ok {
			return agenthost.RebuildSnapshot{}, false
		}
		switch {
		case snap.Generation == gen:
			return snap, true
		case snap.Generation > gen:
			if m.pendingRebuild == nil || snap.Generation > m.pendingRebuild.Generation {
				held := snap
				m.pendingRebuild = &held
			}
		}
		return agenthost.RebuildSnapshot{}, false
	default:
		return agenthost.RebuildSnapshot{}, false
	}
}

// applyRebuildSnapshot resets the rendered transcript to the authoritative state
// the host just delivered: the committed history, then the unfinished turn's
// tail exactly once.
//
// The snapshot also settles the model's run state. A tail that names a live run
// re-arms the run (when the front-end did not already know it); a snapshot with
// no live run — Tail nil, or a tail whose RunID is empty — means the host has no
// run in flight at this point in the stream, so any run state the model was
// still showing is stale (the dropped frames can have included the run's Done)
// and ends the way a clean Done ends it: panels released, running dropped and
// spinner parked, without inventing a "Run ended" line the snapshot does not
// support.
func (m Model) applyRebuildSnapshot(snap agenthost.RebuildSnapshot) (Model, tea.Cmd) {
	// A rebuild is a repair of the same conversation, not a switch to another
	// one: an operator who was following the stream keeps following it, and one
	// who had scrolled up to read stays where they were.
	follow := m.transcript.follow
	// A rebuild is authoritative: the compaction banner describes an operation the
	// host's history no longer carries, so it goes with the transcript. No manual
	// maintenance attempt of the old transcript can still be in flight either, so
	// the flag is dropped with it rather than left stuck on.
	m.endCompact()
	m.manualMaintInFlight = false
	m.transcript = newTranscript(m.theme)
	m.transcript.addBanner(renderBanner(m.theme, m.opts.Version, m.snapshot(), m.cwd))
	if m.readOnly() {
		m.transcript.addSystem(readOnlyNotice)
	}
	m.toolCards = make(map[string]*toolCard)
	m.lastToolCard = nil
	m.selectedCardID = ""
	m.pressedTarget = rowTarget{}
	m.draggingScrollbar = false
	// Seed the readouts from the host's projections before the tail is laid over
	// the history: the tail's streamed text then grows the fresh meter instead
	// of being wiped by the reset.
	m.seedContextMeter()
	m.refreshStatusCounts()
	if len(snap.History) > 0 {
		m.lastToolCard = seedTranscript(&m.transcript, snap.History)
		m.indexTranscriptCards()
	}
	var cmds []tea.Cmd
	tail := snap.Tail
	if tail != nil {
		if tail.RunID != "" && !m.running {
			// The host has a run in flight and this front-end does not know it:
			// the reset transcript shows no live turn, so re-arm the run state
			// the way a RunStarted frame does. A run that is already tracked
			// needs nothing re-armed, and an overlay the operator has open
			// (a permission dialog, say) is left alone.
			m.applyRunStarted()
		}
		// The tail is cumulative and authoritative, so it is restored as one
		// value (never appended to what the old transcript held), and the next
		// live delta continues the same stream cursor.
		//
		// Restart the spinner's streamed-token estimate first: the tail replaces
		// whatever the old transcript had streamed, so applyTextDelta must grow
		// the count from zero rather than on top of the prefix the reset just
		// threw away. An already-running spinner keeps its verb, label and start
		// time (applyRunStarted above re-began it only when it was not running).
		m.spinner.resetTokens()
		// Restore the tail in the block order a live turn produces: reasoning
		// first, then the answer, then the tool cards. setThinking and
		// appendDelta each open their block at the end of the transcript, so
		// applying the text first would put the answer above the reasoning it
		// belongs to — the reverse of what the live stream renders.
		if tail.Thinking != "" {
			m.applyThinkingDelta(tail.Thinking)
		}
		if tail.Text != "" {
			m.applyTextDelta(tail.Text)
		}
		for _, tool := range tail.Tools {
			if tool.ID == "" {
				continue
			}
			if _, exists := m.toolCards[tool.ID]; exists {
				// The committed history already carries this call (with its
				// result), or the tail listed the same id twice: the existing
				// card wins and no second one is added.
				continue
			}
			if cmd := m.applyToolStart(tool.ID, tool.Name, tool.Input, tool.RawArgs); cmd != nil {
				cmds = append(cmds, cmd)
			}
			switch tool.Status {
			case "done", "error":
				// Only a finished call gets its closing frame; a running one stays
				// open and the live tool.end closes it.
				cmds = append(cmds, m.applyToolEnd(tool.ID, tool.Status != "error", tool.Result, nil))
			}
		}
	}
	if tail == nil || tail.RunID == "" {
		// The snapshot names no live run, so the host has none in flight at this
		// point in the stream: a front-end that was still showing one lost the
		// run's Done among the frames the rebuild replaced, and nothing else will
		// ever arrive to clear it. End the state the way a clean Done does —
		// release a blocked ask (with the answers its panel holds) or deny a
		// permission panel, drop the running flag and park the spinner — without a
		// "Run ended" line, because the snapshot carries no error to report.
		// A run that begins after the snapshot arrives as a normal RunStarted
		// frame after this RebuildReady fence and re-arms the state.
		//
		// An idle model with no panel open takes the no-op path through this:
		// endRunState clears only what is already clear, and resumeOperatorInput
		// schedules nothing, so no spinner starts and no command is invented.
		hadPanel := m.endRunState()
		// A sub-agent row the live registry no longer reports belonged to the run
		// that just ended (or to one whose frames were dropped); settle it the way
		// run end does. The registry read is the session's cached projection — for
		// a remote host that is the last state the adapter installed under its
		// lock — so it is safe on every host, and a background child that outlives
		// the run is still reported and stays.
		_, refreshCmd := m.refreshLiveChildren()
		sweepCmd := m.retireUnregisteredRows()
		cmds = append(cmds, refreshCmd, sweepCmd)
		// The ask reader was paused while a panel was open, so re-arm it for the
		// next request and give the composer the keyboard back, exactly as a clean
		// run end does. applyRebuildReady batches this with the host frame reader.
		cmds = append(cmds, m.resumeOperatorInput(hadPanel)...)
	}
	// An attachment whose card the rebuild dropped belongs to a call the
	// authoritative history no longer shows: detach it, so the focus stack and the
	// keyboard cannot point at a panel that is no longer on screen.
	for id := range m.attachments {
		if _, ok := m.toolCards[id]; !ok {
			m.detachTool(id)
		}
	}
	m.transcript.follow = follow
	m.relayout()
	return m, tea.Batch(cmds...)
}
