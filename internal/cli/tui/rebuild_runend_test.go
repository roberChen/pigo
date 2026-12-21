package tui

// Regression tests for the run state a full rebuild settles when the
// authoritative snapshot names no live run (resync.go applyRebuildSnapshot,
// model.go endRunState/resumeOperatorInput, spec-host-standard-interface §7.2,
// TC-TUI-006, TC-TUI-014).
//
// The defect these pin: a rebuild replaces the transcript with the host's
// committed history plus the unfinished turn's tail, and the stream the old
// transcript was built from may have dropped the run's Done frame on the way. A
// front-end still showing that run — spinner turning, an ask or permission panel
// open — kept showing it forever, because nothing else ever arrives to clear it.
// The snapshot is authoritative about what the host has in flight: no Tail, or a
// Tail whose RunID is empty, means no run is live at that point in the stream, so
// the state must end the way a clean Done ends it — an open ask released with the
// answers its panel holds, an open permission panel denied and closed, running
// dropped, spinner parked, the operator reader re-armed — without inventing a
// "Run ended" line the snapshot does not support.
//
// The fix must stay scoped: a live tail (RunID non-empty) keeps or re-arms the
// run and leaves an open panel alone, a later RunStarted frame re-arms the state,
// a background sub-agent the host still reports survives, and a local host (no
// Rebuilds capability) never reaches this path at all.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostremote"
)

// newRebuildChannelHarness builds a sized, banner-stripped model over a
// rebuild-capable host bound to the operator channels Run installs, so a rebuild
// can release a panel that a real Prompter/Approver call opened.
func newRebuildChannelHarness(t *testing.T) (*testHarness, *rebuildHost, *OperatorChannels) {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	host := &rebuildHost{fakeHost: &fakeHost{}, rebuilds: make(chan agenthost.RebuildSnapshot, 1)}
	chans := NewOperatorChannels()
	m := NewModel(Options{}, host, nil, chans.ask).withPermissionChannel(chans.perm)
	stripBanner(&m)
	h := newTestHarnessForModel(t, m)
	h.resize(100, 30)
	return h, host, chans
}

// nonBannerTexts returns the raw text of every transcript block except the
// banner, which a rebuild always re-renders. Comparing it against the history
// the snapshot carried is the assertion that the rebuild produced exactly the
// authoritative turns and nothing else (no kept stale turn, no invented line).
func nonBannerTexts(m Model) []string {
	var out []string
	for _, b := range m.transcript.blocks {
		if b.role == roleBanner {
			continue
		}
		out = append(out, b.text)
	}
	return out
}

// requireTranscriptIsExactly fails unless the rebuilt transcript is the banner
// followed by exactly the blocks the committed history produces.
func requireTranscriptIsExactly(t *testing.T, m Model, want ...string) {
	t.Helper()
	if n := countRoleBlocks(m, roleBanner); n != 1 {
		t.Errorf("rebuilt transcript holds %d banner blocks, want 1", n)
	}
	if got := nonBannerTexts(m); !slices.Equal(got, want) {
		t.Errorf("rebuilt transcript blocks = %q, want %q exactly", got, want)
	}
}

// requireNoRunEndedLine fails when the rebuild wrote the line a failed Done
// writes: a snapshot carries no error to report, so "Run ended" is invented
// output. Both the raw transcript and the painted frame are checked.
func requireNoRunEndedLine(t *testing.T, transcript, screen string) {
	t.Helper()
	if strings.Contains(transcript, "Run ended") {
		t.Errorf("a tail-less rebuild invented a \"Run ended\" line in the transcript:\n%s", transcript)
	}
	if strings.Contains(screen, "Run ended") {
		t.Errorf("a tail-less rebuild invented a \"Run ended\" line in the painted frame:\n%s", screen)
	}
}

// lastBlockIndex returns the index of the last transcript block of the given
// role, or -1 when there is none. A rebuilt transcript carries the committed
// history first, so the unfinished turn's live block is the last one of its role.
func lastBlockIndex(blocks []transcriptBlock, role blockRole) int {
	for i := len(blocks) - 1; i >= 0; i-- {
		if blocks[i].role == role {
			return i
		}
	}
	return -1
}

// requireIdle fails unless the model is not running and its spinner is parked.
func requireIdle(t *testing.T, m Model, what string) {
	t.Helper()
	if m.running {
		t.Errorf("%s: the model is still running", what)
	}
	if m.spinner.running {
		t.Errorf("%s: the spinner is still turning", what)
	}
	if m.spinner.pinned != "" {
		t.Errorf("%s: the spinner is still pinned to %q", what, m.spinner.pinned)
	}
}

// requireRunning fails unless the model and its spinner are live.
func requireRunning(t *testing.T, m Model, what string) {
	t.Helper()
	if !m.running {
		t.Errorf("%s: the model is not running", what)
	}
	if !m.spinner.running {
		t.Errorf("%s: the spinner is not turning", what)
	}
}

