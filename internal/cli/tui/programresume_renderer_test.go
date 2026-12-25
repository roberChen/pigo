package tui

// This file implements the renderer-level OSC 7577 tests for spec-acp-osc §7 B2
// and §8.2: a real Bubble Tea Program drives the real Model and the bytes that
// reach the output are parsed, so the assertions are about what the terminal
// receives (report / update / clear / clear+report) rather than about the
// fields on a View.
//
// The output is a plain buffer with tea.WithInput(nil) and tea.WithOutput(&buf):
// Bubble Tea still uses the cursed renderer (the nil renderer is only installed
// by WithoutRenderer), so the OSC sequences written are the ones a terminal
// would receive. The signer token is a fake one injected through
// tea.WithEnvironment; OSC7577_TOKEN is never read from (or written to) the
// process environment by pigo or by these tests — the MAC of every parsed
// sequence is recomputed with the fake token, which is what proves the renderer
// signed with the injected value.

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// prFakeToken is the only resume-signing token these tests know about. It is
// handed to the renderer through tea.WithEnvironment, never through the process
// environment.
const prFakeToken = "b2-fake-resume-token"

// prSequence is one OSC 7577 record parsed out of the output buffer.
type prSequence struct {
	raw   string   // the full sequence, ESC ] 7577 ; ... BEL
	body  string   // pid=..:time=..:... (no prefix, no BEL)
	clear bool     // the clear form (clear=1)
	argv  []string // decoded argv of a report
	cwd   string   // decoded cwd of a report (empty when omitted)
	mac   string   // the signature
}

// parseResumeSequences extracts every OSC 7577 sequence from out, in order.
func parseResumeSequences(out string) []prSequence {
	const prefix = "\x1b]7577;"
	var seqs []prSequence
	for i := 0; ; {
		at := strings.Index(out[i:], prefix)
		if at < 0 {
			break
		}
		start := i + at
		end := strings.IndexByte(out[start:], '\x07')
		if end < 0 {
			break
		}
		raw := out[start : start+end+1]
		body := out[start+len(prefix) : start+end]
		seq := prSequence{raw: raw, body: body}
		for _, field := range strings.Split(body, ":") {
			key, value, ok := strings.Cut(field, "=")
			if !ok {
				continue
			}
			switch key {
			case "clear":
				seq.clear = value == "1"
			case "mac":
				seq.mac = value
			case "cwd":
				if dec, err := base64.StdEncoding.DecodeString(value); err == nil {
					seq.cwd = string(dec)
				}
			case "argv":
				for _, enc := range strings.Split(value, ",") {
					dec, err := base64.StdEncoding.DecodeString(enc)
					if err != nil {
						break
					}
					seq.argv = append(seq.argv, string(dec))
				}
			}
		}
		seqs = append(seqs, seq)
		i = start + end + 1
	}
	return seqs
}

// prVerifyMAC recomputes a sequence's signature with token and fails the test
// if it does not match. This is the proof that the renderer signed with the
// fake token injected via tea.WithEnvironment rather than with anything from
// the real environment.
func prVerifyMAC(t *testing.T, seq prSequence, token string) {
	t.Helper()
	at := strings.LastIndex(seq.body, ":mac=")
	if at < 0 {
		t.Fatalf("sequence has no mac: %q", seq.raw)
	}
	sum := sha256.Sum256([]byte(seq.body[:at] + ":" + token))
	if want := hex.EncodeToString(sum[:]); seq.mac != want {
		t.Errorf("mac = %q, want %q signed with the injected token", seq.mac, want)
	}
}

