package agenthost

// Tests for per-session resource ownership on the P2c close path
// (spec-host-standard-interface §3.3 item 6, §4.6 step 6b, §4.7):
//   - Close releases the session shell (a command after Close cannot run);
//   - Close kills background bash jobs the session owned;
//   - background sub-agent jobs are scoped to the host that launched them, so
//     two hosts sharing one job registry never receive each other's reports,
//     while a /new on the same host still receives its surviving job's report.

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	runcli "github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/sessionshell"
)

// TestP2c_CloseReleasesShell proves the session shell is a host-owned resource:
// after Close, a command submitted to the shell is refused (a closed shell
// answers 130 without starting anything), and Close is idempotent about it.
func TestP2c_CloseReleasesShell(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	sh, err := newTestShell(t)
	if err != nil {
		t.Fatalf("sessionshell.New: %v", err)
	}
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Tools:        []agentcore.AgentTool{&agenttool.BashTool{Shell: sh}},
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// The shell works before Close.
	if code := sh.Run(context.Background(), "echo alive", sessionshell.RunOptions{}); code != 0 {
		t.Fatalf("shell before Close exited %d, want 0", code)
	}
	if err := h.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// A closed shell refuses to start anything: 130 is the shell's "interrupted"
	// status and no command body runs.
	code := sh.Run(context.Background(), "echo resurrected", sessionshell.RunOptions{})
	if code != 130 {
		t.Fatalf("shell after Close exited %d, want 130 (closed shell must not start a command)", code)
	}
	if !h.CloseResult().Closed {
		t.Error("CloseResult.Closed = false after a clean Close")
	}
}

// TestP2c_CloseKillsBackgroundBashJobs proves Close stops background bash jobs
// (spec §4.6 step 6b): a job that outlived its run is killed rather than
// orphaned, and its status settles to exited.
func TestP2c_CloseKillsBackgroundBashJobs(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	sh, err := newTestShell(t)
	if err != nil {
		t.Fatalf("sessionshell.New: %v", err)
	}
	jobs := agenttool.NewBashJobStore()
	bash := &agenttool.BashTool{Shell: sh, Jobs: jobs}
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Tools:        []agentcore.AgentTool{bash},
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })

	raw, _ := json.Marshal(map[string]any{"command": "sleep 30", "run_in_background": true})
	res, err := bash.Execute(context.Background(), "call-1", raw, nil)
	if err != nil {
		t.Fatalf("bash Execute: %v", err)
	}
	details, _ := res.Details.(map[string]any)
	id, _ := details["bash_id"].(string)
	if id == "" {
		t.Fatalf("no bash_id in %+v", res.Details)
	}
	job, ok := jobs.Get(id)
	if !ok {
		t.Fatalf("job %q not in the store", id)
	}
	if got := job.Status(); got != agenttool.BashRunning {
		t.Fatalf("job status = %q, want running before Close", got)
	}

	if err := h.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// The kill is asynchronous at the process level; wait for the job to settle.
	waitFor(t, "the background bash job to exit after Close", func() bool {
		return job.Status() == agenttool.BashExited
	})
}

// scopedChildProvider holds the child's turn until released, so a test controls
// exactly when the job finishes.
type scopedChildProvider struct {
	started chan struct{}
	release chan struct{}
}

func (p *scopedChildProvider) Name() string             { return "scoped-child" }
func (p *scopedChildProvider) Models() []provider.Model { return nil }

func (p *scopedChildProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	select {
	case <-p.release:
		return textStream(ctx, "scoped child report"), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// dispatchScriptProvider calls the task tool in async mode on its first request
// and answers with text afterwards.
type dispatchScriptProvider struct {
	mu       sync.Mutex
	requests []provider.CompletionRequest
}

func (p *dispatchScriptProvider) Name() string             { return "dispatch-script" }
func (p *dispatchScriptProvider) Models() []provider.Model { return nil }

func (p *dispatchScriptProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.mu.Lock()
	call := len(p.requests)
	p.requests = append(p.requests, req)
	p.mu.Unlock()
	msg := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn}
	if call == 0 {
		msg.StopReason = agentcore.StopReasonToolUse
		msg.Content = agentcore.ContentList{agentcore.NewToolCallContent("call-1", "task",
			json.RawMessage(`{"prompt":"inspect","mode":"async","description":"background task"}`))}
	} else {
		msg.Content = agentcore.ContentList{agentcore.NewTextContent("acknowledged")}
	}
	s := provider.NewAssistantMessageEventStream(0)
	go func() {
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg})
		s.Close()
	}()
	return s, nil
}

func (p *dispatchScriptProvider) requestCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.requests)
}

func (p *dispatchScriptProvider) requestContaining(text string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, r := range p.requests {
		for _, m := range r.Context.Messages {
			if strings.Contains(messageTextOf(m), text) {
				n++
				break
			}
		}
	}
	return n
}

// newScopedJobTool builds a task tool backed by jobs with a child that waits for
// release.
func newScopedJobTool(jobs *runtime.SubAgentJobs, child *scopedChildProvider, release chan struct{}) *runtime.SubAgentTool {
	child.release = release
	return runtime.NewSubAgentTool(runtime.SubAgentSpec{
		Name:        "task",
		Description: "dispatch a scoped background sub-agent",
		Schema:      json.RawMessage(`{"type":"object","properties":{"prompt":{"type":"string"},"mode":{"type":"string"},"description":{"type":"string"}},"required":["prompt","mode"]}`),
		NewRunConfig: func() runtime.RunConfig {
			return runtime.RunConfig{
				LoopConfig: runtime.LoopConfig{
					Model:    "child-model",
					Provider: "scoped-child",
					Stream:   provider.StreamFnFromProvider(child),
					APIKey:   "test-key",
				},
				Batch: agenttool.BatchConfig{
					ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: runcli.ToolRegistry(nil)},
				},
			}
		},
		Jobs: jobs,
	})
}

