package hostremote

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
	"github.com/roberChen/pigo/internal/hostconvert"
	"github.com/roberChen/pigo/internal/hostwire"
)

// This file owns the sequenced stream and the §6.3 rebuild.
//
// The invariants it keeps:
//
//   - Every sequenced frame is delivered at most once and in order. A duplicate
//     (seq <= cursor) is dropped, a gap (seq != cursor+1) or an epoch change
//     closes the delivery gate and triggers a rebuild instead of delivering a
//     stream with a hole in it.
//   - The delivery gate has exactly one owner at a time (gateOwnerLocked, under
//     seqMu): an attach or session switch (gateOwnerAttach), a rebuild — the
//     background resync loop or a direct lease recovery (gateOwnerRebuild), or
//     nobody because the resync loop spent its failure budget and gave up
//     (gateOwnerDead). While the gate is closed every sequenced frame is
//     buffered (pending), never delivered. When the owner opens the gate it
//     replays what it buffered against the settled cursor through the same
//     ordering rules a live frame gets: seq <= cursor is a duplicate and
//     dropped, a contiguous frame is delivered, and a gap or epoch mismatch
//     buffers the frame and starts another resync. Nothing that was buffered is
//     ever discarded silently. A dead gate stays closed on purpose (no frame may
//     be delivered with a hole in it) and told the front-end once; a new trigger
//     — resync.required, stream.ready, a dead stream, the outbound overflow, or a
//     pending-buffer overflow — revives a fresh loop with a fresh failure budget
//     instead of recording a request nobody will consume.
//   - Session generation: sessionGen (under seqMu) is bumped by Open's attach
//     and by every switchTo. A rebuild captures it and the session id when it
//     takes the gate and re-checks both under seqMu before every write that
//     belongs to the session: installing its subscription, writing the cache,
//     committing the cursor, publishing the snapshot/fence, synthesizing the
//     partial, opening the gate, recording the lease and replaying its buffer. A
//     rebuild a session switch superseded returns errRebuildSuperseded and
//     leaves the new session's gate, cursor, cache, buffer and queued requests
//     untouched: it does not roll the cursor, does not publish an old snapshot or
//     fence, does not open a gate the attach owns, and does not replay
//     old-session pending over the new attach.
//   - rebuild() closes the gate itself, under seqMu, immediately after acquiring
//     rebuildMu and before its first network call. A live frame the subscription
//     delivers while the resume, the history pages or the command catalog are in
//     flight is therefore buffered, and the commit cannot roll the cursor back
//     below frames the front-end already has or place the RebuildReady fence
//     after a post-rebuild frame. The commit, the snapshot/fence and opening the
//     gate share one seqMu critical section, so a switch cannot land between
//     them. A direct rebuild that starts while an attach owns the gate does not
//     run (the attach establishes the session itself); a loop round whose
//     loopGen token a switch superseded exits without touching any bookkeeping.
//   - A rebuild is single-flight (rebuildMu). A request made while one runs is
//     remembered (resyncAgain, numbered by resyncReqGen) and produces exactly one
//     more round: a running resync loop consumes it after the current round, and
//     a direct rebuild promotes it to a fresh loop when it finishes. A request
//     raised while an attach owns the gate is deferred (resyncAgain) and
//     scheduled by applyAttach once the gate is open. Promotion and revival
//     close the gate atomically with taking resyncBusy (beginLoopLocked), so
//     there is no open-gate window between the handoff and the new loop.
//   - Loop ownership: launchResyncLoop carries a loopGen token. Only the loop
//     whose token still matches may clear resyncBusy/resyncAgain or report a
//     failure. On its final failure the loop clears its own bookkeeping but does
//     not discard a request raised after its last round began (resyncReqGen
//     moved): that request is promoted to a fresh loop instead. With nothing
//     else going on, the outcome is the gate closed and marked dead, resyncBusy
//     and rebuilding false, forceHistory still raised, and exactly one "could
//     not resynchronize" notice.
//   - Dropping a frame is never silent. The outbound queue overflow raises
//     forceHistory and requests a rebuild; the bounded pending buffer overflow
//     raises forceHistory and queues the next round (resyncAgain). Both mean the
//     cursor has already moved past a frame the front-end never saw, which only
//     authoritative history can repair.
//   - Unsequenced control notifications (state.changed, stream.ready, tool view,
//     server.shutdown) are never gated: they cannot be out of order, and holding
//     a state refresh back would only make the projection stale.
//
// The rebuild follows attach.go's reconciliation rules (§4.4, §6.3): a reply
// that carried history is authoritative and its (empty) replay is not applied on
// top of it — the front-end is handed one snapshot (history plus the unfinished
// turn's tail) and an in-band RebuildReady frame places that reset in the event
// stream — while an incremental reply delivers the replay tail and then uses the
// partial to repair the unfinished turn with the unseen frames only.

// onSequenced accepts one sequenced session event.
func (h *Host) onSequenced(ev hostapi.WireEvent) {
	var reason string
	h.seqMu.Lock()
	reason = h.acceptLocked(ev)
	h.seqMu.Unlock()
	if reason != "" {
		h.startResync(reason)
	}
}

// gateOwner names who holds the delivery gate (guarded by seqMu). It is derived
// from the gate flags so a gate closed by an attach is distinguishable from one
// held by a rebuild and from one the resync loop gave up on.
type gateOwner int

const (
	// gateOwnerNone: the stream is live; sequenced frames are delivered.
	gateOwnerNone gateOwner = iota
	// gateOwnerAttach: Open's attach or a switchTo owns the closed gate.
	gateOwnerAttach
	// gateOwnerRebuild: rebuilding (a rebuild in flight) or resyncBusy (a live
	// resync loop) owns the closed gate.
	gateOwnerRebuild
	// gateOwnerDead: the resync loop gave up; the gate stays closed until a new
	// trigger revives a fresh loop.
	gateOwnerDead
)

// gateOwnerLocked reports who owns the delivery gate. The caller holds seqMu.
func (h *Host) gateOwnerLocked() gateOwner {
	switch {
	case !h.gate:
		return gateOwnerNone
	case h.gateDead:
		return gateOwnerDead
	case h.rebuilding || h.resyncBusy:
		return gateOwnerRebuild
	default:
		return gateOwnerAttach
	}
}

// currentSessionID reads the cached session id. It may be called while holding
// seqMu (lock order seqMu → mu).
func (h *Host) currentSessionID() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessionID
}

// sessionSuperseded reports whether the session generation (or the session id)
// this rebuild started for is no longer current, or the adapter is stopping. The
// caller holds seqMu. A rebuild that sees this must write nothing to the session
// state and abort cleanly (errRebuildSuperseded).
func (h *Host) sessionSuperseded(gen uint64, sid string) bool {
	return h.stopped() || h.sessionGen != gen || h.currentSessionID() != sid
}

// acceptLocked applies the ordering rules to one frame and returns a non-empty
// resync reason when the stream can no longer be trusted. The caller holds seqMu.
func (h *Host) acceptLocked(ev hostapi.WireEvent) string {
	if h.stopped() {
		return ""
	}
	if h.gate {
		if h.bufferLocked(ev) {
			// The buffer overflowed while the resync loop had already given up:
			// nobody would ever consume the queued request, so report the reason
			// and let onSequenced revive a fresh loop.
			return hostapi.ResyncOverflow
		}
		return ""
	}

	h.mu.Lock()
	sid := h.sessionID
	h.mu.Unlock()
	if sid != "" && ev.SessionID != "" && ev.SessionID != sid {
		// This connection may observe more than one session; frames of a session
		// this adapter is not attached to are none of its business.
		return ""
	}

	if h.epoch == "" && ev.Epoch != "" {
		// The attach reply carried no epoch: adopt the first one the stream
		// announces rather than treating every frame as an epoch change.
		h.epoch = ev.Epoch
	}
	if ev.Epoch != "" && h.epoch != "" && ev.Epoch != h.epoch {
		h.bufferLocked(ev)
		return hostapi.ResyncEpochMismatch
	}
	if ev.Seq <= h.lastSeq {
		// Already rendered (the attach reply's replay overlaps the live stream).
		return ""
	}
	if ev.Seq != h.lastSeq+1 {
		h.bufferLocked(ev)
		return hostapi.ResyncSequenceGap
	}
	h.lastSeq = ev.Seq
	h.deliverLocked(ev)
	return ""
}

