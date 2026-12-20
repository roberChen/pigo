package tui

// Tests for the TUI's local permission confirmation panel and its Approver
// (spec-host-standard-interface §3.3 item 3, §8 P2, TC-PERM-018, TC-TUI-007):
// the panel the operator sees, the three answers (allow once, allow for the
// session, deny), the fail-closed defaults, the shared modal slot with the ask
// panel, and the channelApprover round-trip through the host's Approver contract.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/provider"
)

// permissionTestModel builds a sized model in the running state a real run would
// have while a tool call waits for permission.
func permissionTestModel(t *testing.T) Model {
	t.Helper()
	m := apply(t, newModel(t, testOptions{}), tea.WindowSizeMsg{Width: 80, Height: 20})
	m.running = true
	m.spinner.begin(time.Now(), "")
	m.relayout()
	return m
}

// onePermission opens a panel for req and returns the model plus the reply
// channel the blocked tool call is waiting on.
func onePermission(t *testing.T, req agenthost.PermissionRequest) (Model, chan agenthost.PermissionDecision) {
	t.Helper()
	m := permissionTestModel(t)
	reply := make(chan agenthost.PermissionDecision, 1)
	m = apply(t, m, permissionAskedMsg{req: req, reply: reply})
	if m.permission == nil {
		t.Fatal("permissionAskedMsg should open the panel")
	}
	return m, reply
}

// receivedDecision drains the decision channel, failing when the panel has not
// answered.
func receivedDecision(t *testing.T, reply <-chan agenthost.PermissionDecision) agenthost.PermissionDecision {
	t.Helper()
	select {
	case got := <-reply:
		return got
	case <-time.After(50 * time.Millisecond):
		t.Fatal("the panel did not answer the permission request")
		return agenthost.PermissionDecision{}
	}
}

// noDecision asserts the panel is still holding the request.
func noDecision(t *testing.T, reply chan agenthost.PermissionDecision) {
	t.Helper()
	select {
	case got := <-reply:
		t.Fatalf("the panel answered before the operator confirmed: %+v", got)
	default:
	}
}

// TestPermissionPanelShowsRequestAndDefaultsToDeny verifies the panel renders the
// tool name, the one-line preview and the cwd, and that an accidental Enter
// submits Deny rather than widening what the tool may do.
func TestPermissionPanelShowsRequestAndDefaultsToDeny(t *testing.T) {
	m, reply := onePermission(t, agenthost.PermissionRequest{
		ToolName:     "write",
		InputPreview: "path: notes.txt",
		Cwd:          "/tmp/project",
	})

	content := screenTextOf(m)
	for _, want := range []string{`allow tool "write"?`, "path: notes.txt", "cwd: /tmp/project", "Allow once", "Allow for this session", "Deny"} {
		if !hasText(content, want) {
			t.Fatalf("panel missing %q:\n%s", want, content)
		}
	}
	if !strings.Contains(content, "› 3) Deny") {
		t.Fatalf("the default highlight should be Deny:\n%s", content)
	}

	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if got := receivedDecision(t, reply); got.Allow || got.Always {
		t.Errorf("Enter on the default highlight = %+v, want deny", got)
	}
	if m.permission != nil {
		t.Error("the panel should close once answered")
	}
}

// TestPermissionPanelAllowOnce allows one call and does not grant a session
// grant.
func TestPermissionPanelAllowOnce(t *testing.T) {
	m, reply := onePermission(t, agenthost.PermissionRequest{ToolName: "bash", InputPreview: "command: rm -rf build"})
	m = apply(t, m, tea.KeyPressMsg{Code: 'y', Text: "y"})
	if got := receivedDecision(t, reply); !got.Allow || got.Always {
		t.Errorf("y = %+v, want Allow once (Always=false)", got)
	}
	if m.permission != nil {
		t.Error("the panel should close once answered")
	}
}

// TestPermissionPanelAllowSession allows the call and grants session-level
// approval (Always=true).
func TestPermissionPanelAllowSession(t *testing.T) {
	m, reply := onePermission(t, agenthost.PermissionRequest{ToolName: "write"})
	m = apply(t, m, tea.KeyPressMsg{Code: 'a', Text: "a"})
	if got := receivedDecision(t, reply); !got.Allow || !got.Always {
		t.Errorf("a = %+v, want Allow for this session (Always=true)", got)
	}
}

