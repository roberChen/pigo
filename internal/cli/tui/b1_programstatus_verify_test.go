package tui

// This file implements an independent B1 verification of the OSC 7501
// (Program Status Protocol) mapping (spec-acp-osc §6.2/§6.4/§7 B1/§8.2),
// written from the spec text rather than from the implementation's constants.
//
// It deliberately uses a literal oracle — the six report strings, the App/Title
// identity and the exact "OSC 7501 ; ... BEL" bytes — so that renaming one of
// the implementation's own message constants cannot keep the mapping tests
// green while the terminal chrome silently changes. It also covers the
// boundaries the mapping tests do not: an operation this build does not know,
// the B1 half of the OSC 7577 contract (no resume record even when the host has
// a hint), that an unchanged status is not re-written on every frame while the
// frame content keeps changing (§6.4), and that done replaces a blocked record
// on exit at the renderer level.
//
// Everything here is hermetic: PIGO_HOME is a temp dir, the output is a buffer
// (no TTY), and the OSC7577_TOKEN the renderer sees is the fake one injected
// through tea.WithEnvironment.

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// The literal report bytes spec-acp-osc §6.2 asks for, one per state. Written
// out in full on purpose: these are what a terminal stores on its chrome and
// keeps after pigo exits. x/ansi base64-encodes Title and Message on the wire
// (programstatus.go: programStatusText), so the human text is spelled out here
// literally and only the encoding is shared with the protocol.
func b1B64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

var (
	b1SeqIdle       = b1Seq("state=idle", "", "Ready")
	b1SeqWorking    = b1Seq("state=working", "", "Working")
	b1SeqDone       = b1Seq("state=done", "", "Session closed")
	b1SeqPermission = b1Seq("state=blocked", "kind=permission", "Waiting for permission")
	b1SeqQuestion   = b1Seq("state=blocked", "kind=question", "Waiting for your answer")
	b1SeqCompaction = b1Seq("state=blocked", "", "Compaction needs attention")
)

// b1Seq assembles the wire bytes for one report: OSC 7501 ; pairs BEL, in the
// order the protocol and x/ansi emit them (state, [kind], app, title, msg).
func b1Seq(state, kind, msg string) string {
	pairs := []string{state}
	if kind != "" {
		pairs = append(pairs, kind)
	}
	pairs = append(pairs, "app=pigo", "title="+b1B64("pigo"), "msg="+b1B64(msg))
	return "\x1b]7501;" + strings.Join(pairs, ":") + "\x07"
}

// b1Host builds a scripted host. hint and sessionID are set so the OSC 7577
// side can be checked: at B1 the model must never report a resume command even
// when the host would be able to name one.
func b1Host(t *testing.T, snap agenthost.Snapshot, hint string) *fakeHost {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	return &fakeHost{snapshot: snap, hint: hint}
}

// b1Model builds a sized model over host (or no host when host is nil), the way
// the real TUI is after its first WindowSizeMsg.
func b1Model(t *testing.T, host agenthost.Host) Model {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	m := NewModel(Options{}, host, nil, nil)
	stripBanner(&m)
	return apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
}

// b1PendingPermission is a permission panel stopped on a side-effect tool. The
// channels are buffered and never closed: nothing is read from them here.
func b1PendingPermission() *permissionPrompt {
	return newPermissionPrompt(agenthost.PermissionRequest{
		CallID:       "b1-call",
		ToolName:     "shell",
		InputPreview: "make deploy",
		Cwd:          "/srv/app",
	}, make(chan agenthost.PermissionDecision, 1), make(chan struct{}))
}

// b1PendingQuestion is a question panel waiting for a typed answer.
func b1PendingQuestion() *askPrompt {
	return newAskPrompt([]agentcore.AskQuestion{
		{Question: "Ship it?", Options: []string{"yes", "no"}},
	}, make(chan agentcore.AskResponse, 1))
}

