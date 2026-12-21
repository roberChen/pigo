// This file tests `pigo attach`'s transcript rendering: how sequenced events
// become lines on the terminal (text deltas, thinking marker, tool lifecycle,
// compaction, notice), how a turn's outcome is reported (done error, save
// warning, stop reason, cancel) and the end-to-end path from a scripted host's
// events through the manager, the hub, the socket and the renderer
// (spec-host-standard-interface §4.4, §4.7, §8 P5).
//
// The renderer-level cases feed wire events straight into the attacher, so the
// drawing rules are pinned without a host; the through-host cases run the real
// manager and the real socket so the event shapes themselves are proven.
package hostcmd

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

// ---------- renderer-level ----------

// TestRenderMultiDeltaReplyNotDuplicated is the anti-duplication contract: deltas
// arrive as increments and are printed verbatim, so "hel"+"lo "+"world" is
// exactly "hello world" — no repeated prefix and no inserted marker.
func TestRenderMultiDeltaReplyNotDuplicated(t *testing.T) {
	var out bytes.Buffer
	a := newRenderAttacher(&out)
	a.renderAll([]hostapi.WireEvent{
		wireEvent("s1", hostapi.EventTypeRunStarted, 1, hostapi.WireRunStartedData{RunID: "r1", Prompt: "hi"}),
		wireEvent("s1", hostapi.EventTypeTextDelta, 2, hostapi.WireTextDeltaData{Delta: "hel"}),
		wireEvent("s1", hostapi.EventTypeTextDelta, 3, hostapi.WireTextDeltaData{Delta: "lo "}),
		wireEvent("s1", hostapi.EventTypeTextDelta, 4, hostapi.WireTextDeltaData{Delta: "world"}),
		wireEvent("s1", hostapi.EventTypeTurnEnd, 5, hostapi.WireTurnEndData{}),
	})
	if got, want := out.String(), "hello world\n"; got != want {
		t.Fatalf("transcript = %q, want %q", got, want)
	}
	if n := strings.Count(out.String(), "hello world"); n != 1 {
		t.Fatalf("reply rendered %d times: %q", n, out.String())
	}
}

// TestRenderThinkingMarkerOnce checks thinking is a "still working" marker, not
// text: it appears once per uninterrupted stretch, and it never interrupts a
// reply that is already mid-line.
func TestRenderThinkingMarkerOnce(t *testing.T) {
	var out bytes.Buffer
	a := newRenderAttacher(&out)
	a.renderAll([]hostapi.WireEvent{
		wireEvent("s1", hostapi.EventTypeThinkingDelta, 1, hostapi.WireThinkingDeltaData{Text: "hmm"}),
		wireEvent("s1", hostapi.EventTypeThinkingDelta, 2, hostapi.WireThinkingDeltaData{Text: "more"}),
		wireEvent("s1", hostapi.EventTypeTextDelta, 3, hostapi.WireTextDeltaData{Delta: "answer"}),
		wireEvent("s1", hostapi.EventTypeThinkingDelta, 4, hostapi.WireThinkingDeltaData{Text: "again"}),
		wireEvent("s1", hostapi.EventTypeTurnEnd, 5, hostapi.WireTurnEndData{}),
	})
	if want := "… answer\n"; out.String() != want {
		t.Fatalf("transcript = %q, want %q", out.String(), want)
	}
	if strings.Contains(out.String(), "hmm") || strings.Contains(out.String(), "again") {
		t.Fatalf("thinking text was rendered verbatim: %q", out.String())
	}
}

