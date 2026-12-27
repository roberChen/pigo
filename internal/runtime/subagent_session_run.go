// This file implements the process-isolated (--subagent-rpc) side of sub-agent
// session persistence. A process child runs the same loop as a goroutine child,
// so it opens, compacts, and saves its own session the same way: the parent
// forwards its session id and store directory over the RPC (the child's env is
// scrubbed of PIGO_HOME), and the child attaches the checkpoint through
// AppendCompactedContext and reports its session id back for continuation.
package runtime

import (
	"context"
	"fmt"

	"github.com/roberChen/pigo/internal/agentcore"
)

// SubAgentSessionRun identifies the persisted session a sub-agent run opens.
// An empty ParentSession means the run has no backing session (SDK/no store) and
// nothing is persisted; StoreDir is the parent-resolved store directory, empty
// falling back to the child's default store.
type SubAgentSessionRun struct {
	ParentSession string
	ContinueID    string
	AgentName     string
	StoreDir      string
}

// RunSubAgentOncePersisted runs one sub-agent loop to completion and persists the
// child session when opts carries a parent session id. It is the process-child
// counterpart of the goroutine run child: it opens/continues the child session,
// installs the persist-before-compaction and history-commit hooks, saves the
// closing transcript, and reports the child session id for continuation.
func RunSubAgentOncePersisted(ctx context.Context, systemPrompt, prompt string, tools []agentcore.AgentTool, runCfg RunConfig, opts SubAgentSessionRun) (SubAgentRunResult, error) {
	sess, prior, err := openSubAgentSessionIn(
		opts.StoreDir, opts.ParentSession, opts.ContinueID, opts.AgentName,
		runCfg.LoopConfig.Model, runCfg.LoopConfig.Provider, systemPrompt,
	)
	if err != nil {
		return SubAgentRunResult{}, err
	}
	if sess != nil {
		// Nested sub-agents dispatched by this child parent their sessions to it,
		// and the run's own events carry the child session id.
		runCfg.SessionID = sess.header.ID
		runCfg.BeforeCompaction = func(_ context.Context, msgs agentcore.MessageList) (int, error) {
			if err := sess.save(msgs); err != nil {
				return 0, err
			}
			return sess.persisted, nil
		}
		prevCommit := runCfg.OnHistoryCommit
		runCfg.OnHistoryCommit = func(ev agentcore.AgentEvent, msgs agentcore.MessageList) {
			if prevCommit != nil {
				prevCommit(ev, msgs)
			}
			if ce, ok := ev.(agentcore.CompactionEvent); ok && ce.ErrorMessage == "" && !ce.Retrying && ce.SummarizedCount > 0 {
				sess.compacted = true
			}
		}
	}
	msgs := make(agentcore.MessageList, 0, len(prior)+1)
	msgs = append(msgs, prior...)
	msgs = append(msgs, agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(prompt)}})
	childCtx := &agentcore.AgentContext{
		SystemPrompt: systemPrompt,
		Messages:     msgs,
		Tools:        tools,
	}
	stream := StartRun(ctx, childCtx, runCfg)
	final, err := DrainStream(ctx, stream, StreamHandler{})
	if err == nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		// Persist whatever the child produced before failing, so the transcript on
		// disk matches what the parent was told.
		_ = sess.save(childCtx.Messages)
		return SubAgentRunResult{}, err
	}
	text := ""
	if final != nil {
		text = agentcore.ContentToText(final.Content)
	}
	if text == "" && final != nil && (final.StopReason == agentcore.StopReasonError || final.StopReason == agentcore.StopReasonAborted) && final.ErrorMessage != "" {
		text = final.ErrorMessage
	}
	agentName := opts.AgentName
	if agentName == "" {
		agentName = "sub-agent"
	}
	if text == "" && sess != nil {
		text = fmt.Sprintf("(sub-agent %q produced no text output)", agentName)
	}
	sessionID := ""
	if sess != nil {
		sessionID = sess.header.ID
		if saveErr := sess.save(childCtx.Messages); saveErr != nil {
			text += fmt.Sprintf("\n\nwarning: could not save the sub-agent transcript: %v", saveErr)
		}
		text += fmt.Sprintf("\n\n[sub-agent session: %s]", sessionID)
	}
	if final != nil && (final.StopReason == agentcore.StopReasonError || final.StopReason == agentcore.StopReasonAborted) {
		if text == "" {
			text = string(final.StopReason)
		}
		return SubAgentRunResult{Text: text, SessionID: sessionID}, fmt.Errorf("sub-agent failed (%s): %s", final.StopReason, text)
	}
	return SubAgentRunResult{Text: text, SessionID: sessionID}, nil
}
