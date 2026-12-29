package tui

// Tests for the sticky compacting state: failed or aborted attempts keep the
// session gated, ordinary input waits in the prompt FIFO, and only a successful
// compaction (or resolved no-op) releases it. Retry and exit keys remain live.

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// errCompact is the failure a failed attempt reports.
type errCompact string

func (e errCompact) Error() string { return string(e) }

// compactingModel builds a sized model stuck in the compacting state after one
// failed attempt, which is the state the operator actually sits in. The host is
// a fake so the test can see what the model asked it to do.
func compactingModel(t *testing.T) (Model, *fakeHost) {
	t.Helper()
	m := apply(t, newModel(t, testOptions{}), tea.WindowSizeMsg{Width: 80, Height: 24})
	host := &fakeHost{reportText: "session: s\nmessages: 40\n"}
	m.h = host
	m.beginCompact()
	m = apply(t, m, compactDoneMsg{err: errCompact("summarizer down")})
	if !m.compacting.active {
		t.Fatal("the failed attempt should leave the compacting state on")
	}
	return m, host
}

// findCompactDone runs a compaction Cmd and returns the compactDoneMsg it
// produced, unwrapping a batch.
func findCompactDone(t *testing.T, cmd tea.Cmd) compactDoneMsg {
	t.Helper()
	return drainForCompactDone(t, cmd())
}

func drainForCompactDone(t *testing.T, msg tea.Msg) compactDoneMsg {
	t.Helper()
	switch v := msg.(type) {
	case compactDoneMsg:
		return v
	case tea.BatchMsg:
		for _, c := range v {
			if c == nil {
				continue
			}
			if got, ok := tryCompactDone(c()); ok {
				return got
			}
		}
	}
	t.Fatalf("no compactDoneMsg produced, last msg %T", msg)
	return compactDoneMsg{}
}

// tryCompactDone reports whether msg is (or carries) a compactDoneMsg.
func tryCompactDone(msg tea.Msg) (compactDoneMsg, bool) {
	switch v := msg.(type) {
	case compactDoneMsg:
		return v, true
	case tea.BatchMsg:
		for _, c := range v {
			if c == nil {
				continue
			}
			if got, ok := tryCompactDone(c()); ok {
				return got, true
			}
		}
	}
	return compactDoneMsg{}, false
}

// fakeCompactionResult is what the fake host answers a successful compaction
// with: a checkpoint-bearing result the model can file a card for.
func fakeCompactionResult() agenthost.CompactResult {
	ev := agentcore.CompactionEvent{
		Reason: "manual", Attempt: 1, TokensBefore: 90000, TokensAfter: 12000,
		SummarizedCount: 39, KeptCount: 1, Summary: "## Goal\nfolded",
	}
	return agenthost.CompactResult{
		Applied: true,
		Summary: "context compacted: 90,000 → 12,000 tokens, summarized 39 messages, kept 1",
		Event:   &ev,
	}
}

func TestCompactingStateAcceptsPromptDraftAndRetriesWhenEmpty(t *testing.T) {
	m, _ := compactingModel(t)
	m = apply(t, m, typeKey('h'))
	m = apply(t, m, typeKey('i'))
	if got := m.input.Value(); got != "hi" {
		t.Fatalf("waiting composer = %q, want editable draft", got)
	}
	m.input.Clear()
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if !m.running || m.compacting.attempt != 2 || cmd == nil {
		t.Fatalf("empty Enter should retry compaction: running=%v state=%+v cmd=%v", m.running, m.compacting, cmd != nil)
	}
}

// TestCompactingStateAllowsReadOnlyCommands pins the allowlist: a read-only
// command still works while waiting (the operator can inspect the session they
// are stuck in), while anything that replaces the session or sends a prompt is
// refused.
func TestCompactingStateAllowsReadOnlyCommands(t *testing.T) {
	m, host := compactingModel(t)

	// "/" opens a command even though arbitrary typing is refused.
	m = apply(t, m, typeKey('/'))
	for _, r := range "session" {
		m = apply(t, m, typeKey(r))
	}
	if got := m.input.Value(); got != "/session" {
		t.Fatalf("a command should be composable while compacting, composer = %q", got)
	}
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if !strings.Contains(transcriptText(m.transcript), "messages:") {
		t.Errorf("/session should have run:\n%s", transcriptText(m.transcript))
	}
	if !m.compacting.active {
		t.Error("a read-only command must not end the compacting state")
	}

	// /new replaces the session, which is exactly what must not happen here.
	m = m.withInputValue("/new")
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if cmd != nil {
		t.Error("a session-replacing command must not run while compacting")
	}
	if host.newSession != 0 {
		t.Error("/new must not reach the host while compacting")
	}
	if !strings.Contains(transcriptText(m.transcript), "only /status") {
		t.Errorf("the refusal should list what is allowed:\n%s", transcriptText(m.transcript))
	}
	if !m.compacting.active {
		t.Error("a refused command must not end the compacting state")
	}
}

