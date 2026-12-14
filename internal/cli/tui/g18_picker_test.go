package tui

// TestG18_Picker covers G18's P4 half (spec-tui-host-split §8 P4, §9): the model
// picker goes through the host at both ends.
//
// The open end reads Host.ListModels; the submit end calls Host.SetModel once and
// renders what it answered. A fake host is the point here — the assertion is on
// the *call* (exactly one SetModel, with the id of the row the operator picked)
// and on the two things the picker renders from the result, neither of which a
// real host could prove: a picker that dispatched twice, or that ignored
// SetResult.Text and painted a locally invented line, would look identical
// against a real host.
//
// ListModels' Provider/Label filling and SetModel's fetched-id decision are
// exercised here too: the catalog is scripted with a fetched choice, and the
// answer the picker shows is the host's own words about that id.

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agenthost"
)

// pickerFakeHost is a Host whose whole catalog and switch outcome are scripted.
// SetModel records every call and republishes the snapshot it returned, which is
// what a real host does — so a picker that skipped the returned snapshot would
// leave the status bar on the old model.
type pickerFakeHost struct {
	agenthost.Host

	snapshot agenthost.Snapshot
	models   []agenthost.ModelChoice

	setCalls  []string
	setResult agenthost.SetResult
	setErr    error
}

func (f *pickerFakeHost) Snapshot() agenthost.Snapshot { return f.snapshot }

// Commands answers the catalog question NewModel asks. The picker never reads it,
// so an empty list is the honest answer (and keeps the other Host methods on the
// nil embedded interface, where a reach the test did not script shows up).
func (f *pickerFakeHost) Commands() []agenthost.CommandInfo { return nil }

func (f *pickerFakeHost) ListModels(context.Context) ([]agenthost.ModelChoice, error) {
	return f.models, nil
}

func (f *pickerFakeHost) SetModel(_ context.Context, id string) (agenthost.SetResult, error) {
	f.setCalls = append(f.setCalls, id)
	if f.setErr != nil {
		return agenthost.SetResult{}, f.setErr
	}
	f.snapshot = f.setResult.Snapshot
	return f.setResult, nil
}

// TestG18_Picker drives the picker against a fake host: it must offer the host's
// catalog (with the provider and label the host filled in), call SetModel once
// with the highlighted id, and render the answer it got back.
func TestG18_Picker(t *testing.T) {
	// A fetched id leads the catalog, exactly as Host.ListModels returns it:
	// Provider and Label are filled by the host, so the picker row can show both.
	const (
		fetchedID = "p4-fetched-b"
		plainID   = "gpt-4o"
		currentID = "p4-local"
		nextID    = "p4-fetched-b"
	)
	fake := &pickerFakeHost{
		snapshot: agenthost.Snapshot{
			Operation:      agenthost.OpIdle,
			InputQueueable: true,
			Model:          agenthost.ModelInfo{ID: currentID, Provider: "p4-gw"},
		},
		models: []agenthost.ModelChoice{
			{Provider: "p4-gw", ID: currentID, Label: currentID},
			{Provider: "p4-gw", ID: fetchedID, Label: fetchedID + "  (fetched)"},
			{Provider: "openai", ID: plainID, Label: "GPT-4o"},
		},
		setResult: agenthost.SetResult{
			Snapshot: agenthost.Snapshot{
				Operation:      agenthost.OpIdle,
				InputQueueable: true,
				Model:          agenthost.ModelInfo{ID: nextID, Provider: "p4-gw"},
				Pending:        &agenthost.ModelInfo{ID: nextID, Provider: "p4-gw"},
			},
			Text: "model switched to " + nextID + " (provider: p4-gw, from fetched catalog)",
		},
	}

	m := NewModel(Options{}, fake, nil, nil)
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})

	// The open end: a bare /model asks the host for the catalog.
	next, _ := m.runSlash("/model")
	m = next.(Model)
	if !m.modelPicker.active {
		t.Fatalf("bare /model did not open the picker; transcript:\n%s", stripANSI(m.View().Content))
	}
	if got := len(m.modelPicker.all); got != 3 {
		t.Fatalf("picker holds %d rows, want the host's 3 choices", got)
	}
	// Every row carries the host's provider and label: a picker that dropped them
	// would show a bare id and no gateway.
	for _, c := range m.modelPicker.all {
		if c.Provider == "" || c.Label == "" {
			t.Errorf("row %q lost its provider/label: %+v", c.ID, c)
		}
	}
	content := stripANSI(m.View().Content)
	if !strings.Contains(content, fetchedID+"  (fetched)") {
		t.Errorf("the fetched row's label is not rendered:\n%s", content)
	}
	if !strings.Contains(content, "p4-gw") {
		t.Errorf("the row's provider is not rendered:\n%s", content)
	}
	if !strings.Contains(content, "(current)") {
		t.Errorf("the current model is not tagged:\n%s", content)
	}

	// Narrow to the fetched row and select it: Enter switches and closes.
	m = typeInto(t, m, "fetched").(Model)
	if len(m.modelPicker.filtered) != 1 {
		t.Fatalf("filtering for the fetched id left %d rows, want 1", len(m.modelPicker.filtered))
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.modelPicker.active {
		t.Error("Enter should close the picker")
	}
	if len(fake.setCalls) != 1 {
		t.Fatalf("SetModel was called %d times (%v), want exactly once", len(fake.setCalls), fake.setCalls)
	}
	if got := fake.setCalls[0]; got != nextID {
		t.Errorf("SetModel(%q), want the highlighted row's id %q", got, nextID)
	}

	// The SetResult.Text the host answered with is what the operator reads.
	content = stripANSI(m.View().Content)
	if !strings.Contains(content, fake.setResult.Text) {
		t.Errorf("the host's SetResult.Text is not rendered:\n%s", content)
	}
	if !strings.Contains(content, "from fetched catalog") {
		t.Errorf("the switch outcome lost the fetched-id note:\n%s", content)
	}

	// …and the SetResult.Snapshot it published is what the status bar shows: the
	// picked id, not the one the session was on.
	if m.statusBar.model != nextID {
		t.Errorf("status bar model = %q, want the snapshot's %q", m.statusBar.model, nextID)
	}
	if got := m.displayModel().ID; got != nextID {
		t.Errorf("displayed model = %q, want %q", got, nextID)
	}

	// A picker that is cancelled calls nothing.
	fake.setCalls = nil
	next, _ = m.runSlash("/model")
	m = next.(Model)
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEscape})
	if len(fake.setCalls) != 0 {
		t.Errorf("Esc called SetModel %d times (%v), want none", len(fake.setCalls), fake.setCalls)
	}
	if m.modelPicker.active {
		t.Error("Esc should close the picker")
	}
}
