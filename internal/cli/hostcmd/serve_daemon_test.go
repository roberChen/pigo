// This file tests the detach side of `pigo serve` (daemon.go, spec-host-standard-interface
// §5.1, §5.5, §8 P5; TC-SOCK-009, TC-SOCK-010): the real re-fork through
// TestMain, the readiness handshake, the argv replay (`--daemon` stripped, `--dir`
// injected), the daemon log, the child-marker guard that stops a daemon from
// forking again, a refused second daemon, and the pure argv/path helpers the
// detach path is built from.
//
// Nothing about the fork is mocked: startDaemon re-execs os.Executable(), which
// under `go test` is this test binary, and TestMain in harness_test.go routes
// argv[1]=="serve" back into Run with a scripted factory. The child shares no
// memory with the parent, so its reply travels through PIGO_TEST_HOST_REPLY.
// Every test uses temp directories and a private PIGO_HOME, so no detached child
// ever touches the developer's real ~/.pigo.
package hostcmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostclient"
	"github.com/roberChen/pigo/internal/hostpath"
)

// stopDaemonOnCleanup makes sure a detached child never outlives the test. A
// failed assertion must not leak a process holding its socket, or the temp
// directories the child wrote into could not be cleaned up. It first tries the
// user-facing `serve stop` and only falls back to killing the pid the state file
// names when the graceful path cannot reach the host.
func stopDaemonOnCleanup(t *testing.T, dir string) {
	t.Helper()
	t.Cleanup(func() {
		st, err := hostpath.ReadState(dir)
		if err != nil || st.PID <= 0 {
			return // the test already stopped the daemon and it removed its files
		}
		var out, errOut bytes.Buffer
		if Run([]string{"stop"}, ServeOptions{Dir: dir}, &out, &errOut) == 0 {
			return
		}
		if p, err := os.FindProcess(st.PID); err == nil {
			_ = p.Kill()
		}
		waitUntil(t, 10*time.Second, func() bool {
			return !hostpath.Probe(hostpath.SocketPath(dir), 50*time.Millisecond)
		}, fmt.Sprintf("the daemon (pid %d) kept answering after kill", st.PID))
	})
}