// TestPermissionPanelDenyKeys checks every deny key: n, Esc and Ctrl+C all send a
// denial and none of them quits the program or cancels the run.
func TestPermissionPanelDenyKeys(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  tea.KeyPressMsg
	}{
		{"n", tea.KeyPressMsg{Code: 'n', Text: "n"}},
		{"esc", tea.KeyPressMsg{Code: tea.KeyEscape}},
		{"ctrl+c", tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := &fakeHost{}
			m, reply := onePermission(t, agenthost.PermissionRequest{ToolName: "bash"})
			m.h = host
			next, cmd := updateModel(t, m, tc.key)
			if next.permission != nil {
				t.Error("the panel should close on a denial")
			}
			if next.quitting {
				t.Error("denying a permission request must not quit the program")
			}
			if host.cancelled != 0 {
				t.Errorf("deny key cancelled the run %d times, want 0", host.cancelled)
			}
			if cmd != nil {
				if msg := cmd(); msg == (tea.QuitMsg{}) {
					t.Error("deny key produced tea.Quit")
				}
			}
			if got := receivedDecision(t, reply); got.Allow || got.Always {
				t.Errorf("decision = %+v, want deny", got)
			}
		})
	}
}

// TestPermissionPanelArrowAndEnter moves the highlight and confirms the choice
// it lands on, and digits answer directly.
func TestPermissionPanelArrowAndEnter(t *testing.T) {
	m, reply := onePermission(t, agenthost.PermissionRequest{ToolName: "write"})
	m = apply(t, m, tea.KeyPressMsg{Code: 'k'}) // up from Deny -> Allow for this session
	if got := m.permission.selected(); got != permissionAllowSession {
		t.Fatalf("highlight after up = %v, want Allow for this session", got)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: 'k'}) // up -> Allow once
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if got := receivedDecision(t, reply); !got.Allow || got.Always {
		t.Errorf("Enter on Allow once = %+v, want Allow once", got)
	}

	m, reply = onePermission(t, agenthost.PermissionRequest{ToolName: "write"})
	m = apply(t, m, tea.KeyPressMsg{Code: '2', Text: "2"})
	if got := receivedDecision(t, reply); !got.Allow || !got.Always {
		t.Errorf("digit 2 = %+v, want Allow for this session", got)
	}
}

// TestPermissionPanelSwallowsOtherKeys verifies the panel owns the keyboard: a
// typed character neither edits the composer nor answers the request, so the
// operator cannot commit a half-read answer by accident.
func TestPermissionPanelSwallowsOtherKeys(t *testing.T) {
	m, reply := onePermission(t, agenthost.PermissionRequest{ToolName: "write"})
	m = typeText(t, m, "zz")
	if got := m.input.Value(); got != "" {
		t.Errorf("composer = %q while the permission panel is up, want empty", got)
	}
	noDecision(t, reply)
	if m.permission == nil {
		t.Error("panel should still be open")
	}
}

// TestPermissionPanelReservesRows verifies the panel takes exactly its rows out
// of the transcript so the shell keeps Height rows while it is up.
func TestPermissionPanelReservesRows(t *testing.T) {
	m := apply(t, newModel(t, testOptions{}), tea.WindowSizeMsg{Width: 80, Height: 20})
	base := m.transcript.viewportHeight()

	m.permission = newPermissionPrompt(agenthost.PermissionRequest{
		ToolName:     "write",
		InputPreview: "path: a.txt",
		Cwd:          "/tmp/x",
	}, make(chan agenthost.PermissionDecision, 1), nil)
	m.relayout()
	rows := m.permission.rows(m.theme, m.width, m.height)
	if rows < 6 {
		t.Errorf("panel rows = %d, want at least header+preview+cwd+3 options+hint", rows)
	}
	if got := m.transcript.viewportHeight(); got != base-rows {
		t.Errorf("transcript height = %d, want %d (base %d - %d)", got, base-rows, base, rows)
	}
	if got := strings.Count(m.View().Content, "\n"); got != 19 {
		t.Errorf("newline count = %d, want 19 (20 rows)", got)
	}
}

