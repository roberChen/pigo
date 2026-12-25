package tui

// This file implements the independent B2 verification tests for the OSC 7577
// resume report (spec-acp-osc §6.3, §6.4, §7 B2, §8.2). It deliberately targets
// the properties the implementation's own tests leave open:
//
//   - BuildProgramResume must not alias the caller's args slice: the record is
//     rebuilt on every frame from Options.ResumeArgs, so sharing a backing array
//     would let one frame's record change under the renderer;
//   - programResume() is a bounded, read-only per-frame read: exactly one
//     Snapshot and one ResumeHint read per call, no SubAgentsSnapshot sample, no
//     diagnostic write, and no read of OSC7577_TOKEN even when the process
//     environment carries one;
//   - the record follows a real agenthost over a real session store (not a
//     scripted fake): a resumed session reports its persisted id and the
//     absolute cwd, Host.Resume changes the id, and a fresh session that has not
//     persisted anything reports nothing;
//   - the Dir rule holds through View(), not just in the constructor: a
//     non-absolute m.cwd omits Dir;
//   - at the renderer level an unencodable ResumeArgs clears the record (one
//     clean clear sequence, no partial command) instead of reporting a truncated
//     command.
//
// Hermetic: PIGO_HOME and the session store live in temp dirs, there is no
// terminal and no network, and the resume token is a literal fake handed to the
// renderer through tea.WithEnvironment — the real OSC7577_TOKEN is never read
// or asserted.

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/diag"
)

// b2CountingHost wraps the package's scripted fakeHost and counts the host
// projections a per-frame resume report is allowed to touch. Snapshot and
// ResumeHint are the two reads spec-acp-osc §6.3 names; SubAgentsSnapshot is the
// deep copy the report must never reach (F-16).
type b2CountingHost struct {
	*fakeHost
	snapshots       int
	hints           int
	subAgentSamples int
}

func (h *b2CountingHost) Snapshot() agenthost.Snapshot {
	h.snapshots++
	return h.fakeHost.Snapshot()
}

func (h *b2CountingHost) ResumeHint() string {
	h.hints++
	return h.fakeHost.ResumeHint()
}

func (h *b2CountingHost) SubAgentsSnapshot() ([]agenthost.SubAgentSnapshot, uint64) {
	h.subAgentSamples++
	return h.fakeHost.subAgents, 0
}

// TestB2BuildProgramResumeDoesNotAliasCallerArgs pins the immutability contract
// of BuildProgramResume: the record owns its Args slice, so neither mutating
// the returned slice nor appending to the caller's slice can change what the
// other side sees.
func TestB2BuildProgramResumeDoesNotAliasCallerArgs(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "bin", "pigo")
	dir := t.TempDir()
	args := []string{"--model", "m1", "--allowed-tools", "read"}
	before := slices.Clone(args)

	rec := BuildProgramResume(exe, dir, args, "sess-1")
	if rec == nil {
		t.Fatal("BuildProgramResume = nil, want a record")
	}
	// Writing through the returned slice must not reach the caller's slice.
	rec.Args[1] = "tampered"
	rec.Args = append(rec.Args, "--extra")
	if !slices.Equal(args, before) {
		t.Errorf("the returned record aliases the caller's slice: args = %q, want %q", args, before)
	}

	// Writing through the caller's slice must not reach an earlier record.
	rec2 := BuildProgramResume(exe, dir, args, "sess-2")
	if rec2 == nil {
		t.Fatal("BuildProgramResume = nil, want a record")
	}
	want := []string{exe, "--model", "m1", "--allowed-tools", "read", "--resume", "sess-2"}
	if !slices.Equal(rec2.Args, want) {
		t.Fatalf("Args = %q, want %q", rec2.Args, want)
	}
	args[1] = "changed"
	if rec2.Args[1] != "--model" {
		t.Errorf("a later caller mutation changed the record: Args = %q", rec2.Args)
	}

	// A caller slice with spare capacity is the case an implementing append()
	// would alias: appending to it must not overwrite the record's tail. The
	// caller args are the record's middle ("--model m1 --allowed-tools read").
	baseArgs := want[1 : len(want)-2]
	spacious := make([]string, len(baseArgs), len(want)+8)
	copy(spacious, baseArgs)
	rec3 := BuildProgramResume(exe, dir, spacious, "sess-2")
	if rec3 == nil || !slices.Equal(rec3.Args, want) {
		t.Fatalf("BuildProgramResume with a spacious caller slice = %+v, want %q", rec3, want)
	}
	_ = append(spacious, "--evil", "value")
	if !slices.Equal(rec3.Args, want) {
		t.Errorf("appending to the caller's spare capacity changed the record: Args = %q, want %q", rec3.Args, want)
	}
}