// TestCompactingStateQueuesPromptSubmission verifies waiting input is accepted
// without touching the over-budget context or starting a run.
func TestCompactingStateQueuesPromptSubmission(t *testing.T) {
	m, host := compactingModel(t)
	// The host queues the prompt (the gate is on): it answers SubmitQueued and
	// publishes the queue, which the model mirrors for the preview.
	host.submitRes = agenthost.SubmitResult{State: agenthost.SubmitQueued, QueueID: 1}

	m = m.withInputValue("please keep going")
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if cmd != nil || m.running {
		t.Fatal("a queued prompt must not start a run while compacting")
	}
	if len(host.submitted) != 1 || host.submitted[0].Raw != "please keep going" {
		t.Fatalf("the host did not receive the prompt: %+v", host.submitted)
	}
	m = apply(t, m, hostEventMsg{ev: agenthost.QueueUpdate{Items: []agenthost.QueuedPrompt{
		{ID: 1, Text: "please keep going", Display: "please keep going"},
	}}})
	items := m.queuedPrompts()
	if len(items) != 1 || items[0].Display != "please keep going" {
		t.Fatalf("queued prompts = %+v", items)
	}
	if !strings.Contains(screenTextOf(m), "held until compaction succeeds") {
		t.Fatal("queue should explain that compaction holds delivery")
	}
}

// TestAutoCompactionGateLastsExactlyAsLongAsItsRun pins the ownership rule that
// decides whether the composer is usable: an automatic compaction's retries
// belong to the run loop, so the gate is live while the run is (a retrying
// attempt keeps it) and is released the moment the run ends. Holding it past the
// run is what made the composer look dead — startNextQueuedPrompt refuses while
// the gate is on, so every later prompt sat in a queue nothing would drain.
func TestAutoCompactionGateLastsExactlyAsLongAsItsRun(t *testing.T) {
	m, host := compactingModel(t)
	m.endCompact()
	m.running = true
	m.spinner.begin(time.Now(), "")

	m = apply(t, m, compactionStartMsg{attempt: 1})
	if !m.compacting.active || !m.compacting.automatic {
		t.Fatalf("automatic compaction did not enter the sticky state: %+v", m.compacting)
	}

	// An intermediate failure: the loop will retry on its own, so the gate stays.
	m = apply(t, m, compactionMsg{ev: agentcore.CompactionEvent{
		Attempt: 1, ErrorMessage: context.Canceled.Error(), Retrying: true,
	}})
	if !m.running || !m.compacting.active {
		t.Fatalf("gate should survive while the loop is still retrying: running=%v state=%+v", m.running, m.compacting)
	}
	// Within that window the gate still queues input rather than sending it,
	// because a compaction attempt owns the conversation's message list.
	m = apply(t, m, runEndMsg{err: context.Canceled})
	if m.compacting.active {
		t.Fatalf("a finished run must release the automatic compaction gate: %+v", m.compacting)
	}
	if m.compactingOwnsKeyboard() {
		t.Fatal("the composer is still owned by the compacting state after the run ended")
	}

	// Input now reaches the host instead of disappearing into a queue.
	host.submitRes = agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "run-2"}
	m = m.withInputValue("after compaction")
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if len(host.submitted) != 1 || host.submitted[0].Raw != "after compaction" {
		t.Fatalf("input after a finished run did not reach the host: %+v", host.submitted)
	}
}