// TestPermissionPanelClearedOnRunEnd verifies a run that ends never leaves a
// dangling permission panel, and that the panel's blocked tool is released with a
// denial rather than an allow.
func TestPermissionPanelClearedOnRunEnd(t *testing.T) {
	m, reply := onePermission(t, agenthost.PermissionRequest{ToolName: "write"})
	m = apply(t, m, runEndMsg{})
	if m.permission != nil {
		t.Error("run end should clear the pending permission panel")
	}
	if got := receivedDecision(t, reply); got.Allow || got.Always {
		t.Errorf("run-end release = %+v, want deny", got)
	}
}

// TestPermissionPanelSettledClosesWithoutAllowing verifies a request whose host
// side gave up (timeout or cancel) dismisses its prompt and sends no allow.
func TestPermissionPanelSettledClosesWithoutAllowing(t *testing.T) {
	settled := make(chan struct{})
	reply := make(chan agenthost.PermissionDecision, 1)
	m := permissionTestModel(t)
	m = apply(t, m, permissionAskedMsg{
		req:     agenthost.PermissionRequest{ToolName: "bash"},
		reply:   reply,
		settled: settled,
	})
	if m.permission == nil {
		t.Fatal("permissionAskedMsg should open the panel")
	}
	close(settled)
	m = apply(t, m, permissionSettledMsg{settled: settled})
	if m.permission != nil {
		t.Error("a settled request should close its panel")
	}
	noDecision(t, reply)
}

// TestPermissionPanelOneModalSlot verifies the single-panel contract: a question
// batch that arrives while a permission panel is open does not clobber it, and a
// permission request that arrives while an ask panel is open does not clobber the
// ask either.
func TestPermissionPanelOneModalSlot(t *testing.T) {
	m := permissionTestModel(t)
	permReply := make(chan agenthost.PermissionDecision, 1)
	m = apply(t, m, permissionAskedMsg{
		req:   agenthost.PermissionRequest{ToolName: "write"},
		reply: permReply,
	})
	m = apply(t, m, questionAskedMsg{
		questions: []agentcore.AskQuestion{{Question: "Which database?"}},
		reply:     make(chan agentcore.AskResponse, 1),
	})
	if m.ask != nil {
		t.Error("a question batch must not open over an open permission panel")
	}
	if m.permission == nil || m.permission.req.ToolName != "write" {
		t.Fatalf("permission panel was clobbered: %+v", m.permission)
	}

	// Now the reverse: an ask panel open first ignores a permission request.
	m = permissionTestModel(t)
	m = apply(t, m, questionAskedMsg{
		questions: []agentcore.AskQuestion{{Question: "Which database?"}},
		reply:     make(chan agentcore.AskResponse, 1),
	})
	m = apply(t, m, permissionAskedMsg{
		req:   agenthost.PermissionRequest{ToolName: "bash"},
		reply: make(chan agenthost.PermissionDecision, 1),
	})
	if m.permission != nil {
		t.Error("a permission request must not open over an open ask panel")
	}
	if m.ask == nil {
		t.Error("open ask panel was clobbered")
	}
}

// TestChannelApproverRoundTrip drives channelApprover over the shared channel
// and answers from the UI: the decision crosses back to the blocked Approver call.
func TestChannelApproverRoundTrip(t *testing.T) {
	permCh := make(chan agenthost.PermissionMsg, permissionChanCap)
	approver := channelApprover{ch: permCh}

	type result struct {
		dec agenthost.PermissionDecision
		err error
	}
	done := make(chan result, 1)
	go func() {
		dec, err := approver.ApproveTool(context.Background(), agenthost.PermissionRequest{
			ToolName:     "write",
			InputPreview: "path: x.txt",
		})
		done <- result{dec, err}
	}()

	var msg agenthost.PermissionMsg
	select {
	case msg = <-permCh:
	case <-time.After(time.Second):
		t.Fatal("channelApprover never delivered the request")
	}
	if msg.Req.ToolName != "write" || msg.Req.InputPreview != "path: x.txt" {
		t.Fatalf("delivered request = %+v", msg.Req)
	}
	msg.Reply <- agenthost.PermissionDecision{Allow: true, Always: true}

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("ApproveTool returned %v", got.err)
		}
		if !got.dec.Allow || !got.dec.Always {
			t.Errorf("decision = %+v, want allow for the session", got.dec)
		}
	case <-time.After(time.Second):
		t.Fatal("ApproveTool did not return after the reply")
	}
	// Settled is closed once ApproveTool returns, which is what lets the UI
	// dismiss a prompt whose request is no longer live.
	select {
	case <-msg.Settled:
	case <-time.After(time.Second):
		t.Error("Settled was not closed when ApproveTool returned")
	}
}