// bufferLocked holds a frame back while the gate is closed. The buffer is
// bounded: everything in it is re-derivable from the host, so dropping the
// oldest entries only costs a longer replay after the rebuild.
//
// An overflow is not silent. The dropped frame is past the cursor the host has
// already counted, so no incremental replay can recover it: the next rebuild
// must ask for authoritative history (markForceHistoryLocked), and there must be
// a next rebuild. queueResyncLocked queues that round for whichever owner holds
// the gate: a rebuild in flight consumes it when the current round returns (a
// resync loop at its next `again` check, a direct rebuild by promoting it to a
// loop), and an attach sees it — and the raised forceHistory — when it opens the
// gate (applyAttach) and schedules the forced-history resync. bufferLocked
// returns true when the gate's owner is dead (the resync loop gave up): the
// queued request would be recorded and never consumed, so acceptLocked reports
// the overflow as a resync reason and onSequenced revives a fresh loop.
func (h *Host) bufferLocked(ev hostapi.WireEvent) bool {
	if len(h.pending) >= pendingCap {
		// Dropping a held-back frame loses it for good unless the rebuild falls
		// back on authoritative history: mark the next rebuild so. If a rebuild
		// is already running, its generation check (rebuild) keeps this raise
		// from being consumed by a snapshot that predates the drop.
		h.markForceHistoryLocked()
		h.queueResyncLocked()
		return h.gateDead
	}
	h.pending = append(h.pending, ev)
	return false
}

// queueResyncLocked records one queued follow-up round and numbers it, so a
// loop's final-failure cleanup can tell a request raised after its last round
// began from one its own rounds already covered. The caller holds seqMu.
func (h *Host) queueResyncLocked() {
	h.resyncAgain = true
	h.resyncReqGen++
}

// markForceHistoryLocked raises the authoritative-history request and bumps the
// generation that tells a rebuild whether the raise is newer than the snapshot
// it is about to commit. The caller holds seqMu.
func (h *Host) markForceHistoryLocked() {
	h.forceHistory = true
	h.forceHistoryGen++
}

// consumeForceHistoryLocked clears the drop request a rebuild captured at
// capturedGen because the authoritative history it asked for is being committed.
// It consumes only that request: if a drop landed after the rebuild captured the
// flag, the generation moved and the flag stays raised for the next rebuild
// round. The caller holds seqMu.
func (h *Host) consumeForceHistoryLocked(capturedGen uint64) {
	if h.forceHistoryGen == capturedGen {
		h.forceHistory = false
	}
}

// applyReplayLocked delivers a resume reply's replay tail and advances the
// cursor over it. The caller holds seqMu and keeps the gate closed, so a live
// frame cannot overtake the replay; a frame at or below the cursor is a
// duplicate and is dropped (§7.2).
func (h *Host) applyReplayLocked(evs []hostapi.WireEvent) {
	for _, ev := range evs {
		if ev.Seq == 0 {
			continue
		}
		if ev.Seq <= h.lastSeq {
			continue
		}
		if ev.Epoch != "" && h.epoch != "" && ev.Epoch != h.epoch {
			// The reply belongs to a different epoch: the caller rebuilds.
			continue
		}
		h.lastSeq = ev.Seq
		h.deliverLocked(ev)
	}
}

// deliverLocked translates one sequenced frame and hands it to the pump. The
// caller holds seqMu, so the tracking state below stays consistent with what the
// front-end has actually been given.
func (h *Host) deliverLocked(ev hostapi.WireEvent) {
	if ev.Type == hostapi.EventTypeSessionClosed {
		var d hostapi.WireSessionClosedData
		if json.Unmarshal(ev.Data, &d) == nil {
			text := "session closed by the host"
			if d.Reason != "" {
				text += " (" + d.Reason + ")"
			}
			h.enqueue(agenthost.Notice{Text: text})
		}
		return
	}

	aev, ok, err := hostconvert.FromWireEvent(ev)
	if err != nil || !ok {
		// An unknown frame type is ignored for forward compatibility (§4.4 rule
		// 6), and a malformed one is dropped rather than half-applied.
		return
	}
	if _, reload := aev.(agenthost.ReloadNotice); reload {
		// The front-end reads Commands() while handling this frame, and the host
		// has just re-read its catalog: refresh before the frame is visible.
		h.refreshCommandsBeforeDelivery()
	}
	if d, ok := aev.(agenthost.Done); ok && h.dropDuplicateDone(d.RunID) {
		// The connection-loss report already closed this run out; a Done that
		// drained after it would end the same run twice.
		return
	}
	h.trackLocked(aev)
	h.enqueue(aev)

	switch aev.(type) {
	case agenthost.Done, agenthost.QueueUpdate:
		// A turn end or a queue change usually moved the projection. Fetch it off
		// the delivery path so a slow state read never delays the frame.
		go h.refreshState()
	}
}

// refreshCommandsBeforeDelivery refetches the command catalog synchronously so a
// ReloadNotice is never delivered in front of a stale catalog.
func (h *Host) refreshCommandsBeforeDelivery() {
	ctx, cancel := context.WithTimeout(context.Background(), quickTimeout)
	defer cancel()
	cmds, err := h.fetchCommands(ctx, h.sessionIDValue())
	if err != nil {
		return
	}
	h.mu.Lock()
	h.commands = cmds
	h.mu.Unlock()
}

// ---------- partial synthesis ----------

// partialTrack remembers what the front-end has already been given for the
// unfinished turn, so an incremental rebuild's partial extends the transcript
// instead of restating it (§4.4: 不丢不重). A full rebuild adopts the
// authoritative tail into it instead (adoptTailLocked): the front-end was just
// handed that tail in the snapshot.
type partialTrack struct {
	runID    string
	text     string
	tools    map[string]bool
	thinking string
}

func (t *partialTrack) reset(runID string) {
	t.runID = runID
	t.text = ""
	t.thinking = ""
	t.tools = map[string]bool{}
}

// trackLocked folds a delivered frame into the tracking state.
func (h *Host) trackLocked(ev agenthost.Event) {
	switch e := ev.(type) {
	case agenthost.RunStarted:
		h.pt.reset(e.RunID)
		h.markLiveRun(e.RunID)
	case agenthost.TextDelta:
		h.pt.text += e.Delta
	case agenthost.ThinkingDelta:
		h.pt.thinking = e.Text
	case agenthost.ToolStart:
		if h.pt.tools == nil {
			h.pt.tools = map[string]bool{}
		}
		h.pt.tools[e.ID] = true
	case agenthost.ToolEnd:
		if h.pt.tools == nil {
			h.pt.tools = map[string]bool{}
		}
		h.pt.tools[e.ID] = true
	case agenthost.TurnEnd:
		// The message is committed to history; the next delta opens a new one.
		h.pt.text = ""
		h.pt.thinking = ""
	case agenthost.Done:
		h.pt.reset("")
		h.clearLiveRun()
	}
}

// synthesizePartial turns the host's description of the unfinished turn into the
// frames the front-end understands: a RunStarted for the live run, the text and
// thinking the transcript does not hold yet, and the live tool cards.
//
// It is the incremental-rebuild path: the front-end keeps the transcript it
// already built, so the partial is authoritative and cumulative and only the
// unseen part of it is emitted — the text is diffed against what the front-end
// was already given, and a tool whose card already exists is not announced
// twice. A full rebuild does not use it: the whole state travels as one
// RebuildSnapshot (publishRebuildLocked), which cannot race the partial frames
// against the transcript reset.
//
// The in-flight user prompt travels on RunStarted (Prompt/Content). agenthost has
// no client-side "user message" frame — a local TUI echoes the prompt itself on
// submit — so a front-end that wants the echo during a rebuild has to render it
// from that field. Emitting it as a Notice would have put a synthetic "note:"
// line in the transcript, which reads worse than an un-echoed prompt.
func (h *Host) synthesizePartial(p *hostapi.WirePartial) {
	h.seqMu.Lock()
	defer h.seqMu.Unlock()
	h.synthesizePartialLocked(p)
}

