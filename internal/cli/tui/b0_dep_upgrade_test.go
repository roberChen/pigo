package tui

// B0 dependency-upgrade guards (bubbletea v2.0.8 → v2.2.0, x/ansi v0.11.7 →
// v0.12.0). These tests cover the upgrade surface the rest of the package does
// not reach: the message types v2.2.0 added to the Model's Update switch, and
// the real Program loop (tea.NewProgram + p.Run), which no other test in this
// package drives because every other test talks to Model.Update directly.

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// TestB0UpgradeIgnoresNewBubbleTeaMessages verifies Model.Update tolerates the
// message types that arrived with bubbletea v2.2.0 — ProgramStatusSupportMsg is
// new in v2.2.0 and is delivered to Update whenever the terminal answers the
// Program Status Protocol capability query — without panicking and without
// changing what the frame shows. pigo's Update switch has no default branch, so
// an unhandled message must fall straight through as a no-op.
func TestB0UpgradeIgnoresNewBubbleTeaMessages(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	h := newBareTestHarness(t, Options{InitialInput: "b0 upgrade guard"})
	h.resize(100, 30)
	before := h.model()
	beforeFrame := before.renderContent()

	for _, msg := range []tea.Msg{
		tea.ProgramStatusSupportMsg{},
		tea.KeyboardEnhancementsMsg{Flags: 1},
		tea.EnvMsg{"OSC7577_TOKEN=not-a-real-token"},
	} {
		m, cmd := updateModel(t, before, msg)
		if got := m.renderContent(); got != beforeFrame {
			t.Errorf("Update(%T) changed the frame\n got: %q\nwant: %q", msg, got, beforeFrame)
		}
		if m.width != before.width || m.height != before.height {
			t.Errorf("Update(%T) changed the size to %dx%d, want %dx%d",
				msg, m.width, m.height, before.width, before.height)
		}
		// The idle model animates nothing, so the frame clock stays unarmed and
		// a message the model does not handle schedules no command at all.
		if cmd != nil {
			t.Errorf("Update(%T) returned a command, want none", msg)
		}
	}
}

// b0SyncBuffer is a bytes.Buffer safe for the Program's renderer goroutine to
// write to while the test reads it.
type b0SyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write appends p to the buffer.
func (b *b0SyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns the bytes written so far.
func (b *b0SyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestB0UpgradeProgramRunsModelView drives a Model through a real bubbletea
// Program — the path internal/cli/tui/run.go takes, and the one the v2.2.0
// renderer, input and shutdown changes live in. No terminal is involved:
// input is disabled, the window size is fixed and the output is a buffer. It
// asserts that the frame pigo's View renders reaches the output, that the
// program still enters the alt screen (pigo's View requests it), and that
// Run returns a nil error promptly once QuitMsg is delivered.
func TestB0UpgradeProgramRunsModelView(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	const marker = "b0-upgrade-marker"
	m := newBareTestHarness(t, Options{InitialInput: marker}).model()

	var out b0SyncBuffer
	p := tea.NewProgram(m,
		tea.WithInput(nil),
		tea.WithOutput(&out),
		tea.WithWindowSize(100, 30),
		tea.WithEnvironment([]string{"TERM=xterm-256color"}),
	)

	done := make(chan error, 1)
	go func() {
		_, err := p.Run()
		done <- err
	}()

	// The renderer draws on its own ticker, so poll until the frame lands.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if strings.Contains(ansi.Strip(out.String()), marker) {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("Run returned before the frame was drawn (err=%v), output: %q", err, out.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("frame never reached the output within 10s, output: %q", out.String())
		}
		time.Sleep(5 * time.Millisecond)
	}

	if !strings.Contains(out.String(), ansi.SetModeAltScreenSaveCursor) {
		t.Errorf("output does not enter the alt screen, got %q", out.String())
	}

	p.Send(tea.QuitMsg{})
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		p.Kill()
		t.Fatal("Run did not return within 10s of QuitMsg")
	}
}