// TestRenderToolLifecycleLines pins the tool transcript: a marker owns its line
// (never glued to a text delta that lacks a trailing newline), tool.end reports
// the outcome, the name comes from the tool.start that opened the call (tool.end
// carries only the call id), and a call whose start was missed degrades to the
// generic "tool" label rather than dropping the line.
func TestRenderToolLifecycleLines(t *testing.T) {
	var out bytes.Buffer
	a := newRenderAttacher(&out)
	a.renderAll([]hostapi.WireEvent{
		wireEvent("s1", hostapi.EventTypeTextDelta, 1, hostapi.WireTextDeltaData{Delta: "checking"}),
		wireEvent("s1", hostapi.EventTypeToolStart, 2, hostapi.WireToolStartData{ID: "t1", Name: "read"}),
		wireEvent("s1", hostapi.EventTypeToolEnd, 3, hostapi.WireToolEndData{ID: "t1", OK: true}),
		wireEvent("s1", hostapi.EventTypeToolStart, 4, hostapi.WireToolStartData{ID: "t2", Name: "write"}),
		wireEvent("s1", hostapi.EventTypeToolEnd, 5, hostapi.WireToolEndData{ID: "t2", OK: false}),
		wireEvent("s1", hostapi.EventTypeToolEnd, 6, hostapi.WireToolEndData{ID: "orphan", OK: true}),
		wireEvent("s1", hostapi.EventTypeTurnEnd, 7, hostapi.WireTurnEndData{}),
	})
	want := "checking\n  ⚙ read\n  ⚙ read → ok\n  ⚙ write\n  ⚙ write → error\n  ⚙ tool → ok\n"
	if got := out.String(); got != want {
		t.Fatalf("transcript = %q, want %q", got, want)
	}
}

// TestRenderCompactionLine covers the compaction marker on its own line and pins
// that sub-agent progress, telemetry and queue updates carry no line in the line
// client: attach renders what a terminal user needs.
func TestRenderCompactionLine(t *testing.T) {
	var out bytes.Buffer
	a := newRenderAttacher(&out)
	a.renderAll([]hostapi.WireEvent{
		wireEvent("s1", hostapi.EventTypeTextDelta, 1, hostapi.WireTextDeltaData{Delta: "text"}),
		wireEvent("s1", hostapi.EventTypeTurnEnd, 2, hostapi.WireTurnEndData{}),
		wireEvent("s1", hostapi.EventTypeCompaction, 3, hostapi.WireCompactionEvent{
			TokensBefore: 1000, TokensAfter: 200, SummarizedCount: 4, KeptCount: 2,
		}),
		wireEvent("s1", hostapi.EventTypeSubAgentProgress, 4, hostapi.WireSubAgentProgressData{
			ID: "s1", Desc: "SUBAGENT-DESC", Activity: "Running bash",
		}),
		wireEvent("s1", hostapi.EventTypeSubAgentEnd, 5, hostapi.WireSubAgentEndData{ID: "s1"}),
		wireEvent("s1", hostapi.EventTypeQueueUpdate, 6, hostapi.WireQueueUpdateData{Rev: 2}),
		wireEvent("s1", hostapi.EventTypeTelemetry, 7, hostapi.WireTelemetryEvent{}),
	})
	if want := "text\n  [compacted 1000 → 200 tokens]\n"; out.String() != want {
		t.Fatalf("transcript = %q, want %q", out.String(), want)
	}
}

// TestRenderNoticeAndReloadNotice pins the two session-scoped lines a user sees
// outside a run: a hook notice and a reload outcome. Blank notices draw nothing.
func TestRenderNoticeAndReloadNotice(t *testing.T) {
	var out bytes.Buffer
	a := newRenderAttacher(&out)
	a.renderAll([]hostapi.WireEvent{
		wireEvent("s1", hostapi.EventTypeNotice, 1, hostapi.WireNoticeData{Rev: 1, Text: "hook blocked the prompt"}),
		wireEvent("s1", hostapi.EventTypeNotice, 2, hostapi.WireNoticeData{Rev: 2, Text: "   "}),
		wireEvent("s1", hostapi.EventTypeReloadNotice, 3, hostapi.WireReloadNoticeData{Rev: 3, Text: "reloaded 2 skills"}),
		wireEvent("s1", hostapi.EventTypeTextDelta, 4, hostapi.WireTextDeltaData{Delta: "after"}),
		wireEvent("s1", hostapi.EventTypeTurnEnd, 5, hostapi.WireTurnEndData{}),
	})
	want := "  hook blocked the prompt\n  reloaded 2 skills\nafter\n"
	if got := out.String(); got != want {
		t.Fatalf("transcript = %q, want %q", got, want)
	}
}

