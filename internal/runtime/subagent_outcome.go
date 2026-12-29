// This file implements the structured terminal outcome contract for sub-agent
// runs (subagent dispatch reliability): the outcome record, bounded/redacted
// rendering, error-chain causes and the ToolFailure wrapper used by the
// agenttool executor.
package runtime

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/redact"
)

// ErrorCause is one link in a sub-agent error chain.
type ErrorCause struct {
	Class   string `json:"class,omitempty"`
	Message string `json:"message,omitempty"`
	Unwrap  string `json:"unwrap,omitempty"`
}

// SubAgentOutcome is the terminal record for one sub-agent dispatch.
type SubAgentOutcome struct {
	OutcomeID       string       `json:"outcome_id"`
	RunID           string       `json:"run_id,omitempty"`
	ToolCallID      string       `json:"tool_call_id,omitempty"`
	JobID           string       `json:"job_id,omitempty"`
	Agent           string       `json:"agent,omitempty"`
	Description     string       `json:"description,omitempty"`
	Mode            string       `json:"mode,omitempty"`
	Isolation       string       `json:"isolation,omitempty"`
	Status          string       `json:"status"`
	ErrorClass      string       `json:"error_class,omitempty"`
	Error           string       `json:"error,omitempty"`
	StopReason      string       `json:"stop_reason,omitempty"`
	ErrorMessage    string       `json:"error_message,omitempty"`
	ErrorCauses     []ErrorCause `json:"error_causes,omitempty"`
	Report          string       `json:"report,omitempty"`
	ReportBytes     int64        `json:"report_bytes,omitempty"`
	ReportTruncated bool         `json:"report_truncated,omitempty"`
	Durable         bool         `json:"durable"`
	PersistError    string       `json:"persist_error,omitempty"`
	ChildSessionID  string       `json:"child_session_id,omitempty"`
	ParentSessionID string       `json:"parent_session_id,omitempty"`
	ScopeKind       string       `json:"scope_kind,omitempty"`
	ScopeToken      string       `json:"scope_token,omitempty"`
	StartedAt       time.Time    `json:"started_at,omitempty"`
	FinishedAt      time.Time    `json:"finished_at,omitempty"`
	DurationMS      int64        `json:"duration_ms,omitempty"`
	LogDir          string       `json:"log_dir,omitempty"`
	LogPath         string       `json:"log_path,omitempty"`
	SessionPath     string       `json:"session_path,omitempty"`
	Command         string       `json:"command,omitempty"`
	ChildPID        int          `json:"child_pid,omitempty"`
	ExitCode        *int         `json:"exit_code,omitempty"`
	Signal          string       `json:"signal,omitempty"`
	RPCErrorCode    int          `json:"rpc_error_code,omitempty"`
	StderrTail      string       `json:"stderr_tail,omitempty"`
	Stack           string       `json:"stack,omitempty"`
}

// SubAgentOutcome status values.
const (
	OutcomeStatusDone      = "done"
	OutcomeStatusFailed    = "failed"
	OutcomeStatusCancelled = "cancelled"
	OutcomeStatusTimeout   = "timeout"
	OutcomeStatusAborted   = "aborted"
)

// Sub-agent scope kinds. Session scopes share a stable token for the parent
// session; ephemeral scopes (/btw, sessionless SDK) are private to one run.
const (
	SubAgentScopeSession   = "session"
	SubAgentScopeEphemeral = "ephemeral"
)

// Termination sentinels propagated via context.WithCancelCause/WithTimeoutCause
// and process transport errors.
var (
	ErrSubAgentTimeout   = errors.New("subagent: timeout")
	ErrSubAgentCancelled = errors.New("subagent: cancelled")
	ErrSubAgentShutdown  = errors.New("subagent: shutdown")
	ErrProcessExited     = errors.New("subagent: process exited")
	ErrRPC               = errors.New("subagent: rpc error")
	ErrOutcomeInboxFull  = errors.New("subagent: outcome inbox full")
	ErrOutcomeLeaseHeld  = errors.New("subagent: outcome lease held")
	ErrSubAgentPanic     = errors.New("subagent: panic")
)

// Outcome size bounds (approved design §3.3).
const (
	MaxOutcomeReportBytes = 256 << 10
	MaxOutcomeStderrBytes = 32 << 10
	MaxOutcomeErrorBytes  = 8 << 10
	MaxOutcomeStackBytes  = 8 << 10
	MaxOutcomeJSONBytes   = 512 << 10
	MaxErrorCauses        = 16
)

