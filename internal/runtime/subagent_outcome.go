// This file implements the structured terminal outcome contract for sub-agent
// runs (subagent dispatch reliability): a single outcome record carries the
// child's status, report, error class/causes, session and log locations, and is
// rendered into a bounded, model-readable failure result.
package runtime

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
)

// SubAgentOutcome is the terminal record for one sub-agent dispatch. OutcomeID
// is stable across retries of the surrounding tool call only in the sense that
// it is generated once per actual dispatch; the task tools themselves are never
// retried.
type SubAgentOutcome struct {
	OutcomeID      string            `json:"outcome_id"`
	RunID          string            `json:"run_id,omitempty"`
	ToolCallID     string            `json:"tool_call_id,omitempty"`
	JobID          string            `json:"job_id,omitempty"`
	Agent          string            `json:"agent,omitempty"`
	Mode           string            `json:"mode,omitempty"`
	Isolation      string            `json:"isolation,omitempty"`
	Status         string            `json:"status"`
	ErrorClass     string            `json:"error_class,omitempty"`
	Error          string            `json:"error,omitempty"`
	ErrorMessage   string            `json:"error_message,omitempty"`
	ErrorCauses    []string          `json:"error_causes,omitempty"`
	StopReason     string            `json:"stop_reason,omitempty"`
	Report         string            `json:"report,omitempty"`
	ChildSessionID string            `json:"child_session_id,omitempty"`
	ParentSession  string            `json:"parent_session_id,omitempty"`
	StartedAt      time.Time         `json:"started_at,omitempty"`
	FinishedAt     time.Time         `json:"finished_at,omitempty"`
	DurationMS     int64             `json:"duration_ms,omitempty"`
	Details        map[string]string `json:"details,omitempty"`
	LogDir         string            `json:"log_dir,omitempty"`
	LogPath        string            `json:"log_path,omitempty"`
	SessionPath    string            `json:"session_path,omitempty"`
	Durable        bool              `json:"durable"`
	PersistError   string            `json:"persist_error,omitempty"`
}

// SubAgentOutcome status values.
const (
	OutcomeStatusDone      = "done"
	OutcomeStatusFailed    = "failed"
	OutcomeStatusCancelled = "cancelled"
	OutcomeStatusTimeout   = "timeout"
	OutcomeStatusAborted   = "aborted"
)

var outcomeFallbackSeq atomic.Uint64

// newOutcomeID returns the opaque, collision-resistant outcome id ("out-" + 32
// hex characters). It uses crypto/rand and falls back to a monotonic value only
// if the operating system entropy source fails.
func newOutcomeID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "out-" + hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("out-%032x", uint64(time.Now().UnixNano())^outcomeFallbackSeq.Add(0x9e3779b97f4a7c15))
}

// outcomeStatus derives the terminal status from the run context and stop reason.
func outcomeStatus(ctx context.Context, stopReason string, err error) string {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return OutcomeStatusTimeout
	case errors.Is(ctx.Err(), context.Canceled):
		return OutcomeStatusCancelled
	case stopReason == agentcore.StopReasonAborted:
		return OutcomeStatusAborted
	case stopReason == agentcore.StopReasonError || err != nil:
		return OutcomeStatusFailed
	default:
		return OutcomeStatusDone
	}
}

// errorClass classifies a decoded sub-agent failure for logs and diagnostics.
func errorClassOf(ctx context.Context, stopReason string, err error) string {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "timeout"
	case errors.Is(ctx.Err(), context.Canceled):
		return "cancelled"
	case stopReason == agentcore.StopReasonAborted:
		return "aborted"
	case err != nil:
		return "runtime"
	default:
		return ""
	}
}

// formatSubAgentOutcome renders an outcome as the model-facing failure text.
// The ordering keeps the status, error, session and report first so the
// executor's head/tail clipping retains actionable information.
func formatSubAgentOutcome(o *SubAgentOutcome) string {
	if o == nil {
		return "(sub-agent failed without an outcome)"
	}
	var b []byte
	b = fmt.Appendf(b, "sub-agent %q %s", o.Agent, o.Status)
	if o.ErrorClass != "" {
		b = fmt.Appendf(b, " (error_class: %s)", o.ErrorClass)
	}
	if o.StopReason != "" {
		b = fmt.Appendf(b, ", stop_reason: %s", o.StopReason)
	}
	b = append(b, '\n')
	if o.Error != "" {
		b = fmt.Appendf(b, "error: %s\n", o.Error)
	}
	if o.ErrorMessage != "" && o.ErrorMessage != o.Error {
		b = fmt.Appendf(b, "error_message: %s\n", o.ErrorMessage)
	}
	for i, cause := range o.ErrorCauses {
		b = fmt.Appendf(b, "cause[%d]: %s\n", i, cause)
	}
	if o.OutcomeID != "" {
		b = fmt.Appendf(b, "outcome_id: %s\n", o.OutcomeID)
	}
	if o.RunID != "" {
		b = fmt.Appendf(b, "run_id: %s\n", o.RunID)
	}
	if o.JobID != "" {
		b = fmt.Appendf(b, "job_id: %s\n", o.JobID)
	}
	if o.Mode != "" {
		b = fmt.Appendf(b, "mode: %s\n", o.Mode)
	}
	if o.Isolation != "" {
		b = fmt.Appendf(b, "isolation: %s\n", o.Isolation)
	}
	if o.ChildSessionID != "" {
		b = fmt.Appendf(b, "child_session_id: %s\n", o.ChildSessionID)
	}
	if o.ParentSession != "" {
		b = fmt.Appendf(b, "parent_session_id: %s\n", o.ParentSession)
	}
	if o.SessionPath != "" {
		b = fmt.Appendf(b, "session_path: %s\n", o.SessionPath)
	}
	if o.LogDir != "" {
		b = fmt.Appendf(b, "log_dir: %s\n", o.LogDir)
	}
	if o.LogPath != "" {
		b = fmt.Appendf(b, "log_path: %s\n", o.LogPath)
	}
	if o.PersistError != "" {
		b = fmt.Appendf(b, "persist_error: %s\n", o.PersistError)
	}
	if o.Report != "" {
		b = fmt.Appendf(b, "partial_report:\n%s\n", o.Report)
	}
	if len(o.Details) > 0 {
		for _, k := range sortedStringKeys(o.Details) {
			b = fmt.Appendf(b, "%s: %s\n", k, o.Details[k])
		}
	}
	b = fmt.Appendf(b, "duration_ms: %d", o.DurationMS)
	return string(b)
}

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

