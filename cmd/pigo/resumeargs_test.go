// This file implements the unit tests for the safe OSC 7577 resume command
// (cmd/pigo/resumeargs.go, spec-acp-osc §6.3/§7 B2/§8.2): every flag on the
// whitelist, every excluded flag, the hygiene rule that drops an unencodable
// flag/value pair whole (and records it through diag — the test routes the
// sink to a buffer, so nothing reaches stderr here), the
// executable resolution/validation, and an end-to-end pass from the whitelist
// builder into tui.BuildProgramResume and the x/ansi encoder with a fake token.
//
// Hermetic: PIGO_HOME in a temp dir, diag routed to a buffer that is restored
// afterwards, no network, no terminal. The signer token is a literal fake; the
// real OSC7577_TOKEN is never read or written.
package main

import (
	"bytes"
	"encoding/base64"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/roberChen/pigo/internal/cli/tui"
	"github.com/roberChen/pigo/internal/diag"
)

// resumeTestToken is a literal fake used only with ansi.SetProgramResume.
const resumeTestToken = "cmd-fake-resume-token"

// captureDiag routes diag's sink into a buffer for the duration of the test and
// restores the process default afterwards. Nothing is written to stderr.
func captureDiag(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	diag.Install(&buf)
	t.Cleanup(func() { diag.Install(nil) })
	return &buf
}

// TestResumeStartupArgsWhitelist pins the full whitelist in its fixed order and
// proves that every excluded flag (and its value) stays out of the command even
// when the options carry it.
func TestResumeStartupArgsWhitelist(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	diags := captureDiag(t)

	opts := cliOptions{
		// Whitelisted text flags, each with a value.
		model:              "deepseek/deepseek-chat",
		provider:           "deepseek",
		baseURL:            "https://api.example.com",
		protocol:           "openai",
		thinkingLevel:      "high",
		allowedTools:       []string{"read", "bash"},
		disallowedTools:    []string{"write"},
		systemPrompt:       "be brief",
		appendSystemPrompt: []string{"rule one", "rule two"},
		promptTemplates:    []string{"/tmp/p1.md", "/tmp/p2.md"},
		// Whitelisted booleans, all on.
		noTools:           true,
		noSkills:          true,
		noPromptTemplates: true,
		approve:           true,
		// Everything that must never travel.
		apiKey:                 "sk-secret-value",
		cwd:                    "/srv/project",
		prompt:                 "do the secret thing",
		images:                 []string{"/tmp/shot.png"},
		outputFmt:              "stream-json",
		resumeID:               "prev-session",
		continueLast:           true,
		listSessions:           true,
		noTUI:                  true,
		githubReview:           true,
		githubWebhookSecretEnv: "GH_SECRET_ENV",
		githubWebhookAddr:      "127.0.0.1:9999",
		githubWebhookRepo:      "owner/repo",
		subagentRPC:            true,
		dream:                  true,
		dreamDryRun:            true,
		showVersion:            true,
		credentialRef:          "cred-ref",
		configPrompts:          []string{"/tmp/from-config.md"},
	}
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
		"--allowed-tools", "bash",
		"--disallowed-tools", "write",
		"--system-prompt", "be brief",
		"--append-system-prompt", "rule one",
		"--append-system-prompt", "rule two",
		"--prompt-template", "/tmp/p1.md",
		"--prompt-template", "/tmp/p2.md",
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
		t.Errorf("diagnostics written for a clean whitelist: %q", diags.String())
	}

	// Belt and braces: no excluded flag name and no excluded value appears
	// anywhere in the command.
	for _, forbidden := range []string{
		"--api-key", "-k", "--cwd", "-C", "-p", "--print", "--image",
		"--output-format", "--resume", "--continue", "--list-sessions",
		"--no-tui", "--github-review", "--github-webhook-secret-env",
		"--github-webhook-addr", "--github-webhook-repo", "--subagent-rpc",
		"--dream", "--dream-dry-run", "--version", "--credential",
		"--system-prompt\n",
	} {
		if slices.Contains(launch.Args, forbidden) {
			t.Errorf("Args carries excluded flag %q: %q", forbidden, launch.Args)
		}
	}
	for _, forbidden := range []string{
		"sk-secret-value", "/srv/project", "do the secret thing", "/tmp/shot.png",
		"stream-json", "prev-session", "GH_SECRET_ENV", "127.0.0.1:9999",
		"owner/repo", "cred-ref", "/tmp/from-config.md",
	} {
		for _, arg := range launch.Args {
			if strings.Contains(arg, forbidden) {
				t.Errorf("Args carries the excluded value %q: %q", forbidden, launch.Args)
			}
		}
	}
}

