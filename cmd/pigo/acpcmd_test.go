// Tests for the `pigo acp` subcommand surface (spec-acp-osc §5): the
// subcommand classifier, the rejected-flag rules, the --read-only-only flag
// surface and the fact that resolveConfigWithChanged honours the subcommand's
// own FlagSet instead of flag.CommandLine.
package main

import (
	"bytes"
	"strings"
	"testing"

	flag "github.com/spf13/pflag"
)

// parseACPFragment parses args with the same flag set runACPSubcommand uses.
func parseACPFragment(t *testing.T, args ...string) (*acpFlags, *flag.FlagSet, error) {
	t.Helper()
	var af acpFlags
	fs := flag.NewFlagSet("acp", flag.ContinueOnError)
	fs.SetOutput(&bytes.Buffer{})
	registerFlags(fs, &af.cliOptions)
	fs.BoolVar(&af.readOnly, "read-only", false, "read-only")
	err := fs.Parse(args)
	return &af, fs, err
}

func TestIsACPSubcommand(t *testing.T) {
	if !isACPSubcommand([]string{"pigo", "acp"}) {
		t.Errorf("`pigo acp` not recognised")
	}
	if isACPSubcommand([]string{"pigo"}) || isACPSubcommand([]string{"pigo", "serve"}) {
		t.Errorf("non-acp argv recognised as acp")
	}
}

func TestACPRejectsInapplicableFlags(t *testing.T) {
	cases := [][]string{
		{"-p", "hello"},
		{"positional", "prompt"},
		{"--resume", "abc"},
		{"--continue"},
		{"--list-sessions"},
		{"--no-tui"},
		{"--image", "shot.png"},
		{"--output-format", "stream-json"},
		{"--github-review"},
		{"--github-webhook-addr", "127.0.0.1:9999"},
		{"--subagent-rpc"},
		{"--dream"},
		{"--dream-dry-run"},
		{"--cwd", "/tmp"},
	}
	for _, args := range cases {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			af, fs, err := parseACPFragment(t, args...)
			if err != nil {
				t.Fatalf("parse %v: %v", args, err)
			}
			// Resolve output-format the way the subcommand does: from the flag.
			if msg := acpRejectedArgs(fs, af.cliOptions); msg == "" {
				t.Errorf("args %v were accepted, want a usage rejection", args)
			}
		})
	}
}

func TestACPAcceptsItsOwnSurface(t *testing.T) {
	cases := [][]string{
		{},
		{"--read-only"},
		{"-m", "deepseek/deepseek-chat"},
		{"--provider", "deepseek"},
		{"--api-key", "k"},
		{"--approve"},
		{"--no-tools"},
		{"--allowed-tools", "read,grep"},
		{"--thinking-level", "high"},
		{"--output-format", "text"},
	}
	for _, args := range cases {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			af, fs, err := parseACPFragment(t, args...)
			if err != nil {
				t.Fatalf("parse %v: %v", args, err)
			}
			if msg := acpRejectedArgs(fs, af.cliOptions); msg != "" {
				t.Errorf("args %v rejected: %s", args, msg)
			}
		})
	}
}

func TestACPReadOnlyFlagIsACPLocal(t *testing.T) {
	af, _, err := parseACPFragment(t, "--read-only")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !af.readOnly {
		t.Errorf("--read-only did not set the flag")
	}
	// --read-only must not exist on the global agent flag surface.
	global := flag.NewFlagSet("pigo", flag.ContinueOnError)
	global.SetOutput(&bytes.Buffer{})
	var opts cliOptions
	registerFlags(global, &opts)
	if global.Lookup("read-only") != nil {
		t.Errorf("--read-only leaked into the global flag surface")
	}
}

func TestACPVersionAndHelp(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := runACPSubcommand([]string{"pigo", "acp", "--version"}, "9.9.9", &out, &errOut); code != 0 {
		t.Errorf("--version exit code = %d, want 0", code)
	}
	if !strings.Contains(out.String(), "9.9.9") {
		t.Errorf("--version output = %q, want the build version", out.String())
	}

	out.Reset()
	errOut.Reset()
	if code := runACPSubcommand([]string{"pigo", "acp", "--help"}, "dev", &out, &errOut); code != 0 {
		t.Errorf("--help exit code = %d, want 0", code)
	}
	if !strings.Contains(errOut.String(), "--read-only") {
		t.Errorf("--help output does not mention --read-only: %q", errOut.String())
	}
	if out.Len() != 0 {
		t.Errorf("--help wrote %q to stdout, want nothing (stdout is JSON-RPC only)", out.String())
	}
}

