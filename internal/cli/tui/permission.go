// This file implements the TUI's local permission confirmation panel and its
// Approver (spec-host-standard-interface §3.3 item 3, §8 P2, TC-PERM-018):
// when a side-effect tool call needs approval in an untrusted directory, the
// host's permission gate calls channelApprover, which hands the request to the
// Bubble Tea loop over a long-lived permission channel. The operator answers
// allow once, allow for this session, or deny; the decision goes back on the
// reply channel and the blocked tool resumes.
//
// The panel is deliberately fail-closed: the default highlight is Deny, Esc and
// Ctrl+C deny the request (they do not quit the program or cancel the run), and
// a request whose context expires is dismissed without allowing it.
package tui

import (
	"context"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agenthost"
)

// permissionChanCap is the buffer of the long-lived permission channel. It holds
// a burst of concurrent tool calls (a parallel batch) without blocking the run
// goroutine; the channel is never closed, because the front-end owns it for the
// process's lifetime. It mirrors askChanCap.
const permissionChanCap = 4

// permissionChoice is one of the three answers the operator can give.
type permissionChoice int

const (
	permissionDeny permissionChoice = iota
	permissionAllowOnce
	permissionAllowSession
)

// permissionMenu is the fixed order the options are shown in. Deny is last so
// the highlight starts there (fail-closed): pressing Enter without moving must
// never widen what a tool may do.
func permissionMenu() []permissionChoice {
	return []permissionChoice{permissionAllowOnce, permissionAllowSession, permissionDeny}
}

// permissionLabel renders one option for the panel.
func permissionLabel(c permissionChoice) string {
	switch c {
	case permissionAllowOnce:
		return "Allow once"
	case permissionAllowSession:
		return "Allow for this session"
	default:
		return "Deny"
	}
}

// channelApprover adapts the shared permission channel to the host's Approver
// contract. It sends the request to the UI as an agenthost.PermissionMsg and
// waits for a decision or the request context's end.
type channelApprover struct {
	ch chan<- agenthost.PermissionMsg
}

// channelApprover must satisfy the host's Approver contract: the host keeps it
// for the session's lifetime, so a signature drift has to fail the build.
var _ agenthost.Approver = channelApprover{}

// ApproveTool delivers the request to the UI and blocks until the operator
// answers or the request context ends. The reply channel is buffered with
// capacity 1 so an answer to an already expired request never blocks the UI.
// settled is closed when this call returns, which lets the UI dismiss a panel
// whose request is no longer live (timeout, cancellation, run ended).
func (a channelApprover) ApproveTool(ctx context.Context, req agenthost.PermissionRequest) (agenthost.PermissionDecision, error) {
	reply := make(chan agenthost.PermissionDecision, 1)
	settled := make(chan struct{})
	defer close(settled)
	select {
	case a.ch <- agenthost.PermissionMsg{Req: req, Reply: reply, Settled: settled}:
	case <-ctx.Done():
		return agenthost.PermissionDecision{}, ctx.Err()
	}
	select {
	case dec := <-reply:
		return dec, nil
	case <-ctx.Done():
		return agenthost.PermissionDecision{}, ctx.Err()
	}
}

// permissionAskedMsg carries one permission request from the channelApprover to
// the UI goroutine. The tool call is blocked on the run goroutine until the
// operator answers (or the request expires).
type permissionAskedMsg struct {
	req     agenthost.PermissionRequest
	reply   chan<- agenthost.PermissionDecision
	settled <-chan struct{}
}

// permissionSettledMsg reports that the host side of a request returned without
// (or after) an answer — it timed out, was cancelled, or the run ended. The
// panel closes if it is still showing that request.
type permissionSettledMsg struct {
	settled <-chan struct{}
}

// permissionPrompt is the pending permission request shown above the composer.
// cursor indexes permissionMenu(); reply is the channel the decision goes back
// on, and settled closes when the host side gives up on the request.
type permissionPrompt struct {
	req     agenthost.PermissionRequest
	cursor  int
	reply   chan<- agenthost.PermissionDecision
	settled <-chan struct{}
}

// newPermissionPrompt builds the panel for a request, starting the highlight on
// Deny (the last menu entry) so an accidental Enter cannot allow the call.
func newPermissionPrompt(req agenthost.PermissionRequest, reply chan<- agenthost.PermissionDecision, settled <-chan struct{}) *permissionPrompt {
	return &permissionPrompt{
		req:     req,
		cursor:  len(permissionMenu()) - 1,
		reply:   reply,
		settled: settled,
	}
}

// selected returns the currently highlighted choice.
func (p *permissionPrompt) selected() permissionChoice {
	menu := permissionMenu()
	if p.cursor < 0 || p.cursor >= len(menu) {
		return permissionDeny
	}
	return menu[p.cursor]
}

// move shifts the highlight, wrapping at the ends.
func (p *permissionPrompt) move(delta int) {
	n := len(permissionMenu())
	p.cursor = ((p.cursor+delta)%n + n) % n
}