// TestResumeStartupArgsOmittedWhenEmptyOrFalse covers the "only when it has a
// value" / "only when true" halves: empty text flags and false booleans are
// absent, not present with empty values.
func TestResumeStartupArgsOmittedWhenEmptyOrFalse(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	captureDiag(t)

	args, dropped := resumeStartupArgs(cliOptions{})
	if len(args) != 0 || len(dropped) != 0 {
		t.Errorf("empty options: args = %q, dropped = %q, want both empty", args, dropped)
	}

	// Repeatable flags with no elements add nothing; an empty element adds no
	// empty pair either.
	args, dropped = resumeStartupArgs(cliOptions{
		allowedTools:       []string{""},
		appendSystemPrompt: nil,
		promptTemplates:    []string{""},
	})
	if len(args) != 0 || len(dropped) != 0 {
		t.Errorf("empty repeatable elements: args = %q, dropped = %q, want both empty", args, dropped)
	}

	// Only the model: the pflag default is openrouter/free and the config
	// layers may replace it, so a non-empty model is always reported.
	args, _ = resumeStartupArgs(cliOptions{model: "openrouter/free"})
	if want := []string{"--model", "openrouter/free"}; !slices.Equal(args, want) {
		t.Errorf("args = %q, want %q", args, want)
	}
}

// TestResumeStartupArgsDropsUnsafePairs pins the hygiene rule (Kimi F-13 in the
// spec): a flag/value pair whose name or value is invalid UTF-8 or contains a
// control character (newline, tab, ESC, …) is dropped whole — never truncated —
// the rest of the command survives, and the drop is recorded through diag with
// the flag name only (the value is never echoed).
func TestResumeStartupArgsDropsUnsafePairs(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	diags := captureDiag(t)

	opts := cliOptions{
		model:              "m1",
		systemPrompt:       "line1\nline2",
		appendSystemPrompt: []string{"safe rule", "bad\ttab", "bad\x1b[31m", "bad\xffutf8"},
		allowedTools:       []string{"read", "ba\nsh"},
		disallowedTools:    []string{"wri\nte"},
		promptTemplates:    []string{"/tmp/ok.md", "/tmp/bad\n.md"},
		noTools:            true,
		approve:            true,
	}
	args, dropped := resumeStartupArgs(opts)

	wantArgs := []string{
		"--model", "m1",
		"--allowed-tools", "read",
		"--append-system-prompt", "safe rule",
		"--prompt-template", "/tmp/ok.md",
		"--no-tools",
		"--approve",
	}
	if !slices.Equal(args, wantArgs) {
		t.Errorf("args =\n  %q\nwant\n  %q", args, wantArgs)
	}
	wantDropped := []string{
		"--allowed-tools",
		"--disallowed-tools",
		"--system-prompt",
		"--append-system-prompt",
		"--append-system-prompt",
		"--append-system-prompt",
		"--prompt-template",
	}
	if !slices.Equal(dropped, wantDropped) {
		t.Errorf("dropped = %q, want %q", dropped, wantDropped)
	}

	// No safe arg carries a control character or invalid UTF-8, and no bad
	// value was truncated into a shorter one.
	for _, arg := range args {
		if !resumeSafeText(arg) {
			t.Errorf("args still carries an unencodable element: %q", arg)
		}
		for _, bad := range []string{"line1", "bad\ttab", "\x1b", "ba\nsh", "wri\nte", "/tmp/bad"} {
			if strings.Contains(arg, bad) {
				t.Errorf("a dropped value leaked into the command: %q", arg)
			}
		}
	}

	// diag recorded one line per dropped pair, naming the flag and never the
	// value (the value could be a system prompt or a path).
	captured := diags.String()
	lines := strings.Split(strings.TrimSpace(captured), "\n")
	if len(lines) != len(wantDropped) {
		t.Errorf("diag wrote %d lines, want %d (one per dropped pair): %q", len(lines), len(wantDropped), captured)
	}
	for _, wantFlag := range []string{"--system-prompt", "--allowed-tools", "--disallowed-tools", "--append-system-prompt", "--prompt-template"} {
		if !strings.Contains(captured, wantFlag) {
			t.Errorf("diag does not name the dropped flag %q: %q", wantFlag, captured)
		}
	}
	for _, leaked := range []string{"line1", "line2", "bad\ttab", "ba\nsh", "wri\nte", "/tmp/bad"} {
		if strings.Contains(captured, leaked) {
			t.Errorf("diag leaked a dropped value %q: %q", leaked, captured)
		}
	}
}

