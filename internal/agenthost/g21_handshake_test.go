package agenthost

// Tests for the attach handshake and for the executor's registration path
// (spec-tui-host-split §4.9, §9 G21 H1/H2/H3 and ⑦):
//
//	H1  a tool that waits for a front-end is entered by one that attaches 200ms
//	    after ToolStart — the wait, not a bare Attached() read, is what makes the
//	    interactive path reachable at all;
//	H2  a tool nobody attaches to hears "no" once the wait is over, and it really
//	    did wait the whole d;
//	H3  attaching synchronously from the ToolStart callback never answers
//	    ErrNoSuchCall: registration precedes the start event;
//	⑦   a start event that fails to publish withdraws the registration and runs
//	    no tool, so no attachment is left behind for nobody to close.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/provider"
)

// probeTool is the test's tool. Only the framework around it is under test, so
// the body is supplied per case and the call count is recorded for the cases
// that assert the tool never ran.
type probeTool struct {
	name  string
	body  func(ctx context.Context, callID string, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error)
	calls atomic.Int32
}

func (p *probeTool) Name() string            { return p.name }
func (p *probeTool) Description() string     { return "tool-interaction probe" }
func (p *probeTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (p *probeTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionSequential
}

func (p *probeTool) Execute(ctx context.Context, callID string, _ json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	p.calls.Add(1)
	return p.body(ctx, callID, onUpdate)
}

// toolCallProvider opens one tool call on its first turn and answers with plain
// text on every turn after it, so one run drives a whole tool call through the
// host: ToolStart, the tool, ToolEnd, Done.
type toolCallProvider struct {
	toolName string
	callID   string
	mu       sync.Mutex
	turns    int
}

func (p *toolCallProvider) Name() string             { return "p7-provider" }
func (p *toolCallProvider) Models() []provider.Model { return nil }

func (p *toolCallProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.mu.Lock()
	turn := p.turns
	p.turns++
	p.mu.Unlock()

	msg := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn}
	if turn == 0 {
		msg.StopReason = agentcore.StopReasonToolUse
		msg.Content = agentcore.ContentList{agentcore.NewToolCallContent(p.callID, p.toolName, json.RawMessage(`{"description":"tool-interaction probe"}`))}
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

// runRecorder drains a host's event channel and lets a test react to the two
// frames it cares about on the reading goroutine — which is what makes
// "attach inside the ToolStart callback" a synchronous call rather than a race.
type runRecorder struct {
	mu      sync.Mutex
	frames  []Event
	done    chan struct{}
	closed  chan struct{}
	once    sync.Once
	onStart func(ToolStart)
	onEnd   func(ToolEnd)
}

func recordRun(h Host) *runRecorder {
	r := &runRecorder{done: make(chan struct{}), closed: make(chan struct{})}
	go func() {
		defer close(r.closed)
		for ev := range h.Events() {
			r.mu.Lock()
			r.frames = append(r.frames, ev)
			r.mu.Unlock()
			switch e := ev.(type) {
			case ToolStart:
				if r.onStart != nil {
					r.onStart(e)
				}
			case ToolEnd:
				if r.onEnd != nil {
					r.onEnd(e)
				}
			case Done:
				r.once.Do(func() { close(r.done) })
			}
		}
	}()
	return r
}

// waitDone blocks until the run's Done frame has been folded in.
func (r *runRecorder) waitDone(t *testing.T) {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(15 * time.Second):
		t.Fatal("the run did not finish")
	}
}

// framesOf returns the recorded frames of one type.
func (r *runRecorder) framesOf(match func(Event) bool) []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Event, 0, len(r.frames))
	for _, ev := range r.frames {
		if match(ev) {
			out = append(out, ev)
		}
	}
	return out
}