// view renders the panel. It stays compact so it never pushes the transcript to
// zero rows: a header, the one-line preview and cwd, the three options and the
// key hint.
func (p *permissionPrompt) view(theme Theme, width, height int) string {
	if p == nil {
		return ""
	}
	if width <= 0 {
		width = 1
	}
	lines := make([]string, 0, 6)
	lines = append(lines, theme.Warn.Render(TruncateToWidth(fmt.Sprintf("⚠ allow tool %q?", p.req.ToolName), width)))
	if preview := strings.TrimSpace(p.req.InputPreview); preview != "" {
		lines = append(lines, theme.User.Render(TruncateToWidth("  "+preview, width)))
	}
	if p.req.Cwd != "" {
		lines = append(lines, theme.System.Render(TruncateToWidth("  cwd: "+p.req.Cwd, width)))
	}
	menu := permissionMenu()
	for i, c := range menu {
		prefix := "  "
		if i == p.cursor {
			prefix = "› "
		}
		row := TruncateToWidth(fmt.Sprintf("%s%d) %s", prefix, i+1, permissionLabel(c)), width)
		if i == p.cursor {
			lines = append(lines, theme.Accent.Render(row))
		} else {
			lines = append(lines, theme.System.Render(row))
		}
	}
	lines = append(lines, theme.System.Render(TruncateToWidth(
		"↑/↓ move · Enter confirm · y allow · a always · n/Esc deny", width)))
	return strings.Join(lines, "\n")
}

// rows reports how many terminal rows the panel occupies, so relayout reserves
// exactly that space above the composer.
func (p *permissionPrompt) rows(theme Theme, width, height int) int {
	if p == nil {
		return 0
	}
	return strings.Count(p.view(theme, width, height), "\n") + 1
}

// waitPermissionSettled returns a Cmd that reports when the host side of a
// request has given up, so a timed-out prompt can be dismissed. A nil channel
// (a front-end that did not set Settled) yields nil.
func waitPermissionSettled(settled <-chan struct{}) tea.Cmd {
	if settled == nil {
		return nil
	}
	return func() tea.Msg {
		<-settled
		return permissionSettledMsg{settled: settled}
	}
}

// handlePermissionKey routes keys while a permission panel is up. The mapping is
// small on purpose: the direct keys (y/a/n) answer in one keystroke, arrows move
// the highlight and Enter confirms it, and Esc / Ctrl+C deny rather than quitting
// the program or cancelling the run. A digit 1-3 answers with that option.
func (m Model) handlePermissionKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.permission == nil {
		return m, nil
	}
	switch msg.String() {
	case "y":
		return m.answerPermission(permissionAllowOnce)
	case "a":
		return m.answerPermission(permissionAllowSession)
	case "n", "esc", "ctrl+c":
		return m.answerPermission(permissionDeny)
	case "up", "k":
		m.permission.move(-1)
		return m, nil
	case "down", "j":
		m.permission.move(1)
		return m, nil
	case "enter":
		return m.answerPermission(m.permission.selected())
	}
	if idx, ok := digitIndex(msg.String(), len(permissionMenu())); ok {
		m.permission.cursor = idx
		return m.answerPermission(permissionMenu()[idx])
	}
	// Every other key is swallowed: the panel owns the keyboard, and a stray
	// character must never edit the composer or fall through to a quit branch.
	return m, nil
}

// answerPermission closes the panel and sends the chosen decision to the blocked
// tool call. The reply send is non-blocking because the host side may already
// have given up (timeout, cancellation); the UI goroutine must never wait on it.
func (m Model) answerPermission(choice permissionChoice) (tea.Model, tea.Cmd) {
	if m.permission == nil {
		return m, nil
	}
	row := m.permission
	m.permission = nil
	m.spinner.unpin()
	dec := permissionDecisionFor(choice)
	select {
	case row.reply <- dec:
	default:
	}
	m.relayout()
	// The panel slot is free again; re-arm the shared reader so a permission
	// request (or question batch) that was queued while this one was up is
	// delivered.
	if next := m.waitAsk(); next != nil {
		return m, next
	}
	return m, nil
}

// permissionDecisionFor maps a menu choice to the host's decision value.
func permissionDecisionFor(c permissionChoice) agenthost.PermissionDecision {
	switch c {
	case permissionAllowOnce:
		return agenthost.PermissionDecision{Allow: true}
	case permissionAllowSession:
		return agenthost.PermissionDecision{Allow: true, Always: true}
	default:
		return agenthost.PermissionDecision{}
	}
}

// withPermissionChannel binds the long-lived permission channel Run created.
// It is the session-less constructor path's counterpart to the ask channel, so
// tests can drive the panel through the exact bridge Run installs.
func (m Model) withPermissionChannel(ch <-chan agenthost.PermissionMsg) Model {
	m.permCh = ch
	return m
}

// settlePermission closes the panel if it is still showing the request whose
// host side has returned. No reply is sent: the Approver already gave up.
func (m Model) settlePermission(msg permissionSettledMsg) (tea.Model, tea.Cmd) {
	if m.permission == nil || m.permission.settled != msg.settled {
		return m, nil
	}
	m.permission = nil
	m.spinner.unpin()
	m.relayout()
	if next := m.waitAsk(); next != nil {
		return m, next
	}
	return m, nil
}
