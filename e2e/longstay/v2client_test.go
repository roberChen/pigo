// This file implements the protocol v2 continuity and run-correlation tests of
// the soak harness (spec-host-standard-interface P5): a seq gap observed on a
// live stream must survive a later resume/full rebuild, a full rebuild must not
// invent gaps, replay truncation must be counted even when history is returned,
// healthy() must gate on the observed-gap counters, and done/turn.end must only
// settle the run that answers the submitted prompt.
package main

import (
	"encoding/json"
	"testing"

	"github.com/roberChen/pigo/internal/hostapi"
)

// newContinuityRunner builds the minimal runner the continuity and correlation
// checks need: lock-free metrics, a mock with its failure map initialized, and
// no log files (the nil eventLog is a safe no-op).
func newContinuityRunner() *runner {
	return &runner{
		cfg:  Config{Scenario: ScenarioNormal},
		mock: &mockLLM{failedTokens: make(map[string]bool)},
	}
}

// newContinuityClient builds a client state with the sequence ledgers ready.
func newContinuityClient(r *runner) *clientState {
	return &clientState{
		runner:      r,
		seen:        make(map[string]uint64),
		missing:     make(map[string]map[uint64]bool),
		pendingLive: make(map[string]uint64),
	}
}

// sequenced builds a run-less sequenced event for the continuity checks.
func sequenced(epoch string, seq uint64) hostapi.WireEvent {
	return hostapi.WireEvent{Type: hostapi.EventTypeNotice, Epoch: epoch, Seq: seq, Data: json.RawMessage(`{}`)}
}

// turnEndEvent builds a turn.end frame carrying one assistant text message.
func turnEndEvent(epoch string, seq uint64, runID, text string) hostapi.WireEvent {
	data, _ := json.Marshal(hostapi.WireTurnEndData{
		Message: hostapi.WireAssistantMessage{
			Role:       "assistant",
			Content:    hostapi.WireContentList{{Type: "text", Text: text}},
			StopReason: "end_turn",
		},
	})
	return hostapi.WireEvent{Type: hostapi.EventTypeTurnEnd, Epoch: epoch, Seq: seq, RunID: runID, Data: data}
}

// doneEvent builds a successful done frame for one run.
func doneEvent(epoch string, seq uint64, runID string) hostapi.WireEvent {
	return hostapi.WireEvent{Type: hostapi.EventTypeDone, Epoch: epoch, Seq: seq, RunID: runID, Data: json.RawMessage(`{}`)}
}

// runStartedEvent builds a run.started frame naming one run.
func runStartedEvent(epoch string, seq uint64, runID string) hostapi.WireEvent {
	data, _ := json.Marshal(hostapi.WireRunStartedData{RunID: runID, Prompt: "prompt"})
	return hostapi.WireEvent{Type: hostapi.EventTypeRunStarted, Epoch: epoch, Seq: seq, RunID: runID, Data: data}
}