var outcomeFallbackSeq atomic.Uint64

// newOutcomeID returns the opaque, collision-resistant outcome id ("out-" + 32
// hex characters).
func newOutcomeID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "out-" + hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("out-%032x", uint64(time.Now().UnixNano())^outcomeFallbackSeq.Add(0x9e3779b97f4a7c15))
}

// outcomeStatus derives the terminal status from the run context and stop reason.
func outcomeStatus(ctx context.Context, stopReason string, err error) string {
	cause := context.Cause(ctx)
	switch {
	case errors.Is(cause, ErrSubAgentTimeout) || errors.Is(ctx.Err(), context.DeadlineExceeded):
		return OutcomeStatusTimeout
	case errors.Is(cause, ErrSubAgentShutdown):
		return OutcomeStatusFailed
	case errors.Is(cause, ErrSubAgentCancelled) || errors.Is(ctx.Err(), context.Canceled):
		return OutcomeStatusCancelled
	case stopReason == agentcore.StopReasonAborted:
		return OutcomeStatusAborted
	case stopReason == agentcore.StopReasonError || err != nil:
		return OutcomeStatusFailed
	default:
		return OutcomeStatusDone
	}
}

// errorClassOf classifies a decoded sub-agent failure for logs and diagnostics.
func errorClassOf(ctx context.Context, stopReason string, err error) string {
	cause := context.Cause(ctx)
	switch {
	case errors.Is(cause, ErrSubAgentTimeout) || errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "timeout"
	case errors.Is(cause, ErrSubAgentShutdown):
		return "shutdown"
	case errors.Is(cause, ErrSubAgentCancelled) || errors.Is(ctx.Err(), context.Canceled):
		return "cancelled"
	case stopReason == agentcore.StopReasonAborted:
		return "aborted"
	case errors.Is(err, ErrProcessExited):
		return "process"
	case errors.Is(err, ErrRPC):
		return "rpc"
	case errors.Is(err, ErrOutcomeInboxFull):
		return "persist"
	case errors.Is(err, ErrSubAgentPanic):
		return "panic"
	case stopReason == agentcore.StopReasonError:
		return "provider"
	case err != nil:
		return "runtime"
	default:
		return ""
	}
}

// classifyErrorCause assigns a stable class to one error chain link.
func classifyErrorCause(err error) string {
	switch {
	case errors.Is(err, ErrSubAgentTimeout), errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, ErrSubAgentShutdown):
		return "shutdown"
	case errors.Is(err, ErrSubAgentCancelled), errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, ErrProcessExited):
		return "process"
	case errors.Is(err, ErrRPC):
		return "rpc"
	case errors.Is(err, ErrOutcomeInboxFull):
		return "persist"
	case errors.Is(err, ErrSubAgentPanic):
		return "panic"
	default:
		return "runtime"
	}
}

// errorChainToCauses flattens an error chain to at most max links.
func errorChainToCauses(err error, max int) []ErrorCause {
	if err == nil {
		return nil
	}
	if max <= 0 || max > MaxErrorCauses {
		max = MaxErrorCauses
	}
	var out []ErrorCause
	for e := err; e != nil && len(out) < max; e = errors.Unwrap(e) {
		next := errors.Unwrap(e)
		uc := ""
		if next != nil {
			uc = classifyErrorCause(next) + ": " + trimUTF8(redact.Redact(next.Error()), MaxOutcomeErrorBytes)
		}
		out = append(out, ErrorCause{
			Class:   classifyErrorCause(e),
			Message: trimUTF8(redact.Redact(e.Error()), MaxOutcomeErrorBytes),
			Unwrap:  uc,
		})
	}
	return out
}

// trimUTF8 truncates s to at most max bytes without splitting a UTF-8 rune.
func trimUTF8(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.ValidString(s[:cut]) {
		cut--
	}
	return s[:cut]
}

