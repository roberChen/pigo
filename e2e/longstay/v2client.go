// This file implements the protocol v2 adapter of the soak harness
// (spec-host-standard-interface P5): the shapes the verification logic compares
// against (a settled prompt result, one tool result) and the helpers that
// bridge v2's wire events, history pages and reverse requests into them.
//
// The v1 client returned a blocking prompt result; v2's session.prompt returns
// as soon as the host accepted the prompt and the run's outcome arrives as the
// done event. Everything below exists to keep the harness's checks — stage
// verification, tool-result verification, transcript verification — identical
// in meaning while the completion is reconstructed from the stream.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
	"github.com/roberChen/pigo/internal/hostwire"
)

// maxTranscriptPages bounds the history paging of one resume, so a host that
// never reports the snapshot complete cannot spin the verification loop.
const maxTranscriptPages = 500

// promptResult is the settled outcome of one run, reconstructed from the event
// stream: the last assistant message's text and stop reason (turn.end) plus the
// run's error (done). It carries the same three facts the v1 blocking prompt
// result did, which is what lets handleOutcome stay recognisable.
type promptResult struct {
	Text       string
	StopReason string
	Error      string
}

// toolResult is one completed tool call as the v2 tool.end event reports it.
// The event carries the call id only, so the name is resolved from the
// tool.start that opened the call.
type toolResult struct {
	ID     string
	Name   string
	OK     bool
	Result string
}

// inflightTurn correlates one asynchronous prompt with the stream evidence that
// settles it. The waiter is registered before the prompt is sent (startPrompt
// stores it under s.mu), so a done event that reaches the dispatcher before the
// submit reply returns is not lost.
type inflightTurn struct {
	token string
	// runID is the run that answers this prompt. A prompt submitted with
	// state=started learns it from session.prompt's result; a queued one has no
	// run yet and binds it from the run.started event of its own run. A done or
	// turn.end of another run must not settle or overwrite this prompt.
	runID string
	// submitState is the state session.prompt answered with (started, queued or
	// awaiting_reload), kept for diagnostics and tests.
	submitState string
	// text/stopReason are the latest assistant stage of this run (turn.end).
	text       string
	stopReason string
	// settle receives the completion exactly once.
	settle chan turnCompletion
	// sent reports whether the completion was already handed over.
	sent bool
}

// turnCompletion is what ends a run: the done frame, or session.closed when the
// session went away under the turn.
type turnCompletion struct {
	text       string
	stopReason string
	done       *hostapi.WireDoneData
	closed     string
}

// result folds the completion into the prompt result the verification compares
// against. done.error maps cancel to ERR_CANCELLED (1015) and a failed run to
// ERR_RUN_FAILED (1019) (§4.5): a cancel is a legitimate stop ("aborted", the
// same outcome v1 reported), any other error is the run's failure.
func (c turnCompletion) result() promptResult {
	out := promptResult{Text: c.text, StopReason: c.stopReason}
	switch {
	case c.done == nil:
		out.StopReason = agentcore.StopReasonAborted
		if c.closed != "" {
			out.Error = "session closed: " + c.closed
		}
	case c.done.Error != nil && c.done.Error.Code == hostapi.ErrCodeCancelled:
		out.StopReason = agentcore.StopReasonAborted
	case c.done.Error != nil:
		out.Error = c.done.Error.Message
	}
	return out
}

// assistantFromWire converts a turn.end message into the agentcore message the
// stage check compares against, so verifyStage's assertions are unchanged.
func assistantFromWire(msg hostapi.WireAssistantMessage) (agentcore.AssistantMessage, error) {
	content, err := hostwire.ToAgentContentList(msg.Content)
	if err != nil {
		return agentcore.AssistantMessage{}, err
	}
	return agentcore.AssistantMessage{
		RoleField:    agentcore.RoleAssistant,
		Content:      content,
		API:          msg.API,
		Provider:     msg.Provider,
		Model:        msg.Model,
		Usage:        usageFromWire(msg.Usage),
		StopReason:   msg.StopReason,
		ErrorMessage: msg.ErrorMessage,
		Timestamp:    msg.Timestamp,
	}, nil
}

