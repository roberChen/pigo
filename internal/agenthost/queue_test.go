package agenthost

// Tests for the host's side of prompt queuing (spec-tui-host-split §4.4): a
// prompt submitted while a run is in flight belongs to the host, which parks it
// on its own queue and drains it at the loop's next steering boundary. A
// front-end only mirrors what QueueUpdate publishes, so the queue's behavior is
// pinned here, where the decisions are made.

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/provider"
)

// gatedTool holds the parent's tool batch open until the test releases it, so
// there is a window in which a second prompt can be submitted mid-run.
type gatedTool struct {
	started chan struct{}
	release chan struct{}
}

func (g *gatedTool) Name() string            { return "gate" }
func (g *gatedTool) Description() string     { return "test gate" }
func (g *gatedTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (g *gatedTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionSequential
}
func (g *gatedTool) Execute(ctx context.Context, _ string, _ json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	close(g.started)
	select {
	case <-g.release:
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("released")}}, nil
	case <-ctx.Done():
		return agentcore.AgentToolResult{}, ctx.Err()
	}
}

// gateScriptProvider calls the gate tool on the first turn and answers on every
// turn after, recording each request so the test can read what the loop sent.
type gateScriptProvider struct {
	mu       sync.Mutex
	requests []provider.CompletionRequest
}

func (p *gateScriptProvider) Name() string             { return "queue-test" }
func (p *gateScriptProvider) Models() []provider.Model { return nil }
func (p *gateScriptProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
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

func (p *gateScriptProvider) requestAt(i int) (provider.CompletionRequest, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if i >= len(p.requests) {
		return provider.CompletionRequest{}, false
	}
	return p.requests[i], true
}

// TestG05_QueuedPromptSteersImmediatelyAfterToolBatch proves the whole queue
// path through the host: a prompt submitted while the run is in flight comes
// back SubmitQueued (and is published as a QueueUpdate), and the loop picks it
// up at the next steering boundary, so the very next model request carries it as
// the last user message.
func TestG05_QueuedPromptSteersImmediatelyAfterToolBatch(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	prov := &gateScriptProvider{}
	gate := &gatedTool{started: make(chan struct{}), release: make(chan struct{})}
	h, err := New(Spec{
		Model: "queue-test", ProviderName: "queue-test", Provider: prov,
		Tools: []agentcore.AgentTool{gate},
		// The gate tool is a test-local type, so toolsafety classifies it as
		// side_effect and the permission gate would otherwise block it.
		Approve: true,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })

	done := make(chan struct{})
	queued := make(chan QueueUpdate, 4)
	go func() {
		defer close(done)
		for ev := range h.Events() {
			switch e := ev.(type) {
			case QueueUpdate:
				select {
				case queued <- e:
				default:
				}
			case Done:
				return
			}
		}
	}()

	res, err := h.Submit(context.Background(), SubmitRequest{Raw: "initial"})
	if err != nil {
		t.Fatalf("Submit(initial): %v", err)
	}
	if res.State != SubmitStarted {
		t.Fatalf("first prompt state = %v, want SubmitStarted", res.State)
	}
	select {
	case <-gate.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the tool batch did not start")
	}

	// A prompt typed while the tool batch is open must be queued, not started.
	res, err = h.Submit(context.Background(), SubmitRequest{Raw: "queued steering"})
	if err != nil {
		t.Fatalf("Submit(queued): %v", err)
	}
	if res.State != SubmitQueued {
		t.Fatalf("second prompt state = %v, want SubmitQueued", res.State)
	}
	select {
	case ev := <-queued:
		if len(ev.Items) != 1 || ev.Items[0].Text != "queued steering" {
			t.Fatalf("QueueUpdate = %+v, want the queued prompt", ev.Items)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no QueueUpdate published for the queued prompt")
	}

	close(gate.release)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the run did not drain")
	}

	// The steering boundary sits right after the tool batch: the next request
	// must already carry the queued prompt as its last user message.
	req, ok := prov.requestAt(1)
	if !ok {
		t.Fatal("the loop did not make a second model request")
	}
	last, ok := req.Context.Messages[len(req.Context.Messages)-1].(agentcore.UserMessage)
	if !ok {
		t.Fatalf("last message = %T, want the queued user message", req.Context.Messages[len(req.Context.Messages)-1])
	}
	if got := agentcore.ContentToText(last.Content); got != "queued steering" {
		t.Fatalf("last user message = %q, want %q", got, "queued steering")
	}
	// The drained queue is published empty, so a front-end's preview clears.
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-queued:
			if len(ev.Items) == 0 {
				return
			}
		case <-deadline:
			t.Fatal("the drained queue was never published empty")
		}
	}
}