// TestRenderUnknownEventIgnored pins §4.4 rule 6: an event type a client does not
// know is ignored rather than treated as an error or a stream reset, and a
// malformed payload of a known type draws nothing.
func TestRenderUnknownEventIgnored(t *testing.T) {
	var out bytes.Buffer
	a := newRenderAttacher(&out)
	a.renderAll([]hostapi.WireEvent{
		{Type: "future.event", SessionID: "s1", Seq: 1, Data: mustJSON(map[string]any{"x": 1})},
		{Type: hostapi.EventTypeTextDelta, SessionID: "s1", Seq: 2, Data: []byte("{not json")},
		wireEvent("s1", hostapi.EventTypeTextDelta, 3, hostapi.WireTextDeltaData{Delta: "ok"}),
		wireEvent("s1", hostapi.EventTypeTurnEnd, 4, hostapi.WireTurnEndData{}),
	})
	if got := out.String(); got != "ok\n" {
		t.Fatalf("transcript = %q, want %q", got, "ok\n")
	}
}

// ---------- turn outcome (finishTurn) ----------

// TestFinishTurnOutcomes pins the tail of a turn that did not simply end. The
// outcome comes from the event stream: done carries the run error (1015 cancel,
// 1019 failed run) and the save warning, turn.end carries the last stop reason
// and the assistant message's own error text.
func TestFinishTurnOutcomes(t *testing.T) {
	cases := []struct {
		name string
		res  turnResult
		want []string
		deny []string
	}{
		{
			name: "clean-turn",
			res:  turnResult{state: "started", stopReason: agentcore.StopReasonEndTurn},
		},
		{
			name: "failed-run-done-error",
			res:  turnResult{state: "started", stopReason: agentcore.StopReasonError, doneErr: hostapi.NewError(hostapi.ErrCodeRunFailed, "boom")},
			want: []string{"[error: boom]\n"},
		},
		{
			name: "cancelled-run",
			res:  turnResult{state: "started", doneErr: hostapi.NewError(hostapi.ErrCodeCancelled, "run cancelled")},
			want: []string{"[cancelled]\n"},
			deny: []string{"[error"},
		},
		{
			name: "in-band-provider-error",
			res:  turnResult{state: "started", stopReason: agentcore.StopReasonError, errorMessage: "provider exploded"},
			want: []string{"[error: provider exploded]\n"},
		},
		{
			name: "truncated-turn",
			res:  turnResult{state: "started", stopReason: agentcore.StopReasonLength},
			want: []string{"[length]\n"},
			deny: []string{"[error"},
		},
		{
			name: "save-warning",
			res: turnResult{
				state:       "started",
				stopReason:  agentcore.StopReasonEndTurn,
				saveWarning: hostapi.NewError(hostapi.ErrCodePersistFailed, "session save failed: disk full"),
			},
			want: []string{"[save failed: session save failed: disk full]\n"},
		},
		{
			name: "closed-session-adds-no-tail",
			res:  turnResult{closedReason: "closed"},
		},
		{
			name: "submit-error-is-a-diagnostic",
			res:  turnResult{submitErr: hostapi.NewError(hostapi.ErrCodeForbidden, "session has no owner")},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			a := newAttacher(nil, &out, &errOut)
			a.finishTurn(tc.res)
			for _, want := range tc.want {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("output = %q, want it to contain %q", out.String(), want)
				}
			}
			for _, deny := range tc.deny {
				if strings.Contains(out.String(), deny) {
					t.Fatalf("output = %q, must not contain %q", out.String(), deny)
				}
			}
			if tc.res.submitErr != nil {
				if out.Len() != 0 {
					t.Fatalf("a refused submit drew into the transcript: %q", out.String())
				}
				if !strings.Contains(errOut.String(), tc.res.submitErr.Error()) {
					t.Fatalf("stderr = %q, want the submit error", errOut.String())
				}
			}
		})
	}
}

