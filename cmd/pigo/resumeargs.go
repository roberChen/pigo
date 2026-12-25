// This file implements the safe OSC 7577 resume command for the local TUI
// (spec-acp-osc §6.3): the executable the terminal should run to reopen this
// session and the small whitelist of startup flags that may travel with it.
//
// The command is rebuilt from the resolved cliOptions rather than filtered out
// of os.Args, so a flag is in the report only because it is on the whitelist —
// a new flag is excluded by default. Credentials (--api-key / -k), the launch
// directory (--cwd / -C, which the record's Dir carries instead), one-shot and
// machine-mode flags (-p/--print, --image, --output-format, --resume,
// --continue, --list-sessions, --version) and the internal modes (--no-tui,
// --github-*, --subagent-rpc, --dream*) never enter the command, and neither
// does a credential reference (--credential): none of them is on the whitelist.
//
// A value the report cannot encode (invalid UTF-8 or a control character — a
// multi-line --append-system-prompt, say) drops its whole flag/value pair
// instead of being truncated into a wrong argument, and is recorded through
// diag (silent unless PIGO_DEBUG is set; on stderr only then, because this
// runs before tui.Run installs its diag collector). The executable
// prefers os.Executable()'s absolute path and falls back to the bare name
// "pigo"; a path the protocol cannot name disables the report outright.
package main

import (
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/roberChen/pigo/internal/diag"
)

// resumeLaunch is the OSC 7577 resume command handed to the TUI
// (tui.Options.ResumeExecutable / tui.Options.ResumeArgs).
type resumeLaunch struct {
	// Executable is the running pigo as an absolute path, the bare name "pigo"
	// when os.Executable() could not name it, or "" when the resolved path is
	// unusable for the protocol — an empty Executable disables the report.
	Executable string
	// Args are the whitelisted startup flags, each pair validated; it never
	// includes "--resume <id>" (BuildProgramResume appends that).
	Args []string
	// Dropped names the flags whose pair failed the hygiene check (flag names
	// only, never the values), for diagnostics and tests.
	Dropped []string
}

// buildResumeLaunch builds the resume command from the resolved options and the
// executable to report. It is pure: the same options and executable always
// produce the same command, in the same order, so the OSC 7577 record is
// byte-identical from frame to frame and Bubble Tea only writes it when the
// session changes.
func buildResumeLaunch(opts cliOptions, executable string) resumeLaunch {
	exe := validResumeExecutable(executable)
	if exe == "" {
		// The encoder rejects an unusable executable, which would clear the
		// record anyway; disabling the report reaches the same outcome here.
		if executable != "" {
			diag.Diagf("osc 7577: resume record disabled: unusable executable path")
		}
		return resumeLaunch{}
	}
	args, dropped := resumeStartupArgs(opts)
	return resumeLaunch{Executable: exe, Args: args, Dropped: dropped}
}

// resumeExecutable resolves the program to put in the resume command: the
// running binary's absolute path, or the bare name "pigo" when the OS cannot
// name it (spec-acp-osc §6.3: absolute os.Executable(), falling back to pigo).
func resumeExecutable() string {
	return resolveResumeExecutable(os.Executable)
}

// resolveResumeExecutable is resumeExecutable with its probe injectable so the
// relative-path and failure fallbacks can be tested without replacing the
// process binary.
func resolveResumeExecutable(probe func() (string, error)) string {
	exe, err := probe()
	if err != nil || exe == "" {
		return "pigo"
	}
	if !filepath.IsAbs(exe) {
		abs, err := filepath.Abs(exe)
		if err != nil {
			return "pigo"
		}
		exe = abs
	}
	return exe
}

// validResumeExecutable returns p when the Program Resume Protocol can name it
// — an absolute path or a bare command name (no directory component, not
// starting with "-"), valid UTF-8 with no control characters — and "" otherwise
// (spec-acp-osc §6.3: an unusable ResumeExecutable disables the report).
func validResumeExecutable(p string) string {
	if p == "" || !resumeSafeText(p) {
		return ""
	}
	// The protocol is defined with POSIX paths; x/ansi accepts a leading slash
	// as absolute on every platform, so this check does too.
	if path.IsAbs(p) || filepath.IsAbs(p) {
		return p
	}
	if p[0] == '-' || p != filepath.Base(p) {
		return ""
	}
	return p
}

// resumeStartupArgs rebuilds the safe startup flags from the resolved options.
// Only the flags on the whitelist can appear; a text flag appears only when it
// has a value, a boolean only when it is effectively true. The order is fixed
// (the order of the lists below), so the record does not churn between frames.
func resumeStartupArgs(opts cliOptions) (args []string, dropped []string) {
	args = make([]string, 0, 24)

	// pair adds one flag/value pair, or drops the pair whole.
	pair := func(flag, value string) {
		if value == "" {
			// "Only when it has a value": an empty flag would either be ignored
			// or fail to parse in the resumed process, so it is simply absent.
			return
		}
		if !resumeSafePair(flag, value) {
			// The protocol cannot carry this pair: dropping the flag alone or
			// truncating the value would resume a different session than the one
			// the user left, so both go and the drop is recorded.
			dropped = append(dropped, flag)
			diag.Diagf("osc 7577: dropping %s from the resume command (unencodable value)", flag)
			return
		}
		args = append(args, flag, value)
	}
	// bare adds a boolean flag; its name is checked like any other text so the
	// hygiene rule has no exception, even for constants.
	bare := func(flag string) {
		if !resumeSafeText(flag) {
			dropped = append(dropped, flag)
			diag.Diagf("osc 7577: dropping an unencodable flag from the resume command")
			return
		}
		args = append(args, flag)
	}

	// The model is always included when it has a value: pflag defaults it to
	// openrouter/free and the config layers may replace it, so the record names
	// the model this session actually resolved instead of relying on whatever
	// the config says when the terminal resumes it.
	pair("--model", opts.model)
	pair("--provider", opts.provider)
	pair("--base-url", opts.baseURL)
	pair("--protocol", opts.protocol)
	pair("--thinking-level", opts.thinkingLevel)
	for _, e := range opts.allowedTools {
		pair("--allowed-tools", e)
	}
	for _, e := range opts.disallowedTools {
		pair("--disallowed-tools", e)
	}
	pair("--system-prompt", opts.systemPrompt)
	for _, e := range opts.appendSystemPrompt {
		pair("--append-system-prompt", e)
	}
	for _, e := range opts.promptTemplates {
		pair("--prompt-template", e)
	}
	if opts.noTools {
		bare("--no-tools")
	}
	if opts.noSkills {
		bare("--no-skills")
	}
	if opts.noPromptTemplates {
		bare("--no-prompt-templates")
	}
	if opts.approve {
		bare("--approve")
	}
	return args, dropped
}

// resumeSafePair reports whether a flag name and its value can both travel in a
// resume report.
func resumeSafePair(flag, value string) bool {
	return resumeSafeText(flag) && resumeSafeText(value)
}

// resumeSafeText reports whether s can travel in a resume report: valid UTF-8
// with no control characters (newlines and tabs included).
func resumeSafeText(s string) bool {
	return utf8.ValidString(s) && strings.IndexFunc(s, unicode.IsControl) < 0
}
