// This file implements the terminal-facing program resume report (OSC 7577,
// Program Resume Protocol): the command a terminal can run to reopen the
// session this TUI is showing, derived from the front-end's own options and
// the host's persisted-session state (spec-acp-osc §6.3/§6.4).
//
// The record is a command line, not a transcript: the executable is pigo
// itself, the arguments are the small safe subset cmd/pigo whitelists, and the
// directory is the launch cwd. No credential, no one-shot flag and no internal
// flag may reach it, and every string is re-checked here (valid UTF-8, no
// control characters, protocol-shaped executable) because x/ansi refuses to
// encode a report it cannot validate: one bad argument would make the whole
// record unencodable and the renderer would clear it instead of reporting it.
// cmd/pigo drops an unsafe flag/value pair before it gets this far; returning
// nil here is the last line of defence for any other caller, and it deliberately
// drops the whole command rather than a single argument — removing one element
// could leave a flag without its value and resume a different session.
//
// The report is a pure function of the Model and two O(1) host reads, so View
// calls it on every frame; it does no work proportional to the transcript.
// Bubble Tea compares the record by value (Dir + Args, cursed_renderer.go), so
// the fresh slice per frame costs no extra terminal traffic.
package tui

import (
	"path"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
)

// BuildProgramResume assembles the OSC 7577 record for one frame:
//
//	Args = [executable] + args + ["--resume", sessionID]
//	Dir  = dir when it is an absolute path, "" otherwise (the terminal picks one)
//
// It returns nil — meaning "nothing reportable", which the renderer turns into
// a clear — when the executable is neither an absolute path nor a bare command
// name, when the session id is empty, or when the executable, the session id or
// any argument is invalid UTF-8 or contains a control character. The caller's
// args slice is never mutated or aliased.
func BuildProgramResume(executable string, dir string, args []string, sessionID string) *tea.ProgramResume {
	if sessionID == "" || !validResumeText(sessionID) || !validResumeName(executable) {
		return nil
	}
	// A new slice on purpose: Options.ResumeArgs is read again on the next frame,
	// and the record must be immutable once handed to the renderer.
	argv := make([]string, 0, len(args)+3)
	argv = append(argv, executable)
	for _, a := range args {
		if !validResumeText(a) {
			// See the file comment: drop the whole command, never one argument.
			return nil
		}
		argv = append(argv, a)
	}
	argv = append(argv, "--resume", sessionID)
	// The protocol requires an absolute directory or none at all. An absolute
	// path that cannot be encoded is omitted rather than allowed to poison the
	// record: the terminal then picks the directory.
	resumeDir := ""
	if dir != "" && filepath.IsAbs(dir) && validResumeText(dir) {
		resumeDir = dir
	}
	return &tea.ProgramResume{Args: argv, Dir: resumeDir}
}

// programResume maps the model's state to the OSC 7577 record for this frame,
// or nil when there is none to report. All five conditions must hold
// (spec-acp-osc §6.3):
//
//  1. the model is not quitting — a normal exit clears the record so the
//     terminal does not offer to restart a TUI the user just left;
//  2. there is a host (the pure-rendering test model has none);
//  3. Options.ResumeExecutable is set — only the local TUI injects one, so a
//     remote attach reports OSC 7501 alone;
//  4. the host has a resume hint — it names the session file, so the session has
//     been persisted (or a title-only seed created it); a fresh session that has
//     not written a turn has nothing to reopen;
//  5. the published snapshot carries a session id — /new and /resume change it
//     with the session, so the record follows the switch.
//
// It is read-only: no state is modified, no SubAgentsSnapshot() is sampled, no
// diagnostic is emitted (View runs it every frame) and the OSC7577_TOKEN is
// never read — the renderer owns the token.
func (m Model) programResume() *tea.ProgramResume {
	if m.quitting {
		return nil
	}
	if m.h == nil {
		return nil
	}
	if m.opts.ResumeExecutable == "" {
		return nil
	}
	if m.h.ResumeHint() == "" {
		return nil
	}
	id := m.h.Snapshot().Session.ID
	if id == "" {
		return nil
	}
	return BuildProgramResume(m.opts.ResumeExecutable, m.cwd, m.opts.ResumeArgs, id)
}

// validResumeName reports whether the Program Resume Protocol can name this
// executable: an absolute path (POSIX or platform) or a bare command name with
// no directory component that does not start with "-". It mirrors x/ansi's
// validProgramResumeName so pigo never hands the renderer a value the encoder
// would reject.
func validResumeName(name string) bool {
	if name == "" || !validResumeText(name) {
		return false
	}
	// The protocol is defined with POSIX paths; x/ansi treats a leading slash as
	// absolute on every platform, so pigo does too.
	if path.IsAbs(name) || filepath.IsAbs(name) {
		return true
	}
	return name[0] != '-' && name == filepath.Base(name)
}

// validResumeText reports whether s can travel in a resume report: valid UTF-8
// with no control characters (newlines, tabs and ESC included — a multi-line
// value or a pasted escape sequence must never be encoded, let alone sent).
func validResumeText(s string) bool {
	return utf8.ValidString(s) && strings.IndexFunc(s, unicode.IsControl) < 0
}
