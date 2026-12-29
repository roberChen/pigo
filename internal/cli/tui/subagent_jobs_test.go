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

func TestModelClickOpensSubagentPreviewTarget(t *testing.T) {
	m := apply(t, newModel(t, testOptions{}), tea.WindowSizeMsg{Width: 80, Height: 24})
	m.running = true
	m.spinner.begin(time.Now(), "")
	m = apply(t, m, toolStartMsg{id: "task-1", name: "task", input: map[string]any{"description": "inspect"}})
	m = apply(t, m, subagentProgressMsg{id: "task-1", desc: "inspect", activity: "Thinking", tokens: 120, blocks: inspectorBlocks()})

	// Click the bar's sub-agent item to open the status drawer, then click the
	// status row above the persistent bar to open its preview.
	m = clickSubagentBar(t, m)
	row := m.height - 2
	m = apply(t, m, tea.MouseClickMsg{X: 2, Y: row, Button: tea.MouseLeft})
	if got := m.inspector.targetID; got != "task-1" || m.inspector.mode != inspectorPreview {
		t.Fatalf("click target=%q mode=%v, want task-1/preview", got, m.inspector.mode)
	}
	content := stripANSI(m.renderContent())
	for _, want := range []string{
		"001 user  fix the parser",
		"002 thinking  the tokenizer drops EOF",
		"003 text  I'll update the lexer.",
		"004 tool edit  internal/parse.go",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("preview overview missing metadata %q:\n%s", want, content)
		}
	}
	if got := strings.Count(m.View().Content, "\n"); got != 23 {
		t.Errorf("preview frame has %d newlines, want 23", got)
	}
	m = apply(t, m, tea.MouseClickMsg{X: 2, Y: row, Button: tea.MouseLeft})
	if got := m.inspector.targetID; got != "" || m.inspector.mode != inspectorNone {
		t.Errorf("second click left target=%q mode=%v", got, m.inspector.mode)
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
func TestModelAsyncToolEndMigratesRowAndRunEndRespectsGrace(t *testing.T) {
	m := apply(t, newModel(t, testOptions{}), tea.WindowSizeMsg{Width: 100, Height: 20})
	m.running = true
	m.spinner.begin(time.Now(), "")
	m = apply(t, m, toolStartMsg{id: "call-1", name: "task", input: map[string]any{"description": "background work", "mode": "async"}})
	m.subagents.selectDown()
	m.openSubagentPreview("call-1")
	watchID := m.inspector.watchID
	m = apply(t, m, toolEndMsg{id: "call-1", ok: true, result: "started", details: map[string]any{"jobId": "job-1"}})
	if m.subagents.active() != 1 || m.subagents.order[0] != "job-1" || m.subagents.byID["call-1"] != nil {
		t.Fatalf("async migration rows=%v byID=%v", m.subagents.order, m.subagents.byID)
	}
	if m.inspector.targetID != "job-1" || m.inspector.watchID != watchID {
		t.Fatalf("target migration target=%q watch=%q old=%q", m.inspector.targetID, m.inspector.watchID, watchID)
	}
	if !m.subagents.hasSelection() || m.subagents.selected != 0 {
		t.Fatal("selection did not follow migrated row")
	}
	m = apply(t, m, runEndMsg{})
	if m.subagents.active() != 1 || m.subagents.byID["job-1"] == nil {
		t.Fatal("immediate run end swept a provisional migrated row")
	}
	m = apply(t, m, subagentProgressMsg{id: "job-1", desc: "background work", activity: "Thinking", tokens: 10})
	m = apply(t, m, subagentDoneMsg{id: "job-1"})
	if m.subagents.active() != 0 {
		t.Fatal("observed background job did not retire")
	}
	if _, ok := m.subagents.retired["job-1"]; !ok {
		t.Fatal("observed job retirement did not tombstone id")
	}
}

func TestRetireSweepNeverLiveOnlyRemovesRow(t *testing.T) {
	m := apply(t, newModel(t, testOptions{}), tea.WindowSizeMsg{Width: 80, Height: 20})
	m.subagents.add("call-late", "late registration", time.Now().Add(-2*startupGrace))
	m.openSubagentPreview("call-late")
	cmd := m.retireUnregisteredRows()
	if cmd != nil {
		t.Fatal("never-live sweep should not construct Release or final-pull command")
	}
	if m.subagents.active() != 0 || m.inspector.targetID != "call-late" || m.inspector.mode != inspectorPreview {
		t.Fatalf("sweep state rows=%v inspector=%+v", m.subagents.order, m.inspector)
	}
	if _, tombstoned := m.subagents.retired["call-late"]; tombstoned {
		t.Fatal("never-live sweep tombstoned a late-registering id")
	}
	m = apply(t, m, subagentProgressMsg{id: "call-late", activity: "Thinking"})
	if m.subagents.active() != 1 || m.inspector.ended || m.inspector.finalPending {
		t.Fatalf("late registration did not recover cleanly: %+v", m.inspector)
	}
}

func TestEverLiveFromProgressMakesSweepObserved(t *testing.T) {
	m := apply(t, newModel(t, testOptions{}), tea.WindowSizeMsg{Width: 80, Height: 20})
	m = apply(t, m, subagentProgressMsg{id: "fast", activity: "Thinking"})
	m.subagents.byID["fast"].provisionalUntil = time.Now().Add(-time.Second)
	_ = m.retireUnregisteredRows()
	if m.subagents.active() != 0 {
		t.Fatal("expired observed row survived sweep")
	}
	if _, tombstoned := m.subagents.retired["fast"]; !tombstoned {
		t.Fatal("id-bearing progress was not enough for observed sweep semantics")
	}
}

type transcriptReleaseCall struct {
	sid string
	id  string
	q   agentcore.SubAgentTranscriptQuery
}

type transcriptRecordingHost struct {
	*fakeHost
	calls chan transcriptReleaseCall
}

func (h *transcriptRecordingHost) SubAgentTranscript(_ context.Context, sid, id string, q agentcore.SubAgentTranscriptQuery) (agentcore.SubAgentTranscriptSnapshot, error) {
	h.calls <- transcriptReleaseCall{sid: sid, id: id, q: q}
	return agentcore.SubAgentTranscriptSnapshot{}, nil
}

func TestSessionSwapReturnsExecutableOldSessionRelease(t *testing.T) {
	fake := &fakeHost{}
	fake.snapshot.Session.ID = "old-session"
	fake.newRes.View.Snapshot.Session.ID = "new-session"
	host := &transcriptRecordingHost{fakeHost: fake, calls: make(chan transcriptReleaseCall, 2)}
	m := NewModel(Options{}, host, nil, nil)
	m = apply(t, m, tea.WindowSizeMsg{Width: 80, Height: 20})
	m.subagents.add("job-old", "old child", time.Now())
	m.openSubagentPreview("job-old")
	oldGeneration := m.inspector.sessionGen

	next, cmd := m.swapToSession("old-session", fake.newRes)
	select {
	case call := <-host.calls:
		t.Fatalf("constructing swap already sent Release: %+v", call)
	default:
	}
	if cmd == nil {
		t.Fatal("swap did not return its Release command")
	}
	_ = cmd()
	select {
	case call := <-host.calls:
		if call.sid != "old-session" || call.id != "job-old" || !call.q.Release || call.q.Pin || call.q.WatchID == "" || call.q.PinSeq == 0 {
			t.Fatalf("Release call = %+v", call)
		}
	default:
		t.Fatal("executing returned batch sent no Release")
	}
	if next.inspector.sessionGen != oldGeneration+1 || next.inspector.mode != inspectorNone || next.inspector.watchID != "" {
		t.Fatalf("swap inspector state = %+v", next.inspector)
	}
}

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
	if m.inspector.mode != inspectorNone {
		t.Fatalf("a fresh row should not open an inspector, mode=%v", m.inspector.mode)
	}
	got := m.subagents.byID["job-1"]
	if got == nil || got.tokens != 420 || len(got.blocks) != len(inspectorBlocks()) {
		t.Fatalf("live host snapshot row = %+v, want the host's tokens and blocks", got)
	}
	if !strings.Contains(stripANSI(m.View().Content), glyphSubagent+" 1") {
		t.Fatal("idle bar does not show the background sub-agent item")
	}
	m = clickSubagentBar(t, m)
	if !strings.Contains(stripANSI(m.View().Content), "background inspection") {
		t.Fatal("idle view does not show the background child after opening the drawer")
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