// TestObservedGapSurvivesResumeRebuild proves a seq gap is counted at detection
// time and cannot be laundered by a later full rebuild: the history supersedes
// the outstanding ledger, while gapsObserved keeps the violation.
func TestObservedGapSurvivesResumeRebuild(t *testing.T) {
	r := newContinuityRunner()
	s := newContinuityClient(r)

	s.recordEvent(sequenced("ep-1", 1))
	if got := r.metrics.gapsObserved.Load(); got != 0 {
		t.Fatalf("gapsObserved after seq 1 = %d, want 0", got)
	}
	s.recordEvent(sequenced("ep-1", 3))
	if got := r.metrics.gapsObserved.Load(); got != 1 {
		t.Fatalf("gapsObserved at detection = %d, want 1 (seq 2 skipped)", got)
	}
	if got := r.metrics.protocolErrors.Load(); got != 1 {
		t.Fatalf("protocolErrors at detection = %d, want 1", got)
	}
	if !s.missing["ep-1"][2] {
		t.Fatal("seq 2 was not recorded as missing")
	}

	// A reconnect resume with history supersedes the gap: the rebuilt baseline
	// covers seq 2, so it is no longer outstanding, but it was still observed.
	s.baselinePending = true
	history := hostapi.WireMessageList{}
	s.applyResumeLocked(hostapi.WireResumeResult{Epoch: "ep-1", ReplayTo: 3, History: &history})

	if got := r.metrics.gapsObserved.Load(); got != 1 {
		t.Fatalf("gapsObserved after resume with ReplayTo=3 = %d, want 1", got)
	}
	if got := r.metrics.gapsRepaired.Load(); got != 0 {
		t.Fatalf("gapsRepaired after a superseding rebuild = %d, want 0 (nothing replayed it)", got)
	}
	if len(s.missing["ep-1"]) != 0 {
		t.Fatalf("outstanding gaps after full rebuild = %v, want none", s.missing["ep-1"])
	}
	if got := s.seen["ep-1"]; got != 3 {
		t.Fatalf("seen after resume = %d, want 3", got)
	}
}

// TestObservedGapRepairedByEvent proves a skipped seq that arrives later is
// still an observed gap and is only additionally counted as repaired.
func TestObservedGapRepairedByEvent(t *testing.T) {
	r := newContinuityRunner()
	s := newContinuityClient(r)

	s.recordEvent(sequenced("ep-1", 1))
	s.recordEvent(sequenced("ep-1", 3))
	s.recordEvent(sequenced("ep-1", 2))

	if got := r.metrics.gapsObserved.Load(); got != 1 {
		t.Fatalf("gapsObserved = %d, want 1", got)
	}
	if got := r.metrics.gapsRepaired.Load(); got != 1 {
		t.Fatalf("gapsRepaired = %d, want 1", got)
	}
	if len(s.missing["ep-1"]) != 0 {
		t.Fatalf("outstanding gaps = %v, want none", s.missing["ep-1"])
	}
}

// TestResumeFullRebuildDoesNotObserveGap proves a contiguous live stream and a
// reconnect full rebuild (resume with history, live continuing at replayTo+1)
// never raise gapsObserved, including when the live event beats the reply.
func TestResumeFullRebuildDoesNotObserveGap(t *testing.T) {
	t.Run("contiguous live stream", func(t *testing.T) {
		r := newContinuityRunner()
		s := newContinuityClient(r)
		for seq := uint64(1); seq <= 3; seq++ {
			s.recordEvent(sequenced("ep-1", seq))
		}
		if got := r.metrics.gapsObserved.Load(); got != 0 {
			t.Fatalf("gapsObserved = %d, want 0", got)
		}
	})

	t.Run("resume reply before live events", func(t *testing.T) {
		r := newContinuityRunner()
		s := newContinuityClient(r)
		s.seen["ep-1"] = 3 // the previous lifetime saw seqs 1..3
		s.baselinePending = true
		history := hostapi.WireMessageList{}
		s.applyResumeLocked(hostapi.WireResumeResult{Epoch: "ep-1", ReplayTo: 10, History: &history})
		for seq := uint64(11); seq <= 13; seq++ {
			s.recordEvent(sequenced("ep-1", seq))
		}
		if got := r.metrics.gapsObserved.Load(); got != 0 {
			t.Fatalf("gapsObserved = %d, want 0", got)
		}
	})

	t.Run("live events beat the resume reply", func(t *testing.T) {
		r := newContinuityRunner()
		s := newContinuityClient(r)
		s.seen["ep-1"] = 3 // events 4..10 happened while disconnected
		s.baselinePending = true
		// The subscription's live stream starts after replayTo=10 and reaches the
		// dispatcher before the resume RPC returns.
		s.recordEvent(sequenced("ep-1", 11))
		s.recordEvent(sequenced("ep-1", 12))
		history := hostapi.WireMessageList{}
		s.applyResumeLocked(hostapi.WireResumeResult{Epoch: "ep-1", ReplayTo: 10, History: &history})
		s.recordEvent(sequenced("ep-1", 13))
		if got := r.metrics.gapsObserved.Load(); got != 0 {
			t.Fatalf("gapsObserved = %d, want 0", got)
		}
	})
}

