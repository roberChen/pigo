// This file implements the independent B2 verification tests for the safe OSC
// 7577 resume command (cmd/pigo/resumeargs.go, spec-acp-osc §6.3/§7 B2/§8.2).
// It takes the path the implementation's tests do not: the launch options come
// from the real flag surface (registerFlags + pflag.Parse) rather than a
// hand-built cliOptions literal, so a field renamed or a flag re-pointed at the
// wrong option is caught, and the resulting record is fed all the way through
// tui.BuildProgramResume into the x/ansi encoder with a fake token.
//
// Hermetic: PIGO_HOME in a temp dir, diag captured into a buffer and restored,
// no network, no terminal. The signing token is a literal fake; the real
// OSC7577_TOKEN is never read or written.

package main

import (
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	flag "github.com/spf13/pflag"

	"github.com/roberChen/pigo/internal/cli/tui"
)

// b2ParseRealFlags runs argv through the same flag surface main() uses and
// returns the resolved options.
func b2ParseRealFlags(t *testing.T, argv ...string) cliOptions {
	t.Helper()
	var opts cliOptions
	fs := flag.NewFlagSet("pigo", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerFlags(fs, &opts)
	if err := fs.Parse(argv); err != nil {
		t.Fatalf("flag parse %q: %v", argv, err)
	}
	return opts
}

// TestB2ResumeArgsFromResolvedFlags drives every excluded flag through the real
// flag parser (short and long spellings) and proves none of them — name or
// value — reaches the resume command, while the whitelisted flags arrive in
// their fixed order with repeatable values intact and long-form names.
func TestB2ResumeArgsFromResolvedFlags(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	diags := captureDiag(t)

	opts := b2ParseRealFlags(t,
		// Excluded: credentials, directory, one-shot, machine modes, internals.
		"--api-key", "sk-live-canary-0001",
		"-C", "/srv/canary-project",
		"-p", "the canary prompt",
		"--image", "/tmp/canary-shot.png",
		"--image", "/tmp/canary-shot-2.png",
		"-o", "stream-json",
		"-r", "canary-resume-id",
		"-c",
		"-l",
		"--no-tui",
		"--github-review",
		"--github-webhook-secret-env", "GH_CANARY_SECRET_ENV",
		"--github-webhook-addr", "127.0.0.1:9999",
		"--github-webhook-repo", "canary/repo",
		"--subagent-rpc",
		"--dream",
		"--dream-dry-run",
		"-v",
		// Whitelisted: text flags, repeatables (in both spellings), booleans.
		"-m", "deepseek/deepseek-chat",
		"--provider", "deepseek",
		"-u", "https://api.example.com",
		"-P", "openai",
		"--thinking-level", "high",
		"--allowed-tools", "read",
		"--allowed-tools", "bash,grep",
		"--disallowed-tools", "write",
		"--system-prompt", "be brief",
		"--append-system-prompt", "rule one",
		"--append-system-prompt", "rule two",
		"--prompt-template", "/tmp/pt1.md",
		"--prompt-template", "/tmp/pt2.md",
		"-n",
		"--no-skills",
		"--no-prompt-templates",
		"-a",
	)
	// Config-only fields (no CLI flag): a credential reference and the
	// config.toml prompts array must stay out of the record all the same.
	opts.credentialRef = "canary-credential-ref"
	opts.configPrompts = []string{"/tmp/cfg-prompt-canary.md"}

	exe := filepath.Join(t.TempDir(), "bin", "pigo")
	launch := buildResumeLaunch(opts, exe)
	if launch.Executable != exe {
		t.Fatalf("Executable = %q, want %q", launch.Executable, exe)
	}
	want := []string{
		"--model", "deepseek/deepseek-chat",
		"--provider", "deepseek",
		"--base-url", "https://api.example.com",
		"--protocol", "openai",
		"--thinking-level", "high",
		"--allowed-tools", "read",
		"--allowed-tools", "bash,grep",
		"--disallowed-tools", "write",
		"--system-prompt", "be brief",
		"--append-system-prompt", "rule one",
		"--append-system-prompt", "rule two",
		"--prompt-template", "/tmp/pt1.md",
		"--prompt-template", "/tmp/pt2.md",
		"--no-tools",
		"--no-skills",
		"--no-prompt-templates",
		"--approve",
	}
	if !slices.Equal(launch.Args, want) {
		t.Errorf("Args =\n  %q\nwant\n  %q", launch.Args, want)
	}
	if len(launch.Dropped) != 0 {
		t.Errorf("Dropped = %q, want none", launch.Dropped)
	}
	if diags.Len() != 0 {
		t.Errorf("diagnostics written for a clean command: %q", diags.String())
	}

	// No excluded flag name (short or long) may appear.
	for _, forbidden := range []string{
		"--api-key", "-k", "--cwd", "-C", "-p", "--print", "--image",
		"--output-format", "-o", "--resume", "-r", "--continue", "-c",
		"--list-sessions", "-l", "--no-tui", "--github-review",
		"--github-webhook-secret-env", "--github-webhook-addr",
		"--github-webhook-repo", "--subagent-rpc", "--dream", "--dream-dry-run",
		"--version", "-v", "--credential",
	} {
		if slices.Contains(launch.Args, forbidden) {
			t.Errorf("Args carries excluded flag %q: %q", forbidden, launch.Args)
		}
	}
	// No excluded value may appear in any argument.
	for _, secret := range []string{
		"sk-live-canary-0001", "/srv/canary-project", "the canary prompt",
		"/tmp/canary-shot.png", "/tmp/canary-shot-2.png", "stream-json",
		"canary-resume-id", "GH_CANARY_SECRET_ENV", "127.0.0.1:9999",
		"canary/repo", "canary-credential-ref", "/tmp/cfg-prompt-canary.md",
	} {
		for _, arg := range launch.Args {
			if strings.Contains(arg, secret) {
				t.Errorf("Args carries the excluded value %q: %q", secret, launch.Args)
			}
		}
	}

	// The builder is deterministic: two calls produce the identical command (the
	// OSC 7577 record must be byte-stable from frame to frame).
	if again := buildResumeLaunch(opts, exe); !slices.Equal(again.Args, launch.Args) || again.Executable != launch.Executable {
		t.Errorf("buildResumeLaunch is not deterministic: %+v vs %+v", again, launch)
	}

	// End to end: the record encodes with the fake token, is not a clear, and
	// its decoded argv and cwd carry nothing excluded.
	dir := t.TempDir()
	rec := tui.BuildProgramResume(launch.Executable, dir, launch.Args, "live-session-1")
	if rec == nil {
		t.Fatal("tui.BuildProgramResume = nil, want a record")
	}
	seq := ansi.SetProgramResume(resumeTestToken, 4321, time.Unix(1700000000, 0), *rec)
	if seq == "" {
		t.Fatal("x/ansi rejected the whitelisted record")
	}
	if strings.Contains(seq, "clear=1") {
		t.Errorf("the whitelisted record was preceded by a clear: %q", seq)
	}
	argv := decodeResumeArgv(t, seq)
	wantArgv := append([]string{exe}, append(slices.Clone(want), "--resume", "live-session-1")...)
	if !slices.Equal(argv, wantArgv) {
		t.Errorf("encoded argv =\n  %q\nwant\n  %q", argv, wantArgv)
	}
	if !strings.Contains(seq, ":cwd=") {
		t.Errorf("the absolute dir was not encoded: %q", seq)
	}
	for _, arg := range argv {
		for _, secret := range []string{"sk-live-canary-0001", "/srv/canary-project", "canary-", "GH_CANARY"} {
			if strings.Contains(arg, secret) {
				t.Errorf("a canary value reached the encoded report: %q", arg)
			}
		}
	}
}

// TestB2ResumeArgsDefaultsFromRealFlags pins what the real default options
// produce: the pflag default model is openrouter/free and every other flag is
// empty/false, so the record is the executable plus "--model openrouter/free"
// and nothing else — no "--output-format text" (its default), no boolean.
func TestB2ResumeArgsDefaultsFromRealFlags(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	captureDiag(t)

	opts := b2ParseRealFlags(t)
	if opts.model != "openrouter/free" || opts.outputFmt != "text" {
		t.Fatalf("flag defaults changed: model=%q outputFmt=%q (the record assertion below assumes openrouter/free + text)", opts.model, opts.outputFmt)
	}
	exe := filepath.Join(t.TempDir(), "pigo")
	launch := buildResumeLaunch(opts, exe)
	want := []string{"--model", "openrouter/free"}
	if !slices.Equal(launch.Args, want) {
		t.Errorf("default launch Args = %q, want %q", launch.Args, want)
	}
	if len(launch.Dropped) != 0 {
		t.Errorf("Dropped = %q, want none", launch.Dropped)
	}
}

// TestB2ResumeLaunchExecutableWithSpaceAndUnicode covers the executable shapes
// the implementation's tests do not: an absolute path containing spaces and
// non-ASCII text is encodable (x/ansi only rejects invalid UTF-8 and control
// characters), while a control character in the path disables the report with a
// diagnostic and no stderr output.
func TestB2ResumeLaunchExecutableWithSpaceAndUnicode(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	opts := cliOptions{model: "m1"}

	fancy := filepath.Join(t.TempDir(), "my bin", "pigo 工具")
	diags := captureDiag(t)
	launch := buildResumeLaunch(opts, fancy)
	if launch.Executable != fancy {
		t.Fatalf("Executable = %q, want %q (an absolute path with spaces/Unicode is encodable)", launch.Executable, fancy)
	}
	if diags.Len() != 0 {
		t.Errorf("unexpected diag for a valid path: %q", diags.String())
	}
	rec := tui.BuildProgramResume(launch.Executable, t.TempDir(), launch.Args, "sess-1")
	if rec == nil {
		t.Fatal("tui.BuildProgramResume = nil for an absolute path with spaces/Unicode")
	}
	if seq := ansi.SetProgramResume(resumeTestToken, 99, time.Unix(1700000000, 0), *rec); seq == "" {
		t.Error("x/ansi rejected an absolute path with spaces/Unicode")
	}

	// A path the protocol cannot carry disables the report entirely.
	bad := filepath.Join(t.TempDir(), "pi\ngo")
	diags = captureDiag(t)
	launch = buildResumeLaunch(opts, bad)
	if launch.Executable != "" || launch.Args != nil {
		t.Errorf("buildResumeLaunch(%q) = %+v, want a disabled launch", bad, launch)
	}
	if diags.Len() == 0 {
		t.Error("no diagnostic recorded for a disabled resume record")
	}
	if strings.Contains(diags.String(), bad) {
		t.Errorf("the diagnostic echoed the unusable path: %q", diags.String())
	}
}