// TestFinishTurnAlwaysEndsWithANewline pins that an outcome never glues itself to
// a reply that did not end with one, so "[error: …]" always owns its line.
func TestFinishTurnAlwaysEndsWithANewline(t *testing.T) {
	var out, errOut bytes.Buffer
	a := newAttacher(nil, &out, &errOut)
	a.mu.Lock()
	a.atLineStart = false
	a.mu.Unlock()
	a.finishTurn(turnResult{doneErr: hostapi.NewError(hostapi.ErrCodeRunFailed, "boom")})
	if got, want := out.String(), "\n[error: boom]\n"; got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

// TestSessionClosedStopsObservation pins the session.closed terminal frame (§4.4
// rule 7): it is rendered, it settles the in-flight turn without a second error
// line, and it ends a read-only observation so the loop can adopt or leave.
func TestSessionClosedStopsObservation(t *testing.T) {
	var out, errOut bytes.Buffer
	a := newAttacher(nil, &out, &errOut)
	a.sessionID = "s1"
	a.observed = true
	a.turn = &turnState{sessionID: "s1", submitted: true}
	a.renderAll([]hostapi.WireEvent{
		wireEvent("s1", hostapi.EventTypeTextDelta, 1, hostapi.WireTextDeltaData{Delta: "partial"}),
		wireEvent("s1", hostapi.EventTypeSessionClosed, 2, hostapi.WireSessionClosedData{Reason: "closed", SessionID: "s1"}),
	})
	if !strings.Contains(out.String(), "session closed: closed") {
		t.Fatalf("output = %q, want the session.closed line", out.String())
	}
	select {
	case res := <-a.turnCh:
		if res.closedReason != "closed" {
			t.Fatalf("settled turn closedReason = %q, want %q", res.closedReason, "closed")
		}
		// A closed session already reported why it is gone: the tail adds nothing.
		a.finishTurn(res)
	case <-time.After(time.Second):
		t.Fatalf("session.closed did not settle the in-flight turn: %q", out.String())
	}
	if strings.Contains(out.String(), "[error") {
		t.Fatalf("session.closed produced an extra error line: %q", out.String())
	}
	a.mu.Lock()
	observed := a.observed
	closedReason := a.sessionClosedReason
	a.mu.Unlock()
	if observed {
		t.Fatal("session.closed left the observation active")
	}
	if closedReason != "closed" {
		t.Fatalf("session.closed recorded reason %q, want %q", closedReason, "closed")
	}
	select {
	case <-a.observedSig:
	case <-time.After(time.Second):
		t.Fatal("session.closed did not wake the loop to stop observing")
	}
	select {
	case <-a.closedSig:
	case <-time.After(time.Second):
		t.Fatal("session.closed did not wake the loop to leave a closed session")
	}
}

// TestAttachIgnoresEarlierRunDoneForAQueuedTurn pins run correlation: done
// carries no run id, so it is attributed through the session's current run. A
// prompt accepted while the previous run was still finishing (a queued reply,
// no run id) must not settle on that earlier run's done — it settles on its own
// run's done, once the host starts it.
func TestAttachIgnoresEarlierRunDoneForAQueuedTurn(t *testing.T) {
	var out, errOut bytes.Buffer
	a := newAttacher(nil, &out, &errOut)
	a.sessionID = "s1"
	// The run that was active when the prompt was accepted.
	a.renderAll([]hostapi.WireEvent{
		wireEvent("s1", hostapi.EventTypeRunStarted, 1, hostapi.WireRunStartedData{RunID: "r1", Prompt: "first"}),
		wireEvent("s1", hostapi.EventTypeTextDelta, 2, hostapi.WireTextDeltaData{Delta: "one\n"}),
	})
	// The submit reply was queued (state queued carries no run id), so the turn
	// recorded the run it was queued behind.
	a.mu.Lock()
	a.turn = &turnState{sessionID: "s1", submitted: true, baselineRunID: "r1"}
	a.mu.Unlock()

	a.renderAll([]hostapi.WireEvent{
		wireEvent("s1", hostapi.EventTypeDone, 3, hostapi.WireDoneData{}),
	})
	select {
	case res := <-a.turnCh:
		t.Fatalf("the earlier run's done settled the queued turn: %+v", res)
	case <-time.After(150 * time.Millisecond):
	}

	// The queued prompt starts: its run.started is adopted as this turn's run.
	a.renderAll([]hostapi.WireEvent{
		wireEvent("s1", hostapi.EventTypeRunStarted, 4, hostapi.WireRunStartedData{RunID: "r2", Prompt: "second"}),
		wireEvent("s1", hostapi.EventTypeTextDelta, 5, hostapi.WireTextDeltaData{Delta: "two\n"}),
		wireEvent("s1", hostapi.EventTypeDone, 6, hostapi.WireDoneData{}),
	})
	select {
	case <-a.turnCh:
	case <-time.After(time.Second):
		t.Fatal("the queued turn's own done did not settle it")
	}
	if got := out.String(); !strings.Contains(got, "two") {
		t.Fatalf("the queued turn's reply was not rendered: %q", got)
	}
}

// TestAttachIgnoresDoneForADifferentRunID pins the started case: the prompt
// reply names its run, so a late done from a run that is not that one is not
// this turn's settle point.
func TestAttachIgnoresDoneForADifferentRunID(t *testing.T) {
	var out, errOut bytes.Buffer
	a := newAttacher(nil, &out, &errOut)
	a.sessionID = "s1"
	a.renderAll([]hostapi.WireEvent{
		wireEvent("s1", hostapi.EventTypeRunStarted, 1, hostapi.WireRunStartedData{RunID: "r1", Prompt: "first"}),
	})
	a.mu.Lock()
	a.turn = &turnState{sessionID: "s1", submitted: true, runID: "r2"}
	a.mu.Unlock()

	a.renderAll([]hostapi.WireEvent{
		wireEvent("s1", hostapi.EventTypeDone, 2, hostapi.WireDoneData{}),
		wireEvent("s1", hostapi.EventTypeTurnEnd, 3, hostapi.WireTurnEndData{Message: hostapi.WireAssistantMessage{StopReason: "stale"}}),
	})
	select {
	case res := <-a.turnCh:
		t.Fatalf("a different run's done settled the started turn: %+v", res)
	case <-time.After(150 * time.Millisecond):
	}

	a.renderAll([]hostapi.WireEvent{
		wireEvent("s1", hostapi.EventTypeRunStarted, 4, hostapi.WireRunStartedData{RunID: "r2", Prompt: "second"}),
		wireEvent("s1", hostapi.EventTypeDone, 5, hostapi.WireDoneData{}),
	})
	select {
	case res := <-a.turnCh:
		if res.stopReason == "stale" {
			t.Fatal("the other run's turn.end leaked into this turn")
		}
	case <-time.After(time.Second):
		t.Fatal("the started turn's own done did not settle it")
	}
}

// ---------- through the real host ----------

// TestAttachRendersStreamAndDetaches is the happy path end to end: create a
// session, prompt, read the streamed reply (two deltas reassembled, no marker),
// see the terminal newline, and leave with /exit.
func TestAttachRendersStreamAndDetaches(t *testing.T) {
	f := startTestHost(t, &fakeFactory{reply: "hello from the host"})

	stdout, stderr, code := attachAndRead(t, f.Dir, "hi\n/exit\n", nil)
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, "attached to pigo host") {
		t.Fatalf("missing handshake banner: %q", stdout)
	}
	if !strings.Contains(stdout, "hello from the host") {
		t.Fatalf("streamed reply not rendered: %q", stdout)
	}
	if strings.Contains(stdout, "hellohellofrom") || strings.Count(stdout, "hello from the host") != 1 {
		t.Fatalf("reply rendered more than once: %q", stdout)
	}
	if !strings.Contains(stdout, "[cancelled]") && !strings.Contains(stdout, "\n\n> ") && !strings.Contains(stdout, "detached from ") {
		t.Fatalf("missing detach line: %q", stdout)
	}
	// The prompt the host received is exactly what was typed, once.
	host := f.Fake.latest()
	if host == nil {
		t.Fatal("no host was assembled")
	}
	submits := host.submitRequests()
	if len(submits) != 1 || promptText(submits[0]) != "hi" {
		t.Fatalf("host submits = %q, want one prompt \"hi\"", promptTexts(submits))
	}
}