// TestResumeLiveGapPastReplayToCounts proves that once a resume claims
// replayTo, the next live event must be replayTo+1: a larger seq is a real gap
// whether the resume reply or the live event was processed first.
func TestResumeLiveGapPastReplayToCounts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		beatReply bool
	}{
		{name: "reply first"},
		{name: "live beats reply", beatReply: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newContinuityRunner()
			s := newContinuityClient(r)
			history := hostapi.WireMessageList{}
			if tc.beatReply {
				s.baselinePending = true
				s.recordEvent(sequenced("ep-1", 12)) // seq 11 is skipped
				s.applyResumeLocked(hostapi.WireResumeResult{Epoch: "ep-1", ReplayTo: 10, History: &history})
			} else {
				s.applyResumeLocked(hostapi.WireResumeResult{Epoch: "ep-1", ReplayTo: 10, History: &history})
				s.recordEvent(sequenced("ep-1", 12))
			}
			if got := r.metrics.gapsObserved.Load(); got != 1 {
				t.Fatalf("gapsObserved = %d, want 1 (seq 11 skipped past replayTo=10)", got)
			}
			if !s.missing["ep-1"][11] {
				t.Fatalf("outstanding gaps = %v, want seq 11", s.missing["ep-1"])
			}
		})
	}
}

// TestReplayTruncatedCountsOnlyWithoutHistory proves EventsTruncated is a
// counted failure only on the incremental path (no history returned): with the
// history page present, the full rebuild supersedes the replay and truncation
// is diagnostic only (§4.4, TC-SEQ-005).
func TestReplayTruncatedCountsOnlyWithoutHistory(t *testing.T) {
	r := newContinuityRunner()
	s := newContinuityClient(r)
	history := hostapi.WireMessageList{}

	s.applyResumeLocked(hostapi.WireResumeResult{Epoch: "ep-1", ReplayTo: 50, History: &history, EventsTruncated: true})
	if got := r.metrics.replayTruncated.Load(); got != 0 {
		t.Fatalf("replayTruncated with an authoritative history = %d, want 0 (diagnostic only)", got)
	}

	s.applyResumeLocked(hostapi.WireResumeResult{Epoch: "ep-1", ReplayTo: 50, EventsTruncated: true})
	if got := r.metrics.replayTruncated.Load(); got != 1 {
		t.Fatalf("replayTruncated on the truncated incremental path = %d, want 1", got)
	}

	s.applyResumeLocked(hostapi.WireResumeResult{Epoch: "ep-1", ReplayTo: 50, History: &history})
	if got := r.metrics.replayTruncated.Load(); got != 1 {
		t.Fatalf("replayTruncated after a complete resume = %d, want 1 (unchanged)", got)
	}
}

// TestHealthyGatesObservedGapsAndReplayTruncation proves healthy() rejects a
// run with observed gaps or replay truncation even though every liveness
// counter is satisfied.
func TestHealthyGatesObservedGapsAndReplayTruncation(t *testing.T) {
	newHealthy := func() *runner {
		r := &runner{
			cfg:  Config{Scenario: ScenarioNormal, ModelSwitchEvery: 0},
			mock: &mockLLM{failedTokens: make(map[string]bool)},
		}
		r.metrics.prompts.Store(1)
		r.metrics.completed.Store(1)
		r.metrics.reconnects.Store(1)
		r.metrics.peakClients.Store(2)
		r.mock.requests.Store(1)
		return r
	}
	if !newHealthy().healthy() {
		t.Fatal("baseline runner should be healthy")
	}

	r := newHealthy()
	r.metrics.gapsObserved.Store(1)
	if r.healthy() {
		t.Fatal("healthy() = true with gapsObserved > 0, want false")
	}

	r = newHealthy()
	r.metrics.replayTruncated.Store(1)
	if r.healthy() {
		t.Fatal("healthy() = true with replayTruncated > 0, want false")
	}

	r = newHealthy()
	r.metrics.missingEvents.Store(1)
	if r.healthy() {
		t.Fatal("healthy() = true with missingEvents > 0, want false")
	}
}

