package tui

// This file pins TC-TUI-013 (spec-host-standard-interface §10.10 "远程权限弹层",
// §7.2): in an untrusted directory a side-effect tool call made over the remote
// transport (socket and HTTP + SSE) must reach the TUI's permission panel, and
// the operator's answer must travel back to the blocked tool call — allow once,
// deny, and allow-for-session, where "always" is session-scoped and never
// persisted. The last scenario drops the owner's lease while the panel is open:
// the call must fail closed and the panel must not linger.
//
// Everything here is production code except the provider script and the tool
// set: the host (hostserver + hostmanager + hosthttp), its reverse-request
// routing to the owner's control stream, the hostclient transport, the
// hostremote agenthost.Host adapter, the OperatorChannels pair RunWithHost uses
// and the TUI model's own permission panel.
//
// The run is driven without a terminal: host frames are folded into the model the
// way the Bubble Tea loop does, and the model's own reader Cmds (waitAsk and the
// panel's settled waiter) are executed in a goroutine so a request reaches the
// panel on exactly the path the bridge arms it.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/hostclient"
	"github.com/roberChen/pigo/internal/hostremote"
	"github.com/roberChen/pigo/internal/hostserver"
	"github.com/roberChen/pigo/internal/trust"
)

// TestTUIRemotePermissionPrompt is TC-TUI-013 over both remote transports.
func TestTUIRemotePermissionPrompt(t *testing.T) {
	for _, transport := range []tuiTransport{tuiSocketTransport, tuiHTTPTransport} {
		t.Run(string(transport), func(t *testing.T) {
			t.Run("allow once writes the file", func(t *testing.T) {
				s := newRemotePermSetup(t, permScriptWriteOnly("allowed.txt", "hello"), transport)
				s.attach()

				var sawPanel bool
				m, asked := driveRemotePermissionRun(t, s.model, "write allowed.txt", func(m Model, req agenthost.PermissionRequest) Model {
					sawPanel = true
					assertPermissionPanel(t, m, req, "write")
					// The tool call is parked in the permission gate: nothing has been
					// written and the run has not moved on to its answer yet.
					assertNotWritten(t, filepath.Join(s.cwd, "allowed.txt"))
					if n := s.provider().requestCount(); n != 1 {
						t.Fatalf("provider calls while the panel is open = %d, want 1 (the tool call must block)", n)
					}
					return apply(t, m, tea.KeyPressMsg{Code: 'y', Text: "y"})
				}, nil)

				if !sawPanel || len(asked) != 1 {
					t.Fatalf("permission requests = %+v, want one for write", asked)
				}
				requireFileContent(t, filepath.Join(s.cwd, "allowed.txt"), "hello")
				requireTranscriptContains(t, m, "wrote allowed.txt")
				requireNoDenial(t, s.provider())
				if m.running {
					t.Error("model still running after Done")
				}
			})

			t.Run("deny leaves the file unwritten", func(t *testing.T) {
				s := newRemotePermSetup(t, permScriptAfterDeny("denied.txt"), transport)
				s.attach()

				m, asked := driveRemotePermissionRun(t, s.model, "write denied.txt", func(m Model, req agenthost.PermissionRequest) Model {
					assertPermissionPanel(t, m, req, "write")
					// The default highlight is Deny: Enter alone must deny.
					return apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
				}, nil)

				if len(asked) != 1 {
					t.Fatalf("permission requests = %+v, want one for write", asked)
				}
				assertNotWritten(t, filepath.Join(s.cwd, "denied.txt"))
				requireTranscriptContains(t, m, "after the deny")
				requireDeniedToolResult(t, s.provider(), "permission denied by the operator")
				if m.running {
					t.Error("model still running after Done")
				}
			})

			t.Run("allow for session asks once and stays session-scoped", func(t *testing.T) {
				s := newRemotePermSetup(t, []tuiTurn{
					tuiToolTurn("w1", "write", map[string]any{"path": "a.txt", "content": "a", "description": "write a.txt"}),
					tuiToolTurn("w2", "write", map[string]any{"path": "b.txt", "content": "b", "description": "write b.txt"}),
					tuiTextTurn("wrote both files"),
				}, transport)
				s.attach()

				m, asked := driveRemotePermissionRun(t, s.model, "write two files", func(m Model, req agenthost.PermissionRequest) Model {
					assertPermissionPanel(t, m, req, "write")
					return apply(t, m, tea.KeyPressMsg{Code: 'a', Text: "a"})
				}, nil)

				if len(asked) != 1 {
					t.Fatalf("permission requests = %d, want 1 (a session grant must cover the second call)", len(asked))
				}
				requireFileContent(t, filepath.Join(s.cwd, "a.txt"), "a")
				requireFileContent(t, filepath.Join(s.cwd, "b.txt"), "b")
				requireTranscriptContains(t, m, "wrote both files")

				// The grant is in-memory only: no persistent trust decision was written
				// to the trust store under this test's PIGO_HOME.
				requireNoPersistentTrust(t, s.cwd)

				// And it does not outlive the session: a second session on the same
				// untrusted directory — a fresh lease, a fresh host, the same cwd —
				// must ask again.
				second := s.reattach()
				_, askedAgain := driveRemotePermissionRun(t, second.model, "write two files", func(m Model, req agenthost.PermissionRequest) Model {
					assertPermissionPanel(t, m, req, "write")
					return apply(t, m, tea.KeyPressMsg{Code: 'n', Text: "n"})
				}, nil)
				// Both calls of the new session ask again (each deny covers one call),
				// so the earlier "allow for this session" granted nothing here.
				if len(askedAgain) != 2 {
					t.Fatalf("the second session's permission requests = %d, want 2: an always grant is session-scoped", len(askedAgain))
				}
				// The second session's host is a different agenthost (its own provider),
				// and both of its calls were refused by the operator: nothing carried over.
				if second.provider() == s.provider() {
					t.Fatal("the second session reused the first session's host")
				}
				requireDeniedToolResult(t, second.provider(), "permission denied by the operator")
			})

			t.Run("a host-side permission timeout dismisses the panel at run end", func(t *testing.T) {
				// The host's own permission timeout ends the wait when the operator never
				// answers. Nothing reaches the client to say so (the request was already
				// failed server-side), so the panel is dismissed by the run end instead:
				// the blocked call is denied, the run finishes and the TUI is left idle
				// with no modal panel.
				s := newRemotePermSetup(t, permScriptWriteOnly("timed-out.txt", "nope"), transport,
					func(cfg *hostserver.Config) { cfg.PermissionTimeout = 1500 * time.Millisecond })
				s.attach()

				m, asked := driveRemotePermissionRun(t, s.model, "write timed-out.txt", func(m Model, req agenthost.PermissionRequest) Model {
					assertPermissionPanel(t, m, req, "write")
					// No key press: the wait has to expire.
					return m
				}, nil)

				if len(asked) != 1 {
					t.Fatalf("permission requests = %+v, want one for write", asked)
				}
				assertNotWritten(t, filepath.Join(s.cwd, "timed-out.txt"))
				if m.permission != nil {
					t.Fatalf("the permission panel outlived the run: %+v", m.permission.req)
				}
				if m.running {
					t.Error("model still running after Done")
				}
				requireDeniedToolResult(t, s.provider(), "timed out")
				requireTranscriptContains(t, m, "wrote timed-out.txt")
			})

			t.Run("owner lease disconnect fails closed and dismisses the panel", func(t *testing.T) {
				s := newRemotePermSetup(t, permScriptWriteOnly("leaked.txt", "must not be written"), transport)
				s.attach()

				disconnected := false
				m, asked := driveRemotePermissionRun(t, s.model, "write leaked.txt", func(m Model, req agenthost.PermissionRequest) Model {
					assertPermissionPanel(t, m, req, "write")
					// The owner's lease goes away while the request is open: closing the
					// connection releases it (socket: the connection-bound lease dies
					// with it; HTTP: client.detach releases the lease, then the SSE
					// stream closes). No key is pressed.
					disconnected = true
					if err := s.client.Close(); err != nil {
						t.Fatalf("close the owner client: %v", err)
					}
					return m
				}, func(m Model) bool { return disconnected && m.permission == nil && !m.running })

				if !disconnected || len(asked) != 1 {
					t.Fatalf("permission requests = %+v, want one observed while the panel was open", asked)
				}
				if m.permission != nil {
					t.Fatalf("the permission panel is still open after the owner lease went away: %+v", m.permission.req)
				}
				// Fail closed: the host failed the pending request, so the blocked write
				// never ran.
				assertNotWritten(t, filepath.Join(s.cwd, "leaked.txt"))
				requireDeniedToolResult(t, s.provider(), agenthost.PermissionGuidanceText)
				requireDeniedToolResult(t, s.provider(), "the control stream")
				// The run kept going host-side (the blocked tool result went back to the
				// model) instead of hanging on a dead request.
				waitForProviderCalls(t, s.provider(), 2)
				assertNotWritten(t, filepath.Join(s.cwd, "leaked.txt"))

				// TC-TUI-013's "owner lease 断线 → 显示拒绝/失败": the adapter reports
				// the dead connection as a failed Done, so the spinner stops and the
				// transcript shows why the run ended instead of staying "running".
				if m.running {
					t.Fatal("model still running after the connection was lost")
				}
				if text := stripANSI(transcriptText(m.transcript)); !strings.Contains(text, "Run ended:") ||
					!strings.Contains(text, "connection to the host was lost") {
					t.Fatalf("the transcript does not show the connection failure:\n%s", text)
				}
			})
		})
	}
}