// TestB2ProgramResumePerFrameReadsAreBounded pins the per-frame cost contract
// (spec-acp-osc §6.4): View() calls programResume() on every frame, so it must
// stay an O(1) read — one Snapshot, one ResumeHint, no SubAgentsSnapshot, no
// diagnostic write — and it must never look at OSC7577_TOKEN, even when the
// process environment carries one (the renderer owns the token).
func TestB2ProgramResumePerFrameReadsAreBounded(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	// A canary in the process environment: pigo's code must not read it, and
	// nothing it produces may carry it. The renderer tests inject their own fake
	// token through tea.WithEnvironment instead.
	const canary = "b2-canary-token-must-not-be-read"
	t.Setenv("OSC7577_TOKEN", canary)
	t.Setenv("PIGO_DEBUG", "1")

	collector := diag.Collect(true)
	diag.Install(collector)
	t.Cleanup(func() { diag.Install(nil) })

	exe := filepath.Join(t.TempDir(), "bin", "pigo")
	host := &b2CountingHost{fakeHost: prHost(t, "pigo --resume sess-1", "sess-1")}
	m := prModel(t, Options{ResumeExecutable: exe, ResumeArgs: []string{"--model", "m1"}}, host)
	want := []string{exe, "--model", "m1", "--resume", "sess-1"}
	// Construction reads the host too (banner, status counts); count only the
	// frame path from here on.
	host.snapshots, host.hints, host.subAgentSamples = 0, 0, 0

	const frames = 25
	for i := 0; i < frames; i++ {
		rec := m.programResume()
		if rec == nil {
			t.Fatalf("frame %d: programResume() = nil, want the record", i)
		}
		if !slices.Equal(rec.Args, want) {
			t.Fatalf("frame %d: Args = %q, want %q", i, rec.Args, want)
		}
		if rec.Dir != m.cwd {
			t.Fatalf("frame %d: Dir = %q, want the absolute cwd %q", i, rec.Dir, m.cwd)
		}
		for _, s := range append([]string{rec.Dir}, rec.Args...) {
			if strings.Contains(s, canary) {
				t.Fatalf("frame %d: the record carries the OSC7577_TOKEN canary: %q", i, s)
			}
		}
	}
	if host.subAgentSamples != 0 {
		t.Errorf("programResume() sampled SubAgentsSnapshot %d times, want 0", host.subAgentSamples)
	}
	if host.snapshots != frames {
		t.Errorf("programResume() read Snapshot %d times over %d frames, want once per frame", host.snapshots, frames)
	}
	if host.hints != frames {
		t.Errorf("programResume() read ResumeHint %d times over %d frames, want once per frame", host.hints, frames)
	}
	if lines := collector.Drain(); len(lines) != 0 {
		t.Errorf("programResume() wrote diagnostics on the frame path: %q", lines)
	}

	// The same must hold for full View() frames: programStatus and programResume
	// together still never sample the sub-agent registry or write a diagnostic.
	host.snapshots, host.hints, host.subAgentSamples = 0, 0, 0
	for i := 0; i < frames; i++ {
		v := m.View()
		if v.ProgramResume == nil || !slices.Equal(v.ProgramResume.Args, want) {
			t.Fatalf("View frame %d: ProgramResume = %+v, want %q", i, v.ProgramResume, want)
		}
		if strings.Contains(v.Content, canary) {
			t.Fatalf("View frame %d: the frame content carries the OSC7577_TOKEN canary", i)
		}
	}
	if host.subAgentSamples != 0 {
		t.Errorf("View() sampled SubAgentsSnapshot %d times, want 0", host.subAgentSamples)
	}
	if lines := collector.Drain(); len(lines) != 0 {
		t.Errorf("View() wrote diagnostics on the frame path: %q", lines)
	}
}