// usageFromWire converts the wire token accounting, or nil when absent.
func usageFromWire(u *hostapi.WireTokenUsage) *agentcore.Usage {
	if u == nil {
		return nil
	}
	return &agentcore.Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens}
}

// transcriptFromWire converts a paged wire transcript into the agentcore
// message list verifyTranscript re-derives every turn's plan from.
func transcriptFromWire(msgs []hostapi.WireMessage) (agentcore.MessageList, error) {
	return hostwire.ToAgentMessages(msgs)
}

// clearInflight forgets the in-flight turn when it is still the one named by
// token, so a settled or abandoned attempt can never swallow the next turn's
// events.
func (s *clientState) clearInflight(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inflight != nil && s.inflight.token == token {
		s.inflight = nil
	}
}

// runPrompt submits one prompt and waits for its run to settle.
//
// v2 semantics behind the wait: session.prompt returns as soon as the host
// accepted the prompt; the run belongs to the host and keeps going even if this
// client disappears. Cancelling ctx therefore ends the *wait* — it does not
// cancel the host turn, and the harness must not send session.cancel (a
// lifetime expiry is a detach, not an abort). The next lifetime resumes the
// session as an observer and adopts it once the run settles.
func (s *clientState) runPrompt(ctx context.Context, client *hostclient.Client, session, prompt string) (res promptResult, err error) {
	submit, err := client.SubmitPrompt(ctx, session, prompt)
	if err != nil {
		return res, err
	}
	if submit.State == hostapi.SubmitStateAwaitingReload {
		// The prompt is held until a reload lands; the run still settles through
		// done, so there is nothing to do but keep waiting.
		s.runner.log.write("prompt_awaiting_reload", map[string]any{"client": s.id, "session": session})
	}
	s.mu.Lock()
	waiter := s.inflight
	if waiter != nil {
		// A started submit names the run that will settle this prompt; a queued
		// one carries no runId and binds it from run.started instead. Events can
		// beat this reply on the socket, so the waiter was already registered and
		// run.started may have bound runID first; the reply is authoritative.
		waiter.submitState = submit.State
		if submit.RunID != "" {
			waiter.runID = submit.RunID
		}
	}
	s.mu.Unlock()
	if waiter == nil {
		return res, errors.New("longstay: prompt accepted with no settle waiter registered")
	}
	select {
	case comp := <-waiter.settle:
		return comp.result(), nil
	case <-ctx.Done():
		return res, ctx.Err()
	case <-client.Done():
		if rerr := client.ReadErr(); rerr != nil {
			return res, rerr
		}
		return res, errors.New("longstay: connection closed while a turn was running")
	}
}