// collectedMsgs is the message stream one executed resume command produces:
// the model's own resumeOperatorInput returns a batch (the re-armed ask/permission
// reader plus the composer's focus), so the batch is expanded and every child
// command is run on its own goroutine and its message forwarded.
type collectedMsgs struct {
	ch      chan tea.Msg
	stopped chan struct{}
}

// runResumeCommand starts cmd (and, when it is a tea.Batch, every child command
// it carries) and forwards each resulting message. A blocking reader command is
// expected — that is the point of re-arming it — so the caller only ever waits
// with a deadline.
func runResumeCommand(cmd tea.Cmd) *collectedMsgs {
	out := &collectedMsgs{ch: make(chan tea.Msg, 16), stopped: make(chan struct{})}
	var run func(tea.Cmd)
	run = func(c tea.Cmd) {
		if c == nil {
			return
		}
		go func() {
			msg := c()
			if batch, ok := msg.(tea.BatchMsg); ok {
				for _, sub := range batch {
					run(sub)
				}
				return
			}
			if msg == nil {
				return
			}
			select {
			case out.ch <- msg:
			case <-out.stopped:
			}
		}()
	}
	run(cmd)
	return out
}

// close stops forwarding so a still-blocked reader goroutine can exit when its
// channel is drained at the end of the test.
func (c *collectedMsgs) close() { close(c.stopped) }

// next waits for the next forwarded message.
func (c *collectedMsgs) next(t *testing.T) tea.Msg {
	t.Helper()
	select {
	case msg := <-c.ch:
		return msg
	case <-time.After(5 * time.Second):
		t.Fatal("the re-armed operator reader delivered nothing: a request sent after the rebuild never reached the UI")
		return nil
	}
}

// TestTailLessRebuildEndsStaleRunningModel is the defect regression: the model
// is still showing a run (running, spinner turning, a stale streamed prefix the
// rebuild no longer carries) because the run's Done was among the frames the
// rebuild replaced. The snapshot has no unfinished turn, so the run must end the
// way a clean Done ends it — idle, spinner parked, no invented output, the
// transcript exactly banner + history, the meter reset — and no command may be
// invented for an idle or panel-less model.
func TestTailLessRebuildEndsStaleRunningModel(t *testing.T) {
	history := agentcore.MessageList{userText("committed prompt"), assistantText("committed answer")}

	t.Run("through the RebuildReady fence", func(t *testing.T) {
		h, host := newRebuildHarness(t)
		// The model is mid-run: the run's Done was lost with the other frames.
		h.apply(hostEventMsg{ev: agenthost.RunStarted{}})
		h.apply(textDeltaMsg{delta: "stale prefix"})
		requireRunning(t, h.m, "precondition")
		if h.m.ctxMeter.streamBytes == 0 {
			t.Fatal("precondition: the live prefix did not reach the context meter")
		}

		deliverRebuild(h, host, agenthost.RebuildSnapshot{History: history, Tail: nil})

		requireIdle(t, h.m, "tail-less rebuild of a stale running model")
		requireNoRunEndedLine(t, h.transcript(), h.screenText())
		requireTranscriptIsExactly(t, h.m, "committed prompt", "committed answer")
		if got := h.m.ctxMeter.streamBytes; got != 0 {
			t.Errorf("context meter streamed bytes after a tail-less rebuild = %d, want 0 (the stale prefix is gone)", got)
		}
		if strings.Contains(h.transcript(), "stale prefix") {
			t.Errorf("the stale streamed prefix survived the rebuild:\n%s", h.transcript())
		}
		// The settled conversation is what the screen paints now, with no working
		// spinner line above the composer.
		if got := h.screenText(); !strings.Contains(got, "committed answer") {
			t.Errorf("rebuilt frame lost the committed history:\n%s", got)
		}
		if got := h.screenText(); strings.Contains(got, "Waiting for your answer") {
			t.Errorf("rebuilt frame still paints a waiting panel:\n%s", got)
		}
	})

	t.Run("no spurious command is invented", func(t *testing.T) {
		h, _ := newRebuildHarness(t)
		// Nothing is running and no panel is open: the no-op path through the
		// tail-less branch must schedule nothing at all (no spinner, no focus, no
		// reset command), or an idle model would churn on every rebuild.
		idleNext, idleCmd := h.m.applyRebuildSnapshot(agenthost.RebuildSnapshot{History: history})
		h.m = idleNext
		if idleCmd != nil {
			t.Errorf("an idle tail-less rebuild returned a command, want nil")
		}
		requireIdle(t, h.m, "idle rebuild")
		requireTranscriptIsExactly(t, h.m, "committed prompt", "committed answer")

		// The same holds for a stale running model with no panel open: ending the
		// state needs no reader re-arm, so the rebuild still schedules nothing.
		h.apply(hostEventMsg{ev: agenthost.RunStarted{}})
		h.apply(textDeltaMsg{delta: "stale prefix"})
		next, cmd := h.m.applyRebuildSnapshot(agenthost.RebuildSnapshot{History: history})
		h.m = next
		if cmd != nil {
			t.Errorf("a tail-less rebuild of a panel-less model returned a command, want nil")
		}
		requireIdle(t, h.m, "stale running rebuild")
		requireNoRunEndedLine(t, h.transcript(), h.screenText())
	})
}