// TestServeDaemonDetachesAndStops is the real `pigo serve --daemon` lifecycle:
// the parent returns once the child listens (not before), the child is a
// separate process with its own log and state, `serve status` and a real client
// reach it, an attach drives a turn through it, and `serve stop` shuts it down
// and removes every file it wrote.
func TestServeDaemonDetachesAndStops(t *testing.T) {
	if testing.Short() {
		t.Skip("daemon test re-execs the test binary")
	}
	t.Setenv("PIGO_HOME", t.TempDir())
	// The scripted reply the child's factory answers with; the child cannot see
	// this process's factory.
	t.Setenv("PIGO_TEST_HOST_REPLY", "daemon reply")
	// The state dir does not exist yet: the parent has to create it before it can
	// redirect the child's output into the log beside the socket.
	dir := filepath.Join(t.TempDir(), "nested", "hoststate")
	stopDaemonOnCleanup(t, dir)

	var out, errOut bytes.Buffer
	code := Run(nil, ServeOptions{
		Dir:     dir,
		Daemon:  true,
		Build:   "test",
		Factory: &fakeFactory{reply: "daemon reply"},
		// The parent's own argv after "serve", as cmd/pigo/hostcmd.go fills it.
		// --daemon must be stripped before the child sees it; --dir is injected
		// by startDaemon (the child must write where the parent looks).
		ChildArgs: []string{"--daemon"},
	}, &out, &errOut)
	if code != 0 {
		t.Fatalf("daemon start exit = %d, stdout = %q, stderr = %q", code, out.String(), errOut.String())
	}
	state, err := hostpath.ReadState(dir)
	if err != nil {
		t.Fatalf("read state after daemon start: %v", err)
	}
	if state.PID == os.Getpid() {
		t.Fatalf("the daemon reports this test's pid %d: it did not detach", state.PID)
	}
	for _, want := range []string{
		"pigo host listening on " + hostpath.SocketPath(dir),
		fmt.Sprintf("(pid %d, log %s)", state.PID, logPath(dir)),
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("daemon start output = %q, want it to contain %q", out.String(), want)
		}
	}
	// The parent removed its readiness file once the handshake succeeded.
	if _, err := os.Stat(hostpath.ReadyPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("the readiness file was left behind (stat error %v)", err)
	}
	// Everything a host owns is on disk, including the log in the state dir.
	for _, path := range []string{hostpath.SocketPath(dir), hostpath.TokenPath(dir), hostpath.StatePath(dir), logPath(dir)} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("daemon left no %s: %v", path, err)
		}
	}
	// The log holds the child's own startup line: the same line a foreground run
	// prints, which is what makes a daemon failure diagnosable from the file.
	logData, err := os.ReadFile(logPath(dir))
	if err != nil {
		t.Fatalf("read daemon log: %v", err)
	}
	if !strings.Contains(string(logData), "pigo host listening on "+hostpath.SocketPath(dir)) {
		t.Fatalf("daemon log = %q, want the child's startup line", logData)
	}

	// `serve status` reaches the detached child and names its pid and socket.
	var statusOut, statusErr bytes.Buffer
	if c := Run([]string{"status"}, ServeOptions{Dir: dir}, &statusOut, &statusErr); c != 0 {
		t.Fatalf("status exit = %d, stderr = %q", c, statusErr.String())
	}
	for _, want := range []string{
		fmt.Sprintf("pid %d,", state.PID),
		"0 live session(s)",
		"socket " + hostpath.SocketPath(dir),
	} {
		if !strings.Contains(statusOut.String(), want) {
			t.Fatalf("status output = %q, want it to contain %q", statusOut.String(), want)
		}
	}

	// host.status reports the detached host as daemon=true (§4.2) and the live
	// count follows a session that actually exists.
	c := connectFixture(t, dir, "daemon-test")
	st, err := c.ServerStatus(context.Background())
	if err != nil {
		t.Fatalf("host.status: %v", err)
	}
	if !st.Daemon {
		t.Fatal("a host started with --daemon reported daemon=false")
	}
	if st.PID != state.PID || st.Build != "test" {
		t.Fatalf("host.status = %+v, want pid %d build %q", st, state.PID, "test")
	}
	if st.Sessions != 0 {
		t.Fatalf("host.status sessions = %d, want 0 before any session exists", st.Sessions)
	}
	created, err := c.CreateSession(context.Background(), hostclient.CreateOptions{Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("create session against the daemon: %v", err)
	}
	if st, err = c.ServerStatus(context.Background()); err != nil || st.Sessions != 1 {
		t.Fatalf("host.status after creating %s = %d session(s) (%v), want 1", created.Session.ID, st.Sessions, err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("close client: %v", err)
	}

	// The child is a real host, not a stub that only bound the socket: attach
	// drives a full turn through it and renders the scripted reply.
	attachOut, attachErr, attachCode := attachAndRead(t, dir, "hi\n/exit\n", nil)
	if attachCode != 0 {
		t.Fatalf("attach through the daemon exit = %d, stderr = %q", attachCode, attachErr)
	}
	if !strings.Contains(attachOut, "daemon reply") {
		t.Fatalf("reply through the daemon was not rendered: %q", attachOut)
	}

	// `serve stop` shuts the daemon down and removes its files.
	var stopOut, stopErr bytes.Buffer
	if c := Run([]string{"stop"}, ServeOptions{Dir: dir}, &stopOut, &stopErr); c != 0 {
		t.Fatalf("stop exit = %d, stderr = %q", c, stopErr.String())
	}
	if !strings.Contains(stopOut.String(), "pigo host stopped") {
		t.Fatalf("stop output = %q, want the stopped confirmation", stopOut.String())
	}
	if left := remainingHostFiles(dir); len(left) != 0 {
		t.Fatalf("stop returned but the daemon's files remain: %v", left)
	}
	if hostpath.Probe(hostpath.SocketPath(dir), 100*time.Millisecond) {
		t.Fatal("the daemon still answers after serve stop")
	}
	// The log is history, not host state: it stays for the next failure report.
	if _, err := os.Stat(logPath(dir)); err != nil {
		t.Fatalf("stop removed the daemon log: %v", err)
	}
}

// TestServeDaemonRefusedWhenHostAlreadyRunning is a second `--daemon` against a
// live host (TC-SOCK-010): the child cannot bind, so the parent reports the
// failure from the child's exit status instead of claiming readiness, and the
// running host's socket, token and state are left exactly as they were.
func TestServeDaemonRefusedWhenHostAlreadyRunning(t *testing.T) {
	if testing.Short() {
		t.Skip("daemon test re-execs the test binary")
	}
	t.Setenv("PIGO_HOME", t.TempDir())
	t.Setenv("PIGO_TEST_HOST_REPLY", "original")
	dir := t.TempDir()

	// The original host runs in this process, so the state file names this pid.
	serveInBackground(t, ServeOptions{Dir: dir, Build: "test", Factory: &fakeFactory{reply: "original"}})
	awaitSocket(t, dir)
	token, err := hostpath.ReadToken(dir)
	if err != nil {
		t.Fatalf("read token: %v", err)
	}
	state, err := hostpath.ReadState(dir)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	if state.PID != os.Getpid() {
		t.Fatalf("state pid = %d, want the foreground host's %d", state.PID, os.Getpid())
	}

	var out, errOut bytes.Buffer
	code := Run(nil, ServeOptions{
		Dir:     dir,
		Daemon:  true,
		Build:   "test",
		Factory: &fakeFactory{reply: "second"},
		// This parent's own argv already carries --dir; startDaemon must strip
		// --daemon and keep the single --dir rather than appending a second one.
		ChildArgs: []string{"--daemon", "--dir", dir},
	}, &out, &errOut)
	if code != 1 {
		t.Fatalf("second daemon exit = %d, want 1 (stdout=%q stderr=%q)", code, out.String(), errOut.String())
	}
	if strings.Contains(out.String(), "listening on") {
		t.Fatalf("the refused daemon claimed readiness: %q", out.String())
	}
	if !strings.Contains(errOut.String(), "daemon exited during startup") {
		t.Fatalf("stderr = %q, want the startup-failure report", errOut.String())
	}
	// The child's own diagnostic is surfaced from the log: that is what makes
	// "exit status 1" actionable.
	for _, want := range []string{"already running", logPath(dir)} {
		if !strings.Contains(errOut.String(), want) {
			t.Fatalf("stderr = %q, want it to contain %q", errOut.String(), want)
		}
	}
	logData, err := os.ReadFile(logPath(dir))
	if err != nil {
		t.Fatalf("read daemon log: %v", err)
	}
	if !strings.Contains(string(logData), "already running") {
		t.Fatalf("daemon log = %q, want the already-running diagnostic", logData)
	}

	// State integrity: the running host still owns the socket, token and state.
	if got, err := hostpath.ReadToken(dir); err != nil || got != token {
		t.Fatalf("token = %q (%v), want the running host's token unchanged", got, err)
	}
	if got, err := hostpath.ReadState(dir); err != nil || got.PID != state.PID {
		t.Fatalf("state = %+v (%v), want the running host's pid %d", got, err, state.PID)
	}
	var statusOut, statusErr bytes.Buffer
	if c := Run([]string{"status"}, ServeOptions{Dir: dir}, &statusOut, &statusErr); c != 0 {
		t.Fatalf("status after the refused daemon = %d (%s)", c, statusErr.String())
	}
	if !strings.Contains(statusOut.String(), fmt.Sprintf("pid %d,", os.Getpid())) {
		t.Fatalf("status after the refused daemon = %q, want the original host's pid", statusOut.String())
	}
	attachOut, attachErr, attachCode := attachAndRead(t, dir, "hi\n/exit\n", nil)
	if attachCode != 0 {
		t.Fatalf("the refused daemon disturbed the running host: exit %d (%s)", attachCode, attachErr)
	}
	if !strings.Contains(attachOut, "original") {
		t.Fatalf("the running host no longer serves its session: %q", attachOut)
	}
}

// TestDaemonChildMarkerServesInForeground is the positive half of the re-fork
// guard: a process that already carries the daemon marker must serve --daemon in
// the foreground instead of detaching again (without the guard a daemonized
// child would fork forever). The fork path is the only writer of server.log, so
// no log is the observable proof that no second process was started.
func TestDaemonChildMarkerServesInForeground(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	t.Setenv(daemonChildEnv, "1")
	dir := t.TempDir()

	serve := serveInBackground(t, ServeOptions{
		Dir:     dir,
		Daemon:  true,
		Build:   "test",
		Factory: &fakeFactory{reply: "x"},
	})
	awaitSocket(t, dir)
	waitForOutput(t, serve.out, "pigo host listening on "+hostpath.SocketPath(dir))
	if _, err := os.Stat(logPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("the daemon child forked instead of serving (server.log exists, stat error %v)", err)
	}

	var statusOut, statusErr bytes.Buffer
	if code := Run([]string{"status"}, ServeOptions{Dir: dir}, &statusOut, &statusErr); code != 0 {
		t.Fatalf("status exit = %d, stderr = %q", code, statusErr.String())
	}
	if !strings.Contains(statusOut.String(), fmt.Sprintf("pid %d,", os.Getpid())) {
		t.Fatalf("status = %q, want the in-process host's pid %d", statusOut.String(), os.Getpid())
	}
	var stopOut, stopErr bytes.Buffer
	if code := Run([]string{"stop"}, ServeOptions{Dir: dir}, &stopOut, &stopErr); code != 0 {
		t.Fatalf("stop exit = %d, stderr = %q", code, stopErr.String())
	}
	if code := serve.wait(t); code != 0 {
		t.Fatalf("the foreground serve exited %d: %s", code, serve.errOut.String())
	}
	if left := remainingHostFiles(dir); len(left) != 0 {
		t.Fatalf("stop left host files behind: %v", left)
	}
}

// Note: startDaemon's 10s readiness timeout is deliberately not covered. Forcing
// it needs a child that listens but never writes the ready file, which costs the
// full deadline per run and leaves a live child behind on purpose. The failure
// path that matters — a child that exits during startup — is covered by
// TestServeDaemonRefusedWhenHostAlreadyRunning above.

// ---------- daemon.go helpers ----------

// TestStripFlagRemovesEverySpelling covers the argv replay's flag surgery: both
// spellings of a flag are removed, other flags (including one that merely shares
// a prefix or carries the name as a value) are kept, and order is preserved.
func TestStripFlagRemovesEverySpelling(t *testing.T) {
	cases := []struct {
		name string
		args []string
		flag string
		want []string
	}{
		{name: "exact", args: []string{"--daemon", "--dir", "/d"}, flag: "--daemon", want: []string{"--dir", "/d"}},
		{name: "value-form", args: []string{"--daemon=true", "--model", "m"}, flag: "--daemon", want: []string{"--model", "m"}},
		{name: "keeps-longer-name", args: []string{"--daemonize", "--daemon"}, flag: "--daemon", want: []string{"--daemonize"}},
		{name: "keeps-value-of-other-flag", args: []string{"--dir=--daemon"}, flag: "--daemon", want: []string{"--dir=--daemon"}},
		{name: "absent", args: []string{"serve", "--dir", "/d"}, flag: "--daemon", want: []string{"serve", "--dir", "/d"}},
		{name: "empty", args: nil, flag: "--daemon", want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripFlag(tc.args, tc.flag); !slices.Equal(got, tc.want) {
				t.Fatalf("stripFlag(%q, %q) = %q, want %q", tc.args, tc.flag, got, tc.want)
			}
		})
	}
}