// truncateUTF8 truncates s to max bytes and reports whether it was cut.
func truncateUTF8(s string, max int) (string, bool) {
	if max <= 0 || len(s) <= max {
		return s, false
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

// normalizeOutcome redacts and bounds every model-visible/durable outcome field.
func normalizeOutcome(o *SubAgentOutcome) *SubAgentOutcome {
	if o == nil {
		return nil
	}
	if o.OutcomeID == "" {
		o.OutcomeID = newOutcomeID()
	}
	// Redact before measuring; credentials must never reach the parent context,
	// session JSONL, task_output or durable store.
	o.Description = redact.Redact(o.Description)
	o.Error = trimUTF8(redact.Redact(o.Error), MaxOutcomeErrorBytes)
	o.ErrorMessage = trimUTF8(redact.Redact(o.ErrorMessage), MaxOutcomeErrorBytes)
	o.PersistError = trimUTF8(redact.Redact(o.PersistError), MaxOutcomeErrorBytes)
	o.StderrTail = trimUTF8(redact.Redact(o.StderrTail), MaxOutcomeStderrBytes)
	o.Stack = trimUTF8(redact.Redact(o.Stack), MaxOutcomeStackBytes)
	o.Command = redact.Redact(o.Command)
	for i := range o.ErrorCauses {
		o.ErrorCauses[i].Message = trimUTF8(redact.Redact(o.ErrorCauses[i].Message), MaxOutcomeErrorBytes)
		o.ErrorCauses[i].Unwrap = trimUTF8(redact.Redact(o.ErrorCauses[i].Unwrap), MaxOutcomeErrorBytes)
	}
	report := redact.Redact(o.Report)
	o.ReportBytes = int64(len(report))
	var cut bool
	o.Report, cut = truncateUTF8(report, MaxOutcomeReportBytes)
	o.ReportTruncated = o.ReportTruncated || cut
	if o.DurationMS == 0 && !o.StartedAt.IsZero() && !o.FinishedAt.IsZero() {
		o.DurationMS = o.FinishedAt.Sub(o.StartedAt).Milliseconds()
	}
	return o
}

// formatSubAgentOutcome renders an outcome as the model-facing failure text.
// The frozen ordering keeps status/error/session/location fields first so the
// executor's head/tail clipping retains actionable information.
func formatSubAgentOutcome(o *SubAgentOutcome) string {
	if o == nil {
		return "(sub-agent failed without an outcome)"
	}
	o = normalizeOutcome(o)
	var b []byte
	b = fmt.Appendf(b, "sub-agent %q %s", o.Agent, o.Status)
	if o.ErrorClass != "" {
		b = fmt.Appendf(b, " (error_class: %s)", o.ErrorClass)
	}
	if o.Mode != "" {
		b = fmt.Appendf(b, ", mode: %s", o.Mode)
	}
	if o.Isolation != "" {
		b = fmt.Appendf(b, ", isolation: %s", o.Isolation)
	}
	b = append(b, '\n')
	if o.OutcomeID != "" {
		b = fmt.Appendf(b, "outcome_id: %s\n", o.OutcomeID)
	}
	if o.ToolCallID != "" {
		b = fmt.Appendf(b, "tool_call_id: %s\n", o.ToolCallID)
	}
	if o.RunID != "" && o.RunID != o.ToolCallID {
		b = fmt.Appendf(b, "run_id: %s\n", o.RunID)
	}
	if o.JobID != "" {
		b = fmt.Appendf(b, "job_id: %s\n", o.JobID)
	}
	if o.Error != "" {
		b = fmt.Appendf(b, "error: %s\n", o.Error)
	}
	for i, cause := range o.ErrorCauses {
		b = fmt.Appendf(b, "cause[%d] (%s): %s\n", i, cause.Class, cause.Message)
	}
	if o.StopReason != "" {
		b = fmt.Appendf(b, "stop_reason: %s\n", o.StopReason)
	}
	if o.ErrorMessage != "" && o.ErrorMessage != o.Error {
		b = fmt.Appendf(b, "error_message: %s\n", o.ErrorMessage)
	}
	if o.ChildSessionID != "" {
		b = fmt.Appendf(b, "child_session_id: %s\n", o.ChildSessionID)
	}
	if o.ParentSessionID != "" {
		b = fmt.Appendf(b, "parent_session_id: %s\n", o.ParentSessionID)
	}
	if o.LogDir != "" {
		b = fmt.Appendf(b, "log_dir: %s\n", o.LogDir)
	}
	if o.LogPath != "" {
		b = fmt.Appendf(b, "log_path: %s\n", o.LogPath)
	}
	if o.SessionPath != "" {
		b = fmt.Appendf(b, "session_path: %s\n", o.SessionPath)
	}
	if o.Command != "" {
		b = fmt.Appendf(b, "command: %s\n", o.Command)
	}
	if o.ChildPID != 0 {
		b = fmt.Appendf(b, "child_pid: %d\n", o.ChildPID)
	}
	if o.ExitCode != nil {
		b = fmt.Appendf(b, "exit_code: %d\n", *o.ExitCode)
	}
	if o.Signal != "" {
		b = fmt.Appendf(b, "signal: %s\n", o.Signal)
	}
	if o.RPCErrorCode != 0 {
		b = fmt.Appendf(b, "rpc_error_code: %d\n", o.RPCErrorCode)
	}
	if o.StderrTail != "" {
		b = fmt.Appendf(b, "stderr_tail:\n%s\n", o.StderrTail)
	}
	if o.Durable || o.PersistError != "" {
		b = fmt.Appendf(b, "durable: %t\n", o.Durable)
	}
	if o.PersistError != "" {
		b = fmt.Appendf(b, "persist_error: %s\n", o.PersistError)
	}
	if o.Report != "" {
		b = fmt.Appendf(b, "partial_report:\n%s\n", o.Report)
		if o.ReportTruncated {
			b = fmt.Appendf(b, "[report truncated at %d of %d bytes]\n", len(o.Report), o.ReportBytes)
		}
	}
	if o.Stack != "" {
		b = fmt.Appendf(b, "stack:\n%s\n", o.Stack)
	}
	b = fmt.Appendf(b, "duration_ms: %d", o.DurationMS)
	return string(b)
}

// subAgentToolFailure is an error carrying the structured result the executor
// places in the ToolResultMessage while still reporting the failure as an error.
type subAgentToolFailure struct {
	err    error
	result agentcore.AgentToolResult
}

func (e *subAgentToolFailure) Error() string { return e.err.Error() }
func (e *subAgentToolFailure) Unwrap() error { return e.err }
func (e *subAgentToolFailure) ToolResult() agentcore.AgentToolResult {
	return e.result
}

// outcomeFailureResult builds the ToolFailure for a structured terminal outcome.
func outcomeFailureResult(o *SubAgentOutcome, err error) error {
	o = normalizeOutcome(o)
	text := redact.Redact(formatSubAgentOutcome(o))
	if len(o.Report) > MaxOutcomeReportBytes {
		o.Report = trimUTF8(o.Report, MaxOutcomeReportBytes)
		o.ReportTruncated = true
	}
	result := agentcore.AgentToolResult{
		Content:    agentcore.ContentList{agentcore.NewTextContent(text)},
		Details:    o,
		IsError:    true,
		OutcomeIDs: []string{o.OutcomeID},
	}
	if err == nil {
		err = errors.New(text)
	}
	return &subAgentToolFailure{err: errors.New(redact.Redact(err.Error())), result: result}
}

// outcomeDetails returns consistent Details keys for successful tool results.
func outcomeDetails(o *SubAgentOutcome) map[string]any {
	o = normalizeOutcome(o)
	m := map[string]any{
		"outcomeId": o.OutcomeID,
		"status":    o.Status,
		"agent":     o.Agent,
		"durable":   o.Durable,
		"outcome":   o,
	}
	if o.ChildSessionID != "" {
		m["sessionId"] = o.ChildSessionID
	}
	if o.JobID != "" {
		m["jobId"] = o.JobID
	}
	if o.Mode != "" {
		m["mode"] = o.Mode
	}
	return m
}

// newSubAgentOutcome builds a complete outcome record for a foreground dispatch.
func newSubAgentOutcome(ctx context.Context, spec SubAgentSpec, run SubAgentRunInfo, jobID, report, sessionID string, err error) *SubAgentOutcome {
	now := time.Now()
	stopReason := ""
	var inner *SubAgentOutcome
	var tf *subAgentToolFailure
	if errors.As(err, &tf) {
		if o, ok := tf.result.Details.(*SubAgentOutcome); ok && o != nil {
			inner = o
			stopReason = o.StopReason
		}
	}
	status := outcomeStatus(ctx, stopReason, err)
	o := &SubAgentOutcome{
		OutcomeID: newOutcomeID(), RunID: run.ID, ToolCallID: run.ID, JobID: jobID,
		Agent: spec.Name, Description: run.Description, Mode: run.Mode, Isolation: run.Isolation,
		Status: status, ErrorClass: errorClassOf(ctx, stopReason, err), StopReason: stopReason,
		Report: report, ChildSessionID: sessionID, ParentSessionID: agentcore.SessionIDFromContext(ctx),
		StartedAt: run.StartedAt, FinishedAt: now,
		LogDir: loggingDir(), LogPath: loggingPath(),
	}
	o.ScopeKind, o.ScopeToken = subAgentScopeFromContext(ctx)
	if o.Mode == "" {
		o.Mode = SubAgentModeSync
	}
	if o.Isolation == "" {
		o.Isolation = SubAgentIsolationGoroutine.String()
	}
	if o.StartedAt.IsZero() {
		o.StartedAt = now
	}
	if o.SessionPath == "" && o.ChildSessionID != "" {
		o.SessionPath = subAgentSessionPath(o.ChildSessionID)
	}
	o.DurationMS = o.FinishedAt.Sub(o.StartedAt).Milliseconds()
	if err != nil {
		o.Error = redact.Redact(err.Error())
		o.ErrorCauses = errorChainToCauses(err, MaxErrorCauses)
	}
	if inner != nil {
		o.ErrorMessage = inner.ErrorMessage
		if len(o.ErrorCauses) == 0 {
			o.ErrorCauses = inner.ErrorCauses
		}
		if inner.ChildSessionID != "" {
			o.ChildSessionID = inner.ChildSessionID
		}
		if inner.Report != "" && o.Report == "" {
			o.Report = inner.Report
		}
		if inner.Stack != "" {
			o.Stack = inner.Stack
		}
	}
	if o.Report != "" {
		o.Report = redact.Redact(o.Report)
	}
	return normalizeOutcome(o)
}

// lastAssistantText returns the most recent assistant text in a child context,
// used to preserve the partial report when a run fails or is cancelled.
func lastAssistantText(msgs agentcore.MessageList) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		am, ok := msgs[i].(agentcore.AssistantMessage)
		if !ok {
			continue
		}
		if text := agentcore.ContentToText(am.Content); text != "" {
			return text
		}
	}
	return ""
}

