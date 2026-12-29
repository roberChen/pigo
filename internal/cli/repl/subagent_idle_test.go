// This file implements the REPL AutoIdle tests: an idle REPL consumes a
// completed background sub-agent report and starts a synthetic report run,
// human input wins over a pending report, and a cancelled synthetic run
// suppresses further automatic runs until the next human input.
package repl

import (
	"bytes"
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
)

// idleProvider records every request and can hold the first turn open until
// its context is cancelled (or release is closed).
type idleProvider struct {
	mu      sync.Mutex
	calls   int
	prompts []string
	called  chan struct{}
	block   <-chan struct{}
}

func (p *idleProvider) Name() string             { return "idle-faux" }
func (p *idleProvider) Models() []provider.Model { return nil }

func (p *idleProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	prompt := ""
	for _, m := range req.Context.Messages {
		if um, ok := m.(agentcore.UserMessage); ok {
			prompt = agentcore.ContentToText(um.Content)
		}
	}
	p.mu.Lock()
	p.calls++
	p.prompts = append(p.prompts, prompt)
	p.mu.Unlock()
	if p.called != nil {
		select {
		case p.called <- struct{}{}:
		default:
		}
	}
	if p.block != nil {
		select {
		case <-p.block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	partial := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}
	withText := partial
	withText.Content = agentcore.ContentList{agentcore.NewTextContent("auto reply")}
	final := withText
	final.StopReason = agentcore.StopReasonEndTurn
	s := provider.NewAssistantMessageEventStream(0)
	go func() {
		_ = s.Emit(ctx, provider.StreamStartEvent{Partial: partial})
		_ = s.Emit(ctx, provider.StreamTextEvent{Partial: withText})
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
		s.Close()
	}()
	return s, nil
}

func (p *idleProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func (p *idleProvider) promptAt(i int) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if i < 0 || i >= len(p.prompts) {
		return ""
	}
	return p.prompts[i]
}

// gatedInput is a hermetic stdin reader: it blocks until the test feeds bytes,
// so runREPL can sit idle without hitting EOF.
type gatedInput struct {
	mu          sync.Mutex
	data        []byte
	wake        chan struct{}
	closed      bool
	readStarted chan struct{}
	once        sync.Once
}

func newGatedInput() *gatedInput {
	return &gatedInput{wake: make(chan struct{}), readStarted: make(chan struct{})}
}

func (g *gatedInput) Read(p []byte) (int, error) {
	g.once.Do(func() { close(g.readStarted) })
	for {
		g.mu.Lock()
		if len(g.data) > 0 {
			n := copy(p, g.data)
			g.data = g.data[n:]
			g.mu.Unlock()
			return n, nil
		}
		closed := g.closed
		wake := g.wake
		g.mu.Unlock()
		if closed {
			return 0, io.EOF
		}
		<-wake
	}
}

func (g *gatedInput) feed(s string) {
	g.mu.Lock()
	g.data = append(g.data, s...)
	close(g.wake)
	g.wake = make(chan struct{})
	g.mu.Unlock()
}

func (g *gatedInput) close() {
	g.mu.Lock()
	g.closed = true
	close(g.wake)
	g.wake = make(chan struct{})
	g.mu.Unlock()
}

// startCompletedJob puts one already-finished report into jobs. It returns the
// release function for a job that is held open, or nil when it is already
// complete.
func startCompletedJob(t *testing.T, jobs *runtime.SubAgentJobs, body string) {
	t.Helper()
	ctx := context.Background()
	release := make(chan struct{})
	jobs.Start("task", "idle report", "do the work", ctx, func(ctx context.Context, jobID string) (string, string, error) {
		select {
		case <-release:
			return body, "child-session", nil
		case <-ctx.Done():
			return "", "", ctx.Err()
		}
	})
	close(release)
}

func waitJobSettled(t *testing.T, jobs *runtime.SubAgentJobs) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		list := jobs.List()
		if len(list) > 0 {
			if status, _, _, _, _ := list[len(list)-1].Snapshot(); status != runtime.JobRunning {
				return
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("sub-agent job did not settle")
}

// TestREPLAutoIdleStartsSyntheticRun verifies a completed background sub-agent
// report starts a synthetic REPL run while the prompt sits idle, and records
// Origin=subagent_report on the persisted user message.
func TestREPLAutoIdleStartsSyntheticRun(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	p := &idleProvider{called: make(chan struct{}, 4)}
	deps, _ := newTestDeps(t, p)
	jobs := runtime.NewSubAgentJobs()
	deps.subagentJobs = jobs

	release := make(chan struct{})
	jobs.Start("task", "idle report", "do the work", context.Background(), func(ctx context.Context, jobID string) (string, string, error) {
		<-release
		return "child report body", "child-session", nil
	})

	in := newGatedInput()
	var out bytes.Buffer
	errCh := make(chan error, 1)
	go func() { errCh <- runREPL(in, &out, deps) }()
	select {
	case <-in.readStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("REPL reader never started")
	}

	close(release)
	select {
	case <-p.called:
	case <-time.After(5 * time.Second):
		t.Fatal("idle sub-agent report did not start a synthetic run")
	}
	in.feed("/exit\n")
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("runREPL: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runREPL did not exit after /exit")
	}

	if got := p.callCount(); got != 1 {
		t.Fatalf("provider calls = %d, want 1 synthetic run", got)
	}
	if got := p.promptAt(0); !strings.Contains(got, "child report body") {
		t.Fatalf("synthetic prompt = %q, want the child report", got)
	}
	if !strings.Contains(out.String(), "[subagent report]") {
		t.Fatalf("output missing [subagent report] banner: %q", out.String())
	}
	var found bool
	for _, m := range deps.agentCtx.Messages {
		um, ok := m.(agentcore.UserMessage)
		if ok && um.Origin == agentcore.UserMessageOriginSubAgentReport {
			found = true
			if !strings.Contains(agentcore.ContentToText(um.Content), "child report body") {
				t.Fatalf("synthetic message content = %q", agentcore.ContentToText(um.Content))
			}
		}
	}
	if !found {
		t.Fatal("no UserMessage with Origin=subagent_report was appended")
	}
}

// TestREPLAutoIdleHumanInputWins verifies that when both a human line and a
// completed report are available at the idle wait, the human line is returned
// first and no synthetic run is started.
func TestREPLAutoIdleHumanInputWins(t *testing.T) {
	p := &idleProvider{}
	deps, _ := newTestDeps(t, p)
	jobs := runtime.NewSubAgentJobs()
	deps.subagentJobs = jobs
	startCompletedJob(t, jobs, "child report body")
	waitJobSettled(t, jobs)

	localCh := make(chan replLineResult, 1)
	localCh <- replLineResult{raw: "human line\n"}
	var out bytes.Buffer
	res, autoRan := waitForInputOrIdleReport(&out, &deps, localCh, nil)
	if autoRan {
		t.Fatal("idle wait started a synthetic run despite a waiting human line")
	}
	if res.raw != "human line\n" {
		t.Fatalf("returned line = %q, want the human line", res.raw)
	}
	if got := p.callCount(); got != 0 {
		t.Fatalf("provider calls = %d, want 0 (human input must win)", got)
	}
}

// TestREPLAutoIdleCancelledRunSuppressesRetry verifies Ctrl-C during a
// synthetic idle run cancels it and suppresses further automatic runs until the
// next human input.
func TestREPLAutoIdleCancelledRunSuppressesRetry(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	block := make(chan struct{})
	p := &idleProvider{called: make(chan struct{}, 4), block: block}
	deps, _ := newTestDeps(t, p)
	jobs := runtime.NewSubAgentJobs()
	deps.subagentJobs = jobs
	startCompletedJob(t, jobs, "child report body")
	waitJobSettled(t, jobs)

	var mu sync.Mutex
	var cancelFn context.CancelFunc
	setCancel := func(c context.CancelFunc) {
		mu.Lock()
		cancelFn = c
		mu.Unlock()
	}
	var out bytes.Buffer
	done := make(chan bool, 1)
	go func() { done <- runIdleSubAgentReport(&out, &deps, setCancel) }()
	select {
	case <-p.called:
	case <-time.After(5 * time.Second):
		t.Fatal("synthetic run never reached the provider")
	}
	mu.Lock()
	c := cancelFn
	mu.Unlock()
	if c == nil {
		t.Fatal("synthetic run was not registered with setCancel")
	}
	c()
	select {
	case started := <-done:
		if !started {
			t.Fatal("runIdleSubAgentReport reported no run")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled synthetic run did not return")
	}
	if !deps.subAgentAutoSuppressed {
		t.Fatal("cancelled synthetic run did not set the suppression flag")
	}

	// A second finished report must not auto-run while suppressed.
	startCompletedJob(t, jobs, "second report")
	waitJobSettled(t, jobs)
	if runIdleSubAgentReport(&out, &deps, setCancel) {
		t.Fatal("suppressed REPL started another synthetic run")
	}
	if got := p.callCount(); got != 1 {
		t.Fatalf("provider calls after suppression = %d, want 1", got)
	}
}