func outcomeFailureResult(o *SubAgentOutcome, err error) error {
	text := formatSubAgentOutcome(o)
	result := agentcore.AgentToolResult{
		Content:    agentcore.ContentList{agentcore.NewTextContent(text)},
		Details:    o,
		IsError:    true,
		OutcomeIDs: []string{o.OutcomeID},
	}
	if err == nil {
		err = errors.New(text)
	}
	return &subAgentToolFailure{err: err, result: result}
}

func outcomeDetails(o *SubAgentOutcome) map[string]any {
	m := map[string]any{
		"outcomeId": o.OutcomeID,
		"status":    o.Status,
		"agent":     o.Agent,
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

// jobOutcomeFromError rebuilds a useful outcome for a background job whose
// runChild returned a subAgentToolFailure (structured outcome) or a plain error.
func jobOutcomeFromError(job *subAgentJob, sessionID string, err error) *SubAgentOutcome {
	var tf *subAgentToolFailure
	if errors.As(err, &tf) {
		if o, ok := tf.result.Details.(*SubAgentOutcome); ok && o != nil {
			if o.JobID == "" {
				o.JobID = job.id
			}
			if o.ChildSessionID == "" {
				o.ChildSessionID = sessionID
			}
			return o
		}
	}
	status := OutcomeStatusFailed
	if errors.Is(job.runCtx.Err(), context.Canceled) {
		status = OutcomeStatusCancelled
	} else if errors.Is(job.runCtx.Err(), context.DeadlineExceeded) {
		status = OutcomeStatusTimeout
	}
	return &SubAgentOutcome{
		OutcomeID: newOutcomeID(), JobID: job.id, Agent: job.agent, Mode: SubAgentModeAsync,
		Status: status, ErrorClass: errorClassOf(job.runCtx, "", err), Error: err.Error(),
		ChildSessionID: sessionID, StartedAt: job.startedAt, FinishedAt: time.Now(),
		DurationMS: time.Since(job.startedAt).Milliseconds(), Report: job.result,
	}
}

// newSubAgentOutcome builds a complete outcome record for a foreground dispatch.
func newSubAgentOutcome(ctx context.Context, spec SubAgentSpec, run SubAgentRunInfo, jobID, report, sessionID string, err error) *SubAgentOutcome {
	now := time.Now()
	stopReason := ""
	var tf *subAgentToolFailure
	if errors.As(err, &tf) {
		if inner, ok := tf.result.Details.(*SubAgentOutcome); ok && inner != nil {
			stopReason = inner.StopReason
		}
	}
	status := outcomeStatus(ctx, stopReason, err)
	o := &SubAgentOutcome{
		OutcomeID: newOutcomeID(), RunID: run.ID, ToolCallID: run.ID, JobID: jobID,
		Agent: spec.Name, Mode: run.Mode, Isolation: run.Isolation,
		Status: status, ErrorClass: errorClassOf(ctx, stopReason, err), StopReason: stopReason,
		Report: report, ChildSessionID: sessionID, ParentSession: agentcore.SessionIDFromContext(ctx),
		StartedAt: run.StartedAt, FinishedAt: now,
	}
	if o.Mode == "" {
		o.Mode = SubAgentModeSync
	}
	if o.Isolation == "" {
		o.Isolation = SubAgentIsolationGoroutine.String()
	}
	if o.StartedAt.IsZero() {
		o.StartedAt = now
	}
	o.DurationMS = o.FinishedAt.Sub(o.StartedAt).Milliseconds()
	if err != nil {
		o.Error = err.Error()
		if tf != nil {
			if inner, ok := tf.result.Details.(*SubAgentOutcome); ok && inner != nil && inner.ErrorMessage != "" {
				o.ErrorMessage = inner.ErrorMessage
				o.ErrorCauses = append(o.ErrorCauses, inner.ErrorCauses...)
			}
		}
		if o.ErrorMessage == "" && o.StopReason == agentcore.StopReasonError {
			o.ErrorMessage = err.Error()
		}
	}
	return o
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