// synthesizePartialLocked is synthesizePartial with seqMu already held. The
// incremental rebuild calls it inside its commit critical section, after the
// session-generation check, so a superseded rebuild never touches the tracking
// state or emits a partial frame for the session it was started for. The caller
// holds seqMu.
func (h *Host) synthesizePartialLocked(p *hostapi.WirePartial) {
	if p == nil || (p.RunID == "" && p.Text == "" && p.Thinking == "" && len(p.Tools) == 0 && p.UserPrompt == "") {
		return
	}
	if h.stopped() {
		return
	}
	if p.RunID != "" {
		// The partial describes a turn the host has not finished: that run is
		// live again for connection-loss reporting even when it is one this
		// adapter already tracks (a rebuild can follow a reported loss).
		h.markLiveRun(p.RunID)
	}
	if p.RunID != "" && p.RunID != h.pt.runID {
		// A run this adapter holds no tracking for: the partial is its only
		// description, so start from an empty record.
		h.pt.reset(p.RunID)
		content, cerr := hostwire.ToAgentContentList(p.Content)
		if cerr != nil {
			content = nil
		}
		h.enqueue(agenthost.RunStarted{RunID: p.RunID, Prompt: p.UserPrompt, Content: content})
	}
	if delta := unseenText(h.pt.text, p.Text); delta != "" {
		h.pt.text += delta
		h.enqueue(agenthost.TextDelta{RunID: p.RunID, Delta: delta})
	}
	if p.Thinking != "" && p.Thinking != h.pt.thinking {
		h.pt.thinking = p.Thinking
		h.enqueue(agenthost.ThinkingDelta{RunID: p.RunID, Text: p.Thinking})
	}
	for _, tool := range p.Tools {
		if tool.ID == "" {
			continue
		}
		if h.pt.tools == nil {
			h.pt.tools = map[string]bool{}
		}
		known := h.pt.tools[tool.ID]
		if !known {
			var input map[string]any
			if len(tool.Input) > 0 {
				_ = json.Unmarshal(tool.Input, &input)
			}
			h.enqueue(agenthost.ToolStart{RunID: p.RunID, ID: tool.ID, Name: tool.Name, Input: input, RawArgs: tool.RawArgs})
			h.pt.tools[tool.ID] = true
		}
		switch tool.Status {
		case "done", "error":
			// Only a finished call gets its closing frame; a running one stays open
			// and the live tool.end closes it.
			if !known || tool.ResultPreview != "" {
				h.enqueue(agenthost.ToolEnd{
					RunID:  p.RunID,
					ID:     tool.ID,
					OK:     tool.Status != "error",
					Result: tool.ResultPreview,
				})
			}
		}
	}
}

// unseenText returns the part of want that printed does not already carry.
// The normal case is a plain extension; the other cases are defensive (a
// compaction folded the message, or the host restated it out of order) and still
// append exactly what the operator has not seen, never repeating a character.
func unseenText(printed, want string) string {
	if want == "" || want == printed {
		return ""
	}
	if printed == "" {
		return want
	}
	if strings.HasPrefix(want, printed) {
		return want[len(printed):]
	}
	if strings.HasPrefix(printed, want) {
		// The partial shrank: nothing new to print.
		return ""
	}
	// Disjoint restatement: append after the longest overlap.
	max := len(printed)
	if len(want) < max {
		max = len(want)
	}
	for n := max; n > 0; n-- {
		if strings.HasSuffix(printed, want[:n]) {
			return want[n:]
		}
	}
	return want
}

// ---------- control notifications ----------

// onControl handles the unsequenced notifications (§4.4). They are delivered on
// the client's dispatcher goroutine, so nothing here may block.
func (h *Host) onControl(ev hostapi.WireEvent) {
	switch ev.Type {
	case hostapi.EventTypeStateChanged:
		var d hostapi.WireStateChangedData
		if json.Unmarshal(ev.Data, &d) != nil {
			return
		}
		h.onStateChanged(ev.SessionID, d)

	case hostapi.EventTypeResyncRequired:
		var d hostapi.WireResyncRequiredData
		_ = json.Unmarshal(ev.Data, &d)
		h.onResyncRequired(d)

	case hostapi.EventTypeStreamReady:
		var d hostapi.WireStreamReadyData
		if json.Unmarshal(ev.Data, &d) != nil {
			return
		}
		h.onStreamReady(d)

	case hostapi.EventTypeToolView:
		var d hostapi.WireToolViewData
		if json.Unmarshal(ev.Data, &d) == nil {
			h.onToolView(d)
		}

	case hostapi.EventTypeToolClosed:
		var d hostapi.WireToolClosedData
		if json.Unmarshal(ev.Data, &d) == nil {
			h.onToolClosed(d)
		}

	case hostapi.EventTypeServerShutdown:
		var d hostapi.WireServerShutdownData
		if json.Unmarshal(ev.Data, &d) == nil {
			text := "host is shutting down"
			if d.Reason != "" {
				text += " (" + d.Reason + ")"
			}
			h.enqueue(agenthost.Notice{Text: text})
		}
	}
}

// onStateChanged installs a pushed state, or fetches it when the payload was too
// large to inline. An older rev is dropped (§4.4).
//
// The notification is scoped to the session named by the framing event
// (sessionID): a connection can observe more than one session, so a
// state.changed produced for the session a /new or /resume just left must not
// replace the attached session's cache. Snapshot revisions are counted per
// session, so the rev filter alone cannot tell the two apart. The session
// check and the inline apply share one seqMu hold (seqMu → mu), so a switch
// cannot interleave between them.
func (h *Host) onStateChanged(sessionID string, d hostapi.WireStateChangedData) {
	if d.State != nil {
		h.seqMu.Lock()
		if sessionID == "" || h.currentSessionID() == sessionID {
			h.applyState(*d.State, false)
		}
		h.seqMu.Unlock()
		return
	}
	// Fetch branch: the check mirrors the inline branch above and refreshState
	// no-ops when no session is attached yet (an empty current id matches the
	// inline rule: nothing is attributed to this adapter, so nothing is applied).
	if sessionID != "" && h.currentSessionID() != sessionID {
		return
	}
	h.mu.Lock()
	stale := h.haveState && d.Rev <= h.stateRev
	h.mu.Unlock()
	if stale {
		return
	}
	go h.refreshState()
}

// onStreamReady checks the position the stream opened at. stream.ready is the
// first frame of every SSE connection, including the automatic reconnects, so it
// is the earliest place a lost gap becomes visible.
func (h *Host) onStreamReady(d hostapi.WireStreamReadyData) {
	h.seqMu.Lock()
	owner := h.gateOwnerLocked()
	epoch, last := h.epoch, h.lastSeq
	h.seqMu.Unlock()
	if owner == gateOwnerAttach || owner == gateOwnerRebuild {
		// The attach or rebuild in flight settles the cursor itself. A dead gate
		// (the resync loop gave up) is not an owner: a stream that announces a
		// gap, a truncation or a new epoch revives a fresh loop below.
		return
	}
	reason := ""
	switch {
	case d.EventsTruncated:
		// The host refused the resume position: reconnect would repeat the
		// refusal, so rebuild from history.
		reason = hostapi.ResyncOverflow
	case epoch != "" && d.Epoch != "" && d.Epoch != epoch:
		reason = hostapi.ResyncEpochMismatch
	case d.FromSeq > last+1:
		// The stream starts past the cursor: the frames in between are gone.
		reason = hostapi.ResyncSequenceGap
	}
	if reason != "" {
		h.startResync(reason)
	}
}

