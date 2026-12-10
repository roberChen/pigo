// Tests for run-time prompt queuing, steering and follow-up delivery.
package tui

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/provider"
)

func TestPromptQueueFIFOAndSnapshotIsolation(t *testing.T) {
	var q promptQueue
	q.add("first model", "first display")
	q.add("second model", "second display")
	snap := q.snapshot()
	snap[0].display = "changed"
	if got := q.snapshot()[0].display; got != "first display" {
		t.Fatalf("snapshot aliases queue storage: %q", got)
	}
	items := q.drain()
	if len(items) != 2 || items[0].prompt != "first model" || items[1].prompt != "second model" {
		t.Fatalf("drain order = %+v", items)
	}
	if _, ok := q.pop(); ok {
		t.Fatal("empty queue pop succeeded")
	}
}

func TestPromptQueueConcurrentProducersAndConsumer(t *testing.T) {
	var q promptQueue
	var wg sync.WaitGroup
	for producer := 0; producer < 8; producer++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				q.add("prompt", "display")
				_ = q.snapshot()
			}
		}()
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				_ = q.drain()
				return
			default:
				_ = q.drain()
			}
		}
	}()
	wg.Wait()
	close(stop)
	<-done
	if got := q.len(); got != 0 {
		t.Fatalf("queue length = %d, want 0", got)
	}
}

func TestModelQueuesInputWhileAgentRuns(t *testing.T) {
	m := NewModel(Options{})
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m.running = true
	m.runCh = make(chan tea.Msg)
	starts := 0
	m.startRunFn = func(string) (chan tea.Msg, tea.Cmd) {
		starts++
		return make(chan tea.Msg), nil
	}

	m.input.SetValue("follow up")
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if starts != 0 {
		t.Fatal("queued input started a concurrent run")
	}
	if got := m.input.Value(); got != "" {
		t.Fatalf("input = %q, want cleared", got)
	}
	if !m.input.Focused() {
		t.Fatal("composer must stay focused while the agent runs")
	}
	items := m.queuedPrompts()
	if len(items) != 1 || items[0].prompt != "follow up" {
		t.Fatalf("queue = %+v", items)
	}
	view := stripANSI(m.View().Content)
	if !strings.Contains(view, "Queued messages (1)") || !strings.Contains(view, "1. follow up") {
		t.Fatalf("queue preview missing:\n%s", view)
	}
}

func TestRunEndStartsLateQueuedPrompt(t *testing.T) {
	m := NewModel(Options{})
	m.running = true
	m.runCh = make(chan tea.Msg)
	m.enqueuePrompt("next prompt", "next prompt")
	m.enqueuePrompt("last prompt", "last prompt")
	started := ""
	m.startRunFn = func(prompt string) (chan tea.Msg, tea.Cmd) {
		started = prompt
		return make(chan tea.Msg), nil
	}
	m = apply(t, m, runEndMsg{})
	if started != "next prompt" {
		t.Fatalf("started = %q, want first queued prompt", started)
	}
	if !m.running {
		t.Fatal("next queued prompt did not start a run")
	}
	items := m.queuedPrompts()
	if len(items) != 1 || items[0].prompt != "last prompt" {
		t.Fatalf("remaining queue = %+v", items)
	}
}

func TestRunSessionQueueSteeringAndFollowUp(t *testing.T) {
	s, _, err := newRunSessionWithStore(newTestStore(t), Options{})
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}
	s.queue.add("steer now", "steer now")
	cfg := s.buildConfig()
	msgs := cfg.GetSteeringMessages(t.Context())
	assertQueuedUserMessages(t, msgs, []string{"steer now"})
	if got := s.queue.len(); got != 0 {
		t.Fatalf("steering left %d queued prompts", got)
	}

	s.queue.add("after answer", "after answer")
	msgs = cfg.GetFollowUpMessages(t.Context(), s.agentCtx)
	assertQueuedUserMessages(t, msgs, []string{"after answer"})
	if got := s.queue.len(); got != 0 {
		t.Fatalf("follow-up left %d queued prompts", got)
	}
}

// gatedQueueTool blocks the parent's tool batch until the test has queued input.
type gatedQueueTool struct {
	started chan struct{}
	release chan struct{}
}

func (g *gatedQueueTool) Name() string            { return "gate" }
func (g *gatedQueueTool) Description() string     { return "test gate" }
func (g *gatedQueueTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (g *gatedQueueTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionSequential
}
func (g *gatedQueueTool) Execute(ctx context.Context, _ string, _ json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	close(g.started)
	select {
	case <-g.release:
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("released")}}, nil
	case <-ctx.Done():
		return agentcore.AgentToolResult{}, ctx.Err()
	}
}

// queueScriptProvider records requests and scripts tool_use then final answers.
type queueScriptProvider struct {
	mu       sync.Mutex
	requests []provider.CompletionRequest
}

func (p *queueScriptProvider) Name() string             { return "queue-test" }
func (p *queueScriptProvider) Models() []provider.Model { return nil }
func (p *queueScriptProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.mu.Lock()
	call := len(p.requests)
	p.requests = append(p.requests, req)
	p.mu.Unlock()
	msg := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn}
	if call == 0 {
		msg.StopReason = agentcore.StopReasonToolUse
		msg.Content = agentcore.ContentList{agentcore.NewToolCallContent("gate-1", "gate", json.RawMessage(`{"description":"hold the batch"}`))}
	} else {
		msg.Content = agentcore.ContentList{agentcore.NewTextContent("done")}
	}
	stream := provider.NewAssistantMessageEventStream(0)
	go func() {
		_ = stream.Emit(ctx, provider.StreamDoneEvent{Message: msg})
		stream.Close()
	}()
	return stream, nil
}

func TestQueuedPromptSteersImmediatelyAfterToolBatch(t *testing.T) {
	prov := &queueScriptProvider{}
	gate := &gatedQueueTool{started: make(chan struct{}), release: make(chan struct{})}
	s, _, err := newRunSessionWithStore(newTestStore(t), Options{
		Model: "queue-test", ProviderName: "queue-test", Provider: prov,
		Tools: []agentcore.AgentTool{gate},
	})
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}
	ch, _ := s.startRun("initial")
	// Pull the stream so the tool batch can start without bridge back-pressure.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for msg := range ch {
			if _, ok := msg.(runEndMsg); ok {
				return
			}
		}
	}()
	select {
	case <-gate.started:
	case <-time.After(2 * time.Second):
		t.Fatal("tool did not start")
	}
	s.queue.add("queued steering", "queued steering")
	close(gate.release)
	deadline := time.After(2 * time.Second)
	for {
		prov.mu.Lock()
		calls := len(prov.requests)
		prov.mu.Unlock()
		if calls >= 2 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("next model turn did not start")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	prov.mu.Lock()
	req := prov.requests[1]
	prov.mu.Unlock()
	if got := agentcore.ContentToText(req.Context.Messages[len(req.Context.Messages)-1].(agentcore.UserMessage).Content); got != "queued steering" {
		t.Fatalf("next request last user message = %q", got)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("run did not drain")
	}
}

func assertQueuedUserMessages(t *testing.T, msgs []agentcore.AgentMessage, want []string) {
	t.Helper()
	if len(msgs) != len(want) {
		t.Fatalf("messages = %d, want %d", len(msgs), len(want))
	}
	for i, msg := range msgs {
		user, ok := msg.(agentcore.UserMessage)
		if !ok {
			t.Fatalf("message %d = %T, want user", i, msg)
		}
		if got := agentcore.ContentToText(user.Content); got != want[i] {
			t.Errorf("message %d = %q, want %q", i, got, want[i])
		}
	}
}
