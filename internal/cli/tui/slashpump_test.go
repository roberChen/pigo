package tui

// This file implements the test pump for slash commands that finish off the
// tea loop: the fallback path (runSlashFallback), the textual MCP switch and
// the drawer's row activation all return a tea.Cmd whose outcome arrives as
// slashDoneMsg or mcpToggleDoneMsg. A test that drives runSlash or Update
// directly must deliver that message before it can inspect the transcript.

import (
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

// pumpSlash evaluates cmd, expanding any tea.BatchMsg recursively, and applies
// the first resulting message to m. Timer branches (the spinner tick, which
// sleeps spinnerInterval) are skipped so the helper never stalls; a command
// that produces no message within the deadline fails the test.
func pumpSlash(t testing.TB, m Model, cmd tea.Cmd) Model {
	t.Helper()
	if cmd == nil {
		return m
	}
	msgs := make(chan tea.Msg, 16)
	var run func(tea.Cmd)
	run = func(c tea.Cmd) {
		if c == nil {
			return
		}
		go func() {
			if msg := c(); msg != nil {
				msgs <- msg
			}
		}()
	}
	run(cmd)
	deadline := time.After(2 * time.Second)
	for {
		select {
		case msg := <-msgs:
			if batch, ok := msg.(tea.BatchMsg); ok {
				for _, c := range batch {
					run(c)
				}
				continue
			}
			if _, isTick := msg.(spinnerTickMsg); isTick {
				continue
			}
			if _, isQuit := msg.(tea.QuitMsg); isQuit {
				t.Fatalf("a slash command unexpectedly quit the program")
			}
			next, _ := m.Update(msg)
			return next.(Model)
		case <-deadline:
			t.Fatalf("slash command produced no message within 2s")
		}
	}
}

// runSlashNow runs one slash line and drains its asynchronous outcome into the
// model, so callers can assert on the transcript and status state the way they
// do for the synchronous built-in handlers.
func runSlashNow(t testing.TB, m Model, line string) Model {
	t.Helper()
	next, cmd := m.runSlash(line)
	return pumpSlash(t, next.(Model), cmd)
}