// TestB1ProgramStatusLiteralTable pins every state of the §6.2 table against
// literal report bytes, including the fields the protocol requires on every
// report and the fields the baseline must leave unset.
func TestB1ProgramStatusLiteralTable(t *testing.T) {
	idle := agenthost.Snapshot{Operation: agenthost.OpIdle, InputQueueable: true}
	cases := []struct {
		name      string
		noHost    bool
		snap      agenthost.Snapshot
		apply     func(*Model)
		wantState tea.ProgramState
		wantSeq   string
	}{
		{name: "1 quitting", noHost: true, wantState: tea.ProgramStateDone, wantSeq: b1SeqDone,
			apply: func(m *Model) { m.quitting = true }},
		{name: "2 permission", snap: idle, wantState: tea.ProgramStateBlocked, wantSeq: b1SeqPermission,
			apply: func(m *Model) { m.permission = b1PendingPermission() }},
		{name: "3 question", snap: idle, wantState: tea.ProgramStateBlocked, wantSeq: b1SeqQuestion,
			apply: func(m *Model) { m.ask = b1PendingQuestion() }},
		{name: "4 host gate between attempts", snap: agenthost.Snapshot{
			Operation: agenthost.OpAttemptsBetween, CompactOwnsKeyboard: true, InputQueueable: true,
		}, wantState: tea.ProgramStateBlocked, wantSeq: b1SeqCompaction},
		{name: "4 front-end compaction gate", snap: idle, wantState: tea.ProgramStateBlocked, wantSeq: b1SeqCompaction,
			apply: func(m *Model) {
				m.compacting = compactState{active: true, attempt: 2, lastErr: "summarizer failed"}
				m.running = false
			}},
		{name: "5 running", snap: idle, wantState: tea.ProgramStateWorking, wantSeq: b1SeqWorking,
			apply: func(m *Model) { m.running = true }},
		{name: "5 shell busy", snap: agenthost.Snapshot{Operation: agenthost.OpIdle, ShellBusy: true},
			wantState: tea.ProgramStateWorking, wantSeq: b1SeqWorking},
		{name: "5 background sub-agent", snap: idle, wantState: tea.ProgramStateWorking, wantSeq: b1SeqWorking,
			apply: func(m *Model) { m.subagents.add("b1-child", "watch the build", time.Now()) }},
		{name: "6 idle", snap: idle, wantState: tea.ProgramStateIdle, wantSeq: b1SeqIdle},
		{name: "6 idle, no host", noHost: true, wantState: tea.ProgramStateIdle, wantSeq: b1SeqIdle},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			var host agenthost.Host
			if !c.noHost {
				host = b1Host(t, c.snap, "")
			}
			m := b1Model(t, host)
			if c.apply != nil {
				c.apply(&m)
			}
			ps := m.programStatus()
			if ps == nil {
				t.Fatal("programStatus() = nil, want a report")
			}
			if ps.State != c.wantState {
				t.Errorf("State = %q, want %q", ps.State, c.wantState)
			}
			if ps.App != "pigo" || ps.Title != "pigo" || ps.ID != "" {
				t.Errorf("App/Title/ID = %q/%q/%q, want the root record of %q", ps.App, ps.Title, ps.ID, "pigo")
			}
			if ps.HasProgress || ps.Progress != 0 {
				t.Errorf("HasProgress/Progress = %v/%d, want false/0 (the baseline never reports a percentage)",
					ps.HasProgress, ps.Progress)
			}
			if got := ansi.SetProgramStatus(*ps); got != c.wantSeq {
				t.Errorf("report bytes = %q, want %q", got, c.wantSeq)
			}
			// The same report must ride on the frame: View is the only path to
			// the terminal, so a correct programStatus() that View drops is a bug.
			view := m.View()
			if view.ProgramStatus == nil {
				t.Fatal("View().ProgramStatus = nil, want the report")
			}
			if got := ansi.SetProgramStatus(*view.ProgramStatus); got != c.wantSeq {
				t.Errorf("View().ProgramStatus bytes = %q, want %q", got, c.wantSeq)
			}
			// No kind may appear outside blocked: a terminal would otherwise have
			// to resolve a contradiction. The literal sequences above already pin
			// this; asserting it directly keeps the failure message short.
			if ps.Kind != "" && ps.State != tea.ProgramStateBlocked {
				t.Errorf("Kind = %q with State = %q, want no kind outside blocked", ps.Kind, ps.State)
			}
		})
	}
}