// applyResumeLocked re-baselines sequence continuity from a session.resume
// reply and feeds any replay it carried through the same checks as a live
// event. The caller holds s.mu.
//
// A fresh resume (afterSeq 0, includeHistory) answers a full rebuild: the
// history replaces the replays, replay is empty and live events continue from
// replayTo+1 (§4.4). Events missed while this client was disconnected are
// therefore superseded by the history rather than a gap to repair, so the
// cursor moves to replayTo and the outstanding gaps of this epoch that the
// rebuild supersedes are forgotten. Forgetting them only clears the unrepaired
// ledger: a gap already observed stays counted in gapsObserved, which is what
// makes a later rebuild unable to launder it. Other epochs are dropped because
// a new epoch restarts Seq at 1.
//
// Live events can beat the resume reply on the new connection (the dispatcher
// runs independently of the RPC that received this reply). Those events are
// recorded while baselinePending is set, without gap accounting against the old
// cursor; here the lowest live seq is reconciled against replayTo, so a stream
// that resumes past replayTo+1 still raises a real gap.
//
// EventsTruncated is counted as a failure only on the incremental path
// (no history returned): there the ring could not cover the client's cursor and
// the missing replay is a real recovery failure (§4.4, §6.3 item 4). On a full
// rebuild (history returned) the spec makes eventsTruncated diagnostic only —
// the history snapshot supersedes the replay — so it is logged and not counted.
func (s *clientState) applyResumeLocked(rr hostapi.WireResumeResult) {
	if rr.EventsTruncated {
		if rr.History == nil {
			s.runner.metrics.replayTruncated.Add(1)
			s.runner.log.write("replay_truncated", map[string]any{
				"client": s.id, "session": s.sessionID, "replayTo": rr.ReplayTo, "history": false,
			})
		} else {
			s.runner.log.write("replay_truncated_diagnostic", map[string]any{
				"client": s.id, "session": s.sessionID, "replayTo": rr.ReplayTo, "history": true,
			})
		}
	}
	for epoch := range s.seen {
		if epoch != rr.Epoch {
			delete(s.seen, epoch)
		}
	}
	for epoch := range s.missing {
		if epoch != rr.Epoch {
			delete(s.missing, epoch)
		}
	}
	for epoch := range s.pendingLive {
		if epoch != rr.Epoch {
			delete(s.pendingLive, epoch)
		}
	}
	if rr.Epoch == "" {
		s.baselinePending = false
		clear(s.pendingLive)
		return
	}
	// Reconcile live events that beat the reply: the host's subscription starts
	// the live stream after replayTo, so a first live event past replayTo+1 is a
	// gap in the resumed stream. A first live event at or below replayTo+1 is
	// either contiguous or an overlap with the rebuilt baseline, not a gap.
	if live, ok := s.pendingLive[rr.Epoch]; ok {
		if rr.ReplayTo != ^uint64(0) && live > rr.ReplayTo+1 {
			s.observeGapLocked(rr.Epoch, rr.ReplayTo+1, live)
		}
		delete(s.pendingLive, rr.Epoch)
	}
	s.baselinePending = false
	for _, ev := range rr.Replay {
		s.recordEvent(ev)
	}
	// Live events that arrived before this reply may have advanced the cursor
	// past replayTo; it must never move backwards.
	if cur := s.seen[rr.Epoch]; rr.ReplayTo > cur {
		s.seen[rr.Epoch] = rr.ReplayTo
	}
	// A full rebuild's history is authoritative for everything up to replayTo,
	// so outstanding gaps at or below it are superseded rather than unrepaired.
	// A truncated incremental replay that carried no history keeps them: the
	// host could not give this client the events it asked for.
	if rr.History != nil {
		if missing := s.missing[rr.Epoch]; missing != nil {
			for seq := range missing {
				if seq <= rr.ReplayTo {
					delete(missing, seq)
				}
			}
			if len(missing) == 0 {
				delete(s.missing, rr.Epoch)
			}
		}
	}
}

// fetchTranscript pages the whole persisted transcript from the snapshot
// session.resume pinned (HistorySnapshotID): paging a fixed snapshot is what
// keeps the pages from drifting while the session runs (§4.3).
func (s *clientState) fetchTranscript(ctx context.Context, client *hostclient.Client, sessionID string, rr hostapi.WireResumeResult) ([]hostapi.WireMessage, error) {
	if rr.History == nil {
		// includeHistory was false: an observer without the history capability.
		return nil, nil
	}
	msgs := append([]hostapi.WireMessage(nil), (*rr.History)...)
	complete := rr.HistoryComplete != nil && *rr.HistoryComplete
	next := 0
	if rr.HistoryNextOffset != nil {
		next = *rr.HistoryNextOffset
	}
	for page := 0; !complete && page < maxTranscriptPages; page++ {
		res, err := client.HistoryPage(ctx, hostapi.WireSessionHistoryParams{
			SessionID:  sessionID,
			SnapshotID: rr.HistorySnapshotID,
			Offset:     next,
		})
		if err != nil {
			return msgs, err
		}
		msgs = append(msgs, res.Messages...)
		if res.Complete || res.NextOffset <= next {
			return msgs, nil
		}
		next = res.NextOffset
	}
	return msgs, nil
}