// TestP2c_JobScopeIsolatesHosts proves one shared job registry serves two hosts
// without leaking reports between them: a job launched by host A is delivered
// to host A's next run and never to host B's, even though both hosts share the
// tool and its registry.
func TestP2c_JobScopeIsolatesHosts(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	jobs := runtime.NewSubAgentJobs()
	release := make(chan struct{})
	child := &scopedChildProvider{started: make(chan struct{}), release: release}
	tool := newScopedJobTool(jobs, child, release)

	parentA := &dispatchScriptProvider{}
	hostA, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     parentA,
		Tools:        []agentcore.AgentTool{tool},
		SessionStore: newFakeStore(),
	}, nil)
	if err != nil {
		t.Fatalf("New host A: %v", err)
	}
	t.Cleanup(func() { _ = hostA.Close(context.Background()) })
	hhA := hostA.(*agentHost)
	logA := newEventLog(hhA)

	parentB := &recordingProvider{reply: "acknowledged"}
	hostB, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     parentB,
		Tools:        []agentcore.AgentTool{tool},
		SessionStore: newFakeStore(),
	}, nil)
	if err != nil {
		t.Fatalf("New host B: %v", err)
	}
	t.Cleanup(func() { _ = hostB.Close(context.Background()) })
	hhB := hostB.(*agentHost)
	logB := newEventLog(hhB)
	ctx := context.Background()

	// Host A starts an async job from its parent run.
	if res, err := hostA.Submit(ctx, SubmitRequest{Raw: "start a job"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("hostA Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(t, "the background child row", func() bool {
		items, _ := hhA.SubAgentsSnapshot()
		return len(items) == 1
	})
	// The foreground run does not settle while the child runs; cancel it leaving
	// the job alone, and let it exit.
	if !hhA.Cancel() {
		t.Fatal("hostA Cancel() = false with a run in flight")
	}
	waitFor(t, "hostA's run to end", func() bool { return logA.count(isDoneFrame) >= 1 && hhA.runIsNil() })

	close(release)
	waitFor(t, "the child's row to retire", func() bool {
		items, _ := hhA.SubAgentsSnapshot()
		return len(items) == 0
	})

	// Host B runs a prompt first: the job belongs to host A, so B must not receive
	// its report (neither as a follow-up nor wait on it).
	if res, err := hostB.Submit(ctx, SubmitRequest{Raw: "host B prompt"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("hostB Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(t, "hostB's run to end", func() bool { return logB.count(isDoneFrame) >= 1 })
	if got := parentB.requestsContaining("scoped child report"); got != 0 {
		t.Errorf("host B received host A's job report %d time(s), want 0", got)
	}
	if got := parentB.requestsContaining(runtime.SubAgentReportHeader); got != 0 {
		t.Errorf("host B received a sub-agent report header %d time(s), want 0", got)
	}

	// Host A runs again: its own job's report IS delivered.
	if res, err := hostA.Submit(ctx, SubmitRequest{Raw: "collect"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("hostA second Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(t, "hostA's run to consume its report", func() bool {
		return parentA.requestContaining("scoped child report") >= 1
	})
	if got := parentA.requestContaining(runtime.SubAgentReportHeader); got == 0 {
		t.Error("host A did not receive the sub-agent report header for its own job")
	}
}

// TestP2c_JobScopeDoesNotCrossNewSession verifies /new creates a new origin
// session: a job launched under session A is never injected into session B,
// while resuming A still delivers A's pending report.
func TestP2c_JobScopeDoesNotCrossNewSession(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	jobs := runtime.NewSubAgentJobs()
	release := make(chan struct{})
	child := &scopedChildProvider{started: make(chan struct{}), release: release}
	tool := newScopedJobTool(jobs, child, release)
	parent := &dispatchScriptProvider{}
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     parent,
		Tools:        []agentcore.AgentTool{tool},
		SessionStore: newFakeStore(),
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)
	ctx := context.Background()

	if res, err := h.Submit(ctx, SubmitRequest{Raw: "start a job"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(t, "the background child row", func() bool {
		items, _ := hh.SubAgentsSnapshot()
		return len(items) == 1
	})
	firstSessionID := hh.Snapshot().Session.ID
	if !hh.Cancel() {
		t.Fatal("Cancel() = false with a run in flight")
	}
	waitFor(t, "the first run to end", func() bool { return log.count(isDoneFrame) >= 1 && hh.runIsNil() })
	if _, err := h.NewSession(ctx); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	close(release)
	waitFor(t, "the child's row to retire", func() bool {
		items, _ := hh.SubAgentsSnapshot()
		return len(items) == 0
	})
	if res, err := h.Submit(ctx, SubmitRequest{Raw: "next session"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit after /new = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(t, "the next session's run to settle", func() bool { return log.count(isDoneFrame) >= 2 && hh.runIsNil() })
	if got := parent.requestContaining("scoped child report"); got != 0 {
		t.Fatalf("new session B received A's report %d time(s), want 0", got)
	}
	// Resume A: its pending report is still deliverable there.
	if _, err := h.Resume(ctx, firstSessionID); err != nil {
		t.Fatalf("Resume(%q): %v", firstSessionID, err)
	}
	if res, err := h.Submit(ctx, SubmitRequest{Raw: "back in A"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit after resume = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(t, "resumed A to consume its report", func() bool {
		return parent.requestContaining("scoped child report") >= 1
	})
}