// TestHasFlag pins both spellings and that a longer flag name is not a match:
// startDaemon uses it to decide whether to inject --dir, so a false positive
// would drop the state directory from the child's argv.
func TestHasFlag(t *testing.T) {
	cases := []struct {
		name string
		args []string
		flag string
		want bool
	}{
		{name: "exact", args: []string{"--dir", "/d"}, flag: "--dir", want: true},
		{name: "value-form", args: []string{"--dir=/d"}, flag: "--dir", want: true},
		{name: "longer-name", args: []string{"--directory", "/d"}, flag: "--dir", want: false},
		{name: "shorthand-is-not-the-flag", args: []string{"-dir"}, flag: "--dir", want: false},
		{name: "absent", args: []string{"--build", "x"}, flag: "--dir", want: false},
		{name: "empty", args: nil, flag: "--dir", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasFlag(tc.args, tc.flag); got != tc.want {
				t.Fatalf("hasFlag(%q, %q) = %v, want %v", tc.args, tc.flag, got, tc.want)
			}
		})
	}
}

// TestAbsolutizeCwdFlag covers the argv replay's cwd rewrite: a relative --cwd
// would be applied a second time by the child (which already inherits the
// parent's working directory), so every spelling of the flag is replaced with
// the absolute directory the parent switched to.
func TestAbsolutizeCwdFlag(t *testing.T) {
	const cwd = "/abs/work"
	cases := []struct {
		name string
		args []string
		cwd  string
		want []string
	}{
		{name: "no-cwd-known", args: []string{"-C", "sub"}, cwd: "", want: []string{"-C", "sub"}},
		{name: "shorthand-with-value", args: []string{"-C", "sub", "--daemon"}, cwd: cwd, want: []string{"-C", cwd, "--daemon"}},
		{name: "long-with-value", args: []string{"--cwd", "sub"}, cwd: cwd, want: []string{"--cwd", cwd}},
		{name: "long-equals-form", args: []string{"--cwd=sub", "-m", "x"}, cwd: cwd, want: []string{"--cwd=" + cwd, "-m", "x"}},
		{name: "shorthand-equals-form", args: []string{"-C=sub"}, cwd: cwd, want: []string{"-C=" + cwd}},
		{name: "shorthand-concatenated", args: []string{"-Csub"}, cwd: cwd, want: []string{"-C=" + cwd}},
		{name: "no-cwd-flag", args: []string{"-m", "x", "--no-tools"}, cwd: cwd, want: []string{"-m", "x", "--no-tools"}},
		{name: "trailing-flag-without-value", args: []string{"--cwd"}, cwd: cwd, want: []string{"--cwd"}},
		{name: "every-occurrence", args: []string{"--cwd", "a", "-C", "b"}, cwd: cwd, want: []string{"--cwd", cwd, "-C", cwd}},
		{name: "empty", args: nil, cwd: cwd, want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := AbsolutizeCwdFlag(tc.args, tc.cwd); !slices.Equal(got, tc.want) {
				t.Fatalf("AbsolutizeCwdFlag(%q, %q) = %q, want %q", tc.args, tc.cwd, got, tc.want)
			}
		})
	}
}

