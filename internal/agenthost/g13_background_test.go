package agenthost

// Test for G13 (spec §9): a background sub-agent belongs to the session's job
// registry, which survives a session switch. The behaviour pinned here is the
// *current* one — the job keeps running across /new and its completion report is
// delivered to the next session's run — which is a registered cross-session
// leak. The assertions must be inverted when that issue is fixed; they are
// locked in now so the fix cannot land silently in either direction.
//
// The fixture needs a gate: without one, "the child finishes right after the
// switch" is a race and the test would pass for whichever order the scheduler
// picked.

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	runcli "github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
)

// gatedChildProvider is the background child's provider: it holds the child's
// only turn open until the test releases it, so the job is deterministically
// still running when the session is switched.
type gatedChildProvider struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (p *gatedChildProvider) Name() string             { return "gated-child" }
func (p *gatedChildProvider) Models() []provider.Model { return nil }

func (p *gatedChildProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.once.Do(func() { close(p.started) })
	select {
	case <-p.release:
		return textStream(ctx, "child report body"), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// taskScriptProvider drives the parent: its first turn calls the task tool in
// async mode, every later turn answers with text. Each request is recorded so
// the test can look for the sub-agent report in the context it was sent.
type taskScriptProvider struct {
	mu       sync.Mutex
	requests []provider.CompletionRequest
}

func (p *taskScriptProvider) Name() string             { return "task-script" }
func (p *taskScriptProvider) Models() []provider.Model { return nil }

func (p *taskScriptProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.mu.Lock()
	call := len(p.requests)
	p.requests = append(p.requests, req)
	p.mu.Unlock()
	msg := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn}
	if call == 0 {
		msg.StopReason = agentcore.StopReasonToolUse
		msg.Content = agentcore.ContentList{agentcore.NewToolCallContent("call-1", "task",
			json.RawMessage(`{"prompt":"inspect the repository","mode":"async","description":"background inspection"}`))}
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

// requestContaining counts the requests whose message list mentions text.
func (p *taskScriptProvider) requestContaining(text string) int {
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

func (p *taskScriptProvider) requestCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.requests)
}

// newBackgroundJobHost assembles a host whose tool set carries a task tool with
// a gated child provider, and returns the job registry the tool reports into.
func newBackgroundJobHost(t *testing.T) (*agentHost, *SubAgentJobHandles) {
	t.Helper()
	return newBackgroundJobHostWithSpec(t, nil)
}

// newBackgroundJobHostWithSpec is newBackgroundJobHost with a hook to adjust the
// host Spec (a test barrier or fixture knob) before New is called.
func newBackgroundJobHostWithSpec(t *testing.T, mutate func(*Spec)) (*agentHost, *SubAgentJobHandles) {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	child := &gatedChildProvider{started: make(chan struct{}), release: make(chan struct{})}
	jobs := runtime.NewSubAgentJobs()
	tool := runtime.NewSubAgentTool(runtime.SubAgentSpec{
		Name:        "task",
		Description: "dispatch a background sub-agent",
		Schema:      json.RawMessage(`{"type":"object","properties":{"prompt":{"type":"string"},"mode":{"type":"string"},"description":{"type":"string"}},"required":["prompt","mode"]}`),
		Tools:       nil,
		NewRunConfig: func() runtime.RunConfig {
			return runtime.RunConfig{
				LoopConfig: runtime.LoopConfig{
					Model:    "child-model",
					Provider: "gated-child",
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
	parent := &taskScriptProvider{}
	spec := Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     parent,
		Tools:        []agentcore.AgentTool{tool},
		SessionStore: newFakeStore(),
	}
	if mutate != nil {
		mutate(&spec)
	}
	h, err := New(spec, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	return h.(*agentHost), &SubAgentJobHandles{jobs: jobs, child: child, parent: parent}
}

// SubAgentJobHandles bundles the fixture parts a G13 case needs.
type SubAgentJobHandles struct {
	jobs   *runtime.SubAgentJobs
	child  *gatedChildProvider
	parent *taskScriptProvider
}

// TestG13_BackgroundJobSurvivesSessionSwitch is the locked-in current behaviour:
// a background job started in one session keeps running across /new (and across
// /resume), stays visible in SubAgentsSnapshot throughout, and its completion
// report is delivered to the next session's run.
func TestG13_BackgroundJobSurvivesSessionSwitch(t *testing.T) {
	t.Run("across /new", func(t *testing.T) {
		runBackgroundJobAcrossSwitch(t, func(ctx context.Context, h *agentHost, firstSessionID string) {
			if _, err := h.NewSession(ctx); err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			if got := h.Snapshot().Session.ID; got == firstSessionID {
				t.Fatalf("NewSession left the host on %q", got)
			}
		})
	})
	t.Run("across /resume", func(t *testing.T) {
		runBackgroundJobAcrossSwitch(t, func(ctx context.Context, h *agentHost, firstSessionID string) {
			// Leave and come back: the job must survive both switches.
			if _, err := h.NewSession(ctx); err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			if got := h.Snapshot().Session.ID; got == firstSessionID {
				t.Fatalf("NewSession left the host on %q", got)
			}
			if _, err := h.Resume(ctx, firstSessionID); err != nil {
				t.Fatalf("Resume(%q): %v", firstSessionID, err)
			}
			if got := h.Snapshot().Session.ID; got != firstSessionID {
				t.Fatalf("Resume left the host on %q, want %q", got, firstSessionID)
			}
		})
	})
}

// runBackgroundJobAcrossSwitch runs the shared G13 scenario: start a gated
// background job, switch session through doSwitch, release the child, and check
// that the next session's run consumes the old job's report.
func runBackgroundJobAcrossSwitch(t *testing.T, doSwitch func(ctx context.Context, h *agentHost, firstSessionID string)) {
	t.Helper()
	hh, fx := newBackgroundJobHost(t)
	log := newEventLog(hh)
	ctx := context.Background()

	// 1. Start the background job from a parent run.
	if res, err := hh.Submit(ctx, SubmitRequest{Raw: "start a background job"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	select {
	case <-fx.child.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the background child never started")
	}

	// 2. The live row is visible while the child is gated.
	var jobID string
	waitFor(t, "the live sub-agent row", func() bool {
		items, _ := hh.SubAgentsSnapshot()
		if len(items) == 0 {
			return false
		}
		jobID = items[0].ID
		return true
	})
	if jobID == "" {
		t.Fatal("the live row has an empty id")
	}
	firstSessionID := hh.Snapshot().Session.ID
	if firstSessionID == "" {
		t.Fatal("the first session has no id")
	}

	// The foreground run does not settle while its background child is running
	// (that is the follow-up seam's contract), so the operator interrupts it —
	// which leaves the job alone — before switching sessions. /new needs an idle
	// host anyway.
	if !hh.Cancel() {
		t.Fatal("Cancel() = false with a foreground run in flight")
	}
	waitFor(t, "the first run to end", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1 && hh.runIsNil()
	})

	// 3. Switch session while the child is still running. The live row is not
	// lost by the switch: the job registry is a shared collaborator, not part of
	// the swapped binding.
	doSwitch(ctx, hh, firstSessionID)
	items, _ := hh.SubAgentsSnapshot()
	if len(items) != 1 || items[0].ID != jobID {
		t.Fatalf("SubAgentsSnapshot after the switch = %+v, want the same live row %q", items, jobID)
	}
	// 4. Let the child finish. Its report is now pending in the registry.
	close(fx.child.release)
	waitFor(t, "the child's row to retire", func() bool {
		items, _ := hh.SubAgentsSnapshot()
		return len(items) == 0
	})

	// 5. The new session's next run consumes the report. The follow-up seam is
	// the only delivery path — nothing pushes a report — so a prompt has to be
	// submitted for it to be observable.
	before := fx.parent.requestCount()
	if res, err := hh.Submit(ctx, SubmitRequest{Raw: "next prompt in the new session"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit in the new session = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(t, "the new session's run to consume the report", func() bool {
		return fx.parent.requestContaining("A background sub-agent you started has finished.") >= 1
	})
	if got := fx.parent.requestCount(); got <= before {
		t.Fatalf("the new session made no request (calls = %d)", got)
	}
	if got := fx.parent.requestContaining("child report body"); got == 0 {
		t.Fatal("the old job's report never reached the new session's run")
	}
	// 6. And the job is fully retired: nothing is left in the projection.
	if items, _ := hh.SubAgentsSnapshot(); len(items) != 0 {
		t.Fatalf("SubAgentsSnapshot after the report was consumed = %+v, want empty", items)
	}
}