// TestB1ProgramStatusOperationIsWorkIsolated checks row 5's operation disjunct on
// its own. A real host derives Busy from Operation, so a snapshot with a work
// operation normally carries Busy=true as well — which is why the spec's row 5
// lists the nine operations separately: the operation must be enough on its own,
// for a front-end reading a snapshot it did not get from this host (a remote
// adapter, a replayed snapshot) or a host that published the operation before
// the predicate. Every other row 5 input is false here, so only the operation
// can make these working.
func TestB1ProgramStatusOperationIsWorkIsolated(t *testing.T) {
	work := []agenthost.Operation{
		agenthost.OpPrompt,
		agenthost.OpAutoCompact,
		agenthost.OpCompactAttempt,
		agenthost.OpReload,
		agenthost.OpAutoReload,
		agenthost.OpRebuild,
		agenthost.OpMCP,
		agenthost.OpFetch,
		agenthost.OpNewResume,
	}
	for _, op := range work {
		op := op
		t.Run(string(op), func(t *testing.T) {
			m := b1Model(t, b1Host(t, agenthost.Snapshot{Operation: op}, ""))
			m.running = false
			m.compacting = compactState{}
			if m.subagents.active() != 0 {
				t.Fatalf("fixture has %d sub-agent rows, want 0 (they would mask the operation)", m.subagents.active())
			}
			ps := m.programStatus()
			if ps.State != tea.ProgramStateWorking {
				t.Errorf("operation %q alone reports State = %q, want working", op, ps.State)
			}
		})
	}
	// The complement: neither of the two rest states is work.
	for _, op := range []agenthost.Operation{agenthost.OpIdle, agenthost.OpAttemptsBetween} {
		op := op
		t.Run("rest/"+string(op), func(t *testing.T) {
			m := b1Model(t, b1Host(t, agenthost.Snapshot{Operation: op}, ""))
			m.running = false
			m.compacting = compactState{}
			if got := m.programStatus().State; got == tea.ProgramStateWorking {
				t.Errorf("rest operation %q reports working, want idle or blocked", op)
			}
		})
	}
}

// TestB1ProgramStatusUnknownOperationNotIdle pins the honest half of row 5: a
// host operation this build does not recognise (a newer host, a remote adapter)
// must not be reported as idle, because idle tells the terminal the session is
// free while the host is plainly doing something. An empty operation is the
// zero snapshot and does read as idle.
func TestB1ProgramStatusUnknownOperationNotIdle(t *testing.T) {
	t.Run("unknown operation", func(t *testing.T) {
		m := b1Model(t, b1Host(t, agenthost.Snapshot{Operation: agenthost.Operation("gpu-warmup")}, ""))
		m.running = false
		if got := m.programStatus().State; got != tea.ProgramStateWorking {
			t.Errorf("State for an unknown operation = %q, want working", got)
		}
	})
	t.Run("zero snapshot", func(t *testing.T) {
		m := b1Model(t, b1Host(t, agenthost.Snapshot{}, ""))
		m.running = false
		if got := m.programStatus().State; got != tea.ProgramStateIdle {
			t.Errorf("State for the zero snapshot = %q, want idle", got)
		}
	})
}

// TestB1ViewProgramResumeNilAtB1Boundary records the B1 half of the OSC 7577
// contract: spec-acp-osc §7 splits the resume record into B2 (programresume.go,
// Options.ResumeExecutable/ResumeArgs and the cmd/pigo injection), so B1 must
// not report one — not on a live frame, not on the quitting frame, and not even
// when the host already has a resume hint and a session id to build it from.
// B2 replaces this assertion with the real record; if it fails then, B2 landed.
func TestB1ViewProgramResumeNilAtB1Boundary(t *testing.T) {
	snap := agenthost.Snapshot{
		Operation:      agenthost.OpIdle,
		InputQueueable: true,
		Session:        agenthost.SessionInfo{ID: "b1-session-id", Cwd: "/root/projects/pigo"},
	}
	host := b1Host(t, snap, "pigo --resume b1-session-id")
	if host.hint == "" {
		t.Fatal("fixture has no resume hint; the assertion below would be vacuous")
	}
	m := b1Model(t, host)

	check := func(label string, view tea.View) {
		t.Helper()
		if view.ProgramResume != nil {
			t.Errorf("%s: View().ProgramResume = %+v, want nil (OSC 7577 is B2)", label, view.ProgramResume)
		}
		if view.ProgressBar != nil {
			t.Errorf("%s: View().ProgressBar = %+v, want nil (OSC 9;4 is not in the baseline)", label, view.ProgressBar)
		}
	}
	check("idle", m.View())
	m.running = true
	check("running", m.View())
	m.running, m.permission = false, b1PendingPermission()
	check("blocked", m.View())
	m.quitting = true
	view := m.View()
	check("quitting", view)
	if view.ProgramStatus == nil || view.ProgramStatus.State != tea.ProgramStateDone {
		t.Errorf("quitting View().ProgramStatus = %+v, want the done report", view.ProgramStatus)
	}
}