// newP7Host assembles a host around one probe tool and one scripted provider.
func newP7Host(t *testing.T, tool *probeTool, callID string) (*agentHost, *toolCallProvider) {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	prov := &toolCallProvider{toolName: tool.name, callID: callID}
	h, err := New(Spec{
		Model:        "p7-test",
		ProviderName: "p7-test",
		Provider:     prov,
		Tools:        []agentcore.AgentTool{tool},
		Approve:      true,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	return h.(*agentHost), prov
}

// startPrompt submits one prompt and fails if the host refused to start.
func startPrompt(t *testing.T, h Host, prompt string) {
	t.Helper()
	res, err := h.Submit(context.Background(), SubmitRequest{Raw: prompt})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if res.State != SubmitStarted {
		t.Fatalf("Submit state = %v, want SubmitStarted", res.State)
	}
}

// TestG21_AutoAttach covers the two attach-handshake cases that need no
// front-end reaction: H1 (an attach 200ms after ToolStart reaches a waiting
// tool) and H2 (nobody attaches, so the wait times out after the whole d).
func TestG21_AutoAttach(t *testing.T) {
	// H1.
	t.Run("H1: a front-end attaching 200ms after ToolStart is seen by WaitAttached", func(t *testing.T) {
		waited := make(chan bool, 1)
		gotInput := make(chan agentcore.ToolInput, 1)
		recvErr := make(chan error, 1)
		tool := &probeTool{name: "probe-alpha"}
		tool.body = func(ctx context.Context, _ string, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
			s, ok := agentcore.ToolSessionFromContext(ctx)
			if !ok {
				return textResult("no session registered"), nil
			}
			attached := s.WaitAttached(ctx, time.Second)
			waited <- attached
			if !attached {
				return textResult("nobody attached, non-interactive"), nil
			}
			recvCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			in, err := s.Recv(recvCtx)
			recvErr <- err
			if err != nil {
				return textResult("recv failed: " + err.Error()), nil
			}
			gotInput <- in
			return textResult("interactive"), nil
		}
		h, _ := newP7Host(t, tool, "call-h1")

		// The front-end half: attach 200ms after the start frame arrives. The tool
		// is already inside WaitAttached by then, so this is the wait working, not
		// a lucky ordering.
		attached := make(chan ToolAttachment, 1)
		attachErr := make(chan error, 1)
		rec := recordRun(h)
		rec.onStart = func(ts ToolStart) {
			time.Sleep(200 * time.Millisecond)
			att, err := h.AttachTool(ts.ID)
			if err != nil {
				attachErr <- err
				return
			}
			attached <- att
		}

		startPrompt(t, h, "go")
		var att ToolAttachment
		select {
		case err := <-attachErr:
			t.Fatalf("AttachTool 200ms after ToolStart: %v", err)
		case att = <-attached:
		case <-time.After(15 * time.Second):
			t.Fatal("no ToolStart frame arrived")
		}

		if got := <-waited; !got {
			t.Fatal("WaitAttached returned false although a front-end attached 200ms after ToolStart")
		}

		defer att.Detach()
		if err := att.Send(agentcore.ToolInput{Kind: "key", Data: []byte{0x03}}); err != nil {
			t.Fatalf("Send to the attached tool: %v", err)
		}
		select {
		case in := <-gotInput:
			if in.Kind != "key" {
				t.Fatalf("the tool received input Kind %q, want %q", in.Kind, "key")
			}
			data, ok := in.Data.([]byte)
			if !ok || len(data) != 1 || data[0] != 0x03 {
				t.Fatalf("the tool received Data %#v, want the raw byte 0x03", in.Data)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("the interactive tool never received the input")
		}
		if err := <-recvErr; err != nil {
			t.Fatalf("Recv: %v", err)
		}
		rec.waitDone(t)
	})

	// H2.
	t.Run("H2: nobody attaches, the wait runs the full d and answers false", func(t *testing.T) {
		const d = 60 * time.Millisecond

		waited := make(chan bool, 1)
		elapsed := make(chan time.Duration, 1)
		tool := &probeTool{name: "probe-beta"}
		tool.body = func(ctx context.Context, _ string, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
			s, ok := agentcore.ToolSessionFromContext(ctx)
			if !ok {
				return textResult("no session registered"), nil
			}
			// A session exists (the host registered an attachment) but no
			// front-end ever attaches.
			start := time.Now()
			attached := s.WaitAttached(ctx, d)
			elapsed <- time.Since(start)
			waited <- attached
			if attached {
				return textResult("attached"), nil
			}
			return textResult("non-interactive after the wait"), nil
		}
		h, _ := newP7Host(t, tool, "call-h2")
		rec := recordRun(h)
		startPrompt(t, h, "go")

		if got := <-waited; got {
			t.Fatal("WaitAttached returned true although nobody ever attached")
		}
		// Lower bound only: an implementation that degraded immediately would be
		// below d, while a slow machine is never a failure here. An implementation
		// that waited forever would hit the test binary's -timeout instead.
		if got := <-elapsed; got < d {
			t.Fatalf("WaitAttached returned after %v, want at least the full d (%v)", got, d)
		}
		rec.waitDone(t)

		// The non-interactive path still produced a complete result.
		ends := rec.framesOf(func(ev Event) bool { _, ok := ev.(ToolEnd); return ok })
		if len(ends) != 1 {
			t.Fatalf("ToolEnd frames = %d, want 1", len(ends))
		}
		end := ends[0].(ToolEnd)
		if !strings.Contains(end.Result, "non-interactive after the wait") {
			t.Fatalf("ToolEnd.Result = %q, want the tool's non-interactive text", end.Result)
		}
	})
}

// TestG21_AttachRace covers H3: the front-end attaches synchronously from the
// ToolStart callback. That only works because the executor registers the
// attachment before it publishes the start event; with the reverse order this
// answers ErrNoSuchCall.
func TestG21_AttachRace(t *testing.T) {
	gotInput := make(chan agentcore.ToolInput, 1)
	tool := &probeTool{name: "probe-race"}
	tool.body = func(ctx context.Context, _ string, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		s, ok := agentcore.ToolSessionFromContext(ctx)
		if !ok {
			return textResult("no session registered"), nil
		}
		if !s.WaitAttached(ctx, 5*time.Second) {
			return textResult("nobody attached"), nil
		}
		recvCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		in, err := s.Recv(recvCtx)
		if err != nil {
			return textResult("recv failed: " + err.Error()), nil
		}
		gotInput <- in
		return textResult("interactive"), nil
	}
	h, _ := newP7Host(t, tool, "call-h3")

	attached := make(chan ToolAttachment, 1)
	attachErr := make(chan error, 1)
	rec := recordRun(h)
	rec.onStart = func(ts ToolStart) {
		// Synchronously, inside the ToolStart callback — the whole point of H3.
		att, err := h.AttachTool(ts.ID)
		if err != nil {
			attachErr <- err
			return
		}
		attached <- att
	}

	startPrompt(t, h, "go")
	select {
	case err := <-attachErr:
		if errors.Is(err, ErrNoSuchCall) {
			t.Fatalf("AttachTool inside the ToolStart callback answered ErrNoSuchCall: the attachment was registered after the start event")
		}
		t.Fatalf("AttachTool inside the ToolStart callback: %v", err)
	case att := <-attached:
		defer att.Detach()
		if err := att.Send(agentcore.ToolInput{Kind: "key", Data: []byte("a")}); err != nil {
			t.Fatalf("Send: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("no ToolStart frame arrived")
	}

	select {
	case in := <-gotInput:
		if in.Kind != "key" {
			t.Fatalf("the tool received %+v, want the key input", in)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the tool never received the input sent from the ToolStart callback")
	}
	rec.waitDone(t)
}

// TestG21_PublishFail covers ⑦: a start frame that fails to publish withdraws
// the registration and runs no tool.
//
// The failure is injected deterministically at the executor seam — its emit
// returns an error — rather than by cancelling a run context: Emit selects
// between the channel and ctx.Done(), so a cancelled context would take the
// success branch about half the time and make this test flaky.
func TestG21_PublishFail(t *testing.T) {
	tool := &probeTool{name: "probe-publish"}
	tool.body = func(context.Context, string, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		return textResult("the tool must not run"), nil
	}
	h, _ := newP7Host(t, tool, "call-unused")

	_, rc := h.buildConfig(h.binding)

	inner := rc.Batch.ToolExecutorConfig.OnToolCall
	if inner == nil {
		t.Fatal("buildConfig did not wire ToolExecutorConfig.OnToolCall")
	}
	var stashed *toolCallAttachment
	rc.Batch.ToolExecutorConfig.OnToolCall = func(call agentcore.AgentToolCall) agentcore.ToolCallAttachment {
		att := inner(call)
		tca, ok := att.(*toolCallAttachment)
		if !ok {
			t.Fatalf("OnToolCall returned %T, want *toolCallAttachment", att)
		}
		stashed = tca
		return att
	}
	rc.Batch.ForceSequential = true

	boom := func(context.Context, agentcore.AgentEvent) error { return errors.New("boom") }
	calls := []agentcore.AgentToolCall{{ID: "call-pub", Name: tool.name, Arguments: json.RawMessage(`{"description":"tool-interaction probe"}`)}}
	msgs, _ := agenttool.ExecuteToolCalls(context.Background(), rc.Batch, calls, boom)

	// ① The tool never ran.
	if got := tool.calls.Load(); got != 0 {
		t.Fatalf("the tool ran %d times although the start event failed to publish, want 0", got)
	}
	// ② The registration was withdrawn.
	h.attachmentMu.Lock()
	left := len(h.attachments)
	h.attachmentMu.Unlock()
	if left != 0 {
		t.Fatalf("len(h.attachments) = %d after a failed publish, want 0 (no attachment may outlive the call)", left)
	}
	// ③ The stashed attachment is closed on both channels.
	if stashed == nil {
		t.Fatal("the failing call never reached OnToolCall")
	}
	if _, ok := <-stashed.att.views; ok {
		t.Fatal("the attachment's views channel is still open after the failed publish")
	}
	if !closedNow(stashed.att.detachedCh) {
		t.Fatal("the attachment's detach channel is still open after the failed publish")
	}
	// ④ The executor's existing error model answers.
	if len(msgs) != 1 {
		t.Fatalf("tool result messages = %d, want 1", len(msgs))
	}
	if !msgs[0].IsError {
		t.Fatal("the result message is not an error, want IsError=true")
	}
	if got := agentcore.ContentToText(msgs[0].Content); !strings.Contains(got, "aborted before execution") {
		t.Fatalf("result text = %q, want it to report the abort", got)
	}
}