// selfResyncWindow is how long after one of this adapter's own session
// attaches a `replaced` or `detached` notice is attributed to that attach.
//
// The host announces the replacement of a subscription synchronously inside the
// resume that replaced it, so the notice can land just after the rebuild it
// caused has already reopened the gate. Without this window every own resume
// would trigger one more rebuild, and a rebuild that reopens the gate fast
// enough would trigger the next one — a resync that feeds itself. attach.go
// ignores `replaced` unconditionally (§4.4); a bounded window keeps that
// behaviour for our own doing. The trade-off is that a real takeover inside
// the window is not resynchronised automatically: the worst case is that it
// surfaces as ERR_FORBIDDEN on the next session-addressed write or re-attach.
// hello/renew only refreshes the lease and never re-checks session ownership,
// so it will not report ERR_FORBIDDEN here, and there is no silent data loss.
const selfResyncWindow = 2 * time.Second

// onResyncRequired reacts to the host's resync.required (§4.4).
func (h *Host) onResyncRequired(d hostapi.WireResyncRequiredData) {
	h.seqMu.Lock()
	owner := h.gateOwnerLocked()
	own := d.Reason == hostapi.ResyncReplaced || d.Reason == hostapi.ResyncDetached
	if own && !h.selfAttachAt.IsZero() && time.Since(h.selfAttachAt) < selfResyncWindow {
		h.seqMu.Unlock()
		return
	}
	h.seqMu.Unlock()
	if owner == gateOwnerAttach || owner == gateOwnerRebuild {
		// An attach or rebuild in flight owns the gate and settles the cursor
		// itself; a dead gate is not an owner, so a resync.required revives a
		// fresh loop through startResync.
		return
	}
	reason := d.Reason
	if reason == "" {
		reason = "resync-required"
	}
	h.startResync(reason)
}

// noteOwnResume records that this adapter issued a session.create / session.resume
// itself, so the `replaced` notice that answers it is not mistaken for a
// takeover (see selfResyncWindow).
func (h *Host) noteOwnResume() {
	h.seqMu.Lock()
	h.selfAttachAt = time.Now()
	h.seqMu.Unlock()
}

// ---------- the rebuild ----------

// overflowResync marks the local stream untrusted — the adapter's own queue
// dropped a frame — and starts a rebuild that must re-derive state from
// authoritative history: the cursor already advanced past the dropped frame, so
// an incremental replay from that cursor cannot recover it.
func (h *Host) overflowResync() {
	h.seqMu.Lock()
	h.markForceHistoryLocked()
	h.seqMu.Unlock()
	h.startResync(hostapi.ResyncOverflow)
}

// startResync asks for a rebuild. It never blocks: the rebuild happens on its
// own goroutine, or behind the one already running. The gate is closed before it
// returns, so no live frame can slip past the reconciliation.
//
// The decision is made under seqMu and separates the gate owners explicitly
// (gateOwnerLocked — a closed gate alone is not enough to tell an attach from a
// rebuild from a gate the loop gave up on):
//
//   - A rebuild is in flight (rebuilding: the resync loop's round or a direct
//     lease-recovery rebuild, or resyncBusy for a loop between rounds): the
//     rebuild already owns the gate, so the request is queued as exactly one
//     more round (queueResyncLocked). A running resync loop consumes it when its
//     current round returns; a direct rebuild has no loop of its own and its
//     epilogue promotes the queued request to a fresh loop (finishRebuild /
//     abortRebuild). If the loop is finishing its final failure concurrently, its
//     cleanup sees the numbered request (resyncReqGen moved) and promotes it
//     instead of dropping it.
//   - An attach or session switch is reconciling the stream (gateOwnerAttach):
//     nothing is spawned here. The request is deferred and applyAttach schedules
//     it once it has replayed the frames buffered during the attach and reopened
//     the gate.
//   - The gate is dead (gateOwnerDead: the resync loop gave up): a new trigger
//     revives a fresh loop with a fresh failure budget. The gate stays closed
//     throughout (beginLoopLocked takes over in the same seqMu hold).
//   - Otherwise (gateOwnerNone): close the gate, take the loop and run it in
//     the background.
func (h *Host) startResync(reason string) {
	if h.stopped() {
		return
	}
	h.seqMu.Lock()
	if h.stopped() {
		h.seqMu.Unlock()
		return
	}
	if h.rebuilding || h.resyncBusy {
		// One rebuild at a time; this request folds into the next round.
		h.gate = true
		h.queueResyncLocked()
		h.seqMu.Unlock()
		return
	}
	switch h.gateOwnerLocked() {
	case gateOwnerAttach:
		// Closed by an attach or session switch, which settles the cursor itself
		// and schedules this deferred request when it opens the gate.
		h.queueResyncLocked()
		h.seqMu.Unlock()
		return
	case gateOwnerDead:
		// The previous loop spent its budget: this is a new trigger, so it gets a
		// fresh loop (and a fresh failure budget) instead of being recorded for a
		// loop that no longer exists.
		token := h.beginLoopLocked()
		h.seqMu.Unlock()
		h.launchResyncLoop(reason, token)
		return
	}
	token := h.beginLoopLocked()
	h.seqMu.Unlock()
	h.launchResyncLoop(reason, token)
}

// beginLoopLocked marks the start of a fresh resync loop: it takes ownership of
// the closed gate in the same seqMu hold that marks the loop busy, so a promoted,
// revived or freshly started round has no open-gate window in which a live frame
// could be delivered before the loop's first round closes it. It clears the
// dead-gate marker and the queued-round flag, and bumps loopGen so the new loop
// carries an ownership token distinct from any superseded one. The caller holds
// seqMu and launches the loop with the returned token after unlocking.
func (h *Host) beginLoopLocked() uint64 {
	h.resyncBusy = true
	h.resyncAgain = false
	h.gate = true
	h.gateDead = false
	h.loopGen++
	return h.loopGen
}

// launchResyncLoop starts the background rebuild loop with its ownership token.
// The caller has already taken the loop under seqMu (beginLoopLocked) and checked
// that the adapter is not stopped. bgWG tracks the goroutine so Close waits for
// it.
func (h *Host) launchResyncLoop(reason string, token uint64) {
	h.bgWG.Add(1)
	go func() {
		defer h.bgWG.Done()
		h.rebuildLoop(reason, token)
	}()
}

// rebuildLoop runs rebuilds until no further request is pending. A rebuild that
// keeps failing is retried a bounded number of times; after that the gate stays
// closed and the front-end is told, because delivering frames with a hole in
// them would be worse than a stalled stream.
//
// Failure retries and queued rounds are counted separately. The three-attempt
// budget belongs to a rebuild that errors out (with backoff), while a round that
// succeeded and merely has another request queued behind it (resyncAgain — a
// gap, a stream that died, or a pending-buffer overflow that raised forceHistory
// while this round ran) runs immediately, without backoff, and does not spend
// the budget: a queued request can never be dropped because the attempt before
// it failed first and then succeeded.
//
// token is the loop's ownership token. A session switch orphans the loop by
// bumping loopGen (switchTo), and a round superseded by it returns
// errRebuildSuperseded: this loop then exits without touching resyncBusy,
// resyncAgain, the gate or the failure budget, and without reporting a failure
// for a session that is gone.
func (h *Host) rebuildLoop(reason string, token uint64) {
	const maxFailures = 3
	failures := 0
	for {
		if failures > 0 {
			// Back off before retrying a failure; a queued round behind a
			// successful rebuild starts straight away.
			select {
			case <-h.stop:
				h.stopResyncLoop(token)
				return
			case <-time.After(time.Duration(failures) * 500 * time.Millisecond):
			}
		}
		// Capture the request numbering at the start of the round: a request
		// raised after this point is newer than everything this round (and the
		// failures behind it) covers.
		h.seqMu.Lock()
		if h.loopGen != token || h.stopped() {
			// A session switch orphaned this loop, or the adapter is stopping.
			h.seqMu.Unlock()
			return
		}
		roundReqGen := h.resyncReqGen
		h.seqMu.Unlock()

		err := h.rebuildInLoop(token)
		if errors.Is(err, errRebuildSuperseded) {
			// A switch (or an attach that took the gate) superseded this round:
			// the new owner owns every flag, so exit without bookkeeping and
			// without a misleading failure notice.
			return
		}
		if err != nil {
			failures++
			if failures < maxFailures {
				// The gate stays closed for the retry (abortRebuild keeps it so
				// for a loop-driven rebuild) and the drop request stays raised.
				continue
			}
			h.failResyncLoop(token, roundReqGen, reason, err)
			return
		}
		failures = 0

		h.seqMu.Lock()
		if h.loopGen != token {
			// Superseded after the commit: switchTo already cleared the loop
			// bookkeeping and owns it now.
			h.seqMu.Unlock()
			return
		}
		again := h.resyncAgain
		h.resyncAgain = false
		if !again {
			h.resyncBusy = false
		}
		h.seqMu.Unlock()
		if !again {
			return
		}
		reason = "queued"
	}
}

