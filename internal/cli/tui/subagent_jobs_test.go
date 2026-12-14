package tui

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/provider"
)

func TestModelClickExpandsSubagentMetadata(t *testing.T) {
	m := apply(t, newModel(t, testOptions{}), tea.WindowSizeMsg{Width: 80, Height: 24})
	m.running = true
	m.spinner.begin(time.Now(), "")
	m = apply(t, m, toolStartMsg{id: "task-1", name: "task", input: map[string]any{"description": "inspect"}})
	m = apply(t, m, subagentProgressMsg{id: "task-1", desc: "inspect", activity: "Thinking", tokens: 120, blocks: inspectorBlocks()})

	row := m.transcript.viewportHeight()
	m = apply(t, m, tea.MouseClickMsg{X: 2, Y: row, Button: tea.MouseLeft})
	if got := m.subagents.expandedID(); got != "task-1" {
		t.Fatalf("click expanded %q, want task-1", got)
	}
	content := stripANSI(m.renderContent())
	if !strings.Contains(content, "001 user") || !strings.Contains(content, "004 tool edit") {
		t.Fatalf("clicked panel lacks metadata:\n%s", content)
	}
	// The inspector renders block metadata, never the child's own words: the
	// thinking and text blocks' Detail in inspectorBlocks must stay out of it.
	for _, leaked := range []string{"the tokenizer drops EOF", "I'll update the lexer"} {
		if strings.Contains(content, leaked) {
			t.Fatalf("clicked panel leaked child text %q:\n%s", leaked, content)
		}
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

// TestModelBackgroundDigestOutlivesForegroundRun verifies the idle view keeps a
// background child on its panel after the foreground run ends: the host still
// reports it, so the row the frame clock draws must not be swept away with the
// run, and it is retired only once the host stops reporting it. The child's own
// survival across the run is the runtime's concern; what the UI owns is drawing
// what the host still reports.
func TestModelBackgroundDigestOutlivesForegroundRun(t *testing.T) {
	row := agenthost.SubAgentSnapshot{
		ID: "job-1", Desc: "background inspection", Activity: "Thinking",
		Tokens: 420, Blocks: inspectorBlocks(),
	}
	host := &fakeHost{subAgents: []agenthost.SubAgentSnapshot{row}}
	m := apply(t, newModel(t, testOptions{}), tea.WindowSizeMsg{Width: 80, Height: 20})
	m.h = host
	m.running = true
	m.spinner.begin(time.Now(), "")
	m = apply(t, m, runEndMsg{})
	m = apply(t, m, spinnerTickMsg(time.Now()))
	if m.running {
		t.Fatal("runEnd should leave the model idle")
	}
	if m.subagents.expandedID() != "" {
		t.Fatalf("a fresh row should not start expanded, got %q", m.subagents.expandedID())
	}
	got := m.subagents.byID["job-1"]
	if got == nil || got.tokens != 420 || len(got.blocks) != len(inspectorBlocks()) {
		t.Fatalf("live host snapshot row = %+v, want the host's tokens and blocks", got)
	}
	if !strings.Contains(m.renderContent(), "background inspection") {
		t.Fatal("idle view does not show the background child")
	}

	// The child settles: the host stops reporting it and the next frame retires
	// the row, so the idle tick that drives the panel can stop.
	host.subAgents = nil
	m = apply(t, m, spinnerTickMsg(time.Now()))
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