// TestAutoCompactionFinalFailureReleasesGate covers the other terminal path: the
// loop reports a failure it will not retry while the run is still alive. Nothing
// is left to resolve the gate, so it must come down there and then.
func TestAutoCompactionFinalFailureReleasesGate(t *testing.T) {
	m := newModel(t, testOptions{})
	m.running = true
	m = apply(t, m, compactionStartMsg{attempt: 1})
	m = apply(t, m, compactionMsg{ev: agentcore.CompactionEvent{
		Attempt: 1, ErrorMessage: "summarizer down", Retrying: false,
	}})
	if m.compacting.active {
		t.Fatalf("a final automatic failure left the gate on: %+v", m.compacting)
	}
	// The failure is still reported: releasing the gate must not hide what happened.
	var reported bool
	for _, line := range strings.Split(transcriptText(m.transcript), "\n") {
		if strings.Contains(line, "compaction failed") {
			reported = true
			break
		}
	}
	if !reported {
		t.Error("the final failure was not reported in the transcript")
	}
}

func TestAutoCompactionSuccessAndNoOpResolveState(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		m := newModel(t, testOptions{})
		m.running = true
		m = apply(t, m, compactionStartMsg{attempt: 1})
		m = apply(t, m, compactionMsg{ev: agentcore.CompactionEvent{Summary: "checkpoint", Attempt: 1}})
		if m.compacting.active {
			t.Fatal("successful automatic compaction stayed sticky")
		}
	})
	t.Run("no-op", func(t *testing.T) {
		m := newModel(t, testOptions{})
		m.running = true
		m = apply(t, m, compactionStartMsg{attempt: 1})
		m = apply(t, m, runEndMsg{})
		if m.compacting.active {
			t.Fatal("clean run end should resolve automatic compaction no-op")
		}
	})
	t.Run("no-op terminal event", func(t *testing.T) {
		m := newModel(t, testOptions{})
		m.running = true
		m = apply(t, m, compactionStartMsg{attempt: 1})
		m = apply(t, m, compactionMsg{ev: agentcore.CompactionEvent{
			Reason: "threshold", TokensBefore: 120, TokensAfter: 120, KeptCount: 3, Attempt: 1,
		}})
		if m.compacting.active {
			t.Fatal("terminal no-op CompactionEvent should resolve automatic compaction")
		}
		found := false
		for _, card := range m.toolCards {
			if card.toolFamily() == compactionCardName && card.input["note"] == "nothing to compact (120 tokens, 3 messages)" {
				found = true
			}
		}
		if !found {
			t.Fatal("no-op terminal event did not produce the nothing-to-compact card note")
		}
	})
}

// TestCompactingStateRetryDiscardsFailedAttempt pins "start over, do not
// continue": a retry after a failure begins from attempt N+1 with the failure
// cleared, and the summarizer runs again over the whole history — the partial
// output of the failed attempt is gone, not appended to.
func TestCompactingStateRetryDiscardsFailedAttempt(t *testing.T) {
	m, host := compactingModel(t)
	host.compactRes = fakeCompactionResult()
	waiting := m.compacting
	if waiting.lastErr == "" {
		t.Fatal("the waiting state should carry the failure")
	}

	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if m.compacting.lastErr != "" {
		t.Errorf("a retry should clear the previous failure, got %q", m.compacting.lastErr)
	}
	if m.compacting.attempt != waiting.attempt+1 {
		t.Errorf("attempt = %d, want %d", m.compacting.attempt, waiting.attempt+1)
	}
	msg := findCompactDone(t, cmd)
	if msg.err != nil {
		t.Fatalf("the retry should succeed: %v", msg.err)
	}
	if !msg.applied {
		t.Fatal("the host reported an applied compaction; the message must carry it")
	}
	m = apply(t, m, msg)
	if m.compacting.active {
		t.Error("a successful retry should end the compacting state")
	}
	// The checkpoint is filed as a card so the operator can read what replaced
	// the summarized turns; the card body carries the summarizer's text.
	var body string
	for _, card := range m.toolCards {
		if card.toolFamily() == compactionCardName {
			body = cardResponseText(card)
		}
	}
	if !strings.Contains(body, "folded") {
		t.Errorf("the checkpoint should be filed as a card the operator can read, body = %q", body)
	}
}

// TestCompactingStateNoOpAlsoEndsIt verifies that "nothing to fold" is a
// resolution, not a failure: the state exists to get the context under budget,
// and a cut point with no prefix means there is nothing left to do. Leaving the
// operator stuck there would be a trap with no way out but exit.
func TestCompactingStateNoOpAlsoEndsIt(t *testing.T) {
	m, _ := compactingModel(t)
	m = apply(t, m, compactDoneMsg{
		summary: "nothing to compact (12 tokens, 1 messages)",
		ev:      agentcore.CompactionEvent{Reason: "manual", TokensBefore: 12, TokensAfter: 12},
		noop:    true,
	})
	if m.compacting.active {
		t.Error("a no-op compaction resolves the state")
	}
}