// stopResyncLoop clears the loop's bookkeeping when the adapter stops while the
// loop is waiting to retry. It clears nothing if a session switch already
// orphaned this loop (loopGen moved), so it cannot wipe a newer loop's flags.
// Nothing can be delivered any more, so the gate and the buffer are left as they
// are.
func (h *Host) stopResyncLoop(token uint64) {
	h.seqMu.Lock()
	if h.loopGen == token {
		h.resyncBusy = false
		h.resyncAgain = false
	}
	h.seqMu.Unlock()
}

// failResyncLoop handles the loop's final round failure (its three-attempt budget
// is spent). The caller holds no lock.
//
// Ownership: if a session switch orphaned the loop (loopGen moved), this returns
// silently: the switch's attach owns the gate and flags, and a failure of the
// session it left must not be reported. Otherwise the loop gives up its
// bookkeeping:
//
//   - A request recorded after this round began (resyncReqGen moved — typically
//     an overflow or resync.required raised while a concurrent direct rebuild ran
//     and this loop was still nominally busy) is NOT discarded: it is promoted to
//     a fresh loop with a fresh failure budget (beginLoopLocked closes the gate
//     atomically). Without this the queued forced-history round was lost and the
//     dropped frame could never be recovered.
//   - A request that predates this round was already covered by the failed
//     attempts, so it is cleared with the loop.
//   - With nothing else going on: resyncBusy=false, rebuilding=false, the gate
//     stays closed and is marked dead (gateOwnerDead) so the next trigger can
//     revive a loop, forceHistory stays raised, and exactly one "could not
//     resynchronize" notice is enqueued.
func (h *Host) failResyncLoop(token, roundReqGen uint64, reason string, cause error) {
	h.seqMu.Lock()
	if h.loopGen != token {
		// A session switch orphaned this loop: the attach owns everything now.
		h.seqMu.Unlock()
		return
	}
	h.resyncBusy = false
	if h.resyncReqGen == roundReqGen {
		// Nothing new arrived since this round began: whatever is queued is this
		// loop's own and its budget is spent.
		h.resyncAgain = false
	}
	next, promote := h.maybePromoteLocked()
	if !promote {
		h.gate = true
		h.gateDead = true
		// Enqueue while still holding seqMu: switchTo bumps loopGen under the
		// same lock, so a switch either lands before the ownership check above
		// (this loop returns silently) or after the notice is queued — an
		// orphaned loop's failure line can never leak into the new session.
		h.enqueue(agenthost.Notice{Text: "could not resynchronize with the host (" + reason + "): " + cause.Error()})
	}
	h.seqMu.Unlock()
	if promote {
		h.launchResyncLoop("queued", next)
	}
}

// errRebuildSuperseded reports that a rebuild did not run or did not commit
// because the session it was started for was replaced by a switch (or an attach
// owns the gate). It is not a failure: the caller must not report it, and a
// resync loop exits on it without touching the new owner's bookkeeping.
var errRebuildSuperseded = errors.New("hostremote: rebuild superseded by a session switch")

// rebuild reconciles the stream with the host: an incremental resume replays the
// events after the cursor, and a session whose sequence or epoch moved under us
// is rebuilt from the authoritative history instead.
//
// A rebuild owns the delivery gate itself. It closes the gate under seqMu right
// after acquiring rebuildMu and before any network call, so it makes no
// difference which path started it: every live frame the new subscription
// delivers while the resume, the history pages or the command catalog are in
// flight is buffered in pending instead of being delivered. That is what keeps
// the commit safe: the authoritative snapshot (and its RebuildReady fence) can
// never land behind live frames that the commit would then roll the cursor back
// below. On success the commit, the snapshot/fence, the cache writes and opening
// the gate share one seqMu critical section, and the buffered frames are then
// replayed against the settled cursor through the normal ordering rules
// (onSequenced while rebuilding is still true so a gap queues another round
// rather than racing this one). On failure the deferred cleanup restores the
// previous gate state: a loop-driven round keeps the gate closed for the loop's
// retry, a direct rebuild restores the open gate and replays what it buffered
// (abortRebuild).
//
// Session generation: the rebuild captures sessionGen and the session id when it
// takes the gate and re-checks both (sessionSuperseded, under seqMu) before
// installing its subscription, before writing the cache, cursor or snapshot, and
// before replaying its buffer. A switch bumps sessionGen, so a rebuild it
// superseded returns errRebuildSuperseded and leaves the new session's gate,
// cursor, cache, buffer and queued requests untouched: no old snapshot/fence, no
// cursor rollback. A direct rebuild that starts while an attach owns the gate
// does not run at all (the attach establishes the session itself); a loop round
// whose loopGen token was superseded does the same.
//
// A rebuild triggered by resync.required(lease_released) runs precisely when the
// host has already released this lease, so the resume answers ERR_LEASE_EXPIRED
// (1018): the rebuild then re-hellos for a fresh lease and sends the very same
// resume once more (§4.6), which is what makes the lease release heal itself
// instead of failing three times and reporting "could not resynchronize".
//
// It is serialized on rebuildMu: the background resync loop and a foreground
// lease recovery (lease.go) may both want one, and two interleaved rebuilds
// would fight over the delivery gate and replace each other's subscription. The
// lock order is leaseMu → switchMu → rebuildMu → seqMu; a rebuild is the only
// place that holds rebuildMu and seqMu at once and it never takes leaseMu or
// switchMu.
func (h *Host) rebuild() error {
	return h.rebuildWith(false, 0)
}

// rebuildInLoop is rebuild for the background resync loop: a failed round leaves
// the gate closed for the retry, and after the loop's last attempt leaves it
// closed on purpose while rebuildLoop tells the front-end. token is the loop's
// ownership token; a round whose token no longer matches the live loop returns
// errRebuildSuperseded without touching anything.
func (h *Host) rebuildInLoop(token uint64) error {
	return h.rebuildWith(true, token)
}