// TestBuildResumeLaunchExecutable covers the executable half: an absolute path
// or a bare name is accepted, anything the protocol cannot name disables the
// report (Executable == "", no args), and the reason is recorded through diag.
func TestBuildResumeLaunchExecutable(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	opts := cliOptions{model: "m1"}

	for _, ok := range []string{filepath.Join(t.TempDir(), "pigo"), "pigo"} {
		diags := captureDiag(t)
		launch := buildResumeLaunch(opts, ok)
		if launch.Executable != ok {
			t.Errorf("buildResumeLaunch(%q): Executable = %q, want %q", ok, launch.Executable, ok)
		}
		if want := []string{"--model", "m1"}; !slices.Equal(launch.Args, want) {
			t.Errorf("buildResumeLaunch(%q): Args = %q, want %q", ok, launch.Args, want)
		}
		if diags.Len() != 0 {
			t.Errorf("buildResumeLaunch(%q): unexpected diag %q", ok, diags.String())
		}
		diag.Install(nil)
	}

	for _, bad := range []string{"./pigo", "bin/pigo", "-pigo", "pi\ngo", "pi\xffgo", "pigo\t"} {
		diags := captureDiag(t)
		launch := buildResumeLaunch(opts, bad)
		if launch.Executable != "" {
			t.Errorf("buildResumeLaunch(%q): Executable = %q, want empty (report disabled)", bad, launch.Executable)
		}
		if launch.Args != nil {
			t.Errorf("buildResumeLaunch(%q): Args = %q, want none when the report is disabled", bad, launch.Args)
		}
		if !strings.Contains(diags.String(), "disabling the resume record") && !strings.Contains(diags.String(), "resume record disabled") {
			t.Errorf("buildResumeLaunch(%q): no diag line recorded: %q", bad, diags.String())
		}
		diag.Install(nil)
	}

	// An empty executable is the explicit "do not report" input: no diag.
	diags := captureDiag(t)
	if launch := buildResumeLaunch(opts, ""); launch.Executable != "" || launch.Args != nil {
		t.Errorf("buildResumeLaunch(\"\"): %+v, want a disabled launch", launch)
	}
	if diags.Len() != 0 {
		t.Errorf("buildResumeLaunch(\"\"): unexpected diag %q", diags.String())
	}
}

// TestValidResumeExecutable pins the validation rule itself (absolute path or
// bare command name, valid UTF-8, no control characters).
func TestValidResumeExecutable(t *testing.T) {
	abs := filepath.Join(t.TempDir(), "bin", "pigo")
	for _, ok := range []string{abs, "pigo", "pigo.exe"} {
		if got := validResumeExecutable(ok); got != ok {
			t.Errorf("validResumeExecutable(%q) = %q, want %q", ok, got, ok)
		}
	}
	for _, bad := range []string{
		"",
		"./pigo",
		"bin/pigo",
		"../pigo",
		"-k",
		"-pigo",
		"pi\ngo",
		"pigo\t",
		"pigo\x1b[31m",
		"pi\xffgo",
	} {
		if got := validResumeExecutable(bad); got != "" {
			t.Errorf("validResumeExecutable(%q) = %q, want \"\"", bad, got)
		}
	}
}

// TestResolveResumeExecutable pins the fallbacks: the probe's absolute path is
// used as is, a relative one is made absolute, and a failure or an empty result
// falls back to the bare name "pigo" (spec-acp-osc §6.3).
func TestResolveResumeExecutable(t *testing.T) {
	abs := filepath.Join(t.TempDir(), "pigo")
	cases := []struct {
		name  string
		probe func() (string, error)
		want  string
	}{
		{"absolute", func() (string, error) { return abs, nil }, abs},
		{"probe error", func() (string, error) { return "", errors.New("no /proc") }, "pigo"},
		{"empty path", func() (string, error) { return "", nil }, "pigo"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveResumeExecutable(tc.probe); got != tc.want {
				t.Errorf("resolveResumeExecutable = %q, want %q", got, tc.want)
			}
		})
	}

	t.Run("relative path made absolute", func(t *testing.T) {
		got := resolveResumeExecutable(func() (string, error) { return "relative/pigo", nil })
		if !filepath.IsAbs(got) {
			t.Errorf("resolveResumeExecutable(relative) = %q, want an absolute path", got)
		}
		if !strings.HasSuffix(got, filepath.Join("relative", "pigo")) {
			t.Errorf("resolveResumeExecutable(relative) = %q, want it to end with relative/pigo", got)
		}
	})

	t.Run("real probe", func(t *testing.T) {
		// Under `go test` os.Executable names the test binary: an absolute,
		// encodable path.
		got := resumeExecutable()
		if !filepath.IsAbs(got) {
			t.Errorf("resumeExecutable() = %q, want an absolute path", got)
		}
		if validResumeExecutable(got) == "" {
			t.Errorf("resumeExecutable() = %q, which the protocol rejects", got)
		}
		if strings.Contains(got, "\x00") || !resumeSafeText(got) {
			t.Errorf("resumeExecutable() = %q is not safe text", got)
		}
	})
}