// TestB2ProgramResumeRealHostFollowsPersistedSession drives the report from a
// real agenthost backed by a real session store instead of a scripted fake: the
// session id and the resume hint then come from the same code paths a launch
// uses, so a resumed session reports, Host.Resume switches the id, and a fresh
// session that has not persisted anything reports nothing.
func TestB2ProgramResumeRealHostFollowsPersistedSession(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	store := newTestStore(t)
	base := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	oldID := "20260710-110000-000001"
	newID := "20260710-120000-000002"
	saveResumeSession(t, store, oldID, base.Add(-time.Hour), "old question", "old answer")
	saveResumeSession(t, store, newID, base, "new question", "new answer")

	h, err := agenthost.New(agenthost.Spec{SessionStore: store, ResumeID: oldID}, nil)
	if err != nil {
		t.Fatalf("agenthost.New(resume %s): %v", oldID, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = h.Close(ctx)
	})

	exe := filepath.Join(t.TempDir(), "bin", "pigo")
	m := NewModel(Options{ResumeExecutable: exe, ResumeArgs: []string{"--model", "m1"}}, h, nil, nil)
	stripBanner(&m)
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
	if !filepath.IsAbs(m.cwd) {
		t.Fatalf("model cwd %q is not absolute; the Dir assertion would be vacuous", m.cwd)
	}

	recordID := func(what string) string {
		t.Helper()
		pr := m.View().ProgramResume
		if pr == nil {
			t.Fatalf("%s: View().ProgramResume = nil, want a record", what)
		}
		n := len(pr.Args)
		if n < 3 || pr.Args[n-2] != "--resume" || pr.Args[n-1] == "" {
			t.Fatalf("%s: Args do not end with --resume <id>: %q", what, pr.Args)
		}
		if pr.Dir != m.cwd {
			t.Errorf("%s: Dir = %q, want the absolute cwd %q", what, pr.Dir, m.cwd)
		}
		return pr.Args[n-1]
	}

	// The resumed session is on disk, so the host has a hint and a live id.
	if got := recordID("resumed session"); got != oldID {
		t.Fatalf("resumed session reports %q, want %q", got, oldID)
	}

	// Switching to the other stored session must switch the reported id with no
	// stale id left behind.
	if _, err := h.Resume(context.Background(), newID); err != nil {
		t.Fatalf("Host.Resume(%s): %v", newID, err)
	}
	if got := recordID("after Host.Resume"); got != newID {
		t.Fatalf("after Host.Resume the report names %q, want %q", got, newID)
	}
	if pr := m.View().ProgramResume; slices.Contains(pr.Args, oldID) {
		t.Errorf("the previous session id leaked into the record: %q", pr.Args)
	}

	// A fresh session has nothing on disk yet: no hint, so no record at all
	// (the renderer clears whatever was there).
	if _, err := h.NewSession(context.Background()); err != nil {
		t.Fatalf("Host.NewSession: %v", err)
	}
	if hint := h.ResumeHint(); hint != "" {
		t.Fatalf("a fresh session has ResumeHint %q, want empty", hint)
	}
	if pr := m.View().ProgramResume; pr != nil {
		t.Errorf("a fresh un-persisted session reports %+v, want nil", pr)
	}
}

