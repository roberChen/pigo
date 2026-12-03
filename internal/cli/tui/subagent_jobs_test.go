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
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
)

func TestModelClickExpandsSubagentMetadata(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 24})
	m.running = true
	m.spinner.begin(time.Now(), "")
	m = apply(t, m, toolStartMsg{id: "task-1", name: "task", input: map[string]any{"description": "inspect"}})
	m = apply(t, m, subagentProgressMsg{id: "task-1", desc: "inspect", activity: "Thinking", tokens: 120, blocks: inspectorBlocks()})
	m = apply(t, m, toolUpdateMsg{id: "task-1", partial: "private child body"})

	row := m.transcript.viewportHeight()
	m = apply(t, m, tea.MouseClickMsg{X: 2, Y: row, Button: tea.MouseLeft})
	if got := m.subagents.expandedID(); got != "task-1" {
		t.Fatalf("click expanded %q, want task-1", got)
	}
	content := stripANSI(m.renderContent())
	if !strings.Contains(content, "001 user") || !strings.Contains(content, "004 tool edit") {
		t.Fatalf("clicked panel lacks metadata:\n%s", content)
	}
	if strings.Contains(content, "private child body") {
		t.Fatalf("clicked panel leaked child text:\n%s", content)
	}
	if got := strings.Count(m.View().Content, "\n"); got != 23 {
		t.Errorf("expanded frame has %d newlines, want 23", got)
	}
	m = apply(t, m, tea.MouseClickMsg{X: 2, Y: row, Button: tea.MouseLeft})
	if got := m.subagents.expandedID(); got != "" {
		t.Errorf("second click left %q expanded", got)
	}
}

// inspectionProvider streams a text partial, then holds the child open until the
// test releases its terminal response.
type inspectionProvider struct {
	streamed chan struct{}
	release  chan struct{}
	once     sync.Once
}

func (p *inspectionProvider) Name() string             { return "inspection" }
func (p *inspectionProvider) Models() []provider.Model { return nil }
func (p *inspectionProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	stream := provider.NewAssistantMessageEventStream(0)
	go func() {
		defer stream.Close()
		partial := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}
		if !emitInspection(ctx, stream, provider.StreamStartEvent{Partial: partial}) {
			return
		}
		partial.Content = agentcore.ContentList{agentcore.NewTextContent("private streaming body")}
		if !emitInspection(ctx, stream, provider.StreamTextEvent{Partial: partial}) {
			return
		}
		p.once.Do(func() { close(p.streamed) })
		select {
		case <-p.release:
		case <-ctx.Done():
			return
		}
		partial.StopReason = agentcore.StopReasonEndTurn
		_ = emitInspection(ctx, stream, provider.StreamDoneEvent{Message: partial})
	}()
	return stream, nil
}

func emitInspection(ctx context.Context, stream *provider.AssistantMessageEventStream, event provider.AssistantMessageEvent) bool {
	return stream.Emit(ctx, event) == nil
}

func TestModelBackgroundDigestOutlivesForegroundRun(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	child := &inspectionProvider{streamed: make(chan struct{}), release: make(chan struct{})}
	jobs := runtime.NewSubAgentJobs()
	defer jobs.Shutdown()
	task := runtime.NewTaskTool(func() runtime.RunConfig {
		return runtime.RunConfig{
			LoopConfig: runtime.LoopConfig{Model: "child", Stream: provider.StreamFnFromProvider(child)},
			Batch:      agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: agenttool.NewToolRegistry()}},
		}
	}, nil, jobs)
	s, _, err := newRunSessionWithStore(newTestStore(t), Options{Tools: []agentcore.AgentTool{task}})
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}
	if s.jobs != jobs {
		t.Fatal("session did not retain the task registry")
	}
	if _, err := task.Execute(t.Context(), "call-bg", json.RawMessage(`{"prompt":"work","description":"background inspection","mode":"async"}`), nil); err != nil {
		t.Fatalf("start background task: %v", err)
	}
	select {
	case <-child.streamed:
	case <-time.After(2 * time.Second):
		t.Fatal("background child did not stream")
	}

	m := apply(t, NewModel(Options{}).withSession(s, nil), tea.WindowSizeMsg{Width: 80, Height: 20})
	m.running = true
	m.spinner.begin(time.Now(), "")
	m = apply(t, m, runEndMsg{})
	m = apply(t, m, spinnerTickMsg(time.Now()))
	if m.running || m.subagents.expandedID() != "" {
		t.Fatalf("unexpected run/selection state: running=%v expanded=%q", m.running, m.subagents.expandedID())
	}
	row := m.subagents.byID["job-1"]
	if row == nil || row.tokens == 0 || len(row.blocks) != 2 {
		t.Fatalf("live registry snapshot = %+v, want non-zero tokens and user+text blocks", row)
	}
	if !strings.Contains(m.renderContent(), "background inspection") {
		t.Fatal("idle view does not show the background child")
	}

	close(child.release)
	deadline := time.After(2 * time.Second)
	for m.subagents.active() != 0 {
		select {
		case <-deadline:
			t.Fatal("settled background row was not retired")
		default:
			time.Sleep(time.Millisecond)
		}
		m = apply(t, m, spinnerTickMsg(time.Now()))
	}
	_, cmd := m.Update(spinnerTickMsg(time.Now()))
	if cmd != nil {
		t.Error("idle tick should stop once no background jobs remain")
	}
}