// TestAttachStdinEOFDetachesCleanly pins Ctrl-D: end of input detaches with exit
// 0 and the same transcript tail as /exit.
func TestAttachStdinEOFDetachesCleanly(t *testing.T) {
	f := startTestHost(t, &fakeFactory{reply: "eof reply"})

	stdout, stderr, code := attachAndRead(t, f.Dir, "hi\n", nil)
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, "eof reply") {
		t.Fatalf("reply not rendered before detaching: %q", stdout)
	}
	if !strings.Contains(stdout, "detached from ") {
		t.Fatalf("missing detach line: %q", stdout)
	}
	// Exactly one prompt reached the host: EOF is not a prompt.
	if submits := f.Fake.latest().submitRequests(); len(submits) != 1 {
		t.Fatalf("host submits = %q, want exactly one prompt", promptTexts(submits))
	}
}

// TestAttachRendersThinkingAndToolLifecycleThroughHost runs the event kinds a
// terminal user sees around the text through the real host: thinking marker,
// tool start/end with the call-id → name mapping, compaction, then the reply.
func TestAttachRendersThinkingAndToolLifecycleThroughHost(t *testing.T) {
	factory := &fakeFactory{}
	factory.script = func(h *fakeHost, _ context.Context, _ agenthost.SubmitRequest) {
		h.emit(agenthost.RunStarted{RunID: "run-1", Prompt: "go"})
		h.emit(agenthost.ThinkingDelta{RunID: "run-1", Text: "let me think"})
		h.emit(agenthost.ThinkingDelta{RunID: "run-1", Text: "some more"})
		h.emit(agenthost.TextDelta{RunID: "run-1", Delta: "checking"})
		h.emit(agenthost.ToolStart{RunID: "run-1", ID: "c1", Name: "read", RawArgs: `{"path":"a"}`})
		h.emit(agenthost.ToolEnd{RunID: "run-1", ID: "c1", OK: true, Result: "PARTIAL-RESULT-TEXT"})
		h.emit(agenthost.ToolStart{RunID: "run-1", ID: "c2", Name: "bash"})
		h.emit(agenthost.ToolEnd{RunID: "run-1", ID: "c2", OK: false, Result: "exit 1"})
		h.emit(agenthost.TextDelta{RunID: "run-1", Delta: "done"})
		h.emit(agenthost.TurnEnd{RunID: "run-1", Message: assistantMessage("checkingdone", agentcore.StopReasonEndTurn, "")})
		h.emit(agenthost.Compaction{RunID: "run-1", Ev: agentcore.CompactionEvent{TokensBefore: 1000, TokensAfter: 250, SummarizedCount: 4, KeptCount: 2}})
		h.setRunning(false)
		h.emit(agenthost.Done{RunID: "run-1"})
	}
	f := startTestHost(t, factory)

	stdout, stderr, code := attachAndRead(t, f.Dir, "go\n/exit\n", nil)
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, stderr)
	}
	for _, want := range []string{
		// The tool marker broke the line itself: "checking" has no trailing newline.
		"… checking\n  ⚙ read\n",
		"  ⚙ read → ok\n",
		"  ⚙ bash → error\n",
		// Text arriving after the tool lines continues on a fresh line.
		"  ⚙ bash → error\ndone",
		"  [compacted 1000 → 250 tokens]\n",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("transcript missing %q: %q", want, stdout)
		}
	}
	if strings.Contains(stdout, "PARTIAL-RESULT-TEXT") {
		t.Fatalf("a tool result leaked into the transcript: %q", stdout)
	}
	if strings.Contains(stdout, "let me think") {
		t.Fatalf("thinking text was rendered verbatim: %q", stdout)
	}
	if strings.Count(stdout, "… ") != 1 {
		t.Fatalf("thinking marker drawn %d times, want 1: %q", strings.Count(stdout, "… "), stdout)
	}
	if strings.Contains(stdout, "checkingchecking") {
		t.Fatalf("text was duplicated: %q", stdout)
	}
}

