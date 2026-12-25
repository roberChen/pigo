package tui

// This file implements the unit-level OSC 7577 (Program Resume Protocol) tests
// for spec-acp-osc §7 B2 and §8.2: BuildProgramResume's argument construction
// and hygiene, and the five conditions of Model.programResume() as observed
// through View().
//
// Everything is hermetic: a scripted host (fakeHost), PIGO_HOME in a temp dir,
// and no terminal, no network and no reading of OSC7577_TOKEN — the token is
// only ever handed to x/ansi by the renderer tests through tea.WithEnvironment.
//
// The whitelist that produces the safe Args lives in cmd/pigo (resumeargs.go)
// and is tested there; here the Args are supplied directly, which is also how a
// caller that bypasses the whitelist is modelled for the constructor's own
// last-line-of-defence checks.

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agenthost"
)

// prHost builds a scripted host whose published snapshot names sessionID and
// whose resume hint is hint (empty means "not persisted yet").
func prHost(t *testing.T, hint, sessionID string) *fakeHost {
	t.Helper()
	return &fakeHost{
		snapshot: agenthost.Snapshot{
			Operation:      agenthost.OpIdle,
			InputQueueable: true,
			Session:        agenthost.SessionInfo{ID: sessionID},
		},
		hint: hint,
	}
}

// prModel builds a sized model over host with the given TUI options, the way a
// local launch looks after the first WindowSizeMsg.
func prModel(t *testing.T, opts Options, host agenthost.Host) Model {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	m := NewModel(opts, host, nil, nil)
	stripBanner(&m)
	return apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
}

// TestBuildProgramResumeArgs pins the command construction: the executable
// first, the caller's args in order, then "--resume <id>" at the very end, with
// the absolute directory and the caller's slice untouched.
func TestBuildProgramResumeArgs(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "bin", "pigo")
	dir := t.TempDir()

	t.Run("with args", func(t *testing.T) {
		args := []string{"--model", "m1", "--no-tools"}
		before := slices.Clone(args)
		got := BuildProgramResume(exe, dir, args, "sess-1")
		if got == nil {
			t.Fatal("BuildProgramResume = nil, want a record")
		}
		want := []string{exe, "--model", "m1", "--no-tools", "--resume", "sess-1"}
		if !slices.Equal(got.Args, want) {
			t.Errorf("Args = %q, want %q", got.Args, want)
		}
		if got.Dir != dir {
			t.Errorf("Dir = %q, want the absolute %q", got.Dir, dir)
		}
		if !slices.Equal(args, before) {
			t.Errorf("the caller's args slice was mutated: %q, want %q", args, before)
		}
		// "--resume" is appended exactly once, in the last two positions.
		if n := countArg(got.Args, "--resume"); n != 1 {
			t.Errorf("Args carries %d occurrences of --resume, want 1: %q", n, got.Args)
		}
		if n := len(got.Args); got.Args[n-2] != "--resume" || got.Args[n-1] != "sess-1" {
			t.Errorf("Args does not end with --resume sess-1: %q", got.Args)
		}
	})

	t.Run("without args", func(t *testing.T) {
		got := BuildProgramResume(exe, dir, nil, "sess-1")
		if got == nil {
			t.Fatal("BuildProgramResume = nil, want a record")
		}
		want := []string{exe, "--resume", "sess-1"}
		if !slices.Equal(got.Args, want) {
			t.Errorf("Args = %q, want %q", got.Args, want)
		}
	})

	t.Run("bare command name", func(t *testing.T) {
		got := BuildProgramResume("pigo", dir, nil, "sess-1")
		if got == nil {
			t.Fatal("BuildProgramResume(pigo, ...) = nil, want a record")
		}
		if got.Args[0] != "pigo" {
			t.Errorf("Args[0] = %q, want the bare name pigo", got.Args[0])
		}
	})
}

