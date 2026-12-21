package tui

// Tests for the observer gate (readonly.go, spec-host-standard-interface §5.4,
// TC-TUI-015): a host that reports the observer role makes the model say the
// session is watch-only and refuse to echo a prompt the host was always going
// to reject. A host without the optional capability behaves exactly as before.

import (
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

// observerHost is a fakeHost that also reports a role, the way internal/hostremote
// does for a remote session. A plain fakeHost (and the local host) does not
// implement the capability, so the gate stays remote-only.
type observerHost struct {
	*fakeHost
	readOnly bool
}

func (o *observerHost) ReadOnly() bool { return o.readOnly }

// newObserverHarness builds a model over a role-reporting host.
func newObserverHarness(t *testing.T, readOnly bool) (*testHarness, *fakeHost) {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	fake := &fakeHost{}
	m := NewModel(Options{}, &observerHost{fakeHost: fake, readOnly: readOnly}, nil, nil)
	h := newTestHarnessForModel(t, m)
	h.resize(100, 30)
	return h, fake
}

// TestObserverSessionSaysItIsReadOnly: the operator has to learn the role from
// the first frame, not from a refused key press.
func TestObserverSessionSaysItIsReadOnly(t *testing.T) {
	h, _ := newObserverHarness(t, true)
	if !strings.Contains(h.transcript(), readOnlyNotice) {
		t.Errorf("observer transcript missing the read-only notice:\n%s", h.transcript())
	}
	if !h.m.readOnly() {
		t.Error("model does not report readOnly over an observer host")
	}

	owner := newTestHarnessWithFakeHost(t, &fakeHost{}, 80, 24)
	for _, b := range owner.m.transcript.blocks {
		if strings.Contains(b.text, readOnlyNotice) {
			t.Error("an owner session showed the read-only notice")
		}
	}
	if owner.m.readOnly() {
		t.Error("model reports readOnly over a host without the capability")
	}
}

// TestObserverSubmitIsRefusedLocally: typing a prompt in a watch-only session
// must not reach the host (which would refuse it) and must not echo a user turn
// the agent will never answer. The draft stays in the composer.
func TestObserverSubmitIsRefusedLocally(t *testing.T) {
	h, fake := newObserverHarness(t, true)
	h.typeText("hello")
	h.enter()

	if len(fake.submitted) != 0 {
		t.Fatalf("observer submit reached the host: %+v", fake.submitted)
	}
	if !strings.Contains(h.transcript(), readOnlyRefusal) {
		t.Errorf("observer submit was not refused inline:\n%s", h.transcript())
	}
	if got := h.m.input.Value(); got != "hello" {
		t.Errorf("composer = %q, want the draft kept for a later owner attach", got)
	}
}

// TestOwnerSubmitStillReachesTheHost is the other side of the gate: a host
// without the capability (the local one) is unaffected by readonly.go.
func TestOwnerSubmitStillReachesTheHost(t *testing.T) {
	h, fake := newObserverHarness(t, false)
	h.typeText("hello")
	h.enter()

	if len(fake.submitted) != 1 {
		t.Fatalf("submitted = %d, want 1", len(fake.submitted))
	}
	if strings.Contains(h.transcript(), readOnlyRefusal) {
		t.Error("owner submit was refused as read-only")
	}
}

// TestObserverStartPromptIsRefused covers the other funnel: slash-expanded
// prompts (a skill or prompt command) go straight to startPromptWith, and an
// observer must not start a run through it either.
func TestObserverStartPromptIsRefused(t *testing.T) {
	h, fake := newObserverHarness(t, true)
	next, _ := h.m.startPromptWith("from a slash command", nil, "from a slash command")
	h.m = next.(Model)

	if len(fake.submitted) != 0 {
		t.Fatalf("observer startPromptWith reached the host: %+v", fake.submitted)
	}
	if !strings.Contains(h.transcript(), readOnlyRefusal) {
		t.Errorf("observer startPromptWith was not refused inline:\n%s", h.transcript())
	}
}

// TestObserverSessionSurvivesARebuild: the notice is part of the rebuilt frame
// too, so a resync cannot silently make a watch-only session look writable.
func TestObserverSessionSurvivesARebuild(t *testing.T) {
	h, _ := newObserverHarness(t, true)
	applyHistorySnapshot(h, agentcore.MessageList{userText("committed prompt")})

	got := h.transcript()
	if !strings.Contains(got, readOnlyNotice) {
		t.Errorf("rebuilt observer transcript lost the read-only notice:\n%s", got)
	}
	if !strings.Contains(got, "committed prompt") {
		t.Errorf("rebuilt observer transcript lost the history:\n%s", got)
	}
}

// TestObserverEscLeavesEvenMidRun: an observer cannot cancel the run it is
// watching, so holding it hostage to somebody else's run would be a trap. Esc
// quits; a writable session still interrupts instead.
func TestObserverEscLeavesEvenMidRun(t *testing.T) {
	h, fake := newObserverHarness(t, true)
	h.m.running = true
	h.keyName("esc")
	if !h.m.quitting {
		t.Error("Esc did not quit a watch-only session")
	}
	if fake.cancelled != 0 {
		t.Errorf("observer Esc called Cancel %d time(s), want none", fake.cancelled)
	}

	owner, ownerFake := newObserverHarness(t, false)
	owner.m.running = true
	owner.keyName("esc")
	if owner.m.quitting {
		t.Error("Esc quit a writable session mid-run instead of interrupting")
	}
	if ownerFake.cancelled != 1 {
		t.Errorf("writable session Esc cancelled %d time(s), want 1", ownerFake.cancelled)
	}
}
