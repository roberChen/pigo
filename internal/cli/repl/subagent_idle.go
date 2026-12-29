// This file implements the REPL's AutoIdle sub-agent delivery path
// (tasks/spec-subagent-dispatch-reliability.md §3.5): while the prompt is idle
// the main loop selects on the human input channel and the background sub-agent
// completion broadcast, and a completed report starts a synthetic run with
// Origin=subagent_report and the delivered OutcomeIDs.
package repl

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/trust"
)

// replNonInteractiveKey marks a REPL run started without a human at the
// keyboard (an idle sub-agent report). It lets helpers fail closed instead of
// reading the shared input channel.
type replNonInteractiveKey struct{}

// withNonInteractiveRun tags ctx as an unattended synthetic run.
func withNonInteractiveRun(ctx context.Context) context.Context {
	return context.WithValue(ctx, replNonInteractiveKey{}, true)
}

// isNonInteractiveRun reports whether ctx belongs to an unattended synthetic
// run.
func isNonInteractiveRun(ctx context.Context) bool {
	v, _ := ctx.Value(replNonInteractiveKey{}).(bool)
	return v
}

// beforeToolCallForRun returns the trust gate for a turn: the interactive
// terminal confirmation for a human prompt, and a fail-closed gate for an
// unattended synthetic report run (which must not block reading stdin).
func beforeToolCallForRun(deps *replDeps, out io.Writer, synthetic bool) func(context.Context, agentcore.AgentToolCall) *agentcore.BeforeToolCallDecision {
	if !synthetic {
		return trust.BeforeToolCall(deps.trust, deps.cwd, deps.in, out, deps.confirmMu)
	}
	if deps.trust == nil {
		return nil
	}
	return func(_ context.Context, call agentcore.AgentToolCall) *agentcore.BeforeToolCallDecision {
		if !trust.SideEffectTools[call.Name] {
			return nil
		}
		if deps.trust.IsTrusted(deps.cwd) {
			return nil
		}
		msg := fmt.Sprintf("tool %q blocked: %s is not trusted (unattended sub-agent report run; use /trust to trust this project)", call.Name, deps.cwd)
		content := agentcore.ContentList{agentcore.NewTextContent(msg)}
		return &agentcore.BeforeToolCallDecision{Block: true, Content: &content}
	}
}

// replLineResult is one line the shared reader goroutine produced. It is a
// package-level type so the idle wait helper can select on the same channel as
// the main loop.
type replLineResult struct {
	raw string
	err error
}

// replRunInput is the REPL's synthetic-input analogue of agenthost's
// QueuedPrompt: the human prompt path leaves Origin/OutcomeIDs empty, while an
// idle sub-agent report fills both so the persisted UserMessage records its
// provenance and delivery ids.
type replRunInput struct {
	Prompt     string
	Content    agentcore.ContentList
	Origin     string
	OutcomeIDs []string
	Batch      *runtime.DeliveryBatch
}

// syntheticInputFromSubagentMessages aggregates the delivered report messages
// into one synthetic run input. The report text is their concatenated content;
// the outcome ids are the union of every UserMessage.OutcomeIDs supplied by the
// registry.
func syntheticInputFromSubagentMessages(msgs []agentcore.AgentMessage) (replRunInput, bool) {
	var text strings.Builder
	var outcomeIDs []string
	seen := make(map[string]bool)
	for _, msg := range msgs {
		um, ok := msg.(agentcore.UserMessage)
		if !ok {
			continue
		}
		body := agentcore.ContentToText(um.Content)
		if strings.TrimSpace(body) == "" {
			continue
		}
		if text.Len() > 0 {
			text.WriteString("\n\n")
		}
		text.WriteString(body)
		for _, id := range um.OutcomeIDs {
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			outcomeIDs = append(outcomeIDs, id)
		}
	}
	if strings.TrimSpace(text.String()) == "" {
		return replRunInput{}, false
	}
	return replRunInput{
		Prompt:     text.String(),
		Content:    agentcore.ContentList{agentcore.NewTextContent(text.String())},
		Origin:     agentcore.UserMessageOriginSubAgentReport,
		OutcomeIDs: outcomeIDs,
	}, true
}

// runIdleSubAgentReport tries to consume completed background sub-agent
// reports and run one synthetic turn for them. It reports whether a run was
// started. A cancelling signal (Ctrl-C) during the synthetic run suppresses
// further automatic runs until the next human input, so a cancelled auto-run is
// not retried in a loop while the user is trying to regain control.
func runIdleSubAgentReport(out io.Writer, deps *replDeps, setCancel func(context.CancelFunc)) bool {
	if deps == nil || deps.subagentJobs == nil || deps.subAgentAutoSuppressed {
		return false
	}
	ctx := context.Background()
	if deps.header.ID != "" {
		ctx = agentcore.WithSessionID(ctx, deps.header.ID)
	}
	batch := deps.subagentJobs.ReserveFollowUpMessagesNow(ctx, nil)
	if batch == nil {
		return false
	}
	input, ok := syntheticInputFromSubagentMessages(batch.Messages)
	if !ok {
		batch.Release()
		return false
	}
	input.Batch = batch
	fmt.Fprintln(out, "[subagent report]")
	runCtx, cancel := context.WithCancel(context.Background())
	if setCancel != nil {
		setCancel(cancel)
	}
	preTurnLeaf := deps.curLeaf
	streamRunInput(runCtx, out, deps, input)
	canceled := runCtx.Err() != nil
	cancel()
	if setCancel != nil {
		setCancel(nil)
	}
	deps.header.Model = deps.live.Model
	deps.header.Provider = deps.live.ProviderName
	if perr := persistREPLWithOutcomes(context.Background(), out, deps); perr != nil {
		fmt.Fprintf(out, "pigo: session save failed: %v\n", perr)
	}
	deps.snap.Commit(preTurnLeaf, rewindLabel("[subagent report]"))
	if canceled {
		deps.subAgentAutoSuppressed = true
	}
	return true
}

// waitForInputOrIdleReport blocks until a human line is available or a
// completed background sub-agent report can start a synthetic run. Human input
// always wins: the local input channel is checked non-blockingly before any
// report is taken, and the completion broadcast is captured before that check
// so a completion racing the check cannot be missed.
func waitForInputOrIdleReport(out io.Writer, deps *replDeps, localCh <-chan replLineResult, setCancel func(context.CancelFunc)) (replLineResult, bool) {
	if deps == nil || deps.subagentJobs == nil || deps.subAgentAutoSuppressed {
		return <-localCh, false
	}
	for {
		changed := deps.subagentJobs.Changed()
		select {
		case res := <-localCh:
			return res, false
		default:
		}
		if runIdleSubAgentReport(out, deps, setCancel) {
			return replLineResult{}, true
		}
		select {
		case res := <-localCh:
			return res, false
		case <-changed:
			// Re-capture and re-check: a human line may have arrived with the
			// completion, and it must be handled first.
		}
	}
}