// permissionHandler answers a permission.request for this client's own session.
// The harness pre-trusts the workspace root, so a request arriving here means
// the host's gate really asked a live owner; the answer is allow-once
// (always=false, which never persists anything). A request addressed to another
// session on the same lease is denied.
func (s *clientState) permissionHandler() hostclient.RequestHandler {
	deny := hostclient.PermissionResponse{Allow: false, Always: false}
	return func(ctx context.Context, params json.RawMessage) (any, *hostapi.WireError) {
		var req hostapi.WirePermissionRequest
		if err := json.Unmarshal(params, &req); err != nil {
			return deny, nil
		}
		s.mu.Lock()
		own := s.sessionID == "" || s.sessionID == req.SessionID
		s.mu.Unlock()
		if !own {
			s.runner.log.write("foreign_permission", map[string]any{"client": s.id, "session": req.SessionID, "tool": req.ToolName})
			return deny, nil
		}
		return hostclient.PermissionResponse{Allow: true, Always: false}, nil
	}
}

// unattendedAnswer is what this harness answers the question tool with. The
// clients are owners — the host routes ask.request to the owner's control stream
// (§4.7) — but there is no operator behind them, so every question gets the same
// fixed non-answer the v1 harness saw when the tool had no asker at all. The
// tool result stays deterministic, and the ask round-trip is still exercised end
// to end.
const unattendedAnswer = "no one can answer here"

// askHandler answers a question-tool reverse request for this client's own
// session. A request addressed to another session on the same lease is refused:
// answering it would put this client's words in a conversation it does not own.
func (s *clientState) askHandler() hostclient.RequestHandler {
	return func(ctx context.Context, params json.RawMessage) (any, *hostapi.WireError) {
		var req hostapi.WireAskRequest
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, hostapi.NewError(hostapi.CodeInvalidParams, "malformed ask.request")
		}
		s.mu.Lock()
		own := s.sessionID == "" || s.sessionID == req.SessionID
		s.mu.Unlock()
		if !own {
			s.runner.log.write("foreign_ask", map[string]any{"client": s.id, "session": req.SessionID})
			return nil, hostapi.NewError(hostapi.ErrCodeForbidden, "not this client's session")
		}
		// The host checks that the answer count matches the question count and
		// that each answer carries both fields, so every question is answered in
		// place rather than padded or truncated afterwards.
		answers := make([]hostapi.WireAskAnswer, len(req.Questions))
		for i := range answers {
			answers[i] = hostapi.WireAskAnswer{Selected: []string{}, Text: unattendedAnswer}
		}
		return hostapi.WireAskResponse{Answers: answers}, nil
	}
}

// handleControl receives the unsequenced control notifications. The harness
// keys off the ordered stream only; a local queue overflow and a host-side
// resync request are worth a log line, and everything else is ignored.
func (s *clientState) handleControl(ev hostapi.WireEvent) {
	switch ev.Type {
	case hostapi.EventTypeResyncRequired:
		var data hostapi.WireResyncRequiredData
		_ = json.Unmarshal(ev.Data, &data)
		s.runner.log.write("resync_required", map[string]any{
			"client": s.id, "session": data.SessionID, "lastSeq": data.LastSeq, "reason": data.Reason,
		})
		s.mu.Lock()
		if data.SessionID == "" || data.SessionID == s.sessionID {
			s.needsResume = true
			// The host ended or interrupted this subscription: whatever seq the
			// resumed stream starts at is established by the resume reply, not
			// by a jump against the old cursor.
			s.baselinePending = true
			clear(s.pendingLive)
		}
		s.mu.Unlock()
	case hostapi.EventTypeServerShutdown:
		var data hostapi.WireServerShutdownData
		_ = json.Unmarshal(ev.Data, &data)
		s.runner.log.write("server_shutdown", map[string]any{"client": s.id, "reason": data.Reason})
	case hostapi.EventTypeStateChanged, hostapi.EventTypeStreamReady,
		hostapi.EventTypeToolView, hostapi.EventTypeToolClosed:
		// Not part of the ordered stream; the harness re-reads state through
		// session.resume instead of caching it.
	}
}

// describeDone renders a done frame for the event log.
func describeDone(data *hostapi.WireDoneData) string {
	if data == nil {
		return ""
	}
	switch {
	case data.Error != nil && data.SaveWarning != nil:
		return fmt.Sprintf("error=%s saveWarning=%s", data.Error.Message, data.SaveWarning.Message)
	case data.Error != nil:
		return "error=" + data.Error.Message
	case data.SaveWarning != nil:
		return "saveWarning=" + data.SaveWarning.Message
	}
	return ""
}
