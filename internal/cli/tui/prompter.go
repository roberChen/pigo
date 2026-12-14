// This file implements the TUI's Prompter (spec-tui-host-split §4.5): the reverse
// request face a run uses to ask the operator something while it is in flight.
// Today the only caller is the question tool, so the face has one method.
//
// channelPrompter is the only Prompter implementation in the tree. It hands the
// batch to the Bubble Tea loop as an agenthost.AskMsg on the long-lived ask
// channel Run created, and blocks until the operator answers or the run's
// context is canceled. The channel lives for the whole process (capacity 4,
// never closed), so a question asked after a /new or a resume reaches the same
// reader — the model's waitAsk is re-armed after every batch.
package tui

import (
	"context"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// channelPrompter asks the operator over the shared ask channel: the batch goes
// out as an AskMsg and the answers come back on the message's reply channel.
type channelPrompter struct {
	ch chan<- agenthost.AskMsg
}

// channelPrompter must satisfy the host's Prompter contract (spec §4.5): the
// host keeps it for the session's lifetime, so a signature drift here has to
// fail the build rather than the first question.
var _ agenthost.Prompter = channelPrompter{}

// Ask delivers the batch to the UI on the ask channel and waits for the answers.
// The reply channel is buffered with capacity 1, so an answer to an already
// canceled run cannot block the UI goroutine: the operator may submit just as
// the run goes away, and the UI must never wait on the run. A canceled run
// unblocks on the context instead of leaving the tool waiting for an answer that
// will never come.
func (p channelPrompter) Ask(ctx context.Context, req agentcore.AskRequest) (agentcore.AskResponse, error) {
	reply := make(chan agentcore.AskResponse, 1)
	select {
	case p.ch <- agenthost.AskMsg{Req: req, Reply: reply}:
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