// TestAttachRendersInBandTurnOutcome covers the tail of a turn that did not
// simply end: a provider failure is reported in-band (the turn is persisted, so
// it is not a transport error) with its own message, and a truncated turn shows
// why it stopped.
func TestAttachRendersInBandTurnOutcome(t *testing.T) {
	t.Run("failed-turn", func(t *testing.T) {
		factory := &fakeFactory{}
		factory.script = func(h *fakeHost, _ context.Context, _ agenthost.SubmitRequest) {
			h.emit(agenthost.RunStarted{RunID: "run-1", Prompt: "go"})
			h.emit(agenthost.TextDelta{RunID: "run-1", Delta: "partial answer"})
			h.emit(agenthost.TurnEnd{RunID: "run-1", Message: assistantMessage("partial answer", agentcore.StopReasonError, "provider exploded")})
			h.setRunning(false)
			h.emit(agenthost.Done{RunID: "run-1"})
		}
		f := startTestHost(t, factory)

		stdout, stderr, code := attachAndRead(t, f.Dir, "go\n/exit\n", nil)
		if code != 0 {
			t.Fatalf("exit = %d, stderr = %q", code, stderr)
		}
		if !strings.Contains(stdout, "partial answer") {
			t.Fatalf("partial text of a failed turn was dropped: %q", stdout)
		}
		if !strings.Contains(stdout, "[error: provider exploded]") {
			t.Fatalf("failure reason not reported: %q", stdout)
		}
		if stderr != "" {
			t.Fatalf("an in-band failure was reported as a transport error: %q", stderr)
		}
	})

	t.Run("truncated-turn", func(t *testing.T) {
		factory := &fakeFactory{}
		factory.script = func(h *fakeHost, _ context.Context, _ agenthost.SubmitRequest) {
			h.emit(agenthost.RunStarted{RunID: "run-1", Prompt: "go"})
			h.emit(agenthost.TextDelta{RunID: "run-1", Delta: "cut sh"})
			h.emit(agenthost.TurnEnd{RunID: "run-1", Message: assistantMessage("cut sh", agentcore.StopReasonLength, "")})
			h.setRunning(false)
			h.emit(agenthost.Done{RunID: "run-1"})
		}
		f := startTestHost(t, factory)

		stdout, stderr, code := attachAndRead(t, f.Dir, "go\n/exit\n", nil)
		if code != 0 {
			t.Fatalf("exit = %d, stderr = %q", code, stderr)
		}
		if !strings.Contains(stdout, "[length]") {
			t.Fatalf("truncated turn not reported: %q", stdout)
		}
		if strings.Contains(stdout, "[error") {
			t.Fatalf("a truncated turn was reported as an error: %q", stdout)
		}
	})
}