// prWait polls out until pred accepts the parsed OSC 7577 sequences.
func prWait(t *testing.T, out *programStatusBuffer, done <-chan error, what string, pred func([]prSequence) bool) []prSequence {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if seqs := parseResumeSequences(out.String()); pred(seqs) {
			return seqs
		}
		select {
		case err := <-done:
			t.Fatalf("Run returned (err=%v) before %s; output: %q", err, what, out.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never reached the output within 10s; output: %q", what, out.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// prWaitOutput polls out until it contains want.
func prWaitOutput(t *testing.T, out *programStatusBuffer, done <-chan error, what, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(out.String(), want) {
		select {
		case err := <-done:
			t.Fatalf("Run returned (err=%v) before %s; output: %q", err, what, out.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never reached the output within 10s; output: %q", what, out.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// prStart launches the real Model in a real (headless) tea.Program with the
// fake resume token in the renderer's environment.
func prStart(m Model, out *programStatusBuffer) (*tea.Program, <-chan error) {
	p := tea.NewProgram(programStatusDriver{m: m},
		tea.WithInput(nil),
		tea.WithOutput(out),
		tea.WithWindowSize(100, 30),
		tea.WithEnvironment([]string{"TERM=xterm-256color", ansi.ProgramResumeTokenEnv + "=" + prFakeToken}),
	)
	done := make(chan error, 1)
	go func() {
		_, err := p.Run()
		done <- err
	}()
	return p, done
}

// prFinish waits for Run to return and returns its error.
func prFinish(t *testing.T, p *tea.Program, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		p.Kill()
		t.Fatal("Run did not return within 10s")
		return nil
	}
}

// prSatisfiedModel builds the model shape a local launch produces: a host whose
// session is persisted, the injectable executable and one whitelisted flag.
func prSatisfiedModel(t *testing.T) (Model, *fakeHost, string) {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	exe := filepath.Join(t.TempDir(), "bin", "pigo")
	host := prHost(t, "pigo --resume sess-1", "sess-1")
	m := prModel(t, Options{ResumeExecutable: exe, ResumeArgs: []string{"--model", "m1"}}, host)
	return m, host, exe
}

// TestProgramResumeRendererReportsSwitchesAndClears drives a real Program
// through report → session switch → normal quit, and asserts the OSC 7577
// sequence the renderer writes for each: the first report names the absolute
// executable, the whitelisted flag and "--resume sess-1" with the absolute cwd;
// the switch rewrites the record with the new id; quitting clears it (clear=1),
// after the done status and before the alt screen is left.
func TestProgramResumeRendererReportsSwitchesAndClears(t *testing.T) {
	m, host, exe := prSatisfiedModel(t)
	cwd := m.cwd
	if !filepath.IsAbs(cwd) {
		t.Fatalf("model cwd %q is not absolute; the Dir assertion would be vacuous", cwd)
	}

	var out programStatusBuffer
	p, done := prStart(m, &out)

	want1 := []string{exe, "--model", "m1", "--resume", "sess-1"}
	seqs := prWait(t, &out, done, "the first resume report", func(ss []prSequence) bool {
		return len(ss) == 1 && !ss[0].clear && slices.Equal(ss[0].argv, want1)
	})
	if seqs[0].cwd != cwd {
		t.Errorf("report cwd = %q, want the absolute cwd %q", seqs[0].cwd, cwd)
	}
	prVerifyMAC(t, seqs[0], prFakeToken)

	// Session switch (/resume sess-2): the record is rewritten with the new id.
	p.Send(programStatusStep{apply: func(*Model) {
		host.hint = "pigo --resume sess-2"
		host.snapshot.Session.ID = "sess-2"
	}})
	want2 := []string{exe, "--model", "m1", "--resume", "sess-2"}
	seqs = prWait(t, &out, done, "the switched resume report", func(ss []prSequence) bool {
		return len(ss) == 2 && !ss[1].clear && slices.Equal(ss[1].argv, want2)
	})
	prVerifyMAC(t, seqs[1], prFakeToken)

	// Normal exit (Ctrl+D / /quit): quitting is set, the final View reports done
	// and clears the record.
	p.Send(programStatusStep{apply: func(m *Model) { m.quitting = true }, quit: true})
	if err := prFinish(t, p, done); err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}

	seqs = parseResumeSequences(out.String())
	if len(seqs) != 3 {
		t.Fatalf("got %d OSC 7577 sequences, want 3 (report, report, clear): %+v", len(seqs), seqs)
	}
	if !seqs[2].clear {
		t.Errorf("the last sequence is not a clear: %+v", seqs[2])
	}
	if len(seqs[2].argv) != 0 {
		t.Errorf("the clear sequence carries argv %q", seqs[2].argv)
	}
	prVerifyMAC(t, seqs[2], prFakeToken)

	output := out.String()
	doneSeq := programStatusSequence(tea.ProgramStateDone, "", programStatusMsgClosed)
	if !strings.Contains(output, doneSeq) {
		t.Errorf("state=done was not written before exit: %q", output)
	}
	if doneAt, exitAt := strings.Index(output, doneSeq), strings.Index(output, ansi.ResetModeAltScreenSaveCursor); exitAt >= 0 && doneAt > exitAt {
		t.Errorf("state=done (offset %d) was written after leaving the alt screen (offset %d)", doneAt, exitAt)
	}
	if clearAt, reportAt := strings.LastIndex(output, seqs[2].raw), strings.LastIndex(output, seqs[1].raw); clearAt < reportAt {
		t.Errorf("the clear (offset %d) was written before the last report (offset %d)", clearAt, reportAt)
	}
}

// TestProgramResumeRendererDoesNotRepeatAndSurvivesQuitMsg covers two related
// renderer facts:
//
//   - an unchanged record is not re-sent on every frame: Bubble Tea compares
//     ProgramResume by value (Dir + Args), so the fresh slice programResume
//     builds each frame writes no extra terminal traffic even while the frame
//     content and the OSC 7501 status change;
//   - the SIGTERM path (spec-acp-osc §6.3): Bubble Tea turns SIGTERM into a
//     QuitMsg in the event loop before Update sees it, so the model never
//     observes quitting; the final View still carries the record, no clear is
//     written and the terminal keeps what it can resume after a restart.
func TestProgramResumeRendererDoesNotRepeatAndSurvivesQuitMsg(t *testing.T) {
	m, _, exe := prSatisfiedModel(t)
	var out programStatusBuffer
	p, done := prStart(m, &out)

	want := []string{exe, "--model", "m1", "--resume", "sess-1"}
	prWait(t, &out, done, "the first resume report", func(ss []prSequence) bool {
		return len(ss) == 1 && !ss[0].clear && slices.Equal(ss[0].argv, want)
	})

	// A status transition re-renders the frame but must not re-send the record.
	p.Send(programStatusStep{apply: func(m *Model) { m.running = true }})
	prWaitOutput(t, &out, done, "the working status", programStatusSequence(tea.ProgramStateWorking, "", programStatusMsgWorking))
	p.Send(programStatusStep{apply: func(m *Model) { m.running = false }})
	prWaitOutput(t, &out, done, "the idle status", programStatusSequence(tea.ProgramStateIdle, "", programStatusMsgReady))

	if seqs := parseResumeSequences(out.String()); len(seqs) != 1 {
		t.Errorf("the unchanged record was re-sent: got %d OSC 7577 sequences, want 1: %+v", len(seqs), seqs)
	}

	// SIGTERM path: QuitMsg reaches the event loop directly, Update is never
	// called for it (bubbletea tea.go), quitting stays false.
	p.Send(tea.QuitMsg{})
	if err := prFinish(t, p, done); err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}
	output := out.String()
	if strings.Contains(output, "clear=1") {
		t.Errorf("the SIGTERM-like QuitMsg path wrote a clear: %q", output)
	}
	seqs := parseResumeSequences(output)
	if len(seqs) != 1 || seqs[0].clear || !slices.Equal(seqs[0].argv, want) {
		t.Errorf("after QuitMsg the record is not the last report: %+v", seqs)
	}
	// The model-level half of the same contract: the quitting flag (which only
	// the user's own quit paths set) is what clears the record.
	m.quitting = true
	if v := m.View(); v.ProgramResume != nil {
		t.Errorf("quitting View().ProgramResume = %+v, want nil", v.ProgramResume)
	}
	m.quitting = false
	if v := m.View(); v.ProgramResume == nil {
		t.Error("non-quitting View().ProgramResume = nil, want the retained record")
	}
}

// TestProgramResumeRendererLimitBoundaries pins the documented x/ansi size
// limits (spec-acp-osc §6.3): more than 64 arguments or a report longer than
// 2048 bytes is preceded by a clear, so a terminal that cannot store the report
// does not resume an outdated command instead. pigo neither truncates the
// command nor panics: the clear and the full report are written back to back.
func TestProgramResumeRendererLimitBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name string
		args func() (args []string, wantArgv func(exe string) []string)
	}{
		{
			// 62 elements + executable + "--resume" + id = 65 arguments, one
			// over the 64-argument limit.
			name: "65 arguments",
			args: func() ([]string, func(string) []string) {
				args := make([]string, 0, 62)
				for i := 0; i < 31; i++ {
					args = append(args, "--allowed-tools", "read")
				}
				return args, func(exe string) []string {
					return append(append([]string{exe}, args...), "--resume", "sess-1")
				}
			},
		},
		{
			// One value long enough that the signed report exceeds 2048 bytes.
			name: "report longer than 2048 bytes",
			args: func() ([]string, func(string) []string) {
				long := strings.Repeat("a", 2000)
				args := []string{"--system-prompt", long}
				return args, func(exe string) []string {
					return []string{exe, "--system-prompt", long, "--resume", "sess-1"}
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PIGO_HOME", t.TempDir())
			exe := filepath.Join(t.TempDir(), "pigo")
			host := prHost(t, "pigo --resume sess-1", "sess-1")
			args, wantArgv := tc.args()
			m := prModel(t, Options{ResumeExecutable: exe, ResumeArgs: args}, host)

			var out programStatusBuffer
			p, done := prStart(m, &out)

			want := wantArgv(exe)
			seqs := prWait(t, &out, done, "the oversized report", func(ss []prSequence) bool {
				return len(ss) >= 2 && ss[len(ss)-1].argv != nil && slices.Equal(ss[len(ss)-1].argv, want)
			})
			clearSeq, reportSeq := seqs[len(seqs)-2], seqs[len(seqs)-1]
			if !clearSeq.clear {
				t.Errorf("the oversized report was not preceded by a clear: %+v", clearSeq)
			}
			if len(reportSeq.argv) != len(want) {
				t.Errorf("report carries %d arguments, want %d (no truncation)", len(reportSeq.argv), len(want))
			}
			prVerifyMAC(t, clearSeq, prFakeToken)
			prVerifyMAC(t, reportSeq, prFakeToken)

			// The clear and the report are written as one sequence pair: a
			// terminal that rejects the report must already have dropped the
			// outdated command.
			if !strings.Contains(out.String(), clearSeq.raw+reportSeq.raw) {
				t.Errorf("the clear and the oversized report are not adjacent in the output: %q", out.String())
			}

			// A normal exit after the oversized report clears the record once.
			p.Send(programStatusStep{apply: func(m *Model) { m.quitting = true }, quit: true})
			if err := prFinish(t, p, done); err != nil {
				t.Fatalf("Run returned %v, want nil", err)
			}
			final := parseResumeSequences(out.String())
			if last := final[len(final)-1]; !last.clear {
				t.Errorf("the last sequence after quitting is not a clear: %+v", last)
			}
		})
	}
}

// TestProgramResumeRendererInterruptHasNoFinalRender pins the SIGINT half of the
// lifecycle (spec-acp-osc §6.3): an interrupt that Bubble Tea turns into
// ErrInterrupted (SIGINT with stdin not a TTY, Program.Kill, external ctx
// cancel) skips the final render, so no done status and no clear are written
// and the terminal may keep the last record. pigo writes no extra control
// sequence of its own.
func TestProgramResumeRendererInterruptHasNoFinalRender(t *testing.T) {
	m, _, exe := prSatisfiedModel(t)
	var out programStatusBuffer
	p, done := prStart(m, &out)

	want := []string{exe, "--model", "m1", "--resume", "sess-1"}
	prWait(t, &out, done, "the first resume report", func(ss []prSequence) bool {
		return len(ss) == 1 && !ss[0].clear && slices.Equal(ss[0].argv, want)
	})

	p.Send(tea.InterruptMsg{})
	if err := prFinish(t, p, done); !errors.Is(err, tea.ErrInterrupted) {
		t.Fatalf("Run returned %v, want tea.ErrInterrupted", err)
	}

	output := out.String()
	seqs := parseResumeSequences(output)
	if len(seqs) != 1 || seqs[0].clear {
		t.Errorf("an interrupt wrote another OSC 7577 sequence: %+v", seqs)
	}
	if strings.Contains(output, "clear=1") {
		t.Errorf("an interrupt wrote a clear: %q", output)
	}
	if strings.Contains(output, programStatusSequence(tea.ProgramStateDone, "", programStatusMsgClosed)) {
		t.Errorf("an interrupt wrote state=done without a final render: %q", output)
	}
}

// TestProgramResumeRendererSilentUntilPersisted pins the "nothing written"
// case: with the executable injected but no resume hint yet (the session has
// not been persisted), no OSC 7577 sequence is written at all — not even a
// clear, because nothing was ever reported.
func TestProgramResumeRendererSilentUntilPersisted(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	exe := filepath.Join(t.TempDir(), "pigo")
	host := prHost(t, "", "sess-1")
	m := prModel(t, Options{ResumeExecutable: exe}, host)

	var out programStatusBuffer
	p, done := prStart(m, &out)

	prWaitOutput(t, &out, done, "the idle status", programStatusSequence(tea.ProgramStateIdle, "", programStatusMsgReady))

	// The session persists while the program runs: the record appears. The
	// host is mutated from inside the update loop, like every other step, so
	// the renderer's reads see it without a data race.
	p.Send(programStatusStep{apply: func(m *Model) {
		host.hint = "pigo --resume sess-1"
		m.running = true
	}})
	seqs := prWait(t, &out, done, "the report after persistence", func(ss []prSequence) bool {
		return len(ss) == 1 && !ss[0].clear && slices.Equal(ss[0].argv, []string{exe, "--resume", "sess-1"})
	})
	if seqs[0].cwd != m.cwd {
		t.Errorf("report cwd = %q, want %q", seqs[0].cwd, m.cwd)
	}
	prVerifyMAC(t, seqs[0], prFakeToken)

	// Nothing was written before that report: the first OSC 7577 sequence is
	// the report itself, never a clear.
	if n := strings.Count(out.String(), "\x1b]7577;"); n != 1 {
		t.Errorf("got %d OSC 7577 sequences, want exactly the one report", n)
	}

	p.Send(programStatusStep{apply: func(m *Model) { m.quitting = true }, quit: true})
	if err := prFinish(t, p, done); err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}
}

// TestProgramResumeNoHostStillRendersStatus is a small reminder that the
// OSC 7501 half is independent: a model with no host and no resume options
// still reports status, and never an OSC 7577 record.
func TestProgramResumeNoHostStillRendersStatus(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	m := newBareModel(Options{})
	stripBanner(&m)
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})

	var out programStatusBuffer
	p, done := prStart(m, &out)
	prWaitOutput(t, &out, done, "the idle status", programStatusSequence(tea.ProgramStateIdle, "", programStatusMsgReady))

	p.Send(programStatusStep{apply: func(m *Model) { m.quitting = true }, quit: true})
	if err := prFinish(t, p, done); err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}
	if strings.Contains(out.String(), "\x1b]7577;") {
		t.Errorf("a model without a host/executable wrote an OSC 7577 sequence: %q", out.String())
	}
}