// b1Buffer is a bytes.Buffer the renderer goroutine can write while the test
// reads.
type b1Buffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *b1Buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *b1Buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// b1Step mutates the wrapped model from inside the program's update loop.
type b1Step struct {
	apply func(*Model)
	quit  bool
}

// b1Driver wraps the real Model so the program under test renders production
// frames while the test drives it between states.
type b1Driver struct{ m Model }

func (d b1Driver) Init() tea.Cmd { return nil }

func (d b1Driver) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if step, ok := msg.(b1Step); ok {
		if step.apply != nil {
			step.apply(&d.m)
		}
		if step.quit {
			return d, tea.Quit
		}
		return d, nil
	}
	next, cmd := d.m.Update(msg)
	if m, ok := next.(Model); ok {
		d.m = m
	}
	return d, cmd
}

func (d b1Driver) View() tea.View { return d.m.View() }

// b1Run starts a real tea.Program over the driver with a buffer output and no
// input, i.e. the non-TTY path where Bubble Tea still installs the cursed
// renderer (only WithoutRenderer swaps in the nil one). The returned channel
// carries Run's error.
func b1Run(t *testing.T, m Model, out *b1Buffer, env ...string) (*tea.Program, chan error) {
	t.Helper()
	opts := []tea.ProgramOption{
		tea.WithInput(nil),
		tea.WithOutput(out),
		tea.WithWindowSize(100, 30),
	}
	if len(env) > 0 {
		opts = append(opts, tea.WithEnvironment(env))
	}
	p := tea.NewProgram(b1Driver{m: m}, opts...)
	done := make(chan error, 1)
	go func() {
		_, err := p.Run()
		done <- err
	}()
	return p, done
}

