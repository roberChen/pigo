package tui

// This file implements the renderer-level OSC 7501 tests for spec-acp-osc §8.2
// (B1): a real Bubble Tea Program drives the real Model, and the bytes that
// reach the output are asserted rather than the fields on the View.
//
// The output is a plain buffer, not a terminal: with tea.WithInput(nil) and
// tea.WithOutput(&buf) Bubble Tea still uses the cursed renderer (the nil
// renderer is only installed by WithoutRenderer), so the OSC sequences the
// renderer writes are exactly the ones a terminal would receive. The environment
// carries a fake OSC7577_TOKEN so a resume sequence *would* be written if the
// model reported one: B1 asserts that none is, because OSC 7577 is the next
// stage's subject.

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// programStatusBuffer is a bytes.Buffer safe for the Program's renderer
// goroutine to write to while the test reads it.
type programStatusBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *programStatusBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *programStatusBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// programStatusStep is a test-only message: it mutates the wrapped Model and
// optionally asks the program to quit, so the test can walk the state machine
// through the real Update → render → flush loop.
type programStatusStep struct {
	apply func(*Model)
	quit  bool
}

// programStatusDriver wraps the real Model so the renderer test can push it
// between states. Everything that is not a step goes to the wrapped model, so
// the View under test is the production one.
type programStatusDriver struct {
	m Model
}

func (d programStatusDriver) Init() tea.Cmd { return nil }