// TestTailLessRebuildReleasesAnOpenAskPanel pins the ask half of the release: a
// question the host's tool is still parked on must be answered with the answers
// its panel holds (one zero answer per question, not an empty slice and not a
// fabricated selection) so the blocked asker returns instead of hanging, the
// panel closes, the pinned "waiting" spinner parks, and the ask reader is
// re-armed so the next question still reaches the UI.
func TestTailLessRebuildReleasesAnOpenAskPanel(t *testing.T) {
	h, _, chans := newRebuildChannelHarness(t)
	h.apply(hostEventMsg{ev: agenthost.RunStarted{}})

	questions := []agentcore.AskQuestion{
		{Question: "which database?", Options: []string{"postgres", "sqlite"}},
		{Question: "why?"},
	}
	released := make(chan agentcore.AskResponse, 1)
	releasedErr := make(chan error, 1)
	go func() {
		resp, err := chans.Prompter().Ask(context.Background(), agentcore.AskRequest{Questions: questions})
		released <- resp
		releasedErr <- err
	}()
	// Deliver the question the way the bridge does: read it off the operator
	// channels the reader waitAsk arms, then fold it into the panel.
	asked, ok := h.m.waitAsk()().(questionAskedMsg)
	if !ok {
		t.Fatal("the operator channel did not deliver the question request")
	}
	h.apply(asked)
	if h.m.ask == nil {
		t.Fatal("precondition: the ask panel did not open")
	}
	requireRunning(t, h.m, "precondition")

	next, cmd := h.m.applyRebuildSnapshot(agenthost.RebuildSnapshot{
		History: agentcore.MessageList{userText("committed prompt"), assistantText("committed answer")},
	})
	h.m = next

	if cmd == nil {
		t.Error("releasing an open ask panel returned no command: the ask reader was never re-armed")
	}
	if h.m.ask != nil {
		t.Error("the ask panel outlived the run the snapshot ended")
	}
	requireIdle(t, h.m, "tail-less rebuild with an ask panel open")
	requireNoRunEndedLine(t, h.transcript(), h.screenText())
	requireTranscriptIsExactly(t, h.m, "committed prompt", "committed answer")

	// The blocked asker is released with the answers the panel held: one empty
	// answer per question (the panel starts with a zero answer per question, not
	// an empty slice), so a caller that indexes Answers by question does not
	// panic and sees that nothing was chosen.
	select {
	case err := <-releasedErr:
		if err != nil {
			t.Errorf("the released Prompter.Ask returned error %v, want the buffered answer", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the blocked Prompter.Ask was never released by the rebuild")
	}
	got := <-released
	if len(got.Answers) != len(questions) {
		t.Fatalf("released ask response has %d answers, want one per question (%d): %+v", len(got.Answers), len(questions), got.Answers)
	}
	for i, ans := range got.Answers {
		if len(ans.Selected) != 0 || ans.Text != "" {
			t.Errorf("released answer %d = %+v, want the empty answer the panel held", i, ans)
		}
	}

	// The reader was paused while the panel was open, so the returned command is
	// what re-arms it: a request sent after the rebuild must reach the UI.
	delivered := runResumeCommand(cmd)
	defer delivered.close()
	secondDone := make(chan agentcore.AskResponse, 1)
	secondErr := make(chan error, 1)
	go func() {
		resp, err := chans.Prompter().Ask(context.Background(), agentcore.AskRequest{
			Questions: []agentcore.AskQuestion{{Question: "still there?", Options: []string{"yes", "no"}}},
		})
		secondDone <- resp
		secondErr <- err
	}()
	for {
		msg := delivered.next(t)
		second, ok := msg.(questionAskedMsg)
		if !ok {
			// The batch also carries the composer focus (a cursor blink); only the
			// re-armed reader can deliver a question.
			continue
		}
		if len(second.questions) != 1 || second.questions[0].Question != "still there?" {
			t.Fatalf("re-armed reader delivered %+v, want the second question", second.questions)
		}
		second.reply <- agentcore.AskResponse{Answers: []agentcore.AskAnswer{{Selected: []string{"yes"}}}}
		break
	}
	select {
	case err := <-secondErr:
		if err != nil {
			t.Fatalf("the second Prompter.Ask failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the second Prompter.Ask never returned after its answer was sent")
	}
	if resp := <-secondDone; len(resp.Answers) != 1 || !slices.Equal(resp.Answers[0].Selected, []string{"yes"}) {
		t.Errorf("second ask response = %+v, want the operator's selection", resp)
	}
}

// TestTailLessRebuildDeniesAnOpenPermissionPanel is the permission half: the
// panel must be closed with the zero decision — a denial — never an allow for a
// run that is over, and the shared operator reader must be re-armed so a later
// request (which may still allow) still reaches the UI. A blocked Approver must
// return instead of hanging on a panel that no longer exists.
func TestTailLessRebuildDeniesAnOpenPermissionPanel(t *testing.T) {
	h, _, chans := newRebuildChannelHarness(t)
	h.apply(hostEventMsg{ev: agenthost.RunStarted{}})

	decided := make(chan agenthost.PermissionDecision, 1)
	decidedErr := make(chan error, 1)
	go func() {
		dec, err := chans.Approver().ApproveTool(context.Background(), agenthost.PermissionRequest{
			ToolName: "bash", InputPreview: "rm -rf build",
		})
		decided <- dec
		decidedErr <- err
	}()
	asked, ok := h.m.waitAsk()().(permissionAskedMsg)
	if !ok {
		t.Fatal("the operator channel did not deliver the permission request")
	}
	h.apply(asked)
	if h.m.permission == nil {
		t.Fatal("precondition: the permission panel did not open")
	}
	requireRunning(t, h.m, "precondition")

	next, cmd := h.m.applyRebuildSnapshot(agenthost.RebuildSnapshot{
		History: agentcore.MessageList{userText("committed prompt")},
	})
	h.m = next

	if cmd == nil {
		t.Error("releasing an open permission panel returned no command: the operator reader was never re-armed")
	}
	if h.m.permission != nil {
		t.Error("the permission panel outlived the run the snapshot ended")
	}
	requireIdle(t, h.m, "tail-less rebuild with a permission panel open")
	requireNoRunEndedLine(t, h.transcript(), h.screenText())
	requireTranscriptIsExactly(t, h.m, "committed prompt")

	select {
	case err := <-decidedErr:
		if err != nil {
			t.Errorf("the released ApproveTool returned error %v, want the zero decision", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the blocked ApproveTool was never released by the rebuild")
	}
	got := <-decided
	if got.Allow || got.Always {
		t.Fatalf("released permission decision = %+v, want the zero (deny) decision: a run that is over must never release an allow", got)
	}
	if got != (agenthost.PermissionDecision{}) {
		t.Errorf("released permission decision = %+v, want the zero PermissionDecision", got)
	}

	// Positive control for the re-arm: the returned command reads the shared
	// operator channels again, so a later request opens its panel and can still
	// be allowed.
	delivered := runResumeCommand(cmd)
	defer delivered.close()
	secondDecided := make(chan agenthost.PermissionDecision, 1)
	secondErr := make(chan error, 1)
	go func() {
		dec, err := chans.Approver().ApproveTool(context.Background(), agenthost.PermissionRequest{
			ToolName: "write", InputPreview: "write a.txt",
		})
		secondDecided <- dec
		secondErr <- err
	}()
	for {
		msg := delivered.next(t)
		second, ok := msg.(permissionAskedMsg)
		if !ok {
			continue
		}
		if second.req.ToolName != "write" {
			t.Fatalf("re-armed reader delivered request for %q, want the write call", second.req.ToolName)
		}
		second.reply <- agenthost.PermissionDecision{Allow: true}
		break
	}
	select {
	case err := <-secondErr:
		if err != nil {
			t.Fatalf("the second ApproveTool failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the second ApproveTool never returned after its decision was sent")
	}
	if dec := <-secondDecided; !dec.Allow {
		t.Errorf("second permission decision = %+v, want the operator's allow", dec)
	}
}

// TestTailWithoutRunKeepsItsContentAndEndsTheRun pins the empty-RunID half of
// the contract (agenthost.TurnTail.RunID): a tail with text and tools but no run
// id is still the host's authoritative state, so its reasoning, answer and tool
// card are restored once (in live-stream order) — but no run is live, so the
// front-end that was showing one ends it, and the meter counts exactly the
// settled tail.
func TestTailWithoutRunKeepsItsContentAndEndsTheRun(t *testing.T) {
	h, host := newRebuildHarness(t)
	h.apply(hostEventMsg{ev: agenthost.RunStarted{}})
	h.apply(textDeltaMsg{delta: "stale prefix"})
	requireRunning(t, h.m, "precondition")

	deliverRebuild(h, host, agenthost.RebuildSnapshot{
		History: agentcore.MessageList{userText("committed prompt"), assistantText("committed answer")},
		Tail: &agenthost.TurnTail{
			Thinking: "settled thought",
			Text:     "settled text",
			Tools: []agenthost.TurnTailTool{{
				ID: "call-7", Name: "read", Input: map[string]any{"path": "a.go"}, Status: "done", Result: "preview ok",
			}},
		},
	})

	requireIdle(t, h.m, "tail without a run id")
	requireNoRunEndedLine(t, h.transcript(), h.screenText())
	if got := liveThinkingText(h.m); got != "settled thought" {
		t.Errorf("live thinking text = %q, want the settled tail's thought exactly once", got)
	}
	if got := liveAssistantText(h.m); got != "settled text" {
		t.Errorf("live assistant text = %q, want the settled tail's text exactly once", got)
	}
	if strings.Contains(h.transcript(), "stale prefix") {
		t.Errorf("the stale streamed prefix was kept beside the authoritative tail:\n%s", h.transcript())
	}
	// Live-stream block order: reasoning first, then the answer, then the tool
	// card. The committed history carries an assistant answer of its own, so the
	// tail's live block is the LAST assistant block, not the first.
	thinking := blockIndex(h.m.transcript.blocks, roleThinking)
	assistant := lastBlockIndex(h.m.transcript.blocks, roleAssistant)
	tool := lastBlockIndex(h.m.transcript.blocks, roleTool)
	if thinking < 0 || assistant < 0 || tool < 0 {
		t.Fatalf("rebuilt transcript is missing a tail block: thinking=%d assistant=%d tool=%d", thinking, assistant, tool)
	}
	if thinking > assistant || assistant > tool {
		t.Errorf("tail block order = thinking %d, assistant %d, tool %d; want reasoning, then the answer, then tool cards", thinking, assistant, tool)
	}
	card, ok := h.m.toolCards["call-7"]
	if !ok {
		t.Fatal("the tail's finished tool card is missing from the model")
	}
	if card.state != cardSuccess {
		t.Errorf("tail tool card state = %v, want the finished card", card.state)
	}
	if got, want := h.m.ctxMeter.streamBytes, len([]rune("settled text")); got != want {
		t.Errorf("context meter streamed bytes = %d, want %d (the settled tail's text, not the stale prefix)", got, want)
	}
	for _, want := range []string{"committed prompt", "committed answer", "settled thought", "settled text", "preview ok"} {
		if !strings.Contains(h.screenText(), want) {
			t.Errorf("rebuilt frame is missing %q:\n%s", want, h.screenText())
		}
	}
}

// TestLiveTailRebuildLeavesRunStateAndPanelsAlone is the other side of the
// run-state rule: a snapshot whose tail names a live run says the host still has
// a turn in flight, so a front-end already showing that run keeps it (and keeps
// an overlay the operator has open — the panel is not ended, denied or
// answered), while a front-end that did not know the run re-arms it exactly the
// way a RunStarted frame does.
func TestLiveTailRebuildLeavesRunStateAndPanelsAlone(t *testing.T) {
	t.Run("running with an open panel keeps both", func(t *testing.T) {
		h, _, _ := newRebuildChannelHarness(t)
		h.apply(hostEventMsg{ev: agenthost.RunStarted{}})

		// The panel is open on a request the operator has not answered yet. Its
		// reply channel is the one a blocked asker is waiting on: the rebuild must
		// neither answer it nor close the panel while the run is live.
		reply := make(chan agentcore.AskResponse, 1)
		h.m.ask = newAskPrompt([]agentcore.AskQuestion{{Question: "still deciding?"}}, reply)
		panel := h.m.ask
		h.m.spinner.pin("Waiting for your answer")

		next, cmd := h.m.applyRebuildSnapshot(agenthost.RebuildSnapshot{
			History: agentcore.MessageList{userText("committed prompt")},
			Tail:    &agenthost.TurnTail{RunID: "run-1", Text: "still streaming"},
		})
		h.m = next
		if cmd != nil {
			t.Errorf("a live-tail rebuild returned a command, want nil (no panel was released)")
		}
		requireRunning(t, h.m, "live-tail rebuild of a running model")
		if h.m.ask != panel {
			t.Error("a live-tail rebuild replaced or closed the operator's open ask panel")
		}
		if h.m.spinner.pinned != "Waiting for your answer" {
			t.Errorf("a live-tail rebuild unpinned the open panel's spinner label (pinned = %q)", h.m.spinner.pinned)
		}
		select {
		case got := <-reply:
			t.Fatalf("a live-tail rebuild answered the operator's open panel with %+v", got)
		default:
		}
		if got := liveAssistantText(h.m); got != "still streaming" {
			t.Errorf("live assistant text = %q, want the live tail restored", got)
		}
	})

	t.Run("idle with a live tail re-arms the run", func(t *testing.T) {
		h, host := newRebuildHarness(t)
		requireIdle(t, h.m, "precondition")

		deliverRebuild(h, host, agenthost.RebuildSnapshot{
			History: agentcore.MessageList{userText("committed prompt")},
			Tail:    &agenthost.TurnTail{RunID: "run-2", Text: "live again"},
		})

		requireRunning(t, h.m, "live-tail rebuild of an idle model")
		if got := liveAssistantText(h.m); got != "live again" {
			t.Errorf("live assistant text = %q, want the tail", got)
		}
		requireNoRunEndedLine(t, h.transcript(), h.screenText())
	})
}

// TestRunStartedAfterTailLessRebuildReArmsTheRun pins the documented recovery:
// ending the stale run is not a latch. A run that begins after the snapshot
// arrives as a normal RunStarted frame after the RebuildReady fence and must
// re-arm the running state and the spinner, and a later tail-less rebuild must
// end it again.
func TestRunStartedAfterTailLessRebuildReArmsTheRun(t *testing.T) {
	h, host := newRebuildHarness(t)
	h.apply(hostEventMsg{ev: agenthost.RunStarted{}})
	deliverRebuild(h, host, agenthost.RebuildSnapshot{
		History: agentcore.MessageList{userText("first turn")},
	})
	requireIdle(t, h.m, "first tail-less rebuild")

	h.apply(hostEventMsg{ev: agenthost.RunStarted{}})
	requireRunning(t, h.m, "RunStarted after the tail-less rebuild")
	if !h.m.spinner.running {
		t.Fatal("RunStarted after a tail-less rebuild left the spinner parked")
	}

	// The state is not latched either way: another tail-less rebuild ends the new
	// run just as it ended the first.
	deliverRebuild(h, host, agenthost.RebuildSnapshot{
		Generation: 2,
		History:    agentcore.MessageList{userText("first turn"), assistantText("its answer")},
	})
	requireIdle(t, h.m, "second tail-less rebuild")
	requireNoRunEndedLine(t, h.transcript(), h.screenText())
	requireTranscriptIsExactly(t, h.m, "first turn", "its answer")
}

// TestTailLessRebuildSettlesSubAgentRows pins the panel half of the run end: a
// sub-agent row whose child the live registry no longer reports belonged to the
// run that just ended (or to one whose frames were dropped) and is dropped, while
// a background child the host still reports outlives the run and keeps its row.
func TestTailLessRebuildSettlesSubAgentRows(t *testing.T) {
	t.Run("unreported row is retired", func(t *testing.T) {
		h, host := newRebuildHarness(t)
		h.apply(hostEventMsg{ev: agenthost.RunStarted{}})
		h.apply(subagentProgressMsg{id: "sa-1", desc: "foreground child", activity: "Thinking"})
		if h.m.subagents.active() != 1 {
			t.Fatalf("precondition: sub-agent rows = %d, want 1", h.m.subagents.active())
		}

		deliverRebuild(h, host, agenthost.RebuildSnapshot{
			History: agentcore.MessageList{userText("committed prompt")},
		})

		if got := h.m.subagents.active(); got != 0 {
			t.Errorf("sub-agent rows after a tail-less rebuild = %d, want 0 (the host reports no live child)", got)
		}
		if _, ok := h.m.subagents.byID["sa-1"]; ok {
			t.Error("the unreported sub-agent row survived the tail-less rebuild")
		}
		requireIdle(t, h.m, "tail-less rebuild with a sub-agent row open")
	})

	t.Run("background child the host reports survives", func(t *testing.T) {
		h, host := newRebuildHarness(t)
		host.subAgents = []agenthost.SubAgentSnapshot{{
			ID: "bg-1", Desc: "background child", Activity: "Thinking", Tokens: 420,
		}}
		h.apply(hostEventMsg{ev: agenthost.RunStarted{}})
		h.apply(subagentProgressMsg{id: "bg-1", desc: "background child", activity: "Thinking"})
		h.apply(subagentProgressMsg{id: "sa-2", desc: "foreground child", activity: "Reading"})
		if h.m.subagents.active() != 2 {
			t.Fatalf("precondition: sub-agent rows = %d, want 2", h.m.subagents.active())
		}

		deliverRebuild(h, host, agenthost.RebuildSnapshot{
			History: agentcore.MessageList{userText("committed prompt")},
		})

		requireIdle(t, h.m, "tail-less rebuild with a background child")
		if _, ok := h.m.subagents.byID["bg-1"]; !ok {
			t.Error("the tail-less rebuild retired a background child the host still reports")
		}
		if _, ok := h.m.subagents.byID["sa-2"]; ok {
			t.Error("the tail-less rebuild kept a row the host no longer reports")
		}
		if got := h.m.subagents.active(); got != 1 {
			t.Errorf("sub-agent rows after the rebuild = %d, want 1 (the background child)", got)
		}
		requireNoRunEndedLine(t, h.transcript(), h.screenText())
	})
}

// TestLocalHostRebuildFenceNeverEndsALocalRun pins the local half of the
// contract (TC-TUI-001: zero regression on the local path): a host without the
// optional Rebuilds capability never reaches applyRebuildSnapshot, so even a
// stray RebuildReady frame — or an overflow resync — cannot end a local run,
// close its panel or answer its asker. The local model owns the runtime, so the
// frames it watched are the only truth it has.
func TestLocalHostRebuildFenceNeverEndsALocalRun(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	host := &fakeHost{}
	chans := NewOperatorChannels()
	m := NewModel(Options{}, host, nil, chans.ask).withPermissionChannel(chans.perm)
	stripBanner(&m)
	h := newTestHarnessForModel(t, m)
	h.resize(100, 30)
	if h.m.rebuildCh != nil {
		t.Fatalf("a model over a host without Rebuilds() got a rebuild channel")
	}

	h.apply(hostEventMsg{ev: agenthost.RunStarted{}})
	h.m.transcript.addUser("local prompt")
	reply := make(chan agentcore.AskResponse, 1)
	h.m.ask = newAskPrompt([]agentcore.AskQuestion{{Question: "local question?"}}, reply)
	requireRunning(t, h.m, "precondition")

	h.apply(hostEventMsg{ev: agenthost.RebuildReady{Generation: 1}})

	requireRunning(t, h.m, "a stray RebuildReady frame on a local model")
	if h.m.ask == nil {
		t.Error("a stray RebuildReady frame closed a local run's ask panel")
	}
	select {
	case got := <-reply:
		t.Errorf("a stray RebuildReady frame answered a local run's ask panel with %+v", got)
	default:
	}
	if !strings.Contains(h.transcript(), "local prompt") {
		t.Errorf("a stray RebuildReady frame reset a local transcript:\n%s", h.transcript())
	}
}

// TestResumeCommandReturnsNothingWithoutAPanel pins resumeOperatorInput's guard:
// only a released panel owes the operator a re-armed reader and the composer
// focus, so the ordinary run end (and the idle rebuild) schedules neither. The
// command list itself is asserted rather than a batch, because an empty batch is
// indistinguishable from no command once tea.Batch compacts it.
func TestResumeCommandReturnsNothingWithoutAPanel(t *testing.T) {
	h, _, _ := newRebuildChannelHarness(t)
	if cmds := h.m.resumeOperatorInput(false); cmds != nil {
		t.Errorf("resumeOperatorInput(false) = %d commands, want none", len(cmds))
	}
	// With a panel released and the operator channels bound, it owes both the
	// reader re-arm and the composer focus, so the keyboard is usable again.
	h.m.ask = newAskPrompt([]agentcore.AskQuestion{{Question: "q?"}}, make(chan agentcore.AskResponse, 1))
	hadPanel := h.m.endRunState()
	if !hadPanel {
		t.Fatal("endRunState reported no panel for an open ask panel")
	}
	if cmds := h.m.resumeOperatorInput(hadPanel); len(cmds) == 0 {
		t.Error("resumeOperatorInput after releasing an ask panel returned no commands, want the reader and focus")
	}
}

// TestTUIRemoteTailLessRebuildEndsADroppedRun is the defect end to end through
// the real remote stack (hostserver/hostmanager/agenthost, hostclient,
// internal/hostremote and the TUI model): a real run streams a burst larger than
// the adapter's outbound queue while the model is not reading, so the run's Done
// frame is among the frames the adapter drops. The host finishes the turn, so the
// snapshot the overflow forces is authoritative and carries no tail — while the
// model is still showing the run. On that snapshot the model must come back to
// idle with the committed answer exactly once and no invented "Run ended" line.
//
// The socket transport only: the drop and the rebuild happen inside the adapter,
// which is transport-independent, and one wire keeps the test fast. The wait for
// the host to settle the run before the model starts reading is what makes the
// snapshot tail-less rather than a race: the adapter's rebuild cannot start until
// the pump drains its queue, and the pump only drains once the model reads.
func TestTUIRemoteTailLessRebuildEndsADroppedRun(t *testing.T) {
	// The burst must exceed the adapter's outbound queue (eventQueueCap = 1024)
	// plus the 64-slot events channel the pump fills before blocking.
	const burst = 1200

	cwd := t.TempDir()
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)

	burstDone := make(chan struct{})
	chunks := make([]string, 0, burst+2)
	chunks = append(chunks, "hel", "lo")
	var full strings.Builder
	full.WriteString("hello")
	for i := 0; i < burst; i++ {
		chunks = append(chunks, "!")
		full.WriteString("!")
	}
	wantText := full.String()

	factory := &tuiHostFactory{
		newProvider: func() *tuiScriptProvider {
			return &tuiScriptProvider{turns: []tuiTurn{{chunks: chunks, burstDone: burstDone}}}
		},
		tools: func(string) []agentcore.AgentTool { return nil },
	}
	fixture := startTUIHost(t, factory, cwd, home, false)
	client := fixture.connect(t, tuiSocketTransport)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	h, err := hostremote.Open(ctx, hostremote.Options{Client: client, Cwd: cwd})
	if err != nil {
		t.Fatalf("hostremote.Open: %v", err)
	}
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer ccancel()
		_ = h.Close(cctx)
	})

	m := newRemoteTUIModel(t, h, nil)
	if m.rebuildCh == nil {
		t.Fatal("the remote model was not wired to the adapter's Rebuilds() channel")
	}
	before := h.Snapshot().Rev
	m = submitPrompt(t, m, "stream a long answer")

	// Wait for the provider to emit every chunk, then for the host to settle the
	// run, without reading m.h.Events(): the pump fills its 64-slot channel and
	// parks, and the adapter's own queue takes (and drops) the rest of the burst.
	select {
	case <-burstDone:
	case <-time.After(tuiRemotePromptTimeout):
		t.Fatal("the scripted provider never emitted its burst")
	}
	settleDeadline := time.Now().Add(tuiRemotePromptTimeout)
	for {
		snap := h.Snapshot()
		if snap.Rev > before && !snap.Running {
			break
		}
		if time.Now().After(settleDeadline) {
			t.Fatalf("the host never settled the run: rev=%d (was %d) running=%v operation=%q", snap.Rev, before, snap.Running, snap.Operation)
		}
		time.Sleep(2 * time.Millisecond)
	}
	// Everything the client has already received — the run's Done frame included —
	// has now been handed to the adapter's callbacks, so the rebuild the overflow
	// forces will read a host with no run in flight and publish a tail-less
	// snapshot.
	if err := client.FlushEvents(ctx); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("FlushEvents: %v", err)
	}

	var (
		events     []agenthost.Event
		sawFence   bool
		textDeltas int
		wasRunning bool
	)
	deadline := time.After(tuiRemotePromptTimeout)
drive:
	for {
		select {
		case ev, ok := <-m.h.Events():
			if !ok {
				t.Fatalf("host event channel closed before the rebuild fence (frames: %v)", summarizeRebuildFrames(events))
			}
			events = append(events, ev)
			if _, fence := ev.(agenthost.RebuildReady); fence {
				// The model was still showing the run when the fence arrived: its
				// Done was one of the frames the overflow dropped.
				wasRunning = m.running
			}
			next, _ := updateModel(t, m, hostEventMsg{ev: ev})
			m = next
			switch ev.(type) {
			case agenthost.TextDelta:
				textDeltas++
			case agenthost.RebuildReady:
				sawFence = true
				break drive
			}
			// Fail fast if the adapter never rebuilds: the dropped frames are what
			// force it, and no further frame will arrive to hide the miss.
			if textDeltas >= len(chunks) {
				t.Fatalf("the adapter never rebuilt after dropping the burst's tail (frames: %v)", summarizeRebuildFrames(events))
			}
		case <-deadline:
			t.Fatalf("the rebuild did not arrive within %s (frames: %v)", tuiRemotePromptTimeout, summarizeRebuildFrames(events))
		}
	}

	if !sawFence {
		t.Fatalf("no RebuildReady fence was delivered (frames: %v)", summarizeRebuildFrames(events))
	}
	if !wasRunning {
		t.Error("precondition: the model was not still showing the run when the rebuild arrived; the dropped-Done scenario was not reproduced")
	}
	// The overflow really dropped frames: the model saw fewer text deltas than the
	// provider emitted, which is what made the rebuild necessary.
	if textDeltas >= len(chunks) {
		t.Fatalf("the model saw %d of %d text deltas: the overflow path was not exercised", textDeltas, len(chunks))
	}

	requireIdle(t, m, "real tail-less rebuild after a dropped Done")
	requireNoRunEndedLine(t, transcriptText(m.transcript), screenTextOf(m))

	// The committed history carries the finished turn's answer in full, once.
	var answers []string
	for _, b := range m.transcript.blocks {
		if b.role == roleAssistant {
			answers = append(answers, b.text)
		}
	}
	if len(answers) != 1 {
		t.Fatalf("assistant blocks after the rebuild = %d, want 1 (the committed answer): %q", len(answers), answers)
	}
	if answers[0] != wantText {
		if len(answers[0]) > 64 || len(wantText) > 64 {
			t.Fatalf("assistant text after the rebuild = %d bytes, want %d bytes (prefix %q, want prefix %q)",
				len(answers[0]), len(wantText), prefix(answers[0], 16), prefix(wantText, 16))
		}
		t.Fatalf("assistant text after the rebuild = %q, want %q", answers[0], wantText)
	}
	if got := h.Snapshot().Running; got {
		t.Errorf("the host reports a run in flight after the idle snapshot: %v", got)
	}
}
