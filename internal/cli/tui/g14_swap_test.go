package tui

// Tests for G14's UI half (spec-tui-host-split §9): the session-swap path.
//
// A switch is not a re-render. The host loads (or creates) the session and hands
// back its SessionView, and the model has to rebuild the whole screen from it —
// transcript replayed, tool cards rebuilt, recall list reseeded, previous
// session's rows dropped — because a screen that kept any part of the outgoing
// conversation would look like the switch had half happened. A save failure of
// the session being left is a warning beside the switch, never a reason to stay.

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/session"
)

// TestG14_SwapSession walks the three attach paths a session can be entered by —
// a launch resume, /new, and /resume — and asserts each one rebuilds the screen
// from the host's view: the transcript replays the conversation being entered,
// the recall list follows it, the outgoing session's cards are gone, and a
// save failure is reported without blocking the switch.
func TestG14_SwapSession(t *testing.T) {
	store := newTestStore(t)
	base := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)

	// Session A: one prompt, one tool call and its result — the shape a replay
	// has to rebuild as a card.
	aID := "20260710-120000-000011"
	header := session.SessionHeader{
		ID:        aID,
		CreatedAt: base,
		UpdatedAt: base,
		Model:     "test-model",
		Provider:  "test-provider",
	}
	msgsA := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("inspect main.go")}},
		agentcore.AssistantMessage{
			RoleField:  agentcore.RoleAssistant,
			Content:    agentcore.ContentList{agentcore.NewTextContent("Reading it."), agentcore.NewToolCallContent("call-1", "read", []byte(`{"path":"main.go"}`))},
			StopReason: agentcore.StopReasonToolUse,
		},
		agentcore.ToolResultMessage{
			RoleField:  agentcore.RoleToolResult,
			ToolCallID: "call-1",
			ToolName:   "read",
			Content:    agentcore.ContentList{agentcore.NewTextContent("package main")},
		},
	}
	if err := store.Save(header, msgsA); err != nil {
		t.Fatalf("Save A: %v", err)
	}
	bID := "20260710-150000-000012"
	saveResumeSession(t, store, bID, base.Add(3*time.Hour), "second question", "second answer")

	// 1. A launch resume (Spec.ResumeID) replays before the first prompt: the
	// first screen already shows the conversation and ↑ already recalls its
	// prompts.
	m := resumeTestModel(t, store, aID)
	content := stripANSI(m.View().Content)
	for _, want := range []string{"inspect main.go", "Reading it.", "read(main.go)", "package main"} {
		if !strings.Contains(content, want) {
			t.Fatalf("resumed first screen is missing %q:\n%s", want, content)
		}
	}
	if len(m.toolCards) == 0 {
		t.Fatal("resumed first screen rebuilt no tool cards")
	}
	if len(m.history) != 1 || m.history[0] != "inspect main.go" {
		t.Fatalf("recall list after resume = %q, want [inspect main.go]", m.history)
	}

	// 2. /new drops the conversation: nothing of the session being left survives
	// in the transcript, the cards, or the recall list.
	next, _ := m.runSlash("/new")
	m = next.(Model)
	newID := m.snapshot().Session.ID
	if newID == "" || newID == aID {
		t.Fatalf("session after /new = %q, want a fresh id", newID)
	}
	content = stripANSI(m.View().Content)
	if strings.Contains(content, "inspect main.go") || strings.Contains(content, "package main") {
		t.Fatalf("/new left the previous conversation on screen:\n%s", content)
	}
	if len(m.toolCards) != 0 {
		t.Errorf("/new kept %d tool cards from the previous session", len(m.toolCards))
	}
	if len(m.history) != 0 {
		t.Errorf("/new kept the previous recall list: %q", m.history)
	}
	if !strings.Contains(content, "new session "+newID) {
		t.Errorf("the switch was not reported:\n%s", content)
	}

	// 3. /resume <id> enters another conversation, replay included: its prompts
	// replace the recall list and its tool card is rebuilt.
	next, _ = m.runSlash("/resume " + aID)
	m = next.(Model)
	if got := m.snapshot().Session.ID; got != aID {
		t.Fatalf("session after /resume = %q, want %q", got, aID)
	}
	content = stripANSI(m.View().Content)
	for _, want := range []string{"inspect main.go", "read(main.go)", "package main"} {
		if !strings.Contains(content, want) {
			t.Fatalf("after /resume the replay is missing %q:\n%s", want, content)
		}
	}
	if len(m.toolCards) == 0 {
		t.Error("after /resume no tool card was rebuilt")
	}
	if len(m.history) != 1 || m.history[0] != "inspect main.go" {
		t.Fatalf("recall list after /resume = %q, want [inspect main.go]", m.history)
	}
	// ↑ still works from the reseeded list, not just the slice: the restore is
	// usable, not merely stored.
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyUp})
	if got := m.input.Value(); got != "inspect main.go" {
		t.Errorf("↑ after /resume recalled %q, want the entered conversation's prompt", got)
	}
}

// TestG14_SaveFailureStillSwitches covers the warning path: the outgoing session
// failed to save, and that is reported beside the switch — the operator lands in
// the session they asked for either way.
func TestG14_SaveFailureStillSwitches(t *testing.T) {
	m := apply(t, NewModel(Options{}, nil, nil, nil), tea.WindowSizeMsg{Width: 90, Height: 24})
	host := &fakeHost{
		newRes: agenthost.SessionResult{
			View:            agenthost.SessionView{Snapshot: agenthost.Snapshot{Session: agenthost.SessionInfo{ID: "fresh-id"}}},
			PreviousSaveErr: errSave("disk full"),
		},
	}
	m.h = host

	next, _ := m.runSlash("/new")
	m = next.(Model)
	content := stripANSI(m.View().Content)
	if !strings.Contains(content, "Session save failed:") || !strings.Contains(content, "disk full") {
		t.Fatalf("the failed save of the outgoing session was not reported:\n%s", content)
	}
	if !strings.Contains(content, "new session fresh-id") {
		t.Fatalf("the switch did not happen:\n%s", content)
	}
	if len(host.submitted) != 0 {
		t.Errorf("a save failure must not turn into a run: %+v", host.submitted)
	}
}

// errSave is a tiny error type so the test can build a save failure without
// importing errors for one literal.
type errSave string

func (e errSave) Error() string { return string(e) }