// TestChannelApproverContextTimeout verifies a timed-out or canceled request
// returns an error (the host turns that into a denial, fail-closed) and does not
// block on a late answer.
func TestChannelApproverContextTimeout(t *testing.T) {
	permCh := make(chan agenthost.PermissionMsg, permissionChanCap)
	approver := channelApprover{ch: permCh}
	ctx, cancel := context.WithCancel(context.Background())

	errCh := make(chan error, 1)
	go func() {
		_, err := approver.ApproveTool(ctx, agenthost.PermissionRequest{ToolName: "bash"})
		errCh <- err
	}()
	msg := <-permCh
	cancel()
	select {
	case err := <-errCh:
		if err == nil {
			t.Error("a canceled request should return an error")
		}
	case <-time.After(time.Second):
		t.Fatal("ApproveTool did not unblock when the context was canceled")
	}
	// The Settled channel is closed and a late reply on the buffered reply
	// channel must not block the UI goroutine.
	select {
	case <-msg.Settled:
	case <-time.After(time.Second):
		t.Error("Settled was not closed on cancellation")
	}
	select {
	case msg.Reply <- agentcorePermissionDecisionAllow():
	default:
		t.Error("a late reply must not block after the Approver returned")
	}
}

// agentcorePermissionDecisionAllow builds an allow decision for the late-reply
// assertion above; the reply channel is buffered with capacity 1.
func agentcorePermissionDecisionAllow() agenthost.PermissionDecision {
	return agenthost.PermissionDecision{Allow: true}
}

// permScriptProvider replays a fixed list of assistant turns for the TUI
// permission e2e tests, so a run can open one or two write calls and then end.
type permScriptProvider struct {
	mu    sync.Mutex
	n     int
	turns []agentcore.AssistantMessage
}

func (p *permScriptProvider) Name() string             { return "perm-test" }
func (p *permScriptProvider) Models() []provider.Model { return nil }

func (p *permScriptProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.mu.Lock()
	i := p.n
	p.n++
	p.mu.Unlock()
	msg := permTextAssistant("done")
	if i < len(p.turns) {
		msg = p.turns[i]
	}
	s := provider.NewAssistantMessageEventStream(0)
	go func() {
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg})
		s.Close()
	}()
	return s, nil
}

// permTextAssistant builds a plain end-turn assistant message.
func permTextAssistant(text string) agentcore.AssistantMessage {
	return agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonEndTurn,
		Content:    agentcore.ContentList{agentcore.NewTextContent(text)},
	}
}

// permWriteAssistant builds a tool-use assistant message calling write.
func permWriteAssistant(id, path, content string) agentcore.AssistantMessage {
	args, _ := json.Marshal(map[string]string{
		"path":        path,
		"content":     content,
		"description": "write " + path,
	})
	return agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonToolUse,
		Content:    agentcore.ContentList{agentcore.NewToolCallContent(id, "write", args)},
	}
}