// sortedStringKeys is kept for deterministic map rendering in tests/callers.
func sortedStringKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

// buildJobOutcome constructs the terminal outcome for a background job,
// including successful runs (every terminal outcome has an OutcomeID).
func buildJobOutcome(job *subAgentJob, text, sessionID string, err error) *SubAgentOutcome {
	if job == nil {
		return nil
	}
	now := time.Now()
	status := outcomeStatus(job.runCtx, "", err)
	var inner *SubAgentOutcome
	var tf *subAgentToolFailure
	if errors.As(err, &tf) {
		if o, ok := tf.result.Details.(*SubAgentOutcome); ok && o != nil {
			inner = o
		}
	}
	o := &SubAgentOutcome{
		OutcomeID: newOutcomeID(), RunID: job.id, JobID: job.id, ToolCallID: job.id,
		Agent: job.agent, Description: job.description, Mode: SubAgentModeAsync,
		Isolation: SubAgentIsolationGoroutine.String(), Status: status,
		Report: text, ChildSessionID: sessionID, ParentSessionID: job.originSessionID,
		ScopeKind: job.scopeKind, ScopeToken: job.scopeToken,
		StartedAt: job.startedAt, FinishedAt: now, DurationMS: now.Sub(job.startedAt).Milliseconds(),
		LogDir: loggingDir(), LogPath: loggingPath(),
	}
	if o.ScopeKind == "" {
		o.ScopeKind = SubAgentScopeEphemeral
	}
	if o.SessionPath == "" && o.ChildSessionID != "" {
		o.SessionPath = subAgentSessionPath(o.ChildSessionID)
	}
	if err != nil {
		o.Error = redact.Redact(err.Error())
		o.ErrorClass = errorClassOf(job.runCtx, "", err)
		o.ErrorCauses = errorChainToCauses(err, MaxErrorCauses)
	}
	if inner != nil {
		o.ErrorClass = inner.ErrorClass
		o.StopReason = inner.StopReason
		o.ErrorMessage = inner.ErrorMessage
		if len(o.ErrorCauses) == 0 {
			o.ErrorCauses = inner.ErrorCauses
		}
		if inner.ChildSessionID != "" {
			o.ChildSessionID = inner.ChildSessionID
		}
		if inner.Report != "" && o.Report == "" {
			o.Report = inner.Report
		}
		if inner.Stack != "" {
			o.Stack = inner.Stack
		}
		if inner.OutcomeID != "" {
			// Keep the child's outcome id stable across the ToolFailure wrapper so
			// tool result acknowledgements and durable delivery refer to one ID.
			o.OutcomeID = inner.OutcomeID
		}
	}
	return normalizeOutcome(o)
}

// jobOutcomeFromError is retained as a narrow helper for callers that only need
// an error outcome; it delegates to buildJobOutcome.
func jobOutcomeFromError(job *subAgentJob, sessionID string, err error) *SubAgentOutcome {
	report := ""
	if job != nil {
		job.mu.Lock()
		report = job.result
		job.mu.Unlock()
	}
	return buildJobOutcome(job, report, sessionID, err)
}