func (d programStatusDriver) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if step, ok := msg.(programStatusStep); ok {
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

func (d programStatusDriver) View() tea.View { return d.m.View() }

// programStatusSequence is the exact OSC 7501 sequence the renderer writes for
// one report, built with the same x/ansi call the renderer makes so the test
// asserts pigo's fields rather than a hand-encoded string.
func programStatusSequence(state tea.ProgramState, kind tea.ProgramStatusKind, msg string) string {
	return ansi.SetProgramStatus(tea.ProgramStatus{
		State:   state,
		App:     programStatusApp,
		Kind:    kind,
		Title:   programStatusTitle,
		Message: msg,
	})
}

// TestProgramStatusRendererReportsTransitions drives a real Bubble Tea Program
// through idle → blocked(permission) → working → done and asserts each state
// reached the output as an OSC 7501 sequence, in that order, with state=done
// written before the alt-screen is left (the protocol does not clear the record
// on exit, so the last status is what the terminal keeps).
func TestProgramStatusRendererReportsTransitions(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	m := newBareModel(Options{})
	stripBanner(&m)
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})

	var out programStatusBuffer
	p := tea.NewProgram(programStatusDriver{m: m},
		tea.WithInput(nil),
		tea.WithOutput(&out),
		tea.WithWindowSize(100, 30),
		// A terminal that speaks both protocols: TERM is only here so the
		// renderer has a colour profile to work with; the token is fake and is
		// never read from (or compared against) the real environment.
		tea.WithEnvironment([]string{"TERM=xterm-256color", ansi.ProgramResumeTokenEnv + "=b1-fake-resume-token"}),
	)

	done := make(chan error, 1)
	go func() {
		_, err := p.Run()
		done <- err
	}()

	idleSeq := programStatusSequence(tea.ProgramStateIdle, "", programStatusMsgReady)
	permSeq := programStatusSequence(tea.ProgramStateBlocked, tea.ProgramStatusKindPermission, programStatusMsgPermission)
	workSeq := programStatusSequence(tea.ProgramStateWorking, "", programStatusMsgWorking)
	doneSeq := programStatusSequence(tea.ProgramStateDone, "", programStatusMsgClosed)

	// waitFor polls until seq reaches the output, so the test never sleeps a
	// fixed time for the renderer's ticker.
	waitFor := func(seq, label string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for !strings.Contains(out.String(), seq) {
			select {
			case err := <-done:
				t.Fatalf("Run returned (err=%v) before the %s report was written; output: %q", err, label, out.String())
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s report %q never reached the output within 10s; output: %q", label, seq, out.String())
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	// 1. The first frame reports idle, without anybody sending anything.
	waitFor(idleSeq, "idle")

	// 2. A pending permission request blocks: the report carries kind=permission.
	p.Send(programStatusStep{apply: func(m *Model) { m.permission = pendingPermission() }})
	waitFor(permSeq, "permission")

	// 3. Answering it and starting a run reports working.
	p.Send(programStatusStep{apply: func(m *Model) {
		m.permission = nil
		m.running = true
	}})
	waitFor(workSeq, "working")

	// 4. Quitting reports done. The program exits through its own Quit command,
	// which is the path a Ctrl+C / /quit takes: the final view still renders, so
	// the report is written before the alt-screen is left.
	p.Send(programStatusStep{apply: func(m *Model) { m.quitting = true }, quit: true})
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		p.Kill()
		t.Fatal("Run did not return within 10s of the quit step")
	}

	output := out.String()
	for _, want := range []struct{ label, seq string }{
		{"idle", idleSeq},
		{"permission", permSeq},
		{"working", workSeq},
		{"done", doneSeq},
	} {
		if !strings.Contains(output, want.seq) {
			t.Fatalf("the %s report %q is missing from the output: %q", want.label, want.seq, output)
		}
	}

	// The order is the state machine's, not the renderer's: each report is
	// written after the one before it.
	order := []struct{ label, seq string }{
		{"idle", idleSeq},
		{"permission", permSeq},
		{"working", workSeq},
		{"done", doneSeq},
	}
	prev, prevLabel := -1, ""
	for _, o := range order {
		at := strings.Index(output, o.seq)
		if at < prev {
			t.Errorf("%s report (offset %d) was written before %s (offset %d)", o.label, at, prevLabel, prev)
		}
		prev, prevLabel = at, o.label
	}

	// state=done is written while the program is still on the alt-screen: the
	// exit sequence comes after it. A done report written after the alt-screen is
	// restored would race the terminal's own teardown.
	doneAt := strings.Index(output, doneSeq)
	exitAt := strings.Index(output, ansi.ResetModeAltScreenSaveCursor)
	if exitAt < 0 {
		t.Fatalf("the output never leaves the alt screen: %q", output)
	}
	if doneAt > exitAt {
		t.Errorf("state=done (offset %d) was written after leaving the alt screen (offset %d)", doneAt, exitAt)
	}

	// No OSC 7577 sequence at all: B1 does not report a resume command, so even
	// with a token in the environment the renderer has nothing to report (and
	// nothing to clear, because nothing was ever set).
	if strings.Contains(output, "\x1b]7577;") {
		t.Errorf("output carries an OSC 7577 sequence, want none at B1: %q", output)
	}

	// The frame itself still reached the terminal with the alt screen entered:
	// the status reports are additive, not a replacement for rendering.
	if !strings.Contains(output, ansi.SetModeAltScreenSaveCursor) {
		t.Error("output does not enter the alt screen")
	}
	if !strings.Contains(ansi.Strip(output), "pigo") {
		t.Errorf("the rendered frame never reached the output: %q", ansi.Strip(output))
	}
}

// TestProgramStatusRendererDoneWithoutTransition pins the requirement that the
// state is set to done before the program exits even when the model was idle:
// the protocol does not clear the record on exit, so an idle record left behind
// would tell the terminal a program is still waiting for the user.
func TestProgramStatusRendererDoneWithoutTransition(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	m := newBareModel(Options{})
	stripBanner(&m)
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})

	var out programStatusBuffer
	p := tea.NewProgram(programStatusDriver{m: m},
		tea.WithInput(nil),
		tea.WithOutput(&out),
		tea.WithWindowSize(100, 30),
		tea.WithEnvironment([]string{"TERM=xterm-256color"}),
	)

	finished := make(chan error, 1)
	go func() {
		_, err := p.Run()
		finished <- err
	}()

	idleSeq := programStatusSequence(tea.ProgramStateIdle, "", programStatusMsgReady)
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(out.String(), idleSeq) {
		if time.Now().After(deadline) {
			p.Kill()
			t.Fatalf("the idle report never reached the output within 10s: %q", out.String())
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Quit straight from idle: the quitting view is the only frame that reports
	// done, and it must be flushed before Run returns.
	p.Send(programStatusStep{apply: func(m *Model) { m.quitting = true }, quit: true})
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("Run returned %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		p.Kill()
		t.Fatal("Run did not return within 10s of the quit step")
	}

	output := out.String()
	doneSeq := programStatusSequence(tea.ProgramStateDone, "", programStatusMsgClosed)
	if !strings.Contains(output, doneSeq) {
		t.Fatalf("state=done was not written before exit: %q", output)
	}
	if strings.LastIndex(output, doneSeq) < strings.LastIndex(output, idleSeq) {
		t.Errorf("state=done is not the last status report: %q", output)
	}
}
