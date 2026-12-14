package tui

// This file holds the ask tests' stand-in for the host's execution side. The
// loop itself runs inside the host now; these two helpers drive the real runtime
// loop and the real Prompter from a test so the question round trip is exercised
// without assembling a whole session.

import (
	"context"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/runtime"
)

// newEventChan is the buffered channel a test's run messages travel on. It is the
// test-side twin of the host's own bounded, blocking channel.
func newEventChan() chan tea.Msg { return make(chan tea.Msg, 64) }

// pump runs one loop on the calling goroutine (callers start it with `go`),
// reporting the model's own messages on ch: the events are the ones a run
// produces and the last message is the run's end, so a test can drain it exactly
// the way the model's Update loop does.
func pump(ctx context.Context, ch chan tea.Msg, agentCtx *agentcore.AgentContext, cfg runtime.RunConfig, onEvent func(agentcore.AgentEvent)) {
	stream := runtime.StartRun(ctx, agentCtx, cfg)
	_, err := runtime.DrainStream(ctx, stream, runtime.StreamHandler{OnEvent: onEvent})
	ch <- runEndMsg{err: err}
}