// TestBuildProgramResumeDir covers the directory rule: only an absolute
// directory is reported; anything else is omitted so the terminal picks one.
func TestBuildProgramResumeDir(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "pigo")
	for _, tc := range []struct {
		name string
		dir  string
	}{
		{"empty", ""},
		{"relative", "relative/dir"},
		{"dot", "."},
		{"dotdot", ".."},
		{"control character", filepath.Join(t.TempDir(), "bad\ndir")},
		{"invalid utf-8", filepath.Join(t.TempDir(), "bad\xffdir")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := BuildProgramResume(exe, tc.dir, []string{"--model", "m1"}, "sess-1")
			if got == nil {
				t.Fatalf("BuildProgramResume(exe, %q, ...) = nil, want a record with Dir omitted", tc.dir)
			}
			if got.Dir != "" {
				t.Errorf("Dir = %q, want empty (the terminal picks the directory)", got.Dir)
			}
			if len(got.Args) == 0 || got.Args[0] != exe {
				t.Errorf("Args = %q, want it to still start with %q", got.Args, exe)
			}
		})
	}
}

// TestBuildProgramResumeRejectsUnencodable is the constructor's own guard
// (spec-acp-osc §6.3): a caller that bypasses the cmd/pigo whitelist cannot put
// an argument on the wire that x/ansi would reject, because one rejected value
// would turn the whole record into a clear. Returning nil — no record at all —
// is deliberate: dropping a single element could leave a flag without its
// value.
func TestBuildProgramResumeRejectsUnencodable(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "pigo")
	dir := t.TempDir()

	t.Run("executable", func(t *testing.T) {
		for _, bad := range []string{
			"",
			"./pigo",
			"bin/pigo",
			"-pigo",
			"pi\ngo",
			"pigo\t",
			"pigo\x1b[31m",
			"pi\xffgo",
			"sess\x00",
		} {
			if got := BuildProgramResume(bad, dir, []string{"--model", "m1"}, "sess-1"); got != nil {
				t.Errorf("BuildProgramResume(%q, ...) = %+v, want nil", bad, got)
			}
		}
	})

	t.Run("session id", func(t *testing.T) {
		for _, bad := range []string{"", "sess\n1", "sess\t1", "sess\x1b", "sess\xff"} {
			if got := BuildProgramResume(exe, dir, nil, bad); got != nil {
				t.Errorf("BuildProgramResume(..., %q) = %+v, want nil", bad, got)
			}
		}
	})

	t.Run("args", func(t *testing.T) {
		for _, bad := range []string{"line1\nline2", "tab\there", "\x1b[2J", "nul\x00", "bad\xffutf8", "cr\r"} {
			args := []string{"--append-system-prompt", bad}
			if got := BuildProgramResume(exe, dir, args, "sess-1"); got != nil {
				t.Errorf("BuildProgramResume with arg %q = %+v, want nil (no partial command)", bad, got)
			}
		}
		// A flag name with a control character is no better than a value.
		if got := BuildProgramResume(exe, dir, []string{"--model\n", "m1"}, "sess-1"); got != nil {
			t.Errorf("BuildProgramResume with a control character in the flag = %+v, want nil", got)
		}
	})

	t.Run("valid neighbours still build", func(t *testing.T) {
		// The checks above must not reject ordinary text: Unicode, spaces and
		// shell-friendly punctuation are all encodable.
		args := []string{"--append-system-prompt", "回答用中文 — fine & safe", "--no-tools"}
		got := BuildProgramResume(exe, dir, args, "sess-1")
		if got == nil {
			t.Fatal("BuildProgramResume rejected ordinary Unicode args")
		}
		if !slices.Equal(got.Args, append([]string{exe}, append(args, "--resume", "sess-1")...)) {
			t.Errorf("Args = %q, want the args preserved verbatim", got.Args)
		}
	})
}