// TestAttachRendersDoneErrorAndSaveWarning covers the two facts the done event
// carries (§4.4): a failed run (ERR_RUN_FAILED 1019) and a persistence failure
// (ERR_PERSIST_FAILED 1020). Neither is a transport error.
func TestAttachRendersDoneErrorAndSaveWarning(t *testing.T) {
	t.Run("done-error", func(t *testing.T) {
		factory := &fakeFactory{}
		factory.script = func(h *fakeHost, _ context.Context, _ agenthost.SubmitRequest) {
			h.emit(agenthost.RunStarted{RunID: "run-1", Prompt: "go"})
			h.emit(agenthost.TextDelta{RunID: "run-1", Delta: "half"})
			h.emit(agenthost.TurnEnd{RunID: "run-1", Message: assistantMessage("half", agentcore.StopReasonEndTurn, "")})
			h.setRunning(false)
			h.emit(agenthost.Done{RunID: "run-1", Err: errors.New("provider stream died")})
		}
		f := startTestHost(t, factory)

		stdout, stderr, code := attachAndRead(t, f.Dir, "go\n/exit\n", nil)
		if code != 0 {
			t.Fatalf("exit = %d, stderr = %q", code, stderr)
		}
		if !strings.Contains(stdout, "[error: provider stream died]") {
			t.Fatalf("done error not reported: %q", stdout)
		}
		if stderr != "" {
			t.Fatalf("a run failure was reported as a transport error: %q", stderr)
		}
	})

	t.Run("save-warning", func(t *testing.T) {
		factory := &fakeFactory{}
		factory.script = func(h *fakeHost, _ context.Context, _ agenthost.SubmitRequest) {
			h.emit(agenthost.RunStarted{RunID: "run-1", Prompt: "go"})
			h.emit(agenthost.TextDelta{RunID: "run-1", Delta: "answer"})
			h.emit(agenthost.TurnEnd{RunID: "run-1", Message: assistantMessage("answer", agentcore.StopReasonEndTurn, "")})
			h.setRunning(false)
			h.emit(agenthost.Done{RunID: "run-1", SaveWarning: errors.New("disk full")})
		}
		f := startTestHost(t, factory)

		stdout, stderr, code := attachAndRead(t, f.Dir, "go\n/exit\n", nil)
		if code != 0 {
			t.Fatalf("exit = %d, stderr = %q", code, stderr)
		}
		if !strings.Contains(stdout, "[save failed: session save failed: disk full]") {
			t.Fatalf("save warning not reported: %q", stdout)
		}
		if strings.Contains(stdout, "[error") {
			t.Fatalf("a save warning was reported as a run failure: %q", stdout)
		}
	})
}

