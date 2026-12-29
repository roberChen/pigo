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
	"path/filepath"
	"strings"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/logging"
	"github.com/roberChen/pigo/internal/redact"
	"github.com/roberChen/pigo/internal/session"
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
	agentName := opts.AgentName
	if agentName == "" {
		agentName = "sub-agent"
	}
	res := SubAgentRunResult{LogDir: loggingDir(), LogPath: loggingPath()}
	sess, prior, err := openSubAgentSessionIn(
		opts.StoreDir, opts.ParentSession, opts.ContinueID, opts.AgentName,
		runCfg.LoopConfig.Model, runCfg.LoopConfig.Provider, systemPrompt,
	)
	if err != nil {
		res.Status = OutcomeStatusFailed
		res.ErrorClass = "setup"
		res.ErrorMessage = err.Error()
		res.ErrorCauses = errorChainToCauses(err, MaxErrorCauses)
		return res, err
	}
	if sess != nil {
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
	text := ""
	if final != nil {
		text = agentcore.ContentToText(final.Content)
	}
	partial := lastAssistantText(childCtx.Messages)
	if partial == "" {
		partial = text
	}
	sessionID := ""
	sessionPath := ""
	if sess != nil {
		sessionID = sess.header.ID
		sessionPath = filepath.Join(sess.store.Dir(), session.FileName(sessionID))
		res.SessionID = sessionID
		res.SessionPath = sessionPath
	}
	saveChild := func() error {
		if sess == nil {
			return nil
		}
		return sess.save(childCtx.Messages)
	}
	fillFailure := func(status, class, msg string, causes []ErrorCause, stop string) {
		res.Status = status
		res.ErrorClass = class
		res.ErrorMessage = trimUTF8(redact.Redact(msg), MaxOutcomeErrorBytes)
		res.ErrorCauses = causes
		res.StopReason = stop
		res.PartialText = trimUTF8(redact.Redact(partial), MaxOutcomeReportBytes)
		res.Text = res.PartialText
		res.ReportBytes = int64(len(partial))
		if len(res.PartialText) < len(partial) {
			res.ReportTruncated = true
		}
	}
	if err != nil {
		saveErr := saveChild()
		if saveErr != nil {
			logging.Resolve(ctx).With("component", "subagent.child", "session_id", sessionID).Error("child session save failed", "error", saveErr)
		}
		fillFailure(outcomeStatus(ctx, "", err), errorClassOf(ctx, "", err), err.Error(), errorChainToCauses(err, MaxErrorCauses), "")
		if saveErr != nil {
			res.ErrorClass = "persist"
			res.ErrorMessage = trimUTF8(redact.Redact(res.ErrorMessage+"\nsave child session: "+saveErr.Error()), MaxOutcomeErrorBytes)
		}
		return res, err
	}
	if final != nil && (final.StopReason == agentcore.StopReasonError || final.StopReason == agentcore.StopReasonAborted) {
		msg := final.ErrorMessage
		if msg == "" {
			msg = text
		}
		if msg == "" {
			msg = string(final.StopReason)
		}
		wrapped := fmt.Errorf("sub-agent failed (%s): %s", final.StopReason, msg)
		saveErr := saveChild()
		fillFailure(outcomeStatus(ctx, final.StopReason, nil), errorClassOf(ctx, final.StopReason, nil), wrapped.Error(), errorChainToCauses(wrapped, MaxErrorCauses), final.StopReason)
		if saveErr != nil {
			res.ErrorClass = "persist"
			res.ErrorMessage = trimUTF8(redact.Redact(res.ErrorMessage+"\nsave child session: "+saveErr.Error()), MaxOutcomeErrorBytes)
		}
		return res, wrapped
	}
	if text == "" {
		text = fmt.Sprintf("(sub-agent %q produced no text output)", agentName)
	}
	if saveErr := saveChild(); saveErr != nil {
		logging.Resolve(ctx).With("component", "subagent.child", "session_id", sessionID).Error("child session save failed", "error", saveErr)
		// Preserve the report and session reference while reporting the persistence
		// failure explicitly (status failed + error_class persist).
		res.Text = trimUTF8(redact.Redact(text), MaxOutcomeReportBytes)
		res.PartialText = res.Text
		res.ReportBytes = int64(len(text))
		res.Status = OutcomeStatusFailed
		res.ErrorClass = "persist"
		res.ErrorMessage = trimUTF8(redact.Redact("save child session: "+saveErr.Error()), MaxOutcomeErrorBytes)
		res.ErrorCauses = errorChainToCauses(saveErr, MaxErrorCauses)
		res.SessionID = sessionID
		res.SessionPath = sessionPath
		return res, saveErr
	}
	if sessionID != "" && !strings.Contains(text, "[sub-agent session: "+sessionID+"]") {
		text += fmt.Sprintf("\n\n[sub-agent session: %s]", sessionID)
	}
	res.Text = trimUTF8(redact.Redact(text), MaxOutcomeReportBytes)
	res.PartialText = res.Text
	res.ReportBytes = int64(len(text))
	if len(res.Text) < len(text) {
		res.ReportTruncated = true
	}
	res.SessionID = sessionID
	res.SessionPath = sessionPath
	res.Status = OutcomeStatusDone
	return res, nil
}
