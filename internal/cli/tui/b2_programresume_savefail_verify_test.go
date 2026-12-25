package tui

// This file implements an independent B2 verification test for the "save
// failure" leg of spec-acp-osc §7 B2 item 5. The implementation's tests model a
// session that has not persisted by handing programResume a host whose hint is
// empty; this test drives the real path instead: a real agenthost over a real
// session store whose first persist fails (the store wrapper below is the only
// injection point — production code has no hooks for it). The failed save must
// leave the host without a resume hint, so View().ProgramResume stays nil (the
// renderer clears whatever an earlier session left behind) even though the turn
// itself succeeded; once a later save succeeds the record appears and names the
// live session id, which is now a file on disk.
//
// Hermetic: PIGO_HOME and the session store live in temp dirs, the provider is
// an in-process script (tuiScriptProvider), there is no terminal, no network and
// no OSC7577_TOKEN read.

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/session"
)

// errB2InjectedSaveFailure is the error the failing store returns while fail is
// set.
var errB2InjectedSaveFailure = errors.New("boom: b2 injected save failure")

// b2FailingStore is a real session store with a switchable write failure. Only
// the two write paths the host persists through fail; every read still reaches
// the real store, so ResumeHint's os.Stat sees the truth.
type b2FailingStore struct {
	*session.Store
	fail atomic.Bool
}

func (s *b2FailingStore) AppendBranch(header session.SessionHeader, parentLeafID string, msgs agentcore.MessageList) (string, error) {
	if s.fail.Load() {
		return "", errB2InjectedSaveFailure
	}
	return s.Store.AppendBranch(header, parentLeafID, msgs)
}

func (s *b2FailingStore) Save(header session.SessionHeader, msgs agentcore.MessageList) error {
	if s.fail.Load() {
		return errB2InjectedSaveFailure
	}
	return s.Store.Save(header, msgs)
}

// b2SubmitTurn types prompt into the model's composer and submits it the way the
// operator's Enter does.
func b2SubmitTurn(t *testing.T, m Model, prompt string) Model {
	t.Helper()
	m.input.SetValue(prompt)
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.running {
		t.Fatalf("submit %q did not start a run (transcript:\n%s)", prompt, transcriptText(m.transcript))
	}
	return m
}

// b2PumpRun folds host frames into the model until the run's Done frame and
// returns it, so the caller can assert what the run reported about the save.
func b2PumpRun(t *testing.T, m Model) (Model, agenthost.Done) {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		select {
		case ev, ok := <-m.h.Events():
			if !ok {
				t.Fatal("host event channel closed before Done")
			}
			next, _ := updateModel(t, m, hostEventMsg{ev: ev})
			m = next
			if d, done := ev.(agenthost.Done); done {
				return m, d
			}
		case <-deadline:
			t.Fatal("the run did not finish within 15s")
		}
	}
}

// TestB2ProgramResumeSaveFailureKeepsRecordNil proves the save-failure half of
// the "no resume hint" condition (spec-acp-osc §7 B2 item 5): a turn whose
// persist fails produces a SaveWarning and no session file, so the host has no
// resume hint and the OSC 7577 record stays nil; the next successful persist
// flips the record on with the live id.
func TestB2ProgramResumeSaveFailureKeepsRecordNil(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	store := &b2FailingStore{Store: newTestStore(t)}
	store.fail.Store(true)

	prov := &tuiScriptProvider{turns: []tuiTurn{
		{chunks: []string{"first answer"}},
		{chunks: []string{"second answer"}},
	}}
	cwd := t.TempDir()
	h, err := agenthost.New(agenthost.Spec{
		Model:             tuiRemoteModel,
		ProviderName:      tuiRemoteProviderName,
		Provider:          prov,
		SessionStore:      store,
		Cwd:               cwd,
		NoPromptTemplates: true,
	}, nil)
	if err != nil {
		t.Fatalf("agenthost.New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = h.Close(ctx)
	})

	exe := filepath.Join(t.TempDir(), "bin", "pigo")
	m := NewModel(Options{ResumeExecutable: exe, ResumeArgs: []string{"--model", "m1"}}, h, nil, nil)
	stripBanner(&m)
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
	if !filepath.IsAbs(m.cwd) {
		t.Fatalf("model cwd %q is not absolute; the Dir assertion below would be vacuous", m.cwd)
	}

	// Nothing has run yet: no hint, no record.
	if h.ResumeHint() != "" {
		t.Fatalf("a fresh host has ResumeHint %q, want empty", h.ResumeHint())
	}
	if pr := m.View().ProgramResume; pr != nil {
		t.Fatalf("before any run: View().ProgramResume = %+v, want nil", pr)
	}

	// First turn: the persist fails. The run still ends normally (the save is a
	// warning, not an error), so the only thing that keeps the record off is the
	// missing hint.
	m = b2SubmitTurn(t, m, "first question")
	m, done := b2PumpRun(t, m)
	if done.Err != nil {
		t.Fatalf("Done.Err = %v, want nil: the answer was produced", done.Err)
	}
	if done.SaveWarning == nil {
		t.Fatal("Done.SaveWarning = nil although the injected persist failed; the store was never asked to save")
	}
	if h.ResumeHint() != "" {
		t.Fatalf("after a failed save ResumeHint = %q, want empty", h.ResumeHint())
	}
	if id := m.snapshot().Session.ID; id == "" || store.Exists(id) {
		t.Fatalf("after a failed save: session id %q, exists=%v; want an id with no file on disk", id, store.Exists(id))
	}
	if pr := m.View().ProgramResume; pr != nil {
		t.Errorf("after a failed save: View().ProgramResume = %+v, want nil (nothing to resume)", pr)
	}

	// Second turn: the store recovers, the whole session persists and the record
	// turns on, naming the live id and the resolved launch options.
	store.fail.Store(false)
	m = b2SubmitTurn(t, m, "second question")
	m, done = b2PumpRun(t, m)
	if done.Err != nil {
		t.Fatalf("second Done.Err = %v, want nil", done.Err)
	}
	if done.SaveWarning != nil {
		t.Fatalf("second Done.SaveWarning = %v, want nil", done.SaveWarning)
	}
	if h.ResumeHint() == "" {
		t.Fatal("after a successful persist ResumeHint is empty, want the session file")
	}
	id := m.snapshot().Session.ID
	if id == "" || !store.Exists(id) {
		t.Fatalf("live session id %q is not on disk after a successful persist", id)
	}
	pr := m.View().ProgramResume
	if pr == nil {
		t.Fatal("after a successful persist View().ProgramResume = nil, want the record")
	}
	want := []string{exe, "--model", "m1", "--resume", id}
	if !slices.Equal(pr.Args, want) {
		t.Errorf("Args = %q, want %q", pr.Args, want)
	}
	if pr.Dir != m.cwd {
		t.Errorf("Dir = %q, want the absolute cwd %q", pr.Dir, m.cwd)
	}
}