// rebuildWith is the shared body of rebuild and rebuildInLoop. loopDriven
// decides only what a failed round does to the gate (abortRebuild) and that the
// round must still belong to the live resync loop: on success both paths behave
// identically.
func (h *Host) rebuildWith(loopDriven bool, loopToken uint64) error {
	h.rebuildMu.Lock()
	defer h.rebuildMu.Unlock()

	// Take the gate before the first network call. A rebuild that returned early
	// because the adapter is stopping, because its loop was superseded, or
	// because an attach owns the gate must not close the gate it never used.
	h.seqMu.Lock()
	if h.stopped() {
		// Closing: there is nothing to reconcile and no subscription to open.
		h.seqMu.Unlock()
		return nil
	}
	if loopDriven && h.loopGen != loopToken {
		// A session switch orphaned this loop; the switch owns the gate, the
		// cursor and every flag now.
		h.seqMu.Unlock()
		return errRebuildSuperseded
	}
	if !loopDriven && !h.rebuilding && h.gateOwnerLocked() == gateOwnerAttach {
		// An attach or session switch owns the closed gate and establishes the
		// session itself under the current lease; a foreground rebuild has
		// nothing to reconcile. (A loop round never lands here: it owns the gate
		// through resyncBusy or was orphaned above.)
		h.seqMu.Unlock()
		return errRebuildSuperseded
	}
	gen := h.sessionGen
	sid := h.currentSessionID()
	prevGate, prevDead := h.gate, h.gateDead
	h.gate = true
	h.gateDead = false
	h.rebuilding = true
	h.seqMu.Unlock()

	// A round that does not reach its commit (an error, a superseding switch, or
	// an adapter that closed while it ran) leaves the gate to abortRebuild.
	// repair stays false for the empty-session early return: there is no stream
	// to repair in that case.
	committed := false
	repair := false
	defer func() {
		if !committed {
			h.abortRebuild(loopDriven, gen, sid, prevGate, prevDead, repair)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), resyncTimeout)
	defer cancel()

	if sid == "" {
		return errors.New("no session to resync")
	}
	repair = true
	wasObserver := h.ReadOnly()
	// Authoritative history is what a dropped frame needs; an observer without
	// the history capability cannot be handed it, so it keeps the incremental
	// path rather than replaying the ring on a transcript it never reset.
	canHistory := !wasObserver || h.client.HasCapability(hostapi.CapHistory)

	h.seqMu.Lock()
	epoch, last := h.epoch, h.lastSeq
	// Capture the drop request without consuming it: forceHistory is cleared only
	// when the authoritative history it asks for is actually committed (below).
	// Every error return between here and that commit — resume, lease retry,
	// subscribe, history paging — must leave the flag raised so the retry in
	// rebuildLoop asks for history again instead of falling back on an
	// incremental replay from a cursor that already moved past the dropped frame.
	// An observer without the history capability can never request history, so it
	// leaves the flag raised rather than consuming it on a rebuild that never
	// asked for it (it keeps taking the incremental path either way).
	forceHistory := h.forceHistory && canHistory
	forceGen := h.forceHistoryGen
	h.seqMu.Unlock()

	after := last
	includeHistory := false
	subscribe := true
	// An observer cannot claim ownership, so resuming in auto mode — which tries
	// to claim an ownerless session — would be refused with ERR_FORBIDDEN on the
	// very session it is watching (§6.1). Re-observe through the mode that never
	// changes the owner instead.
	mode := hostapi.ResumeModeAuto
	if wasObserver {
		mode = hostapi.ResumeModeObserver
	}
	res, renewed, err := h.resumeWithLeaseRetry(ctx, sid, hostapi.WireSessionResumeParams{
		Mode:           mode,
		AfterSeq:       &after,
		IncludeHistory: &includeHistory,
		Subscribe:      &subscribe,
	})
	if err != nil {
		return err
	}
	if h.sessionSupersededLocked(gen, sid) {
		return errRebuildSuperseded
	}

	// A rebuild from history is required when the old cursor is void (the host
	// restarted the sequence), the ring no longer holds what we missed, or a
	// frame was dropped after the cursor had already advanced past it.
	if forceHistory || (epoch != "" && res.Epoch != "" && res.Epoch != epoch) || res.EventsTruncated {
		zero := uint64(0)
		// An owner may always ask for history. An observer only with the history
		// capability (§4.2/§4.3): asking without one is refused, and the resync
		// then stays on the replay path and reports what it could not recover.
		includeHistory = !h.ReadOnly() || h.client.HasCapability(hostapi.CapHistory)
		var renewedAgain bool
		res, renewedAgain, err = h.resumeWithLeaseRetry(ctx, sid, hostapi.WireSessionResumeParams{
			Mode:           mode,
			AfterSeq:       &zero,
			IncludeHistory: &includeHistory,
			Subscribe:      &subscribe,
		})
		renewed = renewed || renewedAgain
		if err != nil {
			return err
		}
		if h.sessionSupersededLocked(gen, sid) {
			return errRebuildSuperseded
		}
	}

	if h.stopped() {
		// Closed while the resume was in flight: abortRebuild leaves the gate and
		// the buffer alone (nothing can be delivered any more).
		return nil
	}
	// The subscription is installed under the same seqMu hold that re-checks the
	// session generation, so a switch cannot interleave between the check and the
	// install and leave a stale rebuild's stream replacing the new session's.
	if err := h.subscribeForSession(ctx, res.SubscriptionID, sid, "", gen); err != nil {
		return err
	}

	var (
		history  agentcore.MessageList
		complete bool
	)
	if res.History != nil {
		history, complete, err = h.drainHistory(ctx, sid, res)
		if err != nil {
			return err
		}
	}
	var cmds []agenthost.CommandInfo
	haveCmds := false
	if c, cerr := h.fetchCommands(ctx, sid); cerr == nil {
		cmds, haveCmds = c, true
	}

	// Commit. One seqMu critical section re-checks the session generation,
	// rewrites the cache, installs the cursor (and the authoritative snapshot /
	// its RebuildReady fence, or the incremental replay and the partial), and
	// opens the gate, so a switch can never land between any two of those steps.
	// If a switch did run while this rebuild was in flight, the generation (and
	// the session id) moved and the rebuild returns errRebuildSuperseded without
	// writing anything: the new session's gate, cursor, cache, buffer and queued
	// requests stay exactly as the attach installed them.
	//
	// The reply's authoritative part is applied while the gate is still closed,
	// so a live frame can never overtake it: this rebuild closed the gate before
	// its first network call, so the buffer (pending) holds everything the new
	// subscription delivered in the meantime. A reply that carried history is
	// authoritative and its (always empty) replay is not applied on top of it;
	// an incremental reply delivers its replay tail from the old cursor.
	full := false
	var pending []hostapi.WireEvent
	h.seqMu.Lock()
	if h.sessionSuperseded(gen, sid) {
		h.seqMu.Unlock()
		return errRebuildSuperseded
	}
	if h.stopped() {
		h.seqMu.Unlock()
		return nil
	}
	// The cache is rewritten before the gate opens so a projection read right
	// after the rebuild cannot see the previous state.
	h.applyState(res.State, false)
	if res.Role != "" {
		h.mu.Lock()
		h.role = res.Role
		h.mu.Unlock()
	}
	if haveCmds {
		h.mu.Lock()
		h.commands = cmds
		h.mu.Unlock()
	}
	if res.History != nil {
		h.mu.Lock()
		h.history = history
		h.historyComplete = complete
		h.mu.Unlock()
	}
	prevEpoch := h.epoch
	h.epoch = res.Epoch
	if res.History != nil {
		h.lastSeq = res.ReplayTo
		// The authoritative history is here and about to be published: this
		// rebuild has now consumed the drop that asked for it — but only if no
		// further drop was recorded while it ran. A drop in the meantime bumped
		// forceHistoryGen (markForceHistoryLocked) and queued the next round
		// (resyncAgain, set by bufferLocked or by startResync), so the clear is
		// skipped and the flag stays raised: the frame the adapter lost after
		// this history snapshot was taken is not covered by it, and the queued
		// round asks for history again instead of trusting an incremental replay
		// past it.
		h.consumeForceHistoryLocked(forceGen)
		// The authoritative snapshot replaces the whole transcript on the
		// front-end (Host.Rebuilds), so the unfinished turn travels in the
		// snapshot itself and the partial is not synthesized as frames on top
		// of it. publishRebuildLocked also places the RebuildReady frame that
		// orders the reset within the event stream.
		h.publishRebuildLocked(history, res.Partial)
		full = true
	} else if res.Epoch != "" && prevEpoch != "" && res.Epoch != prevEpoch {
		// The sequence restarted: the old cursor is void.
		h.lastSeq = res.ReplayTo
	} else {
		h.applyReplayLocked(res.Replay)
		if res.ReplayTo > h.lastSeq {
			h.lastSeq = res.ReplayTo
		}
	}
	if !full {
		// An incremental rebuild keeps the transcript the front-end already
		// built: the partial only repairs the unfinished turn, so emitting the
		// unseen frames after the replay cannot duplicate what is on screen. It
		// runs inside the same checked critical section so a superseded rebuild
		// never touches the tracking state or emits a partial frame.
		h.synthesizePartialLocked(res.Partial)
	}
	// Commit is done: take the buffer and open the gate in the same critical
	// section, so no live frame can slip between the two and a switch cannot
	// land in between and leave the gate open under an attach.
	committed = true
	pending = h.pending
	h.pending = nil
	h.gate = false
	h.gateDead = false
	h.seqMu.Unlock()

	// The replay below runs with rebuilding still true, so a frame that turns out
	// to be a gap or an epoch mismatch queues one more round (startResync)
	// instead of racing this one. A live frame arriving after the gate opened
	// while buffered frames are still being replayed is past the cursor, so it
	// buffers itself as a gap rather than overtaking them; a duplicate of a
	// buffered frame is dropped. Each iteration re-checks the session generation:
	// if a switch took over mid-replay, the remaining buffered frames belong to
	// the session being left and are dropped with it.
	for _, ev := range pending {
		if h.sessionSupersededLocked(gen, sid) {
			break
		}
		h.onSequenced(ev)
	}
	// Clear the in-flight marker before returning; a request queued while this
	// rebuild ran is promoted to a fresh loop when this one was direct (a loop's
	// own loop reads resyncAgain itself). finishRebuild reports false when a
	// switch took over after the commit: then nothing else is recorded either.
	if !h.finishRebuild(gen, sid, "queued") {
		return nil
	}
	// The rebuild is the attachment: the lease it ran under is the one a later
	// Forbidden must be compared against (lease.go).
	h.recordLease()
	if renewed && !h.halted() {
		// Tell the operator rather than swallowing the loss (TC-TUI-016). The
		// notice is guarded by the session generation: a switch that landed
		// after finishRebuild bumped sessionGen and must not see the old
		// session's renewal line.
		h.enqueueForSession(gen, sid, leaseRenewedNotice(sid, wasObserver, h.ReadOnly()))
	}
	return nil
}