// ---------- scenario setup ----------

// remotePermSetup is one remote TUI session on a real host, plus what a second
// session (the session-scope check) needs to attach again.
type remotePermSetup struct {
	t         *testing.T
	transport tuiTransport
	cwd       string
	home      string
	fixture   *tuiHostFixture
	factory   *tuiHostFactory

	channels *OperatorChannels
	client   *hostclient.Client
	host     *hostremote.Host
	model    Model
	// prov is this session's own scripted provider, captured when the adapter
	// attached, so a later session's provider cannot shadow it.
	prov *tuiScriptProvider
}

// newRemotePermSetup starts a real host over transport whose sessions run the
// script in an untrusted temp cwd with the write tool available.
func newRemotePermSetup(t *testing.T, script []tuiTurn, transport tuiTransport, mutate ...func(*hostserver.Config)) *remotePermSetup {
	t.Helper()
	cwd := t.TempDir()
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	factory := &tuiHostFactory{
		newProvider: func() *tuiScriptProvider { return &tuiScriptProvider{turns: script} },
		tools: func(dir string) []agentcore.AgentTool {
			return []agentcore.AgentTool{&agenttool.WriteTool{Root: dir}}
		},
	}
	return &remotePermSetup{
		t:         t,
		transport: transport,
		cwd:       cwd,
		home:      home,
		fixture:   startTUIHost(t, factory, cwd, home, transport == tuiHTTPTransport, mutate...),
		factory:   factory,
	}
}

