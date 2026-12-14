// This file implements the TUI's Prompter (spec-tui-host-split §4.5): the reverse
// request face a run uses to ask the operator something while it is in flight.
// Today the only caller is the question tool, so the face has one method.
//
// channelPrompter is the only Prompter implementation in the tree. It hands the
// batch to the Bubble Tea loop as a questionAskedMsg on the run's bridge channel
// and blocks until the operator answers or the run's context is canceled — the
// same channel the run's own events travel on, so the model can pause mid-run
// without a second I/O path. In this phase the channel is still the per-run one
// (`ch`), so the prompter is built where that channel is (bridge.startRun); a
// later phase gives the host a long-lived ask channel instead.
package tui

import (
	"context"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// channelPrompter asks the operator over the run's bridge channel: the batch
// goes out as a questionAskedMsg and the answers come back on the message's
// reply channel.
type channelPrompter struct {
	ch chan tea.Msg
}

// newChannelPrompter builds the Prompter for one run's bridge channel.
func newChannelPrompter(ch chan tea.Msg) channelPrompter {
	return channelPrompter{ch: ch}
}

// channelPrompter must satisfy the host's Prompter contract (spec §4.5): the
// run's asker is handed to the loop as a method value, so a signature drift here
// has to fail the build rather than the first question.
var _ agenthost.Prompter = channelPrompter{}

// Ask delivers the batch to the UI on the bridge channel and waits for the
// answers. The reply channel is buffered with capacity 1, so an answer to an
// already-canceled run cannot block the UI goroutine: the operator may submit
// just as the run goes away, and the UI must never wait on the run. A canceled
// run unblocks on the context instead of leaving the tool waiting for an answer
// that will never come.
func (p channelPrompter) Ask(ctx context.Context, req agentcore.AskRequest) (agentcore.AskResponse, error) {
	reply := make(chan agentcore.AskResponse, 1)
	select {
	case p.ch <- questionAskedMsg{questions: req.Questions, reply: reply}:
	case <-ctx.Done():
		return agentcore.AskResponse{}, ctx.Err()
	}
	select {
	case resp := <-reply:
		return resp, nil
	case <-ctx.Done():
		return agentcore.AskResponse{}, ctx.Err()
	}
}