// sessionSupersededLocked is sessionSuperseded under seqMu. It is the guard a
// rebuild checks before touching shared session state.
func (h *Host) sessionSupersededLocked(gen uint64, sid string) bool {
	h.seqMu.Lock()
	defer h.seqMu.Unlock()
	return h.sessionSuperseded(gen, sid)
}

// finishRebuild clears the in-flight marker after a successful rebuild and, when
// no resync loop owns the follow-up, promotes a request queued while the rebuild
// ran (startResync, or a pending-buffer overflow that queued a round) to a new
// loop. A loop-driven rebuild leaves resyncAgain for its own loop to consume.
//
// It re-checks the session generation: a switch that landed between the commit
// and this call owns rebuilding, the gate and the flags now, so this rebuild
// clears nothing and promotes nothing. It returns false in that case.
func (h *Host) finishRebuild(gen uint64, sid string, reason string) bool {
	h.seqMu.Lock()
	if h.sessionSuperseded(gen, sid) {
		// The switch already cleared rebuilding and owns the flags; clearing the
		// marker again is harmless (rebuildMu is still held, so no other rebuild
		// can own it), but nothing may be promoted or cleared here.
		h.rebuilding = false
		h.seqMu.Unlock()
		return false
	}
	h.rebuilding = false
	token, promote := h.maybePromoteLocked()
	h.seqMu.Unlock()
	if promote {
		h.launchResyncLoop(reason, token)
	}
	return true
}

// enqueueForSession puts ev on the outbound queue only when the session this
// rebuild (or lease recovery) started for is still current under seqMu. A switch
// that landed after the commit bumps sessionGen under the same lock, so a notice
// about the session being left (a lease renewal, say) is never delivered into
// the new session's stream.
func (h *Host) enqueueForSession(gen uint64, sid string, ev agenthost.Event) {
	h.seqMu.Lock()
	if !h.sessionSuperseded(gen, sid) {
		h.enqueue(ev)
	}
	h.seqMu.Unlock()
}

// maybePromoteLocked turns a queued resync request (resyncAgain) into a fresh
// resync loop when no loop is running and the adapter is alive. It reports the
// new loop's ownership token and whether the caller must start it; the caller
// holds seqMu and has just cleared rebuilding. beginLoopLocked closes the gate
// in the same seqMu hold that marks the loop busy, so no live frame is delivered
// between the promotion and the new loop's first round.
func (h *Host) maybePromoteLocked() (uint64, bool) {
	if h.stopped() || h.resyncBusy || !h.resyncAgain {
		return 0, false
	}
	return h.beginLoopLocked(), true
}

// abortRebuild settles the gate for a rebuild that did not commit (an error, a
// superseding session switch, or an adapter that closed while it ran). It is the
// failure half of rebuild:
//
//   - A superseded rebuild (the session generation or the session id moved, or
//     the adapter is stopping) touches nothing the switch owns: no gate change,
//     no buffer drain or replay, no promotion. It only clears its own in-flight
//     marker (the switch already cleared it, and rebuildMu still excludes any
//     other rebuild).
//   - A loop-driven round (rebuildInLoop) leaves the gate closed and the
//     buffered frames pending: the loop owns the retry, and after its final
//     failure the gate intentionally stays closed (and is marked dead) while the
//     front-end is told.
//   - A direct rebuild (prevGate false: a lease recovery called rebuild() on an
//     open stream) has no retry loop of its own, so restoring the gate and
//     replaying what was buffered keeps the stream from stalling. The replay
//     goes through the normal ordering rules, so a frame that no longer fits
//     the cursor starts a real resync instead of being dropped; and a request
//     raised while the rebuild ran (resyncAgain) or — when the round got as far
//     as talking to a session (repair) — a drop that still needs authoritative
//     history (forceHistory on a restored open gate) is promoted to a fresh
//     loop (which closes the gate atomically with taking it). A direct rebuild
//     that found the gate already closed (prevGate true) leaves it closed and,
//     if it was dead before, dead again, for whoever owns it.
//   - A closed adapter leaves the gate alone and drops the buffer.
func (h *Host) abortRebuild(loopDriven bool, gen uint64, sid string, prevGate, prevDead, repair bool) {
	h.seqMu.Lock()
	if h.stopped() {
		h.pending = nil
		h.rebuilding = false
		h.seqMu.Unlock()
		return
	}
	if h.sessionSuperseded(gen, sid) {
		// A session switch replaced the session while this rebuild ran: the
		// switch and its applyAttach own the gate, the cursor, the buffer and the
		// queued flags. Do not restore the gate, do not replay old-session
		// pending over the new attach, do not promote or clear anything.
		h.rebuilding = false
		h.seqMu.Unlock()
		return
	}
	var replay []hostapi.WireEvent
	restored := false
	if !loopDriven && !prevGate {
		replay = h.pending
		h.pending = nil
		h.gate = false
		h.gateDead = false
		restored = true
	} else if prevDead {
		// A direct rebuild that found the gate dead leaves it dead when it fails.
		h.gateDead = true
	}
	h.seqMu.Unlock()

	// rebuilding stays true across this replay, so a gap detected in it queues a
	// follow-up round instead of starting a loop that would race this cleanup.
	for _, ev := range replay {
		h.onSequenced(ev)
	}

	h.seqMu.Lock()
	h.rebuilding = false
	token, promote := h.maybePromoteLocked()
	if !promote && repair && restored && !h.stopped() && !h.resyncBusy && h.forceHistory {
		// A frame was dropped before or during the failed rebuild and the
		// restored stream still carries the untrusted cursor: hand the repair to
		// the normal coordinator rather than leaving it to chance. beginLoopLocked
		// closes the gate atomically with taking the loop.
		token, promote = h.beginLoopLocked(), true
	}
	h.seqMu.Unlock()
	if promote {
		h.launchResyncLoop("rebuild-failed", token)
	}
}

// publishRebuildLocked hands the front-end the authoritative state of a full
// rebuild. The caller holds seqMu with the delivery gate still closed, so the
// snapshot and the RebuildReady frame that orders it are published in one step:
// the frame lands in the event stream ahead of every post-rebuild frame, and the
// snapshot's Tail becomes what the tracking state believes the front-end holds
// for the unfinished turn (so a later live delta is diffed against it and
// emitted exactly once).
func (h *Host) publishRebuildLocked(history agentcore.MessageList, p *hostapi.WirePartial) {
	h.rebuildGen++
	gen := h.rebuildGen
	h.deliverRebuild(agenthost.RebuildSnapshot{
		Generation: gen,
		History:    history,
		Tail:       h.adoptTailLocked(p),
	})
	// The frame is the ordering fence: the front-end applies the snapshot when
	// it reaches this point in the stream, so no frame delivered before the
	// rebuild can be replayed on top of the reset and no post-rebuild frame can
	// be folded in before it.
	h.enqueue(agenthost.RebuildReady{Generation: gen})
}

