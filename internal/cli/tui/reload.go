// This file implements the tea side of /reload for the TUI. The reload itself —
// the binding swap, the MCP rebind, the image capability and the command
// catalog — belongs to the host, and Host.Reload(ctx) is the blocking call that
// performs it. What is left here is the command that runs that call off the tea
// loop and the outcome message the model folds in.
//
// The automatic pickup of a changed config file is not here either: the host
// checks for a changed file before it starts a run and applies it then, so the
// UI never has to remember to.
package tui

import (
	"context"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agenthost"
)

// reloadDoneMsg reports the outcome of a config reload to the model. startPrompt,
// when non-empty, is the turn that was waiting for the reload (the automatic
// path) and is started once the new configuration is in place.
type reloadDoneMsg struct {
	res         *agenthost.ReloadResult
	err         error
	startPrompt string
}

// reloadCmd re-reads the configuration off the tea loop through the host. The
// host applies the result before returning, so by the time the message reaches
// the model the new binding, tools, skills and command catalog are already
// published — the model only catches up on what it caches.
func (m Model) reloadCmd(startPrompt string) tea.Cmd {
	h := m.h
	return func() tea.Msg {
		res, err := h.Reload(context.Background())
		if err != nil {
			return reloadDoneMsg{err: err, startPrompt: startPrompt}
		}
		return reloadDoneMsg{res: &res, startPrompt: startPrompt}
	}
}