// b1WaitFor polls the output until seq shows up, failing the test on exit or
// timeout instead of sleeping a fixed time.
func b1WaitFor(t *testing.T, out *b1Buffer, done chan error, seq, label string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(out.String(), seq) {
		select {
		case err := <-done:
			t.Fatalf("Run returned (err=%v) before %s appeared; output: %q", err, label, out.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never reached the output within 10s: %q", label, out.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// b1WaitCount polls until seq has appeared at least n times in the output.
func b1WaitCount(t *testing.T, out *b1Buffer, done chan error, seq string, n int, label string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for strings.Count(out.String(), seq) < n {
		select {
		case err := <-done:
			t.Fatalf("Run returned (err=%v) before %s reached count %d; output: %q", err, label, n, out.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never reached count %d within 10s (got %d): %q",
				label, n, strings.Count(out.String(), seq), out.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestB1RendererDoesNotRepeatAnUnchangedStatus is the §6.4 performance contract
// at the bytes level: programStatus() allocates a fresh report on every frame,
// and the renderer must still recognise it as unchanged and write nothing. Each
// step below changes the frame content (so the render path really runs) while
// the state stays idle — if the fresh pointer were compared by identity, the
// idle report would be re-sent on every one of those frames.
func TestB1RendererDoesNotRepeatAnUnchangedStatus(t *testing.T) {
	m := b1Model(t, nil)
	var out b1Buffer
	p, done := b1Run(t, m, &out)
	defer p.Kill()

	b1WaitFor(t, &out, done, b1SeqIdle, "idle")

	const steps = 8
	for i := 0; i < steps; i++ {
		marker := fmt.Sprintf("b1-frame-%d", i)
		p.Send(b1Step{apply: func(m *Model) { m.transcript.addUser(marker) }})
		b1WaitFor(t, &out, done, marker, marker)
	}

	if got := strings.Count(out.String(), b1SeqIdle); got != 1 {
		t.Errorf("idle report written %d times across %d content-changing frames, want 1 (the status did not change)",
			got, steps+1)
	}
	// Nothing but idle should have been reported either: a state the model
	// never entered must not reach the terminal.
	for _, seq := range []string{b1SeqWorking, b1SeqDone, b1SeqPermission, b1SeqQuestion, b1SeqCompaction} {
		if strings.Contains(out.String(), seq) {
			t.Errorf("output carries %q while the model stayed idle: %q", seq, out.String())
		}
	}

	p.Send(b1Step{apply: func(m *Model) { m.quitting = true }, quit: true})
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return within 10s of the quit step")
	}
	if got := strings.Count(out.String(), b1SeqIdle); got != 1 {
		t.Errorf("idle report written %d times in total, want 1", got)
	}
	if got := strings.Count(out.String(), b1SeqDone); got != 1 {
		t.Errorf("done report written %d times, want 1", got)
	}
}

// TestB1RendererDoneReplacesBlockedRecord drives the program into a blocked
// question and then quits: the terminal keeps the last record across the exit,
// so the done report has to overwrite the blocked one before the alt screen is
// left — otherwise a program that is gone stays "waiting for your answer" in
// the terminal's chrome.
func TestB1RendererDoneReplacesBlockedRecord(t *testing.T) {
	m := b1Model(t, nil)
	var out b1Buffer
	// A fake resume token in the environment: the renderer would sign and write
	// an OSC 7577 sequence if the model reported one, and B1 never does.
	p, done := b1Run(t, m, &out, "TERM=xterm-256color", ansi.ProgramResumeTokenEnv+"=b1-fake-token")
	defer p.Kill()

	b1WaitFor(t, &out, done, b1SeqIdle, "idle")
	p.Send(b1Step{apply: func(m *Model) { m.ask = b1PendingQuestion() }})
	b1WaitFor(t, &out, done, b1SeqQuestion, "question")

	// Answering the question returns the report to idle; then the user quits
	// straight from that idle frame.
	p.Send(b1Step{apply: func(m *Model) { m.ask = nil }})
	b1WaitCount(t, &out, done, b1SeqIdle, 2, "idle after the question")
	p.Send(b1Step{apply: func(m *Model) { m.quitting = true }, quit: true})
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return within 10s of the quit step")
	}

	output := out.String()
	doneAt := strings.Index(output, b1SeqDone)
	questionAt := strings.Index(output, b1SeqQuestion)
	if doneAt < 0 {
		t.Fatalf("state=done is missing from the output: %q", output)
	}
	if questionAt < 0 {
		t.Fatalf("the blocked question report is missing from the output: %q", output)
	}
	if doneAt < questionAt {
		t.Errorf("state=done (offset %d) was written before the blocked question report (offset %d)", doneAt, questionAt)
	}
	if strings.LastIndex(output, b1SeqDone) < questionAt {
		t.Error("state=done is not the last state reported after the question")
	}
	// The done report has to land before the alt screen is released, because the
	// terminal's teardown races anything written after it.
	exitAt := strings.Index(output, ansi.ResetModeAltScreenSaveCursor)
	if exitAt < 0 {
		t.Fatalf("the output never leaves the alt screen: %q", output)
	}
	if doneAt > exitAt {
		t.Errorf("state=done (offset %d) was written after leaving the alt screen (offset %d)", doneAt, exitAt)
	}
	if strings.Contains(output, "\x1b]7577;") {
		t.Errorf("output carries an OSC 7577 sequence at B1, want none even with a token: %q", output)
	}
	// The renderer really was the cursed one on a non-TTY output: it entered the
	// alt screen and painted the frame.
	if !strings.Contains(output, ansi.SetModeAltScreenSaveCursor) {
		t.Error("output never enters the alt screen; the renderer under test is not the cursed one")
	}
}