// TestBuildProgramResumeNoSilentTruncation pins the size-boundary contract: the
// constructor never trims a long argument or a long argument list — reporting
// the limit is the renderer's job (x/ansi clears then reports), so pigo keeps
// the command intact and the behaviour transparent (spec-acp-osc §6.3).
func TestBuildProgramResumeNoSilentTruncation(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "pigo")
	dir := t.TempDir()

	// 62 safe elements + executable + "--resume" + id = 65 arguments, one over
	// the protocol's 64-argument reporting limit.
	args := make([]string, 0, 62)
	for i := 0; i < 31; i++ {
		args = append(args, "--allowed-tools", "read")
	}
	got := BuildProgramResume(exe, dir, args, "sess-1")
	if got == nil {
		t.Fatal("BuildProgramResume with 65 arguments = nil, want the full record")
	}
	if len(got.Args) != 65 {
		t.Errorf("len(Args) = %d, want 65 (no truncation)", len(got.Args))
	}
	if got.Args[len(got.Args)-2] != "--resume" || got.Args[len(got.Args)-1] != "sess-1" {
		t.Errorf("Args = %q, want it to still end with --resume sess-1", got.Args)
	}

	// One very long value: kept whole, not clipped to fit the report budget.
	long := strings.Repeat("a", 2000)
	got = BuildProgramResume(exe, dir, []string{"--system-prompt", long}, "sess-1")
	if got == nil {
		t.Fatal("BuildProgramResume with a long value = nil, want the full record")
	}
	if got.Args[2] != long {
		t.Errorf("the long value was altered: len %d, want %d", len(got.Args[2]), len(long))
	}
}

// TestProgramResumeFiveConditions walks the five conditions of
// spec-acp-osc §6.3: every one of them failing on its own yields nil, and all
// of them holding yields the record with the safe command.
func TestProgramResumeFiveConditions(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	exe := filepath.Join(t.TempDir(), "bin", "pigo")
	args := []string{"--model", "m1", "--no-tools"}
	opts := Options{ResumeExecutable: exe, ResumeArgs: args}

	// All five hold.
	host := prHost(t, "pigo --resume sess-1", "sess-1")
	m := prModel(t, opts, host)
	rec := m.programResume()
	if rec == nil {
		t.Fatal("programResume() = nil with every condition met, want a record")
	}
	want := []string{exe, "--model", "m1", "--no-tools", "--resume", "sess-1"}
	if !slices.Equal(rec.Args, want) {
		t.Errorf("Args = %q, want %q", rec.Args, want)
	}
	if !filepath.IsAbs(m.cwd) {
		t.Fatalf("test cwd %q is not absolute; the Dir assertion would be vacuous", m.cwd)
	}
	if rec.Dir != m.cwd {
		t.Errorf("Dir = %q, want the absolute cwd %q", rec.Dir, m.cwd)
	}
	if view := m.View(); view.ProgramResume != rec {
		// View rebuilds the record; compare by value.
		if view.ProgramResume == nil || !slices.Equal(view.ProgramResume.Args, rec.Args) || view.ProgramResume.Dir != rec.Dir {
			t.Errorf("View().ProgramResume = %+v, want the record %+v", view.ProgramResume, rec)
		}
	}

	// The record never carries a flag the whitelist excludes.
	forbidden := []string{
		"--api-key", "-k", "--cwd", "-C", "-p", "--print", "--image",
		"--output-format", "--continue", "--list-sessions", "--no-tui",
		"--version", "--subagent-rpc", "--dream", "--dream-dry-run",
		"--github-review", "--credential",
	}
	for _, f := range forbidden {
		if countArg(rec.Args, f) > 0 {
			t.Errorf("resume record carries forbidden flag %q: %q", f, rec.Args)
		}
	}

	// 1. quitting → nil (the normal-exit clear).
	quitting := m
	quitting.quitting = true
	if got := quitting.programResume(); got != nil {
		t.Errorf("programResume() while quitting = %+v, want nil", got)
	}
	if got := quitting.View().ProgramResume; got != nil {
		t.Errorf("View().ProgramResume while quitting = %+v, want nil", got)
	}

	// 2. no host → nil.
	if got := prModel(t, opts, nil).programResume(); got != nil {
		t.Errorf("programResume() with no host = %+v, want nil", got)
	}

	// 3. ResumeExecutable empty → nil (the remote attach case).
	if got := prModel(t, Options{}, prHost(t, "pigo --resume sess-1", "sess-1")).programResume(); got != nil {
		t.Errorf("programResume() with ResumeExecutable empty = %+v, want nil", got)
	}

	// 4. nothing persisted yet → nil.
	if got := prModel(t, opts, prHost(t, "", "sess-1")).programResume(); got != nil {
		t.Errorf("programResume() with an empty resume hint = %+v, want nil", got)
	}

	// 5. no session id → nil.
	if got := prModel(t, opts, prHost(t, "pigo --resume sess-1", "")).programResume(); got != nil {
		t.Errorf("programResume() with an empty session id = %+v, want nil", got)
	}
}

