package tui

// Tests for the observer gate on the paths readonly_test.go does not walk: a
// host-backed slash command that reaches Host.Invoke, a hybrid command whose
// prompt would start a run, the maintenance commands (/compact, /rebuild,
// /reload) and the session switches (/new, /resume) the host refuses, the
// /model picker, and the role following a session switch. The invariant under
// test is the one readonly.go states: the front-end never fakes a write, never
// echoes a turn the host would refuse, and whatever the host does refuse is
// reported without wedging the composer (spec-host-standard-interface §5.4,
// TC-TUI-015).

import (
	"context"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

// refusingHost is a fakeHost that reports the observer role and can refuse a
// model switch with a real wire error, the way the remote adapter does.
type refusingHost struct {
	*fakeHost
	readOnly    bool
	setModelErr error
}

func (r *refusingHost) ReadOnly() bool { return r.readOnly }

func (r *refusingHost) SetModel(ctx context.Context, id string) (agenthost.SetResult, error) {
	r.fakeHost.setModel = append(r.fakeHost.setModel, id)
	if r.setModelErr != nil {
		return agenthost.SetResult{}, r.setModelErr
	}
	return r.fakeHost.SetModel(ctx, id)
}

// observerForbidden is the refusal the host sends an observer for any write
// (§4.3, §5.4).
func observerForbidden(what string) error {
	return hostapi.NewError(hostapi.ErrCodeForbidden, what)
}

// newRefusingHarness builds a model over a role-reporting host with the
// read-only notice visible.
func newRefusingHarness(t *testing.T, host *refusingHost) *testHarness {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	m := NewModel(Options{}, host, nil, nil)
	h := newTestHarnessForModel(t, m)
	h.resize(100, 30)
	return h
}

// TestObserverHostBackedCommandRefusalIsRendered pins the Invoke path: a slash
// line that is neither local nor a prompt goes to the host even in a watch-only
// session — the host is the authority — and its refusal is shown to the
// operator instead of being swallowed or faked. A query the host answers still
// renders, because observing is what an observer may do.
func TestObserverHostBackedCommandRefusalIsRendered(t *testing.T) {
	refusal := observerForbidden("an observer token cannot run this command")
	host := &refusingHost{fakeHost: &fakeHost{invokeErr: refusal}, readOnly: true}
	h := newRefusingHarness(t, host)

	got := typeCommand(t, h.m, "/provider status")
	if len(host.invoked) != 1 || host.invoked[0] != "/provider status" {
		t.Fatalf("invoked = %v, want the host to see the slash line once", host.invoked)
	}
	if len(host.submitted) != 0 {
		t.Fatalf("a refused slash command started a run: %+v", host.submitted)
	}
	text := transcriptText(got.transcript)
	if !strings.Contains(text, refusal.Error()) {
		t.Errorf("the host's refusal is not in the transcript:\n%s", text)
	}
	if !strings.Contains(text, readOnlyNotice) {
		t.Errorf("the read-only notice vanished after a refused command:\n%s", text)
	}
	if !strings.Contains(text, "/provider status") {
		t.Errorf("the invocation was not echoed:\n%s", text)
	}

	// An invocation the host answers renders its text — an observer may still
	// query whatever the host lets it.
	query := &refusingHost{fakeHost: &fakeHost{invokeOut: agenthost.Outcome{Text: "providers: none"}}, readOnly: true}
	q := newRefusingHarness(t, query)
	got = typeCommand(t, q.m, "/provider list")
	if !strings.Contains(transcriptText(got.transcript), "providers: none") {
		t.Errorf("an answered invocation did not render:\n%s", transcriptText(got.transcript))
	}
}

// TestObserverHybridCommandPromptIsGatedLocally pins the second half of the
// Invoke path: a hybrid command's outcome may carry a Prompt, and startPrompt
// is the funnel the observer gate owns. The note the host sent still shows, but
// the expanded prompt never reaches Submit and no user turn is echoed.
func TestObserverHybridCommandPromptIsGatedLocally(t *testing.T) {
	host := &refusingHost{
		fakeHost: &fakeHost{invokeOut: agenthost.Outcome{Text: "template expanded", Prompt: "do the thing"}},
		readOnly: true,
	}
	h := newRefusingHarness(t, host)

	got := runSlashNow(t, h.m, "/template run")
	if len(host.submitted) != 0 {
		t.Fatalf("observer hybrid command reached Submit: %+v", host.submitted)
	}
	text := transcriptText(got.transcript)
	if !strings.Contains(text, "template expanded") {
		t.Errorf("the host's note was dropped:\n%s", text)
	}
	if !strings.Contains(text, readOnlyRefusal) {
		t.Errorf("the expanded prompt was not refused locally:\n%s", text)
	}
	// The refused prompt must not have been echoed as a user turn.
	for _, b := range got.transcript.blocks {
		if b.role == roleUser && strings.Contains(b.text, "do the thing") {
			t.Fatalf("the observer's transcript echoed the expanded prompt as a user turn: %q", b.text)
		}
	}
}

// TestObserverMaintenanceRefusalKeepsTheSessionUsable pins the three
// maintenance commands that run off the tea loop: an observer's /compact,
// /rebuild and /reload are refused by the host, the failure is reported with
// the command's own wording, the spinner stops (the model is not stuck in a
// "running" state) and Esc still leaves — even when a refused /compact leaves
// the sticky retry gate up, an observer cannot retry and must not be trapped.
func TestObserverMaintenanceRefusalKeepsTheSessionUsable(t *testing.T) {
	cases := []struct {
		name     string
		line     string
		setup    func(*refusingHost)
		wantText []string
	}{
		{
			name:     "/compact",
			line:     "/compact",
			setup:    func(h *refusingHost) { h.compactErr = observerForbidden("an observer token cannot compact") },
			wantText: []string{"compaction failed (attempt 1):", "an observer token cannot compact"},
		},
		{
			name:     "/rebuild",
			line:     "/rebuild",
			setup:    func(h *refusingHost) { h.rebuildErr = observerForbidden("an observer token cannot rebuild") },
			wantText: []string{"rebuild failed:", "an observer token cannot rebuild", "(context left unchanged)"},
		},
		{
			name:     "/reload",
			line:     "/reload",
			setup:    func(h *refusingHost) { h.reloadErr = observerForbidden("an observer token cannot reload") },
			wantText: []string{"config reload failed:", "an observer token cannot reload", "(still using the previous configuration)"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host := &refusingHost{fakeHost: &fakeHost{}, readOnly: true}
			tc.setup(host)
			h := newRefusingHarness(t, host)

			got := runSlashNow(t, h.m, tc.line)
			if got.running {
				t.Errorf("%s left the model running after the host refused it", tc.line)
			}
			text := transcriptText(got.transcript)
			for _, want := range tc.wantText {
				if !strings.Contains(text, want) {
					t.Errorf("%s transcript missing %q:\n%s", tc.line, want, text)
				}
			}
			if len(host.submitted) != 0 || host.cancelled != 0 {
				t.Errorf("%s submitted %d prompt(s) and cancelled %d run(s), want none",
					tc.line, len(host.submitted), host.cancelled)
			}

			// Esc still quits and never tries to cancel the other client's work.
			next := apply(t, got, keyPress("esc"))
			if !next.quitting {
				t.Errorf("%s: Esc did not quit the watch-only session", tc.line)
			}
			if host.cancelled != 0 {
				t.Errorf("%s: Esc called Cancel %d time(s), want none", tc.line, host.cancelled)
			}
		})
	}
}

// TestObserverSessionSwitchRefusalKeepsTheTranscript pins /new and /resume in a
// watch-only session: the host refuses the switch, the refusal keeps its
// operation prefix, and the screen stays on the session the observer is
// watching instead of resetting to an empty or half-swapped transcript.
func TestObserverSessionSwitchRefusalKeepsTheTranscript(t *testing.T) {
	t.Run("/new", func(t *testing.T) {
		host := &refusingHost{
			fakeHost: &fakeHost{newErr: observerForbidden("an observer token cannot create a session")},
			readOnly: true,
		}
		h := newRefusingHarness(t, host)
		got := runSlashNow(t, h.m, "/new")

		if host.newSession != 1 {
			t.Fatalf("NewSession calls = %d, want 1", host.newSession)
		}
		text := transcriptText(got.transcript)
		if !strings.Contains(text, "new session failed: ") || !strings.Contains(text, "an observer token cannot create a session") {
			t.Errorf("/new refusal missing its operation prefix:\n%s", text)
		}
		if strings.Contains(text, "new session ") && strings.Contains(text, "(empty)") {
			t.Errorf("/new reported a successful switch it never made:\n%s", text)
		}
		if !strings.Contains(text, readOnlyNotice) {
			t.Errorf("/new dropped the read-only notice:\n%s", text)
		}
	})

	t.Run("/resume", func(t *testing.T) {
		host := &refusingHost{
			fakeHost: &fakeHost{
				resumeErr: observerForbidden("session is outside this token's session scope"),
				sessions:  []agenthost.SessionSummary{{ID: "other-session", Preview: "someone else's"}},
			},
			readOnly: true,
		}
		h := newRefusingHarness(t, host)
		got := runSlashNow(t, h.m, "/resume other-session")

		if len(host.resumed) != 1 || host.resumed[0] != "other-session" {
			t.Fatalf("resumed = %v, want the host asked once for other-session", host.resumed)
		}
		text := transcriptText(got.transcript)
		if !strings.Contains(text, "resume failed: ") || !strings.Contains(text, "session scope") {
			t.Errorf("/resume refusal missing its operation prefix:\n%s", text)
		}
		if !strings.Contains(text, readOnlyNotice) {
			t.Errorf("/resume dropped the read-only notice:\n%s", text)
		}
		if got.picker.active {
			t.Error("/resume left the session picker open after the host refused")
		}
	})
}

// TestObserverModelPickRefusalLeavesTheAppliedModel pins the /model picker in a
// watch-only session: choosing a row calls Host.SetModel, the host refuses, the
// refusal is reported, the picker closes and the displayed model stays the one
// the host actually has applied — no optimistic switch.
func TestObserverModelPickRefusalLeavesTheAppliedModel(t *testing.T) {
	refusal := observerForbidden("an observer token cannot change the model")
	host := &refusingHost{
		fakeHost: &fakeHost{
			models: []agenthost.ModelChoice{
				{ID: "m1", Provider: "p"},
				{ID: "m2", Provider: "p"},
			},
			snapshot: agenthost.Snapshot{Model: agenthost.ModelInfo{ID: "m1", Provider: "p"}},
		},
		readOnly:    true,
		setModelErr: refusal,
	}
	h := newRefusingHarness(t, host)

	// Bare /model opens the chooser on the current model.
	got := runSlashNow(t, h.m, "/model")
	if !got.modelPicker.active {
		t.Fatal("/model did not open the picker in a watch-only session (it is a read: the host decides)")
	}
	if got.displayModel().ID != "m1" {
		t.Fatalf("displayed model before the pick = %q, want m1", got.displayModel().ID)
	}

	// Move to the second row and pick it.
	got = apply(t, got, keyPress("down"))
	next, _ := got.Update(keyPress("enter"))
	got, ok := next.(Model)
	if !ok {
		t.Fatalf("enter returned %T", next)
	}
	if len(host.setModel) != 1 || host.setModel[0] != "m2" {
		t.Fatalf("setModel = %v, want one attempt for m2", host.setModel)
	}
	if got.modelPicker.active {
		t.Error("the picker stayed open after the host refused the switch")
	}
	if got.displayModel().ID != "m1" {
		t.Errorf("displayed model after the refused pick = %q, want the applied m1", got.displayModel().ID)
	}
	if text := transcriptText(got.transcript); !strings.Contains(text, refusal.Error()) {
		t.Errorf("the model switch refusal was not reported:\n%s", text)
	}
}

// TestObserverGateFollowsTheGrantedRoleAcrossARebuild pins that the gate reads
// the host's role live: a switch onto a session the same connection owns drops
// the read-only notice, and a switch back to an observer view restores it with
// the rebuilt transcript. The local host (no ReadOnly capability) is never
// gated either way.
func TestObserverGateFollowsTheGrantedRoleAcrossARebuild(t *testing.T) {
	host := &refusingHost{fakeHost: &fakeHost{}, readOnly: true}
	h := newRefusingHarness(t, host)
	if !h.m.readOnly() || !strings.Contains(h.transcript(), readOnlyNotice) {
		t.Fatal("an observer attachment did not open read-only")
	}

	// The host now grants the owner role (a resume onto a session this
	// connection owns): the next rebuilt transcript must not claim read-only.
	host.readOnly = false
	applyHistorySnapshot(h, agentcore.MessageList{userText("committed prompt")})
	if h.m.readOnly() {
		t.Fatal("the gate stayed closed after the host granted the owner role")
	}
	if strings.Contains(h.transcript(), readOnlyNotice) {
		t.Errorf("an owner rebuild kept the read-only notice:\n%s", h.transcript())
	}

	// Back to an observer view: the notice returns with the history.
	host.readOnly = true
	applyHistorySnapshot(h, agentcore.MessageList{userText("committed prompt")})
	if !h.m.readOnly() || !strings.Contains(h.transcript(), readOnlyNotice) {
		t.Errorf("an observer rebuild lost the read-only notice:\n%s", h.transcript())
	}
	if !strings.Contains(h.transcript(), "committed prompt") {
		t.Errorf("the observer rebuild lost the history:\n%s", h.transcript())
	}
}

// TestObserverQuitAndHelpStillWork pins that the observer gate leaves the two
// commands an observer always has: /quit quits, and /help lists the catalog
// (including the TUI-only /rebuild row) without touching the host.
func TestObserverQuitAndHelpStillWork(t *testing.T) {
	host := &refusingHost{
		fakeHost: &fakeHost{commands: []agenthost.CommandInfo{{Name: "status", Description: "show status", SourceLabel: "builtin"}}},
		readOnly: true,
	}
	h := newRefusingHarness(t, host)

	// /help renders the visible catalog and never reaches the host.
	got := runSlashNow(t, h.m, "/help")
	text := transcriptText(got.transcript)
	if !strings.Contains(text, "available commands:") {
		t.Errorf("/help did not render the catalog:\n%s", text)
	}
	if !strings.Contains(text, "/rebuild") {
		t.Errorf("/help is missing the TUI-only /rebuild row:\n%s", text)
	}
	if len(host.invoked) != 0 {
		t.Errorf("/help invoked the host: %v", host.invoked)
	}

	// /quit quits (directly, not through the pump: the pump treats a QuitMsg as a
	// failure because no slash command is expected to quit the program).
	next, cmd := h.m.runSlash("/quit")
	quit := next.(Model)
	if !quit.quitting {
		t.Error("/quit did not quit the watch-only session")
	}
	if cmd == nil {
		t.Error("/quit returned no quit command")
	}
}
