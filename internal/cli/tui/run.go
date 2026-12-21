// This file implements the TUI entry point. It also owns the terminal's
// diagnostic contract: while the alt screen is up, nothing may write to
// stdout/stderr behind Bubble Tea's back.
package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/cli/ui"
	"github.com/roberChen/pigo/internal/diag"
)

// askChanCap is the buffer of the long-lived ask channel. It holds several
// batches so a burst of questions (a batch plus a second child's) never blocks
// the tool goroutine while the UI is busy; the channel is never closed, because
// the front-end owns it for the process's lifetime.
const askChanCap = 4

// Run starts the full-screen TUI and blocks until the user quits (Ctrl+C /
// Ctrl+D) or the program errors. It is the alt-screen counterpart to repl.Run:
// cmd/pigo's dispatch calls it on the (no prompt + TTY + no --no-tui) path and
// maps its error to the process exit code. The alt-screen is entered/left via
// the View returned by the root Model, so a clean return here restores the
// terminal to the user's prior scrollback.
//
// The session itself is assembled by agenthost.New(spec, prompter): this
// function builds the long-lived ask channel, hands the host the Prompter that
// feeds it, and then drives the host from the model. A store or resume failure
// surfaces as a clean pre-launch error rather than a broken interactive session.
//
// Diagnostics are redirected into the transcript before the session is
// assembled, so everything the interactive session does from here on — trust
// store, hooks, slash registry, /reload, MCP refreshes, checkpoints, background
// sub-agents — renders in the transcript instead of being written to stderr
// behind Bubble Tea's back. Lines are collected only when PIGO_DEBUG is set — a
// normal session stays completely quiet — and they never touch the terminal.
func Run(uiOpts Options, spec agenthost.Spec) error {
	collector := diag.Collect(diag.DebugEnabled())
	diag.Install(collector)
	defer diag.Install(nil)

	channels := NewOperatorChannels()
	// The local Approver is the host's permission gate's human-in-the-loop seam
	// (spec-host-standard-interface §8 P2): when a previous caller did not supply
	// one, install the TUI's confirmation panel. An explicitly supplied Approver
	// wins so an embedding caller (or a remote mode) can keep its own.
	if spec.Approver == nil {
		spec.Approver = channels.Approver()
	}
	h, err := agenthost.New(spec, channels.Prompter())
	if err != nil {
		// No program was started, so nothing will drain the collector. With
		// PIGO_DEBUG on, the user asked for diagnostics: hand them to stderr, where
		// the exit error is about to be printed anyway (the terminal is in cooked
		// mode and no frame has been painted).
		drainCollector(collector)
		return err
	}

	// A resumed session replays its conversation before the first prompt: the
	// history comes from the host's view, and the model seeds the recall list
	// from the same messages, so ↑ starts on the turns the operator just saw.
	var history agentcore.MessageList
	if spec.ResumeID != "" {
		view, err := h.SessionView()
		if err != nil {
			_ = h.Close(context.Background())
			drainCollector(collector)
			return err
		}
		history = view.History
	}
	return runWithHost(uiOpts, h, history, channels, collector)
}

// RunWithHost runs the full-screen TUI over an externally assembled host. It is
// the remote counterpart to Run (`pigo attach --tui`, spec-host-standard-interface
// §7.2): the caller owns everything that happens before the first frame — the
// client connection, the host adapter (internal/hostremote), the resumed
// history and the operator channels whose Prompter/Approver the adapter answers
// reverse requests with — and hands them here. RunWithHost then owns the run:
// the diag collector, the Bubble Tea program, Close within closeGrace, the
// ErrCloseTimeout warning and the resume hint, exactly as Run does for a local
// host.
//
// history is the conversation to replay before the first prompt (nil for a
// fresh session), and channels must be the same OperatorChannels whose
// Prompter/Approver the host was built with, so an ask or permission request
// reaches the panel the operator sees. A nil channels runs the model with no
// operator reader, which is only useful for tests.
func RunWithHost(uiOpts Options, h agenthost.Host, history agentcore.MessageList, channels *OperatorChannels) error {
	collector := diag.Collect(diag.DebugEnabled())
	diag.Install(collector)
	defer diag.Install(nil)
	return runWithHost(uiOpts, h, history, channels, collector)
}

// runWithHost is the shared tail of Run and RunWithHost: build the model over h
// and the operator channels, run the program, close the host within the grace
// and print the resume hint once the alt screen is gone. The caller has already
// installed collector.
func runWithHost(uiOpts Options, h agenthost.Host, history agentcore.MessageList, channels *OperatorChannels, collector *diag.Collector) error {
	var askCh <-chan agenthost.AskMsg
	var permCh <-chan agenthost.PermissionMsg
	if channels != nil {
		askCh, permCh = channels.ask, channels.perm
	}
	m := NewModel(uiOpts, h, history, askCh).withPermissionChannel(permCh)

	p := tea.NewProgram(m.withDiag(collector))
	final, err := p.Run()
	// The alt screen is gone by now, so the terminal is back in cooked mode and
	// the last line can go to the scrollback instead of a frame: one command that
	// reopens the conversation the operator just left. The hint is read after the
	// host is closed, which freezes it — a switched-to session named by /new or
	// /resume is what the panel ended on.
	// The finalizer owns its own lifetime; this ctx only bounds how long the
	// front-end waits for it. 13s leaves room for the two bounded waits the
	// finalizer runs (the /sh drain and the sub-agent job shutdown, 2s each) so a
	// normal shutdown reports its real outcome, and a stuck one still returns.
	closeCtx, cancelClose := context.WithTimeout(context.Background(), closeGrace)
	closeErr := h.Close(closeCtx)
	cancelClose()
	if errors.Is(closeErr, agenthost.ErrCloseTimeout) {
		// A shutdown timeout is a warning, not a failed session: Ctrl+D must not
		// turn into a non-zero exit because a background job outlived its grace.
		fmt.Fprintf(os.Stderr, "pigo: %v\n", closeErr)
		closeErr = nil
	}
	err = errors.Join(err, closeErr)
	if m, ok := final.(Model); ok {
		m.printResumeHint(os.Stdout)
	}
	return err
}

// drainCollector hands the buffered diagnostics to stderr. It is the pre-launch
// failure path: no program was started, so nothing will render them into a
// transcript, and with PIGO_DEBUG on the user asked for them.
func drainCollector(collector *diag.Collector) {
	if lines := collector.Drain(); len(lines) > 0 {
		for _, line := range lines {
			fmt.Fprintln(os.Stderr, line)
		}
	}
}

// closeGrace is the front-end's budget for the host's shutdown: the two bounded
// waits the finalizer runs (2s each) plus generous slack for the rest. It is a
// nominal margin, not a hard bound — sendWG.Wait has no timeout of its own.
const closeGrace = 13 * time.Second

// printResumeHint offers the way back to the session the panel ended on, once the
// alt screen has been restored. It prints nothing while the session has not
// written a turn (the host's hint is empty then), so a launch-then-quit stays
// silent.
func (m Model) printResumeHint(w io.Writer) {
	if m.h == nil {
		return
	}
	hint := m.h.ResumeHint()
	if hint == "" {
		return
	}
	color := ui.Enabled()
	fmt.Fprintf(w, "\n%s %s\n",
		ui.Colorize(color, ui.Dim, "to resume this session:"),
		ui.Colorize(color, ui.Cyan, hint))
}