// adoptTailLocked turns the host's partial into the snapshot's tail and makes
// the tracking state match it: after the rebuild the front-end holds exactly
// this tail, so the next live delta extends it once instead of being dropped as
// already seen or repeated on top of it. The caller holds seqMu.
func (h *Host) adoptTailLocked(p *hostapi.WirePartial) *agenthost.TurnTail {
	if p == nil || (p.RunID == "" && p.Text == "" && p.Thinking == "" && len(p.Tools) == 0 && p.UserPrompt == "") {
		h.pt.reset("")
		return nil
	}
	tail := &agenthost.TurnTail{
		RunID:    p.RunID,
		Prompt:   p.UserPrompt,
		Text:     p.Text,
		Thinking: p.Thinking,
	}
	h.pt.reset(p.RunID)
	h.pt.text = p.Text
	h.pt.thinking = p.Thinking
	for _, tool := range p.Tools {
		if tool.ID == "" {
			continue
		}
		tt := agenthost.TurnTailTool{
			ID:      tool.ID,
			Name:    tool.Name,
			RawArgs: tool.RawArgs,
			Status:  tool.Status,
			Result:  tool.ResultPreview,
		}
		if len(tool.Input) > 0 {
			var input map[string]any
			if json.Unmarshal(tool.Input, &input) == nil {
				tt.Input = input
			}
		}
		tail.Tools = append(tail.Tools, tt)
		h.pt.tools[tool.ID] = true
	}
	if p.RunID != "" {
		// The partial describes a turn the host has not finished: that run is
		// live again for connection-loss reporting even when it is one this
		// adapter already tracks (a rebuild can follow a reported loss).
		h.markLiveRun(p.RunID)
	}
	return tail
}

// deliverRebuild hands the front-end the authoritative snapshot of a full
// rebuild. The channel holds one entry: a newer rebuild supersedes an
// undelivered one, and the RebuildReady frame that follows carries the newer
// generation, so the front-end applies the newest snapshot at its own frame and
// drops the superseded one.
func (h *Host) deliverRebuild(snap agenthost.RebuildSnapshot) {
	select {
	case h.rebuilds <- snap:
		return
	default:
	}
	select {
	case <-h.rebuilds:
	default:
	}
	select {
	case h.rebuilds <- snap:
	case <-h.stop:
	}
}

// Rebuilds delivers the authoritative snapshot when a full rebuild happened, so
// a front-end can replace its transcript with exactly the state the host holds
// (committed history plus the unfinished turn's tail). The channel is buffered
// with one entry and drops the oldest undelivered snapshot; the front-end
// applies a snapshot when the RebuildReady frame with the same Generation
// arrives on Events(), which is what keeps the two channels from racing the
// repair against live frames.
func (h *Host) Rebuilds() <-chan agenthost.RebuildSnapshot { return h.rebuilds }

// ---------- subscriptions ----------

// subscribe opens the HTTP event stream for a freshly minted subscription id
// and installs it as the adapter's current stream. The socket transport needs
// nothing here: its connection already carries every event it is subscribed to.
// It is the attach path's entry point: the caller owns the session (applyAttach)
// and installs unconditionally.
func (h *Host) subscribe(ctx context.Context, subscriptionID, sessionID, lastEventID string) error {
	return h.subscribeWithGen(ctx, subscriptionID, sessionID, lastEventID, nil)
}

// subscribeForSession is subscribe for a rebuild: the stream is installed only
// if the session generation the rebuild captured is still current. The check and
// the install share one seqMu hold, so a session switch cannot interleave
// between them and leave a stale rebuild's stream replacing the new session's.
// A stale rebuild's freshly opened stream is closed instead and the rebuild gets
// errRebuildSuperseded.
func (h *Host) subscribeForSession(ctx context.Context, subscriptionID, sessionID, lastEventID string, gen uint64) error {
	return h.subscribeWithGen(ctx, subscriptionID, sessionID, lastEventID, &gen)
}

// subscribeWithGen is the shared body of subscribe and subscribeForSession. gen
// is nil for the attach path (install unconditionally once the adapter is alive)
// and non-nil for a rebuild (install only while that generation is current).
func (h *Host) subscribeWithGen(ctx context.Context, subscriptionID, sessionID, lastEventID string, gen *uint64) error {
	if h.client.Transport() != hostclient.TransportHTTP || subscriptionID == "" {
		return nil
	}
	subCtx, cancel := context.WithCancel(context.Background())
	sub, err := h.client.Subscribe(subCtx, hostclient.SubscribeOptions{
		SubscriptionID: subscriptionID,
		SessionID:      sessionID,
		LastEventID:    lastEventID,
		OnResync:       func(d hostapi.WireResyncRequiredData) { h.onResyncRequired(d) },
	})
	if err != nil {
		cancel()
		return err
	}

	// The liveness and generation checks and the install happen in one seqMu
	// critical section (seqMu → subMu), so a switch that bumps sessionGen either
	// runs before it (the rebuild's subscription is discarded) or after it
	// (switchTo's closeSubscription closes the stream installed here). Either
	// way a superseded rebuild can never replace the new session's stream.
	h.seqMu.Lock()
	if h.stopped() {
		// The adapter closed while the stream was opening: closing here is what
		// keeps an orphaned stream goroutine from outliving Close.
		h.seqMu.Unlock()
		_ = sub.Close()
		cancel()
		return nil
	}
	if gen != nil && (*gen != h.sessionGen || h.currentSessionID() != sessionID) {
		h.seqMu.Unlock()
		_ = sub.Close()
		cancel()
		return errRebuildSuperseded
	}
	h.subMu.Lock()
	oldSub, oldCancel := h.sub, h.subCancel
	h.sub, h.subCancel = sub, cancel
	h.subMu.Unlock()
	h.seqMu.Unlock()

	if oldSub != nil {
		_ = oldSub.Close()
		if oldCancel != nil {
			oldCancel()
		}
	}
	go h.watchSubscription(sub)
	return nil
}

// watchSubscription notices a stream that ended for good. A stream that died
// with an error means the client's own reconnect grace is exhausted: the
// subscription is gone, so the adapter has to resume for a fresh one. A clean end
// is either a resync the host already announced or a session the host closed.
func (h *Host) watchSubscription(sub *hostclient.Subscription) {
	select {
	case <-h.stop:
		return
	case <-sub.Done():
	}
	if h.stopped() {
		return
	}
	if sub.Err() == nil {
		return
	}
	select {
	case <-h.stop:
		return
	case <-time.After(250 * time.Millisecond):
	}
	h.startResync("stream-closed")
}

// closeSubscription closes the current stream, if any.
func (h *Host) closeSubscription() {
	h.subMu.Lock()
	sub, cancel := h.sub, h.subCancel
	h.sub, h.subCancel = nil, nil
	h.subMu.Unlock()
	if sub != nil {
		_ = sub.Close()
	}
	if cancel != nil {
		cancel()
	}
}

// uninstallCallbacks removes every handler this adapter installed, so a closed
// adapter can never be called by a still-living client.
func (h *Host) uninstallCallbacks() {
	for _, fn := range h.unsub {
		if fn != nil {
			fn()
		}
	}
	h.unsub = nil
}

// thinkingLevelToWire maps the agent layer's thinking level onto the wire enum
// (§4.9). The two vocabularies are the same strings today; the cast is written
// out so a future divergence fails to compile here instead of on the wire.
func thinkingLevelToWire(l agentcore.ThinkingLevel) hostapi.WireThinkingLevel {
	return hostapi.WireThinkingLevel(l)
}