func TestACPBadArgsExitTwoWithoutProtocol(t *testing.T) {
	var out, errOut bytes.Buffer
	code := runACPSubcommand([]string{"pigo", "acp", "-p", "hi"}, "dev", &out, &errOut)
	if code != 2 {
		t.Errorf("exit code = %d, want 2", code)
	}
	if out.Len() != 0 {
		t.Errorf("stdout = %q, want nothing before the protocol starts", out.String())
	}
	if !strings.Contains(errOut.String(), "not supported") {
		t.Errorf("stderr = %q, want the usage error", errOut.String())
	}
}

func TestResolveConfigWithChangedRespectsSubcommandChanged(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PIGO_HOME", t.TempDir())
	cwd := t.TempDir()
	writeConfigFile(t, "model = \"openrouter/from-file\"\n")

	// Without the flag: the file value wins.
	af, fs, err := parseACPFragment(t)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	opts, _ := resolveConfigWithChanged(af.cliOptions, cwd, nil, fs.Changed)
	if opts.model != "openrouter/from-file" {
		t.Fatalf("model = %q, want the config.toml value", opts.model)
	}

	// With -m on the subcommand's own FlagSet: the flag wins (the global
	// flag.CommandLine never saw it).
	af, fs, err = parseACPFragment(t, "-m", "openrouter/from-flag")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	opts, _ = resolveConfigWithChanged(af.cliOptions, cwd, nil, fs.Changed)
	if opts.model != "openrouter/from-flag" {
		t.Errorf("model = %q, want the CLI flag to win over config.toml", opts.model)
	}
}

// TestACPParseFailuresPrintUsageErrorOnStderr pins spec §5 for the malformed
// invocations that never reach acpRejectedArgs: a flag that takes a value and
// gets none (`-p` at the end of the line) and an unknown flag (`--bogus`) used
// to exit 2 with an empty stderr. They must exit 2, leave stdout empty
// (stdout is JSON-RPC only) and name the parse error plus the one-line usage
// on stderr.
func TestACPParseFailuresPrintUsageErrorOnStderr(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string // a fragment of the parse error itself
	}{
		{"unknown flag", []string{"--bogus"}, "unknown flag"},
		{"missing value", []string{"-p"}, "argument"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			argv := append([]string{"pigo", "acp"}, tc.args...)
			if code := runACPSubcommand(argv, "dev", &out, &errOut); code != 2 {
				t.Errorf("exit code = %d, want 2", code)
			}
			if out.Len() != 0 {
				t.Errorf("stdout = %q, want nothing (stdout is JSON-RPC only)", out.String())
			}
			if errOut.Len() == 0 {
				t.Fatalf("stderr is empty; spec §5 wants a usage error for %v", tc.args)
			}
			got := errOut.String()
			if !strings.Contains(got, "pigo acp:") {
				t.Errorf("stderr = %q, want the `pigo acp:` error prefix", got)
			}
			if !strings.Contains(got, tc.want) {
				t.Errorf("stderr = %q, want the parse error (containing %q)", got, tc.want)
			}
			if !strings.Contains(got, acpUsageLine) {
				t.Errorf("stderr = %q, want the one-line usage %q", got, acpUsageLine)
			}
		})
	}

	// The valued form never reaches the parse branch: it still gets the
	// acpRejectedArgs message (`--print` is not part of the ACP surface).
	var out, errOut bytes.Buffer
	if code := runACPSubcommand([]string{"pigo", "acp", "-p", "hi"}, "dev", &out, &errOut); code != 2 {
		t.Errorf("-p hi exit code = %d, want 2", code)
	}
	if out.Len() != 0 {
		t.Errorf("-p hi stdout = %q, want nothing", out.String())
	}
	if got := errOut.String(); !strings.Contains(got, "not supported") || !strings.Contains(got, acpUsageLine) {
		t.Errorf("-p hi stderr = %q, want the rejected-flag message plus the usage line", got)
	}
}