// TestResumeArgsNeverCarryResumeID pins that "--resume <id>" is the renderer's
// addition from the live session id, never part of the whitelisted startup
// flags — even when the launch itself was a --resume/--continue.
func TestResumeArgsNeverCarryResumeID(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	captureDiag(t)

	opts := cliOptions{model: "m1", resumeID: "old-session", continueLast: true}
	launch := buildResumeLaunch(opts, filepath.Join(t.TempDir(), "pigo"))
	if slices.Contains(launch.Args, "--resume") || slices.Contains(launch.Args, "--continue") {
		t.Errorf("Args carries a resume selector: %q", launch.Args)
	}
	if slices.Contains(launch.Args, "old-session") {
		t.Errorf("Args carries the launched session id: %q", launch.Args)
	}

	// The TUI appends it exactly once from the live session.
	rec := tui.BuildProgramResume(launch.Executable, t.TempDir(), launch.Args, "live-session")
	if rec == nil {
		t.Fatal("tui.BuildProgramResume = nil, want a record")
	}
	n := 0
	for _, a := range rec.Args {
		if a == "--resume" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("record carries --resume %d times, want 1: %q", n, rec.Args)
	}
	if last := rec.Args[len(rec.Args)-2:]; last[0] != "--resume" || last[1] != "live-session" {
		t.Errorf("record does not end with --resume live-session: %q", rec.Args)
	}
}

// TestResumeArgsFilteredStillReportable is the end-to-end half of the hygiene
// rule required by spec-acp-osc §7 B2: a multi-line --append-system-prompt (and
// any other unencodable pair) is dropped by the cmd/pigo constructor, and the
// filtered command still encodes as a report — the dropping of one pair must not
// turn the whole record into a clear. The x/ansi encoder is called with a fake
// token; the real OSC7577_TOKEN is never consulted.
func TestResumeArgsFilteredStillReportable(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	diags := captureDiag(t)

	opts := cliOptions{
		model:              "m1",
		systemPrompt:       "multi\nline system prompt",
		appendSystemPrompt: []string{"multi\nline append", "single line rule"},
		allowedTools:       []string{"read"},
		noTools:            false,
	}
	exe := filepath.Join(t.TempDir(), "pigo")
	launch := buildResumeLaunch(opts, exe)
	if launch.Executable != exe {
		t.Fatalf("Executable = %q, want %q", launch.Executable, exe)
	}
	want := []string{"--model", "m1", "--allowed-tools", "read", "--append-system-prompt", "single line rule"}
	if !slices.Equal(launch.Args, want) {
		t.Fatalf("Args = %q, want %q", launch.Args, want)
	}
	if len(launch.Dropped) != 2 {
		t.Errorf("Dropped = %q, want the two unencodable pairs", launch.Dropped)
	}
	if diags.Len() == 0 {
		t.Error("no diagnostic recorded for the dropped pairs")
	}

	dir := t.TempDir()
	rec := tui.BuildProgramResume(launch.Executable, dir, launch.Args, "sess-1")
	if rec == nil {
		t.Fatal("tui.BuildProgramResume = nil after filtering; dropping a pair must not clear the whole record")
	}
	seq := ansi.SetProgramResume(resumeTestToken, 1234, time.Unix(1700000000, 0), *rec)
	if seq == "" {
		t.Fatal("x/ansi rejected the filtered record")
	}
	if strings.Contains(seq, "clear=1") {
		t.Errorf("the filtered record was reported with a clear: %q", seq)
	}
	// Decode the argv x/ansi encoded and check it carries no unencodable value
	// and no truncated fragment of the dropped ones.
	argv := decodeResumeArgv(t, seq)
	wantArgv := append([]string{exe}, append(want, "--resume", "sess-1")...)
	if !slices.Equal(argv, wantArgv) {
		t.Errorf("encoded argv = %q, want %q", argv, wantArgv)
	}
	for _, arg := range argv {
		for _, bad := range []string{"multi", "line append", "line2"} {
			if strings.Contains(arg, bad) {
				t.Errorf("a dropped value reached the encoded report: %q", arg)
			}
		}
	}
}

// decodeResumeArgv pulls the base64-encoded argv out of an OSC 7577 report.
func decodeResumeArgv(t *testing.T, seq string) []string {
	t.Helper()
	body := strings.TrimSuffix(strings.TrimPrefix(seq, "\x1b]7577;"), "\x07")
	for _, field := range strings.Split(body, ":") {
		key, value, ok := strings.Cut(field, "=")
		if !ok || key != "argv" {
			continue
		}
		var argv []string
		for _, enc := range strings.Split(value, ",") {
			dec, err := base64.StdEncoding.DecodeString(enc)
			if err != nil {
				t.Fatalf("argv element %q is not base64: %v", enc, err)
			}
			argv = append(argv, string(dec))
		}
		return argv
	}
	t.Fatalf("no argv field in %q", seq)
	return nil
}