// TestStaleDoneAndTurnEndDoNotSettleInflight proves a done/turn.end carrying
// another run's id cannot settle the prompt this client submitted, while the
// matching run id still settles it with its own answer.
func TestStaleDoneAndTurnEndDoNotSettleInflight(t *testing.T) {
	r := newContinuityRunner()
	s := newContinuityClient(r)
	settle := make(chan turnCompletion, 1)
	s.inflight = &inflightTurn{
		token:       "turn-2",
		runID:       "run-2", // session.prompt answered state=started with this run
		submitState: hostapi.SubmitStateStarted,
		settle:      settle,
	}

	// The previous run's tail arrives first.
	s.recordEvent(turnEndEvent("ep-1", 1, "run-1", "previous run"))
	if got := s.inflight.text; got != "" {
		t.Fatalf("stale turn.end overwrote inflight text with %q", got)
	}
	s.recordEvent(doneEvent("ep-1", 2, "run-1"))
	select {
	case comp := <-settle:
		t.Fatalf("stale done settled the inflight prompt: text=%q", comp.result().Text)
	default:
	}
	if s.inflight.sent {
		t.Fatal("stale done marked the inflight prompt as sent")
	}

	// Our own run settles it.
	s.recordEvent(turnEndEvent("ep-1", 3, "run-2", "our answer"))
	s.recordEvent(doneEvent("ep-1", 4, "run-2"))
	comp := <-settle
	if got := comp.result().Text; got != "our answer" {
		t.Fatalf("settled text = %q, want %q", got, "our answer")
	}
	if !s.inflight.sent {
		t.Fatal("matching done did not mark the inflight prompt as sent")
	}
}

// TestQueuedInflightBindsRunFromRunStarted proves a queued prompt (no runId in
// the submit result) ignores the previous run's tail, binds its own run id from
// run.started, and settles on that run's done.
func TestQueuedInflightBindsRunFromRunStarted(t *testing.T) {
	r := newContinuityRunner()
	s := newContinuityClient(r)
	settle := make(chan turnCompletion, 1)
	s.inflight = &inflightTurn{
		token:       "turn-2",
		submitState: hostapi.SubmitStateQueued,
		settle:      settle,
	}

	// The run this prompt is queued behind settles; its frames are not ours.
	s.recordEvent(turnEndEvent("ep-1", 1, "run-1", "previous run"))
	s.recordEvent(doneEvent("ep-1", 2, "run-1"))
	if s.inflight.sent {
		t.Fatal("the previous run's done settled the queued prompt")
	}
	if got := s.inflight.runID; got != "" {
		t.Fatalf("queued prompt bound runID %q from another run", got)
	}
	if got := s.inflight.text; got != "" {
		t.Fatalf("queued prompt took text %q from another run", got)
	}

	// run.started of the queued prompt binds its run id.
	s.recordEvent(runStartedEvent("ep-1", 3, "run-2"))
	if got := s.inflight.runID; got != "run-2" {
		t.Fatalf("runID after run.started = %q, want run-2", got)
	}

	s.recordEvent(turnEndEvent("ep-1", 4, "run-2", "queued answer"))
	s.recordEvent(doneEvent("ep-1", 5, "run-2"))
	comp := <-settle
	if got := comp.result().Text; got != "queued answer" {
		t.Fatalf("settled text = %q, want %q", got, "queued answer")
	}
}