// TestB2ProgramResumeViewOmitsRelativeDir pins the Dir rule on the View path
// (not just in the constructor): programResume hands m.cwd to
// BuildProgramResume, and a cwd that is not absolute must be omitted so the
// terminal picks the directory instead of receiving an unusable path.
func TestB2ProgramResumeViewOmitsRelativeDir(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "pigo")
	m := prModel(t, Options{ResumeExecutable: exe, ResumeArgs: []string{"--model", "m1"}},
		prHost(t, "pigo --resume sess-1", "sess-1"))
	want := []string{exe, "--model", "m1", "--resume", "sess-1"}

	for _, cwd := range []string{"relative/dir", ".", "", ".."} {
		m.cwd = cwd
		pr := m.View().ProgramResume
		if pr == nil {
			t.Fatalf("cwd %q: View().ProgramResume = nil, want a record", cwd)
		}
		if pr.Dir != "" {
			t.Errorf("cwd %q: Dir = %q, want empty (the terminal picks the directory)", cwd, pr.Dir)
		}
		if !slices.Equal(pr.Args, want) {
			t.Errorf("cwd %q: Args = %q, want %q", cwd, pr.Args, want)
		}
	}

	// The absolute case is the load-bearing half: the same model does report Dir.
	m.cwd = t.TempDir()
	if pr := m.View().ProgramResume; pr == nil || pr.Dir != m.cwd {
		t.Errorf("absolute cwd: ProgramResume = %+v, want Dir %q", pr, m.cwd)
	}
}

// TestB2ProgramResumeRendererClearsUnencodableArgs pins the second line of
// defence at the byte level: if a ResumeArgs value cannot be encoded (a
// multi-line --append-system-prompt), the record becomes nil and the renderer
// clears — one clean clear sequence, never a report carrying a truncated value.
func TestB2ProgramResumeRendererClearsUnencodableArgs(t *testing.T) {
	m, _, exe := prSatisfiedModel(t)
	var out programStatusBuffer
	p, done := prStart(m, &out)

	want := []string{exe, "--model", "m1", "--resume", "sess-1"}
	prWait(t, &out, done, "the safe resume report", func(ss []prSequence) bool {
		return len(ss) == 1 && !ss[0].clear && slices.Equal(ss[0].argv, want)
	})

	// The options gain an unencodable pair (what a caller that bypassed the
	// cmd/pigo whitelist would hand over).
	p.Send(programStatusStep{apply: func(m *Model) {
		m.opts.ResumeArgs = []string{"--append-system-prompt", "line1\nline2"}
	}})
	seqs := prWait(t, &out, done, "the clear after an unencodable arg", func(ss []prSequence) bool {
		return len(ss) == 2 && ss[1].clear
	})
	if len(seqs[1].argv) != 0 {
		t.Errorf("the clear sequence carries argv %q", seqs[1].argv)
	}
	prVerifyMAC(t, seqs[1], prFakeToken)

	// Nothing reported after the safe record may carry the dropped value: the
	// bad pair must not reach the terminal in any form.
	for _, seq := range seqs {
		for _, arg := range seq.argv {
			for _, bad := range []string{"line1", "line2", "append-system-prompt"} {
				if strings.Contains(arg, bad) {
					t.Errorf("an unencodable value reached the terminal: %q", seq.argv)
				}
			}
		}
	}

	// A graceful quit from the cleared state writes no further sequence: nil to
	// nil is unchanged.
	p.Send(programStatusStep{apply: func(m *Model) { m.quitting = true }, quit: true})
	if err := prFinish(t, p, done); err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}
	if final := parseResumeSequences(out.String()); len(final) != 2 {
		t.Errorf("got %d OSC 7577 sequences after quitting from a cleared record, want 2 (report, clear): %+v", len(final), final)
	}
}

// BenchmarkB2ProgramResume measures the per-frame cost of the resume record on a
// satisfiable model. It is not a pass/fail gate — timings depend on the machine
// — but it makes the O(1) claim of spec-acp-osc §6.4 re-measurable: one
// Snapshot read, one ResumeHint read and one small slice copy, independent of
// the transcript length.
func BenchmarkB2ProgramResume(b *testing.B) {
	b.Setenv("PIGO_HOME", b.TempDir())
	host := &fakeHost{
		snapshot: agenthost.Snapshot{
			Operation:      agenthost.OpIdle,
			InputQueueable: true,
			Session:        agenthost.SessionInfo{ID: "sess-1"},
		},
		hint: "pigo --resume sess-1",
	}
	exe := filepath.Join(b.TempDir(), "bin", "pigo")
	m := NewModel(Options{ResumeExecutable: exe, ResumeArgs: []string{"--model", "m1"}}, host, nil, nil)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if rec := m.programResume(); rec == nil {
			b.Fatal("programResume() = nil, want a record")
		}
	}
}