// TestLogPathAndReadyPathFromEnv pins where a detached host writes its log and
// how the child learns the readiness file its parent is polling for.
func TestLogPathAndReadyPathFromEnv(t *testing.T) {
	dir := t.TempDir()
	if got, want := logPath(dir), filepath.Join(dir, "server.log"); got != want {
		t.Fatalf("logPath(%q) = %q, want %q", dir, got, want)
	}
	ready := hostpath.ReadyPath(dir)
	t.Setenv("PIGO_HOST_READY", ready)
	if got := readyPathFromEnv(); got != ready {
		t.Fatalf("readyPathFromEnv() = %q, want %q", got, ready)
	}
	// A foreground start has no readiness file to write.
	t.Setenv("PIGO_HOST_READY", "")
	if got := readyPathFromEnv(); got != "" {
		t.Fatalf("readyPathFromEnv() with the variable empty = %q, want empty", got)
	}
}

// TestLogTailReturnsLastNonEmptyLine covers the helper that turns the daemon log
// into the one line a failed `--daemon` start prints. A missing file is not an
// error: the parent reports the exit status without a tail instead.
func TestLogTailReturnsLastNonEmptyLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.log")
	if got := logTail(path); got != "" {
		t.Fatalf("logTail of a missing file = %q, want empty", got)
	}
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{name: "last-line", content: "first line\nsecond line\n", want: "second line"},
		{name: "skips-trailing-blank-lines", content: "first line\n\n  second line  \n\n \n", want: "second line"},
		{name: "single-line-without-newline", content: "only line", want: "only line"},
		{name: "empty", content: "", want: ""},
		{name: "whitespace-only", content: "\n  \n", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatalf("write log: %v", err)
			}
			if got := logTail(path); got != tc.want {
				t.Fatalf("logTail(%q) = %q, want %q", tc.content, got, tc.want)
			}
		})
	}
}
