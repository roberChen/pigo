// This file implements the task_output tool: the model's handle on the async
// sub-agents it started. With no job id it lists every job with its status and
// current activity; with job_id it returns one job's report; with job_ids it reads
// or awaits a whole batch; with wait_all it waits for every job running at the time
// of the call. A batch read is the fan-in barrier after a parallel fan-out: the
// model gets every report in one result instead of one follow-up turn per child.
// Reports are normally delivered automatically as follow-up turns, so this tool is
// for polling, for waiting, and for re-reading a report that has already arrived.
package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/logging"
	"github.com/roberChen/pigo/internal/redact"
)

// taskOutputArgs is the JSON argument shape for task_output. job_id (one) and
// job_ids (a batch) are alternative selectors; wait_all selects every running job.
type taskOutputArgs struct {
	JobID   string   `json:"job_id"`
	JobIDs  []string `json:"job_ids"`
	Wait    bool     `json:"wait"`
	WaitAll bool     `json:"wait_all"`
}

// TaskOutputTool exposes the background sub-agent job registry to the model.
type TaskOutputTool struct {
	Jobs *SubAgentJobs
}

// Name implements AgentTool.
func (t *TaskOutputTool) Name() string { return "task_output" }

// Retryable implements agentcore.ToolRetryPolicy. A task_output call that waits
// on sub-agents must never be retried by the executor: replaying it would wait
// on a different snapshot and duplicate the failure/result the parent sees.
func (t *TaskOutputTool) Retryable() bool { return false }

// Description implements AgentTool.
func (t *TaskOutputTool) Description() string {
	return "Inspect the sub-agents you started with mode \"async\". With no job_id/job_ids it lists every job " +
		"(id, agent, status, activity). With job_id it returns one job's report; with job_ids it returns a whole " +
		"batch in the order given, reporting a failed job inline so one failure does not hide the others. Set wait " +
		"true to block until those jobs finish - the fan-in barrier after a parallel fan-out. Set wait_all true to " +
		"wait for every job running right now and return all their reports. Reading a finished job here marks it read, " +
		"so it is not delivered again as a follow-up message; reports also arrive automatically as follow-up messages " +
		"when you do not collect them."
}