// attach opens a fresh connection, builds the remote adapter over the operator
// channels and binds a TUI model, the way RunWithHost wires `pigo attach --tui`.
func (s *remotePermSetup) attach() *remotePermSetup {
	s.t.Helper()
	s.channels = NewOperatorChannels()
	s.client = s.fixture.connect(s.t, s.transport)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	h, err := hostremote.Open(ctx, hostremote.Options{
		Client:   s.client,
		Cwd:      s.cwd,
		Prompter: s.channels.Prompter(),
		Approver: s.channels.Approver(),
	})
	if err != nil {
		s.t.Fatalf("hostremote.Open (%s): %v", s.transport, err)
	}
	s.t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer ccancel()
		_ = h.Close(cctx)
	})
	s.host = h
	s.model = newRemoteTUIModel(s.t, h, s.channels)
	s.prov = s.factory.provider()
	return s
}

// reattach starts a second, entirely independent session on the same host and
// cwd, over its own connection and lease, and returns its model.
func (s *remotePermSetup) reattach() *remotePermSetup {
	s.t.Helper()
	second := &remotePermSetup{
		t:         s.t,
		transport: s.transport,
		cwd:       s.cwd,
		home:      s.home,
		fixture:   s.fixture,
		factory:   s.factory,
	}
	return second.attach()
}