// newPermE2EModel assembles a real host and sizes a TUI model bound to it with
// the production channelApprover over a fresh permission channel, the way Run
// wires the local TUI. The host's cwd is a temp dir so the write tool's files
// are isolated; Approve seeds session trust when the test asks for it.
func newPermE2EModel(t *testing.T, prov provider.Provider, cwd string, approve bool, extraTools ...agentcore.AgentTool) (Model, chan agenthost.PermissionMsg) {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	permCh := make(chan agenthost.PermissionMsg, permissionChanCap)
	tools := append([]agentcore.AgentTool{&agenttool.WriteTool{Root: cwd}}, extraTools...)
	h, err := agenthost.New(agenthost.Spec{
		Model:        "perm-test-model",
		ProviderName: "perm-test",
		Provider:     prov,
		Tools:        tools,
		Cwd:          cwd,
		Approve:      approve,
		Approver:     channelApprover{ch: permCh},
	}, nil)
	if err != nil {
		t.Fatalf("agenthost.New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })

	m := NewModel(Options{}, h, nil, nil).withPermissionChannel(permCh)
	// The git probe shells out to git; point it at a path that does not exist so
	// it fails fast instead of running git against the repo the test lives in.
	m.cwd = filepath.Join(cwd, "no-such-repo")
	stripBanner(&m)
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
	return m, permCh
}

// runPermE2E submits prompt and drives the real host until Done, folding every
// host frame into the model and invoking onAsk for each permission request
// (which asserts the panel is up and returns the key to press).
func runPermE2E(t *testing.T, m Model, permCh chan agenthost.PermissionMsg, prompt string, onAsk func(m Model, pm agenthost.PermissionMsg) Model) (Model, []agenthost.PermissionRequest, []agenthost.Event) {
	t.Helper()
	m.input.SetValue(prompt)
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.running {
		t.Fatalf("submit did not start a run (transcript:\n%s)", transcriptText(m.transcript))
	}

	var asked []agenthost.PermissionRequest
	var events []agenthost.Event
	deadline := time.After(10 * time.Second)
	for {
		select {
		case ev, ok := <-m.h.Events():
			if !ok {
				t.Fatal("host event channel closed before Done")
			}
			events = append(events, ev)
			next, _ := updateModel(t, m, hostEventMsg{ev: ev})
			m = next
			if _, done := ev.(agenthost.Done); done {
				return m, asked, events
			}
		case pm := <-permCh:
			asked = append(asked, pm.Req)
			if onAsk == nil {
				t.Fatalf("unexpected permission request: %+v", pm.Req)
			}
			// Deliver the request to the model the way the bridge's waitAsk does,
			// so the panel opens and the key press answers the blocked tool call.
			next, _ := updateModel(t, m, permissionAskedMsg{req: pm.Req, reply: pm.Reply, settled: pm.Settled})
			m = next
			if m.permission == nil {
				t.Fatalf("permission panel did not open for %+v", pm.Req)
			}
			m = onAsk(m, pm)
		case <-deadline:
			t.Fatalf("run did not finish within 10s; asked so far: %+v", asked)
		}
	}
}

// TestPermissionE2EAllowDenyAndSession covers TC-PERM-018 end to end against a
// real host: an untrusted write blocks in the permission gate and the panel
// shows; allow once writes the file, deny does not, and allow-for-session
// suppresses the second call in the same session.
func TestPermissionE2EAllowDenyAndSession(t *testing.T) {
	t.Run("deny leaves the file unwritten", func(t *testing.T) {
		cwd := t.TempDir()
		prov := &permScriptProvider{turns: []agentcore.AssistantMessage{
			permWriteAssistant("w1", "denied.txt", "nope"),
			permTextAssistant("after deny"),
		}}
		m, permCh := newPermE2EModel(t, prov, cwd, false)

		var sawPanel bool
		m, asked, events := runPermE2E(t, m, permCh, "write denied.txt", func(m Model, pm agenthost.PermissionMsg) Model {
			sawPanel = true
			if content := screenTextOf(m); !strings.Contains(content, `allow tool "write"?`) {
				t.Fatalf("permission panel not visible:\n%s", content)
			}
			// The default highlight is Deny: Enter alone must deny.
			return apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
		})
		if !sawPanel || len(asked) != 1 || asked[0].ToolName != "write" {
			t.Fatalf("permission requests = %+v, want one for write", asked)
		}
		if _, err := os.Stat(filepath.Join(cwd, "denied.txt")); !os.IsNotExist(err) {
			t.Errorf("denied write created the file (err = %v)", err)
		}
		for _, ev := range events {
			if ts, ok := ev.(agenthost.ToolStart); ok && ts.ID == "w1" {
				t.Errorf("denied call emitted ToolStart %+v", ts)
			}
			if te, ok := ev.(agenthost.ToolEnd); ok && te.ID == "w1" {
				t.Errorf("denied call emitted ToolEnd %+v", te)
			}
		}
		if m.running {
			t.Error("model still running after Done")
		}
	})

	t.Run("allow once writes the file", func(t *testing.T) {
		cwd := t.TempDir()
		prov := &permScriptProvider{turns: []agentcore.AssistantMessage{
			permWriteAssistant("w1", "allowed.txt", "hello"),
			permTextAssistant("wrote it"),
		}}
		m, permCh := newPermE2EModel(t, prov, cwd, false)

		_, asked, _ := runPermE2E(t, m, permCh, "write allowed.txt", func(m Model, pm agenthost.PermissionMsg) Model {
			return apply(t, m, tea.KeyPressMsg{Code: 'y', Text: "y"})
		})
		if len(asked) != 1 {
			t.Fatalf("permission requests = %d, want 1", len(asked))
		}
		got, err := os.ReadFile(filepath.Join(cwd, "allowed.txt"))
		if err != nil {
			t.Fatalf("allowed write did not create the file: %v", err)
		}
		if string(got) != "hello" {
			t.Errorf("file content = %q, want hello", got)
		}
	})

	t.Run("allow once asks again for the next call", func(t *testing.T) {
		cwd := t.TempDir()
		prov := &permScriptProvider{turns: []agentcore.AssistantMessage{
			permWriteAssistant("w1", "a.txt", "a"),
			permWriteAssistant("w2", "b.txt", "b"),
			permTextAssistant("both written"),
		}}
		m, permCh := newPermE2EModel(t, prov, cwd, false)

		_, asked, _ := runPermE2E(t, m, permCh, "write two files", func(m Model, pm agenthost.PermissionMsg) Model {
			return apply(t, m, tea.KeyPressMsg{Code: 'y', Text: "y"})
		})
		if len(asked) != 2 {
			t.Fatalf("permission requests = %d, want 2 (allow once must ask every time)", len(asked))
		}
		for _, name := range []string{"a.txt", "b.txt"} {
			if _, err := os.Stat(filepath.Join(cwd, name)); err != nil {
				t.Errorf("allow-once write missing %s: %v", name, err)
			}
		}
	})

	t.Run("allow for session asks once for both calls", func(t *testing.T) {
		cwd := t.TempDir()
		prov := &permScriptProvider{turns: []agentcore.AssistantMessage{
			permWriteAssistant("w1", "a.txt", "a"),
			permWriteAssistant("w2", "b.txt", "b"),
			permTextAssistant("both written"),
		}}
		m, permCh := newPermE2EModel(t, prov, cwd, false)

		_, asked, _ := runPermE2E(t, m, permCh, "write two files", func(m Model, pm agenthost.PermissionMsg) Model {
			return apply(t, m, tea.KeyPressMsg{Code: 'a', Text: "a"})
		})
		if len(asked) != 1 {
			t.Fatalf("permission requests = %d, want 1 (session grant must suppress the second)", len(asked))
		}
		for _, name := range []string{"a.txt", "b.txt"} {
			if _, err := os.Stat(filepath.Join(cwd, name)); err != nil {
				t.Errorf("session-allowed write missing %s: %v", name, err)
			}
		}
	})

	t.Run("approve skips the panel", func(t *testing.T) {
		cwd := t.TempDir()
		prov := &permScriptProvider{turns: []agentcore.AssistantMessage{
			permWriteAssistant("w1", "approved.txt", "yes"),
			permTextAssistant("done"),
		}}
		m, permCh := newPermE2EModel(t, prov, cwd, true)

		_, asked, _ := runPermE2E(t, m, permCh, "write approved.txt", func(m Model, pm agenthost.PermissionMsg) Model {
			t.Fatalf("Approve=true asked for permission: %+v", pm.Req)
			return m
		})
		if len(asked) != 0 {
			t.Fatalf("permission requests = %d, want 0 with Approve=true", len(asked))
		}
		got, err := os.ReadFile(filepath.Join(cwd, "approved.txt"))
		if err != nil {
			t.Fatalf("approved write did not create the file: %v", err)
		}
		if string(got) != "yes" {
			t.Errorf("file content = %q, want yes", got)
		}
	})
}