// Schema implements AgentTool.
func (t *TaskOutputTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "job_id": {"type": "string", "description": "One background job id (for example job-1). Omit it (or use job_ids for a batch) to list every job."},
    "job_ids": {"type": "array", "items": {"type": "string"}, "description": "A batch of job ids to read or await together, e.g. every id returned by a parallel fan-out. Cannot be combined with job_id."},
    "wait": {"type": "boolean", "description": "Block until the requested job(s) finish before returning (default false). With job_ids this waits for all of them."},
    "wait_all": {"type": "boolean", "description": "Wait for every job running at the time of the call, then return all their reports. Cannot be combined with job_id/job_ids."}
  },
  "additionalProperties": false
}`)
}

// ExecutionMode implements AgentTool. Waiting must not interleave with another
// tool's prompt, so the batch runs sequentially.
func (t *TaskOutputTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionSequential
}

// Execute implements AgentTool.
func (t *TaskOutputTool) Execute(ctx context.Context, callID string, args json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	var a taskOutputArgs
	if len(args) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return agentcore.AgentToolResult{}, fmt.Errorf("task_output: decode args: %w", err)
		}
	}
	if t.Jobs == nil {
		return agentcore.AgentToolResult{}, fmt.Errorf("task_output: background sub-agents are not configured for this run")
	}
	id := strings.TrimSpace(a.JobID)
	ids := cleanJobIDs(a.JobIDs)
	if id != "" && len(ids) > 0 {
		return agentcore.AgentToolResult{}, fmt.Errorf("task_output: pass either job_id or job_ids, not both (job_ids waits for the whole batch)")
	}
	if a.WaitAll && (id != "" || len(ids) > 0) {
		return agentcore.AgentToolResult{}, fmt.Errorf("task_output: wait_all already covers every job; do not combine it with job_id/job_ids")
	}
	if a.Wait && id == "" && len(ids) == 0 {
		return agentcore.AgentToolResult{}, fmt.Errorf("task_output: wait needs job_id or job_ids; use wait_all to await every running job")
	}
	if a.WaitAll {
		jobs := t.Jobs.ListForContext(ctx)
		if len(jobs) == 0 {
			return agentcore.AgentToolResult{}, fmt.Errorf("task_output: no background sub-agents have been started")
		}
		// The set is snapshotted before waiting: a job launched after this call
		// belongs to a later barrier, not this one.
		if !t.Jobs.waitJobs(ctx, jobs) && ctx.Err() != nil {
			return agentcore.AgentToolResult{}, fmt.Errorf("task_output: cancelled while waiting for the batch: %w", ctx.Err())
		}
		t.Jobs.markRead(jobs)
		res, rerr := t.finishBatch(ctx, callID, jobs)
		return res, rerr
	}
	if len(ids) > 0 {
		jobs := make([]*subAgentJob, 0, len(ids))
		for _, jobID := range ids {
			job, ok := t.Jobs.GetForContext(ctx, jobID)
			if !ok {
				return agentcore.AgentToolResult{}, fmt.Errorf("task_output: unknown job %q (use task_output without a job_id to list jobs)", jobID)
			}
			jobs = append(jobs, job)
		}
		if a.Wait {
			if !t.Jobs.waitJobs(ctx, jobs) && ctx.Err() != nil {
				return agentcore.AgentToolResult{}, fmt.Errorf("task_output: cancelled while waiting for the batch: %w", ctx.Err())
			}
		}
		t.Jobs.markRead(jobs)
		res, rerr := t.finishBatch(ctx, callID, jobs)
		return res, rerr
	}
	if id == "" {
		lines := t.scopedStatusLines(ctx)
		if len(lines) == 0 {
			return agentcore.AgentToolResult{}, fmt.Errorf("task_output: no background sub-agents have been started")
		}
		return agentcore.AgentToolResult{Content: agentcore.ContentList{
			agentcore.NewTextContent("background sub-agents:\n  " + strings.Join(lines, "\n  ")),
		}}, nil
	}
	job, ok := t.Jobs.GetForContext(ctx, id)
	if !ok {
		return agentcore.AgentToolResult{}, fmt.Errorf("task_output: unknown job %q (use task_output without a job_id to list jobs)", id)
	}
	if a.Wait {
		if !job.wait(ctx) {
			if ctx.Err() != nil {
				return agentcore.AgentToolResult{}, fmt.Errorf("task_output: cancelled while waiting for %s: %w", id, ctx.Err())
			}
		}
	}
	status, activity, result, sessionID, err := job.Snapshot()
	// A settled report read through this tool counts as delivered: the model has
	// it in the transcript, so the follow-up seam must not inject it a second time.
	if status != JobRunning {
		t.Jobs.markRead([]*subAgentJob{job})
	}
	if status == JobRunning {
		line := fmt.Sprintf("job %s (agent %s) is still running", id, job.Agent())
		if activity != "" {
			line += " (" + activity + ")"
		}
		line += fmt.Sprintf(" after %s; its report will arrive as a follow-up message.", time.Since(job.StartedAt()).Round(time.Second))
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(line)}}, nil
	}
	outcome := job.Outcome()
	if outcome == nil && status != JobRunning {
		outcome = buildJobOutcome(job, result, sessionID, err)
		job.mu.Lock()
		if job.outcome == nil {
			job.outcome = outcome
		}
		job.mu.Unlock()
		t.Jobs.recordOutcome(ctx, outcome)
	}
	if err != nil {
		if outcome == nil {
			outcome = buildJobOutcome(job, result, sessionID, err)
		}
		reservedIDs, rerr := t.reserveOutcomeIDs(ctx, callID, []string{outcome.OutcomeID})
		f := outcomeFailureResult(outcome, fmt.Errorf("job %s (agent %s) %s: %w", id, job.Agent(), outcome.Status, err))
		if tf, ok := f.(*subAgentToolFailure); ok {
			tf.result.OutcomeIDs = reservedIDs
		}
		if rerr != nil {
			f = markFailureReservation(f, rerr)
		}
		return agentcore.AgentToolResult{}, f
	}
	var outIDs []string
	if outcome != nil {
		outIDs = append(outIDs, outcome.OutcomeID)
	}
	reservedIDs, rerr := t.reserveOutcomeIDs(ctx, callID, outIDs)
	details := map[string]any{"jobId": id, "agent": job.Agent()}
	if sessionID != "" {
		details["sessionId"] = sessionID
	}
	if outcome != nil {
		details["outcomeId"] = outcome.OutcomeID
		details["outcome"] = outcome
		details["durable"] = outcome.Durable
		if outcome.PersistError != "" {
			details["persistError"] = outcome.PersistError
		}
	}
	report := result
	if outcome != nil && outcome.Report != "" {
		report = outcome.Report
	}
	if outcome != nil && outcome.ReportTruncated {
		details["reportTruncated"] = true
		details["reportBytes"] = outcome.ReportBytes
	}
	res := agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(redact.Redact(report))}, Details: details, OutcomeIDs: reservedIDs}
	if rerr != nil {
		res = markReservationFailure(res, rerr)
	}
	return res, nil
}

func (t *TaskOutputTool) reserveOutcomeIDs(ctx context.Context, callID string, ids []string) ([]string, error) {
	if t == nil || t.Jobs == nil || len(ids) == 0 {
		return nil, nil
	}
	leases, err := t.Jobs.ReserveOutcomes(ids, callID, callID)
	if err != nil {
		logging.Resolve(ctx).With("component", "task_output").Warn("reserve outcome lease failed", "tool_call_id", callID, "outcome_ids", ids, "error", err)
		return nil, err
	}
	var out []string
	for _, l := range leases {
		if l.LeaseToken != "" {
			out = append(out, l.OutcomeID)
		}
	}
	return out, nil
}

func (t *TaskOutputTool) finishBatch(ctx context.Context, callID string, jobs []*subAgentJob) (agentcore.AgentToolResult, error) {
	res := batchJobResult(jobs)
	ids, err := t.reserveOutcomeIDs(ctx, callID, res.OutcomeIDs)
	res.OutcomeIDs = ids
	if err != nil {
		res = markReservationFailure(res, err)
	}
	return res, nil
}

func (t *TaskOutputTool) scopedStatusLines(ctx context.Context) []string {
	jobs := t.Jobs.ListForContext(ctx)
	if len(jobs) == 0 {
		return nil
	}
	lines := make([]string, 0, len(jobs))
	for _, job := range jobs {
		status, activity, result, _, err := job.Snapshot()
		line := fmt.Sprintf("%s  %-6s  %-10s  %-8s  %s", job.id, job.agent, status, time.Since(job.StartedAt()).Round(time.Second), clipLine(job.Description(), 80))
		if status == JobRunning && activity != "" {
			line += " (" + activity + ")"
		}
		if err != nil {
			line += " [" + clipLine(err.Error(), 80) + "]"
		}
		if status == JobDone && len(result) == 0 {
			line += " (no output)"
		}
		lines = append(lines, line)
	}
	return lines
}

// cleanJobIDs trims the requested ids, dropping blanks and duplicates while
// preserving the order the model asked for.
func cleanJobIDs(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, id := range raw {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// batchJobResult renders several jobs as one result: a header with the counts, then
// one section per job in the order given. A failed job is reported inline (with its
// error) rather than turning the whole call into an error, so one failure in a
// fan-out does not hide the reports the other children produced. Details carries
// the same information structurally.
func batchJobResult(jobs []*subAgentJob) agentcore.AgentToolResult {
	type jobEntry struct {
		job       *subAgentJob
		status    JobStatus
		activity  string
		result    string
		sessionID string
		err       error
		elapsed   time.Duration
	}
	entries := make([]jobEntry, 0, len(jobs))
	done, failed, running := 0, 0, 0
	for _, job := range jobs {
		status, activity, result, sessionID, err := job.Snapshot()
		switch status {
		case JobDone:
			done++
		case JobFailed:
			failed++
		default:
			running++
		}
		entries = append(entries, jobEntry{
			job: job, status: status, activity: activity, result: result,
			sessionID: sessionID, err: err,
			elapsed: time.Since(job.StartedAt()).Round(time.Second),
		})
	}

	var b strings.Builder
	fmt.Fprintf(&b, "batch of %d sub-agent jobs: %d done", len(entries), done)
	if failed > 0 {
		fmt.Fprintf(&b, ", %d failed", failed)
	}
	if running > 0 {
		fmt.Fprintf(&b, ", %d still running", running)
	}
	b.WriteByte(':')
	details := make([]map[string]any, 0, len(entries))
	var outcomeIDs []string
	for _, e := range entries {
		b.WriteString("\n\n")
		fmt.Fprintf(&b, "%s (agent %s) %s after %s", e.job.ID(), e.job.Agent(), e.status, e.elapsed)
		if task := clipLine(e.job.Description(), 160); task != "" {
			fmt.Fprintf(&b, " — %s", task)
		}
		switch e.status {
		case JobRunning:
			if e.activity != "" {
				fmt.Fprintf(&b, "\nstill working (%s); its report will arrive as a follow-up message.", e.activity)
			} else {
				b.WriteString("\nstill working; its report will arrive as a follow-up message.")
			}
		case JobFailed:
			if outcome := e.job.Outcome(); outcome != nil {
				b.WriteString("\n" + formatSubAgentOutcome(outcome))
			} else {
				fmt.Fprintf(&b, "\nerror: %s", e.err)
			}
		default:
			report := e.result
			if outcome := e.job.Outcome(); outcome != nil {
				if outcome.Report != "" {
					report = outcome.Report
					if outcome.ReportTruncated {
						fmt.Fprintf(&b, "\n[report truncated at %d of %d bytes]", len(report), outcome.ReportBytes)
					}
				}
				fmt.Fprintf(&b, "\noutcome_id: %s\ndurable: %t", outcome.OutcomeID, outcome.Durable)
				if outcome.PersistError != "" {
					fmt.Fprintf(&b, "\npersist_error: %s", outcome.PersistError)
				}
			}
			if report == "" {
				b.WriteString("\n(no output)")
			} else {
				b.WriteString("\nreport:\n" + redact.Redact(report))
			}
		}
		entry := map[string]any{
			"jobId":  e.job.ID(),
			"agent":  e.job.Agent(),
			"status": string(e.status),
		}
		if e.sessionID != "" {
			entry["sessionId"] = e.sessionID
		}
		if e.err != nil {
			entry["error"] = e.err.Error()
		}
		if outcome := e.job.Outcome(); outcome != nil {
			entry["outcomeId"] = outcome.OutcomeID
			entry["outcome"] = outcome
			entry["durable"] = outcome.Durable
			if outcome.PersistError != "" {
				entry["persistError"] = outcome.PersistError
			}
			if e.status != JobRunning {
				outcomeIDs = append(outcomeIDs, outcome.OutcomeID)
			}
		}
		details = append(details, entry)
	}
	return agentcore.AgentToolResult{
		Content:    agentcore.ContentList{agentcore.NewTextContent(b.String())},
		Details:    map[string]any{"jobs": details},
		OutcomeIDs: outcomeIDs,
	}
}
