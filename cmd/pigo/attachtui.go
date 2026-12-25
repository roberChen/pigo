// This file implements `pigo attach --tui`: the full-screen TUI over a remote
// host instead of a local one (spec-host-standard-interface §7.2, TC-TUI-002).
//
// The pieces already exist and are only wired here: internal/cli/tui owns the
// screen, internal/hostremote adapts a connected hostclient to the
// agenthost.Host contract, and internal/cli/hostcmd owns what the attach flags
// mean. What this entry adds is the order they are assembled in — connect,
// attach through the adapter (which resolves session.create vs session.resume,
// the role, the history and the first subscription), then hand the adapter and
// the operator channels to the TUI, which owns the run and the shutdown.
//
// The line client (`pigo attach` without --tui) is untouched: it stays the
// scriptable, non-terminal front-end.
package main

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/roberChen/pigo/internal/cli/hostcmd"
	"github.com/roberChen/pigo/internal/cli/tui"
	"github.com/roberChen/pigo/internal/cli/ui"
	"github.com/roberChen/pigo/internal/hostclient"
	"github.com/roberChen/pigo/internal/hostremote"
)

// attachTUIOpenTimeout bounds the pre-launch handshake: connecting, attaching
// or creating the session, and fetching the first history page. The alt screen
// is not up yet, so a wedged host has to surface as a plain error rather than a
// blank terminal.
const attachTUIOpenTimeout = 30 * time.Second

// runAttachTUI runs `pigo attach --tui`: the full-screen TUI over a remote host.
//
// It returns a process exit code, like the rest of the subcommand surface: 2
// for a usage problem (no terminal to paint on), 1 for a failure to connect or
// attach, and whatever the TUI run itself reports. The client is closed on every
// failure path; hostremote.Open owns it from the moment it succeeds, and the
// TUI's Close shuts it down.
func runAttachTUI(opts hostcmd.AttachOptions, errOut io.Writer) int {
	// The TUI paints on stdout and reads keys from the terminal it puts into raw
	// mode; a redirected stdout would turn every frame into garbage. Refuse
	// before touching the host so the message is the only thing the operator
	// sees — `pigo attach` without --tui is the front-end for a pipe.
	if !ui.StdoutIsTerminal() {
		fmt.Fprintln(errOut, "pigo attach --tui: the TUI needs a terminal on stdout (drop --tui for the line client)")
		return 2
	}

	c, err := hostclient.Connect(hostcmd.ClientOptions(opts))
	if err != nil {
		fmt.Fprintf(errOut, "pigo attach: %v\n", err)
		return 1
	}

	// The operator channels are the same pair tui.Run builds for a local host:
	// the adapter answers the host's ask.request and permission.request through
	// them, and the model reads the panels from the other end. They must be
	// created here so both halves share one instance.
	channels := tui.NewOperatorChannels()

	openCtx, cancel := context.WithTimeout(context.Background(), attachTUIOpenTimeout)
	h, err := hostremote.Open(openCtx, hostremote.Options{
		Client:    c,
		SessionID: opts.SessionID,
		Cwd:       opts.Cwd,
		Model:     opts.Model,
		Prompter:  channels.Prompter(),
		Approver:  channels.Approver(),
	})
	cancel()
	if err != nil {
		// Open closes the client itself when it fails, but the connect above may
		// have been the last thing that succeeded; Close is idempotent.
		_ = c.Close()
		fmt.Fprintf(errOut, "pigo attach: %v\n", err)
		return 1
	}

	// The transcript the adapter fetched while attaching. A fresh session has
	// none; a resumed one replays before the first prompt, exactly as a local
	// resumed launch does.
	history := h.HistorySnapshot().History
	if len(history) == 0 {
		history = nil
	}
	// No ResumeExecutable / ResumeArgs: the OSC 7577 resume record is built from
	// a local launch's whitelisted flags and a local cwd, and neither exists on
	// this path (the session lives on the remote host and the local cwd is not
	// the session's). The remote TUI therefore reports OSC 7501 status only
	// (spec-acp-osc §6.3).
	if err := tui.RunWithHost(tui.Options{Version: version}, h, history, channels); err != nil {
		fmt.Fprintf(errOut, "pigo: %v\n", err)
		return 1
	}
	return 0
}