// TestCompactingStateInterruptIsTwoStage pins the escape hatch: with an attempt
// in flight, Ctrl+C aborts that attempt and stays (the context is still over
// budget); with nothing in flight the same key quits. Being stuck in a failing
// compaction must never require killing the terminal.
func TestCompactingStateInterruptIsTwoStage(t *testing.T) {
	m, host := compactingModel(t)

	// Attempt in flight: the press aborts the attempt, not the program.
	m.running = true
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = next.(Model)
	if cmd != nil {
		t.Error("aborting an attempt must not quit the program")
	}
	if host.cancelled != 1 {
		t.Errorf("host.Cancel called %d times, want 1", host.cancelled)
	}
	if !m.compacting.active {
		t.Error("aborting an attempt is not the same as being done compacting")
	}

	// Nothing in flight: the same key is the way out.
	m.running = false
	next, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = next.(Model)
	if cmd == nil {
		t.Fatal("Esc on the waiting screen should quit")
	}
	if !m.quitting {
		t.Error("Esc with nothing in flight should leave the program")
	}
}

// TestCompactingStateEscDismissesPreviewThenDrawerBeforeInterrupt pins the
// innermost-first rule inside the sticky state: with a sub-agent preview open,
// the first Esc closes only the preview and the second closes the status drawer;
// only a further Esc reaches the compaction interrupt/quit hatch. Closing either
// surface is not a reason to drop the compacting gate.
func TestCompactingStateEscDismissesPreviewThenDrawerBeforeInterrupt(t *testing.T) {
	m, host, _ := inspectorModel(t, inspectorLinesScript(4), "a", "b")
	m = previewReady(t, m, "a")
	m.compacting = compactState{active: true, attempt: 1, lastErr: "summarizer down"}
	m.relayout()
	if !m.subagents.panelOpen || m.inspector.mode != inspectorPreview {
		t.Fatalf("fixture not at preview over drawer: panelOpen=%v mode=%v", m.subagents.panelOpen, m.inspector.mode)
	}

	// The first Esc owns the preview: close it and release its pin, leaving the
	// status drawer and the compacting state untouched.
	before := len(host.releaseCalls())
	next, cmd := m.Update(keyPress("esc"))
	m = next.(Model)
	if m.inspector.mode != inspectorNone || m.inspector.targetID != "" {
		t.Fatalf("first Esc left inspector mode=%v target=%q, want closed", m.inspector.mode, m.inspector.targetID)
	}
	execCmdTree(cmd, 400*time.Millisecond)
	if got := len(host.releaseCalls()); got != before+1 {
		t.Fatalf("first Esc issued %d Release RPCs, want %d", got, before+1)
	}
	if !m.subagents.panelOpen {
		t.Error("first Esc closed the status drawer along with the preview")
	}
	if m.quitting || !m.compacting.active {
		t.Errorf("first Esc reached the compaction exit: quitting=%v compacting=%+v", m.quitting, m.compacting)
	}

	// The second Esc closes the status drawer and still keeps the compacting gate.
	next, cmd = m.Update(keyPress("esc"))
	m = next.(Model)
	if m.subagents.panelOpen {
		t.Error("second Esc left the status drawer open")
	}
	if m.quitting || !m.compacting.active {
		t.Errorf("second Esc reached the compaction exit: quitting=%v compacting=%+v", m.quitting, m.compacting)
	}
	for _, sub := range flattenTeaCmd(cmd) {
		if _, isQuit := sub().(tea.QuitMsg); isQuit {
			t.Error("second Esc issued a quit command")
		}
	}

	// With nothing left on top, Esc is the existing escape hatch again.
	next, _ = m.Update(keyPress("esc"))
	m = next.(Model)
	if !m.quitting {
		t.Error("Esc with no drawer left should reach compactingInterrupt and quit")
	}
}

// TestCompactingStateCtrlDStillExits verifies the hard exit stays hard even
// mid-attempt: a summarizer that hangs must not be able to hold the terminal.
func TestCompactingStateCtrlDStillExits(t *testing.T) {
	m, _ := compactingModel(t)
	m.running = true

	next, cmd := m.Update(tea.KeyPressMsg{Code: 'd', Mod: tea.ModCtrl})
	m = next.(Model)
	if cmd == nil || !m.quitting {
		t.Error("Ctrl+D must quit even while a compaction attempt is in flight")
	}
}