// TestAttachRendersNoticeThroughHost pins the session-scoped notice line through
// the real host: a notice is drawn on its own line and does not disturb the
// turn's text.
func TestAttachRendersNoticeThroughHost(t *testing.T) {
	factory := &fakeFactory{}
	factory.script = func(h *fakeHost, _ context.Context, _ agenthost.SubmitRequest) {
		h.emit(agenthost.Notice{Rev: 2, Text: "hook blocked something"})
		h.emit(agenthost.RunStarted{RunID: "run-1", Prompt: "go"})
		h.emit(agenthost.TextDelta{RunID: "run-1", Delta: "reply"})
		h.emit(agenthost.TurnEnd{RunID: "run-1", Message: assistantMessage("reply", agentcore.StopReasonEndTurn, "")})
		h.setRunning(false)
		h.emit(agenthost.Done{RunID: "run-1"})
	}
	f := startTestHost(t, factory)

	stdout, stderr, code := attachAndRead(t, f.Dir, "go\n/exit\n", nil)
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, "hook blocked something") {
		t.Fatalf("notice line missing: %q", stdout)
	}
	if !strings.Contains(stdout, "reply") {
		t.Fatalf("reply missing after the notice: %q", stdout)
	}
}

// promptTexts flattens the prompts a fake host received, for failure messages.
func promptTexts(reqs []agenthost.SubmitRequest) []string {
	out := make([]string, 0, len(reqs))
	for _, r := range reqs {
		out = append(out, promptText(r))
	}
	return out
}