// TestProgramResumeViewFollowsSessionSwitch drives the record through the
// lifecycle the UI actually causes: a persisted session reports, /new (not yet
// persisted) clears, the first persistence of the new session reports its id,
// /resume back reports the old id, and quitting clears again.
func TestProgramResumeViewFollowsSessionSwitch(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	exe := filepath.Join(t.TempDir(), "pigo")
	host := prHost(t, "pigo --resume sess-1", "sess-1")
	m := prModel(t, Options{ResumeExecutable: exe, ResumeArgs: []string{"--model", "m1"}}, host)

	resumeID := func(view tea.View) string {
		t.Helper()
		pr := view.ProgramResume
		if pr == nil {
			return ""
		}
		n := len(pr.Args)
		if n < 2 || pr.Args[n-2] != "--resume" {
			t.Fatalf("resume Args do not end with --resume <id>: %q", pr.Args)
		}
		return pr.Args[n-1]
	}

	if got := resumeID(m.View()); got != "sess-1" {
		t.Fatalf("initial resume id = %q, want sess-1", got)
	}

	// /new: a fresh session with a new id that is not on disk yet.
	host.hint = ""
	host.snapshot.Session.ID = "sess-2"
	if v := m.View(); v.ProgramResume != nil {
		t.Errorf("after /new before persistence: ProgramResume = %+v, want nil", v.ProgramResume)
	}

	// The new session persists: the record follows the snapshot's id.
	host.hint = "pigo --resume sess-2"
	v := m.View()
	if got := resumeID(v); got != "sess-2" {
		t.Errorf("after the new session persisted: resume id = %q, want sess-2", got)
	}
	if slices.Contains(v.ProgramResume.Args, "sess-1") {
		t.Errorf("the stale session id leaked into the record: %q", v.ProgramResume.Args)
	}

	// /resume back to the first session: the id follows again.
	host.hint = "pigo --resume sess-1"
	host.snapshot.Session.ID = "sess-1"
	if got := resumeID(m.View()); got != "sess-1" {
		t.Errorf("after /resume back: resume id = %q, want sess-1", got)
	}

	// Quitting clears the record and reports done in the same frame.
	m.quitting = true
	v = m.View()
	if v.ProgramResume != nil {
		t.Errorf("quitting View().ProgramResume = %+v, want nil", v.ProgramResume)
	}
	if v.ProgramStatus == nil || v.ProgramStatus.State != tea.ProgramStateDone {
		t.Errorf("quitting View().ProgramStatus = %+v, want done", v.ProgramStatus)
	}
}

// TestProgramResumeUnsafeArgsReturnNilViewLevel is the View-level counterpart of
// TestBuildProgramResumeRejectsUnencodable: an Options.ResumeArgs that somehow
// bypassed the cmd/pigo whitelist cannot produce a record, so the renderer
// clears rather than reporting a command x/ansi would reject anyway.
func TestProgramResumeUnsafeArgsReturnNilViewLevel(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	exe := filepath.Join(t.TempDir(), "pigo")
	host := prHost(t, "pigo --resume sess-1", "sess-1")
	m := prModel(t, Options{
		ResumeExecutable: exe,
		ResumeArgs:       []string{"--append-system-prompt", "line1\nline2"},
	}, host)
	if got := m.View().ProgramResume; got != nil {
		t.Errorf("View().ProgramResume with a multi-line arg = %+v, want nil", got)
	}

	// The safe pair set (what cmd/pigo produces after dropping the bad pair)
	// still reports.
	m = prModel(t, Options{
		ResumeExecutable: exe,
		ResumeArgs:       []string{"--append-system-prompt", "single line"},
	}, host)
	got := m.View().ProgramResume
	if got == nil {
		t.Fatal("View().ProgramResume with a safe arg = nil, want a record")
	}
	if !slices.Contains(got.Args, "single line") {
		t.Errorf("Args = %q, want the safe value kept", got.Args)
	}
}

// countArg counts how many times exact appears in args.
func countArg(args []string, exact string) int {
	n := 0
	for _, a := range args {
		if a == exact {
			n++
		}
	}
	return n
}