// TestCompactingStateSlashCompactRetries checks the command spelling of the
// retry key: reaching for /compact again while stuck means "try again", not
// "start a second compaction on top of the first".
func TestCompactingStateSlashCompactRetries(t *testing.T) {
	m, _ := compactingModel(t)
	m = m.withInputValue("/compact")

	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if !m.running || cmd == nil {
		t.Fatal("/compact while stuck should retry the compaction")
	}
	if m.compacting.attempt != 2 {
		t.Errorf("attempt = %d, want 2", m.compacting.attempt)
	}
}

// TestCompactingWaitingRowIsVisible pins the UI half of "sticky": between
// attempts the spinner is parked, so without this row the state would be
// invisible and the composer would appear to silently swallow input.
func TestCompactingWaitingRowIsVisible(t *testing.T) {
	m, _ := compactingModel(t)
	// The row wraps at the narrow test width, so compare on whitespace-collapsed
	// text rather than on the rendered line breaks.
	view := strings.Join(strings.Fields(screenTextOf(m)), " ")
	for _, want := range []string{
		"compaction failed (attempt 1)",
		"summarizer down",
		"context left unchanged",
		"Enter retries",
		"Esc quits",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("waiting screen should show %q:\n%s", want, view)
		}
	}
	// The row is reserved, so the layout does not shift between a failed attempt
	// and a running one.
	withRow := m.transcript.vp.Height()
	m.running = true
	m.relayout()
	if got := m.transcript.vp.Height(); got != withRow {
		t.Errorf("the waiting row and the spinner should occupy the same row: %d vs %d",
			withRow, got)
	}
}

// TestCompactingCommandAllowlist pins the allowlist itself, including the
// in-flight split: commands that read the message list are only safe between
// attempts, because an attempt owns it while running.
func TestCompactingCommandAllowlist(t *testing.T) {
	cases := []struct {
		line      string
		inFlight  bool
		wantAllow bool
	}{
		{"/exit", true, true},
		{"/quit", false, true},
		{"/help", true, true},
		{"/status", false, true},
		{"/status", true, false},
		{"/session", false, true},
		{"/memory", true, false},
		{"/perf reset", false, true},
		{"/new", false, false},
		{"/resume", false, false},
		{"/rebuild", false, false},
		{"/model x", false, false},
		{"hello", false, false},
	}
	for _, c := range cases {
		if got := compactingCommandAllows(c.line, c.inFlight); got != c.wantAllow {
			t.Errorf("compactingCommandAllows(%q, inFlight=%v) = %v, want %v",
				c.line, c.inFlight, got, c.wantAllow)
		}
	}
}

// withInputValue sets the composer's text the way a drawer click or a remote line
// does, bypassing the keystroke gate.
func (m Model) withInputValue(v string) Model {
	m.input.SetValue(v)
	return m
}

// TestAutoCompactionFailureDoesNotWedgedComposer is the regression test for the
// reported "cannot type anything after a compaction" symptom. The gate used to
// survive a failed automatic compaction past the end of its run; with nothing
// left to retry it, every later prompt was queued by submit() and never drained
// by startNextQueuedPrompt(), so typing produced no response at all.
func TestAutoCompactionFailureDoesNotWedgedComposer(t *testing.T) {
	m := apply(t, newModel(t, testOptions{}), tea.WindowSizeMsg{Width: 80, Height: 24})
	host := &fakeHost{submitRes: agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "run-2"}}
	m.h = host
	m.running = true
	m = apply(t, m, compactionStartMsg{attempt: 1})
	m = apply(t, m, compactionMsg{ev: agentcore.CompactionEvent{
		ErrorMessage: "summarizer down", Attempt: 1, Retrying: false,
	}})
	m = apply(t, m, runEndMsg{})

	if m.compactingOwnsKeyboard() {
		t.Fatalf("the compacting state still owns the keyboard: %+v", m.compacting)
	}
	for _, r := range "hello" {
		m = apply(t, m, typeKey(r))
	}
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if len(host.submitted) != 1 || host.submitted[0].Raw != "hello" {
		t.Fatalf("a prompt typed after a failed compaction must reach the host: %+v", host.submitted)
	}
}