// provider returns the provider of this session's host.
func (s *remotePermSetup) provider() *tuiScriptProvider {
	s.t.Helper()
	if s.prov == nil {
		s.t.Fatal("the host never built a session")
	}
	return s.prov
}

// permScriptWriteOnly is the two-turn script every single-write scenario uses: a
// write tool call, then a plain answer.
func permScriptWriteOnly(path, content string) []tuiTurn {
	return []tuiTurn{
		tuiToolTurn("w1", "write", map[string]any{"path": path, "content": content, "description": "write " + path}),
		tuiTextTurn("wrote ", path),
	}
}

// permScriptAfterDeny is the script whose answer names what happened; the deny
// path keeps the same shape so the transcript still ends with an assistant turn.
func permScriptAfterDeny(path string) []tuiTurn {
	return []tuiTurn{
		tuiToolTurn("w1", "write", map[string]any{"path": path, "content": "nope", "description": "write " + path}),
		tuiTextTurn("after the deny"),
	}
}

// ---------- the driven run ----------

// armAsk returns a channel that receives the next operator-channel message the
// model would read: the Cmd the bridge arms on Init and after every panel close.
func armAsk(m Model) <-chan tea.Msg {
	out := make(chan tea.Msg, 1)
	cmd := m.waitAsk()
	if cmd == nil {
		return out
	}
	go func() { out <- cmd() }()
	return out
}

// armPanelCmd runs the Cmd updateModel returned when the panel opened (the
// panel's settled waiter) and returns the channel that receives its message.
func armPanelCmd(cmd tea.Cmd) <-chan tea.Msg {
	out := make(chan tea.Msg, 1)
	if cmd == nil {
		return out
	}
	go func() { out <- cmd() }()
	return out
}

// driveRemotePermissionRun submits prompt and drives the model until the run
// ends (agenthost.Done) or stop reports the state the test is waiting for. Host
// frames, permission requests and the panel's settled notifications are folded
// into the model the way the Bubble Tea loop folds them.
func driveRemotePermissionRun(t *testing.T, m Model, prompt string, onAsk func(m Model, req agenthost.PermissionRequest) Model, stop func(m Model) bool) (Model, []agenthost.PermissionRequest) {
	t.Helper()
	m = submitPrompt(t, m, prompt)

	var asked []agenthost.PermissionRequest
	var seen []agenthost.Event
	askCh := armAsk(m)
	var settledCh <-chan tea.Msg
	deadline := time.After(tuiRemotePromptTimeout)
	for {
		if stop != nil && stop(m) {
			return m, asked
		}
		select {
		case ev, ok := <-m.h.Events():
			if !ok {
				t.Fatalf("host event channel closed before Done (asked: %+v)", asked)
			}
			seen = append(seen, ev)
			next, _ := updateModel(t, m, hostEventMsg{ev: ev})
			m = next
			if _, done := ev.(agenthost.Done); done {
				return m, asked
			}

		case msg := <-askCh:
			askCh = nil
			pm, ok := msg.(permissionAskedMsg)
			if !ok {
				t.Fatalf("the operator channel delivered %T, want a permission request", msg)
			}
			asked = append(asked, pm.req)
			next, cmd := updateModel(t, m, msg)
			m = next
			if m.permission == nil {
				t.Fatalf("the permission panel did not open for %+v", pm.req)
			}
			// The panel now owns the operator slot: the model armed its settled waiter
			// and the shared reader stays paused until the panel closes, exactly as in
			// production. The test runs the waiter; re-arming the shared reader is the
			// model's own job when the panel closes.
			settledCh = armPanelCmd(cmd)
			m = onAsk(m, pm.req)
			if m.permission == nil {
				// The operator's answer closed the panel, and answerPermission
				// re-armed the shared reader.
				askCh = armAsk(m)
			}

		case msg := <-settledCh:
			settledCh = nil
			if _, isSettled := msg.(permissionSettledMsg); !isSettled {
				continue
			}
			wasOpen := m.permission != nil
			next, _ := updateModel(t, m, msg)
			m = next
			if wasOpen && m.permission == nil {
				// The host side gave up and settlePermission closed the panel; it
				// re-armed the shared reader too.
				askCh = armAsk(m)
			}

		case <-deadline:
			t.Fatalf("the run did not finish within %s (asked: %+v, frames: %v)",
				tuiRemotePromptTimeout, asked, describeHostEvents(seen))
		}
	}
}

// ---------- assertions ----------

// assertPermissionPanel asserts the panel opened for req and names the tool.
func assertPermissionPanel(t *testing.T, m Model, req agenthost.PermissionRequest, toolName string) {
	t.Helper()
	if m.permission == nil {
		t.Fatalf("the permission panel is not open for %+v", req)
	}
	if req.ToolName != toolName {
		t.Fatalf("permission request tool = %q, want %q", req.ToolName, toolName)
	}
	panel := screenTextOf(m)
	for _, want := range []string{`allow tool "` + toolName + `"?`, "Allow once", "Allow for this session", "Deny"} {
		if !strings.Contains(panel, want) {
			t.Fatalf("the permission panel does not show %q:\n%s", want, panel)
		}
	}
}

// assertNotWritten asserts path does not exist.
func assertNotWritten(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("%s exists after a write that had to be refused (stat err = %v)", path, err)
	}
}

// requireFileContent asserts path holds want.
func requireFileContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the allowed write did not create %s: %v", path, err)
	}
	if string(got) != want {
		t.Fatalf("%s = %q, want %q", path, got, want)
	}
}

// requireTranscriptContains asserts the operator's transcript shows want.
func requireTranscriptContains(t *testing.T, m Model, want string) {
	t.Helper()
	if text := stripANSI(transcriptText(m.transcript)); !strings.Contains(text, want) {
		t.Fatalf("the transcript does not show %q:\n%s", want, text)
	}
}

// requireDeniedToolResult asserts the blocked call's result reached the model:
// the permission gate blocks a side-effect tool with a result the model reads,
// and the TUI renders no card for a call that never ran.
func requireDeniedToolResult(t *testing.T, prov *tuiScriptProvider, want string) {
	t.Helper()
	results := prov.toolResultTexts()
	if len(results) == 0 {
		t.Fatal("the model never received a tool result for the blocked call")
	}
	joined := strings.Join(results, "\n")
	if !strings.Contains(joined, "blocked") || !strings.Contains(joined, want) {
		t.Fatalf("blocked tool results = %q, want one naming %q", joined, want)
	}
}

// requireNoDenial asserts the blocked text never reached the model, so an
// allowed run really ran the tool.
func requireNoDenial(t *testing.T, prov *tuiScriptProvider) {
	t.Helper()
	for _, text := range prov.toolResultTexts() {
		if strings.Contains(text, "blocked") {
			t.Fatalf("an allowed run still produced a blocked tool result: %q", text)
		}
	}
}

// requireNoPersistentTrust asserts the trust store under this test's PIGO_HOME
// holds no decision for cwd: an "always" answer is session-scoped and must never
// be written to trust.json.
func requireNoPersistentTrust(t *testing.T, cwd string) {
	t.Helper()
	mgr, err := trust.NewManager(trust.DefaultPath())
	if err != nil {
		t.Fatalf("trust.NewManager: %v", err)
	}
	if dec, ok := mgr.DecisionFor(cwd); ok {
		t.Fatalf("the trust store holds a persisted decision %v for %s; an always grant must stay session-scoped", dec, cwd)
	}
	if mgr.IsTrusted(cwd) {
		t.Fatalf("the trust store reports %s as trusted after an always grant", cwd)
	}
}

// waitForProviderCalls waits until the session's provider has been called n
// times, which is the host-side proof that the run moved past the blocked tool.
func waitForProviderCalls(t *testing.T, prov *tuiScriptProvider, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for prov.requestCount() < n {
		if time.Now().After(deadline) {
			t.Fatalf("the host's run did not continue past the blocked tool: %d provider calls, want %d",
				prov.requestCount(), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
